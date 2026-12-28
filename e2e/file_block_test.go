package e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resources"
)

// The default marker lines.
const (
	fileBlockBegin = "# BEGIN TEND MANAGED BLOCK\n"
	fileBlockEnd   = "# END TEND MANAGED BLOCK\n"
)

// fileBlockApplyErr plans and applies g, and returns the apply's error.
func fileBlockApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// fileBlockLoadErr loads a config that must fail, and returns its error.
func fileBlockLoadErr(h *host, src string) error {
	h.t.Helper()
	dir := h.t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.hcl"), []byte(src), 0o644); err != nil {
		h.t.Fatal(err)
	}
	fs, err := h.target.Facts(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	_, diags := config.Load(config.Options{Dirs: []string{dir}, Facts: &fs, Registry: resources.Registry()})
	if !diags.HasErrors() {
		h.t.Fatal("the config loaded")
	}
	return diags
}

func TestFileBlockLifecycle(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.fixture(`printf 'line1\nline2\nline3\n' > /etc/tend-block`, "rm -f /etc/tend-block")
		cfg := func(content, extra string) *graph.Graph {
			return h.graph(`
file_block "b" {
  path    = "/etc/tend-block"
  content = "` + content + `"
  ` + extra + `
}`)
		}
		file := func(want string) {
			t.Helper()
			if got := h.sh("cat /etc/tend-block"); got != want {
				t.Fatalf("file:\n%q\nwant\n%q", got, want)
			}
		}

		// The plan shows the lines it adds, and none of the file's others,
		// unless the block is sensitive.
		p := h.plan(cfg(`a\nb`, ""))
		if len(p.Changes) != 1 || !strings.HasSuffix(p.Changes[0].TextDiff, " @@\n+# BEGIN TEND MANAGED BLOCK\n+a\n+b\n+# END TEND MANAGED BLOCK\n") ||
			strings.Contains(p.Changes[0].TextDiff, "line") {
			t.Fatalf("diff: %+v", p.Changes)
		}
		p = h.plan(cfg(`a\nb`, "sensitive = true"))
		if len(p.Changes) != 1 || !p.Changes[0].Sensitive || p.Changes[0].TextDiff != "" {
			t.Fatalf("sensitive: %+v", p.Changes)
		}
		if got := summary(h.apply(cfg(`a\nb`, ""))); got != "file_block.b:create" {
			t.Fatalf("got %s", got)
		}
		file("line1\nline2\nline3\n" + fileBlockBegin + "a\nb\n" + fileBlockEnd)

		// New content is written between the markers, where they are.
		if got := summary(h.apply(cfg(`c`, ""))); got != "file_block.b:update" {
			t.Fatalf("got %s", got)
		}
		file("line1\nline2\nline3\n" + fileBlockBegin + "c\n" + fileBlockEnd)

		// Lines added around the block are someone else's.
		h.sh("echo line4 >> /etc/tend-block")
		if p := h.plan(cfg(`c`, "")); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan after a line was added: %+v", p)
		}

		// A line inside changed by hand is drift, and the apply puts it back.
		h.sh(`sed -i 's/^c$/edited/' /etc/tend-block`)
		p = h.plan(cfg(`c`, ""))
		if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "sha256" || summary(p) != "file_block.b:update" {
			t.Fatalf("drift: %+v", p)
		}
		h.apply(cfg(`c`, ""))
		file("line1\nline2\nline3\n" + fileBlockBegin + "c\n" + fileBlockEnd + "line4\n")

		// A block deleted by hand is drift too: the apply adds it again.
		h.sh(`sed -i '/TEND MANAGED BLOCK/d; /^c$/d' /etc/tend-block`)
		p = h.plan(cfg(`c`, ""))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "file_block.b:create" {
			t.Fatalf("drift: %+v", p)
		}
		h.apply(cfg(`c`, ""))
		file("line1\nline2\nline3\nline4\n" + fileBlockBegin + "c\n" + fileBlockEnd)

		// Another marker is another block: the old one is removed, then the
		// new one added.
		if got := summary(h.apply(cfg(`c`, `marker = "## {mark} tend"`))); got != "file_block.b:replace" {
			t.Fatalf("got %s", got)
		}
		file("line1\nline2\nline3\nline4\n## BEGIN tend\nc\n## END tend\n")

		// Removing it deletes the block and its markers, and nothing else.
		if got := summary(h.apply(h.graph(""))); got != "file_block.b:delete" {
			t.Fatalf("got %s", got)
		}
		file("line1\nline2\nline3\nline4\n")
	})
}

