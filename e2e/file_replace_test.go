package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// fileReplaceFixture writes content to path on the host, byte for byte, as
// a fixture that is removed after the test.
func fileReplaceFixture(h *host, path, content string) {
	h.t.Helper()
	h.fixture("echo '"+base64.StdEncoding.EncodeToString([]byte(content))+"' | base64 -d > "+path, "rm -f "+path)
}

// fileReplaceApplyErr plans and applies g, and returns the apply's error.
func fileReplaceApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// fileReplaceContent fails the test unless the file at path holds want.
func fileReplaceContent(t *testing.T, h *host, path, want string) {
	t.Helper()
	if got := h.sh("cat " + path); got != want {
		t.Fatalf("%s: %q, want %q", path, got, want)
	}
}

const fileReplaceSSHD = "Port 22\n#PermitRootLogin prohibit-password\nPasswordAuthentication yes\nUsePAM yes\n"

func TestFileReplaceLifecycle(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-replace.conf"
		fileReplaceFixture(h, path, fileReplaceSSHD)
		h.sh("chmod 0640 " + path + " && chown daemon:daemon " + path)
		if h.selinux() {
			h.sh("chcon -t net_conf_t " + path)
		}
		kept := func() {
			t.Helper()
			if got := h.sh("stat -c '%a %U %G' " + path); got != "640 daemon daemon\n" {
				t.Fatalf("metadata: %q", got)
			}
			if h.selinux() && !strings.Contains(h.sh("stat -c %C "+path), ":net_conf_t:") {
				t.Fatalf("label lost: %s", h.sh("stat -c %C "+path))
			}
		}
		cfg := func(replacement string) *graph.Graph {
			return h.graph(`
file_replace "root" {
  path        = "/etc/tend-replace.conf"
  regexp      = "^#?PermitRootLogin .*$"
  replacement = "` + replacement + `"
}`)
		}

		p := h.apply(cfg("PermitRootLogin no"))
		c := p.Changes[0]
		if got := summary(p); got != "file_replace.root:create" {
			t.Fatalf("got %s", got)
		}
		if c.ID != `/etc/tend-replace.conf: /^#?PermitRootLogin .*$/ -> "PermitRootLogin no"` {
			t.Fatalf("id %q", c.ID)
		}
		if len(c.Diff) != 1 || c.Diff[0].Attr != "pending" || fmt.Sprint(c.Diff[0].Old, c.Diff[0].New) != "1 0" {
			t.Fatalf("diff: %+v", c.Diff)
		}
		if !strings.Contains(c.TextDiff, "\n-#PermitRootLogin prohibit-password\n+PermitRootLogin no\n") {
			t.Fatalf("text diff: %q", c.TextDiff)
		}
		fileReplaceContent(t, h, path, "Port 22\nPermitRootLogin no\nPasswordAuthentication yes\nUsePAM yes\n")
		kept()

		// The setting changed back by hand is drift, and the apply replaces
		// it again.
		h.sh("printf 'Port 22\\nPermitRootLogin yes\\nPasswordAuthentication yes\\nUsePAM yes\\n' > " + path)
		p = h.plan(cfg("PermitRootLogin no"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "pending" || fmt.Sprint(p.Drift[0].Diff[0].Old, p.Drift[0].Diff[0].New) != "0 1" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		if got := summary(p); got != "file_replace.root:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(cfg("PermitRootLogin no"))
		fileReplaceContent(t, h, path, "Port 22\nPermitRootLogin no\nPasswordAuthentication yes\nUsePAM yes\n")

		// Other text is someone else's: no drift.
		h.sh("echo 'Banner none' >> " + path)
		if p := h.plan(cfg("PermitRootLogin no")); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}

		p = h.apply(cfg("PermitRootLogin prohibit-password"))
		if len(p.Changes) != 1 || p.Changes[0].Action != engine.Replace {
			t.Fatalf("plan: %+v", p.Changes)
		}
		fileReplaceContent(t, h, path, "Port 22\nPermitRootLogin prohibit-password\nPasswordAuthentication yes\nUsePAM yes\nBanner none\n")
		kept()

		// Removing it needs no decision, and leaves the text.
		if got := summary(h.apply(h.graph(""))); got != "file_replace.root:delete" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, "Port 22\nPermitRootLogin prohibit-password\nPasswordAuthentication yes\nUsePAM yes\nBanner none\n")
		kept()
	})
}

