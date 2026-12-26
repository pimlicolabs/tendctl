package resource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/hostenv"
	"github.com/pimlicolabs/tendctl/pkg/nss"
)

// Command describes a process to run on the host.
type Command struct {
	Name string
	Args []string
	// Env is added to the environment, after the variables User sets: a
	// key it repeats, such as PATH, takes Env's value.
	Env   []string
	Stdin string
	// User runs the command as that user, with a clean environment: exactly
	// HOME, USER, LOGNAME, what hostenv.EnvOf gives (a PATH, in which Name is
	// found too) and LC_ALL=C, then Env. The agent's other variables (SUDO_*, XDG_*,
	// GOFLAGS...) are not passed.
	// The switch is made only when the user's uid is not tend's own, so
	// tend running as that user needs no privilege. Empty runs it as tend's
	// own user, with the agent's environment, then Env.
	User string
	// Dir is the working directory. Empty: the user's home when User is set
	// and the home is a directory, else "/"; without User, "/".
	Dir string
	// Finish lets the command end by itself when the run is stopped while it
	// runs, for one that leaves the host broken when it is interrupted.
	Finish bool
	// CtrlC also interrupts what the command runs on a terminal of its own, in
	// another session, that it copies its standard input to, as brew does for a
	// build: a Ctrl-C arrives there only as the character. The standard input
	// then stays open and empty until the command ends: it excludes Stdin.
	CtrlC bool
	// Units is how many things the command does in one, such as the packages
	// it installs, when that is more than one: interrupted, it has that many
	// times as long to end by itself.
	Units int
}

// Run runs the command and returns its combined output. A failure's error
// includes the output, so it can be shown as is: when the resource holds a
// sensitive value, it does not (Ctx.HideOutput). The output that is returned
// has everything: what a type makes a message of goes through Shown.
func (c *Ctx) Run(cmd Command) (string, error) {
	p, err := c.command(cmd)
	if err != nil {
		return "", err
	}
	// One writer for both: the command's output keeps its order.
	var out bytes.Buffer
	if err := c.runGroup(p, cmd, &out, &out); err != nil {
		text := strings.TrimSpace(out.String())
		return text, c.commandFailed(cmd.Name, err, text)
	}
	return out.String(), nil
}

// Output runs cmd and returns its standard output alone. On failure the
// error holds stderr and stdout, or not, as Run's does; on success stderr is dropped.
// Use it where the output is parsed and a notice the command writes on
// stderr must not be read as data.
//
// A failure returns stdout with the error, which is "<name>: <exec error>"
// then stderr and stdout, each trimmed, on lines of their own: errors.As
// finds the *exec.ExitError, unless the command was Interrupted, and
// CommandMissing works.
func (c *Ctx) Output(cmd Command) (string, error) {
	p, err := c.command(cmd)
	if err != nil {
		return "", err
	}
	var stdout, stderr bytes.Buffer
	if err := c.runGroup(p, cmd, &stdout, &stderr); err != nil {
		var printed []string
		for _, text := range []string{stderr.String(), stdout.String()} {
			if text = strings.TrimSpace(text); text != "" {
				printed = append(printed, text)
			}
		}
		return stdout.String(), c.commandFailed(cmd.Name, err, strings.Join(printed, "\n"))
	}
	return stdout.String(), nil
}

// command builds the process cmd describes, for Run and Output: they differ
// only in where its output goes.
func (c *Ctx) command(cmd Command) (*exec.Cmd, error) {
	p := exec.Command(cmd.Name, cmd.Args...)
	if cmd.User == "" {
		p.Dir = workDir(cmd.Dir, "", false)
		// Environ adds PWD for Dir, replacing the agent's.
		p.Env = append(p.Environ(), cmd.Env...)
	} else {
		u, err := nss.Lookup(cmd.User)
		if err != nil {
			return nil, err // an UnknownUserError: UserMissing
		}
		if p.SysProcAttr, err = switchTo(u); err != nil {
			return nil, err
		}
		p.Dir = workDir(cmd.Dir, u.HomeDir, true)
		uid, err := strconv.Atoi(u.Uid)
		if err != nil {
			return nil, fmt.Errorf("uid of %s: %w", u.Username, err)
		}
		if filepath.Base(cmd.Name) == cmd.Name {
			p.Path, p.Err = hostenv.LookPath(cmd.Name, uid)
		}
		p.Env = userEnv(u.HomeDir, u.Username, hostenv.EnvOf(uid), cmd.Env)
	}
	if cmd.Stdin != "" {
		p.Stdin = strings.NewReader(cmd.Stdin)
	}
	return p, nil
}

