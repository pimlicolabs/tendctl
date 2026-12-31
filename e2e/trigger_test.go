package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// tryApply applies g and returns the plan, what the apply logged and its error.
func (h *host) tryApply(g *graph.Graph) (p *engine.Plan, logs []string, err error) {
	p, err = h.target.Apply(context.Background(), g, nil, func(e engine.Event) {
		if e.Kind == "log" {
			logs = append(logs, e.Address+": "+e.Message)
		}
	})
	return p, logs, err
}

// TestTriggerForWhatAPackageStarted installs nginx, whose package starts it on
// Debian, before tend writes the site it serves: the same apply reloads it, and
// leaves nothing to do. On the RHEL family tend starts it, and does no more. Then
// the site moves: nginx refuses two default servers for one port, so the old
// file has to be gone when it reloads.
func TestTriggerForWhatAPackageStarted(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.absent("nginx*")
		h.fixture("rm -rf /etc/nginx", "rm -rf /etc/nginx /var/log/nginx")
		pkg := map[string]string{"debian": "apt_package", "rhel": "dnf_package"}[h.family]
		cfg := func(file, answer string) *graph.Graph {
			return h.graph(pkg + ` "nginx" {
  name = "nginx"
}
file "site" {
  path       = "/etc/nginx/conf.d/` + file + `.conf"
  content    = "server {\n  listen 8008 default_server;\n  return 200 '` + answer + `';\n}\n"
  depends_on = [` + pkg + `.nginx]
}
systemd_service "nginx" {
  name        = "nginx"
  running     = true
  reloaded_by = file.site
  depends_on  = [` + pkg + `.nginx]
}`)
		}
		// answers reads the site, once nginx has taken its new workers.
		answers := func(want string) {
			t.Helper()
			got := ""
			for i := 0; i < 20 && got != want; i++ {
				time.Sleep(100 * time.Millisecond)
				got, _ = h.try("curl -s http://127.0.0.1:8008/")
			}
			if got != want {
				t.Fatalf("nginx answers %q, want %q", got, want)
			}
		}
		pid := func() string { return strings.TrimSpace(h.sh("systemctl show -p MainPID --value nginx")) }
		// reloads counts how often systemd reloaded the unit.
		reloads := func() string {
			return strings.TrimSpace(h.sh("journalctl -q -b -u nginx -o cat --since -10min | grep -c '^Reloaded ' || true"))
		}

		p, logs, err := h.tryApply(cfg("app", "one"))
		if err != nil {
			t.Fatal(err)
		}
		if got := summary(p); got != pkg+".nginx:create file.site:create systemd_service.nginx:create" {
			t.Fatalf("got %s", got)
		}
		wantLog, wantReloads := "systemd_service.nginx: reload, triggered by file.site", "1"
		if h.family == "rhel" {
			wantLog, wantReloads = "", "0"
		}
		var logged string
		for _, l := range logs {
			if strings.HasPrefix(l, "systemd_service.nginx") {
				logged += l
			}
		}
		want(t, "the log", logged, wantLog)
		want(t, "reloads", reloads(), wantReloads)
		answers("one")
		if p := h.plan(cfg("app", "one")); !p.Done() || p.HasDrift() {
			t.Fatalf("not converged: %+v", p)
		}

		first := pid()
		if got := summary(h.apply(cfg("app", "two"))); got != "file.site:update systemd_service.nginx:trigger" {
			t.Fatalf("got %s", got)
		}
		answers("two")
		if got := summary(h.apply(cfg("web", "three"))); got != "file.site:replace systemd_service.nginx:trigger" {
			t.Fatalf("got %s", got)
		}
		answers("three")
		want(t, "the main process", pid(), first)
	})
}

