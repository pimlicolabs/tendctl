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

// fileLineFixture writes content to path on the host, byte for byte, as a
// fixture that is removed after the test.
func fileLineFixture(h *host, path, content string) {
	h.t.Helper()
	h.fixture("echo '"+base64.StdEncoding.EncodeToString([]byte(content))+"' | base64 -d > "+path, "rm -f "+path)
}

// fileLineApplyErr plans and applies g, and returns the apply's error.
func fileLineApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

func TestFileLine(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-line.conf"
		const orig = "a=1\n# b\nc=3\n"
		fileLineFixture(h, path, orig)
		h.sh("chmod 0640 " + path + " && chown daemon:daemon " + path)
		cfg := func(line string) *graph.Graph {
			return h.graph(`
file_line "b" {
  path         = "/etc/tend-line.conf"
  regexp       = "^b="
  line         = "` + line + `"
  insert_after = "^a="
}`)
		}
		content := func(want string) {
			t.Helper()
			if got := h.sh("stat -c '%a %U %G' " + path + "; cat " + path); got != "640 daemon daemon\n"+want {
				t.Fatalf("file: %q, want %q", got, want)
			}
		}

		p := h.apply(cfg("b=2"))
		if got := summary(p); got != "file_line.b:create" {
			t.Fatalf("got %s", got)
		}
		if d := p.Changes[0].TextDiff; !strings.Contains(d, "\n+b=2\n") {
			t.Fatalf("text diff: %q", d)
		}
		content("a=1\nb=2\n# b\nc=3\n")

		p = h.apply(cfg("b=3"))
		if got := summary(p); got != "file_line.b:update" || p.Changes[0].Diff[0].Attr != "lines" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		content("a=1\nb=3\n# b\nc=3\n")

		// A change by hand is drift, and the apply sets the line back.
		h.sh("printf 'a=1\\nb=9\\n# b\\nc=3\\n' > " + path)
		p = h.plan(cfg("b=3"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "lines" || fmt.Sprint(p.Drift[0].Diff[0].New) != "[b=9]" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		if got := summary(p); got != "file_line.b:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(cfg("b=3"))
		content("a=1\nb=3\n# b\nc=3\n")

		// A line deleted by hand is gone, and added again.
		h.sh("printf 'a=1\\n# b\\nc=3\\n' > " + path)
		p = h.plan(cfg("b=3"))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "file_line.b:create" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg("b=3"))
		content("a=1\nb=3\n# b\nc=3\n")

		// Removing the line tend added deletes it.
		if got := summary(h.apply(h.graph(""))); got != "file_line.b:delete" {
			t.Fatalf("got %s", got)
		}
		content(orig)
	})
}

// Lines that were there are changed, not adopted: removal needs no decision
// and leaves them. One tend had to add again is its own.
func TestFileLineChangedLineStays(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-sshd.conf"
		fileLineFixture(h, path, "#PermitRootLogin prohibit-password\n#PasswordAuthentication yes\nPasswordAuthentication yes\nUsePAM yes\n")
		h.sh("chmod 0600 " + path)
		if h.selinux() {
			h.sh("chcon -t net_conf_t " + path)
		}
		// ACLs where the host has the tools, and always on a droplet and the Mac.
		acl := h.shared || h.root("command -v setfacl").Run() == nil
		if acl {
			t.Log("checking ACLs")
			h.allow(path, false)
		}
		// With an ACL on Linux, the group bits are its mask.
		meta := h.sh("stat -c '%a %U' " + path)
		kept := func() {
			t.Helper()
			if got := h.sh("stat -c '%a %U' " + path); got != meta {
				t.Fatalf("metadata: %q, want %q", got, meta)
			}
			if h.selinux() && !strings.Contains(h.sh("stat -c %C "+path), ":net_conf_t:") {
				t.Fatalf("label lost: %s", h.sh("stat -c %C "+path))
			}
			if acl {
				if got := h.acl(path); !strings.Contains(got, "user:daemon:r--") && !strings.Contains(got, "user:daemon allow read\n") {
					t.Fatalf("ACL lost: %s", got)
				}
			}
		}

		g := h.graph(`
file_line "sshd" {
  for_each = { PermitRootLogin = "no", PasswordAuthentication = "no" }
  path     = "/etc/tend-sshd.conf"
  regexp   = "^#?${each.key}\\s"
  line     = "${each.key} ${each.value}"
}`)
		p := h.apply(g)
		if len(p.Changes) != 2 || summary(p) != `file_line.sshd["PasswordAuthentication"]:create file_line.sshd["PermitRootLogin"]:create` {
			t.Fatalf("got %s", summary(p))
		}
		if got := h.sh("cat " + path); got != "PermitRootLogin no\nPasswordAuthentication no\nUsePAM yes\n" {
			t.Fatalf("file: %q", got)
		}
		kept()

		h.apply(h.graph(""))
		if got := h.sh("cat " + path); got != "PermitRootLogin no\nPasswordAuthentication no\nUsePAM yes\n" {
			t.Fatalf("after removal: %q", got)
		}
		kept()

		h.apply(g)
		h.sh("sed -i '/^PermitRootLogin/d' " + path)
		h.apply(g)
		if got := h.sh("cat " + path); got != "PasswordAuthentication no\nUsePAM yes\nPermitRootLogin no\n" {
			t.Fatalf("added again: %q", got)
		}
		h.apply(h.graph(""))
		if got := h.sh("cat " + path); got != "PasswordAuthentication no\nUsePAM yes\n" {
			t.Fatalf("after removal: %q", got)
		}
	})
}