// The plan prints the lines that a new block adds to a file that is there, as
// those of a line beside it, also when someone deleted the block. A file that
// the block makes is in the config whole, and a sensitive block is hidden.
func TestFileBlockPlanPrintsItsLines(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("block-plan")
		h.sh("printf 'zero = 0\\n' > " + dir + "/app.conf && cp " + dir + "/app.conf " + dir + "/secret.conf")
		cfg := `
file_block "limits" {
  path    = "` + dir + `/app.conf"
  content = "one = 1\ntwo = 2\n"
}
file_line "three" {
  path       = "` + dir + `/app.conf"
  line       = "three = 3"
  depends_on = [file_block.limits]
}
file_block "made" {
  path       = "` + dir + `/made.conf"
  content    = "four = 4\n"
  create     = true
  depends_on = [file_line.three]
}
file_block "secret" {
  path       = "` + dir + `/secret.conf"
  content    = "password = hunter2\n"
  sensitive  = true
  depends_on = [file_block.made]
}`
		const marker = ": # {mark} TEND MANAGED BLOCK)\n"
		limits := "  + file_block.limits (" + dir + "/app.conf" + marker +
			"        @@ -2 +2,4 @@\n" +
			"        +# BEGIN TEND MANAGED BLOCK\n        +one = 1\n        +two = 2\n        +# END TEND MANAGED BLOCK\n"
		plan := func(want string) {
			t.Helper()
			if out, err := h.tend(h.config(cfg), "plan"); err != nil || out != want {
				t.Fatalf("tend plan: %v\n%s\nwant\n%s", err, out, want)
			}
		}
		plan("Changes:\n" + limits +
			"  + file_line.three (" + dir + "/app.conf: \"three = 3\")\n" +
			"      lines: (none) → [\"three = 3\"]\n" +
			"        @@ -1 +1,2 @@\n         zero = 0\n        +three = 3\n" +
			"  + file_block.made (" + dir + "/made.conf" + marker +
			"  + file_block.secret (" + dir + "/secret.conf" + marker +
			"      content: (sensitive)\n" +
			"\nPlan: 4 to create.\n")

		h.apply(h.graph(cfg))
		h.sh("printf 'zero = 0\\nthree = 3\\n' > " + dir + "/app.conf")
		plan("Changed outside tend since the last apply:\n  - file_block.limits (" + dir + "/app.conf" + marker[:len(marker)-1] + " was deleted\n\n" +
			"Changes:\n" + strings.Replace(limits, "@@ -2 +2,4 @@", "@@ -3 +3,4 @@", 1) +
			"\nPlan: 1 to create.\n")
	})
}

func TestFileBlockAdopted(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-block-adopted"
		original := "x\n# BEGIN ANSIBLE MANAGED BLOCK\nold\n# END ANSIBLE MANAGED BLOCK\ny\n"
		h.fixture(`printf 'x\n# BEGIN ANSIBLE MANAGED BLOCK\nold\n# END ANSIBLE MANAGED BLOCK\ny\n' > `+path+
			` && chmod 0604 `+path+` && chown daemon:daemon `+path, "rm -f "+path)
		if h.selinux() {
			h.sh("chcon -t net_conf_t " + path)
		}
		// The file keeps its mode, owner and SELinux label throughout.
		kept := func() {
			t.Helper()
			if got := h.sh("stat -c '%a %U %G' " + path); got != "604 daemon daemon\n" {
				t.Fatalf("metadata: %q", got)
			}
			if h.selinux() && !strings.Contains(h.sh("stat -c %C "+path), ":net_conf_t:") {
				t.Fatalf("label lost: %s", h.sh("stat -c %C "+path))
			}
		}
		cfg := func(content string) *graph.Graph {
			return h.graph(`
file_block "ansible" {
  path    = "` + path + `"
  marker  = "# {mark} ANSIBLE MANAGED BLOCK"
  content = "` + content + `"
}`)
		}
		if got := summary(h.apply(cfg("new"))); got != "file_block.ansible:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + path); got != strings.Replace(original, "old", "new", 1) {
			t.Fatalf("file: %q", got)
		}
		kept()
		if got := summary(h.apply(cfg("newer"))); got != "file_block.ansible:update" {
			t.Fatalf("got %s", got)
		}
		kept()

		// Removing it needs a decision: the block was someone else's.
		h.undecided(h.graph(""), "file_block.ansible")
		if got := summary(h.apply(h.graph(removed("file_block.ansible", "forget")))); got != "file_block.ansible:forget" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + path); got != strings.Replace(original, "old", "newer", 1) {
			t.Fatalf("forgotten block changed: %q", got)
		}
		if got := summary(h.apply(cfg("newer"))); got != "file_block.ansible:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(removed("file_block.ansible", "delete")))); got != "file_block.ansible:delete" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + path); got != "x\ny\n" {
			t.Fatalf("after removal: %q", got)
		}
		kept()
	})
}