// TestTriggerAfterAPathChanged: what a file triggers finds it at its new path
// alone, also after an apply that failed before it deleted the old one. So it is
// with a file that depends on that one and moves too, though it comes later in
// the config: its old one goes first, but not before the new one is there.
func TestTriggerAfterAPathChanged(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("moved")
		h.sh("mkdir " + dir + "/conf " + dir + "/app")
		cfg := func(name, between string) *graph.Graph {
			return h.graph(between + `
file "site" {
  path    = "` + dir + "/conf/" + name + `"
  content = "x"
}
exec "reader" {
  command      = "cd ` + dir + ` && ls conf app > read && test $(ls conf | wc -l) -eq 1"
  creates      = "` + dir + `/read"
  undo         = "rm -f ` + dir + `/read"
  triggered_by = file.site
}
file "app" {
  path       = "` + dir + "/app/" + name + `"
  content    = "x"
  depends_on = file.site
}`)
		}
		step := func(name, plan, app string) {
			t.Helper()
			want(t, "the plan", summary(h.apply(cfg(name, ""))), plan)
			want(t, "what the exec read", h.sh("cat "+dir+"/read"), "app:\n"+app+"\nconf:\n"+name+"\n")
		}
		step("app.conf", "file.site:create exec.reader:create file.app:create", "")
		step("web.conf", "file.site:replace file.app:replace exec.reader:trigger", "web.conf\n")

		_, _, err := h.tryApply(cfg("www.conf", `
exec "between" {
  command      = "false"
  creates      = "`+dir+`/never"
  irreversible = true
  depends_on   = file.site
  triggers     = exec.reader
}`))
		if err == nil || !strings.Contains(err.Error(), "exec.between") {
			t.Fatalf("err = %v", err)
		}
		want(t, "after the failure", h.sh("ls "+dir+"/conf"), "web.conf\nwww.conf\n")
		step("www.conf", "file.app:create file.app:delete file.site:delete exec.reader:trigger", "www.conf\n")
	})
}

// TestTriggerLetsGoOfWhatIsReplaced: a service runs as a user and in a
// filesystem that the config replaces. Neither can go before the service has
// restarted as the new user, in the new filesystem.
func TestTriggerLetsGoOfWhatIsReplaced(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		dir := h.scratch("held")
		cfg := func(name string) *graph.Graph {
			return h.graph(`
group "app" {
  name = "tend-` + name + `"
}
user "app" {
  name = group.app.name
}
mount "data" {
  path   = "` + dir + "/" + name + `"
  source = "tmpfs"
  fstype = "tmpfs"
}
systemd_service "s" {
  name         = "tend-held"
  unit_file    = <<-EOT
    [Service]
    User=${user.app.name}
    WorkingDirectory=${mount.data.path}
    ExecStart=/usr/bin/sleep infinity

    [Install]
    WantedBy=multi-user.target
  EOT
  restarted_by = [group.app, user.app, mount.data]
}`)
		}
		h.apply(cfg("old"))
		want(t, "the plan", summary(h.apply(cfg("new"))), "group.app:replace user.app:replace mount.data:replace systemd_service.s:update")
		want(t, "the service runs as", h.sh("ps -o user= -p $(systemctl show -p MainPID --value tend-held)"), "tend-new\n")
		want(t, "what is left of the old", h.sh("getent passwd tend-old; getent group tend-old; ls "+dir), "new\n")
	})
}

// TestTriggerLetsGoAtTheEnd: a service runs as a user that the config replaces, in
// the edit that stops listing the user and puts the service first. It restarts as
// the new one at the end of the apply, and the old one goes after that.
func TestTriggerLetsGoAtTheEnd(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		service := func(more string) string {
			return `
systemd_service "s" {
  name      = "tend-held-late"
  unit_file = <<-EOT
    [Service]
    ExecStart=/usr/bin/sleep infinity

    [Install]
    WantedBy=multi-user.target
  EOT
` + more + `
}`
		}
		sources := func(name string) string {
			return `
user "app" {
  name = "tend-` + name + `"
}
directory "drop_ins" {
  path = "/etc/systemd/system/tend-held-late.service.d"
}
file "drop_in" {
  path    = "${directory.drop_ins.path}/user.conf"
  content = "[Service]\nUser=${user.app.name}\n"
}`
		}
		const listed = "  restarted_by = [user.app, file.drop_in]"
		h.apply(h.graph(sources("old") + service(listed)))
		runsAs := func() string { return h.sh("ps -o user= -p $(systemctl show -p MainPID --value tend-held-late)") }
		want(t, "the service runs as", runsAs(), "tend-old\n")
		want(t, "the plan", summary(h.apply(h.graph(service("")+sources("new")))), "user.app:replace file.drop_in:update systemd_service.s:trigger")
		want(t, "the service runs as", runsAs(), "tend-new\n")
		want(t, "what is left of the old", h.sh("getent passwd tend-old || true"), "")
		// The service goes before its user after the test only when the config orders them.
		h.apply(h.graph(sources("new") + service(listed)))
	})
}