func TestFileReplaceKeepsOtherEdits(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-replace-edits.conf"
		fileReplaceFixture(h, path, fileReplaceSSHD)
		root := `
file_replace "root" {
  path        = "/etc/tend-replace-edits.conf"
  regexp      = "^#?PermitRootLogin .*$"
  replacement = "PermitRootLogin no"
}`
		pass := `
file_replace "pass" {
  path        = "/etc/tend-replace-edits.conf"
  regexp      = "^PasswordAuthentication yes$"
  replacement = "PasswordAuthentication no"
}`
		h.apply(h.graph(root + pass))
		fileReplaceContent(t, h, path, "Port 22\nPermitRootLogin no\nPasswordAuthentication no\nUsePAM yes\n")

		// Edits by hand around the replaced lines are no drift.
		const edited = "Port 2222\nPermitRootLogin no\nMaxAuthTries 3\nPasswordAuthentication no\nUsePAM yes\nBanner none\n"
		h.sh("printf '" + strings.ReplaceAll(edited, "\n", "\\n") + "' > " + path)
		if p := h.plan(h.graph(root + pass)); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}

		// Removing one leaves the file as it is, and the other in charge of
		// its line.
		if got := summary(h.apply(h.graph(root))); got != "file_replace.pass:delete" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, edited)
	})
}

// A new replacement or regexp works on the file as the old one left it.
func TestFileReplaceChange(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-replace.sources"
		const deb822 = "Types: deb\nURIs: http://deb.debian.org/debian\nSuites: trixie trixie-updates\nComponents: main\n\n" +
			"Types: deb\nURIs: http://deb.debian.org/debian-security\nSuites: trixie-security\nComponents: main\n"
		fileReplaceFixture(h, path, deb822)
		cfg := func(regexp, mirror string) *graph.Graph {
			return h.graph(`
file_replace "mirror" {
  path        = "/etc/tend-replace.sources"
  regexp      = "` + regexp + `"
  replacement = "` + mirror + `"
}`)
		}
		h.apply(cfg(`deb\\.debian\\.org`, "mirror1.example.com"))
		mirror1 := strings.ReplaceAll(deb822, "deb.debian.org", "mirror1.example.com")
		fileReplaceContent(t, h, path, mirror1)

		// The regexp does not match what it wrote: that stays.
		if got := summary(h.apply(cfg(`deb\\.debian\\.org`, "mirror2.example.com"))); got != "file_replace.mirror:replace" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, mirror1)

		h.apply(cfg(`(deb\\.debian\\.org|mirror1\\.example\\.com)`, "mirror2.example.com"))
		fileReplaceContent(t, h, path, strings.ReplaceAll(deb822, "deb.debian.org", "mirror2.example.com"))
	})
}

func TestFileReplaceDeletesLines(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-replace-known_hosts"
		fileReplaceFixture(h, path, "new.host.name ssh-ed25519 AAAA1\nold.host.name ssh-ed25519 AAAA2\nother.host ssh-rsa AAAA3\n")
		g := h.graph(`
file_replace "old" {
  path        = "/etc/tend-replace-known_hosts"
  regexp      = "^old\\.host\\.name[^\\n]*\\n"
  replacement = ""
}`)
		if got := summary(h.apply(g)); got != "file_replace.old:create" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, "new.host.name ssh-ed25519 AAAA1\nother.host ssh-rsa AAAA3\n")

		h.apply(h.graph(""))
		fileReplaceContent(t, h, path, "new.host.name ssh-ed25519 AAAA1\nother.host ssh-rsa AAAA3\n")
	})
}

