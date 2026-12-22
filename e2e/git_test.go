package e2e

import (
	"strings"
	"testing"
)

func TestGitConfigAdopted(t *testing.T) {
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
			h.sh("apt-get remove -y -q git >/dev/null")
		}
		err := akApplyErr(h, h.graph(""))
		if want := `git is needed to remove git_config "tend-git: `; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v", err)
		}
		h.sh("rm /home/tend-git/.gitconfig")
		h.apply(h.graph(""))
	})
}

func TestGitRepoAdopted(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		h.user("tend-git")
		h.as("tend-git", `set -e
git init -q --bare -b main origin.git
git init -q -b main app
cd app
git -c user.name=tend -c user.email=tend@tend.test commit -q --allow-empty -m one
git remote add origin ~/origin.git
git push -q origin main
echo local > untracked`)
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
