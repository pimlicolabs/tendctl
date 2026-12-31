package resources

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// AptPackageSpec is a Debian package, installed, held or kept absent.
type AptPackageSpec struct {
	Name    string `hcl:"name" json:"name" plural:"names,deb" doc:"Package name, as dpkg knows it, such as \"nginx\", or \"libc6:i386\" for another architecture's."`
	Version string `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, as dpkg writes it. Omit it to accept any version, so upgrades are not drift."`
	Deb     string `hcl:"deb,optional" json:"deb,omitempty" doc:"Install from this local .deb file, such as a download resource's path, instead of from a repository. Set version to the file's version, so that a new file is installed."`
	Hold    bool   `hcl:"hold,optional" json:"hold,omitempty" doc:"Keep the package on hold (apt-mark hold): apt, unattended upgrades included, does not upgrade, downgrade or remove it. tend lifts the hold only to install a changed version. Default false, which releases a hold made by hand."`
	Absent  bool   `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure the package is not installed: remove it (apt-get remove, keeping its configuration files), and again if it comes back. Packages that depend on it go with it when the config keeps them absent too; while any other installed package depends on it, it fails, removing nothing. A name without an architecture stands for every architecture: to keep only one off, qualify the name, such as \"libc6:amd64\". Removing the resource leaves it uninstalled. Excludes version, deb and hold."`
}

// debName is Debian Policy's rule for a package name (5.6.1), with dpkg's
// ":<arch>" qualifier. It lets no glob, apt pattern ("?", "~") or regular
// expression anchor ("^", "$") through. Its "." and "+", which apt also
// reads as a regular expression in a name no package has, and a trailing
// "+" or "-", apt-get's install and remove modifiers, reach apt only in a
// name it reads as it is (aptPatternOnly, aptTarget).
var debName = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+(:[a-z0-9][a-z0-9-]*)?$`)

// archPattern reports whether a qualifier is no single architecture: "all"
// and "native", which apt takes for the host's, or an architecture
// wildcard such as "any", "linux-any" or "any-amd64", which apt matches
// against the package's. dpkg-query matches none of them as apt does.
func archPattern(arch string) bool {
	return arch == "all" || arch == "native" || slices.Contains(strings.Split(arch, "-"), "any")
}

func (s *AptPackageSpec) Normalize() error {
	if !debName.MatchString(s.Name) {
		return fmt.Errorf(`name %q must be a package name as dpkg knows it, such as "nginx" or "libc6:i386": lowercase letters, digits, "+", "-" and ".", with no patterns`, s.Name)
	}
	if _, arch, ok := strings.Cut(s.Name, ":"); ok && archPattern(arch) {
		return fmt.Errorf(`name %q must be qualified with one architecture, such as "libc6:i386", not %q: leave the qualifier out for the host's`, s.Name, arch)
	}
	if s.Deb != "" {
		if err := checkPath(s.Deb); err != nil {
			return fmt.Errorf("deb: %w", err)
		}
	}
	if s.Absent && (s.Version != "" || s.Deb != "" || s.Hold) {
		return errors.New("absent excludes version, deb and hold")
	}
	return nil
}

// aptObserved holds the installed version only when the spec pins one:
// otherwise only whether the package is installed matters, and unattended
// upgrades changing the version are not drift. Hold is always observed,
// so a hold made by hand is drift. With absent, only Absent: whether no
// architecture of the package is on the host, not even in part.
type aptObserved struct {
	Version string `json:"version,omitempty"`
	Hold    bool   `json:"hold"`
	Absent  bool   `json:"absent,omitempty"`
}

type aptImpl struct{}

// AptPackage manages an apt package.
var AptPackage = resource.Define[AptPackageSpec, aptObserved, struct{}]("apt_package",
	"An apt package on the Debian family, installed from a repository or a local .deb file, held or not, or with absent kept off the host. A package that is there already is marked as installed by hand (apt-mark manual), so that apt autoremove leaves it, and keeps that mark when tend forgets it. Removing it uninstalls the package, held or not, and leaves configuration files and the dependencies it brought. The packages that depend on it go too, and the plan lists them; when one of them was installed by hand, the plan fails until the config forgets this package or keeps that one absent. The package stays when one that depends on it is an apt_package in the config or forgotten in the same apply, or is on hold; with absent, it stays uninstalled.",
	false, aptImpl{})

// ID is the name without a qualifier of the host's architecture, which
// names the same package: "hello:amd64" is "hello" on an amd64 host.
func (aptImpl) ID(s *AptPackageSpec) string {
	return strings.TrimSuffix(s.Name, ":"+runtime.GOARCH)
}

