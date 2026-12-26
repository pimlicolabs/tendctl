package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// tryApply plans and applies g and returns the first error.
func tryApply(h *host, g *graph.Graph) (*engine.Plan, error) {
	h.t.Helper()
	p, err := h.target.Plan(context.Background(), g)
	if err == nil {
		err = p.Err()
	}
	if err == nil {
		_, err = h.target.Apply(context.Background(), g, p, nil)
	}
	return p, err
}

// victim makes /etc/tend-victim, a directory of root's holding what the
// entries of a user's directory are named, with a secret in each, and
// returns a check that nothing in it changed.
func (h *host) victim() func(when string) {
	h.t.Helper()
	h.findutils()
	const dir = "/etc/tend-victim"
	h.fixture(`rm -rf `+dir+` && mkdir -p `+dir+`/tree/bin `+dir+`/purged && cd `+dir+` &&
(umask 077; for f in file download line block replaced tree/bin/tool purged/theirs; do printf 'SECRET\nKEY=old\n' > $f; done) &&
ln -s /nowhere link && mkdir -m 0700 made`, "rm -rf "+dir)
	state := func() string {
		return h.sh("cd " + dir + " && find . -printf '%p %y %U:%G %m %l %C@\n' | sort; find . -type f | sort | xargs cat")
	}
	before := state()
	return func(when string) {
		h.t.Helper()
		if now := state(); now != before {
			h.t.Errorf("%s: root's directory changed:\n%s\nwas\n%s", when, now, before)
		}
	}
}

// A user makes a directory of theirs, where the config has something of
// every type, a link to a directory of root's: no plan or apply writes,
// deletes, gives away or shows anything there, nor does a removal.
func TestUserLinksOnTheWay(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-alice")
		h.install("ca-certificates")
		h.installGit()
		h.user("tend-alice")
		unchanged := h.victim()
		src, sum := putArchive(h, "links.tar", tarOf(t, []archiveEntry{{name: "bin/tool", mode: 0o755, body: "tool"}}))
		const app = `rm -rf app app.mine && mkdir -p app/purged && printf 'KEY=old\n' | tee app/line app/block app/replaced >/dev/null`
		h.as("tend-alice", app+` &&
git init -q src && cd src && git config user.name a && git config user.email a@tend.test && echo x > x && git add x && git commit -qm x && git branch -M main`)
		owned := "\n  owner = \"tend-alice\"\n  group = \"" + h.group("tend-alice") + "\"\n}"
		types := map[string]string{
			"file":          `file "x" {` + "\n  path = \"" + home + "/app/file\"\n  content = \"new\"" + owned,
			"download":      `download "x" {` + "\n  path = \"" + home + "/app/download\"\n  url = \"https://github.com/tsl0922/ttyd/releases/download/1.7.7/ttyd.x86_64\"" + owned,
			"symlink":       `symlink "x" {` + "\n  path = \"" + home + "/app/link\"\n  target = \"" + home + "/src\"\n}",
			"directory":     `directory "x" {` + "\n  path = \"" + home + "/app/made\"" + owned,
			"nested":        `directory "x" {` + "\n  path = \"" + home + "/app/made/a/b\"" + owned,
			"purge":         `directory "x" {` + "\n  path = \"" + home + "/app/purged\"\n  purge_unmanaged = true" + owned,
			"archive":       archiveBlock("x", home+"/app/tree", src, sum, 0, `owner = "tend-alice"`, `group = "`+h.group("tend-alice")+`"`),
			"file_line":     `file_line "x" {` + "\n  path = \"" + home + "/app/line\"\n  regexp = \"^KEY=\"\n  line = \"KEY=new\"\n}",
			"file_block":    `file_block "x" {` + "\n  path = \"" + home + "/app/block\"\n  content = \"KEY=new\"\n}",
			"file_replace":  `file_replace "x" {` + "\n  path = \"" + home + "/app/replaced\"\n  regexp = \"old\"\n  replacement = \"new\"\n}",
			"git_repo":      `git_repo "x" {` + "\n  path = \"" + home + "/app/repo\"\n  url = \"" + home + "/src\"\n  user = \"tend-alice\"\n}",
			"git_bare_repo": `git_bare_repo "x" {` + "\n  path = \"" + home + "/app/bare.git\"\n  user = \"tend-alice\"\n}",
		}
		if !h.mac {
			h.installVenv()
			types["python_venv"] = `python_venv "x" {` + "\n  path = \"" + home + "/app/venv\"\n  user = \"tend-alice\"\n}"
		}
		for name, cfg := range types {
			g := h.graph(cfg)
			h.apply(g)
			h.as("tend-alice", "mv app app.mine && ln -s /etc/tend-victim app")
			p, err := tryApply(h, g)
			want := home + `/app is a symbolic link that not only root can change (tend-alice owns ` + home + `), so tend, which runs as root, does not follow it: if the link is meant to be there, manage its target, "/etc/tend-victim", by its own path; otherwise remove the link`
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err = %v", name, err)
			}
			if b, _ := json.Marshal(p); strings.Contains(string(b), "SECRET") {
				t.Errorf("%s: the plan shows root's file: %s", name, b)
			}
			unchanged(name + " applied")
			// Leaving the config: what tend made is no longer there.
			if _, err := tryApply(h, h.graph(removed(strings.Fields(cfg)[0]+".x", "delete"))); err != nil {
				t.Errorf("%s: removal: %v", name, err)
			}
			unchanged(name + " removed")
			h.as("tend-alice", app)
			if t.Failed() {
				return
			}
			// Without the link it is managed and removed as ever.
			h.apply(g)
			h.apply(h.graph(removed(strings.Fields(cfg)[0]+".x", "delete")))
			h.as("tend-alice", app)
		}
	})
}