func TestFileLineAbsent(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-fstab"
		const orig = "UUID=0a1b / ext4 defaults 0 1\n/swap.img none swap sw 0 0\n#/swap2.img none swap sw 0 0\n"
		const noSwap = "UUID=0a1b / ext4 defaults 0 1\n#/swap2.img none swap sw 0 0\n"
		fileLineFixture(h, path, orig)
		g := h.graph(`
file_line "noswap" {
  path   = "/etc/tend-fstab"
  regexp = "^[^#]\\S*\\s+\\S+\\s+swap\\s"
  absent = true
}`)
		p := h.apply(g)
		if got := summary(p); got != "file_line.noswap:create" {
			t.Fatalf("got %s", got)
		}
		if d := p.Changes[0].Diff; len(d) != 1 || fmt.Sprint(d[0].Old) != "[/swap.img none swap sw 0 0]" || fmt.Sprint(d[0].New) != "[]" {
			t.Fatalf("diff: %+v", d)
		}
		if got := h.sh("cat " + path); got != noSwap {
			t.Fatalf("file: %q", got)
		}

		// A swap line that comes back is drift, and deleted again.
		h.sh("echo '/swap3.img none swap sw 0 0' >> " + path)
		p = h.plan(g)
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "lines" || summary(p) != "file_line.noswap:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(g)
		if got := h.sh("cat " + path); got != noSwap {
			t.Fatalf("file: %q", got)
		}

		// Switching absent off is an update, not a line deleted outside
		// tend. The new line goes at the end of the file.
		on := h.graph(`
file_line "noswap" {
  path   = "/etc/tend-fstab"
  regexp = "^[^#]\\S*\\s+\\S+\\s+swap\\s"
  line   = "/swap0.img none swap sw 0 0"
}`)
		p = h.plan(on)
		if p.HasDrift() || summary(p) != "file_line.noswap:update" {
			t.Fatalf("switching absent off: drift %+v, changes %s", p.Drift, summary(p))
		}
		h.apply(on)
		if got := h.sh("cat " + path); got != noSwap+"/swap0.img none swap sw 0 0\n" {
			t.Fatalf("file: %q", got)
		}

		// Removing it deletes the line it added. Removing one with absent
		// changes nothing.
		h.apply(h.graph(""))
		if got := h.sh("cat " + path); got != noSwap {
			t.Fatalf("after removal: %q", got)
		}
		h.sh("echo '/swap3.img none swap sw 0 0' >> " + path)
		h.apply(g)
		h.apply(h.graph(""))
		if got := h.sh("cat " + path); got != noSwap {
			t.Fatalf("after removal of absent: %q", got)
		}
	})
}

