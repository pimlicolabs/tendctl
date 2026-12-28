package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// TestPackageReplaced changes the name of an apt_package or a dnf_package that
// another package depends on. The old one goes once the new one is installed:
// what the new one serves as well stays, and the plan asks nothing about it.
// When the new one does not serve what a person installed, the old one stays,
// and the next plan asks. What the package triggers finds the new one alone.
func TestPackageReplaced(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		typ := "apt_package"
		install := func(pkg string) { h.sh(aptWait + "w apt-get install -y -q " + pkg + " >/dev/null") }
		dependency := func(pkg string) { h.sh(aptWait + "w apt-mark auto " + pkg) }
		packages := func() string {
			return h.sh(`dpkg-query -W -f='${db:Status-Abbrev} ${Package}\n' 'tend-test*' | sed -n 's/^ii  *//p' | sort | xargs`)
		}
		if h.family == "rhel" {
			typ = "dnf_package"
			// dnf install leaves the reason of what is installed as it is.
			install = func(pkg string) { h.sh("! rpm -q " + pkg + " || rpm -e " + pkg + "; dnf -y -q install " + pkg) }
			dependency = h.markDependency
			packages = func() string { return strings.Join(strings.Fields(tendTestPackages(h)), " ") }
			h.rpmRepo()
		} else {
			h.debRepo()
		}
		installed := func(want string) {
			t.Helper()
			if got := strings.TrimSpace(packages()); got != want {
				t.Fatalf("installed: %q, want %q", got, want)
			}
		}
		seen := h.scratch("mta") + "/seen"
		list := "dpkg -l 'tend-test-mta*' | grep -c ^ii"
		if h.family == "rhel" {
			list = "rpm -qa 'tend-test-mta*' | wc -l"
		}
		cfg := func(name, lifecycle string) *graph.Graph {
			return h.graph(typ + ` "mta" {
  name = "` + name + `"
` + lifecycle + `
}
exec "reader" {
  command      = "` + list + ` > ` + seen + `"
  creates      = "` + seen + `"
  undo         = "rm -f ` + seen + `"
  triggered_by = ` + typ + `.mta
}`)
		}
		replace := func(name string) {
			t.Helper()
			p := h.apply(cfg(name, ""))
			if got := summary(p); got != typ+".mta:replace exec.reader:trigger" || p.Changes[0].Takes != nil {
				t.Fatalf("got %s, %+v", got, p.Changes)
			}
			installed("tend-test-mailer " + name)
			want(t, "what the exec saw", h.sh("cat "+seen), "1\n")
		}
		h.apply(cfg("tend-test-mta-a", ""))
		install("tend-test-mailer")
		replace("tend-test-mta-b")
		dependency("tend-test-mailer")
		replace("tend-test-mta-a")

		install("tend-test-mailer")
		g := cfg("tend-test", "")
		const refusal = "removing it also removes tend-test-mailer, which is marked as installed by hand"
		if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err == nil || !strings.Contains(err.Error(), refusal) {
			t.Fatalf("err = %v", err)
		}
		installed("tend-test tend-test-mailer tend-test-mta-a")
		p := h.undecided(g, typ+".mta")
		if got := p.Problems[0].Message; !strings.HasPrefix(got, refusal) || !strings.Contains(got, "To leave tend-test-mta-a on the host instead, set\n  lifecycle {\n    on_remove = \"forget\"\n  }\nin the resource.") {
			t.Fatalf("message: %s", got)
		}
		h.apply(cfg("tend-test", "  lifecycle {\n    on_remove = \"forget\"\n  }"))
		installed("tend-test tend-test-mailer tend-test-mta-a")
	})
}
