package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// UvPythonSpec is a CPython release uv installs, with its command.
type UvPythonSpec struct {
	Version string `hcl:"version" json:"version" doc:"CPython version: \"3.12\" installs the latest 3.12 release uv knows and accepts any; \"3.12.4\" installs exactly that release and keeps python3.12 on it. One resource per minor version and user."`
	User    string `hcl:"user,optional" json:"user,omitempty" doc:"Install it for this user: in ~/.local/share/uv/python, with its command in ~/.local/bin. Their home directory must exist. Omit it to install it for every user: in /opt/uv/python, with its command in /usr/local/bin, for python_venv and services."`
}

// cpythonVersion is version's form: 3.Y, or 3.Y.Z for one release.
var cpythonVersion = regexp.MustCompile(`^3\.(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*))?$`)

func (s *UvPythonSpec) Normalize() error {
	if !cpythonVersion.MatchString(s.Version) {
		return fmt.Errorf("version %q must be a CPython 3 version: \"3.12\" for any 3.12 release, or \"3.12.4\" for exactly that one", s.Version)
	}
	if s.User != "" {
		return checkAccountName("user", s.User)
	}
	return nil
}

// exact reports whether version names one release, such as "3.12.4".
func (s *UvPythonSpec) exact() bool { return strings.Count(s.Version, ".") == 2 }

// minor is the minor version, such as "3.12", also of "3.12.4".
func (s *UvPythonSpec) minor() string {
	if s.exact() {
		return s.Version[:strings.LastIndexByte(s.Version, '.')]
	}
	return s.Version
}

// command is the name of its command, such as "python3.12".
func (s *UvPythonSpec) command() string { return "python" + s.minor() }

type uvPythonObserved struct {
	// Version is the release <bin>/python3.Y runs, at the spec's precision,
	// or what is wrong with the command.
	Version string `json:"version"`
}

type uvPythonData struct {
	// Before: release directories of the minor version when tend took it on.
	Before []string `json:"before,omitempty"`
	// Link: <bin>/python3.Y's link target then, if it led to a release.
	Link string `json:"link,omitempty"`
}

type uvPythonImpl struct{}

// UvPython manages a CPython release that uv installs.
var UvPython = resource.Define[UvPythonSpec, uvPythonObserved, uvPythonData]("uv_python",
	"A CPython release installed with uv python install, with its command python3.X: for one user, in ~/.local/share/uv/python with the command in ~/.local/bin, or for every user, in /opt/uv/python with the command in /usr/local/bin. Needs uv 0.8 or later. tend manages that a release of the version is installed and which release the command runs: \"3.12\" accepts any 3.12 release, so uv python upgrade is not drift; \"3.12.4\" keeps the command on exactly that release. Removing it uninstalls the releases of that version installed since tend took it on, but not one a uv tool still runs on (in /opt/uv/tools, or the user's ~/.local/share/uv/tools), and points the command back where it was.",
	false, uvPythonImpl{})

func (uvPythonImpl) ID(s *UvPythonSpec) string {
	if s.User == "" {
		return s.minor()
	}
	return s.minor() + " (user " + s.User + ")"
}

// cpythonDir is the name of a release directory uv installs, such as
// cpython-3.12.4-linux-x86_64-gnu. uv's minor link (cpython-3.12-linux-…),
// variants (+freethreaded, +debug), pre-releases, other implementations
// and uv's own files (.lock, .temp) do not match.
var cpythonDir = regexp.MustCompile(`^cpython-(3\.[0-9]+\.[0-9]+)-linux-[a-z0-9_]+-(gnu|musl)$`)

// cpythonMinorLink is the name of uv's link to the newest release of a
// minor version, such as cpython-3.12-linux-x86_64-gnu, which uv moves to
// a release that stays when it uninstalls the one it led to.
var cpythonMinorLink = regexp.MustCompile(`^cpython-(3\.[0-9]+)-linux-[a-z0-9_]+-(gnu|musl)$`)

