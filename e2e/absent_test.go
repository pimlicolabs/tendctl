package e2e

import (
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

func TestFileAbsent(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-absent"
		h.fixture("echo x > "+path, "rm -rf "+path)
		block := func(attrs string) string {
			return `
file "f" {
  path = "` + path + `"` + attrs + `
}
file "nowhere" {
  path   = "/etc/tend-no-such/f"
  absent = true
}`
		}
		absent := block("\n  absent = true")
		gone := h.graph(absent)
		if got := summary(h.apply(gone)); got != "file.f:create file.nowhere:create" {
			t.Fatalf("got %s", got)
		}
		if h.exists(path) {
			t.Fatal("not deleted")
		}
		if p := h.plan(gone); !p.Done() {
			t.Fatalf("not converged: %+v", p)
		}

		// It comes back: drift.
		h.sh("echo y > " + path)
		if p := h.apply(gone); summary(p) != "file.f:update" || len(p.Drift) != 1 {
			t.Fatalf("got %s, drift %+v", summary(p), p.Drift)
		}
		if h.exists(path) {
			t.Fatal("not deleted again")
		}

		// Off and on, in place.
		if p := h.apply(h.graph(block("\n  content = \"tend's\""))); summary(p) != "file.f:update" || p.HasDrift() {
			t.Fatalf("got %s, drift %+v", summary(p), p.Drift)
		}
		if got := h.sh("cat " + path); got != "tend's" {
			t.Fatalf("content %q", got)
		}
		if got := summary(h.apply(gone)); got != "file.f:update" || h.exists(path) {
			t.Fatalf("got %s", got)
		}

		// A directory is not the file's to delete.
		h.sh("mkdir " + path + " && echo mine > " + path + "/x")
		planFails(t, h, absent, []string{path + " is a directory: to delete it, use a directory resource with absent = true"})
		if got := h.sh("cat " + path + "/x && rm -r " + path); got != "mine\n" {
			t.Fatalf("got %q", got)
		}

		// Removing the resource changes nothing.
		h.sh("echo z > " + path)
		h.apply(h.graph(""))
		if !h.exists(path) {
			t.Fatal("removing the resource deleted the file")
		}
	})
}

// A line that leaves the config goes right before the file that is absent now, and so
// after what comes before that. An exec that listed the line reacts to it, although it
// had its turn: that is no reason to delete the line or the file sooner.
func TestFileAbsentAfterItsLines(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("absent-lines")
		conf, ran := dir+"/conf", dir+"/ran"
		h.sh("echo mine > " + conf)
		cfg := func(triggeredBy, more string) *graph.Graph {
			return h.graph(`
exec "note" {
  command = "cat ` + conf + ` >> ` + ran + ` 2>/dev/null || echo none >> ` + ran + `"
  creates = "` + ran + `"
  undo    = "rm -f ` + ran + `"
  ` + triggeredBy + `
}
` + more)
		}
		h.apply(cfg("triggered_by = file_line.l", `
file_line "l" {
  path = "`+conf+`"
  line = "tend"
}`))
		want(t, "read at first", h.sh("cat "+ran), "mine\ntend\n")

		// Neither goes while what comes before the file fails.
		h.sh("rm " + ran + " && touch " + ran)
		first := func(path string) string {
			return "file \"first\" {\n  path    = \"" + dir + path + "\"\n  content = \"x\"\n}\n"
		}
		gone := "file \"conf\" {\n  path   = \"" + conf + "\"\n  absent = true\n}\n"
		h.fails(cfg("", first("/none/x")+gone), "file.first", "the parent directory of")
		want(t, "the file after the failure", h.sh("cat "+conf), "mine\ntend\n")

		p := h.apply(cfg("", first("/x")+gone))
		want(t, "the plan", summary(p), "file.first:create file_line.l:delete file.conf:create exec.note:trigger")
		if h.exists(conf) {
			t.Fatal("the file is still there")
		}
		want(t, "read at the end", h.sh("cat "+ran), "none\n")
	})
}

// A user's link never leads the deletion to a file of the system.
func TestFileAbsentInAHome(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		home := h.home("tend-absent")
		h.user("tend-absent")
		h.fixture("mkdir /etc/tend-absent-d && touch /etc/tend-absent-d/f", "rm -rf /etc/tend-absent-d")
		h.as("tend-absent", "ln -s /etc/tend-absent-d conf && ln -s /etc/tend-absent-d/f link && echo x > own")
		planFails(t, h, `
file "f" {
  path   = "`+home+`/conf/f"
  absent = true
}`, []string{home + "/conf is a symbolic link that not only root can change"})
		h.apply(h.graph(`
file "own" {
  path   = "` + home + `/own"
  absent = true
}
symlink "link" {
  path   = "` + home + `/link"
  absent = true
}`))
		if got := h.sh("ls /etc/tend-absent-d; cd " + home + " && ls -d conf link own 2>/dev/null || true"); got != "f\nconf\n" {
			t.Fatalf("got %q", got)
		}
	})
}

