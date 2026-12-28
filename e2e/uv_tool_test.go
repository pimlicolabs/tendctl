package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// uvToolUv installs Astral's uv 0.14.0 as uv_tool's doc recommends: the
// release archive, unpacked outside /opt/uv, linked into /usr/local/bin.
const uvToolUv = `
download "uv" {
  url    = "https://github.com/astral-sh/uv/releases/download/0.14.0/uv-x86_64-unknown-linux-gnu.tar.gz"
  path   = "/var/cache/uv-0.14.0.tar.gz"
  sha256 = "5ef099434875a9c9178db4c6d058b829f9b0619aaf9258ee38dec848acc216b9"
}
archive "uv" {
  path             = "/opt/uv-bin"
  source           = download.uv.path
  sha256           = download.uv.sha256
  strip_components = 1
}
symlink "uv" {
  path       = "/usr/local/bin/uv"
  target     = "/opt/uv-bin/uv"
  depends_on = [archive.uv]
}
`

// uvGraph is config after uv, a config that installs it. On the Mac Homebrew's uv
// is there, and what depends on symlink.uv depends on nothing.
func uvGraph(h *host, uv, config string) *graph.Graph {
	h.t.Helper()
	if h.mac {
		return h.graph(strings.ReplaceAll(config, "symlink.uv", ""))
	}
	return h.graph(uv + config)
}

// uvProgram is where uv is once uvGraph's is applied.
func uvProgram(h *host) string {
	if h.mac {
		return "/opt/homebrew/bin/uv"
	}
	return "/usr/local/bin/uv"
}

// uvToolPrepare readies h for a test that installs tools: CA certificates
// (uvCertificates), a system Python (the ubuntu, debian and fedora images
// have none), and on a shared host
// the removal, once the test is done, of what uv keeps for every user and
// leaves at a tool's removal (its caches, Pythons and tools directory).
func uvToolPrepare(h *host) {
	h.t.Helper()
	if h.mac {
		h.macTool("uv", "uv")
		return
	}
	uvCertificates(h)
	if h.root("command -v python3").Run() != nil {
		h.install("python3")
	}
	h.fixture("true", "rm -rf /opt/uv /root/.cache/uv")
}

// uvToolHost readies h for a test of the user's tools: uvToolPrepare, the
// login user tend-tester, whose removal takes what uv kept in their home, and
// uv, applied.
func uvToolHost(h *host) {
	h.t.Helper()
	uvToolPrepare(h)
	h.user("tend-tester")
	h.as("tend-tester", "true") // installs su where it is missing
	h.apply(uvGraph(h, uvToolUv, ""))
}

// uvToolBy runs uv as the user, in a login shell, as a person would.
func uvToolBy(h *host, args string) {
	h.t.Helper()
	h.as("tend-tester", uvProgram(h)+" --no-progress "+args+" >/dev/null 2>&1")
}

// uvToolLine is the line uv tool list prints for the user's tool name, with
// extras, with and the interpreter, and with the version specifier when
// specifiers is set; "" when it lists none.
func uvToolLine(h *host, name string, specifiers bool) string {
	h.t.Helper()
	flags := " --show-with --show-extras --show-python"
	if specifiers {
		flags += " --show-version-specifiers"
	}
	return uvToolLineIn(h.as("tend-tester", uvProgram(h)+" tool list --no-cache"+flags+" 2>/dev/null"), name)
}

// uvToolLineIn is the line for the tool name in uv tool list's output.
func uvToolLineIn(out, name string) string {
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, name+" ") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// uvToolEveryUserLine is uvToolLine for every user's tools, run as root.
func uvToolEveryUserLine(h *host, name string) string {
	h.t.Helper()
	return uvToolLineIn(h.sh("cd /root && UV_TOOL_DIR=/opt/uv/tools UV_TOOL_BIN_DIR=/usr/local/bin /usr/local/bin/uv tool list --no-cache --show-with --show-extras --show-python 2>/dev/null"), name)
}

// uvToolPresent reports whether anything is at path, a dangling link
// included.
func uvToolPresent(h *host, path string) bool {
	return h.root("test -e "+path+" || test -L "+path).Run() == nil
}

// uvToolApplyErr plans and applies g, and returns the apply's error.
func uvToolApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// uvToolDiff is the diff of attr in diffs, as strings: a list's elements,
// or a string alone.
func uvToolDiff(diffs []engine.FieldDiff, attr string) (old, new []string, ok bool) {
	strs := func(v any) []string {
		switch v := v.(type) {
		case string:
			return []string{v}
		case []any:
			var out []string
			for _, e := range v {
				s, _ := e.(string)
				out = append(out, s)
			}
			return out
		}
		return nil
	}
	for _, d := range diffs {
		if d.Attr == attr {
			return strs(d.Old), strs(d.New), true
		}
	}
	return nil, nil, false
}

// uvToolDrift checks that p shows drift of the tool at address on attr,
// with now as its new value, and an update.
func uvToolDrift(t *testing.T, p *engine.Plan, address, attr string, now ...string) {
	t.Helper()
	if len(p.Drift) != 1 || p.Drift[0].Address != address || summary(p) != address+":update" {
		t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
	}
	if _, got, ok := uvToolDiff(p.Drift[0].Diff, attr); !ok || !slices.Equal(got, now) {
		t.Fatalf("drift of %s: %+v, want %q", attr, p.Drift[0].Diff, now)
	}
}

// uvToolPin is a version attribute, or nothing for "".
func uvToolPin(version string) string {
	if version == "" {
		return ""
	}
	return `version = "` + version + `"`
}