// TestTriggerLetsGoOfDirectories: a service writes in directories that the
// config moves, makes one again that is gone, and has a filesystem mounted in
// the first. The old ones can only go once it has restarted with the new ones.
func TestTriggerLetsGoOfDirectories(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.installGit()
		h.installVenv()
		dir := h.scratch("written")
		h.sh(`cd ` + dir + ` && git init -q --bare -b main origin.git && git clone -q origin.git w 2>/dev/null &&
git -C w -c user.name=tend -c user.email=tend@tend.test commit -q --allow-empty -m one && git -C w push -q origin HEAD:main && rm -r w
cat > serve <<'EOF'
mkdir -p "$1/mnt" && mount -t tmpfs tmpfs "$1/mnt" || exit
trap 'umount "$1/mnt"; exit' TERM
while :; do
  for d; do mkdir -p "$d/run" && echo x > "$d/run/x"; done
  sleep 0.05
done
EOF`)
		tar, sum := putArchive(h, "written.tar", tarOf(t, []archiveEntry{{name: "tool", mode: 0o755, body: "tool"}}))
		cfg := func(name string) *graph.Graph {
			return h.graph(`
directory "data" {
  path = "` + dir + "/data-" + name + `"
}
git_repo "src" {
  url  = "` + dir + `/origin.git"
  path = "` + dir + "/src-" + name + `"
}
git_bare_repo "bare" {
  path = "` + dir + "/bare-" + name + `"
}
python_venv "env" {
  path = "` + dir + "/env-" + name + `"
}` + archiveBlock("app", dir+"/app-"+name, tar, sum, 0) + `
systemd_service "s" {
  name         = "tend-written"
  unit_file    = <<-EOT
    [Service]
    KillMode=mixed
    ExecStart=/bin/sh ` + dir + `/serve ${directory.data.path} ${git_repo.src.path} ${git_bare_repo.bare.path} ${python_venv.env.path} ${archive.app.path}

    [Install]
    WantedBy=multi-user.target
  EOT
  restarted_by = [directory.data, git_repo.src, git_bare_repo.bare, python_venv.env, archive.app]
}`)
		}
		writes := func(name string) {
			t.Helper()
			h.sh("for i in $(seq 100); do test -e " + dir + "/app-" + name + "/run/x && exit; sleep 0.1; done; systemctl status tend-written; exit 1")
		}
		h.apply(cfg("old"))
		writes("old")
		want(t, "the plan", summary(h.apply(cfg("new"))),
			"directory.data:replace git_repo.src:replace git_bare_repo.bare:replace python_venv.env:replace archive.app:replace systemd_service.s:update")
		writes("new")
		want(t, "what is there", h.sh("ls "+dir), "app-new\nbare-new\ndata-new\nenv-new\norigin.git\nserve\nsrc-new\n")
	})
}

// Create the log before launchd starts the reader. The first poll can
// otherwise fail to open it before the reader gets to append anything.
func readerProgram(dir string) string {
	return "touch " + dir + "/reads && " +
		"printf '#!/bin/sh\\ncat " + dir + "/conf >> " + dir + "/reads\\nexec sleep $1\\n' > " + dir + "/prog && chmod 755 " + dir + "/prog"
}

