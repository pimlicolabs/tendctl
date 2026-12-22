package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// UvToolSpec is a Python application uv installs in its own environment.
type UvToolSpec struct {
	Name    string   `hcl:"name" json:"name" doc:"Package that provides the executables, such as \"ruff\". Case and runs of \"-\", \"_\" and \".\" do not matter (PEP 503)."`
	User    string   `hcl:"user,optional" json:"user,omitempty" doc:"Install it for this user: uv runs as them, with the tool in ~/.local/share/uv/tools and its commands in ~/.local/bin. Their home directory must exist. Omit it to install it for every user, as root: in /opt/uv/tools, with its commands in /usr/local/bin and Pythons uv downloads in /opt/uv/python."`
	Version string   `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, such as \"0.14.4\"; as with ==, \"0.14\" is also 0.14.0. Omit it to accept any version, so upgrades are not drift; tend's own reinstalls keep the installed one, and a pin made with uv tool install."`
	Extras  []string `hcl:"extras,optional" json:"extras,omitempty" doc:"Extras of the package to install, such as [\"socks\"]."`
	With    []string `hcl:"with,optional" json:"with,omitempty" doc:"Other packages for the tool's environment, such as plugins: a name, or name==version to pin it, such as [\"mkdocs-material==9.6.0\"]. It is the whole list: uv drops what an install does not name."`
	Python  string   `hcl:"python,optional" json:"python,omitempty" doc:"Python version of the tool's environment, as major.minor, such as \"3.12\": a system Python, or one uv installed or may download. Omit it to let uv choose when it installs; tend's own reinstalls keep a --python given to uv tool install."`
	Source  string   `hcl:"source,optional" json:"source,omitempty" doc:"Install from this instead of the index: the absolute path of a wheel or sdist, such as a download resource's path, or a URL uv accepts, such as \"git+https://github.com/org/tool@v1.2.0\". Set version to its version, so that a new source is installed, or list what makes it in triggers."`
}

// uvPythonVersion is python's form: major.minor, as uv's --python takes a
// version and uv tool list's interpreter cuts to.
var uvPythonVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func (s *UvToolSpec) Normalize() error {
	if s.User != "" {
		if err := checkAccountName("user", s.User); err != nil {
			return err
		}
	}
	if err := checkPyName("name", s.Name); err != nil {
		return fmt.Errorf("%w: put the version in version and extras in extras", err)
	}
	s.Name = pep503(s.Name)
	if s.Version != "" {
		if err := checkPyVersion(s.Version); err != nil {
			return err
		}
	}
	var err error
	if s.Extras, err = checkExtras(s.Extras); err != nil {
		return err
	}
	if s.With, err = checkWith(s.Name, s.With); err != nil {
		return err
	}
	if s.Python != "" && !uvPythonVersion.MatchString(s.Python) {
		return fmt.Errorf("python %q must be a version as major.minor, such as \"3.12\"", s.Python)
	}
	if s.Source != "" {
		return checkSource(s.Source)
	}
	return nil
}