func TestFileBlockFileFromAnEarlierResource(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-gen-block.conf"
		h.fixture("true", "rm -f "+path)
		gen := `
exec "gen" {
  command = "printf 'x=1\\n# BEGIN TEND MANAGED BLOCK\\nold\\n# END TEND MANAGED BLOCK\\n' > ` + path + `"
  creates = "` + path + `"
  undo    = "rm -f ` + path + `"
}`
		// The block is not there when the plan is made: what the same apply
		// writes before it is tend's own, so removing it needs no decision.
		if got := summary(h.apply(h.graph(gen + `
file_block "b" {
  path       = "` + path + `"
  content    = "new"
  depends_on = [exec.gen]
}`))); got != "exec.gen:create file_block.b:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + path); got != "x=1\n"+fileBlockBegin+"new\n"+fileBlockEnd {
			t.Fatalf("file: %q", got)
		}
		if got := summary(h.apply(h.graph(gen))); got != "file_block.b:delete" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + path); got != "x=1\n" {
			t.Fatalf("after removal: %q", got)
		}
	})
}

func TestFileBlockPlacement(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		fixtures := map[string]string{
			"/etc/tend-block-after":  "line1\nline2\nline3\n",
			"/etc/tend-block-before": "line1\nline2\nline3\n",
			"/etc/tend-block-nonl":   "# File with no newline",
			"/etc/tend-block-match":  "Port 22\nMatch User a\n  X11Forwarding yes\nMatch User b\n  X11Forwarding no\n",
			"/etc/tend-block-start":  "a\nb\n",
			"/etc/tend-block-two":    "a\n",
		}
		for path, content := range fixtures {
			h.fixture("printf '%s' "+quote(content)+" > "+path, "rm -f "+path)
		}
		g := h.graph(`
file_block "after" {
  path         = "/etc/tend-block-after"
  marker       = "# {mark} ANSIBLE MANAGED BLOCK"
  insert_after = "line2"
  content      = "block1\nblock2\n"
}
file_block "before" {
  path          = "/etc/tend-block-before"
  marker        = "# {mark} ANSIBLE MANAGED BLOCK"
  insert_before = "line2"
  content       = "block1\nblock2\n"
}
file_block "nonl" {
  path    = "/etc/tend-block-nonl"
  marker  = "# {mark} ANSIBLE MANAGED BLOCK"
  content = "one\ntwo\nthree\n"
}
file_block "match" {
  path          = "/etc/tend-block-match"
  insert_before = "^Match"
  content       = "PasswordAuthentication no"
}
file_block "start" {
  path          = "/etc/tend-block-start"
  insert_before = "^"
  content       = "first"
}
file_block "one" {
  path    = "/etc/tend-block-two"
  marker  = "# {mark} one"
  content = "1"
}
file_block "two" {
  path          = "/etc/tend-block-two"
  marker        = "# {mark} two"
  insert_before = "^"
  content       = "2"
}`)
		p := h.apply(g)
		if p.Count(engine.Create) != 7 || strings.Contains(summary(p), "adopt") {
			t.Fatalf("got %s", summary(p))
		}
		// Ansible's blockinfile tests' checksums.
		for path, sum := range map[string]string{
			"/etc/tend-block-after":  "a8adeb971358230a28ce554f3b8fdd1ef65fdf1c",
			"/etc/tend-block-before": "16681d1d7f29d173243bb951d6afb9c0824d7bf4",
			"/etc/tend-block-nonl":   "dab16f864025e59125e74d1498ffb2bb048224e6",
		} {
			if got := h.sh("sha1sum < " + path); !strings.HasPrefix(got, sum) {
				t.Errorf("%s: sha1 %s: %q", path, got, h.sh("cat "+path))
			}
		}
		for path, want := range map[string]string{
			"/etc/tend-block-match": "Port 22\n" + fileBlockBegin + "PasswordAuthentication no\n" + fileBlockEnd +
				"Match User a\n  X11Forwarding yes\nMatch User b\n  X11Forwarding no\n",
			"/etc/tend-block-start": fileBlockBegin + "first\n" + fileBlockEnd + "a\nb\n",
			"/etc/tend-block-two":   "# BEGIN two\n2\n# END two\na\n# BEGIN one\n1\n# END one\n",
		} {
			if got := h.sh("cat " + path); got != want {
				t.Errorf("%s: %q", path, got)
			}
		}

		// A block moved by hand stays where it is.
		h.sh(`printf 'a\nb\n# BEGIN TEND MANAGED BLOCK\nfirst\n# END TEND MANAGED BLOCK\n' > /etc/tend-block-start`)
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan after a block moved: %+v", p)
		}

		// Removing them gives every file back, bar the newline added to the
		// last line of the file that had none.
		h.apply(h.graph(""))
		fixtures["/etc/tend-block-nonl"] += "\n"
		for path, content := range fixtures {
			if got := h.sh("cat " + path); got != content {
				t.Errorf("%s after removal: %q", path, got)
			}
		}
	})
}

