package resources

import (
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// AptPackageSpec is a Debian package, installed, held or kept absent.
type AptPackageSpec struct {
	Name    string `hcl:"name" json:"name" doc:"Package name, as dpkg knows it, such as \"nginx\", or \"libc6:i386\" for another architecture's."`
	Version string `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, as dpkg writes it. Omit it to accept any version, so upgrades are not drift."`
	Deb     string `hcl:"deb,optional" json:"deb,omitempty" doc:"Install from this local .deb file, such as a download resource's path, instead of from a repository. Set version to the file's version, so that a new file is installed."`
	Hold    bool   `hcl:"hold,optional" json:"hold,omitempty" doc:"Keep the package on hold (apt-mark hold): apt, unattended upgrades included, does not upgrade, downgrade or remove it. tend lifts the hold only to install a changed version. Default false, which releases a hold made by hand."`
	Absent  bool   `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure the package is not installed: remove it (apt-get remove, keeping its configuration files), and again if it comes back. Fails, removing nothing, while other installed packages depend on it. Removing the resource installs it again. Excludes version, deb and hold."`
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
// architecture of the package is installed.
type aptObserved struct {
	Version string `json:"version,omitempty"`
	Hold    bool   `json:"hold"`
	Absent  bool   `json:"absent,omitempty"`
}

// aptData is what removal restores.
type aptData struct {
	// Held is whether the package was on hold before tend first acted on
	// it: an adopted package's hold, or a hold that kept a package tend
	// installed from being installed (selection h, status n or c).
	Held bool `json:"held,omitempty"`
	// Removed: with absent, the packages, one per architecture, that were
	// installed when tend took the resource on, and that tend removed.
	Removed []aptRemoved `json:"removed,omitempty"`
}

// aptRemoved is a package that absent removed, as it was.
type aptRemoved struct {
	// Package is "<name>:<arch>", as tend gives it to apt (aptTarget).
	Package string `json:"package"`
	// Held: it was on hold, which tend lifted to remove it.
	Held bool `json:"held,omitempty"`
	// Auto: apt had it marked as automatically installed.
	Auto bool `json:"auto,omitempty"`
}

type aptImpl struct{}

// AptPackage manages an apt package.
var AptPackage = resource.Define[AptPackageSpec, aptObserved, aptData]("apt_package",
	"An apt package on the Debian family, installed from a repository or a local .deb file, held or not, or with absent kept off the host. Removing it uninstalls the package only if tend installed it, and puts back the hold it had before; one that absent removed is installed again.",
	false, aptImpl{})

// ID is the name without a qualifier of the host's architecture, which
// names the same package: "hello:amd64" is "hello" on an amd64 host.
func (aptImpl) ID(s *AptPackageSpec) string {
	return strings.TrimSuffix(s.Name, ":"+runtime.GOARCH)
}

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
			Args: append([]string{"-o", fmt.Sprintf("DPkg::Lock::Timeout=%d", wait), "-o", aptPatternOnly}, args...),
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
		return aptObserved{Absent: !anyInstalled(lines)}, true, nil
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

func (aptImpl) Create(c *resource.Ctx, s *AptPackageSpec, existing *aptObserved) (aptData, error) {
	if s.Absent {
		return aptRemove(c, s, true)
	}
	// Adopted: the hold it had. Created: a hold that kept it out, which
	// removal puts back.
	held, err := aptConverge(c, s, existing)
	return aptData{Held: held}, err
}

func (aptImpl) Update(c *resource.Ctx, s *AptPackageSpec, current aptObserved, _ aptData) error {
	if s.Absent {
		// It came back, or absent was switched on. The undo data, written
		// at Create, stays as it is.
		_, err := aptRemove(c, s, false)
		return err
	}
	_, err := aptConverge(c, s, &current)
	return err
}

// aptConverge installs and holds or releases the package as s says, from
// cur, what Read showed (nil when the package is not installed). It
// returns whether dpkg had the package on hold before.
func aptConverge(c *resource.Ctx, s *AptPackageSpec, cur *aptObserved) (held bool, err error) {
	if _, install, _ := aptSteps(s, cur, false); install {
		// Before the name is looked up, so that it is taken for the
		// package apt-get install will find.
		if err := aptUpdate(c, false); err != nil {
			return false, err
		}
	}
	p, err := aptLookup(c, s.Name)
	if err != nil {
		return false, err
	}
	held = p.held()
	unhold, install, mark := aptSteps(s, cur, held)
	if unhold {
		if _, err := aptMark(c, "unhold", p.Target); err != nil {
			return held, err
		}
	}
	if install {
		if err := aptInstall(c, s, p.Target); err != nil {
			if unhold {
				// A failed install leaves the hold as it found it.
				if _, herr := aptMark(c, "hold", p.Target); herr != nil {
					return held, errors.Join(err, herr)
				}
			}
			return held, err
		}
		if s.Deb != "" {
			// The file can bring a package apt did not know.
			if p, err = aptLookup(c, s.Name); err != nil {
				return held, err
			}
		}
	}
	if mark != "" {
		if p.Target == "" {
			return held, errNoPackage(s.Name)
		}
		_, err = aptMark(c, mark, p.Target)
	}
	return held, err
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
// name for ("" when it knows none), at s's version. The package lists are
// up to date (aptUpdate).
func aptInstall(c *resource.Ctx, s *AptPackageSpec, target string) error {
	pkg := target
	switch {
	case s.Deb != "":
		pkg = s.Deb
	case target == "":
		return errNoPackage(s.Name)
	case s.Version != "":
		pkg += "=" + s.Version
	}
	return aptGetInstall(c, []string{"--allow-downgrades"}, pkg)
}

// aptGetInstall logs and runs apt-get install with opts, of pkgs. dpkg asks
// what to do with a configuration file someone changed that the new
// version changes too, and with no terminal to answer it fails, leaving the
// package unpacked but not configured: tend has it keep the changed file
// (--force-confold), and take the new version's for a file nobody changed
// (--force-confdef), as Ansible's and pyinfra's apt do.
func aptGetInstall(c *resource.Ctx, opts []string, pkgs ...string) error {
	c.Logf("apt-get install %s", strings.Join(pkgs, " "))
	args := append([]string{"install", "-y", "-q", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold"}, opts...)
	_, err := aptGet(c, append(args, pkgs...)...)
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

// aptMark runs apt-mark verb on names through aptRun: apt-mark ignores
// DPkg::Lock::Timeout, and its dpkg --set-selections fails at once while
// another apt or dpkg holds dpkg's locks. Verbs that change the host are
// logged.
func aptMark(c *resource.Ctx, verb string, names ...string) (string, error) {
	if verb != "showauto" {
		c.Logf("apt-mark %s %s", verb, strings.Join(names, " "))
	}
	return aptRun(c, func(int) resource.Command {
		return resource.Command{Name: "apt-mark", Args: append([]string{"-o", aptPatternOnly, verb}, names...)}
	})
}

// aptRemove removes every installed architecture of the package, or the
// one the name is qualified with, for absent. It returns what removal
// restores: each package it removed, with its hold and, when create is
// set, its auto mark. It fails, removing nothing, while other installed
// packages depend on it, which apt-get -y remove would remove with it.
func aptRemove(c *resource.Ctx, s *AptPackageSpec, create bool) (aptData, error) {
	lines, err := dpkgQuery(c, s.Name)
	if err != nil {
		return aptData{}, err
	}
	var d aptData
	var instances, held []string
	for _, l := range lines {
		if l.installed() {
			r := aptRemoved{Package: aptTarget(l.Package, l.Arch), Held: l.held()}
			d.Removed = append(d.Removed, r)
			instances = append(instances, r.Package)
			if r.Held {
				held = append(held, r.Package)
			}
		}
	}
	if len(instances) == 0 {
		return aptData{}, nil
	}
	// apt's simulation takes no lock, passes for a held package, and lists
	// every package the removal would take, dependents first.
	sim, err := aptGet(c, append([]string{"-s", "remove"}, instances...)...)
	if err != nil {
		return aptData{}, err
	}
	if others := removedOthers(sim, s.Name); len(others) > 0 {
		return aptData{}, fmt.Errorf("%s is needed by %s: remove those too, or drop absent", s.Name, strings.Join(others, ", "))
	}
	if create {
		// Read before the removal clears the mark.
		out, err := aptMark(c, "showauto", instances...)
		if err != nil {
			return aptData{}, err
		}
		for i := range d.Removed {
			d.Removed[i].Auto = markedAuto(out, d.Removed[i].Package, runtime.GOARCH)
		}
	}
	// apt-get -y remove refuses a held package.
	if len(held) > 0 {
		if _, err := aptMark(c, "unhold", held...); err != nil {
			return aptData{}, err
		}
	}
	c.Logf("apt-get remove %s", strings.Join(instances, " "))
	if _, err := aptGet(c, append([]string{"remove", "-y", "-q"}, instances...)...); err != nil {
		if len(held) > 0 {
			if _, herr := aptMark(c, "hold", held...); herr != nil {
				return aptData{}, errors.Join(err, herr)
			}
		}
		return aptData{}, err
	}
	return d, nil
}

// removedOthers returns the packages apt-get -s remove's "Remv <package>
// [<version>]" lines name, other than name itself in any architecture.
func removedOthers(out, name string) []string {
	var others []string
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "Remv" {
			continue
		}
		if debBase(f[1]) != debBase(name) && !slices.Contains(others, f[1]) {
			others = append(others, f[1])
		}
	}
	return others
}

// markedAuto reports whether apt-mark showauto printed pkg, "<name>:<arch>"
// (aptTarget): it prints each package it was given that is marked
// automatically installed, without the qualifier when it is of native, the
// host's architecture, or of all.
func markedAuto(out, pkg, native string) bool {
	for line := range strings.Lines(out) {
		name := strings.TrimSpace(line)
		if !strings.Contains(name, ":") {
			name += ":" + native
		}
		if name == pkg {
			return true
		}
	}
	return false
}

// debBase is a package name without its ":<arch>" qualifier.
func debBase(name string) string {
	base, _, _ := strings.Cut(name, ":")
	return base
}

func (aptImpl) Delete(c *resource.Ctx, s *AptPackageSpec, d aptData) error {
	own := state.Owned // TODO(ownership): remove
	if s.Absent && len(d.Removed) > 0 {
		return aptReinstall(c, s.Name, d.Removed)
	}
	p, err := aptLookup(c, s.Name)
	if err != nil {
		return err
	}
	if own == state.Adopted {
		// Installed, it stays so, as it was. Removed by hand, or by absent
		// (switched on after tend took it on, or on from the start with
		// nothing to remove), it stays removed and gets no hold: a hold
		// would keep a later install out.
		if s.Absent || !p.installed() {
			return nil
		}
		return aptKeep(c, p, d)
	}
	// Created, also when absent was switched on later: removed, with the
	// hold that kept it out given back.
	held := p.held()
	if p.installed() {
		// apt-get -y remove takes the packages that depend on it along.
		sim, err := aptGet(c, "-s", "remove", p.Target)
		if err != nil {
			return err
		}
		if kept := aptDeclared(c, removedOthers(sim, s.Name)); len(kept) > 0 {
			c.Logf("keeping %s: %s needs it", s.Name, strings.Join(kept, ", "))
			return aptKeep(c, p, d)
		}
		// apt-get -y remove refuses a held package; tend managed the hold.
		if held {
			if _, err := aptMark(c, "unhold", p.Target); err != nil {
				return err
			}
		}
		c.Logf("apt-get remove %s", p.Target)
		if _, err := aptGet(c, "remove", "-y", "-q", p.Target); err != nil {
			if held {
				if _, herr := aptMark(c, "hold", p.Target); herr != nil {
					return errors.Join(err, herr)
				}
			}
			return err
		}
		held = false
	}
	// A name apt no longer knows, such as a removed .deb's, takes no hold.
	if d.Held && !held && p.Target != "" {
		_, err := aptMark(c, "hold", p.Target)
		return err
	}
	return nil
}

// aptKeep leaves an installed package as it was before tend: held or not as
// d says, and, when absent removed it and it was installed again, marked
// automatically installed again if it was.
func aptKeep(c *resource.Ctx, p aptPkg, d aptData) error {
	was := aptRemoved{Package: p.Target, Held: d.Held}
	if i := slices.IndexFunc(d.Removed, func(r aptRemoved) bool { return r.Package == p.Target }); i >= 0 {
		was = d.Removed[i]
	}
	return aptMarkAsWas(c, []aptRemoved{was}, map[string]bool{p.Target: p.held()})
}

// aptMarkAsWas gives the packages back their auto marks and holds, where
// held says which are on hold now.
func aptMarkAsWas(c *resource.Ctx, pkgs []aptRemoved, held map[string]bool) error {
	marks := map[string][]string{}
	for _, r := range pkgs {
		if r.Auto {
			marks["auto"] = append(marks["auto"], r.Package)
		}
		if r.Held != held[r.Package] {
			marks[markVerb(r.Held)] = append(marks[markVerb(r.Held)], r.Package)
		}
	}
	for _, verb := range []string{"auto", "hold", "unhold"} {
		if len(marks[verb]) > 0 {
			if _, err := aptMark(c, verb, marks[verb]...); err != nil {
				return err
			}
		}
	}
	return nil
}

// aptReinstall installs again the packages that absent removed, and gives
// them back their auto marks and holds. It installs the newest the
// repositories offer: the build removed may be gone. One installed already,
// after a partial failure or by hand, is not installed again. A hold put
// on one since, such as to keep it out, is lifted to install it, as tend
// does for a package it creates: apt-get refuses to install a held package.
func aptReinstall(c *resource.Ctx, name string, removed []aptRemoved) error {
	lines, err := dpkgQuery(c, debBase(name))
	if err != nil {
		return err
	}
	held := map[string]bool{}
	var missing, unhold []string
	for _, r := range removed {
		_, arch, _ := strings.Cut(r.Package, ":")
		l, _ := dpkgEntry(lines, arch, runtime.GOARCH)
		switch {
		case l.installed():
			held[r.Package] = l.held()
		case l.held():
			missing, unhold = append(missing, r.Package), append(unhold, r.Package)
		default:
			missing = append(missing, r.Package)
		}
	}
	if len(missing) > 0 {
		if err := aptUpdate(c, false); err != nil {
			return err
		}
		if len(unhold) > 0 {
			if _, err := aptMark(c, "unhold", unhold...); err != nil {
				return err
			}
		}
		if err := aptGetInstall(c, nil, missing...); err != nil {
			if len(unhold) > 0 {
				// A failed install leaves the holds as it found them.
				if _, herr := aptMark(c, "hold", unhold...); herr != nil {
					err = errors.Join(err, herr)
				}
			}
			return fmt.Errorf("cannot restore %s: %w; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", name, err)
		}
	}
	return aptMarkAsWas(c, removed, held)
}

// aptDeclared returns the packages of pkgs, as apt-get -s prints them, that
// an apt_package resource in the config keeps installed, in any
// architecture. A package an absent resource names goes, as that resource
// asks.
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
// installed: apt takes the name for it whenever it has a version.
// Otherwise apt-cache policy names it, as apt takes it: the host's when a
// repository offers it, else another architecture's, such as a package
// built only for i386, or none for a name apt does not know.
func aptResolve(c *resource.Ctx, name string, lines []dpkgLine) (aptPkg, error) {
	arch := runtime.GOARCH
	if _, q, ok := strings.Cut(name, ":"); ok {
		arch = q
	}
	l, ok := dpkgEntry(lines, arch, runtime.GOARCH)
	if !ok || !l.installed() {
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