// Setting: absent keeps a package off the host, so there is nothing to
// delete.
func (aptImpl) Setting(_ *resource.Ctx, s *AptPackageSpec) bool { return s.Absent }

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
	return aptGetUnits(c, 1, args...)
}

// aptGetUnits is aptGet for a command that does units things in one
// (resource.Command.Units).
func aptGetUnits(c *resource.Ctx, units int, args ...string) (string, error) {
	return aptRun(c, func(wait int) resource.Command {
		return resource.Command{
			Name:  "apt-get",
			Args:  append([]string{"-o", fmt.Sprintf("DPkg::Lock::Timeout=%d", wait), "-o", aptPatternOnly}, args...),
			Units: units,
		}
	})
}

// aptPatternOnly makes apt-get, apt-mark and apt-cache read a name that no
// package has as a regular expression only when it starts with "^" or ends
// with "$", which no package name does. Without it, a name with "." or "+"
// that no package has, such as "hell.o", is a regular expression, and apt
// acts on every package whose name it matches. Their glob fallback stays,
// but a name without "*", "?" or "[" matches only itself.
const aptPatternOnly = "APT::Cmd::Pattern-Only=true"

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
	lines, err := dpkgQuery(c, s.Name)
	if err != nil {
		return aptObserved{}, false, err
	}
	if s.Absent {
		// The resource is the absence: it always exists.
		return aptObserved{Absent: !anyPresent(lines)}, true, nil
	}
	// Installed in no architecture: whichever apt takes the name for is not
	// installed, and apt need not be asked.
	if !anyInstalled(lines) {
		return aptObserved{}, false, nil
	}
	p, err := aptResolve(c, s.Name, lines)
	if err != nil {
		return aptObserved{}, false, err
	}
	if !p.installed() {
		return aptObserved{}, false, nil
	}
	o := aptObserved{Hold: p.held()}
	if s.Version != "" {
		o.Version = p.Version
	}
	return o, true, nil
}

func (aptImpl) Desired(c *resource.Ctx, s *AptPackageSpec) (aptObserved, error) {
	if s.Absent {
		return aptObserved{Absent: true}, nil
	}
	return aptObserved{Version: s.Version, Hold: s.Hold}, nil
}

func (aptImpl) Create(c *resource.Ctx, s *AptPackageSpec, existing *aptObserved) (struct{}, error) {
	var none struct{}
	if s.Absent {
		return none, aptKeepOff(c, s)
	}
	b := aptBatchOf(c, s.Name)
	err := aptConverge(c, s, existing)
	switch {
	case b.failed:
		// Installed by itself, a package can bring a later one of its batch.
		// All are marked now: when the apply ends before the turn of that one,
		// the engine records it without its Create.
		return none, errors.Join(err, aptKeep(c, b.names...))
	case err != nil || existing == nil || len(b.names) > 0:
		return none, err // an apt-get install that named it installed it
	}
	// Adopted, or brought in by an earlier resource of this apply. An apt-get
	// install that changes its version leaves its mark.
	return none, aptKeep(c, s.Name)
}

func (aptImpl) Update(c *resource.Ctx, s *AptPackageSpec, current aptObserved, _ struct{}) error {
	if s.Absent {
		return aptKeepOff(c, s)
	}
	return aptConverge(c, s, &current)
}

// CreateBatch installs packages with one apt-get install: those from a
// repository, at a version or not, up to the first that needs steps of its
// own. That is one from a .deb file, one that is on hold though not installed,
// one that is there by now, or one apt does not know, whose own Create says
// so. A hold the config wants is made by the package's Create, after this.
func (aptImpl) CreateBatch(c *resource.Ctx, specs []*AptPackageSpec) (int, error) {
	if specs[0].Deb != "" {
		return 0, nil
	}
	if err := aptUpdate(c, false); err != nil {
		return 0, err
	}
	var names, pkgs []string
	for _, s := range specs {
		if s.Deb != "" {
			break
		}
		p, err := aptLookup(c, s.Name)
		if err != nil {
			return 0, err
		}
		if p.Target == "" || p.held() || p.installed() {
			break
		}
		names, pkgs = append(names, s.Name), append(pkgs, aptVersioned(s, p.Target))
	}
	if len(pkgs) < 2 {
		return 0, nil
	}
	// A look-up that ended well as the run was stopped does not start this.
	if err := c.Err(); err != nil {
		return 0, err
	}
	err := aptInstallPkgs(c, pkgs...)
	batches := aptBatches(c)
	*batches = append(*batches, aptBatch{names, err != nil})
	if err != nil {
		if c.Err() == nil {
			c.Logf("going on with one package at a time: %v", err)
		}
		// When one cannot be unpacked, dpkg leaves the others unpacked but not
		// configured, and apt-get then refuses each of them while a dependency
		// of any is missing. This fails for the broken ones only.
		if broken, berr := aptBroken(c); berr == nil && len(broken) > 0 {
			c.Logf("dpkg --configure --pending")
			aptRun(c, func(int) resource.Command {
				return resource.Command{Name: "dpkg", Args: []string{"--force-confdef", "--force-confold", "--configure", "--pending"}, Units: len(pkgs)}
			})
		}
	}
	return len(pkgs), err
}