// TestFileAbsentImmutable (droplets): turning absent on lifts the lock that
// tend set, and no other.
func TestFileAbsentImmutable(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "/etc/tend-absent-locked"
		h.fixture("true", "chattr -i "+path+" 2>/dev/null; rm -f "+path)
		gone := h.graph(`
file "f" {
  path   = "` + path + `"
  absent = true
}`)
		h.apply(h.graph(`
file "f" {
  path       = "` + path + `"
  attributes = ["immutable"]
}`))
		attrCheck(h, path, "i", "")
		h.apply(gone)
		if h.exists(path) {
			t.Fatal("not deleted")
		}
		h.sh("touch " + path + " && chattr +i " + path)
		if err := attrApplyErr(h, gone); err == nil || !strings.Contains(err.Error(), path+" is immutable") {
			t.Fatalf("err = %v", err)
		}
		h.sh("chattr -i " + path)
		h.apply(gone)
	})
}

func TestDirectoryAbsent(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("absent")
		h.sh("mkdir -p " + dir + "/old/sub && touch " + dir + "/old/a " + dir + "/old/sub/b " + dir + "/kept && ln -s " + dir + "/kept " + dir + "/old/link")
		old := `
directory "old" {
  path   = "` + dir + `/old"
  absent = true
}`
		inside := `
file "in" {
  path    = "` + dir + `/old/sub/conf"
  content = "x"
}`
		planFails(t, h, old+inside, []string{"directory.old keeps " + dir + "/old absent, but file.in manages " + dir + "/old/sub/conf: drop one"})
		p := h.apply(h.graph(old))
		if got := summary(p); got != "directory.old:create" || !slices.Equal(p.Changes[0].Takes, []string{"a", "link", "sub/"}) {
			t.Fatalf("got %s, takes %q", got, p.Changes[0].Takes)
		}
		if got := h.sh("ls -A " + dir); got != "kept\n" {
			t.Fatalf("left %q", got)
		}
		if p := h.plan(h.graph(old)); !p.Done() {
			t.Fatalf("not converged: %+v", p)
		}

		// tend's state is on every host by now.
		// /var is a link on a Mac.
		dirOf := h.stateDir()
		keeps := func(path string) string { return "tend does not delete " + path + ": its own state is in " + dirOf }
		state := map[string]string{dirOf: keeps(dirOf), "/var/lib": keeps("/var/lib"), "/var": keeps("/var")}
		if h.mac {
			state = map[string]string{
				"/private/var": keeps("/private/var"),
				dirOf:          keeps("/private" + dirOf),
				"/var/lib":     keeps("/private/var/lib"),
				"/var":         "/var is a symbolic link",
			}
		}
		for path, want := range state {
			planFails(t, h, `
directory "d" {
  path   = "`+path+`"
  absent = true
}`, []string{want})
		}
	})
}

// In a directory that is purged, and in one an archive fills: neither puts
// back or fights over what another resource keeps absent.
func TestDirectoryAbsentInAnother(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		purged := h.scratch("purged")
		extracted := h.scratch("absent") + "/app"
		h.findutils()
		h.sh("touch " + purged + "/gone " + purged + "/stray")
		src, sum := putArchive(h, "tend-absent.tar", tarOf(t, []archiveEntry{
			{name: "app/run", mode: 0o755, body: "run"},
			{name: "app/README", mode: 0o644, body: "readme"},
			{name: "app/docs/a", mode: 0o644, body: "a"},
			{name: "app/docs/more/b", mode: 0o644, body: "b"},
		}))
		app := archiveBlock("app", extracted, src, sum, 1)
		g := h.graph(`
directory "purged" {
  path            = "` + purged + `"
  purge_unmanaged = true
}
file "gone" {
  path   = "${directory.purged.path}/gone"
  absent = true
}` + app + `
directory "docs" {
  path   = "${archive.app.path}/docs"
  absent = true
}
file "readme" {
  path   = "${archive.app.path}/README"
  absent = true
}`)
		h.apply(g)
		if got := h.sh("ls -A " + purged + "; cd " + extracted + " && find . | LC_ALL=C sort"); got != ".\n./run\n" {
			t.Fatalf("got %q", got)
		}
		if p := h.plan(g); !p.Done() {
			t.Fatalf("not converged: %+v", p)
		}
		// Once nothing keeps them absent, the archive's entries are its own.
		h.apply(h.graph(app + removed("directory.purged", "forget")))
		if got := h.sh("cd " + extracted + " && find . | LC_ALL=C sort"); got != ".\n./README\n./docs\n./docs/a\n./docs/more\n./docs/more/b\n./run\n" {
			t.Fatalf("got %q", got)
		}
		if p := h.plan(h.graph(app)); !p.Done() {
			t.Fatalf("not converged: %+v", p)
		}
	})
}