// run is one plan or apply, found in its context and in every context a type
// derives from that.
type run struct {
	context.Context
	// interrupted is set once a command met the end of the context.
	interrupted atomic.Bool
}

type runKey struct{}

// WithInterrupt returns a context for the Ctx of one plan or apply. When ctx
// ends, the command that runs then is interrupted, or the next one does not
// start, and the operation fails as it does when that command fails by
// itself (Interrupted tells the two apart). The commands after it run to their
// end: they are the operation's way back, such as mounting again what it
// unmounted, or the rest of it when the command did its work all the same.
func WithInterrupt(ctx context.Context) context.Context {
	return context.WithValue(ctx, runKey{}, &run{Context: ctx})
}

// interruptedError is the error of a command that the end of the run cut
// short, or kept from starting. It hides an *exec.ExitError: how the command
// ended then is no answer to what it was run for.
type interruptedError struct {
	err error
	end error // of the run's context
}

func (e interruptedError) Error() string { return e.err.Error() }
func (e interruptedError) Unwrap() error { return e.end }

// Interrupted reports whether err is of a command that failed because the run
// was stopped. A type that takes a failed command for an answer, such as "it
// does not run", returns this error instead, so that the operation ends there.
func Interrupted(err error) bool {
	_, ok := errors.AsType[interruptedError](err)
	return ok
}

// timeout is when a timeout of the type's own ends c, if it has one. The
// deadline of the run is none: it ends the run.
func (c *Ctx) timeout(r *run) (time.Time, bool) {
	d, ok := c.Deadline()
	if ok && r != nil {
		if end, has := r.Deadline(); has && !d.Before(end) {
			return time.Time{}, false
		}
	}
	return d, ok
}

// mayStart returns why a command cannot start under c: its context has ended,
// unless it did because the run did and an earlier command met that.
func (c *Ctx) mayStart(r *run) error {
	switch {
	case c.Err() == nil:
		return nil
	case r == nil || r.Err() == nil:
		return c.Err()
	case !r.interrupted.Swap(true):
		return interruptedError{r.Err(), r.Err()}
	}
	if d, ok := c.timeout(r); ok && !time.Now().Before(d) {
		return context.DeadlineExceeded
	}
	return nil
}

// interruptWait is how long an interrupted command has to end before it is
// killed. apt finishes the package it is at: killed there, it leaves a
// database that needs repair by hand. Unit tests shorten it.
var interruptWait = 2 * time.Minute

// pipeDelay is how long the output of a command that ended or was killed is
// still read: a process it left can hold it open.
const pipeDelay = 2 * time.Second

// errLeft is the error of an interrupted command that ended well, but left
// processes that went on writing its output.
var errLeft = errors.New("what it left running was killed")