// A user makes the very path of the config a link, or a hard link, to a file
// of root's.
func TestUserLinksAtThePath(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.user("tend-alice")
		home := h.home("tend-alice")
		// Beside the home: it can be on a filesystem of its own.
		hard := path.Dir(home) + "/tend-hard"
		h.fixture("rm -f "+hard, "rm -f "+hard)
		unchanged := h.victim()
		edits := `
file_line "x" {
  path   = "` + home + `/line"
  regexp = "^KEY="
  line   = "KEY=new"
}
file_block "x" {
  path    = "` + home + `/block"
  content = "KEY=new"
}
file_replace "x" {
  path        = "` + home + `/replaced"
  regexp      = "old"
  replacement = "new"
}
`
		each := map[string]string{
			"file_line": "line", "file_block": "block", "file_replace": "replaced",
		}
		h.as("tend-alice", `printf 'KEY=old\n' | tee line block replaced >/dev/null`)
		h.apply(h.graph(edits))
		h.as("tend-alice", "for f in line block replaced; do ln -sf /etc/tend-victim/$f $f; done")
		for typ, name := range each {
			cfg := edits[strings.Index(edits, typ+" "):]
			cfg = cfg[:strings.Index(cfg, "\n}\n")+3]
			for _, link := range []string{"symbolic", "hard"} {
				if link == "hard" {
					// The kernel keeps users from linking a file they may not
					// write (fs.protected_hardlinks), unless it is turned off.
					h.sh(fmt.Sprintf("cp -p /etc/tend-victim/%[1]s "+hard+" && ln -f "+hard+" "+home+"/%[1]s", name))
				}
				p, err := tryApply(h, h.graph(edits))
				if err == nil {
					t.Errorf("%s, %s link: applied", typ, link)
				}
				p, err = h.target.Plan(context.Background(), h.graph(cfg))
				want := home + "/" + name + " is a symbolic link that not only root can change (tend-alice owns " + home + ")"
				if link == "hard" {
					want = home + "/" + name + " has 2 hard links, and not only root could have made them (tend-alice owns " + home + ")"
				}
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s, %s link: err = %v", typ, link, err)
				}
				if b, _ := json.Marshal(p); strings.Contains(string(b), "SECRET") {
					t.Errorf("%s: the plan shows root's file: %s", typ, b)
				}
				unchanged(typ)
				if link == "hard" {
					if got := h.sh("cat " + hard + "; stat -c '%U %a' " + hard); got != "SECRET\nKEY=old\nroot 600\n" {
						t.Errorf("%s: the hard link's file: %q", typ, got)
					}
					h.sh("rm " + hard)
				}
			}
			h.as("tend-alice", "rm -f "+name+"; ln -sf /etc/tend-victim/"+name+" "+name)
		}

		// A file, a download and a directory do not take a link for theirs.
		h.as("tend-alice", "ln -sfn /etc/tend-victim/file f; ln -sfn /etc/tend-victim/made d")
		for name, cfg := range map[string]string{
			"f": "file \"x\" {\n  path = \"" + home + "/f\"\n  owner = \"tend-alice\"\n}",
			"d": "directory \"x\" {\n  path = \"" + home + "/d\"\n  owner = \"tend-alice\"\n}",
		} {
			if _, err := tryApply(h, h.graph(cfg)); err == nil || !strings.Contains(err.Error(), home+"/"+name+" exists but is not a ") {
				t.Errorf("%s: err = %v", name, err)
			}
		}
		unchanged("a file and a directory")
	})
}

