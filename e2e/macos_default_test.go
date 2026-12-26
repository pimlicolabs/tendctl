package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// macDomain is a domain of tend's own in macOS's settings. A test adds its name.
const macDomain = "dev.tend.e2e."

// domain gives the test a domain without keys in the settings of the login user,
// of root and of the system, as a fixture, and returns its name and a function
// that runs defaults as the login user.
func (h *host) domain(name string) (domain string, defaults func(args string) string) {
	h.t.Helper()
	who, err := h.login("id -un").Output()
	if err != nil {
		h.t.Fatal(err)
	}
	login := strings.TrimSpace(string(who))
	domain = macDomain + name
	// The keys go through defaults, as macOS has them in memory; then the empty
	// files, which it leaves.
	undo := ""
	for _, d := range []string{"sudo -u " + login + " defaults delete " + domain, "sudo -u " + login + " defaults -currentHost delete " + domain,
		"defaults delete " + domain, "defaults delete /Library/Preferences/" + domain} {
		undo += d + " >/dev/null 2>&1; "
	}
	home := h.home(login) + "/Library/Preferences/"
	h.fixture("true", undo+"rm -f "+home+domain+".plist "+home+"ByHost/"+domain+".*.plist "+h.home("root")+"/Library/Preferences/"+domain+".plist /Library/Preferences/"+domain+".plist")
	return domain, func(args string) string {
		h.t.Helper()
		return h.sh("sudo -u " + login + " defaults " + args)
	}
}

// macDefault is a macos_default block with the attributes attrs.
func macDefault(name, domain, attrs string) string {
	return fmt.Sprintf("macos_default %q {\n  domain = %q\n  %s\n}\n", name, domain, strings.ReplaceAll(attrs, "; ", "\n  "))
}

// Settings of the login user, for this Mac alone too, of root and of the system.
func TestMacOSDefaultLifecycle(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		domain, defaults := h.domain("defaults")
		// By hand: a key that tend adopts, one that it changes, one that is not its own.
		defaults("write " + domain + " adopted -float 0.1")
		defaults("write " + domain + " changed -int 1")
		defaults("write " + domain + " other -date '2026-01-02 03:04:05 +0000'")
		cfg := func(text string) *graph.Graph {
			return h.graph(macDefault("adopted", domain, `key = "adopted"; value = 0.1; user = host.user`) +
				macDefault("changed", domain, `key = "changed"; value = true; user = host.user`) +
				macDefault("made", domain, `key = "made"; value = { list = [1, 1.5, true, "`+text+`"], none = {} }; user = host.user`) +
				macDefault("host", domain, `key = "made"; value = 2; user = host.user; current_host = true`) +
				macDefault("root", domain, `key = "made"; value = 3; user = "root"`) +
				macDefault("system", domain, `key = "made"; value = 4`))
		}
		if got := summary(h.apply(cfg(`<é & 👍>\u001b\r\n`))); got != "macos_default.adopted:create(adopt) macos_default.changed:create(adopt) macos_default.made:create macos_default.host:create macos_default.root:create macos_default.system:create" {
			t.Fatalf("got %s", got)
		}
		for args, want := range map[string]string{
			"read-type " + domain + " changed":              "Type is boolean\n",
			"read-type " + domain + " adopted":              "Type is float\n",
			"read-type " + domain + " made":                 "Type is dictionary\n",
			"-currentHost read " + domain + " made":         "2\n",
			"read /Library/Preferences/" + domain + " made": "4\n",
			"read-type " + domain + " other":                "Type is date\n",
		} {
			if got := defaults(args); got != want {
				t.Errorf("defaults %s: %q, want %q", args, got, want)
			}
		}
		if got := h.sh("defaults read " + domain + " made"); got != "3\n" {
			t.Errorf("root's: %q", got)
		}
		for i, want := range []string{"1", "1.500000", "true", "<é & 👍>\x1b\r\n"} {
			if got := defaults(fmt.Sprintf("export %s - | plutil -extract made.list.%d raw -n -o - -", domain, i)); got != want {
				t.Errorf("element %d: %q, want %q", i, got, want)
			}
		}

		if got := summary(h.apply(cfg("two"))); got != "macos_default.made:update" {
			t.Fatalf("got %s", got)
		}
		// By hand: another value, another type, and none.
		defaults("write " + domain + " made -string gone")
		defaults("-currentHost write " + domain + " made -string 2")
		h.sh("defaults delete " + domain + " made")
		if p := h.plan(cfg("two")); len(p.Drift) != 3 || summary(p) != "macos_default.made:update macos_default.host:update macos_default.root:create" {
			t.Fatalf("got %s, drift: %+v", summary(p), p.Drift)
		}
		h.apply(cfg("two"))

		// What tend made goes, whatever its value is now. What was there waits for
		// a decision.
		h.undecided(h.graph(""), "macos_default.changed", "macos_default.adopted")
		h.sh("defaults write /Library/Preferences/" + domain + " made -int 5")
		h.apply(h.graph(removed("macos_default.changed", "delete") + removed("macos_default.adopted", "forget")))
		if got := defaults("export " + domain + " - | grep '<key>'"); got != "\t<key>adopted</key>\n\t<key>other</key>\n" {
			t.Errorf("left: %q", got)
		}
		for _, d := range []string{"-currentHost export " + domain, "export /Library/Preferences/" + domain} {
			if got := defaults(d + " - | grep -c '<key>' || true"); got != "0\n" {
				t.Errorf("%s: %s keys left", d, got)
			}
		}
		if out, err := h.try("defaults read " + domain + " made"); err == nil {
			t.Errorf("root's is left: %s", out)
		}
	})
}