// parseCPythonDir gives the version of a release directory's name.
func parseCPythonDir(name string) (version string, ok bool) {
	m := cpythonDir.FindStringSubmatch(name)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// cpythonRelease is a release directory uv installed: its name and its
// version, such as "3.12.4".
type cpythonRelease struct{ Name, Version string }

// cpythonReleases lists the releases of minor in the install directory
// dir: directories, not links. A missing dir holds none.
func cpythonReleases(dir, minor string) ([]cpythonRelease, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []cpythonRelease
	for _, e := range entries {
		v, ok := parseCPythonDir(e.Name())
		if !ok || !e.IsDir() {
			continue
		}
		if m, _ := majorMinor(v); m == minor {
			out = append(out, cpythonRelease{e.Name(), v})
		}
	}
	return out, nil
}

// uvPythonState is what tend finds of s in the install directory and the
// bin directory.
type uvPythonState struct {
	releases []cpythonRelease
	// version is Read's Version.
	version string
	// link is the command's link target, as written, when it leads to a
	// release in the install directory.
	link string
}

// uvPythonLook reads s's releases in the install directory dir and what
// its command in bin runs. It runs nothing: neither uv, which the same
// apply may install, nor the interpreter.
func uvPythonLook(s *UvPythonSpec, dir, bin string) (uvPythonState, error) {
	var st uvPythonState
	var err error
	if st.releases, err = cpythonReleases(dir, s.minor()); err != nil {
		return st, err
	}
	path := filepath.Join(bin, s.command())
	fi, err := lstat(path)
	switch {
	case err != nil:
		return st, err
	case fi == nil:
		st.version = path + " is missing"
		return st, nil
	case fi.Mode()&fs.ModeSymlink == 0:
		st.version = path + " is not uv's"
		return st, nil
	}
	target, err := os.Readlink(path)
	if err != nil {
		return st, err
	}
	if !uvPythonInside(dir, bin, target) {
		st.version = path + " is not uv's"
		return st, nil
	}
	r, ok := uvPythonRuns(dir, path)
	switch {
	case !ok:
		st.version = path + " is broken"
		return st, nil
	case !s.exact() && strings.HasPrefix(r.Version, s.Version+"."):
		st.version = s.Version
	default:
		st.version = r.Version
	}
	st.link = target
	return st, nil
}

// uvPythonInside reports whether a command's link target, absolute or
// relative to bin, is in the install directory dir, as written or with
// the links on dir's way resolved: uv's own links are.
func uvPythonInside(dir, bin, target string) bool {
	_, ok := uvPythonEntry(dir, bin, target)
	return ok
}

// uvPythonEntry gives the entry of the install directory dir that a link
// target, absolute or relative to the directory from, leads into: its
// first component under dir, as written or with the links on dir's way
// resolved. ok is false when the target is outside dir.
func uvPythonEntry(dir, from, target string) (entry string, ok bool) {
	if !filepath.IsAbs(target) {
		target = filepath.Join(from, target)
	}
	target = filepath.Clean(target)
	rest, ok := strings.CutPrefix(target, dir+"/")
	if !ok {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return "", false
		}
		if rest, ok = strings.CutPrefix(target, real+"/"); !ok {
			return "", false
		}
	}
	entry, _, _ = strings.Cut(rest, "/")
	return entry, true
}

// uvPythonRuns gives the release that path leads to through every link,
// uv's minor link among them; ok is false when it leads nowhere or not to
// a release in the install directory dir.
func uvPythonRuns(dir, path string) (cpythonRelease, bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return cpythonRelease{}, false
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return cpythonRelease{}, false
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || !filepath.IsLocal(rel) {
		return cpythonRelease{}, false
	}
	first, _, _ := strings.Cut(rel, "/")
	v, ok := parseCPythonDir(first)
	return cpythonRelease{first, v}, ok
}

// uvPythonPaths gives s's install directory, bin directory and command in
// sc.
func uvPythonPaths(s *UvPythonSpec, sc scope) (dir, bin, path string) {
	dir, _, bin = uvDirs(sc.User, sc.Owner.Home)
	return dir, bin, filepath.Join(bin, s.command())
}

func (uvPythonImpl) Read(c *resource.Ctx, s *UvPythonSpec) (uvPythonObserved, bool, error) {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return uvPythonObserved{}, false, err
	}
	dir, bin, _ := uvPythonPaths(s, sc)
	st, err := uvPythonLook(s, dir, bin)
	if err != nil || len(st.releases) == 0 {
		return uvPythonObserved{}, false, err
	}
	return uvPythonObserved{Version: st.version}, true, nil
}

