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

// pipxPath is where pipx is on the agent's PATH, "" when it is not.
func pipxPath(h *host) string {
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
	if h.root("command -v su").Run() != nil {
		h.install("util-linux") // the fedora image has only util-linux-core
	}
	return "su -l -s /bin/sh " + user + " -c " + quote("PIPX_USE_EMOJI=0 "+pipx+" "+args)
}

// Hiding pipx from the agent's PATH, and putting it back.
const (
	pipxHide   = `for d in /usr/local/bin /usr/bin; do if [ -e $d/pipx ] || [ -L $d/pipx ]; then mv $d/pipx $d/pipx.tend-hidden; fi; done`
	pipxUnhide = `for d in /usr/local/bin /usr/bin; do if [ -e $d/pipx.tend-hidden ] || [ -L $d/pipx.tend-hidden ]; then mv $d/pipx.tend-hidden $d/pipx; fi; done`
)

// pipxVenvOf is the environment of the application name in the pipx home
// of the user whose home is home ("" for every user): pipx 1.0's
// ~/.local/pipx when it exists, else ~/.local/share/pipx.
func pipxVenvOf(h *host, home, name string) string {
	h.t.Helper()
	if home == "" {
		return "/opt/pipx/venvs/" + name
	}
	if h.root("test -d "+home+"/.local/pipx").Run() == nil {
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
	if err := json.Unmarshal([]byte(h.sh("cat "+venv+"/pipx_metadata.json")), &m); err != nil {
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
	if err := json.Unmarshal([]byte(h.sh("cat "+venv+"/pipx_metadata.json")), &m); err != nil {
		h.t.Fatal(err)
	}
	return m.Main.IncludeDeps
}

// pipxSix is the version of six installed in venv.
func pipxSix(h *host, venv string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh(venv + `/bin/python -c 'import six; print(six.__version__)'`))
}

// pipxBuilt is the Python version venv's pyvenv.cfg says it was built for,
// as major.minor.
func pipxBuilt(h *host, venv string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh(`sed -n 's/^version *= *\([0-9]*\.[0-9]*\).*/\1/p' ` + venv + "/pyvenv.cfg"))
}

// pipxInode is the inode of a file.
func pipxInode(h *host, path string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("stat -c %i " + path))
}

