package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/hostenv"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// What the Python types share: package names, versions, extras and sources
// as pip, pipx and uv take them, a virtual environment's pyvenv.cfg, and
// the version of an interpreter.

var (
	pyName      = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)
	pyNameRun   = regexp.MustCompile(`[-_.]+`)
	pyVersion   = regexp.MustCompile(`^([1-9][0-9]*!)?(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*))*((a|b|rc)(0|[1-9][0-9]*))?(\.post(0|[1-9][0-9]*))?(\.dev(0|[1-9][0-9]*))?(\+([a-z0-9]*[a-z][a-z0-9]*|0|[1-9][0-9]*)(\.([a-z0-9]*[a-z][a-z0-9]*|0|[1-9][0-9]*))*)?$`)
	leadingZero = regexp.MustCompile(`(^|[^0-9])0+([0-9])`)
	sourceURL   = regexp.MustCompile(`^[a-z][a-z0-9+.-]*://\S+$`)
)

// pep503 is name's normalized form: lowercased, each run of "-", "_"
// and "." made one "-".
func pep503(name string) string {
	return pyNameRun.ReplaceAllString(strings.ToLower(name), "-")
}

// checkPyName checks a distribution name (PEP 508). Its error names attr;
// callers add their hint.
func checkPyName(attr, name string) error {
	if !pyName.MatchString(name) {
		return fmt.Errorf("%s %q must be a Python package name, such as \"requests\"", attr, name)
	}
	return nil
}

// checkPyVersion checks that v is one version in PEP 440's normal form, as
// pip list shows it: a local label's numeric parts too have no leading
// zeros. When only leading zeros keep it from that form, the error gives
// the version without them.
func checkPyVersion(v string) error {
	if pyVersion.MatchString(v) {
		return nil
	}
	err := fmt.Errorf("version %q must be one exact version in PEP 440's normal form, as pip list shows it, such as \"2.32.3\", \"1.0rc1\" or \"2024.1.15\"", v)
	// Each number without its leading zeros: 2024.01.15 is 2024.1.15.
	if fixed := leadingZero.ReplaceAllString(v, "$1$2"); fixed != v && pyVersion.MatchString(fixed) {
		return fmt.Errorf("%w: write it as %q", err, fixed)
	}
	return err
}

// pyVersionCut cuts a version in normal form into what == compares: the
// epoch ("1!"), the release, the pre-, post- and dev-release suffix, and
// the local label.
var pyVersionCut = regexp.MustCompile(`^([0-9]+!)?([0-9]+(?:\.[0-9]+)*)([^+]*)(?:\+(.*))?$`)

// pyVersionMatches reports whether have, a version as pip or uv lists it,
// is want, one in normal form, as PEP 440's == and the installers decide
// it: the release compared as if padded with zeros, so "0.14" is 0.14.0,
// and have's local label ignored when want has none, so "2.1.0" is
// 2.1.0+cpu. An installer asked for name==want keeps such a have.
func pyVersionMatches(want, have string) bool {
	if want == have {
		return true
	}
	if !pyVersion.MatchString(want) || !pyVersion.MatchString(have) {
		return false
	}
	w, h := pyVersionCut.FindStringSubmatch(want), pyVersionCut.FindStringSubmatch(have)
	if w[4] == "" {
		h[4] = ""
	}
	release := func(r string) string {
		for strings.HasSuffix(r, ".0") {
			r = strings.TrimSuffix(r, ".0")
		}
		return r
	}
	return w[1] == h[1] && release(w[2]) == release(h[2]) && w[3] == h[3] && w[4] == h[4]
}