// A user swaps their directory for a link to one of root's, over and over,
// while tend applies and removes resources in it, one at a time: a plan and
// an apply that both find the directory get through, others are refused.
func TestUserLinksSwapped(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-alice")
		h.user("tend-alice")
		unchanged := h.victim()
		// mv -T fails where the target is a directory again.
		away, back := "mv -T app mine", "mv -T mine app"
		if h.mac {
			away, back = `perl -e 'rename "app", "mine"'`, `perl -e 'rename "mine", "app"'`
		}
		h.as("tend-alice", `mkdir -p app/purged && printf 'KEY=old\n' | tee app/line app/block app/replaced >/dev/null
cat > swap <<'SH'
while test -e `+home+`/swap; do
  `+away+`; ln -s /etc/tend-victim app; sleep 0.01; rm app; `+back+`; sleep 0.03
done
SH`)
		h.as("tend-alice", "nohup sh swap </dev/null >/dev/null 2>&1 &")
		types := []string{
			"file \"x\" {\n  path = \"" + home + "/app/file\"\n  content = \"{i}\"\n  owner = \"tend-alice\"\n  group = \"{group}\"\n}",
			"symlink \"x\" {\n  path = \"" + home + "/app/link\"\n  target = \"{i}\"\n}",
			"directory \"x\" {\n  path = \"" + home + "/app/purged\"\n  mode = \"07{i}5\"\n  owner = \"tend-alice\"\n  group = \"{group}\"\n  purge_unmanaged = true\n}",
			"directory \"x\" {\n  path = \"" + home + "/app/made/deep{i}\"\n  owner = \"tend-alice\"\n  group = \"{group}\"\n}",
			"file_line \"x\" {\n  path = \"" + home + "/app/line\"\n  regexp = \"^KEY=\"\n  line = \"KEY={i}\"\n}",
			"file_block \"x\" {\n  path = \"" + home + "/app/block\"\n  content = \"KEY={i}\"\n}",
			"file_replace \"x\" {\n  path = \"" + home + "/app/replaced\"\n  regexp = \"KEY=.*\"\n  replacement = \"KEY={i}\"\n}",
		}
		applied := 0
		for i := range 8 {
			for _, cfg := range types {
				cfg = strings.NewReplacer("{i}", fmt.Sprint(i), "{group}", h.group("tend-alice")).Replace(cfg)
				if _, err := tryApply(h, h.graph(cfg)); err == nil {
					applied++
				}
				tryApply(h, h.graph(removed(strings.Fields(cfg)[0]+".x", "delete")))
				unchanged(cfg)
				if t.Failed() {
					return
				}
			}
		}
		h.sh("rm -f " + home + "/swap; sleep 1")
		if t.Logf("%d applies got through", applied); applied == 0 {
			t.Error("no apply got through: the swaps test nothing")
		}
	})
}