// TestDirectoryAbsentWithAMount (droplets) deletes nothing while a file
// system is mounted in the directory.
func TestDirectoryAbsentWithAMount(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const dir = "/srv/tend-absent-mounted"
		h.fixture("mkdir -p "+dir+"/disk && touch "+dir+"/a && mount -t tmpfs -o size=1m tmpfs "+dir+"/disk && echo precious > "+dir+"/disk/x",
			"umount "+dir+"/disk 2>/dev/null; rm -rf "+dir)
		g := h.graph(`
directory "d" {
  path   = "` + dir + `"
  absent = true
}`)
		if err := attrApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "tmpfs is mounted at "+dir+"/disk: unmount it first") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("ls " + dir + " && cat " + dir + "/disk/x"); got != "a\ndisk\nprecious\n" {
			t.Fatalf("got %q", got)
		}
		h.sh("umount " + dir + "/disk")
		h.apply(g)
		if h.exists(dir) {
			t.Fatal("not deleted")
		}
	})
}

func TestSymlinkAbsent(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.fixture("mkdir /etc/tend-links && touch /etc/tend-links/f && ln -s f /etc/tend-links/l && ln -s missing /etc/tend-links/broken", "rm -rf /etc/tend-links")
		g := h.graph(`
symlink "l" {
  for_each = toset(["broken", "l"])
  path     = "/etc/tend-links/${each.key}"
  absent   = true
}`)
		h.apply(g)
		if got := h.sh("ls -A /etc/tend-links"); got != "f\n" {
			t.Fatalf("left %q", got)
		}
		if p := h.plan(g); !p.Done() {
			t.Fatalf("not converged: %+v", p)
		}
		h.sh("ln -s f /etc/tend-links/l")
		if got := summary(h.apply(g)); got != `symlink.l["l"]:update` {
			t.Fatalf("got %s", got)
		}
	})
}

// TestSymlinkAbsentNginxDefaultSite installs nginx, which enables a default
// site, with a site of the config in its place: one apply does it all, also
// when the package is new on a host whose default site was absent before.
func TestSymlinkAbsentNginxDefaultSite(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const absent = `
symlink "default" {
  path       = "/etc/nginx/sites-enabled/default"
  absent     = true
  depends_on = [apt_package.nginx]
}`
		g := h.graph(`
apt_package "nginx" {
  name = "nginx"
}
file "vhost" {
  path       = "/etc/nginx/sites-available/tend"
  content    = "server {\n  listen 80;\n  server_name tend.example.com;\n  root /var/www/html;\n}\n"
  depends_on = [apt_package.nginx]
}
symlink "vhost" {
  path   = "/etc/nginx/sites-enabled/tend"
  target = file.vhost.path
}` + absent + `
exec "tested" {
  command      = "nginx -t && touch /var/tmp/tend-tested-$(ls /etc/nginx/sites-enabled | tr '\\n' '-')"
  creates      = "/var/tmp/tend-tested"
  triggered_by = [symlink.default]
  irreversible = true
}`)
		h.fixture("touch /var/tmp/tend-tested", "rm -f /var/tmp/tend-tested*; apt-get purge -y -q 'nginx*' >/dev/null")
		check := func() {
			t.Helper()
			if got := h.sh("ls /etc/nginx/sites-enabled && nginx -t 2>&1 | tail -n 1"); got != "tend\nnginx: configuration file /etc/nginx/nginx.conf test is successful\n" {
				t.Fatalf("got %q", got)
			}
			if p := h.plan(g); !p.Done() || p.HasDrift() {
				t.Fatalf("second plan: %+v", p)
			}
		}
		if p := h.apply(g); p.Count(engine.Create) != 5 {
			t.Fatalf("got %s", summary(p))
		}
		check()

		// The package gone by hand: the plan sees no default site, and the
		// package brings it back. exec's trigger reacts.
		h.sh("apt-get purge -y -q 'nginx*' >/dev/null 2>&1; rm -rf /etc/nginx /var/tmp/tend-tested-*")
		p := h.apply(g)
		if got := summary(p); strings.Contains(got, "symlink.default") || !strings.Contains(got, "apt_package.nginx:create") {
			t.Fatalf("got %s", got)
		}
		check()
		if !h.exists("/var/tmp/tend-tested-tend-") {
			t.Fatal("the trigger did not fire")
		}
	})
}
