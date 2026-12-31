package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// PipPackageSpec is a Python package in a virtual environment.
type PipPackageSpec struct {
	Venv      string   `hcl:"venv" json:"venv" doc:"Absolute path of the virtual environment, such as python_venv.app.path. It must be a venv, with a pyvenv.cfg: tend never installs into a system Python. The installer runs as the owner of its directory. When a python_venv in the config makes it, refer to that resource or list it in depends_on. When root owns the environment, let only root change anything in it: tend runs its Python as root."`
	Name      string   `hcl:"name" json:"name" plural:"names,source" doc:"Package name, such as \"requests\". Case and runs of \"-\", \"_\" and \".\" do not matter (PEP 503)."`
	Version   string   `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, as pip list shows it, such as \"2.32.3\" or \"1.0rc1\"; as with ==, \"1.0\" is also 1.0.0. Omit it to accept any version, so upgrades are not drift."`
	Extras    []string `hcl:"extras,optional" json:"extras,omitempty" doc:"Extras to install with it, such as [\"socks\"]: their dependencies are kept installed. Checking them needs pip 22.2 or later in the venv, or uv."`
	Source    string   `hcl:"source,optional" json:"source,omitempty" doc:"Install from this instead of the index: the absolute path of a wheel or sdist, such as a download resource's path, or a URL pip accepts, such as \"git+https://github.com/org/app@v1.2.0\". Set version to its version, so that a new source is installed, or list what makes it in triggered_by. Without it, triggered_by does not reinstall a package that was installed from a file, a URL or git by hand: the apply fails, as the index can have another package of that name."`
	Installer string   `hcl:"installer,optional" json:"installer" doc:"\"pip\" runs the venv's own pip; \"uv\" runs uv pip, with the uv on the PATH of the venv's owner, for venvs without pip such as uv venv makes. Default \"pip\"."`
}

func (s *PipPackageSpec) Normalize() error {
	if err := checkPath(s.Venv); err != nil {
		return fmt.Errorf("venv: %w", err)
	}
	if err := checkPyName("name", s.Name); err != nil {
		return fmt.Errorf("%w: put extras in extras and the version in version", err)
	}
	s.Name = pep503(s.Name)
	if s.Version != "" {
		if err := checkPyVersion(s.Version); err != nil {
			return err
		}
	}
	extras, err := checkExtras(s.Extras)
	if err != nil {
		return err
	}
	s.Extras = extras
	if s.Source != "" {
		if err := checkSource(s.Source); err != nil {
			return err
		}
	}
	switch s.Installer {
	case "":
		s.Installer = "pip"
	case "pip", "uv":
	default:
		return fmt.Errorf("installer %q must be \"pip\" or \"uv\"", s.Installer)
	}
	return nil
}

// pipObserved holds what the spec manages: the version when it sets one,
// and its extras when their requirements are met. The source, unpinned
// versions and the health of other packages are not observed.
type pipObserved struct {
	Version string   `json:"version,omitempty"`
	Extras  []string `json:"extras,omitempty"`
}

type pipImpl struct{}

// PipPackage manages a Python package in a virtual environment.
var PipPackage = resource.Define[PipPackageSpec, pipObserved, struct{}]("pip_package",
	"A Python package installed in a virtual environment, from the index or from a local file or URL, by pip or uv running as the owner of the environment's directory; never in a system Python, which Debian and Ubuntu protect (PEP 668). A change in triggered_by reinstalls it: list the python_venv there, so a rebuilt environment gets it again. When the environment's pip is a pip_package too, those that run it list it in depends_on. Removing it uninstalls the package and leaves its dependencies. A package that other installed packages or their extras need stays, and so does the pip that other pip_package resources run. A package kept so stays also when a later apply removes what needed it: uninstall it by hand, or remove both in one apply.",
	false, pipImpl{})

func (pipImpl) Systems() []string { return linuxAndMacOS }

func (pipImpl) ID(s *PipPackageSpec) string { return s.Venv + ": " + s.Name }

// Needs: a python_venv of the environment comes first, as it can rebuild it empty
// or give it to another user, which Read counts on (madeAnew, givenAway). Installer
// pip runs the venv's pip, so a pip_package of that pip comes first too, and is
// removed last. Removed before them, it would leave tend unable to uninstall the
// others.
func (pipImpl) Needs(s *PipPackageSpec) []resource.Need {
	needs := []resource.Need{{Type: "python_venv", ID: s.Venv, What: "the environment it is in"}}
	if s.Installer == "pip" && s.Name != "pip" {
		needs = append(needs, resource.Need{Type: "pip_package", ID: s.Venv + ": pip", What: "the pip it runs"})
	}
	return needs
}

// pipMinDryRun is the first pip with install --dry-run, which checks extras.
const pipMinDryRun = "22.2"

// pipVenv is a virtual environment pip_package installs in, with the
// installer running as the owner of its directory.
type pipVenv struct {
	path      string
	python    string // <path>/bin/python
	installer string // "pip" or "uv"
	sc        scope  // the owner's
}