func TestFileBlockCreatesTheFile(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-tester")
		h.user("tend-tester")
		g := h.graph(`
directory "ssh" {
  path  = "` + home + `/.ssh"
  owner = "tend-tester"
  group = "` + h.group("tend-tester") + `"
  mode  = "0700"
}
file_block "config" {
  path    = "${directory.ssh.path}/config"
  create  = true
  marker  = "# {mark} ANSIBLE MANAGED BLOCK"
  content = "one\ntwo\nthree"
}`)
		if got := summary(h.apply(g)); got != "directory.ssh:create file_block.config:create" {
			t.Fatalf("got %s", got)
		}
		// Its directory's owner and group, 0644; Ansible's chomped-block
		// test's checksum.
		if got := h.sh("stat -c '%U %G %a' " + home + "/.ssh/config; sha1sum < " + home + "/.ssh/config"); got != "tend-tester "+h.group("tend-tester")+" 644\n50d49f528a5f7147c7029ed6220c326b1ee2c4ae  -\n" {
			t.Fatalf("file: %q", got)
		}
		// Removing it deletes the file it emptied.
		if got := summary(h.apply(h.graph(`
directory "ssh" {
  path  = "` + home + `/.ssh"
  owner = "tend-tester"
  group = "` + h.group("tend-tester") + `"
  mode  = "0700"
}`))); got != "file_block.config:delete" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("ls -A " + home + "/.ssh"); got != "" {
			t.Fatalf("left: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(home + "/.ssh") {
			t.Fatal("directory left")
		}

		// Without create, a missing file fails the apply.
		err := fileBlockApplyErr(h, h.graph(`
file_block "x" {
  path    = "`+home+`/.tend-block"
  content = "x"
}`))
		if err == nil || !strings.Contains(err.Error(), home+"/.tend-block does not exist: set create = true, or make the resource that provides it run first") {
			t.Fatalf("err = %v", err)
		}
		if h.exists(home + "/.tend-block") {
			t.Fatal("file created")
		}
		// tend never creates the parent directory.
		err = fileBlockApplyErr(h, h.graph(`
file_block "x" {
  path    = "`+home+`/.tend-missing/config"
  create  = true
  content = "x"
}`))
		if err == nil || !strings.Contains(err.Error(), "the parent directory of "+home+"/.tend-missing/config does not exist: create it first, with a directory resource in depends_on") {
			t.Fatalf("err = %v", err)
		}
		if h.exists(home + "/.tend-missing") {
			t.Fatal("directory created")
		}
	})
}

func TestFileBlockValidate(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-block-valid"
		h.fixture(`printf 'a\nb\n' > `+path, "rm -f "+path)
		cfg := func(content, extra string) *graph.Graph {
			return h.graph(`
file_block "v" {
  path     = "` + path + `"
  content  = "` + content + `"
  validate = "grep -q ok %s"
  ` + extra + `
}`)
		}
		noTemp := func() {
			t.Helper()
			if got := h.sh("ls -A /etc | grep -F .tend- || true"); got != "" {
				t.Fatalf("temp files left: %q", got)
			}
		}
		if err := fileBlockApplyErr(h, cfg("bad", "")); err == nil || !strings.Contains(err.Error(), "validate "+path) {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("cat " + path); got != "a\nb\n" {
			t.Fatalf("file changed: %q", got)
		}
		noTemp()
		if got := summary(h.apply(cfg("ok", ""))); got != "file_block.v:create" {
			t.Fatalf("got %s", got)
		}
		withBlock := "a\nb\n" + fileBlockBegin + "ok\n" + fileBlockEnd
		if got := h.sh("cat " + path); got != withBlock {
			t.Fatalf("file: %q", got)
		}

		// What removal writes is validated too: rejected, it writes nothing.
		err := fileBlockApplyErr(h, h.graph(""))
		if err == nil || !strings.Contains(err.Error(), "validate "+path) || !strings.HasSuffix(err.Error(), `or forget it (on_remove = "forget")`) {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("cat " + path); got != withBlock {
			t.Fatalf("file changed: %q", got)
		}
		noTemp()
		h.apply(cfg("ok", `lifecycle {
    on_remove = "forget"
  }`))
		if got := summary(h.apply(h.graph(""))); got != "file_block.v:forget" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + path); got != withBlock {
			t.Fatalf("forgotten block changed: %q", got)
		}

		// A file the block created, which removal would leave empty, is
		// deleted: nothing is left for validate to reject.
		const created = "/etc/tend-block-valid-new"
		h.fixture("true", "rm -f "+created)
		h.apply(h.graph(`
file_block "v" {
  path     = "` + created + `"
  create   = true
  content  = "ok"
  validate = "grep -q ok %s"
}`))
		if got := summary(h.apply(h.graph(""))); got != "file_block.v:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(created) {
			t.Fatalf("created file left: %q", h.sh("cat "+created))
		}
		noTemp()

		if err := fileBlockLoadErr(h, `
file_block "v" {
  path     = "`+path+`"
  content  = "x"
  validate = "grep"
}`); !strings.Contains(err.Error(), "validate must contain %s, the path of the content to check") {
			t.Fatalf("err = %v", err)
		}
	})
}