func TestFileLineInputs(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		inputs := []struct {
			name, orig, attrs, want string
			// left is the file after removal: without a line tend added.
			left string
		}{
			{"noeol_append", "a=1\nb=2", `line = "c=3"`, "a=1\nb=2\nc=3\n", "a=1\nb=2\n"},
			{"noeol_replace", "a=1\nb=2", "regexp = \"^b=\"\nline = \"b=3\"", "a=1\nb=3", "a=1\nb=3"},
			{"empty", "", `line = "x=1"`, "x=1\n", ""},
			{"bof", "a\nb\n", "line = \"x=1\"\ninsert_before = \"^\"", "x=1\na\nb\n", "a\nb\n"},
			{"before_nothing", "a\nb\n", "line = \"x=1\"\ninsert_before = \"^nope\"", "a\nb\nx=1\n", "a\nb\n"},
			{"after_last", "[s]\na\n[s]\nb\n", "line = \"x=1\"\ninsert_after = \"^\\\\[s\\\\]\"", "[s]\na\n[s]\nx=1\nb\n", "[s]\na\n[s]\nb\n"},
			{"after_nothing", "a\nb\n", "line = \"x=1\"\ninsert_after = \"^nope\"", "a\nb\nx=1\n", "a\nb\n"},
			// A line already there is not moved to its anchor.
			{"exact_once", "a\nx=1\nb\n", "line = \"x=1\"\ninsert_after = \"^b\"", "a\nx=1\nb\n", "a\nx=1\nb\n"},
			{"exact_twice", "x=1\na\nx=1\n", `line = "x=1"`, "x=1\na\n", "x=1\na\n"},
			{"quotes", "a\n", `line = "*/5 * * * * root echo \"$${HOME}\" \\ 'x'\tdone"`, "a\n*/5 * * * * root echo \"${HOME}\" \\ 'x'\tdone\n", "a\n"},
			{"crlf", "a=1\r\nb=2\r\n", "regexp = \"^b=\"\nline = \"b=3\"", "a=1\r\nb=3\r\n", "a=1\r\nb=3\r\n"},
			{"crlf_append", "a=1\r\n", `line = "b=2"`, "a=1\r\nb=2\n", "a=1\r\n"},
		}
		var cfg strings.Builder
		for _, in := range inputs {
			fileLineFixture(h, "/etc/tend-in-"+in.name, in.orig)
			fmt.Fprintf(&cfg, "file_line %q {\npath = \"/etc/tend-in-%s\"\n%s\n}\n", in.name, in.name, in.attrs)
		}
		// A link: the file it points to is edited, and the link stays.
		fileLineFixture(h, "/etc/tend-in-target", "a=0\n")
		h.fixture("ln -s tend-in-target /etc/tend-in-link", "rm -f /etc/tend-in-link")
		cfg.WriteString("file_line \"link\" {\npath = \"/etc/tend-in-link\"\nregexp = \"^a=\"\nline = \"a=1\"\n}\n")
		// A container's /etc/hosts is bind-mounted: it cannot be renamed
		// over, so it is written in place. The Mac's is left alone.
		hosts := h.sh("sha256sum /etc/hosts")
		if !h.mac {
			cfg.WriteString("file_line \"hosts\" {\npath = \"/etc/hosts\"\nline = \"127.0.0.2 tend-test-host\"\n}\n")
		}

		p := h.apply(h.graph(cfg.String()))
		for _, c := range p.Changes {
			switch c.Address {
			case "file_line.exact_once":
				// Found as it is: nothing to change.
				if c.Action != engine.Create || c.Adopt || len(c.Diff) != 0 || c.TextDiff != "" {
					t.Fatalf("exact_once: %+v", c)
				}
			case "file_line.quotes":
				if !strings.Contains(c.TextDiff, "\n+*/5 * * * * root echo \"${HOME}\" \\ 'x'\tdone\n") {
					t.Fatalf("quotes diff: %q", c.TextDiff)
				}
			}
		}
		for _, in := range inputs {
			if got := h.sh("cat /etc/tend-in-" + in.name); got != in.want {
				t.Errorf("%s: %q, want %q", in.name, got, in.want)
			}
		}
		if got := h.sh("readlink /etc/tend-in-link; cat /etc/tend-in-target"); got != "tend-in-target\na=1\n" {
			t.Errorf("link: %q", got)
		}
		if got := h.sh("tail -n 1 /etc/hosts"); !h.mac && got != "127.0.0.2 tend-test-host\n" {
			t.Errorf("hosts: %q", got)
		}
		if t.Failed() {
			t.FailNow()
		}

		h.apply(h.graph(""))
		for _, in := range inputs {
			if got := h.sh("cat /etc/tend-in-" + in.name); got != in.left {
				t.Errorf("%s after removal: %q, want %q", in.name, got, in.left)
			}
		}
		if got := h.sh("readlink /etc/tend-in-link; cat /etc/tend-in-target"); got != "tend-in-target\na=1\n" {
			t.Errorf("link after removal: %q", got)
		}
		if got := h.sh("sha256sum /etc/hosts"); got != hosts {
			t.Errorf("hosts after removal: %q", h.sh("cat /etc/hosts"))
		}
	})
}