// pipxPresent reports whether anything is at path, a dangling link
// included.
func pipxPresent(h *host, path string) bool {
	return h.root("test -e "+path+" || test -L "+path).Run() == nil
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
	return h.graph(`
pipx_package "cow" {
  name = "pycowsay"
  ` + extra + `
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

// pipxOptHome registers the removal of /opt/pipx, which pipx makes for
// every user and keeps, when it is not there yet.
func pipxOptHome(h *host) {
	h.t.Helper()
	if !h.exists("/opt/pipx") {
		h.fixture("true", "rm -rf /opt/pipx")
	}
}

func TestPipxPackageLifecycle(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		const bin = "/home/tester/.local/bin"
		cfg := func(extra string) *graph.Graph { return pipxCow(h, `user = "tester"`+"\n  "+extra) }

		if got := summary(h.apply(cfg(`version = "0.0.0.1"`))); got != "pipx_package.cow:create" {
			t.Fatalf("got %s", got)
		}
		venv := pipxVenvOf(h, "/home/tester", "pycowsay")
		if got := h.as("tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
			t.Fatalf("pycowsay: %q", got)
		}
		if got := h.sh("readlink " + bin + "/pycowsay; stat -c %U " + venv); got != venv+"/bin/pycowsay\ntester\n" {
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
		h.sh(pipxBy(h, "tester", "install --force pycowsay==0.0.0.1"))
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
		h.sh(pipxBy(h, "tester", "inject pycowsay typing-extensions"))
		pipxDrift(h, h.plan(cfg(inject)), "pipx_package.cow", "inject", []string{"six", "typing-extensions"})
		h.apply(cfg(inject))
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2 six" {
			t.Fatalf("recorded: %q", got)
		}
		if got := h.as("tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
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
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		cfg := pipxCow(h, `user = "tester"`+"\n  "+`version = "0.0.0.2.0"`)
		if got := summary(h.apply(cfg)); got != "pipx_package.cow:create" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, pipxVenvOf(h, "/home/tester", "pycowsay")); got != "pycowsay==0.0.0.2.0 0.0.0.2" {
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
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		pipxOptHome(h)
		const venv = "/opt/pipx/venvs/pycowsay"
		if got := summary(h.apply(pipxCow(h, ""))); got != "pipx_package.cow:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("readlink /usr/local/bin/pycowsay; stat -c %U " + venv); got != venv+"/bin/pycowsay\nroot\n" {
			t.Fatalf("link and owner: %q", got)
		}
		if got := h.as("tester", "/usr/local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
			t.Fatalf("pycowsay as tester: %q", got)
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

func TestPipxPackageAdoptedIsRestored(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		cfg := func(extra string) *graph.Graph { return pipxCow(h, `user = "tester"`+"\n  "+extra) }
		// tester's home goes with the user, and what pipx put there with it.
		h.fixture(pipxBy(h, "tester", "install pycowsay==0.0.0.1")+" && "+pipxBy(h, "tester", "inject pycowsay typing-extensions"), "")
		venv := pipxVenvOf(h, "/home/tester", "pycowsay")

		// Another version and other injected packages: adopted and
		// converged; removal puts back what pipx had recorded.
		if got := summary(h.apply(cfg(`version = "0.0.0.2"` + "\n  " + `inject = ["six"]`))); got != "pipx_package.cow:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2 six" {
			t.Fatalf("recorded: %q", got)
		}
		if got := summary(h.apply(h.graph(""))); got != "pipx_package.cow:delete" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.1 0.0.0.1 typing-extensions" {
			t.Fatalf("not restored: %q", got)
		}
		if got := h.as("tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
			t.Fatalf("pycowsay: %q", got)
		}

		// A config as pipx recorded it: adopting and removing change
		// nothing.
		inode := pipxInode(h, venv+"/pyvenv.cfg")
		if got := summary(h.apply(cfg(`version = "0.0.0.1"` + "\n  " + `inject = ["typing_extensions"]`))); got != "pipx_package.cow:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if pipxInode(h, venv+"/pyvenv.cfg") != inode || pipxRecorded(h, venv) != "pycowsay==0.0.0.1 0.0.0.1 typing-extensions" {
			t.Fatalf("changed: %q", pipxRecorded(h, venv))
		}

		// Unpinned, as pipx recorded it, and a package to inject: removal
		// drops it and keeps the version.
		h.sh(pipxBy(h, "tester", "uninstall pycowsay") + " && " + pipxBy(h, "tester", "install pycowsay"))
		version := strings.Fields(pipxRecorded(h, venv))[1]
		if got := summary(h.apply(cfg(`inject = ["six"]`))); got != "pipx_package.cow:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay "+version+" six" {
			t.Fatalf("recorded: %q", got)
		}
		h.apply(h.graph(""))
		if got := pipxRecorded(h, venv); got != "pycowsay "+version {
			t.Fatalf("not restored: %q", got)
		}
	})
}

func TestPipxPackageSourceAndDeps(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		pipxWheels(h)
		pipxOptHome(h)
		const venvs = "/opt/pipx/venvs/"
		wheel := func(name, version string) string {
			return pipxWheelDir + "/" + strings.ReplaceAll(name, "-", "_") + "-" + version + "-py3-none-any.whl"
		}
		test := func(name, source, version string) *graph.Graph {
			return h.graph(`
pipx_package "t" {
  name    = "` + name + `"
  source  = "` + source + `"
  version = "` + version + `"
}`)
		}

		// A wheel and its version, then another.
		if got := summary(h.apply(test("tend-pipx-test", wheel("tend-pipx-test", "1.0"), "1.0"))); got != "pipx_package.t:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("/usr/local/bin/tend-pipx-test"); got != "tend-pipx-test 1.0\n" {
			t.Fatalf("1.0: %q", got)
		}
		p := h.apply(test("tend-pipx-test", wheel("tend-pipx-test", "2.0"), "2.0"))
		if _, ok := pipxDiff(p.Changes[0].Diff, "source"); summary(p) != "pipx_package.t:update" || !ok {
			t.Fatalf("got %s %+v", summary(p), p.Changes[0].Diff)
		}
		if got := h.sh("/usr/local/bin/tend-pipx-test"); got != "tend-pipx-test 2.0\n" {
			t.Fatalf("2.0: %q", got)
		}
		h.apply(h.graph(""))
		if pipxPresent(h, venvs+"tend-pipx-test") || pipxPresent(h, "/usr/local/bin/tend-pipx-test") {
			t.Fatal("tend-pipx-test is left")
		}

		// The commands of its dependencies, with include_deps; without, it
		// has none, and pipx refuses it: what was there stays.
		meta := func(deps bool) *graph.Graph {
			return h.graph(`
pipx_package "m" {
  name         = "tend-pipx-meta"
  source       = "` + wheel("tend-pipx-meta", "1.0") + `"
  include_deps = ` + strconv.FormatBool(deps) + `
}`)
		}
		h.apply(meta(true))
		if got := h.sh("readlink /usr/local/bin/pycowsay"); got != venvs+"tend-pipx-meta/bin/pycowsay\n" {
			t.Fatalf("dependency's command: %q", got)
		}
		if err := pipxApplyErr(h, meta(false)); err == nil {
			t.Fatal("no commands, and no error")
		}
		if got := h.sh("readlink /usr/local/bin/pycowsay"); got != venvs+"tend-pipx-meta/bin/pycowsay\n" {
			t.Fatalf("not put back: %q", got)
		}
		h.apply(h.graph(""))
		if pipxPresent(h, venvs+"tend-pipx-meta") || pipxPresent(h, "/usr/local/bin/pycowsay") {
			t.Fatal("tend-pipx-meta is left")
		}

		// A failed create leaves nothing: a source holding another package,
		// a version the source does not have, and a dependency's command
		// another application holds.
		pipxFails(h, test("other", wheel("tend-pipx-test", "1.0"), "1.0"), "pipx_package.t",
			"source "+wheel("tend-pipx-test", "1.0")+" holds package tend-pipx-test, not other")
		pipxFails(h, test("tend-pipx-test", wheel("tend-pipx-test", "1.0"), "2.0"), "pipx_package.t",
			wheel("tend-pipx-test", "1.0")+" installed version 1.0, not 2.0")
		for _, p := range []string{venvs + "other", venvs + "tend-pipx-test", "/usr/local/bin/tend-pipx-test"} {
			if pipxPresent(h, p) {
				t.Fatalf("%s is left", p)
			}
		}
		h.apply(pipxCow(h, ""))
		pipxFails(h, h.graph(`
pipx_package "cow" {
  name = "pycowsay"
}
pipx_package "m" {
  name         = "tend-pipx-meta"
  source       = "`+wheel("tend-pipx-meta", "1.0")+`"
  include_deps = true
}`), "pipx_package.m", "/usr/local/bin/pycowsay is not tend-pipx-meta's command: remove what is there, or the application that provides it")
		if pipxPresent(h, venvs+"tend-pipx-meta") {
			t.Fatal("tend-pipx-meta is left")
		}
		if got := h.sh("readlink /usr/local/bin/pycowsay"); got != venvs+"pycowsay/bin/pycowsay\n" {
			t.Fatalf("pycowsay's command: %q", got)
		}
	})
}

func TestPipxPackageRepairs(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		cfg := func(version string) *graph.Graph {
			return pipxCow(h, `user = "tester"`+"\n  "+`version = "`+version+`"`+"\n  "+`inject = ["six"]`)
		}
		h.apply(cfg("0.0.0.2"))
		venv := pipxVenvOf(h, "/home/tester", "pycowsay")
		built := pipxBuilt(h, venv)
		works := func() {
			t.Helper()
			if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2 six" {
				t.Fatalf("recorded: %q", got)
			}
			if got := h.as("tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
				t.Fatalf("pycowsay: %q", got)
			}
			if pipxBuilt(h, venv) != built {
				t.Fatalf("built for %s", pipxBuilt(h, venv))
			}
		}

		// Built for another Python than it runs.
		h.sh(`sed -i 's/^version *=.*/version = 3.1.0/' ` + venv + "/pyvenv.cfg")
		pipxDrift(h, h.plan(cfg("0.0.0.2")), "pipx_package.cow", "problems", []string{"built for Python 3.1, runs " + built})
		h.apply(cfg("0.0.0.2"))
		works()

		// Its Python gone.
		h.sh("ln -sfn /nonexistent " + venv + "/bin/python")
		pipxDrift(h, h.plan(cfg("0.0.0.2")), "pipx_package.cow", "problems", []string{"its Python is gone: bin/python is a broken link"})
		h.apply(cfg("0.0.0.2"))
		works()

		// pipx's metadata gone, as an interrupted install leaves it.
		h.sh("rm " + venv + "/pipx_metadata.json")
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

		h.apply(h.graph(""))
		if pipxPresent(h, venv) {
			t.Fatal("pycowsay is left")
		}
	})
}

func TestPipxPackagePython(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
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
		h.install(other)
		version := func(python string) string {
			t.Helper()
			return strings.TrimSpace(h.sh(python + ` -c 'import sys; print("%d.%d" % sys.version_info[:2])'`))
		}
		cfg := func(python string) *graph.Graph {
			if python != "" {
				python = `python = "` + python + `"`
			}
			return pipxCow(h, `user = "tester"`+"\n  "+python)
		}

		if got := summary(h.apply(cfg(other))); got != "pipx_package.cow:create" {
			t.Fatalf("got %s", got)
		}
		venv := pipxVenvOf(h, "/home/tester", "pycowsay")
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
		// The tool of each family in depends_on: the other family's adds
		// nothing. EL10's pipx is EPEL's.
		g := h.graph(`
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

func TestPipxPackageErrors(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		pipxOptHome(h)

		// A user without a home directory, and none at all.
		h.fixture("useradd -M tend-nohome", "userdel tend-nohome")
		pipxFails(h, pipxCow(h, `user = "tend-nohome"`), "pipx_package.cow",
			"home directory /home/tend-nohome of tend-nohome does not exist: create it first, with a directory resource in depends_on")
		pipxFails(h, pipxCow(h, `user = "tend-nobody"`), "pipx_package.cow", "user tend-nobody does not exist")

		// A package without commands: pipx's error, and nothing left.
		pipxFails(h, h.graph(`
pipx_package "six" {
  name = "six"
}`), "pipx_package.six", "No apps associated with package six")
		if pipxPresent(h, "/opt/pipx/venvs/six") {
			t.Fatal("six is left")
		}

		// pipx gone: removing what tend installed needs it, creating too.
		h.apply(pipxCow(h, ""))
		h.fixture(pipxHide, pipxUnhide)
		if err := pipxApplyErr(h, h.graph("")); err == nil || !strings.Contains(err.Error(),
			`pipx is needed to remove pipx_package "pycowsay": remove it before pipx (depends_on), or set lifecycle { on_remove = "forget" }`) {
			t.Fatalf("err = %v", err)
		}
		pipxFails(h, h.graph(`
pipx_package "cow" {
  name = "pycowsay"
}
pipx_package "black" {
  name = "black"
}`), "pipx_package.black", "pipx is not installed: install it first, with an apt_package or dnf_package in depends_on")
		h.sh(pipxUnhide)
		h.apply(h.graph(""))
		if pipxPresent(h, "/opt/pipx/venvs/pycowsay") || pipxPresent(h, "/usr/local/bin/pycowsay") {
			t.Fatal("pycowsay is left")
		}
	})
}

