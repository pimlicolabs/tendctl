package resource

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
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
	// HOME, USER, LOGNAME, PATH (the agent's) and LC_ALL=C, then Env. The
	// agent's other variables (SUDO_*, XDG_*, GOFLAGS...) are not passed.
	// The switch is made only when the user's uid is not tend's own, so
	// tend running as that user needs no privilege. Empty runs it as tend's
	// own user, with the agent's environment, then Env.
	User string
	// Dir is the working directory. Empty: the user's home when User is set
	// and the home is a directory, else "/"; without User, "/".
	Dir string
}

// Run runs the command and returns its combined output. A failure's error
// includes the output, so it can be shown as is.
func (c *Ctx) Run(cmd Command) (string, error) {
	p, err := c.command(cmd)
	if err != nil {
		return "", err
	}
	// One writer for both: the command's output keeps its order.
	var out bytes.Buffer
	if err := runGroup(p, &out, &out); err != nil {
		text := strings.TrimSpace(out.String())
		return text, commandError(cmd.Name, err, text)
	}
	return out.String(), nil
}

// Output runs cmd and returns its standard output alone. On failure the
// error holds stderr and stdout, as Run's does; on success stderr is dropped.
// Use it where the output is parsed and a notice the command writes on
// stderr must not be read as data.
//
// A failure returns stdout with the error, which is "<name>: <exec error>"
// then stderr and stdout, each trimmed, on lines of their own: errors.As
// finds the *exec.ExitError, and CommandMissing works.
func (c *Ctx) Output(cmd Command) (string, error) {
	p, err := c.command(cmd)
	if err != nil {
		return "", err
	}
	var stdout, stderr bytes.Buffer
	if err := runGroup(p, &stdout, &stderr); err != nil {
		var printed []string
		for _, text := range []string{stderr.String(), stdout.String()} {
			if text = strings.TrimSpace(text); text != "" {
				printed = append(printed, text)
			}
		}
		return stdout.String(), commandError(cmd.Name, err, strings.Join(printed, "\n"))
	}
	return stdout.String(), nil
}

// command builds the process cmd describes, for Run and Output: they differ
// only in where its output goes.
func (c *Ctx) command(cmd Command) (*exec.Cmd, error) {
	p := exec.CommandContext(c, cmd.Name, cmd.Args...)
	if cmd.User == "" {
		p.Dir = workDir(cmd.Dir, "", false)
		// Environ adds PWD for Dir, replacing the agent's.
		p.Env = append(p.Environ(), cmd.Env...)
	} else {
		u, err := user.Lookup(cmd.User)
		if err != nil {
			return nil, err // an UnknownUserError: UserMissing
		}
		if p.SysProcAttr, err = switchTo(u); err != nil {
			return nil, err
		}
		p.Dir = workDir(cmd.Dir, u.HomeDir, true)
		p.Env = userEnv(u.HomeDir, u.Username, os.Getenv("PATH"), cmd.Env)
	}
	if cmd.Stdin != "" {
		p.Stdin = strings.NewReader(cmd.Stdin)
	}
	return p, nil
}

// pipeDelay is how long a cancelled command's output is still read after its
// process group was killed: a process that left the group can hold it open.
const pipeDelay = 2 * time.Second

// runGroup runs p, made with a context, in a process group of its own, and
// collects its output in stdout and stderr, which may be the same buffer.
// When the context ends, the whole group is killed, so nothing p started,
// such as the helper that umount waits for, goes on without it.
//
// The group is in a session of its own too, without a terminal. In tend's
// session it would be a background group, and a command that asks something
// on the terminal, as git does for a password, would be stopped there for
// good. Now it fails at once, as on a host reached over SSH.
//
// The output ends when the last process that holds it closes it, which a
// child can do long after p. So p is waited for only then: Wait stops
// watching the context, and until it runs, p's pid, which names the group,
// is not given to another process.
func runGroup(p *exec.Cmd, stdout, stderr *bytes.Buffer) error {
	if p.SysProcAttr == nil {
		p.SysProcAttr = &syscall.SysProcAttr{}
	}
	p.SysProcAttr.Setsid = true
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
	p.Cancel = func() error {
		time.AfterFunc(pipeDelay, func() {
			for _, pipe := range pipes {
				pipe.Close()
			}
		})
		err := syscall.Kill(-p.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	p.WaitDelay = pipeDelay // the same for its standard input
	if err := p.Start(); err != nil {
		return err
	}
	var readers sync.WaitGroup
	for buf, pipe := range pipes {
		// An error is the pipe closed by Cancel, which Wait reports.
		readers.Go(func() { io.Copy(buf, pipe) })
	}
	readers.Wait()
	return p.Wait()
}

// switchTo gives the process attributes that run a command as u: its uid,
// primary gid and supplementary groups. It returns nil when u's uid is
// tend's own: switching to oneself needs nothing, and as another user than
// root it would need a privilege tend lacks.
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
	gids, err := u.GroupIds()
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
	return &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: uint32(uid), Gid: uint32(gid), Groups: groups,
	}}, nil
}

// userEnv is the whole environment of a command run as a user: HOME, USER,
// LOGNAME, PATH and LC_ALL=C, then env, whose values win (os/exec keeps the
// last of a repeated key).
func userEnv(home, name, path string, env []string) []string {
	return append([]string{
		"HOME=" + home,
		"USER=" + name,
		"LOGNAME=" + name,
		"PATH=" + path,
		"LC_ALL=C",
	}, env...)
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
// of running it, wrapped, and what it printed, unless it printed nothing.
func commandError(name string, err error, printed string) error {
	if printed == "" {
		return fmt.Errorf("%s: %w", name, err)
	}
	return fmt.Errorf("%s: %w\n%s", name, err, printed)
}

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