func TestFileLineCreateAndValidate(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		profile := h.home("tend-tester") + "/.tend-profile"
		h.user("tend-tester")
		g := h.graph(`
file_line "profile" {
  path   = "` + profile + `"
  line   = "export TEND=1"
  create = true
}`)
		if got := summary(h.apply(g)); got != "file_line.profile:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c '%U %G %a' " + profile + "; cat " + profile); got != "tend-tester "+h.group("tend-tester")+" 644\nexport TEND=1\n" {
			t.Fatalf("created: %q", got)
		}
		// A new file gets the label the policy gives it there.
		if h.selinux() {
			if got := h.sh("restorecon -n -v " + profile); got != "" {
				t.Fatalf("label: %s", got)
			}
		}
		if got := summary(h.apply(h.graph(""))); got != "file_line.profile:delete" || h.exists(profile) {
			t.Fatalf("got %s; file left: %v", got, h.exists(profile))
		}

		// A new regexp replaces the resource, deleting first. The created
		// file stays for the new resource and keeps what it got since.
		h.apply(g)
		h.sh("chmod 0600 " + profile + " && chown daemon " + profile)
		re := h.graph(`
file_line "profile" {
  path   = "` + profile + `"
  regexp = "^export TEND="
  line   = "export TEND=1"
  create = true
}`)
		h.apply(re)
		if got := h.sh("stat -c '%U %G %a' " + profile + "; cat " + profile); got != "daemon "+h.group("tend-tester")+" 600\nexport TEND=1\n" {
			t.Fatalf("replaced: %q", got)
		}
		// The file still carries tend's mark, so removal deletes it.
		h.apply(h.graph(""))
		if h.exists(profile) {
			t.Fatalf("after removal: %q", h.sh("stat -c '%U %G %a %s' "+profile))
		}

		// A missing file without create plans a create, and the apply fails
		// and writes nothing.
		h.fixture("true", "rm -f /etc/tend-missing.conf")
		g = h.graph(`
file_line "missing" {
  path = "/etc/tend-missing.conf"
  line = "a=1"
}`)
		if got := summary(h.plan(g)); got != "file_line.missing:create" {
			t.Fatalf("got %s", got)
		}
		if err := fileLineApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "/etc/tend-missing.conf does not exist: set create = true") {
			t.Fatalf("err = %v", err)
		}
		if h.exists("/etc/tend-missing.conf") {
			t.Fatal("file created")
		}

		// create does not make the directory.
		h.fixture("true", "rm -rf /etc/tend-nodir")
		err := fileLineApplyErr(h, h.graph(`
file_line "nodir" {
  path   = "/etc/tend-nodir/x.conf"
  line   = "a=1"
  create = true
}`))
		if err == nil || !strings.Contains(err.Error(), "the parent directory of /etc/tend-nodir/x.conf does not exist: create it first") {
			t.Fatalf("err = %v", err)
		}
		if h.exists("/etc/tend-nodir") {
			t.Fatal("directory created")
		}

		// Content validate rejects is not written, and no temp file stays.
		const valid = "/etc/tend-valid.conf"
		fileLineFixture(h, valid, "a=1\n")
		err = fileLineApplyErr(h, h.graph(`
file_line "valid" {
  path     = "/etc/tend-valid.conf"
  line     = "bad=1"
  validate = "! grep -q bad %s"
}`))
		if err == nil || !strings.Contains(err.Error(), "validate") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("cat " + valid + "; ls -a /etc | grep -c '^.tend-valid.conf.tend-' || true"); got != "a=1\n0\n" {
			t.Fatalf("after a rejected write: %q", got)
		}
		if got := summary(h.plan(h.graph(""))); got != "" {
			t.Fatalf("a failed create left a record: %s", got)
		}

		// What is not a regular file fails the plan.
		h.fixture("ln -s tend-gone /etc/tend-dangling", "rm -f /etc/tend-dangling")
		for path, msg := range map[string]string{
			"/etc":               "/etc is not a regular file",
			"/etc/tend-dangling": "/etc/tend-dangling is a symlink to a missing file",
		} {
			_, err := h.target.Plan(context.Background(), h.graph(`
file_line "x" {
  path = "`+path+`"
  line = "a=1"
}`))
			if err == nil || !strings.Contains(err.Error(), msg) {
				t.Fatalf("%s: err = %v", path, err)
			}
		}

		// Two resources for one line fail the plan.
		_, err = h.target.Plan(context.Background(), h.graph(`
file_line "one" {
  path = "/etc/tend-valid.conf"
  line = "a=1"
}
file_line "two" {
  path = "/etc/tend-valid.conf"
  line = "a=1"
}`))
		if err == nil || !strings.Contains(err.Error(), `both manage file_line "/etc/tend-valid.conf: \"a=1\""`) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestFileLineFileFromAnEarlierResource(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-gen.conf"
		h.fixture("true", "rm -f "+path)
		gen := `
exec "gen" {
  command = "echo A=1 > /etc/tend-gen.conf"
  creates = "/etc/tend-gen.conf"
  undo    = "rm /etc/tend-gen.conf"
}`
		g := h.graph(gen + `
file_line "a" {
  path       = "/etc/tend-gen.conf"
  regexp     = "^A="
  line       = "A=2"
  depends_on = [exec.gen]
}`)
		if got := summary(h.apply(g)); got != "exec.gen:create file_line.a:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + path); got != "A=2\n" {
			t.Fatalf("file: %q", got)
		}
		// The line was there when it was applied, so it stays.
		if got := summary(h.apply(h.graph(gen))); got != "file_line.a:delete" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + path); got != "A=2\n" {
			t.Fatalf("after removal: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("exec's undo did not run")
		}
	})
}

