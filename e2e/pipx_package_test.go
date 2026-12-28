package e2e

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// pipxEL reports whether h is an Enterprise Linux release (not Fedora)
// whose major version is one of majors.
func pipxEL(h *host, majors ...string) bool {
	if h.family != "rhel" || h.os.ID == "fedora" {
		return false
	}
	major, _, _ := strings.Cut(h.os.VersionID, ".")
	return slices.Contains(majors, major)
}

// pipxTool installs pipx outside tend: apt's or dnf's pipx, from EPEL on
// EL10; EL8 and EL9 have no pipx package, so pip installs pipx 1.22.0 in a
// python3.12 environment linked into /usr/local/bin, as a fixture. Packages
// stay installed on a shared host.
func pipxTool(h *host) {
	h.t.Helper()
	switch {
	case h.mac:
		h.macTool("pipx", "pipx")
	case pipxPath(h) != "":
	case h.family == "debian":
		h.install("pipx")
	case pipxEL(h, "8", "9"):
		h.install("python3.12")
		h.fixture("python3.12 -m venv /opt/pipx-venv && /opt/pipx-venv/bin/pip install -q --disable-pip-version-check pipx==1.22.0 && ln -s /opt/pipx-venv/bin/pipx /usr/local/bin/pipx",
			"rm -rf /opt/pipx-venv /usr/local/bin/pipx")
	case h.os.ID != "fedora":
		h.install("epel-release")
		h.install("pipx")
	default:
		h.install("pipx")
	}
}

// pipxPath is where pipx is on the agent's PATH, on the Mac on a user's,
// "" when it is not.
func pipxPath(h *host) string {
	if h.mac {
		return "/opt/homebrew/bin/pipx"
	}
	out, err := h.root("for p in /usr/local/bin/pipx /usr/bin/pipx; do if [ -x $p ]; then echo $p; exit 0; fi; done; exit 1").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// pipxBy is the shell command that runs pipx as a person would: as user,
// in a login shell, or for every user as root with --global's layout.
// sudo's PATH on EL lacks /usr/local/bin: pipx runs by its path.
func pipxBy(h *host, user, args string) string {
	h.t.Helper()
	pipx := pipxPath(h)
	if user == "" {
		return "cd / && HOME=/root PIPX_HOME=/opt/pipx PIPX_BIN_DIR=/usr/local/bin PIPX_MAN_DIR=/usr/local/share/man PIPX_USE_EMOJI=0 " + pipx + " " + args
	}
	if h.mac {
		return "su -l " + user + " -c " + quote("PIPX_USE_EMOJI=0 PIPX_DEFAULT_PYTHON="+pipxMacPython(h)+" "+pipx+" "+args)
	}
	if h.root("command -v su").Run() != nil {
		h.install("util-linux") // the fedora image has only util-linux-core
	}
	return "su -l -s /bin/sh " + user + " -c " + quote("PIPX_USE_EMOJI=0 "+pipx+" "+args)
}

// pipxMacPython is the Python the tests of the Mac run applications on, which it
// installs for tend-tester. pipx changes no environment whose Python another
// user owns, and Homebrew's belongs to the user who installed Homebrew.
func pipxMacPython(h *host) string {
	h.t.Helper()
	h.macTool("uv", "uv")
	dir := h.home("tend-tester") + "/tend-python"
	if !h.exists(dir) {
		h.as("tend-tester", "uv python install --quiet --no-bin --install-dir "+dir+" 3.12")
	}
	return strings.TrimSpace(h.sh("ls " + dir + "/cpython-3.12-*/bin/python3.12"))
}

// pipxGraph is h.graph of config, whose pipx_packages run on pipxMacPython on
// the Mac.
func pipxGraph(h *host, config string) *graph.Graph {
	h.t.Helper()
	if h.mac {
		config = regexp.MustCompile(`(?m)^pipx_package ".*" \{$`).ReplaceAllString(config, "$0\n  python = \""+pipxMacPython(h)+"\"")
	}
	return h.graph(config)
}

// Hiding pipx from the agent's PATH, and putting it back.
const (
	pipxHide   = `for d in /usr/local/bin /usr/bin; do if [ -e $d/pipx ] || [ -L $d/pipx ]; then mv $d/pipx $d/pipx.tend-hidden; fi; done`
	pipxUnhide = `for d in /usr/local/bin /usr/bin; do if [ -e $d/pipx.tend-hidden ] || [ -L $d/pipx.tend-hidden ]; then mv $d/pipx.tend-hidden $d/pipx; fi; done`
)

// pipxVenvOf is the environment of the application name in the pipx home
// of the user whose home is home ("" for every user): ~/.local/pipx when it
// exists or pipx 1.0 is to make it, else ~/.local/share/pipx, or on a Mac
// ~/Library/Application Support/pipx: a path to quote for the shell.
func pipxVenvOf(h *host, home, name string) string {
	h.t.Helper()
	if home == "" {
		return "/opt/pipx/venvs/" + name
	}
	if h.mac {
		return home + "/Library/Application Support/pipx/venvs/" + name
	}
	if h.root("test -d "+home+"/.local/pipx || case $("+pipxPath(h)+" --version) in 1.0.*) ;; *) false;; esac").Run() == nil {
		return home + "/.local/pipx/venvs/" + name
	}
	return home + "/.local/share/pipx/venvs/" + name
}

// pipxRecorded is how pipx recorded the application in venv: its source
// (package_or_url), version and injected packages, sorted, with a space
// between them.
func pipxRecorded(h *host, venv string) string {
	h.t.Helper()
	var m struct {
		Main struct {
			PackageOrURL   string `json:"package_or_url"`
			PackageVersion string `json:"package_version"`
		} `json:"main_package"`
		Injected map[string]any `json:"injected_packages"`
	}
	if err := json.Unmarshal([]byte(h.sh("cat "+quote(venv+"/pipx_metadata.json"))), &m); err != nil {
		h.t.Fatal(err)
	}
	return strings.Join(append([]string{m.Main.PackageOrURL, m.Main.PackageVersion}, slices.Sorted(maps.Keys(m.Injected))...), " ")
}

// pipxIncludesDeps reports whether pipx recorded the application in venv
// with its dependencies' commands.
func pipxIncludesDeps(h *host, venv string) bool {
	h.t.Helper()
	var m struct {
		Main struct {
			IncludeDeps bool `json:"include_dependencies"`
		} `json:"main_package"`
	}
	if err := json.Unmarshal([]byte(h.sh("cat "+quote(venv+"/pipx_metadata.json"))), &m); err != nil {
		h.t.Fatal(err)
	}
	return m.Main.IncludeDeps
}

// pipxSix is the version of six installed in venv.
func pipxSix(h *host, venv string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh(quote(venv+"/bin/python") + ` -c 'import six; print(six.__version__)'`))
}

// pipxBuilt is the Python version venv's pyvenv.cfg says it was built for,
// as major.minor. uv calls it version_info.
func pipxBuilt(h *host, venv string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh(`sed -nE 's/^version(_info)? *= *([0-9]*\.[0-9]*).*/\2/p' ` + quote(venv+"/pyvenv.cfg")))
}

// pipxInode is the inode of a file.
func pipxInode(h *host, path string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("stat -c %i " + quote(path)))
}

// pipxPresent reports whether anything is at path, a dangling link
// included.
func pipxPresent(h *host, path string) bool {
	return h.root("test -e "+quote(path)+" || test -L "+quote(path)).Run() == nil
}

// pipxApplyErr plans and applies g, and returns the apply's error.
func pipxApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// pipxFails applies g, which must fail with want and record nothing: the
// next plan creates the resource at addr again.
func pipxFails(h *host, g *graph.Graph, addr, want string) {
	h.t.Helper()
	if err := pipxApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
		h.t.Fatalf("err = %v, want %s", err, want)
	}
	p := h.plan(g)
	for _, c := range p.Changes {
		if c.Address == addr && (c.Action != engine.Create || c.Adopt) {
			h.t.Fatalf("next plan: %s", summary(p))
		}
	}
}

// pipxDiff finds attr in diffs.
func pipxDiff(diffs []engine.FieldDiff, attr string) (engine.FieldDiff, bool) {
	for _, d := range diffs {
		if d.Attr == attr {
			return d, true
		}
	}
	return engine.FieldDiff{}, false
}

// pipxDrift checks that p shows attr of addr changed outside tend, to
// want when it is not nil, and plans the update that fixes it.
func pipxDrift(h *host, p *engine.Plan, addr, attr string, want any) {
	h.t.Helper()
	if len(p.Drift) != 1 || p.Drift[0].Address != addr || summary(p) != addr+":update" {
		h.t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
	}
	d, ok := pipxDiff(p.Drift[0].Diff, attr)
	if !ok || want != nil && fmt.Sprint(d.New) != fmt.Sprint(want) {
		h.t.Fatalf("drift on %s: %+v, want %v", attr, p.Drift[0].Diff, want)
	}
}

// pipxLabels checks, on a host that runs SELinux, that the links pipx made
// at paths have the labels the policy gives them.
func pipxLabels(h *host, paths ...string) {
	h.t.Helper()
	if !h.selinux() {
		return
	}
	if out := h.sh("restorecon -n -v " + strings.Join(paths, " ")); out != "" {
		h.t.Fatalf("labels the policy would change: %s", out)
	}
}

const pipxWheelDir = "/var/tmp/tend-pipx"