// runGroup runs p in a process group of its own, and collects its output in
// stdout and stderr, which may be the same buffer. p is done when it has
// exited and its output has ended, which a child can hold open for longer.
//
// The group is in a session of its own too, without a terminal. In tend's
// session it would be a background group, and a command that asks something
// on the terminal, as git does for a password, would be stopped there for
// good. Now it fails at once, as on a host reached over SSH.
//
// When c ends, the whole group is killed, so nothing p started, such as the
// helper that umount waits for, goes on without it. When c ends because the
// run does, the group first gets the interrupt a Ctrl-C sends, and
// interruptWait, for each of cmd's Units, to end by itself. A command that
// still succeeds did its work, and is no failure. Of one that fails, nothing
// is left running: a shell's background jobs ignore the interrupt. Finish, and
// the way back after an interrupt, get none: only a timeout of the type's own
// ends them.
func (c *Ctx) runGroup(p *exec.Cmd, cmd Command, stdout, stderr *bytes.Buffer) error {
	r, _ := c.Value(runKey{}).(*run)
	if err := c.mayStart(r); err != nil {
		return err
	}
	finish := cmd.Finish
	if r != nil {
		finish = finish || r.interrupted.Load()
		defer func() {
			if r.Err() != nil {
				r.interrupted.Store(true)
			}
		}()
	}
	if p.SysProcAttr == nil {
		p.SysProcAttr = &syscall.SysProcAttr{}
	}
	p.SysProcAttr.Setsid = true
	var keyboard io.Writer
	if cmd.CtrlC {
		in, err := p.StdinPipe()
		if err != nil {
			return err
		}
		defer in.Close()
		keyboard = in
	}
	p.WaitDelay = pipeDelay // for its standard input
	outPipe, err := p.StdoutPipe()
	if err != nil {
		return err
	}
	pipes := map[*bytes.Buffer]io.ReadCloser{stdout: outPipe}
	if stderr == stdout {
		p.Stderr = p.Stdout
	} else if pipes[stderr], err = p.StderrPipe(); err != nil {
		return err
	}
	if err := start(p); err != nil {
		return err
	}
	var readers sync.WaitGroup
	for buf, pipe := range pipes {
		// An error is the pipe closed below, after a kill.
		readers.Go(func() { io.Copy(buf, pipe) })
	}
	// p is waited for only when it is done or killed: until then its pid,
	// which names the group, is not given to another process.
	exited, done := make(chan struct{}), make(chan struct{})
	go func() {
		awaitExit(p.Process.Pid)
		close(exited)
	}()
	go func() {
		readers.Wait()
		<-exited
		close(done)
	}()
	signal := func(sig syscall.Signal) { syscall.Kill(-p.Process.Pid, sig) }

	var patience, timeout <-chan time.Time
	var left <-chan struct{} // exited, once p was interrupted
	interrupted := false
	var killed error // why, once p is to be killed
	for ended, over := c.Done(), false; !over && killed == nil; {
		select {
		case <-done:
			over = true
		case <-timeout:
			killed = context.DeadlineExceeded
		case <-ended:
			ended = nil
			if r == nil || r.Err() == nil {
				killed = c.Err()
				break
			}
			// c no longer tells when its own timeout ends.
			if d, ok := c.timeout(r); ok {
				timeout = time.After(time.Until(d))
			}
			if !finish {
				interrupted = true
				signal(syscall.SIGINT)
				if keyboard != nil {
					keyboard.Write([]byte{3}) // an error is the command gone
				}
				patience, left = time.After(interruptWait*time.Duration(max(cmd.Units, 1))), exited
			}
		case <-left:
			patience, left = time.After(pipeDelay), nil
		case <-patience:
			killed = errLeft
		}
	}
	if killed != nil {
		signal(syscall.SIGKILL)
		select {
		case <-done:
		case <-time.After(pipeDelay): // held by a process that left the group
			for _, pipe := range pipes {
				pipe.Close()
			}
			<-done
		}
	}
	if err = p.Wait(); err == nil {
		err = killed
	}
	if interrupted && err != nil {
		// What is left of the group keeps its number from being given to
		// another process, though p is gone.
		signal(syscall.SIGKILL)
		return interruptedError{err, r.Err()}
	}
	return err
}

// switchTo gives the process attributes that run a command as u: its uid,
// primary gid and supplementary groups. It returns nil when u's uid is
// tend's own: switching to oneself needs nothing, and as another user than
// root it would need a privilege tend lacks.
//
// macOS takes 16 groups for a process, and refuses more. These are the first 16:
// start sees to the others.
func switchTo(u *user.User) (*syscall.SysProcAttr, error) {
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("uid of %s: %w", u.Username, err)
	}
	if int(uid) == os.Getuid() {
		return nil, nil
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("gid of %s: %w", u.Username, err)
	}
	gids, err := nss.GroupIDs(u)
	if err != nil {
		return nil, fmt.Errorf("groups of %s: %w", u.Username, err)
	}
	groups := make([]uint32, 0, len(gids))
	for _, g := range gids {
		v, err := strconv.ParseUint(g, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("groups of %s: %w", u.Username, err)
		}
		groups = append(groups, uint32(v))
	}
	if runtime.GOOS == "darwin" {
		groups = groups[:min(len(groups), 16)]
	}
	return &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: uint32(uid), Gid: uint32(gid), Groups: groups,
	}}, nil
}