// checkExtras checks extras as names and returns them normalized
// (PEP 685), sorted, without duplicates; nil when there are none.
func checkExtras(extras []string) ([]string, error) {
	var out []string
	for _, e := range extras {
		if err := checkPyName("extras", e); err != nil {
			return nil, err
		}
		out = append(out, pep503(e))
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// checkSource accepts an absolute, clean path or a URL without
// credentials: plans, state and logs show a source.
func checkSource(s string) error {
	if strings.HasPrefix(s, "/") {
		if err := checkPath(s); err != nil {
			return fmt.Errorf("source: %w", err)
		}
		return nil
	}
	u, err := url.Parse(s)
	if !sourceURL.MatchString(s) || err != nil {
		return fmt.Errorf("source %q must be an absolute path or a URL; write git@host:org/repo as git+ssh://git@host/org/repo", s)
	}
	if hasCredentials(u) {
		return fmt.Errorf("source %q holds credentials, which plans, state and logs would show: put them in the tool's configuration (pip.conf, uv.toml, ~/.netrc) with a sensitive file", s)
	}
	return nil
}

// hasCredentials reports whether u holds a secret: a password, or any user
// name in an http or https URL (https://<token>@host), where it can only
// be a token. ssh's user, as in ssh://git@host, is none.
func hasCredentials(u *url.URL) bool {
	if u.User == nil {
		return false
	}
	if _, ok := u.User.Password(); ok {
		return true
	}
	scheme := strings.ToLower(u.Scheme)
	return u.User.Username() != "" && (strings.HasSuffix(scheme, "http") || strings.HasSuffix(scheme, "https"))
}

// otherOrigin is the error for the package name, installed from origin, a path or
// a URL that the config does not name, which tend would have to install again.
func otherOrigin(c *resource.Ctx, name, origin string) error {
	return fmt.Errorf("%s was installed from %s, which a reinstall by tend would replace with the package of that name on the index: set source, or uninstall it first",
		name, withoutLogin(c, origin, redactSource))
}

// redactSource is a source as messages show it: without the credentials of its
// URL, and without its query, which can be a signature.
func redactSource(source string) string {
	return gitQuery.ReplaceAllString(pipxRedact(source), "${1}****")
}

// vcsOrigin is the URL that installs from subdirectory of a repository of vcs, at
// the revision rev, both optional, as pip and uv take it.
func vcsOrigin(vcs, repo, rev, subdirectory string) string {
	origin := vcs + "+" + repo
	if rev != "" {
		origin += "@" + rev
	}
	return inSubdirectory(origin, subdirectory)
}

// inSubdirectory is the URL that installs from subdirectory, optional, of what is
// at u, an archive or a repository.
func inSubdirectory(u, subdirectory string) string {
	if subdirectory == "" {
		return u
	}
	return u + "#subdirectory=" + subdirectory
}

// parseDirectURL reads a direct_url.json (PEP 610), which an installer writes for a
// package that it did not take from an index:
//
//	{"url": "https://github.com/org/x", "vcs_info": {"vcs": "git", "requested_revision": "v1", "commit_id": "9b1..."}}
//	{"url": "file:///srv/x-1.0-py3-none-any.whl", "archive_info": {}}
//	{"url": "file:///srv/x", "dir_info": {"editable": true}}
//
// It gives where that was, as source takes it: a path, or a URL.
func parseDirectURL(content string) (origin string, err error) {
	var direct struct {
		URL          string `json:"url"`
		Subdirectory string `json:"subdirectory"`
		VCS          struct {
			Name     string `json:"vcs"`
			Revision string `json:"requested_revision"`
		} `json:"vcs_info"`
	}
	if err := json.Unmarshal([]byte(content), &direct); err != nil {
		return "", fmt.Errorf("read direct_url.json: %w", err)
	}
	if direct.VCS.Name != "" {
		return vcsOrigin(direct.VCS.Name, direct.URL, direct.VCS.Revision, direct.Subdirectory), nil
	}
	if u, err := url.Parse(direct.URL); err == nil && u.Scheme == "file" {
		return u.Path, nil
	}
	return inSubdirectory(direct.URL, direct.Subdirectory), nil
}

// pyRequirement is the PEP 508 requirement pip and uv install: name, its
// extras, then " @ <url>" for a source (a path as a file: URL), else
// "==<version>" when version is set. With a source the version is not part
// of it ("name==v @ url" is not PEP 508): callers check it after
// installing.
func pyRequirement(name string, extras []string, version, source string) string {
	req := name
	if len(extras) > 0 {
		req += "[" + strings.Join(extras, ",") + "]"
	}
	switch {
	case strings.HasPrefix(source, "/"):
		req += " @ " + (&url.URL{Scheme: "file", Path: source}).String()
	case source != "":
		req += " @ " + source
	case version != "":
		req += "==" + version
	}
	return req
}

// pyvenv is what a virtual environment's pyvenv.cfg says.
type pyvenv struct {
	Home       string // the home key, as written
	Version    string // major.minor
	SystemSite bool   // include-system-site-packages
	// Executable is the executable key, as written: the real path of the
	// interpreter's file, which venv records from 3.11 on. "" when absent.
	Executable string
}

// parsePyvenvCfg reads a pyvenv.cfg as site.py does: lines with "=", the
// key trimmed and lowercased, the value trimmed, the last line of a key
// winning. version, else virtualenv's and uv's version_info, is cut to
// major.minor. include-system-site-packages is true when absent or "true"
// in any case; executable is kept as written. A missing file gives an
// error for which errors.Is(err, fs.ErrNotExist) holds; a dangling link or
// a file that is not regular is another error.
func parsePyvenvCfg(path string) (pyvenv, error) {
	content, exists, err := readText(path)
	if err != nil {
		return pyvenv{}, err
	}
	if !exists {
		return pyvenv{}, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
	}
	return parsePyvenv(path, content)
}

// parsePyvenv is parsePyvenvCfg of content, read from the pyvenv.cfg at
// path.
func parsePyvenv(path string, content []byte) (pyvenv, error) {
	keys := map[string]string{}
	for line := range strings.Lines(string(content)) {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			keys[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	var p pyvenv
	var home bool
	if p.Home, home = keys["home"]; !home {
		return pyvenv{}, fmt.Errorf("%s: no home", path)
	}
	version, ok := keys["version"]
	if !ok {
		version = keys["version_info"]
	}
	if p.Version, ok = majorMinor(version); !ok {
		return pyvenv{}, fmt.Errorf("%s: no Python version", path)
	}
	site, ok := keys["include-system-site-packages"]
	p.SystemSite = !ok || strings.EqualFold(site, "true")
	p.Executable = keys["executable"]
	return p, nil
}

// majorMinor is v's first two fields, "3.12" of "3.12.3", "3.13" or
// "3.12.3.final.0"; ok is false unless both are numbers.
func majorMinor(v string) (string, bool) {
	f := strings.SplitN(v, ".", 3)
	if len(f) < 2 || !isDigits(f[0]) || !isDigits(f[1]) {
		return "", false
	}
	return f[0] + "." + f[1], true
}

func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// probeScript prints the interpreter's major.minor version, then the
// directory venv writes as home in pyvenv.cfg: that of the base
// interpreter (sys._base_executable, from 3.7 on), else of sys.executable.
const probeScript = `import os,sys; print("%d.%d" % sys.version_info[:2]); print(os.path.dirname(os.path.abspath(getattr(sys, "_base_executable", sys.executable))))`

// venvProbeScript is probeScript, then the real path of the interpreter's
// file, as venv writes it as executable in pyvenv.cfg from 3.11 on.
const venvProbeScript = probeScript + `; print(os.path.realpath(sys.executable))`

// applePython is macOS's python3. It has none itself: it starts the one of
// Apple's Command Line Tools or of Xcode.
const applePython = "/usr/bin/python3"

// checkApplePython is an error that resource.CommandMissing recognises when
// python, run as user, is applePython and those tools are not installed. It
// would fail then, and macOS would ask on its screen, at every plan, to install
// them. A user who does not exist is left to the probe.
func checkApplePython(c *resource.Ctx, goos, python, user string) error {
	if goos != "darwin" {
		return nil
	}
	path := python
	if !strings.Contains(python, "/") {
		a, ok, err := lookupAccount(c, user)
		if err != nil || !ok {
			return err
		}
		path, _ = hostenv.LookPath(python, a.UID)
	}
	if path != applePython {
		return nil
	}
	// It names a directory that is gone too, as after an upgrade of macOS.
	tools, err := c.Output(resource.Command{Name: "xcode-select", Args: []string{"-p"}, User: user})
	if _, none := errors.AsType[*exec.ExitError](err); none && !resource.Interrupted(err) {
		return fmt.Errorf("%s: no Command Line Tools: %w", python, exec.ErrNotFound)
	}
	if err != nil {
		return err
	}
	_, err = os.Stat(filepath.Join(strings.TrimSpace(tools), "usr", "bin", "python3"))
	return err
}

// pythonFormula finds the version in a Python's command, such as
// /opt/homebrew/bin/python3.13.
var pythonFormula = regexp.MustCompile(`^python(3\.[0-9]+)$`)

// pythonMissing is the error for the interpreter python, a command in PATH or
// an absolute path, that user, who would run it, does not have.
func pythonMissing(python, user string) error { return pythonMissingOn(runtime.GOOS, python, user) }

// pythonMissingOn is pythonMissing on the system goos. Homebrew has a formula for
// each version, and none for "python", an alias that brew_package refuses. Root
// runs none of Homebrew's, by a path either (refusePython).
func pythonMissingOn(goos, python, user string) error {
	tool := languageTool{Name: python, Linux: anyLinuxPackage}
	if goos != "darwin" {
		return tool.missingOn(goos, user)
	}
	if m := pythonFormula.FindStringSubmatch(filepath.Base(python)); m != nil {
		tool.Formula = "python@" + m[1]
	}
	switch {
	case python == "python3" || python == applePython:
		return fmt.Errorf("%s is not installed: install Apple's Command Line Tools first, which have it, with xcode-select --install", python)
	case strings.HasPrefix(python, "/opt/homebrew/") && user == "root":
		return tool.notForRoot(`Set python = "python3", which is Apple's, or the full path of another`)
	case strings.HasPrefix(python, "/opt/homebrew/") && tool.Formula != "":
		return fmt.Errorf("%s is not installed: install it first, with brew_package %q in depends_on", python, tool.Formula)
	case strings.Contains(python, "/"):
		return fmt.Errorf("%s is not installed: install it first, with what provides it, such as a uv_python, in depends_on", python)
	case tool.Formula != "":
		return tool.missingOn(goos, user)
	case user == "root":
		return tool.notForRoot(`Set python = "python3", which is Apple's, or the full path of another`)
	}
	return fmt.Errorf("%s is not installed: set python to a command that is, such as \"python3.13\" with brew_package \"python@3.13\" in depends_on, or to a full path", python)
}

// probePython runs python as user ("root" for root) and returns its
// major.minor version. A missing interpreter gives an error that
// resource.CommandMissing recognises; a missing user one that
// resource.UserMissing recognises. The interpreter runs isolated (-I):
// PYTHON* variables and the user's site-packages do not apply.
func probePython(c *resource.Ctx, python, user string) (version string, err error) {
	if err := checkApplePython(c, runtime.GOOS, python, user); err != nil {
		return "", err
	}
	out, err := c.Output(resource.Command{Name: python, Args: []string{"-I", "-c", probeScript}, User: user})
	if err != nil {
		return "", err
	}
	version, _, err = parseProbe(python, out)
	return version, c.Misread(python, err)
}

// probeInterpreter is probePython that also returns what a venv built on
// the interpreter records of it: its home, with its symlinks resolved (as
// written when that fails), and the real path of its file. It takes one that the
// config names, and refusePython's error is one of its own.
func probeInterpreter(c *resource.Ctx, python, user string) (version, home, executable string, err error) {
	if err := refusePython(python, user); err != nil {
		return "", "", "", err
	}
	if err := checkApplePython(c, runtime.GOOS, python, user); err != nil {
		return "", "", "", err
	}
	out, err := c.Output(resource.Command{Name: python, Args: []string{"-I", "-c", venvProbeScript}, User: user})
	if err != nil {
		return "", "", "", err
	}
	lines, err := probeLines(python, out, 3)
	if err != nil {
		return "", "", "", c.Misread(python, err)
	}
	version, home, executable = lines[0], lines[1], lines[2]
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	// A script of root's can start another: an environment is built on that one.
	return version, home, executable, refusePython(python, user, home, executable)
}

// parseProbe reads probeScript's output: an X.Y line and an absolute
// directory.
func parseProbe(python, out string) (version, home string, err error) {
	lines, err := probeLines(python, out, 2)
	if err != nil {
		return "", "", err
	}
	return lines[0], lines[1], nil
}

// probeLines reads a probe's output, n lines: an X.Y version, then
// absolute paths, which it returns cleaned.
func probeLines(python, out string, n int) ([]string, error) {
	bad := fmt.Errorf("%s printed %q, not its version", python, out)
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != n {
		return nil, bad
	}
	if v, ok := majorMinor(lines[0]); !ok || v != lines[0] {
		return nil, bad
	}
	for i := 1; i < n; i++ {
		if !filepath.IsAbs(lines[i]) {
			return nil, bad
		}
		lines[i] = filepath.Clean(lines[i])
	}
	return lines, nil
}

// installedDists gives the version of each distribution installed in venv's
// site-packages, by its name (PEP 503), as its .dist-info or .egg-info
// directory is named: what an installer finds there, without running one.
func installedDists(venv string) map[string]string {
	dists := map[string]string{}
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
			// "six-1.16.0", or an egg-info's "six-1.16.0-py3.12".
			name, rest, _ := strings.Cut(base, "-")
			version, _, _ := strings.Cut(rest, "-")
			dists[pep503(name)] = version
		}
	}
	return dists
}