// pipxWheel is a wheel of the package name at version, as a build backend
// makes it: a module whose main prints "<name> <version>", the command
// command running it unless command is empty, and requires.
func pipxWheel(name, version, command string, requires ...string) (file string, data []byte) {
	mod := strings.ReplaceAll(name, "-", "_")
	dist := mod + "-" + version
	metadata := "Metadata-Version: 2.1\nName: " + name + "\nVersion: " + version + "\n"
	for _, r := range requires {
		metadata += "Requires-Dist: " + r + "\n"
	}
	files := [][2]string{
		{mod + ".py", "def main():\n    print(\"" + name + " " + version + "\")\n"},
		{dist + ".dist-info/METADATA", metadata},
		{dist + ".dist-info/WHEEL", "Wheel-Version: 1.0\nGenerator: tend\nRoot-Is-Purelib: true\nTag: py3-none-any\n"},
	}
	if command != "" {
		files = append(files, [2]string{dist + ".dist-info/entry_points.txt", "[console_scripts]\n" + command + " = " + mod + ":main\n"})
	}
	var record strings.Builder
	for _, f := range files {
		sum := sha256.Sum256([]byte(f[1]))
		record.WriteString(f[0] + ",sha256=" + base64.RawURLEncoding.EncodeToString(sum[:]) + "," + strconv.Itoa(len(f[1])) + "\n")
	}
	record.WriteString(dist + ".dist-info/RECORD,,\n")
	files = append(files, [2]string{dist + ".dist-info/RECORD", record.String()})
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := z.CreateHeader(&zip.FileHeader{Name: f[0], Method: zip.Deflate, Modified: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)})
		if err != nil {
			panic(err)
		}
		w.Write([]byte(f[1]))
	}
	if err := z.Close(); err != nil {
		panic(err)
	}
	return dist + "-py3-none-any.whl", buf.Bytes()
}

// wheel writes a wheel, as pipxWheel gives it, into dir for every user to read,
// and returns its path.
func (h *host) wheel(dir, file string, data []byte) string {
	h.t.Helper()
	h.sh("echo " + base64.StdEncoding.EncodeToString(data) + " | base64 -d > " + dir + "/" + file + " && chmod 644 " + dir + "/" + file)
	return dir + "/" + file
}

// pipxWheels writes the test's wheels into /var/tmp/tend-pipx, as a
// fixture: tend-pipx-test 1.0 and 2.0, whose command tend-pipx-test prints
// its name and version; tend-pipx-meta 1.0, which has no command and
// requires pycowsay; tend-pipx-dep 1.0, whose command is tend-pipx-dep and
// which requires six and pycowsay.
func pipxWheels(h *host) {
	h.t.Helper()
	cmd := "mkdir -p " + pipxWheelDir + " && chmod 755 " + pipxWheelDir
	for _, w := range []struct {
		name, version, command string
		requires               []string
	}{
		{"tend-pipx-test", "1.0", "tend-pipx-test", nil},
		{"tend-pipx-test", "2.0", "tend-pipx-test", nil},
		{"tend-pipx-meta", "1.0", "", []string{"pycowsay"}},
		{"tend-pipx-dep", "1.0", "tend-pipx-dep", []string{"six", "pycowsay"}},
	} {
		file, data := pipxWheel(w.name, w.version, w.command, w.requires...)
		cmd += " && echo " + base64.StdEncoding.EncodeToString(data) + " | base64 -d > " + pipxWheelDir + "/" + file + " && chmod 644 " + pipxWheelDir + "/" + file
	}
	h.fixture(cmd, "rm -rf "+pipxWheelDir)
}

// pipxCow is a pipx_package for pycowsay, with extra attributes.
func pipxCow(h *host, extra string) *graph.Graph {
	h.t.Helper()
	return pipxGraph(h, `
pipx_package "cow" {
  name = "pycowsay"
  `+extra+`
}`)
}

// pipxWheelPath is the path of a wheel pipxWheels wrote.
func pipxWheelPath(name, version string) string {
	return pipxWheelDir + "/" + strings.ReplaceAll(name, "-", "_") + "-" + version + "-py3-none-any.whl"
}

// pipxApplyLogs plans and applies g, and returns the apply's error and
// what the resources logged.
func pipxApplyLogs(h *host, g *graph.Graph) ([]string, error) {
	h.t.Helper()
	var logs []string
	_, err := h.target.Apply(context.Background(), g, h.plan(g), func(ev engine.Event) {
		if ev.Message != "" {
			logs = append(logs, ev.Message)
		}
	})
	return logs, err
}

// pipxConf writes the configuration with which tend-tester's pipx installs,
// which goes with their home: pip's, and uv's on the Mac, where pipx finds uv
// on PATH and installs with that.
func pipxConf(h *host, pip, uv string) {
	h.t.Helper()
	h.as("tend-tester", "mkdir -p ~/.config/pip && printf '[global]\\n"+pip+"\\n' > ~/.config/pip/pip.conf")
	if h.mac {
		h.as("tend-tester", "mkdir -p ~/.config/uv && printf '"+uv+"\\n' > ~/.config/uv/uv.toml")
	}
}

// pipxRecordedPath is how pipx records the local source path: its links
// resolved, and the Mac's /var is one.
func pipxRecordedPath(h *host, path string) string {
	if h.mac {
		return "/private" + path
	}
	return path
}

// pipxVenv is the environment of the application name in s.
func pipxVenv(s langScope, name string) string {
	s.h.t.Helper()
	if s.user == "" {
		return pipxVenvOf(s.h, "", name)
	}
	return pipxVenvOf(s.h, s.h.home(s.user), name)
}

// pipxOptHome registers the removal of /opt/pipx, which pipx makes for
// every user and keeps, when it is not there yet. The tests of the Mac install
// for no such user.
func pipxOptHome(h *host) {
	h.t.Helper()
	if !h.mac && !h.exists("/opt/pipx") {
		h.fixture("true", "rm -rf /opt/pipx")
	}
}

func TestPipxPackageLifecycle(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		bin := h.home("tend-tester") + "/.local/bin"
		cfg := func(extra string) *graph.Graph { return pipxCow(h, `user = "tend-tester"`+"\n  "+extra) }

		if got := summary(h.apply(cfg(`version = "0.0.0.1"`))); got != "pipx_package.cow:create" {
			t.Fatalf("got %s", got)
		}
		venv := pipxVenvOf(h, h.home("tend-tester"), "pycowsay")
		if got := h.as("tend-tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
			t.Fatalf("pycowsay: %q", got)
		}
		if got := h.sh("readlink " + bin + "/pycowsay; stat -c %U " + quote(venv)); got != venv+"/bin/pycowsay\ntend-tester\n" {
			t.Fatalf("link and owner: %q", got)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.1 0.0.0.1" {
			t.Fatalf("recorded: %q", got)
		}

		// Another version: an update.
		p := h.apply(cfg(`version = "0.0.0.2"`))
		if d, ok := pipxDiff(p.Changes[0].Diff, "version"); summary(p) != "pipx_package.cow:update" || !ok || d.New != "0.0.0.2" {
			t.Fatalf("got %s %+v", summary(p), p.Changes[0].Diff)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2" {
			t.Fatalf("recorded: %q", got)
		}

		// Another version installed by hand is drift, and the apply puts
		// the pinned one back.
		h.sh(pipxBy(h, "tend-tester", "install --force pycowsay==0.0.0.1"))
		pipxDrift(h, h.plan(cfg(`version = "0.0.0.2"`)), "pipx_package.cow", "version", "0.0.0.1")
		h.apply(cfg(`version = "0.0.0.2"`))
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2" {
			t.Fatalf("recorded: %q", got)
		}

		// A command removed by hand is a problem, and the apply links it
		// again.
		h.sh("rm " + bin + "/pycowsay")
		pipxDrift(h, h.plan(cfg(`version = "0.0.0.2"`)), "pipx_package.cow", "problems", []string{bin + "/pycowsay is missing"})
		h.apply(cfg(`version = "0.0.0.2"`))
		if got := h.sh("readlink " + bin + "/pycowsay"); got != venv+"/bin/pycowsay\n" {
			t.Fatalf("link: %q", got)
		}

		// A package to inject: injected into the environment as it is.
		inode := pipxInode(h, venv+"/pyvenv.cfg")
		inject := `version = "0.0.0.2"` + "\n  " + `inject = ["six"]`
		if got := summary(h.apply(cfg(inject))); got != "pipx_package.cow:update" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2 six" {
			t.Fatalf("recorded: %q", got)
		}
		if pipxInode(h, venv+"/pyvenv.cfg") != inode {
			t.Fatal("injecting rebuilt the environment")
		}

		// A package injected by hand is drift, and the apply leaves only
		// six.
		h.sh(pipxBy(h, "tend-tester", "inject pycowsay typing-extensions"))
		pipxDrift(h, h.plan(cfg(inject)), "pipx_package.cow", "inject", []string{"six", "typing-extensions"})
		h.apply(cfg(inject))
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2 six" {
			t.Fatalf("recorded: %q", got)
		}
		if got := h.as("tend-tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
			t.Fatalf("pycowsay: %q", got)
		}

		// Removing it uninstalls it.
		if got := summary(h.apply(h.graph(""))); got != "pipx_package.cow:delete" {
			t.Fatalf("got %s", got)
		}
		if pipxPresent(h, venv) || pipxPresent(h, bin+"/pycowsay") {
			t.Fatal("pycowsay is left")
		}
	})
}