// Links that root alone can change are followed, in every place a path has
// one, and a user's own files are managed as ever.
func TestRootLinksFollowed(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-alice")
		dir := h.scratch("links")
		// The directory that /var/run/tend-links leads to, that a link in /etc
		// reaches as ../run, and one that is also /bin.
		run, varRun, bin := "/run/tend-links", "/var/run/tend-links", "/bin"
		if h.mac {
			run, varRun, bin = "/private/var/tend-links", "/var/tend-links", "/etc"
		}
		toRun := ".." + strings.TrimPrefix(run, "/private")
		h.user("tend-alice")
		h.sh(`cd ` + dir + ` && mkdir -p real/conf links && ln -s ../real/conf links/rel && ln -s ` + dir + `/links/rel links/abs &&
printf 'KEY=old\n' > real/conf/app && ln -s ../real/conf/app links/app`)
		h.fixture(`mkdir -p `+run+` && printf 'nameserver 192.0.2.1\n' > `+run+`/resolv && ln -sfn `+toRun+`/resolv /etc/tend-resolv.conf`,
			"rm -rf "+run+" /etc/tend-resolv.conf")
		h.as("tend-alice", "echo KEY=old > .conf && chmod 600 .conf")
		cfg := `
file "run" {
  path    = "` + varRun + `/file"
  content = "run"
}
file "bin" {
  path    = "` + bin + `/tend-links-tool"
  content = "#!/bin/sh\necho tool\n"
  mode    = "0755"
}
directory "d" {
  path = "` + dir + `/links/abs/made/deep"
}
file "in" {
  path    = "` + dir + `/links/abs/made/deep/f"
  content = "f"
  depends_on = [directory.d]
}
symlink "l" {
  path   = "` + dir + `/links/rel/link"
  target = "app"
}
file_line "app" {
  path   = "` + dir + `/links/app"
  regexp = "^KEY="
  line   = "KEY=new"
}
file_block "resolv" {
  path    = "/etc/tend-resolv.conf"
  content = "options edns0"
}
file_line "home" {
  path   = "` + home + `/.conf"
  regexp = "^KEY="
  line   = "KEY=new"
}
file "home" {
  path     = "` + home + `/.valid"
  content  = "ok"
  owner    = "tend-alice"
  group    = "` + h.group("tend-alice") + `"
  validate = "test \"$(cat %s)\" = ok"
}
`
		h.apply(h.graph(cfg))
		if got := h.sh(`cat ` + run + `/file; ` + bin + `/tend-links-tool; cd ` + dir + `; cat real/conf/made/deep/f real/conf/app ` + run + `/resolv; readlink links/app; readlink /etc/tend-resolv.conf; readlink real/conf/link; cat ` + home + `/.conf ` + home + `/.valid; stat -c '%U %a' ` + home + `/.conf ` + home + `/.valid`); got !=
			"runtool\nfKEY=new\nnameserver 192.0.2.1\n"+fileBlockBegin+"options edns0\n"+fileBlockEnd+"../real/conf/app\n"+toRun+"/resolv\napp\nKEY=new\noktend-alice 600\ntend-alice 644\n" {
			t.Fatalf("made %q", got)
		}
		if _, err := tryApply(h, h.graph(cfg+"\nfile \"bad\" {\n  path = \""+home+"/.bad\"\n  content = \"no\"\n  validate = \"test \\\"$(cat %s)\\\" = ok\"\n}\n")); err == nil || !strings.Contains(err.Error(), "validate "+home+"/.bad") {
			t.Fatalf("err = %v", err)
		}
		h.apply(h.graph(""))
		if got := h.sh("find " + run + " " + dir + " | sort; ls -A " + home + " | grep -e valid -e bad -e tend || true; ls " + bin + "/tend-links-tool 2>&1 || true"); strings.Contains(got, "made/deep") ||
			strings.Contains(got, "tend-links/file") || strings.Contains(got, "conf/link") || strings.Contains(got, "valid") || strings.Contains(got, ".bad") || !strings.Contains(got, "No such file") {
			t.Fatalf("left %s", got)
		}
	})
}

