package resources

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// UvToolSpec is a Python application uv installs in its own environment.
type UvToolSpec struct {
	Name    string   `hcl:"name" json:"name" plural:"names,source" doc:"Package that provides the executables, such as \"ruff\". Case and runs of \"-\", \"_\" and \".\" do not matter (PEP 503)."`
	User    string   `hcl:"user,optional" json:"user,omitempty" doc:"Install it for this user: uv runs as them, with the tool in ~/.local/share/uv/tools and its commands in ~/.local/bin. Their home directory must exist. Omit it to install it for every user, as root: in /opt/uv/tools, with its commands in /usr/local/bin and Pythons uv downloads in /opt/uv/python. When root owns the environment, let only root change anything in it: tend runs its Python as root."`
	Version string   `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, such as \"0.14.4\"; as with ==, \"0.14\" is also 0.14.0. Omit it to accept any version, so upgrades are not drift; tend's own reinstalls keep the installed one, and a pin made with uv tool install."`
	Extras  []string `hcl:"extras,optional" json:"extras,omitempty" doc:"Extras of the package to install, such as [\"socks\"]."`
	With    []string `hcl:"with,optional" json:"with,omitempty" doc:"Other packages for the tool's environment, such as plugins: a name, or name==version to pin it, such as [\"mkdocs-material==9.6.0\"]. It is the whole list: uv drops what an install does not name."`
	Python  string   `hcl:"python,optional" json:"python,omitempty" doc:"Python version of the tool's environment, as major.minor, such as \"3.12\": a system Python, or one uv installed or may download. Omit it to let uv choose when it installs; tend's own reinstalls keep a --python given to uv tool install. Set it when the tool was installed with a --python that only your own shell finds."`
	Source  string   `hcl:"source,optional" json:"source,omitempty" doc:"Install from this instead of the index: the absolute path of a wheel or sdist, such as a download resource's path, or a URL uv accepts, such as \"git+https://github.com/org/tool@v1.2.0\". Set version to its version, so that a new source is installed, or list what makes it in triggered_by. Without it, tend does not change or reinstall a tool that was installed from a file, a URL or git by hand: the apply fails, as the index can have another package of that name. It fails too for one from another index, until uv.toml has that index, and for one with constraints or overrides."`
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

type uvToolImpl struct{}

// UvTool manages a Python application installed with uv tool install.
var UvTool = resource.Define[UvToolSpec, uvToolObserved, struct{}]("uv_tool",
	"A Python application installed with uv tool install, in its own environment: for one user, as them, in ~/.local/share/uv/tools/<name> with its executables in ~/.local/bin, which login shells on Linux put on PATH; or for every user, as root, in /opt/uv/tools/<name> with its executables in /usr/local/bin. Needs uv 0.9.2 or later on PATH first. On a Mac, set user: root does not run what Homebrew installs, and no shell has ~/.local/bin on PATH by itself. The environment's Python follows uv's rules and the host's uv config, unless python asks for a version. A change in triggered_by reinstalls it. Removing it uninstalls the tool.",
	false, uvToolImpl{})

func (uvToolImpl) Systems() []string { return linuxAndMacOS }

func (uvToolImpl) ID(s *UvToolSpec) string {
	if s.User != "" {
		return s.Name + " (user " + s.User + ")"
	}
	return s.Name
}

// uvPythonGone is the problem of a tool whose interpreter was removed, by
// uv python uninstall or a distribution upgrade: uv lists it nowhere.
const uvPythonGone = "its Python is gone: bin/python is a broken link"

// uvGone is the problem of a tool whose uv is not on the agent's PATH: what
// uv would list of it is not known.
const uvGone = "uv is not installed"

// uvListed is a tool as uv tool list shows it, and what uv's receipt of it
// asks for besides, also of one whose Python is gone (listUvToolReceipt).
type uvListed struct {
	Version     string
	Extras      []string
	With        []string
	Python      string   // major.minor
	Executables []string // their names
	// Specifier is the version specifier of the receipt's requirement of
	// the tool, such as "==0.0.0.1" or ">=1.0,<2": empty for any version.
	Specifier string
	// PythonRequest is the receipt's Python request, what --python asked
	// for, such as "3.12"; empty for none.
	PythonRequest string
	// PythonGone is set for a tool that uv does not list, as its Python is gone.
	PythonGone bool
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
		t := uvListed{Version: m[2]}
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
		fi, err := lstatPlain(link)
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
	fi, err := lstatPlain(python)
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

// refuseOthersUv refuses to run uv in sc for a tool when it is root's, and not only
// root can change a Python that uv may run (errOthersApp): to list the tools, uv
// runs that of each, and to install one it tries those it downloaded.
func refuseOthersUv(sc scope) error {
	if sc.Owner.UID != 0 {
		return nil
	}
	pythons, tools, _ := uvDirs(sc.User, sc.Owner.Home)
	if err := refuseOthersApps([]string{tools, pythons}, nil); err != nil {
		return err
	}
	interpreters, err := filepath.Glob(filepath.Join(pythons, "*", "bin", "python3"))
	if err != nil {
		return err
	}
	var o othersCheck
	for _, python := range interpreters {
		if who, err := o.way(python); err != nil {
			return err
		} else if who != "" {
			return errOthersApp{pythons, who}
		}
	}
	entries, err := os.ReadDir(tools)
	if err != nil && !isGone(err) {
		return err
	}
	var envs []string
	for _, e := range entries {
		if e.IsDir() || e.Type()&fs.ModeSymlink != 0 { // uv installs through a link
			envs = append(envs, filepath.Join(tools, e.Name()))
		}
	}
	return refuseOthersApps(nil, envs)
}

// listUvTool lists the tools uv has in sc, as sc's owner, and returns
// name's. --no-cache: a listing would otherwise make the cache directory.
func listUvTool(c *resource.Ctx, sc scope, name string) (t uvListed, ok bool, err error) {
	if err := refuseOthersUv(sc); err != nil {
		return uvListed{}, false, err
	}
	out, err := c.Output(uvCmd(c, sc, "tool", "list", "--no-cache", "--show-with", "--show-extras", "--show-python"))
	if err != nil {
		return uvListed{}, false, err
	}
	t, ok = parseUvToolList(out)[name]
	return t, ok, nil
}

// listUvToolReceipt is listUvTool with what the receipt of the tool asks for, for
// an install of s over it that keeps that. What such an install would drop is an
// error (keepsUvOrigin). A tool whose Python is gone, which uv does not list, has
// the version that its environment holds and the Python that it was made for, if
// tend can read them, and is else as s says.
func listUvToolReceipt(c *resource.Ctx, sc scope, s *UvToolSpec) (t uvListed, ok bool, err error) {
	t, ok, err = listUvTool(c, sc, s.Name)
	if err != nil {
		return uvListed{}, false, err
	}
	asked, err := readUvReceipt(c, sc, s.Name)
	if err != nil {
		return uvListed{}, false, err
	}
	if err := keepsUvOrigin(c, sc, s, asked); err != nil {
		return uvListed{}, false, err
	}
	if env := uvToolEnv(sc, s.Name); !ok && uvEnvBroken(env) {
		version := cmp.Or(installedDists(env)[s.Name], s.Version)
		cfg, _ := parsePyvenvCfg(filepath.Join(env, "pyvenv.cfg"))
		python := cmp.Or(cfg.Version, s.Python)
		t, ok = uvListed{Version: version, Extras: s.Extras, With: s.With, Python: python, PythonGone: true}, true
	}
	if ok {
		t.Specifier, t.PythonRequest = asked.Specifier, asked.Python
	}
	return t, ok, nil
}

// keepsUvOrigin fails when an install of s would drop what a person asked uv for,
// by the receipt: a file, a URL or a git repository, which the package of that name
// on the index would replace; an index; constraints. A source in s says where the
// tool is to come from, and a config that drops its source asks for the index's. An
// index of the owner's configuration is one that tend's installs use too, and one
// that was there when tend last installed the tool (saveUvIndexes) is no person's.
func keepsUvOrigin(c *resource.Ctx, sc scope, s *UvToolSpec, asked uvAsked) error {
	if s.Source != "" {
		return nil
	}
	was, _ := c.Applied.(*UvToolSpec)
	if asked.Origin != "" && (was == nil || uvSourceOrigin(was.Source) != asked.Origin) {
		return otherOrigin(c, s.Name, asked.Origin)
	}
	if len(asked.Indexes) > 0 {
		config, own, err := uvConfigIndexes(c, sc)
		if err != nil {
			return err
		}
		before, err := readUvIndexes(c, s)
		if err != nil {
			return err
		}
		for _, x := range asked.Indexes {
			if key := uvIndexKey(x.URL, "/"); !slices.Contains(config, key) && !slices.Contains(before, key) {
				return fmt.Errorf("%s was installed from the %s %s, where a reinstall by tend would not look first: put it in %s, before any other, or uninstall %s first",
					s.Name, x.Kind, withoutLogin(c, x.URL, redactSource), own, s.Name)
			}
		}
	}
	if len(asked.Options) > 0 {
		return fmt.Errorf("%s was installed with %s, which a reinstall by tend would drop: uninstall it first", s.Name, strings.Join(asked.Options, " and "))
	}
	return nil
}

// uvIndexesPath is where tend keeps the indexes, as uvIndexKey gives them, that the
// receipt of the tool s had when tend last installed it. tend names none to uv, so
// they were the configuration's, which can have others since; in the receipt they
// look like those that a person named. It is a file of its own rather than the
// resource's data in state, which Update cannot change.
func uvIndexesPath(c *resource.Ctx, s *UvToolSpec) string {
	return filepath.Join(c.DataDir, "uv_tool-"+sha256Hex([]byte(uvToolImpl{}.ID(s)))[:16]+".json")
}

// readUvIndexes reads what saveUvIndexes saved for s: none when there is nothing.
func readUvIndexes(c *resource.Ctx, s *UvToolSpec) ([]string, error) {
	path := uvIndexesPath(c, s)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var indexes []string
	if err := json.Unmarshal(raw, &indexes); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return indexes, nil
}

// saveUvIndexes saves indexes for s, readable by root alone; none removes the file.
func saveUvIndexes(c *resource.Ctx, s *UvToolSpec, indexes []uvIndex) error {
	path := uvIndexesPath(c, s)
	if len(indexes) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	var keys []string
	for _, x := range indexes {
		keys = append(keys, uvIndexKey(x.URL, "/"))
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		return err
	}
	self := meta{Mode: "0600", Owner: userName(uint32(os.Getuid())), Group: groupName(uint32(os.Getgid()))}
	return writeFile(path, raw, self, nil, "")
}

// uvConfigIndexes are the indexes, as uvIndexKey gives them, that uv tool finds
// packages in by its configuration when sc's owner runs it: their own file, whose
// path is own, over the first there is for every user.
func uvConfigIndexes(c *resource.Ctx, sc scope) (indexes []string, own string, err error) {
	own = filepath.Join(sc.Owner.Home, ".config", "uv", "uv.toml")
	options, _, err := readUvConfig(c, sc, own)
	if err != nil {
		return nil, "", err
	}
	for _, path := range []string{"/etc/xdg/uv/uv.toml", "/etc/uv/uv.toml"} {
		system, exists, err := readUvConfig(c, sc, path)
		if err != nil {
			return nil, "", err
		}
		if exists {
			options = options.over(system)
			break
		}
	}
	for _, x := range options.withPyPI().used() {
		indexes = append(indexes, x.URL)
	}
	return indexes, own, nil
}

// readUvConfig reads the uv.toml at path as sc's owner, with its indexes as
// uvIndexKey gives them.
func readUvConfig(c *resource.Ctx, sc scope, path string) (o uvIndexOptions, exists bool, err error) {
	content, exists, err := sc.readFile(c, path)
	if err != nil || !exists {
		return uvIndexOptions{}, false, err
	}
	if _, err := toml.Decode(string(content), &o); err != nil {
		return uvIndexOptions{}, false, fmt.Errorf("%s: %w", path, err)
	}
	dir := filepath.Dir(path)
	for i, x := range o.Index {
		o.Index[i].URL = uvIndexKey(x.URL, dir)
	}
	if o.IndexURL != "" {
		o.IndexURL = uvIndexKey(o.IndexURL, dir)
	}
	for _, list := range [][]string{o.ExtraIndexURL, o.FindLinks} {
		for i, u := range list {
			list[i] = uvIndexKey(u, dir)
		}
	}
	return o, true, nil
}

// uvIndexOptions are the options that say where uv finds packages, as a uv.toml
// and a receipt have them. uv writes those of a uv.toml into the receipt too.
type uvIndexOptions struct {
	Index         []uvIndexOption `toml:"index"`
	IndexURL      string          `toml:"index-url"`
	ExtraIndexURL []string        `toml:"extra-index-url"`
	NoIndex       *bool           `toml:"no-index"`
	FindLinks     []string        `toml:"find-links"`
}

type uvIndexOption struct {
	Name     string `toml:"name"`
	URL      string `toml:"url"`
	Default  bool   `toml:"default"`
	Explicit bool   `toml:"explicit"`
}

// over is what uv makes of o, a user's options, and those for every user: both
// lists, and the user's index-url and no-index if they are set.
func (o uvIndexOptions) over(system uvIndexOptions) uvIndexOptions {
	o.Index = slices.Concat(o.Index, system.Index)
	o.IndexURL = cmp.Or(o.IndexURL, system.IndexURL)
	o.ExtraIndexURL = slices.Concat(o.ExtraIndexURL, system.ExtraIndexURL)
	o.NoIndex = cmp.Or(o.NoIndex, system.NoIndex)
	o.FindLinks = slices.Concat(o.FindLinks, system.FindLinks)
	return o
}

// withPyPI is o with PyPI, where uv looks when o has no default, if uv looks in no
// other index of o before: it takes a package that both have from that one.
func (o uvIndexOptions) withPyPI() uvIndexOptions {
	other := func(x uvIndexOption) bool { return x.Default || !x.Explicit }
	if !slices.ContainsFunc(o.Index, other) && len(o.ExtraIndexURL) == 0 {
		o.IndexURL = cmp.Or(o.IndexURL, "https://pypi.org/simple")
	}
	return o
}

// uvIndex is a place where uv finds packages: an "index", or the "find-links" of a
// directory or page.
type uvIndex struct{ Kind, URL string }

// used are the places of o where uv looks for a tool. It takes the first index of a
// name, and the first default, which index-url is too. An explicit one is only for
// the packages that a project takes from it. With no-index it takes none.
func (o uvIndexOptions) used() []uvIndex {
	if o.NoIndex != nil && *o.NoIndex {
		o = uvIndexOptions{FindLinks: o.FindLinks}
	}
	var l []uvIndex
	names, hasDefault := map[string]bool{}, false
	for _, x := range o.Index {
		if x.Name != "" && names[x.Name] {
			continue
		}
		names[x.Name] = true
		if !x.Explicit && !(x.Default && hasDefault) {
			l = append(l, uvIndex{"index", x.URL})
		}
		hasDefault = hasDefault || x.Default
	}
	for _, u := range o.ExtraIndexURL {
		l = append(l, uvIndex{"index", u})
	}
	if o.IndexURL != "" && !hasDefault {
		l = append(l, uvIndex{"index", o.IndexURL})
	}
	for _, u := range o.FindLinks {
		l = append(l, uvIndex{"find-links", u})
	}
	return l
}

// uvIndexKey is an index's URL in a form that is the same for the one a uv.toml in
// dir has and the one uv makes of it in a receipt: without a login, which uv leaves
// out, and a path as a file: URL.
func uvIndexKey(index, dir string) string {
	index = pipxURLUserinfo.ReplaceAllString(index, "$1://")
	if !strings.Contains(index, "://") {
		if !filepath.IsAbs(index) {
			index = filepath.Join(dir, index)
		}
		return "file://" + filepath.Clean(index)
	}
	u, err := url.Parse(index)
	if err != nil {
		return index
	}
	return strings.ToLower(u.Scheme+"://"+u.Host) + filepath.Clean("/"+u.Path)
}

// uvReceipt is uv's record of a tool, in its environment. uv writes it
// anew at each install from what that install names.
const uvReceipt = "uv-receipt.toml"

// uvAsked is what a tool's receipt says that uv tool list does not show.
type uvAsked struct {
	Specifier string // uvListed's
	Python    string // the Python request, "" for none
	// Origin is where the tool came from when not from an index, as source takes
	// it: a path, or a URL.
	Origin string
	// Indexes are those uv looked in, by options, variables or a uv.toml.
	Indexes []uvIndex
	// Options are what else an install drops that does not name it, such as
	// "constraints".
	Options []string
}

// readUvReceipt reads uv's receipt of the tool name in sc (parseUvReceipt), as sc's
// owner: a link on the way to it leads where it leads uv. No receipt asks for
// nothing.
func readUvReceipt(c *resource.Ctx, sc scope, name string) (uvAsked, error) {
	path := filepath.Join(uvToolEnv(sc, name), uvReceipt)
	content, _, err := sc.readFile(c, path)
	if err != nil {
		return uvAsked{}, err
	}
	asked, err := parseUvReceipt(name, content)
	if err != nil {
		return uvAsked{}, fmt.Errorf("%s: %w", path, err)
	}
	return asked, nil
}

// parseUvReceipt reads a uv-receipt.toml of the tool name:
//
//	[tool]
//	requirements = [
//	    { name = "pycowsay", specifier = "==0.0.0.1" },
//	    { name = "six", specifier = "==1.16.0" },
//	]
//	constraints = [{ name = "attrs", specifier = "<26" }]
//	python = "3.12"
//
//	[tool.options]
//	index = [{ url = "https://pypi.example.org/simple", default = false }]
//
// Of the tool's own requirement, any key but a name, extras and a specifier says
// where it came from, or is an option.
func parseUvReceipt(name string, content []byte) (uvAsked, error) {
	var receipt struct {
		Tool struct {
			Requirements     []any          `toml:"requirements"`
			Constraints      []any          `toml:"constraints"`
			Overrides        []any          `toml:"overrides"`
			Excludes         []any          `toml:"excludes"`
			BuildConstraints []any          `toml:"build-constraint-dependencies"`
			Python           string         `toml:"python"`
			Options          uvIndexOptions `toml:"options"`
		} `toml:"tool"`
	}
	if _, err := toml.Decode(string(content), &receipt); err != nil {
		return uvAsked{}, err
	}
	tool := receipt.Tool
	asked := uvAsked{Python: tool.Python, Indexes: tool.Options.used()}
	for _, r := range tool.Requirements {
		req, ok := r.(map[string]any)
		if !ok || req["name"] != name {
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(req)) {
			value, _ := req[key].(string)
			switch key {
			case "name", "extras", "subdirectory": // the last is of a URL
			case "specifier":
				asked.Specifier = value
			case "git":
				asked.Origin = uvGitOrigin(value)
			case "path", "directory", "editable":
				asked.Origin = value
			case "url":
				subdirectory, _ := req["subdirectory"].(string)
				asked.Origin = inSubdirectory(value, subdirectory)
			case "index":
				asked.Indexes = append(asked.Indexes, uvIndex{"index", value})
			default:
				asked.Options = append(asked.Options, fmt.Sprintf("the %s %q", key, value))
			}
		}
		break
	}
	for _, o := range []struct {
		name string
		list []any
	}{{"constraints", tool.Constraints}, {"overrides", tool.Overrides}, {"excludes", tool.Excludes}, {"build constraints", tool.BuildConstraints}} {
		if len(o.list) > 0 {
			asked.Options = append(asked.Options, o.name)
		}
	}
	return asked, nil
}

// uvGitOrigin is the git URL of a receipt, such as
// "https://github.com/org/x?subdirectory=a%2Fb&rev=v1", as uv tool install takes
// it: "git+https://github.com/org/x@v1#subdirectory=a/b".
func uvGitOrigin(git string) string {
	u, err := url.Parse(git)
	if err != nil {
		return "git+" + git
	}
	q := u.Query()
	u.RawQuery, u.Fragment = "", ""
	return vcsOrigin("git", u.String(), q.Get("rev"), q.Get("subdirectory"))
}

// uvSourceOrigin is source as uvAsked.Origin has it once uv has installed that: uv
// records a file: URL as its path, a host in lower case, and of a URL's fragment,
// which can be a hash, only the subdirectory.
func uvSourceOrigin(source string) string {
	u, err := url.Parse(source)
	if err != nil || strings.HasPrefix(source, "/") {
		return source
	}
	if u.Scheme == "file" {
		return filepath.Clean(u.Path)
	}
	var subdirectory string
	for part := range strings.SplitSeq(u.EscapedFragment(), "&") {
		if dir, ok := strings.CutPrefix(part, "subdirectory="); ok {
			subdirectory = dir
		}
	}
	u.Host = strings.ToLower(u.Host)
	u.Fragment, u.RawFragment = "", ""
	return inSubdirectory(u.String(), subdirectory)
}

// uvMinVersion is the oldest uv uv_tool works with: uv tool list's
// --show-python came in 0.9.2.
const uvMinVersion = "0.9.2"

func (uvToolImpl) Read(c *resource.Ctx, s *UvToolSpec) (uvToolObserved, bool, error) {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return uvToolObserved{}, false, err
	}
	v, err := uvVersion(c, sc)
	if resource.CommandMissing(err) {
		// The same apply may install uv. A tool that is there already, by
		// its receipt, is still not tend's.
		fi, err := lstatPlain(filepath.Join(uvToolEnv(sc, s.Name), uvReceipt))
		if err != nil || fi == nil {
			return uvToolObserved{}, false, err
		}
		return uvToolObserved{Problems: []string{uvGone}}, true, nil
	}
	if err != nil {
		return uvToolObserved{}, false, err
	}
	if err := requireVersion("uv", v, uvMinVersion, "uv_tool"); err != nil {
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
	if err := refuseOthersUv(sc); err != nil {
		return err
	}
	run := func(in uvInstall) error {
		args := in.args()
		c.Logf("uv %s%s", strings.Join(args, " "), uvScopeNote(sc))
		_, err := c.Run(uvCmd(c, sc, args...))
		return err
	}
	if keep != "" && in.Version == "" && in.Source == "" {
		pinned := in
		pinned.Version = keep
		if err := run(pinned); err != nil {
			return keptVersionError(err, keep)
		}
		if in.Specifier == "=="+keep {
			return nil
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

// uvSpecInstall is the install that converges s from the tool t, which is
// there if listed says so: each attribute as s says where current, what Read
// observed, differs from s, else as t has it, so an attribute the
// lifecycle ignores stays as it is. What s does not set stays as uv's
// receipt asks: an unpinned spec holds t's version (keep) under the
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

// uvInstalled follows an install of s. It saves the indexes that uv's receipt has
// now (saveUvIndexes), and checks, when s installs a source and sets version, that
// the source held that version.
func uvInstalled(c *resource.Ctx, sc scope, s *UvToolSpec) error {
	asked, err := readUvReceipt(c, sc, s.Name)
	if err != nil {
		return err
	}
	if err := saveUvIndexes(c, s, asked.Indexes); err != nil {
		return err
	}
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

func (impl uvToolImpl) Create(c *resource.Ctx, s *UvToolSpec, existing *uvToolObserved) (struct{}, error) {
	if existing != nil {
		if uvToolConverged(*existing, s) {
			return struct{}{}, nil
		}
		return struct{}{}, impl.Update(c, s, *existing, struct{}{})
	}
	sc, err := needScope(c, s.User)
	if err != nil {
		return struct{}{}, err
	}
	if err := checkUv(c, sc, uvMinVersion, "uv_tool"); err != nil {
		return struct{}{}, err
	}
	if err := uvUnlinkGone(c, sc, s.Name); err != nil {
		return struct{}{}, err
	}
	// A failed install leaves nothing: uv removes the environment it was
	// making.
	in, _ := uvSpecInstall(s, uvToolObserved{}, uvListed{}, false)
	if err := uvToolInstall(c, sc, in, ""); err != nil {
		return struct{}{}, err
	}
	if err := uvInstalled(c, sc, s); err != nil {
		if uerr := errors.Join(uvToolUninstall(c, sc, s.Name), saveUvIndexes(c, s, nil)); uerr != nil {
			err = fmt.Errorf("%w\nremoving what it installed: %v", err, uerr)
		}
		return struct{}{}, err
	}
	return struct{}{}, nil
}

// uvUnlinkGone removes the links to the commands of root's tool name when its
// environment is gone, as after errOthersApp asked to delete it: uv links no command
// over what is there. What tend cannot reach, uv does without that, or says why not.
func uvUnlinkGone(c *resource.Ctx, sc scope, name string) error {
	if sc.Owner.UID != 0 {
		return nil
	}
	env := uvToolEnv(sc, name)
	if fi, err := lstatPlain(env); err != nil || fi != nil {
		return err
	}
	r, err := sc.openBin()
	if err != nil || r == nil {
		return nil
	}
	defer r.Close()
	links, err := pipxUnlinkIn(r, sc.Bin, []string{env + "/"})
	for _, l := range links {
		c.Logf("remove %s: it leads to %s, which is gone", filepath.Join(l.Dir, l.Name), l.Target)
	}
	return err
}

// uvToolConverged reports whether o is what Desired gives for s.
func uvToolConverged(o uvToolObserved, s *UvToolSpec) bool {
	return o.Version == s.Version && o.Python == s.Python && slices.Equal(o.Extras, s.Extras) &&
		slices.Equal(o.With, s.With) && len(o.Problems) == 0
}

func (uvToolImpl) Update(c *resource.Ctx, s *UvToolSpec, current uvToolObserved, _ struct{}) error {
	return uvReinstall(c, s, current, false)
}

// Trigger reinstalls the tool as it is: a wheel rebuilt under one version,
// a git source at a moving ref, native code after a library changed. Its
// commands are linked again.
func (uvToolImpl) Trigger(c *resource.Ctx, s *UvToolSpec) error {
	return uvReinstall(c, s, uvToolObserved{Version: s.Version, Extras: s.Extras, With: s.With, Python: s.Python}, true)
}

// uvReinstall installs s over the tool that is there, which Read observed as
// current (uvSpecInstall): with triggered, also when that changes nothing.
func uvReinstall(c *resource.Ctx, s *UvToolSpec, current uvToolObserved, triggered bool) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	if err := checkUv(c, sc, uvMinVersion, "uv_tool"); err != nil {
		return err
	}
	t, listed, err := listUvToolReceipt(c, sc, s)
	if err != nil {
		return err
	}
	in, keep := uvSpecInstall(s, current, t, listed)
	in.Reinstall = in.Reinstall || triggered
	install := func() error { return uvToolInstall(c, sc, in, keep) }
	if t.PythonGone {
		err = uvOrPutBack(c, sc, s.Name, install)
	} else {
		err = install()
	}
	if err != nil {
		if s.Python == "" && t.PythonRequest != "" {
			err = fmt.Errorf("%w\na reinstall keeps the --python given to uv tool install, %s: set python to install it on another", err, t.PythonRequest)
		}
		return err
	}
	if err := uvInstalled(c, sc, s); err != nil {
		return err
	}
	return uvPythonDropKept(c, sc)
}

// uvCopyScript copies a tool's environment $1, and what the directory of commands $2
// has under the names in its bin, to $3, after removing what an earlier run left there.
// uvPutBackScript puts the environment back, and of the commands those that are gone.
const (
	uvCopyScript = `rm -rf -- "$3" && mkdir -- "$3" "$3/bin" && cp -pPR -- "$1" "$3/env" || exit
for c in "$1"/bin/*; do
	c=$2/${c##*/}
	if [ -L "$c" ] || [ -f "$c" ]; then cp -pPR -- "$c" "$3/bin/" || exit; fi
done`
	uvPutBackScript = `rm -rf -- "$1" && mv -- "$3/env" "$1" || exit
for c in "$3"/bin/*; do
	to=$2/${c##*/}
	[ -L "$to" ] || [ -e "$to" ] && continue
	if [ -L "$c" ] || [ -f "$c" ]; then cp -pPR -- "$c" "$to" || exit; fi
done
rm -rf -- "$3"`
)

// uvOrPutBack runs install over sc's tool name, whose Python is gone, and puts the
// tool back when that fails. By the time a build can fail, uv has removed what is at
// the tool's commands, also when a person put it there, and the environment with its
// receipt: the next apply would find no tool, and install the newest version.
func uvOrPutBack(c *resource.Ctx, sc scope, name string, install func() error) error {
	_, tools, bin := uvDirs(sc.User, sc.Owner.Home)
	env, copied := uvToolEnv(sc, name), filepath.Join(filepath.Dir(tools), ".tend-replaced-"+name)
	run := func(script string) error {
		_, err := c.Run(sc.command("sh", []string{"-c", script, "sh", env, bin, copied}))
		return err
	}
	const drop = `rm -rf -- "$3"`
	if err := run(uvCopyScript); err != nil {
		return errors.Join(err, run(drop))
	}
	if err := install(); err != nil {
		if perr := run(uvPutBackScript); perr != nil {
			err = fmt.Errorf("%w\nputting %s back from %s failed: %v", err, name, copied, perr)
		}
		return err
	}
	return run(drop)
}

// uvToolUninstall runs uv tool uninstall name in sc: its environment and
// its commands go, also with its Python gone.
func uvToolUninstall(c *resource.Ctx, sc scope, name string) error {
	c.Logf("uv tool uninstall %s%s", name, uvScopeNote(sc))
	_, err := c.Run(uvCmd(c, sc, "tool", "uninstall", name))
	return err
}

// uvKeepForeign keeps, through uv tool uninstall of sc's tool name whose
// environment is env, what sits in bin under its commands' names without
// being the environment's command: uv removes every path its record of the
// tool lists, whatever is there now. The names are exes, the commands uv
// lists, or, for a tool uv does not list because its Python is gone, every
// name in the environment's bin. Each such file gets a second link beside
// it, so the uninstall removes only a name; putBack, run after the
// uninstall, puts back those uv removed and drops the second links. A
// directory is left alone: uv cannot remove it either.
func uvKeepForeign(c *resource.Ctx, sc scope, bin, env, name string, exes []string) (putBack func() error, err error) {
	if len(exes) == 0 {
		entries, err := os.ReadDir(filepath.Join(env, "bin"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		for _, e := range entries {
			exes = append(exes, e.Name())
		}
	}
	r, err := sc.open(bin)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return func() error { return nil }, nil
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

func (impl uvToolImpl) Delete(c *resource.Ctx, s *UvToolSpec, _ struct{}) error {
	if err := impl.uninstall(c, s); err != nil {
		return err
	}
	return saveUvIndexes(c, s, nil)
}

// uninstall uninstalls s, if it is there.
func (impl uvToolImpl) uninstall(c *resource.Ctx, s *UvToolSpec) error {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	env := uvToolEnv(sc, s.Name)
	fi, err := lstatPlain(env)
	if err != nil || fi == nil {
		return err
	}
	if _, err := uvVersion(c, sc); resource.CommandMissing(err) {
		return fmt.Errorf("uv is needed to remove uv_tool %q: remove it before uv (depends_on), or forget it with a removed block (on_remove = \"forget\")", impl.ID(s))
	}
	if err := checkUv(c, sc, uvMinVersion, "uv_tool"); err != nil {
		return err
	}
	t, listed, err := listUvTool(c, sc, s.Name)
	if _, others := errors.AsType[errOthersApp](err); others {
		if err := removeApp(c, sc, env); err != nil {
			return err
		}
		return uvPythonDropKept(c, sc)
	}
	if err != nil || !listed && !uvEnvBroken(env) {
		return err // not a tool uv knows
	}
	_, _, bin := uvDirs(sc.User, sc.Owner.Home)
	putBack, err := uvKeepForeign(c, sc, bin, env, s.Name, t.Executables)
	if err != nil {
		return err
	}
	if err := errors.Join(uvToolUninstall(c, sc, s.Name), putBack()); err != nil {
		return err
	}
	return uvPythonDropKept(c, sc)
}
