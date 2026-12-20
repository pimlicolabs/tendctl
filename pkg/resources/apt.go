package resources

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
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

// aptLockWait is how long apt, dpkg and debconf tools wait for other runs,
// such as unattended upgrades, to release their locks.
const aptLockWait = 10 * time.Minute

// aptRun runs an apt, dpkg or debconf tool with DEBIAN_FRONTEND=noninteractive,
// through retryBusy for aptLockWait, again while aptLocked finds another
// process's lock in its output. cmd builds the command for the seconds
// left, which apt-get takes as DPkg::Lock::Timeout. It sets no locale: the
// agent runs every command in the C locale, which keeps the lock lines in
// English.
func aptRun(c *resource.Ctx, cmd func(waitSeconds int) resource.Command) (string, error) {
	return retryBusy(c, aptLockWait, func(left time.Duration) (string, error) {
		run := cmd(int(left.Seconds()))
		run.Env = append(slices.Clip(run.Env), "DEBIAN_FRONTEND=noninteractive")
		return c.Run(run)
	}, aptLocked)
}

// aptGet runs apt-get with args through aptRun. apt-get waits for dpkg's
// locks itself (DPkg::Lock::Timeout) but tries the package-list and archive
// locks only once, so it fails while another apt-get holds them: on a new
// machine, apt-daily's update and download of upgrades. aptRun runs it
// again until they are free, within the same wait.
func aptGet(c *resource.Ctx, args ...string) (string, error) {
	return aptRun(c, func(wait int) resource.Command {
		return resource.Command{
			Name: "apt-get",
			Args: append([]string{"-o", fmt.Sprintf("DPkg::Lock::Timeout=%d", wait)}, args...),
		}
	})
}

// aptLocked returns the line of out that says another process holds a lock
// the tool needs, trimmed, or "":
//   - apt's "E: Could not get lock ...", without "E: ";
//   - dpkg's "dpkg: error: dpkg frontend lock was locked by ..." (or
//     "database lock"), which apt-mark passes on from dpkg --set-selections;
//   - debconf's "debconf: DbDriver "config": ... is locked by another
//     process: ...", for its config, passwords or templates database.
func aptLocked(out string) string {
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "E: Could not get lock "):
			return strings.TrimPrefix(line, "E: ")
		case strings.HasPrefix(line, "dpkg: error: dpkg ") && strings.Contains(line, " lock was locked by "):
			return line
		case strings.HasPrefix(line, "debconf: DbDriver ") && strings.Contains(line, " is locked by another process"):
			return line
		}
	}
	return ""
}

func (aptImpl) Read(c *resource.Ctx, s *AptPackageSpec) (aptObserved, bool, error) {
	if err := requireFamily("apt_package", "debian"); err != nil {
		return aptObserved{}, false, err
	}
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
	_, err := aptGet(c, "install", "-y", "-q", "--allow-downgrades", pkg)
	return err
}

// aptUpdate refreshes the package lists: once per run before the first
// install, or again when force is set because a repository changed.
func aptUpdate(c *resource.Ctx, force bool) error {
	update := func() error {
		c.Logf("apt-get update")
		_, err := aptGet(c, "update", "-q")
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
	_, err := aptGet(c, "remove", "-y", "-q", s.Name)
	return err
}
