package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// fileReplaceFixture writes content to path on the host, byte for byte, as
// a fixture that is removed after the test.
func fileReplaceFixture(h *host, path, content string) {
	h.t.Helper()
	h.fixture("echo '"+base64.StdEncoding.EncodeToString([]byte(content))+"' | base64 -d > "+path, "rm -f "+path)
}

// fileReplaceApply plans and applies g, and returns the apply's error and
// the messages resources logged.
func fileReplaceApply(h *host, g *graph.Graph) ([]string, error) {
	h.t.Helper()
	var logs []string
	_, err := h.target.Apply(context.Background(), g, h.plan(g), func(e engine.Event) {
		if e.Kind == "log" {
			logs = append(logs, e.Message)
		}
	})
	return logs, err
}

// fileReplaceContent fails the test unless the file at path holds want.
func fileReplaceContent(t *testing.T, h *host, path, want string) {
	t.Helper()
	if got := h.sh("cat " + path); got != want {
		t.Fatalf("%s: %q, want %q", path, got, want)
	}
}

// fileReplaceNoBackups fails the test if tend keeps a backup of a file
// named base.
func fileReplaceNoBackups(t *testing.T, h *host, base string) {
	t.Helper()
	if got := h.sh("ls -A /var/lib/tend/backups 2>/dev/null | grep -F -- '-" + base + "' || true"); got != "" {
		t.Fatalf("backups left: %q", got)
	}
}

const fileReplaceSSHD = "Port 22\n#PermitRootLogin prohibit-password\nPasswordAuthentication yes\nUsePAM yes\n"

func TestFileReplaceLifecycle(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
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
		if got := summary(p); got != "file_replace.root:create(adopt)" {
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

		// A new replacement puts the original back first, then replaces it.
		p = h.apply(cfg("PermitRootLogin prohibit-password"))
		if len(p.Changes) != 1 || p.Changes[0].Action != engine.Replace {
			t.Fatalf("plan: %+v", p.Changes)
		}
		fileReplaceContent(t, h, path, "Port 22\nPermitRootLogin prohibit-password\nPasswordAuthentication yes\nUsePAM yes\nBanner none\n")
		kept()

		if got := summary(h.apply(h.graph(""))); got != "file_replace.root:delete" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, fileReplaceSSHD+"Banner none\n")
		kept()
		fileReplaceNoBackups(t, h, "tend-replace.conf")
	})
}

func TestFileReplaceKeepsOtherEdits(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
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
		if got := summary(h.apply(h.graph(root + pass))); got != "file_replace.pass:create(adopt) file_replace.root:create(adopt)" &&
			got != "file_replace.root:create(adopt) file_replace.pass:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, "Port 22\nPermitRootLogin no\nPasswordAuthentication no\nUsePAM yes\n")

		// Edits by hand around the replaced lines are no drift.
		h.sh("printf 'Port 2222\\nPermitRootLogin no\\nMaxAuthTries 3\\nPasswordAuthentication no\\nUsePAM yes\\nBanner none\\n' > " + path)
		if p := h.plan(h.graph(root + pass)); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}

		// Removing one puts back only its line.
		if got := summary(h.apply(h.graph(root))); got != "file_replace.pass:delete" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, "Port 2222\nPermitRootLogin no\nMaxAuthTries 3\nPasswordAuthentication yes\nUsePAM yes\nBanner none\n")

		// A replaced line edited by hand no longer matches: no drift, and
		// removal leaves it as it is.
		h.sh("sed 's/^PermitRootLogin no$/# PermitRootLogin no/' " + path + " > /tmp/tend-replace && cat /tmp/tend-replace > " + path + " && rm /tmp/tend-replace")
		if p := h.plan(h.graph(root)); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}
		logs, err := fileReplaceApply(h, h.graph(""))
		if err != nil {
			t.Fatal(err)
		}
		fileReplaceContent(t, h, path, "Port 2222\n# PermitRootLogin no\nMaxAuthTries 3\nPasswordAuthentication yes\nUsePAM yes\nBanner none\n")
		if want := path + `: did not put back "#PermitRootLogin prohibit-password": "PermitRootLogin no", which tend wrote there, was changed since`; len(logs) != 1 || logs[0] != want {
			t.Fatalf("logs: %q, want %q", logs, want)
		}
		fileReplaceNoBackups(t, h, "tend-replace-edits.conf")
	})
}