// TestFileReplaceEtcHosts edits the host's own /etc/hosts, which containers
// bind-mount: it cannot be renamed over, so it is written in place. A Mac has no
// bind mounts, and its /etc/hosts is not the tests' to change.
func TestFileReplaceEtcHosts(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("echo '10.0.0.1 old.host.name old' >> /etc/hosts",
			"grep -vxE '10.0.0.1 (old|new).host.name old' /etc/hosts > /tmp/tend-hosts; cat /tmp/tend-hosts > /etc/hosts; rm -f /tmp/tend-hosts")
		g := h.graph(`
file_replace "hosts" {
  path        = "/etc/hosts"
  regexp      = "(\\s+)old\\.host\\.name(\\s+.*)?$"
  replacement = "$${1}new.host.name$${2}"
}`)
		if got := summary(h.apply(g)); got != "file_replace.hosts:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("grep -c '^10.0.0.1 new.host.name old$' /etc/hosts; grep -c old.host.name /etc/hosts || true"); got != "1\n0\n" {
			t.Fatalf("hosts: %s", h.sh("cat /etc/hosts"))
		}
	})
}

func TestFileReplaceInputs(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		inputs := []struct {
			name, orig, attrs, want string
		}{
			{"single", "name='old'\n", `regexp = "'old'"` + "\n" + `replacement = "'new'"`, "name='new'\n"},
			{"double", "name=\"old\"\n", `regexp = "\"old\""` + "\n" + `replacement = "\"new\""`, "name=\"new\"\n"},
			{"slash_amp", "path=/usr/lib\n", `regexp = "/usr/lib"` + "\n" + `replacement = "/opt/lib & /srv"`, "path=/opt/lib & /srv\n"},
			{"backslash", "re=a.b\n", `regexp = "a\\.b"` + "\n" + `replacement = "a\\.b\\d"`, "re=a\\.b\\d\n"},
			{"dollar", "price=10\n", `regexp = "^price=(\\d+)$"` + "\n" + `replacement = "price=$${1}$$"`, "price=10$\n"},
			{"icase", "PERMITROOTLOGIN yes\n", `regexp = "(?i)^permitrootlogin .*$"` + "\n" + `replacement = "PermitRootLogin no"`, "PermitRootLogin no\n"},
			{"dotall", "[a]\nx=1\ny=2\n[b]\nz=3\n", `regexp = "(?s)\\[a\\]\\n.*?\\n\\[b\\]"` + "\n" + `replacement = "[a]\n[b]"`, "[a]\n[b]\nz=3\n"},
			{"crlf", "A=1\r\nB=2\r\n", `regexp = "^A=[^\\r\\n]*"` + "\n" + `replacement = "A=9"`, "A=9\r\nB=2\r\n"},
			{"noeol", "a=1", `regexp = "^a=1$"` + "\n" + `replacement = "a=2"`, "a=2"},
			{"nomatch", "a=1\n", `regexp = "^b=.*$"` + "\n" + `replacement = "b=2"`, "a=1\n"},
		}
		var cfg strings.Builder
		for _, in := range inputs {
			fileReplaceFixture(h, "/etc/tend-replace-in-"+in.name, in.orig)
			fmt.Fprintf(&cfg, "file_replace %q {\npath = \"/etc/tend-replace-in-%s\"\n%s\n}\n", in.name, in.name, in.attrs)
		}
		// A link: the file it points to is edited, and the link stays.
		fileReplaceFixture(h, "/etc/tend-replace-in-target", "a=0\n")
		h.fixture("ln -s tend-replace-in-target /etc/tend-replace-in-link", "rm -f /etc/tend-replace-in-link")
		cfg.WriteString("file_replace \"link\" {\npath = \"/etc/tend-replace-in-link\"\nregexp = \"^a=0$\"\nreplacement = \"a=1\"\n}\n")
		nomatch := h.sh("stat -c '%i %Y' /etc/tend-replace-in-nomatch")

		p := h.apply(h.graph(cfg.String()))
		for _, c := range p.Changes {
			if c.Action != engine.Create || c.Adopt {
				t.Errorf("%s: %+v", c.Address, c)
			}
			if c.Address == "file_replace.nomatch" && (len(c.Diff) != 0 || c.TextDiff != "") {
				t.Errorf("nomatch: %+v", c)
			}
		}
		for _, in := range inputs {
			if got := h.sh("cat /etc/tend-replace-in-" + in.name); got != in.want {
				t.Errorf("%s: %q, want %q", in.name, got, in.want)
			}
		}
		if got := h.sh("readlink /etc/tend-replace-in-link; cat /etc/tend-replace-in-target"); got != "tend-replace-in-target\na=1\n" {
			t.Errorf("link: %q", got)
		}
		// Nothing to replace: nothing written.
		if got := h.sh("stat -c '%i %Y' /etc/tend-replace-in-nomatch"); got != nomatch {
			t.Errorf("nomatch written: %q, was %q", got, nomatch)
		}
	})
}

