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
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// PipxPackageSpec is a Python application pipx installs in its own virtual
// environment, for every user or for one.
type PipxPackageSpec struct {
	Name        string   `hcl:"name" json:"name" plural:"names,source" doc:"Package name on the index, which pipx names the application by, such as \"black\". Case and runs of \"-\", \"_\" and \".\" do not matter (PEP 503)."`
	User        string   `hcl:"user,optional" json:"user,omitempty" doc:"Install it for this user: in pipx's home, under ~/.local or on a Mac \"~/Library/Application Support/pipx\", with its commands in ~/.local/bin. Their home directory must exist. Omit it to install it for every user: in /opt/pipx, with its commands in /usr/local/bin. When root owns the environment, let only root change anything in it: tend runs its Python as root."`
	Version     string   `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, as pip writes it, such as \"24.4.2\"; as with ==, \"24.4\" is also 24.4.0. Omit it to accept any version: pipx upgrade is not drift, and a reinstall keeps the version installed. A reinstall does not keep a pin made with pipx pin, or packages given to pipx with --preinstall: to hold the application at one version, set it here."`
	Source      string   `hcl:"source,optional" json:"source,omitempty" doc:"Install from this instead of the index: a URL with a host, such as \"git+https://github.com/psf/black@24.4.2\", or the absolute path of a wheel, sdist or project directory. A changed source reinstalls; set version too when the file at a path can change. Omit it to install from the index; a reinstall keeps the source pipx recorded."`
	Python      string   `hcl:"python,optional" json:"python,omitempty" doc:"Python to run it on: a command in PATH, such as \"python3.12\", or an absolute path. For every user, and for root, it must be one that only root can change. Omit it for pipx's default, the Python pipx itself runs on. On a Mac that is Homebrew's, and for any user but the one who installed Homebrew pipx injects nothing on it: set python to one of the user's own, such as a uv_python's, to use inject. A reinstall keeps the Python it runs on."`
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

type pipxImpl struct{}

// PipxPackage manages a Python application pipx installs.
var PipxPackage = resource.Define[PipxPackageSpec, pipxObserved, struct{}]("pipx_package",
	"A Python application installed with pipx in its own virtual environment: for one user, with its commands in ~/.local/bin, or for every user, in /opt/pipx with its commands in /usr/local/bin (pipx --global's layout). pipx must be on PATH first. On a Mac, set user: root does not run what Homebrew installs, and no shell has ~/.local/bin on PATH by itself. tend manages its version or source when set, its Python when set, whether its dependencies' commands are linked, the packages injected into it, and that it runs: an environment whose Python is gone or was upgraded, or whose commands are no longer linked, is reinstalled. A reinstall drops some of what pipx recorded, such as a pin and packages given with --preinstall. Otherwise it changes only what tend manages, keeps links made by hand to its commands, and puts the environment back as it was when it fails. Removing it uninstalls the application, with the packages injected into it.",
	false, pipxImpl{})

func (pipxImpl) Systems() []string { return linuxAndMacOS }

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

// pipxHome is where pipx keeps sc's applications on this host's system.
func pipxHome(sc scope) string { return pipxHomeOn(runtime.GOOS, sc) }

// pipxHomeOn is /opt/pipx for every user; for a user, pipx's own default:
// ~/.local/pipx when that is a directory (pipx 1.0's home, which later
// versions keep using), else ~/.local/share/pipx, or on a Mac
// ~/Library/Application Support/pipx.
func pipxHomeOn(goos string, sc scope) string {
	if sc.User == "" {
		return pipxGlobalHome
	}
	old := filepath.Join(sc.Prefix, "pipx")
	if fi, err := os.Stat(old); err == nil && fi.IsDir() {
		return old
	}
	if goos == "darwin" {
		return filepath.Join(sc.Owner.Home, "Library", "Application Support", "pipx")
	}
	return filepath.Join(sc.Prefix, "share", "pipx")
}

// pipxVenv is the environment pipx makes for the application name in sc.
func pipxVenv(sc scope, name string) string {
	return filepath.Join(pipxHome(sc), "venvs", name)
}

// pipxCommand runs pipx as sc's owner, with a clean environment: a user's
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
// arguments and its errors replaced: a reinstall installs from what pipx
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
	words := slices.Clone(args)
	for i, arg := range words {
		words[i] = withoutLogin(c, arg, pipxRedact)
	}
	shown := strings.Join(words, " ")
	if hold != "" {
		file, err := pipxConstraints(hold)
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
		if msg := pipxRedact(err.Error()); msg != err.Error() && !c.ShowOutput {
			err = errors.New(msg)
		}
	}
	return out, err
}

