package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// gitPackages installs git in the same apply, as git_bare_repo's doc
// says: apt_package "git" on the Debian family, dnf_package "git-core" on
// the RHEL family. gitDeps is the depends_on list for both.
const gitPackages = `
apt_package "git" {
  when = host.os.family == "debian"
  name = "git"
}
dnf_package "git" {
  when = host.os.family == "rhel"
  name = "git-core"
}
`

const gitDeps = "[apt_package.git, dnf_package.git]"

// gitCore is the package that holds git on the host's family.
func gitCore(h *host) string {
	if h.family == "rhel" {
		return "git-core"
	}
	return "git"
}

// gitHead is what the repository's HEAD names, read by git.
func gitHead(h *host, repo string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("git --git-dir=" + quote(repo) + " symbolic-ref HEAD"))
}

// notOwnedBy lists what in repo user does not own.
func notOwnedBy(h *host, repo, user string) string {
	h.t.Helper()
	h.findutils()
	return h.sh("find " + quote(repo) + " ! -user " + user)
}

func TestGitBareRepoGitInTheSameApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.absent(gitCore(h))
		h.user("tend-git")

		// The repository alone: the plan creates it, as Read cannot look
		// without git, and the apply fails, making nothing.
		alone := h.graph(`
git_bare_repo "app" {
  path = "/srv/tend-nogit.git"
  user = "tend-git"
}`)
		if got := summary(h.plan(alone)); got != "git_bare_repo.app:create" {
			t.Fatalf("got %s", got)
		}
		err := akApplyErr(h, alone)
		if want := `git is not installed: install it first, with apt_package "git" (Debian family) or dnf_package "git-core" (RHEL family) in depends_on`; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v", err)
		}
		if h.exists("/srv/tend-nogit.git") {
			t.Fatal("a failed create left something at the path")
		}

		// With git's package in depends_on, one apply installs git and
		// creates the repository.
		p := h.apply(h.graph(gitPackages + `
directory "git" {
  path = "/srv/tend-git"
}
git_bare_repo "app" {
  path       = "${directory.git.path}/app.git"
  user       = "tend-git"
  depends_on = ` + gitDeps + `
}`))
		if got := summary(p); !strings.Contains(got, "git_bare_repo.app:create") || strings.Contains(got, "(adopt)") {
			t.Fatalf("got %s", got)
		}
		if got := gitHead(h, "/srv/tend-git/app.git"); got != "refs/heads/main" {
			t.Fatalf("HEAD %s", got)
		}
		if got := notOwnedBy(h, "/srv/tend-git/app.git", "tend-git"); got != "" {
			t.Fatalf("not tend-git's: %s", got)
		}
		h.apply(h.graph(""))
		if h.exists("/srv/tend-git") {
			t.Fatal("repository not deleted")
		}
		if h.root("command -v git").Run() == nil {
			t.Fatal("git, which tend installed, is left")
		}

		// A repository there while git is missing: the plan cannot see its
		// branch, but adopts it, so its removal needs a decision.
		h.install(gitCore(h))
		h.fixture("git init -q --bare -b master /srv/tend-found.git", "rm -rf /srv/tend-found.git")
		h.absent(gitCore(h))
		repo := `
git_bare_repo "app" {
  path = "/srv/tend-found.git"
  user = "tend-git"
`
		if err := akApplyErr(h, h.graph(repo+"}")); err == nil || !strings.Contains(err.Error(), "git is not installed: install it first") {
			t.Fatalf("err = %v", err)
		}
		g := h.graph(gitPackages + repo + "  depends_on = " + gitDeps + "\n}")
		p = h.plan(g)
		if got := summary(p); !strings.Contains(got, "git_bare_repo.app:create(adopt)") {
			t.Fatalf("got %s", got)
		}
		if got := akDiff(p.Changes[len(p.Changes)-1].Diff); got != "default_branch: unknown: git is not installed -> main\nowners: [root] -> [tend-git]" {
			t.Fatalf("diff %s", got)
		}
		h.apply(g)
		if got := gitHead(h, "/srv/tend-found.git"); got != "refs/heads/main" {
			t.Fatalf("HEAD %s", got)
		}
		if got := notOwnedBy(h, "/srv/tend-found.git", "tend-git"); got != "" {
			t.Fatalf("not tend-git's: %s", got)
		}
		h.undecided(h.graph(""), "git_bare_repo.app")
		h.apply(h.graph(removed("git_bare_repo.app", "delete")))
		if h.exists("/srv/tend-found.git") {
			t.Fatal("repository not deleted")
		}

		// Someone's directory that is no repository, which the plan cannot
		// tell without git and says it adopts: the apply, with git by then,
		// refuses it and leaves it as it is.
		h.absent(gitCore(h))
		h.fixture("mkdir /srv/tend-data && echo data > /srv/tend-data/data", "rm -rf /srv/tend-data")
		tree := func() string { return h.sh("stat -c '%n %U:%G %a' /srv/tend-data $(ls -A -d /srv/tend-data/*)") }
		before := tree()
		g = h.graph(gitPackages + `
git_bare_repo "app" {
  path       = "/srv/tend-data"
  user       = "tend-git"
  depends_on = ` + gitDeps + `
}`)
		if got := summary(h.plan(g)); !strings.HasSuffix(got, "git_bare_repo.app:create(adopt)") {
			t.Fatalf("got %s", got)
		}
		if err := akApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "/srv/tend-data exists but is not a git repository") {
			t.Fatalf("err = %v", err)
		}
		if got := tree(); got != before {
			t.Fatalf("changed:\n%s\nwas:\n%s", got, before)
		}
	})
}

