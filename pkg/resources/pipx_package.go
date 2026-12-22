package resources

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// PipxPackageSpec is a Python application pipx installs in its own virtual
// environment, for every user or for one.
type PipxPackageSpec struct {
	Name        string   `hcl:"name" json:"name" doc:"Package name on the index, which pipx names the application by, such as \"black\". Case and runs of \"-\", \"_\" and \".\" do not matter (PEP 503)."`
	User        string   `hcl:"user,optional" json:"user,omitempty" doc:"Install it for this user: in pipx's home under ~/.local, with its commands in ~/.local/bin. Their home directory must exist. Omit it to install it for every user: in /opt/pipx, with its commands in /usr/local/bin."`
	Version     string   `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, as pip writes it, such as \"24.4.2\"; as with ==, \"24.4\" is also 24.4.0. Omit it to accept any version: pipx upgrade is not drift, and a reinstall keeps the version installed."`
	Source      string   `hcl:"source,optional" json:"source,omitempty" doc:"Install from this instead of the index: a URL with a host, such as \"git+https://github.com/psf/black@24.4.2\", or the absolute path of a wheel, sdist or project directory. A changed source reinstalls; set version too when the file at a path can change. Omit it to install from the index; a reinstall keeps the source pipx recorded."`
	Python      string   `hcl:"python,optional" json:"python,omitempty" doc:"Python to run it on: a command in PATH, such as \"python3.12\", or an absolute path. Omit it for pipx's default, the Python pipx itself runs on; a reinstall keeps the Python it runs on."`
	IncludeDeps bool     `hcl:"include_deps,optional" json:"include_deps,omitempty" doc:"Also link the commands of its dependencies, as \"ansible\" needs: its commands come from ansible-core."`
	Inject      []string `hcl:"inject,optional" json:"inject,omitempty" doc:"Packages injected into its environment besides it, such as plugins, by name: exactly these; one it already depends on counts as injected. Their commands are not linked. Default none."`
}