// A package to inject that the application depends on already: pipx 1.7
// and later inject nothing and record nothing, and it counts as injected.
func TestPipxPackageInjectDependency(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		pipxWheels(h)
		pipxOptHome(h)
		const venv = "/opt/pipx/venvs/tend-pipx-dep"
		g := h.graph(`
pipx_package "d" {
  name   = "tend-pipx-dep"
  source = "` + pipxWheelPath("tend-pipx-dep", "1.0") + `"
  inject = ["six", "typing-extensions"]
}`)
		if got := summary(h.apply(g)); got != "pipx_package.d:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh(venv + `/bin/python -c 'import six, typing_extensions; print("ok")'`); got != "ok\n" {
			t.Fatalf("not installed: %q", got)
		}
		h.apply(h.graph(""))
		if pipxPresent(h, venv) {
			t.Fatal("tend-pipx-dep is left")
		}
	})
}

// A rebuild that fails, here as the index is out of reach, puts the
// environment back as it was: nothing is installed again (conventions
// 3.11).
func TestPipxPackageRebuildIndexDown(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		cfg := func(version string) *graph.Graph {
			return pipxCow(h, `user = "tester"`+"\n  "+`version = "`+version+`"`+"\n  "+`inject = ["six"]`)
		}
		h.apply(cfg("0.0.0.1"))
		venv := pipxVenvOf(h, "/home/tester", "pycowsay")
		inode := pipxInode(h, venv+"/pyvenv.cfg")
		// tester's pip.conf goes with tester's home.
		h.sh(`mkdir -p /home/tester/.config/pip && printf '[global]\nindex-url = http://127.0.0.1:9/simple\ntimeout = 2\nretries = 0\n' > /home/tester/.config/pip/pip.conf && chown -R tester: /home/tester/.config`)
		if err := pipxApplyErr(h, cfg("0.0.0.2")); err == nil {
			t.Fatal("installed with the index out of reach")
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.1 0.0.0.1 six" || pipxInode(h, venv+"/pyvenv.cfg") != inode {
			t.Fatalf("not put back as it was: %q", got)
		}
		if got := h.as("tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
			t.Fatalf("pycowsay: %q", got)
		}
		if got := summary(h.plan(cfg("0.0.0.2"))); got != "pipx_package.cow:update" {
			t.Fatalf("next plan: %s", got)
		}
		h.sh("rm /home/tester/.config/pip/pip.conf")
		h.apply(cfg("0.0.0.2"))
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.2 0.0.0.2 six" {
			t.Fatalf("recorded: %q", got)
		}
		h.apply(h.graph(""))
	})
}

