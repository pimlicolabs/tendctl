package resources

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/pimlicolabs/tend/pkg/resource"
	"github.com/pimlicolabs/tend/pkg/state"
)

// AptPackageSpec is an installed Debian package.
type AptPackageSpec struct {
	Name string `hcl:"name" json:"name" doc:"Package name, as apt-get install takes it."`
}

func (s *AptPackageSpec) Normalize() error {
	if s.Name == "" || strings.ContainsAny(s.Name, " =/") {
		return fmt.Errorf("name %q must be a plain package name", s.Name)
	}
	return nil
}

// aptObserved is empty: only whether the package is installed matters, not
// its version, which unattended upgrades change.
type aptObserved struct{}

type aptImpl struct{}

// AptPackage manages an apt package.
var AptPackage = resource.Define[AptPackageSpec, aptObserved, struct{}]("apt_package",
	"An installed apt package. Removing it uninstalls the package only if tend installed it.",
	false, aptImpl{})

func (aptImpl) ID(s *AptPackageSpec) string { return s.Name }

// aptEnv makes apt non-interactive and wait for other apt runs, such as
// unattended upgrades, instead of failing.
var aptEnv = []string{"DEBIAN_FRONTEND=noninteractive"}

var aptLock = []string{"-o", "DPkg::Lock::Timeout=600"}

func (aptImpl) Read(c *resource.Ctx, s *AptPackageSpec) (aptObserved, bool, error) {
	out, err := c.Exec("dpkg-query", "-W", "-f=${db:Status-Abbrev}", s.Name)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return aptObserved{}, false, nil // unknown to dpkg
	}
	if err != nil {
		return aptObserved{}, false, err
	}
	return aptObserved{}, strings.HasPrefix(out, "ii"), nil
}

func (aptImpl) Desired(c *resource.Ctx, s *AptPackageSpec) aptObserved { return aptObserved{} }

func (aptImpl) Create(c *resource.Ctx, s *AptPackageSpec, existing *aptObserved) (struct{}, error) {
	if existing != nil {
		return struct{}{}, nil
	}
	// The package lists are refreshed once per run, before the first
	// install.
	err := c.Once("apt-get update", func() error {
		c.Logf("apt-get update")
		_, err := c.Run(resource.Command{Name: "apt-get", Args: append(aptLock, "update", "-q"), Env: aptEnv})
		return err
	})
	if err != nil {
		return struct{}{}, err
	}
	c.Logf("apt-get install %s", s.Name)
	_, err = c.Run(resource.Command{Name: "apt-get", Args: append(aptLock, "install", "-y", "-q", s.Name), Env: aptEnv})
	return struct{}{}, err
}

func (aptImpl) Update(c *resource.Ctx, s *AptPackageSpec, _ aptObserved, _ struct{}) error {
	return nil
}

func (aptImpl) Delete(c *resource.Ctx, s *AptPackageSpec, own state.Ownership, _ struct{}) error {
	if own == state.Adopted {
		return nil
	}
	_, err := c.Run(resource.Command{Name: "apt-get", Args: append(aptLock, "remove", "-y", "-q", s.Name), Env: aptEnv})
	return err
}