func TestUvToolLifecycle(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		local := h.home("tend-tester") + "/.local"
		env := local + "/share/uv/tools/pycowsay"
		cfg := func(version string) *graph.Graph {
			return uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  user       = "tend-tester"
  name       = "pycowsay"
  `+uvToolPin(version)+`
  with       = ["six==1.16.0"]
  depends_on = [symlink.uv]
}`)
		}
		if got := summary(h.apply(cfg("0.0.0.1"))); got != "uv_tool.cowsay:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.as("tend-tester", local+"/bin/pycowsay hi"); !strings.Contains(got, "< hi >") {
			t.Fatalf("the user runs pycowsay: %q", got)
		}
		// A login shell finds it on Linux. On a Mac no shell looks there by
		// itself.
		if !h.mac {
			if got := h.sh("su -l tend-tester -c 'command -v pycowsay'"); got != local+"/bin/pycowsay\n" {
				t.Fatalf("pycowsay in the user's login shell: %q", got)
			}
		}
		if got := h.sh("stat -c %U " + local + " " + local + "/bin " + local + "/bin/pycowsay " + env + " " + env + "/bin/pycowsay " + h.home("tend-tester") + "/.cache/uv | sort -u"); got != "tend-tester\n" {
			t.Fatalf("owners: %q", got)
		}
		if got := uvToolLine(h, "pycowsay", false); !strings.HasPrefix(got, "pycowsay v0.0.0.1 [with: six==1.16.0] [CPython ") {
			t.Fatalf("uv tool list: %q", got)
		}
		if uvToolPresent(h, "/opt/uv/tools/pycowsay") || uvToolPresent(h, "/usr/local/bin/pycowsay") {
			t.Fatal("installed for every user")
		}

		// Another version: an update.
		p := h.apply(cfg("0.0.0.2"))
		if got := summary(p); got != "uv_tool.cowsay:update" || p.Changes[0].Diff[0].Attr != "version" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		if got := uvToolLine(h, "pycowsay", false); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [with: six==1.16.0] [CPython ") {
			t.Fatalf("uv tool list: %q", got)
		}

		// A version installed by hand is drift, and the apply puts it back.
		uvToolBy(h, "tool install pycowsay==0.0.0.1 --with six==1.16.0")
		uvToolDrift(t, h.plan(cfg("0.0.0.2")), "uv_tool.cowsay", "version", "0.0.0.1")
		h.apply(cfg("0.0.0.2"))
		if got := uvToolLine(h, "pycowsay", false); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [with: six==1.16.0] ") {
			t.Fatalf("uv tool list: %q", got)
		}

		// So is a with list changed by hand.
		uvToolBy(h, "tool install pycowsay==0.0.0.2")
		uvToolDrift(t, h.plan(cfg("0.0.0.2")), "uv_tool.cowsay", "with")
		h.apply(cfg("0.0.0.2"))
		if got := uvToolLine(h, "pycowsay", false); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [with: six==1.16.0] ") {
			t.Fatalf("uv tool list: %q", got)
		}

		// A command removed by hand is a problem, and the apply links it
		// again, as the user.
		h.sh("rm " + local + "/bin/pycowsay")
		uvToolDrift(t, h.plan(cfg("0.0.0.2")), "uv_tool.cowsay", "problems", local+"/bin/pycowsay is missing")
		h.apply(cfg("0.0.0.2"))
		if got := h.sh("readlink " + local + "/bin/pycowsay; stat -c %U " + local + "/bin/pycowsay"); got != env+"/bin/pycowsay\ntend-tester\n" {
			t.Fatalf("link: %q", got)
		}

		// So is a command that is not the tool's.
		h.sh("ln -sfn /usr/bin/true " + local + "/bin/pycowsay")
		uvToolDrift(t, h.plan(cfg("0.0.0.2")), "uv_tool.cowsay", "problems", local+"/bin/pycowsay is not pycowsay's command")
		h.apply(cfg("0.0.0.2"))
		if got := h.sh("readlink " + local + "/bin/pycowsay"); got != env+"/bin/pycowsay\n" {
			t.Fatalf("link: %q", got)
		}

		// Unpinned: no update, and another version is no drift.
		if got := summary(h.apply(cfg(""))); got != "" {
			t.Fatalf("unpinning: %s", got)
		}
		uvToolBy(h, "tool install pycowsay==0.0.0.1 --with six==1.16.0")
		if p := h.plan(cfg("")); !p.Empty() || p.HasDrift() {
			t.Fatalf("unpinned: %+v", p)
		}
		// A repair keeps the version installed, which uv would upgrade,
		// and uv's record of the tool as it is: pinned by hand here, then
		// unpinned by hand.
		h.sh("rm " + local + "/bin/pycowsay")
		h.apply(cfg(""))
		if got := uvToolLine(h, "pycowsay", true); !strings.HasPrefix(got, "pycowsay v0.0.0.1 [required: ==0.0.0.1] [with: six==1.16.0] [CPython ") {
			t.Fatalf("uv tool list: %q", got)
		}
		uvToolBy(h, "tool install pycowsay --with six==1.16.0")
		h.sh("rm " + local + "/bin/pycowsay")
		h.apply(cfg(""))
		if got := uvToolLine(h, "pycowsay", true); !strings.HasPrefix(got, "pycowsay v0.0.0.1 [with: six==1.16.0] [CPython ") {
			t.Fatalf("uv tool list: %q", got)
		}

		// Removing it uninstalls it; ~/.local/bin stays.
		if got := summary(h.apply(uvGraph(h, uvToolUv, ""))); got != "uv_tool.cowsay:delete" {
			t.Fatalf("got %s", got)
		}
		if uvToolPresent(h, env) || uvToolPresent(h, local+"/bin/pycowsay") || !h.exists(local+"/bin") {
			t.Fatal(h.sh("ls -lR " + local))
		}
	})
}

func TestUvToolEveryUser(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		uvToolHost(h)
		const env = "/opt/uv/tools/pycowsay"
		// Python 3.11 is on none of the hosts: uv downloads it into
		// /opt/uv/python.
		cfg := uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  name       = "pycowsay"
  version    = "0.0.0.2"
  python     = "3.11"
  depends_on = [symlink.uv]
}`)
		if got := summary(h.apply(cfg)); got != "uv_tool.cowsay:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("readlink /usr/local/bin/pycowsay; readlink -f " + env + "/bin/python; stat -c %U " + env + " /usr/local/bin/pycowsay | sort -u"); !strings.HasPrefix(got, env+"/bin/pycowsay\n/opt/uv/python/cpython-3.11.") || !strings.HasSuffix(got, "\nroot\n") {
			t.Fatalf("every user's tool: %q", got)
		}
		if got := uvToolEveryUserLine(h, "pycowsay"); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [CPython 3.11.") {
			t.Fatalf("uv tool list: %q", got)
		}
		// Every user runs it, on the Python uv downloaded.
		if got := h.as("tend-tester", "pycowsay hi; "+env+"/bin/python -c 'import sys; print(sys.version_info[:2])'"); !strings.Contains(got, "< hi >") || !strings.HasSuffix(got, "(3, 11)\n") {
			t.Fatalf("the user runs pycowsay: %q", got)
		}
		// Nothing went to root's own directories.
		for _, p := range []string{"/root/.local/share/uv", "/root/.local/bin/pycowsay", "/usr/local/bin/python3.11"} {
			if uvToolPresent(h, p) {
				t.Fatalf("%s is there", p)
			}
		}
		// Under SELinux, what uv made in /opt/uv takes the labels of new
		// files there (usr_t, or locale_t by the policy's name rules; a
		// relabel would give bin/ bin_t and lib/ lib_t), and none keeps the
		// label of uv's cache in /root or of a temporary directory; the
		// command's link takes /usr/local/bin's.
		if h.selinux() {
			if got := h.sh("find /opt/uv -printf '%Z\\n' | cut -d: -f3 | sort -u | grep -e home -e tmp; stat -c %C /usr/local/bin/pycowsay | cut -d: -f3"); got != "bin_t\n" {
				t.Fatalf("labels: %q", got)
			}
			// With them a service runs it too, in systemd's domain, not a
			// login's: a wrong label that the check above does not name,
			// such as var_lib_t, stops it.
			if got := h.sh("systemd-run --wait --pipe --quiet -p User=tend-tester /usr/local/bin/pycowsay hi"); !strings.Contains(got, "< hi >") {
				t.Fatalf("a service runs pycowsay: %q", got)
			}
		}

		// A command removed by hand is a problem; the apply links it again.
		h.sh("rm /usr/local/bin/pycowsay")
		uvToolDrift(t, h.plan(cfg), "uv_tool.cowsay", "problems", "/usr/local/bin/pycowsay is missing")
		h.apply(cfg)
		if got := h.sh("readlink /usr/local/bin/pycowsay"); got != env+"/bin/pycowsay\n" {
			t.Fatalf("link: %q", got)
		}

		// Removing it uninstalls it; uv's Pythons stay.
		if got := summary(h.apply(uvGraph(h, uvToolUv, ""))); got != "uv_tool.cowsay:delete" {
			t.Fatalf("got %s", got)
		}
		if uvToolPresent(h, env) || uvToolPresent(h, "/usr/local/bin/pycowsay") || !h.exists("/opt/uv/python") {
			t.Fatal(h.sh("ls -l /opt/uv/* /usr/local/bin"))
		}
	})
}