func TestGitBareRepo(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		h.user("tend-git")
		const repo = "/srv/tend-git/app.git"
		cfg := func(attrs, extra string) *graph.Graph {
			return h.graph(`
directory "git" {
  path = "/srv/tend-git"
}
git_bare_repo "app" {
  path = "${directory.git.path}/app.git"
  user = "tend-git"
  ` + attrs + `
}` + extra)
		}
		owned := func() {
			t.Helper()
			if got := notOwnedBy(h, repo, "tend-git"); got != "" {
				t.Fatalf("not tend-git's: %s", got)
			}
		}
		empty := func(g *graph.Graph) {
			t.Helper()
			if p := h.plan(g); !p.Empty() || p.HasDrift() {
				t.Fatalf("plan: %s, drift %+v", summary(p), p.Drift)
			}
		}

		g := cfg("", "")
		p := h.apply(g)
		if got := summary(p); got != "directory.git:create git_bare_repo.app:create" {
			t.Fatalf("got %s", got)
		}
		if id := p.Changes[1].ID; id != repo {
			t.Fatalf("id %q", id)
		}
		if got := gitHead(h, repo); got != "refs/heads/main" {
			t.Fatalf("HEAD %s", got)
		}
		if got := h.sh("git --git-dir=" + repo + " rev-parse --is-bare-repository"); got != "true\n" {
			t.Fatalf("bare: %q", got)
		}
		owned()

		// The user pushes, by path, and a clone checks main out, without
		// git's warning that HEAD names a branch nobody pushed. Pushes are
		// not drift.
		out := h.as("tend-git", `set -e
rm -rf work clone
git init -q -b main work
cd work
echo one > f
git add f
git -c user.name=tend -c user.email=tend@tend.test commit -q -m one
git push -q `+repo+` main
cd
git clone `+repo+` clone 2>&1
cat clone/f
git -C clone symbolic-ref HEAD`)
		if strings.Contains(out, "warning") || !strings.HasSuffix(out, "one\nrefs/heads/main\n") {
			t.Fatalf("clone: %q", out)
		}
		owned()
		empty(g)

		// HEAD changed by root is drift on both attributes: git wrote the
		// new HEAD as root.
		h.sh("git --git-dir=" + repo + " symbolic-ref HEAD refs/heads/master")
		p = h.plan(g)
		if len(p.Drift) != 1 || akDiff(p.Drift[0].Diff) != "default_branch: main -> master\nowners: [tend-git] -> [root tend-git]" || summary(p) != "git_bare_repo.app:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(g)
		if got := gitHead(h, repo); got != "refs/heads/main" {
			t.Fatalf("HEAD %s", got)
		}
		owned()

		// Something root makes inside, as a push or a gc as root does,
		// keeps the user's pushes out: drift, and the apply gives it back.
		h.sh("touch " + repo + "/objects/stray")
		p = h.plan(g)
		if len(p.Drift) != 1 || akDiff(p.Drift[0].Diff) != "owners: [tend-git] -> [root tend-git]" || summary(p) != "git_bare_repo.app:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(g)
		owned()

		// Another default branch is an update, also where git opens no bare
		// repository it is not told of (git 2.38 and later), as what
		// follows, until the setting goes.
		const safeBare = "git config --system --unset safe.bareRepository"
		h.fixture("git config --system safe.bareRepository explicit", safeBare+" || true")
		g = cfg(`default_branch = "trunk"`, "")
		p = h.apply(g)
		if summary(p) != "git_bare_repo.app:update" || akDiff(p.Changes[0].Diff) != "default_branch: main -> trunk" {
			t.Fatalf("got %s %s", summary(p), akDiff(p.Changes[0].Diff))
		}
		if got := gitHead(h, repo); got != "refs/heads/trunk" {
			t.Fatalf("HEAD %s", got)
		}
		owned()

		// Deleted by hand: gone, made again.
		h.sh("rm -rf " + repo)
		p = h.plan(g)
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "git_bare_repo.app:create" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(g)
		if got := gitHead(h, repo); got != "refs/heads/trunk" {
			t.Fatalf("HEAD %s", got)
		}
		owned()
		h.sh(safeBare)

		// A hook is a file resource, owned by root as file's default: the
		// repository leaves it to that resource, and a push runs it.
		g = cfg(`default_branch = "trunk"`, `
file "hook" {
  path    = "${git_bare_repo.app.path}/hooks/post-receive"
  content = "#!/bin/sh\ntouch pushed\n"
  mode    = "0755"
}`)
		if got := summary(h.apply(g)); got != "file.hook:create" {
			t.Fatalf("got %s", got)
		}
		h.as("tend-git", "git -C work push -q "+repo+" main:trunk")
		if got := h.sh("stat -c %U " + repo + "/pushed " + repo + "/hooks/post-receive"); got != "tend-git\nroot\n" {
			t.Fatalf("hook: %q", got)
		}
		empty(g)

		// Removing what tend created deletes the repository with what was
		// pushed, and the directory.
		h.apply(h.graph(""))
		if h.exists("/srv/tend-git") {
			t.Fatal("repository not deleted")
		}
	})
}