func (uvPythonImpl) Desired(c *resource.Ctx, s *UvPythonSpec) (uvPythonObserved, error) {
	return uvPythonObserved{Version: s.Version}, nil
}

// uvPythonMinUv is the oldest uv that links a Python's command.
const uvPythonMinUv = "0.8"

// uvPythonCheckUv finds uv on the agent's PATH and checks its version.
func uvPythonCheckUv(c *resource.Ctx) error {
	v, err := uvVersion(c)
	if resource.CommandMissing(err) {
		return errors.New("uv is not installed: install it first, with an apt_package or dnf_package in depends_on")
	}
	if err != nil {
		return err
	}
	return requireVersion(c, "uv", v, uvPythonMinUv, "uv_python")
}

// uvPythonCheckCommand refuses to install over a command that is not uv's,
// such as a Python make altinstall put there: uv would only warn, and
// --force would replace it.
func uvPythonCheckCommand(dir, bin, path string) error {
	fi, err := lstat(path)
	if err != nil || fi == nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		if err != nil {
			return err
		}
		if uvPythonInside(dir, bin, target) {
			return nil
		}
	}
	return fmt.Errorf("%s exists and is not uv's: remove it", path)
}

// uvPythonNote names the user in logs: " (user dev)", or "" for every user.
func uvPythonNote(sc scope) string {
	if sc.User == "" {
		return ""
	}
	return " (user " + sc.User + ")"
}

// uvPythonInstall installs s's version in sc and points its command at it:
// --force replaces uv's own link, which checkCommand made sure the command
// is, and relinks a release already installed without downloading it. An
// installed release the command is to run that lacks its interpreter is
// reinstalled first: --force takes it as installed and leaves it so. A
// pinned version then uninstalls the minor version's other releases, but
// those in before, so pin changes do not pile up releases. Last, it checks
// that the command runs the version.
func uvPythonInstall(c *resource.Ctx, s *UvPythonSpec, sc scope, before []string) error {
	dir, bin, path := uvPythonPaths(s, sc)
	releases, err := cpythonReleases(dir, s.minor())
	if err != nil {
		return err
	}
	if r, ok := uvPythonLinks(s, releases); ok {
		python := filepath.Join(dir, r.Name, "bin", s.command())
		if fi, err := os.Stat(python); err != nil || !fi.Mode().IsRegular() {
			c.Logf("uv python install --reinstall %s%s: %s is missing", r.Version, uvPythonNote(sc), python)
			if _, err := c.Run(uvCmd(c, sc, "python", "install", "--no-cache", "--reinstall", r.Version)); err != nil {
				return err
			}
		}
	}
	c.Logf("uv python install %s%s", s.Version, uvPythonNote(sc))
	if _, err := c.Run(uvCmd(c, sc, "python", "install", "--no-cache", "--force", s.Version)); err != nil {
		return err
	}
	if s.exact() {
		releases, err := cpythonReleases(dir, s.minor())
		if err != nil {
			return err
		}
		if err := uvPythonUninstall(c, sc, s.minor(), releases, uvPythonDrop(releases, before, s.Version)); err != nil {
			return err
		}
	}
	st, err := uvPythonLook(s, dir, bin)
	switch {
	case err != nil:
		return err
	case len(st.releases) == 0:
		return fmt.Errorf("uv python install %s installed no %s release in %s", s.Version, s.minor(), dir)
	case st.version != s.Version && st.link == "":
		return fmt.Errorf("after uv python install %s, %s", s.Version, st.version)
	case st.version != s.Version:
		return fmt.Errorf("after uv python install %s, %s runs %s", s.Version, path, st.version)
	}
	return nil
}

// uvPythonLinks gives the installed release uv python install --force
// points s's command at: the pinned one, or the newest of the minor
// version, through uv's minor link. ok is false when there is none, and uv
// downloads one.
func uvPythonLinks(s *UvPythonSpec, releases []cpythonRelease) (r cpythonRelease, ok bool) {
	for _, x := range releases {
		if s.exact() && x.Version != s.Version {
			continue
		}
		if !ok || !versionAtLeast(r.Version, x.Version) {
			r, ok = x, true
		}
	}
	return r, ok
}

