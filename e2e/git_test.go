package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

func TestGitConfigLifecycle(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		h.user("tend-git")
		h.as("tend-git", "git config --global user.name Orig && git config --global user.email orig@tend.test")
		g := h.graph(`
git_config "email" {
  user  = "tend-git"
  key   = "user.email"
  value = "tend@tend.test"
}

git_config "helper" {
  user   = "tend-git"
  key    = "credential.https://github.com.helper"
  values = ["", "/usr/local/bin/helper"]
}`)
		set := func() string {
			t.Helper()
			return h.as("tend-git", "git config --global --list")
		}
		if got := summary(h.apply(g)); got != "git_config.email:create(adopt) git_config.helper:create" {
			t.Fatalf("got %s", got)
		}
		if got := set(); got != "user.name=Orig\nuser.email=tend@tend.test\ncredential.https://github.com.helper=\ncredential.https://github.com.helper=/usr/local/bin/helper\n" {
			t.Fatalf("config: %q", got)
		}

		h.undecided(h.graph(""), "git_config.email")
		h.apply(h.graph(removed("git_config.email", "forget")))
		if got := set(); got != "user.name=Orig\nuser.email=tend@tend.test\n" {
			t.Fatalf("forgotten: %q", got)
		}
		h.apply(g)
		h.apply(h.graph(removed("git_config.email", "delete")))
		if got := set(); got != "user.name=Orig\n" {
			t.Fatalf("deleted: %q", got)
		}

		if h.shared {
			return // the rest removes git by hand
		}
		// git gone: the key cannot be unset while the file that holds it is
		// there, and is gone with it.
		h.apply(g)
		if h.family == "rhel" {
			h.sh("dnf remove -y -q git-core >/dev/null")
		} else {
			h.sh(aptWait + "w apt-get remove -y -q git >/dev/null")
		}
		err := akApplyErr(h, h.graph(""))
		if want := `git is needed to remove git_config "tend-git: `; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v", err)
		}
		h.sh("rm /home/tend-git/.gitconfig")
		h.apply(h.graph(""))
	})
}

// gitCheckout makes, as tend-git, the repository ~/origin.git and its
// checkout ~/app, with a file of its own.
func gitCheckout(h *host) {
	h.t.Helper()
	h.user("tend-git")
	h.as("tend-git", `set -e
git init -q --bare -b main origin.git
git init -q -b main app
cd app
git -c user.name=tend -c user.email=tend@tend.test commit -q --allow-empty -m one
git remote add origin ~/origin.git
git push -q origin main
echo local > untracked`)
}

func TestGitRepoAdopted(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		gitCheckout(h)
		const app = "/home/tend-git/app"
		g := h.graph(`
git_repo "app" {
  url  = "/home/tend-git/origin.git"
  path = "` + app + `"
  user = "tend-git"
}`)
		if got := summary(h.apply(g)); got != "git_repo.app:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.undecided(h.graph(""), "git_repo.app")
		h.apply(h.graph(removed("git_repo.app", "forget")))
		if !h.exists(app + "/untracked") {
			t.Fatal("forget changed the checkout")
		}
		h.apply(g)
		h.apply(h.graph(removed("git_repo.app", "delete")))
		if h.exists(app) {
			t.Fatal("checkout not deleted")
		}
		if got := summary(h.apply(g)); got != "git_repo.app:create" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if h.exists(app) || !h.exists("/home/tend-git/origin.git") {
			t.Fatal("removal deleted the wrong thing")
		}
	})
}

// A remote that is gone fails the plan with git's own reason.
func TestGitRepoRemoteGone(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		gitCheckout(h)
		h.sh("rm -rf /home/tend-git/origin.git")
		_, err := h.target.Plan(context.Background(), h.graph(`
git_repo "app" {
  url  = "/home/tend-git/origin.git"
  path = "/home/tend-git/app"
  user = "tend-git"
}`))
		if want := "fatal: '/home/tend-git/origin.git' does not appear to be a git repository"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error %v, want %q in it", err, want)
		}
	})
}