// reader is systemd_service.s, or launchd_service.j on a Mac: at each start it adds
// what conf in dir holds to reads there. It does not start without its program.
func (h *host) reader(name, dir, more string) string {
	if h.mac {
		return job("dev.tend.e2e."+name, strings.Replace(jobPlist("dev.tend.e2e."+name, "86061", keepAlive), "/bin/sleep", dir+"/prog", 1), more)
	}
	// TestTriggerTheConfigDrops starts this service five times in each
	// order. All ten starts can fall in one systemd rate limit interval.
	return `systemd_service "s" {
  name      = "` + name + `"
  unit_file = <<-EOT
    [Unit]
    StartLimitIntervalSec=0

    [Service]
    ExecStartPre=/bin/sh ` + dir + `/prog 0
    ExecStart=/usr/bin/sleep infinity

    [Install]
    WantedBy=multi-user.target
  EOT
` + more + `}
`
}

// reads is what the reader with this directory has read, once that is read: launchd
// starts a job after it has loaded it.
func (h *host) reads(dir, read string) (got string) {
	h.t.Helper()
	for range 50 {
		if got = h.sh("cat " + dir + "/reads"); got == read {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return got
}

// TestTriggerTheConfigDrops: a service has read the file of a config that no longer
// says so, in the edit that changes the file, gives its path to a symlink, or gives
// the file's resource another name. It restarts once, with what the path has then,
// wherever the config has the service.
func TestTriggerTheConfigDrops(t *testing.T) {
	onHosts(t, droplets.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("dropped")
		h.sh(readerProgram(dir))
		svc, service := "systemd_service.s", func(more string) string { return h.reader("tend-dropped", dir, more) }
		if h.mac {
			svc = "launchd_service.j"
		}
		file := func(name, content string) string {
			return `file "` + name + `" {
  path    = "` + dir + `/conf"
  content = "` + content + `\n"
}
`
		}
		symlink := `symlink "conf" {
  path   = "` + dir + `/conf"
  target = "` + dir + `/other"
}
`
		for _, first := range []bool{true, false} {
			step := func(what, source, listed, plan, read string) {
				t.Helper()
				if listed != "" {
					listed = "  restarted_by = " + listed + "\n"
				}
				cfg := source + service(listed)
				if first {
					cfg = service(listed) + source
				}
				what = fmt.Sprintf("%s, the service first %v", what, first)
				want(t, "the plan: "+what, summary(h.apply(h.graph(cfg))), strings.ReplaceAll(plan, "S:", svc+":"))
				want(t, "the service read: "+what, h.reads(dir, read), read)
				h.sh("rm " + dir + "/reads")
				h.sh("touch " + dir + "/reads")
			}
			h.sh("echo other > " + dir + "/other")
			if first {
				step("made", file("conf", "one"), "file.conf", "file.conf:create S:create", "one\n")
			} else {
				step("the old name again", file("conf", "one"), "file.conf", "file.conf:update S:trigger", "one\n")
			}
			step("dropped and changed", file("conf", "two"), "", "file.conf:update S:trigger", "two\n")
			step("as it is", file("conf", "two"), "file.conf", "", "")
			step("another type", symlink, "", "file.conf:delete symlink.conf:create S:trigger", "other\n")
			step("the first type again", file("conf", "three"), "file.conf", "symlink.conf:delete file.conf:create S:trigger", "three\n")
			step("another name", file("settings", "four"), "", "file.settings:update S:trigger", "four\n")
		}
	})
}

// TestTriggerTheConfigDropsFails: an exec no longer lists a file that changes after
// it, and another one that comes in between needs what the first does. That fails in
// the apply that changes the file. The next plan has the first exec due, before the
// other, and its apply works.
func TestTriggerTheConfigDropsFails(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("dropped-fails")
		cfg := func(content, listed string) *graph.Graph {
			return h.graph(`
exec "reader" {
  command = "cat ` + dir + `/conf >> ` + dir + `/read"
  creates = "` + dir + `/read"
  undo    = "rm -f ` + dir + `/read"
` + listed + `
}
file "conf" {
  path    = "` + dir + `/conf"
  content = "` + content + `\n"
}
exec "check" {
  command    = "grep -q ` + content + ` ` + dir + `/read && touch ` + dir + `/checked-` + content + `"
  creates    = "` + dir + `/checked-` + content + `"
  undo       = "rm -f ` + dir + `/checked-` + content + `"
  depends_on = [exec.reader, file.conf]
}`)
		}
		h.apply(cfg("one", "  triggered_by = file.conf"))
		want(t, "at first", h.sh("cat "+dir+"/read"), "one\n")

		if _, _, err := h.tryApply(cfg("two", "")); err == nil || !strings.Contains(err.Error(), "exec.check") {
			t.Fatalf("err = %v", err)
		}
		want(t, "after the failure", h.sh("cat "+dir+"/conf "+dir+"/read"), "two\none\n")

		p := h.apply(cfg("two", ""))
		if got := summary(p); !strings.HasPrefix(got, "exec.reader:trigger exec.check:") {
			t.Fatalf("got %s", got)
		}
		if c := p.Changes[0]; len(c.Due) != 1 || c.Due["file.conf"].IsZero() {
			t.Fatalf("due %v", c.Due)
		}
		want(t, "at the next apply", h.sh("cat "+dir+"/read"), "one\ntwo\n")
	})
}