// pipxPythonName is a Python given as a command name: not a version such
// as "3.12", not an option.
var pipxPythonName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._+-]*$`)

func (s *PipxPackageSpec) Normalize() error {
	if err := checkPyName("name", s.Name); err != nil {
		return fmt.Errorf("%w: a version goes in version, a URL or path in source", err)
	}
	// pipx names the environment so.
	s.Name = pep503(s.Name)
	if s.User != "" {
		if err := checkAccountName("user", s.User); err != nil {
			return err
		}
	}
	if s.Version != "" {
		if err := checkPyVersion(s.Version); err != nil {
			return err
		}
	}
	if s.Source != "" {
		if err := checkPipxSource(s.Source); err != nil {
			return err
		}
	}
	if s.Python != "" {
		if err := checkPipxPython(s.Python); err != nil {
			return err
		}
	}
	inject, err := checkInject(s.Name, s.Inject)
	s.Inject = inject
	return err
}

// checkPipxSource accepts what checkSource does, but a URL without a host,
// such as file:///srv/x.whl: pipx 1.4 to 1.7 take a URL only with one
// (urlsplit's netloc), and say "Unable to parse package spec".
func checkPipxSource(source string) error {
	if err := checkSource(source); err != nil {
		return err
	}
	u, err := url.Parse(source)
	if strings.HasPrefix(source, "/") || err != nil || u.Host != "" {
		return nil
	}
	instead := "the path of the file or directory"
	if strings.EqualFold(u.Scheme, "file") && strings.HasPrefix(u.Path, "/") {
		instead = fmt.Sprintf("its path, %q,", u.Path)
	}
	return fmt.Errorf("source %q is a URL without a host, which pipx 1.4 to 1.7 cannot install: write %s instead", source, instead)
}

// checkPipxPython accepts a command name or an absolute, clean path.
func checkPipxPython(p string) error {
	if strings.Contains(p, "/") {
		if err := checkPath(p); err != nil {
			return fmt.Errorf("python: %w", err)
		}
		return nil
	}
	if !pipxPythonName.MatchString(p) {
		return fmt.Errorf("python %q must be a command name, such as \"python3.12\", or an absolute path", p)
	}
	return nil
}

// checkInject checks the packages to inject into name's environment and
// returns them normalized (PEP 503) and sorted; nil when there are none.
func checkInject(name string, inject []string) ([]string, error) {
	var out []string
	for _, p := range inject {
		if err := checkPyName("inject", p); err != nil {
			return nil, err
		}
		p = pep503(p)
		switch {
		case p == name:
			return nil, fmt.Errorf("inject lists %q, the application itself", p)
		case slices.Contains(out, p):
			return nil, fmt.Errorf("inject lists %q twice", p)
		}
		out = append(out, p)
	}
	slices.Sort(out)
	return out, nil
}

// pipxObserved holds what tend manages of an application: its version,
// source and Python only when the spec sets them, and what keeps it from
// running.
type pipxObserved struct {
	Version     string   `json:"version,omitempty"`
	Source      string   `json:"source,omitempty"`
	Python      string   `json:"python,omitempty"`
	IncludeDeps bool     `json:"include_deps"`
	Inject      []string `json:"inject,omitempty"`
	Problems    []string `json:"problems,omitempty"`
}

// pipxData is the undo data: empty for an application tend installed.
type pipxData struct {
	// Original is the path of a copy of an adopted application's
	// pipx_metadata.json, as pipx had recorded it: its sources and pip
	// arguments can hold credentials, which state keeps only in a backup
	// (conventions 3.8).
	Original string `json:"original,omitempty"`
}

// pipxRecord is what removal compares of how pipx recorded an application:
// what it installed it from, the version that gave, and what it added.
type pipxRecord struct {
	Source      string   // main_package.package_or_url
	Version     string   // main_package.package_version
	IncludeDeps bool     // main_package.include_dependencies
	Inject      []string // the names (PEP 503) of the injected packages, sorted
}

type pipxImpl struct{}

// PipxPackage manages a Python application pipx installs.
var PipxPackage = resource.Define[PipxPackageSpec, pipxObserved, pipxData]("pipx_package",
	"A Python application installed with pipx in its own virtual environment: for one user, with its commands in ~/.local/bin, or for every user, in /opt/pipx with its commands in /usr/local/bin (pipx --global's layout). pipx must be on PATH first. tend manages its version or source when set, its Python when set, whether its dependencies' commands are linked, the packages injected into it, and that it runs: an environment whose Python is gone or was upgraded, or whose commands are no longer linked, is reinstalled. A reinstall changes only what tend manages, and one that fails puts the environment back as it was. Removing an application tend installed uninstalls it; removing an adopted one reinstalls it as pipx had recorded it, if tend changed what it manages.",
	false, pipxImpl{})

func (pipxImpl) ID(s *PipxPackageSpec) string {
	if s.User != "" {
		return s.Name + " (user " + s.User + ")"
	}
	return s.Name
}

// The layout of pipx --global, which pipx before 1.5 lacks: tend sets it
// through pipx's variables for every user.
const (
	pipxGlobalHome = "/opt/pipx"
	pipxGlobalMan  = "/usr/local/share/man"
)

// pipxHome is where pipx keeps sc's applications: /opt/pipx for every
// user; for a user, pipx's own default, ~/.local/pipx when that is a
// directory (pipx 1.0's home, which later versions keep using), else
// ~/.local/share/pipx.
func pipxHome(sc scope) string {
	if sc.User == "" {
		return pipxGlobalHome
	}
	old := filepath.Join(sc.Prefix, "pipx")
	if fi, err := os.Stat(old); err == nil && fi.IsDir() {
		return old
	}
	return filepath.Join(sc.Prefix, "share", "pipx")
}

// pipxVenv is the environment pipx makes for the application name in sc.
func pipxVenv(sc scope, name string) string {
	return filepath.Join(pipxHome(sc), "venvs", name)
}

// pipxCommand runs pipx as sc's owner, with E9's clean environment: a user's
// pipx uses its default home; every user's, as root, gets --global's
// layout. Emoji stay out of its output.
func pipxCommand(sc scope, pipx string, args ...string) resource.Command {
	env := []string{"PIPX_USE_EMOJI=0", "USE_EMOJI=0"}
	if sc.User == "" {
		env = append([]string{"PIPX_HOME=" + pipxGlobalHome, "PIPX_BIN_DIR=" + sc.Bin, "PIPX_MAN_DIR=" + pipxGlobalMan}, env...)
	}
	return sc.command(pipx, args, env...)
}

// pipxRun runs pipx and logs it, with the credentials of URLs in its
// arguments and its errors replaced: removal reinstalls from what pipx
// recorded, which can hold them.
func pipxRun(c *resource.Ctx, sc scope, pipx string, args ...string) (string, error) {
	return pipxRunHeld(c, sc, pipx, "", args...)
}

// pipxRunHeld is pipxRun with what pip installs held to hold, a
// constraint such as "black==24.4.2", when it is set. The constraint
// reaches pip and uv through a constraints file in their environment, not
// pipx's arguments, so pipx records the install as it would without it.
func pipxRunHeld(c *resource.Ctx, sc scope, pipx, hold string, args ...string) (string, error) {
	cmd := pipxCommand(sc, pipx, args...)
	shown := pipxRedact(strings.Join(args, " "))
	if hold != "" {
		file, err := pipxConstraints(sc, hold)
		if err != nil {
			return "", err
		}
		defer os.Remove(file)
		cmd.Env = append(cmd.Env, "PIP_CONSTRAINT="+file, "UV_CONSTRAINT="+file)
		shown += ", held to " + hold
	}
	c.Logf("pipx %s", shown)
	out, err := c.Run(cmd)
	if err != nil {
		if msg := pipxRedact(err.Error()); msg != err.Error() {
			err = errors.New(msg)
		}
	}
	return out, err
}

// pipxConstraints writes hold to a constraints file in sc's pipx home,
// which sc's owner reads, and returns its path. A constraint holds no
// secret: everyone may read it.
func pipxConstraints(sc scope, hold string) (string, error) {
	f, err := os.CreateTemp(pipxHome(sc), ".tend-constraints-*.txt")
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(hold + "\n")
	if err == nil {
		err = f.Chmod(0o644)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// pipxMetadata is what tend reads of pipx_metadata.json: these fields are
// alike from pipx 1.0 (metadata 0.2) to 1.22 (0.13).
type pipxMetadata struct {
	MainPackage      pipxPackage            `json:"main_package"`
	InjectedPackages map[string]pipxPackage `json:"injected_packages"`
	// VenvArgs are venv's arguments: ["--system-site-packages"] or none.
	VenvArgs []string `json:"venv_args"`
}

type pipxPackage struct {
	Package             string   `json:"package"`
	PackageOrURL        string   `json:"package_or_url"`
	PackageVersion      string   `json:"package_version"`
	PipArgs             []string `json:"pip_args"`
	IncludeDependencies bool     `json:"include_dependencies"`
	IncludeApps         bool     `json:"include_apps"`
	Apps                []string `json:"apps"`
	AppsOfDependencies  []string `json:"apps_of_dependencies"`
	Suffix              string   `json:"suffix"`
}

// parsePipxMetadata parses a pipx_metadata.json; one without a main
// package is an error.
func parsePipxMetadata(b []byte) (pipxMetadata, error) {
	var m pipxMetadata
	if err := json.Unmarshal(b, &m); err != nil {
		return pipxMetadata{}, err
	}
	if m.MainPackage.Package == "" {
		return pipxMetadata{}, errors.New("no main package")
	}
	return m, nil
}

// readPipxMetadata reads venv's pipx_metadata.json. ok is false when it is
// missing or unreadable, as an interrupted install leaves it.
func readPipxMetadata(venv string) (m pipxMetadata, ok bool) {
	b, exists, err := readText(filepath.Join(venv, "pipx_metadata.json"))
	if err != nil || !exists {
		return pipxMetadata{}, false
	}
	m, err = parsePipxMetadata(b)
	return m, err == nil
}

// check refuses an environment that does not hold name as pipx installs
// it: another package, or one installed with a suffix.
func (m pipxMetadata) check(venv, name string) error {
	mp := m.MainPackage
	if mp.Suffix != "" {
		return fmt.Errorf("%s holds %s installed with --suffix %s: pipx's --suffix is not supported", venv, mp.Package, mp.Suffix)
	}
	if pep503(mp.Package) != name {
		return fmt.Errorf("%s holds %s, not %s", venv, mp.Package, name)
	}
	return nil
}

// injected is the names of the packages injected, normalized and sorted;
// nil when there are none.
func (m pipxMetadata) injected() []string {
	var names []string
	for name := range m.InjectedPackages {
		names = append(names, pep503(name))
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// injectedAs is the package injected under name (PEP 503), as pipx
// recorded it.
func (m pipxMetadata) injectedAs(name string) (pipxPackage, bool) {
	for key, p := range m.InjectedPackages {
		if pep503(key) == name {
			return p, true
		}
	}
	return pipxPackage{}, false
}

// record is how pipx recorded the application.
func (m pipxMetadata) record() *pipxRecord {
	mp := m.MainPackage
	return &pipxRecord{Source: mp.PackageOrURL, Version: mp.PackageVersion, IncludeDeps: mp.IncludeDependencies, Inject: m.injected()}
}

// pipxEnv is what an application's environment holds, read without
// running pipx.
type pipxEnv struct {
	Meta    pipxMetadata
	HasMeta bool
	// Python is pyvenv.cfg's major.minor, "" when it cannot be read.
	Python string
	// Interpreter is the Python the environment was made with, which a
	// reinstall keeps when the spec sets none: what bin/python links to,
	// "" when it does not run as the environment was built for.
	Interpreter string
	Problems    []string
	// Installed holds the names (PEP 503) of the distributions installed
	// in its site-packages.
	Installed map[string]bool
}

// inspectPipx reads the environment venv that pipx made for name in sc:
// its metadata, the Python it was built for, and what keeps it from
// running. bin/python runs as sc's owner, never as root in a user's tree.
func inspectPipx(c *resource.Ctx, sc scope, name, venv string) (pipxEnv, error) {
	var e pipxEnv
	if e.Meta, e.HasMeta = readPipxMetadata(venv); e.HasMeta {
		if err := e.Meta.check(venv, name); err != nil {
			return pipxEnv{}, err
		}
	} else {
		e.Problems = append(e.Problems, venv+" has no readable pipx_metadata.json")
	}
	cfg, cfgErr := parsePyvenvCfg(filepath.Join(venv, "pyvenv.cfg"))
	if cfgErr == nil {
		e.Python = cfg.Version
	}
	problem, err := pipxPythonProblem(c, sc, venv, cfg.Version, cfgErr)
	if err != nil {
		return pipxEnv{}, err
	}
	if problem != "" {
		e.Problems = append(e.Problems, problem)
	} else {
		e.Interpreter = pipxInterpreter(venv)
	}
	if e.HasMeta {
		e.Problems = append(e.Problems, pipxAppProblems(sc.Bin, venv, name, e.Meta.MainPackage)...)
	}
	e.Installed = pipxInstalled(venv)
	return e, nil
}

// pipxInstalled is the set of the names (PEP 503) of the distributions
// installed in venv's site-packages, as pip names their .dist-info and
// .egg-info directories: what pipx 1.7 and later count as there already
// when asked to inject one.
func pipxInstalled(venv string) map[string]bool {
	installed := map[string]bool{}
	dirs, _ := filepath.Glob(filepath.Join(venv, "lib", "python*", "site-packages"))
	for _, dir := range dirs {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			base, ok := strings.CutSuffix(e.Name(), ".dist-info")
			if !ok {
				base, ok = strings.CutSuffix(e.Name(), ".egg-info")
			}
			if !ok {
				continue
			}
			name, _, _ := strings.Cut(base, "-")
			installed[pep503(name)] = true
		}
	}
	return installed
}

// pipxPythonProblem says what keeps venv's Python from running: gone, a
// pyvenv.cfg it cannot use, failing, or another version than the one
// the environment was built for (built, or cfgErr when pyvenv.cfg cannot
// be read).
func pipxPythonProblem(c *resource.Ctx, sc scope, venv, built string, cfgErr error) (string, error) {
	python := filepath.Join(venv, "bin", "python")
	fi, err := lstat(python)
	switch {
	case err != nil:
		return "", err
	case fi == nil:
		return "its Python is gone: bin/python is missing", nil
	}
	if _, err := os.Stat(python); errors.Is(err, fs.ErrNotExist) {
		return "its Python is gone: bin/python is a broken link", nil
	}
	runs, err := probePython(c, python, sc.Owner.Name)
	switch {
	case err != nil:
		return "bin/python fails: " + pipxFailure(python, err), nil
	case errors.Is(cfgErr, fs.ErrNotExist):
		return "its pyvenv.cfg is missing", nil
	case cfgErr != nil:
		return cfgErr.Error(), nil
	case runs != built:
		return fmt.Sprintf("built for Python %s, runs %s", built, runs), nil
	}
	return "", nil
}

// pipxInterpreter is the Python outside venv that its bin/python leads
// to, as venv linked it, such as /usr/bin/python3.12: the links inside
// venv are followed, the first one outside is not. "" when bin/python is
// not a link.
func pipxInterpreter(venv string) string {
	p := filepath.Join(venv, "bin", "python")
	for range 8 {
		target, err := os.Readlink(p)
		if err != nil {
			return ""
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(p), target)
		}
		if !strings.HasPrefix(target, venv+"/") {
			return target
		}
		p = target
	}
	return ""
}

// pipxFailure is a command's error on one line: how it failed, without
// the command's name, and the last line it printed.
func pipxFailure(name string, err error) string {
	lines := strings.Split(strings.TrimSpace(err.Error()), "\n")
	msg := strings.TrimPrefix(lines[0], name+": ")
	if len(lines) > 1 {
		msg += ": " + strings.TrimSpace(lines[len(lines)-1])
	}
	return msg
}

// pipxAppProblems lists the commands of the application name, whose
// environment is venv, that are not linked in bin as pipx links them:
// its own, and its dependencies' when it includes them.
func pipxAppProblems(bin, venv, name string, mp pipxPackage) []string {
	apps := slices.Clone(mp.Apps)
	if mp.IncludeDependencies {
		apps = append(apps, mp.AppsOfDependencies...)
	}
	slices.Sort(apps)
	var problems []string
	for _, app := range slices.Compact(apps) {
		// A name pipx could not have linked.
		if app == "" || app == "." || app == ".." || strings.Contains(app, "/") {
			continue
		}
		link := filepath.Join(bin, app)
		switch fi, err := lstat(link); {
		case err == nil && fi == nil:
			problems = append(problems, link+" is missing")
		case err != nil || !pipxLinks(link, filepath.Join(venv, "bin", app), fi):
			problems = append(problems, link+" is not "+name+"'s command")
		}
	}
	return problems
}

// pipxLinks reports whether link, whose Lstat is fi, is a symlink to the
// command want: as pipx writes it, or to the same file through other
// links.
func pipxLinks(link, want string, fi os.FileInfo) bool {
	if fi.Mode()&fs.ModeSymlink == 0 {
		return false
	}
	if target, err := os.Readlink(link); err == nil && target == want {
		return true
	}
	a, errA := os.Stat(link)
	b, errB := os.Stat(want)
	return errA == nil && errB == nil && os.SameFile(a, b)
}

// findPipxEnv reads name's environment in sc; ok is false when there is
// none. Anything else than a directory at its path is an error.
func findPipxEnv(c *resource.Ctx, sc scope, name string) (e pipxEnv, ok bool, err error) {
	venv := pipxVenv(sc, name)
	fi, err := lstat(venv)
	switch {
	case err != nil || fi == nil:
		return pipxEnv{}, false, err
	case !fi.IsDir():
		return pipxEnv{}, false, fmt.Errorf("%s is not a directory: remove it, so pipx can install %s there", venv, name)
	}
	e, err = inspectPipx(c, sc, name, venv)
	return e, err == nil, err
}

// observePipx is what Read shows of e under s: version, source and Python
// only when s sets them; the spec's version when the one installed matches
// it as == does; the source with the credentials of a URL replaced.
// A package to inject that is installed already, as a dependency, counts as
// injected: pipx 1.7 and later inject nothing then, and record nothing.
func observePipx(s *PipxPackageSpec, e pipxEnv) pipxObserved {
	o := pipxObserved{Problems: e.Problems}
	if s.Python != "" {
		o.Python = e.Python
	}
	if !e.HasMeta {
		return o
	}
	mp := e.Meta.MainPackage
	if s.Version != "" {
		o.Version = mp.PackageVersion
		if pyVersionMatches(s.Version, mp.PackageVersion) {
			o.Version = s.Version
		}
	}
	if s.Source != "" {
		o.Source = pipxRedact(pipxSourceAs(s.Source, mp.PackageOrURL))
	}
	o.IncludeDeps = mp.IncludeDependencies
	o.Inject = e.Meta.injected()
	for _, p := range s.Inject {
		if e.Installed[p] && !slices.Contains(o.Inject, p) {
			o.Inject = append(o.Inject, p)
		}
	}
	slices.Sort(o.Inject)
	return o
}

// pipxURLUserinfo finds the user information of the URLs in a text: up to
// the last "@" of the authority.
var pipxURLUserinfo = regexp.MustCompile(`\b([A-Za-z][A-Za-z0-9+.-]*)://([^/?#\s]*)@`)