// errNoOwner is what venvAt says of a venv whose owner was deleted, after
// their uid.
var errNoOwner = errors.New("which no user has")

// errNotRoots is the error of a venv of root's that not only root can change.
type errNotRoots struct {
	venv, who string
	// above says that others can put another one there, managed that they can
	// change only what resources of the config manage in it, which a rebuild
	// keeps, and ignored that a python_venv for root leaves it as it is, since its
	// lifecycle ignores the owners.
	above, managed, ignored bool
}

func (e errNotRoots) Error() string {
	const kept = "as a new mode or owner would keep what others put there"
	const give = "; or give it to the user it is for, with user on its python_venv or with chown -R"
	switch {
	case e.above: // which no python_venv puts right
		return noPython(e.venv, e.who) + "delete it, and build it anew where only root can change it, " + kept + give
	case e.managed:
		return noPython(e.venv, e.who) + "another resource manages that: have it let only root change it, and name it in depends_on here"
	case e.ignored:
		return noPython(e.venv, e.who) + "take owners out of the ignore_changes of its python_venv, which then builds it anew, " + kept
	}
	return noPython(e.venv, e.who) + "build it anew, with a python_venv for root or after deleting it, " + kept + give
}

// notRoots is errNotRoots for venv, of which who can change something.
func notRoots(c *resource.Ctx, venv, who string) error {
	var o othersCheck
	above, err := o.way(filepath.Dir(venv))
	if err != nil {
		return err
	}
	others, err := o.env(venv, c.Managed)
	if err != nil {
		return err
	}
	s := itsVenv(c, venv)
	return errNotRoots{
		venv: venv, who: who, above: above != "", managed: others == "",
		ignored: s != nil && s.User == "root" && ignoresOwners(c, venv),
	}
}

// venvAt finds s's virtual environment. found is false when it has no
// pyvenv.cfg: not a venv, or not one yet. The owner of its directory must
// be a user, as whom its Python runs. A venv of root's whose Python someone else
// can change is found with errNotRoots.
func venvAt(c *resource.Ctx, s *PipPackageSpec) (v pipVenv, found bool, err error) {
	r, err := openRoot(s.Venv)
	if isGone(err) {
		return pipVenv{}, false, nil
	}
	if err != nil {
		return pipVenv{}, false, err
	}
	defer r.Close()
	if _, err := r.Lstat("pyvenv.cfg"); errors.Is(err, fs.ErrNotExist) {
		return pipVenv{}, false, nil
	} else if err != nil {
		return pipVenv{}, false, err
	}
	fi, err := r.Stat(".")
	if err != nil {
		return pipVenv{}, false, err
	}
	uid := statOf(fi).Uid
	if uid == 0 {
		who, err := new(othersCheck).env(s.Venv, nil)
		if err != nil {
			return pipVenv{}, false, err
		}
		if who != "" {
			return pipVenv{}, true, notRoots(c, s.Venv, who)
		}
	}
	owner := userName(uid)
	if owner == strconv.FormatUint(uint64(uid), 10) {
		return pipVenv{}, false, fmt.Errorf("%s is owned by uid %d, %w", s.Venv, uid, errNoOwner)
	}
	return pipVenv{
		path:      s.Venv,
		python:    filepath.Join(s.Venv, "bin", "python"),
		installer: s.Installer,
		sc:        scope{User: owner, Owner: account{Name: owner}},
	}, true, nil
}

// pythonProblem says why the venv's Python cannot run what is installed in
// it, "" when it can: bin/python is missing or a dangling link, as after
// its base Python went away, or it runs another minor version than the
// venv was made with, which looks for packages in another lib/pythonX.Y,
// as after a release upgrade of the host's Python. python_venv rebuilds
// such a venv. A pyvenv.cfg without a version it can read leaves only the
// first check.
func (v pipVenv) pythonProblem(c *resource.Ctx) (string, error) {
	_, err := os.Stat(v.python)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "its Python is gone: bin/python is missing or a broken link", nil
	}
	if err != nil {
		return "", err
	}
	cfg, err := parsePyvenvCfg(filepath.Join(v.path, "pyvenv.cfg"))
	if err != nil {
		return "", nil
	}
	runs, err := probePython(c, v.python, v.sc.User)
	if err != nil {
		return "", err
	}
	if runs != cfg.Version {
		return fmt.Sprintf("it was made with Python %s, and its bin/python now runs %s", cfg.Version, runs), nil
	}
	return "", nil
}

