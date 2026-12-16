package resources

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// UserSpec is a user account.
type UserSpec struct {
	Name   string `hcl:"name" json:"name" doc:"User name. A group of the same name is created with a new user."`
	System bool   `hcl:"system,optional" json:"system,omitempty" doc:"Create a system account. Only used when tend creates the user."`
	Home   string `hcl:"home,optional" json:"home,omitempty" doc:"Home directory. It is not created: manage it with a directory resource. Omit it to leave an existing user's home alone."`
	Shell  string `hcl:"shell,optional" json:"shell,omitempty" doc:"Login shell. Omit it to leave an existing user's shell alone."`
}

func (s *UserSpec) Normalize() error {
	if s.Name == "" || strings.ContainsAny(s.Name, ": /") {
		return fmt.Errorf("name %q must be a user name", s.Name)
	}
	if s.Home != "" {
		if err := checkPath(s.Home); err != nil {
			return fmt.Errorf("home: %w", err)
		}
	}
	if s.Shell != "" {
		if err := checkPath(s.Shell); err != nil {
			return fmt.Errorf("shell: %w", err)
		}
	}
	return nil
}

// userObserved holds the attributes the spec manages.
type userObserved struct {
	Home  string `json:"home,omitempty"`
	Shell string `json:"shell,omitempty"`
}

type userData struct {
	// Original holds an adopted user's managed attributes before tend
	// changed them.
	Original userObserved `json:"original"`
}

type userImpl struct{}

// User manages a user account.
var User = resource.Define[UserSpec, userObserved, userData]("user",
	"A user account. Removing a user tend created deletes the account, but not its files; removing an adopted user restores the attributes tend changed.",
	false, userImpl{})

func (userImpl) ID(s *UserSpec) string { return s.Name }

// passwd reads the user's /etc/passwd entry through NSS.
func passwd(c *resource.Ctx, name string) (home, shell string, exists bool, err error) {
	out, err := c.Exec("getent", "passwd", name)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 2 {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	f := strings.Split(strings.TrimSpace(out), ":")
	if len(f) != 7 {
		return "", "", false, fmt.Errorf("unexpected passwd entry for %s: %q", name, out)
	}
	return f[5], f[6], true, nil
}

func (userImpl) Read(c *resource.Ctx, s *UserSpec) (userObserved, bool, error) {
	home, shell, ok, err := passwd(c, s.Name)
	if err != nil || !ok {
		return userObserved{}, ok, err
	}
	return managedUser(s, home, shell), true, nil
}

// managedUser keeps the attributes the spec sets.
func managedUser(s *UserSpec, home, shell string) userObserved {
	var o userObserved
	if s.Home != "" {
		o.Home = home
	}
	if s.Shell != "" {
		o.Shell = shell
	}
	return o
}

func (userImpl) Desired(c *resource.Ctx, s *UserSpec) (userObserved, error) {
	return userObserved{Home: s.Home, Shell: s.Shell}, nil
}

func (userImpl) Create(c *resource.Ctx, s *UserSpec, existing *userObserved) (userData, error) {
	if existing != nil {
		return userData{Original: *existing}, usermod(c, s.Name, userObserved{Home: s.Home, Shell: s.Shell})
	}
	args := []string{"--user-group", "--no-create-home"}
	if s.System {
		args = append(args, "--system")
	}
	if s.Home != "" {
		args = append(args, "--home-dir", s.Home)
	}
	if s.Shell != "" {
		args = append(args, "--shell", s.Shell)
	}
	_, err := c.Exec("useradd", append(args, s.Name)...)
	return userData{}, err
}

func (userImpl) Update(c *resource.Ctx, s *UserSpec, _ userObserved, _ userData) error {
	return usermod(c, s.Name, userObserved{Home: s.Home, Shell: s.Shell})
}

// usermod sets the non-empty attributes of want.
func usermod(c *resource.Ctx, name string, want userObserved) error {
	var args []string
	if want.Home != "" {
		args = append(args, "--home", want.Home)
	}
	if want.Shell != "" {
		args = append(args, "--shell", want.Shell)
	}
	if len(args) == 0 {
		return nil
	}
	_, err := c.Exec("usermod", append(args, name)...)
	return err
}

func (userImpl) Delete(c *resource.Ctx, s *UserSpec, own state.Ownership, d userData) error {
	if own == state.Adopted {
		return usermod(c, s.Name, d.Original)
	}
	_, err := c.Exec("userdel", s.Name)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 6 {
		return nil // already gone
	}
	return err
}
