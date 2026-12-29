package target

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// ErrUnreachable means the host could not be reached, or the connection to
// it broke. SSH returns it for every failure of ssh itself, so also for a
// host key that is refused and a login that fails: the text of ssh says
// which. Docker never returns it.
var ErrUnreachable = errors.New("host unreachable")

// Transport runs shell commands on a remote host.
type Transport interface {
	// Run runs command with sh on the host as the login user. What stdin
	// gives, and its end, must reach the command while it runs: that is how
	// a Remote stops its agent. When ctx ends, Run returns soon, whatever
	// becomes of the command.
	//
	// No error does not mean that the command succeeded: a host can report
	// every command as successful, as Tailscale SSH does on macOS. What it
	// printed has to show that.
	Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error
	// String names the host for messages.
	String() string
	// Close ends the connection, if one is kept between calls of Run.
	Close() error
}

// SSH reaches a host with the system's ssh client, so ~/.ssh/config, keys,
// agents and Tailscale SSH all work as they do for the person running tend.
// One connection is shared by all commands of a run.
type SSH struct {
	// Destination is what ssh takes: "host", "user@host", or a config alias.
	Destination string
	// Options are extra arguments of ssh, such as "-p", "2222". ssh takes the
	// first value that it is given for an option, and these come before tend's
	// own ServerAliveInterval=15 and ServerAliveCountMax=8, so they win over
	// those. They come after BatchMode=yes and the options of the shared
	// connection (ControlMaster, ControlPath, ControlPersist), which they
	// cannot change.
	Options []string
	// Dir is where ssh runs, and so where a relative path in Options starts, or
	// in a config file that they name. It is the working directory if empty.
	Dir string

	controlDir string
}

// outputDelay is how long a killed client's output is still waited for: the
// process that keeps the shared connection can hold it open for as long as
// the command on the host runs.
const outputDelay = time.Second

// keepAlive makes ssh ask the host for a sign of life, which it answers also
// while a command prints nothing, and give up after 2 minutes and 20 seconds
// without one: when the network goes away without a word, nothing else ends a
// connection on which nothing is sent. A lost connection stops the run on the
// host too, so the limit leaves room for a busy host or a poor link. ssh takes
// the first value it is given: these come after Options.
var keepAlive = []string{"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=8"}

// ownGroup keeps a Ctrl-C in the terminal, which signals tend's whole process
// group, from a client. tend stops the agent through the client, which then
// brings its answer.
var ownGroup = &syscall.SysProcAttr{Setpgid: true}

// String implements Transport: it is Destination.
func (s *SSH) String() string { return s.Destination }

// socket is the control socket of the shared connection.
func (s *SSH) socket() string { return filepath.Join(s.controlDir, "s") }

func (s *SSH) args(extra ...string) ([]string, error) {
	if s.controlDir == "" {
		// A socket path has at most 104 bytes on macOS and 108 on Linux,
		// and macOS's TMPDIR alone takes about 50: the directory is in /tmp,
		// private to this run, so the socket needs no unique name.
		dir, err := os.MkdirTemp("/tmp", "tend-ssh-")
		if err != nil {
			return nil, err
		}
		s.controlDir = dir
	}
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + s.socket(),
		"-o", "ControlPersist=120",
	}
	args = append(args, s.Options...)
	args = append(args, keepAlive...)
	return append(args, extra...), nil
}

// Run implements Transport. The first call opens the connection that the
// later ones share. An error of ssh itself, as opposed to one of the command,
// wraps ErrUnreachable.
func (s *SSH) Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	// The host gives the command to the user's login shell.
	args, err := s.args(s.Destination, "--", "sh -c "+quote(command))
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "ssh", args...)
	if _, err := os.Stat(s.socket()); err == nil {
		cmd.SysProcAttr = ownGroup
	} else {
		cmd = connecting(ctx, args)
	}
	cmd.Dir = s.Dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.WaitDelay = outputDelay
	err = cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The command is done, and what ssh runs for the shared connection,
		// such as a ProxyCommand, holds its standard error.
		err = nil
	}
	// ssh exits 255 when it fails itself, as opposed to the command.
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == 255 {
		return fmt.Errorf("%w: ssh %s: %w", ErrUnreachable, s.Destination, err)
	}
	return err
}

// quote makes one word of s that every login shell reads as s, also fish and
// csh. fish reads a backslash between single quotes as sh does not, so none
// stays there.
func quote(s string) string {
	return "'" + strings.NewReplacer(`'`, `'\''`, `\`, `'\\'`).Replace(s) + "'"
}

// connecting is the ssh that opens the shared connection. What it runs for
// that, such as a jump host's ssh, can ask on the terminal, which only tend's
// own process group may read, and then carries the connection for the whole
// run. So it stays in that group, but a Ctrl-C in the terminal is ignored, by
// it and all it runs: when ctx ends, they are ended by name.
func connecting(ctx context.Context, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "sh", append([]string{"-c", `trap '' INT; exec ssh "$@"`, "ssh"}, args...)...)
	cmd.Cancel = func() error {
		out, _ := exec.Command("ps", "-A", "-o", "pid=,ppid=").Output()
		children := map[int][]int{}
		for line := range strings.Lines(string(out)) {
			var pid, parent int
			if n, _ := fmt.Sscan(line, &pid, &parent); n == 2 {
				children[parent] = append(children[parent], pid)
			}
		}
		// SIGTERM, at which an ssh that asks for a password turns the
		// terminal's echo on again.
		var end func(pid int)
		end = func(pid int) {
			for _, child := range children[pid] {
				end(child)
			}
			syscall.Kill(pid, syscall.SIGTERM)
		}
		end(cmd.Process.Pid)
		return nil
	}
	return cmd
}

// Close implements Transport: it ends the shared connection and removes the
// directory of its socket.
func (s *SSH) Close() error {
	if s.controlDir == "" {
		return nil
	}
	args, _ := s.args("-O", "exit", s.Destination)
	cmd := exec.Command("ssh", args...)
	cmd.Dir = s.Dir
	cmd.Run()
	return os.RemoveAll(s.controlDir)
}

// Docker reaches a running container with `docker exec`, as the user that
// the container runs commands as.
type Docker struct {
	// Container is the name or the ID of the container.
	Container string

	reached bool
}

// String implements Transport: "container <name>".
func (d *Docker) String() string { return "container " + d.Container }

// Run implements Transport. Its errors start with "docker exec: ", and none
// wraps ErrUnreachable.
func (d *Docker) Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	args := []string{"exec"}
	if stdin != nil {
		args = append(args, "-i")
	}
	args = append(args, d.Container, "sh", "-c", command)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.WaitDelay = outputDelay
	// Not the first: a docker that asks for something on the terminal, such as
	// a script that runs it with sudo, may do so only in tend's own group.
	if d.reached {
		cmd.SysProcAttr = ownGroup
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker exec: %w", err)
	}
	d.reached = true
	return nil
}

// Close implements Transport. There is nothing to close.
func (d *Docker) Close() error { return nil }
