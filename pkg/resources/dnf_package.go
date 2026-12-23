package resources

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// DnfPackageSpec is an rpm package on the RHEL family.
type DnfPackageSpec struct {
	Name    string `hcl:"name" json:"name" doc:"Package name, as rpm knows it: not a capability it provides, a file, a group or a pattern."`
	Version string `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed: [epoch:]version-release, as rpm -q --qf '%{EVR}' writes it, such as \"1:3.2.2-6.el10\". Omit it to accept any version, so upgrades are not drift."`
	RPM     string `hcl:"rpm,optional" json:"rpm,omitempty" doc:"Install from this local .rpm file, such as a download resource's path, instead of from a repository. Set version to the file's version, so that a new file is installed."`
	Absent  bool   `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure the package is not installed: remove it with the dependencies dnf no longer needs, and again if it comes back. Packages that need it go with it when the config keeps them absent too, or when dnf installed them only as dependencies; while any other installed package needs it, it fails, removing nothing. Excludes version and rpm."`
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

type dnfImpl struct{}

// DnfPackage manages an rpm package with dnf.
var DnfPackage = resource.Define[DnfPackageSpec, dnfObserved, struct{}]("dnf_package",
	"An rpm package on the RHEL family (dnf 4 or dnf5), installed from a dnf repository or a local .rpm file, or with absent kept off the host. Removing it uninstalls the package, with the dependencies dnf no longer needs and the packages dnf installed as dependencies that need it: the plan lists them. When a package installed by hand needs it, the plan fails until the config forgets this package or keeps that one absent. The package stays, marked as a dependency, while a dnf_package in the config, or one forgotten in the same apply, needs it; with absent, it stays uninstalled.",
	false, dnfImpl{})

func (dnfImpl) ID(s *DnfPackageSpec) string { return s.Name }

// Setting: absent keeps a package off the host, so there is nothing to
// delete.
func (dnfImpl) Setting(_ *resource.Ctx, s *DnfPackageSpec) bool { return s.Absent }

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

func (dnfImpl) Create(c *resource.Ctx, s *DnfPackageSpec, existing *dnfObserved) (struct{}, error) {
	var none struct{}
	if existing == nil {
		return none, dnfInstall(c, s, func() error { return dnfNamed(c, s.Name) })
	}
	if err := (dnfImpl{}).Update(c, s, *existing, none); err != nil || s.Absent {
		return none, err
	}
	if batchOf(c, "dnf_package", s.Name).installed(c, s.Name) {
		return none, nil // by its name, so dnf has it as user-installed
	}
	// Adopted, or brought in by an earlier resource of this apply.
	return none, dnfKeep(c, s.Name)
}

// CreateBatch installs packages with one dnf install: those from a
// repository, at a version or not, up to the first that comes from an rpm file
// or is there by now. When it fails, dnfTransact undoes it: each package's own
// Create then starts from the host as it was. So it does when one of them
// brings a repository, such as epel-release: dnf chose the packages after it
// without that repository, and may have taken another version of one.
func (dnfImpl) CreateBatch(c *resource.Ctx, specs []*DnfPackageSpec) (int, error) {
	var names, args []string
	for _, s := range specs {
		if s.RPM != "" {
			break
		}
		_, ok, err := rpmInstalled(c, s.Name)
		if err != nil {
			return 0, err
		}
		if ok {
			break
		}
		names, args = append(names, s.Name), append(args, dnfVersioned(s))
	}
	if len(names) < 2 {
		return 0, nil
	}
	if err := dnfMakecache(c, false); err != nil {
		return 0, err
	}
	// A query that ended well as the run was stopped does not start this.
	if err := c.Err(); err != nil {
		return 0, err
	}
	repos := dnfRepoFiles()
	err := dnfTransact(c, func() error {
		for _, name := range names {
			if err := dnfNamed(c, name); err != nil {
				return err
			}
		}
		if more := without(dnfRepoFiles(), repos); len(more) > 0 {
			return fmt.Errorf("the packages bring a repository that others may come from: %s", strings.Join(more, ", "))
		}
		return nil
	}, args...)
	newBatch(c, "dnf_package", names, err != nil)
	if err != nil && c.Err() == nil {
		c.Logf("going on with one package at a time: %v", err)
	}
	return len(names), err
}

// dnfRepoDirs are the directories dnf reads repositories from: reposdir's
// default in dnf 4 and dnf5. A var so tests can point it elsewhere.
var dnfRepoDirs = []string{"/etc/yum.repos.d", "/etc/yum/repos.d", "/etc/distro.repos.d", "/usr/share/dnf5/repos.d"}

// dnfRepoFiles lists the files in dnfRepoDirs.
func dnfRepoFiles() []string {
	var files []string
	for _, dir := range dnfRepoDirs {
		m, _ := filepath.Glob(dir + "/*.repo") // fails for a malformed pattern only
		files = append(files, m...)
	}
	return files
}

func (dnfImpl) Update(c *resource.Ctx, s *DnfPackageSpec, current dnfObserved, _ struct{}) error {
	switch {
	case current == (dnfObserved{Version: s.Version, Absent: s.Absent}):
		return nil
	case s.Absent:
		return dnfRemoveAbsent(c, s.Name)
	}
	return dnfInstall(c, s, nil)
}

func (dnfImpl) Delete(c *resource.Ctx, s *DnfPackageSpec, _ struct{}) error {
	if s.Absent {
		return nil
	}
	_, ok, err := rpmInstalled(c, s.Name)
	if err != nil || !ok {
		return err
	}
	others, err := rpmDependents(c, s.Name)
	if err != nil {
		return err
	}
	// The plan checked this, but for a removal that waits for the apply's
	// installs; and the apply can have installed more since.
	more := without(others, *resource.RunValue[[]string](c, dnfPlanned))
	keep, byHand, err := dnfJudge(c, more)
	switch {
	case err != nil:
		return err
	case len(keep) > 0:
		// dnf removes it with the last package that needs it.
		c.Logf("keeping %s: %s needs it", s.Name, strings.Join(keep, ", "))
		return dnfMark(c, false, s.Name)
	case len(byHand) > 0:
		return errors.New(takesByHand("dnf_package", byHand))
	case len(more) > 0:
		c.Logf("removing %s takes along %s", s.Name, strings.Join(more, ", "))
	}
	return dnfRemove(c, s.Name)
}

// dnfPlanned is the key of the run's value that holds the names of the
// packages whose removal the plan checked together.
const dnfPlanned = "dnf_package planned removals"

// CheckRemovals simulates the removals of the plan together: dnf takes along
// what needs a package and the dependencies nothing needs any more. A
// package that Delete would keep takes nothing along.
func (dnfImpl) CheckRemovals(c *resource.Ctx, specs []*DnfPackageSpec) ([]resource.RemovalCheck, error) {
	names, ids := make([]string, len(specs)), make([]string, len(specs))
	for i, s := range specs {
		ids[i] = s.Name
		if s.Absent {
			continue
		}
		_, ok, err := rpmInstalled(c, s.Name)
		if err != nil {
			return nil, err
		}
		if ok {
			names[i] = s.Name
		}
	}
	*resource.RunValue[[]string](c, dnfPlanned) = without(names, []string{""})
	later, err := removedAfterInstalls(c, "dnf_package", ids, dnfDeclared(c), func(name string) (bool, error) {
		_, ok, err := rpmInstalled(c, name)
		return ok, err
	})
	if err != nil {
		return nil, err
	}
	return checkPackageRemovals("dnf_package", names, later, dnfRemovals{c})
}

type dnfRemovals struct{ c *resource.Ctx }

// takes asks dnf only when nothing keeps the packages, or needs a decision:
// dnf fails when the packages that need them are ones it protects, such as
// itself, and says less then.
func (r dnfRemovals) takes(going, leaving []string) ([]string, error) {
	others, err := rpmDependents(r.c, going...)
	if err != nil {
		return nil, err
	}
	keep, byHand, err := r.judge(without(others, leaving))
	if err != nil || len(keep) > 0 || len(byHand) > 0 {
		return others, err
	}
	return dnfTakes(r.c, going)
}

func (r dnfRemovals) judge(others []string) (keep, byHand []string, err error) {
	return dnfJudge(r.c, others)
}

func (r dnfRemovals) absent(others []string) []string {
	absent := dnfAbsent(r.c)
	return slices.DeleteFunc(slices.Clone(others), func(n string) bool { return !slices.Contains(absent, n) })
}

// dnfJudge says which of the installed packages others, which need one that
// is to be removed, keep it: those another dnf_package of the config keeps;
// and which a person installed and the config does not keep absent. dnf has
// the rest as dependencies, which have no other reason to stay: cronie
// pulls in cronie-anacron, which needs cronie.
func dnfJudge(c *resource.Ctx, others []string) (keep, byHand []string, err error) {
	deps, err := dnfDependencies(c, others...)
	if err != nil {
		return nil, nil, err
	}
	declared, absent := dnfDeclared(c), dnfAbsent(c)
	for _, n := range others {
		switch {
		case slices.Contains(declared, n):
			keep = append(keep, n)
		case !slices.Contains(deps, n) && !slices.Contains(absent, n):
			byHand = append(byHand, n)
		}
	}
	return keep, byHand, nil
}

// dnfTakes returns the names of the packages that dnf removes with those
// going, sorted, without the ones dnfRemove has dnf keep: the dependencies
// that dnf_package resources in the config name, and what these need.
func dnfTakes(c *resource.Ctx, going []string) ([]string, error) {
	// Declining the transaction dnf shows is an error too.
	out, err := dnf(c, append([]string{"remove", "--assumeno"}, going...)...)
	removed := dnfRemoved(out)
	if err != nil && len(removed) == 0 {
		return nil, err
	}
	others := without(removed, going)
	declared := dnfDeclared(c, going...)
	if len(without(others, declared)) == len(others) {
		return others, nil
	}
	others = without(others, declared)
	for {
		var staying []string
		for _, n := range others {
			needed, err := rpmDependents(c, n)
			if err != nil {
				return nil, err
			}
			if len(without(needed, slices.Concat(going, others))) > 0 {
				staying = append(staying, n)
			}
		}
		if len(staying) == 0 {
			return others, nil
		}
		others = without(others, staying)
	}
}

// dnfRemoved reads the names of the packages in the table dnf remove prints
// of its transaction, sorted and once each: the lines indented by one space
// below "Removing:", "Removing dependent packages:" and "Removing unused
// dependencies:". dnf 4 breaks the line after a long name and indents the
// rest further.
func dnfRemoved(out string) []string {
	var names []string
	table := false
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\n")
		switch {
		case !strings.HasPrefix(line, " "):
			table = strings.HasPrefix(line, "Removing") && strings.HasSuffix(line, ":")
		case table && len(line) > 1 && line[1] != ' ':
			names = append(names, strings.Fields(line)[0])
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// dnfRemove removes packages with the dependencies nothing needs any more
// (clean_requirements_on_remove is on by default), but not the packages
// other dnf_package resources in the config keep installed. Those are
// user-installed once their resource has been applied; one added in this
// apply, whose Create runs after this removal, may still be a dependency,
// and dnf would take it.
func dnfRemove(c *resource.Ctx, names ...string) error {
	if err := dnfKeep(c, dnfDeclared(c, names...)...); err != nil {
		return err
	}
	return dnfRun(c, append([]string{"remove"}, names...)...)
}

// dnfKeep marks those of the installed packages named that dnf has as
// dependencies user-installed, so that no removal's cleanup takes a package
// the config wants.
func dnfKeep(c *resource.Ctx, names ...string) error {
	deps, err := dnfDependencies(c, names...)
	if err != nil || len(deps) == 0 {
		return err
	}
	return dnfMark(c, true, deps...)
}

// dnfDeclared returns the names of the packages that dnf_package resources
// in the config keep installed, but those of the packages going.
func dnfDeclared(c *resource.Ctx, going ...string) []string {
	var names []string
	for _, spec := range c.Declared {
		if s, ok := spec.(*DnfPackageSpec); ok && !s.Absent && !slices.Contains(going, s.Name) {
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
// from its rpm file, to its version, or the newest, with dnfTransact.
func dnfInstall(c *resource.Ctx, s *DnfPackageSpec, check func() error) error {
	if err := dnfMakecache(c, false); err != nil {
		return err
	}
	if s.RPM != "" {
		if err := checkRPMFile(c, s); err != nil {
			return err
		}
		return dnfTransact(c, check, s.RPM)
	}
	return dnfTransact(c, check, dnfVersioned(s))
}

// dnfVersioned is s's package as dnf install takes it at s's version.
func dnfVersioned(s *DnfPackageSpec) string {
	if s.Version != "" {
		return nevr(s.Name, s.Version)
	}
	return s.Name
}

// dnfTransact installs args, packages or rpm files, in one transaction. A
// failed one leaves the packages as they were: when dnf fails, or check (if
// not nil) fails after it, dnfUndo undoes the transaction dnf ran.
func dnfTransact(c *resource.Ctx, check func() error, args ...string) error {
	// The comment marks the transaction in dnf's history, where dnfUndo
	// finds it.
	comment := fmt.Sprintf("tend %d", time.Now().UnixNano())
	pkgs := strings.Join(args, " ")
	c.Logf("dnf install %s", pkgs)
	_, err := dnf(c, append([]string{"--comment=" + comment, "install"}, args...)...)
	if err == nil && check != nil {
		err = check()
	}
	if err == nil {
		return nil
	}
	if undoErr := dnfUndo(c, comment); undoErr != nil {
		return errors.Join(err, fmt.Errorf("undoing the install of %s: %w", pkgs, undoErr))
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

// dnfRemoveAbsent removes the package for absent, with the packages that
// need it and go with it, such as one that absent wants gone too and that it
// needs back: neither could go first. It fails, removing nothing, while any
// other installed package needs it, which dnf would remove too.
func dnfRemoveAbsent(c *resource.Ctx, name string) error {
	others, err := rpmDependents(c, name)
	if err != nil {
		return err
	}
	keep, byHand, err := dnfJudge(c, others)
	if err != nil {
		return err
	}
	if staying := slices.Concat(keep, byHand); len(staying) > 0 {
		slices.Sort(staying)
		return fmt.Errorf("%s is needed by %s: remove those too, or drop absent", name, strings.Join(staying, ", "))
	}
	return dnfRemove(c, append([]string{name}, others...)...)
}

// rpmDependents returns the names of the installed packages that need those
// named, directly or not, sorted.
func rpmDependents(c *resource.Ctx, names ...string) ([]string, error) {
	var others []string
	going := slices.Clone(names)
	for {
		needed, err := rpmNeededBy(c, going...)
		if err != nil {
			return nil, err
		}
		if len(needed) == 0 {
			slices.Sort(others)
			return slices.Compact(others), nil
		}
		for _, nevra := range needed {
			p, ok := parseNEVRA(nevra)
			if !ok {
				return nil, fmt.Errorf("rpm -e --test names no package: %q", nevra)
			}
			others = append(others, p.name)
		}
		going = append(going, needed...)
	}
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