// pipxRedact is text with the credentials of its URLs replaced by "****",
// as pip shows them: a password, and any user name of an http or https URL
// (https://<token>@host), as hasCredentials finds them. pipx records a
// source as it was given, credentials and all.
func pipxRedact(text string) string {
	return pipxURLUserinfo.ReplaceAllStringFunc(text, func(m string) string {
		sub := pipxURLUserinfo.FindStringSubmatch(m)
		scheme, info := sub[1], sub[2]
		user, _, password := strings.Cut(info, ":")
		web := strings.ToLower(scheme)
		switch {
		case password:
			return scheme + "://" + user + ":****@"
		case user != "" && (strings.HasSuffix(web, "http") || strings.HasSuffix(web, "https")):
			return scheme + "://****@"
		}
		return m
	})
}

// pipxSourceAs is the source pipx recorded, as the spec writes it when it
// is the same: pipx records a path with its links resolved. A file gone
// since has its directory resolved.
func pipxSourceAs(spec, recorded string) string {
	if recorded == spec || !strings.HasPrefix(spec, "/") {
		return recorded
	}
	real, err := filepath.EvalSymlinks(spec)
	if err != nil {
		dir, derr := filepath.EvalSymlinks(filepath.Dir(spec))
		real, err = filepath.Join(dir, filepath.Base(spec)), derr
	}
	if err == nil && real == recorded {
		return spec
	}
	return recorded
}