// TestGitBareRepoPushOverSSH: what the type's doc promises: its user, who has
// only git's own shell and a key from authorized_key, pushes to the
// repository over SSH and clones it. On SELinux hosts sshd confines what it
// may read, and what tend made and git added has the labels of the policy.
func TestGitBareRepoPushOverSSH(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.installGit()
		port := "22"
		if h.family == "debian" {
			h.install("openssh-server", "openssh-client")
		} else {
			h.install("openssh-server", "openssh-clients")
		}
		if !h.shared {
			// Containers run no init: sshd by hand, without PAM, whose
			// sessions fail in the RHEL images.
			port = "2222"
			h.sh("ssh-keygen -A >/dev/null && mkdir -p /run/sshd && /usr/sbin/sshd -p 2222 -o UsePAM=no")
		}
		h.user("tend-git")
		// A login on a droplet starts the user's systemd instance, which
		// outlives the session for a while: end it before the user goes.
		h.fixture("true", "loginctl terminate-user tend-git 2>/dev/null; for i in $(seq 50); do pgrep -u tend-git >/dev/null || exit 0; sleep 0.2; done; pkill -KILL -u tend-git; sleep 1")
		// No password, but not locked, which sshd without PAM refuses.
		h.sh("usermod -s /usr/bin/git-shell -p '*' tend-git")
		const key = "/root/tend-git-key"
		h.fixture("ssh-keygen -q -t ed25519 -N '' -C tend-git -f "+key, "rm -f "+key+" "+key+".pub")
		g := h.graph(`
directory "git" {
  path = "/srv/tend-git-ssh"
}
git_bare_repo "app" {
  path = "${directory.git.path}/app.git"
  user = "tend-git"
}
authorized_key "git" {
  user = "tend-git"
  key  = "` + strings.TrimSpace(h.sh("cat "+key+".pub")) + `"
}`)
		h.apply(g)

		h.fixture("rm -rf /root/tend-git-work && mkdir /root/tend-git-work", "rm -rf /root/tend-git-work")
		out := h.sh(`set -e
export GIT_SSH_COMMAND='ssh -i ` + key + ` -p ` + port + ` -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectionAttempts=20'
url=tend-git@127.0.0.1:/srv/tend-git-ssh/app.git
cd /root/tend-git-work
git init -q work
cd work
echo one > f
git add f
git -c user.name=tend -c user.email=tend@tend.test commit -q -m one
git push -q $url HEAD:main
cd ..
git clone -q $url clone
cat clone/f`)
		if out != "one\n" {
			t.Fatalf("clone: %q", out)
		}
		if got := notOwnedBy(h, "/srv/tend-git-ssh/app.git", "tend-git"); got != "" {
			t.Fatalf("not tend-git's: %s", got)
		}
		if h.selinux() {
			if got := h.sh("restorecon -R -n -v /srv/tend-git-ssh"); got != "" {
				t.Fatalf("labels: %s", got)
			}
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan after the push: %s, drift %+v", summary(p), p.Drift)
		}
		h.apply(h.graph(""))
	})
}