// TestUvToolEveryUserUmask: under a hardened host's umask, which sudo
// passes on (027 here, from sudoers), every user's tool and the Python uv
// downloads for it are still every user's: the agent runs uv with umask 022.
// Droplets only: the agent runs through sudo there.
func TestUvToolEveryUserUmask(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		uvToolHost(h)
		login := strings.TrimSpace(h.sh("echo $SUDO_USER"))
		h.fixture("printf 'Defaults:"+login+" umask=0027\\n' > /etc/sudoers.d/tend-umask && chmod 440 /etc/sudoers.d/tend-umask", "rm -f /etc/sudoers.d/tend-umask")
		if got := h.sh("umask"); got != "0027\n" {
			t.Fatalf("umask under sudo: %q", got)
		}
		const env = "/opt/uv/tools/pycowsay"
		paths := "/opt/uv /opt/uv/tools " + env + " " + env + "/bin/pycowsay"
		// uv downloads Python 3.11 into /opt/uv/python, unless the host
		// has its own, which another test on a droplet may have installed.
		if h.root("command -v python3.11").Run() != nil {
			paths += " /opt/uv/python"
		}
		h.apply(uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  name       = "pycowsay"
  version    = "0.0.0.2"
  python     = "3.11"
  depends_on = [symlink.uv]
}`))
		if got := h.sh("stat -c '%a %U' " + paths + " | sort -u"); got != "755 root\n" {
			t.Fatalf("modes: %q", got)
		}
		// Nothing under /opt/uv is kept from other users.
		if got := h.sh("find /opt/uv ! -type l \\( ! -perm -o+r -o -type d ! -perm -o+x \\) | head -3"); got != "" {
			t.Fatalf("not every user's: %q", got)
		}
		if got := h.as("tend-tester", "/usr/local/bin/pycowsay hi"); !strings.Contains(got, "< hi >") {
			t.Fatalf("the user runs pycowsay: %q", got)
		}
		h.apply(uvGraph(h, uvToolUv, ""))
	})
}

// TestUvToolRemovalKeepsForeignCommand: a command a person put in place of
// the tool's link stays when the tool is removed; uv alone would delete it.
func TestUvToolRemovalKeepsForeignCommand(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		local := h.home("tend-tester") + "/.local"
		h.apply(uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  user       = "tend-tester"
  name       = "pycowsay"
  depends_on = [symlink.uv]
}`))
		h.as("tend-tester", "rm "+local+`/bin/pycowsay && printf '#!/bin/sh\necho mine\n' > `+local+"/bin/pycowsay && chmod 755 "+local+"/bin/pycowsay")
		if got := summary(h.apply(uvGraph(h, uvToolUv, ""))); got != "uv_tool.cowsay:delete" {
			t.Fatalf("got %s", got)
		}
		if got := h.as("tend-tester", "~/.local/bin/pycowsay; ls -A ~/.local/bin"); got != "mine\npycowsay\n" {
			t.Fatalf("the user's own pycowsay: %q", got)
		}
		if uvToolPresent(h, local+"/share/uv/tools/pycowsay") || uvToolLine(h, "pycowsay", false) != "" {
			t.Fatal("the tool is left")
		}
	})
}

// TestUvToolAdopted: a tool a person installed is adopted; removing it needs
// a decision, which leaves it as it is or uninstalls it.
func TestUvToolAdopted(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		// The user's own tool: removing the user takes it.
		uvToolBy(h, "tool install pycowsay==0.0.0.1 --with six==1.16.0")
		cfg := func(version string) *graph.Graph {
			return uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  user       = "tend-tester"
  name       = "pycowsay"
  `+uvToolPin(version)+`
  with       = ["six==1.16.0"]
  depends_on = [symlink.uv]
}`)
		}
		if got := summary(h.apply(cfg("0.0.0.2"))); got != "uv_tool.cowsay:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := uvToolLine(h, "pycowsay", false); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [with: six==1.16.0] ") {
			t.Fatalf("uv tool list: %q", got)
		}
		h.undecided(uvGraph(h, uvToolUv, ""), "uv_tool.cowsay")
		h.apply(uvGraph(h, uvToolUv, removed("uv_tool.cowsay", "forget")))
		if got := uvToolLine(h, "pycowsay", true); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [required: ==0.0.0.2] [with: six==1.16.0] ") {
			t.Fatalf("forgotten: %q", got)
		}

		// An unpinned config the tool matches: adopted as it is. A change of
		// version by hand is no drift.
		receipt := h.home("tend-tester") + "/.local/share/uv/tools/pycowsay/uv-receipt.toml"
		before := h.sh("stat -c '%i %Y' " + receipt + "; cat " + receipt)
		if got := summary(h.apply(cfg(""))); got != "uv_tool.cowsay:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if after := h.sh("stat -c '%i %Y' " + receipt + "; cat " + receipt); after != before {
			t.Fatalf("adopting changed the tool: %q, was %q", after, before)
		}
		uvToolBy(h, "tool install pycowsay==0.0.0.1 --with six==1.16.0")
		if p := h.plan(cfg("")); !p.Empty() || p.HasDrift() {
			t.Fatalf("another version by hand: %+v", p)
		}
		if got := summary(h.apply(uvGraph(h, uvToolUv, removed("uv_tool.cowsay", "delete")))); got != "uv_tool.cowsay:delete" {
			t.Fatalf("got %s", got)
		}
		if uvToolLine(h, "pycowsay", false) != "" || uvToolPresent(h, h.home("tend-tester")+"/.local/bin/pycowsay") || uvToolPresent(h, h.home("tend-tester")+"/.local/share/uv/tools/pycowsay") {
			t.Fatal("the tool is left")
		}
	})
}

// TestUvToolAdoptedBeforeUv: a tool a person installed is found before uv is
// on the agent's PATH, in the apply that puts it there: it is adopted, not
// taken for tend's own.
func TestUvToolAdoptedBeforeUv(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		uvToolHost(h)
		// The user's own tool: removing the user takes it.
		uvToolBy(h, "tool install pycowsay==0.0.0.1")
		h.apply(h.graph(""))
		p := h.apply(uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  user       = "tend-tester"
  name       = "pycowsay"
  version    = "0.0.0.1"
  depends_on = [symlink.uv]
}`))
		if got := summary(p); !strings.Contains(got, "uv_tool.cowsay:create(adopt)") {
			t.Fatalf("got %s", got)
		}
		h.undecided(uvGraph(h, uvToolUv, ""), "uv_tool.cowsay")
		h.apply(uvGraph(h, uvToolUv, removed("uv_tool.cowsay", "delete")))
		if uvToolPresent(h, h.home("tend-tester")+"/.local/share/uv/tools/pycowsay") {
			t.Fatal("the tool is left")
		}
	})
}

// TestUvToolAdoptKeepsPin: what uv's receipt asks for of a tool a person
// pinned stays through tend's installs where the spec does not set the
// version.
func TestUvToolAdoptKeepsPin(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		// The user's own tool: removing the user takes it.
		uvToolBy(h, "tool install pycowsay==0.0.0.1 --with six==1.16.0")
		if before := uvToolLine(h, "pycowsay", true); !strings.HasPrefix(before, "pycowsay v0.0.0.1 [required: ==0.0.0.1] [with: six==1.16.0] [CPython ") {
			t.Fatalf("fixture: %q", before)
		}
		// An unpinned config without with: adopting it drops with and keeps
		// the person's pin.
		if got := summary(h.apply(uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  user       = "tend-tester"
  name       = "pycowsay"
  depends_on = [symlink.uv]
}`))); got != "uv_tool.cowsay:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := uvToolLine(h, "pycowsay", true); !strings.HasPrefix(got, "pycowsay v0.0.0.1 [required: ==0.0.0.1] [CPython ") {
			t.Fatalf("adopted: %q", got)
		}
		uvToolBy(h, "tool upgrade pycowsay")
		if got := uvToolLine(h, "pycowsay", false); !strings.HasPrefix(got, "pycowsay v0.0.0.1 ") {
			t.Fatalf("uv tool upgrade upgraded the tool the person had pinned: %q", got)
		}
	})
}

// TestUvToolAdoptKeepsPythonRequest: the Python a person asked for with
// --python, which uv's receipt records, stays through tend's installs on
// a spec without python.
func TestUvToolAdoptKeepsPythonRequest(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		uvToolBy(h, "python install 3.12")
		uvToolBy(h, "tool install --python 3.12 pycowsay --with six==1.16.0")
		receipt := h.home("tend-tester") + "/.local/share/uv/tools/pycowsay/uv-receipt.toml"
		request := func() string { return h.sh("grep -e '^python' " + receipt + " || true") }
		if got := request(); got != "python = \"3.12\"\n" {
			t.Fatalf("fixture receipt: %s", h.sh("cat "+receipt))
		}
		if before := uvToolLine(h, "pycowsay", true); !strings.HasPrefix(before, "pycowsay v0.0.0.2 [with: six==1.16.0] [CPython 3.12.") {
			t.Fatalf("fixture: %q", before)
		}
		if got := summary(h.apply(uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  user       = "tend-tester"
  name       = "pycowsay"
  depends_on = [symlink.uv]
}`))); got != "uv_tool.cowsay:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := uvToolLine(h, "pycowsay", true); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [CPython 3.12.") || request() != "python = \"3.12\"\n" {
			t.Fatalf("adopted: %q; receipt:\n%s", got, h.sh("cat "+receipt))
		}
	})
}