// needVenv is venvAt for what installs: no venv, a Python that cannot run
// its packages and a missing uv are errors.
func needVenv(c *resource.Ctx, s *PipPackageSpec) (pipVenv, error) {
	v, found, err := venvAt(c, s)
	if err != nil {
		return pipVenv{}, err
	}
	if !found {
		return pipVenv{}, fmt.Errorf("%s is not a virtual environment (no pyvenv.cfg): create it with python_venv", s.Venv)
	}
	if problem, err := v.pythonProblem(c); err != nil {
		return pipVenv{}, err
	} else if problem != "" {
		return pipVenv{}, fmt.Errorf("%s cannot run its packages: %s; rebuild it with python_venv", s.Venv, problem)
	}
	if s.Installer == "uv" {
		if _, err := uvVersion(c, v.sc); resource.CommandMissing(err) {
			return pipVenv{}, uvMissing(runtime.GOOS, v.sc.Owner.Name)
		} else if err != nil {
			return pipVenv{}, err
		}
	}
	return v, nil
}

// uvMissing is the error for a uv that owner, who owns the environment, does
// not have on the system goos. pip_package has no user to set.
func uvMissing(goos, owner string) error {
	if goos == "darwin" && owner == "root" {
		return uvTool.notForRoot(`Set installer = "pip", or build the environment for a user, with user on its python_venv, and install uv for that user first, with brew_package "uv" in depends_on`)
	}
	return uvTool.missingOn(goos, owner)
}

// tool is how logs name the installer: "pip" or "uv pip".
func (v pipVenv) tool() string {
	if v.installer == "uv" {
		return "uv pip"
	}
	return "pip"
}

// pipArgs are the arguments that run op through the installer: pip as
// "<python> -I -m pip <op> <args>", uv as "uv pip <op> --python <python>
// <args>", where read adds --no-config. -I keeps the owner's working
// directory and PYTHON* variables out of pip's Python.
func (v pipVenv) pipArgs(read bool, op string, args ...string) []string {
	if v.installer == "uv" {
		a := []string{"pip", op}
		if read {
			a = append(a, "--no-config")
		}
		return append(append(a, "--python", v.python), args...)
	}
	return append([]string{"-I", "-m", "pip", op}, args...)
}

// command runs op as the venv's owner. A read ignores the installer's
// configuration: pip loads no file when PIP_CONFIG_FILE is /dev/null.
func (v pipVenv) command(c *resource.Ctx, read bool, op string, args ...string) resource.Command {
	a := v.pipArgs(read, op, args...)
	if v.installer == "uv" {
		return uvCmd(c, v.sc, a...)
	}
	env := []string{"PIP_DISABLE_PIP_VERSION_CHECK=1", "PIP_NO_INPUT=1"}
	if read {
		env = append(env, "PIP_CONFIG_FILE=/dev/null")
	}
	return v.sc.command(v.python, a, env...)
}

// pipDist is an entry of pip list --format json.
type pipDist struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// parsePipList reads pip's or uv's list --format json.
func parsePipList(out string) ([]pipDist, error) {
	var l []pipDist
	if err := json.Unmarshal([]byte(out), &l); err != nil {
		return nil, fmt.Errorf("read the package list: %w", err)
	}
	return l, nil
}

// findDist is the entry whose PEP 503 name is name.
func findDist(l []pipDist, name string) (pipDist, bool) {
	for _, d := range l {
		if pep503(d.Name) == name {
			return d, true
		}
	}
	return pipDist{}, false
}

// pipCanDryRun reports whether a pip of version can check extras.
func pipCanDryRun(version string) bool {
	return version != "" && versionAtLeast(version, pipMinDryRun)
}

// pipState is what reading a package in a venv found.
type pipState struct {
	dist   pipDist
	exists bool
	// pip is the venv's pip version, from the same list; "" without pip.
	pip string
	// extrasMet is set when the spec has extras and their requirements are
	// met; extrasWhy says why not, as the installer put it, when it could
	// check.
	extrasMet bool
	extrasWhy string
}

// errNoPip is what list says of a venv without pip, after its path.
var errNoPip = errors.New("has no pip: set installer = \"uv\"")

// list is the venv's packages, as the installer lists them. In a venv
// without pip, installer pip gives errNoPip.
func (v pipVenv) list(c *resource.Ctx) ([]pipDist, error) {
	out, err := c.Output(v.command(c, true, "list", "--format", "json"))
	if err != nil {
		if v.installer == "pip" && strings.Contains(resource.Printed(err), "No module named pip") {
			return nil, fmt.Errorf("%s %w", v.path, errNoPip)
		}
		return nil, err
	}
	return parsePipList(out)
}

// read lists the venv's packages and finds s's; with extras set, it checks
// them offline with the installer's own resolver, which neither fetches
// nor installs anything without an index (config is ignored, so no
// find-links either).
func (v pipVenv) read(c *resource.Ctx, s *PipPackageSpec) (pipState, error) {
	l, err := v.list(c)
	if err != nil {
		return pipState{}, err
	}
	var st pipState
	if p, ok := findDist(l, "pip"); ok {
		st.pip = p.Version
	}
	if st.dist, st.exists = findDist(l, s.Name); !st.exists || len(s.Extras) == 0 {
		return st, nil
	}
	if v.installer == "pip" && !pipCanDryRun(st.pip) {
		return st, nil
	}
	dry := []string{"-q", "--dry-run", "--no-index"}
	if v.installer == "uv" {
		dry = []string{"--dry-run", "--offline", "--no-index"}
	}
	req := pyRequirement(s.Name, s.Extras, "", "")
	_, err = c.Run(v.command(c, true, "install", append(dry, req)...))
	var exit *exec.ExitError
	switch {
	case err == nil:
		st.extrasMet = true
	case errors.As(err, &exit):
		st.extrasWhy = err.Error()
	default:
		return pipState{}, err
	}
	return st, nil
}