func TestFileReplaceSensitive(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-redis.conf"
		fileReplaceFixture(h, path, "bind 127.0.0.1\nrequirepass old\n")
		cfg := func(sensitive bool) *graph.Graph {
			return h.graph(fmt.Sprintf(`
file_replace "pass" {
  path        = "/etc/tend-redis.conf"
  regexp      = "^requirepass .*$"
  replacement = "requirepass s3cret-tend"
  sensitive   = %v
}`, sensitive))
		}
		g := cfg(true)
		p := h.plan(g)
		c := p.Changes[0]
		if summary(p) != "file_replace.pass:create" || !c.Sensitive || c.TextDiff != "" ||
			!regexp.MustCompile(`^/etc/tend-redis.conf: /\^requirepass \.\*\$/ -> sha256:[0-9a-f]{64}$`).MatchString(c.ID) {
			t.Fatalf("plan: %+v", c)
		}
		raw, _ := json.Marshal(p)
		if strings.Contains(string(raw), "s3cret") {
			t.Fatalf("plan shows the secret: %s", raw)
		}
		h.apply(g)
		fileReplaceContent(t, h, path, "bind 127.0.0.1\nrequirepass s3cret-tend\n")

		// sensitive is in the ID: toggling it replaces the resource, and
		// changes nothing on the host.
		for _, sensitive := range []bool{false, true} {
			if got := summary(h.apply(cfg(sensitive))); got != "file_replace.pass:replace" {
				t.Fatalf("sensitive = %v: got %s", sensitive, got)
			}
			fileReplaceContent(t, h, path, "bind 127.0.0.1\nrequirepass s3cret-tend\n")
		}
	})
}

