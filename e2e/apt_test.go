package e2e

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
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
		h.install("ca-certificates")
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

// TestAptRepositoryIgnoredFile changes one of a repository's files in the
// config while the other, changed by hand, is ignored: that one stays as it
// is, whichever it is, also when it is gone.
func TestAptRepositoryIgnoredFile(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.install("ca-certificates")
		h.fixture("true", dropTendRepos)
		const sources, keyring = "/etc/apt/sources.list.d/tend-gh.sources", "/etc/apt/keyrings/tend-gh.asc"
		src, extra := githubCLI(t, "tend-gh", "")
		for _, tc := range []struct {
			ignored, attr, path, changed string
			edit, src, key               string
		}{
			{ignored: "sources_sha256", attr: "key_sha256", path: sources, changed: keyring,
				edit: "echo '# by hand' >> " + sources, src: src, key: extra[1] + "\n"},
			{ignored: "key_sha256", attr: "sources_sha256", path: keyring, changed: sources,
				edit: "echo >> " + keyring, src: strings.Replace(src, "/packages", "/packages/", 1), key: extra[1]},
			{ignored: "sources_sha256", attr: "key_sha256", path: sources, changed: keyring,
				edit: "rm " + sources, src: src, key: extra[1] + "\n"},
		} {
			cfg := func(src, key string) *graph.Graph {
				return h.graph(strings.Replace(src, "\n}", "\n  lifecycle {\n    ignore_changes = [\""+tc.ignored+"\"]\n  }\n}", 1), extra[0], key)
			}
			read := func(path string) string { return h.sh("cat " + path + " 2>/dev/null || echo gone") }
			h.apply(cfg(src, extra[1]))
			h.sh(tc.edit)
			byHand, before := read(tc.path), read(tc.changed)
			if p := h.plan(cfg(src, extra[1])); !p.Empty() {
				t.Fatalf("%s is not ignored: %+v", tc.ignored, p.Changes)
			}
			p := h.apply(cfg(tc.src, tc.key))
			if got := summary(p); got != "apt_repository.r:update" || len(p.Changes[0].Diff) != 1 || p.Changes[0].Diff[0].Attr != tc.attr {
				t.Fatalf("got %+v", p.Changes)
			}
			if got := read(tc.path); got != byHand {
				t.Fatalf("%s after %q: %q, want %q", tc.path, tc.edit, got, byHand)
			}
			if got := read(tc.changed); got == before {
				t.Fatalf("%s did not change", tc.changed)
			}
			h.apply(h.graph(""))
			if got := tendRepoFiles(h); got != "" {
				t.Fatalf("left %q", got)
			}
		}
	})
}

// githubCLI is an apt_repository "r" of GitHub's packages with the name and
// path given, and the key file its config reads.
func githubCLI(t *testing.T, name, path string) (src string, extra []string) {
	t.Helper()
	key, err := os.ReadFile("testdata/github-cli.asc")
	if err != nil {
		t.Fatal(err)
	}
	return `
apt_repository "r" {
  name  = "` + name + `"
  url   = "https://cli.github.com/packages` + path + `"
  suite = "stable"
  key   = file("github-cli.asc")
}
`, []string{"github-cli.asc", string(key)}
}

// tendRepoFiles lists the files of apt repositories named tend-*.
func tendRepoFiles(h *host) string {
	return strings.Join(strings.Fields(h.sh("cd /etc/apt; ls -d keyrings/tend-* sources.list.d/tend-* 2>/dev/null || true")), " ")
}

const dropTendRepos = "rm -f /etc/apt/keyrings/tend-* /etc/apt/sources.list.d/tend-*"

// TestAptRepositoryRenamed renames a repository: apt refuses two sources
// that give one repository different keys, so the old one goes first. The
// new one is tend's own.
func TestAptRepositoryRenamed(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.install("ca-certificates")
		h.fixture("true", dropTendRepos)
		for _, name := range []string{"tend-gh1", "tend-gh2"} {
			src, extra := githubCLI(t, name, "")
			h.apply(h.graph(src, extra...))
			if got, want := tendRepoFiles(h), "keyrings/"+name+".asc sources.list.d/"+name+".sources"; got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		}
		h.apply(h.graph(""))
		if got := tendRepoFiles(h); got != "" {
			t.Fatalf("left %q", got)
		}
	})
}

