package resource

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"syscall"
)

// Command describes a process to run on the host.
type Command struct {
	Name string
	Args []string
	// Env is added to the environment.
	Env   []string
	Stdin string
	// User runs the command as that user, in their home directory ("/" when
	// it is not a directory), with HOME, USER and LOGNAME set. Empty runs it
	// as tend's own user.
	User string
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
	p.Stdout, p.Stderr = &out, &out
	if err := p.Run(); err != nil {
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
	p.Stdout, p.Stderr = &stdout, &stderr
	if err := p.Run(); err != nil {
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
	p.Env = p.Environ()
	if cmd.User != "" {
		if err := runAs(p, cmd.User); err != nil {
			return nil, err
		}
	}
	p.Env = append(p.Env, cmd.Env...)
	if cmd.Stdin != "" {
		p.Stdin = strings.NewReader(cmd.Stdin)
	}
	return p, nil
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

// runAs makes p run as the named user.
func runAs(p *exec.Cmd, name string) error {
	u, err := user.Lookup(name)
	if err != nil {
		return err
	}
	uid, _ := strconv.ParseUint(u.Uid, 10, 32)
	gid, _ := strconv.ParseUint(u.Gid, 10, 32)
	gids, err := u.GroupIds()
	if err != nil {
		return fmt.Errorf("groups of %s: %w", name, err)
	}
	var groups []uint32
	for _, g := range gids {
		v, _ := strconv.ParseUint(g, 10, 32)
		groups = append(groups, uint32(v))
	}
	p.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: uint32(uid), Gid: uint32(gid), Groups: groups,
	}}
	// A system account's home often does not exist (/nonexistent): the
	// command must not fail to start for that.
	p.Dir = "/"
	if fi, err := os.Stat(u.HomeDir); err == nil && fi.IsDir() {
		p.Dir = u.HomeDir
	}
	p.Env = append(p.Env, "HOME="+u.HomeDir, "USER="+u.Username, "LOGNAME="+u.Username)
	return nil
}

// Exec runs name with args and returns its combined output.
func (c *Ctx) Exec(name string, args ...string) (string, error) {
	return c.Run(Command{Name: name, Args: args})
}