func TestFileReplaceRefusals(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-replace-refuse.conf"
		const orig = "abc\nListenAddress 1.2.3.4\n"
		fileReplaceFixture(h, path, orig)
		planErr := func(src string) error {
			t.Helper()
			_, err := h.target.Plan(context.Background(), h.graph(src))
			return err
		}

		// A regexp that matches what it writes never converges.
		for _, src := range []string{`
file_replace "quote" {
  path        = "/etc/tend-replace-refuse.conf"
  regexp      = "^(.+)$"
  replacement = "\"$1\""
}`, `
file_replace "listen" {
  path        = "/etc/tend-replace-refuse.conf"
  regexp      = "^(?P<dctv>ListenAddress[ ]+)(?P<host>[^\\n]+)$"
  replacement = "#$${dctv}$${host}\n$${dctv}0.0.0.0"
}`} {
			if err := planErr(src); err == nil || !strings.Contains(err.Error(), path+": replacing again would turn") {
				t.Fatalf("err = %v", err)
			}
		}
		fileReplaceContent(t, h, path, orig)

		// A directory fails the plan.
		if err := planErr(`
file_replace "dir" {
  path        = "/etc"
  regexp      = "a"
  replacement = "b"
}`); err == nil || !strings.Contains(err.Error(), "/etc is not a regular file") {
			t.Fatalf("err = %v", err)
		}

		// Two resources with one ID fail the plan.
		if err := planErr(`
file_replace "a" {
  path        = "/etc/tend-replace-refuse.conf"
  regexp      = "^abc$"
  replacement = "x"
}
file_replace "b" {
  path        = "/etc/tend-replace-refuse.conf"
  regexp      = "^abc$"
  replacement = "x"
}`); err == nil || !strings.Contains(err.Error(), "file_replace.a and file_replace.b both manage file_replace") {
			t.Fatalf("err = %v", err)
		}

		// A missing file plans a create, and the apply fails.
		h.fixture("true", "rm -f /etc/tend-replace-missing.conf")
		g := h.graph(`
file_replace "missing" {
  path        = "/etc/tend-replace-missing.conf"
  regexp      = "a"
  replacement = "b"
}`)
		if got := summary(h.plan(g)); got != "file_replace.missing:create" {
			t.Fatalf("got %s", got)
		}
		if err := fileReplaceApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "/etc/tend-replace-missing.conf does not exist: make the resource that provides it run first (depends_on)") {
			t.Fatalf("err = %v", err)
		}
		if h.exists("/etc/tend-replace-missing.conf") {
			t.Fatal("file created")
		}
	})
}

func TestFileReplaceValidate(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-replace-validate.conf"
		const orig = "PermitRootLogin yes\n"
		fileReplaceFixture(h, path, orig)
		cfg := func(validate string) *graph.Graph {
			return h.graph(`
file_replace "root" {
  path        = "/etc/tend-replace-validate.conf"
  regexp      = "^PermitRootLogin .*$"
  replacement = "PermitRootLogin no"
  validate    = "` + validate + `"
}`)
		}
		// A rejected create writes nothing and leaves nothing behind.
		if err := fileReplaceApplyErr(h, cfg("grep -q never %s")); err == nil || !strings.Contains(err.Error(), "validate "+path) {
			t.Fatalf("err = %v", err)
		}
		fileReplaceContent(t, h, path, orig)
		if got := h.sh("ls -A /etc | grep -F tend-replace-validate"); got != "tend-replace-validate.conf\n" {
			t.Fatalf("left in /etc: %q", got)
		}

		if got := summary(h.apply(cfg("grep -q '^PermitRootLogin no$' %s"))); got != "file_replace.root:create" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, "PermitRootLogin no\n")

		if !h.shared {
			return // no sudo in the container images
		}
		// A real checker of a file only root can read; visudo may look at the
		// mode too. The Mac's own sudo does not read the file.
		sudoers := "/etc/sudoers.d/tend-replace"
		if h.mac {
			sudoers = h.scratch("sudoers") + "/tend-replace"
		}
		h.fixture("printf 'Defaults:root !requiretty\\n' > "+sudoers+" && chmod 0440 "+sudoers, "rm -f "+sudoers)
		tty := func(replacement string) *graph.Graph {
			return h.graph(`
file_replace "tty" {
  path        = "` + sudoers + `"
  regexp      = "^Defaults:root !requiretty$"
  replacement = "` + replacement + `"
  validate    = "visudo -cf %s"
}`)
		}
		if err := fileReplaceApplyErr(h, tty("Defaults:root =")); err == nil || !strings.Contains(err.Error(), "validate "+sudoers) {
			t.Fatalf("visudo: err = %v", err)
		}
		fileReplaceContent(t, h, sudoers, "Defaults:root !requiretty\n")
		h.apply(tty("Defaults:root passwd_tries=2"))
		fileReplaceContent(t, h, sudoers, "Defaults:root passwd_tries=2\n")
		if got := h.sh("stat -c '%a %U %G' " + sudoers); got != "440 root "+h.group("root")+"\n" {
			t.Fatalf("metadata: %q", got)
		}
		h.sh("visudo -c")
	})
}