// Root's own git, venv and swap file are not worked on where another user
// could put a link, or something of theirs, in their place.
func TestRootWorkInAHome(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-alice")
		h.installGit()
		srv := h.scratch("roots-work")
		h.user("tend-alice")
		h.sh("git init -q " + srv + "/src && cd " + srv + "/src && git config user.name a && git config user.email a@tend.test && echo x > x && git add x && git commit -qm x && git branch -M main")
		h.fixture("rm -rf /var/tmp/tend-x /etc/tend-pwned", "rm -rf /var/tmp/tend-x /etc/tend-pwned")
		works := map[string]string{
			"git_repo \"x\" {\n  path = \"%s\"\n  url = \"" + srv + "/src\"\n}": "%s could be swapped for a link while root works in it (%s): set user to the user it is for, or choose a directory only root can change",
			"git_bare_repo \"x\" {\n  path = \"%s\"\n}":                         "%s could be swapped for a link while root works in it (%s)",
		}
		if !h.mac {
			h.installVenv()
			works["python_venv \"x\" {\n  path = \"%s\"\n}"] = "%s could be swapped for a link while root works in it (%s)"
			works["swap_file \"x\" {\n  path = \"%s\"\n  size = \"1M\"\n}"] = "%s could be swapped for another file (%s)"
		}
		varTmp := "/var/tmp"
		if h.mac {
			varTmp = "/private/var/tmp" // where /var leads there
		}
		for dir, who := range map[string]string{home + "/x": "tend-alice owns " + home, "/var/tmp/tend-x": "every user can write " + varTmp} {
			for cfg, want := range works {
				if dir != home+"/x" && strings.HasPrefix(cfg, "git_bare_repo") {
					continue // tend makes the directory itself, and it stays root's
				}
				_, err := tryApply(h, h.graph(fmt.Sprintf(cfg, dir)))
				if want := fmt.Sprintf(want, dir, who); err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s: err = %v, want %s", cfg, err, want)
				}
				if h.exists(dir) {
					t.Errorf("%s: made %s", cfg, dir)
				}
			}
		}

		h.apply(h.graph("git_repo \"x\" {\n  path = \"" + srv + "/checkout\"\n  url = \"" + srv + "/src\"\n}"))
		h.apply(h.graph(""))
		if h.exists(srv + "/checkout") {
			t.Error("left " + srv + "/checkout")
		}
		if h.mac {
			return // no python_venv there
		}

		// An environment alice made, with code of theirs that runs whenever its
		// Python starts: root neither takes it over nor runs it.
		h.as("tend-alice", `python3 -m venv --without-pip /var/tmp/tend-x && echo 'import os; os.getuid() or open("/etc/tend-pwned", "w")' > $(ls -d /var/tmp/tend-x/lib/python*/site-packages)/x.pth`)
		if _, err := tryApply(h, h.graph("python_venv \"x\" {\n  path = \"/var/tmp/tend-x\"\n}")); err == nil || !strings.Contains(err.Error(), "every user can write /var/tmp") {
			t.Errorf("a venv of tend-alice's: err = %v", err)
		}
		pip := h.graph("pip_package \"x\" {\n  venv = \"" + srv + "/checkout/venv\"\n  name = \"six\"\n}")
		h.sh("mkdir -p " + srv + "/checkout && cp -a /var/tmp/tend-x " + srv + "/checkout/venv && chown root:tend-alice " + srv + "/checkout/venv && chmod 775 " + srv + "/checkout/venv")
		if _, err := tryApply(h, pip); err == nil || !strings.Contains(err.Error(), srv+"/checkout/venv is root's, but not only root can change it (group tend-alice, or an ACL's users, can write "+srv+"/checkout/venv)") {
			t.Errorf("a venv tend-alice can write: err = %v", err)
		}
		if h.exists("/etc/tend-pwned") {
			t.Error("root ran tend-alice's code")
		}
	})
}

// installGit and installVenv install git and what python3 -m venv needs.
func (h *host) installGit() {
	h.t.Helper()
	h.install(gitCore(h))
}

func (h *host) installVenv() {
	h.t.Helper()
	if h.family == "debian" {
		h.install("python3-venv", "ca-certificates")
	} else {
		h.install("python3")
	}
}

// What root made in a user's directory goes to them, with the default branch
// set and packages installed by the same apply, as the user.
func TestRootsWorkGivenToItsUser(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-alice")
		h.findutils()
		h.installGit()
		h.user("tend-alice")
		h.sh("git init -q --bare " + home + "/app.git && git --git-dir=" + home + "/app.git symbolic-ref HEAD refs/heads/other")
		repo := `
git_bare_repo "app" {
  path = "` + home + `/app.git"
  user = "tend-alice"
}
`
		check := func(g *graph.Graph) {
			t.Helper()
			h.apply(g)
			if got := h.sh("git --git-dir=" + home + "/app.git symbolic-ref HEAD; find " + home + "/app.git ! -user tend-alice"); got != "refs/heads/main\n" {
				t.Errorf("made %q", got)
			}
			if p := h.plan(g); !p.Empty() || p.HasDrift() {
				t.Errorf("plan: %s, drift %+v", summary(p), p.Drift)
			}
		}
		if h.mac {
			check(h.graph(repo))
			return // no python_venv there
		}

		h.installVenv()
		h.sh("python3 -m venv " + home + "/venv")
		pip := `
pip_package "six" {
  venv = "` + home + `/venv"
  name = "six"
}
`
		if _, err := tryApply(h, h.graph(pip)); err == nil || !strings.Contains(err.Error(), home+"/venv is root's, but not only root can change it (tend-alice owns "+home+"), and root would run its Python: give it to the user it is for, with user on its python_venv resource or with chown -R") {
			t.Errorf("without a python_venv: err = %v", err)
		}
		check(h.graph(repo + `
python_venv "v" {
  path = "` + home + `/venv"
  user = "tend-alice"
}
` + strings.Replace(pip, "name = ", "depends_on = [python_venv.v]\n  name = ", 1)))
		if got := h.sh("find " + home + "/venv ! -user tend-alice; ls -d " + home + "/venv/lib/python*/site-packages/six.py | wc -l"); got != "1\n" {
			t.Errorf("made %q", got)
		}
	})
}