func (pipxImpl) Read(c *resource.Ctx, s *PipxPackageSpec) (pipxObserved, bool, error) {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return pipxObserved{}, false, err
	}
	e, ok, err := findPipxEnv(c, sc, s.Name)
	if err != nil || !ok {
		return pipxObserved{}, false, err
	}
	return observePipx(s, e), true, nil
}

func (pipxImpl) Desired(c *resource.Ctx, s *PipxPackageSpec) (pipxObserved, error) {
	o := pipxObserved{Version: s.Version, Source: s.Source, IncludeDeps: s.IncludeDeps, Inject: s.Inject}
	if s.Python == "" {
		return o, nil
	}
	owner := "root"
	if s.User != "" {
		owner = s.User
	}
	v, err := probePython(c, s.Python, owner)
	switch {
	case resource.UserMissing(err):
		o.Python = s.Python + " (user " + s.User + " does not exist yet)"
	case resource.CommandMissing(err):
		o.Python = s.Python + " (not installed yet)"
	case err != nil:
		return pipxObserved{}, err
	default:
		o.Python = v
	}
	return o, nil
}

// pipxTarget is what pipx installs: the source, else the pinned version,
// else the name.
func pipxTarget(s *PipxPackageSpec) string {
	switch {
	case s.Source != "":
		return s.Source
	case s.Version != "":
		return s.Name + "==" + s.Version
	}
	return s.Name
}

// pipxInstalledRe finds the package pipx install installed in its output,
// as pipx 1.0 to 1.22 print it.
var pipxInstalledRe = regexp.MustCompile(`(?m)^\s*installed package (\S+) `)

// parseInstalledPackage is the package pipx install says it installed, ""
// when it says none.
func parseInstalledPackage(out string) string {
	if m := pipxInstalledRe.FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return ""
}

// findPipx finds pipx on the agent's PATH (E8) and, when s sets python,
// checks that it is installed.
func findPipx(c *resource.Ctx, sc scope, s *PipxPackageSpec) (string, error) {
	pipx, ok := sc.lookTool("pipx")
	if !ok {
		return "", errors.New("pipx is not installed: install it first, with an apt_package or dnf_package in depends_on")
	}
	if s.Python != "" {
		_, err := probePython(c, s.Python, sc.Owner.Name)
		if resource.CommandMissing(err) {
			return "", fmt.Errorf("%s is not installed: install it first, with an apt_package or dnf_package in depends_on", s.Python)
		}
		if err != nil {
			return "", err
		}
	}
	return pipx, nil
}