// TestGitRepoReplaced: a new path is another checkout. The old one, adopted,
// is left or deleted as on_remove says, but what a resource manages in it
// stays.
func TestGitRepoReplaced(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		gitCheckout(h)
		const app, moved = "/home/tend-git/app", "/home/tend-git/moved"
		cfg := func(path, onRemove string) *graph.Graph {
			return h.graph(`
file "env" {
  path    = "` + app + `/config/env"
  content = "A=1\n"
}
git_repo "app" {
  url  = "/home/tend-git/origin.git"
  path = "` + path + `"
  user = "tend-git"
  ` + onRemove + `
}`)
		}
		h.sh("install -d -o tend-git -g tend-git " + app + "/config")
		for _, on := range []string{"forget", "delete"} {
			if got := summary(h.apply(cfg(app, ""))); !strings.Contains(got, "git_repo.app:create(adopt)") {
				t.Fatalf("got %s", got)
			}
			h.undecided(cfg(moved, ""), "git_repo.app")
			if got := summary(h.apply(cfg(moved, "lifecycle {\n    on_remove = \""+on+"\"\n  }"))); got != "git_repo.app:replace" {
				t.Fatalf("got %s", got)
			}
			if !h.exists(moved+"/.git") || !h.exists(app+"/config/env") {
				t.Fatalf("%s: the new checkout or the file is gone", on)
			}
			if h.exists(app+"/untracked") != (on == "forget") {
				t.Fatalf("%s: %s", on, h.sh("find "+app))
			}
			// The new checkout is tend's own.
			h.apply(h.graph(`
file "env" {
  path    = "` + app + `/config/env"
  content = "A=1\n"
}` + removed("git_repo.app", "delete")))
			if h.exists(moved) {
				t.Fatal("the new checkout is left")
			}
		}
		if got := h.sh("find " + app + " -mindepth 1"); got != app+"/config\n"+app+"/config/env\n" {
			t.Fatalf("left: %s", got)
		}
	})
}

// TestGitRepoIgnored: an attribute changed by hand and ignored stays as it is
// while an apply changes the other one.
func TestGitRepoIgnored(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		h.user("tend-git")
		h.as("tend-git", `set -e
git config --global user.name tend
git config --global user.email tend@tend.test
git init -q --bare -b main origin.git
git init -q -b main work
cd work
git remote add origin ~/origin.git
git commit -q --allow-empty -m one
git commit -q --allow-empty -m two
git push -q origin main
cp -r ~/origin.git ~/mirror.git`)
		const app = "/home/tend-git/app"
		cfg := func(repo, ignore string, late ...string) *graph.Graph {
			before, after := "", ""
			if len(late) == 2 {
				before, after = late[0], late[1]
			}
			return h.graph(before + `
git_repo "app" {
  url  = "/home/tend-git/` + repo + `"
  path = "` + app + `"
  user = "tend-git"
  depends_on = [` + after + `]
  lifecycle {
    ignore_changes = ["` + ignore + `"]
  }
}`)
		}
		check := func(repo, commit string) {
			t.Helper()
			got := h.as("tend-git", "cd app && git config remote.origin.url && git log -1 --format=%s")
			if want := "/home/tend-git/" + repo + "\n" + commit + "\n"; got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		}

		// The checkout, rolled back by hand, stays there under a new URL.
		h.apply(cfg("origin.git", "commit"))
		h.as("tend-git", "cd app && git reset -q --hard HEAD~1")
		if p := h.plan(cfg("origin.git", "commit")); !p.Empty() {
			t.Fatalf("got %s", summary(p))
		}
		if got := summary(h.apply(cfg("mirror.git", "commit"))); got != "git_repo.app:update" {
			t.Fatalf("got %s", got)
		}
		check("mirror.git", "one")

		// It stays also when it was the branch's latest commit until the
		// apply itself pushed another one.
		h.as("tend-git", `set -e
cp -r origin.git third.git
cd app && git reset -q --hard origin/main
cd ~/work && git commit -q --allow-empty -m late && git push -q ~/third.git main:next && git reset -q --hard HEAD~1`)
		late := cfg("third.git", "commit", lateExec("cd /home/tend-git/third.git/refs/heads && cp next main && touch /var/tmp/tend-git-late", "/var/tmp/tend-git-late"), "exec.late")
		h.fixture("true", "rm -f /var/tmp/tend-git-late")
		applyLate(h, late)
		check("third.git", "two")
		h.apply(cfg("mirror.git", "commit"))

		// The other way round: origin, moved by hand to a mirror that lags
		// behind, stays there, and the commit is still that of the config's URL.
		h.apply(cfg("origin.git", "url"))
		check("origin.git", "two")
		h.as("tend-git", `cd app && git remote set-url origin ~/mirror.git
cd ~/work && git commit -q --allow-empty -m three && git push -q origin main`)
		if got := summary(h.apply(cfg("origin.git", "url"))); got != "git_repo.app:update" {
			t.Fatalf("got %s", got)
		}
		check("mirror.git", "three")
		h.apply(h.graph(""))
	})
}