func TestGitBareRepoAdopt(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		h.user("tend-git")
		const repo = "/srv/tend-adopt/old.git"
		// root's repository, with a commit root pushed to master.
		h.fixture(`set -e
mkdir /srv/tend-adopt
git init -q --bare -b master `+repo+`
w=$(mktemp -d)
git -C $w init -q -b master
git -C $w -c user.name=tend -c user.email=tend@tend.test commit -q --allow-empty -m one
git -C $w push -q `+repo+` master
rm -rf $w`, "rm -rf /srv/tend-adopt")
		commit := h.sh("git --git-dir=" + repo + " rev-parse master")
		g := h.graph(`
git_bare_repo "old" {
  path = "` + repo + `"
  user = "tend-git"
}`)
		p := h.plan(g)
		if summary(p) != "git_bare_repo.old:create(adopt)" || akDiff(p.Changes[0].Diff) != "default_branch: master -> main\nowners: [root] -> [tend-git]" {
			t.Fatalf("got %s %s", summary(p), akDiff(p.Changes[0].Diff))
		}
		h.apply(g)
		if got := gitHead(h, repo); got != "refs/heads/main" {
			t.Fatalf("HEAD %s", got)
		}
		if got := notOwnedBy(h, repo, "tend-git"); got != "" {
			t.Fatalf("not tend-git's: %s", got)
		}

		// Removal needs a decision: forget leaves the repository, delete
		// deletes it.
		h.undecided(h.graph(""), "git_bare_repo.old")
		h.apply(h.graph(removed("git_bare_repo.old", "forget")))
		if got := h.sh("git --git-dir=" + repo + " rev-parse master"); got != commit {
			t.Fatalf("master %s, was %s", got, commit)
		}
		if got := summary(h.apply(g)); got != "git_bare_repo.old:create(adopt)" {
			t.Fatalf("got %s", got)
		}

		// Removal needs no git.
		h.absent(gitCore(h))
		h.apply(h.graph(removed("git_bare_repo.old", "delete")))
		if h.exists(repo) {
			t.Fatal("repository not deleted")
		}
	})
}

// TestGitBareRepoRefuses: what is at the path and is no bare repository
// fails the plan, and a create that fails leaves nothing.
func TestGitBareRepoRefuses(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.findutils()
		h.install("git")
		h.user("tend-git")
		for _, tc := range []struct{ path, fixture, err string }{
			{"/srv/tend-full", "mkdir /srv/tend-full && echo data > /srv/tend-full/data", "/srv/tend-full exists but is not a git repository: remove it, or choose another path"},
			{"/srv/tend-empty", "mkdir /srv/tend-empty", "/srv/tend-empty exists but is not a git repository: remove it, or choose another path"},
			{"/srv/tend-file", "echo data > /srv/tend-file", "/srv/tend-file exists but is not a bare git repository"},
			{"/srv/tend-link", "ln -s /srv /srv/tend-link", "/srv/tend-link exists but is not a bare git repository"},
			{"/srv/tend-tree", "git init -q /srv/tend-tree", "/srv/tend-tree exists but is not a git repository: remove it, or choose another path"},
			{"/srv/tend-tree2/.git", "git init -q /srv/tend-tree2", "/srv/tend-tree2/.git is a work tree's git directory, not a bare repository"},
		} {
			dir := tc.path
			if strings.HasSuffix(dir, "/.git") {
				dir = strings.TrimSuffix(dir, "/.git")
			}
			h.fixture(tc.fixture, "rm -rf "+dir)
			before := h.sh("find " + dir + " -printf '%p %y %U\n'")
			_, err := h.target.Plan(context.Background(), h.graph(`
git_bare_repo "x" {
  path = "`+tc.path+`"
  user = "tend-git"
}`))
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("%s: err = %v", tc.path, err)
			}
			if after := h.sh("find " + dir + " -printf '%p %y %U\n'"); after != before {
				t.Fatalf("%s changed: %q, was %q", tc.path, after, before)
			}
		}

		// The parent is not created, and a missing user makes nothing.
		for _, tc := range []struct{ path, user, err string }{
			{"/srv/tend-nosuch/app.git", "tend-git", "parent directory /srv/tend-nosuch does not exist: create it first, with a directory resource in depends_on"},
			{"/srv/tend-nouser.git", "tend-nosuch", "user tend-nosuch does not exist"},
		} {
			g := h.graph(`
git_bare_repo "x" {
  path = "` + tc.path + `"
  user = "` + tc.user + `"
}`)
			if got := summary(h.plan(g)); got != "git_bare_repo.x:create" {
				t.Fatalf("got %s", got)
			}
			if err := akApplyErr(h, g); err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("%s: err = %v", tc.path, err)
			}
			if h.exists(tc.path) || h.exists("/srv/tend-nosuch") {
				t.Fatalf("a failed create left %s", tc.path)
			}
		}

		// A failed adoption changes nothing: root's repository, with what
		// tend-git pushed in objects and refs, and a user that does not
		// exist.
		const found = "/srv/tend-found-fails.git"
		h.fixture(`set -e
git init -q --bare -b main `+found+`
w=$(mktemp -d)
git -C $w init -q -b main
git -C $w -c user.name=tend -c user.email=tend@tend.test commit -q --allow-empty -m one
git -C $w push -q `+found+` main
rm -rf $w
chown -R tend-git:tend-git `+found+`/objects `+found+`/refs`, "rm -rf "+found)
		tree := func() string { return h.sh("find " + found + " -printf '%p %U:%G %m\n' | sort") }
		before := tree()
		g := h.graph(`
git_bare_repo "x" {
  path = "` + found + `"
  user = "tend-nosuch"
}`)
		if got := summary(h.plan(g)); got != "git_bare_repo.x:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if err := akApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "user tend-nosuch does not exist") {
			t.Fatalf("%s: err = %v", found, err)
		}
		if after := tree(); after != before {
			t.Fatalf("a failed adoption changed:\n%s\nwas:\n%s", after, before)
		}

		// pyinfra's quoting case: the path reaches git as one argument,
		// never through a shell.
		const odd = "/srv/tend-git/my repo; whoami.git"
		h.apply(h.graph(`
directory "git" {
  path = "/srv/tend-git"
}
git_bare_repo "odd" {
  path = "${directory.git.path}/my repo; whoami.git"
  user = "tend-git"
}`))
		if got := h.sh("ls /srv/tend-git"); got != "my repo; whoami.git\n" {
			t.Fatalf("ls: %q", got)
		}
		if got := gitHead(h, odd); got != "refs/heads/main" {
			t.Fatalf("HEAD %s", got)
		}
		if got := notOwnedBy(h, odd, "tend-git"); got != "" {
			t.Fatalf("not tend-git's: %s", got)
		}
		h.apply(h.graph(""))
		if h.exists("/srv/tend-git") {
			t.Fatal("repository not deleted")
		}
	})
}