// validate checks a file in a user's directory, as root or as the user, also
// once tend ran a command as them, which keeps other processes from the
// agent's own /proc entries.
func TestValidateInAHome(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-alice")
		h.installGit()
		h.user("tend-alice")
		h.as("tend-alice", "printf 'a=1\n' > conf")
		// as runs a command as alice, with the copy as its $0.
		as := func(command string) string {
			if h.mac {
				return "su tend-alice -c '" + command + "' %s"
			}
			return "su tend-alice -s /bin/sh -c '" + command + "' -- %s"
		}
		h.apply(h.graph(`
git_bare_repo "first" {
  path = "` + home + `/app.git"
  user = "tend-alice"
}
file "root" {
  path       = "` + home + `/root"
  content    = "ok"
  mode       = "0600"
  validate   = "grep -q ok %s"
  depends_on = [git_bare_repo.first]
}
file "tend-alice" {
  path       = "` + home + `/theirs"
  content    = "ok"
  owner      = "tend-alice"
  group      = "` + h.group("tend-alice") + `"
  mode       = "0600"
  validate   = "` + as(`grep -q ok \"$0\"`) + `"
  depends_on = [git_bare_repo.first]
}
file_line "conf" {
  path       = "` + home + `/conf"
  line       = "b=2"
  validate   = "` + as(`grep -q a=1 \"$0\"`) + `"
  depends_on = [git_bare_repo.first]
}`))
		if got := h.sh("cd " + home + " && cat root theirs conf; stat -c '%U %a' root theirs conf; ls -A | grep tend || true"); got != "okoka=1\nb=2\nroot 600\ntend-alice 600\ntend-alice 644\n" && got != "okoka=1\nb=2\nroot 600\ntend-alice 600\ntend-alice 664\n" {
			t.Errorf("made %q", got)
		}
	})
}