// TestPipxPackageVersionPadded: a version is matched as == does, so
// "0.0.0.2.0" holds the 0.0.0.2 pip installs, and the plan after is empty.
func TestPipxPackageVersionPadded(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		cfg := pipxCow(h, `user = "tend-tester"`+"\n  "+`version = "0.0.0.2.0"`)
		if got := summary(h.apply(cfg)); got != "pipx_package.cow:create" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, pipxVenvOf(h, h.home("tend-tester"), "pycowsay")); got != "pycowsay==0.0.0.2.0 0.0.0.2" {
			t.Fatalf("recorded: %q", got)
		}
		if p := h.plan(cfg); !p.Empty() {
			t.Fatalf("after create: %s", summary(p))
		}
		if got := summary(h.apply(h.graph(""))); got != "pipx_package.cow:delete" {
			t.Fatalf("got %s", got)
		}
	})
}

func TestPipxPackageForEveryUser(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		pipxOptHome(h)
		const venv = "/opt/pipx/venvs/pycowsay"
		if got := summary(h.apply(pipxCow(h, ""))); got != "pipx_package.cow:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("readlink /usr/local/bin/pycowsay; stat -c %U " + venv); got != venv+"/bin/pycowsay\nroot\n" {
			t.Fatalf("link and owner: %q", got)
		}
		if got := h.as("tend-tester", "/usr/local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
			t.Fatalf("pycowsay as the user: %q", got)
		}
		pipxLabels(h, "/usr/local/bin/pycowsay")
		// Not in root's own pipx home.
		if pipxPresent(h, "/root/.local/share/pipx/venvs/pycowsay") || pipxPresent(h, "/root/.local/pipx/venvs/pycowsay") {
			t.Fatal("installed in root's pipx home")
		}

		// A command pointing elsewhere is a problem pipx cannot fix: it
		// links nothing over another file. The apply says so and puts the
		// application back; once the link is gone, it links it again.
		h.fixture("ln -sf /bin/true /usr/local/bin/pycowsay",
			`if [ "$(readlink /usr/local/bin/pycowsay)" = /bin/true ]; then rm /usr/local/bin/pycowsay; fi`)
		pipxDrift(h, h.plan(pipxCow(h, "")), "pipx_package.cow", "problems", []string{"/usr/local/bin/pycowsay is not pycowsay's command"})
		if err := pipxApplyErr(h, pipxCow(h, "")); err == nil || !strings.Contains(err.Error(),
			"/usr/local/bin/pycowsay is not pycowsay's command: remove what is there, or the application that provides it") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("readlink /usr/local/bin/pycowsay; " + venv + "/bin/pycowsay moo"); !strings.HasPrefix(got, "/bin/true\n") || !strings.Contains(got, "moo") {
			t.Fatalf("after the failed apply: %q", got)
		}
		h.sh("rm /usr/local/bin/pycowsay")
		pipxDrift(h, h.plan(pipxCow(h, "")), "pipx_package.cow", "problems", []string{"/usr/local/bin/pycowsay is missing"})
		h.apply(pipxCow(h, ""))
		if got := h.sh("readlink /usr/local/bin/pycowsay"); got != venv+"/bin/pycowsay\n" {
			t.Fatalf("link: %q", got)
		}

		// Unpinned: another version is no drift.
		h.sh(pipxBy(h, "", "install --force pycowsay==0.0.0.1"))
		if p := h.plan(pipxCow(h, "")); !p.Empty() || p.HasDrift() {
			t.Fatalf("unpinned: %+v", p)
		}

		if got := summary(h.apply(h.graph(""))); got != "pipx_package.cow:delete" {
			t.Fatalf("got %s", got)
		}
		if pipxPresent(h, venv) || pipxPresent(h, "/usr/local/bin/pycowsay") {
			t.Fatal("pycowsay is left")
		}
	})
}

func TestPipxPackageAdopted(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		cfg := func(extra string) *graph.Graph { return pipxCow(h, `user = "tend-tester"`+"\n  "+extra) }
		// the user's home goes with the user, and what pipx put there with it.
		h.fixture(pipxBy(h, "tend-tester", "install pycowsay==0.0.0.1")+" && "+pipxBy(h, "tend-tester", "inject pycowsay typing-extensions"), "")
		venv := pipxVenvOf(h, h.home("tend-tester"), "pycowsay")

		// Another version and other injected packages: adopted and
		// converged. Removing it needs a decision; forget leaves it so.
		if got := summary(h.apply(cfg(`version = "0.0.0.2"` + "\n  " + `inject = ["six"]`))); got != "pipx_package.cow:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2 six" {
			t.Fatalf("recorded: %q", got)
		}
		h.undecided(h.graph(""), "pipx_package.cow")
		h.apply(pipxGraph(h, removed("pipx_package.cow", "forget")))
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2 six" {
			t.Fatalf("forgotten: %q", got)
		}
		if got := h.as("tend-tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
			t.Fatalf("pycowsay: %q", got)
		}

		// A config as pipx recorded it: adopting changes nothing. delete
		// uninstalls it.
		inode := pipxInode(h, venv+"/pyvenv.cfg")
		if got := summary(h.apply(cfg(`version = "0.0.0.2"` + "\n  " + `inject = ["six"]`))); got != "pipx_package.cow:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if pipxInode(h, venv+"/pyvenv.cfg") != inode {
			t.Fatal("adopting it reinstalled it")
		}
		if got := summary(h.apply(pipxGraph(h, removed("pipx_package.cow", "delete")))); got != "pipx_package.cow:delete" {
			t.Fatalf("got %s", got)
		}
		if pipxPresent(h, venv) || pipxPresent(h, h.home("tend-tester")+"/.local/bin/pycowsay") {
			t.Fatal("pycowsay is left")
		}
	})
}

func TestPipxPackageSourceAndDeps(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		s := mainScope(h)
		pipxWheels(h)
		pipxOptHome(h)
		venvs := pipxVenv(s, "")
		wheel := func(name, version string) string {
			return pipxWheelDir + "/" + strings.ReplaceAll(name, "-", "_") + "-" + version + "-py3-none-any.whl"
		}
		test := func(name, source, version string) *graph.Graph {
			return pipxGraph(h, `
pipx_package "t" {
  name    = "`+name+`"
  source  = "`+source+`"
  version = "`+version+`"`+s.attr()+`
}`)
		}

		// A wheel and its version, then another.
		if got := summary(h.apply(test("tend-pipx-test", wheel("tend-pipx-test", "1.0"), "1.0"))); got != "pipx_package.t:create" {
			t.Fatalf("got %s", got)
		}
		if got := s.run(s.bin + "/tend-pipx-test"); got != "tend-pipx-test 1.0\n" {
			t.Fatalf("1.0: %q", got)
		}
		p := h.apply(test("tend-pipx-test", wheel("tend-pipx-test", "2.0"), "2.0"))
		if _, ok := pipxDiff(p.Changes[0].Diff, "source"); summary(p) != "pipx_package.t:update" || !ok {
			t.Fatalf("got %s %+v", summary(p), p.Changes[0].Diff)
		}
		if got := s.run(s.bin + "/tend-pipx-test"); got != "tend-pipx-test 2.0\n" {
			t.Fatalf("2.0: %q", got)
		}
		h.apply(h.graph(""))
		if pipxPresent(h, venvs+"tend-pipx-test") || pipxPresent(h, s.bin+"/tend-pipx-test") {
			t.Fatal("tend-pipx-test is left")
		}

		// A project directory, whose path has a space and whose package a
		// name pipx writes otherwise; then a newer version in it.
		const project = pipxWheelDir + "/a project"
		for _, v := range []struct{ version, action string }{{"1.0", "create"}, {"2.0", "update"}} {
			h.sh("rm -rf " + quote(project) + " && mkdir " + quote(project) + " && cd " + quote(project) +
				" && printf '%s' " + quote(`[build-system]
requires = ["setuptools>=61"]
build-backend = "setuptools.build_meta"

[project]
name = "Tend_Pipx.Proj"
version = "`+v.version+`"

[project.scripts]
tend-pipx-proj = "tend_pipx_proj:main"
`) + " > pyproject.toml && printf '%s' " + quote("def main():\n    print(\"tend-pipx-proj "+v.version+"\")\n") + " > tend_pipx_proj.py && chown -R " + strings.Fields(s.owner)[0] + " " + quote(project))
			if got := summary(h.apply(test("Tend_Pipx.Proj", project, v.version))); got != "pipx_package.t:"+v.action {
				t.Fatalf("got %s", got)
			}
			if got := s.run(s.bin + "/tend-pipx-proj"); got != "tend-pipx-proj "+v.version+"\n" {
				t.Fatalf("%s: %q", v.version, got)
			}
		}
		h.apply(h.graph(""))
		if pipxPresent(h, venvs+"tend-pipx-proj") || pipxPresent(h, s.bin+"/tend-pipx-proj") {
			t.Fatal("tend-pipx-proj is left")
		}

		// The commands of its dependencies, with include_deps; without, it
		// has none, and pipx refuses it: what was there stays.
		meta := func(deps bool) *graph.Graph {
			return pipxGraph(h, `
pipx_package "m" {
  name         = "tend-pipx-meta"
  source       = "`+wheel("tend-pipx-meta", "1.0")+`"
  include_deps = `+strconv.FormatBool(deps)+s.attr()+`
}`)
		}
		h.apply(meta(true))
		if got := h.sh("readlink " + s.bin + "/pycowsay"); got != venvs+"tend-pipx-meta/bin/pycowsay\n" {
			t.Fatalf("dependency's command: %q", got)
		}
		if err := pipxApplyErr(h, meta(false)); err == nil {
			t.Fatal("no commands, and no error")
		}
		if got := h.sh("readlink " + s.bin + "/pycowsay"); got != venvs+"tend-pipx-meta/bin/pycowsay\n" {
			t.Fatalf("not put back: %q", got)
		}
		h.apply(h.graph(""))
		if pipxPresent(h, venvs+"tend-pipx-meta") || pipxPresent(h, s.bin+"/pycowsay") {
			t.Fatal("tend-pipx-meta is left")
		}

		// A failed create leaves nothing: a source holding another package,
		// a version the source does not have, and a dependency's command
		// another application holds.
		pipxFails(h, test("other", wheel("tend-pipx-test", "1.0"), "1.0"), "pipx_package.t",
			"source "+wheel("tend-pipx-test", "1.0")+" holds package tend-pipx-test, not other")
		pipxFails(h, test("tend-pipx-test", wheel("tend-pipx-test", "1.0"), "2.0"), "pipx_package.t",
			wheel("tend-pipx-test", "1.0")+" installed version 1.0, not 2.0")
		for _, p := range []string{venvs + "other", venvs + "tend-pipx-test", s.bin + "/tend-pipx-test"} {
			if pipxPresent(h, p) {
				t.Fatalf("%s is left", p)
			}
		}
		h.apply(pipxCow(h, s.attr()))
		pipxFails(h, pipxGraph(h, `
pipx_package "cow" {
  name = "pycowsay"`+s.attr()+`
}
pipx_package "m" {
  name         = "tend-pipx-meta"
  source       = "`+wheel("tend-pipx-meta", "1.0")+`"
  include_deps = true`+s.attr()+`
}`), "pipx_package.m", s.bin+"/pycowsay is not tend-pipx-meta's command: remove what is there, or the application that provides it")
		if pipxPresent(h, venvs+"tend-pipx-meta") {
			t.Fatal("tend-pipx-meta is left")
		}
		if got := h.sh("readlink " + s.bin + "/pycowsay"); got != venvs+"pycowsay/bin/pycowsay\n" {
			t.Fatalf("pycowsay's command: %q", got)
		}
	})
}