// pipxConstraints writes hold to a constraints file, which everyone may
// read, as a constraint holds no secret, and returns its path. It is in
// /tmp, which every user reaches, not in their home, where root would write
// in a directory of theirs.
func pipxConstraints(hold string) (string, error) {
	f, err := os.CreateTemp("/tmp", "tend-constraints-*.txt")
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

// readPipxMetadata reads the pipx_metadata.json of the environment r. ok is
// false when it is missing or unreadable, as an interrupted install leaves
// it.
func readPipxMetadata(r *os.Root) (m pipxMetadata, ok bool) {
	b, exists, err := readFileIn(r, "pipx_metadata.json")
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

// pipxEnv is what an application's environment holds, read without
// running pipx.
type pipxEnv struct {
	Meta    pipxMetadata
	HasMeta bool
	// Python is pyvenv.cfg's major.minor, "" when it cannot be read. When
	// another user owns that Python, and not the one the spec sets, it says so
	// (findPipxEnv).
	Python string
	// Interpreter is the Python the environment was made with, which a
	// reinstall keeps when the spec sets none: what bin/python links to,
	// "" when it does not run as the environment was built for.
	Interpreter string
	Problems    []string
	// Installed holds the distributions in its site-packages
	// (installedDists).
	Installed map[string]string
}

// inspectPipx reads the environment venv that pipx made for name in sc:
// its metadata, the Python it was built for, and what keeps it from
// running. bin/python runs as sc's owner, never as root in a user's tree.
func inspectPipx(c *resource.Ctx, sc scope, name, venv string) (pipxEnv, error) {
	var e pipxEnv
	r, err := sc.open(venv)
	if err == nil && r == nil {
		err = fmt.Errorf("%s does not exist", venv)
	}
	if err != nil {
		return pipxEnv{}, err
	}
	defer r.Close()
	if e.Meta, e.HasMeta = readPipxMetadata(r); e.HasMeta {
		if err := e.Meta.check(venv, name); err != nil {
			return pipxEnv{}, err
		}
	} else {
		e.Problems = append(e.Problems, venv+" has no readable pipx_metadata.json")
	}
	var cfg pyvenv
	content, exists, cfgErr := readFileIn(r, "pyvenv.cfg")
	switch {
	case cfgErr != nil:
	case !exists:
		cfgErr = fs.ErrNotExist
	default:
		cfg, cfgErr = parsePyvenv(filepath.Join(venv, "pyvenv.cfg"), content)
	}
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
	e.Installed = installedDists(venv)
	return e, nil
}

// pipxPythonProblem says what keeps venv's Python from running: gone, a
// pyvenv.cfg it cannot use, failing, or another version than the one
// the environment was built for (built, or cfgErr when pyvenv.cfg cannot
// be read).
func pipxPythonProblem(c *resource.Ctx, sc scope, venv, built string, cfgErr error) (string, error) {
	python := filepath.Join(venv, "bin", "python")
	fi, err := lstatPlain(python)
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
		return "bin/python fails: " + pipxFailure(c, python, err), nil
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
// the command's name, and the last line it printed. The plan and the state have
// it, so ShowOutput does not count.
func pipxFailure(c *resource.Ctx, name string, err error) string {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && c.HideOutput {
		return exit.Error() + " " + resource.OutputHidden
	} else if c.HideOutput {
		return resource.OutputHidden
	}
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
		switch fi, err := lstatPlain(link); {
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

// foreignOwner is the user who owns the file path leads to, "" when that is
// root or sc's owner, or nothing is there.
func foreignOwner(sc scope, path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if uid := statOf(fi).Uid; uid != 0 && int(uid) != sc.Owner.UID {
		return userName(uid)
	}
	return ""
}

// refuseOthersPipx refuses to run a Python of the application name in sc when that
// is root's, and not only root can change it: in its environment, or in the one
// with the pip that pipx gives them all (errOthersApp).
func refuseOthersPipx(sc scope, name string) error {
	if sc.Owner.UID != 0 {
		return nil
	}
	venv := pipxVenv(sc, name)
	return refuseOthersApps([]string{filepath.Dir(venv)}, []string{venv, filepath.Join(pipxHome(sc), "shared")})
}

// findPipxEnv reads the environment in sc of the application s names; ok is
// false when there is none. Anything else than a directory at its path is an
// error, and so is one of root's that others can change. A Python of another
// user's, such as Homebrew's on a Mac, differs from one of the same version that
// s sets: pipx injects nothing where it runs.
func findPipxEnv(c *resource.Ctx, sc scope, s *PipxPackageSpec) (e pipxEnv, ok bool, err error) {
	name := s.Name
	venv := pipxVenv(sc, name)
	if err := refuseOthersPipx(sc, name); err != nil {
		return pipxEnv{}, false, err
	}
	fi, err := lstatPlain(venv)
	switch {
	case err != nil || fi == nil:
		return pipxEnv{}, false, err
	case !fi.IsDir():
		return pipxEnv{}, false, fmt.Errorf("%s is not a directory: remove it, so pipx can install %s there", venv, name)
	}
	if e, err = inspectPipx(c, sc, name, venv); err != nil {
		return pipxEnv{}, false, err
	}
	if other := foreignOwner(sc, filepath.Join(venv, "bin", "python")); other != "" && s.Python != "" {
		_, _, python, err := probeInterpreter(c, s.Python, sc.Owner.Name)
		if resource.Interrupted(err) {
			return pipxEnv{}, false, err
		}
		if err == nil && foreignOwner(sc, python) == "" {
			e.Python += " (" + other + " owns it)"
		}
	}
	return e, true, nil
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
		if _, ok := e.Installed[p]; ok && !slices.Contains(o.Inject, p) {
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
	e, ok, err := findPipxEnv(c, sc, s)
	if err != nil || !ok {
		return pipxObserved{}, false, err
	}
	return observePipx(s, e), true, nil
}

// Follows: as for a python_venv.
func (pipxImpl) Follows() map[string][]string {
	return map[string][]string{"python": {"python"}}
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
	if err := refusePython(s.Python, owner); err != nil {
		return pipxObserved{}, err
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

var pipxTool = languageTool{Name: "pipx", Linux: anyLinuxPackage, Formula: "pipx"}

// findPipx finds pipx on the PATH of sc's owner, for a change of the application
// name, and checks what pipx would run (refuseOthersPipx).
func findPipx(sc scope, name string) (string, error) {
	pipx, ok := sc.lookTool("pipx")
	if !ok {
		return "", pipxTool.missing(sc.Owner.Name)
	}
	if err := refuseOthersPipx(sc, name); err != nil {
		return "", err
	}
	return pipx, nil
}

// pipxNeedsPython checks that python, which pipx is to install on, runs as sc's
// owner. "" is pipx's default.
func pipxNeedsPython(c *resource.Ctx, sc scope, python string) error {
	if python == "" {
		return nil
	}
	if err := refusePython(python, sc.Owner.Name); err != nil {
		return err
	}
	_, err := probePython(c, python, sc.Owner.Name)
	if resource.CommandMissing(err) {
		return pythonMissing(python, sc.Owner.Name)
	}
	return err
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
	if fi, err := lstatPlain(pipxVenv(sc, name)); err != nil {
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
		return fmt.Errorf("pipx install %s installed no %s:\n%s", withoutLogin(c, target, pipxRedact), name, c.Shown(pipxRedact(strings.TrimSpace(out))))
	}
	if _, err := pipxRun(c, sc, pipx, "uninstall", pep503(pkg)); err != nil {
		c.Logf("cannot uninstall %s: %v", pkg, err)
	}
	return fmt.Errorf("source %s holds package %s, not %s", withoutLogin(c, target, pipxRedact), pkg, name)
}

// pipxInstall installs the application s names as rec records it, on
// python (pipx's default when ""), then injects each package rec records
// that it does not depend on already, then checks it (pipxCheck). Callers
// remove what a failure leaves.
func pipxInstall(c *resource.Ctx, sc scope, pipx string, s *PipxPackageSpec, rec pipxMetadata, python string, ignored []string) error {
	steps := pipxSteps(s.Name, python, rec)
	if err := pipxPut(c, sc, pipx, s.Name, steps[0].Hold, steps[0].Args); err != nil {
		return pipxKeptError(c, err, s, rec.MainPackage)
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
			err = pipxForeignError(err, sc, s.Name)
			return pipxKeptInjectError(c, err, inject.Package, rec.InjectedPackages[inject.Package])
		}
	}
	return pipxCheck(c, sc, s, steps[0].Args[len(steps[0].Args)-1], ignored)
}

// pipxKeptError adds to err, from installing the application s names as mp
// records it, what the reinstall kept because s does not set it, and which
// attribute changes it: a source that is gone, or a version the index no
// longer has or the Python cannot run, fails every apply until it is set.
func pipxKeptError(c *resource.Ctx, err error, s *PipxPackageSpec, mp pipxPackage) error {
	switch {
	case s.Source != "":
		return err
	case !pipxFromIndex(mp.PackageOrURL):
		return fmt.Errorf("%w\na reinstall keeps the source pipx recorded, %s: set source to install from another", err, withoutLogin(c, mp.PackageOrURL, pipxRedact))
	case s.Version == "" && mp.PackageVersion != "":
		return keptVersionError(err, mp.PackageVersion)
	}
	return err
}

// keptVersionError adds to err, from an install held to the version
// installed because the spec sets none, how to install another.
func keptVersionError(err error, version string) error {
	return fmt.Errorf("%w\na reinstall keeps the version installed, %s: set version to install another", err, version)
}

// pipxKeptInjectError is pipxKeptError for the package name, injected as p
// records it, which the spec only names.
func pipxKeptInjectError(c *resource.Ctx, err error, name string, p pipxPackage) error {
	kept := ""
	switch {
	case !pipxFromIndex(p.PackageOrURL):
		kept = "source pipx recorded for " + name + ", " + withoutLogin(c, p.PackageOrURL, pipxRedact)
	case p.PackageVersion != "":
		kept = "version of " + name + " installed, " + p.PackageVersion
	default:
		return err
	}
	return fmt.Errorf("%w\na reinstall keeps the %s: to inject another, leave %s out of inject for one apply", err, kept, name)
}

// pipxForeignError adds to err, from pipx inject into the application name,
// what helps when its Python is another user's, which pipx 1.22 does not trust.
func pipxForeignError(err error, sc scope, name string) error {
	other := foreignOwner(sc, filepath.Join(pipxVenv(sc, name), "bin", "python"))
	if other == "" {
		return err
	}
	return fmt.Errorf("%w\n%s owns the Python that %s runs on: set python to one that %s or root owns, such as a uv_python's", err, other, name, sc.Owner.Name)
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
// given, credentials and all. ignored are problems it had before that the
// lifecycle ignores.
func pipxCheck(c *resource.Ctx, sc scope, s *PipxPackageSpec, target string, ignored []string) error {
	o, ok, err := pipxImpl{}.Read(c, s)
	o.Problems = slices.DeleteFunc(o.Problems, func(p string) bool { return slices.Contains(ignored, p) })
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("pipx install %s left no %s", withoutLogin(c, target, pipxRedact), pipxVenv(sc, s.Name))
	case s.Version != "" && o.Version != s.Version:
		return fmt.Errorf("%s installed version %s, not %s", withoutLogin(c, target, pipxRedact), o.Version, s.Version)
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
	if fi, err := lstatPlain(pipxVenv(sc, name)); err != nil || fi == nil {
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

func (impl pipxImpl) Create(c *resource.Ctx, s *PipxPackageSpec, existing *pipxObserved) (struct{}, error) {
	if existing != nil {
		return struct{}{}, impl.Update(c, s, *existing, struct{}{})
	}
	sc, err := needScope(c, s.User)
	if err != nil {
		return struct{}{}, err
	}
	pipx, err := findPipx(sc, s.Name)
	if err != nil {
		return struct{}{}, err
	}
	if err := pipxNeedsPython(c, sc, s.Python); err != nil {
		return struct{}{}, err
	}
	if err := pipxInstall(c, sc, pipx, s, pipxInstallRecord(s, nil), s.Python, nil); err != nil {
		// A failed create leaves nothing for the next plan to adopt.
		pipxRemove(c, sc, pipx, s.Name)
		return struct{}{}, err
	}
	return struct{}{}, nil
}

// Update brings the application from current to s: it injects what is
// missing when that is all, and otherwise reinstalls it, since pipx 1.0 has
// no uninject and pipx reinstall keeps the old target. The reinstall
// changes only what s manages: the rest stays as pipx recorded it
// (pipxInstallRecord), on the Python it runs on unless s sets one. A
// reinstall that fails puts the old environment back.
// An inject that fails leaves what pipx injected before the failing
// package (pipx 1.4 to 1.7), each one the spec lists.
func (impl pipxImpl) Update(c *resource.Ctx, s *PipxPackageSpec, current pipxObserved, _ struct{}) error {
	want, err := impl.Desired(c, s)
	if err != nil {
		return err
	}
	if ignored(c, "python") {
		want.Python = current.Python // not what python leads to since the plan
	}
	missing, injectOnly := pipxInjectOnly(current, want)
	if injectOnly && len(missing) == 0 {
		return nil // adopted as it is, which needs no pipx
	}
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	pipx, err := findPipx(sc, s.Name)
	if err != nil {
		return err
	}
	e, _, err := findPipxEnv(c, sc, s)
	if err != nil {
		return err
	}
	keep := pipxKeep(s, current, want, e)
	if ignored(c, "python") {
		keep.Python = ""
	}
	var ignored []string
	if len(current.Problems) == 0 {
		ignored = e.Problems
	}
	if injectOnly {
		if _, err := pipxRun(c, sc, pipx, append([]string{"inject", s.Name}, missing...)...); err != nil {
			return pipxForeignError(err, sc, s.Name)
		}
		return pipxCheck(c, sc, keep, pipxTarget(keep), ignored)
	}
	var now *pipxMetadata
	if e.HasMeta {
		now = &e.Meta
	}
	// The spec's Python when an ignored one no longer runs.
	rec, python := pipxInstallRecord(keep, now), cmp.Or(keep.Python, e.Interpreter, s.Python)
	if python != e.Interpreter { // which ran when the environment was read
		if err := pipxNeedsPython(c, sc, python); err != nil {
			return err
		}
	}
	return pipxReplace(c, sc, s.Name, now, func() error { return pipxInstall(c, sc, pipx, keep, rec, python, ignored) })
}

// pipxKeep is s with what current has as s wants it, but e, what is there,
// has not, set as e has it: the lifecycle ignores such an attribute, and
// converging another leaves it as it is. Version, source and Python are
// left out, as pipxInstallRecord then keeps what pipx recorded; but a
// source that is no release on the index is named, as a new version would
// replace it. Without a record, only the Python is known.
func pipxKeep(s *PipxPackageSpec, current, want pipxObserved, e pipxEnv) *PipxPackageSpec {
	k, live := *s, observePipx(s, e)
	if current.Python == want.Python && live.Python != want.Python {
		k.Python = ""
	}
	if !e.HasMeta {
		return &k
	}
	if current.Version == want.Version && live.Version != want.Version {
		k.Version = ""
	}
	if current.Source == want.Source && live.Source != want.Source {
		k.Source = ""
		if source := e.Meta.MainPackage.PackageOrURL; !pipxFromIndex(source) {
			k.Source = source
		}
	}
	if current.IncludeDeps == want.IncludeDeps {
		k.IncludeDeps = live.IncludeDeps
	}
	if slices.Equal(current.Inject, want.Inject) {
		k.Inject = live.Inject
	}
	return &k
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

// pipxAside is where the environment of the application name waits while
// tend replaces it: in pipx's home, beside the venvs pipx looks in.
func pipxAside(sc scope, name string) string {
	return filepath.Join(pipxHome(sc), ".tend-replaced-"+name)
}

// pipxReplace replaces the environment of the application name, which now
// describes (nil when pipx's record of it is gone), with what install
// makes. The links into it are removed first, as pipx uninstall removes
// them, so the new one has only those pipx makes for it, and those a person
// made (linked), which are put back when what they lead to is there again;
// the old environment waits aside until install succeeds. When install fails,
// what it made is discarded and the old environment and its links put
// back, so nothing has to be installed again, from an index that may be
// what failed.
func pipxReplace(c *resource.Ctx, sc scope, name string, now *pipxMetadata, install func() error) error {
	venv, aside := pipxVenv(sc, name), pipxAside(sc, name)
	links, err := pipxUnlink(sc, venv)
	if err == nil {
		err = pipxMove(c, sc, venv, aside)
	}
	if err != nil {
		if lerr := pipxRelink(sc, links); lerr != nil {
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
			lerr = pipxRelink(sc, links)
		}
		if lerr != nil {
			c.Logf("cannot link %s's commands again: %v", name, lerr)
		}
		return err
	}
	var own []pipxLink
	for _, l := range links {
		if now.linked(sc, l) {
			continue
		}
		if _, err := os.Stat(l.Target); err != nil {
			c.Logf("not linking %s again: %s is gone", filepath.Join(l.Dir, l.Name), l.Target)
			continue
		}
		own = append(own, l)
	}
	if err := pipxRelink(sc, own); err != nil {
		c.Logf("cannot link %s's commands again: %v", name, err)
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
	_, err := c.Run(sc.command("mv", []string{"--", src, dst}))
	return err
}

// pipxManDir is where pipx links manual pages for sc.
func pipxManDir(sc scope) string {
	if sc.User == "" {
		return pipxGlobalMan
	}
	return filepath.Join(sc.Prefix, "share", "man")
}

// pipxLink is a link into an environment: Name in Dir, to Target, owned by
// UID and GID.
type pipxLink struct {
	Dir, Name, Target string
	UID, GID          int
}

// linked reports whether pipx made l, a link into the environment m
// describes, rather than a person. pipx links a command or manual page
// under its own name: the package's commands, and its dependencies' only
// when it includes them. Without a record, and for a manual page, which
// pipx 1.3 and 1.4 link without recording it, the name alone tells.
func (m *pipxMetadata) linked(sc scope, l pipxLink) bool {
	if filepath.Base(l.Target) != l.Name {
		return false
	}
	if m == nil || l.Dir != sc.Bin {
		return true
	}
	linked := func(p pipxPackage) bool {
		return slices.Contains(p.Apps, l.Name) || p.IncludeDependencies && slices.Contains(p.AppsOfDependencies, l.Name)
	}
	if linked(m.MainPackage) {
		return true
	}
	for _, p := range m.InjectedPackages {
		if p.IncludeApps && linked(p) {
			return true
		}
	}
	return false
}

// pipxUnlink removes the links in sc's bin directory and manual page
// sections that lead into venv, as pipx uninstall removes them, and
// returns those it removed. Each directory is opened by scope.open, so a
// directory swapped for a link meanwhile does not take the removal out of
// the user's home.
func pipxUnlink(sc scope, venv string) ([]pipxLink, error) {
	prefixes := []string{venv + "/"}
	if real, err := filepath.EvalSymlinks(venv); err == nil && real != venv {
		prefixes = append(prefixes, real+"/")
	}
	return pipxUnlinkTo(sc, prefixes)
}

// pipxUnlinkTo is pipxUnlink for the links whose targets start with one of
// prefixes.
func pipxUnlinkTo(sc scope, prefixes []string) ([]pipxLink, error) {
	dirs := []string{sc.Bin}
	for i := 1; i <= 9; i++ {
		dirs = append(dirs, filepath.Join(pipxManDir(sc), fmt.Sprintf("man%d", i)))
	}
	var links []pipxLink
	for _, dir := range dirs {
		r, err := sc.open(dir)
		if err != nil {
			return links, err
		}
		if r == nil {
			continue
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
func pipxRelink(sc scope, links []pipxLink) error {
	var errs []error
	for _, l := range links {
		r, err := sc.open(l.Dir)
		if err == nil && r == nil {
			err = fmt.Errorf("%s does not exist", l.Dir)
		}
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

// pipxIndexRequirement is a source that names releases on the index, as
// pipx records a PEP 508 requirement without a URL: a project name (1),
// its extras (2), its version specifiers or none (3), and environment
// markers, such as "black", "black[d]>=24,<25" or "tox; python_version >=
// '3.8'".
var pipxIndexRequirement = regexp.MustCompile(`^\s*([A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?)\s*(\[[^\]]*\])?\s*\(?\s*((?:(?:===|==|!=|~=|<=|>=|<|>)\s*[A-Za-z0-9.*+!_-]+\s*,?\s*)*)\)?\s*(?:;.*)?$`)

// pipxFromIndex reports whether source names releases on the index, or is
// "", for which pipx is given the package's name.
func pipxFromIndex(source string) bool {
	return source == "" || pipxIndexRequirement.MatchString(source)
}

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

func (impl pipxImpl) Delete(c *resource.Ctx, s *PipxPackageSpec, _ struct{}) error {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	fi, err := lstatPlain(pipxVenv(sc, s.Name))
	if err != nil || fi == nil {
		return err
	}
	err = refuseOthersPipx(sc, s.Name)
	switch _, others := errors.AsType[errOthersApp](err); {
	case others:
		return removeApp(c, sc, pipxVenv(sc, s.Name))
	case !fi.IsDir():
		return nil
	case err != nil:
		return err
	}
	pipx, ok := sc.lookTool("pipx")
	if !ok {
		return fmt.Errorf("pipx is needed to remove pipx_package %q: remove it before pipx (depends_on), or forget it with a removed block (on_remove = \"forget\")", impl.ID(s))
	}
	_, err = pipxRun(c, sc, pipx, "uninstall", s.Name)
	return err
}
