package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// The files these tests edit hold s3cret in some line, which a sensitive
// resource hides: no plan, error or progress message may show it, whichever
// resource it is about.
const hiddenSecret = "s3cret"

// noSecret fails the test when v, as JSON, holds the secret.
func noSecret(t *testing.T, what string, v any) {
	t.Helper()
	if raw, _ := json.Marshal(v); strings.Contains(string(raw), hiddenSecret) {
		t.Fatalf("%s shows the secret: %s", what, raw)
	}
}

// hiddenApply plans and applies g, and fails the test when the plan, the
// progress or the error shows the secret. The host need not be converged.
func hiddenApply(h *host, what string, g *graph.Graph) (*engine.Plan, error) {
	h.t.Helper()
	p := h.plan(g)
	noSecret(h.t, what+": the plan", p)
	_, err := h.target.Apply(context.Background(), g, p, func(e engine.Event) { noSecret(h.t, what+": progress", e) })
	if err != nil {
		noSecret(h.t, what+": the error", err.Error())
	}
	return p, err
}

func hiddenPass(path string) string {
	return fmt.Sprintf(`
file_line "pass" {
  path      = %q
  regexp    = "^DB_PASSWORD="
  line      = "DB_PASSWORD=s3cret"
  sensitive = true
}`, path)
}

// Two file_lines whose regexps both match the secret line rewrite each
// other's: the plan of the one that is not sensitive finds the secret among
// its lines, and shows its SHA-256.
func TestHiddenFileLineMatchedByAnother(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-hidden-app.env"
		fileLineFixture(h, path, "A=1\n")
		g := h.graph(hiddenPass(path) + `
file_line "host" {
  path   = "` + path + `"
  regexp = "^DB_"
  line   = "DB_HOST=10.0.0.5"
}`)
		seen := false
		for i := range 4 {
			p, err := hiddenApply(h, fmt.Sprintf("apply %d", i+1), g)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range p.Changes {
				if c.Address != "file_line.host" || c.Action != engine.Update {
					continue
				}
				seen = true
				want := "[{lines [DB_HOST=10.0.0.5 sha256:"
				if got := fmt.Sprint(c.Diff); !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "] [DB_HOST=10.0.0.5]}]") {
					t.Errorf("diff %s", got)
				}
				if len(p.Drift) != 1 || !strings.HasPrefix(fmt.Sprint(p.Drift[0].Diff), "[{lines [DB_HOST=10.0.0.5] [DB_HOST=10.0.0.5 sha256:") {
					t.Errorf("drift %+v", p.Drift)
				}
			}
		}
		if !seen {
			t.Error("no plan updated file_line.host: the test shows nothing")
		}
	})
}

// A resource that starts or stops hiding a file changes how the plans of the
// others show it, and is no change of the file: nothing drifts.
func TestHiddenFileAppearsAndLeaves(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-hidden-turns.env"
		fileLineFixture(h, path, "PORT=1\nDB_PASSWORD=s3cret\n")
		others := `
file_line "port" {
  path   = "` + path + `"
  regexp = "^PORT="
  line   = "PORT=2"
}
file_replace "mode" {
  path        = "` + path + `"
  regexp      = "^MODE=.*$"
  replacement = "MODE=on"
}
file_block "b" {
  path    = "` + path + `"
  content = "B=1"
}`
		quiet := func(what string, g *graph.Graph) {
			t.Helper()
			p := h.plan(g)
			noSecret(t, what, p)
			if p.HasDrift() || len(p.Unrecorded) > 0 {
				t.Fatalf("%s: drift %+v, unrecorded %v", what, p.Drift, p.Unrecorded)
			}
		}
		alone := h.graph(others)
		both := h.graph(others + hiddenPass(path))
		for _, leaves := range []string{"", removed("file_line.pass", "forget")} {
			h.apply(alone)
			quiet("the secret appears", both)
			if got := summary(h.apply(both)); got != "file_line.pass:create" {
				t.Fatalf("got %s", got)
			}
			quiet("both", both)

			// What was put in by hand meanwhile is the secret's neighbour.
			h.sh("sed -i 's/^PORT=.*/PORT=s3cret/; s/^B=.*/B=s3cret/' " + path + " && echo MODE=s3cret >> " + path)
			out := h.graph(others + leaves)
			for what, g := range map[string]*graph.Graph{"changed by hand": both, "changed by hand, and the secret leaves": out} {
				p := h.plan(g)
				noSecret(t, what, p)
				if len(p.Drift) != 3 || p.Count(engine.Update) != 3 {
					t.Fatalf("%s: %s, drift %+v", what, summary(p), p.Drift)
				}
			}
			if p := h.apply(out); p.Count(engine.Update) != 3 {
				t.Fatalf("got %s", summary(p))
			}
			quiet("the secret left", alone)
			if got := h.sh("grep -c '^DB_PASSWORD=s3cret$' " + path); got != "1\n" {
				t.Fatalf("the line did not stay: %q", got)
			}
			if got := h.sh("grep -rl s3cret " + h.stateDir() + " || true"); got != "" {
				t.Fatalf("the state still holds the secret: %q", got)
			}
			h.sh("sed -i '/^MODE=/d' " + path)
		}
	})
}