// A new path that leads to the same file goes on with the block. With
// another file or marker the old block is deleted first.
func TestFileBlockPathChange(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const target, link = "/etc/tend-block-aliased", "/etc/tend-block-alias"
		h.fixture("printf 'a\\n' > "+target+" && ln -sfn "+target+" "+link, "rm -f "+target+" "+link)
		cfg := func(path, extra string) *graph.Graph {
			return h.graph(`
file_block "b" {
  path    = "` + path + `"
  content = "x"
  ` + extra + `
}`)
		}
		withBlock := "a\n" + fileBlockBegin + "x\n" + fileBlockEnd
		file := func(path, want string) {
			t.Helper()
			if got := h.sh("cat " + path); got != want {
				t.Fatalf("%s: %q, want %q", path, got, want)
			}
		}

		// The same file, named through a link, then by its own path.
		h.apply(cfg(link, ""))
		file(target, withBlock)
		if got := summary(h.apply(cfg(target, ""))); got != "" {
			t.Fatalf("got %s", got)
		}
		file(target, withBlock)
		h.apply(h.graph(""))
		file(target, "a\n")

		// A path change that fails, then taken back.
		const missing = "/etc/tend-block-missing"
		h.apply(cfg(target, ""))
		if err := fileBlockApplyErr(h, cfg(missing, "")); err == nil || !strings.Contains(err.Error(), missing+" does not exist") {
			t.Fatalf("err = %v", err)
		}
		// The old block went first.
		if h.exists(missing) {
			t.Fatal("missing file created")
		}
		file(target, "a\n")
		if got := summary(h.apply(cfg(target, ""))); got != "file_block.b:create" {
			t.Fatalf("got %s", got)
		}
		file(target, withBlock)
		h.apply(h.graph(""))
		file(target, "a\n")

		// A file the block created stays through a marker change, with the
		// mode it was given since.
		const created = "/etc/tend-block-created"
		h.fixture("true", "rm -f "+created)
		h.apply(cfg(created, "create = true"))
		h.sh("chmod 0600 " + created)
		if got := summary(h.apply(cfg(created, `create = true
  marker = "# {mark} other"`))); got != "file_block.b:replace" {
			t.Fatalf("got %s", got)
		}
		file(created, "# BEGIN other\nx\n# END other\n")
		if got := h.sh("stat -c %a " + created); got != "600\n" {
			t.Fatalf("mode %q", got)
		}
		// The new record found the file there, but tend created it: removal
		// deletes it.
		h.apply(h.graph(""))
		if h.exists(created) {
			t.Fatalf("created file left: %q", h.sh("cat "+created))
		}
	})
}

// A new marker for an adopted block needs a decision about the old one:
// forget leaves it beside the new block, delete takes it away.
func TestFileBlockAdoptedIsReplaced(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		for on, want := range map[string]string{"forget": "a\n# BEGIN old\nx\n# END old\n", "delete": "a\n"} {
			path := "/etc/tend-block-replaced-" + on
			h.fixture("printf 'a\\n# BEGIN old\\ny\\n# END old\\n' > "+path, "rm -f "+path)
			cfg := func(marker, lifecycle string) *graph.Graph {
				return h.graph(`
file_block "b" {
  path    = "` + path + `"
  marker  = "# {mark} ` + marker + `"
  content = "x"
  ` + lifecycle + `
}`)
			}
			h.apply(cfg("old", ""))
			h.undecided(cfg("new", ""), "file_block.b")
			h.apply(cfg("new", `lifecycle { on_remove = "`+on+`" }`))
			if got := h.sh("cat " + path); got != want+"# BEGIN new\nx\n# END new\n" {
				t.Fatalf("%s: replaced: %q", on, got)
			}
			// The new block is tend's own.
			h.apply(cfg("new", ""))
			if got := summary(h.apply(h.graph(""))); got != "file_block.b:delete" {
				t.Fatalf("%s: got %s", on, got)
			}
			if got := h.sh("cat " + path); got != want {
				t.Fatalf("%s: after removal: %q", on, got)
			}
		}
	})
}