// pipxPut runs pipx install with args, whose last is the target, for the
// application name, held to hold when set (pipxRunHeld). When the install
// leaves no environment of that name, the target held another package,
// which pipx installed under its own name: it is uninstalled again, and
// that is the error.
func pipxPut(c *resource.Ctx, sc scope, pipx, name, hold string, args []string) error {
	out, err := pipxRunHeld(c, sc, pipx, hold, args...)
	if err != nil {
		return err
	}
	if fi, err := lstat(pipxVenv(sc, name)); err != nil {
		return err
	} else if fi == nil {
		return pipxOtherPackage(c, sc, pipx, name, args[len(args)-1], out)
	}
	return nil
}

// pipxOtherPackage is the error for an install of target that left no
// environment named name: target holds another package, which is
// uninstalled again, or pipx installed nothing.
func pipxOtherPackage(c *resource.Ctx, sc scope, pipx, name, target, out string) error {
	pkg := parseInstalledPackage(out)
	if pkg == "" || pep503(pkg) == name {
		return fmt.Errorf("pipx install %s installed no %s:\n%s", pipxRedact(target), name, pipxRedact(strings.TrimSpace(out)))
	}
	if _, err := pipxRun(c, sc, pipx, "uninstall", pep503(pkg)); err != nil {
		c.Logf("cannot uninstall %s: %v", pkg, err)
	}
	return fmt.Errorf("source %s holds package %s, not %s", pipxRedact(target), pkg, name)
}

// pipxInstall installs the application s names as rec records it, on
// python (pipx's default when ""), then injects each package rec records
// that it does not depend on already, then checks it. Callers remove what
// a failure leaves.
func pipxInstall(c *resource.Ctx, sc scope, pipx string, s *PipxPackageSpec, rec pipxMetadata, python string) error {
	steps := pipxSteps(s.Name, python, rec)
	if err := pipxPut(c, sc, pipx, s.Name, steps[0].Hold, steps[0].Args); err != nil {
		return err
	}
	o, _, err := pipxImpl{}.Read(c, s)
	if err != nil {
		return err
	}
	for _, inject := range steps[1:] {
		if slices.Contains(o.Inject, inject.Package) {
			continue
		}
		if _, err := pipxRunHeld(c, sc, pipx, inject.Hold, inject.Args...); err != nil {
			return err
		}
	}
	return pipxCheck(c, sc, s, steps[0].Args[len(steps[0].Args)-1])
}

// pipxInstallRecord is how to install the application s names: as s sets
// it, and for what s leaves to pipx as pipx recorded it now (nil when
// there is no record), so that a reinstall changes nothing tend does not
// manage. Kept from now: the source and the version installed, unless s
// sets a source or another version (a new version keeps the source's
// extras); the pip and venv arguments; and the source, version and
// options of each package s injects that pipx injected.
func pipxInstallRecord(s *PipxPackageSpec, now *pipxMetadata) pipxMetadata {
	main := pipxPackage{Package: s.Name, PackageOrURL: pipxTarget(s), PackageVersion: s.Version, IncludeDependencies: s.IncludeDeps}
	rec := pipxMetadata{InjectedPackages: map[string]pipxPackage{}}
	if now != nil {
		nm := now.MainPackage
		main.PipArgs, rec.VenvArgs = nm.PipArgs, now.VenvArgs
		switch {
		case s.Source != "" || nm.PackageOrURL == "":
		case s.Version == "" || pyVersionMatches(s.Version, nm.PackageVersion):
			main.PackageOrURL, main.PackageVersion = nm.PackageOrURL, nm.PackageVersion
		default:
			main.PackageOrURL = s.Name + pipxExtras(nm.PackageOrURL) + "==" + s.Version
		}
	}
	rec.MainPackage = main
	for _, p := range s.Inject {
		q := pipxPackage{PackageOrURL: p}
		if now != nil {
			if r, ok := now.injectedAs(p); ok {
				q = r
			}
		}
		rec.InjectedPackages[p] = q
	}
	return rec
}

// pipxLacking is what of the packages to inject is not among those there.
// pipx is never asked to inject one there already: pipx 1.21 refuses
// several packages of which one is installed without a recorded source.
func pipxLacking(inject, there []string) []string {
	var lacking []string
	for _, p := range inject {
		if !slices.Contains(there, p) {
			lacking = append(lacking, p)
		}
	}
	return lacking
}

// pipxCheck checks the application s names after pipx changed it: there,
// at s's version when set, with its commands linked and what s injects.
// target is what pipx installed it from, which pipx's record can have
// given, credentials and all.
func pipxCheck(c *resource.Ctx, sc scope, s *PipxPackageSpec, target string) error {
	o, ok, err := pipxImpl{}.Read(c, s)
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("pipx install %s left no %s", pipxRedact(target), pipxVenv(sc, s.Name))
	case s.Version != "" && o.Version != s.Version:
		return fmt.Errorf("%s installed version %s, not %s", pipxRedact(target), o.Version, s.Version)
	case len(o.Problems) > 0:
		return pipxProblemsError(o.Problems)
	}
	if lacking := pipxLacking(s.Inject, o.Inject); len(lacking) > 0 {
		return fmt.Errorf("pipx did not inject %s into %s", strings.Join(lacking, ", "), s.Name)
	}
	return nil
}

// pipxRemove uninstalls name when its environment is there, after a
// failed create; its own failure is only logged.
func pipxRemove(c *resource.Ctx, sc scope, pipx, name string) {
	if fi, err := lstat(pipxVenv(sc, name)); err != nil || fi == nil {
		return
	}
	if _, err := pipxRun(c, sc, pipx, "uninstall", name); err != nil {
		c.Logf("cannot uninstall %s: %v", name, err)
	}
}

// pipxProblemsError names what keeps a new install from running. pipx
// links no command over a file another application or a person put there,
// and still succeeds.
func pipxProblemsError(problems []string) error {
	msg := strings.Join(problems, "; ")
	for _, p := range problems {
		if strings.HasSuffix(p, "'s command") {
			return errors.New(msg + ": remove what is there, or the application that provides it")
		}
	}
	return errors.New(msg)
}

