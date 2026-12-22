package resources

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/nss"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// ExecSpec is a command that brings the host into a state tend cannot
// describe with other resources, such as running an installer.
type ExecSpec struct {
	Command      string            `hcl:"command" json:"command" doc:"Shell command, run with sh -c."`
	Creates      string            `hcl:"creates,optional" json:"creates,omitempty" doc:"The command has run when this path exists. A leading ~/ is the user's home. Set creates or unless."`
	Unless       string            `hcl:"unless,optional" json:"unless,omitempty" doc:"The command has run when this shell command exits 0. Set creates or unless."`
	Undo         string            `hcl:"undo,optional" json:"undo,omitempty" doc:"Shell command that undoes the command, run when the resource is removed, whatever creates or unless says then: write it to succeed when nothing is left to undo, as rm -f does. Set undo or irreversible = true."`
	Irreversible bool              `hcl:"irreversible,optional" json:"irreversible,omitempty" doc:"The command cannot be undone: removing the resource leaves the host as it is."`
	User         string            `hcl:"user,optional" json:"user,omitempty" doc:"Run as this user, in their home directory. Default \"root\"."`
	Env          map[string]string `hcl:"env,optional" json:"env,omitempty" doc:"Extra environment variables."`
}

func (s *ExecSpec) Normalize() error {
	if strings.TrimSpace(s.Command) == "" {
		return errors.New("command must not be empty")
	}
	if (s.Creates == "") == (s.Unless == "") {
		return errors.New("set exactly one of creates or unless, so tend can tell whether the command has run")
	}
	if (s.Undo == "") == !s.Irreversible {
		return errors.New("set undo, or irreversible = true when the command cannot be undone")
	}
	if s.User == "" {
		s.User = "root"
	}
	return checkAccountName("user", s.User)
}

// execObserved is empty: the resource exists when its guard says the
// command has run.
type execObserved struct{}

type execImpl struct{}

// Exec runs a command once, guarded by creates or unless.
var Exec = resource.Define[ExecSpec, execObserved, struct{}]("exec",
	"A command that runs once: when its creates path is missing or its unless command fails. Changing the command does not run it again; list resources in triggers to run it when they change. Removing it runs undo, or leaves the host as it is with irreversible = true.",
	false, execImpl{})

func (execImpl) ID(s *ExecSpec) string {
	if s.Creates != "" {
		return "creates " + s.Creates
	}
	return "unless " + s.Unless
}

// Setting: what cannot be undone cannot be deleted.
func (execImpl) Setting(c *resource.Ctx, s *ExecSpec) bool { return s.Irreversible }

func (execImpl) Read(c *resource.Ctx, s *ExecSpec) (execObserved, bool, error) {
	if s.Creates != "" {
		path, err := expandHome(s.Creates, s.User)
		if resource.UserMissing(err) {
			return execObserved{}, false, nil
		}
		if err != nil {
			return execObserved{}, false, err
		}
		_, err = os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return execObserved{}, false, nil
		}
		return execObserved{}, err == nil, err
	}
	_, err := c.Run(shell(s, s.Unless))
	var exit *exec.ExitError
	if errors.As(err, &exit) || resource.UserMissing(err) {
		return execObserved{}, false, nil
	}
	return execObserved{}, err == nil, err
}

func (execImpl) Desired(c *resource.Ctx, s *ExecSpec) (execObserved, error) {
	return execObserved{}, nil
}

func (execImpl) Create(c *resource.Ctx, s *ExecSpec, existing *execObserved) (struct{}, error) {
	if existing != nil {
		return struct{}{}, nil // done before tend managed it
	}
	_, err := c.Run(shell(s, s.Command))
	return struct{}{}, err
}

func (execImpl) Update(c *resource.Ctx, s *ExecSpec, _ execObserved, _ struct{}) error { return nil }

func (execImpl) Delete(c *resource.Ctx, s *ExecSpec, _ struct{}) error {
	if s.Irreversible {
		return nil
	}
	_, err := c.Run(shell(s, s.Undo))
	if resource.UserMissing(err) {
		// As in Read, nothing of a user who is gone exists.
		c.Logf("undo not run: user %s does not exist", s.User)
		return nil
	}
	return err
}

func (execImpl) Trigger(c *resource.Ctx, s *ExecSpec) error {
	_, err := c.Run(shell(s, s.Command))
	return err
}

func shell(s *ExecSpec, command string) resource.Command {
	cmd := resource.Command{Name: "sh", Args: []string{"-c", command}}
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cmd.Env = append(cmd.Env, k+"="+s.Env[k])
	}
	cmd.User = s.User
	return cmd
}

// expandHome replaces a leading ~/ with the user's home directory.
func expandHome(p, name string) (string, error) {
	if !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	u, err := nss.Lookup(name)
	if err != nil {
		return "", fmt.Errorf("creates: %w", err)
	}
	return filepath.Join(u.HomeDir, p[2:]), nil
}