// Removing an adopted application whose original cannot be installed
// again (here its wheel is gone) fails and leaves the application tend
// installed; once the original can be installed, removal restores it.
func TestPipxPackageAdoptedRestoreFails(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		pipxWheels(h)
		const orig = "/var/tmp/tend-pipx-orig"
		origWheel := orig + "/tend_pipx_test-1.0-py3-none-any.whl"
		h.fixture("mkdir -p "+orig+" && cp "+pipxWheelPath("tend-pipx-test", "1.0")+" "+orig+"/ && chmod -R a+rX "+orig, "rm -rf "+orig)
		h.fixture(pipxBy(h, "tester", "install "+origWheel), "")
		venv := pipxVenvOf(h, "/home/tester", "tend-pipx-test")
		g := h.graph(`
pipx_package "t" {
  name    = "tend-pipx-test"
  user    = "tester"
  source  = "` + pipxWheelPath("tend-pipx-test", "2.0") + `"
  version = "2.0"
}`)
		if got := summary(h.apply(g)); got != "pipx_package.t:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.sh("mv " + origWheel + " " + origWheel + ".away")
		err := pipxApplyErr(h, h.graph(""))
		if err == nil || !strings.Contains(err.Error(), "cannot restore tend-pipx-test: ") ||
			!strings.HasSuffix(err.Error(), `; set lifecycle { on_remove = "forget" } to remove the resource without restoring it`) {
			t.Fatalf("err = %v", err)
		}
		if got := h.as("tester", "~/.local/bin/tend-pipx-test"); got != "tend-pipx-test 2.0\n" {
			t.Fatalf("after the failed removal: %q", got)
		}
		h.sh("mv " + origWheel + ".away " + origWheel)
		if got := summary(h.apply(h.graph(""))); got != "pipx_package.t:delete" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, venv); got != origWheel+" 1.0" {
			t.Fatalf("not restored: %q", got)
		}
		if got := h.as("tester", "~/.local/bin/tend-pipx-test"); got != "tend-pipx-test 1.0\n" {
			t.Fatalf("restored: %q", got)
		}
		if got := h.sh("ls -A /var/lib/tend/backups"); got != "" {
			t.Fatalf("backup left behind: %q", got)
		}
	})
}