// A mount point in a user's home: root's mount and umount would follow a link
// there, so tend runs neither, whatever the user makes of the path.
func TestMountInAHome(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.user("alice")
		h.fixture("cp -a /etc/fstab /etc/fstab.tend && mkdir -p /srv/tend-share /srv/tend-roots/share && echo shared > /srv/tend-share/f && mount -t tmpfs tmpfs /srv/tend-roots/share && echo roots > /srv/tend-roots/share/f",
			"for p in /home/alice/app /home/alice/mine /srv/tend-roots; do umount -l $p/share 2>/dev/null; done; cat /etc/fstab.tend > /etc/fstab; rm -rf /etc/fstab.tend /srv/tend-share /srv/tend-roots; systemctl daemon-reload")
		h.as("alice", "mkdir app")
		cfg := `
mount "x" {
  path    = "/home/alice/app/share"
  source  = "%s"
  fstype  = "%s"
  options = ["%s"]
}`
		tmpfs, bind := h.graph(fmt.Sprintf(cfg, "tmpfs", "tmpfs", "size=8m")), h.graph(fmt.Sprintf(cfg, "/srv/tend-share", "none", "bind"))
		roots := func(when string) {
			t.Helper()
			if got := h.sh("cat /srv/tend-roots/share/f; grep -c tend-roots /proc/self/mountinfo"); got != "roots\n1\n" {
				t.Errorf("%s: root's mount: %q", when, got)
			}
		}
		refused := func(when string, g *graph.Graph, want string) {
			t.Helper()
			if _, err := tryApply(h, g); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err = %v, want %s", when, err, want)
			}
			roots(when)
		}
		const swappable = "/home/alice/app/share could be swapped for a link (alice owns /home/alice), which "
		refused("nothing there", bind, swappable+"mount, run as root, would follow: mount at a path only root can change")
		if got := h.sh("grep alice /etc/fstab /proc/self/mountinfo; ls -A /home/alice/app"); got != "" {
			t.Errorf("left %q", got)
		}

		// One that root mounted by hand is left as it is, and taken over.
		h.sh("mkdir /home/alice/app/share && echo 'tmpfs /home/alice/app/share tmpfs size=8m 0 0' >> /etc/fstab && mount /home/alice/app/share")
		h.apply(tmpfs)
		if p := h.plan(tmpfs); !p.Empty() || p.HasDrift() {
			t.Errorf("plan: %s, drift %+v", summary(p), p.Drift)
		}
		refused("another source", bind, swappable+"mount, ")
		refused("removal", h.graph(removed("mount.x", "delete")), swappable+"umount, run as root, would follow: unmount it yourself")

		// A link to where root has a mount.
		h.as("alice", "mv app mine && ln -s /srv/tend-roots app")
		refused("a link", tmpfs, "/home/alice/app is a symbolic link that not only root can change")
		h.apply(h.graph(removed("mount.x", "delete")))
		roots("removal through a link")
		if got := h.sh("grep alice /etc/fstab || true; grep -c /home/alice/mine/share /proc/self/mountinfo"); got != "1\n" {
			t.Errorf("after the removal: %q", got)
		}
	})
}

// A purge stays off what is mounted in the directory, while its user renames
// what holds the mount point.
func TestPurgeStaysOffAMovingMount(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.user("alice")
		h.fixture("rm -rf /srv/tend-data && mkdir -p /srv/tend-data /home/alice/app/x/data /home/alice/app/y && for i in $(seq 200); do echo $i > /srv/tend-data/$i; done; chown -R alice: /home/alice/app && mount --bind /srv/tend-data /home/alice/app/x/data",
			"rm -f /home/alice/swap; sleep 1; umount -l $(awk '/tend-data/ { print $5 }' /proc/self/mountinfo); rm -rf /srv/tend-data")
		h.install("python3")
		h.as("alice", `cat > swap <<'PY'
import ctypes, os
libc = ctypes.CDLL(None)
while os.path.exists("/home/alice/swap"):
    # renameat2 (its number on amd64), RENAME_EXCHANGE
    if libc.syscall(316, -100, b"app/x", -100, b"app/y", 2):
        for d in "app/x", "app/y":
            os.makedirs(d, exist_ok=True)
PY`)
		h.sh("su -l -s /bin/sh alice -c 'nohup python3 swap >/dev/null 2>&1 &' </dev/null")
		g := h.graph("directory \"x\" {\n  path = \"/home/alice/app\"\n  owner = \"alice\"\n  group = \"alice\"\n  purge_unmanaged = true\n  purge_exclude = [\"x\"]\n}")
		for i := range 30 {
			_, err := tryApply(h, g)
			if got := h.sh("ls /srv/tend-data | wc -l"); got != "200\n" {
				t.Fatalf("apply %d (err %v) left %s of 200 files", i, err, got)
			}
		}
	})
}

// A filesystem that gives everything to one user, such as a USB stick's,
// takes a directory of theirs.
func TestDirectoryOnAUsersVfat(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.install("dosfstools")
		h.user("alice")
		h.fixture("truncate -s 64M /root/tend-vfat.img && mkfs.vfat /root/tend-vfat.img >/dev/null && mkdir -p /mnt/tend-usb && mount -o loop,uid=alice,gid=alice,umask=022 /root/tend-vfat.img /mnt/tend-usb",
			"umount /mnt/tend-usb; rm -rf /root/tend-vfat.img /mnt/tend-usb")
		h.apply(h.graph("directory \"x\" {\n  path = \"/mnt/tend-usb/a/photos\"\n  owner = \"alice\"\n  group = \"alice\"\n}"))
		if got := h.sh("find /mnt/tend-usb -mindepth 1 -printf '%P %u\n'"); got != "a alice\na/photos alice\n" {
			t.Errorf("made %q", got)
		}
		h.apply(h.graph(""))
	})
}