// TestMacOSDefaultTriggers restarts what reads a setting, as the example does
// with the Dock, and hides a secret one.
func TestMacOSDefaultTriggers(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		domain, defaults := h.domain("triggers")
		dir := h.scratch("default-triggers")
		cfg := func(token string) *graph.Graph {
			return h.graph(macDefault("token", domain, `key = "token"; value = { token = sensitive("`+token+`") }; user = host.user; triggers = exec.restart`) + `
exec "restart" {
  command      = "echo restarted >> ` + dir + `/log"
  unless       = "true" # only when triggered
  irreversible = true
}`)
		}
		for i, token := range []string{"hunter2-One", "hunter2-Two"} {
			p := h.apply(cfg(token))
			if out, err := json.Marshal(p); err != nil || strings.Contains(string(out), "hunter2") {
				t.Errorf("the plan shows the secret: %v: %s", err, out)
			}
			if got := defaults("export " + domain + " - | plutil -extract token.token raw -n -o - -"); got != token {
				t.Errorf("the token: %q, want %q", got, token)
			}
			if got := h.sh("cat " + dir + "/log"); got != strings.Repeat("restarted\n", i+1) {
				t.Errorf("restarts after %d changes: %q", i+1, got)
			}
		}
	})
}

// TestMacOSDefaultSpellings: macOS's disks take two spellings for one domain.
func TestMacOSDefaultSpellings(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		domain, defaults := h.domain("spellings")
		other := macDomain + "Spellings"
		h.apply(h.graph(macDefault("a", domain, `key = "k"; value = 1; user = host.user`)))
		if _, err := h.target.Plan(t.Context(), h.graph(macDefault("a", domain, `key = "k"; value = 1; user = host.user`)+
			macDefault("b", other, `key = "k"; value = 2; user = host.user`))); err == nil || !strings.Contains(err.Error(), "macos_default.a and macos_default.b both manage") {
			t.Errorf("two spellings: %v", err)
		}
		// The other one alone is the same key: nothing is deleted.
		h.apply(h.graph(macDefault("a", other, `key = "k"; value = 1; user = host.user`)))
		if got := defaults("read " + domain + " k"); got != "1\n" {
			t.Errorf("got %q", got)
		}
		// The case of a key does matter.
		h.apply(h.graph(macDefault("a", domain, `key = "k"; value = 1; user = host.user`) + macDefault("b", domain, `key = "K"; value = 2; user = host.user`)))
	})
}

// TestMacOSDefaultFailures: a create that fails leaves nothing that the next plan
// would adopt, and works once its cause is gone.
func TestMacOSDefaultFailures(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		domain, _ := h.domain("failures")
		fails := func(g *graph.Graph, want string) {
			t.Helper()
			p := h.plan(g)
			if got := summary(p); got != "macos_default.x:create" {
				t.Fatalf("got %s", got)
			}
			if _, err := h.target.Apply(t.Context(), g, p, nil); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want %s", err, want)
			}
			if got := summary(h.plan(g)); got != "macos_default.x:create" {
				t.Errorf("the plan after it: %s", got)
			}
		}
		fails(h.graph(macDefault("x", domain, `key = "k"; value = 1; user = "tend-nobody"`)), "user tend-nobody does not exist")

		// macOS says nothing when it does not write a locked file.
		file := "/Library/Preferences/" + domain + ".plist"
		h.sh("defaults write /Library/Preferences/" + domain + " other 1")
		h.fixture("chflags uchg "+file, "chflags nouchg "+file+" || true")
		system := h.graph(macDefault("x", domain, `key = "k"; value = 1`))
		fails(system, "macOS refuses some writes without saying so")
		h.sh("chflags nouchg " + file)
		h.apply(system)

		// defaults would make the directory, for root alone.
		dir := "/Library/Preferences/" + domain + ".dir"
		deeper := h.graph(macDefault("x", dir+"/a", `key = "k"; value = 1`))
		h.fixture("test ! -e "+dir, "rm -rf "+dir)
		p := h.plan(deeper)
		if _, err := h.target.Apply(t.Context(), deeper, p, nil); err == nil || !strings.Contains(err.Error(), "the parent directory of "+dir+"/a does not exist: create it first") {
			t.Errorf("err = %v", err)
		}
		h.sh("test ! -e " + dir + " && mkdir -m 755 " + dir)
		h.apply(deeper)
		if got := h.sh("defaults read " + dir + "/a k"); got != "1\n" {
			t.Errorf("got %q", got)
		}
	})
}