func (pipxImpl) Create(c *resource.Ctx, s *PipxPackageSpec, existing *pipxObserved) (pipxData, error) {
	sc, err := needScope(c, s.User)
	if err != nil {
		return pipxData{}, err
	}
	if existing != nil {
		return pipxAdopt(c, sc, s, *existing)
	}
	pipx, err := findPipx(c, sc, s)
	if err != nil {
		return pipxData{}, err
	}
	if err := pipxInstall(c, sc, pipx, s, pipxInstallRecord(s, nil), s.Python); err != nil {
		// A failed create leaves nothing (conventions 3.11).
		pipxRemove(c, sc, pipx, s.Name)
		return pipxData{}, err
	}
	return pipxData{}, nil
}

// pipxAdopt takes on the application installed already: it records how
// pipx installed it, then converges it.
func pipxAdopt(c *resource.Ctx, sc scope, s *PipxPackageSpec, existing pipxObserved) (pipxData, error) {
	var d pipxData
	b, exists, err := readText(filepath.Join(pipxVenv(sc, s.Name), "pipx_metadata.json"))
	if _, perr := parsePipxMetadata(b); err == nil && exists && perr == nil {
		if d.Original, err = pipxBackup(c, pipxImpl{}.ID(s), b); err != nil {
			return pipxData{}, err
		}
	}
	if err := pipxAdoptConverge(c, sc, s, existing); err != nil {
		// Put back as it was: the backup is not needed.
		pipxDropBackup(d)
		return pipxData{}, err
	}
	return d, nil
}

// pipxAdoptConverge brings the adopted application to s.
func pipxAdoptConverge(c *resource.Ctx, sc scope, s *PipxPackageSpec, existing pipxObserved) error {
	want, err := pipxImpl{}.Desired(c, s)
	if err != nil {
		return err
	}
	if missing, ok := pipxInjectOnly(existing, want); ok && len(missing) == 0 {
		return nil
	}
	pipx, err := findPipx(c, sc, s)
	if err != nil {
		return err
	}
	return pipxConverge(c, sc, pipx, s, existing, want)
}

func (pipxImpl) Update(c *resource.Ctx, s *PipxPackageSpec, current pipxObserved, _ pipxData) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	want, err := pipxImpl{}.Desired(c, s)
	if err != nil {
		return err
	}
	pipx, err := findPipx(c, sc, s)
	if err != nil {
		return err
	}
	return pipxConverge(c, sc, pipx, s, current, want)
}

// pipxInjectOnly returns the packages to inject when injecting them is all
// that current lacks of want; ok is false when anything else differs.
func pipxInjectOnly(current, want pipxObserved) (missing []string, ok bool) {
	if len(current.Problems) > 0 || current.Version != want.Version || current.Source != want.Source ||
		current.Python != want.Python || current.IncludeDeps != want.IncludeDeps {
		return nil, false
	}
	for _, p := range current.Inject {
		if !slices.Contains(want.Inject, p) {
			return nil, false
		}
	}
	return pipxLacking(want.Inject, current.Inject), true
}

// pipxBackup keeps b, an adopted application's pipx_metadata.json, among
// the backups, and returns its path.
func pipxBackup(c *resource.Ctx, id string, b []byte) (string, error) {
	if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
		return "", err
	}
	p := backupPath(c, "pipx_package "+id, "pipx_metadata.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		return "", fmt.Errorf("back up pipx's record of %s: %w", id, err)
	}
	return p, nil
}

// pipxConverge brings the application from current to want: it injects
// what is missing when that is all, and otherwise reinstalls it, since
// pipx 1.0 has no uninject and pipx reinstall keeps the old target. The
// reinstall changes only what s manages: the rest stays as pipx recorded
// it (pipxInstallRecord), on the Python it runs on unless s sets one. A
// reinstall that fails puts the old environment back (conventions 3.11).
// An inject that fails leaves what pipx injected before the failing
// package (pipx 1.4 to 1.7), each one the spec lists.
func pipxConverge(c *resource.Ctx, sc scope, pipx string, s *PipxPackageSpec, current, want pipxObserved) error {
	if missing, ok := pipxInjectOnly(current, want); ok {
		if len(missing) == 0 {
			return nil
		}
		if _, err := pipxRun(c, sc, pipx, append([]string{"inject", s.Name}, missing...)...); err != nil {
			return err
		}
		return pipxCheck(c, sc, s, pipxTarget(s))
	}
	e, _, err := findPipxEnv(c, sc, s.Name)
	if err != nil {
		return err
	}
	var now *pipxMetadata
	if e.HasMeta {
		now = &e.Meta
	}
	rec, python := pipxInstallRecord(s, now), cmp.Or(s.Python, e.Interpreter)
	return pipxReplace(c, sc, s.Name, func() error { return pipxInstall(c, sc, pipx, s, rec, python) })
}

// pipxAside is where the environment of the application name waits while
// tend replaces it: in pipx's home, beside the venvs pipx looks in.
func pipxAside(sc scope, name string) string {
	return filepath.Join(pipxHome(sc), ".tend-replaced-"+name)
}

// pipxReplace replaces the environment of the application name with what
// install makes. Its links are removed first, as pipx uninstall removes
// them, so the new one has only those pipx makes for it; the old
// environment waits aside until install succeeds. When install fails,
// what it made is discarded and the old environment and its links put
// back, so nothing has to be installed again, from an index that may be
// what failed.
func pipxReplace(c *resource.Ctx, sc scope, name string, install func() error) error {
	venv, aside := pipxVenv(sc, name), pipxAside(sc, name)
	links, err := pipxUnlink(sc, venv)
	if err == nil {
		err = pipxMove(c, sc, venv, aside)
	}
	if err != nil {
		if lerr := pipxRelink(links); lerr != nil {
			c.Logf("cannot link %s's commands again: %v", name, lerr)
		}
		return err
	}
	if err := install(); err != nil {
		c.Logf("putting %s back as it was", name)
		if perr := pipxMove(c, sc, aside, venv); perr != nil {
			return fmt.Errorf("%w; then putting %s back failed, and it waits in %s: %v", err, name, aside, perr)
		}
		// The links the failed install made lead into venv too.
		_, lerr := pipxUnlink(sc, venv)
		if lerr == nil {
			lerr = pipxRelink(links)
		}
		if lerr != nil {
			c.Logf("cannot link %s's commands again: %v", name, lerr)
		}
		return err
	}
	if _, err := c.Run(sc.command("rm", []string{"-rf", "--", aside})); err != nil {
		c.Logf("cannot remove %s: %v", aside, err)
	}
	return nil
}