// A sensitive block's lines are in no plan: it hides the file, so another
// block's change in it shows as sensitive too, until an apply removes it.
func TestFileBlockSensitiveNeighbour(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-block-secret"
		h.fixture("printf 'x\\n' > "+path, "rm -f "+path)
		secret := `
file_block "secret" {
  path      = "` + path + `"
  marker    = "# {mark} secret"
  content   = "password=hunter2"
  sensitive = true
}`
		public := func(content string) string {
			return `
file_block "public" {
  path    = "` + path + `"
  marker  = "# {mark} public"
  content = "` + content + `"
}`
		}
		pub := func(content string) *graph.Graph { return h.graph(secret + public(content)) }
		hidden := func(p *engine.Plan) {
			t.Helper()
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "hunter2") {
				t.Fatalf("the plan shows the secret: %s", raw)
			}
			for _, c := range p.Changes {
				if c.Address == "file_block.public" && (!c.Sensitive || c.TextDiff != "") {
					t.Fatalf("public's change is not hidden: %+v", c)
				}
			}
		}
		hidden(h.apply(h.graph(secret)))
		hidden(h.plan(pub("port=80")))
		h.apply(pub("port=80"))
		hidden(h.plan(pub("port=81")))
		h.apply(pub("port=81"))
		// The plan that removes the secret block hides the file still.
		hidden(h.plan(h.graph(public("port=82"))))
		h.apply(h.graph(public("port=82")))
		// Then the public block's diff shows its own lines.
		p := h.plan(h.graph(public("port=83")))
		if len(p.Changes) != 1 || p.Changes[0].Sensitive || !strings.HasSuffix(p.Changes[0].TextDiff, "\n-port=82\n+port=83\n") {
			t.Fatalf("public's diff: %+v", p.Changes)
		}
		h.apply(h.graph(""))
		if got := h.sh("cat " + path); got != "x\n" {
			t.Fatalf("after removal: %q", got)
		}
	})
}

func TestFileBlockLiteralText(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const html = "<html>\r\n<body>\r\n</body>\r\n</html>\r\n"
		h.fixture(`printf '<html>\r\n<body>\r\n</body>\r\n</html>\r\n' > /etc/tend-block-html`, "rm -f /etc/tend-block-html")
		h.fixture("echo x > /etc/tend-block-target && ln -s /etc/tend-block-target /etc/tend-block-link",
			"rm -f /etc/tend-block-target /etc/tend-block-link")
		g := h.graph(`
file_block "html" {
  path         = "/etc/tend-block-html"
  marker       = "<!-- {mark} [web] (/x) -->"
  insert_after = "^<body>$"
  content      = <<-EOT
    eval "$(zoxide init bash)"
    echo 'single' "double" ` + "`date`" + ` $HOME | tee -a ~/x; *
  EOT
}
file_block "link" {
  path    = "/etc/tend-block-link"
  content = "linked"
}`)
		h.apply(g)
		// No shell involved: the content lands as written; the file's other
		// lines keep their \r\n.
		want := "<html>\r\n<body>\r\n<!-- BEGIN [web] (/x) -->\n" +
			"eval \"$(zoxide init bash)\"\necho 'single' \"double\" `date` $HOME | tee -a ~/x; *\n" +
			"<!-- END [web] (/x) -->\n</body>\r\n</html>\r\n"
		if got := h.sh("cat /etc/tend-block-html"); got != want {
			t.Fatalf("file:\n%q\nwant\n%q", got, want)
		}
		// A symlink is followed: the target is edited, the link stays.
		if got := h.sh("readlink /etc/tend-block-link; cat /etc/tend-block-target"); got != "/etc/tend-block-target\nx\n"+fileBlockBegin+"linked\n"+fileBlockEnd {
			t.Fatalf("link: %q", got)
		}

		h.apply(h.graph(""))
		if got := h.sh("cat /etc/tend-block-html"); got != html {
			t.Fatalf("after removal: %q", got)
		}
		if got := h.sh("readlink /etc/tend-block-link; cat /etc/tend-block-target"); got != "/etc/tend-block-target\nx\n" {
			t.Fatalf("link after removal: %q", got)
		}
	})
}

func TestFileBlockMalformedMarkers(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-block-bad"
		h.fixture(`printf 'a\n# BEGIN TEND MANAGED BLOCK\nb\n' > `+path, "rm -f "+path)
		_, err := h.target.Plan(context.Background(), h.graph(`
file_block "b" {
  path    = "`+path+`"
  content = "x"
}`))
		if err == nil || !strings.Contains(err.Error(), path+`: found the line "# BEGIN TEND MANAGED BLOCK" once and "# END TEND MANAGED BLOCK" 0 times; a block needs one of each, begin first: fix the file`) {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("cat " + path); got != "a\n# BEGIN TEND MANAGED BLOCK\nb\n" {
			t.Fatalf("file changed: %q", got)
		}

		// Two blocks with one marker in one file are one block twice.
		_, err = h.target.Plan(context.Background(), h.graph(`
file_block "a" {
  path    = "/etc/tend-block-twice"
  content = "a"
}
file_block "b" {
  path    = "/etc/tend-block-twice"
  content = "b"
}`))
		if err == nil || !strings.Contains(err.Error(), `both manage file_block "/etc/tend-block-twice: # {mark} TEND MANAGED BLOCK": keep one`) ||
			!strings.Contains(err.Error(), "file_block.a") || !strings.Contains(err.Error(), "file_block.b") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestFileBlockInPurgedDirectory(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("block-purge") + "/d"
		g := h.graph(`
directory "conf" {
  path            = "` + dir + `"
  purge_unmanaged = true
}
file_block "app" {
  path    = "${directory.conf.path}/app.conf"
  create  = true
  content = "x"
}`)
		if got := summary(h.apply(g)); got != "directory.conf:create file_block.app:create" {
			t.Fatalf("got %s", got)
		}
		// The purge keeps the file the block is in, and only that.
		h.sh("touch " + dir + "/stray")
		if got := summary(h.apply(g)); got != "directory.conf:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("ls -A " + dir); got != "app.conf\n" {
			t.Fatalf("directory: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(dir) {
			t.Fatal("directory left")
		}
	})
}