// aptBatch is an apt-get install of several packages, for the Create of each,
// which comes after it.
type aptBatch struct {
	names  []string // as the config has them, in order
	failed bool
}

// aptBatches lists the batches of this run.
func aptBatches(c *resource.Ctx) *[]aptBatch {
	return resource.RunValue[[]aptBatch](c, "apt_package batches")
}

// aptBatchOf returns the batch the package was in, or a zero one.
func aptBatchOf(c *resource.Ctx, name string) aptBatch {
	for _, b := range *aptBatches(c) {
		if slices.Contains(b.names, name) {
			return b
		}
	}
	return aptBatch{}
}

// aptBroken returns the names of the packages on the host that are not fully
// installed: unpacked, or with a script that failed.
func aptBroken(c *resource.Ctx) ([]string, error) {
	out, err := c.Exec("dpkg-query", "-W", "-f="+dpkgFormat)
	if err != nil {
		return nil, err
	}
	var broken []string
	for _, l := range dpkgLines(out) {
		if l.present() && !l.installed() {
			broken = append(broken, debBase(l.Package))
		}
	}
	return broken, nil
}

// aptBrought reports whether any of the packages named is one that installing
// target can bring: what it depends on or recommends, directly or not.
func aptBrought(c *resource.Ctx, target string, names []string) (bool, error) {
	out, err := c.Exec("apt-cache", "-o", aptPatternOnly, "depends", "--recurse",
		"--no-suggests", "--no-conflicts", "--no-breaks", "--no-replaces", "--no-enhances", target)
	if err != nil {
		return false, err
	}
	for line := range strings.Lines(out) {
		// Each package it gets to is a line of its own, its relations are
		// indented below it.
		if !strings.HasPrefix(line, " ") && slices.Contains(names, debBase(strings.TrimSpace(line))) {
			return true, nil
		}
	}
	return false, nil
}

// aptOthers reports whether s's package is as it should be after b, its batch,
// failed, so that the failure is for another package's Create to report. It
// is this one's when it brought what is broken, as a package it recommends,
// and the last one's when nothing says whose it is.
func aptOthers(c *resource.Ctx, s *AptPackageSpec, target string, b aptBatch) bool {
	if !b.failed || s.Name == b.names[len(b.names)-1] || c.Err() != nil {
		return false
	}
	p, err := aptLookup(c, s.Name)
	if err != nil || !p.installed() || s.Version != "" && p.Version != s.Version {
		return false
	}
	broken, err := aptBroken(c)
	if err != nil {
		return false
	}
	brought, err := aptBrought(c, target, broken)
	return err == nil && !brought
}

// aptConverge installs and holds or releases the package as s says, from
// cur, what Read showed (nil when the package is not installed).
//
// After a batch that failed, apt-get install fails for any package while one
// that another brought is broken, since dpkg tries that one again each time:
// the failure is left to the package it is about (aptOthers).
func aptConverge(c *resource.Ctx, s *AptPackageSpec, cur *aptObserved) error {
	b := aptBatchOf(c, s.Name)
	if len(b.names) > 0 && !b.failed && s.Name != b.names[0] {
		// The first one's log has the command.
		c.Logf("installed together with %s", b.names[0])
	}
	if _, install, _ := aptSteps(s, cur, false); install {
		// Before the name is looked up, so that it is taken for the
		// package apt-get install will find.
		if err := aptUpdate(c, false); err != nil {
			return err
		}
	}
	p, err := aptLookup(c, s.Name)
	if err != nil {
		return err
	}
	unhold, install, mark := aptSteps(s, cur, p.held())
	if b.failed && !install {
		if aptOthers(c, s, p.Target, b) {
			c.Logf("installed by the apt-get install that failed")
		} else if err := aptInstallPkgs(c, aptVersioned(s, p.Target)); err != nil {
			return fmt.Errorf("%s is installed, but another package is broken: %w", s.Name, err)
		}
	}
	if unhold {
		if err := aptMark(c, "unhold", p.Target); err != nil {
			return err
		}
	}
	if install {
		err := aptInstall(c, s, p.Target)
		if err != nil && aptOthers(c, s, p.Target, b) {
			c.Logf("installed, though apt-get failed: another package is broken")
			err = nil
		}
		if err != nil {
			if unhold {
				// A failed install must not leave a held package open to
				// upgrades.
				err = errors.Join(err, aptMark(c, "hold", p.Target))
			}
			return err
		}
		if s.Deb != "" {
			// The file can bring a package apt did not know.
			if p, err = aptLookup(c, s.Name); err != nil {
				return err
			}
		}
	}
	if mark == "" {
		return nil
	}
	if p.Target == "" {
		return errNoPackage(s.Name)
	}
	return aptMark(c, mark, p.Target)
}