func TestFileReplaceChangeUndoesFirst(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const sources = "/etc/tend-replace.sources"
		const deb822 = "Types: deb\nURIs: http://deb.debian.org/debian\nSuites: trixie trixie-updates\nComponents: main\n\n" +
			"Types: deb\nURIs: http://deb.debian.org/debian-security\nSuites: trixie-security\nComponents: main\n"
		const root = "/etc/tend-replace-root.conf"
		fileReplaceFixture(h, sources, deb822)
		fileReplaceFixture(h, root, "PermitRootLogin yes\n")
		cfg := func(mirror, rootRegexp string) *graph.Graph {
			return h.graph(`
file_replace "mirror" {
  path        = "/etc/tend-replace.sources"
  regexp      = "deb\\.debian\\.org"
  replacement = "` + mirror + `"
}
file_replace "root" {
  path        = "/etc/tend-replace-root.conf"
  regexp      = "` + rootRegexp + `"
  replacement = "PermitRootLogin no"
}`)
		}
		h.apply(cfg("mirror1.example.com", "^PermitRootLogin .*$"))
		fileReplaceContent(t, h, sources, strings.ReplaceAll(deb822, "deb.debian.org", "mirror1.example.com"))
		fileReplaceContent(t, h, root, "PermitRootLogin no\n")

		// The new replacement would match nothing in tend's own output: the
		// old one puts deb.debian.org back first.
		g := cfg("mirror2.example.com", "^PermitRootLogin .*$")
		p := h.plan(g)
		if len(p.Changes) != 1 || p.Changes[0].Action != engine.Replace || p.Changes[0].OldID != `/etc/tend-replace.sources: /deb\.debian\.org/ -> "mirror1.example.com"` {
			t.Fatalf("plan: %+v", p.Changes)
		}
		var events []string
		if _, err := h.target.Apply(context.Background(), g, p, func(e engine.Event) {
			if e.Kind == "start" {
				events = append(events, e.Address+":"+string(e.Action))
			}
		}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(events, " "); got != "file_replace.mirror:delete file_replace.mirror:replace" {
			t.Fatalf("events: %s", got)
		}
		if again := h.plan(g); !again.Empty() || again.HasDrift() {
			t.Fatalf("not converged: %+v", again)
		}
		fileReplaceContent(t, h, sources, strings.ReplaceAll(deb822, "deb.debian.org", "mirror2.example.com"))

		// The new regexp also matches tend's own line: the new resource must
		// take the original as its original, not tend's line.
		p = h.apply(cfg("mirror2.example.com", "^#?PermitRootLogin .*$"))
		if summary(p) != "file_replace.root:replace(adopt)" {
			t.Fatalf("got %s", summary(p))
		}
		fileReplaceContent(t, h, root, "PermitRootLogin no\n")

		h.apply(h.graph(""))
		fileReplaceContent(t, h, sources, deb822)
		fileReplaceContent(t, h, root, "PermitRootLogin yes\n")
		fileReplaceNoBackups(t, h, "tend-replace.sources")
		fileReplaceNoBackups(t, h, "tend-replace-root.conf")
	})
}

func TestFileReplaceDeletesLines(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const path = "/etc/tend-replace-known_hosts"
		const orig = "new.host.name ssh-ed25519 AAAA1\nold.host.name ssh-ed25519 AAAA2\nother.host ssh-rsa AAAA3\n"
		fileReplaceFixture(h, path, orig)
		g := h.graph(`
file_replace "old" {
  path        = "/etc/tend-replace-known_hosts"
  regexp      = "^old\\.host\\.name[^\\n]*\\n"
  replacement = ""
}`)
		if got := summary(h.apply(g)); got != "file_replace.old:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, "new.host.name ssh-ed25519 AAAA1\nother.host ssh-rsa AAAA3\n")

		h.sh("echo 'added.host ssh-ed25519 AAAA4' >> " + path)
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}
		// The deleted line comes back where it was; the added one stays.
		h.apply(h.graph(""))
		fileReplaceContent(t, h, path, orig+"added.host ssh-ed25519 AAAA4\n")
	})
}

