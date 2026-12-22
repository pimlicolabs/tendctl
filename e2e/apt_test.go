package e2e

import (
	"context"
	"os"
	"strings"
	"testing"
)

// planFails plans src on h and fails the test unless the plan fails with
// an error holding every one of want.
func planFails(t *testing.T, h *host, src string, want []string, extra ...string) {
	t.Helper()
	_, err := h.target.Plan(context.Background(), h.graph(src, extra...))
	if err == nil {
		t.Fatal("the plan succeeded")
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("err = %v, want %q in it", err, w)
		}
	}
}

func TestAptPackageNeedsDebian(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		planFails(t, h, `
apt_package "hello" {
  name = "hello"
}`, []string{"apt_package works only on the debian family, and this host is ", `guard it with when = host.os.family == "debian"`})
	})
}

func TestAptRepositoryNeedsDebian(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		key, err := os.ReadFile("testdata/github-cli.asc")
		if err != nil {
			t.Fatal(err)
		}
		planFails(t, h, `
apt_repository "github_cli" {
  name  = "github-cli"
  url   = "https://cli.github.com/packages"
  suite = "stable"
  key   = file("github-cli.asc")
}`, []string{"apt_repository works only on the debian family, and this host is ", `guard it with when = host.os.family == "debian"`}, "github-cli.asc", string(key))
	})
}

// TestAptRepositoryAdopted takes over a repository's files that are there
// before tend: removing them needs a decision; forget leaves them, and
// delete deletes both.
func TestAptRepositoryAdopted(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		key, err := os.ReadFile("testdata/github-cli.asc")
		if err != nil {
			t.Fatal(err)
		}
		const sources, keyring = "/etc/apt/sources.list.d/github-cli.sources", "/etc/apt/keyrings/github-cli.asc"
		h.fixture("mkdir -p /etc/apt/keyrings; printf '%s' "+quote(string(key))+" > "+keyring+`
printf 'Types: deb\nURIs: https://cli.github.com/packages\nSuites: stable\nComponents: main\nSigned-By: `+keyring+`\n' > `+sources,
			"rm -f "+sources+" "+keyring)
		g := h.graph(`
apt_repository "github_cli" {
  name  = "github-cli"
  url   = "https://cli.github.com/packages"
  suite = "stable"
  key   = file("github-cli.asc")
}`, "github-cli.asc", string(key))
		p := h.apply(g)
		if got := summary(p); got != "apt_repository.github_cli:create(adopt)" || len(p.Changes[0].Diff) != 1 {
			t.Fatalf("got %s %+v", got, p.Changes)
		}
		want := h.sh("cat " + sources)

		// Changed by hand: drift, written again.
		h.sh("echo '# by hand' >> " + sources)
		if p := h.plan(g); len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "sources_sha256" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(g)
		if got := h.sh("cat " + sources); got != want {
			t.Fatalf("sources: %q, want %q", got, want)
		}

		h.undecided(h.graph(""), "apt_repository.github_cli")
		h.apply(h.graph(removed("apt_repository.github_cli", "forget")))
		if got := h.sh("cat " + sources); got != want || !h.exists(keyring) {
			t.Fatalf("forgotten, sources: %q", got)
		}
		if got := summary(h.apply(g)); got != "apt_repository.github_cli:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("apt_repository.github_cli", "delete")))
		if h.exists(sources) || h.exists(keyring) {
			t.Fatal("not deleted")
		}
	})
}