// uvPythonDrop names the releases to uninstall: those not in keep, the
// directories there before tend, and not of version pin ("" for none).
func uvPythonDrop(releases []cpythonRelease, keep []string, pin string) []string {
	var drop []string
	for _, r := range releases {
		if r.Version != pin && !slices.Contains(keep, r.Name) {
			drop = append(drop, r.Name)
		}
	}
	return drop
}

// uvPythonUninstall uninstalls drop, release directories of minor among
// releases, in sc, but those a uv tool of sc still runs on, which stay
// with a log (conventions 3.10): uv takes their names as requests, moves
// its minor link to a release that stays, and removes a command that ran
// one it uninstalled. Nothing to uninstall runs nothing.
func uvPythonUninstall(c *resource.Ctx, sc scope, minor string, releases []cpythonRelease, drop []string) error {
	if len(drop) == 0 {
		return nil
	}
	dir, tools, _ := uvDirs(sc.User, sc.Owner.Home)
	users, err := uvPythonTools(dir, tools, minor)
	if err != nil {
		return err
	}
	drop, kept := uvPythonSpare(releases, drop, users)
	for _, name := range slices.Sorted(maps.Keys(kept)) {
		c.Logf("keeping %s: uv tool %s needs it", filepath.Join(dir, name), strings.Join(kept[name], ", uv tool "))
	}
	if len(drop) == 0 {
		return nil
	}
	c.Logf("uv python uninstall %s%s", strings.Join(drop, " "), uvPythonNote(sc))
	_, err = c.Run(uvCmd(c, sc, append([]string{"python", "uninstall", "--no-cache"}, drop...)...))
	return err
}

// uvPythonTool is a uv tool that runs on a release: the tool's name, the
// release's directory, and whether the tool reaches it through uv's minor
// link, as uv links a tool asked for a minor version, rather than through
// the release's own directory, as for one asked for a release.
type uvPythonTool struct {
	name, release string
	minor         bool
}

// uvPythonTools lists the uv tools in the tools directory whose
// bin/python leads to a release of minor in the install directory dir. A
// tool on another Python, or whose Python is gone, is not listed.
func uvPythonTools(dir, tools, minor string) ([]uvPythonTool, error) {
	entries, err := os.ReadDir(tools)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []uvPythonTool
	for _, e := range entries {
		python := filepath.Join(tools, e.Name(), "bin", "python")
		target, err := os.Readlink(python)
		if err != nil {
			continue // no tool environment, or its Python is not uv's link
		}
		entry, inside := uvPythonEntry(dir, filepath.Dir(python), target)
		r, runs := uvPythonRuns(dir, python)
		if !inside || !runs {
			continue
		}
		if m, _ := majorMinor(r.Version); m != minor {
			continue
		}
		link := cpythonMinorLink.FindStringSubmatch(entry)
		out = append(out, uvPythonTool{name: e.Name(), release: r.Name, minor: link != nil && link[1] == minor})
	}
	return out, nil
}

// uvPythonSpare takes out of drop, release directories about to be
// uninstalled from releases, those the uv tools run on, and gives them
// with the tools that need them. A tool on uv's minor link needs only that
// a release of the minor version stays, as uv then moves the link to it;
// when none would, the release the link leads to stays.
func uvPythonSpare(releases []cpythonRelease, drop []string, tools []uvPythonTool) (rest []string, kept map[string][]string) {
	kept = map[string][]string{}
	need := func(t uvPythonTool) {
		if slices.Contains(drop, t.release) {
			kept[t.release] = append(kept[t.release], t.name)
		}
	}
	for _, t := range tools {
		if !t.minor {
			need(t)
		}
	}
	if len(releases)-len(drop)+len(kept) == 0 {
		for _, t := range tools {
			if t.minor {
				need(t)
			}
		}
	}
	for _, name := range drop {
		if kept[name] == nil {
			rest = append(rest, name)
		}
	}
	return rest, kept
}