// TestTriggerTheConfigDropsReplaced: one edit gives a service another name, stops
// listing its two files, takes one of them away and changes the other, which comes
// after the service. The new service has no program at first, so that apply fails,
// after it removed the old one. The next apply starts the new one, and restarts it
// for the file that it changes then. It does not remove the old one again: on Linux
// the new one answers to that name too, so that would stop and disable it.
func TestTriggerTheConfigDropsReplaced(t *testing.T) {
	onHosts(t, droplets.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("dropped-replaced")
		svc := "systemd_service.s"
		if h.mac {
			svc = "launchd_service.j"
		}
		file := func(name, content string) string {
			return `file "` + name + `" {
  path    = "` + dir + "/" + name + `"
  content = "` + content + `\n"
}
`
		}
		h.sh(readerProgram(dir))
		h.apply(h.graph(file("conf", "one") + file("extra", "one") + h.reader("tend-dropped-old", dir, "  restarted_by = [file.conf, file.extra]\n")))
		want(t, "the old one read", h.reads(dir, "one\n"), "one\n")
		h.sh("rm " + dir + "/prog " + dir + "/reads && touch " + dir + "/reads")

		const install = "WantedBy=multi-user.target\n"
		now := strings.Replace(h.reader("tend-dropped-new", dir, ""), install, install+"    Alias=tend-dropped-old.service\n", 1)
		// The file waits for the first read: launchd starts a job after it has loaded it.
		after := h.graph(now + `exec "started" {
  command      = "for i in $(seq 100); do test -s ` + dir + `/reads && exit; sleep 0.1; done; exit 1"
  unless       = "test -s ` + dir + `/reads"
  depends_on   = [` + svc + `]
  irreversible = true
}
` + file("conf", "two"))
		if _, _, err := h.tryApply(after); err == nil || !strings.Contains(err.Error(), svc) {
			t.Fatalf("err = %v", err)
		}
		want(t, "after the failure", h.sh("cat "+dir+"/conf "+dir+"/reads"), "one\n")
		h.sh(readerProgram(dir))
		want(t, "the plan", summary(h.apply(after)), strings.ReplaceAll("S:create exec.started:create file.conf:update S:trigger", "S:", svc+":"))
		want(t, "the new one read", h.reads(dir, "one\ntwo\n"), "one\ntwo\n")
	})
}

// dueConfig is a systemd_service.s that logs what happens to it, and reloads
// for file.reloaded and restarts for file.restarted, after what is in between.
func dueConfig(h *host, reloaded, restarted, between string) *graph.Graph {
	return h.graph(`
file "reloaded" {
  path    = "/etc/tend-due-reloaded"
  content = "` + reloaded + `"
}
file "restarted" {
  path    = "/etc/tend-due-restarted"
  content = "` + restarted + `"
}
` + between + `
systemd_service "s" {
  name         = "tend-due"
  unit_file    = <<-EOT
` + dueUnit + `
  EOT
  reloaded_by  = file.reloaded
  restarted_by = file.restarted
  ` + map[bool]string{true: "depends_on = [exec.between]"}[between != ""] + `
}`)
}