// observed is st as Read reports it under s: the spec's version when the
// one installed matches it as == does.
func (st pipState) observed(s *PipPackageSpec) pipObserved {
	var o pipObserved
	if s.Version != "" {
		o.Version = st.dist.Version
		if pyVersionMatches(s.Version, st.dist.Version) {
			o.Version = s.Version
		}
	}
	if st.extrasMet {
		o.Extras = s.Extras
	}
	return o
}

func (pipImpl) Read(c *resource.Ctx, s *PipPackageSpec) (pipObserved, bool, error) {
	v, found, err := venvAt(c, s)
	if others, ok := errors.AsType[errNotRoots](err); ok {
		switch made, terr := madeAnew(c, s.Venv); {
		case terr != nil:
			return pipObserved{}, false, terr
		case made:
			return pipObserved{}, false, nil // the same apply rebuilds it first, empty
		case others.managed || givenAway(c, s.Venv):
			return s.readFiles() // the same apply may put it right first
		}
	}
	if err != nil || !found {
		return pipObserved{}, false, err
	}
	if problem, err := v.pythonProblem(c); err != nil || problem != "" {
		return pipObserved{}, false, err // the same apply may rebuild the venv
	}
	if v.installer == "uv" {
		if _, err := uvVersion(c, v.sc); resource.CommandMissing(err) {
			return s.readFiles() // the same apply may install uv
		} else if err != nil {
			return pipObserved{}, false, err
		}
	}
	st, err := v.read(c, s)
	if err != nil || !st.exists {
		return pipObserved{}, false, err
	}
	return st.observed(s), true, nil
}

// readFiles is Read where nothing can be run in the venv before the apply. A
// package that is there already is still not tend's, so it is found by its
// files; its extras read as not met until the installer can check them.
func (s *PipPackageSpec) readFiles() (pipObserved, bool, error) {
	version, exists := installedDists(s.Venv)[s.Name]
	if !exists {
		return pipObserved{}, false, nil
	}
	st := pipState{dist: pipDist{Name: s.Name, Version: version}}
	return st.observed(s), true, nil
}

// itsVenv is the python_venv in the config that manages venv, nil when none does.
func itsVenv(c *resource.Ctx, venv string) *PythonVenvSpec {
	for key, d := range c.Declared {
		if s, ok := d.(*PythonVenvSpec); ok && s.Path == venv && !c.Forgotten[key] {
			return s
		}
	}
	return nil
}

// givenAway reports whether a python_venv in the config gives venv to a user
// other than root, which the same apply then does first.
func givenAway(c *resource.Ctx, venv string) bool {
	s := itsVenv(c, venv)
	return s != nil && s.User != "root"
}

// ignoresOwners reports whether the python_venv of venv leaves it as it is when
// others can change it, since its lifecycle ignores the owners.
func ignoresOwners(c *resource.Ctx, venv string) bool {
	_, ok := c.Ignoring["python_venv "+venv]["owners"]
	return ok
}

// madeAnew reports whether a python_venv in the config rebuilds venv for root
// because others can change it, which the same apply then does first.
func madeAnew(c *resource.Ctx, venv string) (bool, error) {
	if s := itsVenv(c, venv); s == nil || s.User != "root" || ignoresOwners(c, venv) {
		return false, nil
	}
	taken, err := takenPython(c, venv, account{Name: "root"})
	return taken != "", err
}

func (pipImpl) Desired(c *resource.Ctx, s *PipPackageSpec) (pipObserved, error) {
	return pipObserved{Version: s.Version, Extras: s.Extras}, nil
}

// install runs the installer on s's requirement, with dependencies, and
// the installer's configuration (index, certificates). args come before
// the requirement. pip's ERROR: lines, which it prints and exits 0 on when
// what it installed conflicts with packages already there, are logged.
func (v pipVenv) install(c *resource.Ctx, req string, args ...string) error {
	c.Logf("%s install %s", v.tool(), req)
	out, err := c.Run(v.command(c, false, "install", append(installArgs(v.installer, args...), req)...))
	if err != nil {
		return err
	}
	if i := strings.Index(out, "ERROR:"); i >= 0 {
		c.Logf("%s", c.Shown(strings.TrimSpace(out[i:])))
	}
	return nil
}

// installArgs are an install's options, args after the installer's own:
// pip quiet; uv copying the files into the venv, where it would hardlink
// them to its cache, so that a file changed in the venv would change the
// cache too, and a reinstall would bring back the changed file.
func installArgs(installer string, args ...string) []string {
	if installer == "uv" {
		return append([]string{"--link-mode", "copy"}, args...)
	}
	return append([]string{"-q"}, args...)
}