// checkWith checks with's entries, each a name or name==version, and
// returns them as uv tool list shows them: names in PEP 503 form, sorted;
// nil for none. A name twice, or the tool's own, is an error.
func checkWith(tool string, with []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, w := range with {
		name, version, pinned := strings.Cut(w, "==")
		if checkPyName("with", name) != nil {
			return nil, fmt.Errorf("with entry %q must be a package name, or name==version, such as \"mkdocs-material==9.6.0\"", w)
		}
		name = pep503(name)
		switch {
		case name == tool:
			return nil, fmt.Errorf("with entry %q is the tool itself: set its version in version", w)
		case seen[name]:
			return nil, fmt.Errorf("with names %s twice", name)
		}
		seen[name] = true
		if pinned {
			if err := checkPyVersion(version); err != nil {
				return nil, fmt.Errorf("with entry %q: %w", w, err)
			}
			name += "==" + version
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return out, nil
}

// uvToolObserved holds the version and python only when the spec sets them,
// so upgrades and patch releases are not drift; extras and with always, as
// the whole lists; and what keeps the tool's commands from working.
type uvToolObserved struct {
	Version  string   `json:"version,omitempty"`
	Extras   []string `json:"extras,omitempty"`
	With     []string `json:"with,omitempty"`
	Python   string   `json:"python,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

// uvToolData is the undo data: empty for a tool tend installed.
type uvToolData struct {
	// Original is an adopted tool as uv listed it when tend took it on,
	// whatever the spec set; nil when its Python was already gone.
	Original *uvToolRecord `json:"original,omitempty"`
}

// uvToolRecord is a tool as uv tool list shows it, and what uv's receipt
// of it asks for besides.
type uvToolRecord struct {
	Version string   `json:"version"`
	Extras  []string `json:"extras,omitempty"`
	With    []string `json:"with,omitempty"`
	Python  string   `json:"python,omitempty"` // major.minor
	// Specifier is the version specifier of the receipt's requirement of
	// the tool, such as "==0.0.0.1" or ">=1.0,<2": empty for any version,
	// and for a requirement that is more than a name, extras and a
	// specifier (a URL, a path, a marker), which tend's installs do not
	// reproduce.
	Specifier string `json:"specifier,omitempty"`
	// PythonRequest is the receipt's Python request, what --python asked
	// for, such as "3.12"; empty for none.
	PythonRequest string `json:"python_request,omitempty"`
}

type uvToolImpl struct{}

// UvTool manages a Python application installed with uv tool install.
var UvTool = resource.Define[UvToolSpec, uvToolObserved, uvToolData]("uv_tool",
	"A Python application installed with uv tool install, in its own environment: for one user, as them, in ~/.local/share/uv/tools/<name> with its executables in ~/.local/bin, which login shells on both families put on PATH; or for every user, as root, in /opt/uv/tools/<name> with its executables in /usr/local/bin. Needs uv 0.9.2 or later on PATH first. The environment's Python follows uv's rules and the host's uv config, unless python asks for a version. Removing it uninstalls a tool tend installed; an adopted tool is put back as it was, if tend changed what it manages. A change in triggers reinstalls it.",
	false, uvToolImpl{})

func (uvToolImpl) ID(s *UvToolSpec) string {
	if s.User != "" {
		return s.Name + " (user " + s.User + ")"
	}
	return s.Name
}

// uvPythonGone is the problem of a tool whose interpreter was removed, by
// uv python uninstall or a distribution upgrade: uv lists it nowhere.
const uvPythonGone = "its Python is gone: bin/python is a broken link"

// uvListed is a tool in uv tool list's output: its record and the names of
// its executables.
type uvListed struct {
	uvToolRecord
	Executables []string
}

var (
	// uvListTool is a tool's line: its name, " v<version>" unless uv could
	// not read it, then bracketed groups, such as "[with: six]".
	uvListTool  = regexp.MustCompile(`^(\S+)(?: v(\S+))?((?: \[[^\]]*\])*)$`)
	uvListGroup = regexp.MustCompile(`\[([^\]]*)\]`)
)

// parseUvToolList reads uv tool list --show-with --show-extras
// --show-python, by tool name:
//
//	mkdocs v1.6.1 [extras: i18n] [with: mkdocs-material==9.6.0, pyyaml] [CPython 3.15.3]
//	- mkdocs
//
// Extras and with are sorted, and the interpreter is cut to major.minor.
// Lines that match nothing, such as "No tools installed", are skipped.
func parseUvToolList(out string) map[string]uvListed {
	tools := map[string]uvListed{}
	var last string
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\r\n")
		if exe, ok := strings.CutPrefix(line, "- "); ok {
			if t, ok := tools[last]; ok && last != "" {
				t.Executables = append(t.Executables, exe)
				tools[last] = t
			}
			continue
		}
		m := uvListTool.FindStringSubmatch(line)
		if m == nil {
			last = ""
			continue
		}
		t := uvListed{uvToolRecord: uvToolRecord{Version: m[2]}}
		for _, g := range uvListGroup.FindAllStringSubmatch(m[3], -1) {
			label, list, ok := strings.Cut(g[1], ": ")
			switch {
			case ok && label == "extras":
				t.Extras = sortedList(strings.Split(list, ", "))
			case ok && label == "with":
				t.With = sortedList(splitWith(list))
			case !ok:
				// The interpreter: "CPython 3.12.16", "PyPy 3.10.14".
				if f := strings.Fields(g[1]); len(f) == 2 {
					t.Python, _ = majorMinor(f[1])
				}
			}
		}
		last = m[1]
		tools[last] = t
	}
	return tools
}

// splitWith splits the with list uv shows, joined by ", ", into its
// requirements: a piece that starts with a version operator, as "<3" of
// "pygments>=2.0, <3", belongs to the one before.
func splitWith(list string) []string {
	var out []string
	for _, p := range strings.Split(list, ", ") {
		if len(out) > 0 && strings.ContainsAny(p[:min(1, len(p))], "<>=!~") {
			out[len(out)-1] += ", " + p
			continue
		}
		out = append(out, p)
	}
	return out
}

// sortedList is list sorted, nil when empty.
func sortedList(list []string) []string {
	list = slices.DeleteFunc(list, func(s string) bool { return s == "" })
	if len(list) == 0 {
		return nil
	}
	slices.Sort(list)
	return list
}

// uvToolProblems lists what keeps the commands exes of the tool name,
// whose environment is env, from working, sorted: a command missing from
// bin, or one that is not the environment's.
func uvToolProblems(bin, env, name string, exes []string) []string {
	var problems []string
	for _, exe := range exes {
		link := filepath.Join(bin, exe)
		fi, err := lstat(link)
		if err == nil && fi == nil {
			problems = append(problems, link+" is missing")
			continue
		}
		have, errHave := os.Stat(link)
		want, errWant := os.Stat(filepath.Join(env, "bin", exe))
		if err != nil || errHave != nil || errWant != nil || !os.SameFile(have, want) {
			problems = append(problems, link+" is not "+name+"'s command")
		}
	}
	slices.Sort(problems)
	return problems
}

// uvEnvBroken reports whether env is a tool environment whose bin/python
// is a link to nothing: its Python is gone.
func uvEnvBroken(env string) bool {
	python := filepath.Join(env, "bin", "python")
	fi, err := lstat(python)
	if err != nil || fi == nil || fi.Mode()&os.ModeSymlink == 0 {
		return false
	}
	_, err = os.Stat(python)
	return errors.Is(err, fs.ErrNotExist)
}

// uvToolEnv is where uv keeps the environment of the tool name in sc.
func uvToolEnv(sc scope, name string) string {
	_, tools, _ := uvDirs(sc.User, sc.Owner.Home)
	return filepath.Join(tools, name)
}

// listUvTool lists the tools uv has in sc, as sc's owner, and returns
// name's. --no-cache: a listing would otherwise make the cache directory.
func listUvTool(c *resource.Ctx, sc scope, name string) (t uvListed, ok bool, err error) {
	out, err := c.Output(uvCmd(c, sc, "tool", "list", "--no-cache", "--show-with", "--show-extras", "--show-python"))
	if err != nil {
		return uvListed{}, false, err
	}
	t, ok = parseUvToolList(out)[name]
	return t, ok, nil
}

// listUvToolReceipt is listUvTool with what the receipt of a listed tool
// asks for, for an install that keeps it.
func listUvToolReceipt(c *resource.Ctx, sc scope, name string) (t uvListed, ok bool, err error) {
	if t, ok, err = listUvTool(c, sc, name); err != nil || !ok {
		return t, ok, err
	}
	if t.Specifier, t.PythonRequest, err = readUvReceipt(sc, name); err != nil {
		return uvListed{}, false, err
	}
	return t, true, nil
}

// uvReceipt is uv's record of a tool, in its environment. uv writes it
// anew at each install from what that install names.
const uvReceipt = "uv-receipt.toml"

// readUvReceipt reads, of uv's receipt of the tool name in sc, what uv tool
// list does not show: the version specifier of the tool's requirement and
// the Python request (parseUvReceipt). A user's is read inside their home,
// without leaving it. No receipt asks for nothing.
func readUvReceipt(sc scope, name string) (specifier, python string, err error) {
	path := filepath.Join(uvToolEnv(sc, name), uvReceipt)
	var content []byte
	if sc.User == "" {
		content, _, err = readText(path)
	} else {
		r, home, herr := openHome(sc.Owner)
		if herr != nil || !home {
			return "", "", herr
		}
		defer r.Close()
		rel, rerr := filepath.Rel(r.Name(), path)
		if rerr != nil {
			return "", "", rerr
		}
		content, _, err = readFileIn(r, rel)
	}
	if err != nil {
		return "", "", err
	}
	if specifier, python, err = parseUvReceipt(name, content); err != nil {
		return "", "", fmt.Errorf("%s: %w", path, err)
	}
	return specifier, python, nil
}

// parseUvReceipt reads a uv-receipt.toml of the tool name:
//
//	[tool]
//	requirements = [
//	    { name = "pycowsay", specifier = "==0.0.0.1" },
//	    { name = "six", specifier = "==1.16.0" },
//	]
//	python = "3.12"
//
// specifier is that of the tool's own requirement when it holds only a
// name, extras and a specifier, else "": a URL, a path or a marker is not
// reproduced. python is the Python request, "" for none.
func parseUvReceipt(name string, content []byte) (specifier, python string, err error) {
	var receipt struct {
		Tool struct {
			Requirements []any  `toml:"requirements"`
			Python       string `toml:"python"`
		} `toml:"tool"`
	}
	if _, err := toml.Decode(string(content), &receipt); err != nil {
		return "", "", err
	}
	for _, r := range receipt.Tool.Requirements {
		req, ok := r.(map[string]any)
		if !ok || req["name"] != name {
			continue
		}
		for k := range req {
			if k != "name" && k != "extras" && k != "specifier" {
				return "", receipt.Tool.Python, nil
			}
		}
		specifier, _ = req["specifier"].(string)
		break
	}
	return specifier, receipt.Tool.Python, nil
}

// uvMinVersion is the oldest uv uv_tool works with: uv tool list's
// --show-python came in 0.9.2.
const uvMinVersion = "0.9.2"

// errUvMissing is checkUv's error when uv is not on the agent's PATH.
var errUvMissing = errors.New("uv is not installed: install it first, with an apt_package or dnf_package in depends_on")

// checkUv finds uv and checks its version, once per run.
func checkUv(c *resource.Ctx) error {
	v, err := uvVersion(c)
	if resource.CommandMissing(err) {
		return errUvMissing
	}
	if err != nil {
		return err
	}
	return requireVersion(c, "uv", v, uvMinVersion, "uv_tool")
}

func (uvToolImpl) Read(c *resource.Ctx, s *UvToolSpec) (uvToolObserved, bool, error) {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return uvToolObserved{}, false, err
	}
	v, err := uvVersion(c)
	if resource.CommandMissing(err) {
		return uvToolObserved{}, false, nil // the same apply may install uv
	}
	if err != nil {
		return uvToolObserved{}, false, err
	}
	if err := requireVersion(c, "uv", v, uvMinVersion, "uv_tool"); err != nil {
		return uvToolObserved{}, false, err
	}
	t, listed, err := listUvTool(c, sc, s.Name)
	if err != nil {
		return uvToolObserved{}, false, err
	}
	return uvToolObserve(s, sc, t, listed)
}

// uvToolObserve is what Read reports of the tool uv listed as t, or did
// not list: a tool whose environment is there with its Python gone shows
// only that problem; anything else unlisted is absent.
func uvToolObserve(s *UvToolSpec, sc scope, t uvListed, listed bool) (uvToolObserved, bool, error) {
	env := uvToolEnv(sc, s.Name)
	if !listed {
		if uvEnvBroken(env) {
			return uvToolObserved{Problems: []string{uvPythonGone}}, true, nil
		}
		return uvToolObserved{}, false, nil
	}
	_, _, bin := uvDirs(sc.User, sc.Owner.Home)
	o := uvToolObserved{Extras: t.Extras, With: t.With, Problems: uvToolProblems(bin, env, s.Name, t.Executables)}
	if s.Version != "" {
		// uv takes name==0.14 for 0.14.0, and lists that: it is the spec's.
		o.Version = t.Version
		if pyVersionMatches(s.Version, t.Version) {
			o.Version = s.Version
		}
	}
	if s.Python != "" {
		o.Python = t.Python
	}
	return o, true, nil
}

func (uvToolImpl) Desired(c *resource.Ctx, s *UvToolSpec) (uvToolObserved, error) {
	return uvToolObserved{Version: s.Version, Extras: s.Extras, With: s.With, Python: s.Python}, nil
}

// uvInstall is one uv tool install.
type uvInstall struct {
	Name, Version, Source, Python string
	// Specifier is the requirement's version specifier when it names
	// neither version nor source, such as ">=1.0,<2".
	Specifier    string
	Extras, With []string
	// Reinstall reinstalls the tool's package, which links its commands
	// again: a plain install of what is there does nothing.
	Reinstall bool
}

// args are uv's arguments: the requirement last, after every option.
func (in uvInstall) args() []string {
	args := []string{"tool", "install"}
	if in.Python != "" {
		args = append(args, "--python", in.Python)
	}
	if in.Reinstall {
		args = append(args, "--reinstall-package", in.Name)
	}
	for _, w := range in.With {
		args = append(args, "--with", w)
	}
	req := pyRequirement(in.Name, in.Extras, in.Version, in.Source)
	if in.Version == "" && in.Source == "" {
		req += in.Specifier
	}
	return append(args, req)
}

// uvToolInstall runs in, in sc. keep is a version to hold when in sets
// neither version nor source: uv would install the newest when it
// reinstalls or makes the environment anew. It installs keep first, then in
// as it is, which keeps that version and leaves uv's record of the tool
// with in's specifier, none or a range, so uv tool upgrade upgrades it as
// before; when that specifier is ==keep, the first install is all.
func uvToolInstall(c *resource.Ctx, sc scope, in uvInstall, keep string) error {
	run := func(in uvInstall) error {
		args := in.args()
		c.Logf("uv %s%s", strings.Join(args, " "), uvScopeNote(sc))
		_, err := c.Run(uvCmd(c, sc, args...))
		return err
	}
	if keep != "" && in.Version == "" && in.Source == "" {
		pinned := in
		pinned.Version = keep
		if err := run(pinned); err != nil || in.Specifier == "=="+keep {
			return err
		}
		in.Reinstall = false
	}
	return run(in)
}

// uvScopeNote names the user in logs: " (user dev)", or "" for every user.
func uvScopeNote(sc scope) string {
	if sc.User == "" {
		return ""
	}
	return " (user " + sc.User + ")"
}

// uvSpecInstall is the install that converges s from what uv lists as t,
// or did not list: each attribute as s says where current, what Read
// observed, differs from s, else as t has it, so an attribute the
// lifecycle ignores stays as it is. What s does not set stays as uv's
// receipt asks: an unpinned spec holds the listed version (keep) under the
// receipt's specifier, a person's pin included, and a spec without python
// passes the receipt's Python request, which an install without --python
// drops.
func uvSpecInstall(s *UvToolSpec, current uvToolObserved, t uvListed, listed bool) (in uvInstall, keep string) {
	in = uvInstall{Name: s.Name, Version: s.Version, Source: s.Source, Python: s.Python, Extras: s.Extras, With: s.With}
	in.Reinstall = slices.ContainsFunc(current.Problems, func(p string) bool { return p != uvPythonGone })
	if !listed {
		return in, ""
	}
	if slices.Equal(current.Extras, s.Extras) {
		in.Extras = t.Extras
	}
	if slices.Equal(current.With, s.With) {
		in.With = t.With
	}
	switch {
	case s.Python == "":
		in.Python = t.PythonRequest
	case current.Python == s.Python:
		in.Python = t.Python
	}
	switch {
	case s.Source != "":
	case s.Version == "":
		keep, in.Specifier = t.Version, t.Specifier
	case current.Version == s.Version:
		in.Version = t.Version
	}
	return in, keep
}

// uvSourceVersion checks, when s installs a source and sets version, that
// the source held that version.
func uvSourceVersion(c *resource.Ctx, sc scope, s *UvToolSpec) error {
	if s.Source == "" || s.Version == "" {
		return nil
	}
	t, listed, err := listUvTool(c, sc, s.Name)
	switch {
	case err != nil:
		return err
	case !listed:
		return fmt.Errorf("uv tool install %s left no tool %s", s.Source, s.Name)
	case !pyVersionMatches(s.Version, t.Version):
		return fmt.Errorf("%s installs %s %s, not %s", s.Source, s.Name, t.Version, s.Version)
	}
	return nil
}

func (uvToolImpl) Create(c *resource.Ctx, s *UvToolSpec, existing *uvToolObserved) (uvToolData, error) {
	sc, err := needScope(c, s.User)
	if err != nil {
		return uvToolData{}, err
	}
	if err := checkUv(c); err != nil {
		return uvToolData{}, err
	}
	if existing == nil {
		// A failed install leaves nothing: uv removes the environment it
		// was making.
		in, _ := uvSpecInstall(s, uvToolObserved{}, uvListed{}, false)
		if err := uvToolInstall(c, sc, in, ""); err != nil {
			return uvToolData{}, err
		}
		if err := uvSourceVersion(c, sc, s); err != nil {
			if uerr := uvToolUninstall(c, sc, s.Name); uerr != nil {
				err = fmt.Errorf("%w\nremoving what it installed: %v", err, uerr)
			}
			return uvToolData{}, err
		}
		return uvToolData{}, nil
	}
	t, listed, err := listUvToolReceipt(c, sc, s.Name)
	if err != nil {
		return uvToolData{}, err
	}
	var d uvToolData
	if listed {
		d.Original = &t.uvToolRecord
	}
	if uvToolConverged(*existing, s) {
		return d, nil
	}
	// A failed install leaves the tool as it was: uv keeps the environment
	// it had.
	in, keep := uvSpecInstall(s, *existing, t, listed)
	if err := uvToolInstall(c, sc, in, keep); err != nil {
		return uvToolData{}, err
	}
	if err := uvSourceVersion(c, sc, s); err != nil {
		// What the source installed is not the spec's version: put the
		// original back, as far as it can.
		if d.Original != nil {
			back, keep, _ := uvRestore(s, *d.Original, uvListed{}, false)
			if rerr := uvToolInstall(c, sc, back, keep); rerr != nil {
				err = fmt.Errorf("%w\nputting back %s %s: %v", err, s.Name, d.Original.Version, rerr)
			}
		}
		return uvToolData{}, err
	}
	return d, nil
}

// uvToolConverged reports whether o is what Desired gives for s.
func uvToolConverged(o uvToolObserved, s *UvToolSpec) bool {
	return o.Version == s.Version && o.Python == s.Python && slices.Equal(o.Extras, s.Extras) &&
		slices.Equal(o.With, s.With) && len(o.Problems) == 0
}

func (uvToolImpl) Update(c *resource.Ctx, s *UvToolSpec, current uvToolObserved, _ uvToolData) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	if err := checkUv(c); err != nil {
		return err
	}
	t, listed, err := listUvToolReceipt(c, sc, s.Name)
	if err != nil {
		return err
	}
	in, keep := uvSpecInstall(s, current, t, listed)
	if err := uvToolInstall(c, sc, in, keep); err != nil {
		return err
	}
	return uvSourceVersion(c, sc, s)
}

// Trigger reinstalls the tool as it is: a wheel rebuilt under one version,
// a git source at a moving ref, native code after a library changed. Its
// commands are linked again.
func (uvToolImpl) Trigger(c *resource.Ctx, s *UvToolSpec) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	if err := checkUv(c); err != nil {
		return err
	}
	t, listed, err := listUvToolReceipt(c, sc, s.Name)
	if err != nil {
		return err
	}
	in, keep := uvSpecInstall(s, uvToolObserved{Version: s.Version, Extras: s.Extras, With: s.With, Python: s.Python}, t, listed)
	in.Reinstall = true
	if err := uvToolInstall(c, sc, in, keep); err != nil {
		return err
	}
	return uvSourceVersion(c, sc, s)
}

// uvToolUninstall runs uv tool uninstall name in sc: its environment and
// its commands go, also with its Python gone.
func uvToolUninstall(c *resource.Ctx, sc scope, name string) error {
	c.Logf("uv tool uninstall %s%s", name, uvScopeNote(sc))
	_, err := c.Run(uvCmd(c, sc, "tool", "uninstall", name))
	return err
}

// uvKeepForeign keeps, through uv tool uninstall of the tool name whose
// environment is env, what sits in bin under its commands' names without
// being the environment's command: uv removes every path its record of the
// tool lists, whatever is there now, and what tend did not install is not
// tend's to remove. The names are exes, the commands uv lists, or, for a
// tool uv does not list because its Python is gone, every name in the
// environment's bin. Each such file gets a second link beside it, so the
// uninstall removes only a name; putBack, run after the uninstall, puts
// back those uv removed and drops the second links. A directory is left
// alone: uv cannot remove it either.
func uvKeepForeign(c *resource.Ctx, bin, env, name string, exes []string) (putBack func() error, err error) {
	if len(exes) == 0 {
		entries, err := os.ReadDir(filepath.Join(env, "bin"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		for _, e := range entries {
			exes = append(exes, e.Name())
		}
	}
	r, err := os.OpenRoot(bin)
	if errors.Is(err, fs.ErrNotExist) {
		return func() error { return nil }, nil
	}
	if err != nil {
		return nil, err
	}
	type kept struct{ exe, second string }
	var keep []kept
	putBack = func() error {
		defer r.Close()
		var errs []error
		for _, k := range keep {
			path := filepath.Join(bin, k.exe)
			_, err := r.Lstat(k.exe)
			if errors.Is(err, fs.ErrNotExist) {
				// uv removed it.
				if err = r.Rename(k.second, k.exe); err == nil {
					c.Logf("keeping %s: it is not %s's command", path, name)
					continue
				}
			} else if err == nil {
				// uv left it: drop the second link.
				if err = r.Remove(k.second); err == nil || errors.Is(err, fs.ErrNotExist) {
					continue
				}
			}
			errs = append(errs, fmt.Errorf("putting back %s, which is not %s's command: %w; it is also at %s", path, name, err, filepath.Join(bin, k.second)))
		}
		return errors.Join(errs...)
	}
	for _, exe := range exes {
		if exe != filepath.Base(exe) || exe == "." || exe == ".." {
			continue
		}
		fi, err := r.Lstat(exe)
		if errors.Is(err, fs.ErrNotExist) || err == nil && (fi.IsDir() || uvOwnCommand(r, bin, env, exe)) {
			continue
		}
		second := fmt.Sprintf(".%s.tend-keep-%08x", exe, rand.Uint32())
		if err == nil {
			err = r.Link(exe, second)
		}
		if err != nil {
			return nil, errors.Join(fmt.Errorf("keeping %s through the uninstall: %w", filepath.Join(bin, exe), err), putBack())
		}
		keep = append(keep, kept{exe, second})
	}
	return putBack, nil
}

// uvOwnCommand reports whether exe in bin, opened as r, is the command uv
// linked for the environment env: a link to env's bin/<exe>, even one whose
// file is gone, or that same file.
func uvOwnCommand(r *os.Root, bin, env, exe string) bool {
	want := filepath.Join(env, "bin", exe)
	if target, err := r.Readlink(exe); err == nil && target == want {
		return true
	}
	have, errHave := os.Stat(filepath.Join(bin, exe))
	w, errWant := os.Stat(want)
	return errHave == nil && errWant == nil && os.SameFile(have, w)
}

func (uvToolImpl) Delete(c *resource.Ctx, s *UvToolSpec, own state.Ownership, d uvToolData) error {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	env := uvToolEnv(sc, s.Name)
	fi, err := lstat(env)
	if err != nil || fi == nil {
		return err
	}
	if own == state.Adopted && d.Original == nil {
		return nil
	}
	if err := checkUv(c); err != nil {
		if errors.Is(err, errUvMissing) {
			return fmt.Errorf("uv is needed to remove uv_tool %q: remove it before uv (depends_on), or set lifecycle { on_remove = \"forget\" }", uvToolImpl{}.ID(s))
		}
		return err
	}
	t, listed, err := listUvTool(c, sc, s.Name)
	if err != nil || !listed && !uvEnvBroken(env) {
		return err // not a tool uv knows
	}
	if own != state.Adopted {
		_, _, bin := uvDirs(sc.User, sc.Owner.Home)
		putBack, err := uvKeepForeign(c, bin, env, s.Name, t.Executables)
		if err != nil {
			return err
		}
		return errors.Join(uvToolUninstall(c, sc, s.Name), putBack())
	}
	if listed {
		if t.Specifier, t.PythonRequest, err = readUvReceipt(sc, s.Name); err != nil {
			return err
		}
	}
	in, keep, needed := uvRestore(s, *d.Original, t, listed)
	if !needed {
		return nil
	}
	if err := uvToolInstall(c, sc, in, keep); err != nil {
		return fmt.Errorf("cannot restore %s: %w; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", s.Name, err)
	}
	return nil
}

// uvRestore is the install that puts back what tend changed of an adopted
// tool, orig as it was, now as uv lists it, or did not list because its
// Python is gone (conventions 3.5): extras and with always, the version
// and python only when s, the last applied spec, set them. The version
// comes back held, under its receipt's specifier (pinned, a range or none,
// as it was), and the interpreter under its receipt's Python request; one
// that had no request comes back as its version, which the receipt then
// asks for, unless the interpreter is still the one it had: without
// --python, uv keeps the environment's. Where s left them unset, the tool
// keeps its current ones, as its receipt asks now; with its Python gone,
// orig's throughout. needed is false when nothing differs.
func uvRestore(s *UvToolSpec, orig uvToolRecord, now uvListed, listed bool) (in uvInstall, keep string, needed bool) {
	in = uvInstall{Name: s.Name, Specifier: orig.Specifier, Python: orig.PythonRequest, Extras: orig.Extras, With: orig.With}
	keep = orig.Version
	if !listed {
		if in.Python == "" {
			in.Python = orig.Python
		}
		return in, keep, true
	}
	versionChanged := now.Version != orig.Version || now.Specifier != orig.Specifier
	pythonChanged := now.Python != orig.Python || orig.PythonRequest != "" && now.PythonRequest != orig.PythonRequest
	if slices.Equal(now.Extras, orig.Extras) && slices.Equal(now.With, orig.With) &&
		(s.Version == "" || !versionChanged) && (s.Python == "" || !pythonChanged) {
		return uvInstall{}, "", false
	}
	if s.Version == "" {
		keep, in.Specifier = now.Version, now.Specifier
	}
	switch {
	case s.Python == "":
		in.Python = now.PythonRequest
	case in.Python == "" && now.Python != orig.Python:
		in.Python = orig.Python
	}
	return in, keep, true
}