// TestGitInstalledInTheSameApply: a checkout and a global config that are
// there while git is not are adopted by the apply that installs git; a key
// that turns out not to be set is tend's own. So is a checkout whose user
// the apply creates again. Containers only: it removes git.
func TestGitInstalledInTheSameApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("removes git: a droplet may need it")
		}
		h.install(gitCore(h))
		gitCheckout(h)
		h.as("tend-git", "git config --global user.email orig@tend.test")
		removeGit := func() {
			t.Helper()
			if h.family == "rhel" {
				h.sh("dnf remove -y -q git-core >/dev/null")
			} else {
				h.sh(aptWait + "w apt-get remove -y -q git >/dev/null")
			}
		}
		removeGit()

		cfg := func(deps string) string {
			return `
git_config "email" {
  user  = "tend-git"
  key   = "user.email"
  value = "tend@tend.test"
  ` + deps + `
}
git_config "name" {
  user  = "tend-git"
  key   = "user.name"
  value = "tend"
  ` + deps + `
}
git_repo "app" {
  url  = "/home/tend-git/origin.git"
  path = "/home/tend-git/app"
  user = "tend-git"
  ` + deps + `
}`
		}
		if err := akApplyErr(h, h.graph(cfg(""))); err == nil || !strings.Contains(err.Error(), "git is not installed: install it first") {
			t.Fatalf("err = %v", err)
		}
		g := h.graph(gitPackages + cfg("depends_on = "+gitDeps))
		p := h.plan(g)
		for _, c := range p.Changes {
			if want := map[string]string{
				"git_config.email": "values: [unknown: git is not installed] -> [tend@tend.test]",
				"git_repo.app":     "commit: unknown: git is not installed -> latest commit of main\nurl: unknown: git is not installed -> /home/tend-git/origin.git",
			}[c.Address]; want != "" && (akDiff(c.Diff) != want || !c.Adopt) {
				t.Fatalf("%s: adopt %v, diff %s", c.Address, c.Adopt, akDiff(c.Diff))
			}
		}
		h.apply(g)
		h.undecided(h.graph(""), "git_repo.app", "git_config.email")
		if got := h.as("tend-git", "git config --global --list"); got != "user.email=tend@tend.test\nuser.name=tend\n" {
			t.Fatalf("config: %q", got)
		}

		// git removed by hand: the plan still works, and shows it.
		removeGit()
		if got := summary(h.plan(g)); !strings.HasSuffix(got, "git_config.email:update git_config.name:update git_repo.app:update") {
			t.Fatalf("got %s", got)
		}
		h.apply(g)
		h.apply(h.graph(gitPackages + removed("git_config.email", "delete") + removed("git_repo.app", "forget")))
		if got := h.as("tend-git", "git config --global --list"); got != "" {
			t.Fatalf("config: %q", got)
		}

		// The user deleted, the checkout left in its home: the apply that
		// creates the user again adopts it.
		uid := strings.TrimSpace(h.sh("id -u tend-git; userdel tend-git"))
		g = h.graph(gitPackages + `
user "git" {
  name = "tend-git"
  uid  = ` + uid + `
}
git_repo "app" {
  url  = "/home/tend-git/origin.git"
  path = "/home/tend-git/app"
  user = user.git.name
}`)
		p = h.plan(g)
		if got := akDiff(p.Changes[len(p.Changes)-1].Diff); !strings.Contains(got, "url: unknown: user tend-git does not exist -> ") {
			t.Fatalf("got %s: %s", summary(p), got)
		}
		h.apply(g)
		h.undecided(h.graph(""), "git_repo.app")
	})
}