// noCache makes the installer build and install what the source holds now,
// rather than a wheel its cache kept from an earlier build: pip keeps the
// wheel it built from an sdist under the sdist's URL, which a file rebuilt
// at the same path keeps, and both installers keep the wheel built from an
// index's sdist under that file, though native code in it was linked to
// libraries that changed since. What a trigger installs, and what comes
// from a source, are installed with it.
func noCache(installer string) []string {
	if installer == "uv" {
		return []string{"--no-cache"}
	}
	return []string{"--no-cache-dir"}
}

// sourceArgs are the options of an install of s: noCache when it is from a
// source, whose file or URL may hold another build than the last install's.
func sourceArgs(s *PipPackageSpec) []string {
	if s.Source == "" {
		return nil
	}
	return noCache(s.Installer)
}

// check reads the package after an install and fails unless it is as s
// wants: installed, at its version, with its extras.
func (v pipVenv) check(c *resource.Ctx, s *PipPackageSpec) error {
	st, err := v.read(c, s)
	if err != nil {
		return err
	}
	what := s.Source
	if what == "" {
		what = pyRequirement(s.Name, s.Extras, s.Version, "")
	}
	switch {
	case !st.exists:
		return fmt.Errorf("installing %s left no %s in %s", what, s.Name, v.path)
	case s.Version != "" && !pyVersionMatches(s.Version, st.dist.Version):
		return fmt.Errorf("%s installed %s %s, not version %s", what, s.Name, st.dist.Version, s.Version)
	case len(s.Extras) > 0 && !st.extrasMet && st.extrasWhy == "":
		return v.oldPip(c, st.pip)
	case len(s.Extras) > 0 && !st.extrasMet:
		return fmt.Errorf("the extras %s of %s in %s are not met after installing: %s", strings.Join(s.Extras, ", "), s.Name, v.path, st.extrasWhy)
	}
	return nil
}

// extrasCheckable fails, before anything is installed, when s has extras
// that the venv's pip, of version pip, cannot check after installing.
func (v pipVenv) extrasCheckable(c *resource.Ctx, s *PipPackageSpec, pip string) error {
	if v.installer != "pip" || len(s.Extras) == 0 || pipCanDryRun(pip) {
		return nil
	}
	return v.oldPip(c, pip)
}

// oldPip is the error for a pip that cannot check extras, with the remedy
// the venv's Python allows.
func (v pipVenv) oldPip(c *resource.Ctx, pip string) error {
	python, err := probePython(c, v.python, v.sc.User)
	if err != nil {
		return err
	}
	return oldPipError(pip, v.path, python)
}

// oldPipError says that pip in venv cannot check extras, and what to do
// on its Python (major.minor): add pip 24.3.1, which needs Python 3.8, or
// make the venv with a newer Python, since 3.6's last pip is 21.3.1.
func oldPipError(pip, venv, python string) error {
	msg := fmt.Sprintf("pip %s in %s cannot check extras (pip install --dry-run needs %s)", pip, venv, pipMinDryRun)
	if versionAtLeast(python, "3.8") {
		return fmt.Errorf("%s: add a pip_package for pip, version \"24.3.1\" or later, that this one depends on", msg)
	}
	return fmt.Errorf("%s, and its Python %s cannot run pip 24.3.1: make the venv with Python 3.8 or later, such as python3.12", msg, python)
}

// uninstall removes names from the venv; their dependencies stay.
func (v pipVenv) uninstall(c *resource.Ctx, names ...string) error {
	var args []string
	if v.installer == "pip" {
		args = []string{"-y"}
	}
	c.Logf("%s uninstall %s", v.tool(), strings.Join(names, " "))
	_, err := c.Run(v.command(c, false, "uninstall", append(args, names...)...))
	return err
}

// pipAdded are the names of the packages in after that before lacks.
func pipAdded(before, after []pipDist) []string {
	var added []string
	for _, d := range after {
		if _, ok := findDist(before, pep503(d.Name)); !ok {
			added = append(added, pep503(d.Name))
		}
	}
	return added
}

// uninstallNew uninstalls the packages that came since the list before was
// taken, dependencies included.
func (v pipVenv) uninstallNew(c *resource.Ctx, before []pipDist) error {
	after, err := v.list(c)
	if err != nil {
		return err
	}
	added := pipAdded(before, after)
	if len(added) == 0 {
		return nil
	}
	return v.uninstall(c, added...)
}