// TestFileReplaceOnAFileFromAnEarlierResource replaces text in a file that
// an earlier resource of the same apply makes.
func TestFileReplaceOnAFileFromAnEarlierResource(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-late.conf"
		h.fixture("true", "rm -f "+path)
		maker := `
exec "make" {
  command = "printf 'a=1\\n' > /etc/tend-late.conf"
  creates = "/etc/tend-late.conf"
  undo    = "rm -f /etc/tend-late.conf"
}`
		g := h.graph(maker + `
file_replace "late" {
  path        = "/etc/tend-late.conf"
  regexp      = "^a=1$"
  replacement = "a=2"
  depends_on  = [exec.make]
}`)
		if got := summary(h.apply(g)); got != "exec.make:create file_replace.late:create" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, "a=2\n")

		if got := summary(h.apply(h.graph(maker))); got != "file_replace.late:delete" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, "a=2\n")

		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("file left")
		}
	})
}

func TestFileReplaceLoginDefs(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.fixture("cp -p /etc/login.defs /etc/tend-replace-login.defs",
			"cat /etc/tend-replace-login.defs > /etc/login.defs && rm -f /etc/tend-replace-login.defs")
		var label string
		if h.selinux() {
			label = h.sh("stat -c %C /etc/login.defs")
		}
		g := h.graph(`
file_replace "max_days" {
  path        = "/etc/login.defs"
  regexp      = "^PASS_MAX_DAYS[ \\t]+\\S+$"
  replacement = "PASS_MAX_DAYS\t90"
}`)
		if got := summary(h.apply(g)); got != "file_replace.max_days:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("grep '^PASS_MAX_DAYS' /etc/login.defs"); got != "PASS_MAX_DAYS\t90\n" {
			t.Fatalf("login.defs: %q", got)
		}
		if h.selinux() {
			if got := h.sh("stat -c %C /etc/login.defs"); got != label {
				t.Fatalf("label %s, was %s", got, label)
			}
		}
	})
}

// A directory that purges keeps the file a file_replace edits, also when
// the file_replace reaches it through a symlink outside the directory.
func TestFileReplacePurgeKeepsLinkedFile(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.fixture("mkdir /etc/tend-replace-dir && printf 'a=1\\n' > /etc/tend-replace-dir/direct.conf && "+
			"printf 'b=1\\n' > /etc/tend-replace-dir/linked.conf && printf 'c=1\\n' > /etc/tend-replace-dir/stray.conf && "+
			"ln -s tend-replace-dir/linked.conf /etc/tend-replace-link.conf",
			"rm -rf /etc/tend-replace-dir /etc/tend-replace-link.conf")
		g := h.graph(`
directory "d" {
  path            = "/etc/tend-replace-dir"
  purge_unmanaged = true
}
file_replace "direct" {
  path        = "/etc/tend-replace-dir/direct.conf"
  regexp      = "^a=1$"
  replacement = "a=2"
  depends_on  = [directory.d]
}
file_replace "linked" {
  path        = "/etc/tend-replace-link.conf"
  regexp      = "^b=1$"
  replacement = "b=2"
  depends_on  = [directory.d]
}`)
		p := h.plan(g)
		for _, c := range p.Changes {
			if c.Address == "directory.d" && fmt.Sprint(c.Diff) != "[{unmanaged [stray.conf] <nil>}]" {
				t.Fatalf("directory.d: %+v", c.Diff)
			}
		}
		h.apply(g)
		fileReplaceContent(t, h, "/etc/tend-replace-dir/direct.conf", "a=2\n")
		fileReplaceContent(t, h, "/etc/tend-replace-dir/linked.conf", "b=2\n")
		if h.exists("/etc/tend-replace-dir/stray.conf") {
			t.Fatal("stray.conf not purged")
		}
	})
}
