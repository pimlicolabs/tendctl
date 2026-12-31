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
)

// UvPythonSpec is a CPython release uv installs, with its command.
type UvPythonSpec struct {
	Version string `hcl:"version" json:"version" plural:"versions" doc:"CPython version: \"3.12\" installs the latest 3.12 release uv knows and accepts any; \"3.12.4\" installs exactly that release and keeps python3.12 on it. One resource per minor version and user."`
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

// uvPythonData is what an update keeps to: Found are the release
// directories that were there before tend, which are not tend's to
// uninstall when a pin moves.
type uvPythonData struct {
	Found []string `json:"found,omitempty"`
}

type uvPythonImpl struct{}

// UvPython manages a CPython release that uv installs.
var UvPython = resource.Define[UvPythonSpec, uvPythonObserved, uvPythonData]("uv_python",
	"A CPython release installed with uv python install, with its command python3.X: for one user, in ~/.local/share/uv/python with the command in ~/.local/bin, or for every user, in /opt/uv/python with the command in /usr/local/bin. Needs uv 0.8 or later. On a Mac, set user: root does not run what Homebrew installs, and no shell has ~/.local/bin on PATH by itself. tend manages that a release of the version is installed and which release the command runs: \"3.12\" accepts any 3.12 release, so uv python upgrade is not drift; \"3.12.4\" keeps the command on exactly that release, and a new pin uninstalls the release the command ran before, unless it was there before tend. Removing it uninstalls every release of the minor version, but not one a uv tool still runs on (in /opt/uv/tools, or the user's ~/.local/share/uv/tools), and deletes the command. A release kept for a uv tool goes in the same apply when that moves the tool to another Python or removes it, and stays when a later one does. Environments made on it, such as with python3.12 -m venv or uv venv, are not looked for: they stop working when it is removed. Give a python_venv another python before you remove it.",
	false, uvPythonImpl{})

func (uvPythonImpl) Systems() []string { return linuxAndMacOS }

// DeleteUnused: a release that a uv tool runs on stays until the tool moves to
// another, and has no record by then.
func (uvPythonImpl) DeleteUnused() {}

func (uvPythonImpl) ID(s *UvPythonSpec) string {
	if s.User == "" {
		return s.minor()
	}
	return s.minor() + " (user " + s.User + ")"
}

// cpythonDir is the name of a release directory uv installs, such as
// cpython-3.12.4-linux-x86_64-gnu or cpython-3.12.4-macos-aarch64-none. uv's
// minor link (cpython-3.12-linux-…), variants (+freethreaded, +debug),
// pre-releases, other implementations and uv's own files (.lock, .temp) do
// not match.
var cpythonDir = regexp.MustCompile(`^cpython-(3\.[0-9]+\.[0-9]+)-(linux-[a-z0-9_]+-(gnu|musl)|macos-[a-z0-9_]+-none)$`)

// cpythonMinorLink is the name of uv's link to the newest release of a
// minor version, such as cpython-3.12-linux-x86_64-gnu, which uv moves to
// a release that stays when it uninstalls the one it led to.
var cpythonMinorLink = regexp.MustCompile(`^cpython-(3\.[0-9]+)-(linux-[a-z0-9_]+-(gnu|musl)|macos-[a-z0-9_]+-none)$`)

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
	// runs is the release directory the command leads to, "" for none.
	runs string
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
	fi, err := lstatPlain(path)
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
	st.runs = r.Name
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

// uvPythonCheckCommand refuses to install over a command that is not uv's,
// such as a Python make altinstall put there: uv would only warn, and
// --force would replace it.
func uvPythonCheckCommand(dir, bin, path string) error {
	fi, err := lstatPlain(path)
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
// reinstalled first: --force takes it as installed and leaves it so. Then
// it uninstalls replaced, a release directory ("" for none), and checks
// that the command runs the version.
func uvPythonInstall(c *resource.Ctx, s *UvPythonSpec, sc scope, replaced string) error {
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
	if replaced != "" {
		if releases, err = cpythonReleases(dir, s.minor()); err != nil {
			return err
		}
		if err := uvPythonUninstall(c, sc, s.minor(), releases, []string{replaced}); err != nil {
			return err
		}
	}
	st, err := uvPythonLook(s, dir, bin)
	switch {
	case err != nil:
		return err
	case len(st.releases) == 0:
		return fmt.Errorf("uv python install %s installed no %s release in %s", s.Version, s.minor(), dir)
	case st.version != s.Version && st.runs == "":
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

// uvPythonUninstall uninstalls drop, release directories of minor among
// releases, in sc, but those a uv tool of sc still runs on: a removal keeps
// what something else needs, and logs it. uv takes their names as requests, moves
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
	var d uvPythonData
	sc, err := needScope(c, s.User)
	if err != nil {
		return d, err
	}
	dir, _, _ := uvPythonPaths(s, sc)
	found, err := cpythonReleases(dir, s.minor())
	if err != nil {
		return d, err
	}
	for _, r := range found {
		d.Found = append(d.Found, r.Name)
	}
	if existing != nil && existing.Version == s.Version {
		return d, nil
	}
	if err := uvPythonReady(c, s, sc); err != nil {
		return d, err
	}
	// An adopted version's other releases stay, also the one the command
	// ran: tend did not install them, and a project may run on one.
	err = uvPythonInstall(c, s, sc, "")
	if err != nil && existing == nil {
		// A failed Create leaves nothing.
		if rerr := uvPythonRemove(c, s, sc); rerr != nil {
			err = fmt.Errorf("%w\nremoving what it installed: %v", err, rerr)
		}
	}
	return d, err
}

// uvPythonReady checks that uv can install s in sc.
func uvPythonReady(c *resource.Ctx, s *UvPythonSpec, sc scope) error {
	if err := checkUv(c, sc, uvPythonMinUv, "uv_python"); err != nil {
		return err
	}
	dir, bin, path := uvPythonPaths(s, sc)
	return uvPythonCheckCommand(dir, bin, path)
}

// Update installs s's version. A pinned one replaces the release the
// command ran, which is uninstalled, so pin changes do not pile up releases,
// unless it was there before tend.
func (uvPythonImpl) Update(c *resource.Ctx, s *UvPythonSpec, _ uvPythonObserved, d uvPythonData) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	if err := uvPythonReady(c, s, sc); err != nil {
		return err
	}
	dir, bin, _ := uvPythonPaths(s, sc)
	before, err := uvPythonLook(s, dir, bin)
	if err != nil {
		return err
	}
	replaced := ""
	// The command can lead to another minor version's release, which is not
	// s's.
	v, _ := parseCPythonDir(before.runs)
	if m, _ := majorMinor(v); s.exact() && m == s.minor() && v != s.Version && !slices.Contains(d.Found, before.runs) {
		replaced = before.runs
	}
	return uvPythonInstall(c, s, sc, replaced)
}

func (impl uvPythonImpl) Delete(c *resource.Ctx, s *UvPythonSpec, _ uvPythonData) error {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	err = uvPythonRemove(c, s, sc)
	if resource.CommandMissing(err) {
		return fmt.Errorf("uv is needed to remove uv_python %q: remove it before uv (depends_on), or forget it with a removed block (on_remove = \"forget\")", impl.ID(s))
	}
	if err != nil {
		return err
	}
	dir, _, _ := uvPythonPaths(s, sc)
	if left, err := cpythonReleases(dir, s.minor()); err != nil || len(left) == 0 {
		return err
	}
	kept := uvPythonsKept(c)
	*kept = append(*kept, uvPythonKept{s, sc})
	return nil
}

// uvPythonKept is a Python that a removal in this run kept a release of,
// because a uv tool runs on it. Its record went with that removal.
type uvPythonKept struct {
	s  *UvPythonSpec
	sc scope
}

// uvPythonsKept is the list of Pythons that removals in this run kept
// releases of.
func uvPythonsKept(c *resource.Ctx) *[]uvPythonKept {
	return resource.RunValue[[]uvPythonKept](c, "uv_python kept")
}

// uvPythonDropKept removes, after a uv tool of sc was uninstalled or
// installed anew, what removals earlier in this run kept for the uv tools of
// sc and none needs any more: the tool left the config with its Python, or
// moved to another one as it left, and that was removed before it.
func uvPythonDropKept(c *resource.Ctx, sc scope) error {
	for _, k := range *uvPythonsKept(c) {
		if k.sc.User != sc.User {
			continue
		}
		if err := uvPythonRemove(c, k.s, k.sc); err != nil {
			return err
		}
	}
	return nil
}

// uvPythonRemove uninstalls the releases of s's minor version, but those a
// uv tool runs on, then deletes the command if it is still a link of uv's.
// Nothing to uninstall needs no uv. It looks as root, through plain paths,
// as Read does, and deletes the command as sc's owner, as uv makes it: a
// link a user put on the way, such as ~/.local/bin to a directory of
// theirs, leads tend where it leads uv, and tend changes nothing there that
// the user could not.
func uvPythonRemove(c *resource.Ctx, s *UvPythonSpec, sc scope) error {
	dir, bin, path := uvPythonPaths(s, sc)
	releases, err := cpythonReleases(dir, s.minor())
	if err != nil {
		return err
	}
	var drop []string
	for _, r := range releases {
		drop = append(drop, r.Name)
	}
	if err := uvPythonUninstall(c, sc, s.minor(), releases, drop); err != nil {
		return err
	}
	fi, err := lstatPlain(path)
	if err != nil || fi == nil || fi.Mode()&fs.ModeSymlink == 0 {
		return err // gone, or not uv's
	}
	target, err := os.Readlink(path)
	if err != nil || !uvPythonInside(dir, bin, target) {
		return err
	}
	_, err = c.Run(sc.command("rm", []string{"-f", "--", path}))
	return err
}