// TestMacOSDefaultUnreadable: to defaults, a domain that macOS does not let it
// read is an empty one. To tend its keys are not deleted: not by hand, and not by
// a removal that did nothing.
func TestMacOSDefaultUnreadable(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		domain, defaults := h.domain("unreadable")
		cfg := macDefault("x", domain, `key = "k"; value = "tend made this"; user = host.user`)
		g := h.graph(cfg)
		h.apply(g)
		file := strings.TrimSpace(h.sh("ls -d /Users/*/Library/Preferences/" + domain + ".plist"))
		owner := strings.TrimSpace(h.sh("stat -c %U:%G " + file))
		h.sh("chown root:wheel " + file + " && chmod 600 " + file)
		if got := defaults("export " + domain + " - | grep -c '<key>' || true"); got != "0\n" {
			t.Fatalf("defaults still reads the domain: %s keys", got)
		}

		const want = "macOS does not let "
		for what, g := range map[string]*graph.Graph{
			"the resource": g,
			"a new one":    h.graph(cfg + macDefault("y", domain, `key = "other"; value = 1; user = host.user`)),
		} {
			if p, err := h.target.Plan(t.Context(), g); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("the plan of %s: %v, %+v", what, err, p)
			}
		}
		// Of a sensitive value, what head says of the file is hidden.
		secret := h.graph(macDefault("x", domain, `key = "k"; value = sensitive("hunter2-One"); user = host.user`))
		if _, err := h.target.Plan(t.Context(), secret); err == nil || !strings.Contains(err.Error(), " read the domain "+domain+": (output hidden). If it is a protected domain") ||
			!strings.Contains(err.Error(), "--show-sensitive") {
			t.Errorf("the plan of a sensitive value: %v", err)
		}
		for range 2 { // the record stays, so the second is as the first
			p := h.plan(h.graph(""))
			if got := summary(p); got != "macos_default.x:delete" {
				t.Fatalf("got %s", got)
			}
			if _, err := h.target.Apply(t.Context(), h.graph(""), p, nil); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("the removal: %v", err)
			}
		}
		if got := h.sh("plutil -extract k raw -n -o - " + file); got != "tend made this" {
			t.Errorf("the key: %q", got)
		}

		h.sh("chown " + owner + " " + file)
		if p := h.plan(g); len(p.Changes) != 0 || p.HasDrift() {
			t.Errorf("once it can be read: %s, drift: %+v", summary(p), p.Drift)
		}
		h.apply(h.graph(""))
		if got := defaults("export " + domain + " - | grep -c '<key>' || true"); got != "0\n" {
			t.Errorf("%s keys left", got)
		}
	})
}

// TestMacOSDefaultPurge: a directory that purges keeps the settings files.
func TestMacOSDefaultPurge(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		dir := "/Library/Preferences/" + macDomain + "purge"
		h.fixture("test ! -e "+dir, "rm -rf "+dir)
		cfg := func(value int) *graph.Graph {
			return h.graph(fmt.Sprintf(`
directory "d" {
  path            = %q
  purge_unmanaged = true
}
`, dir) + macDefault("x", dir+"/app", fmt.Sprintf(`key = "k"; value = %d; depends_on = [directory.d]`, value)))
		}
		h.apply(cfg(1))
		h.sh("touch " + dir + "/stray")
		if got := summary(h.apply(cfg(2))); got != "directory.d:update macos_default.x:update" {
			t.Errorf("got %s", got)
		}
		if got := h.sh("ls " + dir + " && defaults read " + dir + "/app k"); got != "app.plist\n2\n" {
			t.Errorf("got %q", got)
		}
	})
}