// TestUvToolPythonGone: the repair of a tool whose Python is gone keeps what the
// config leaves open, its version, a person's pin and their --python, and a Python
// that it ignores.
func TestUvToolPythonGone(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		env := h.home("tend-tester") + "/.local/share/uv/tools/pycowsay"
		with := func(attrs string) *graph.Graph {
			return uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  user       = "tend-tester"
  name       = "pycowsay"
  with       = ["six"]
  depends_on = [symlink.uv]
  `+attrs+`
}`)
		}
		cfg := with("")
		repaired := func(cfg *graph.Graph, line, request string) {
			t.Helper()
			uvToolDrift(t, h.plan(cfg), "uv_tool.cowsay", "problems", "its Python is gone: bin/python is a broken link")
			h.apply(cfg)
			receipt := h.sh("cat " + env + "/uv-receipt.toml")
			if got := uvToolLine(h, "pycowsay", true); !strings.HasPrefix(got, line) || strings.Contains(receipt, "\npython = ") != (request != "") || !strings.Contains(receipt, request) {
				t.Fatalf("repaired: %q, want %s; receipt, which must ask for %q:\n%s", got, line, request, receipt)
			}
			if got := h.as("tend-tester", "~/.local/bin/pycowsay hi"); !strings.Contains(got, "< hi >") {
				t.Fatalf("the user runs pycowsay: %q", got)
			}
			if got := h.sh("ls -A " + env + "/../.."); strings.Contains(got, "tend") {
				t.Fatalf("left beside uv's tools: %q", got)
			}
		}
		// The user's own tool and Python: removing the user takes them.
		uvToolBy(h, "python install 3.12")
		uvToolBy(h, "tool install --python 3.12 pycowsay==0.0.0.1 --with six")
		if got := summary(h.apply(cfg)); got != "uv_tool.cowsay:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		uvToolBy(h, "python uninstall 3.12")
		repaired(cfg, "pycowsay v0.0.0.1 [required: ==0.0.0.1] [with: six] [CPython 3.12.", `python = "3.12"`)

		// As an upgrade of the distribution does to a tool on its Python.
		uvToolBy(h, "tool install 'pycowsay<0.0.0.2' --with six")
		h.sh("ln -sfn /nonexistent/python3 " + env + "/bin/python")
		repaired(cfg, "pycowsay v0.0.0.1 [required: <0.0.0.2] [with: six] [CPython ", "")

		// Another Python than the config's, which ignores that.
		ignores := with("python = \"3.12\"\n  lifecycle {\n    ignore_changes = [\"python\"]\n  }")
		h.apply(ignores)
		uvToolBy(h, "tool install --python 3.13 pycowsay==0.0.0.1 --with six")
		h.sh("ln -sfn /nonexistent/python3 " + env + "/bin/python")
		repaired(ignores, "pycowsay v0.0.0.1 [required: ==0.0.0.1] [with: six] [CPython 3.13.", `python = "3.13"`)
		if h.mac {
			return
		}

		// For every user, with a pin of the config's own.
		every := func(version string) *graph.Graph {
			return uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  name       = "pycowsay"
  `+uvToolPin(version)+`
  depends_on = [symlink.uv]
}`)
		}
		h.apply(uvGraph(h, uvToolUv, removed("uv_tool.cowsay", "delete")))
		h.apply(every("0.0.0.1"))
		h.apply(every(""))
		h.sh("ln -sfn /nonexistent/python3 /opt/uv/tools/pycowsay/bin/python")
		h.apply(every(""))
		if got := uvToolEveryUserLine(h, "pycowsay"); !strings.HasPrefix(got, "pycowsay v0.0.0.1 [CPython ") {
			t.Fatalf("every user's: %q", got)
		}
	})
}

// uvToolSdist writes a source distribution of pycowsay 0.0.0.1 into dir, which uv
// resolves by its PKG-INFO, and which then does not build: as an old version does
// that has no wheel for a new Python.
func uvToolSdist(h *host, dir string) (file string) {
	h.t.Helper()
	h.sh("cd " + dir + " && mkdir pycowsay-0.0.0.1" +
		" && printf 'Metadata-Version: 2.2\nName: pycowsay\nVersion: 0.0.0.1\n' > pycowsay-0.0.0.1/PKG-INFO" +
		" && printf '[build-system]\nrequires = []\nbuild-backend = \"tend_none\"\n[project]\nname = \"pycowsay\"\nversion = \"0.0.0.1\"\n' > pycowsay-0.0.0.1/pyproject.toml" +
		" && tar czf pycowsay-0.0.0.1.tar.gz pycowsay-0.0.0.1 && chmod 644 pycowsay-0.0.0.1.tar.gz && rm -r pycowsay-0.0.0.1")
	return "pycowsay-0.0.0.1.tar.gz"
}