func (impl pipImpl) Create(c *resource.Ctx, s *PipPackageSpec, existing *pipObserved) (struct{}, error) {
	if existing != nil {
		if pipEqual(*existing, pipObserved{Version: s.Version, Extras: s.Extras}) {
			return struct{}{}, nil
		}
		return struct{}{}, impl.Update(c, s, *existing, struct{}{})
	}
	v, err := needVenv(c, s)
	if err != nil {
		return struct{}{}, err
	}
	before, err := v.list(c)
	if err != nil {
		return struct{}{}, err
	}
	pip, _ := findDist(before, "pip")
	if err := v.converge(c, s, pip.Version); err != nil {
		// A failed Create leaves nothing, so the next plan does not adopt
		// what it installed.
		if uerr := v.uninstallNew(c, before); uerr != nil {
			err = fmt.Errorf("%w; uninstalling what it installed in %s failed: %w", err, v.path, uerr)
		}
		return struct{}{}, err
	}
	return struct{}{}, nil
}

// pipEqual reports whether two observations are the same.
func pipEqual(a, b pipObserved) bool {
	return a.Version == b.Version && strings.Join(a.Extras, ",") == strings.Join(b.Extras, ",")
}

func (pipImpl) Update(c *resource.Ctx, s *PipPackageSpec, current pipObserved, _ struct{}) error {
	v, err := needVenv(c, s)
	if err != nil {
		return err
	}
	st, err := v.read(c, s)
	if err != nil {
		return err
	}
	return v.converge(c, st.keep(s, current), st.pip)
}

// keep is s with what current, what Read returns with the attributes the
// lifecycle ignores settled, has as s wants it, as st found it: an install
// for another attribute leaves an ignored one as it is. A version put there
// by hand is not the source's.
func (st pipState) keep(s *PipPackageSpec, current pipObserved) *PipPackageSpec {
	k := *s
	if s.Version != "" && current.Version == s.Version && !pyVersionMatches(s.Version, st.dist.Version) {
		k.Version, k.Source = st.dist.Version, ""
	}
	if slices.Equal(current.Extras, s.Extras) && !st.extrasMet {
		k.Extras = nil
	}
	return &k
}

// converge installs the package as s wants it in the venv, whose pip is of
// version pip. Without a version, no --upgrade: extras add their
// dependencies and leave the package's version alone.
func (v pipVenv) converge(c *resource.Ctx, s *PipPackageSpec, pip string) error {
	if err := v.extrasCheckable(c, s, pip); err != nil {
		return err
	}
	if err := v.install(c, pyRequirement(s.Name, s.Extras, s.Version, s.Source), sourceArgs(s)...); err != nil {
		return err
	}
	return v.check(c, s)
}

// Trigger reinstalls the package without its dependencies: a source
// rebuilt under the same version, native code after a library changed. A
// package that is gone, as from a venv its python_venv rebuilt in this
// apply, is installed with its dependencies, which went with it. Either
// is built anew, not taken from the installer's cache. One that a person installed
// from elsewhere than the index stays, with an error (keepsOrigin).
func (pipImpl) Trigger(c *resource.Ctx, s *PipPackageSpec) error {
	v, err := needVenv(c, s)
	if err != nil {
		return err
	}
	st, err := v.read(c, s)
	if err != nil {
		return err
	}
	if !st.exists {
		if err := v.install(c, pyRequirement(s.Name, s.Extras, s.Version, s.Source), noCache(v.installer)...); err != nil {
			return err
		}
		return v.check(c, s)
	}
	current := st.observed(s)
	if _, ok := c.Ignored["version"]; ok {
		current.Version = s.Version
	}
	if _, ok := c.Ignored["extras"]; ok {
		current.Extras = s.Extras
	}
	s = st.keep(s, current)
	if err := v.keepsOrigin(c, s); err != nil {
		return err
	}
	if !pipEqual(st.observed(s), pipObserved{Version: s.Version, Extras: s.Extras}) {
		// Not as the last apply left it: in a venv rebuilt in this apply,
		// a package installed before it brought it in as a dependency.
		// What it needs is installed too.
		if err := v.converge(c, s, st.pip); err != nil {
			return err
		}
	}
	if err := v.install(c, reinstallRequirement(s, st.dist.Version), reinstallArgs(v.installer, s.Name)...); err != nil {
		return err
	}
	return v.check(c, s)
}

// directURLScript prints the direct_url.json of the distribution whose PEP 503 name
// is its argument, or nothing: the first on sys.path is the one Python imports. It
// needs no importlib.metadata, which Python has from 3.8 on.
const directURLScript = `import os, re, sys
for site in filter(os.path.isdir, sys.path):
    for d in os.listdir(site):
        name, dash, rest = d.partition("-")
        if rest.endswith(".dist-info") and re.sub("[-_.]+", "-", name).lower() == sys.argv[1]:
            f = os.path.join(site, d, "direct_url.json")
            if os.path.isfile(f):
                sys.stdout.buffer.write(open(f, "rb").read())
            sys.exit()
`

// keepsOrigin fails when a reinstall of s, whose package is installed, would take
// one that came from a file, a URL or a repository from the index instead: s has no
// source. It looks with the venv's Python, run as its owner. An index that the
// installer was given is recorded nowhere.
func (v pipVenv) keepsOrigin(c *resource.Ctx, s *PipPackageSpec) error {
	if s.Source != "" {
		return nil
	}
	out, err := c.Output(v.sc.command(v.python, []string{"-I", "-c", directURLScript, s.Name}))
	if err != nil || out == "" {
		return err
	}
	origin, err := parseDirectURL(out)
	if err != nil {
		return fmt.Errorf("%s in %s: %w", s.Name, v.path, err)
	}
	return otherOrigin(c, s.Name, origin)
}

