package e2e

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

func TestGitConfigLifecycle(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-git")
		h.installGit()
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

		// A value with what git and sed read otherwise, into a file that a link
		// leads to and that only its user reads.
		h.sh("cd " + home + " && mv .gitconfig real && chmod 600 real && ln -s real .gitconfig")
		h.apply(h.graph(`git_config "email" {
  user  = "tend-git"
  key   = "user.email"
  value = "a \"b\" \\ & / # c"
}`))
		if got := set(); got != "user.name=Orig\nuser.email=a \"b\" \\ & / # c\n" {
			t.Fatalf("config: %q", got)
		}
		if got := h.sh("cd " + home + " && readlink .gitconfig && stat -c '%a %U' real"); got != "real\n600 tend-git\n" {
			t.Fatalf("the file: %q", got)
		}
		if got := h.sh("ls -A " + home + " | grep -e gitconfig -e real"); got != ".gitconfig\nreal\n" {
			t.Fatalf("copies left: %q", got)
		}
		h.apply(g)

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

		if h.mac {
			h.apply(h.graph(""))
			return // Apple's git cannot be taken away
		}

		// git gone: the key cannot be unset while the file that holds it is
		// there, and is gone with it.
		h.apply(g)
		h.absent(gitCore(h))
		err := akApplyErr(h, h.graph(""))
		if want := `git is needed to remove git_config "tend-git: `; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v", err)
		}
		h.sh("rm " + home + "/.gitconfig")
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
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-git")
		h.installGit()
		gitCheckout(h)
		app := home + "/app"
		g := h.graph(`
git_repo "app" {
  url  = "` + home + `/origin.git"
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
		if h.exists(app) || !h.exists(home+"/origin.git") {
			t.Fatal("removal deleted the wrong thing")
		}
	})
}

// A remote that is gone fails the plan with git's own reason.
func TestGitRepoRemoteGone(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-git")
		h.installGit()
		gitCheckout(h)
		h.sh("rm -rf " + home + "/origin.git")
		_, err := h.target.Plan(context.Background(), h.graph(`
git_repo "app" {
  url  = "`+home+`/origin.git"
  path = "`+home+`/app"
  user = "tend-git"
}`))
		if want := "fatal: '" + home + "/origin.git' does not appear to be a git repository"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error %v, want %q in it", err, want)
		}
	})
}

// TestGitRepoReplaced: a new path is another checkout. The old one, adopted,
// is left or deleted as on_remove says, but what a resource manages in it
// stays.
func TestGitRepoReplaced(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-git")
		h.findutils()
		h.installGit()
		gitCheckout(h)
		app, moved := home+"/app", home+"/moved"
		cfg := func(path, onRemove string) *graph.Graph {
			return h.graph(`
file "env" {
  path    = "` + app + `/config/env"
  content = "A=1\n"
}
git_repo "app" {
  url  = "` + home + `/origin.git"
  path = "` + path + `"
  user = "tend-git"
  ` + onRemove + `
}`)
		}
		h.sh("install -d -o tend-git -g " + h.group("tend-git") + " " + app + "/config")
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
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-git")
		h.installGit()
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
		app := home + "/app"
		cfg := func(repo, ignore string, late ...string) *graph.Graph {
			before, after := "", ""
			if len(late) == 2 {
				before, after = late[0], late[1]
			}
			return h.graph(before + `
git_repo "app" {
  url  = "` + home + `/` + repo + `"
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
			if want := home + "/" + repo + "\n" + commit + "\n"; got != want {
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
		late := cfg("third.git", "commit", lateExec("cd "+home+"/third.git/refs/heads && cp next main && touch /var/tmp/tend-git-late", "/var/tmp/tend-git-late"), "exec.late")
		h.fixture("true", "rm -f /var/tmp/tend-git-late")
		h.apply(late)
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

// TestGitRepoIgnoredCommit: an ignored commit stays where the checkout is when its
// branch or tag moves on, or that of a new url is elsewhere, until the config names
// another branch, tag or commit.
func TestGitRepoIgnoredCommit(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-git")
		h.installGit()
		one, two, _ := gitOrigin(h)
		cfg := func(repo, at, ignore string) *graph.Graph {
			return h.graph(`
git_repo "app" {
  url  = "file://` + home + `/` + repo + `"
  path = "` + home + `/app"
  user = "tend-git"
  ` + at + `
  lifecycle {
    ignore_changes = [` + ignore + `]
  }
}`)
		}
		// push makes a commit, moves refs to it in the repository, and returns its ID.
		push := func(repo string, refs ...string) string {
			t.Helper()
			out := h.as("tend-git", "cd work && git commit -q --allow-empty -m more && git push -q -f ~/"+repo+" HEAD:"+strings.Join(refs, " HEAD:")+" && git rev-parse HEAD")
			return strings.TrimSpace(out)
		}
		// step applies g, which must change what want says and leave the checkout at commit.
		step := func(what string, g *graph.Graph, want, commit string) {
			t.Helper()
			var diff string
			if p := h.apply(g); !p.Empty() {
				diff = akDiff(p.Changes[0].Diff)
			}
			if got := strings.TrimSpace(h.as("tend-git", "git -C app rev-parse HEAD")); got != commit || !strings.HasPrefix(diff, want) || want == "" && diff != "" {
				t.Fatalf("%s: at %s, want %s; the diff is %q", what, got, commit, diff)
			}
		}
		const ignore = `"commit"`
		url := func(repo string) string { return "file://" + home + "/" + repo }

		h.apply(cfg("origin.git", "", ignore))
		h.as("tend-git", "git -C app reset -q --hard HEAD~1")
		step("rolled back by hand", cfg("origin.git", "", ignore), "", one)
		push("origin.git", "refs/heads/main")
		step("the branch moved on", cfg("origin.git", "", ignore), "", one)
		h.as("tend-git", "cp -r origin.git mirror.git")
		latest := push("mirror.git", "refs/heads/main", "refs/heads/next")
		step("a url whose branch is elsewhere", cfg("mirror.git", "", ignore), "url: "+url("origin.git")+" -> "+url("mirror.git"), one)
		step("another branch", cfg("mirror.git", `branch = "next"`, ignore), "commit: "+one+" -> "+latest, latest)
		step("a tag", cfg("mirror.git", `tag = "tip"`, ignore), "commit: "+latest+" (on branch next) -> "+two, two)
		latest = push("mirror.git", "refs/heads/main", "refs/tags/tip")
		step("the tag was moved", cfg("mirror.git", `tag = "tip"`, ignore), "", two)
		step("a commit", cfg("mirror.git", `commit = "`+one+`"`, ignore), "commit: "+two+" -> "+one, one)
		step("the branch again", cfg("mirror.git", "", ignore), "commit: "+one+" (detached) -> "+latest, latest)
		latest = push("mirror.git", "refs/heads/main")
		step("no longer ignored", cfg("mirror.git", "", ""), "commit: ", latest)
	})
}

// TestGitInstalledInTheSameApply: a checkout and a global config that are
// there while git is not are adopted by the apply that installs git; a key
// that turns out not to be set is tend's own. So is a checkout whose user
// the apply creates again. Containers only: it deletes its login user by
// hand.
func TestGitInstalledInTheSameApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("deletes a login user by hand: containers only")
		}
		h.install(gitCore(h))
		gitCheckout(h)
		h.as("tend-git", "git config --global user.email orig@tend.test")
		h.absent(gitCore(h))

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
		h.absent(gitCore(h))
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

