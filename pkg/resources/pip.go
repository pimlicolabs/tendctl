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
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// PipPackageSpec is a Python package in a virtual environment.
type PipPackageSpec struct {
	Venv      string   `hcl:"venv" json:"venv" doc:"Absolute path of the virtual environment, such as python_venv.app.path. It must be a venv, with a pyvenv.cfg: tend never installs into a system Python. The installer runs as the owner of its directory."`
	Name      string   `hcl:"name" json:"name" doc:"Package name, such as \"requests\". Case and runs of \"-\", \"_\" and \".\" do not matter (PEP 503)."`
	Version   string   `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, as pip list shows it, such as \"2.32.3\" or \"1.0rc1\"; as with ==, \"1.0\" is also 1.0.0. Omit it to accept any version, so upgrades are not drift."`
	Extras    []string `hcl:"extras,optional" json:"extras,omitempty" doc:"Extras to install with it, such as [\"socks\"]: their dependencies are kept installed. Checking them needs pip 22.2 or later in the venv, or uv."`
	Source    string   `hcl:"source,optional" json:"source,omitempty" doc:"Install from this instead of the index: the absolute path of a wheel or sdist, such as a download resource's path, or a URL pip accepts, such as \"git+https://github.com/org/app@v1.2.0\". Set version to its version, so that a new source is installed, or list what makes it in triggers."`
	Installer string   `hcl:"installer,optional" json:"installer" doc:"\"pip\" runs the venv's own pip; \"uv\" runs uv pip, with the uv on the agent's PATH, for venvs without pip such as uv venv makes. Default \"pip\"."`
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

// pipData is the undo data of a pip_package.
type pipData struct {
	// Version is an adopted package's version when tend took it on; empty
	// for a package tend installed.
	Version string `json:"version,omitempty"`
}

type pipImpl struct{}

// PipPackage manages a Python package in a virtual environment.
var PipPackage = resource.Define[PipPackageSpec, pipObserved, pipData]("pip_package",
	"A Python package installed in a virtual environment, from the index or from a local file or URL, by pip or uv running as the owner of the environment's directory; never in a system Python, which Debian and Ubuntu protect (PEP 668). Removing it uninstalls a package tend installed, unless other installed packages or their extras need it, and leaves its dependencies; an adopted package stays, put back to the version it had if tend changed a version it set. A change in triggers reinstalls it: list the python_venv there, so a rebuilt environment gets it again.",
	false, pipImpl{})

func (pipImpl) ID(s *PipPackageSpec) string { return s.Venv + ": " + s.Name }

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

// venvAt finds s's virtual environment. found is false when it has no
// pyvenv.cfg: not a venv, or not one yet. The owner of its directory must
// be a user.
func venvAt(s *PipPackageSpec) (v pipVenv, found bool, err error) {
	_, err = os.Stat(filepath.Join(s.Venv, "pyvenv.cfg"))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return pipVenv{}, false, nil
	}
	if err != nil {
		return pipVenv{}, false, err
	}
	fi, err := os.Stat(s.Venv)
	if err != nil {
		return pipVenv{}, false, err
	}
	uid := fi.Sys().(*syscall.Stat_t).Uid
	owner := userName(uid)
	if owner == strconv.FormatUint(uint64(uid), 10) {
		return pipVenv{}, false, fmt.Errorf("%s is owned by uid %d, which no user has", s.Venv, uid)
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

// ready reports whether the installer can run: the venv's Python can run
// its packages, and uv is there for installer uv. When they cannot, Read
// reports the package absent: the same apply may rebuild the venv or
// install uv. An error is one other than that.
func (v pipVenv) ready(c *resource.Ctx) (bool, error) {
	if problem, err := v.pythonProblem(c); err != nil || problem != "" {
		return false, err
	}
	if v.installer == "uv" {
		if _, err := uvVersion(c); resource.CommandMissing(err) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	return true, nil
}

// needVenv is venvAt and ready for what installs: what they lack is an
// error.
func needVenv(c *resource.Ctx, s *PipPackageSpec) (pipVenv, error) {
	v, found, err := venvAt(s)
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
		if _, err := uvVersion(c); resource.CommandMissing(err) {
			return pipVenv{}, errUvMissing
		} else if err != nil {
			return pipVenv{}, err
		}
	}
	return v, nil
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

// list is the venv's packages, as the installer lists them.
func (v pipVenv) list(c *resource.Ctx) ([]pipDist, error) {
	out, err := c.Output(v.command(c, true, "list", "--format", "json"))
	if err != nil {
		if v.installer == "pip" && strings.Contains(err.Error(), "No module named pip") {
			return nil, fmt.Errorf("%s has no pip: set installer = \"uv\"", v.path)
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
	v, found, err := venvAt(s)
	if err != nil || !found {
		return pipObserved{}, false, err
	}
	if ok, err := v.ready(c); err != nil || !ok {
		return pipObserved{}, false, err
	}
	st, err := v.read(c, s)
	if err != nil || !st.exists {
		return pipObserved{}, false, err
	}
	return st.observed(s), true, nil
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
		c.Logf("%s", strings.TrimSpace(out[i:]))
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
// that the venv's pip, as the list l has it, cannot check after
// installing.
func (v pipVenv) extrasCheckable(c *resource.Ctx, s *PipPackageSpec, l []pipDist) error {
	if v.installer != "pip" || len(s.Extras) == 0 {
		return nil
	}
	p, _ := findDist(l, "pip")
	if pipCanDryRun(p.Version) {
		return nil
	}
	return v.oldPip(c, p.Version)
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

// pipChanges compares the venv's packages after an install with those
// before it: added are the names of the packages it brought, back the
// requirements, such as "six==1.16.0", that put back those it changed or
// removed.
func pipChanges(before, after []pipDist) (added, back []string) {
	for _, d := range after {
		if _, ok := findDist(before, pep503(d.Name)); !ok {
			added = append(added, pep503(d.Name))
		}
	}
	for _, d := range before {
		if a, ok := findDist(after, pep503(d.Name)); !ok || a.Version != d.Version {
			back = append(back, pyRequirement(pep503(d.Name), nil, d.Version, ""))
		}
	}
	return added, back
}

// rollback puts the venv's packages back as they were in before, the list
// taken before an install: it uninstalls the packages the install brought,
// its dependencies included, and installs again, without dependencies,
// the versions it changed.
func (v pipVenv) rollback(c *resource.Ctx, before []pipDist) error {
	after, err := v.list(c)
	if err != nil {
		return err
	}
	added, back := pipChanges(before, after)
	if len(added) > 0 {
		if err := v.uninstall(c, added...); err != nil {
			return err
		}
	}
	for _, req := range back {
		if err := v.install(c, req, "--no-deps"); err != nil {
			return err
		}
	}
	return nil
}

func (pipImpl) Create(c *resource.Ctx, s *PipPackageSpec, existing *pipObserved) (pipData, error) {
	v, err := needVenv(c, s)
	if err != nil {
		return pipData{}, err
	}
	before, err := v.list(c)
	if err != nil {
		return pipData{}, err
	}
	var d pipData
	if existing != nil {
		// Adopted. Read leaves out an unpinned version: the list has it.
		dist, _ := findDist(before, s.Name)
		d.Version = dist.Version
		if pipEqual(*existing, pipObserved{Version: s.Version, Extras: s.Extras}) {
			return d, nil
		}
	}
	if err := v.extrasCheckable(c, s, before); err != nil {
		return pipData{}, err
	}
	err = v.install(c, pyRequirement(s.Name, s.Extras, s.Version, s.Source), sourceArgs(s)...)
	if err == nil {
		err = v.check(c, s)
	}
	if err != nil {
		// A failed Create leaves nothing, so the next plan does not adopt
		// what it installed: the venv gets back the packages it had.
		if rerr := v.rollback(c, before); rerr != nil {
			return pipData{}, fmt.Errorf("%w; putting back the packages %s had failed: %w", err, v.path, rerr)
		}
		return pipData{}, err
	}
	return d, nil
}

// pipEqual reports whether two observations are the same.
func pipEqual(a, b pipObserved) bool {
	return a.Version == b.Version && strings.Join(a.Extras, ",") == strings.Join(b.Extras, ",")
}

func (pipImpl) Update(c *resource.Ctx, s *PipPackageSpec, _ pipObserved, _ pipData) error {
	v, err := needVenv(c, s)
	if err != nil {
		return err
	}
	l, err := v.list(c)
	if err != nil {
		return err
	}
	if err := v.extrasCheckable(c, s, l); err != nil {
		return err
	}
	// Without a version, no --upgrade: extras add their dependencies and
	// leave the package's version alone.
	if err := v.install(c, pyRequirement(s.Name, s.Extras, s.Version, s.Source), sourceArgs(s)...); err != nil {
		return err
	}
	return v.check(c, s)
}

// Trigger reinstalls the package without its dependencies: a source
// rebuilt under the same version, native code after a library changed. A
// package that is gone, as from a venv its python_venv rebuilt in this
// apply, is installed with its dependencies, which went with it. Either
// is built anew, not taken from the installer's cache.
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
	if err := v.install(c, reinstallRequirement(s, st.dist.Version), reinstallArgs(v.installer, s.Name)...); err != nil {
		return err
	}
	return v.check(c, s)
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

// pipRestores reports whether removing an adopted package puts back the
// version it had: the last applied spec set a version, one was recorded,
// and the package is installed at another.
func pipRestores(s *PipPackageSpec, d pipData, installed string, exists bool) bool {
	return s.Version != "" && d.Version != "" && exists && installed != d.Version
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

func (pipImpl) Delete(c *resource.Ctx, s *PipPackageSpec, d pipData) error {
	own := state.Owned // TODO(ownership): remove
	if own == state.Adopted && (s.Version == "" || d.Version == "") {
		return nil // nothing to put back
	}
	v, found, err := venvAt(s)
	if err != nil || !found {
		return err
	}
	if problem, err := v.pythonProblem(c); err != nil || problem != "" {
		return err // such a venv is python_venv's to rebuild, empty
	}
	if s.Installer == "uv" {
		if _, err := uvVersion(c); resource.CommandMissing(err) {
			return fmt.Errorf("uv is needed to remove pip_package %q: remove it before uv (depends_on), or set lifecycle { on_remove = \"forget\" }", pipImpl{}.ID(s))
		} else if err != nil {
			return err
		}
	}
	st, err := v.read(c, &PipPackageSpec{Venv: s.Venv, Name: s.Name, Installer: s.Installer})
	if err != nil || !st.exists {
		return err
	}
	if own == state.Adopted {
		if !pipRestores(s, d, st.dist.Version, st.exists) {
			return nil
		}
		if err := v.install(c, pyRequirement(s.Name, nil, d.Version, "")); err != nil {
			return fmt.Errorf("cannot restore %s %s in %s: %w; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", s.Name, d.Version, s.Venv, err)
		}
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