// errNoPackage is the error for a name that is no package dpkg or the
// package lists know.
func errNoPackage(name string) error {
	return fmt.Errorf("unable to locate package %s: no package of that name is installed or in the package lists", name)
}

// aptSteps decides how to converge the package to s, from cur, what Read
// showed (nil when not installed), with attributes the lifecycle ignores
// settled at their desired values, and held, whether dpkg has it on hold.
//   - install: it is not installed, or the pinned version differs.
//   - unholdFirst: apt-get refuses to install, upgrade or downgrade a held
//     package, also one held while not installed.
//   - mark: "hold" or "unhold" when the hold, after apt-get install reset
//     it to none, is not as wanted; "" otherwise. A hold the lifecycle
//     ignores (cur.Hold settled away from held) is wanted as it is, so
//     tend puts back a hold it lifted to install.
func aptSteps(s *AptPackageSpec, cur *aptObserved, held bool) (unholdFirst, install bool, mark string) {
	install = cur == nil || (s.Version != "" && cur.Version != s.Version)
	unholdFirst = install && held
	want := s.Hold
	if cur != nil && cur.Hold != held {
		want = held
	}
	if after := held && !install; after != want {
		mark = markVerb(want)
	}
	return unholdFirst, install, mark
}

// aptInstall installs s's .deb file, or target, the package apt takes the
// name for ("" when it knows none), at s's version.
func aptInstall(c *resource.Ctx, s *AptPackageSpec, target string) error {
	switch {
	case s.Deb != "":
		return aptInstallPkgs(c, s.Deb)
	case target == "":
		return errNoPackage(s.Name)
	}
	return aptInstallPkgs(c, aptVersioned(s, target))
}

// aptVersioned is target as apt-get install takes it at s's version.
func aptVersioned(s *AptPackageSpec, target string) string {
	if s.Version != "" {
		return target + "=" + s.Version
	}
	return target
}

