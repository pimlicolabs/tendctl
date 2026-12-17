package resources

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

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

// aptLockWait is how long apt-get waits for other apt runs, such as
// unattended upgrades, to release apt's locks.
const aptLockWait = 10 * time.Minute

// aptGet runs apt-get non-interactively, waiting for other apt runs. apt
// waits for the dpkg locks itself (DPkg::Lock::Timeout) but tries the
// package-list and archive locks only once, so it fails while another apt-get
// holds them: on a new machine, apt-daily's update and download of upgrades.
// aptGet runs it again until the locks are free, within the same wait.
func aptGet(c *resource.Ctx, args ...string) error {
	deadline := time.Now().Add(aptLockWait)
	logged := ""
	for {
		wait := max(int(time.Until(deadline).Seconds()), 1)
		out, err := c.Run(resource.Command{
			Name: "apt-get",
			Args: append([]string{"-o", fmt.Sprintf("DPkg::Lock::Timeout=%d", wait)}, args...),
			// LC_ALL=C keeps the lock error in English, as aptLocked reads it.
			Env: []string{"DEBIAN_FRONTEND=noninteractive", "LC_ALL=C"},
		})
		locked := aptLocked(out)
		if err == nil || locked == "" || time.Now().After(deadline) {
			return err
		}
		if locked != logged {
			c.Logf("waiting: %s", locked)
			logged = locked
		}
		select {
		case <-c.Done():
			return err
		case <-time.After(5 * time.Second):
		}
	}
}

// aptLocked returns apt-get's error line saying another process holds one of
// its locks, or "" if its output has none.
func aptLocked(out string) string {
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "E: Could not get lock ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "E: "))
		}
	}
	return ""
}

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
	return aptGet(c, "install", "-y", "-q", "--allow-downgrades", pkg)
}

// aptUpdate refreshes the package lists: once per run before the first
// install, or again when force is set because a repository changed.
func aptUpdate(c *resource.Ctx, force bool) error {
	update := func() error {
		c.Logf("apt-get update")
		return aptGet(c, "update", "-q")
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
	return aptGet(c, "remove", "-y", "-q", s.Name)
}