// userEnv is the whole environment of a command run as a user: HOME, USER,
// LOGNAME, tools (hostenv.EnvOf) and LC_ALL=C, then env, whose values win
// (os/exec keeps the last of a repeated key).
func userEnv(home, name string, tools, env []string) []string {
	return slices.Concat([]string{"HOME=" + home, "USER=" + name, "LOGNAME=" + name}, tools, []string{"LC_ALL=C"}, env)
}

// workDir is the directory a command starts in: dir when set; else, for a
// command run as a user, their home when it is a directory; else "/".
// Starting in a missing directory would fail as if the command were missing.
func workDir(dir, home string, asUser bool) string {
	if dir != "" {
		return dir
	}
	if asUser && filepath.IsAbs(home) {
		if fi, err := os.Stat(home); err == nil && fi.IsDir() {
			return home
		}
	}
	return "/"
}

// commandError is the error of a command that failed: its name, the error
// of running it, wrapped, and what it printed.
type commandError struct {
	name    string
	err     error
	printed string
	hidden  bool // Ctx.HidesOutput when the command failed
}

func (e *commandError) Error() string {
	switch {
	case e.printed == "":
		return fmt.Sprintf("%s: %v", e.name, e.err)
	case e.hidden:
		return fmt.Sprintf("%s: %v %s", e.name, e.err, OutputHidden)
	}
	return fmt.Sprintf("%s: %v\n%s", e.name, e.err, e.printed)
}

func (e *commandError) Unwrap() error { return e.err }

// commandFailed is the error of a command that failed and printed that.
func (c *Ctx) commandFailed(name string, err error, printed string) error {
	return &commandError{name, err, printed, c.HidesOutput()}
}

// Printed returns what the command printed whose failure is in err, and "" for
// another error. It is for a type that has to know why a command failed, and is
// there also when err does not show it: never put it in a message, but through
// Ctx.Shown.
func Printed(err error) string {
	if failed, ok := errors.AsType[*commandError](err); ok {
		return failed.printed
	}
	return ""
}

// OutputHidden stands where a program's output would be, in an error, a log line
// or an observation. The engine adds why (engine.explain).
const OutputHidden = "(output hidden)"

// HidesOutput reports whether nothing that a program prints is shown.
func (c *Ctx) HidesOutput() bool { return c.HideOutput && !c.ShowOutput }

// Shown returns text, which a program printed or which is a part of that, as a
// message of the type may have it: OutputHidden when the resource holds a
// sensitive value. A name or a number that the type has read out of the output
// and knows for one needs no Shown.
func (c *Ctx) Shown(text string) string {
	if text != "" && c.HidesOutput() {
		return OutputHidden
	}
	return text
}

// Misread returns err, of a type that could not make sense of what the program
// called name printed and quotes that, or an error without the quote. It wraps
// err.
func (c *Ctx) Misread(name string, err error) error {
	return c.Conceal("tend cannot read what "+name+" printed", err)
}

// Conceal returns err, which quotes what came from outside, such as a server or
// the kernel, or an error that says only text when the resource holds a sensitive
// value. It wraps err.
func (c *Ctx) Conceal(text string, err error) error {
	if err == nil || !c.HidesOutput() {
		return err
	}
	return concealedError{text + " " + OutputHidden, err}
}

type concealedError struct {
	text string
	err  error
}

func (e concealedError) Error() string { return e.text }
func (e concealedError) Unwrap() error { return e.err }

// UserMissing reports whether err says that a user does not exist. What
// belongs to a user does not exist before the user does, so a Read that meets
// this error reports the resource as absent: the same apply usually creates
// the user first.
func UserMissing(err error) bool {
	var unknown user.UnknownUserError
	return errors.As(err, &unknown)
}

// CommandMissing reports whether err says the command does not exist:
// exec.ErrNotFound for a name, fs.ErrNotExist for an absolute path.
// Like UserMissing, it lets Read report a resource absent while its tool
// is not installed yet: the same apply may install it.
//
// Run and Output wrap the error of starting the command, so both reach
// errors.Is. A command that ran and failed gives an *exec.ExitError, which
// is never CommandMissing, whatever it printed. ENOENT at start also covers
// a script whose interpreter (#!) is missing, which counts as the tool
// missing, and a missing working directory, which callers that choose one
// check first.
func CommandMissing(err error) bool {
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

// Exec runs name with args and returns its combined output.
func (c *Ctx) Exec(name string, args ...string) (string, error) {
	return c.Run(Command{Name: name, Args: args})
}
