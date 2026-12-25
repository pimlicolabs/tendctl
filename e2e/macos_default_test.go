package e2e

import (
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// The domain is one of tend's own, in the settings of the login user, of root
// and of the system.
func TestMacOSDefaultLifecycle(t *testing.T) {
	onHosts(t, hosts{family: "macos", droplet: true}, func(t *testing.T, h *host) {
		const domain = "dev.tend.e2e.defaults"
		login := strings.TrimSpace(h.sh("stat -f %Su /dev/console"))
		defaults := func(args string) string {
			t.Helper()
			return h.sh("sudo -u " + login + " defaults " + args)
		}
		h.fixture("true", "sudo -u "+login+" defaults delete "+domain+"; defaults delete "+domain+"; defaults delete /Library/Preferences/"+domain+
			"; rm -f /Users/"+login+"/Library/Preferences/"+domain+".plist /Users/"+login+"/Library/Preferences/ByHost/"+domain+".*.plist /var/root/Library/Preferences/"+domain+".plist /Library/Preferences/"+domain+".plist")
		// By hand: a key that tend adopts, one that it changes, one that is not its own.
		defaults("write " + domain + " adopted -float 0.1")
		defaults("write " + domain + " changed -int 1")
		defaults("write " + domain + " other -date '2026-01-02 03:04:05 +0000'")
		cfg := func(text string) *graph.Graph {
			var out strings.Builder
			for _, r := range [][2]string{
				{"adopted", "key = \"adopted\"\n value = 0.1\n user = host.user"},
				{"changed", "key = \"changed\"\n value = true\n user = host.user"},
				{"made", "key = \"made\"\n value = { list = [1, 1.5, true, \"" + text + "\"], none = {} }\n user = host.user"},
				{"host", "key = \"made\"\n value = 2\n user = host.user\n current_host = true"},
				{"root", "key = \"made\"\n value = 3\n user = \"root\""},
				{"system", "key = \"made\"\n value = 4"},
			} {
				out.WriteString("macos_default \"" + r[0] + "\" {\n domain = \"" + domain + "\"\n " + r[1] + "\n}\n")
			}
			return h.graph(out.String())
		}
		const text = `<é & 👍>\u001b\r\n`
		g := cfg(text)
		if got := summary(h.apply(g)); got != "macos_default.adopted:create(adopt) macos_default.changed:create(adopt) macos_default.made:create macos_default.host:create macos_default.root:create macos_default.system:create" {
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

		if got := summary(h.apply(cfg("two"))); got != "macos_default.made:update" {
			t.Fatalf("got %s", got)
		}
		// By hand: another value, and none.
		defaults("write " + domain + " made -string gone")
		h.sh("defaults delete " + domain + " made")
		if p := h.plan(cfg("two")); len(p.Drift) != 2 {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg("two"))

		h.undecided(h.graph(""), "macos_default.changed", "macos_default.adopted")
		h.apply(h.graph(removed("macos_default.changed", "delete") + removed("macos_default.adopted", "forget")))
		if got := defaults("export " + domain + " - | grep '<key>'"); got != "\t<key>adopted</key>\n\t<key>other</key>\n" {
			t.Fatalf("left: %q", got)
		}
	})
}