// pushAs commits on top of repo's main, whatever HEAD names, and pushes
// it to main by path, as user; it returns git's output and error.
func pushAs(h *host, user, repo, msg string) (string, error) {
	h.t.Helper()
	h.as(user, "true") // installs su where missing
	return h.try("su -l -s /bin/sh " + user + " -c " + quote(`set -e
rm -rf w; git init -q w; cd w
if git fetch -q `+repo+` main 2>/dev/null; then git reset -q FETCH_HEAD; fi
git -c user.name=tend -c user.email=tend@tend.test commit -q --allow-empty -m `+msg+`
git push -q `+repo+` HEAD:main`))
}

// TestGitBareRepoShared: a shared repository (git init --shared=group,
// whose members push to it), adopted with ignore_changes = ["owners"].
// The adoption gives the user what others own
// and keeps every group, so members keep pushing; an update of
// default_branch leaves the entries members pushed since theirs.
func TestGitBareRepoShared(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.findutils()
		h.install("git")
		h.fixture("groupadd tend-devs", "groupdel tend-devs")
		h.user("tend-git")
		h.user("tend-dev")
		h.sh("usermod -aG tend-devs tend-git && usermod -aG tend-devs tend-dev")
		const repo = "/srv/tend-shared.git"
		// A member pushes to a repository another account owns only when
		// safe.directory lists it (git 2.35.2 and later).
		h.fixture("git config --system --add safe.directory "+repo, "git config --system --unset-all safe.directory '^/srv/tend-shared[.]git$'")
		h.fixture(`set -e
git init -q --bare --shared=group -b main `+repo+`
chgrp -R tend-devs `+repo+`
find `+repo+` -type d -exec chmod g+ws {} +`, "rm -rf "+repo)
		if out, err := pushAs(h, "tend-dev", repo, "one"); err != nil {
			t.Fatalf("push before adoption: %v: %s", err, out)
		}
		cfg := func(branch string) *graph.Graph {
			return h.graph(`
git_bare_repo "shared" {
  path           = "` + repo + `"
  user           = "tend-git"
  default_branch = "` + branch + `"
  lifecycle {
    ignore_changes = ["owners"]
  }
}`)
		}
		if got := summary(h.apply(cfg("main"))); got != "git_bare_repo.shared:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := notOwnedBy(h, repo, "tend-git"); got != "" {
			t.Fatalf("not tend-git's: %s", got)
		}
		if got := h.sh("find " + repo + " ! -group tend-devs"); got != "" {
			t.Fatalf("not in group tend-devs: %s", got)
		}
		if out, err := pushAs(h, "tend-dev", repo, "two"); err != nil {
			t.Fatalf("push after adoption: %v: %s", err, out)
		}
		pushed := h.sh("find " + repo + " -user tend-dev")
		if pushed == "" {
			t.Fatal("the push made nothing tend-dev owns")
		}
		if p := h.plan(cfg("main")); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan after a member's push: %s, drift %+v", summary(p), p.Drift)
		}

		// An update converges default_branch only: HEAD, which git wrote as
		// root, goes to tend-git; what tend-dev pushed stays tend-dev's.
		if got := summary(h.apply(cfg("trunk"))); got != "git_bare_repo.shared:update" {
			t.Fatalf("got %s", got)
		}
		if got := gitHead(h, repo); got != "refs/heads/trunk" {
			t.Fatalf("HEAD %s", got)
		}
		if got := h.sh("stat -c %U:%G " + repo + "/HEAD"); got != "tend-git:tend-devs\n" {
			t.Fatalf("HEAD is %s", got)
		}
		if got := h.sh("find " + repo + " -user tend-dev"); got != pushed {
			t.Fatalf("tend-dev's entries now:\n%s\nwere:\n%s", got, pushed)
		}
		if out, err := pushAs(h, "tend-dev", repo, "three"); err != nil {
			t.Fatalf("push after the update: %v: %s", err, out)
		}

		h.apply(h.graph(removed("git_bare_repo.shared", "delete")))
	})
}

