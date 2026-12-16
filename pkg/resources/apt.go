package resources

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// AptPackageSpec is an installed Debian package.
type AptPackageSpec struct {
	Name    string `hcl:"name" json:"name" doc:"Package name, as dpkg knows it."`
	Version string `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, as dpkg writes it. Omit it to accept any version, so upgrades are not drift."`
	Deb     string `hcl:"deb,optional" json:"deb,omitempty" doc:"Install from this local .deb file, such as a download resource's path, instead of from a repository. Set version to the file's version, so that a new file is installed."`
}

func (s *AptPackageSpec) Normalize() error {
	if s.Name == "" || strings.ContainsAny(s.Name, " =/") {
		return fmt.Errorf("name %q must be a plain package name", s.Name)
	}
	if s.Deb != "" {
		if err := checkPath(s.Deb); err != nil {
			return fmt.Errorf("deb: %w", err)
		}
	}
	return nil
}

// aptObserved holds the installed version only when the spec pins one:
// otherwise only whether the package is installed matters, and unattended
// upgrades changing the version are not drift.
type aptObserved struct {
	Version string `json:"version,omitempty"`
}

type aptImpl struct{}

// AptPackage manages an apt package.
var AptPackage = resource.Define[AptPackageSpec, aptObserved, struct{}]("apt_package",
	"An installed apt package, from a repository or a local .deb file. Removing it uninstalls the package only if tend installed it.",
	false, aptImpl{})

func (aptImpl) ID(s *AptPackageSpec) string { return s.Name }

// aptEnv makes apt non-interactive.
var aptEnv = []string{"DEBIAN_FRONTEND=noninteractive"}

// aptLock makes apt wait for other apt runs, such as unattended upgrades,
// instead of failing.
var aptLock = []string{"-o", "DPkg::Lock::Timeout=600"}

func (aptImpl) Read(c *resource.Ctx, s *AptPackageSpec) (aptObserved, bool, error) {
	out, err := c.Exec("dpkg-query", "-W", "-f=${db:Status-Abbrev} ${Version}", s.Name)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return aptObserved{}, false, nil // unknown to dpkg
	}
	if err != nil {
		return aptObserved{}, false, err
	}
	status, version, _ := strings.Cut(out, " ")
	if !strings.HasPrefix(status, "ii") {
		return aptObserved{}, false, nil
	}
	var o aptObserved
	if s.Version != "" {
		o.Version = strings.TrimSpace(version)
	}
	return o, true, nil
}

func (aptImpl) Desired(c *resource.Ctx, s *AptPackageSpec) (aptObserved, error) {
	return aptObserved{Version: s.Version}, nil
}

func (aptImpl) Create(c *resource.Ctx, s *AptPackageSpec, existing *aptObserved) (struct{}, error) {
	if existing != nil && existing.Version == s.Version {
		return struct{}{}, nil
	}
	return struct{}{}, aptInstall(c, s)
}

func (aptImpl) Update(c *resource.Ctx, s *AptPackageSpec, _ aptObserved, _ struct{}) error {
	return aptInstall(c, s)
}

func aptInstall(c *resource.Ctx, s *AptPackageSpec) error {
	if err := aptUpdate(c, false); err != nil {
		return err
	}
	pkg := s.Name
	switch {
	case s.Deb != "":
		pkg = s.Deb
	case s.Version != "":
		pkg += "=" + s.Version
	}
	c.Logf("apt-get install %s", pkg)
	_, err := c.Run(resource.Command{Name: "apt-get", Args: append(aptLock, "install", "-y", "-q", "--allow-downgrades", pkg), Env: aptEnv})
	return err
}

// aptUpdate refreshes the package lists: once per run before the first
// install, or again when force is set because a repository changed.
func aptUpdate(c *resource.Ctx, force bool) error {
	update := func() error {
		c.Logf("apt-get update")
		_, err := c.Run(resource.Command{Name: "apt-get", Args: append(aptLock, "update", "-q"), Env: aptEnv})
		return err
	}
	ran := false
	err := c.Once("apt-get update", func() error {
		ran = true
		return update()
	})
	if err == nil && force && !ran {
		err = update()
	}
	return err
}

func (aptImpl) Delete(c *resource.Ctx, s *AptPackageSpec, own state.Ownership, _ struct{}) error {
	if own == state.Adopted {
		return nil
	}
	_, err := c.Run(resource.Command{Name: "apt-get", Args: append(aptLock, "remove", "-y", "-q", s.Name), Env: aptEnv})
	return err
}