// An adopted application pipx installed with pip arguments, here another
// place to find it: removal reinstalls it with them, as pipx recorded it.
func TestPipxPackageAdoptedPipArgs(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		pipxWheels(h)
		h.fixture(pipxBy(h, "tester", "install --pip-args='--find-links "+pipxWheelDir+"' tend-pipx-test==1.0"), "")
		venv := pipxVenvOf(h, "/home/tester", "tend-pipx-test")
		g := h.graph(`
pipx_package "t" {
  name    = "tend-pipx-test"
  user    = "tester"
  source  = "` + pipxWheelPath("tend-pipx-test", "2.0") + `"
  version = "2.0"
}`)
		if got := summary(h.apply(g)); got != "pipx_package.t:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		logs, err := pipxApplyLogs(h, h.graph(""))
		if err != nil {
			t.Fatalf("removal: %v, logs %q", err, logs)
		}
		if got := pipxRecorded(h, venv); got != "tend-pipx-test==1.0 1.0" {
			t.Fatalf("restored as %q", got)
		}
		if got := h.as("tester", "~/.local/bin/tend-pipx-test"); got != "tend-pipx-test 1.0\n" {
			t.Fatalf("restored: %q", got)
		}
		// As pipx recorded them: "--find-links /var/tmp/tend-pipx", or
		// another spelling of it.
		if !slices.ContainsFunc(logs, func(l string) bool {
			return strings.HasPrefix(l, "pipx install --python ") && strings.Contains(l, " --pip-args=") && strings.Contains(l, pipxWheelDir) && strings.HasSuffix(l, " tend-pipx-test==1.0")
		}) {
			t.Fatalf("logs: %q", logs)
		}
	})
}