// TestFileReplaceEtcHosts edits the host's own /etc/hosts, which containers
// bind-mount: it cannot be renamed over, so it is written in place.
func TestFileReplaceEtcHosts(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("echo '10.0.0.1 old.host.name old' >> /etc/hosts",
			"grep -vx '10.0.0.1 old.host.name old' /etc/hosts > /tmp/tend-hosts; cat /tmp/tend-hosts > /etc/hosts; rm -f /tmp/tend-hosts")
		before := h.sh("sha256sum /etc/hosts")
		g := h.graph(`
file_replace "hosts" {
  path        = "/etc/hosts"
  regexp      = "(\\s+)old\\.host\\.name(\\s+.*)?$"
  replacement = "$${1}new.host.name$${2}"
}`)
		if got := summary(h.apply(g)); got != "file_replace.hosts:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("grep -c '^10.0.0.1 new.host.name old$' /etc/hosts; grep -c old.host.name /etc/hosts || true"); got != "1\n0\n" {
			t.Fatalf("hosts: %s", h.sh("cat /etc/hosts"))
		}
		h.apply(h.graph(""))
		if got := h.sh("sha256sum /etc/hosts"); got != before {
			t.Fatalf("not restored: %s", h.sh("cat /etc/hosts"))
		}
	})
}

func TestFileReplaceInputs(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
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
		nomatch := h.sh("stat -c '%i %y' /etc/tend-replace-in-nomatch")

		p := h.apply(h.graph(cfg.String()))
		for _, c := range p.Changes {
			if c.Action != engine.Create || !c.Adopt {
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
		// Nothing to replace: nothing written, nothing backed up.
		if got := h.sh("stat -c '%i %y' /etc/tend-replace-in-nomatch"); got != nomatch {
			t.Errorf("nomatch written: %q, was %q", got, nomatch)
		}
		fileReplaceNoBackups(t, h, "tend-replace-in-nomatch")
		if t.Failed() {
			t.FailNow()
		}

		h.apply(h.graph(""))
		for _, in := range inputs {
			if got := h.sh("cat /etc/tend-replace-in-" + in.name); got != in.orig {
				t.Errorf("%s restored: %q, want %q", in.name, got, in.orig)
			}
		}
		if got := h.sh("readlink /etc/tend-replace-in-link; cat /etc/tend-replace-in-target"); got != "tend-replace-in-target\na=0\n" {
			t.Errorf("link restored: %q", got)
		}
	})
}

func TestFileReplaceSensitive(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const path = "/etc/tend-redis.conf"
		const orig = "bind 127.0.0.1\nrequirepass old\n"
		fileReplaceFixture(h, path, orig)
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
		if summary(p) != "file_replace.pass:create(adopt)" || !c.Sensitive || c.TextDiff != "" ||
			!regexp.MustCompile(`^/etc/tend-redis.conf: /\^requirepass \.\*\$/ -> sha256:[0-9a-f]{64}$`).MatchString(c.ID) {
			t.Fatalf("plan: %+v", c)
		}
		raw, _ := json.Marshal(p)
		if strings.Contains(string(raw), "s3cret") {
			t.Fatalf("plan shows the secret: %s", raw)
		}
		h.apply(g)
		fileReplaceContent(t, h, path, "bind 127.0.0.1\nrequirepass s3cret-tend\n")

		// sensitive is in the ID: toggling it replaces the resource, which
		// puts the text back and replaces it again.
		for _, sensitive := range []bool{false, true} {
			if got := summary(h.apply(cfg(sensitive))); got != "file_replace.pass:replace(adopt)" {
				t.Fatalf("sensitive = %v: got %s", sensitive, got)
			}
			fileReplaceContent(t, h, path, "bind 127.0.0.1\nrequirepass s3cret-tend\n")
		}

		h.apply(h.graph(""))
		fileReplaceContent(t, h, path, orig)
		fileReplaceNoBackups(t, h, "tend-redis.conf")
	})
}

func TestFileReplaceRefusals(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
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
		if _, err := fileReplaceApply(h, g); err == nil || !strings.Contains(err.Error(), "/etc/tend-replace-missing.conf does not exist: make the resource that provides it run first (depends_on)") {
			t.Fatalf("err = %v", err)
		}
		if h.exists("/etc/tend-replace-missing.conf") {
			t.Fatal("file created")
		}
	})
}