// gitOrigin makes, as tend-git, the repository ~/origin.git, of which other
// users can clone, with these commits, and returns their IDs:
//
//	one -- two  main, tag tip
//	  \ tag v1 (annotated)
//	hidden, which no branch or tag holds
func gitOrigin(h *host) (one, two, hidden string) {
	h.t.Helper()
	h.user("tend-git")
	h.sh("chmod 755 " + h.home("tend-git"))
	out := h.as("tend-git", `set -e
git config --global user.name tend
git config --global user.email tend@tend.test
git init -q --bare -b main origin.git
git init -q -b main work
cd work
git remote add origin ~/origin.git
echo one > f && git add f && git commit -q -m one && git tag -a -m v1 v1
echo two > f && git commit -q -a -m two && git tag tip
git push -q origin main v1 tip
hidden=$(git commit-tree -m hidden 'v1^{tree}')
git push -q origin $hidden:refs/heads/hidden
git push -q origin :hidden
git rev-parse 'v1^{commit}' main $hidden`)
	ids := strings.Fields(out)
	if len(ids) != 3 {
		h.t.Fatalf("got %q", out)
	}
	return ids[0], ids[1], ids[2]
}

// TestGitRepoPinned: one apply moves a checkout between a branch, a tag and a
// commit, either way, in place.
func TestGitRepoPinned(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-git")
		h.installGit()
		one, two, hidden := gitOrigin(h)
		app := home + "/app"
		cfg := func(at, ignore string) *graph.Graph {
			return h.graph(`
git_repo "app" {
  url  = "file://` + home + `/origin.git"
  path = "` + app + `"
  user = "tend-git"
  ` + at + `
  lifecycle {
    ignore_changes = [` + ignore + `]
  }
}`)
		}
		// check fails unless the checkout is at commit, on the branch ("" for
		// detached), with no changed file.
		check := func(commit, branch string) {
			t.Helper()
			got := h.as("tend-git", "cd app && git rev-parse HEAD && git branch --show-current && git status --porcelain -uno")
			want := commit + "\n"
			if branch != "" {
				want += branch + "\n"
			}
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		}
		commit := func(id string) string { return `commit = "` + id + `"` }
		const tag = `tag = "v1"`

		h.apply(cfg(tag, ""))
		check(one, "")
		h.as("tend-git", "touch app/untracked")
		for _, step := range []struct{ at, commit, branch string }{
			{"", two, "main"},
			{commit(one), one, ""},
			{commit(hidden), hidden, ""},
			{tag, one, ""},
			{`branch = "main"`, two, "main"},
			{commit(two), two, ""}, // the same commit
			{"", two, "main"},
			{`tag = "tip"`, two, ""},
			{"", two, "main"},
			{tag, one, ""},
		} {
			if got := summary(h.apply(cfg(step.at, ""))); got != "git_repo.app:update" {
				t.Fatalf("%s: got %s", step.at, got)
			}
			check(step.commit, step.branch)
		}
		if !h.exists(app + "/untracked") {
			t.Fatal("the checkout was made again")
		}

		// The tag moves, and the checkout with it.
		three := strings.TrimSpace(h.as("tend-git", "cd work && echo three > f && git commit -q -a -m three && git tag -f -a -m moved v1 >/dev/null && git push -q -f origin v1 && git rev-parse HEAD"))
		if got := summary(h.apply(cfg(tag, ""))); got != "git_repo.app:update" {
			t.Fatalf("got %s", got)
		}
		check(three, "")

		// Local changes stay, whatever the move, and the apply fails.
		h.as("tend-git", "echo mine > app/f")
		for _, at := range []string{"", commit(one), `tag = "tip"`} {
			if err := akApplyErr(h, cfg(at, "")); err == nil || !strings.Contains(err.Error(), "Your local changes to the following files would be overwritten") {
				t.Fatalf("%s: err = %v", at, err)
			}
			if got := h.sh("cat " + app + "/f"); got != "mine\n" {
				t.Fatalf("%s: the file holds %q", at, got)
			}
		}
		h.as("tend-git", "cd app && git checkout -q f")

		// A pinned commit asks the repository nothing once it is there.
		h.apply(cfg(commit(two), ""))
		h.sh("mv " + home + "/origin.git " + home + "/away.git")
		if p := h.plan(cfg(commit(two), "")); !p.Empty() {
			t.Fatalf("got %s", summary(p))
		}
		h.apply(cfg(commit(one), ""))
		check(one, "")
		h.sh("mv " + home + "/away.git " + home + "/origin.git")

		// Moved by hand, it is put back, or stays when commit is ignored,
		// until the config names another one.
		h.as("tend-git", "cd app && git checkout -q main")
		if got := summary(h.apply(cfg(commit(one), ""))); got != "git_repo.app:update" {
			t.Fatalf("got %s", got)
		}
		check(one, "")
		h.as("tend-git", "cd app && git checkout -q main")
		if p := h.plan(cfg(commit(one), `"commit"`)); !p.Empty() {
			t.Fatalf("got %s", summary(p))
		}
		h.apply(cfg(commit(hidden), `"commit"`))
		check(hidden, "")

		if _, err := h.target.Plan(context.Background(), cfg(`tag = "gone"`, "")); err == nil || !strings.Contains(err.Error(), "find the commit of tag gone on file://"+home+"/origin.git: no tag gone") {
			t.Fatalf("err = %v", err)
		}
		missing := strings.Repeat("0", 40)
		if err := akApplyErr(h, cfg(commit(missing), "")); err == nil || !strings.Contains(err.Error(), "commit "+missing+" is on no branch or tag of file://"+home+"/origin.git") {
			t.Fatalf("err = %v", err)
		}
		check(hidden, "")
		h.apply(h.graph(""))
		if h.exists(app) {
			t.Fatal("the checkout is left")
		}
	})
}