func TestPipxPackageRepairs(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		cfg := func(version string) *graph.Graph {
			return pipxCow(h, `user = "tend-tester"`+"\n  "+`version = "`+version+`"`+"\n  "+`inject = ["six"]`)
		}
		h.apply(cfg("0.0.0.2"))
		venv := pipxVenvOf(h, h.home("tend-tester"), "pycowsay")
		built := pipxBuilt(h, venv)
		// Under SELinux, a rebuild and what a failed one puts back have the
		// labels of the first install.
		labels := func() string {
			t.Helper()
			if !h.selinux() {
				return ""
			}
			return h.sh("stat -c '%n %C' /home/tend-tester/.local/bin /home/tend-tester/.local/bin/pycowsay " + quote(venv) + " " + quote(venv+"/bin/pycowsay"))
		}
		installed := labels()
		works := func() {
			t.Helper()
			if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2 six" {
				t.Fatalf("recorded: %q", got)
			}
			if got := h.as("tend-tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
				t.Fatalf("pycowsay: %q", got)
			}
			if pipxBuilt(h, venv) != built {
				t.Fatalf("built for %s", pipxBuilt(h, venv))
			}
			if got := labels(); got != installed {
				t.Fatalf("labels:\n%s\nwere:\n%s", got, installed)
			}
		}

		// Built for another Python than it runs.
		h.sh(`sed -i -E 's/^version(_info)? *=.*/version = 3.1.0/' ` + quote(venv+"/pyvenv.cfg"))
		pipxDrift(h, h.plan(cfg("0.0.0.2")), "pipx_package.cow", "problems", []string{"built for Python 3.1, runs " + built})
		h.apply(cfg("0.0.0.2"))
		works()

		// Its Python gone.
		h.sh("ln -sfn /nonexistent " + quote(venv+"/bin/python"))
		pipxDrift(h, h.plan(cfg("0.0.0.2")), "pipx_package.cow", "problems", []string{"its Python is gone: bin/python is a broken link"})
		h.apply(cfg("0.0.0.2"))
		works()

		// pipx's metadata gone, as an interrupted install leaves it.
		h.sh("rm " + quote(venv+"/pipx_metadata.json"))
		pipxDrift(h, h.plan(cfg("0.0.0.2")), "pipx_package.cow", "problems", []string{venv + " has no readable pipx_metadata.json"})
		h.apply(cfg("0.0.0.2"))
		works()

		// A rebuild that fails puts back what was there: the environment
		// itself, not a new one.
		inode := pipxInode(h, venv+"/pyvenv.cfg")
		if err := pipxApplyErr(h, cfg("0.0.0.99")); err == nil {
			t.Fatal("pycowsay 0.0.0.99 installed")
		}
		works()
		if pipxInode(h, venv+"/pyvenv.cfg") != inode {
			t.Fatal("not put back as it was")
		}
		if got := summary(h.plan(cfg("0.0.0.99"))); got != "pipx_package.cow:update" {
			t.Fatalf("next plan: %s", got)
		}

		// Broken, it is removed all the same, its command too.
		for _, broken := range []string{"rm " + quote(venv+"/pipx_metadata.json"), "ln -sfn /nonexistent " + quote(venv+"/bin/python")} {
			h.apply(cfg("0.0.0.2"))
			h.sh(broken)
			h.apply(h.graph(""))
			if pipxPresent(h, venv) || pipxPresent(h, h.home("tend-tester")+"/.local/bin/pycowsay") {
				t.Fatalf("%s: pycowsay is left", broken)
			}
		}
	})
}

func TestPipxPackagePython(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		// Another Python than the default, and one to go back to: python3,
		// but on EL8 and EL9, whose python3 is too old for pipx's shared
		// pip, the python3.12 pipx runs on.
		other, back := "python3.12", "python3"
		switch {
		case pipxEL(h, "8", "9"):
			other, back = "python3.11", "python3.12"
		case pipxEL(h, "10"):
			other = "python3.14"
		}
		// Undone: TestUvToolEveryUser needs a host without python3.11.
		h.fixture("dnf install -y -q "+other+" >/dev/null", "dnf remove -y -q "+other+" >/dev/null")
		version := func(python string) string {
			t.Helper()
			return strings.TrimSpace(h.sh(python + ` -c 'import sys; print("%d.%d" % sys.version_info[:2])'`))
		}
		cfg := func(python string) *graph.Graph {
			if python != "" {
				python = `python = "` + python + `"`
			}
			return pipxCow(h, `user = "tend-tester"`+"\n  "+python)
		}

		if got := summary(h.apply(cfg(other))); got != "pipx_package.cow:create" {
			t.Fatalf("got %s", got)
		}
		venv := pipxVenvOf(h, h.home("tend-tester"), "pycowsay")
		if got := pipxBuilt(h, venv); got != version(other) {
			t.Fatalf("built for %s, not %s", got, version(other))
		}
		// Omitted: whatever it runs on.
		if p := h.plan(cfg("")); !p.Empty() || p.HasDrift() {
			t.Fatalf("omitted: %+v", p)
		}
		p := h.apply(cfg(back))
		if d, ok := pipxDiff(p.Changes[0].Diff, "python"); summary(p) != "pipx_package.cow:update" || !ok || d.New != version(back) {
			t.Fatalf("got %s %+v", summary(p), p.Changes[0].Diff)
		}
		if got := pipxBuilt(h, venv); got != version(back) {
			t.Fatalf("built for %s, not %s", got, version(back))
		}

		// A Python that is not installed: planned, and the apply fails
		// before it changes anything.
		p = h.plan(cfg("python3.99"))
		if d, ok := pipxDiff(p.Changes[0].Diff, "python"); !ok || d.New != "python3.99 (not installed yet)" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		const missing = "python3.99 is not installed: install it first, with an apt_package or dnf_package in depends_on"
		if err := pipxApplyErr(h, cfg("python3.99")); err == nil || !strings.Contains(err.Error(), missing) {
			t.Fatalf("err = %v", err)
		}
		if got := pipxBuilt(h, venv); got != version(back) {
			t.Fatalf("built for %s, not %s", got, version(back))
		}
		h.apply(h.graph(""))
		pipxFails(h, cfg("python3.99"), "pipx_package.cow", missing)
		if pipxPresent(h, venv) {
			t.Fatal("pycowsay is left")
		}
	})
}

func TestPipxPackageInTheSameApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if pipxEL(h, "8", "9") {
			t.Skip("EL8 and EL9 have no pipx package")
		}
		h.absent("pipx", "epel-release")
		// The tool of each family in depends_on: the other family's adds
		// nothing. EL10's pipx is EPEL's.
		g := pipxGraph(h, `
apt_package "pipx" {
  when = host.os.family == "debian"
  name = "pipx"
}
dnf_package "epel" {
  when = host.os.family == "rhel" && host.os.id != "fedora"
  name = "epel-release"
}
dnf_package "pipx" {
  when       = host.os.family == "rhel"
  name       = "pipx"
  depends_on = [dnf_package.epel]
}
user "dev" {
  name = "tend-dev"
  home = "/home/tend-dev"
}
directory "home" {
  path  = "/home/tend-dev"
  owner = user.dev.name
  group = user.dev.name
}
pipx_package "cow" {
  name       = "pycowsay"
  user       = user.dev.name
  depends_on = [apt_package.pipx, dnf_package.pipx, directory.home]
}`)
		p := h.apply(g)
		if got := summary(p); !strings.HasSuffix(got, "pipx_package.cow:create") {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c %U /home/tend-dev/.local/bin; /home/tend-dev/.local/bin/pycowsay moo"); !strings.HasPrefix(got, "tend-dev\n") || !strings.Contains(got, "moo") {
			t.Fatalf("got %q", got)
		}
		if got := summary(h.apply(h.graph(""))); !strings.Contains(got, "pipx_package.cow:delete") {
			t.Fatalf("got %s", got)
		}
		if h.exists("/home/tend-dev") {
			t.Fatal("/home/tend-dev is left")
		}
	})
}