func TestFileLineSensitive(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-redis.conf"
		fileLineFixture(h, path, "bind 127.0.0.1\nrequirepass old-s3cret\n")
		cfg := func(sensitive bool) *graph.Graph {
			return h.graph(fmt.Sprintf(`
file_line "pass" {
  path      = "/etc/tend-redis.conf"
  regexp    = "^requirepass\\s"
  line      = "requirepass n3w-s3cret"
  sensitive = %v
}`, sensitive))
		}
		digest := regexp.MustCompile(`^\[sha256:[0-9a-f]{64}\]$`)
		p := h.plan(cfg(true))
		c := p.Changes[0]
		if summary(p) != "file_line.pass:create" || !c.Sensitive || c.TextDiff != "" ||
			!digest.MatchString(fmt.Sprint(c.Diff[0].Old)) || !digest.MatchString(fmt.Sprint(c.Diff[0].New)) {
			t.Fatalf("plan: %+v", c)
		}
		raw, _ := json.Marshal(p)
		if strings.Contains(string(raw), "s3cret") {
			t.Fatalf("plan shows the secret: %s", raw)
		}
		h.apply(cfg(true))
		if got := h.sh("cat " + path); got != "bind 127.0.0.1\nrequirepass n3w-s3cret\n" {
			t.Fatalf("file: %q", got)
		}

		// Showing or hiding the line changes nothing on the host.
		for _, sensitive := range []bool{false, true} {
			if p := h.plan(cfg(sensitive)); !p.Empty() || p.HasDrift() {
				t.Fatalf("sensitive = %v: %+v", sensitive, p)
			}
			h.apply(cfg(sensitive))
		}

		// Turning sensitive on while the line was changed by hand: the
		// drift shows digests, not the line the last apply saw nor the new
		// one.
		h.apply(cfg(false))
		h.sh("sed -i 's/^requirepass .*/requirepass h4nd-s3cret/' " + path)
		p = h.plan(cfg(true))
		raw, _ = json.Marshal(p)
		if strings.Contains(string(raw), "s3cret") {
			t.Fatalf("plan shows the secret: %s", raw)
		}
		if len(p.Drift) != 1 || !digest.MatchString(fmt.Sprint(p.Drift[0].Diff[0].Old)) || !digest.MatchString(fmt.Sprint(p.Drift[0].Diff[0].New)) {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg(true))
		if got := h.sh("cat " + path); got != "bind 127.0.0.1\nrequirepass n3w-s3cret\n" {
			t.Fatalf("file: %q", got)
		}
	})
}

// A sensitive line hides its whole file from plans: another resource's
// diff of the file would show the line as context. That holds when both are
// applied first, on a change, and while the sensitive one is removed.
func TestFileLineSensitiveHidesTheFile(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-redis-port.conf"
		fileLineFixture(h, path, "bind 127.0.0.1\nport 6379\nrequirepass old-s3cret\n")
		const pass = `
file_line "pass" {
  path      = "` + path + `"
  regexp    = "^requirepass\\s"
  line      = "requirepass n3w-s3cret"
  sensitive = true
}`
		port := func(n string) string {
			return `
file_line "port" {
  path   = "` + path + `"
  regexp = "^port\\s"
  line   = "port ` + n + `"
}`
		}
		// The line on the host is part of the hidden file, the new one the
		// config's.
		portDiff := regexp.MustCompile(`^\[\{lines \[sha256:[0-9a-f]{64}\] \[port 638[01]\]\}\]$`)
		hidden := func(what string, p *engine.Plan) {
			t.Helper()
			raw, _ := json.Marshal(p)
			if strings.Contains(string(raw), "s3cret") {
				t.Fatalf("%s: the plan shows the secret: %s", what, raw)
			}
			for _, c := range p.Changes {
				if c.Address == "file_line.port" && (!c.Sensitive || !portDiff.MatchString(fmt.Sprint(c.Diff))) {
					t.Fatalf("%s: port: %+v", what, c)
				}
			}
		}
		g := h.graph(pass + port("6380"))
		p := h.plan(g)
		if summary(p) != "file_line.pass:create file_line.port:create" {
			t.Fatalf("got %s", summary(p))
		}
		hidden("first apply", p)
		h.apply(g)
		hidden("a change", h.plan(h.graph(pass+port("6381"))))
		hidden("removal", h.plan(h.graph(port("6381"))))
		h.apply(h.graph(port("6381")))

		// Nothing hides the file any more.
		if p := h.plan(h.graph(port("6382"))); !strings.Contains(p.Changes[0].TextDiff, "+port 6382") {
			t.Fatalf("no diff: %+v", p.Changes)
		}
	})
}

func TestFileLineRegexpChange(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-root.conf"
		fileLineFixture(h, path, "#PermitRootLogin prohibit-password\nPermitRootLogin yes\n")
		cfg := func(re string) *graph.Graph {
			return h.graph(`
file_line "root" {
  path   = "/etc/tend-root.conf"
  regexp = "` + re + `"
  line   = "PermitRootLogin no"
}`)
		}
		if got := summary(h.apply(cfg(`^PermitRootLogin\\s`))); got != "file_line.root:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + path); got != "#PermitRootLogin prohibit-password\nPermitRootLogin no\n" {
			t.Fatalf("file: %q", got)
		}

		// The new regexp also finds the commented line. The old resource goes
		// first: had it added its line, it would delete it.
		g := cfg(`^#?PermitRootLogin\\s`)
		p := h.plan(g)
		if len(p.Changes) != 1 || p.Changes[0].Action != engine.Replace || p.Changes[0].OldID != `/etc/tend-root.conf: /^PermitRootLogin\s/` {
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
		if got := strings.Join(events, " "); got != "file_line.root:delete file_line.root:replace" {
			t.Fatalf("events: %s", got)
		}
		if again := h.plan(g); !again.Empty() || again.HasDrift() {
			t.Fatalf("not converged: %+v", again)
		}
		if got := h.sh("cat " + path); got != "PermitRootLogin no\n" {
			t.Fatalf("file: %q", got)
		}
	})
}