func TestFileReplaceValidate(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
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
		if _, err := fileReplaceApply(h, cfg("grep -q never %s")); err == nil || !strings.Contains(err.Error(), "validate "+path) {
			t.Fatalf("err = %v", err)
		}
		fileReplaceContent(t, h, path, orig)
		if got := h.sh("ls -A /etc | grep -F tend-replace-validate"); got != "tend-replace-validate.conf\n" {
			t.Fatalf("left in /etc: %q", got)
		}
		fileReplaceNoBackups(t, h, "tend-replace-validate.conf")

		if got := summary(h.apply(cfg("grep -q '^PermitRootLogin no$' %s"))); got != "file_replace.root:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, "PermitRootLogin no\n")

		// The removal is validated too: rejected, it writes nothing.
		if _, err := fileReplaceApply(h, h.graph("")); err == nil || !strings.HasSuffix(err.Error(), `or set lifecycle { on_remove = "forget" }`) {
			t.Fatalf("err = %v", err)
		}
		fileReplaceContent(t, h, path, "PermitRootLogin no\n")

		// A validate that accepts both changes nothing on the host, and the
		// removal goes through.
		h.apply(cfg("grep -q PermitRootLogin %s"))
		h.apply(h.graph(""))
		fileReplaceContent(t, h, path, orig)
		fileReplaceNoBackups(t, h, "tend-replace-validate.conf")
	})
}

// TestFileReplaceOnAFileFromAnEarlierResource replaces text in a file that
// an earlier resource of the same apply makes: the resource is created, not
// adopted, and removing it still puts the text back.
func TestFileReplaceOnAFileFromAnEarlierResource(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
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
		fileReplaceContent(t, h, path, "a=1\n")

		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("file left")
		}
	})
}

func TestFileReplaceLoginDefs(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("cp -p /etc/login.defs /etc/tend-replace-login.defs",
			"cat /etc/tend-replace-login.defs > /etc/login.defs && rm -f /etc/tend-replace-login.defs")
		sum := func(path string) string {
			return strings.Fields(h.sh("sha256sum " + path))[0]
		}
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
		if got := summary(h.apply(g)); got != "file_replace.max_days:create(adopt)" {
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
		h.apply(h.graph(""))
		if sum("/etc/login.defs") != sum("/etc/tend-replace-login.defs") {
			t.Fatal("login.defs not restored")
		}
		if h.selinux() {
			if got := h.sh("stat -c %C /etc/login.defs"); got != label {
				t.Fatalf("label %s, was %s", got, label)
			}
		}
	})
}

// A last line without a line break: an editor that adds the final line
// break when it saves, or a line appended after it, changes none of tend's
// text, so removal puts the original back. A last line edited into text
// that starts with the original was changed, and is left and logged.
func TestFileReplaceLastLine(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fileReplaceFixture(h, "/etc/tend-replace-eol1.conf", "a=1\nPermitRootLogin yes")
		fileReplaceFixture(h, "/etc/tend-replace-eol2.conf", "a=1\nPermitRootLogin yes")
		fileReplaceFixture(h, "/etc/tend-replace-eol3.conf", "x\na=1")
		g := h.graph(`
file_replace "saved" {
  path        = "/etc/tend-replace-eol1.conf"
  regexp      = "^PermitRootLogin .*$"
  replacement = "PermitRootLogin no"
}
file_replace "appended" {
  path        = "/etc/tend-replace-eol2.conf"
  regexp      = "^PermitRootLogin .*$"
  replacement = "PermitRootLogin no"
}
file_replace "edited" {
  path        = "/etc/tend-replace-eol3.conf"
  regexp      = "^a=1$"
  replacement = "a=2"
}`)
		h.apply(g)
		fileReplaceContent(t, h, "/etc/tend-replace-eol1.conf", "a=1\nPermitRootLogin no")
		fileReplaceContent(t, h, "/etc/tend-replace-eol3.conf", "x\na=2")
		h.sh("printf '\\n' >> /etc/tend-replace-eol1.conf")
		h.sh("printf '\\nBanner none\\n' >> /etc/tend-replace-eol2.conf")
		h.sh("printf 'x\\na=10' > /etc/tend-replace-eol3.conf")
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}
		logs, err := fileReplaceApply(h, h.graph(""))
		if err != nil {
			t.Fatal(err)
		}
		fileReplaceContent(t, h, "/etc/tend-replace-eol1.conf", "a=1\nPermitRootLogin yes\n")
		fileReplaceContent(t, h, "/etc/tend-replace-eol2.conf", "a=1\nPermitRootLogin yes\nBanner none\n")
		fileReplaceContent(t, h, "/etc/tend-replace-eol3.conf", "x\na=10")
		if want := `/etc/tend-replace-eol3.conf: did not put back "a=1": "a=2", which tend wrote there, was changed since`; len(logs) != 1 || logs[0] != want {
			t.Fatalf("logs: %q, want %q", logs, want)
		}
	})
}