// TestGitRepoInADirectoryResource: a directory resource makes the empty
// directory, where the user could not, and the same apply clones into it. The
// directory is its resource's: removing the checkout empties it.
func TestGitRepoInADirectoryResource(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-git")
		h.installGit()
		one, _, _ := gitOrigin(h)
		srv := h.scratch("git")
		app := srv + "/app"
		// The user is the config's own where tend has the type user.
		name, group, user := "user.app.name", "user.app.name", `
user "app" {
  name   = "tend-git-app"
  system = true
  home   = "`+app+`"
}`
		if h.mac {
			h.user("tend-git-app")
			name, group, user = `"tend-git-app"`, strconv.Quote(h.group("tend-git-app")), ""
		}
		directory := func(attrs string) string {
			return `
directory "app" {
  path  = "` + app + `"
  owner = ` + name + `
  group = ` + group + `
  ` + attrs + `
}`
		}
		repo := func(attrs string) string {
			return `
git_repo "app" {
  url  = "file://` + home + `/origin.git"
  path = "` + app + `"
  user = ` + name + `
  ` + attrs + `
}`
		}
		// git refuses a repository that another user owns.
		h.sh("cp -r " + home + "/origin.git " + srv + "/origin.git && chown -R root " + srv + "/origin.git")
		if h.mac {
			h.as("tend-git-app", "git config --global --add safe.directory '*'")
		} else {
			h.fixture("git config --system --add safe.directory '*'", "git config --system --unset-all safe.directory")
		}
		const after = "depends_on = [directory.app]\n"
		pinned := after + `commit = "` + one + `"`
		both := func(attrs string) *graph.Graph { return h.graph(user + directory("") + repo(attrs)) }
		// state is the directory's owner and mode, and what is in it.
		state := func() string {
			t.Helper()
			return strings.Join(strings.Fields(h.sh("stat -c '%U %a' "+app+" 2>/dev/null; LC_ALL=C ls -A "+app+" 2>/dev/null || true")), " ")
		}
		want := func(what string) {
			t.Helper()
			if got := state(); got != what {
				t.Fatalf("got %q, want %q", got, what)
			}
		}
		const cloned, empty = "tend-git-app 755 .git f", "tend-git-app 755"

		// Without the directory resource, git_repo makes the directory, where the user
		// could not, and it is git_repo's: a clone that fails
		// leaves none, and removal deletes it.
		for _, at := range []string{"", `commit = "` + one + `"`} {
			if err := akApplyErr(h, h.graph(user+repo(`tag = "gone"`))); err == nil {
				t.Fatal("no error")
			}
			want("")
			h.apply(h.graph(user + repo(at)))
			want(cloned)
			if p := h.plan(h.graph(user + repo(at))); !p.Done() {
				t.Fatalf("not converged: %+v", p)
			}
			// A directory resource that comes later adopts it, and keeps it.
			h.apply(both(after + at))
			h.apply(h.graph(user + directory("")))
			want(empty)
			h.apply(h.graph(user + removed("directory.app", "delete")))
			want("")
		}

		for _, attrs := range []string{after, pinned, after + `tag = "v1"`} {
			if got := summary(h.apply(both(attrs))); got != "user.app:create directory.app:create git_repo.app:create" && got != "directory.app:create git_repo.app:create" {
				t.Fatalf("got %s", got)
			}
			want(cloned)
			// Both leave: nothing is left.
			if got := summary(h.apply(h.graph(user))); got != "git_repo.app:delete directory.app:delete" {
				t.Fatalf("got %s", got)
			}
			want("")
		}

		// The directory was there already. The checkout leaves: the
		// directory stays, with what another resource manages in it.
		h.apply(h.graph(user + directory("")))
		if got := summary(h.apply(both(after))); got != "git_repo.app:create" {
			t.Fatalf("got %s", got)
		}
		env := `
file "env" {
  path       = "` + app + `/config/env"
  content    = "A=1\n"
  depends_on = [directory.config]
}
directory "config" {
  path       = "` + app + `/config"
  depends_on = [`
		h.apply(h.graph(user + directory("") + repo(after) + env + "git_repo.app]\n}"))
		h.apply(h.graph(user + directory("") + env + "directory.app]\n}"))
		want("tend-git-app 755 config")
		h.apply(h.graph(user + directory("")))
		want(empty)

		// The directory leaves: the checkout stays. When it leaves later, the
		// directory that it did not make stays, empty.
		h.apply(both(after))
		if got := summary(h.apply(h.graph(user + repo("")))); got != "directory.app:delete" {
			t.Fatalf("got %s", got)
		}
		want(cloned)
		h.apply(h.graph(user))
		want(empty)

		// Adopted by the resource and forgotten: the same.
		h.apply(both(after))
		h.apply(h.graph(user + removed("directory.app", "forget")))
		want(empty)

		// A failed clone leaves it too, and the next apply clones.
		h.apply(h.graph(user + repo("")))
		h.apply(h.graph(user))
		for _, attrs := range []string{`branch = "gone"`, `tag = "gone"`, `commit = "` + strings.Repeat("0", 40) + `"`} {
			if err := akApplyErr(h, h.graph(user+repo(attrs))); err == nil {
				t.Fatalf("%s: no error", attrs)
			}
			want(empty)
		}

		// Another's empty directory is not cloned into, unless the same apply
		// gives it to the user. Neither does root work in the user's.
		h.sh("chown root " + app)
		if err := akApplyErr(h, h.graph(user+repo(""))); err == nil || !strings.Contains(err.Error(), app+" is empty, but belongs to root, and tend-git-app clones into it: give it to tend-git-app") {
			t.Fatalf("err = %v", err)
		}
		want("root 755")
		h.apply(both(after))
		want(cloned)
		h.apply(h.graph(user + removed("directory.app", "forget")))
		want(empty)
		if err := akApplyErr(h, h.graph(`
git_repo "app" {
  url  = "file://`+srv+"/origin.git"+`"
  path = "`+app+`"
}`+user)); err == nil || !strings.Contains(err.Error(), "root does not work in "+app) {
			t.Fatalf("err = %v", err)
		}
		want(empty)

		// Anything in it, and it is no place for a clone.
		h.sh("touch " + app + "/x")
		if _, err := h.target.Plan(context.Background(), h.graph(user+repo(""))); err == nil || !strings.Contains(err.Error(), app+" exists but is not a git checkout, nor an empty directory to clone into") {
			t.Fatalf("err = %v", err)
		}
		h.sh("rm " + app + "/x")

		// A directory that purges would delete the checkout.
		if _, err := h.target.Plan(context.Background(), h.graph(user+directory("purge_unmanaged = true")+repo(after))); err == nil || !strings.Contains(err.Error(), "purge_unmanaged, which would delete the checkout") {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestGitRepoLocalCommits: commits that nothing but the checkout holds stop the
// plan, and stay until someone pushes them, puts them on another branch or
// drops them. What the remote had, and what the lifecycle ignores, stops nothing.
func TestGitRepoLocalCommits(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-git")
		h.installGit()
		one, two, hidden := gitOrigin(h)
		app := home + "/app"
		cfg := func(at string) *graph.Graph {
			return h.graph(`
git_repo "app" {
  url  = "file://` + home + `/origin.git"
  path = "` + app + `"
  user = "tend-git"
  ` + at + `
}`)
		}
		git := func(cmd string) string {
			t.Helper()
			return strings.TrimSpace(h.as("tend-git", "cd app && "+cmd))
		}
		// commit makes a commit called name in the checkout, and push one on
		// the branch main of the repository, after from.
		commit := func(name string) string {
			t.Helper()
			return git("echo " + name + " > f && git commit -q -a -m " + name + " && git rev-parse HEAD")
		}
		push := func(name, from string) string {
			t.Helper()
			return strings.TrimSpace(h.as("tend-git", "cd work && git reset -q --hard "+from+" && echo "+name+" > f && git commit -q -a -m "+name+" && git push -q -f origin main && git rev-parse HEAD"))
		}
		at := func(want string) {
			t.Helper()
			if got := git("git rev-parse HEAD"); got != want {
				t.Fatalf("the checkout is at %s, want %s", got, want)
			}
		}
		// refused fails the test unless the plan for each fails and names the
		// commit called name, and no other. Where the plan goes through, so
		// does the apply, to show what that does.
		refused := func(id, name string, specs ...string) {
			t.Helper()
			for _, spec := range specs {
				_, err := h.target.Plan(context.Background(), cfg(spec))
				if want := app + " has commits that are on no other branch or tag, nor on a branch of a remote as last fetched, and the apply would drop them: " + id[:7]; err == nil {
					err := akApplyErr(h, cfg(spec))
					t.Errorf("%q: the plan goes through; after the apply (%v) %s is on: %q", spec, err, name, git("git branch -a --contains "+id))
					git("git reset -q --hard " + id)
				} else if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), ` "`+name+`"; push them`) {
					t.Errorf("%q: error %v, want %q in it", spec, err, want)
				}
				at(id)
			}
		}
		const v1 = `tag = "v1"`
		pin := func(id string) string { return `commit = "` + id + `"` }

		// On the branch: alone, and while the repository has a newer commit.
		h.apply(cfg(""))
		at(two)
		git("touch HEAD") // which git could take HEAD for
		mine := commit("mine")
		refused(mine, "mine", "")
		three := push("three", two)
		refused(mine, "mine", "")
		// A tag leaves the branch as it is, and going back does not.
		h.apply(cfg(v1))
		if _, err := h.target.Plan(context.Background(), cfg("")); err == nil || !strings.Contains(err.Error(), mine[:7]+` "mine"`) {
			t.Errorf("back to the branch: error %v", err)
		}
		at(one)
		git("git branch keep main")
		h.apply(cfg(""))
		at(three)
		if got := git("git rev-parse keep"); got != mine {
			t.Fatalf("the other branch is at %s, want %s", got, mine)
		}

		// Detached, at a tag and at a commit that no branch or tag holds.
		h.apply(cfg(v1))
		mine = commit("detached")
		refused(mine, "detached", v1, `tag = "tip"`, pin(two), "")
		git("git push -q origin HEAD:refs/heads/topic")
		h.apply(cfg(v1))
		at(one)
		h.apply(cfg(pin(hidden)))
		mine = commit("on-hidden")
		refused(mine, "on-hidden", pin(hidden), v1, "")
		// Pinned, which the checkout alone can do, it is still only there.
		h.apply(cfg(pin(mine)))
		refused(mine, "on-hidden", pin(hidden), v1, "")
		git("git reset -q --hard " + hidden)
		h.apply(cfg(""))
		at(three)

		// The history of the repository is written anew: what it had is not
		// taken for local, also when someone has fetched since, or an apply
		// that then failed.
		four := push("four", one)
		h.apply(cfg(""))
		at(four)
		push("five", one)
		git("git fetch -q && echo mine > f")
		if err := akApplyErr(h, cfg("")); err == nil || !strings.Contains(err.Error(), "Your local changes to the following files would be overwritten") {
			t.Fatalf("err = %v", err)
		}
		six := push("six", one)
		if err := akApplyErr(h, cfg("")); err == nil || !strings.Contains(err.Error(), "Your local changes to the following files would be overwritten") {
			t.Fatalf("err = %v", err)
		}
		git("git checkout -q f")
		h.apply(cfg(""))
		at(six)

		// Ignored, as the error says, the commit stays where it is, and so do those
		// made there, also when the repository has a newer one.
		const ignore = `lifecycle {
    ignore_changes = ["commit"]
  }`
		mine = commit("ignored")
		if _, err := h.target.Plan(context.Background(), cfg("")); err == nil || !strings.Contains(err.Error(), `ignore_changes = ["commit"]`) {
			t.Fatalf("err = %v", err)
		}
		if got := summary(h.apply(cfg(ignore))); got != "" {
			t.Fatalf("got %s", got)
		}
		at(mine)
		mine = commit("ignored-too")
		push("seven", one)
		if p := h.plan(cfg(ignore)); !p.Empty() {
			t.Fatalf("got %s", summary(p))
		}
		git("git remote set-url origin " + home + "/work")
		if got := summary(h.apply(cfg(ignore))); got != "git_repo.app:update" {
			t.Fatalf("got %s", got)
		}
		at(mine)
	})
}