// reinstallRequirement is what a trigger reinstalls: s's requirement, at
// the installed version when s sets neither version nor source, so a
// reinstall never upgrades.
func reinstallRequirement(s *PipPackageSpec, installed string) string {
	version := s.Version
	if version == "" && s.Source == "" {
		version = installed
	}
	return pyRequirement(s.Name, s.Extras, version, s.Source)
}

// reinstallArgs make the installer reinstall name alone, built anew.
func reinstallArgs(installer, name string) []string {
	if installer == "uv" {
		return append([]string{"--reinstall-package", name, "--no-deps"}, noCache(installer)...)
	}
	return append([]string{"--force-reinstall", "--no-deps"}, noCache(installer)...)
}

// parseRequiredBy reads pip show's or uv pip show's Required-by line: the
// installed packages that need it. known is false without that line: pip
// prints it from version 10 on, and EL8's Python 3.6 venvs have pip 9.
func parseRequiredBy(out string) (by []string, known bool) {
	for line := range strings.Lines(out) {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "Required-by:")
		if !ok {
			continue
		}
		known = true
		for name := range strings.SplitSeq(rest, ",") {
			if name = strings.TrimSpace(name); name != "" {
				by = append(by, name)
			}
		}
	}
	return by, known
}

func (pipImpl) Delete(c *resource.Ctx, s *PipPackageSpec, _ struct{}) error {
	v, found, err := venvAt(c, s)
	if errors.Is(err, errNoOwner) {
		// Nobody is left to run the installer as.
		c.Logf("keeping %s: %v", s.Name, err)
		return nil
	}
	if _, ok := errors.AsType[errNotRoots](err); ok {
		// Root runs nothing in it, but it can go with the environment.
		made, merr := madeAnew(c, s.Venv)
		if made || c.Leaving[s.Venv] {
			c.Logf("%s goes with %s", s.Name, s.Venv)
			return nil
		}
		err = errors.Join(err, merr)
	}
	if err != nil || !found {
		return err
	}
	if problem, err := v.pythonProblem(c); err != nil || problem != "" {
		return err // such a venv is python_venv's to rebuild, empty
	}
	if s.Installer == "uv" {
		if _, err := uvVersion(c, v.sc); resource.CommandMissing(err) {
			return fmt.Errorf("uv is needed to remove pip_package %q: remove it before uv (depends_on), or forget it with a removed block (on_remove = \"forget\")", pipImpl{}.ID(s))
		} else if err != nil {
			return err
		}
	}
	st, err := v.read(c, &PipPackageSpec{Venv: s.Venv, Name: s.Name, Installer: s.Installer})
	if s.Name == "pip" && errors.Is(err, errNoPip) {
		return nil // gone already
	}
	if err != nil || !st.exists {
		return err
	}
	if s.Name == "pip" && runsPip(c, s.Venv) {
		c.Logf("keeping pip in %s: other pip_package resources run it", s.Venv)
		return nil
	}
	why, needed, err := v.whyKeep(c, s.Name, st.pip)
	if err != nil {
		return err
	}
	if why != "" {
		c.Logf("keeping %s in %s: %s", s.Name, s.Venv, why)
		if needed {
			kept := keptInRun(c)
			*kept = append(*kept, pipKept{v, s.Name})
		}
		return nil
	}
	if err := v.uninstall(c, s.Name); err != nil {
		return err
	}
	return v.release(c)
}

// runsPip reports whether a pip_package in the config, other than pip's
// own, runs venv's pip: without it, tend could not even read them.
func runsPip(c *resource.Ctx, venv string) bool {
	for _, d := range c.Declared {
		if s, ok := d.(*PipPackageSpec); ok && s.Venv == venv && s.Installer == "pip" && s.Name != "pip" {
			return true
		}
	}
	return false
}

// whyKeep says why name stays in the venv at removal, "" when nothing
// keeps it: other installed packages need it, or their extras do, and
// needed is then true, since a later removal in the run may change that;
// or the installer or Python cannot tell, which keeps it too: a package
// left behind is harmless, a dependency removed breaks the packages that
// need it. pip is the venv's pip version.
func (v pipVenv) whyKeep(c *resource.Ctx, name, pip string) (why string, needed bool, err error) {
	out, err := c.Output(v.command(c, true, "show", name))
	if err != nil {
		return "", false, err
	}
	by, known := parseRequiredBy(out)
	if !known {
		return fmt.Sprintf("pip %s cannot tell what needs it (pip show says from pip 10 on)", pip), false, nil
	}
	if len(by) == 0 {
		// Required-by leaves out what extras need, such as PySocks for
		// urllib3[socks].
		dists, known, err := v.dists(c)
		if err != nil {
			return "", false, err
		}
		if !known {
			return "its Python cannot tell what extras need it (importlib.metadata comes with Python 3.8)", false, nil
		}
		by = extrasNeeding(dists, name)
	}
	if len(by) == 0 {
		return "", false, nil
	}
	return strings.Join(by, ", ") + " needs it", true, nil
}