// TestMacOSDefaultOfNewUser: the user and then their home are made in the same
// apply, and once both are gone nothing is left to delete.
func TestMacOSDefaultOfNewUser(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		const user = "tend-default"
		home := h.home(user)
		h.canDeleteUsers()
		exists := "dscl . -read /Users/" + user + " UniqueID"
		h.fixture("! "+exists+" 2>/dev/null && test ! -e "+home, "! "+exists+" 2>/dev/null || sysadminctl -deleteUser "+user+" 2>/dev/null; test ! -e "+home)
		account := `
exec "user" {
  command = "sysadminctl -addUser ` + user + ` -shell /bin/zsh -home ` + home + ` && ` + exists + `"
  unless  = "` + exists + `"
  undo    = "! ` + exists + ` || { sysadminctl -deleteUser ` + user + ` && ! ` + exists + `; }"
}
`
		setting := macDefault("x", "NSGlobalDomain", `key = "`+macDomain+`new"; value = [1, "a"]; user = "`+user+`"; depends_on = [exec.user]`)
		// sysadminctl does not make the home.
		g := h.graph(account + setting)
		p := h.plan(g)
		if got := summary(p); got != "exec.user:create macos_default.x:create" {
			t.Fatalf("got %s", got)
		}
		if _, err := h.target.Apply(t.Context(), g, p, nil); err == nil || !strings.Contains(err.Error(), "home directory "+home+" of "+user+" does not exist: create it first") {
			t.Fatalf("err = %v", err)
		}
		if h.exists(home) {
			t.Fatal("the failed create made the home")
		}
		h.apply(h.graph(""))

		both := strings.ReplaceAll(account, " && "+exists+`"`+"\n  unless", " && createhomedir -c -u "+user+" && "+exists+`"`+"\n  unless") + setting
		if got := summary(h.apply(h.graph(both))); got != "exec.user:create macos_default.x:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.as(user, "defaults read NSGlobalDomain "+macDomain+"new | tr -d ' \\n'; stat -f %Su ~/Library/Preferences/.GlobalPreferences.plist"); got != "(1,a)"+user+"\n" {
			t.Errorf("got %q", got)
		}
		// Deleted by hand, with all settings of theirs.
		h.sh("sysadminctl -deleteUser " + user + " 2>/dev/null; ! " + exists + " 2>/dev/null && test ! -e " + home)
		h.apply(h.graph(""))
	})
}

// TestMacOSDefaultCancel stops applies in the middle: each key that is there was
// recorded, so none is adopted, and the next apply makes the rest.
func TestMacOSDefaultCancel(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		domain, defaults := h.domain("cancel")
		const keys = 40
		var cfg strings.Builder
		for i := range keys {
			cfg.WriteString(macDefault(fmt.Sprintf("k%d", i), domain, fmt.Sprintf(`key = "k%d"; value = %d; user = host.user`, i, i)))
		}
		g := h.graph(cfg.String())
		for i, wait := range []time.Duration{0, 5 * time.Millisecond, 12 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond} {
			ctx, cancel := context.WithCancel(t.Context())
			started := 0
			_, err := h.target.Apply(ctx, g, nil, func(e engine.Event) {
				if e.Kind == "start" {
					if started++; started == 2 {
						time.AfterFunc(wait, cancel)
					}
				}
			})
			cancel()
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v", err)
			}
			t.Logf("after %s: %v", wait, err)
			p := h.plan(g)
			made := strings.Count(defaults("export "+domain+" -"), "<key>")
			if made != keys-len(p.Changes) || len(p.Changes) == 0 || p.HasDrift() || strings.Contains(summary(p), "adopt") {
				t.Fatalf("stop %d: %d keys made, next plan: %s, drift: %+v", i, made, summary(p), p.Drift)
			}
		}
		h.apply(g)
	})
}

// TestPlistEncode has macOS read what plistencode writes.
func TestPlistEncode(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		dir := h.scratch("plist")
		h.apply(h.graph(`
file "plist" {
  path    = "` + dir + `/job.plist"
  content = plistencode({
    Label                = "dev.tend.e2e.job"
    ProgramArguments     = ["/bin/sh", "-c", "echo '<é & \"👍\">'\n\t]]>\r\n"]
    RunAtLoad            = true
    StartInterval        = 9223372036854775807
    Nice                 = -1
    Rate                 = 0.1
    EnvironmentVariables = {}
    WatchPaths           = []
  })
}`))
		if got := h.sh("plutil -lint " + dir + "/job.plist"); got != dir+"/job.plist: OK\n" {
			t.Fatalf("plutil: %q", got)
		}
		// 0.1 is as plutil writes it.
		const want = `{"EnvironmentVariables":{},"Label":"dev.tend.e2e.job","Nice":-1,"ProgramArguments":["/bin/sh","-c","echo '<é & \"👍\">'\n\t]]>\r\n"],"Rate":0.10000000000000001,"RunAtLoad":true,"StartInterval":9223372036854775807,"WatchPaths":[]}`
		var got, wanted any
		out := h.sh("plutil -convert json -o - " + dir + "/job.plist")
		for text, into := range map[string]*any{out: &got, want: &wanted} {
			d := json.NewDecoder(strings.NewReader(text))
			d.UseNumber()
			if err := d.Decode(into); err != nil {
				t.Fatalf("%v: %s", err, text)
			}
		}
		if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", wanted) {
			t.Fatalf("macOS reads %q, want %q", got, wanted)
		}
	})
}