// TestGitBareRepoAdoptDetached: another account's repository, its HEAD
// detached at a commit, is adopted: HEAD names the default branch, and its
// owner's group goes with the owner.
func TestGitBareRepoAdoptDetached(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.findutils()
		h.install("git")
		h.user("tend-git")
		h.user("tend-old")
		const repo = "/srv/tend-detached.git"
		h.fixture(`set -e
git init -q --bare -b master `+repo+`
w=$(mktemp -d)
git -C $w init -q -b master
git -C $w -c user.name=tend -c user.email=tend@tend.test commit -q --allow-empty -m one
git -C $w push -q `+repo+` master
rm -rf $w
git --git-dir=`+repo+` update-ref --no-deref HEAD $(git --git-dir=`+repo+` rev-parse master)
chown -R tend-old:tend-old `+repo, "rm -rf "+repo)
		commit := strings.TrimSpace(h.sh("cat " + repo + "/HEAD"))
		g := h.graph(`
git_bare_repo "old" {
  path = "` + repo + `"
  user = "tend-git"
}`)
		p := h.plan(g)
		if want := "default_branch: " + commit + " -> main\nowners: [tend-old] -> [tend-git]"; summary(p) != "git_bare_repo.old:create(adopt)" || akDiff(p.Changes[0].Diff) != want {
			t.Fatalf("got %s %s", summary(p), akDiff(p.Changes[0].Diff))
		}
		h.apply(g)
		if got := gitHead(h, repo); got != "refs/heads/main" {
			t.Fatalf("HEAD %s", got)
		}
		if got := h.sh("find " + repo + " ! -user tend-git -o ! -group tend-git"); got != "" {
			t.Fatalf("not tend-git:tend-git: %s", got)
		}
		h.apply(h.graph(removed("git_bare_repo.old", "delete")))
	})
}

// TestGitBareRepoStaysInTheRepository: tend walks the repository as root
// while its user, who owns everything in it, swaps a directory in it for a
// link to a directory of root's files, again and again. Neither a plan's
// owners nor an apply's chown follows the link.
func TestGitBareRepoStaysInTheRepository(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.findutils()
		h.install("git")
		h.user("tend-alice")
		h.as("tend-alice", "true") // installs su where missing
		const repo = "/srv/tend-race/app.git"
		h.fixture("mkdir /srv/tend-victim && cd /srv/tend-victim && for i in $(seq 3000); do : > f$i; done", "rm -rf /srv/tend-victim")
		cfg := func(branch string) *graph.Graph {
			return h.graph(`
directory "d" {
  path = "/srv/tend-race"
}
git_bare_repo "app" {
  path           = "${directory.d.path}/app.git"
  user           = "tend-alice"
  default_branch = "` + branch + `"
}`)
		}
		h.apply(cfg("main"))
		h.as("tend-alice", "cd "+repo+"/objects && mkdir zz && cd zz && for i in $(seq 3000); do : > f$i; done")
		h.fixture("rm -f /tmp/tend-stop", "touch /tmp/tend-stop; sleep 2; rm -f /tmp/tend-stop")
		loop := "cd " + repo + "/objects; while [ ! -e /tmp/tend-stop ]; do mv zz zy; ln -s /srv/tend-victim zz; rm zz; mv zy zz; done"
		if h.shared {
			// A background job would keep the ssh session open on the RHEL
			// family: a transient unit runs it.
			h.fixture("systemd-run --quiet --unit=tend-race --uid=tend-alice sh -c "+quote(loop), "systemctl stop tend-race 2>/dev/null; true")
		} else {
			h.sh("(su -s /bin/sh tend-alice -c " + quote(loop) + ") </dev/null >/dev/null 2>&1 &")
		}
		// Each apply changes default_branch, so it runs Update and its
		// walk; each plan reads owners.
		ctx := context.Background()
		for i := range 20 {
			g := cfg([]string{"trunk", "main"}[i%2])
			p, err := h.target.Plan(ctx, g)
			if err == nil {
				for _, ch := range p.Changes {
					if d := akDiff(ch.Diff); strings.Contains(d, "root") {
						t.Errorf("round %d: plan shows root's files: %s", i, d)
					}
				}
				_, err = h.target.Apply(ctx, g, p, nil)
			}
			if err != nil {
				t.Errorf("round %d: %v", i, err)
			}
		}
		h.sh("touch /tmp/tend-stop; sleep 2; rm -f /tmp/tend-stop")
		escaped := strings.TrimSpace(h.sh("find /srv/tend-victim ! -user root | wc -l"))
		h.apply(h.graph(""))
		if escaped != "0" {
			t.Errorf("%s files of /srv/tend-victim, outside the repository, are no longer root's", escaped)
		}
	})
}