const dueUnit = `    [Service]
    ExecStartPre=/bin/sh -c 'echo start >> /var/log/tend-due'
    ExecStart=/usr/bin/sleep infinity
    ExecReload=/bin/sh -c 'echo reload >> /var/log/tend-due'

    [Install]
    WantedBy=multi-user.target`

// did is what happened to tend-due since the last call.
func did(h *host) string {
	h.t.Helper()
	return strings.Join(strings.Fields(h.sh("cat /var/log/tend-due 2>/dev/null; rm -f /var/log/tend-due")), " ")
}

// TestTriggerOnce: a service that tend starts or restarts itself has read the
// files, and gets no action for them. One that already ran gets it for a file
// that changed, and nothing when all is as the config says.
func TestTriggerOnce(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture("rm -f /var/log/tend-due", "rm -f /var/log/tend-due /etc/tend-due-*")
		step := func(what string, g *graph.Graph, plan, done string) {
			t.Helper()
			if got := summary(h.apply(g)); got != plan {
				t.Fatalf("%s: got %s", what, got)
			}
			want(t, what, did(h), done)
		}
		const files = "file.reloaded:create file.restarted:create "
		step("made", dueConfig(h, "1", "1", ""), files+"systemd_service.s:create", "start")
		h.sh("systemctl stop tend-due")
		step("stopped, and both files changed", dueConfig(h, "2", "2", ""), "file.reloaded:update file.restarted:update systemd_service.s:update", "start")
		step("removed", h.graph(""), "systemd_service.s:delete file.restarted:delete file.reloaded:delete", "")

		// Made by hand, as the config says it.
		h.fixture("printf %s\\\\n "+quote(strings.ReplaceAll(dueUnit, "\n    ", "\n")[4:])+" > /etc/systemd/system/tend-due.service; systemctl enable --now tend-due",
			"systemctl disable --now tend-due; rm -f /etc/systemd/system/tend-due.service; systemctl daemon-reload")
		h.sh("printf 1 > /etc/tend-due-reloaded; printf 1 > /etc/tend-due-restarted; chmod 644 /etc/tend-due-*; rm /var/log/tend-due")
		adopted := strings.ReplaceAll(files, "create", "create(adopt)")
		step("all as it was", dueConfig(h, "1", "1", ""), adopted+"systemd_service.s:create(adopt)", "")

		forget := removed("systemd_service.s", "forget") + removed("file.reloaded", "forget") + removed("file.restarted", "forget")
		step("forgotten", h.graph(forget), "systemd_service.s:forget file.restarted:forget file.reloaded:forget", "")
		step("one file changed", dueConfig(h, "2", "1", ""), adopted+"systemd_service.s:create(adopt)", "reload")
	})
}

// TestTriggerAfterAFailedApply: what fails between a file and the service that
// restarts for it leaves the restart due. The next plan says so, by its text and
// its exit code, and the next apply restarts the service, once.
func TestTriggerAfterAFailedApply(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture("rm -f /var/log/tend-due /run/tend-due-may", "rm -f /var/log/tend-due /run/tend-due-may")
		const between = `
exec "between" {
  command      = "test -e /run/tend-due-may"
  unless       = "test -e /run/tend-due-may"
  irreversible = true
}`
		h.apply(dueConfig(h, "1", "1", ""))
		want(t, "at first", did(h), "start")

		after := dueConfig(h, "2", "2", between)
		if _, _, err := h.tryApply(after); err == nil || !strings.Contains(err.Error(), "exec.between") {
			t.Fatalf("err = %v", err)
		}
		want(t, "after the failure", did(h), "")
		h.sh("touch /run/tend-due-may")

		p := h.plan(after)
		if got := summary(p); got != "exec.between:create systemd_service.s:trigger" || p.Done() || p.HasDrift() {
			t.Fatalf("got %s, drift %+v", got, p.Drift)
		}
		c := p.Changes[1]
		if len(c.Due) != 2 || c.TriggerAction != "restart" {
			t.Fatalf("due %v, %s", c.Due, c.TriggerAction)
		}

		if got := summary(h.apply(after)); got != "exec.between:create systemd_service.s:trigger" {
			t.Fatalf("got %s", got)
		}
		want(t, "at the next apply", did(h), "start")
		h.apply(after)
		want(t, "at the one after it", did(h), "")
	})
}