// TestPipxPackageMacDefaultPython: without python, an application of a user who
// did not install Homebrew runs on Homebrew's Python, where pipx injects nothing.
// The error says to set python, and that moves the application, also to a Python
// of the same version.
func TestPipxPackageMacDefaultPython(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		pipxTool(h)
		h.macTool("uv", "uv")
		s := mainScope(h)
		cow := func(extra string) *graph.Graph {
			return h.graph(`
pipx_package "cow" {
  name = "pycowsay"` + s.attr() + extra + `
}`)
		}
		if got := summary(h.apply(cow(""))); got != "pipx_package.cow:create" {
			t.Fatalf("got %s", got)
		}
		venv := pipxVenv(s, "pycowsay")
		python := func() string { return strings.TrimSpace(h.sh("realpath " + quote(venv+"/bin/python"))) }
		if got := python(); !strings.HasPrefix(got, "/opt/homebrew/") {
			t.Fatalf("it runs on %s", got)
		}
		owner := strings.TrimSpace(h.sh("stat -c %U " + python()))
		// The same one by its path is no change.
		version := pipxBuilt(h, venv)
		if p := h.plan(cow("  python = \"/opt/homebrew/bin/python" + version + "\"")); !p.Empty() {
			t.Fatalf("Homebrew's python by its path: %s", summary(p))
		}
		err := pipxApplyErr(h, cow(`  inject = ["six"]`))
		if err == nil || !strings.Contains(err.Error(), owner+" owns the Python that pycowsay runs on: set python to one that tend-tester or root owns, such as a uv_python's") {
			t.Fatalf("inject: %v", err)
		}

		// The user's own, of the same version.
		dir := h.home("tend-tester") + "/tend-python-same"
		h.as("tend-tester", "uv python install --quiet --no-bin --install-dir "+dir+" "+version)
		own := strings.TrimSpace(h.sh("ls " + dir + "/cpython-" + version + ".*/bin/python" + version))
		g := cow("  python = \"" + own + "\"\n  inject = [\"six\"]")
		p := h.plan(g)
		if summary(p) != "pipx_package.cow:update" {
			t.Fatalf("plan: %s", summary(p))
		}
		if d, ok := pipxDiff(p.Changes[0].Diff, "python"); !ok || d.Old != version+" ("+owner+" owns it)" || d.New != version {
			t.Fatalf("diff: %+v", p.Changes[0].Diff)
		}
		h.apply(g)
		if got := python(); !strings.HasPrefix(got, dir+"/") {
			t.Fatalf("it runs on %s, not on one in %s", got, dir)
		}
		pipxSix(h, venv)
		h.apply(h.graph(""))
	})
}

func TestPipxPackageErrors(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		s := mainScope(h)
		pipxOptHome(h)

		// A user without a home directory, and none at all.
		if !h.mac {
			h.fixture("useradd -M tend-nohome", "userdel tend-nohome")
			pipxFails(h, pipxCow(h, `user = "tend-nohome"`), "pipx_package.cow",
				"home directory /home/tend-nohome of tend-nohome does not exist: create it first, with a directory resource in depends_on")
		}
		pipxFails(h, pipxCow(h, `user = "tend-nobody"`), "pipx_package.cow", "user tend-nobody does not exist")

		// A package without commands: pipx's error, and nothing left.
		pipxFails(h, pipxGraph(h, `
pipx_package "six" {
  name = "six"`+s.attr()+`
}`), "pipx_package.six", "No apps associated with package six")
		if pipxPresent(h, pipxVenv(s, "six")) {
			t.Fatal("six is left")
		}

		if h.mac {
			// pipx stays where it is there. Root does not run Homebrew's, nor the
			// Python that pipxCow sets.
			pipxFails(h, h.graph("pipx_package \"cow\" {\n  name = \"pycowsay\"\n}"), "pipx_package.cow", `root has no pipx: tend runs nothing from Homebrew's directories as root, because a user can change what is in them. Set user, such as user = host.user, and install pipx for that user first, with brew_package "pipx" in depends_on`)
			return
		}

		// pipx gone: removing what tend installed needs it, creating too.
		h.apply(pipxCow(h, s.attr()))
		h.fixture(pipxHide, pipxUnhide)
		if err := pipxApplyErr(h, h.graph("")); err == nil || !strings.Contains(err.Error(),
			`pipx is needed to remove pipx_package "pycowsay": remove it before pipx (depends_on), or forget it with a removed block (on_remove = "forget")`) {
			t.Fatalf("err = %v", err)
		}
		pipxFails(h, pipxGraph(h, `
pipx_package "cow" {
  name = "pycowsay"`+s.attr()+`
}
pipx_package "black" {
  name = "black"`+s.attr()+`
}`), "pipx_package.black", "pipx is not installed: install it first, with an apt_package or dnf_package in depends_on")
		h.sh(pipxUnhide)
		h.apply(h.graph(""))
		if pipxPresent(h, pipxVenv(s, "pycowsay")) || pipxPresent(h, s.bin+"/pycowsay") {
			t.Fatal("pycowsay is left")
		}
	})
}

// A package to inject that the application depends on already: pipx 1.7
// and later inject nothing and record nothing, and it counts as injected.
func TestPipxPackageInjectDependency(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		s := mainScope(h)
		pipxWheels(h)
		pipxOptHome(h)
		venv := pipxVenv(s, "tend-pipx-dep")
		g := pipxGraph(h, `
pipx_package "d" {
  name   = "tend-pipx-dep"
  source = "`+pipxWheelPath("tend-pipx-dep", "1.0")+`"
  inject = ["six", "typing-extensions"]`+s.attr()+`
}`)
		if got := summary(h.apply(g)); got != "pipx_package.d:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh(quote(venv+"/bin/python") + ` -c 'import six, typing_extensions; print("ok")'`); got != "ok\n" {
			t.Fatalf("not installed: %q", got)
		}
		h.apply(h.graph(""))
		if pipxPresent(h, venv) {
			t.Fatal("tend-pipx-dep is left")
		}
	})
}

// A rebuild that fails, here as the index is out of reach, puts the
// environment back as it was: nothing is installed again.
func TestPipxPackageRebuildIndexDown(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		cfg := func(version string) *graph.Graph {
			return pipxCow(h, `user = "tend-tester"`+"\n  "+`version = "`+version+`"`+"\n  "+`inject = ["six"]`)
		}
		h.apply(cfg("0.0.0.1"))
		venv := pipxVenvOf(h, h.home("tend-tester"), "pycowsay")
		inode := pipxInode(h, venv+"/pyvenv.cfg")
		pipxConf(h, `index-url = http://127.0.0.1:9/simple\ntimeout = 2\nretries = 0`, `index-url = "http://127.0.0.1:9/simple"`)
		if err := pipxApplyErr(h, cfg("0.0.0.2")); err == nil {
			t.Fatal("installed with the index out of reach")
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.1 0.0.0.1 six" || pipxInode(h, venv+"/pyvenv.cfg") != inode {
			t.Fatalf("not put back as it was: %q", got)
		}
		if got := h.as("tend-tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
			t.Fatalf("pycowsay: %q", got)
		}
		if got := summary(h.plan(cfg("0.0.0.2"))); got != "pipx_package.cow:update" {
			t.Fatalf("next plan: %s", got)
		}
		h.as("tend-tester", "rm -r "+h.home("tend-tester")+"/.config")
		h.apply(cfg("0.0.0.2"))
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2 six" {
			t.Fatalf("recorded: %q", got)
		}
		h.apply(h.graph(""))
	})
}

// An adopted application pipx installed with pip arguments, here another
// place to find it: tend's reinstall keeps them, as pipx recorded them.
func TestPipxPackageAdoptedPipArgs(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		pipxWheels(h)
		h.fixture(pipxBy(h, "tend-tester", "install --pip-args='--find-links "+pipxWheelDir+"' tend-pipx-test==1.0"), "")
		venv := pipxVenvOf(h, h.home("tend-tester"), "tend-pipx-test")
		g := pipxGraph(h, `
pipx_package "t" {
  name    = "tend-pipx-test"
  user    = "tend-tester"
  source  = "`+pipxWheelPath("tend-pipx-test", "2.0")+`"
  version = "2.0"
}`)
		if got := summary(h.plan(g)); got != "pipx_package.t:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		logs, err := pipxApplyLogs(h, g)
		if err != nil {
			t.Fatalf("%v, logs %q", err, logs)
		}
		if got := pipxRecorded(h, venv); got != pipxRecordedPath(h, pipxWheelPath("tend-pipx-test", "2.0"))+" 2.0" {
			t.Fatalf("recorded as %q", got)
		}
		if got := h.as("tend-tester", "~/.local/bin/tend-pipx-test"); got != "tend-pipx-test 2.0\n" {
			t.Fatalf("tend-pipx-test: %q", got)
		}
		// As pipx recorded them: "--find-links /var/tmp/tend-pipx", or
		// another spelling of it.
		if !slices.ContainsFunc(logs, func(l string) bool {
			return strings.HasPrefix(l, "pipx install --python ") && strings.Contains(l, " --pip-args=") && strings.Contains(l, pipxWheelDir) && strings.HasSuffix(l, " "+pipxWheelPath("tend-pipx-test", "2.0"))
		}) {
			t.Fatalf("logs: %q", logs)
		}
	})
}