// Removing an adopted application whose version tend never managed
// reinstalls the version installed, not the index's newest.
func TestPipxPackageAdoptedRestoreKeepsVersion(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		pipxWheels(h)
		const links = "/var/tmp/tend-pipx-links"
		h.fixture("mkdir -p "+links+" && cp "+pipxWheelPath("tend-pipx-test", "1.0")+" "+links+"/ && chmod -R a+rX "+links, "rm -rf "+links)
		// tester's pip.conf goes with tester's home.
		h.sh(`mkdir -p /home/tester/.config/pip && printf '[global]\nfind-links = ` + links + `\n' > /home/tester/.config/pip/pip.conf && chown -R tester: /home/tester/.config`)
		h.fixture(pipxBy(h, "tester", "install tend-pipx-test"), "")
		venv := pipxVenvOf(h, "/home/tester", "tend-pipx-test")
		if got := pipxRecorded(h, venv); got != "tend-pipx-test 1.0" {
			t.Fatalf("fixture: %q", got)
		}
		g := h.graph(`
pipx_package "t" {
  name   = "tend-pipx-test"
  user   = "tester"
  inject = ["six"]
}`)
		if got := summary(h.apply(g)); got != "pipx_package.t:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		// A newer release since.
		h.sh("cp " + pipxWheelPath("tend-pipx-test", "2.0") + " " + links + "/ && chmod a+r " + links + "/*")
		logs, err := pipxApplyLogs(h, h.graph(""))
		if err != nil {
			t.Fatal(err)
		}
		if got := pipxRecorded(h, venv); got != "tend-pipx-test 1.0" {
			t.Fatalf("restored as %q, logs %q", got, logs)
		}
		if !slices.ContainsFunc(logs, func(l string) bool {
			return strings.HasPrefix(l, "pipx install --python ") && strings.HasSuffix(l, " tend-pipx-test, held to tend-pipx-test==1.0")
		}) {
			t.Fatalf("logs: %q", logs)
		}
	})
}

// Credentials pipx recorded in a source, installed by hand, stay out of
// plans, state and logs: tend shows them as "****" and keeps pipx's record
// in a root-only backup, from which removal restores it.
func TestPipxPackageSourceCredentials(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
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
		g := h.graph(`
pipx_package "t" {
  name   = "tend-pipx-test"
  source = "` + clean + `"
}`)

		// Reinstalled by hand with a token: drift, shown without it.
		h.apply(g)
		h.sh(pipxBy(h, "", "install --force "+secret))
		p := h.plan(g)
		noSecret("the drift plan", p)
		pipxDrift(h, p, "pipx_package.t", "source", shown)
		h.apply(g)
		h.apply(h.graph(""))

		// Installed by hand with a token, then adopted.
		h.fixture(pipxBy(h, "", "install "+secret), pipxBy(h, "", "uninstall tend-pipx-test")+" || true")
		p = h.plan(g)
		noSecret("the adoption plan", p)
		if d, ok := pipxDiff(p.Changes[0].Diff, "source"); summary(p) != "pipx_package.t:create(adopt)" || !ok || d.Old != shown {
			t.Fatalf("adoption: %s %+v", summary(p), p.Changes[0].Diff)
		}
		h.apply(g)
		if got := h.sh("grep -c s3cret /var/lib/tend/state.json || true"); got != "0\n" {
			t.Fatalf("state holds the password")
		}
		// pipx's record, password and all, is a backup only root reads.
		sum := sha256.Sum256([]byte("pipx_package tend-pipx-test"))
		backup := fmt.Sprintf("/var/lib/tend/backups/%x-pipx_metadata.json", sum[:8])
		if got := h.sh("stat -c %a /var/lib/tend " + backup + "; grep -c s3cret " + backup); got != "700\n600\n1\n" {
			t.Fatalf("backup: %q", got)
		}
		logs, err := pipxApplyLogs(h, h.graph(""))
		if err != nil {
			t.Fatal(err)
		}
		noSecret("the removal's logs", logs)
		if !slices.ContainsFunc(logs, func(l string) bool {
			return strings.HasPrefix(l, "pipx install --python ") && strings.HasSuffix(l, " "+shown)
		}) {
			t.Fatalf("logs: %q", logs)
		}
		if got := pipxRecorded(h, "/opt/pipx/venvs/tend-pipx-test"); got != secret+" 1.0" {
			t.Fatalf("not restored: %q", got)
		}
	})
}