// A file without an ACL, in a directory with a default ACL, keeps having
// none: the temp file it is rewritten through inherits one.
func TestFileLineDefaultACL(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const dir = "/etc/tend-acldir"
		const path = dir + "/f.conf"
		h.fixture("mkdir "+dir+" && printf 'k=1\\n' > "+path+" && chmod 0640 "+path, "rm -rf "+dir)
		h.allow(dir, true)
		meta := func() string { return h.sh("stat -c '%a' "+path) + h.acl(path) }
		before := meta()
		if strings.Contains(before, "daemon") {
			t.Fatalf("the fixture has an ACL: %s", before)
		}
		h.apply(h.graph(`
file_line "k" {
  path   = "` + path + `"
  regexp = "^k="
  line   = "k=2"
}`))
		if got := meta(); got != before {
			t.Fatalf("after the edit:\n%s\nwant:\n%s", got, before)
		}
		h.apply(h.graph(""))
		if got := meta(); got != before || h.sh("cat "+path) != "k=2\n" {
			t.Fatalf("after removal:\n%s\nwant:\n%s", got, before)
		}
	})
}

// Lines are bytes: the other lines of a file in Latin-1 stay byte for byte.
func TestFileLineNotUTF8(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const present, absent = "/etc/tend-latin1.conf", "/etc/tend-latin1-absent.conf"
		// "# café", "b=été" and "d=é" in Latin-1.
		fileLineFixture(h, present, "a=1\n# caf\xe9\nb=\xe9t\xe9\nc=3\n")
		fileLineFixture(h, absent, "x\nd=\xe9\ny\n")
		h.apply(h.graph(`
file_line "b" {
  path   = "` + present + `"
  regexp = "^b="
  line   = "b=2"
}
file_line "d" {
  path   = "` + absent + `"
  regexp = "^d="
  absent = true
}`))
		if got := h.sh("cat " + present + " " + absent); got != "a=1\n# caf\xe9\nb=2\nc=3\n"+"x\ny\n" {
			t.Fatalf("files: %q", got)
		}
	})
}

// Two resources with create on one new file: removing both deletes the
// file, in one apply or one at a time, whichever goes first. absent on a
// missing file switched to a line with create: removal deletes the file
// that switch made.
func TestFileLineCreatedFileIsDeleted(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const two, switched = "/etc/tend-two.conf", "/etc/tend-switched.conf"
		h.fixture("true", "rm -f "+two+" "+switched)
		h.apply(h.graph(`
file_line "a" {
  path   = "` + two + `"
  line   = "a=1"
  create = true
}
file_line "b" {
  path   = "` + two + `"
  line   = "b=1"
  create = true
}
file_line "k" {
  path   = "` + switched + `"
  regexp = "^k="
  absent = true
}`))
		if got := h.sh("cat " + two); got != "a=1\nb=1\n" {
			t.Fatalf("file: %q", got)
		}
		if h.exists(switched) {
			t.Fatal("absent created the file")
		}
		g := h.graph(`
file_line "k" {
  path   = "` + switched + `"
  regexp = "^k="
  line   = "k=1"
  create = true
}`)
		if got := summary(h.apply(g)); got != "file_line.b:delete file_line.a:delete file_line.k:update" {
			t.Errorf("got %s", got)
		}
		if h.exists(two) {
			t.Errorf("the file two resources made is left: %q", h.sh("stat -c '%s bytes' "+two))
		}
		if got := h.sh("cat " + switched); got != "k=1\n" {
			t.Fatalf("file: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(switched) {
			t.Errorf("the file the switch made is left: %q", h.sh("stat -c '%s bytes' "+switched))
		}

		// The resource that created the file leaves first, in its own
		// apply: the file is tend's all the same, and goes with the last
		// line.
		both := `
file_line "a" {
  path   = "` + two + `"
  line   = "a=1"
  create = true
}
file_line "b" {
  path   = "` + two + `"
  line   = "b=1"
  create = true
}`
		h.apply(h.graph(both))
		if got := summary(h.apply(h.graph(`
file_line "b" {
  path   = "` + two + `"
  line   = "b=1"
  create = true
}`))); got != "file_line.a:delete" {
			t.Errorf("got %s", got)
		}
		if got := h.sh("cat " + two); got != "b=1\n" {
			t.Fatalf("file: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(two) {
			t.Errorf("the file the first resource made is left: %q", h.sh("stat -c '%s bytes' "+two))
		}
	})
}

// A file tend created and other resources emptied goes with the last one
// that keeps it, also when that one has no line of its own in it.
func TestFileLineAbsentDeletesTheCreatedFile(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-absent-last.conf"
		h.fixture("true", "rm -f "+path)
		const absent = `
file_line "no_k" {
  path   = "` + path + `"
  regexp = "^k="
  absent = true
}`
		h.apply(h.graph(`
file_line "a" {
  path   = "` + path + `"
  line   = "a=1"
  create = true
}` + absent))
		h.apply(h.graph(absent))
		if got := h.sh("stat -c %s " + path); got != "0\n" {
			t.Fatalf("size: %s", got)
		}
		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("the empty file tend created is left")
		}
	})
}