// TestAptRepositoryUnusable: a repository apt cannot use fails every apply,
// and leaves the host as it was, for apt to go on working: nothing for a new
// one, the files it had for a changed one.
func TestAptRepositoryUnusable(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.install("ca-certificates")
		h.fixture("true", dropTendRepos)
		fails := func(files string) {
			t.Helper()
			src, extra := githubCLI(t, "tend-gh", "/nothing")
			g := h.graph(src, extra...)
			for i := range 2 {
				p := h.plan(g)
				if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), "does not have a Release file") {
					t.Fatalf("apply %d, %s: err = %v", i, summary(p), err)
				}
				if got := tendRepoFiles(h); got != files {
					t.Fatalf("files %q, want %q", got, files)
				}
			}
		}
		fails("")
		src, extra := githubCLI(t, "tend-gh", "")
		g := h.graph(src, extra...)
		if got := summary(h.apply(g)); got != "apt_repository.r:create" {
			t.Fatalf("got %s", got)
		}
		fails("keyrings/tend-gh.asc sources.list.d/tend-gh.sources")
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("changed: %s %+v", summary(p), p.Drift)
		}
	})
}

// TestAptRepositoryUnreachable: a repository apt cannot reach, of which
// apt-get update only warns, fails the apply and leaves nothing, so no
// package comes from the distribution's archive in its place. Another
// repository on the host that cannot be reached is no reason to fail, and
// the lists of the others stay.
func TestAptRepositoryUnreachable(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.install("ca-certificates")
		h.fixture("true", dropTendRepos)
		src, extra := githubCLI(t, "tend-gh", "")
		src += `
apt_package "gh" {
  name       = "gh"
  depends_on = [apt_repository.r]
}
`
		g := h.graph(strings.Replace(src, "https://cli.github.com", "https://cli.github.invalid", 1), extra...)
		for i := range 2 {
			p := h.plan(g)
			if got := summary(p); got != "apt_repository.r:create apt_package.gh:create" {
				t.Fatalf("got %s", got)
			}
			if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), "cli.github.invalid") {
				t.Fatalf("apply %d: err = %v", i, err)
			}
			if got := tendRepoFiles(h); got != "" {
				t.Fatalf("files %q", got)
			}
			if installed(h, "gh") {
				t.Fatal("gh is installed from another repository")
			}
		}

		h.sh(`printf 'Types: deb\nURIs: https://tend.invalid/deb\nSuites: stable\nComponents: main\nTrusted: yes\n' > /etc/apt/sources.list.d/tend-broken.sources`)
		h.apply(h.graph(src, extra...))
		if got := h.sh("apt-cache policy gh"); !strings.Contains(got, "https://cli.github.com/packages") {
			t.Fatalf("gh's repositories: %s", got)
		}
		if got := h.sh("apt-cache policy hello"); strings.Contains(got, "Candidate: (none)") || !strings.Contains(got, "Candidate: ") {
			t.Fatalf("the distribution's lists are gone: %s", got)
		}
		h.apply(h.graph(""))
	})
}

// TestAptRepositoryRemovalKeepsManagedFile renames a repository while a file
// resource takes over its old key: removing the old name, after that, leaves
// the key. Both at once are refused.
func TestAptRepositoryRemovalKeepsManagedFile(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.install("ca-certificates")
		h.fixture("true", dropTendRepos)
		src, extra := githubCLI(t, "tend-gh", "")
		renamed, _ := githubCLI(t, "tend-gh2", "")
		file := `
file "key" {
  path    = "/etc/apt/keyrings/tend-gh.asc"
  content = file("github-cli.asc")
}
`
		h.refused(h.graph(file+src, extra...), "file.key and apt_repository.r both manage /etc/apt/keyrings/tend-gh.asc: keep one")
		h.apply(h.graph(src, extra...))
		h.apply(h.graph(file+strings.Replace(renamed, "{", "{\n  depends_on = [file.key]", 1), extra...))
		if got := tendRepoFiles(h); got != "keyrings/tend-gh.asc keyrings/tend-gh2.asc sources.list.d/tend-gh2.sources" {
			t.Fatalf("got %q", got)
		}
	})
}