// TestUvToolPythonGoneFails: when what the repair keeps cannot be installed, each
// apply fails alike, says which attribute to set, and leaves the tool as it was,
// also when uv has removed it.
func TestUvToolPythonGoneFails(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		local := h.home("tend-tester") + "/.local"
		env := local + "/share/uv/tools/pycowsay"
		cfg := func(attrs string) *graph.Graph {
			return uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  user       = "tend-tester"
  name       = "pycowsay"
  depends_on = [symlink.uv]
  `+attrs+`
}`)
		}
		found := func() string {
			return h.sh("cat " + env + "/uv-receipt.toml; readlink " + env + "/bin/python; ls -d " + env + "/lib/python3*/site-packages/pycowsay*; ls -A " + env + "/../..; readlink " + local + "/bin/pycowsay; ls -A " + local + "/bin")
		}
		fails := func(g *graph.Graph, want ...string) {
			t.Helper()
			before := found()
			for range 2 {
				err := uvToolApplyErr(h, g)
				for _, w := range want {
					if err == nil || !strings.Contains(err.Error(), w) {
						t.Fatalf("err = %v, want %s", err, w)
					}
				}
				if after := found(); after != before {
					t.Fatalf("not put back as it was: %s\nwas %s", after, before)
				}
			}
		}

		// A --python that only the user's own shell finds.
		uvToolBy(h, "python install 3.12")
		h.as("tend-tester", "mkdir tend-bin && ln -s \"$("+uvProgram(h)+" python find 3.12)\" tend-bin/tend-python"+
			" && PATH=$HOME/tend-bin:$PATH "+uvProgram(h)+" tool install --python tend-python pycowsay==0.0.0.1 2>&1")
		request := []string{"No interpreter found for executable name `tend-python`", "\na reinstall keeps the --python given to uv tool install, tend-python: set python to install it on another"}
		fails(cfg(`with = ["six"]`), request...)
		h.apply(cfg(""))
		h.sh("ln -sfn /nonexistent/python3 " + env + "/bin/python")
		fails(cfg(""), request...)
		h.apply(cfg(`python = "3.12"`))
		if got := uvToolLine(h, "pycowsay", true); !strings.HasPrefix(got, "pycowsay v0.0.0.1 [required: ==0.0.0.1] [CPython 3.12.") {
			t.Fatalf("with python: %q", got)
		}

		// A version that does not build, on which uv removes the environment.
		index := h.scratch("uv-gone")
		h.sh("mkdir -m 755 " + index + "/pycowsay")
		wheel, data := pipxWheel("pycowsay", "0.0.0.2", "pycowsay")
		h.wheel(index+"/pycowsay", wheel, data)
		var links string
		for _, file := range []string{uvToolSdist(h, index+"/pycowsay"), wheel} {
			links += `<a href="` + file + `">` + file + `</a>`
		}
		h.sh("echo '" + links + "' > " + index + "/pycowsay/index.html && chmod 644 " + index + "/pycowsay/index.html")
		h.as("tend-tester", "mkdir -p ~/.config/uv && printf '"+uvIndexConfig("file://"+index)+"' > ~/.config/uv/uv.toml")
		h.sh("ln -sfn /nonexistent/python3 " + env + "/bin/python")
		fails(cfg(`python = "3.12"`), "tend_none", "\na reinstall keeps the version installed, 0.0.0.1: set version to install another")
		h.apply(cfg("python = \"3.12\"\n  version = \"0.0.0.2\""))
		if got := h.as("tend-tester", "~/.local/bin/pycowsay"); got != "pycowsay 0.0.0.2\n" {
			t.Fatalf("with version: %q", got)
		}
	})
}

// uvToolWheel writes a wheel of pycowsay 0.0.0.2 that is not the index's, whose
// command prints "pycowsay 0.0.0.2", and returns its path.
func uvToolWheel(h *host) string {
	h.t.Helper()
	file, data := pipxWheel("pycowsay", "0.0.0.2", "pycowsay")
	return h.wheel(h.scratch("uv-origin"), file, data)
}

// TestUvToolAdoptedOrigin: a tool that a person installed from a file is adopted
// as it is. What tend would have to install over it fails before uv runs, as that
// names no file: the index has a package of its name and version too. With source
// tend installs that.
func TestUvToolAdoptedOrigin(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		wheel := uvToolWheel(h)
		marker := h.scratch("uv-origin-marker") + "/marker"
		local := h.home("tend-tester") + "/.local"
		command, env := local+"/bin/pycowsay", local+"/share/uv/tools/pycowsay"
		// The user's own tool: removing the user takes it.
		uvToolBy(h, "tool install "+wheel)
		cfg := func(attrs, content string) *graph.Graph {
			return uvGraph(h, uvToolUv, `
file "marker" {
  path    = "`+marker+`"
  content = "`+content+`"
}
uv_tool "cowsay" {
  user         = "tend-tester"
  name         = "pycowsay"
  triggered_by = [file.marker]
  depends_on   = [symlink.uv]
  `+attrs+`
}`)
		}
		receipt := func() string { return h.sh("cat " + env + "/uv-receipt.toml") }
		before := receipt()
		if !strings.Contains(before, `path = "`+wheel+`"`) {
			t.Fatalf("fixture receipt: %s", before)
		}
		refused := func(what string, g *graph.Graph, want string) {
			t.Helper()
			if err := uvToolApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err = %v, want %s", what, err, want)
			}
			if after := receipt(); after != before {
				t.Fatalf("%s: uv's receipt is\n%s\nand was\n%s", what, after, before)
			}
		}
		theirs := func(what string) {
			t.Helper()
			if got := h.as("tend-tester", command); got != "pycowsay 0.0.0.2\n" {
				t.Fatalf("%s: pycowsay is not the wheel's: %q", what, got)
			}
		}
		elsewhere := "pycowsay was installed from " + wheel + ", which a reinstall by tend would replace with the package of that name on the index: set source, or uninstall it first"

		refused("adopted with another with", cfg(`with = ["six==1.16.0"]`, "1"), elsewhere)
		// The file that triggers it is made in the apply that adopts it.
		refused("triggered as it is adopted", cfg("", "2"), elsewhere)
		refused("the trigger that is still due", cfg("", "2"), elsewhere)
		theirs("refused")

		// A repair, of its command and of its Python.
		h.sh("rm " + command)
		refused("its command is gone", cfg("", "2"), elsewhere)
		h.as("tend-tester", "ln -s "+env+"/bin/pycowsay "+command)
		python := strings.TrimSpace(h.sh("readlink " + env + "/bin/python"))
		h.as("tend-tester", "ln -sfn /nonexistent/python "+env+"/bin/python")
		refused("its Python is gone", cfg("", "2"), elsewhere)
		h.as("tend-tester", "ln -sfn "+python+" "+env+"/bin/python")
		theirs("not repaired")

		// source says where it comes from, so tend installs it from there.
		source := `source = "` + wheel + `"`
		h.apply(cfg(source, "2"))
		theirs("installed from source")
		h.sh("rm " + command)
		h.apply(cfg(source, "2"))
		theirs("repaired from source")

		// A config that drops its source for a version asks for the index's, also
		// when uv recorded it in another form.
		h.apply(cfg(`source = "file://`+wheel+`#egg=pycowsay"`, "2"))
		if got := summary(h.apply(cfg(`version = "0.0.0.1"`, "2"))); got != "uv_tool.cowsay:update" {
			t.Fatalf("got %s", got)
		}
		if got := uvToolLine(h, "pycowsay", true); !strings.HasPrefix(got, "pycowsay v0.0.0.1 [required: ==0.0.0.1] ") {
			t.Fatalf("without its source: %q", got)
		}

		// What uv was told of other packages goes with a reinstall as well.
		h.sh("echo six==1.16.0 > " + wheel + ".txt && chmod 644 " + wheel + ".txt")
		uvToolBy(h, "tool install --constraints "+wheel+".txt pycowsay==0.0.0.1")
		before = receipt()
		refused("constraints", cfg(`with = ["six"]`, "2"), "pycowsay was installed with constraints, which a reinstall by tend would drop: uninstall it first")
	})
}

// TestUvToolAdoptedAsItIs: a tool from elsewhere that is as the config wants it
// is adopted and left alone.
func TestUvToolAdoptedAsItIs(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		uvToolBy(h, "tool install "+uvToolWheel(h))
		receipt := h.home("tend-tester") + "/.local/share/uv/tools/pycowsay/uv-receipt.toml"
		before := h.sh("stat -c '%i %Y' " + receipt + "; cat " + receipt)
		if got := summary(h.apply(uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  user       = "tend-tester"
  name       = "pycowsay"
  version    = "0.0.0.2"
  depends_on = [symlink.uv]
}`))); got != "uv_tool.cowsay:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if after := h.sh("stat -c '%i %Y' " + receipt + "; cat " + receipt); after != before {
			t.Fatalf("adopting changed the tool: %q, was %q", after, before)
		}
	})
}

// uvToolIndex makes an index with a pycowsay 0.0.0.1 and 0.0.0.2 of its own, which
// PyPI has too, and returns its URL.
func uvToolIndex(h *host) string {
	h.t.Helper()
	index := h.scratch("uv-index")
	dir := index + "/pycowsay"
	h.sh("mkdir -m 755 " + dir)
	var links string
	for _, version := range []string{"0.0.0.1", "0.0.0.2"} {
		file, data := pipxWheel("pycowsay", version, "pycowsay")
		h.wheel(dir, file, data)
		links += `<a href="` + file + `">` + file + `</a>`
	}
	h.sh("echo '" + links + "' > " + dir + "/index.html && chmod 644 " + dir + "/index.html")
	return "file://" + index
}

// uvIndexConfig is a uv.toml with index, for printf.
func uvIndexConfig(index string) string { return `[[index]]\nurl = "` + index + `"\n` }

// uvToolByIndex installs pycowsay 0.0.0.1 as a person does who names index to uv.
func uvToolByIndex(h *host, index string) {
	h.t.Helper()
	uvToolBy(h, "tool install --reinstall --index "+index+"/ pycowsay==0.0.0.1")
	if got := uvToolIndexes(h); !strings.Contains(got, `url = "`+index+`/"`) {
		h.t.Fatalf("fixture receipt: %s", got)
	}
}

// uvToolIndexes is the line of the user's receipt of pycowsay that names indexes.
func uvToolIndexes(h *host) string {
	h.t.Helper()
	return h.sh("grep '^index = ' " + h.home("tend-tester") + "/.local/share/uv/tools/pycowsay/uv-receipt.toml || true")
}