func (impl uvPythonImpl) Create(c *resource.Ctx, s *UvPythonSpec, existing *uvPythonObserved) (uvPythonData, error) {
	sc, err := needScope(c, s.User)
	if err != nil {
		return uvPythonData{}, err
	}
	dir, bin, path := uvPythonPaths(s, sc)
	var d uvPythonData
	if existing != nil {
		st, err := uvPythonLook(s, dir, bin)
		if err != nil {
			return uvPythonData{}, err
		}
		for _, r := range st.releases {
			d.Before = append(d.Before, r.Name)
		}
		d.Link = st.link
		if st.version == s.Version {
			return d, nil
		}
	}
	if err := uvPythonCheckUv(c); err != nil {
		return uvPythonData{}, err
	}
	if err := uvPythonCheckCommand(dir, bin, path); err != nil {
		return uvPythonData{}, err
	}
	if err := uvPythonInstall(c, s, sc, d.Before); err != nil {
		// A failed Create leaves nothing: what came since goes, and the
		// command is put back.
		if uerr := uvPythonUndo(c, impl.ID(s), s, sc, d); uerr != nil {
			err = fmt.Errorf("%w\nundoing it: %v", err, uerr)
		}
		return uvPythonData{}, err
	}
	return d, nil
}

func (uvPythonImpl) Update(c *resource.Ctx, s *UvPythonSpec, _ uvPythonObserved, d uvPythonData) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	if err := uvPythonCheckUv(c); err != nil {
		return err
	}
	dir, bin, path := uvPythonPaths(s, sc)
	if err := uvPythonCheckCommand(dir, bin, path); err != nil {
		return err
	}
	return uvPythonInstall(c, s, sc, d.Before)
}

// Delete works from d alone, whatever the ownership: a created Python's d
// is empty, so every release of its minor version goes.
func (impl uvPythonImpl) Delete(c *resource.Ctx, s *UvPythonSpec, _ state.Ownership, d uvPythonData) error {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	return uvPythonUndo(c, impl.ID(s), s, sc, d)
}

// uvPythonUndo puts back what d recorded: it uninstalls the releases of
// the minor version not in d.Before, but those a uv tool runs on, then
// points the command at d.Link again, or removes uv's link there when d
// has none. Nothing to uninstall needs no uv. id names the resource in
// errors.
func uvPythonUndo(c *resource.Ctx, id string, s *UvPythonSpec, sc scope, d uvPythonData) error {
	dir, bin, path := uvPythonPaths(s, sc)
	releases, err := cpythonReleases(dir, s.minor())
	if err != nil {
		return err
	}
	if err := uvPythonUninstall(c, sc, s.minor(), releases, uvPythonDrop(releases, d.Before, "")); err != nil {
		if resource.CommandMissing(err) {
			return fmt.Errorf("uv is needed to remove uv_python %q: remove it before uv (depends_on), or set lifecycle { on_remove = \"forget\" }", id)
		}
		return err
	}
	return uvPythonRelink(c, sc, dir, bin, path, d.Link)
}

// uvPythonRelink makes the command at path point at link again, where it
// pointed before tend, unless something that is not uv's is there now, or
// link leads nowhere any more (a release uninstalled by hand), which is
// logged. With no link, a link of uv's there goes. dir and bin are the
// install and bin directories. It looks as root, through plain paths, as
// Read does, and changes the command as sc's owner, as uv makes it: a link
// a user put on the way, such as ~/.local/bin to a directory of theirs,
// leads tend where it leads uv, and tend changes nothing there that the
// user could not.
func uvPythonRelink(c *resource.Ctx, sc scope, dir, bin, path, link string) error {
	fi, err := lstat(path)
	switch {
	case err != nil:
		return err
	case fi == nil:
		if link == "" {
			return nil
		}
	case fi.Mode()&fs.ModeSymlink == 0:
		return nil // not uv's
	default:
		now, err := os.Readlink(path)
		switch {
		case err != nil:
			return err
		case !uvPythonInside(dir, bin, now) || now == link:
			return nil
		case link == "":
			_, err := c.Run(sc.command("rm", []string{"-f", "--", path}))
			return err
		}
	}
	target := link
	if !filepath.IsAbs(target) {
		target = filepath.Join(bin, target)
	}
	if _, err := os.Stat(target); err != nil {
		c.Logf("leaving %s as it is: %s, where it pointed before, is gone", path, link)
		return nil
	}
	// coreutils' ln -f makes the new link under a temporary name and
	// renames it over the command.
	_, err = c.Run(sc.command("ln", []string{"-sfT", "--", link, path}))
	return err
}