// A resource found by its text has that text in its ID. Once the config
// hides it, the plan that replaces or removes the old resource does not show
// it either.
func TestHiddenFileOldID(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		for _, tc := range []struct{ name, plain, hidden, removal string }{
			{"line", `
  line = "DB_PASSWORD=s3cret"`, `
  regexp    = "^DB_PASSWORD="
  line      = "DB_PASSWORD=s3cret"
  sensitive = true`, "DB_PASSWORD"},
			{"replace", `
  regexp      = "^DB_PASSWORD=.*$"
  replacement = "DB_PASSWORD=s3cret"`, `
  regexp      = "^DB_PASSWORD=.*$"
  replacement = "DB_PASSWORD=s3cret"
  sensitive   = true`, ""},
		} {
			path := "/etc/tend-hidden-id-" + tc.name
			fileLineFixture(h, path, "A=1\nDB_PASSWORD=old\n")
			block := func(name, attrs string) *graph.Graph {
				return h.graph(fmt.Sprintf("file_%s %q {\n  path = %q%s\n}", tc.name, name, path, attrs))
			}
			h.apply(block("pass", tc.plain))
			p, err := hiddenApply(h, tc.name+" turned sensitive", block("pass", tc.hidden))
			if err != nil || summary(p) != "file_"+tc.name+".pass:replace" || !strings.Contains(p.Changes[0].OldID, "sha256:") {
				t.Fatalf("%s: %v, %+v", tc.name, err, p.Changes)
			}
			h.apply(block("pass", tc.plain))
			p, err = hiddenApply(h, tc.name+" renamed", block("renamed", tc.hidden))
			if err != nil || p.Count(engine.Delete) != 1 {
				t.Fatalf("%s: %v, %s", tc.name, err, summary(p))
			}
			h.apply(h.graph(""))
		}
	})
}

// Errors quote no text of a hidden file: neither the text a regexp matched
// nor what a validate command printed about it.
func TestHiddenFileErrors(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-hidden-errors.env"
		fileLineFixture(h, path, "A=1\nDB_PASSWORD=s3cret\n")
		h.apply(h.graph(hiddenPass(path)))
		const validate = `
  validate = "cat %s; false"
}`
		at := "\n  path = \"" + path + "\""
		for name, block := range map[string]string{
			"file_line":    `file_line "x" {` + at + "\n  line = \"B=1\"" + validate,
			"file_replace": `file_replace "x" {` + at + "\n  regexp = \"^A=.*$\"\n  replacement = \"A=2\"" + validate,
			"file_block":   `file_block "x" {` + at + "\n  content = \"B=1\"" + validate,
			"file": `file "x" {` + at + `
  content   = "DB_PASSWORD=s3cret\nB=1\n"
  sensitive = true` + validate,
		} {
			_, err := hiddenApply(h, name, h.graph(hiddenPass(path)+"\n"+block))
			if err == nil || !strings.Contains(err.Error(), "validate "+path+": exit status 1") || !strings.Contains(err.Error(), "not shown") {
				t.Errorf("%s: %v", name, err)
			}
		}
		_, err := h.target.Plan(context.Background(), h.graph(hiddenPass(path)+`
file_replace "x" {`+at+`
  regexp      = "^DB_PASSWORD=.*$"
  replacement = "$0$0"
}`))
		if err == nil || strings.Contains(err.Error(), hiddenSecret) || !strings.Contains(err.Error(), "make regexp stop matching") {
			t.Errorf("replacing again: %v", err)
		}
	})
}

// hosts_entry shows the lines of /etc/hosts that hold its names, which can
// hold more, as SHA-256 when a resource hides the file.
func TestHiddenHostsFile(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		heAppend(h, "10.9.0.1 web.tend.test s3cret.tend.test\n10.9.0.7 key.tend.test\n")
		const hide = `
file_replace "hide" {
  path        = "/etc/hosts"
  regexp      = "^10.9.0.7 .*$"
  replacement = "10.9.0.7 s3cret-key.tend.test"
  sensitive   = true
}`
		p, err := hiddenApply(h, "create", h.graph(hide+heEntry("web", "10.9.0.2", "web.tend.test")))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range p.Changes {
			if c.Address == "hosts_entry.web" && !strings.HasSuffix(fmt.Sprint(c.Diff[0]), "] [10.9.0.2 web.tend.test]}") {
				t.Errorf("diff %v", c.Diff)
			}
		}
		h.sh("echo '10.9.0.3 web.tend.test s3cret.tend.test' >> /etc/hosts")
		if p, err = hiddenApply(h, "changed by hand", h.graph(hide+heEntry("web", "10.9.0.2", "web.tend.test"))); err != nil || len(p.Drift) != 1 {
			t.Fatalf("%v, drift %+v", err, p.Drift)
		}
		g := h.graph(heEntry("web", "10.9.0.2", "web.tend.test"))
		h.apply(g)
		h.apply(h.graph(removed("hosts_entry.web", "delete")))
	})
}