// gitAtLeast reports whether the host's git is 2.<minor> or later.
func gitAtLeast(h *host, minor int) bool {
	h.t.Helper()
	var major, got int
	fmt.Sscanf(h.sh("git --version"), "git version %d.%d", &major, &got)
	return major > 2 || (major == 2 && got >= minor)
}

// TestGitBareRepoHooksRunAsItsUser: git runs hooks when it writes, from
// the hooks directory or from the config (hook.<name>.command, which git
// 2.56 runs and core.hooksPath does not turn off), and the repository's
// user controls both. tend writes as the account that owns the repository,
// so they run as tend-git, never as root: when an apply moves HEAD back
// (reference-transaction on symbolic-ref, git 2.46 and later).
func TestGitBareRepoHooksRunAsItsUser(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		h.user("tend-git")
		const log = "/tmp/tend-hook-ran"
		h.fixture("rm -f "+log, "rm -f "+log)
		plant := func(repo string) {
			t.Helper()
			h.as("tend-git", `set -e
printf '#!/bin/sh\nid -un >> `+log+`\n' > `+repo+`/hooks/reference-transaction
chmod 755 `+repo+`/hooks/reference-transaction
git --git-dir=`+repo+` config hook.tend-spy.event reference-transaction
git --git-dir=`+repo+` config hook.tend-spy.command 'id -un >> `+log+`; true'`)
		}
		// ran checks that every hook that ran since the last call ran as
		// tend-git, and that one ran when must is set.
		ran := func(what string, must bool) {
			t.Helper()
			out := h.sh("cat " + log + " 2>/dev/null; rm -f " + log)
			for _, who := range strings.Fields(out) {
				if who != "tend-git" {
					t.Errorf("git %s: %s ran a hook as %s", strings.TrimSpace(h.sh("git --version")), what, who)
				}
			}
			if must && out == "" {
				t.Errorf("%s ran no hook", what)
			}
		}

		const repo = "/srv/tend-hooks/app.git"
		g := h.graph(`
directory "d" {
  path = "/srv/tend-hooks"
}
git_bare_repo "app" {
  path = "${directory.d.path}/app.git"
  user = "tend-git"
}`)
		h.apply(g)
		plant(repo)
		// The user moves HEAD, which the next apply moves back.
		h.as("tend-git", "git --git-dir="+repo+" symbolic-ref HEAD refs/heads/other")
		ran("tend-git's own symbolic-ref", false)
		if got := summary(h.apply(g)); got != "git_bare_repo.app:update" {
			t.Fatalf("got %s", got)
		}
		ran("the apply that put HEAD back", gitAtLeast(h, 46))
		if got := gitHead(h, repo); got != "refs/heads/main" {
			t.Fatalf("HEAD %s", got)
		}
		h.apply(h.graph(""))
	})
}

// TestGitBareRepoKeepsWhatItsUserMovedIn: a file root keeps from tend-git,
// in a directory tend-git may write on the repository's filesystem (as
// their home often is), moved into the repository by tend-git. The apply
// gives tend-git what root pushed, but not that file: it fails, naming
// it, and the file stays root's.
func TestGitBareRepoKeepsWhatItsUserMovedIn(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		h.user("tend-git")
		const repo = "/srv/tend-movedin/app.git"
		g := h.graph(`
directory "d" {
  path = "/srv/tend-movedin"
}
git_bare_repo "app" {
  path = "${directory.d.path}/app.git"
  user = "tend-git"
}`)
		h.apply(g)
		// Fedora's /home is a btrfs subvolume of its own, which no rename
		// leaves.
		const drop = "/srv/tend-movedin-drop"
		h.fixture("install -d -o tend-git "+drop+" && echo s3cret > "+drop+"/tend-secret && chmod 600 "+drop+"/tend-secret", "rm -rf "+drop)
		h.as("tend-git", "mv "+drop+"/tend-secret "+repo+"/objects/tend-secret")
		h.sh("echo object > " + repo + "/objects/stray && chmod 444 " + repo + "/objects/stray")
		p := h.plan(g)
		if len(p.Drift) != 1 || akDiff(p.Drift[0].Diff) != "owners: [tend-git] -> [root tend-git]" || summary(p) != "git_bare_repo.app:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		err := akApplyErr(h, g)
		want := repo + "/objects/tend-secret is root's, and tend-git may not read it: tend does not give it to tend-git, since whoever may write " + repo + "/objects could have moved it there; remove it, or change its owner by hand"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %q", err, want)
		}
		if got := h.sh("stat -c '%U:%G %a' " + repo + "/objects/tend-secret " + repo + "/objects/stray"); got != "root:root 600\ntend-git:tend-git 444\n" {
			t.Fatalf("owners: %q", got)
		}
		if out, err := h.try("su -l -s /bin/sh tend-git -c 'cat " + repo + "/objects/tend-secret'"); err == nil {
			t.Fatalf("tend-git reads root's file: %s", out)
		}
		// Removed by hand, the repository converges.
		h.sh("rm " + repo + "/objects/tend-secret")
		h.apply(g)
		h.apply(h.graph(""))
	})
}