// A directory that purges keeps the file a file_replace edits, also when
// the file_replace reaches it through a symlink outside the directory.
func TestFileReplacePurgeKeepsLinkedFile(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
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
		h.apply(h.graph(""))
		fileReplaceContent(t, h, "/etc/tend-replace-dir/direct.conf", "a=1\n")
		fileReplaceContent(t, h, "/etc/tend-replace-link.conf", "b=1\n")
	})
}

// A file_replace that rewrites what another wrote on the same line lists
// it in depends_on: removing both undoes the later edit first and puts the
// original back.
func TestFileReplaceStackedOnOneLine(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const path = "/etc/tend-replace-stacked.conf"
		const orig = "Port 22\nPasswordAuthentication yes\nUsePAM yes\n"
		fileReplaceFixture(h, path, orig)
		h.apply(h.graph(`
file_replace "no" {
  path        = "/etc/tend-replace-stacked.conf"
  regexp      = "PasswordAuthentication yes"
  replacement = "PasswordAuthentication no"
}
file_replace "commented" {
  path        = "/etc/tend-replace-stacked.conf"
  regexp      = "^PasswordAuthentication"
  replacement = "#PasswordAuthentication"
  depends_on  = [file_replace.no]
}`))
		fileReplaceContent(t, h, path, "Port 22\n#PasswordAuthentication no\nUsePAM yes\n")
		logs, err := fileReplaceApply(h, h.graph(""))
		if err != nil {
			t.Fatal(err)
		}
		fileReplaceContent(t, h, path, orig)
		if len(logs) != 0 {
			t.Fatalf("logs: %q", logs)
		}
	})
}

// A hosts block list of 30000 lines, every one replaced, then a line in a
// hundred edited by hand: the removal takes about as long as the apply,
// puts back every line but those, and logs each of them.
func TestFileReplaceLargeFile(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const path = "/etc/tend-replace-big.hosts"
		h.fixture("i=0; while [ $i -lt 30000 ]; do echo \"0.0.0.0 ads$i.example.com\"; i=$((i+1)); done > "+path+
			" && sed 's/^0\\.0\\.0\\.0 \\(ads[0-9]*00\\.\\)/# 127.0.0.1 \\1/' "+path+" > "+path+".want",
			"rm -f "+path+" "+path+".want")
		g := h.graph(`
file_replace "big" {
  path        = "/etc/tend-replace-big.hosts"
  regexp      = "^0\\.0\\.0\\.0 "
  replacement = "127.0.0.1 "
}`)
		start := time.Now()
		h.apply(g)
		applied := time.Since(start)
		if got := h.sh("grep -c '^127\\.0\\.0\\.1 ' " + path); got != "30000\n" {
			t.Fatalf("%s lines replaced", got)
		}
		h.sh("sed 's/^\\(127\\.0\\.0\\.1 ads[0-9]*00\\.\\)/# \\1/' " + path + " > " + path + ".tmp && cat " + path + ".tmp > " + path + " && rm " + path + ".tmp")
		start = time.Now()
		logs, err := fileReplaceApply(h, h.graph(""))
		removed := time.Since(start)
		t.Logf("apply %v, removal %v", applied, removed)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := h.sh("sha256sum < "+path), h.sh("sha256sum < "+path+".want"); got != want {
			t.Fatal("not restored")
		}
		if len(logs) != 299 || logs[0] != path+`: did not put back "0.0.0.0 ads100.example.com": "127.0.0.1 ads100.example.com", which tend wrote there, was changed since` {
			t.Fatalf("%d logs, first %q", len(logs), logs[0])
		}
		if removed > 20*time.Second {
			t.Fatalf("removal took %v", removed)
		}
	})
}