// uvToolIndexed is a config of pycowsay at version, which marker's content triggers.
func uvToolIndexed(h *host, version, marker string) *graph.Graph {
	h.t.Helper()
	return uvGraph(h, uvToolUv, `
file "marker" {
  path    = "`+h.home("tend-tester")+`/marker"
  content = "`+marker+`"
}
uv_tool "cowsay" {
  user         = "tend-tester"
  name         = "pycowsay"
  version      = "`+version+`"
  triggered_by = [file.marker]
  depends_on   = [symlink.uv]
}`)
}

// uvToolIndexRefused applies pycowsay 0.0.0.2 over uvToolByIndex's, which fails and
// changes nothing.
func uvToolIndexRefused(h *host, index string) {
	h.t.Helper()
	want := "pycowsay was installed from the index " + index + "/, where a reinstall by tend would not look first: put it in " + h.home("tend-tester") + "/.config/uv/uv.toml, before any other, or uninstall pycowsay first"
	before := uvToolIndexes(h)
	if err := uvToolApplyErr(h, uvToolIndexed(h, "0.0.0.2", "1")); err == nil || !strings.Contains(err.Error(), want) {
		h.t.Errorf("err = %v, want %s", err, want)
	}
	uvToolIs(h, "0.0.0.1", true)
	if after := uvToolIndexes(h); after != before {
		h.t.Fatalf("uv's receipt names %s, and named %s", after, before)
	}
}

// uvToolIs fails the test unless pycowsay is there at version, and is that of
// uvToolIndex, a module, or PyPI's, a package.
func uvToolIs(h *host, version string, ofIndex bool) {
	h.t.Helper()
	if got := uvToolLine(h, "pycowsay", false); !strings.HasPrefix(got, "pycowsay v"+version+" ") {
		h.t.Fatalf("uv tool list: %q, want %s", got, version)
	}
	module := h.root("ls "+h.home("tend-tester")+"/.local/share/uv/tools/pycowsay/lib/python3*/site-packages/pycowsay.py").Run() == nil
	if module != ofIndex {
		h.t.Fatalf("pycowsay %s is of the index: %v, want %v", version, module, ofIndex)
	}
}

// TestUvToolAdoptedIndex: a tool from an index that a person named to uv is not
// taken from another one, until the user's uv.toml has it, where tend's installs
// find it too. PyPI is where they look without a uv.toml.
func TestUvToolAdoptedIndex(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		index := uvToolIndex(h)
		// The user's own tool: removing the user takes it.
		uvToolByIndex(h, index)
		uvToolIndexRefused(h, index)
		h.as("tend-tester", "mkdir -p ~/.config/uv && printf '"+uvIndexConfig(index)+"' > ~/.config/uv/uv.toml")
		h.apply(uvToolIndexed(h, "0.0.0.2", "1"))
		uvToolIs(h, "0.0.0.2", true)

		h.as("tend-tester", "rm .config/uv/uv.toml")
		uvToolBy(h, "tool install --reinstall --default-index https://pypi.org/simple pycowsay==0.0.0.1")
		if got := uvToolIndexes(h); !strings.Contains(got, `url = "https://pypi.org/simple"`) {
			t.Fatalf("fixture receipt: %s", got)
		}
		h.apply(uvToolIndexed(h, "0.0.0.2", "1"))
		uvToolIs(h, "0.0.0.2", false)
	})
}

// TestUvToolAdoptedSystemIndex: an index of the uv.toml for every user counts too,
// from the one of two files that uv reads.
func TestUvToolAdoptedSystemIndex(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		uvToolHost(h)
		index := uvToolIndex(h)
		uvToolByIndex(h, index)
		h.fixture("mkdir -p /etc/uv /etc/xdg/uv && printf '"+uvIndexConfig(index)+"' > /etc/uv/uv.toml && touch /etc/xdg/uv/uv.toml", "rm -rf /etc/uv /etc/xdg/uv")
		uvToolIndexRefused(h, index)
		h.sh("rm /etc/xdg/uv/uv.toml")
		h.apply(uvToolIndexed(h, "0.0.0.2", "1"))
		uvToolIs(h, "0.0.0.2", true)
		if got := uvToolIndexes(h); !strings.Contains(got, `url = "`+index+`"`) {
			t.Fatalf("uv did not read /etc/uv/uv.toml: %s", got)
		}
	})
}

// TestUvToolMovedIndex: uv writes the index of uv.toml into the receipt of what tend
// installs. A host that drops that index still gets each change of its tools; what a
// person installed from it since is refused. All of it with uv's data on another
// disk, behind a link out of the home, through which tend reads the receipts.
func TestUvToolMovedIndex(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		index := uvToolIndex(h)
		disk := h.scratch("uv-disk")
		h.sh("chown tend-tester " + disk)
		h.as("tend-tester", "mkdir -p ~/.local/share && ln -s "+disk+" ~/.local/share/uv")
		mirrored := func(what string) {
			t.Helper()
			if got := uvToolIndexes(h); !strings.Contains(got, `url = "`+index+`"`) {
				t.Fatalf("%s: the receipt does not name the index of uv.toml: %s", what, got)
			}
			uvToolIs(h, "0.0.0.1", true)
		}
		h.as("tend-tester", "mkdir -p ~/.config/uv && printf '"+uvIndexConfig(index)+"' > ~/.config/uv/uv.toml")
		h.apply(uvToolIndexed(h, "0.0.0.1", "1"))
		mirrored("created")

		h.as("tend-tester", "mv .config/uv/uv.toml uv.toml")
		if got := summary(h.apply(uvToolIndexed(h, "0.0.0.1", "2"))); got != "file.marker:update uv_tool.cowsay:trigger" {
			t.Fatalf("got %s", got)
		}
		if got := uvToolIndexes(h); got != "" {
			t.Fatalf("reinstalled without uv.toml, and the receipt names %s", got)
		}
		uvToolIs(h, "0.0.0.1", false)

		h.as("tend-tester", "mv uv.toml .config/uv/uv.toml")
		h.apply(uvToolIndexed(h, "0.0.0.1", "3"))
		mirrored("triggered")
		h.as("tend-tester", "rm .config/uv/uv.toml")
		h.apply(uvToolIndexed(h, "0.0.0.2", "3"))
		uvToolIs(h, "0.0.0.2", false)

		h.apply(uvToolIndexed(h, "0.0.0.1", "1"))
		uvToolByIndex(h, index)
		uvToolIndexRefused(h, index)
	})
}

// TestUvToolVersionPadded: a version == holds equal to the one uv installs
// and lists ("0.0.0.2.0" for 0.0.0.2) is that version: the apply
// converges, and a change by hand is drift as for any version.
func TestUvToolVersionPadded(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		cfg := uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  user       = "tend-tester"
  name       = "pycowsay"
  version    = "0.0.0.2.0"
  depends_on = [symlink.uv]
}`)
		if got := summary(h.apply(cfg)); got != "uv_tool.cowsay:create" {
			t.Fatalf("got %s", got)
		}
		if got := uvToolLine(h, "pycowsay", true); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [required: ==0.0.0.2.0] [CPython ") {
			t.Fatalf("uv tool list: %q", got)
		}
		uvToolBy(h, "tool install pycowsay==0.0.0.1")
		uvToolDrift(t, h.plan(cfg), "uv_tool.cowsay", "version", "0.0.0.1")
		h.apply(cfg)
		if got := uvToolLine(h, "pycowsay", false); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [CPython ") {
			t.Fatalf("uv tool list: %q", got)
		}
		if got := summary(h.apply(uvGraph(h, uvToolUv, ""))); got != "uv_tool.cowsay:delete" {
			t.Fatalf("got %s", got)
		}
	})
}

func TestUvToolExtras(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		if h.root("python3 -c 'import sys; sys.exit(sys.version_info < (3, 7))'").Run() != nil {
			t.Skip("tqdm 4.67.1 needs Python 3.7 or later")
		}
		cfg := uvGraph(h, uvToolUv, `