// TestTriggerDueInTheCLI: plan says what is due and exits 2 for it, in text and
// as JSON, and an apply of the saved plan runs it, once.
func TestTriggerDueInTheCLI(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.fixture("rm -f /tmp/tend-due-ran /tmp/tend-due-may", "rm -f /etc/tend-due-conf /tmp/tend-due-ran /tmp/tend-due-may")
		dir := t.TempDir()
		tend := func(content string, args ...string) (string, int) {
			t.Helper()
			src := `
file "conf" {
  path    = "/etc/tend-due-conf"
  content = "` + content + `"
}
exec "reader" {
  command      = "test -e /tmp/tend-due-may && echo ran >> /tmp/tend-due-ran"
  creates      = "/tmp/tend-due-ran"
  undo         = "rm -f /tmp/tend-due-ran"
  triggered_by = file.conf
}`
			if err := os.WriteFile(filepath.Join(dir, "main.hcl"), []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
			r := h.route()
			cmd := exec.Command(agentBinary, append(args, append([]string{"-c", dir}, r.flags...)...)...)
			cmd.Env = append(os.Environ(), r.env...)
			out, _ := cmd.CombinedOutput()
			return string(out), cmd.ProcessState.ExitCode()
		}
		step := func(content string, code int, text string, args ...string) string {
			t.Helper()
			out, got := tend(content, args...)
			if got != code || !strings.Contains(out, text) {
				t.Fatalf("tend %s: exit %d, want %d and %q: %s", strings.Join(args, " "), got, code, text, out)
			}
			return out
		}
		h.sh("touch /tmp/tend-due-may")
		step("1", 0, "", "apply", "-y")
		h.sh("rm /tmp/tend-due-may")
		step("2", 1, "exec.reader", "apply", "-y")
		h.sh("touch /tmp/tend-due-may")

		step("2", 2, "! exec.reader, triggered by file.conf (due since the apply of 20", "plan", "--detailed-exitcode")
		saved := filepath.Join(dir, "plan.json")
		out := step("2", 0, `"due":`, "plan", "--json")
		if err := os.WriteFile(saved, []byte(out), 0o600); err != nil {
			t.Fatal(err)
		}
		step("2", 0, "", "apply", "--plan", saved)
		want(t, "the exec ran", h.sh("cat /tmp/tend-due-ran"), "ran\nran\n")
		step("2", 0, "", "plan", "--detailed-exitcode")
		step("2", 4, "", "apply", "--plan", saved)
		want(t, "the exec ran", h.sh("cat /tmp/tend-due-ran"), "ran\nran\n")
	})
}