// pipxMove moves the environment at src to dst, replacing whatever is
// there, as sc's owner, as pipx itself changes it.
func pipxMove(c *resource.Ctx, sc scope, src, dst string) error {
	if _, err := c.Run(sc.command("rm", []string{"-rf", "--", dst})); err != nil {
		return err
	}
	_, err := c.Run(sc.command("mv", []string{"-T", "--", src, dst}))
	return err
}

// pipxManDir is where pipx links manual pages for sc.
func pipxManDir(sc scope) string {
	if sc.User == "" {
		return pipxGlobalMan
	}
	return filepath.Join(sc.Prefix, "share", "man")
}

// pipxLink is a link pipx made: Name in Dir, to Target, owned by UID and
// GID.
type pipxLink struct {
	Dir, Name, Target string
	UID, GID          int
}

// pipxUnlink removes the links in sc's bin directory and manual page
// sections that lead into venv, as pipx uninstall removes them, and
// returns those it removed. Each directory is opened as an os.Root, so a
// directory swapped for a link meanwhile does not take the removal
// elsewhere.
func pipxUnlink(sc scope, venv string) ([]pipxLink, error) {
	prefixes := []string{venv + "/"}
	if real, err := filepath.EvalSymlinks(venv); err == nil && real != venv {
		prefixes = append(prefixes, real+"/")
	}
	dirs := []string{sc.Bin}
	for i := 1; i <= 9; i++ {
		dirs = append(dirs, filepath.Join(pipxManDir(sc), fmt.Sprintf("man%d", i)))
	}
	var links []pipxLink
	for _, dir := range dirs {
		r, err := os.OpenRoot(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return links, err
		}
		removed, err := pipxUnlinkIn(r, dir, prefixes)
		r.Close()
		links = append(links, removed...)
		if err != nil {
			return links, err
		}
	}
	return links, nil
}

// pipxUnlinkIn removes the links in r, the directory dir, whose targets
// start with one of prefixes, and returns them.
func pipxUnlinkIn(r *os.Root, dir string, prefixes []string) ([]pipxLink, error) {
	entries, err := fs.ReadDir(r.FS(), ".")
	if err != nil {
		return nil, err
	}
	var links []pipxLink
	for _, e := range entries {
		if e.Type()&fs.ModeSymlink == 0 {
			continue
		}
		target, err := r.Readlink(e.Name())
		if err != nil || !slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(target, p) }) {
			continue
		}
		fi, err := r.Lstat(e.Name())
		if err != nil {
			return links, err
		}
		if err := r.Remove(e.Name()); err != nil {
			return links, err
		}
		st := statOf(fi)
		links = append(links, pipxLink{Dir: dir, Name: e.Name(), Target: target, UID: int(st.Uid), GID: int(st.Gid)})
	}
	return links, nil
}

// pipxRelink makes links again, where nothing else is now.
func pipxRelink(links []pipxLink) error {
	var errs []error
	for _, l := range links {
		r, err := os.OpenRoot(l.Dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := r.Symlink(l.Target, l.Name); err == nil {
			errs = append(errs, r.Lchown(l.Name, l.UID, l.GID))
		} else if !errors.Is(err, fs.ErrExist) {
			errs = append(errs, err)
		}
		r.Close()
	}
	return errors.Join(errs...)
}

// pipxKept reports whether pipx's record now (nil when unreadable) keeps
// the original on what the last applied spec s managed: the version and
// source when s set them, what it includes and injects always.
func pipxKept(now, orig *pipxRecord, s *PipxPackageSpec) bool {
	return now != nil &&
		(s.Version == "" || now.Version == orig.Version) &&
		(s.Source == "" || now.Source == orig.Source) &&
		now.IncludeDeps == orig.IncludeDeps &&
		slices.Equal(now.Inject, orig.Inject)
}

// pipxIndexRequirement is a source that names releases on the index, as
// pipx records a PEP 508 requirement without a URL: a project name (1),
// its extras (2), its version specifiers or none (3), and environment
// markers, such as "black", "black[d]>=24,<25" or "tox; python_version >=
// '3.8'".
var pipxIndexRequirement = regexp.MustCompile(`^\s*([A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?)\s*(\[[^\]]*\])?\s*\(?\s*((?:(?:===|==|!=|~=|<=|>=|<|>)\s*[A-Za-z0-9.*+!_-]+\s*,?\s*)*)\)?\s*(?:;.*)?$`)

// pipxHold is the constraint that holds source to version when source
// names releases on the index, so that a reinstall gets that release
// rather than the index's newest; "" for other sources, URLs and paths,
// which give the version they hold, and for a source pinned to version
// already.
func pipxHold(source, version string) string {
	m := pipxIndexRequirement.FindStringSubmatch(source)
	if m == nil || version == "" || strings.Join(strings.Fields(m[3]), "") == "=="+version {
		return ""
	}
	return m[1] + "==" + version
}

// pipxExtras is the extras of source, such as "[d]", when it names
// releases on the index; "" otherwise.
func pipxExtras(source string) string {
	if m := pipxIndexRequirement.FindStringSubmatch(source); m != nil {
		return strings.ReplaceAll(m[2], " ", "")
	}
	return ""
}

// pipxPipArgs is the --pip-args option that gives pip args, as pipx
// splits it (shlex): each character a shell would take apart escaped with
// a backslash, as pipx 1.7 strips quotes around the whole value.
func pipxPipArgs(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	words := make([]string, len(args))
	for i, a := range args {
		if a == "" {
			words[i] = "''"
			continue
		}
		var b strings.Builder
		for _, r := range a {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:,@%+", r)) {
				b.WriteByte('\\')
			}
			b.WriteRune(r)
		}
		words[i] = b.String()
	}
	return []string{"--pip-args=" + strings.Join(words, " ")}
}

// pipxStep is a pipx command, with what it installs held to Hold when
// that is set (pipxRunHeld). Package is the name (PEP 503) of the package
// an inject step injects.
type pipxStep struct {
	Args    []string
	Hold    string
	Package string
}