// A line another file_line in the config keeps too stays when the one that
// added it leaves, or is replaced: it never goes missing in between.
func TestFileLineAnotherKeepsTheLine(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path, link = "/etc/tend-shared-line.conf", "/etc/tend-shared-line-link.conf"
		fileLineFixture(h, path, "a\nz\n")
		h.fixture("ln -s "+path+" "+link, "rm -f "+link)
		const exact = `
file_line "exact" {
  path         = "` + path + `"
  line         = "x=1"
  insert_after = "^a"
}`
		keyed := func(path, re string) string {
			return `
file_line "keyed" {
  path   = "` + path + `"
  regexp = "` + re + `"
  line   = "x=1"
}`
		}
		content := func(want string) {
			t.Helper()
			if got := h.sh("cat " + path); got != want {
				t.Fatalf("file: %q, want %q", got, want)
			}
		}
		h.apply(h.graph(exact))
		h.apply(h.graph(exact + keyed(path, "^x=")))
		if got := summary(h.apply(h.graph(keyed(path, "^x=")))); got != "file_line.exact:delete" {
			t.Fatalf("got %s", got)
		}
		content("a\nx=1\nz\n")
		// keyed found the line, so it leaves it.
		h.apply(h.graph(""))
		content("a\nx=1\nz\n")

		// Moved to another resource, which reaches the file by a link, then
		// given another regexp, the line stays where it is, and stays tend's
		// own.
		h.sh("sed -i '/^x=1$/d' " + path)
		h.apply(h.graph(exact))
		h.apply(h.graph(keyed(link, "^x=")))
		content("a\nx=1\nz\n")
		if got := summary(h.apply(h.graph(keyed(link, "^x=\\\\d")))); got != "file_line.keyed:replace" {
			t.Fatalf("got %s", got)
		}
		content("a\nx=1\nz\n")
		h.apply(h.graph(""))
		content("a\nz\n")
	})
}

// The plan of a removal says whether the line goes, as the apply then does it,
// and prevent_destroy refuses it only when it goes.
func TestFileLineRemovalPlan(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path, created = "/etc/tend-removal.conf", "/etc/tend-removal-new.conf"
		h.fixture("true", "rm -f "+created)
		fileLineFixture(h, path, "a=0\n")
		line := func(name, path, attrs string, prevent bool) string {
			return fmt.Sprintf("file_line %q {\n  path = %q\n  %s\n  lifecycle {\n    prevent_destroy = %v\n  }\n}\n", name, path, attrs, prevent)
		}
		changed := line("changed", path, "line = \"a=1\"\n  regexp = \"^a=\"", true)
		added := func(prevent bool) string { return line("added", path, `line = "b=1"`, prevent) }
		inNew := func(prevent bool) string { return line("new", created, "line = \"c=1\"\n  create = true", prevent) }
		content := func(want string) {
			t.Helper()
			if got := h.sh("cat " + path); got != want {
				t.Fatalf("file: %q, want %q", got, want)
			}
		}
		h.apply(h.graph(changed + added(true) + inNew(false)))
		content("a=1\nb=1\n")
		h.refused(h.graph(changed+inNew(false)), "file_line.added: removed from config, but it has prevent_destroy")
		h.apply(h.graph(changed + added(false) + inNew(true)))
		h.refused(h.graph(changed+added(false)), "file_line.new: removed from config, but it has prevent_destroy")

		// A line that another file_line keeps stays.
		h.apply(h.graph(changed + added(false) + inNew(false)))
		p := h.apply(h.graph(changed + inNew(false) + line("keeps", path, "line = \"b=1\"\n  regexp = \"^b=\"", false)))
		if !stays(t, p, "file_line.added") {
			t.Errorf("a line that another keeps: %+v", p.Changes)
		}
		content("a=1\nb=1\n")

		h.sh("printf 'a=1\\n' > " + path)
		h.apply(h.graph(changed + added(false) + inNew(false)))
		p = h.apply(h.graph(""))
		if !stays(t, p, "file_line.changed") || stays(t, p, "file_line.added") || stays(t, p, "file_line.new") {
			t.Errorf("the plan does not say what goes: %+v", p.Changes)
		}
		content("a=1\n")
		if h.exists(created) {
			t.Error("the file that tend created is left")
		}
	})
}

// A new regexp that also finds the line the old resource added changes that
// line where it is, as the plan shows: a line added at the end again could
// land in a section it does not belong in, such as sshd's Match.
func TestFileLineRegexpChangeKeepsThePlace(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-max-auth.conf"
		const match = "Match User deploy\n  X11Forwarding no\n"
		cfg := func(name, re, line string) *graph.Graph {
			return h.graph(`
file_line "` + name + `" {
  path   = "` + path + `"
  regexp = "` + re + `"
  line   = "` + line + `"
}`)
		}
		content := func(want string) {
			t.Helper()
			if got := h.sh("cat " + path); got != want {
				t.Fatalf("file: %q, want %q", got, want)
			}
		}
		for _, name := range []string{"max", "renamed"} {
			fileLineFixture(h, path, "UsePAM yes\n")
			h.apply(cfg("max", "^MaxAuthTries ", "MaxAuthTries 4"))
			h.sh("printf '" + match + "' >> " + path)

			g := cfg(name, "^#?MaxAuthTries ", "MaxAuthTries 3")
			p := h.apply(g)
			c := p.Changes[len(p.Changes)-1]
			if !strings.Contains(c.TextDiff, " UsePAM yes\n-MaxAuthTries 4\n+MaxAuthTries 3\n Match User deploy\n") {
				t.Fatalf("%s: diff %s", summary(p), c.TextDiff)
			}
			content("UsePAM yes\nMaxAuthTries 3\n" + match)

			// It is still the line tend added.
			h.apply(h.graph(""))
			content("UsePAM yes\n" + match)
		}
	})
}