// TestFileBlockInBindMountedFile edits /etc/hosts, which containers
// bind-mount: a rename onto it fails, so it is written in place. A Mac has no
// bind mounts, and its /etc/hosts is not the tests' to change.
func TestFileBlockInBindMountedFile(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		before := h.sh("cat /etc/hosts")
		if got := summary(h.apply(h.graph(`
file_block "hosts" {
  path    = "/etc/hosts"
  content = "192.0.2.1 tend-block.test"
}`))); got != "file_block.hosts:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("getent hosts tend-block.test"); !strings.HasPrefix(got, "192.0.2.1 ") {
			t.Fatalf("getent: %q", got)
		}
		h.apply(h.graph(""))
		if got := h.sh("cat /etc/hosts"); got != before {
			t.Fatalf("after removal: %q, was %q", got, before)
		}
	})
}

// A file tend created is deleted by the removal that empties it, whichever
// block created it; a file that was there, even empty, is kept.
func TestFileBlockCreatedFileGoesLast(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-block-two-created"
		h.fixture("true", "rm -f "+path)
		block := func(name string) string {
			return `
file_block "` + name + `" {
  path    = "` + path + `"
  marker  = "# {mark} ` + name + `"
  create  = true
  content = "` + name + `"
}`
		}
		if got := summary(h.apply(h.graph(block("a") + block("b")))); got != "file_block.a:create file_block.b:create" {
			t.Fatalf("got %s", got)
		}
		// The block that created the file goes first, in its own apply.
		h.apply(h.graph(block("b")))
		if got := h.sh("cat " + path); got != "# BEGIN b\nb\n# END b\n" {
			t.Fatalf("file: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatalf("created file left: %q", h.sh("cat "+path))
		}

		// Deleted by hand, then created again: tend's file all the same.
		const gone = "/etc/tend-block-recreated"
		h.fixture("printf 'a\\n' > "+gone, "rm -f "+gone)
		g := h.graph(`
file_block "b" {
  path    = "` + gone + `"
  create  = true
  content = "x"
}`)
		h.apply(g)
		h.sh("rm " + gone)
		if got := summary(h.plan(g)); got != "file_block.b:create" {
			t.Fatalf("got %s", got)
		}
		h.apply(g)
		h.apply(h.graph(""))
		if h.exists(gone) {
			t.Fatalf("file created again left: %q", h.sh("cat "+gone))
		}

		// An empty file that was there stays.
		const empty = "/etc/tend-block-empty"
		h.fixture("touch "+empty, "rm -f "+empty)
		h.apply(h.graph(`
file_block "b" {
  path    = "` + empty + `"
  create  = true
  content = "x"
}`))
		h.apply(h.graph(""))
		if got := h.sh("cat " + empty); got != "" {
			t.Fatalf("file: %q", got)
		}
	})
}

// A purging directory keeps the file a block is in when the block's path
// reaches it through a link, or through a linked directory.
func TestFileBlockPurgeKeepsLinkedFile(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("block-purged") + "/d"
		h.fixture("mkdir -p "+dir+" && printf 'keep=1\\n' > "+dir+"/app.conf && printf 'keep=2\\n' > "+dir+"/dir.conf"+
			" && ln -sfn "+dir+"/app.conf /etc/tend-block-purged.conf && ln -sfn "+dir+" "+dir+"-link",
			"rm -rf "+dir+" "+dir+"-link /etc/tend-block-purged.conf")
		g := h.graph(`
directory "conf" {
  path            = "` + dir + `"
  purge_unmanaged = true
}
file_block "link" {
  path       = "/etc/tend-block-purged.conf"
  content    = "x=1"
  depends_on = [directory.conf]
}
file_block "dir" {
  path       = "` + dir + `-link/dir.conf"
  content    = "x=2"
  depends_on = [directory.conf]
}`)
		if got := summary(h.apply(g)); got != "directory.conf:create(adopt) file_block.link:create file_block.dir:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + dir + "/app.conf " + dir + "/dir.conf"); got != "keep=1\n"+fileBlockBegin+"x=1\n"+fileBlockEnd+"keep=2\n"+fileBlockBegin+"x=2\n"+fileBlockEnd {
			t.Fatalf("files: %q", got)
		}
		// Only what no resource keeps is purged.
		h.sh("touch " + dir + "/stray")
		if got := summary(h.apply(g)); got != "directory.conf:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("ls -A " + dir); got != "app.conf\ndir.conf\n" {
			t.Fatalf("directory: %q", got)
		}
		h.apply(h.graph(removed("directory.conf", "forget")))
		if got := h.sh("cat " + dir + "/app.conf " + dir + "/dir.conf"); got != "keep=1\nkeep=2\n" {
			t.Fatalf("after removal: %q", got)
		}
	})
}