// Without include_deps, the commands of its dependencies are unlinked,
// though its environment still has them; removing an adopted application
// that had them links them again.
func TestPipxPackageDropIncludeDeps(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		pipxWheels(h)
		pipxOptHome(h)
		dep := pipxWheelPath("tend-pipx-dep", "1.0")
		cfg := func(user string, deps bool) *graph.Graph {
			if user != "" {
				user = "\n  user = \"" + user + "\""
			}
			return h.graph(`
pipx_package "d" {
  name         = "tend-pipx-dep"
  source       = "` + dep + `"
  include_deps = ` + strconv.FormatBool(deps) + user + `
}`)
		}
		h.apply(cfg("", true))
		if got := h.sh("readlink /usr/local/bin/pycowsay"); got != "/opt/pipx/venvs/tend-pipx-dep/bin/pycowsay\n" {
			t.Fatalf("dependency's command: %q", got)
		}
		h.apply(cfg("", false))
		if pipxPresent(h, "/usr/local/bin/pycowsay") {
			t.Fatal("dependency's command still linked")
		}
		if got := h.sh("/usr/local/bin/tend-pipx-dep"); got != "tend-pipx-dep 1.0\n" {
			t.Fatalf("tend-pipx-dep: %q", got)
		}
		h.apply(h.graph(""))

		h.fixture(pipxBy(h, "tester", "install --include-deps "+dep), "")
		venv := pipxVenvOf(h, "/home/tester", "tend-pipx-dep")
		if got := summary(h.apply(cfg("tester", false))); got != "pipx_package.d:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if pipxPresent(h, "/home/tester/.local/bin/pycowsay") {
			t.Fatal("dependency's command still linked")
		}
		h.apply(h.graph(""))
		if got := h.sh("readlink /home/tester/.local/bin/pycowsay"); got != venv+"/bin/pycowsay\n" {
			t.Fatalf("not linked again: %q", got)
		}
	})
}

// An adopted application pinned by hand, and upgraded by hand since (pipx
// then records the bare name), under a spec that leaves its version alone
// and injects six: removal drops six and keeps the upgrade.
func TestPipxPackageAdoptedUpgradedByHand(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		h.fixture(pipxBy(h, "tester", "install pycowsay==0.0.0.1"), "")
		venv := pipxVenvOf(h, "/home/tester", "pycowsay")
		g := pipxCow(h, `user = "tester"`+"\n  "+`inject = ["six"]`)
		if got := summary(h.apply(g)); got != "pipx_package.cow:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.sh(pipxBy(h, "tester", "upgrade pycowsay"))
		if got := pipxRecorded(h, venv); got != "pycowsay 0.0.0.2 six" {
			t.Fatalf("upgraded by hand: %q", got)
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("unpinned, upgraded by hand: %s %+v", summary(p), p.Drift)
		}
		logs, err := pipxApplyLogs(h, h.graph(""))
		if err != nil {
			t.Fatalf("removal: %v, logs %q", err, logs)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay 0.0.0.2" {
			t.Fatalf("restored as %q, logs %q", got, logs)
		}
		if got := h.as("tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") {
			t.Fatalf("pycowsay: %q", got)
		}
	})
}

// A reinstall of an adopted application keeps what the spec leaves to
// pipx as pipx recorded it: the version pinned by hand, a package injected
// at a version, the Python. Removal puts back what tend changed.
func TestPipxPackageAdoptedReinstallKeeps(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		h.fixture(pipxBy(h, "tester", "install pycowsay==0.0.0.1"), "")
		venv := pipxVenvOf(h, "/home/tester", "pycowsay")
		built := pipxBuilt(h, venv)

		// Pinned by hand, under a spec without a version that reinstalls it
		// for include_deps: it stays at 0.0.0.1, not the index's newest.
		if got := summary(h.apply(pipxCow(h, `user = "tester"`+"\n  "+`include_deps = true`))); got != "pipx_package.cow:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.1 0.0.0.1" || !pipxIncludesDeps(h, venv) || pipxBuilt(h, venv) != built {
			t.Fatalf("adopted: %q, built for %s", got, pipxBuilt(h, venv))
		}
		if logs, err := pipxApplyLogs(h, h.graph("")); err != nil {
			t.Fatalf("removal: %v, logs %q", err, logs)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.1 0.0.0.1" || pipxIncludesDeps(h, venv) {
			t.Fatalf("restored as %q, include_deps %v", got, pipxIncludesDeps(h, venv))
		}

		// six injected at a version by hand, a spec that injects six: the
		// reinstall keeps six 1.16.0, and removal restores pipx's record.
		h.sh(pipxBy(h, "tester", "inject pycowsay six==1.16.0"))
		g := pipxCow(h, `user = "tester"`+"\n  "+`version = "0.0.0.1"`+"\n  "+`inject = ["six"]`+"\n  "+`include_deps = true`)
		if got := summary(h.apply(g)); got != "pipx_package.cow:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := pipxSix(h, venv); got != "1.16.0" || !pipxIncludesDeps(h, venv) {
			t.Fatalf("adopted: six %s, include_deps %v", got, pipxIncludesDeps(h, venv))
		}
		if logs, err := pipxApplyLogs(h, h.graph("")); err != nil {
			t.Fatalf("removal: %v, logs %q", err, logs)
		}
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.1 0.0.0.1 six" || pipxIncludesDeps(h, venv) || pipxSix(h, venv) != "1.16.0" {
			t.Fatalf("restored as %q, include_deps %v, six %s", got, pipxIncludesDeps(h, venv), pipxSix(h, venv))
		}
		if got := h.as("tester", "~/.local/bin/pycowsay moo"); !strings.Contains(got, "moo") || pipxBuilt(h, venv) != built {
			t.Fatalf("pycowsay: %q, built for %s", got, pipxBuilt(h, venv))
		}
	})
}