// The line tend added stays tend's until a resource with a new regexp has
// taken it over: an apply that fails before that forgets nothing, and neither
// does a change of the line by hand. Removing the resource deletes the line.
func TestFileLineRegexpChangeStaysTends(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-regexp-owner.conf"
		cfg := func(name, re, line string) *graph.Graph {
			return h.graph(`
file_line "` + name + `" {
  path     = "` + path + `"
  regexp   = "` + re + `"
  line     = "` + line + `"
  validate = "! grep -q bad %s"
}`)
		}
		content := func(what, want string) {
			t.Helper()
			if got := h.sh("cat " + path); got != want {
				t.Fatalf("%s: file %q, want %q", what, got, want)
			}
		}
		for _, name := range []string{"max", "renamed"} {
			fileLineFixture(h, path, "UsePAM yes\n")
			first := cfg("max", "^Max ", "Max 4")
			h.apply(first)
			for range 2 {
				if err := mountApplyErr(h, cfg(name, "^#?Max ", "Max bad")); err == nil || !strings.Contains(err.Error(), "validate "+path) {
					t.Fatalf("%s: %v", name, err)
				}
				content(name+" failed", "UsePAM yes\nMax 4\n")
			}
			h.apply(cfg(name, "^#?Max ", "Max 3"))
			content(name+" corrected", "UsePAM yes\nMax 3\n")
			h.apply(h.graph(""))
			content(name+" removed", "UsePAM yes\n")

			// Back to the old config, the old resource goes on.
			h.apply(first)
			if err := mountApplyErr(h, cfg(name, "^#?Max ", "Max bad")); err == nil {
				t.Fatal("no error")
			}
			if p := h.plan(first); !p.Empty() || p.HasDrift() {
				t.Fatalf("%s: back to the old config: %s", name, summary(p))
			}
			h.sh("sed -i 's/^Max 4/Max 9/' " + path)
			h.apply(cfg(name, "^#?Max ", "Max 4"))
			content(name+" changed by hand", "UsePAM yes\nMax 4\n")
			h.apply(h.graph(""))
			content(name+" changed by hand and removed", "UsePAM yes\n")
		}
	})
}

// A deploy tool moves the link current to the next release:
// removal takes tend's line and block out of the release they were added to,
// and a setting the next one had stays there.
func TestFileEditsAfterTheirLinkMoved(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("app")
		h.sh("cd " + dir + " && mkdir a b && echo name=a > a/app.ini && printf 'name=b\\nlog_level = info\\n' > b/app.ini && ln -s " + dir + "/a current")
		line := `
file_line "level" {
  path   = "` + dir + `/current/app.ini"
  regexp = "^log_level\\s*="
  line   = "log_level = warn"
}`
		block := `
file_block "metrics" {
  path    = "` + dir + `/current/app.ini"
  content = "[metrics]\nenabled = true\n"
}`
		files := func(when, a, b string) {
			t.Helper()
			if got := h.sh("cat " + dir + "/a/app.ini"); got != a {
				t.Errorf("%s: a holds %q, want %q", when, got, a)
			}
			if got := h.sh("cat " + dir + "/b/app.ini"); got != b {
				t.Errorf("%s: b holds %q, want %q", when, got, b)
			}
		}
		const tends = "log_level = warn\n"
		blockText := fileBlockBegin + "[metrics]\nenabled = true\n" + fileBlockEnd
		move := func(to string) { h.sh("ln -sfn " + dir + "/" + to + " " + dir + "/current") }

		// The line, which b has too: it is changed there, not added.
		h.apply(h.graph(line))
		files("applied", "name=a\n"+tends, "name=b\nlog_level = info\n")
		move("b")
		if got := summary(h.apply(h.graph(line))); got != "file_line.level:update" {
			t.Errorf("in b: %q", got)
		}
		h.apply(h.graph(""))
		files("line removed", "name=a\n", "name=b\n"+tends)

		// The block, removed while the link leads elsewhere.
		move("a")
		h.apply(h.graph(block))
		move("b")
		h.apply(h.graph(""))
		files("block removed", "name=a\n", "name=b\n"+tends)

		// Added again in b, the block is b's: a keeps the one it has.
		move("a")
		h.apply(h.graph(block))
		move("b")
		if got := summary(h.apply(h.graph(block))); got != "file_block.metrics:create" {
			t.Errorf("block in b: %q", got)
		}
		h.apply(h.graph(""))
		files("block of b removed", "name=a\n"+blockText, "name=b\n"+tends)
	})
}