// mount and swap_file show the entries of a hidden /etc/fstab for their path
// as SHA-256, in the drift too, but for the one the config says.
func TestHiddenFstab(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		h.sh(`printf '%s\n' '//nas/key /mnt/tend-hidden-key cifs noauto 0 0' '//nas/s3cret /mnt/tend-hidden cifs username=s3cret,noauto 0 0' '/tend-hidden.swap none swap noauto,x-s3cret 0 0' >> /etc/fstab`)
		h.fixture("dd if=/dev/zero of=/tend-hidden.swap bs=1M count=1 2>/dev/null && printf SWAPSPACE2 | dd of=/tend-hidden.swap bs=1 seek=$(( $(getconf PAGESIZE) - 10 )) conv=notrunc 2>/dev/null", "rm -f /tend-hidden.swap")
		const hide = `
file_line "key" {
  path      = "/etc/fstab"
  regexp    = "^//nas/key "
  line      = "//nas/key /mnt/tend-hidden-key cifs username=s3cret,noauto 0 0"
  sensitive = true
}`
		const mount = `
mount "x" {
  path       = "/mnt/tend-hidden"
  source     = "tmpfs"
  fstype     = "tmpfs"
  options    = ["noauto"]
  fstab_only = true
}`
		const line = "tmpfs /mnt/tend-hidden tmpfs noauto 0 0"
		// shown checks a diff of the fstab attribute: what was there is
		// hidden, the config's own line is not.
		shown := func(what string, d []engine.FieldDiff, own string) {
			t.Helper()
			for _, f := range d {
				if f.Attr == "fstab" {
					if got := fmt.Sprint(f); !strings.HasPrefix(got, "{fstab [sha256:") || !strings.HasSuffix(got, "] ["+own+"]}") {
						t.Errorf("%s: %s", what, got)
					}
					return
				}
			}
			t.Errorf("%s: no fstab in %v", what, d)
		}
		p := h.plan(h.graph(hide + mount + `
swap_file "s" {
  path = "/tend-hidden.swap"
  size = "1M"
}`))
		noSecret(t, "the first plan", p)
		for _, c := range p.Changes {
			switch c.Address {
			case "mount.x":
				shown("mount", c.Diff, line)
			case "swap_file.s":
				shown("swap_file", c.Diff, "/tend-hidden.swap none swap sw 0 0")
			}
		}

		g := h.graph(hide + mount)
		if _, err := hiddenApply(h, "create", g); err != nil {
			t.Fatal(err)
		}
		h.sh("sed -i 's|^" + line + "$|//nas/s3cret /mnt/tend-hidden cifs noauto 0 0|' /etc/fstab")
		p, err := hiddenApply(h, "changed by hand", g)
		if err != nil || len(p.Drift) != 1 || summary(p) != "mount.x:update" {
			t.Fatalf("%v, %s, drift %+v", err, summary(p), p.Drift)
		}
		shown("changed by hand", p.Changes[0].Diff, line)
		h.apply(h.graph(removed("mount.x", "delete")))
	})
}

// authorized_key shows the options and the comment of its key's line in a
// hidden authorized_keys as SHA-256.
func TestHiddenAuthorizedKeys(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.user("tend-ak")
		keys := akKeys("tend-ak")
		akWrite(h, "tend-ak", keys, "# key\nno-pty,environment=\"TOKEN=s3cret\" "+akEd25519+" s3cret@host\n", "0600")
		g := h.graph(`
file_line "hide" {
  path      = "` + keys + `"
  regexp    = "^# .*key"
  line      = "# s3cret key"
  sensitive = true
}
authorized_key "k" {
  user    = "tend-ak"
  key     = "` + akEd25519 + ` me@laptop"
  options = ["no-pty"]
}`)
		p, err := hiddenApply(h, "create", g)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range p.Changes {
			if c.Address != "authorized_key.k" {
				continue
			}
			got := akDiff(c.Diff)
			if !strings.HasPrefix(got, "comment: sha256:") || !strings.Contains(got, " -> me@laptop\noptions: [no-pty sha256:") {
				t.Errorf("diff %s", got)
			}
		}
		h.sh("sed -i 's/me@laptop/s3cret@host/' " + keys)
		if p, err = hiddenApply(h, "changed by hand", g); err != nil || len(p.Drift) != 1 {
			t.Fatalf("%v, drift %+v", err, p.Drift)
		}
		h.apply(h.graph(removed("authorized_key.k", "delete")))
	})
}