uv_tool "tqdm" {
  user       = "tend-tester"
  name       = "tqdm"
  version    = "4.67.1"
  extras     = ["Telegram"]
  depends_on = [symlink.uv]
}`)
		if got := summary(h.apply(cfg)); got != "uv_tool.tqdm:create" {
			t.Fatalf("got %s", got)
		}
		check := func() {
			t.Helper()
			if got := uvToolLine(h, "tqdm", false); !strings.HasPrefix(got, "tqdm v4.67.1 [extras: telegram] [CPython ") {
				t.Fatalf("uv tool list: %q", got)
			}
			// The extra's dependency is in the environment.
			h.as("tend-tester", "~/.local/share/uv/tools/tqdm/bin/python -c 'import requests'")
		}
		check()

		// Reinstalled by hand without it: drift, and the apply puts it back.
		uvToolBy(h, "tool install tqdm==4.67.1")
		uvToolDrift(t, h.plan(cfg), "uv_tool.tqdm", "extras")
		h.apply(cfg)
		check()

		if got := summary(h.apply(uvGraph(h, uvToolUv, ""))); got != "uv_tool.tqdm:delete" {
			t.Fatalf("got %s", got)
		}
		if uvToolPresent(h, h.home("tend-tester")+"/.local/share/uv/tools/tqdm") || uvToolPresent(h, h.home("tend-tester")+"/.local/bin/tqdm") {
			t.Fatal("tqdm is left")
		}
	})
}

func TestUvToolPython(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.findutils()
		uvToolHost(h)
		// The user's Pythons: removing the user takes them.
		uvToolBy(h, "python install 3.12 3.13")
		env := h.home("tend-tester") + "/.local/share/uv/tools/pycowsay"
		cfg := func(python string) *graph.Graph {
			return uvGraph(h, uvToolUv, `
uv_tool "cowsay" {
  user       = "tend-tester"
  name       = "pycowsay"
  python     = "`+python+`"
  depends_on = [symlink.uv]
}`)
		}
		if got := summary(h.apply(cfg("3.12"))); got != "uv_tool.cowsay:create" {
			t.Fatalf("got %s", got)
		}
		if got := uvToolLine(h, "pycowsay", false); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [CPython 3.12.") {
			t.Fatalf("uv tool list: %q", got)
		}

		// Another Python: an update, which makes the environment anew.
		p := h.apply(cfg("3.13"))
		if got := summary(p); got != "uv_tool.cowsay:update" || p.Changes[0].Diff[0].Attr != "python" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		if got := uvToolLine(h, "pycowsay", false); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [CPython 3.13.") {
			t.Fatalf("uv tool list: %q", got)
		}

		// Its Python removed: uv lists it nowhere, the plan shows why, and
		// the apply makes the environment again, as the user.
		uvToolBy(h, "python uninstall 3.13")
		uvToolDrift(t, h.plan(cfg("3.13")), "uv_tool.cowsay", "problems", "its Python is gone: bin/python is a broken link")
		h.apply(cfg("3.13"))
		if got := uvToolLine(h, "pycowsay", false); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [CPython 3.13.") {
			t.Fatalf("uv tool list: %q", got)
		}
		if got := h.sh("find " + env + " ! -user tend-tester | head -3"); got != "" {
			t.Fatalf("not the user's: %q", got)
		}
	})
}

func TestUvToolSource(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolHost(h)
		wheel := h.scratch("uv-wheel") + "/pycowsay-0.0.0.2-py3-none-any.whl"
		env := h.home("tend-tester") + "/.local/share/uv/tools/pycowsay"
		files := `
download "wheel" {
  url    = "https://files.pythonhosted.org/packages/eb/bd/17f894b13037499e615048a6daeb9cae28142ee85ce6eb8d24d10504860b/pycowsay-0.0.0.2-py3-none-any.whl"
  path   = "` + wheel + `"
  sha256 = "5c03d8a9c7666ec102aaed4bbd6c7d35228489ce236f95f6e5d079529c6a5050"
}
`
		cfg := func(version, marker string) *graph.Graph {
			return uvGraph(h, uvToolUv, files+`
file "marker" {
  path    = "/var/tmp/tend-uv-marker"
  content = "`+marker+`"
}
uv_tool "cowsay" {
  user         = "tend-tester"
  name         = "pycowsay"
  version      = "`+version+`"
  source       = download.wheel.path
  triggered_by = [file.marker]
  depends_on   = [symlink.uv]
}`)
		}
		if got := summary(h.apply(cfg("0.0.0.2", "1"))); !strings.Contains(got, "uv_tool.cowsay:create") {
			t.Fatalf("got %s", got)
		}
		if got := uvToolLine(h, "pycowsay", true); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [required: file://"+wheel+"] ") {
			t.Fatalf("uv tool list: %q", got)
		}

		// A change in triggered_by installs the source again: an edit to the
		// environment is gone. Without the cache, uv's hard links do not
		// carry the edit back.
		main := strings.TrimSpace(h.sh("ls " + env + "/lib/python3*/site-packages/pycowsay/main.py"))
		uvToolBy(h, "cache clean")
		h.sh("echo '# tend-edited' >> " + main)
		if got := summary(h.apply(cfg("0.0.0.2", "2"))); got != "file.marker:update uv_tool.cowsay:trigger" {
			t.Fatalf("got %s", got)
		}
		if h.root("grep -q tend-edited "+main).Run() == nil {
			t.Fatal("not reinstalled: the edit is still there")
		}

		// A source that holds another version than version: the apply
		// fails, naming both, and leaves no tool.
		if got := summary(h.apply(uvGraph(h, uvToolUv, files))); got != "uv_tool.cowsay:delete file.marker:delete" && got != "file.marker:delete uv_tool.cowsay:delete" {
			t.Fatalf("got %s", got)
		}
		err := uvToolApplyErr(h, cfg("0.0.0.1", "2"))
		if err == nil || !strings.Contains(err.Error(), wheel+" installs pycowsay 0.0.0.2, not 0.0.0.1") {
			t.Fatalf("err = %v", err)
		}
		if uvToolPresent(h, env) || uvToolPresent(h, h.home("tend-tester")+"/.local/bin/pycowsay") {
			t.Fatal("a failed create left the tool")
		}
	})
}

func TestUvToolErrors(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		uvToolPrepare(h)
		cowsay := `