// A reinstall of an application whose version the spec leaves alone, here
// for include_deps, installs the version installed, not the index's newest.
func TestPipxPackageReinstallKeepsVersion(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		pipxWheels(h)
		const links = "/var/tmp/tend-pipx-links"
		h.fixture("mkdir -p "+links+" && cp "+pipxWheelPath("tend-pipx-test", "1.0")+" "+links+"/ && chmod -R a+rX "+links, "rm -rf "+links)
		pipxConf(h, "find-links = "+links, `find-links = ["`+links+`"]`)
		h.fixture(pipxBy(h, "tend-tester", "install tend-pipx-test"), "")
		venv := pipxVenvOf(h, h.home("tend-tester"), "tend-pipx-test")
		if got := pipxRecorded(h, venv); got != "tend-pipx-test 1.0" {
			t.Fatalf("fixture: %q", got)
		}
		cfg := func(extra string) *graph.Graph {
			return pipxGraph(h, `
pipx_package "t" {
  name = "tend-pipx-test"
  user = "tend-tester"
  `+extra+`
}`)
		}
		if got := summary(h.apply(cfg(""))); got != "pipx_package.t:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		// A newer release since.
		h.sh("cp " + pipxWheelPath("tend-pipx-test", "2.0") + " " + links + "/ && chmod a+r " + links + "/*")
		logs, err := pipxApplyLogs(h, cfg("include_deps = true"))
		if err != nil {
			t.Fatal(err)
		}
		if got := pipxRecorded(h, venv); got != "tend-pipx-test 1.0" {
			t.Fatalf("recorded as %q, logs %q", got, logs)
		}
		if !slices.ContainsFunc(logs, func(l string) bool {
			return strings.HasPrefix(l, "pipx install --python ") && strings.HasSuffix(l, " tend-pipx-test, held to tend-pipx-test==1.0")
		}) {
			t.Fatalf("logs: %q", logs)
		}
	})
}