// TestTriggerOfAFirewallThatIsOn: a firewall that is on when tend comes to it
// loads its saved rules again for a file that changed in that apply, and is left
// alone when all is as the config says.
func TestTriggerOfAFirewallThatIsOn(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fwInstall(h)
		fwOff(h)
		const conf = "/etc/tend-fw-due"
		h.fixture("printf one > "+conf+"; chmod 644 "+conf, "rm -f "+conf)
		// A rule that is live and not saved goes with a reload.
		add, query := "firewall-cmd --add-port=9999/tcp", "firewall-cmd --query-port=9999/tcp"
		if h.family == "debian" {
			rule := " ufw-user-input -p tcp --dport 9999 -j ACCEPT"
			add, query = "iptables -I"+rule, "iptables -C"+rule
			h.fixture("ufw allow 22/tcp >/dev/null && ufw default deny incoming >/dev/null && ufw --force enable >/dev/null",
				"ufw disable >/dev/null; ufw delete allow 22/tcp >/dev/null; ufw default "+ufwIncomingWord(h)+" incoming >/dev/null")
		} else {
			r := "'" + rich("22", "tcp", "") + "'"
			h.fixture("firewall-offline-cmd --add-rich-rule="+r+" >/dev/null && systemctl enable --now firewalld",
				"systemctl disable --now firewalld; firewall-offline-cmd --remove-rich-rule="+r+" >/dev/null")
		}
		h.sh(add + " >/dev/null")
		cfg := func(content string) *graph.Graph {
			return h.graph(`
file "rules" {
  path    = "` + conf + `"
  content = "` + content + `"
}
firewall "fw" {
  triggered_by = [file.rules]
}`)
		}
		if got := summary(h.apply(cfg("one"))); got != "file.rules:create(adopt) firewall.fw:create" {
			t.Fatalf("got %s", got)
		}
		fwWantOn(h)
		if h.root(query).Run() != nil {
			t.Fatal("reloaded, though nothing changed")
		}
		h.apply(h.graph(removed("file.rules", "forget")))
		if got := summary(h.apply(cfg("two"))); got != "file.rules:create(adopt) firewall.fw:create" {
			t.Fatalf("got %s", got)
		}
		fwWantOn(h)
		if h.root(query).Run() == nil {
			t.Fatal("not reloaded")
		}
		if !fwLive(h, "22") {
			t.Fatal("the rule for ssh is not live")
		}
	})
}

// TestTriggerOfAnAdoptedSupervisorProgram: a program that already runs as the
// config says it is signaled when tend changes a file that it lists, keeps its
// process, and is left alone when nothing changes. One that tend starts is only
// started.
func TestTriggerOfAnAdoptedSupervisorProgram(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		const log, conf = "/tmp/tend-super-due-log", "/etc/tend-super-due.conf"
		main, path := supervisorFiles(h, "tend-super-due")
		ctl := "supervisorctl -c " + main + " "
		command := `sh -c 'trap "echo hup >> ` + log + `" HUP; echo start >> ` + log + `; while :; do sleep 0.2; done'`
		h.fixture("printf 1 > "+conf+"; chmod 644 "+conf+"; printf %s "+quote("[program:tend-super-due]\ncommand="+command+"\nautostart=true\n")+" > "+path+" && "+ctl+"update tend-super-due",
			"rm -f "+path+" "+conf+"; "+ctl+"update tend-super-due || true; rm -f "+log)
		cfg := func(content string) *graph.Graph {
			return h.graph(`
file "conf" {
  path    = "` + conf + `"
  content = "` + content + `"
}
supervisor_program "x" {
  name        = "tend-super-due"
  command     = "` + strings.ReplaceAll(command, `"`, `\"`) + `"
  signaled_by = file.conf
}`)
		}
		logged := func(want string) {
			t.Helper()
			for i := 0; !h.exists(log) && want != "" && i < 50; i++ {
				time.Sleep(100 * time.Millisecond)
			}
			time.Sleep(time.Second) // for one that comes too much
			if got := h.sh("cat " + log + " 2>/dev/null; rm -f " + log); got != want {
				t.Fatalf("logged %q, want %q", got, want)
			}
		}
		const adopted = "file.conf:create(adopt) supervisor_program.x:create(adopt)"
		logged("start\n")
		pid := h.runningPids("tend-super-due")[0]
		want(t, "plan", summary(h.apply(cfg("1"))), adopted)
		logged("")
		forget := removed("supervisor_program.x", "forget") + removed("file.conf", "forget")
		h.apply(h.graph(forget))
		want(t, "plan", summary(h.apply(cfg("2"))), adopted)
		logged("hup\n")
		want(t, "its process", h.runningPids("tend-super-due")[0], pid)

		h.apply(h.graph(removed("supervisor_program.x", "delete") + removed("file.conf", "delete")))
		want(t, "plan", summary(h.apply(cfg("3"))), "file.conf:create supervisor_program.x:create")
		logged("start\n")
	})
}