// Turning sensitive off hides the plan that does it: the content it
// replaces was written while hidden.
func TestFileBlockSensitiveTurnedOff(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const block, file = "/etc/tend-block-sens-off", "/etc/tend-file-sens-off"
		h.fixture("printf 'a\\n' > "+block, "rm -f "+block+" "+file)
		cfg := func(sensitive bool, content string) *graph.Graph {
			flag := ""
			if sensitive {
				flag = "sensitive = true"
			}
			return h.graph(`
file_block "b" {
  path    = "` + block + `"
  content = "` + content + `"
  ` + flag + `
}
file "f" {
  path    = "` + file + `"
  content = "` + content + `"
  ` + flag + `
}`)
		}
		h.apply(cfg(true, "password=hunter2"))
		p := h.plan(cfg(false, "password_file=/etc/tend-secret"))
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "hunter2") {
			t.Fatalf("the plan shows the secret: %s", raw)
		}
		if summary(p) != "file_block.b:update file.f:update" || !p.Changes[0].Sensitive || !p.Changes[1].Sensitive {
			t.Fatalf("plan: %+v", p.Changes)
		}
		h.apply(cfg(false, "password_file=/etc/tend-secret"))
		// Once applied, nothing hides the files any more.
		p = h.plan(cfg(false, "password_file=/etc/tend-secret2"))
		for _, c := range p.Changes {
			if c.Sensitive || !strings.Contains(c.TextDiff, "\n-password_file=/etc/tend-secret\n") || !strings.Contains(c.TextDiff, "\n+password_file=/etc/tend-secret2\n") {
				t.Fatalf("%s: %+v", c.Address, c)
			}
		}
	})
}

// A block in a file reached through a link whose target was deleted since
// has nothing left to delete: removing it succeeds and leaves the link.
func TestFileBlockLinkTargetGone(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("block-gone")
		h.fixture("mkdir -p "+dir+" && printf 'a\\n' > "+dir+"/app.conf && ln -sfn "+dir+"/app.conf /etc/tend-block-gone.conf",
			"rm -rf "+dir+" /etc/tend-block-gone.conf")
		h.apply(h.graph(`
file_block "b" {
  path    = "/etc/tend-block-gone.conf"
  content = "x"
}`))
		h.sh("rm " + dir + "/app.conf")
		if got := summary(h.apply(h.graph(""))); got != "file_block.b:delete" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("readlink /etc/tend-block-gone.conf"); got != dir+"/app.conf\n" {
			t.Fatalf("link: %q", got)
		}
	})
}

// A block whose insert_after matches a line inside another block goes
// after that block, not inside it, where the two would fight.
func TestFileBlockNeverNests(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-block-nest"
		h.fixture("printf 'Port 22\\n' > "+path, "rm -f "+path)
		h.apply(h.graph(`
file_block "a" {
  path          = "` + path + `"
  marker        = "# {mark} A"
  insert_before = "^"
  content       = "PasswordAuthentication no"
}
file_block "b" {
  path         = "` + path + `"
  marker       = "# {mark} B"
  insert_after = "^PasswordAuthentication"
  content      = "PermitRootLogin no"
  depends_on   = [file_block.a]
}`))
		if got := h.sh("cat " + path); got != "# BEGIN A\nPasswordAuthentication no\n# END A\n# BEGIN B\nPermitRootLogin no\n# END B\nPort 22\n" {
			t.Fatalf("file: %q", got)
		}
		h.apply(h.graph(""))
		if got := h.sh("cat " + path); got != "Port 22\n" {
			t.Fatalf("after removal: %q", got)
		}
	})
}

// Two blocks that swap markers in one apply: neither block is lost, and
// removal gives back the file as it was.
func TestFileBlockSwapMarkers(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-block-swap"
		h.fixture("printf 'a\\n' > "+path, "rm -f "+path)
		cfg := func(m1, m2 string) *graph.Graph {
			return h.graph(`
file_block "one" {
  path    = "` + path + `"
  marker  = "# {mark} ` + m1 + `"
  content = "one"
}
file_block "two" {
  path    = "` + path + `"
  marker  = "# {mark} ` + m2 + `"
  content = "two"
}`)
		}
		h.apply(cfg("M1", "M2"))
		// Each block goes on with the record of the marker it takes: the
		// blocks are rewritten where they are, and removal still deletes
		// both.
		if got := summary(h.apply(cfg("M2", "M1"))); got != "file_block.one:update file_block.two:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + path); got != "a\n# BEGIN M1\ntwo\n# END M1\n# BEGIN M2\none\n# END M2\n" {
			t.Fatalf("file: %q", got)
		}
		h.apply(h.graph(""))
		if got := h.sh("cat " + path); got != "a\n" {
			t.Fatalf("after removal: %q", got)
		}
	})
}