uv_tool "cowsay" {
  name = "pycowsay"
}`
		// Without uv the tool reads absent, and the apply says what to do. On
		// the Mac it is Homebrew's, which root does not run.
		missing := "uv is not installed: install it first, with an apt_package or dnf_package in depends_on"
		if h.mac {
			missing = `root has no uv: tend runs nothing from Homebrew's directories as root, because a user can change what is in them. Set user, such as user = host.user, and install uv for that user first, with brew_package "uv" in depends_on`
		}
		g := h.graph(cowsay)
		if got := summary(h.plan(g)); got != "uv_tool.cowsay:create" {
			t.Fatalf("got %s", got)
		}
		if err := uvToolApplyErr(h, g); err == nil || !strings.Contains(err.Error(), missing) {
			t.Fatalf("err = %v", err)
		}
		if !h.mac {
			// A uv too old fails the plan.
			h.fixture(`printf '#!/bin/sh\necho "uv 0.8.0"\n' > /usr/local/bin/uv && chmod 755 /usr/local/bin/uv`, "rm -f /usr/local/bin/uv")
			if _, err := h.target.Plan(context.Background(), h.graph(cowsay)); err == nil || !strings.Contains(err.Error(), "uv 0.8.0 is too old: uv_tool needs 0.9.2 or later") {
				t.Fatalf("err = %v", err)
			}
			h.sh("rm /usr/local/bin/uv")
		}

		h.user("tend-tester")
		h.as("tend-tester", "true") // installs su where it is missing
		home, root := h.home("tend-tester"), h.home("root")
		h.apply(uvGraph(h, uvToolUv, ""))
		tool := func(user, name string) *graph.Graph {
			return uvGraph(h, uvToolUv, `
uv_tool "t" {
  user       = "`+user+`"
  name       = "`+name+`"
  depends_on = [symlink.uv]
}`)
		}
		// A plan makes nothing: no tools directory, no cache.
		made := func() string {
			t.Helper()
			return h.sh("for p in " + home + "/.local " + home + "/.cache /opt/uv " + root + "/.cache/uv " + root + "/.local/share/uv; do if [ -e $p ]; then echo $p; fi; done")
		}
		before := made()
		for _, g := range []*graph.Graph{tool("tend-tester", "pycowsay"), uvGraph(h, uvToolUv, cowsay)} {
			if got := summary(h.plan(g)); !strings.HasPrefix(got, "uv_tool.") || !strings.HasSuffix(got, ":create") {
				t.Fatalf("got %s", got)
			}
		}
		if after := made(); after != before {
			t.Fatalf("the plan made some of\n%s, before it there was %q", after, before)
		}

		// A package without executables: uv's error, and no environment.
		if err := uvToolApplyErr(h, tool("tend-tester", "six")); err == nil || !strings.Contains(err.Error(), "No executables are provided by package `six`") {
			t.Fatalf("err = %v", err)
		}
		if uvToolPresent(h, h.home("tend-tester")+"/.local/share/uv/tools/six") {
			t.Fatal("six's environment is left")
		}

		// A command of that name that is not uv's stays, and the apply
		// fails.
		own := home + "/.local/bin/pycowsay"
		h.as("tend-tester", "mkdir -p "+home+"/.local/bin && printf '#!/bin/sh\\necho mine\\n' > "+own+" && chmod 755 "+own)
		if err := uvToolApplyErr(h, tool("tend-tester", "pycowsay")); err == nil || !strings.Contains(err.Error(), "Executable already exists: pycowsay") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("cat " + own); got != "#!/bin/sh\necho mine\n" || uvToolPresent(h, h.home("tend-tester")+"/.local/share/uv/tools/pycowsay") {
			t.Fatalf("the command: %q", got)
		}

		// A user without a home, and no user.
		if !h.mac {
			h.fixture("useradd -r -M -d /home/tend-svc tend-svc", "userdel tend-svc")
			if err := uvToolApplyErr(h, tool("tend-svc", "pycowsay")); err == nil || !strings.Contains(err.Error(), "home directory /home/tend-svc of tend-svc does not exist: create it first, with a directory resource in depends_on") {
				t.Fatalf("err = %v", err)
			}
		}
		if err := uvToolApplyErr(h, tool("tend-nobody", "pycowsay")); err == nil || !strings.Contains(err.Error(), "user tend-nobody does not exist") {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestUvToolInOneApply: uv, the user, their home and the tool in one
// apply, and removed in one, the tool before uv.
func TestUvToolInOneApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		uvToolPrepare(h)
		g := uvGraph(h, uvToolUv, `
user "dev" {
  name  = "tend-dev"
  home  = "/home/tend-dev"
  shell = "/bin/bash"
}
directory "home" {
  path  = "/home/tend-dev"
  owner = user.dev.name
  group = user.dev.name
  mode  = "0700"
}
uv_tool "cowsay" {
  user       = user.dev.name
  name       = "pycowsay"
  depends_on = [symlink.uv, directory.home]
}`)
		p := h.apply(g)
		for _, c := range p.Changes {
			if c.Action != engine.Create || c.Adopt {
				t.Fatalf("got %s", summary(p))
			}
		}
		if !strings.Contains(summary(p), "uv_tool.cowsay:create") {
			t.Fatalf("got %s", summary(p))
		}
		if got := h.as("tend-dev", "~/.local/bin/pycowsay hi"); !strings.Contains(got, "< hi >") {
			t.Fatalf("pycowsay: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists("/home/tend-dev") || h.exists("/usr/local/bin/uv") || h.root("getent passwd tend-dev").Run() == nil {
			t.Fatal("left behind")
		}
	})
}

// TestUvToolBrewedUv: Homebrew's uv and the tool in one apply, as the guide for
// Macs has it, and removed in one, the tool before uv.
func TestUvToolBrewedUv(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		h.unbrew("uv")
		h.user("tend-tester")
		g := h.graph(`
brew_package "uv" {
  name = "uv"
}

uv_tool "ruff" {
  name       = "ruff"
  user       = "tend-tester"
  depends_on = [brew_package.uv]
}`)
		if got := summary(h.apply(g)); got != "brew_package.uv:create uv_tool.ruff:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.as("tend-tester", "~/.local/bin/ruff --version"); !strings.HasPrefix(got, "ruff ") {
			t.Fatalf("ruff: %q", got)
		}
		if got := uvToolLine(h, "ruff", false); got == "" {
			t.Fatal("uv does not list ruff")
		}
		if got := summary(h.apply(h.graph(""))); got != "uv_tool.ruff:delete brew_package.uv:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(uvProgram(h)) || uvToolPresent(h, h.home("tend-tester")+"/.local/bin/ruff") {
			t.Fatal("left behind")
		}
	})
}

// TestUvToolPackagedUv: the distribution's uv, whose /etc/uv/uv.toml
// prefers the system Python and downloads none, as uv_tool's doc says.
func TestUvToolPackagedUv(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		if h.os.ID != "fedora" && (strings.HasPrefix(h.os.VersionID, "8") || strings.HasPrefix(h.os.VersionID, "9")) {
			t.Skip("EL8 and EL9 have no uv package")
		}
		uvToolPrepare(h)
		h.user("tend-tester")
		h.as("tend-tester", "true")
		if h.os.ID != "fedora" {
			h.fixture("rpm -q epel-release >/dev/null || { dnf install -y -q epel-release >/dev/null && touch /var/tmp/tend-uv-epel; }",
				"if [ -e /var/tmp/tend-uv-epel ]; then dnf remove -y -q epel-release >/dev/null; rm -f /var/tmp/tend-uv-epel; fi")
		}
		h.fixture("rpm -q uv >/dev/null || { dnf install -y -q uv >/dev/null && touch /var/tmp/tend-uv-rpm; }",
			"if [ -e /var/tmp/tend-uv-rpm ]; then dnf remove -y -q uv >/dev/null; rm -f /var/tmp/tend-uv-rpm; fi")
		if !h.exists("/etc/uv/uv.toml") {
			t.Fatal("the uv package has no /etc/uv/uv.toml")
		}
		system := strings.TrimSpace(h.sh(`python3 -c 'import sys; print("%d.%d" % sys.version_info[:2])'`))
		cfg := func(python string) *graph.Graph {
			attr := ""
			if python != "" {
				attr = `python = "` + python + `"`
			}
			return h.graph(`
uv_tool "cowsay" {
  user = "tend-tester"
  name = "pycowsay"
  ` + attr + `
}`)
		}
		if got := summary(h.apply(cfg(""))); got != "uv_tool.cowsay:create" {
			t.Fatalf("got %s", got)
		}
		line := func() string {
			return uvToolLineIn(h.as("tend-tester", "uv tool list --no-cache --show-python 2>/dev/null"), "pycowsay")
		}
		if got := line(); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [CPython "+system+".") {
			t.Fatalf("uv tool list: %q, system Python %s", got, system)
		}

		// A Python the host does not have: uv downloads none, the apply
		// fails, and the tool stays as it was.
		err := uvToolApplyErr(h, cfg("3.11"))
		if err == nil || !strings.Contains(err.Error(), "No interpreter found for Python 3.11") {
			t.Fatalf("err = %v", err)
		}
		if got := summary(h.plan(cfg("3.11"))); got != "uv_tool.cowsay:update" {
			t.Fatalf("got %s", got)
		}
		if got := line(); !strings.HasPrefix(got, "pycowsay v0.0.0.2 [CPython "+system+".") {
			t.Fatalf("uv tool list: %q", got)
		}
	})
}