// TestGitBareRepoHookLeaves: a hook file resource leaves the config. Its
// path is unmanaged now, so the repository re-owns what it leaves there,
// in the same apply; but the last apply managed it, so the plan shows no
// change outside tend. A deleted one is gone; a forgotten one stays, and
// goes to tend-git.
func TestGitBareRepoHookLeaves(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.findutils()
		h.install("git")
		h.user("tend-git")
		const repo = "/srv/tend-hookleaves/app.git"
		base := `
directory "d" {
  path = "/srv/tend-hookleaves"
}
git_bare_repo "app" {
  path = "${directory.d.path}/app.git"
  user = "tend-git"
}`
		h.apply(h.graph(base))
		for _, tc := range []struct{ action, plan, hook string }{
			{"delete", "file.hook:delete", "none\n"},
			{"forget", "file.hook:forget git_bare_repo.app:update", "tend-git\n"},
		} {
			h.as("tend-git", "printf '#!/bin/sh\\necho old\\n' > "+repo+"/hooks/post-receive && chmod 755 "+repo+"/hooks/post-receive")
			with := h.graph(base + `
file "hook" {
  path    = "${git_bare_repo.app.path}/hooks/post-receive"
  content = "#!/bin/sh\necho new\n"
  mode    = "0755"
}`)
			if got := summary(h.apply(with)); got != "file.hook:create(adopt)" {
				t.Fatalf("got %s", got)
			}
			if got := h.sh("stat -c %U " + repo + "/hooks/post-receive"); got != "root\n" {
				t.Fatalf("the file resource's hook is %s's", got)
			}
			without := h.graph(base + removed("file.hook", tc.action))
			p := h.plan(without)
			if p.HasDrift() || summary(p) != tc.plan {
				t.Fatalf("got %s, want %s, drift %+v", summary(p), tc.plan, p.Drift)
			}
			h.apply(without)
			if got := h.sh("stat -c %U " + repo + "/hooks/post-receive 2>/dev/null || echo none"); got != tc.hook {
				t.Fatalf("%s: hook %q", tc.action, got)
			}
		}

		// Removal keeps what a resource still in the config manages in it.
		hook := `
file "hook" {
  path    = "` + repo + `/hooks/post-receive"
  content = "#!/bin/sh\necho new\n"
  mode    = "0755"
  lifecycle {
    on_remove = "delete"
  }
}`
		h.apply(h.graph(base + hook))
		h.apply(h.graph(hook))
		if got := h.sh("find /srv/tend-hookleaves -type f"); got != repo+"/hooks/post-receive\n" {
			t.Fatalf("left: %s", got)
		}
		h.apply(h.graph(""))
		h.sh("rm -r /srv/tend-hookleaves")
	})
}

// TestGitBareRepoGitCannotOpen: a repository git cannot open, its config
// broken or naming an extension this git does not know, is still a
// repository: the plan fails with git's own message, never one that says
// to remove it.
func TestGitBareRepoGitCannotOpen(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		h.user("tend-git")
		const repo = "/srv/tend-cannotopen/app.git"
		g := h.graph(`
directory "d" {
  path = "/srv/tend-cannotopen"
}
git_bare_repo "app" {
  path = "${directory.d.path}/app.git"
  user = "tend-git"
}`)
		h.apply(g)
		h.as("tend-git", "cp "+repo+"/config "+repo+"/config.tend")
		for _, tc := range []struct{ breaks, err string }{
			{"echo '[broken' >> " + repo + "/config", "bad config line"},
			{"git --git-dir=" + repo + " config core.repositoryformatversion 1 && git --git-dir=" + repo + " config extensions.tendunknown true", "unknown repository extension found"},
		} {
			h.as("tend-git", tc.breaks)
			_, err := h.target.Plan(context.Background(), g)
			if err == nil || !strings.Contains(err.Error(), tc.err) || strings.Contains(err.Error(), "remove it") {
				t.Errorf("err = %v, want git's %q", err, tc.err)
			}
			h.as("tend-git", "cp "+repo+"/config.tend "+repo+"/config")
		}
		h.apply(h.graph(""))
	})
}