// pipKept is a package that a removal in this run kept in a venv because
// installed packages needed it. Its record went with that removal.
type pipKept struct {
	v    pipVenv
	name string
}

// keptInRun is the list of packages that removals in this run kept for
// others.
func keptInRun(c *resource.Ctx) *[]pipKept {
	return resource.RunValue[[]pipKept](c, "pip_package kept")
}

// release uninstalls, after an uninstall in v's venv, the packages that
// removals earlier in this run kept there for others and that nothing
// installed needs any more: what needed them left the config with them,
// and was removed after them, since records are removed in the reverse
// order of their creation, not of the packages' needs. Each uninstall may
// free others, so the list is gone through again after it.
func (v pipVenv) release(c *resource.Ctx) error {
	kept := keptInRun(c)
	for i := 0; i < len(*kept); i++ {
		k := (*kept)[i]
		if k.v.path != v.path {
			continue
		}
		l, err := k.v.list(c)
		if err != nil {
			return err
		}
		if _, ok := findDist(l, k.name); !ok {
			*kept = slices.Delete(*kept, i, i+1)
			i--
			continue
		}
		pip, _ := findDist(l, "pip")
		why, _, err := k.v.whyKeep(c, k.name, pip.Version)
		if err != nil {
			return err
		}
		if why != "" {
			continue
		}
		*kept = slices.Delete(*kept, i, i+1)
		c.Logf("removing %s in %s after all: what needed it is gone too", k.name, k.v.path)
		if err := k.v.uninstall(c, k.name); err != nil {
			return err
		}
		i = -1
	}
	return nil
}

// pyDist is a distribution installed in a venv: its name and its
// requirements, Requires-Dist lines such as
// "pysocks!=1.5.7,<2.0,>=1.5.6; extra == 'socks'".
type pyDist struct {
	Name     string   `json:"name"`
	Requires []string `json:"requires"`
}

// pyDistsScript prints the venv's distributions as JSON, with
// importlib.metadata, which Python has from 3.8 on; null without it.
const pyDistsScript = `import json
try:
    from importlib import metadata
except ImportError:
    print("null")
else:
    print(json.dumps([{"name": d.metadata.get("Name"), "requires": d.requires or []} for d in metadata.distributions()]))
`

// dists lists the distributions installed in the venv, with the venv's
// Python, run as its owner. known is false when that Python has no
// importlib.metadata.
func (v pipVenv) dists(c *resource.Ctx) (dists []pyDist, known bool, err error) {
	out, err := c.Output(v.sc.command(v.python, []string{"-I", "-c", pyDistsScript}))
	if err != nil {
		return nil, false, err
	}
	return parseDists(out)
}

// parseDists reads pyDistsScript's output.
func parseDists(out string) (dists []pyDist, known bool, err error) {
	var l *[]pyDist
	if err := json.Unmarshal([]byte(out), &l); err != nil {
		return nil, false, fmt.Errorf("read the installed distributions: %w", err)
	}
	if l == nil {
		return nil, false, nil
	}
	return *l, true, nil
}

var (
	// reqName is the name a requirement starts with (PEP 508).
	reqName = regexp.MustCompile(`^\s*([A-Za-z0-9][A-Za-z0-9._-]*)`)
	// reqExtra is an extra a requirement's marker names.
	reqExtra = regexp.MustCompile(`\bextra\s*==\s*["']([^"']+)["']`)
)

// extrasNeeding lists, as "urllib3[socks]", the extras of other
// distributions that require name (in PEP 503 form). Only the marker's
// extra counts: its other conditions, such as python_version, are not
// evaluated, and whether a person installed the extra is not recorded, so
// a package any extra might need stays. A distribution found again later
// on sys.path, as through EL's lib64 link to lib, counts once: the first
// is the one Python imports.
func extrasNeeding(dists []pyDist, name string) []string {
	var by []string
	seen := map[string]bool{name: true}
	for _, d := range dists {
		n := pep503(d.Name)
		if seen[n] {
			continue
		}
		seen[n] = true
		var extras []string
		for _, r := range d.Requires {
			m := reqName.FindStringSubmatch(r)
			if m == nil || pep503(m[1]) != name {
				continue
			}
			_, marker, _ := strings.Cut(r, ";")
			for _, e := range reqExtra.FindAllStringSubmatch(marker, -1) {
				extras = append(extras, pep503(e[1]))
			}
		}
		if len(extras) > 0 {
			slices.Sort(extras)
			by = append(by, d.Name+"["+strings.Join(slices.Compact(extras), ",")+"]")
		}
	}
	slices.Sort(by)
	return by
}