// tend deleted a line in section [B]; [B] was then removed by hand. Neither
// neighbour of the line is left, so removal does not put it back, where it
// would become a setting of section [A], and says so.
func TestFileReplaceDeletedLineInRemovedSection(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const path = "/etc/tend-replace-sections.ini"
		fileReplaceFixture(h, path, "[A]\na=1\n[B]\nport=80\ndebug=true\ncolor=1\n[C]\nc=1\n")
		h.apply(h.graph(`
file_replace "debug" {
  path        = "/etc/tend-replace-sections.ini"
  regexp      = "^debug=true\\n"
  replacement = ""
}`))
		fileReplaceContent(t, h, path, "[A]\na=1\n[B]\nport=80\ncolor=1\n[C]\nc=1\n")
		h.sh("printf '[A]\\na=1\\n[C]\\nc=1\\n' > " + path)
		logs, err := fileReplaceApply(h, h.graph(""))
		if err != nil {
			t.Fatal(err)
		}
		fileReplaceContent(t, h, path, "[A]\na=1\n[C]\nc=1\n")
		if want := path + `: did not put back "debug=true", which tend deleted: the lines around it were changed since`; len(logs) != 1 || logs[0] != want {
			t.Fatalf("logs %q, want %q", logs, want)
		}
		fileReplaceNoBackups(t, h, "tend-replace-sections.ini")
	})
}

// The path is a symlink, pointed at another file after the apply, as
// update-alternatives or a resolv.conf manager does. Removal puts the text
// back in the file tend changed and never writes that file's original into
// the other one: with no apply in between, the other is left as it was;
// with one, it keeps what that apply's update wrote, as any update's.
func TestFileReplaceLinkRetargeted(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		for _, between := range []bool{false, true} {
			name := "tend-replace-alt"
			if between {
				name += "-applied"
			}
			a, b, link := "/etc/"+name+"-a.conf", "/etc/"+name+"-b.conf", "/etc/"+name+".conf"
			fileReplaceFixture(h, a, "mode=fast\nname=a\n")
			fileReplaceFixture(h, b, "mode=safe\nname=b\n")
			h.fixture("ln -s "+name+"-a.conf "+link, "rm -f "+link)
			g := h.graph(`
file_replace "mode" {
  path        = "` + link + `"
  regexp      = "^mode=.*$"
  replacement = "mode=tend"
}`)
			h.apply(g)
			fileReplaceContent(t, h, a, "mode=tend\nname=a\n")
			h.sh("ln -sfn " + name + "-b.conf " + link)
			wantB := "mode=safe\nname=b\n"
			if between {
				if got := summary(h.apply(g)); got != "file_replace.mode:update" {
					t.Fatalf("got %s", got)
				}
				wantB = "mode=tend\nname=b\n"
			}
			logs, err := fileReplaceApply(h, h.graph(""))
			if err != nil {
				t.Fatal(err)
			}
			fileReplaceContent(t, h, a, "mode=fast\nname=a\n")
			fileReplaceContent(t, h, b, wantB)
			if got := h.sh("readlink " + link); got != name+"-b.conf\n" {
				t.Fatalf("link: %q", got)
			}
			if len(logs) != 0 {
				t.Fatalf("logs: %q", logs)
			}
			fileReplaceNoBackups(t, h, name+".conf")
		}
	})
}

// lifecycle { on_remove = "forget" }, the way out the removal's validate
// message names: the text stays as tend left it, and tend keeps no copy of
// the original, which may hold an old secret.
func TestFileReplaceForget(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const path = "/etc/tend-replace-forget.conf"
		fileReplaceFixture(h, path, "requirepass old\n")
		h.apply(h.graph(`
file_replace "pass" {
  path        = "/etc/tend-replace-forget.conf"
  regexp      = "^requirepass .*$"
  replacement = "requirepass new"
  sensitive   = true
  lifecycle {
    on_remove = "forget"
  }
}`))
		if got := h.sh("ls -A /var/lib/tend/backups | grep -c -F -- '-tend-replace-forget.conf' || true"); got != "1\n" {
			t.Fatalf("backups after the apply: %q", got)
		}
		if got := summary(h.apply(h.graph(""))); got != "file_replace.pass:forget" {
			t.Fatalf("got %s", got)
		}
		fileReplaceContent(t, h, path, "requirepass new\n")
		fileReplaceNoBackups(t, h, "tend-replace-forget.conf")
	})
}
