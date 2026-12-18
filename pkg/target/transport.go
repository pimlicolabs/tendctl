package target

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// ErrUnreachable means the host could not be reached: the connection
// failed before the command ran.
var ErrUnreachable = errors.New("host unreachable")

// Transport runs shell commands on a remote host.
type Transport interface {
	// Run runs command with sh on the host as the login user.
	Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error
	// String names the host for messages.
	String() string
	Close() error
}

// SSH reaches a host with the system's ssh client, so ~/.ssh/config, keys,
// agents and Tailscale SSH all work as they do for the person running tend.
// One connection is shared by all commands of a run.
type SSH struct {
	// Destination is what ssh takes: "host", "user@host", or a config alias.
	Destination string
	// Options are extra ssh options, such as "-p", "2222".
	Options []string

	controlDir string
}

func (s *SSH) String() string { return s.Destination }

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
		"-o", "ControlPath=" + filepath.Join(s.controlDir, "s"),
		"-o", "ControlPersist=120",
	}
	args = append(args, s.Options...)
	return append(args, extra...), nil
}

func (s *SSH) Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	args, err := s.args(s.Destination, "--", command)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err = cmd.Run()
	// ssh exits 255 when it fails itself, as opposed to the command.
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == 255 {
		return fmt.Errorf("%w: ssh %s: %w", ErrUnreachable, s.Destination, err)
	}
	return err
}

func (s *SSH) Close() error {
	if s.controlDir == "" {
		return nil
	}
	args, _ := s.args("-O", "exit", s.Destination)
	exec.Command("ssh", args...).Run()
	return os.RemoveAll(s.controlDir)
}

// Docker reaches a running container with `docker exec`.
type Docker struct {
	Container string
}

func (d *Docker) String() string { return "container " + d.Container }

func (d *Docker) Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	args := []string{"exec"}
	if stdin != nil {
		args = append(args, "-i")
	}
	args = append(args, d.Container, "sh", "-c", command)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker exec: %w", err)
	}
	return nil
}

func (d *Docker) Close() error { return nil }
