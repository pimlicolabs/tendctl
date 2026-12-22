package resources

import (
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// DnfPackageSpec is an rpm package on the RHEL family.
type DnfPackageSpec struct {
	Name    string `hcl:"name" json:"name" doc:"Package name, as rpm knows it: not a capability it provides, a file, a group or a pattern."`
	Version string `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed: [epoch:]version-release, as rpm -q --qf '%{EVR}' writes it, such as \"1:3.2.2-6.el10\". Omit it to accept any version, so upgrades are not drift."`
	RPM     string `hcl:"rpm,optional" json:"rpm,omitempty" doc:"Install from this local .rpm file, such as a download resource's path, instead of from a repository. Set version to the file's version, so that a new file is installed."`
	Absent  bool   `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure the package is not installed: remove it, and again if it comes back; one tend installed goes with the dependencies dnf no longer needs. Fails, removing nothing, while other installed packages need it. Excludes version and rpm."`
}

var (
	// rpmName is rpmbuild's rule for a package name. It has no glob
	// characters, which dnf would expand.
	rpmName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+-]*$`)
	// rpmEVR is [epoch:]version-release: rpm allows no "-" in either.
	rpmEVR = regexp.MustCompile(`^(?:([0-9]+):)?([A-Za-z0-9._+~^]+-[A-Za-z0-9._+~^]+)$`)
	// rpmArches are the architectures dnf reads at the end of name.arch.
	rpmArches = []string{"noarch", "x86_64", "i686", "i386", "aarch64", "ppc64le", "s390x", "armv7hl", "src"}
)

// endsInArch reports whether s ends in ".<arch>", as name.arch or a NEVRA.
func endsInArch(s string) bool {
	i := strings.LastIndexByte(s, '.')
	return i >= 0 && slices.Contains(rpmArches, s[i+1:])
}

func (s *DnfPackageSpec) Normalize() error {
	if !rpmName.MatchString(s.Name) {
		return fmt.Errorf(`name %q must be a package name as rpm knows it: letters, digits and "._+-", with no patterns`, s.Name)
	}
	if endsInArch(s.Name) {
		return fmt.Errorf("name %q ends in an architecture; dnf_package installs the host's own", s.Name)
	}
	// rpm -q and dnf install read an argument ending in .rpm as a file.
	if strings.HasSuffix(s.Name, ".rpm") {
		return fmt.Errorf("name %q must be a package name as rpm knows it, not a .rpm file: set rpm to the file's path, and name to its package's name", s.Name)
	}
	if s.Version != "" {
		v, err := canonicalEVR(s.Version)
		if err != nil {
			return err
		}
		s.Version = v
	}
	if s.RPM != "" {
		if err := checkPath(s.RPM); err != nil {
			return fmt.Errorf("rpm: %w", err)
		}
		// Without the suffix, dnf reads an absolute path as a file some
		// package provides. rpm -qp expands glob characters, which dnf
		// reads as they are: the check would read other files than dnf
		// installs.
		if !strings.HasSuffix(s.RPM, ".rpm") || strings.ContainsAny(s.RPM, "*?[") {
			return fmt.Errorf("rpm %q must be the path of a .rpm file, with no patterns", s.RPM)
		}
	}
	if s.Absent && (s.Version != "" || s.RPM != "") {
		return errors.New("absent excludes version and rpm")
	}
	return nil
}

// canonicalEVR checks an [epoch:]version-release and writes its epoch as
// rpm does: in decimal, and none for epoch 0.
func canonicalEVR(v string) (string, error) {
	bad := fmt.Errorf(`version %q must be [epoch:]version-release, as rpm -q --qf '%%{EVR}' writes it, such as "1.0-1.el9" or "2:1.0-3"`, v)
	m := rpmEVR.FindStringSubmatch(v)
	if m == nil || endsInArch(v) {
		return "", bad
	}
	if m[1] == "" {
		return m[2], nil
	}
	epoch, err := strconv.ParseUint(m[1], 10, 32)
	if err != nil {
		return "", bad
	}
	if epoch == 0 {
		return m[2], nil
	}
	return strconv.FormatUint(epoch, 10) + ":" + m[2], nil
}

// dnfObserved holds the installed version only when the spec pins one, so
// upgrades are not drift; with absent, whether the package is gone.
type dnfObserved struct {
	Version string `json:"version,omitempty"`
	Absent  bool   `json:"absent,omitempty"`
}

// dnfData is what tend found when it took the resource on: what removal
// restores, and whose the package's dependencies are.
type dnfData struct {
	// Dependency: dnf had the package as a dependency or weak dependency
	// when tend took it on, and tend marked it user-installed.
	Dependency bool `json:"dependency,omitempty"`
	// Removed: with absent, the package was installed when tend took the
	// resource on, and tend removed it.
	Removed bool `json:"removed,omitempty"`
	// Installed: the package was not installed when tend took the resource
	// on, and tend installed it, with the dependencies it needed. absent
	// switched on later removes those too.
	Installed bool `json:"installed,omitempty"`
}

type dnfImpl struct{}

// DnfPackage manages an rpm package with dnf.
var DnfPackage = resource.Define[DnfPackageSpec, dnfObserved, dnfData]("dnf_package",
	"An rpm package on the RHEL family (dnf 4 or dnf5), installed from a dnf repository or a local .rpm file, or with absent kept off the host. Removing it uninstalls a package tend installed, with the dependencies dnf no longer needs, but keeps one that other packages need, marked as a dependency; an adopted package stays installed, and one that absent removed is installed again.",
	false, dnfImpl{})

func (dnfImpl) ID(s *DnfPackageSpec) string { return s.Name }

func (dnfImpl) Read(c *resource.Ctx, s *DnfPackageSpec) (dnfObserved, bool, error) {
	if err := requireFamily("dnf_package", "rhel"); err != nil {
		return dnfObserved{}, false, err
	}
	evr, ok, err := rpmInstalled(c, s.Name)
	if err != nil {
		return dnfObserved{}, false, err
	}
	if s.Absent {
		// The resource is the absence: it always exists.
		return dnfObserved{Absent: !ok}, true, nil
	}
	if !ok {
		return dnfObserved{}, false, nil
	}
	return dnfObserved{Version: observedVersion(s.Version, evr)}, true, nil
}

// observedVersion is what Read shows for a pin, given the installed
// instances' EVRs joined by spaces: the pin when it is among them, as for
// a kernel or a multilib package, else all of them. Without a pin, nothing.
func observedVersion(pin, evr string) string {
	if pin == "" {
		return ""
	}
	if slices.Contains(strings.Fields(evr), pin) {
		return pin
	}
	return evr
}

func (dnfImpl) Desired(c *resource.Ctx, s *DnfPackageSpec) (dnfObserved, error) {
	return dnfObserved{Version: s.Version, Absent: s.Absent}, nil
}

func (dnfImpl) Create(c *resource.Ctx, s *DnfPackageSpec, existing *dnfObserved) (dnfData, error) {
	if s.Absent {
		if existing == nil || existing.Absent {
			return dnfData{}, nil
		}
		dep, err := dnfDependency(c, s.Name)
		if err != nil {
			return dnfData{}, err
		}
		if err := dnfRemoveAbsent(c, s.Name, false); err != nil {
			return dnfData{}, err
		}
		return dnfData{Removed: true, Dependency: dep}, nil
	}
	if existing == nil {
		if err := dnfInstall(c, s, func() error { return dnfNamed(c, s.Name) }); err != nil {
			return dnfData{}, err
		}
		return dnfData{Installed: true}, nil
	}
	// Installed: adopted, or brought in by an earlier resource of this
	// apply. A dependency becomes user-installed, so that no removal's
	// cleanup takes a package the config wants.
	dep, err := dnfDependency(c, s.Name)
	if err != nil {
		return dnfData{}, err
	}
	if existing.Version != s.Version {
		if err := dnfInstall(c, s, nil); err != nil {
			return dnfData{}, err
		}
	}
	if dep {
		if err := dnfMark(c, true, s.Name); err != nil {
			return dnfData{}, err
		}
	}
	return dnfData{Dependency: dep}, nil
}

func (dnfImpl) Update(c *resource.Ctx, s *DnfPackageSpec, current dnfObserved, d dnfData) error {
	if s.Absent {
		if current.Absent {
			return nil
		}
		// A package tend installed goes as its removal would take it,
		// with the dependencies tend installed for it.
		return dnfRemoveAbsent(c, s.Name, d.Installed)
	}
	if current.Version == s.Version {
		return nil
	}
	return dnfInstall(c, s, nil)
}

func (dnfImpl) Delete(c *resource.Ctx, s *DnfPackageSpec, d dnfData) error {
	own := state.Owned // TODO(ownership): remove
	_, ok, err := rpmInstalled(c, s.Name)
	if err != nil {
		return err
	}
	switch {
	case s.Absent:
		if !d.Removed {
			return nil
		}
		if !ok {
			// The newest: the build removed may have left the repositories.
			if err := dnfMakecache(c, false); err != nil {
				return err
			}
			if err := dnfRun(c, "install", s.Name); err != nil {
				return fmt.Errorf("cannot restore %s: %w; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", s.Name, err)
			}
		}
		if d.Dependency {
			return dnfMark(c, false, s.Name)
		}
		return nil
	case !ok:
		return nil
	case own == state.Adopted:
		if d.Dependency {
			return dnfMark(c, false, s.Name)
		}
		return nil
	}
	kept, err := rpmKeptBy(c, s.Name)
	if err != nil {
		return err
	}
	if len(kept) > 0 {
		// dnf removes it with the last package that needs it.
		c.Logf("keeping %s: %s needs it", s.Name, strings.Join(kept, ", "))
		return dnfMark(c, false, s.Name)
	}
	return dnfRemove(c, s.Name)
}

// dnfRemove removes a package tend installed, with the dependencies nothing
// needs any more (clean_requirements_on_remove is on by default), but not
// the packages other dnf_package resources in the config keep installed.
// Those are user-installed once their resource has been applied; one added
// in this apply, whose Create runs after this removal, may still be a
// dependency, and dnf would take it. It stays user-installed while dnf
// removes, then becomes a dependency again, so that its Create finds it as
// it was. A package an absent resource names goes, as that resource asks:
// kept, it would count as installed before tend, and that resource's
// removal would install it again.
func dnfRemove(c *resource.Ctx, name string) error {
	keep, err := dnfDependencies(c, dnfDeclared(c, name)...)
	if err != nil {
		return err
	}
	if len(keep) == 0 {
		return dnfRun(c, "remove", name)
	}
	if err := dnfMark(c, true, keep...); err != nil {
		return err
	}
	err = dnfRun(c, "remove", name)
	return errors.Join(err, dnfMark(c, false, keep...))
}

// dnfDeclared returns the names of the packages that dnf_package resources
// in the config keep installed, but name.
func dnfDeclared(c *resource.Ctx, name string) []string {
	var names []string
	for _, spec := range c.Declared {
		if s, ok := spec.(*DnfPackageSpec); ok && !s.Absent && s.Name != name {
			names = append(names, s.Name)
		}
	}
	slices.Sort(names)
	return names
}

// dnfAbsent returns the names of the packages that absent dnf_package
// resources in the config remove.
func dnfAbsent(c *resource.Ctx) []string {
	var names []string
	for _, spec := range c.Declared {
		if s, ok := spec.(*DnfPackageSpec); ok && s.Absent {
			names = append(names, s.Name)
		}
	}
	slices.Sort(names)
	return names
}

// dnfRun logs and runs a dnf command that changes the host.
func dnfRun(c *resource.Ctx, args ...string) error {
	c.Logf("dnf %s", strings.Join(args, " "))
	_, err := dnf(c, args...)
	return err
}

// dnfInstall installs, upgrades or downgrades the package to the spec:
// from its rpm file, to its version, or the newest. A failed install
// leaves the packages as they were: when dnf fails, or check (if not nil)
// fails after it, dnfUndo undoes the transaction dnf ran.
func dnfInstall(c *resource.Ctx, s *DnfPackageSpec, check func() error) error {
	if err := dnfMakecache(c, false); err != nil {
		return err
	}
	arg := s.Name
	switch {
	case s.RPM != "":
		if err := checkRPMFile(c, s); err != nil {
			return err
		}
		arg = s.RPM
	case s.Version != "":
		arg = nevr(s.Name, s.Version)
	}
	// The comment marks the transaction in dnf's history, where dnfUndo
	// finds it.
	comment := fmt.Sprintf("tend %d", time.Now().UnixNano())
	c.Logf("dnf install %s", arg)
	_, err := dnf(c, "--comment="+comment, "install", arg)
	if err == nil && check != nil {
		err = check()
	}
	if err == nil {
		return nil
	}
	if undoErr := dnfUndo(c, comment); undoErr != nil {
		return errors.Join(err, fmt.Errorf("undoing the install of %s: %w", arg, undoErr))
	}
	return err
}

// nevr is the name-epoch:version-release dnf installs a pin as. The epoch is
// always written: dnf matches a NEVR without one against every epoch.
func nevr(name, version string) string {
	if !strings.Contains(version, ":") {
		version = "0:" + version
	}
	return name + "-" + version
}

// checkRPMFile fails unless the spec's rpm file is a package of its name,
// and of its version when it pins one.
func checkRPMFile(c *resource.Ctx, s *DnfPackageSpec) error {
	out, err := c.Exec("rpm", "-qp", "--qf", rpmQueryFormat, s.RPM)
	if err != nil {
		return err
	}
	name, evr, ok := rpmFileEVR(out)
	switch {
	case !ok:
		return fmt.Errorf("%s: rpm -qp names no package: %s", s.RPM, strings.TrimSpace(out))
	case name != s.Name:
		return fmt.Errorf("%s is package %s, not %s", s.RPM, name, s.Name)
	case s.Version != "" && evr != s.Version:
		return fmt.Errorf("%s is %s %s, not version %s", s.RPM, name, evr, s.Version)
	}
	return nil
}

// rpmFileEVR reads rpm -qp's line in rpmQueryFormat: the file's package
// name and EVR, epoch 0 omitted.
func rpmFileEVR(out string) (name, evr string, ok bool) {
	for line := range strings.Lines(out) {
		if f := strings.Split(strings.TrimSuffix(line, "\n"), "\t"); len(f) == 4 {
			if evrs := parseRPMQuery(line, f[0]); len(evrs) == 1 {
				return f[0], evrs[0], true
			}
		}
	}
	return "", "", false
}

// dnfNamed fails unless a package named name is installed after an
// install of it. dnf takes a name no package has for a capability ("wget"
// installs wget2-wget) or, when it ends like a version, for that version of
// a package ("tend-test-1.0" installs tend-test 1.0): the error says which.
func dnfNamed(c *resource.Ctx, name string) error {
	_, ok, err := rpmInstalled(c, name)
	if err != nil || ok {
		return err
	}
	taken, err := dnfTakenFor(c, name)
	if err != nil {
		return err
	}
	return notNamedError(name, taken)
}

// dnfUndo undoes the transaction of the dnf command that ran with comment,
// when dnf's history has it as the last one: it removes the packages the
// transaction installed, and installs again the versions it upgraded or
// downgraded. Its history holds what it did also when a scriptlet failed
// and dnf stopped: rpm installs the other packages of the transaction, such
// as the dependencies of one whose %pre failed. Without a transaction of
// that comment, dnf failed before it changed anything.
//
// dnf's own history undo cannot do this on dnf 4: it fails on a package
// whose %pre failed, which is not installed.
func dnfUndo(c *resource.Ctx, comment string) error {
	out, err := dnf(c, "-q", "history", "info", "last")
	if err != nil {
		return err
	}
	tx := parseDnfHistory(out)
	if tx.comment != comment {
		return nil
	}
	var names []string
	for _, p := range slices.Concat(tx.installed, tx.replaced) {
		names = append(names, p.name)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	if len(names) == 0 {
		return nil
	}
	now, err := rpmQuery(c, rpmNEVRAFormat, names, len(names))
	if err != nil {
		return err
	}
	remove, restore := undoSteps(tx, now)
	if len(remove) > 0 {
		// Exactly these: the dependencies they pulled in are among them.
		if err := dnfRun(c, append([]string{"remove", "--noautoremove"}, remove...)...); err != nil {
			return err
		}
	}
	if len(restore) > 0 {
		return dnfRun(c, append([]string{"install"}, restore...)...)
	}
	return nil
}

// rpmNEVRAFormat is the query format of an installed package as
// dnfTransaction holds it.
const rpmNEVRAFormat = "%{NAME}-%{EPOCHNUM}:%{VERSION}-%{RELEASE}.%{ARCH}\n"

// dnfTransaction is what dnf history info says a transaction did.
type dnfTransaction struct {
	comment string
	// installed holds the packages it installed; replaced the versions it
	// upgraded or downgraded from. A package it replaced through obsoletes
	// is not among them: installed again, dnf would replace it again.
	installed, replaced []dnfItem
}

// dnfItem is a package of a transaction: its name and
// name-epoch:version-release.arch, the epoch always written.
type dnfItem struct{ name, nevra string }

// parseDnfHistory reads dnf history info's output for one transaction. dnf 4
// writes its packages as "    Install tend-test-lib-1.0-1.noarch @repo",
// with " ** " in front of one whose install failed, and the replaced
// versions as Upgraded and Downgraded; dnf5 as a table, "  Install
// tend-test-lib-0:1.0-1.noarch Dependency repo", with Replaced for every
// replaced version, also one replaced through obsoletes or reinstalled.
func parseDnfHistory(out string) dnfTransaction {
	var tx dnfTransaction
	var changed []string // upgraded or downgraded
	var replaced []dnfItem
	items := false
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\n")
		if !items {
			if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "Comment" {
				tx.comment = strings.TrimSpace(v)
			}
			items = strings.EqualFold(strings.TrimSpace(line), "packages altered:")
			continue
		}
		// The list ends at a blank line or the next heading, such as dnf
		// 4's "Scriptlet output:".
		if strings.TrimSpace(line) == "" || (line[0] != ' ' && line[0] != '\t') {
			break
		}
		f := strings.Fields(line)
		if f[0] == "**" {
			f = f[1:]
		}
		if len(f) < 2 {
			continue
		}
		p, ok := parseNEVRA(f[1])
		if !ok {
			continue
		}
		switch f[0] {
		case "Install":
			tx.installed = append(tx.installed, p)
		case "Upgrade", "Downgrade":
			changed = append(changed, p.name)
		case "Upgraded", "Downgraded", "Replaced":
			replaced = append(replaced, p)
		}
	}
	for _, p := range replaced {
		if slices.Contains(changed, p.name) {
			tx.replaced = append(tx.replaced, p)
		}
	}
	return tx
}

// parseNEVRA reads name-[epoch:]version-release.arch.
func parseNEVRA(s string) (dnfItem, bool) {
	nevr, arch, ok1 := cutLast(s, ".")
	nev, release, ok2 := cutLast(nevr, "-")
	name, ev, ok3 := cutLast(nev, "-")
	if !ok1 || !ok2 || !ok3 || name == "" || ev == "" || release == "" || arch == "" {
		return dnfItem{}, false
	}
	if !strings.Contains(ev, ":") {
		ev = "0:" + ev
	}
	return dnfItem{name: name, nevra: name + "-" + ev + "-" + release + "." + arch}, true
}

// cutLast slices s around the last sep.
func cutLast(s, sep string) (before, after string, ok bool) {
	if i := strings.LastIndex(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):], true
	}
	return s, "", false
}

// undoSteps returns what undoing tx takes, given the NEVRAs installed now:
// the packages it installed that are still there, to remove, and the
// versions it replaced that are gone, to install again.
func undoSteps(tx dnfTransaction, now []string) (remove, restore []string) {
	for _, p := range tx.installed {
		if slices.Contains(now, p.nevra) && !slices.Contains(remove, p.nevra) {
			remove = append(remove, p.nevra)
		}
	}
	for _, p := range tx.replaced {
		if !slices.Contains(now, p.nevra) && !slices.Contains(restore, p.nevra) {
			restore = append(restore, p.nevra)
		}
	}
	return remove, restore
}

// takenFor holds the installed packages dnf install could have taken a name
// for: providers of the name as a capability, and versions, the packages
// named like its start.
type takenFor struct {
	providers, versions []string
}

func dnfTakenFor(c *resource.Ctx, name string) (takenFor, error) {
	var t takenFor
	out, err := rpmQuery(c, "%{NAME}\n", []string{"--whatprovides", name}, 1)
	if err != nil {
		return t, err
	}
	t.providers = out
	starts := nameStarts(name)
	if len(starts) == 0 {
		return t, nil
	}
	out, err = rpmQuery(c, "%{NAME}\n", starts, len(starts))
	if err != nil {
		return t, err
	}
	for _, n := range out {
		// rpm matches a label too: only a package of that very name.
		if slices.Contains(starts, n) {
			t.versions = append(t.versions, n)
		}
	}
	return t, nil
}

// nameStarts returns what comes before each "-" of name: the names dnf
// could read name as a version of.
func nameStarts(name string) []string {
	var starts []string
	for i := 1; i < len(name); i++ {
		if name[i] == '-' {
			starts = append(starts, name[:i])
		}
	}
	return starts
}

// rpmQuery runs rpm -q with the query format and args, and returns the
// lines it prints for the packages it finds, sorted and once each. rpm
// exits with the number of arguments it found nothing for, at most missing
// of them, which is no error. format must print no spaces: rpm's "package
// x is not installed" and "no package provides x" have them.
func rpmQuery(c *resource.Ctx, format string, args []string, missing int) ([]string, error) {
	out, err := c.Exec("rpm", append([]string{"-q", "--qf", format}, args...)...)
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() <= missing) {
		return nil, err
	}
	var lines []string
	for line := range strings.Lines(out) {
		if line = strings.TrimSpace(line); line != "" && !strings.Contains(line, " ") {
			lines = append(lines, line)
		}
	}
	slices.Sort(lines)
	return slices.Compact(lines), nil
}

// notNamedError says that dnf installed no package named name, and what it
// took the name for.
func notNamedError(name string, t takenFor) error {
	switch {
	case len(t.providers) == 1:
		return fmt.Errorf("no package is named %q; %s provides it: set name to the package's own name", name, t.providers[0])
	case len(t.providers) > 1:
		return fmt.Errorf("no package is named %q; %s provide it: set name to the package's own name", name, strings.Join(t.providers, ", "))
	case len(t.versions) > 0:
		return fmt.Errorf("no package is named %q; dnf read it as a version of %s: set name to the package's own name, and version to pin one", name, strings.Join(t.versions, ", "))
	}
	return fmt.Errorf("no package is named %q", name)
}

// dnfDependency reports whether dnf has the installed package as a
// dependency or weak dependency, which dnf removes once nothing needs it.
func dnfDependency(c *resource.Ctx, name string) (bool, error) {
	deps, err := dnfDependencies(c, name)
	return len(deps) > 0, err
}

// dnfDependencies returns those of the installed packages named that dnf
// has as a dependency or weak dependency.
func dnfDependencies(c *resource.Ctx, names ...string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil // repoquery would list every package
	}
	out, err := dnf(c, append([]string{"-q", "repoquery", "--installed", "--disablerepo=*", "--qf", "%{name}\t%{reason}\n"}, names...)...)
	if err != nil {
		return nil, err
	}
	return dependencies(out, names), nil
}

// dependencies reads repoquery's "<name>\t<reason>" lines and returns the
// names among names whose reason is a dependency or weak dependency, sorted
// and once each. repoquery also matches a name as a version of another
// package: only lines of the names themselves count.
func dependencies(out string, names []string) []string {
	var deps []string
	for line := range strings.Lines(out) {
		name, reason, _ := strings.Cut(strings.TrimSpace(line), "\t")
		if r := dnfReason(reason); slices.Contains(names, name) && (r == "dependency" || r == "weak-dependency") {
			deps = append(deps, name)
		}
	}
	slices.Sort(deps)
	return slices.Compact(deps)
}

// dnfReason writes an install reason as dnf 4 does: lower-cased, spaces as
// "-". dnf 4 prints "weak-dependency", dnf5 "Weak Dependency".
func dnfReason(reason string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(reason)), " ", "-")
}

// dnfMark marks the installed packages user-installed, or dependencies.
func dnfMark(c *resource.Ctx, user bool, names ...string) error {
	how := "remove" // dnf 4's word for unmarking a user-installed package
	switch {
	case dnf5(c) && user:
		how = "user"
	case dnf5(c):
		how = "dependency"
	case user:
		how = "install"
	}
	return dnfRun(c, append([]string{"mark", how}, names...)...)
}

// dnfRemoveAbsent removes the package for absent. It fails, removing
// nothing, while other installed packages need it, which dnf would remove
// too. Its dependencies go with it only when they were tend's (deps): dnf
// would also remove those of a package tend found installed, which nothing
// else needs.
func dnfRemoveAbsent(c *resource.Ctx, name string, deps bool) error {
	needed, err := rpmNeededBy(c, name)
	if err != nil {
		return err
	}
	if len(needed) > 0 {
		return neededError(name, needed, dnfAbsent(c))
	}
	if deps {
		return dnfRemove(c, name)
	}
	return dnfRun(c, "remove", "--noautoremove", name)
}

// neededError says that absent cannot remove the package while the
// installed packages needed (NEVRAs) need it. When absent resources of the
// config remove every one of them (absent holds their names), the config
// asks for all to go, and only the order is wrong: those resources must
// come first.
func neededError(name string, needed, absent []string) error {
	var by []string
	for _, nevra := range needed {
		p, ok := parseNEVRA(nevra)
		if !ok || !slices.Contains(absent, p.name) {
			return fmt.Errorf("%s is needed by %s: remove those too, or drop absent", name, strings.Join(needed, ", "))
		}
		by = append(by, fmt.Sprintf("dnf_package %q", p.name))
	}
	slices.Sort(by)
	by = slices.Compact(by)
	if len(by) == 1 {
		return fmt.Errorf("%s is needed by %s, which %s removes: list it in depends_on, so that it goes first", name, strings.Join(needed, ", "), by[0])
	}
	return fmt.Errorf("%s is needed by %s, which %s remove: list them in depends_on, so that they go first", name, strings.Join(needed, ", "), strings.Join(by, ", "))
}

// rpmNeededBy returns the installed packages, as NEVRAs, that need the
// packages, names or NEVRAs, and are not among them: rpm -e --test fails
// for them.
func rpmNeededBy(c *resource.Ctx, names ...string) ([]string, error) {
	out, err := c.Exec("rpm", append([]string{"-e", "--test", "--allmatches"}, names...)...)
	if err == nil {
		return nil, nil
	}
	if needed := neededBy(out); len(needed) > 0 {
		return needed, nil
	}
	return nil, err
}

// rpmKeptBy returns the installed packages, as NEVRAs, that keep the
// package installed: those that need it, unless dnf installed them as
// dependencies, and then, in turn, those that need these. dnf remove takes
// the packages that need what it removes along, and a dependency that needs
// the package it came with (cronie-anacron, which cronie pulls in and which
// needs cronie) has no other reason to stay. A package installed otherwise,
// or one another dnf_package of the config keeps, keeps them all.
func rpmKeptBy(c *resource.Ctx, name string) ([]string, error) {
	declared := dnfDeclared(c, name)
	going := []string{name}
	for {
		needed, err := rpmNeededBy(c, going...)
		if err != nil || len(needed) == 0 {
			return nil, err
		}
		names := make([]string, len(needed))
		for i, nevra := range needed {
			p, ok := parseNEVRA(nevra)
			if !ok {
				return needed, nil
			}
			names[i] = p.name
		}
		deps, err := dnfDependencies(c, names...)
		if err != nil {
			return nil, err
		}
		var kept []string
		for i, n := range names {
			if !slices.Contains(deps, n) || slices.Contains(declared, n) {
				kept = append(kept, needed[i])
			}
		}
		if len(kept) > 0 {
			return kept, nil
		}
		going = append(going, needed...)
	}
}

// neededBy reads rpm -e --test's "<capability> is needed by (installed)
// <NEVRA>" lines and returns the NEVRAs, sorted and once each.
func neededBy(out string) []string {
	const by = " is needed by (installed) "
	var needed []string
	for line := range strings.Lines(out) {
		if _, nevra, ok := strings.Cut(strings.TrimSpace(line), by); ok {
			needed = append(needed, nevra)
		}
	}
	slices.Sort(needed)
	return slices.Compact(needed)
}