// An adopted application installed with extras ("name[extra]"): a new
// version keeps them, and removal reinstalls the original version, though
// the index has a newer one by then.
func TestPipxPackageAdoptedExtras(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		pipxWheels(h)
		const links = "/var/tmp/tend-pipx-extras"
		h.fixture("mkdir -p "+links+" && cp "+pipxWheelPath("tend-pipx-test", "1.0")+" "+links+"/ && chmod -R a+rX "+links, "rm -rf "+links)
		// tester's pip.conf goes with tester's home.
		h.sh(`mkdir -p /home/tester/.config/pip && printf '[global]\nfind-links = ` + links + `\n' > /home/tester/.config/pip/pip.conf && chown -R tester: /home/tester/.config`)
		h.fixture(pipxBy(h, "tester", "install 'tend-pipx-test[x]'"), "")
		venv := pipxVenvOf(h, "/home/tester", "tend-pipx-test")
		if got := pipxRecorded(h, venv); got != "tend-pipx-test[x] 1.0" {
			t.Fatalf("fixture: %q", got)
		}
		h.sh("cp " + pipxWheelPath("tend-pipx-test", "2.0") + " " + links + "/ && chmod a+r " + links + "/*")
		g := h.graph(`
pipx_package "t" {
  name    = "tend-pipx-test"
  user    = "tester"
  version = "2.0"
}`)
		if got := summary(h.apply(g)); got != "pipx_package.t:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := pipxRecorded(h, venv); got != "tend-pipx-test[x]==2.0 2.0" {
			t.Fatalf("adopted: %q", got)
		}
		logs, err := pipxApplyLogs(h, h.graph(""))
		if err != nil {
			t.Fatalf("removal: %v, logs %q", err, logs)
		}
		if got := pipxRecorded(h, venv); got != "tend-pipx-test[x] 1.0" {
			t.Fatalf("restored as %q, logs %q", got, logs)
		}
		if got := h.as("tester", "~/.local/bin/tend-pipx-test"); got != "tend-pipx-test 1.0\n" {
			t.Fatalf("restored: %q", got)
		}
	})
}

// An adopted application on another Python than pipx's default, under a
// spec that does not set python: a new version and a repair keep its
// Python, and so does removal.
func TestPipxPackageKeepsPython(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		pipxTool(h)
		h.user("tester")
		other := "python3.12"
		switch {
		case pipxEL(h, "8", "9"):
			other = "python3.11"
		case pipxEL(h, "10"):
			other = "python3.14"
		}
		h.install(other)
		want := strings.TrimSpace(h.sh(other + ` -c 'import sys; print("%d.%d" % sys.version_info[:2])'`))
		h.fixture(pipxBy(h, "tester", "install --python "+other+" pycowsay==0.0.0.1"), "")
		venv := pipxVenvOf(h, "/home/tester", "pycowsay")
		if got := pipxBuilt(h, venv); got != want {
			t.Fatalf("fixture built for %s, not %s", got, want)
		}
		g := pipxCow(h, `user = "tester"`+"\n  "+`version = "0.0.0.2"`)
		if got := summary(h.apply(g)); got != "pipx_package.cow:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := pipxBuilt(h, venv); got != want {
			t.Fatalf("adopted: built for %s, not %s", got, want)
		}
		h.sh("rm /home/tester/.local/bin/pycowsay")
		pipxDrift(h, h.plan(g), "pipx_package.cow", "problems", []string{"/home/tester/.local/bin/pycowsay is missing"})
		h.apply(g)
		if got := pipxBuilt(h, venv); got != want {
			t.Fatalf("repaired: built for %s, not %s", got, want)
		}
		h.apply(h.graph(""))
		if got := pipxRecorded(h, venv); got != "pycowsay==0.0.0.1 0.0.0.1" || pipxBuilt(h, venv) != want {
			t.Fatalf("restored as %q, built for %s, not %s", got, pipxBuilt(h, venv), want)
		}
	})
}