// aptInstallPkgs installs pkgs, packages or .deb files, in one transaction.
// The package lists are up to date (aptUpdate). dpkg asks what to do with a
// configuration file someone changed that the new version changes too, and
// with no terminal to answer it fails, leaving the package unpacked but not
// configured: tend has it keep the changed file (--force-confold), and take
// the new version's for a file nobody changed (--force-confdef), as Ansible's
// and pyinfra's apt do.
func aptInstallPkgs(c *resource.Ctx, pkgs ...string) error {
	c.Logf("apt-get install %s", strings.Join(pkgs, " "))
	_, err := aptGetUnits(c, len(pkgs), append([]string{"install", "-y", "-q", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold", "--allow-downgrades"}, pkgs...)...)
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

// aptMark logs and runs apt-mark verb on names through aptRun: apt-mark
// ignores DPkg::Lock::Timeout, and its dpkg --set-selections fails at once
// while another apt or dpkg holds dpkg's locks.
func aptMark(c *resource.Ctx, verb string, names ...string) error {
	c.Logf("apt-mark %s %s", verb, strings.Join(names, " "))
	_, err := aptRun(c, func(int) resource.Command {
		return resource.Command{Name: "apt-mark", Args: append([]string{"-o", aptPatternOnly, verb}, names...)}
	})
	return err
}

// aptKeep marks those of the packages named, which apt knows, that it has as
// installed automatically as installed by hand, so that autoremove leaves them
// when nothing needs them any more. It passes over one that is not installed.
func aptKeep(c *resource.Ctx, names ...string) error {
	out, err := c.Output(resource.Command{Name: "apt-mark", Args: append([]string{"-o", aptPatternOnly, "showauto"}, names...)})
	if err != nil {
		return err
	}
	auto := strings.Fields(out)
	if len(auto) == 0 {
		return nil
	}
	return dpkgLocked(c, func() error { return aptMark(c, "manual", aptTargets(auto)...) })
}

// dpkgLock is dpkg's frontend lock, an fcntl write lock: apt-get has it from
// before it reads what is on the host until it is done. A var so tests can point
// it elsewhere.
var dpkgLock = "/var/lib/dpkg/lock-frontend"

// dpkgLocked runs fn while it holds dpkg's frontend lock, for which it waits
// through retryBusy. apt-mark manual takes no lock itself, and an apt-get that is
// running, such as one that still downloads, later writes the marks that it read
// at its start over the new one. fn runs nothing that takes the lock itself, as
// apt-get and apt-mark hold do.
func dpkgLocked(c *resource.Ctx, fn func() error) error {
	lock, err := os.OpenFile(dpkgLock, os.O_RDWR|os.O_CREATE, 0o640)
	if err != nil {
		return err
	}
	defer lock.Close()
	held := ""
	if _, err := retryBusy(c, aptLockWait, func(time.Duration) (string, error) {
		held = ""
		err := syscall.FcntlFlock(lock.Fd(), syscall.F_SETLK, &syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart})
		switch {
		case errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EACCES):
			pid, _, _ := fcntlWriter(dpkgLock)
			held = "dpkg's frontend lock is held by " + processName(pid)
			return "", errors.New(held)
		case err != nil:
			return "", fmt.Errorf("lock %s: %w", dpkgLock, err)
		}
		return "", nil
	}, func(string) string { return held }); err != nil {
		return err
	}
	return fn()
}

// aptKeepOff removes every architecture of the package on the host, or the
// one the name is qualified with, for absent, with the packages depending on
// it that the config keeps absent too: when two depend on each other,
// neither could go first. It fails, removing nothing, while any other
// installed package depends on it, which apt-get -y remove would remove with
// it.
func aptKeepOff(c *resource.Ctx, s *AptPackageSpec) error {
	lines, err := dpkgQuery(c, s.Name)
	if err != nil {
		return err
	}
	var pkgs, held []string
	for _, l := range lines {
		if !l.present() {
			continue
		}
		pkg := aptTarget(l.Package, l.Arch)
		pkgs = append(pkgs, pkg)
		if l.held() {
			held = append(held, pkg)
		}
	}
	if len(pkgs) == 0 {
		return nil
	}
	others, err := aptDependents(c, pkgs)
	if err != nil {
		return err
	}
	absent := aptAbsent(c, others)
	if staying := without(others, absent); len(staying) > 0 {
		return fmt.Errorf("%s is needed by %s: remove those too, or drop absent", s.Name, strings.Join(staying, ", "))
	}
	heldToo, err := aptMarked(c, "showhold", absent)
	if err != nil {
		return err
	}
	return aptRemove(c, append(pkgs, aptTargets(absent)...), append(held, aptTargets(heldToo)...))
}

// aptTargets are packages, as apt-get -s and apt-mark print them, as tend gives
// them to apt-get and apt-mark: these leave out the host's architecture.
func aptTargets(pkgs []string) []string {
	targets := make([]string, len(pkgs))
	for i, pkg := range pkgs {
		_, arch, ok := strings.Cut(pkg, ":")
		if !ok {
			arch = runtime.GOARCH
		}
		targets[i] = aptTarget(pkg, arch)
	}
	return targets
}

// aptSolver makes apt-get decide a removal with the solver that every apt has.
// The one that apt 3.1 and later, such as Ubuntu 26.04's, take by default fails
// when a held package depends on what goes, whatever --ignore-hold says, and
// installs another package that serves a dependent instead of naming that one.
// Both calls of apt-get remove have it: what the simulation names is what goes.
const aptSolver = "APT::Solver=internal"

// aptDependents returns the packages, as apt-get -s prints them, that
// removing pkgs would take along, other than any architecture of these.
// apt's simulation takes no lock and lists every package the removal would
// take, dependents first. Without --ignore-hold it fails when one of those
// is on hold.
func aptDependents(c *resource.Ctx, pkgs []string) ([]string, error) {
	sim, err := aptGet(c, append([]string{"-s", "--ignore-hold", "-o", aptSolver, "remove"}, pkgs...)...)
	if err != nil {
		return nil, err
	}
	return removedOthers(sim, pkgs), nil
}

// aptRemove removes pkgs, lifting the holds of those in held first:
// apt-get -y remove refuses a held package. Then it deletes the packages
// that removals earlier in the run kept for held ones, which may be gone now.
func aptRemove(c *resource.Ctx, pkgs, held []string) error {
	if len(held) > 0 {
		if err := aptMark(c, "unhold", held...); err != nil {
			return err
		}
	}
	c.Logf("apt-get remove %s", strings.Join(pkgs, " "))
	if _, err := aptGet(c, append([]string{"remove", "-y", "-q", "-o", aptSolver}, pkgs...)...); err != nil {
		// What is still there must not be left open to upgrades. What is
		// gone gets no hold: it would keep a later install out.
		for _, pkg := range held {
			lines, qerr := dpkgQuery(c, pkg)
			if qerr == nil && anyPresent(lines) {
				qerr = aptMark(c, "hold", pkg)
			}
			err = errors.Join(err, qerr)
		}
		return err
	}
	kept := aptKept(c)
	again := *kept
	*kept = nil
	for _, s := range again {
		if err := (aptImpl{}).Delete(c, s, struct{}{}); err != nil {
			return err
		}
	}
	return nil
}

// aptKept lists the packages whose removal in this run kept them because
// held packages depend on them: records are removed in the reverse order of
// their creation, so those may leave the config too, and go later.
func aptKept(c *resource.Ctx) *[]*AptPackageSpec {
	return resource.RunValue[[]*AptPackageSpec](c, "apt_package kept")
}

// removedOthers returns the packages apt-get -s remove's "Remv <package>
// [<version>]" lines name, other than those of pkgs in any architecture.
func removedOthers(out string, pkgs []string) []string {
	var others []string
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "Remv" {
			continue
		}
		own := slices.ContainsFunc(pkgs, func(p string) bool { return debBase(p) == debBase(f[1]) })
		if !own && !slices.Contains(others, f[1]) {
			others = append(others, f[1])
		}
	}
	return others
}

// debBase is a package name without its ":<arch>" qualifier.
func debBase(name string) string {
	base, _, _ := strings.Cut(name, ":")
	return base
}

func (aptImpl) Delete(c *resource.Ctx, s *AptPackageSpec, _ struct{}) error {
	p, err := aptLeaving(c, s)
	if err != nil || p.Target == "" {
		return err
	}
	others, err := aptDependents(c, []string{p.Target})
	if err != nil {
		return err
	}
	why, by := "needs it", aptDeclared(c, others)
	if len(by) == 0 {
		if by, err = aptMarked(c, "showhold", others); err != nil {
			return err
		}
		if len(by) > 0 {
			why = "is on hold and needs it"
			kept := aptKept(c)
			*kept = append(*kept, s)
		}
	}
	if len(by) > 0 {
		c.Logf("keeping %s: %s %s", s.Name, strings.Join(by, ", "), why)
		if s.Hold && p.held() {
			// The hold is the resource's: with nothing managing it, the
			// package gets its upgrades again.
			return aptMark(c, "unhold", p.Target)
		}
		return nil
	}
	// The plan checked this, but for a removal that waits for the apply's
	// installs; and the apply can have installed more since.
	if more := without(others, *resource.RunValue[[]string](c, aptPlanned)); len(more) > 0 {
		byHand, err := aptByHand(c, more)
		if err != nil {
			return err
		}
		if len(byHand) > 0 {
			return errors.New(takesByHand("apt_package", byHand))
		}
		c.Logf("removing %s takes along %s", s.Name, strings.Join(more, ", "))
	}
	var held []string
	if p.held() {
		held = []string{p.Target}
	}
	return aptRemove(c, []string{p.Target}, held)
}

// aptLeaving returns the package that deleting the resource removes, zero
// when there is none on the host.
func aptLeaving(c *resource.Ctx, s *AptPackageSpec) (aptPkg, error) {
	if s.Absent {
		return aptPkg{}, nil
	}
	lines, err := dpkgQuery(c, s.Name)
	if err != nil || !anyPresent(lines) {
		return aptPkg{}, err
	}
	p, err := aptResolve(c, s.Name, lines)
	if err != nil || !p.present() {
		return aptPkg{}, err
	}
	return p, nil
}

// aptPlanned is the key of the run's value that holds the packages, as
// apt-get -s prints them, whose removal the plan checked together.
const aptPlanned = "apt_package planned removals"

// CheckRemovals simulates the removals of the plan together: apt takes along
// whatever depends on a package. A package that Delete would keep takes
// nothing along.
func (aptImpl) CheckRemovals(c *resource.Ctx, specs []*AptPackageSpec) ([]resource.RemovalCheck, error) {
	names, ids := make([]string, len(specs)), make([]string, len(specs))
	for i, s := range specs {
		ids[i] = aptImpl{}.ID(s)
		p, err := aptLeaving(c, s)
		if err != nil {
			return nil, err
		}
		names[i] = strings.TrimSuffix(p.Target, ":"+runtime.GOARCH)
	}
	*resource.RunValue[[]string](c, aptPlanned) = without(names, []string{""})
	var wanted []string
	for _, spec := range c.Declared {
		if s, ok := spec.(*AptPackageSpec); ok && !s.Absent {
			wanted = append(wanted, s.Name)
		}
	}
	later, err := removedAfterInstalls(c, "apt_package", ids, wanted, func(name string) (bool, error) {
		lines, err := dpkgQuery(c, name)
		return anyInstalled(lines), err
	})
	if err != nil {
		return nil, err
	}
	return checkPackageRemovals("apt_package", names, later, aptRemovals{c})
}

type aptRemovals struct{ c *resource.Ctx }

func (r aptRemovals) takes(going, _ []string) ([]string, error) {
	return aptDependents(r.c, aptTargets(going))
}

func (r aptRemovals) judge(others []string) (keep, byHand []string, err error) {
	if keep = aptDeclared(r.c, others); len(keep) > 0 {
		return keep, nil, nil
	}
	keep, err = aptMarked(r.c, "showhold", without(others, aptAbsent(r.c, others)))
	if err != nil || len(keep) > 0 {
		return keep, nil, err
	}
	byHand, err = aptByHand(r.c, others)
	return nil, byHand, err
}

func (r aptRemovals) absent(others []string) []string { return aptAbsent(r.c, others) }

// aptByHand returns the packages of pkgs, as apt-get -s prints them, that
// apt has as installed by hand, but those the config keeps absent.
func aptByHand(c *resource.Ctx, pkgs []string) ([]string, error) {
	return aptMarked(c, "showmanual", without(pkgs, aptAbsent(c, pkgs)))
}

// aptMarked returns the packages of pkgs, as apt-get -s prints them, that
// apt-mark's show lists: showhold those on hold, which apt-get -y remove
// refuses to take along, showmanual those installed by hand.
func aptMarked(c *resource.Ctx, show string, pkgs []string) ([]string, error) {
	if len(pkgs) == 0 {
		return nil, nil // apt-mark would list every package
	}
	out, err := c.Exec("apt-mark", append([]string{"-o", aptPatternOnly, show}, pkgs...)...)
	if err != nil {
		return nil, err
	}
	marked := strings.Fields(out)
	return slices.DeleteFunc(slices.Clone(pkgs), func(p string) bool { return !slices.Contains(marked, p) }), nil
}

// aptDeclared returns the packages of pkgs, as apt-get -s prints them, that
// an apt_package resource in the config, or one this apply forgets, keeps
// installed, in any architecture. A package an absent resource names goes,
// as that resource asks.
func aptDeclared(c *resource.Ctx, pkgs []string) []string {
	var declared []string
	for _, pkg := range pkgs {
		for _, spec := range c.Declared {
			if s, ok := spec.(*AptPackageSpec); ok && !s.Absent && debBase(s.Name) == debBase(pkg) {
				declared = append(declared, pkg)
				break
			}
		}
	}
	return declared
}

// aptAbsent returns the packages of pkgs, as apt-get -s prints them, that an
// apt_package resource in the config keeps absent: in every architecture, or
// in the one its name is qualified with.
func aptAbsent(c *resource.Ctx, pkgs []string) []string {
	var absent []string
	for _, pkg := range pkgs {
		for _, spec := range c.Declared {
			if s, ok := spec.(*AptPackageSpec); ok && s.Absent && (s.Name == debBase(pkg) || (aptImpl{}).ID(s) == pkg) {
				absent = append(absent, pkg)
				break
			}
		}
	}
	return absent
}

// markVerb is the apt-mark verb that leaves a package held or not.
func markVerb(hold bool) string {
	if hold {
		return "hold"
	}
	return "unhold"
}

// dpkgFormat is what dpkg-query prints for each architecture of a package
// dpkg knows: ${binary:Package} is the name, qualified with ":<arch>" for
// a Multi-Arch: same or foreign package; ${db:Status-Abbrev} is the
// selection, the status and the error flag. dpkg-query reads the escapes.
const dpkgFormat = `${binary:Package}\t${Architecture}\t${db:Status-Abbrev}\t${Version}\n`

// dpkgQuery returns dpkg's lines for the package name names (dpkgOf),
// none when dpkg does not know it (exit 1). dpkg-query is asked for every
// architecture of the name without its qualifier: it reads one its own way,
// and matches an Architecture: all package only as "<name>:all", while apt
// takes the host's for it.
func dpkgQuery(c *resource.Ctx, name string) ([]dpkgLine, error) {
	out, err := c.Exec("dpkg-query", "-W", "-f="+dpkgFormat, debBase(name))
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return dpkgOf(dpkgLines(out), name, runtime.GOARCH), nil
}

// dpkgOf keeps the lines of the package name names: every architecture's
// for a name without a qualifier, else the qualifier's, where an
// Architecture: all package is native, the host's.
func dpkgOf(lines []dpkgLine, name, native string) []dpkgLine {
	_, arch, ok := strings.Cut(name, ":")
	if !ok {
		return lines
	}
	return slices.DeleteFunc(lines, func(l dpkgLine) bool { return !l.of(arch, native) })
}

// aptPkg is the package apt-get and apt-mark act on for a name, with
// dpkg's line for it, zero when dpkg does not know it.
type aptPkg struct {
	// Target is the package as tend gives it to apt-get and apt-mark
	// (aptTarget), "" when apt knows no such package.
	Target string
	dpkgLine
}

// aptLookup reads the package apt-get and apt-mark act on for name.
func aptLookup(c *resource.Ctx, name string) (aptPkg, error) {
	lines, err := dpkgQuery(c, name)
	if err != nil {
		return aptPkg{}, err
	}
	return aptResolve(c, name, lines)
}

// aptResolve picks the package apt-get and apt-mark act on for name, with
// its line of lines, dpkg's for name (dpkgQuery). It is of the architecture
// name is qualified with, else of the host's, when dpkg has that
// on the host: apt takes the name for it whenever it has a version.
// Otherwise apt-cache policy names it, as apt takes it: the host's when a
// repository offers it, else another architecture's, such as a package
// built only for i386, or none for a name apt does not know.
func aptResolve(c *resource.Ctx, name string, lines []dpkgLine) (aptPkg, error) {
	arch := runtime.GOARCH
	if _, q, ok := strings.Cut(name, ":"); ok {
		arch = q
	}
	l, ok := dpkgEntry(lines, arch, runtime.GOARCH)
	if !ok || !l.present() {
		pol, err := c.Exec("apt-cache", "-o", aptPatternOnly, "policy", name)
		if err != nil {
			return aptPkg{}, err
		}
		if arch, ok = policyArch(pol, name, runtime.GOARCH); !ok {
			return aptPkg{}, nil
		}
		l, _ = dpkgEntry(lines, arch, runtime.GOARCH)
	}
	return aptPkg{Target: aptTarget(name, arch), dpkgLine: l}, nil
}

// aptTarget is name as tend gives it to apt-get and apt-mark: qualified
// with arch, so that apt reads no trailing "+" or "-" in it as its
// install or remove modifier. apt takes an Architecture: all package for
// the host's.
func aptTarget(name, arch string) string {
	if arch == "all" {
		arch = runtime.GOARCH
	}
	return debBase(name) + ":" + arch
}

// policyArch returns the architecture of the package apt-cache policy
// printed for name: its line "<name>:" is the host's, native, and
// "<name>:<arch>:" another's. ok is false when it printed none, as for a
// name apt does not know.
func policyArch(out, name, native string) (arch string, ok bool) {
	for line := range strings.Lines(out) {
		full, found := strings.CutSuffix(strings.TrimSuffix(line, "\n"), ":")
		if !found || strings.HasPrefix(line, " ") {
			continue
		}
		base, arch, qualified := strings.Cut(full, ":")
		if base != debBase(name) {
			continue
		}
		if !qualified {
			return native, true
		}
		return arch, true
	}
	return "", false
}

// dpkgLine is one architecture of a package, as dpkgFormat prints it.
type dpkgLine struct {
	Package, Arch, Status, Version string
}

// installed reports whether the package is installed: status i, whatever
// the selection (ii, hi, ri).
func (l dpkgLine) installed() bool { return len(l.Status) > 1 && l.Status[1] == 'i' }

// present reports whether anything of the package but its configuration
// files is on the host: also when a script that failed left it half
// installed, half removed or not configured.
func (l dpkgLine) present() bool {
	return len(l.Status) > 1 && l.Status[1] != 'n' && l.Status[1] != 'c'
}

// held reports whether the package is on hold: selection h.
func (l dpkgLine) held() bool { return strings.HasPrefix(l.Status, "h") }

// dpkgLines parses dpkg-query's output in dpkgFormat, skipping any other
// line, such as a warning.
func dpkgLines(out string) []dpkgLine {
	var lines []dpkgLine
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		if len(f) == 4 && len(f[2]) >= 2 {
			lines = append(lines, dpkgLine{Package: f[0], Arch: f[1], Status: f[2], Version: f[3]})
		}
	}
	return lines
}

// of reports whether the line is of arch, or of all when arch is native,
// the host's: apt takes an Architecture: all package for the host's.
func (l dpkgLine) of(arch, native string) bool {
	return l.Arch == arch || l.Arch == "all" && arch == native
}

// anyInstalled reports whether any of the lines is installed, whatever its
// architecture.
func anyInstalled(lines []dpkgLine) bool {
	return slices.ContainsFunc(lines, dpkgLine.installed)
}

// anyPresent reports whether anything of the package is on the host in any
// architecture, but configuration files.
func anyPresent(lines []dpkgLine) bool {
	return slices.ContainsFunc(lines, dpkgLine.present)
}

// dpkgEntry picks the line of arch, or of all when arch is native, the
// host's.
func dpkgEntry(lines []dpkgLine, arch, native string) (dpkgLine, bool) {
	for _, l := range lines {
		if l.of(arch, native) {
			return l, true
		}
	}
	return dpkgLine{}, false
}