// Credentials pipx recorded in a source, installed by hand, stay out of
// plans, state and logs: tend shows them as "****", also in the log of a
// reinstall that uses them.
func TestPipxPackageSourceCredentials(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		s := mainScope(h)
		pipxOptHome(h)
		pipxWheels(h)
		h.fixture(`cd `+pipxWheelDir+` && py=$(command -v python3.12 || command -v python3) && (nohup $py -m http.server 8765 --bind 127.0.0.1 </dev/null >/dev/null 2>&1 & echo $! > /var/tmp/tend-pipx-http.pid) && sleep 2`,
			`kill $(cat /var/tmp/tend-pipx-http.pid) || true; rm -f /var/tmp/tend-pipx-http.pid`)
		const clean = "http://127.0.0.1:8765/tend_pipx_test-1.0-py3-none-any.whl"
		const secret = "http://deploytoken:s3cret@127.0.0.1:8765/tend_pipx_test-1.0-py3-none-any.whl"
		const shown = "http://deploytoken:****@127.0.0.1:8765/tend_pipx_test-1.0-py3-none-any.whl"
		noSecret := func(what string, v any) {
			t.Helper()
			js, _ := json.Marshal(v)
			if strings.Contains(string(js), "s3cret") {
				t.Fatalf("%s shows the password: %s", what, js)
			}
		}
		g := pipxGraph(h, `
pipx_package "t" {
  name   = "tend-pipx-test"
  source = "`+clean+`"`+s.attr()+`
}`)

		// Reinstalled by hand with a token: drift, shown without it.
		h.apply(g)
		h.sh(pipxBy(h, s.user, "install --force "+secret))
		p := h.plan(g)
		noSecret("the drift plan", p)
		pipxDrift(h, p, "pipx_package.t", "source", shown)
		h.apply(g)
		h.apply(h.graph(""))

		// Installed by hand with a token, then adopted.
		h.fixture(pipxBy(h, s.user, "install "+secret), pipxBy(h, s.user, "uninstall tend-pipx-test")+" || true")
		p = h.plan(g)
		noSecret("the adoption plan", p)
		if d, ok := pipxDiff(p.Changes[0].Diff, "source"); summary(p) != "pipx_package.t:create(adopt)" || !ok || d.Old != shown {
			t.Fatalf("adoption: %s %+v", summary(p), p.Changes[0].Diff)
		}
		// A spec without source keeps pipx's: the reinstall uses it.
		logs, err := pipxApplyLogs(h, pipxGraph(h, `
pipx_package "t" {
  name         = "tend-pipx-test"
  include_deps = true`+s.attr()+`
}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := h.sh("grep -c s3cret " + h.stateDir() + "/state.json || true"); got != "0\n" {
			t.Fatalf("state holds the password")
		}
		noSecret("the adoption's logs", logs)
		if !slices.ContainsFunc(logs, func(l string) bool {
			return strings.HasPrefix(l, "pipx install --python ") && strings.HasSuffix(l, " "+shown)
		}) {
			t.Fatalf("logs: %q", logs)
		}
		if got := pipxRecorded(h, pipxVenv(s, "tend-pipx-test")); got != secret+" 1.0" {
			t.Fatalf("recorded as %q", got)
		}
		logs, err = pipxApplyLogs(h, pipxGraph(h, removed("pipx_package.t", "delete")))
		if err != nil {
			t.Fatal(err)
		}
		noSecret("the removal's logs", logs)
		if pipxPresent(h, pipxVenv(s, "tend-pipx-test")) {
			t.Fatal("tend-pipx-test is left")
		}
	})
}

// Without include_deps, the commands of its dependencies are unlinked,
// though its environment still has them, also those an adopted application
// had.
func TestPipxPackageDropIncludeDeps(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		scopes := bothScopes(h)
		pipxWheels(h)
		pipxOptHome(h)
		dep := pipxWheelPath("tend-pipx-dep", "1.0")
		cfg := func(s langScope, deps bool) *graph.Graph {
			return pipxGraph(h, `
pipx_package "d" {
  name         = "tend-pipx-dep"
  source       = "`+dep+`"
  include_deps = `+strconv.FormatBool(deps)+s.attr()+`
}`)
		}
		for _, s := range scopes {
			h.apply(cfg(s, true))
			if got := h.sh("readlink " + s.bin + "/pycowsay"); got != pipxVenv(s, "tend-pipx-dep")+"/bin/pycowsay\n" {
				t.Fatalf("dependency's command: %q", got)
			}
			h.apply(cfg(s, false))
			if pipxPresent(h, s.bin+"/pycowsay") {
				t.Fatal("dependency's command still linked")
			}
			if got := s.run(s.bin + "/tend-pipx-dep"); got != "tend-pipx-dep 1.0\n" {
				t.Fatalf("tend-pipx-dep: %q", got)
			}
			h.apply(h.graph(""))
		}

		s := scopes[len(scopes)-1] // tend-tester
		h.fixture(pipxBy(h, "tend-tester", "install --include-deps "+dep), "")
		if got := summary(h.apply(cfg(s, false))); got != "pipx_package.d:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if pipxPresent(h, h.home("tend-tester")+"/.local/bin/pycowsay") {
			t.Fatal("dependency's command still linked")
		}
	})
}

// A reinstall of an adopted application keeps what the spec leaves to
// pipx as pipx recorded it: the version pinned by hand, a package injected
// at a version, the Python.
func TestPipxPackageAdoptedReinstallKeeps(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		h.fixture(pipxBy(h, "tend-tester", "install pycowsay==0.0.0.1"), "")
		venv := pipxVenvOf(h, h.home("tend-tester"), "pycowsay")
		built := pipxBuilt(h, venv)

		// Pinned by hand, under a spec without a version that reinstalls it
		// for include_deps: it stays at 0.0.0.1, not the index's newest.
		if got := summary(h.apply(pipxCow(h, `user = "tend-tester"`+"\n  "+`include_deps = true`))); got != "pipx_package.cow:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.1 0.0.0.1" || !pipxIncludesDeps(h, venv) || pipxBuilt(h, venv) != built {
			t.Fatalf("adopted: %q, built for %s", got, pipxBuilt(h, venv))
		}

		// six injected at a version by hand, a spec that injects six, and
		// drops include_deps: the reinstall keeps six 1.16.0.
		h.sh(pipxBy(h, "tend-tester", "inject pycowsay six==1.16.0"))
		g := pipxCow(h, `user = "tend-tester"`+"\n  "+`version = "0.0.0.1"`+"\n  "+`inject = ["six"]`)
		if got := summary(h.apply(g)); got != "pipx_package.cow:update" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.1 0.0.0.1 six" || pipxIncludesDeps(h, venv) || pipxSix(h, venv) != "1.16.0" {
			t.Fatalf("recorded as %q, include_deps %v, six %s", got, pipxIncludesDeps(h, venv), pipxSix(h, venv))
		}
		if got := h.as("tend-tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") || pipxBuilt(h, venv) != built {
			t.Fatalf("pycowsay: %q, built for %s", got, pipxBuilt(h, venv))
		}
	})
}

// An adopted application installed with extras ("name[extra]"): a new
// version keeps them.
func TestPipxPackageAdoptedExtras(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		pipxWheels(h)
		const links = "/var/tmp/tend-pipx-extras"
		h.fixture("mkdir -p "+links+" && cp "+pipxWheelPath("tend-pipx-test", "1.0")+" "+links+"/ && chmod -R a+rX "+links, "rm -rf "+links)
		pipxConf(h, "find-links = "+links, `find-links = ["`+links+`"]`)
		h.fixture(pipxBy(h, "tend-tester", "install 'tend-pipx-test[x]'"), "")
		venv := pipxVenvOf(h, h.home("tend-tester"), "tend-pipx-test")
		if got := pipxRecorded(h, venv); got != "tend-pipx-test[x] 1.0" {
			t.Fatalf("fixture: %q", got)
		}
		h.sh("cp " + pipxWheelPath("tend-pipx-test", "2.0") + " " + links + "/ && chmod a+r " + links + "/*")
		g := pipxGraph(h, `
pipx_package "t" {
  name    = "tend-pipx-test"
  user    = "tend-tester"
  version = "2.0"
}`)
		if got := summary(h.apply(g)); got != "pipx_package.t:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, venv); got != "tend-pipx-test[x]==2.0 2.0" {
			t.Fatalf("adopted: %q", got)
		}
	})
}

// An adopted application on another Python than pipx's default, under a
// spec that does not set python: a new version and a repair keep its
// Python.
func TestPipxPackageKeepsPython(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		other := "python3.12"
		switch {
		case pipxEL(h, "8", "9"):
			other = "python3.11"
		case pipxEL(h, "10"):
			other = "python3.14"
		}
		// Undone: TestUvToolEveryUser needs a host without python3.11.
		h.fixture("dnf install -y -q "+other+" >/dev/null", "dnf remove -y -q "+other+" >/dev/null")
		want := strings.TrimSpace(h.sh(other + ` -c 'import sys; print("%d.%d" % sys.version_info[:2])'`))
		h.fixture(pipxBy(h, "tend-tester", "install --python "+other+" pycowsay==0.0.0.1"), "")
		venv := pipxVenvOf(h, h.home("tend-tester"), "pycowsay")
		if got := pipxBuilt(h, venv); got != want {
			t.Fatalf("fixture built for %s, not %s", got, want)
		}
		g := pipxCow(h, `user = "tend-tester"`+"\n  "+`version = "0.0.0.2"`)
		if got := summary(h.apply(g)); got != "pipx_package.cow:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := pipxBuilt(h, venv); got != want {
			t.Fatalf("adopted: built for %s, not %s", got, want)
		}
		h.sh("rm /home/tend-tester/.local/bin/pycowsay")
		pipxDrift(h, h.plan(g), "pipx_package.cow", "problems", []string{"/home/tend-tester/.local/bin/pycowsay is missing"})
		h.apply(g)
		if got := pipxBuilt(h, venv); got != want {
			t.Fatalf("repaired: built for %s, not %s", got, want)
		}
	})
}

// A reinstall keeps the version and the source pipx recorded when the spec
// sets neither. When that can no longer be installed, the application
// stays as it was, and the error says which attribute to set.
func TestPipxPackageKeptUnavailable(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		pipxWheels(h)
		const links = "/var/tmp/tend-pipx-kept"
		h.fixture("mkdir -p "+links+" && cp "+pipxWheelPath("tend-pipx-test", "1.0")+" "+links+"/ && chmod -R a+rX "+links, "rm -rf "+links)
		pipxConf(h, "find-links = "+links, `find-links = ["`+links+`"]`)
		venv := pipxVenvOf(h, h.home("tend-tester"), "tend-pipx-test")
		cfg := func(extra string) *graph.Graph {
			return pipxGraph(h, `
pipx_package "t" {
  name = "tend-pipx-test"
  user = "tend-tester"
  `+extra+`
}`)
		}
		fails := func(g *graph.Graph, want string) {
			t.Helper()
			inode := pipxInode(h, venv+"/pyvenv.cfg")
			for range 2 {
				if err := pipxApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("err = %v, want %s", err, want)
				}
			}
			if pipxInode(h, venv+"/pyvenv.cfg") != inode {
				t.Fatal("not put back as it was")
			}
		}

		// The release it runs has gone from the index.
		h.apply(cfg(""))
		if got := pipxRecorded(h, venv); got != "tend-pipx-test 1.0" {
			t.Fatalf("recorded: %q", got)
		}
		h.sh("rm " + links + "/* && cp " + pipxWheelPath("tend-pipx-test", "2.0") + " " + links + "/ && chmod a+r " + links + "/*")
		h.sh("ln -sfn /nonexistent " + quote(venv+"/bin/python"))
		fails(cfg(""), "a reinstall keeps the version installed, 1.0: set version to install another")
		h.apply(cfg(`version = "2.0"`))
		if got := h.as("tend-tester", "~/.local/bin/tend-pipx-test"); got != "tend-pipx-test 2.0\n" {
			t.Fatalf("tend-pipx-test: %q", got)
		}
		h.apply(h.graph(""))

		// The wheel a person installed it from has gone.
		h.fixture("cp "+pipxWheelPath("tend-pipx-test", "1.0")+" /var/tmp/ && "+pipxBy(h, "tend-tester", "install /var/tmp/tend_pipx_test-1.0-py3-none-any.whl"),
			"rm -f /var/tmp/tend_pipx_test-1.0-py3-none-any.whl")
		if got := summary(h.apply(cfg(""))); got != "pipx_package.t:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.sh("rm /var/tmp/tend_pipx_test-1.0-py3-none-any.whl")
		fails(cfg("include_deps = true"), "a reinstall keeps the source pipx recorded, "+pipxRecordedPath(h, "/var/tmp/tend_pipx_test-1.0-py3-none-any.whl")+": set source to install from another")
		h.apply(cfg("include_deps = true\n  " + `source = "` + pipxWheelPath("tend-pipx-test", "2.0") + `"`))
		if got := h.as("tend-tester", "~/.local/bin/tend-pipx-test"); got != "tend-pipx-test 2.0\n" {
			t.Fatalf("tend-pipx-test: %q", got)
		}
	})
}

// A person's own links to commands in the environment, which pipx did not
// make, survive a reinstall, as long as what they lead to does.
func TestPipxPackageKeepsOwnLinks(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		s := mainScope(h)
		pipxWheels(h)
		pipxOptHome(h)
		cfg := func(deps bool, inject string) *graph.Graph {
			return pipxGraph(h, `
pipx_package "d" {
  name         = "tend-pipx-dep"
  source       = "`+pipxWheelPath("tend-pipx-dep", "1.0")+`"
  include_deps = `+strconv.FormatBool(deps)+`
  inject       = [`+inject+`]`+s.attr()+`
}`)
		}
		h.apply(cfg(false, `"typing-extensions"`))
		bin := pipxVenv(s, "tend-pipx-dep") + "/bin/"
		// A dependency's command under its own name, and under another; one
		// to a file the reinstall does not bring back.
		h.fixture("touch "+quote(bin+"tend-byhand")+" && ln -s "+quote(bin+"pycowsay")+" "+s.bin+"/pycowsay && ln -s "+quote(bin+"pycowsay")+" "+s.bin+"/tend-cow && ln -s "+quote(bin+"tend-byhand")+" "+s.bin+"/tend-byhand",
			"rm -f "+s.bin+"/pycowsay "+s.bin+"/tend-cow "+s.bin+"/tend-byhand")
		if p := h.plan(cfg(false, `"typing-extensions"`)); !p.Empty() || p.HasDrift() {
			t.Fatalf("links by hand: %s", summary(p))
		}
		links := func() string {
			t.Helper()
			return h.sh("for l in pycowsay tend-cow tend-byhand; do readlink " + s.bin + "/$l || echo none; done")
		}

		// Dropping an injected package reinstalls it.
		logs, err := pipxApplyLogs(h, cfg(false, ""))
		if err != nil {
			t.Fatal(err)
		}
		if got := links(); got != bin+"pycowsay\n"+bin+"pycowsay\nnone\n" {
			t.Fatalf("after a reinstall: %q, logs %q", got, logs)
		}
		if got := s.run(s.bin + "/tend-cow moo"); !strings.Contains(got, "moo") {
			t.Fatalf("tend-cow: %q", got)
		}
		if want := "not linking " + s.bin + "/tend-byhand again: " + bin + "tend-byhand is gone"; !slices.Contains(logs, want) {
			t.Fatalf("logs %q, want %q", logs, want)
		}
		pipxLabels(h, s.bin+"/pycowsay", s.bin+"/tend-cow")

		// With include_deps pycowsay is pipx's link, and goes without it.
		h.apply(cfg(true, ""))
		h.apply(cfg(false, ""))
		if got := links(); got != "none\n"+bin+"pycowsay\nnone\n" {
			t.Fatalf("after include_deps: %q", got)
		}
	})
}

// An attribute the lifecycle ignores keeps what was done to it by hand
// when a reinstall, or an inject, is for another one.
func TestPipxPackageIgnored(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		pipxWheels(h)
		cfg := func(name, ignore, attrs string) *graph.Graph {
			return pipxGraph(h, `
pipx_package "t" {
  name = "`+name+`"
  user = "tend-tester"
  `+attrs+`

  lifecycle {
    ignore_changes = ["`+ignore+`"]
  }
}`)
		}
		// byHand applies before, runs a command, whose change the plan
		// ignores, then applies after, an update.
		byHand := func(before *graph.Graph, cmd string, after *graph.Graph) {
			t.Helper()
			h.apply(before)
			h.sh(cmd)
			if p := h.plan(before); !p.Empty() || p.HasDrift() {
				t.Fatalf("not ignored: %s %+v", summary(p), p.Drift)
			}
			if got := summary(h.apply(after)); got != "pipx_package.t:update" {
				t.Fatalf("got %s", got)
			}
		}
		recorded := func(venv, want string, deps bool) {
			t.Helper()
			if got := pipxRecorded(h, venv); got != want || pipxIncludesDeps(h, venv) != deps {
				t.Fatalf("recorded: %q, include_deps %v; want %q, %v", got, pipxIncludesDeps(h, venv), want, deps)
			}
		}
		script := h.home("tend-tester") + "/.local/bin/pycowsay"
		cow := pipxVenvOf(h, h.home("tend-tester"), "pycowsay")
		dep := pipxVenvOf(h, h.home("tend-tester"), "tend-pipx-dep")
		test := pipxVenvOf(h, h.home("tend-tester"), "tend-pipx-test")

		// The version: include_deps reinstalls at the one by hand, and
		// injecting leaves it. Changed in the config, it is installed.
		byHand(cfg("pycowsay", "version", `version = "0.0.0.1"`),
			pipxBy(h, "tend-tester", "install --force pycowsay==0.0.0.2"),
			cfg("pycowsay", "version", `version = "0.0.0.1"`+"\n  include_deps = true"))
		recorded(cow, "pycowsay==0.0.0.2 0.0.0.2", true)
		h.apply(cfg("pycowsay", "version", `version = "0.0.0.1"`+"\n  include_deps = true\n  "+`inject = ["six"]`))
		recorded(cow, "pycowsay==0.0.0.2 0.0.0.2 six", true)
		h.apply(cfg("pycowsay", "version", `version = "0.0.0.1.0"`+"\n  "+`inject = ["six"]`))
		recorded(cow, "pycowsay==0.0.0.1.0 0.0.0.1 six", false)

		// What is injected: a new version keeps it.
		byHand(cfg("pycowsay", "inject", `version = "0.0.0.1"`+"\n  "+`inject = ["six"]`),
			pipxBy(h, "tend-tester", "inject pycowsay typing-extensions"),
			cfg("pycowsay", "inject", `version = "0.0.0.2"`+"\n  "+`inject = ["six"]`))
		recorded(cow, "pycowsay==0.0.0.2 0.0.0.2 six typing-extensions", false)

		// A script a person put at the command: a new version leaves it.
		byHand(cfg("pycowsay", "problems", `version = "0.0.0.2"`+"\n  "+`inject = ["six", "typing-extensions"]`),
			"rm "+script+` && printf '#!/bin/sh\necho mine\n' > `+script,
			cfg("pycowsay", "problems", `version = "0.0.0.1"`+"\n  "+`inject = ["six", "typing-extensions"]`))
		recorded(cow, "pycowsay==0.0.0.1 0.0.0.1 six typing-extensions", false)
		if got := h.sh("cat " + script); !strings.Contains(got, "echo mine") {
			t.Fatalf("the script: %q", got)
		}
		h.sh("rm " + script)
		h.apply(h.graph(""))

		// The source: another wheel, and the version it holds.
		one, two := pipxWheelPath("tend-pipx-test", "1.0"), pipxWheelPath("tend-pipx-test", "2.0")
		byHand(cfg("tend-pipx-test", "source", `source = "`+one+`"`),
			pipxBy(h, "tend-tester", "install --force "+two),
			cfg("tend-pipx-test", "source", `source = "`+one+`"`+"\n  include_deps = true"))
		recorded(test, pipxRecordedPath(h, two)+" 2.0", true)
		h.apply(h.graph(""))

		// Its dependencies' commands: another source keeps them linked.
		wheel := pipxWheelPath("tend-pipx-dep", "1.0")
		other := "/var/tmp/tend-pipx-other"
		h.fixture("mkdir -p "+other+" && cp "+wheel+" "+other+"/ && chmod -R a+rX "+other, "rm -rf "+other)
		moved := strings.Replace(wheel, pipxWheelDir, other, 1)
		byHand(cfg("tend-pipx-dep", "include_deps", `source = "`+wheel+`"`),
			pipxBy(h, "tend-tester", "install --force --include-deps "+wheel),
			cfg("tend-pipx-dep", "include_deps", `source = "`+moved+`"`))
		recorded(dep, pipxRecordedPath(h, moved)+" 1.0", true)
		if got := h.sh("readlink " + script); got != dep+"/bin/pycowsay\n" {
			t.Fatalf("dependency's command: %q", got)
		}
	})
}

// An ignored python keeps the one the application was put on by hand when
// a new version reinstalls it.
func TestPipxPackageIgnoredPython(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		other, spec := "python3.12", "python3"
		switch {
		case pipxEL(h, "8", "9"):
			other, spec = "python3.11", "python3.12"
		case pipxEL(h, "10"):
			other = "python3.14"
		}
		// Undone: TestUvToolEveryUser needs a host without python3.11.
		h.fixture("dnf install -y -q "+other+" >/dev/null", "dnf remove -y -q "+other+" >/dev/null")
		cfg := func(version string) *graph.Graph {
			return pipxCow(h, `user = "tend-tester"
  python  = "`+spec+`"
  version = "`+version+`"
  lifecycle {
    ignore_changes = ["python"]
  }`)
		}
		h.apply(cfg("0.0.0.1"))
		venv := pipxVenvOf(h, h.home("tend-tester"), "pycowsay")
		h.sh(pipxBy(h, "tend-tester", "reinstall --python "+other+" pycowsay"))
		want := pipxBuilt(h, venv)
		if "python"+want != other {
			t.Fatalf("fixture built for %s, not %s", want, other)
		}
		if p := h.plan(cfg("0.0.0.1")); !p.Empty() || p.HasDrift() {
			t.Fatalf("not ignored: %s %+v", summary(p), p.Drift)
		}
		h.apply(cfg("0.0.0.2"))
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2" || pipxBuilt(h, venv) != want {
			t.Fatalf("recorded: %q, built for %s, want %s", got, pipxBuilt(h, venv), want)
		}
	})
}

// TestPipxPackageIgnoredPythonChangedSince: an earlier resource of the apply
// puts another Python at the ignored python. The application stays on its
// own, both when a package is injected and when a new version reinstalls it, and
// so it does at the next apply, since the config still names the same python. A
// reinstall does without that python, once it is gone.
func TestPipxPackageIgnoredPythonChangedSince(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tend-tester")
		first, other := "python3", "python3.12"
		switch {
		case pipxEL(h, "8", "9"):
			first, other = "python3.12", "python3.11"
		case pipxEL(h, "10"):
			other = "python3.14"
		}
		// Undone: TestUvToolEveryUser needs a host without python3.11.
		h.fixture("dnf install -y -q "+other+" >/dev/null", "dnf remove -y -q "+other+" >/dev/null")
		const python, changed = "/opt/tend-pipx-python", "/opt/tend-pipx-changed"
		leadTo := func(to string) string {
			return "printf '#!/bin/sh\\nexec /usr/bin/" + to + " \"$@\"\\n' > " + python + " && chmod 755 " + python
		}
		h.fixture("true", "rm -f "+python+" "+changed)
		venv := pipxVenvOf(h, h.home("tend-tester"), "pycowsay")
		for _, tc := range []struct{ attrs, recorded string }{
			{`version = "0.0.0.1"` + "\n  " + `inject = ["six"]`, "pycowsay==0.0.0.1 0.0.0.1 six"},
			{`version = "0.0.0.2"`, "pycowsay==0.0.0.2 0.0.0.2"},
		} {
			cfg := func(before, after, attrs string) *graph.Graph {
				return pipxGraph(h, before+`
pipx_package "cow" {
  name       = "pycowsay"
  user       = "tend-tester"
  python     = "`+python+`"
  depends_on = [`+after+`]
  `+attrs+`
  lifecycle {
    ignore_changes = ["python"]
  }
}`)
			}
			h.sh("rm -f " + changed + " && " + leadTo(first))
			h.apply(cfg("", "", `version = "0.0.0.1"`))
			built, inode := pipxBuilt(h, venv), pipxInode(h, venv)
			h.apply(cfg(lateExec(leadTo(other)+" && touch "+changed, changed), "exec.late", tc.attrs))
			if got := pipxRecorded(h, venv); got != tc.recorded || pipxBuilt(h, venv) != built {
				t.Errorf("recorded: %q, want %q; built for %s, was %s", got, tc.recorded, pipxBuilt(h, venv), built)
			}
			if strings.Contains(tc.attrs, "inject") && pipxInode(h, venv) != inode {
				t.Error("reinstalled to inject a package")
			}
			h.sh("rm " + python)
			h.apply(cfg("", "", tc.attrs+"\n  include_deps = true"))
			if got := pipxRecorded(h, venv); got != tc.recorded || pipxBuilt(h, venv) != built {
				t.Errorf("without the ignored python: recorded: %q, want %q; built for %s, was %s", got, tc.recorded, pipxBuilt(h, venv), built)
			}
			h.apply(h.graph(""))
		}
	})
}