// pipxSteps are the pipx commands that install the application name as
// rec records it, on python (pipx's default when ""): pipx install, then
// one pipx inject for each package injected, sorted, each with the source,
// pip arguments and options rec records for it, and a requirement on the
// index held to the version rec records (pipxHold).
func pipxSteps(name, python string, rec pipxMetadata) []pipxStep {
	mp := rec.MainPackage
	install := []string{"install"}
	if python != "" {
		install = append(install, "--python", python)
	}
	install = append(install, pipxPipArgs(mp.PipArgs)...)
	if slices.Contains(rec.VenvArgs, "--system-site-packages") {
		install = append(install, "--system-site-packages")
	}
	if mp.IncludeDependencies {
		install = append(install, "--include-deps")
	}
	steps := []pipxStep{{Args: append(install, mp.PackageOrURL), Hold: pipxHold(mp.PackageOrURL, mp.PackageVersion)}}
	keys := slices.Collect(maps.Keys(rec.InjectedPackages))
	slices.SortFunc(keys, func(a, b string) int { return strings.Compare(pep503(a), pep503(b)) })
	for _, key := range keys {
		p := rec.InjectedPackages[key]
		inject := append([]string{"inject"}, pipxPipArgs(p.PipArgs)...)
		if p.IncludeApps {
			inject = append(inject, "--include-apps")
		}
		if p.IncludeDependencies {
			inject = append(inject, "--include-deps")
		}
		source := cmp.Or(p.PackageOrURL, key)
		steps = append(steps, pipxStep{Args: append(inject, name, source), Hold: pipxHold(source, p.PackageVersion), Package: pep503(key)})
	}
	return steps
}

// pipxRestoreRecord is how removal reinstalls an adopted application: as
// pipx records it now (nil when unreadable: as orig), with what the last
// applied spec s managed as pipx had recorded it at adoption (orig): the
// source and version when s set either, whether it includes its
// dependencies, and the packages injected. What tend did not manage stays
// as it is now, as tend's reinstalls kept it: the source and version when
// s set neither, pip and venv arguments, and the source and version of a
// package injected then and now.
func pipxRestoreRecord(orig pipxMetadata, now *pipxMetadata, s *PipxPackageSpec) pipxMetadata {
	if now == nil {
		return orig
	}
	rec := pipxMetadata{MainPackage: now.MainPackage, VenvArgs: now.VenvArgs, InjectedPackages: map[string]pipxPackage{}}
	if s.Version != "" || s.Source != "" {
		rec.MainPackage = orig.MainPackage
	}
	rec.MainPackage.IncludeDependencies = orig.MainPackage.IncludeDependencies
	for key, p := range orig.InjectedPackages {
		if q, ok := now.injectedAs(pep503(key)); ok {
			p = q
		}
		rec.InjectedPackages[key] = p
	}
	return rec
}

func (pipxImpl) Delete(c *resource.Ctx, s *PipxPackageSpec, d pipxData) error {
	own := state.Owned // TODO(ownership): remove
	sc, ok, err := toolScope(c, s.User)
	if err != nil {
		return err
	}
	there := false
	if ok {
		fi, err := lstat(pipxVenv(sc, s.Name))
		if err != nil {
			return err
		}
		there = fi != nil && fi.IsDir()
	}
	switch {
	case own == state.Adopted && there:
		return pipxRestore(c, sc, s, d)
	case own == state.Adopted:
		// Uninstalled since, or its user gone: nothing to restore.
		return pipxDropBackup(d)
	case !there:
		return nil
	}
	pipx, err := pipxForRemoval(sc, s)
	if err != nil {
		return err
	}
	_, err = pipxRun(c, sc, pipx, "uninstall", s.Name)
	return err
}

// pipxForRemoval finds pipx to remove or restore s's application.
func pipxForRemoval(sc scope, s *PipxPackageSpec) (string, error) {
	pipx, ok := sc.lookTool("pipx")
	if !ok {
		return "", fmt.Errorf("pipx is needed to remove pipx_package %q: remove it before pipx (depends_on), or set lifecycle { on_remove = \"forget\" }", pipxImpl{}.ID(s))
	}
	return pipx, nil
}

// pipxRestore puts an adopted application back as pipx had recorded it
// (d), if tend changed what the last applied spec s manages
// (pipxRestoreRecord), on the Python it runs on now: a Python tend set is
// not restored, as d holds pipx's record, which names the interpreter only
// from pipx 1.21 on. The environment tend made stays until the original's
// is installed, so a restore that fails leaves the application installed,
// and a later removal tries again.
func pipxRestore(c *resource.Ctx, sc scope, s *PipxPackageSpec, d pipxData) error {
	if d.Original == "" {
		return nil
	}
	b, exists, err := readText(d.Original)
	if err != nil || !exists {
		// Gone: a removal before restored it.
		return err
	}
	orig, err := parsePipxMetadata(b)
	if err != nil {
		return pipxCannotRestore(s, fmt.Errorf("%s: %w", d.Original, err))
	}
	e, _, err := findPipxEnv(c, sc, s.Name)
	if err != nil {
		return pipxCannotRestore(s, err)
	}
	var now *pipxMetadata
	var nowRecord *pipxRecord
	if e.HasMeta {
		now, nowRecord = &e.Meta, e.Meta.record()
	}
	if !pipxKept(nowRecord, orig.record(), s) {
		pipx, err := pipxForRemoval(sc, s)
		if err != nil {
			return err
		}
		steps := pipxSteps(s.Name, e.Interpreter, pipxRestoreRecord(orig, now, s))
		err = pipxReplace(c, sc, s.Name, func() error {
			if err := pipxPut(c, sc, pipx, s.Name, steps[0].Hold, steps[0].Args); err != nil {
				return err
			}
			for _, inject := range steps[1:] {
				if _, err := pipxRunHeld(c, sc, pipx, inject.Hold, inject.Args...); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return pipxCannotRestore(s, err)
		}
	}
	return pipxDropBackup(d)
}

// pipxCannotRestore is the error of a removal that cannot restore s's
// application (conventions 5).
func pipxCannotRestore(s *PipxPackageSpec, err error) error {
	return fmt.Errorf("cannot restore %s: %w; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", s.Name, err)
}

// pipxDropBackup removes the backup of pipx's record once removal is done
// with it.
func pipxDropBackup(d pipxData) error {
	if d.Original == "" {
		return nil
	}
	if err := os.Remove(d.Original); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
