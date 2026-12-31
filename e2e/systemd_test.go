package e2e

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// A small service, which restarts when a file in its restarted_by changes.
func serviceConfig(h *host, page string) *graph.Graph {
	return h.graph(`
directory "www" {
  path = "/srv/tend-www"
}

file "page" {
  path    = "${directory.www.path}/index.html"
  content = "` + page + `"
}

systemd_service "web" {
  name      = "tend-web"
  unit_file = <<-EOT
    [Unit]
    Description=tend test service

    [Service]
    ExecStart=/usr/bin/sleep infinity

    [Install]
    WantedBy=multi-user.target
  EOT
  restarted_by = file.page
}`)
}

func TestSystemdServiceLifecycle(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if got := summary(h.apply(serviceConfig(h, "one"))); got != "directory.www:create file.page:create systemd_service.web:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("systemctl is-enabled tend-web; systemctl is-active tend-web"); got != "enabled\nactive\n" {
			t.Fatalf("state: %q", got)
		}
		pid := h.sh("systemctl show -p MainPID --value tend-web")

		// A change to the page restarts the service.
		if got := summary(h.apply(serviceConfig(h, "two"))); got != "file.page:update systemd_service.web:trigger" {
			t.Fatalf("got %s", got)
		}
		if again := h.sh("systemctl show -p MainPID --value tend-web"); again == pid {
			t.Fatal("not restarted")
		}

		// Stopped by hand: reported, then started again.
		h.sh("systemctl stop tend-web")
		p := h.plan(serviceConfig(h, "two"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "running" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(serviceConfig(h, "two"))
		if got := h.sh("systemctl is-active tend-web"); got != "active\n" {
			t.Fatalf("not started: %q", got)
		}

		// Removed: stopped, disabled and deleted.
		h.apply(h.graph(""))
		if h.exists("/etc/systemd/system/tend-web.service") {
			t.Fatal("unit file left behind")
		}
		if got := strings.TrimSpace(h.sh("systemctl show -p LoadState --value tend-web")); got != "not-found" {
			t.Fatalf("unit still loaded: %q", got)
		}
	})
}

// Without unit_file, tend sets the state of someone else's unit: there is
// nothing to adopt, and removing it leaves the state, without a decision.
func TestSystemdServiceState(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.unit("/etc/systemd/system/tend-fixture.service", "infinity")
		h.sh("systemctl enable --now tend-fixture 2>/dev/null")
		g := h.graph(`
systemd_service "fixture" {
  name    = "tend-fixture"
  enabled = false
  running = false
}`)
		if got := summary(h.apply(g)); got != "systemd_service.fixture:create" {
			t.Fatalf("got %s", got)
		}
		state := func() string {
			return h.sh("systemctl is-enabled tend-fixture; systemctl is-active tend-fixture || true")
		}
		if got := state(); got != "disabled\ninactive\n" {
			t.Fatalf("state: %q", got)
		}
		if got := summary(h.apply(h.graph(""))); got != "systemd_service.fixture:delete" {
			t.Fatalf("got %s", got)
		}
		if got := state(); got != "disabled\ninactive\n" || !h.exists("/etc/systemd/system/tend-fixture.service") {
			t.Fatalf("after removal: %q", got)
		}
	})
}

// unit is a fixture: a service made by hand, which sleeps for the given time.
func (h *host) unit(path, sleep string) {
	h.t.Helper()
	name := path[strings.LastIndex(path, "/")+1:]
	h.fixture(`printf '[Service]\nExecStart=/usr/bin/sleep `+sleep+`\n[Install]\nWantedBy=multi-user.target\n' > `+path+` && systemctl daemon-reload`,
		"systemctl disable --now "+name+" 2>/dev/null; rm -f "+path+" /etc/systemd/system/"+name+"; systemctl daemon-reload")
}

// sleepService is a systemd_service.s with a unit file that sleeps for the
// given time, or without unit_file for "".
func sleepService(h *host, name, sleep string) *graph.Graph {
	src := "systemd_service \"s\" {\n  name = \"" + name + "\"\n"
	if sleep != "" {
		src += "  unit_file = <<-EOT\n    [Service]\n    ExecStart=/usr/bin/sleep " + sleep + "\n    [Install]\n    WantedBy=multi-user.target\n  EOT\n"
	} else {
		src += "  running = true\n"
	}
	return h.graph(src + "}\n")
}

// sleeping is what the service's process sleeps for, "" when it does not run.
func sleeping(h *host, name string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("pid=$(systemctl show -p MainPID --value " + name + "); [ \"$pid\" = 0 ] || tr '\\0' ' ' < /proc/$pid/cmdline | cut -d' ' -f2"))
}

func TestSystemdServiceAdopted(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const file = "/etc/systemd/system/tend-theirs.service"
		h.unit(file, "10001")
		h.sh("systemctl enable --now tend-theirs 2>/dev/null")
		g := sleepService(h, "tend-theirs", "10002")
		if got := summary(h.apply(g)); got != "systemd_service.s:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		// It runs from the new file.
		if got := sleeping(h, "tend-theirs"); got != "10002" {
			t.Fatalf("sleeps for %q", got)
		}

		h.undecided(h.graph(""), "systemd_service.s")
		if got := summary(h.apply(h.graph(removed("systemd_service.s", "forget")))); got != "systemd_service.s:forget" {
			t.Fatalf("got %s", got)
		}
		if got := sleeping(h, "tend-theirs"); got != "10002" || !h.exists(file) {
			t.Fatalf("forgotten: sleeps for %q", got)
		}

		if got := summary(h.apply(g)); got != "systemd_service.s:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(removed("systemd_service.s", "delete")))); got != "systemd_service.s:delete" {
			t.Fatalf("got %s", got)
		}
		if got := strings.TrimSpace(h.sh("systemctl show -p LoadState --value tend-theirs")); got != "not-found" || h.exists(file) {
			t.Fatalf("left: %s", got)
		}
	})
}

// A unit file whose unit_file left the config stays while the resource does,
// and goes with it. A unit that the file hid, such as a package's, then
// keeps the state.
func TestSystemdUnitFileDropped(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		drop := func(name string) {
			t.Helper()
			file := "/etc/systemd/system/" + name + ".service"
			if got := summary(h.apply(sleepService(h, name, ""))); got != "" {
				t.Fatalf("dropped: %s", got)
			}
			if !h.exists(file) || sleeping(h, name) != "10002" {
				t.Fatalf("dropped: sleeps for %q", sleeping(h, name))
			}
			if got := summary(h.apply(h.graph(""))); got != "systemd_service.s:delete" {
				t.Fatalf("got %s", got)
			}
			if h.exists(file) {
				t.Fatal("unit file left behind")
			}
		}

		h.apply(sleepService(h, "tend-dropped", "10002"))
		drop("tend-dropped")
		if got := strings.TrimSpace(h.sh("systemctl show -p LoadState --value tend-dropped")); got != "not-found" {
			t.Fatalf("still loaded: %q", got)
		}

		h.unit("/usr/lib/systemd/system/tend-packaged.service", "10001")
		if got := summary(h.apply(sleepService(h, "tend-packaged", "10002"))); got != "systemd_service.s:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		drop("tend-packaged")
		if got := h.sh("systemctl is-enabled tend-packaged; systemctl is-active tend-packaged"); got != "enabled\nactive\n" || sleeping(h, "tend-packaged") != "10001" {
			t.Fatalf("the package's unit: %q, sleeps for %q", got, sleeping(h, "tend-packaged"))
		}
	})
}

// A unit whose unit_file left the config is still one that tend made: the plan
// says that it is deleted, and prevent_destroy refuses that, also for another
// name.
func TestSystemdUnitFileDroppedIsTends(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const file = "/etc/systemd/system/tend-kept.service"
		h.fixture("true", "systemctl disable --now tend-kept 2>/dev/null; rm -f "+file+"; systemctl daemon-reload")
		h.unit("/usr/lib/systemd/system/tend-other.service", "10003")
		service := func(name, lifecycle string) *graph.Graph {
			return h.graph("systemd_service \"s\" {\n  name = \"" + name + "\"\n  running = true\n  lifecycle {\n    " + lifecycle + "\n  }\n}\n")
		}
		runs := func(want string) {
			t.Helper()
			if got := sleeping(h, "tend-kept"); got != want || !h.exists(file) {
				t.Fatalf("sleeps for %q, file there: %v", got, h.exists(file))
			}
		}
		h.apply(sleepService(h, "tend-kept", "10001"))
		h.apply(service("tend-kept", "prevent_destroy = true"))
		h.refused(h.graph(""), "systemd_service.s: removed from config, but it has prevent_destroy")
		h.refused(service("tend-other", "prevent_destroy = true"), "systemd_service.s: replacing tend-kept.service needs deleting it, and it has prevent_destroy")
		runs("10001")

		h.apply(service("tend-kept", ""))
		if p := h.apply(service("tend-other", "")); stays(t, p, "systemd_service.s") || h.exists(file) {
			t.Errorf("replaced: %+v, file there: %v", p.Changes, h.exists(file))
		}
		// It was there before tend.
		if p := h.apply(h.graph("")); !stays(t, p, "systemd_service.s") || sleeping(h, "tend-other") != "10003" {
			t.Errorf("a unit that was there: %+v, sleeps for %q", p.Changes, sleeping(h, "tend-other"))
		}

		h.apply(sleepService(h, "tend-kept", "10001"))
		h.apply(service("tend-kept", "on_remove = \"forget\""))
		if got := summary(h.apply(h.graph(""))); got != "systemd_service.s:forget" {
			t.Fatalf("got %s", got)
		}
		runs("10001")
	})
}

// A unit whose unit_file left the config and is back is tend's own, not one that
// was there: removing it needs no decision.
func TestSystemdUnitFileBack(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const file = "/etc/systemd/system/tend-back.service"
		h.fixture("true", "systemctl disable --now tend-back 2>/dev/null; rm -f "+file+"; systemctl daemon-reload")
		for _, again := range []struct{ sleep, plan string }{{"10001", ""}, {"10002", "systemd_service.s:update"}} {
			h.apply(sleepService(h, "tend-back", "10001"))
			h.apply(sleepService(h, "tend-back", ""))
			if got := summary(h.apply(sleepService(h, "tend-back", again.sleep))); got != again.plan {
				t.Errorf("got %q, want %q", got, again.plan)
			}
			if got := sleeping(h, "tend-back"); got != again.sleep {
				t.Errorf("sleeps for %q, want %q", got, again.sleep)
			}
			if got := summary(h.apply(h.graph(""))); got != "systemd_service.s:delete" || h.exists(file) {
				t.Fatalf("got %s, file there: %v", got, h.exists(file))
			}
		}
	})
}

// A unit file that went from unit_file to a file resource is that resource's:
// when both leave the config and the file is forgotten, the unit runs on.
func TestSystemdUnitFileForgotten(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const file = "/etc/systemd/system/tend-handed.service"
		h.fixture("true", "systemctl disable --now tend-handed; rm -f "+file+"; systemctl daemon-reload")
		h.apply(sleepService(h, "tend-handed", "10001"))
		g := h.graph(`
systemd_service "s" {
  name    = "tend-handed"
  running = true
}

file "unit" {
  path    = "` + file + `"
  content = "[Service]\nExecStart=/usr/bin/sleep 10001\n[Install]\nWantedBy=multi-user.target\n"
}`)
		if got := summary(h.apply(g)); got != "file.unit:create" {
			t.Fatalf("got %s", got)
		}
		if got := attrSorted(summary(h.apply(h.graph(removed("file.unit", "forget"))))); got != "file.unit:forget systemd_service.s:delete" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("systemctl is-enabled tend-handed"); got != "enabled\n" || !h.exists(file) || sleeping(h, "tend-handed") != "10001" {
			t.Fatalf("state: %q, file there: %v, sleeps for %q", got, h.exists(file), sleeping(h, "tend-handed"))
		}
	})
}

// A unit file that went from a file resource to unit_file is tend's own, whether
// the service was in the config before, up or down, or not: removing it stops
// the unit and deletes the file without a decision.
func TestSystemdUnitFileFromAFile(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "/etc/systemd/system/tend-inlined.service"
		h.fixture("true", "systemctl disable --now tend-inlined; rm -f "+path+"; systemctl daemon-reload")
		unit := func(sleep string) string {
			return `[Service]\nExecStart=/usr/bin/sleep ` + sleep + `\n[Install]\nWantedBy=multi-user.target\n`
		}
		service := func(running, sleep string) string {
			src := `
systemd_service "s" {
  name    = "tend-inlined"
  enabled = false
  running = ` + running + `
`
			if sleep != "" {
				src += `  unit_file = "` + unit(sleep) + "\"\n"
			}
			return src + "}\n"
		}
		file := `
file "unit" {
  path    = "` + path + `"
  content = "` + unit("10001") + `"
}`
		reload := func(src string) string {
			return file + strings.Replace(src, "\n}", "\n  depends_on = [exec.reload]\n}", 1) + `
exec "reload" {
  command      = "systemctl daemon-reload"
  unless       = "systemctl cat tend-inlined"
  irreversible = true
  depends_on   = [file.unit]
}`
		}
		for _, tc := range []struct{ name, before, running, sleep string }{
			{"new", file, "true", "10001"},
			{"new, another text", file, "true", "10002"},
			{"up", reload(service("true", "")), "true", "10001"},
			{"up, another text", reload(service("true", "")), "true", "10002"},
			{"down", reload(service("false", "")), "false", "10001"},
			{"down, another text", reload(service("false", "")), "false", "10002"},
		} {
			h.apply(h.graph(tc.before))
			p := h.apply(h.graph(service(tc.running, tc.sleep)))
			if got := summary(p); strings.Contains(got, "adopt") {
				t.Fatalf("%s: got %s", tc.name, got)
			}
			want := ""
			if tc.running == "true" {
				want = tc.sleep
			}
			if got := sleeping(h, "tend-inlined"); got != want || !h.exists(path) {
				t.Fatalf("%s: sleeps for %q", tc.name, got)
			}
			if got := summary(h.apply(h.graph(""))); got != "systemd_service.s:delete" {
				t.Fatalf("%s: got %s", tc.name, got)
			}
			if got := strings.TrimSpace(h.sh("systemctl show -p LoadState --value tend-inlined")); got != "not-found" || h.exists(path) {
				t.Fatalf("%s: left: %s", tc.name, got)
			}
		}

		// The unit was there before the file, a package's or an instance of
		// one's template: what becomes of it needs a decision.
		for _, tc := range []struct{ name, packaged string }{
			{"tend-hidden.service", "tend-hidden.service"},
			{"tend-hidden@a.service", "tend-hidden@.service"},
		} {
			h.unit("/usr/lib/systemd/system/"+tc.packaged, "10001")
			h.apply(h.graph(`
file "unit" {
  path    = "/etc/systemd/system/` + tc.name + `"
  content = "` + unit("10002") + `"
}`))
			if got := summary(h.apply(sleepService(h, tc.name, "10002"))); got != "file.unit:delete systemd_service.s:create(adopt)" {
				t.Fatalf("%s: got %s", tc.name, got)
			}
			h.undecided(h.graph(""), "systemd_service.s")
			h.apply(h.graph(removed("systemd_service.s", "delete")))
			if h.exists("/etc/systemd/system/"+tc.name) || !h.exists("/usr/lib/systemd/system/"+tc.packaged) {
				t.Fatalf("%s: the wrong file went", tc.name)
			}
		}

		// So was one that systemd makes from an init script, until a unit file
		// has its name.
		if !h.exists("/usr/lib/systemd/system-generators/systemd-sysv-generator") {
			return
		}
		script := "/etc/init.d/tend-script"
		if h.family == "rhel" {
			script = "/etc/rc.d/init.d/tend-script"
		}
		h.fixture(`printf '#!/bin/sh\n### BEGIN INIT INFO\n# Provides: tend-script\n# Required-Start: $remote_fs\n# Required-Stop: $remote_fs\n# Default-Start: 2 3 4 5\n# Default-Stop: 0 1 6\n# Short-Description: tend\n### END INIT INFO\n' > `+script+` && chmod 755 `+script+` && systemctl daemon-reload && systemctl start tend-script`,
			"systemctl stop tend-script; rm -f "+script+" /etc/systemd/system/tend-script.service; systemctl daemon-reload")
		h.apply(h.graph(`
file "unit" {
  path    = "/etc/systemd/system/tend-script.service"
  content = "` + unit("10002") + `"
}
exec "reload" {
  command      = "systemctl daemon-reload"
  unless       = "! test -e /run/systemd/generator.late/tend-script.service"
  irreversible = true
  depends_on   = [file.unit]
}`))
		if got := summary(h.apply(h.graph(`
systemd_service "s" {
  name      = "tend-script"
  enabled   = false
  unit_file = "` + unit("10002") + `"
}`))); !strings.Contains(got, "systemd_service.s:create(adopt)") {
			t.Fatalf("got %s", got)
		}
		h.undecided(h.graph(""), "systemd_service.s")
		h.apply(h.graph(removed("systemd_service.s", "delete")))
		if h.exists("/etc/systemd/system/tend-script.service") || !h.exists(script) {
			t.Fatal("the wrong file went")
		}
	})
}

// A unit file that goes from unit_file to a file resource stays tend's own, also when
// the service was stopped or disabled or crashed since, which changes nothing about
// the file: removing it needs no decision. One that someone changed is adopted.
func TestSystemdUnitFileToAFile(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "/etc/systemd/system/tend-outlined.service"
		// The unit can run without its file by now. Then systemd 255 refuses "disable --now",
		// and 239 a stop before it has reloaded.
		const clean = "systemctl daemon-reload; systemctl stop tend-outlined 2>/dev/null; systemctl disable tend-outlined 2>/dev/null; rm -f " + path + " /etc/systemd/system/multi-user.target.wants/tend-outlined.service; systemctl daemon-reload; systemctl reset-failed tend-outlined 2>/dev/null; ! systemctl is-active tend-outlined"
		h.fixture("true", clean)
		file := `
file "unit" {
  path    = "` + path + `"
  content = "[Service]\nExecStart=/usr/bin/sleep 10001\n[Install]\nWantedBy=multi-user.target\n"
}
`
		service := `
systemd_service "s" {
  name    = "tend-outlined"
  running = true
}
`
		for _, tc := range []struct{ name, byHand string }{
			{"as it was", "true"},
			{"stopped", "systemctl stop tend-outlined"},
			{"disabled", "systemctl disable tend-outlined 2>/dev/null"},
			{"crashed", "systemctl kill -s KILL tend-outlined; for i in $(seq 50); do ! systemctl is-failed -q tend-outlined || exit 0; sleep 0.1; done; exit 1"},
		} {
			for _, to := range []struct{ name, after, left string }{
				{"the service stays", file + service, "file.unit:delete systemd_service.s:delete"},
				{"the service leaves", file, "file.unit:delete"},
			} {
				h.apply(sleepService(h, "tend-outlined", "10001"))
				h.sh(tc.byHand)
				if got := summary(h.apply(h.graph(to.after))); !strings.Contains(got, "file.unit:create") || strings.Contains(got, "adopt") {
					t.Errorf("%s, %s: got %s", tc.name, to.name, got)
				}
				p := h.plan(h.graph(""))
				if got := attrSorted(summary(p)); got != to.left || len(p.Problems) > 0 {
					t.Errorf("%s, %s: removed: got %s, problems %+v", tc.name, to.name, got, p.Problems)
					h.apply(h.graph(removed("file.unit", "delete")))
				} else {
					h.apply(h.graph(""))
				}
				if h.exists(path) {
					t.Errorf("%s, %s: unit file left behind", tc.name, to.name)
				}
				h.sh(clean)
			}
		}

		h.apply(sleepService(h, "tend-outlined", "10001"))
		h.sh("systemctl stop tend-outlined; sed -i s/10001/10002/ " + path)
		if got := summary(h.apply(h.graph(file + service))); !strings.Contains(got, "file.unit:create(adopt)") {
			t.Fatalf("changed by hand: got %s", got)
		}
		h.undecided(h.graph(""), "file.unit")
		h.apply(h.graph(removed("file.unit", "delete")))
		if h.exists(path) {
			t.Fatal("changed by hand: unit file left behind")
		}
	})
}

// A unit file goes from a file resource to unit_file, and the apply fails in
// between: tend still knows that it made the file. Whether the service was in the
// config before or not, and also when it is the service that does not start, it
// becomes tend's own once an apply works, and goes without a decision. When the
// apply fails after the service, the file is the service's already.
func TestSystemdUnitFileFromAFileAfterAFailure(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "/etc/systemd/system/tend-between.service"
		dir := h.scratch("between")
		h.fixture("true", "systemctl disable --now tend-between; rm -f "+path+"; systemctl daemon-reload")
		unit := func(start string) string {
			return `"[Service]\nType=exec\nExecStart=` + start + `\n[Install]\nWantedBy=multi-user.target\n"`
		}
		const same, other = "/usr/bin/sleep 10001", "/usr/bin/sleep 10002"
		file := `
file "unit" {
  path    = "` + path + `"
  content = ` + unit(same) + `
}

exec "reload" {
  command      = "systemctl daemon-reload"
  unless       = "systemctl cat tend-between"
  irreversible = true
  depends_on   = [file.unit]
}
`
		service := `
systemd_service "s" {
  name       = "tend-between"
  running    = true
  depends_on = [exec.reload]
}
`
		// prepare fails until the file ready is there.
		prepare := func(after string) string {
			return `
exec "prepare" {
  command      = "test -e ` + dir + `/ready"
  unless       = "test -e ` + dir + `/ready"
  irreversible = true
  depends_on   = [` + after + `]
}
`
		}
		withText := func(start, after string) string {
			return `
systemd_service "s" {
  name       = "tend-between"
  unit_file  = ` + unit(start) + `
  depends_on = [` + after + `]
}
`
		}
		moved := func(start string) string { return prepare("") + withText(start, "exec.prepare") }
		for _, tc := range []struct {
			name, before, start string
			broken              string // what the service has first, which does not start
		}{
			{name: "the same text", before: file + service, start: same},
			{name: "another text", before: file + service, start: other},
			{name: "a text that does not start", before: file + service, start: other, broken: "/usr/bin/tend-missing"},
			{name: "a new service", before: file, start: same},
			{name: "a new service that does not start", before: file, start: other, broken: "/usr/bin/tend-missing"},
		} {
			h.sh("rm -f " + dir + "/ready")
			h.apply(h.graph(tc.before))
			for range 2 {
				h.fails(h.graph(moved(tc.start)), "exec.prepare")
			}
			// The service that was in the config runs on from the file.
			if there := tc.before != file; h.exists(path) != there || there && sleeping(h, "tend-between") != "10001" {
				t.Fatalf("%s: after the failure, the file is there: %v, sleeps for %q", tc.name, h.exists(path), sleeping(h, "tend-between"))
			}
			h.sh("touch " + dir + "/ready")
			if tc.broken != "" {
				h.fails(h.graph(moved(tc.broken)), "systemd_service.s")
			}
			if got := summary(h.apply(h.graph(moved(tc.start)))); strings.Contains(got, "adopt") {
				t.Fatalf("%s: got %s", tc.name, got)
			}
			if got := "/usr/bin/sleep " + sleeping(h, "tend-between"); got != tc.start {
				t.Fatalf("%s: runs %s", tc.name, got)
			}
			h.apply(h.graph("")) // no decision
			if got := strings.TrimSpace(h.sh("systemctl show -p LoadState --value tend-between")); got != "not-found" || h.exists(path) {
				t.Fatalf("%s: left: %s", tc.name, got)
			}
		}

		// Back to the old config after the failure: only the command that had left
		// it is new. The file is still the file resource's, also when the service had
		// made it before that.
		h.sh("rm -f " + dir + "/ready")
		for _, first := range []string{withText(same, ""), file + service} {
			h.apply(h.graph("")) // no decision
			h.apply(h.graph(first))
			h.apply(h.graph(file + service))
			h.fails(h.graph(moved(other)), "exec.prepare")
			if got := summary(h.apply(h.graph(file + service))); got != "exec.reload:create" {
				t.Fatalf("the old config, after %q: %s", first, got)
			}
		}

		// A failure after the service leaves no removal of the file pending, which
		// would delete it once the service no longer has the text.
		h.fails(h.graph(withText(other, "")+prepare("systemd_service.s")), "exec.prepare")
		if got := summary(h.apply(h.graph(`systemd_service "s" {
  name    = "tend-between"
  running = true
}`))); got != "" || !h.exists(path) || sleeping(h, "tend-between") != "10002" {
			t.Fatalf("without the text: %s, sleeps for %q", got, sleeping(h, "tend-between"))
		}
	})
}

// A unit file that does not start is taken back: a new unit leaves nothing
// behind, so the next apply makes it as tend's own, and one that was there
// runs on from its own file, also when it is tend's or a package's.
func TestSystemdServiceFailedStart(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		fails := func(name string) *graph.Graph {
			return h.graph(`
systemd_service "s" {
  name      = "` + name + `"
  unit_file = <<-EOT
    [Service]
    Type=oneshot
    ExecStart=/usr/bin/env false
    [Install]
    WantedBy=multi-user.target
  EOT
}`)
		}
		fail := func(name string) {
			t.Helper()
			if err := mountApplyErr(h, fails(name)); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("apply: %v", err)
			}
		}
		runs := func(name, sleep string) {
			t.Helper()
			if got := sleeping(h, name); got != sleep {
				t.Fatalf("sleeps for %q, want %q", got, sleep)
			}
			if got := h.sh("systemctl is-enabled " + name); got != "enabled\n" {
				t.Fatalf("state: %q", got)
			}
		}

		kept := func() string { return h.sh("ls /var/lib/tend/data 2>/dev/null | grep ^systemd_service- || true") }
		before := kept()
		fail("tend-fails")
		if got := h.sh("ls -A /etc/systemd/system /etc/systemd/system/multi-user.target.wants | grep tend-fails || true; systemctl show -p LoadState --value tend-fails"); got != "not-found\n" {
			t.Fatalf("left: %s", got)
		}
		if got := kept(); got != before {
			t.Errorf("left in the data directory: %q, before %q", got, before)
		}
		if got := summary(h.apply(sleepService(h, "tend-fails", "10001"))); got != "systemd_service.s:create" {
			t.Fatalf("got %s", got)
		}
		// An update. The host is as the last apply left it: no drift.
		fail("tend-fails")
		runs("tend-fails", "10001")
		if p := h.plan(fails("tend-fails")); p.HasDrift() || summary(p) != "systemd_service.s:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		// The file still has tend's mark: it goes, also without unit_file.
		h.apply(sleepService(h, "tend-fails", ""))
		h.apply(h.graph(""))
		if h.exists("/etc/systemd/system/tend-fails.service") {
			t.Fatal("unit file left behind")
		}

		// Adopted ones: a unit file, and a package's unit without one.
		for path, name := range map[string]string{
			"/etc/systemd/system/tend-fails-etc.service":     "tend-fails-etc",
			"/usr/lib/systemd/system/tend-fails-pkg.service": "tend-fails-pkg",
		} {
			h.unit(path, "10001")
			h.sh("systemctl enable --now " + name + " 2>/dev/null")
			before := h.sh("stat -c '%a %U %G' " + path + "; cat " + path)
			fail(name)
			runs(name, "10001")
			if got := h.sh("stat -c '%a %U %G' " + path + "; cat " + path); got != before {
				t.Fatalf("%s: %s, want %s", path, got, before)
			}
			if path != "/etc/systemd/system/"+name+".service" && h.exists("/etc/systemd/system/"+name+".service") {
				t.Fatalf("%s: unit file left behind", name)
			}
		}
	})
}

// A unit file deleted by hand: the plan can read the unit, also where SELinux
// denies it until systemd reads its files again, the apply runs it from the
// file again, and removal stops and disables it without the file.
func TestSystemdUnitFileDeletedByHand(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const file = "/etc/systemd/system/tend-gone.service"
		g := sleepService(h, "tend-gone", "10001")
		for _, reload := range []string{"", "; systemctl daemon-reload"} {
			h.apply(g)
			h.sh("rm " + file + reload)
			if p := h.plan(g); !p.HasDrift() {
				t.Fatalf("no drift: %s", summary(p))
			}
			h.apply(g)
			if got := sleeping(h, "tend-gone"); got != "10001" || !h.exists(file) {
				t.Fatalf("sleeps for %q", got)
			}

			h.sh("rm " + file + reload)
			h.apply(h.graph(""))
			if got := h.sh("pgrep -f 'sleep 1000[1]' || true; ls -A /etc/systemd/system /etc/systemd/system/multi-user.target.wants | grep tend-gone || true"); got != "" {
				t.Fatalf("left: %s", got)
			}
		}
	})
}

// A unit that systemd does not stop keeps its file, and the removal fails.
func TestSystemdServiceNotStopped(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const file = "/etc/systemd/system/tend-stays.service"
		h.apply(h.graph(`
systemd_service "s" {
  name      = "tend-stays"
  unit_file = <<-EOT
    [Unit]
    RefuseManualStop=yes
    [Service]
    ExecStart=/usr/bin/sleep 10001
    [Install]
    WantedBy=multi-user.target
  EOT
}`))
		if err := mountApplyErr(h, h.graph("")); err == nil || !strings.Contains(err.Error(), "tend-stays") {
			t.Fatalf("apply: %v", err)
		}
		if !h.exists(file) || sleeping(h, "tend-stays") != "10001" {
			t.Fatal("the unit file is gone, or the service")
		}
		h.apply(sleepService(h, "tend-stays", "10001"))
		h.apply(h.graph(""))
		if h.exists(file) {
			t.Fatal("unit file left behind")
		}
	})
}

// A setting that gets a unit_file takes over the unit that is there: it is
// adopted then. Without unit_file again, it is a setting, whose removal takes
// tend's file and leaves the package's unit.
func TestSystemdSettingGetsUnitFile(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const file = "/etc/systemd/system/tend-both.service"
		h.unit("/usr/lib/systemd/system/tend-both.service", "10001")
		if got := summary(h.apply(sleepService(h, "tend-both", ""))); got != "systemd_service.s:create" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(sleepService(h, "tend-both", "10002"))); got != "systemd_service.s:update(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := sleeping(h, "tend-both"); got != "10002" {
			t.Fatalf("sleeps for %q", got)
		}
		h.undecided(h.graph(""), "systemd_service.s")
		// Also after it was taken out: the package's unit is still under it.
		h.apply(sleepService(h, "tend-both", ""))
		h.apply(sleepService(h, "tend-both", "10002"))
		h.undecided(h.graph(""), "systemd_service.s")
		h.apply(sleepService(h, "tend-both", ""))
		if got := summary(h.apply(h.graph(""))); got != "systemd_service.s:delete" {
			t.Fatalf("got %s", got)
		}
		if got := sleeping(h, "tend-both"); got != "10001" || h.exists(file) {
			t.Fatalf("sleeps for %q", got)
		}
	})
}

// A timer is a systemd_service named <name>.timer; the service it starts is
// one that neither runs nor starts at boot by itself.
func TestSystemdTimer(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture("true", "rm -f /run/tend-timer-fired")
		cfg := func(delay string) *graph.Graph {
			return h.graph(`
systemd_service "job" {
  name      = "tend-job"
  enabled   = false
  running   = false
  unit_file = <<-EOT
    [Service]
    Type=oneshot
    ExecStart=/usr/bin/touch /run/tend-timer-fired
  EOT
}

systemd_service "timer" {
  name       = "tend-job.timer"
  unit_file  = <<-EOT
    [Timer]
    OnActiveSec=` + delay + `

    [Install]
    WantedBy=timers.target
  EOT
  depends_on = [systemd_service.job]
}`)
		}
		if got := summary(h.apply(cfg("2s"))); got != "systemd_service.job:create systemd_service.timer:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("systemctl is-enabled tend-job.timer; systemctl is-active tend-job.timer"); got != "enabled\nactive\n" {
			t.Fatalf("timer: %q", got)
		}
		for i := 0; !h.exists("/run/tend-timer-fired"); i++ {
			if i == 30 {
				t.Fatal("the timer did not start the job")
			}
			time.Sleep(time.Second)
		}
		// The job ran and ended: nothing changed outside tend.
		if p := h.plan(cfg("2s")); !p.Empty() || p.HasDrift() {
			t.Fatalf("after the job ran: %+v", p)
		}

		// Stopped by hand: drift, started again.
		h.sh("systemctl stop tend-job.timer")
		if p := h.plan(cfg("2s")); len(p.Drift) != 1 || p.Drift[0].Address != "systemd_service.timer" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg("2s"))
		if got := summary(h.apply(cfg("1h"))); got != "systemd_service.timer:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("systemctl show -p TimersMonotonic --value tend-job.timer"); !strings.Contains(got, "1h") {
			t.Fatalf("new timer not loaded: %q", got)
		}

		h.apply(h.graph(""))
		for _, unit := range []string{"tend-job.timer", "tend-job.service"} {
			if got := strings.TrimSpace(h.sh("systemctl show -p LoadState --value " + unit)); got != "not-found" {
				t.Fatalf("%s still loaded: %q", unit, got)
			}
		}
	})
}

// TestSystemdDropIn: a service that tend starts or restarts runs with the
// drop-ins on disk, also with those whose directories the same apply made: systemd
// 249 to 256 says that it needs no daemon-reload for them. When no drop-in
// changed, tend runs none.
func TestSystemdDropIn(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const prefix, own, template = "tend-conf-.service.d", "tend-conf-d@a.service.d", "tend-conf-d@.service.d"
		// An instance of a package's template, and a service that nothing manages.
		const unit, other = "tend-conf-d@a.service", "tend-reloaded.service"
		h.unit("/usr/lib/systemd/system/tend-conf-d@.service", "infinity")
		h.unit("/etc/systemd/system/"+other, "infinity")
		h.sh("systemctl start " + other)
		// Enabled by hand: when tend enables a unit, systemctl runs a daemon-reload.
		h.fixture("systemctl enable "+unit+" 2>/dev/null", "systemctl disable --now "+unit+" 2>/dev/null")

		// step applies the service with a drop-in in each directory, and
		// checks that its process has the variables that they set, and no others.
		step := func(conf, changes string, dirs ...string) {
			t.Helper()
			src, sources, want := "", "file.conf", ""
			for _, dir := range dirs {
				n := map[string]string{prefix: "0", own: "1", template: "2"}[dir]
				src += `
directory "d` + n + `" {
  path = "/etc/systemd/system/` + dir + `"
}

file "f` + n + `" {
  path    = "${directory.d` + n + `.path}/tend` + n + `.conf"
  content = "[Service]\nEnvironment=TEND` + n + `=yes\n"
}
`
				sources += ", file.f" + n
				want += "TEND" + n + "=yes\n"
			}
			g := h.graph(src + `
file "conf" {
  path    = "/etc/tend-conf-d.conf"
  content = "` + conf + `"
}

systemd_service "s" {
  name         = "` + unit + `"
  running      = true
  restarted_by = [` + sources + `]
}`)
			if got := attrSorted(summary(h.apply(g))); got != changes {
				t.Fatalf("got %s, want %s", got, changes)
			}
			if got := h.sh("tr '\\0' '\\n' < /proc/$(systemctl show -p MainPID --value " + unit + ")/environ | grep ^TEND | sort"); got != want {
				t.Fatalf("after %q the service has %q, want %q", changes, got, want)
			}
		}

		// The service is down: tend starts it. Then it runs: tend restarts it.
		step("1", "directory.d0:create file.conf:create file.f0:create systemd_service.s:create", prefix)
		step("1", "directory.d1:create file.f1:create systemd_service.s:trigger", prefix, own)
		step("1", "directory.d2:create file.f2:create systemd_service.s:trigger", prefix, own, template)
		// One that leaves the config, with its directory, leaves the service too.
		step("1", "directory.d1:delete file.f1:delete systemd_service.s:trigger", prefix, template)

		// systemd says of another service that it needs a daemon-reload until
		// somebody runs one.
		h.sh("echo '# changed' >> /etc/systemd/system/" + other)
		needs := func() string { return h.sh("systemctl show -p NeedDaemonReload --value " + other) }
		if got := needs(); got != "yes\n" {
			t.Fatalf("needs a daemon-reload: %q", got)
		}
		step("2", "file.conf:update systemd_service.s:trigger", prefix, template)
		step("2", "", prefix, template)
		if got := needs(); got != "yes\n" {
			t.Fatal("tend ran daemon-reload though no drop-in changed")
		}
	})
}

// lingering makes a user whose service manager runs without a login. logind
// keeps a deleted user for some seconds after their last session, and starts no
// manager for a new one with the same uid in that time.
func (h *host) lingering(name string) {
	h.t.Helper()
	h.user(name)
	h.fixture(`uid=$(id -u `+name+`)
for i in $(seq 30); do test -e /run/systemd/users/$uid || break; sleep 1; done
loginctl enable-linger `+name+`
for i in $(seq 30); do test -S /run/user/$uid/systemd/private && exit; sleep 1; done
echo "no service manager of `+name+` after 30 s" >&2; exit 1`,
		"loginctl disable-linger "+name+"; loginctl terminate-user "+name+" 2>/dev/null; sleep 1")
}

// A unit in a user's service manager: the user lingers, so their manager runs
// without a login.
func TestUserService(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.lingering("tend-linger")
		h.as("tend-linger", `mkdir -p ~/.config/systemd/user && printf "[Service]\nExecStart=/usr/bin/sleep infinity\n[Install]\nWantedBy=default.target\n" > ~/.config/systemd/user/tend-user.service`)
		userctl := func() string {
			return h.as("tend-linger", "export XDG_RUNTIME_DIR=/run/user/$(id -u); systemctl --user daemon-reload; systemctl --user is-enabled tend-user; systemctl --user is-active tend-user || true")
		}
		if got := userctl(); got != "disabled\ninactive\n" {
			t.Fatalf("before: %q", got)
		}
		g := h.graph(`
systemd_service "mine" {
  name    = "tend-user"
  running = true
  user    = "tend-linger"
}`)
		if got := summary(h.apply(g)); got != "systemd_service.mine:create" {
			t.Fatalf("got %s", got)
		}
		if got := userctl(); got != "enabled\nactive\n" {
			t.Fatalf("after apply: %q", got)
		}

		// A trigger restarts it from its file as it is by then.
		triggered := func(content string) *graph.Graph {
			return h.graph(`
file "conf" {
  path    = "/etc/tend-user.conf"
  content = "` + content + `"
}

systemd_service "mine" {
  name         = "tend-user"
  running      = true
  user         = "tend-linger"
  restarted_by = file.conf
}`)
		}
		h.apply(triggered("1"))
		h.as("tend-linger", "sed -i s/infinity/10007/ ~/.config/systemd/user/tend-user.service")
		h.apply(triggered("2"))
		h.sh("pgrep -u tend-linger -f 'sleep 10007'")

		// So does a new drop-in, in a directory that is new too.
		h.apply(h.graph(`
directory "drop_ins" {
  path = "/etc/systemd/user/tend-user.service.d"
}

file "drop_in" {
  path    = "${directory.drop_ins.path}/env.conf"
  content = "[Service]\nEnvironment=TEND=yes\n"
}

systemd_service "mine" {
  name         = "tend-user"
  running      = true
  user         = "tend-linger"
  restarted_by = file.drop_in
}`))
		h.sh("tr '\\0' '\\n' < /proc/$(pgrep -u tend-linger -f 'sleep 10007')/environ | grep -x TEND=yes")

		h.apply(h.graph(""))
		if got := userctl(); got != "enabled\nactive\n" {
			t.Fatalf("after removal: %q", got)
		}

		h.as("tend-linger", "sed -i '/Install/,$d' ~/.config/systemd/user/tend-user.service")
		h.as("tend-linger", "export XDG_RUNTIME_DIR=/run/user/$(id -u); systemctl --user disable tend-user 2>/dev/null")
		nothingToEnable(h, g, "tend-user.service")
	})
}

// A unit in a user's home gets the links of a changed [Install] section, in that home.
func TestUserServiceInstallChanged(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.lingering("tend-linger")
		h.as("tend-linger", "mkdir -p ~/.config/systemd/user")
		cfg := func(targets string) *graph.Graph {
			return h.graph(`
file "unit" {
  path    = "/home/tend-linger/.config/systemd/user/tend-user.service"
  owner   = "tend-linger"
  content = "[Service]\nExecStart=/usr/bin/sleep infinity\n[Install]\nWantedBy=` + targets + `\n"
}

systemd_service "mine" {
  name         = "tend-user"
  running      = true
  user         = "tend-linger"
  restarted_by = file.unit
}`)
		}
		const alias = "\\nAlias=tend-user-alias.service"
		links := func(want string) {
			t.Helper()
			got := h.sh("cd /home/tend-linger/.config/systemd/user && find . -type l -printf '%P %u\\n' | sort; find . -mindepth 1 -type d -empty")
			if got != want {
				t.Errorf("links %q, want %q", got, want)
			}
		}
		h.apply(cfg("default.target"))
		links("default.target.wants/tend-user.service tend-linger\n")
		h.as("tend-linger", "export XDG_RUNTIME_DIR=/run/user/$(id -u); systemctl --user add-wants timers.target tend-user 2>/dev/null")
		h.apply(cfg("sockets.target" + alias))
		links("sockets.target.wants/tend-user.service tend-linger\ntend-user-alias.service tend-linger\ntimers.target.wants/tend-user.service tend-linger\n")

		h.apply(cfg("default.target"))
		links("default.target.wants/tend-user.service tend-linger\ntimers.target.wants/tend-user.service tend-linger\n")

		// A new alias is another unit's file: the link made before it goes again.
		h.as("tend-linger", "touch ~/.config/systemd/user/tend-user-file.service")
		if err := mountApplyErr(h, cfg("sockets.target\\nAlias=tend-user-file.service")); err == nil || !strings.Contains(err.Error(), "tend-user-file.service") {
			t.Errorf("an alias that is a file: %v", err)
		}
		links("default.target.wants/tend-user.service tend-linger\ntimers.target.wants/tend-user.service tend-linger\n")
		h.apply(cfg("default.target"))

		// Enabled for every user, it needs no link in the home.
		h.fixture("mkdir -p /etc/systemd/user/default.target.wants && ln -s /home/tend-linger/.config/systemd/user/tend-user.service /etc/systemd/user/default.target.wants/", "rm -f /etc/systemd/user/default.target.wants/tend-user.service; rmdir --ignore-fail-on-non-empty /etc/systemd/user/default.target.wants")
		h.as("tend-linger", "rm -r ~/.config/systemd/user/default.target.wants")
		if got := summary(h.apply(cfg("default.target"))); got != "" {
			t.Errorf("enabled for every user: %s", got)
		}
		links("timers.target.wants/tend-user.service tend-linger\n")
		h.apply(h.graph(""))
	})
}

// ignoredService is a file at /etc/tend-ignored.conf and a systemd_service
// tend-ignored it restarts, whose lifecycle ignores attrs, with a unit file
// that sleeps for the given time. extra holds more attributes; with reloads
// first, the file reloads the service instead.
// The test can start this unit more than five times in ten seconds.
func ignoredService(h *host, attrs, conf, sleep, extra string) *graph.Graph {
	argument := "restarted_by"
	if rest, ok := strings.CutPrefix(extra, reloads); ok {
		argument, extra = "reloaded_by", rest
	}
	return h.graph(`
file "conf" {
  path    = "/etc/tend-ignored.conf"
  content = "` + conf + `"
}

systemd_service "s" {
  name      = "tend-ignored"
  unit_file = <<-EOT
    [Unit]
    StartLimitIntervalSec=0

    [Service]
    ExecStart=/usr/bin/sleep ` + sleep + `
    ExecReload=/usr/bin/touch /run/tend-ignored-reloaded
    [Install]
    WantedBy=multi-user.target
  EOT
  ` + argument + ` = file.conf
  ` + extra + `
  lifecycle {
    ignore_changes = [` + attrs + `]
  }
}`)
}

// reloads is for ignoredService's extra.
const reloads = "reloads"

// serviceState is whether the service starts at boot, whether it runs, and
// what its process sleeps for.
func serviceState(h *host, name string) string {
	h.t.Helper()
	out := h.sh("systemctl is-enabled " + name + " || true; systemctl is-active " + name + " || true")
	return strings.Join(append(strings.Fields(out), sleeping(h, name)), " ")
}

// TestSystemdServiceTriggers: a source reloads or restarts the service as the
// config says, on whichever side it says so, and both in one apply restart it,
// once.
func TestSystemdServiceTriggers(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const log = "/run/tend-triggers-log"
		h.fixture("true", "rm -f "+log)
		cfg := func(reloaded, restarted, reloads, restarts, sleep string) *graph.Graph {
			return h.graph(`
file "reloaded" {
  path    = "/etc/tend-triggers-reloaded.conf"
  content = "` + reloaded + `"
}

file "restarted" {
  path    = "/etc/tend-triggers-restarted.conf"
  content = "` + restarted + `"
}

file "reloads" {
  path     = "/etc/tend-triggers-reloads.conf"
  content  = "` + reloads + `"
  triggers = systemd_service.s.reload
}

file "restarts" {
  path     = "/etc/tend-triggers-restarts.conf"
  content  = "` + restarts + `"
  triggers = systemd_service.s.restart
}

systemd_service "s" {
  name      = "tend-triggers"
  unit_file = <<-EOT
    [Unit]
    StartLimitIntervalSec=0

    [Service]
    ExecStartPre=/bin/sh -c 'echo start >> ` + log + `'
    ExecStart=/usr/bin/sleep ` + sleep + `
    ExecReload=/bin/sh -c 'echo reload >> ` + log + `'
    [Install]
    WantedBy=multi-user.target
  EOT
  reloaded_by  = file.reloaded
  restarted_by = [file.restarted]
}`)
		}
		pid := func() string { return h.sh("systemctl show -p MainPID --value tend-triggers") }
		// step applies g and checks what the service logged for it, and that its
		// main process is another one only after a start.
		step := func(g *graph.Graph, changes, logged string) {
			t.Helper()
			h.sh("rm -f " + log)
			before := pid()
			if got := summary(h.apply(g)); got != changes {
				t.Fatalf("got %s, want %s", got, changes)
			}
			if got := h.sh("cat " + log); got != logged {
				t.Fatalf("after %s the service logged %q, want %q", changes, got, logged)
			}
			if stayed := pid() == before; stayed != (logged == "reload\n") {
				t.Fatalf("after %s the main process stayed: %v", changes, stayed)
			}
		}
		h.apply(cfg("1", "1", "1", "1", "10001"))

		const s = " systemd_service.s:trigger"
		step(cfg("2", "1", "1", "1", "10001"), "file.reloaded:update"+s, "reload\n")
		step(cfg("2", "1", "2", "1", "10001"), "file.reloads:update"+s, "reload\n")
		step(cfg("2", "2", "2", "1", "10001"), "file.restarted:update"+s, "start\n")
		step(cfg("2", "2", "2", "2", "10001"), "file.restarts:update"+s, "start\n")
		step(cfg("3", "3", "2", "2", "10001"), "file.reloaded:update file.restarted:update"+s, "start\n")
		step(cfg("3", "3", "3", "3", "10001"), "file.reloads:update file.restarts:update"+s, "start\n")

		// An update that restarts it is all that a trigger would do.
		step(cfg("3", "4", "3", "3", "10002"), "file.restarted:update systemd_service.s:update", "start\n")
		step(cfg("4", "4", "3", "3", "10003"), "file.reloaded:update systemd_service.s:update", "start\n")
	})
}

// With running and enabled ignored, a service that someone stopped or started
// stays so whatever else changes; one that runs is restarted for a change.
func TestSystemdServiceIgnoredState(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture("true", "rm -f /run/tend-ignored-reloaded")
		both := `"running", "enabled"`
		step := func(g *graph.Graph, changes, state string) {
			t.Helper()
			if got := summary(h.apply(g)); got != changes {
				t.Fatalf("got %q, want %q", got, changes)
			}
			if got := strings.TrimSpace(serviceState(h, "tend-ignored")); got != state {
				t.Fatalf("after %s: %q, want %q", changes, got, state)
			}
		}
		const trigger = "file.conf:update systemd_service.s:trigger"
		const update = "systemd_service.s:update"
		pid := func() string { return h.sh("systemctl show -p MainPID --value tend-ignored") }

		step(ignoredService(h, both, "1", "10001", ""), "file.conf:create systemd_service.s:create", "enabled active 10001")

		// Stopped and disabled by hand.
		h.sh("systemctl disable --now tend-ignored 2>/dev/null")
		step(ignoredService(h, both, "1", "10001", ""), "", "disabled inactive")
		step(ignoredService(h, both, "2", "10001", ""), trigger, "disabled inactive")
		step(ignoredService(h, both, "2", "10002", ""), update, "disabled inactive")
		step(ignoredService(h, both, "3", "10003", ""), "file.conf:update "+update, "disabled inactive")
		step(ignoredService(h, both, "4", "10003", reloads), trigger, "disabled inactive")
		if h.exists("/run/tend-ignored-reloaded") {
			t.Fatal("reloaded a stopped service")
		}

		// Started again: it runs from the new file, and changes restart or
		// reload it. It stays disabled.
		h.sh("systemctl start tend-ignored")
		old := pid()
		step(ignoredService(h, both, "5", "10003", reloads), trigger, "disabled active 10003")
		if pid() != old || !h.exists("/run/tend-ignored-reloaded") {
			t.Fatal("not reloaded")
		}
		step(ignoredService(h, both, "6", "10003", ""), trigger, "disabled active 10003")
		if pid() == old {
			t.Fatal("not restarted")
		}
		step(ignoredService(h, both, "6", "10004", ""), update, "disabled active 10004")

		// The config changes one attribute, and the other stays.
		h.sh("systemctl stop tend-ignored")
		step(ignoredService(h, both, "6", "10004", "enabled = false"), "", "disabled inactive")
		step(ignoredService(h, both, "6", "10004", "enabled = true"), update, "enabled inactive")
		h.sh("systemctl disable tend-ignored 2>/dev/null; systemctl start tend-ignored")
		step(ignoredService(h, both, "6", "10004", "enabled = true\n  running = false"), update, "disabled inactive")

		// running = false, and started by hand.
		h.sh("systemctl start tend-ignored")
		step(ignoredService(h, both, "6", "10005", "enabled = true\n  running = false"), update, "disabled active 10005")
		old = pid()
		step(ignoredService(h, both, "7", "10005", "enabled = true\n  running = false"), trigger, "disabled active 10005")
		if pid() == old {
			t.Fatal("not restarted")
		}

		// Without ignore_changes, the config's state holds again.
		step(ignoredService(h, "", "7", "10005", ""), update, "enabled active 10005")
	})
}

// A new unit file that fails leaves the ignored state as it was too.
func TestSystemdServiceIgnoredFailedStart(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		both := `"running", "enabled"`
		h.apply(ignoredService(h, both, "1", "10001", ""))
		h.sh("systemctl disable tend-ignored 2>/dev/null")
		// sleep fails at once; Type=oneshot makes the start fail with it.
		if err := mountApplyErr(h, ignoredService(h, both, "1", "nonsense\nType=oneshot", "")); err == nil {
			t.Fatal("applied")
		}
		if got := serviceState(h, "tend-ignored"); got != "disabled active 10001" {
			t.Fatalf("state: %q", got)
		}

		// A stopped one, whose new file cannot be enabled.
		h.sh("systemctl stop tend-ignored")
		h.apply(ignoredService(h, `"running"`, "1", "10001", "enabled = false"))
		if err := mountApplyErr(h, ignoredService(h, `"running"`, "1", "10002\n[Install]\nWantedBy=a/b.target\n[Service]", "")); err == nil {
			t.Fatal("applied")
		}
		if got := strings.TrimSpace(serviceState(h, "tend-ignored") + h.sh("grep -c 10001 /etc/systemd/system/tend-ignored.service")); got != "disabled inactive 1" {
			t.Fatalf("state: %q", got)
		}
	})
}

// installService is a systemd_service.s named tend-install whose unit file
// sleeps for the given time and has an [Install] section of these lines.
// extra holds more attributes.
func installService(h *host, sleep, extra string, install ...string) *graph.Graph {
	return h.graph(`
systemd_service "s" {
  name      = "tend-install"
  unit_file = <<-EOT
    [Unit]
    StartLimitIntervalSec=0

    [Service]
    ExecStart=/usr/bin/sleep ` + sleep + `

    [Install]
    ` + strings.Join(install, "\n    ") + `
  EOT
  ` + extra + `
}`)
}

// installLinks are the links in systemd's directory to units whose name
// starts with tend-install.
func installLinks(h *host) string {
	h.t.Helper()
	return strings.Join(strings.Fields(h.sh("find /etc/systemd/system -lname '*tend-install*' -printf '%P\\n' | sort")), " ")
}

// installStep applies g and checks the changes it makes, the links there are
// then, and the state of tend-install.
func installStep(h *host, g *graph.Graph, changes, links, state string) {
	h.t.Helper()
	if got := summary(h.apply(g)); got != changes {
		h.t.Fatalf("got %q, want %q", got, changes)
	}
	if got := installLinks(h); got != links {
		h.t.Errorf("links %q, want %q", got, links)
	}
	if got := strings.TrimSpace(serviceState(h, "tend-install")); got != state {
		h.t.Errorf("state %q, want %q", got, state)
	}
}

const (
	multiUserLink = "multi-user.target.wants/tend-install.service"
	graphicalLink = "graphical.target.wants/tend-install.service"
)

// systemdSince reports whether the host's systemd has at least this version.
func systemdSince(h *host, version string) bool {
	return h.root(`test "$(systemctl --version | awk 'NR == 1 { print int($2) }')" -ge `+version).Run() == nil
}

// A changed [Install] section takes the links of an enabled service that only
// the old one made, and makes those of the new one, in the same apply.
func TestSystemdServiceInstallChanged(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.unit("/etc/systemd/system/tend-install-also.service", "infinity")
		const update = "systemd_service.s:update"
		const alsoLink = "multi-user.target.wants/tend-install-also.service"

		first := installService(h, "10001", "", "WantedBy=graphical.target")
		if logs, err := mountApplyLogs(h, first); err != nil || logs != "" {
			t.Fatalf("the first apply: %v, logged %q", err, logs)
		}
		installStep(h, first, "", graphicalLink, "enabled active 10001")
		installStep(h, installService(h, "10001", "", "WantedBy=multi-user.target"), update, multiUserLink, "enabled active 10001")
		installStep(h, installService(h, "10001", "", "RequiredBy=multi-user.target", "Alias=tend-install-alias.service"), update,
			"multi-user.target.requires/tend-install.service tend-install-alias.service", "enabled active 10001")
		installStep(h, installService(h, "10001", "", "WantedBy=multi-user.target", "Also=tend-install-also.service"), update,
			alsoLink+" "+multiUserLink, "enabled active 10001")
		// The other unit is not this resource's to disable.
		installStep(h, installService(h, "10001", "", "WantedBy=multi-user.target"), update, alsoLink+" "+multiUserLink, "enabled active 10001")
		h.sh("systemctl disable tend-install-also 2>/dev/null")
		if systemdSince(h, "255") {
			installStep(h, installService(h, "10001", "", "UpheldBy=multi-user.target"), update, "multi-user.target.upholds/tend-install.service", "enabled active 10001")
		}
		installStep(h, installService(h, "10001", "", "# At boot.", "WantedBy=%p.target multi-user.target"), update,
			multiUserLink+" tend-install.target.wants/tend-install.service", "enabled active 10001")
		installStep(h, installService(h, "10001", "", "WantedBy=multi-user.target"), update, multiUserLink, "enabled active 10001")

		// A section that names no target would not start the unit at boot: it
		// keeps its links, and the next plan is empty.
		installStep(h, installService(h, "10001", "", "Also=tend-install-also.service"), update, multiUserLink, "enabled active 10001")
		installStep(h, installService(h, "10001", ""), update, multiUserLink, "enabled active 10001")
		installStep(h, installService(h, "10001", ""), "", multiUserLink, "enabled active 10001")
		installStep(h, installService(h, "10001", "", "WantedBy=multi-user.target"), update, multiUserLink, "enabled active 10001")

		// With enabled ignored, whether and where it is enabled is not tend's.
		ignored := "lifecycle {\n    ignore_changes = [\"enabled\"]\n  }"
		installStep(h, installService(h, "10002", ignored, "WantedBy=graphical.target"), update, multiUserLink, "enabled active 10002")
		// Nor is one enabled that is not to start at boot.
		h.sh("systemctl disable tend-install 2>/dev/null")
		installStep(h, installService(h, "10002", "enabled = false", "WantedBy=multi-user.target"), update, "", "disabled active 10002")
		h.apply(h.graph(""))
	})
}

// A changed [Install] section leaves the links alone that the old one did not
// make, and a new file that fails leaves all of them as they were.
func TestSystemdServiceInstallOtherLinks(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const update = "systemd_service.s:update"
		const byHand, managed, dropIn = "rescue.target.wants/tend-install.service", "tend-install-x.target.wants/tend-install.service", "emergency.target.wants/tend-install.service"
		h.fixture("mkdir -p /etc/systemd/system/tend-install.service.d; printf '[Install]\\nWantedBy=emergency.target\\n' > /etc/systemd/system/tend-install.service.d/x.conf",
			"rm -rf /etc/systemd/system/tend-install.service.d /etc/systemd/system/tend-install-x.target.wants")
		link := `
symlink "x" {
  path   = "${directory.x.path}/tend-install.service"
  target = "/etc/systemd/system/tend-install.service"
}`
		cfg := func(sleep, target string) *graph.Graph {
			return h.graph(`
systemd_service "s" {
  name      = "tend-install"
  unit_file = "[Service]\nExecStart=/usr/bin/sleep ` + sleep + `\n[Install]\nWantedBy=` + target + `\n"
}

directory "x" {
  path = "/etc/systemd/system/tend-install-x.target.wants"
}` + link)
		}
		h.apply(cfg("10001", "graphical.target tend-install-x.target"))
		h.sh("systemctl add-wants rescue.target tend-install 2>/dev/null")
		installStep(h, cfg("10001", "multi-user.target"), update, dropIn+" "+multiUserLink+" "+byHand+" "+managed, "enabled active 10001")

		// Nor does the link go that a resource leaves behind at its removal,
		// though the old section names it too. The new one names the target
		// that was wanted by hand.
		installStep(h, cfg("10001", "tend-install-x.target"), update, dropIn+" "+byHand+" "+managed, "enabled active 10001")
		link = "\n" + removed("symlink.x", "forget")
		installStep(h, cfg("10001", "rescue.target"), "symlink.x:forget "+update, dropIn+" "+byHand+" "+managed, "enabled active 10001")
		h.sh("systemctl add-wants graphical.target tend-install 2>/dev/null")
		links := dropIn + " " + graphicalLink + " " + byHand + " " + managed
		if err := mountApplyErr(h, cfg("nonsense", "multi-user.target graphical.target\\n[Service]\\nType=oneshot")); err == nil {
			t.Fatal("applied")
		}
		if got := installLinks(h) + " " + serviceState(h, "tend-install"); got != links+" enabled active 10001" {
			t.Errorf("after a failed start: %q", got)
		}
		// The config goes back too. The link that the failed file named is still one that
		// someone made.
		installStep(h, cfg("10001", "rescue.target"), "", links, "enabled active 10001")
		// systemctl refuses the section.
		if err := mountApplyErr(h, cfg("10001", "multi-user.target a/b.target")); err == nil {
			t.Fatal("applied")
		}
		if got := installLinks(h) + " " + serviceState(h, "tend-install"); got != links+" enabled active 10001" {
			t.Errorf("after a failed enable: %q", got)
		}
		installStep(h, cfg("10001", "rescue.target"), "", links, "enabled active 10001")
		h.apply(h.graph(""))
	})
}

// Enabling a service for new targets leaves a unit that its Also= names, and
// whose file is elsewhere, where it is.
func TestSystemdServiceInstallAlsoLinked(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if !systemdSince(h, "249") {
			t.Skip("systemctl enable refuses a linked unit in Also=")
		}
		h.unit("/opt/tend-install-also.service", "infinity")
		h.sh("systemctl link /opt/tend-install-also.service 2>/dev/null; systemctl enable --now tend-install-also 2>/dev/null")
		const also = "multi-user.target.wants/tend-install-also.service "
		installStep(h, installService(h, "10001", "", "WantedBy=graphical.target", "Also=tend-install-also.service"), "systemd_service.s:create",
			graphicalLink+" "+also+"tend-install-also.service", "enabled active 10001")
		installStep(h, installService(h, "10001", "", "WantedBy=multi-user.target", "Also=tend-install-also.service"), "systemd_service.s:update",
			also+multiUserLink+" tend-install-also.service", "enabled active 10001")
		h.apply(h.graph(""))
	})
}

// An instance of a template with a file of its own gets links of its own.
func TestSystemdServiceInstallInstance(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.unit("/etc/systemd/system/tend-install@.service", "infinity")
		h.fixture("systemctl enable tend-install@1 tend-install@2 2>/dev/null", "systemctl disable tend-install@2 2>/dev/null")
		for _, target := range []string{"graphical", "multi-user"} {
			h.apply(h.graph(`
systemd_service "s" {
  name      = "tend-install@1"
  unit_file = "[Service]\nExecStart=/usr/bin/sleep 10001\n[Install]\nWantedBy=` + target + `.target\n"
}`))
			want := target + ".target.wants/tend-install@1.service multi-user.target.wants/tend-install@2.service"
			if got := installLinks(h); got != want {
				t.Errorf("links %q, want %q", got, want)
			}
		}
		h.apply(h.graph(removed("systemd_service.s", "delete")))
	})
}

// An alias moves from one service to another, whichever is applied first.
func TestSystemdServiceInstallAliasMoves(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		service := func(name, install, extra string) string {
			return `
systemd_service "` + name + `" {
  name      = "tend-install-` + name + `"
  unit_file = "[Service]\nExecStart=/usr/bin/sleep 10001\n[Install]\nWantedBy=multi-user.target\n` + install + `"
  ` + extra + `
}`
		}
		const alias = `Alias=tend-install-main.service\n`
		for i, owner := range []string{"a", "b", "a"} {
			lines := map[string]string{owner: alias}
			h.apply(h.graph(service("a", lines["a"], "") + service("b", lines["b"], "depends_on = [systemd_service.a]")))
			if got := strings.TrimSpace(h.sh("readlink /etc/systemd/system/tend-install-main.service")); got != "/etc/systemd/system/tend-install-"+owner+".service" {
				t.Errorf("move %d: the alias is of %s, not of %s", i, got, owner)
			}
		}
		h.apply(h.graph(""))
	})
}

// A run that is killed before it makes the links of a changed [Install] section, or
// right after, leaves a service that starts at boot, and the next one makes them.
func TestSystemdServiceInstallKilled(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.apply(installService(h, "10001", "", "WantedBy=graphical.target"))
		for _, k := range []struct{ nth, target, link string }{
			{"1", "multi-user.target", multiUserLink},                          // the new file is there
			{"2", "rescue.target", "rescue.target.wants/tend-install.service"}, // its links too
		} {
			// It kills the agent instead of running systemctl daemon-reload the nth time.
			h.fixture(`mkdir -p /opt/tend-kill && rm -f /opt/tend-kill/n && printf '%s\n' '#!/bin/sh' 'case "$1" in daemon-reload)' 'echo >> /opt/tend-kill/n' '[ $(wc -l < /opt/tend-kill/n) -eq `+k.nth+` ] && kill -9 $PPID && exit 1;; esac' 'exec /opt/tend-kill/real "$@"' > /opt/tend-kill/systemctl && chmod +x /opt/tend-kill/systemctl && cp /usr/bin/systemctl /opt/tend-kill/real && mount --bind /opt/tend-kill/systemctl /usr/bin/systemctl`,
				"umount /usr/bin/systemctl 2>/dev/null; rm -rf /opt/tend-kill")
			g := installService(h, "10001", "", "WantedBy="+k.target)
			err := mountApplyErr(h, g)
			h.sh("umount /usr/bin/systemctl")
			if err == nil {
				t.Fatalf("kill %s: applied", k.nth)
			}
			if got := serviceState(h, "tend-install"); got != "enabled active 10001" {
				t.Errorf("after kill %s: %q, links %q", k.nth, got, installLinks(h))
			}
			h.apply(g)
			if got := installLinks(h) + " " + serviceState(h, "tend-install"); got != k.link+" enabled active 10001" {
				t.Errorf("after kill %s and an apply: %q", k.nth, got)
			}
		}
		h.apply(h.graph(""))
	})
}

// nothingToEnable checks that the plan of g fails because the unit has nothing
// that systemctl enable could do.
func nothingToEnable(h *host, g *graph.Graph, unit string) {
	h.t.Helper()
	if _, err := h.target.Plan(h.t.Context(), g); err == nil || !strings.Contains(err.Error(), nothingToEnableText(unit)) {
		h.t.Errorf("plan: %v, want %q", err, nothingToEnableText(unit))
	}
}

func nothingToEnableText(unit string) string {
	return unit + " has nothing to enable: set enabled = false, or give the unit an [Install] section with a WantedBy="
}

// linkedDir is a directory of units that systemd finds only through a link.
const linkedDir = "/usr/lib/tend-linked/"

// linkedUnits is a fixture: linkedDir.
func linkedUnits(h *host) {
	h.t.Helper()
	h.fixture("mkdir "+linkedDir, "rm -rf "+linkedDir)
}

// A unit that is to start at boot and has nothing to enable fails the plan,
// whoever its file is from. With enabled = false it is applied.
func TestSystemdServiceNothingToEnable(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const vendor = "/usr/lib/systemd/system/"
		h.unit("/etc/systemd/system/tend-install-also.service", "infinity")
		write := func(path, install string) {
			t.Helper()
			h.unit(path, "10001")
			h.sh("printf '[Service]\nExecStart=/usr/bin/sleep 10001\n" + install + "' > " + path + " && systemctl daemon-reload")
		}
		write(vendor+"tend-static.service", "")
		write(vendor+"tend-indirect.service", `[Install]\nAlso=tend-install-also.service\n`)
		write(vendor+"tend-named.service", `[Install]\nAlias=tend-named.service\n`)
		write(vendor+"tend-static@.service", "")
		linkedUnits(h)
		write(linkedDir+"tend-linked.service", "")
		h.sh("ln -s " + linkedDir + "tend-linked.service /etc/systemd/system/ && systemctl daemon-reload")
		without := func(name, extra string) *graph.Graph {
			return h.graph("systemd_service \"s\" {\n  name = \"" + name + "\"\n  running = true\n  " + extra + "\n}")
		}

		for what, g := range map[string]func(extra string) (*graph.Graph, string){
			"no section": func(extra string) (*graph.Graph, string) {
				return h.graph("systemd_service \"s\" {\n  name = \"tend-install\"\n  unit_file = \"[Service]\\nExecStart=/usr/bin/sleep 10001\\n\"\n  " + extra + "\n}"), "tend-install.service"
			},
			"an empty section": func(extra string) (*graph.Graph, string) {
				return installService(h, "10001", extra), "tend-install.service"
			},
			"other units alone": func(extra string) (*graph.Graph, string) {
				return installService(h, "10001", extra, "Also=tend-install-also.service"), "tend-install.service"
			},
			"an alias of its own name alone": func(extra string) (*graph.Graph, string) {
				return installService(h, "10001", extra, "Alias=tend-install.service"), "tend-install.service"
			},
			"a package's unit": func(extra string) (*graph.Graph, string) {
				return without("tend-static", extra), "tend-static.service"
			},
			"a package's unit that names other units": func(extra string) (*graph.Graph, string) {
				return without("tend-indirect", extra), "tend-indirect.service"
			},
			"a package's unit with an alias of its own name alone": func(extra string) (*graph.Graph, string) {
				return without("tend-named", extra), "tend-named.service"
			},
			"an instance": func(extra string) (*graph.Graph, string) {
				return without("tend-static@1", extra), "tend-static@1.service"
			},
			"a unit that is linked from elsewhere": func(extra string) (*graph.Graph, string) {
				return without("tend-linked", extra), "tend-linked.service"
			},
		} {
			t.Log(what)
			g1, unit := g("")
			nothingToEnable(h, g1, unit)
			if got := installLinks(h); got != "" {
				t.Fatalf("%s: links %q", what, got)
			}
			// apply fails the test unless the plan after it is empty.
			g2, _ := g("enabled = false")
			h.apply(g2)
			if got := sleeping(h, unit); got != "10001" {
				t.Fatalf("%s: with enabled = false it sleeps for %q", what, got)
			}
			nothingToEnable(h, g1, unit)
			h.apply(h.graph(""))
			h.sh("systemctl stop " + unit + " 2>/dev/null || true")
		}
		// One of the host's own.
		nothingToEnable(h, without("systemd-journald", ""), "systemd-journald.service")
	})
}

// What gives a unit something to enable need not be a target in its own file, and
// systemd can call a unit static, indirect or linked that has a target.
func TestSystemdServiceSomethingToEnable(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const dir, vendor = "/etc/systemd/system/", "/usr/lib/systemd/system/"
		h.fixture("true", "rm -rf "+dir+"tend-install.service.d "+dir+"tend-given.service.d; systemctl daemon-reload")
		noTarget := func(extra string) string {
			return "systemd_service \"s\" {\n  name = \"tend-install\"\n  unit_file = \"[Service]\\nExecStart=/usr/bin/sleep 10001\\n\"\n  " + extra + "\n}\n"
		}
		enabled := func(what, name string, g *graph.Graph) {
			t.Helper()
			h.apply(g)
			if got := serviceState(h, name); got != "enabled active 10001" {
				t.Errorf("%s: %q", what, got)
			}
			h.apply(h.graph(""))
		}

		enabled("an alias alone", "tend-install", installService(h, "10001", "", "Alias=tend-install-alias.service"))

		// A drop-in in the same config, whose directory is new too.
		dropIn := func(name string) string {
			return `
directory "d" {
  path = "` + dir + name + `.service.d"
}

file "d" {
  path    = "${directory.d.path}/boot.conf"
  content = "[Install]\nWantedBy=multi-user.target\n"
}
`
		}
		enabled("a drop-in of the config", "tend-install", h.graph(dropIn("tend-install")+noTarget("depends_on = [file.d]")))
		// One that is on the host.
		h.sh("mkdir " + dir + "tend-install.service.d && printf '[Install]\\nWantedBy=multi-user.target\\n' > " + dir + "tend-install.service.d/boot.conf")
		enabled("a drop-in on the host", "tend-install", h.graph(noTarget("")))
		h.sh("rm -r " + dir + "tend-install.service.d; systemctl daemon-reload")
		// A link that another resource makes.
		enabled("a link of the config", "tend-install", h.graph(`
symlink "boot" {
  path   = "`+dir+multiUserLink+`"
  target = "`+dir+`tend-install.service"
}
`+noTarget("depends_on = [symlink.boot]")))

		// Links that an earlier section made stay, also when someone deletes the file.
		h.apply(installService(h, "10001", "", "WantedBy=multi-user.target"))
		installStep(h, h.graph(noTarget("")), "systemd_service.s:update", multiUserLink, "enabled active 10001")
		h.sh("rm " + dir + "tend-install.service && systemctl daemon-reload")
		installStep(h, h.graph(noTarget("")), "systemd_service.s:create", multiUserLink, "enabled active 10001")
		h.apply(h.graph(""))
		// Those of an alias alone do not start it at boot.
		h.apply(installService(h, "10001", "", "Alias=tend-install-alias.service"))
		nothingToEnable(h, h.graph(noTarget("")), "tend-install.service")
		h.apply(h.graph(""))

		// A package's unit without a section gets one in a drop-in.
		h.unit(vendor+"tend-given.service", "10001")
		h.sh("sed -i '/Install/,$d' " + vendor + "tend-given.service && systemctl daemon-reload")
		given := func(extra string) string {
			return "systemd_service \"s\" {\n  name = \"tend-given\"\n  running = true\n  " + extra + "\n}\n"
		}
		nothingToEnable(h, h.graph(given("")), "tend-given.service")
		// Something of which tend does not know what it does gives it one, as a new
		// version of its package can. After that, nothing changes the unit again.
		enabled("a command that changes a package's unit", "tend-given", h.graph(`
exec "section" {
  command      = "printf '[Install]\\nWantedBy=multi-user.target\\n' >> `+vendor+`tend-given.service"
  unless       = "grep -q Install `+vendor+`tend-given.service"
  irreversible = true
}
`+given("depends_on = [exec.section]")))
		h.sh("systemctl disable --now tend-given 2>/dev/null; sed -i '/Install/,$d' " + vendor + "tend-given.service && systemctl daemon-reload")
		nothingToEnable(h, h.graph(given("")), "tend-given.service")
		enabled("a drop-in for a package's unit", "tend-given", h.graph(dropIn("tend-given")+given("depends_on = [file.d]")))
		h.sh("systemctl disable --now tend-given 2>/dev/null; systemctl daemon-reload")
		// By hand, and nobody told systemd.
		h.sh("systemctl start tend-given; mkdir " + dir + "tend-given.service.d && printf '[Install]\\nWantedBy=multi-user.target\\n' > " + dir + "tend-given.service.d/boot.conf")
		enabled("a drop-in that systemd did not read", "tend-given", h.graph(given("")))

		// A file of the config that hides the package's, of which systemd has read only
		// the package's.
		h.unit(vendor+"tend-hidden.service", "10002")
		h.sh("sed -i '/Install/,$d' " + vendor + "tend-hidden.service && systemctl daemon-reload && systemctl start tend-hidden")
		enabled("a file that hides a package's unit", "tend-hidden", h.graph(`
file "unit" {
  path    = "`+dir+`tend-hidden.service"
  content = "[Service]\nExecStart=/usr/bin/sleep 10001\n[Install]\nWantedBy=multi-user.target\n"
}

systemd_service "s" {
  name         = "tend-hidden"
  running      = true
  restarted_by = file.unit
}`))

		// Another unit named it before its file was there. systemd 239 takes it for
		// missing until it reads its files again.
		h.unit(vendor+"tend-late.service", "10001")
		h.fixture("printf '[Unit]\\nWants=tend-late.service\\n[Service]\\nExecStart=/usr/bin/sleep infinity\\n' > "+dir+"tend-early.service",
			"systemctl stop tend-early; rm -f "+dir+"tend-early.service; systemctl daemon-reload")
		h.sh("cd " + vendor + " && mv tend-late.service tend-late && systemctl daemon-reload && systemctl start tend-early && mv tend-late tend-late.service")
		enabled("a unit that systemd took for missing", "tend-late", h.graph("systemd_service \"s\" {\n  name = \"tend-late\"\n  running = true\n}"))

		// An instance that a package's link starts is static, and a unit with an
		// alias made by hand indirect. Both have a target, for which tend enables them.
		h.unit(vendor+"tend-given@.service", "10001")
		h.fixture("mkdir -p "+vendor+"rescue.target.wants && ln -s ../tend-given@.service "+vendor+"rescue.target.wants/tend-given@1.service && systemctl daemon-reload",
			"rm -f "+vendor+"rescue.target.wants/tend-given@1.service; rmdir --ignore-fail-on-non-empty "+vendor+"rescue.target.wants; systemctl disable --now tend-given@1 2>/dev/null; systemctl daemon-reload")
		h.unit(vendor+"tend-named.service", "10001")
		h.fixture("ln -s "+vendor+"tend-named.service "+dir+"tend-by-hand.service && systemctl daemon-reload", "rm -f "+dir+"tend-by-hand.service; systemctl daemon-reload")
		if got := h.sh("systemctl is-enabled tend-given@1 tend-named"); got != "static\nindirect\n" {
			t.Errorf("systemd calls them %q", got)
		}
		enabled("a static instance", "tend-given@1", h.graph("systemd_service \"s\" {\n  name = \"tend-given@1\"\n  running = true\n}"))
		enabled("an indirect unit", "tend-named", h.graph("systemd_service \"s\" {\n  name = \"tend-named\"\n  running = true\n}"))

		// A unit file linked from elsewhere, and one enabled until the next boot.
		linkedUnits(h)
		h.unit(linkedDir+"tend-linked.service", "10001")
		h.sh("ln -s " + linkedDir + "tend-linked.service " + dir + " && systemctl daemon-reload")
		h.unit(vendor+"tend-runtime.service", "10001")
		h.sh("systemctl enable --runtime tend-runtime 2>/dev/null")
		if got := h.sh("systemctl is-enabled tend-linked tend-runtime || true"); got != "linked\nenabled-runtime\n" {
			t.Errorf("systemd calls them %q", got)
		}
		enabled("a linked unit", "tend-linked", h.graph("systemd_service \"s\" {\n  name = \"tend-linked\"\n  running = true\n}"))
		enabled("a unit enabled until the next boot", "tend-runtime", h.graph("systemd_service \"s\" {\n  name = \"tend-runtime\"\n  running = true\n}"))
	})
}

// A unit whose file or link comes with the same apply fails there, before anything of
// it is enabled or started, and then in the plan, until the file has a target. With
// enabled ignored, a unit file can lose its section.
func TestSystemdServiceNothingToEnableLater(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const unit = "/etc/systemd/system/tend-install.service"
		h.unit("/etc/systemd/system/tend-install-also.service", "infinity")
		cfg := func(install string) *graph.Graph {
			return h.graph(`
file "unit" {
  path    = "` + unit + `"
  content = "[Service]\nExecStart=/usr/bin/sleep 10001\n` + install + `"
}

systemd_service "s" {
  name       = "tend-install"
  running    = true
  depends_on = [file.unit]
}`)
		}
		const also = `[Install]\nAlso=tend-install-also.service\n`
		if err := mountApplyErr(h, cfg(also)); err == nil || !strings.Contains(err.Error(), nothingToEnableText("tend-install.service")) {
			t.Fatalf("apply: %v", err)
		}
		if got := installLinks(h) + strings.TrimSpace(serviceState(h, "tend-install")); got != "indirect inactive" {
			t.Errorf("after the failed apply: %q", got)
		}
		nothingToEnable(h, cfg(also), "tend-install.service")
		installStep(h, cfg(`[Install]\nWantedBy=multi-user.target\n`), "file.unit:update systemd_service.s:create", multiUserLink, "enabled active 10001")
		h.sh("systemctl disable --now tend-install 2>/dev/null")
		h.apply(h.graph(""))

		// A link that comes with it leads to a file that tend does not know.
		linkedUnits(h)
		h.unit(linkedDir+"tend-linked.service", "10001")
		h.sh("sed -i '/Install/,$d' " + linkedDir + "tend-linked.service")
		linked := h.graph(`
symlink "unit" {
  path   = "/etc/systemd/system/tend-linked.service"
  target = "` + linkedDir + `tend-linked.service"
}

systemd_service "s" {
  name       = "tend-linked"
  running    = true
  depends_on = [symlink.unit]
}`)
		if err := mountApplyErr(h, linked); err == nil || !strings.Contains(err.Error(), nothingToEnableText("tend-linked.service")) {
			t.Fatalf("apply: %v", err)
		}
		if got := strings.TrimSpace(serviceState(h, "tend-linked")); got != "linked inactive" {
			t.Errorf("after the failed apply: %q", got)
		}
		nothingToEnable(h, linked, "tend-linked.service")
		h.sh("printf '[Install]\\nWantedBy=multi-user.target\\n' >> " + linkedDir + "tend-linked.service")
		if got := summary(h.apply(linked)); got != "systemd_service.s:create" {
			t.Errorf("with a section: %q", got)
		}
		if got := serviceState(h, "tend-linked"); got != "enabled active 10001" {
			t.Errorf("with a section: %q", got)
		}
		h.sh("systemctl disable --now tend-linked 2>/dev/null")
		h.apply(h.graph(""))

		// Whether it starts at boot is not tend's to say, so neither is this.
		ignored := "lifecycle {\n    ignore_changes = [\"enabled\"]\n  }"
		h.apply(installService(h, "10001", ignored, "WantedBy=multi-user.target"))
		h.sh("systemctl disable tend-install 2>/dev/null")
		installStep(h, installService(h, "10002", ignored), "systemd_service.s:update", "", "static active 10002")
		h.apply(h.graph(""))
	})
}

// The removal of a file of tend's that hides a package's unit gives that unit the
// state, as far as it can have it: one with nothing to enable only runs.
func TestSystemdUnitFileDroppedNothingToEnable(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const vendor = "/usr/lib/systemd/system/tend-install.service"
		h.unit(vendor, "10002")
		h.sh("sed -i '/Install/,$d' " + vendor + " && systemctl daemon-reload")
		h.apply(installService(h, "10001", "", "WantedBy=multi-user.target"))
		h.apply(h.graph("systemd_service \"s\" {\n  name = \"tend-install\"\n  running = true\n}"))
		h.apply(h.graph(""))
		if got := installLinks(h) + serviceState(h, "tend-install"); got != "static active 10002" {
			t.Errorf("the package's unit: %q", got)
		}
	})
}

// A unit file of tend's that hides a package's is enabled for its own target,
// not for that of the package's file.
func TestSystemdServiceInstallOverPackage(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.unit("/usr/lib/systemd/system/tend-install.service", "infinity") // for multi-user.target
		h.sh("systemctl enable tend-install 2>/dev/null")
		h.apply(installService(h, "10001", "", "WantedBy=graphical.target"))
		if got := installLinks(h) + " " + serviceState(h, "tend-install"); got != "graphical.target.wants/tend-install.service enabled active 10001" {
			t.Errorf("got %q", got)
		}
		h.apply(h.graph(removed("systemd_service.s", "delete")))
	})
}

// A unit whose file another resource manages runs from the changed file, or
// drop-in, once the change restarts or starts it.
func TestSystemdServiceFileOfAnother(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const unit = "/etc/systemd/system/tend-other.service"
		h.fixture("true", "systemctl disable --now tend-other 2>/dev/null; rm -rf "+unit+" "+unit+".d; systemctl daemon-reload")
		cfg := func(sleep, limit string) *graph.Graph {
			return h.graph(`
file "unit" {
  path    = "` + unit + `"
  content = "[Service]\nExecStart=/usr/bin/sleep ` + sleep + `\n[Install]\nWantedBy=multi-user.target\n"
}

directory "drop_ins" {
  path = "` + unit + `.d"
}

file "limit" {
  path    = "${directory.drop_ins.path}/limit.conf"
  content = "[Service]\nLimitNOFILE=` + limit + `\n"
}

systemd_service "s" {
  name         = "tend-other"
  running      = true
  restarted_by = [file.unit, file.limit]
}`)
		}
		state := func() string {
			return serviceState(h, "tend-other") + " " + strings.TrimSpace(h.sh("systemctl show -p LimitNOFILE --value tend-other"))
		}
		h.apply(cfg("10001", "2001"))
		if got := state(); got != "enabled active 10001 2001" {
			t.Fatalf("created: %q", got)
		}
		h.apply(cfg("10002", "2001"))
		if got := state(); got != "enabled active 10002 2001" {
			t.Errorf("a changed file: %q", got)
		}
		h.apply(cfg("10002", "2002"))
		if got := state(); got != "enabled active 10002 2002" {
			t.Errorf("a changed drop-in: %q", got)
		}
		// Changed and stopped by hand: tend puts the file back and starts it.
		h.sh("sed -i s/10002/10003/ " + unit + " && systemctl daemon-reload && systemctl stop tend-other")
		h.apply(cfg("10002", "2002"))
		if got := state(); got != "enabled active 10002 2002" {
			t.Errorf("started: %q", got)
		}
	})
}

// otherInstall is a fixture and a config: tend-install.service, whose file and drop-in
// are of file resources. how says how the service refers to them.
func otherInstall(h *host) func(how, install, dropIn string) *graph.Graph {
	const unit = "/etc/systemd/system/tend-install.service"
	h.t.Helper()
	h.fixture("true", "systemctl disable --now tend-install 2>/dev/null; rm -rf "+unit+" "+unit+".d; find /etc/systemd/system -lname '*tend-install*' -delete; systemctl daemon-reload")
	return func(how, install, dropIn string) *graph.Graph {
		if !strings.Contains(how, "running = ") {
			how = "running = true\n  " + how
		}
		return h.graph(`
file "unit" {
  path    = "` + unit + `"
  content = "[Unit]\nStartLimitIntervalSec=0\n[Service]\nExecStart=/usr/bin/sleep 10001\n[Install]\n` + install + `\n"
}

directory "drop_ins" {
  path = "` + unit + `.d"
}

file "drop_in" {
  path    = "${directory.drop_ins.path}/x.conf"
  content = "` + dropIn + `\n"
}

systemd_service "s" {
  name = "tend-install"
  ` + how + `
}`)
	}
}

// A service whose files other resources write gets the links of a changed [Install]
// section, in the same apply when these restart or reload it.
func TestSystemdServiceInstallOfAnother(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		cfg := otherInstall(h)
		const restarted, reloaded = "restarted_by = [file.unit, file.drop_in]", "reloaded_by = [file.unit, file.drop_in]"
		const update, updateDropIn = "file.unit:update systemd_service.s:trigger", "file.drop_in:update systemd_service.s:trigger"
		h.apply(cfg(restarted, "WantedBy=graphical.target", "[Install]"))
		installStep(h, cfg(restarted, "WantedBy=graphical.target", "[Install]"), "", graphicalLink, "enabled active 10001")
		installStep(h, cfg(restarted, "WantedBy=multi-user.target", "[Install]"), update, multiUserLink, "enabled active 10001")
		if got := strings.TrimSpace(h.sh("systemctl show -p WantedBy tend-install")); got != "WantedBy=multi-user.target" {
			t.Errorf("systemd has not read the links again: %s", got)
		}
		const alias = " tend-install-alias.service"
		installStep(h, cfg(restarted, "WantedBy=multi-user.target\\nAlias=tend-install-alias.service", "[Install]"), update, multiUserLink+alias, "enabled active 10001")

		// A drop-in names a target of its own, and stops naming it.
		const rescue = " rescue.target.wants/tend-install.service"
		installStep(h, cfg(restarted, "WantedBy=multi-user.target\\nAlias=tend-install-alias.service", "[Install]\\nWantedBy=rescue.target"), updateDropIn, multiUserLink+rescue+alias, "enabled active 10001")
		installStep(h, cfg(restarted, "WantedBy=multi-user.target", "[Install]\\nWantedBy=rescue.target"), update, multiUserLink+rescue, "enabled active 10001")
		installStep(h, cfg(restarted, "WantedBy=multi-user.target", "[Install]"), updateDropIn, multiUserLink, "enabled active 10001")

		// A link that someone made stays, and is nothing that a plan shows.
		h.sh("systemctl add-wants rescue.target tend-install 2>/dev/null")
		installStep(h, cfg(restarted, "WantedBy=multi-user.target", "[Install]"), "", multiUserLink+rescue, "enabled active 10001")
		installStep(h, cfg(restarted, "WantedBy=graphical.target", "[Install]"), update, graphicalLink+rescue, "enabled active 10001")
		h.sh("rm /etc/systemd/system/rescue.target.wants/tend-install.service")

		// The target can depend on the host.
		machine := strings.TrimSpace(h.sh("cat /etc/machine-id"))
		installStep(h, cfg(restarted, "WantedBy=tend-%m.target", "[Install]"), update, "tend-"+machine+".target.wants/tend-install.service", "enabled active 10001")
		installStep(h, cfg(restarted, "WantedBy=graphical.target", "[Install]"), update, graphicalLink, "enabled active 10001")

		// Without a target the service would not start at boot: it keeps its links.
		installStep(h, cfg(restarted, "", "[Install]"), update, graphicalLink, "enabled active 10001")

		// One that is only started at boot, not kept running, gets them too.
		installStep(h, cfg("enabled = true\n  running = false\n  "+restarted, "WantedBy=multi-user.target", "[Install]"), "file.unit:update systemd_service.s:update", multiUserLink, "enabled inactive")
		installStep(h, cfg("enabled = true\n  running = false\n  "+restarted, "WantedBy=graphical.target", "[Install]"), update, graphicalLink, "enabled inactive")

		// Whether and where it is enabled is not tend's.
		ignored := restarted + "\n  lifecycle {\n    ignore_changes = [\"enabled\"]\n  }"
		installStep(h, cfg(ignored, "WantedBy=multi-user.target", "[Install]"), "file.unit:update systemd_service.s:update", graphicalLink, "enabled active 10001")

		// A plan shows the links, here since the service no longer ignores them.
		const missing = "the link " + multiUserLink + " is missing"
		const wrong = missing + "; the link " + graphicalLink + " is left of an earlier [Install] section"
		if got := enabledShown(h, cfg(restarted, "WantedBy=multi-user.target", "[Install]")); got != wrong {
			t.Errorf("enabled is %q, want %q", got, wrong)
		}
		installStep(h, cfg(restarted, "WantedBy=multi-user.target", "[Install]"), "systemd_service.s:update", multiUserLink, "enabled active 10001")
		// Someone deletes one.
		h.sh("rm /etc/systemd/system/" + multiUserLink + " && systemctl add-wants rescue.target tend-install 2>/dev/null")
		if got := enabledShown(h, cfg(restarted, "WantedBy=multi-user.target", "[Install]")); got != missing {
			t.Errorf("a deleted link: enabled is %q", got)
		}
		installStep(h, cfg(restarted, "WantedBy=multi-user.target", "[Install]"), "systemd_service.s:update", multiUserLink+rescue, "enabled active 10001")
		h.sh("rm /etc/systemd/system/rescue.target.wants/tend-install.service")

		// Nothing tells a service that only depends on the file of a change to it. The
		// next plan shows that the links are not the file's.
		const depends = "depends_on = [file.unit, file.drop_in]"
		h.apply(cfg(depends, "WantedBy=multi-user.target", "[Install]"))
		moved := cfg(depends, "WantedBy=graphical.target", "[Install]")
		if err := mountApplyErr(h, moved); err != nil {
			t.Fatal(err)
		}
		installStep(h, moved, "systemd_service.s:update", graphicalLink, "enabled active 10001")
		// As a reload does.
		installStep(h, cfg(reloaded+"\n  enabled = true\n  running = false", "WantedBy=multi-user.target", "[Install]"), "file.unit:update systemd_service.s:update", multiUserLink, "enabled inactive")
		h.apply(h.graph(""))
	})
}

// enabledShown is what the plan of g says is wrong with the links of systemd_service.s.
func enabledShown(h *host, g *graph.Graph) string {
	h.t.Helper()
	p, err := h.target.Plan(h.t.Context(), g)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, ch := range p.Changes {
		for _, d := range ch.Diff {
			if ch.Address == "systemd_service.s" && d.Attr == "enabled" {
				var problems []string
				found, _ := d.Old.([]any)
				for _, problem := range found {
					problems = append(problems, problem.(string))
				}
				return strings.Join(problems, "; ")
			}
		}
	}
	return ""
}

// The links of a service are put right without a change to other units: one that Also=
// names and that someone disabled stays disabled, and one that took an alias keeps it.
func TestSystemdServiceInstallLeavesOthers(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const unit, alias = "/etc/systemd/system/tend-install.service", "/etc/systemd/system/tend-install-alias.service"
		h.unit("/etc/systemd/system/tend-other.service", "infinity")
		h.unit("/etc/systemd/system/tend-install-also.service", "infinity")
		h.unit(unit, "10001")
		h.fixture("printf 'Alias=tend-install-alias.service\\nAlso=tend-install-also.service\\n' >> "+unit+" && systemctl daemon-reload && systemctl enable --now tend-install 2>/dev/null",
			"rm -f "+alias)
		g := h.graph("systemd_service \"s\" {\n  name = \"tend-install\"\n  running = true\n}")
		check := func(what, links, aliasOf string) {
			t.Helper()
			h.apply(g)
			if got := installLinks(h); got != links {
				t.Errorf("%s: links %q, want %q", what, got, links)
			}
			if got := strings.TrimSpace(h.sh("basename $(readlink " + alias + "); systemctl is-enabled tend-install-also || true")); got != aliasOf+".service\ndisabled" {
				t.Errorf("%s: the alias and the other unit: %q", what, got)
			}
		}

		h.sh("systemctl disable tend-install-also 2>/dev/null; rm " + alias + "; systemctl daemon-reload")
		if got := enabledShown(h, g); got != "the link tend-install-alias.service is missing" {
			t.Errorf("without its alias: enabled is %q", got)
		}
		check("without its alias", multiUserLink+" tend-install-alias.service", "tend-install")

		h.sh("ln -sfn /etc/systemd/system/tend-other.service " + alias + "; sed -i s/multi-user/graphical/ " + unit + "; systemctl daemon-reload")
		check("another target", graphicalLink, "tend-other")

		// Nor does a section that systemctl refuses, of which it would do a part. (With an
		// alias to make, systemd 255 and older end without an error for such a target.)
		h.sh("sed -i '/^Alias=/d; s,^WantedBy=.*,WantedBy=rescue.target a/b.target,' " + unit + "; systemctl daemon-reload")
		if err := mountApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "systemctl refuses the [Install] section of tend-install.service") {
			t.Errorf("a refused section: %v", err)
		}
		if got := installLinks(h) + " " + strings.TrimSpace(h.sh("systemctl is-enabled tend-install-also || true")); got != graphicalLink+" disabled" {
			t.Errorf("after a refused section: %q", got)
		}
		h.sh("sed -i 's,^WantedBy=.*,WantedBy=multi-user.target,' " + unit + "; systemctl daemon-reload")
		check("a section put right", multiUserLink, "tend-other")
		h.apply(h.graph(""))
	})
}

// A unit_file that someone changed by hand, and that the config then changes the same
// way, gets the links of its new section.
func TestSystemdServiceInstallChangedByHand(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.apply(installService(h, "10001", "", "WantedBy=graphical.target"))
		h.sh("sed -i s/graphical/multi-user/ /etc/systemd/system/tend-install.service && systemctl daemon-reload")
		installStep(h, installService(h, "10001", "", "WantedBy=multi-user.target"), "systemd_service.s:update", multiUserLink, "enabled active 10001")
		h.apply(h.graph(""))
	})
}

// So does a unit whose file is a package's, or is linked from elsewhere, when something
// changes it of which tend does not know what it does. The config can have an alias of
// it that enabling it makes, as sshd is one of ssh on Debian. That one stays when the
// section names it no more, as there would be no service of the name.
func TestSystemdServiceInstallOfAPackage(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		linkedUnits(h)
		h.fixture("true", "systemctl disable --now tend-install 2>/dev/null; find /etc/systemd/system -lname '*tend-install*' -delete; systemctl daemon-reload")
		const dir = "/usr/lib/systemd/system/"
		for _, k := range []struct{ path, name, linked string }{
			{dir + "tend-install.service", "tend-install", ""},
			{dir + "tend-install.service", "tend-install-alias", ""},
			{linkedDir + "tend-install.service", "tend-install", " tend-install.service"},
		} {
			h.unit(k.path, "10001")
			h.sh("echo Alias=tend-install-alias.service >> " + k.path)
			if k.linked != "" {
				h.sh("rm " + dir + "tend-install.service; systemctl daemon-reload; systemctl link " + k.path + " 2>/dev/null")
			}
			h.sh("systemctl daemon-reload; systemctl enable --now tend-install 2>/dev/null")
			cfg := func(edit, done string) *graph.Graph {
				return h.graph(`
exec "package" {
  command      = "sed -i '` + edit + `' ` + k.path + `"
  unless       = "` + done + ` ` + k.path + `"
  irreversible = true
}

systemd_service "s" {
  name         = "` + k.name + `"
  running      = true
  restarted_by = exec.package
}`)
			}
			for _, target := range []string{"multi-user", "graphical"} {
				h.apply(cfg("s/^WantedBy=.*/WantedBy="+target+".target/", "grep -qx WantedBy="+target+".target"))
				if got := installLinks(h); got != target+".target.wants/tend-install.service tend-install-alias.service"+k.linked {
					t.Errorf("%s, by the name %s: links %q", k.path, k.name, got)
				}
			}
			alias := ""
			if k.name == "tend-install-alias" {
				alias = " tend-install-alias.service"
			}
			h.apply(cfg("/^Alias=/d", "! grep -q ^Alias="))
			if got := installLinks(h) + " " + serviceState(h, "tend-install"); got != graphicalLink+alias+k.linked+" enabled active 10001" {
				t.Errorf("%s, by the name %s, without its alias: %q", k.path, k.name, got)
			}
			h.apply(h.graph(""))
			h.sh("systemctl disable --now tend-install 2>/dev/null; rm -f /etc/systemd/system/tend-install-alias.service; systemctl daemon-reload")
		}
	})
}

// Such an alias goes when the change also brings a unit of its own by that name, as when a
// package is split in two: the link would hide it. The service of the name is that unit then.
func TestSystemdServiceInstallAliasReplaced(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.lingering("tend-linger")
		h.as("tend-linger", "mkdir -p ~/.config/systemd/user")
		h.fixture("true", "systemctl stop tend-install tend-install-alias 2>/dev/null; find /etc/systemd/system -lname '*tend-install*' -delete; systemctl daemon-reload")
		system := h.sh
		user := func(cmd string) string {
			return h.as("tend-linger", "export XDG_RUNTIME_DIR=/run/user/$(id -u); "+strings.ReplaceAll(cmd, "systemctl", "systemctl --user"))
		}
		const inHome, asUser = "/home/tend-linger/.config/systemd/user/", "user = \"tend-linger\""
		for _, k := range []struct {
			dir, vendor, target, attrs, by string
			sh                             func(cmd string) string
		}{
			{"/etc/systemd/system/", "/usr/lib/systemd/system/", "multi-user.target", "", "restarted_by", system},
			{"/etc/systemd/system/", "/usr/lib/systemd/system/", "multi-user.target", "", "reloaded_by", system},
			{inHome, "/usr/lib/systemd/user/", "default.target", asUser, "restarted_by", user},
			{inHome, "/usr/lib/systemd/user/", "default.target", asUser, "reloaded_by", user},
		} {
			file := func(name, path, sleep, install string) string {
				return `
file "` + name + `" {
  path    = "` + path + `"
  content = "[Service]\nExecStart=/usr/bin/sleep ` + sleep + `\nExecReload=/bin/true\n[Install]\nWantedBy=` + k.target + install + `\n"
}
`
			}
			unit := func(install string) string { return file("unit", k.dir+"tend-install.service", "10001", install) }
			service := func(sources string) string {
				return `
systemd_service "s" {
  name    = "tend-install-alias"
  running = true
  ` + k.by + ` = [` + sources + `]
  ` + k.attrs + `
}`
			}
			const alias = "\\nAlias=tend-install-alias.service"
			links := func(what, want string) {
				t.Helper()
				if got := strings.Join(strings.Fields(h.sh("find "+k.dir+" -lname '*tend-install*' -printf '%P\\n' | sort")), " "); got != want {
					t.Errorf("%s, %s: links in %s: %q, want %q", k.by, what, k.dir, got, want)
				}
			}
			link := k.target + ".wants/tend-install.service"

			h.apply(h.graph(unit(alias)))
			k.sh("systemctl daemon-reload; systemctl enable --now tend-install 2>/dev/null")
			h.apply(h.graph(unit(alias) + service("file.unit")))
			h.apply(h.graph(unit("") + service("file.unit")))
			links("no unit of the name", link+" tend-install-alias.service")
			h.apply(h.graph(unit(alias) + service("file.unit")))

			h.apply(h.graph(unit("") + file("own", k.vendor+"tend-install-alias.service", "10002", "") + service("file.unit, file.own")))
			links("a unit of the name", k.target+".wants/tend-install-alias.service "+link)
			// Some have /lib, a link to /usr/lib, in the path.
			want := "enabled\nactive\n" + k.vendor + "tend-install-alias.service\n"
			if got := k.sh("systemctl is-enabled tend-install-alias || true; systemctl is-active tend-install-alias || true; readlink -f $(systemctl show -p FragmentPath --value tend-install-alias)"); got != want {
				t.Errorf("%s: the unit of the name: %q, want %q", k.by, got, want)
			}
			k.sh("systemctl disable --now tend-install tend-install-alias 2>/dev/null")
			h.apply(h.graph(""))
			k.sh("systemctl daemon-reload")
		}
	})
}

// That unit can come only after tend has seen to the links: by a resource that comes after
// the service with the alias in the same apply, or with a later version of a package.
func TestSystemdServiceInstallAliasReplacedLater(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const both = multiUserLink + " tend-install-alias.service"
		const own = `
file "own" {
  path    = "/usr/lib/systemd/system/tend-install-alias.service"
  content = "[Service]\nExecStart=/usr/bin/sleep 10002\n[Install]\nWantedBy=multi-user.target\n"
}
`
		h.fixture("true", "systemctl stop tend-install-alias 2>/dev/null; find /etc/systemd/system -lname '*tend-install*' -delete; systemctl daemon-reload")
		cfg := func(alias, extra string) *graph.Graph {
			return h.graph(`
systemd_service "x" {
  name      = "tend-install"
  unit_file = "[Service]\nExecStart=/usr/bin/sleep 10001\n[Install]\nWantedBy=multi-user.target` + alias + `\n"
}
` + extra)
		}
		service := func(depends string) string {
			return `
systemd_service "y" {
  name       = "tend-install-alias"
  running    = true
  depends_on = [` + depends + `]
}`
		}
		const alias = "\\nAlias=tend-install-alias.service"
		// check looks at the links, and at which unit has the name and what it sleeps for.
		check := func(what, links, unit string) {
			t.Helper()
			if got := installLinks(h); got != links {
				t.Errorf("%s: links %q, want %q", what, got, links)
			}
			if got := strings.TrimSpace(h.sh("systemctl show -p Id --value tend-install-alias")) + " " + sleeping(h, "tend-install-alias"); got != unit {
				t.Errorf("%s: the unit of the name is %q, want %q", what, got, unit)
			}
		}
		const aliased, replaced = "tend-install.service 10001", "multi-user.target.wants/tend-install-alias.service " + multiUserLink

		h.apply(cfg(alias, ""))
		check("the alias", both, aliased)
		h.apply(cfg("", own+service("file.own")))
		check("a unit of the name in the same apply", replaced, "tend-install-alias.service 10002")
		h.sh("systemctl disable --now tend-install-alias 2>/dev/null")
		h.apply(h.graph(""))

		h.apply(cfg(alias, service("systemd_service.x")))
		h.apply(cfg("", service("systemd_service.x")))
		check("no unit of the name", both, aliased)
		split := cfg("", own+service("systemd_service.x"))
		if err := mountApplyErr(h, split); err != nil {
			t.Fatal(err)
		}
		if got := summary(h.apply(split)); got != "systemd_service.x:update systemd_service.y:update" {
			t.Errorf("the plan after a unit of the name came: %s", got)
		}
		check("a unit of the name later", replaced, "tend-install-alias.service 10002")
		h.sh("systemctl disable --now tend-install-alias 2>/dev/null")
		h.apply(h.graph(""))

		// Nothing needs the alias when the service of the name leaves the config.
		h.apply(cfg(alias, service("systemd_service.x")))
		h.apply(cfg("", service("systemd_service.x")))
		h.apply(cfg("", ""))
		if got := installLinks(h); got != multiUserLink {
			t.Errorf("no service of the name: links %q", got)
		}
		h.apply(h.graph(""))
	})
}

// A service moved to the target the host boots to starts at boot.
func TestSystemdServiceInstallChangedBoot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture("systemctl get-default > /var/tmp/tend-default && systemctl set-default multi-user.target 2>/dev/null",
			"systemctl set-default $(cat /var/tmp/tend-default) 2>/dev/null; rm -f /var/tmp/tend-default")
		h.apply(installService(h, "10001", "", "WantedBy=graphical.target"))
		h.apply(installService(h, "10001", "", "WantedBy=multi-user.target"))
		h.reboot()
		if got := serviceState(h, "tend-install"); got != "enabled active 10001" {
			t.Errorf("after the reboot: %q", got)
		}
		h.apply(h.graph(""))
	})
}

// A socket starts its service when someone connects. With running ignored,
// tend leaves that to the socket, whatever else changes.
func TestSystemdServiceSocketActivated(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		cfg := func(sleep, conf string) *graph.Graph {
			return h.graph(`
file "conf" {
  path    = "/etc/tend-socket.conf"
  content = "` + conf + `"
}

systemd_service "s" {
  name       = "tend-activated"
  enabled    = false
  running    = false
  unit_file  = <<-EOT
    [Service]
    ExecStart=/usr/bin/sleep ` + sleep + `
  EOT
  restarted_by = file.conf
  lifecycle {
    ignore_changes = ["running"]
  }
}

systemd_service "socket" {
  name       = "tend-activated.socket"
  unit_file  = <<-EOT
    [Socket]
    ListenStream=127.0.0.1:18099
    [Install]
    WantedBy=sockets.target
  EOT
  depends_on = [systemd_service.s]
}`)
		}
		state := func(want string) {
			t.Helper()
			if got := h.sh("systemctl is-active tend-activated.socket"); got != "active\n" {
				t.Fatalf("socket: %q", got)
			}
			if got := sleeping(h, "tend-activated"); got != want {
				t.Fatalf("sleeps for %q, want %q", got, want)
			}
		}
		connect := func() {
			t.Helper()
			h.sh("bash -c ': < /dev/tcp/127.0.0.1/18099'")
			for i := 0; sleeping(h, "tend-activated") == ""; i++ {
				if i == 50 {
					t.Fatal("the socket did not start the service")
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		h.apply(cfg("10001", "1"))
		state("")
		h.apply(cfg("10002", "1"))
		h.apply(cfg("10002", "2"))
		state("")
		connect()
		state("10002")
		if p := h.plan(cfg("10002", "2")); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}
		h.apply(cfg("10003", "2"))
		state("10003")
		h.apply(cfg("10003", "3"))
		state("10003")
	})
}

// systemd does not start a socket while its service runs. tend stops the service,
// changes the socket and starts the service again, also when that fails and the old
// file goes back. So it does with what stops with the service.
func TestSystemdServiceSocketOfARunningService(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture(`cd /etc/systemd/system
printf '[Unit]\nPartOf=tend-held.service\nStartLimitIntervalSec=0\n[Service]\nExecStart=/usr/bin/sleep 10002\n' > tend-held-worker.service
printf '[Unit]\nStartLimitIntervalSec=0\n[Service]\nExecStart=/usr/bin/sleep 10003\n' > tend-held-side.service
printf '[Unit]\nStartLimitIntervalSec=0\n[Socket]\nListenStream=127.0.0.1:18112\nService=tend-held.service\n' > tend-held-other.socket
systemctl daemon-reload`,
			`for unit in tend-held-other.socket tend-held-worker.service tend-held-side.service tend-held.service; do systemctl stop $unit 2>/dev/null; done
rm -f /etc/systemd/system/tend-held-worker.service /etc/systemd/system/tend-held-side.service /etc/systemd/system/tend-held-other.socket /run/tend-held.sock; systemctl daemon-reload`)
		cfg := func(listen, conf string) *graph.Graph {
			return h.graph(`
file "conf" {
  path    = "/etc/tend-held.conf"
  content = "` + conf + `"
}

systemd_service "s" {
  name      = "tend-held"
  enabled   = false
  running   = false
  unit_file = <<-EOT
    [Unit]
    StartLimitIntervalSec=0
    PropagatesStopTo=tend-held-side.service
    [Service]
    ExecStartPre=/usr/bin/test ! -S /run/tend-held.sock
    ExecStart=/usr/bin/sleep 10001
  EOT
  lifecycle {
    ignore_changes = ["running"]
  }
}

systemd_service "socket" {
  name         = "tend-held.socket"
  unit_file    = <<-EOT
    [Socket]
    ListenStream=` + listen + `
    RemoveOnStop=yes
    [Install]
    WantedBy=sockets.target
  EOT
  restarted_by = file.conf
  depends_on   = [systemd_service.s]
}`)
		}
		const first, second = "127.0.0.1:18110", "127.0.0.1:18111"
		pid := ""
		// all runs, the service anew, and the socket listens on one of the two ports.
		check := func(what, listen string) {
			t.Helper()
			if got := h.sh("systemctl is-active tend-held.socket tend-held-other.socket tend-held.service tend-held-worker.service tend-held-side.service || true"); got != "active\nactive\nactive\nactive\nactive\n" {
				t.Fatalf("%s: the socket, the other one, the service and the two that stop with it: %q", what, got)
			}
			before := pid
			if pid = h.sh("systemctl show -p MainPID --value tend-held.service"); pid == before {
				t.Fatalf("%s: the service did not start again", what)
			}
			if got := listening(h, first, second); got != listen {
				t.Fatalf("%s: listens on %q, want %q", what, got, listen)
			}
		}

		h.apply(cfg(first, "1"))
		// A connection that nobody takes: the other socket would start the service
		// again as soon as it stops.
		h.sh("systemctl start tend-held-other.socket; bash -c ': < /dev/tcp/127.0.0.1/18112'; systemctl start tend-held.service tend-held-worker.service tend-held-side.service")
		check("before", first)

		g := cfg(second, "1")
		if got := summary(h.plan(g)); got != "systemd_service.socket:update" {
			t.Fatalf("plan: %s", got)
		}
		logs, err := mountApplyLogs(h, g)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"stopping tend-held-other.socket, tend-held.service: ", "starting tend-held.service again", "starting tend-held-worker.service again"} {
			if !strings.Contains(logs, want) {
				t.Errorf("no %q in the log:\n%s", want, logs)
			}
		}
		check("another ListenStream", second)
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}

		if got := summary(h.apply(cfg(second, "2"))); got != "file.conf:update systemd_service.socket:trigger" {
			t.Fatalf("plan: %s", got)
		}
		check("a trigger", second)

		h.sh("systemctl stop tend-held.socket")
		if got := summary(h.apply(cfg(second, "2"))); got != "systemd_service.socket:update" {
			t.Fatalf("plan: %s", got)
		}
		check("stopped by hand", second)

		// The old file goes back: sshd has the port, and the service does not start
		// with a socket at that path.
		for _, k := range []struct{ listen, err string }{{"127.0.0.1:22", ""}, {"/run/tend-held.sock", "tend-held.service"}} {
			if err := mountApplyErr(h, cfg(k.listen, "2")); err == nil || !strings.Contains(err.Error(), k.err) {
				t.Fatalf("%s: %v", k.listen, err)
			}
			check(k.listen, second)
			if p := h.plan(cfg(second, "2")); !p.Empty() || p.HasDrift() {
				t.Fatalf("plan after %s: %+v", k.listen, p)
			}
		}
	})
}

// listening returns those of the addresses that take a connection.
func listening(h *host, addrs ...string) string {
	h.t.Helper()
	var out []string
	for _, addr := range addrs {
		ip, port, _ := strings.Cut(addr, ":")
		if _, err := h.try("bash -c ': < /dev/tcp/" + ip + "/" + port + "'"); err == nil {
			out = append(out, addr)
		}
	}
	return strings.Join(out, " ")
}

// A socket that is new to the host, for a service that runs and is not in the
// config: the service goes on with it, or without it when the socket does not
// start. When the socket gets another service, the first one lets go of the address,
// and has it again when that fails, also when both services run.
func TestSystemdServiceNewSocketOfARunningService(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture(`cd /etc/systemd/system
for n in "" -2; do printf '[Unit]\nStartLimitIntervalSec=0\n[Service]\nExecStartPre=/usr/bin/test ! -S /run/tend-loose.sock\nExecStart=/usr/bin/sleep 10001\n' > tend-loose$n.service; done
systemctl daemon-reload; systemctl start tend-loose.service`,
			`for unit in tend-loose.service tend-loose-2.service; do systemctl stop $unit; rm -f /etc/systemd/system/$unit; done; systemctl daemon-reload`)
		cfg := func(listen, service string) *graph.Graph {
			return h.graph(`
systemd_service "socket" {
  name      = "tend-loose.socket"
  unit_file = <<-EOT
    [Socket]
    ListenStream=` + listen + `
    Service=` + service + `
    RemoveOnStop=yes
    [Install]
    WantedBy=sockets.target
  EOT
}`)
		}
		check := func(what, want string) {
			t.Helper()
			if got := strings.Fields(h.sh("systemctl is-active tend-loose.socket tend-loose.service tend-loose-2.service || true")); strings.Join(got, " ") != want {
				t.Fatalf("%s: the socket and the services: %q, want %q", what, got, want)
			}
		}
		if err := mountApplyErr(h, cfg("127.0.0.1:22", "tend-loose.service")); err == nil {
			t.Fatal("listens on a port in use")
		}
		check("a port in use", "inactive active inactive")
		if h.exists("/etc/systemd/system/tend-loose.socket") {
			t.Fatal("unit file left behind")
		}
		// Changes in a row stay below systemd's limit of 5 starts in 10 s.
		for _, listen := range []string{"127.0.0.1:18113", "127.0.0.1:18114"} {
			h.apply(cfg(listen, "tend-loose.service"))
			check(listen, "active active inactive")
			if got := listening(h, listen); got != listen {
				t.Fatalf("does not listen on %s", listen)
			}
		}
		// The old file goes back: sshd has the port, and no service starts with a
		// socket at that path.
		h.sh("systemctl start tend-loose-2.service")
		for _, k := range []struct{ listen, err string }{{"127.0.0.1:22", ""}, {"/run/tend-loose.sock", "tend-loose-2.service"}} {
			if err := mountApplyErr(h, cfg(k.listen, "tend-loose-2.service")); err == nil || !strings.Contains(err.Error(), k.err) {
				t.Fatalf("another service at %s: %v", k.listen, err)
			}
			check("another service at "+k.listen, "active active active")
			if got := listening(h, "127.0.0.1:18114"); got == "" {
				t.Fatalf("another service at %s: no longer listens", k.listen)
			}
			if p := h.plan(cfg("127.0.0.1:18114", "tend-loose.service")); !p.Empty() || p.HasDrift() {
				t.Fatalf("plan after %s: %+v", k.listen, p)
			}
		}
		h.sh("systemctl stop tend-loose-2.service")
		h.apply(cfg("127.0.0.1:18114", "tend-loose-2.service"))
		check("another service", "active active inactive")
		h.sh("bash -c ': < /dev/tcp/127.0.0.1/18114'")
		for i := 0; sleeping(h, "tend-loose-2") == ""; i++ {
			if i == 50 {
				t.Fatal("the socket did not start its new service")
			}
			time.Sleep(100 * time.Millisecond)
		}
		h.apply(h.graph(""))
		check("removed", "inactive active active")
	})
}

// A socket whose file is not tend's, such as a package's, for a running service that
// does not start beside it: the socket goes down again and the service runs on. It is
// still to start in the next plan, but for one that tend gave back to its package.
func TestSystemdServiceSocketBesideItsService(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const pkg = "/usr/lib/systemd/system/tend-own-pkg.socket"
		h.fixture(`cd /etc/systemd/system
printf '[Service]\nExecStartPre=/usr/bin/test ! -S /run/tend-own.sock\nExecStart=/usr/bin/sleep 10001\n' > tend-own.service
printf '[Socket]\nListenStream=/run/tend-own.sock\nRemoveOnStop=yes\n' > tend-own.socket
printf '[Socket]\nListenStream=/run/tend-own.sock\nRemoveOnStop=yes\nService=tend-own.service\n' > `+pkg+`
systemctl daemon-reload; systemctl start tend-own.service`,
			`systemctl stop tend-own.socket tend-own-pkg.socket tend-own.service; rm -f /etc/systemd/system/tend-own.service /etc/systemd/system/tend-own.socket `+pkg+`; systemctl daemon-reload`)
		g := h.graph(`
systemd_service "socket" {
  name    = "tend-own.socket"
  running = true
  enabled = false
}`)
		for i := range 3 {
			if got := summary(h.plan(g)); got != "systemd_service.socket:create" {
				t.Fatalf("plan %d: %q", i, got)
			}
			logs, err := mountApplyLogs(h, g)
			if err == nil || !strings.Contains(err.Error(), "tend-own.service") {
				t.Fatalf("apply %d: %v", i, err)
			}
			if want := "tend takes back its change to tend-own.socket"; !strings.Contains(logs, want) {
				t.Errorf("no %q in the log:\n%s", want, logs)
			}
			if got := h.sh("systemctl is-active tend-own.socket tend-own.service || true"); got != "inactive\nactive\n" {
				t.Fatalf("after apply %d: the socket and the service: %q", i, got)
			}
		}

		hiding := func(unitFile string) *graph.Graph {
			return h.graph(`
systemd_service "socket" {
  name    = "tend-own-pkg.socket"
  enabled = false
  running = true
` + unitFile + `
}`)
		}
		h.apply(hiding(`  unit_file = "[Socket]\nListenStream=127.0.0.1:18138\nService=tend-own.service\n"`))
		h.apply(hiding(""))
		if err := mountApplyErr(h, h.graph("")); err == nil || !strings.Contains(err.Error(), "tend-own.service") {
			t.Fatalf("a package's file: %v", err)
		}
		h.apply(h.graph("")) // tend's file is gone, so nothing is left to do
		if got := h.sh("systemctl is-active tend-own-pkg.socket tend-own.service || true"); got != "inactive\nactive\n" {
			t.Fatalf("a package's file: the socket and the service: %q", got)
		}
	})
}

// A socket gets another service without a new unit_file: from a file resource, while
// it runs and while it is down, and from a package's file that tend's hid. The one it
// had stops for it too, since that has the address open. With another address it runs
// on, also when the socket does not start there.
func TestSystemdServiceSocketGetsAnotherService(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const pkg = "/usr/lib/systemd/system/tend-next-pkg.socket"
		h.fixture(`cd /etc/systemd/system
for n in a b; do printf '[Service]\nExecStart=/usr/bin/sleep 10001\n' > tend-next-$n.service; done
printf '[Socket]\nListenStream=127.0.0.1:18126\nService=tend-next-a.service\n[Install]\nWantedBy=sockets.target\n' > `+pkg+`
systemctl daemon-reload`,
			`systemctl daemon-reload; systemctl disable --now tend-next-pkg.socket; systemctl stop tend-next.socket tend-next-a.service tend-next-b.service
cd /etc/systemd/system; rm -f tend-next-a.service tend-next-b.service sockets.target.wants/tend-next.socket `+pkg+`; systemctl daemon-reload`)
		const addr = "127.0.0.1:18125"
		cfg := func(listen, service string) *graph.Graph {
			return h.graph(`
file "unit" {
  path    = "/etc/systemd/system/tend-next.socket"
  content = "[Socket]\nListenStream=` + listen + `\nService=tend-next-` + service + `.service\n[Install]\nWantedBy=sockets.target\n"
}

systemd_service "socket" {
  name         = "tend-next.socket"
  running      = true
  restarted_by = file.unit
}`)
		}
		// only starts one of the services, with what the sockets that run have open.
		only := func(service string) (pid string) {
			t.Helper()
			h.sh("systemctl stop tend-next-a.service tend-next-b.service; systemctl start tend-next-" + service + ".service")
			return h.sh("systemctl show -p MainPID --value tend-next-" + service + ".service")
		}
		// check: the socket has one service, and the other one, which it had, runs anew.
		check := func(what, socket, service, had, pid string) {
			t.Helper()
			if got := h.sh("systemctl is-active " + socket + "; systemctl show -p Triggers --value " + socket); got != "active\ntend-next-"+service+".service\n" {
				t.Fatalf("%s: the socket and its service: %q", what, got)
			}
			if got := h.sh("systemctl show -p MainPID --value tend-next-" + had + ".service"); got == pid || got == "0\n" {
				t.Fatalf("%s: the service it had: process %q, before %q", what, got, pid)
			}
		}

		h.apply(cfg(addr, "a"))
		pid := only("a")
		if got := summary(h.apply(cfg(addr, "b"))); got != "file.unit:update systemd_service.socket:trigger" {
			t.Fatalf("plan: %s", got)
		}
		check("a trigger", "tend-next.socket", "b", "a", pid)

		pid = only("b")
		h.sh("systemctl stop tend-next.socket")
		if got := summary(h.apply(cfg(addr, "a"))); got != "file.unit:update systemd_service.socket:update" {
			t.Fatalf("plan: %s", got)
		}
		check("a start", "tend-next.socket", "a", "b", pid)

		// sshd has the port.
		for _, before := range []string{"systemctl start tend-next.socket", "systemctl stop tend-next.socket"} {
			h.apply(cfg(addr, "a"))
			pid = only("a")
			h.sh(before)
			if err := mountApplyErr(h, cfg("127.0.0.1:22", "b")); err == nil {
				t.Fatal("listens on a port in use")
			}
			if got := h.sh("systemctl show -p MainPID --value tend-next-a.service"); got != pid {
				t.Fatalf("%s, and a port in use: the service it had: process %q, want %q", before, got, pid)
			}
			if got := listening(h, addr); got != addr {
				t.Fatalf("%s, and a port in use: the service it had no longer listens", before)
			}
		}

		hiding := func(unitFile string) *graph.Graph {
			return h.graph(`
systemd_service "socket" {
  name    = "tend-next-pkg.socket"
  running = true
` + unitFile + `
}`)
		}
		h.apply(hiding(`  unit_file = "[Socket]\nListenStream=127.0.0.1:18126\nService=tend-next-b.service\n[Install]\nWantedBy=sockets.target\n"`))
		h.apply(hiding(""))
		pid = only("b")
		h.apply(h.graph(""))
		check("a package's file", "tend-next-pkg.socket", "a", "b", pid)
	})
}

// systemd forgets a socket that does not run and that nothing enables, and then
// cannot reset its count of starts.
func TestSystemdServiceSocketNotEnabled(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture(`printf '[Service]\nExecStart=/usr/bin/sleep 10001\n' > /etc/systemd/system/tend-lone.service
systemctl daemon-reload; systemctl start tend-lone.service`,
			`systemctl stop tend-lone.service; rm -f /etc/systemd/system/tend-lone.service; systemctl daemon-reload`)
		cfg := func(listen, conf string) *graph.Graph {
			return h.graph(`
file "conf" {
  path    = "/etc/tend-lone.conf"
  content = "` + conf + `"
}

systemd_service "socket" {
  name         = "tend-lone.socket"
  enabled      = false
  unit_file    = "[Socket]\nListenStream=` + listen + `\n"
  restarted_by = file.conf
}`)
		}
		for _, k := range []struct{ listen, conf string }{{"127.0.0.1:18117", "1"}, {"127.0.0.1:18118", "1"}, {"127.0.0.1:18118", "2"}} {
			h.apply(cfg(k.listen, k.conf))
			if got := h.sh("systemctl is-active tend-lone.socket tend-lone.service || true"); got != "active\nactive\n" {
				t.Fatalf("%+v: the socket and the service: %q", k, got)
			}
			if got := listening(h, "127.0.0.1:18117", "127.0.0.1:18118"); got != k.listen {
				t.Fatalf("listens on %q, want %q", got, k.listen)
			}
		}
	})
}

// Clients that keep connecting, and a path unit whose file is there, start the
// service again as soon as they can. The socket and the others of the service all
// come back, also when the old file does.
func TestSystemdServiceSocketOfABusyService(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture(`cd /etc/systemd/system; touch /run/tend-busy.queue
printf '[Service]\nExecStart=/usr/bin/sleep 10001\n' > tend-busy.service
printf '[Socket]\nListenStream=127.0.0.1:18122\nService=tend-busy.service\n' > tend-busy-other.socket
printf '[Path]\nPathExists=/run/tend-busy.queue\n' > tend-busy.path
printf '[Service]\nStandardError=null\nExecStart=/bin/bash -c "while :; do timeout 0.2 bash -c \\": < /dev/tcp/127.0.0.1/%%i\\"; done"\n' > tend-busy-client@.service
systemctl daemon-reload; systemctl start tend-busy-client@18120.service tend-busy-client@18121.service tend-busy-client@18122.service tend-busy-other.socket tend-busy.path`,
			`systemctl stop 'tend-busy-client@*.service' tend-busy-other.socket tend-busy.path tend-busy.service
cd /etc/systemd/system; rm -f /run/tend-busy.queue tend-busy.service tend-busy-other.socket tend-busy.path tend-busy-client@.service; systemctl daemon-reload`)
		cfg := func(listen, conf string) *graph.Graph {
			return h.graph(`
file "conf" {
  path    = "/etc/tend-busy.conf"
  content = "` + conf + `"
}

systemd_service "socket" {
  name         = "tend-busy.socket"
  unit_file    = <<-EOT
    [Socket]
    ListenStream=` + listen + `
    [Install]
    WantedBy=sockets.target
  EOT
  restarted_by = file.conf
}`)
		}
		check := func(what string) {
			t.Helper()
			if got := h.sh("systemctl is-active tend-busy.socket tend-busy-other.socket tend-busy.path tend-busy.service || true"); got != "active\nactive\nactive\nactive\n" {
				t.Fatalf("%s: the socket, the other one, the path and the service: %q", what, got)
			}
		}
		const first, second = "127.0.0.1:18120", "127.0.0.1:18121"
		for i, listen := range []string{first, second, first, second} {
			h.apply(cfg(listen, "0"))
			check("change " + strconv.Itoa(i))
		}
		for _, conf := range []string{"1", "2", "3", "4"} {
			h.apply(cfg(second, conf))
			check("trigger " + conf)
		}
		for i := range 3 {
			if err := mountApplyErr(h, cfg("127.0.0.1:22", "4")); err == nil {
				t.Fatal("listens on a port in use")
			}
			check("failure " + strconv.Itoa(i))
			if p := h.plan(cfg(second, "4")); !p.Empty() || p.HasDrift() {
				t.Fatalf("plan after failure %d: %+v", i, p)
			}
		}
	})
}

// A socket gets another service, and the one it had does not start without it.
// That one stays stopped, unless the old file goes back.
func TestSystemdServiceSocketLeavesItsService(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture(`cd /etc/systemd/system
for n in blue green; do printf '[Service]\nType=forking\nRestart=on-failure\nExecStart=/bin/bash -c "[[ $$LISTEN_FDS ]] && { sleep 10001 & }"\n' > tend-$n.service; done
systemctl daemon-reload`,
			`systemctl stop tend-blue.service tend-green.service; rm -f /etc/systemd/system/tend-blue.service /etc/systemd/system/tend-green.service; systemctl daemon-reload`)
		cfg := func(listen, service string) *graph.Graph {
			return h.graph(`
systemd_service "socket" {
  name      = "tend-front.socket"
  unit_file = <<-EOT
    [Socket]
    ListenStream=` + listen + `
    Service=` + service + `
    [Install]
    WantedBy=sockets.target
  EOT
}`)
		}
		check := func(what, want string) {
			t.Helper()
			if got := strings.Fields(h.sh("systemctl is-active tend-front.socket tend-blue.service tend-green.service || true")); strings.Join(got, " ") != want {
				t.Fatalf("%s: the socket and the services: %q, want %q", what, got, want)
			}
		}
		const addr = "127.0.0.1:18123"
		h.apply(cfg(addr, "tend-blue.service"))
		h.sh("systemctl start tend-blue.service")
		check("before", "active active inactive")

		if err := mountApplyErr(h, cfg("127.0.0.1:22", "tend-green.service")); err == nil {
			t.Fatal("listens on a port in use")
		}
		check("a port in use", "active active inactive")

		logs, err := mountApplyLogs(h, cfg(addr, "tend-green.service"))
		if err != nil {
			t.Fatal(err)
		}
		if want := "leaving tend-blue.service stopped"; !strings.Contains(logs, want) {
			t.Errorf("no %q in the log:\n%s", want, logs)
		}
		check("another service", "active inactive inactive")
		if p := h.plan(cfg(addr, "tend-green.service")); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}
		h.sh("systemctl start tend-green.service")
		check("the other one starts", "active inactive active")
	})
}

// With Accept=yes, a service serves one connection, such as the one tend came
// through, and does not keep the socket from starting: it runs on, also when the
// socket fails to start.
func TestSystemdServiceSocketWithAccept(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture(`cd /etc/systemd/system
printf '[Service]\nExecStart=/usr/bin/sleep 10115\n' > tend-each@.service
printf '[Socket]\nListenStream=127.0.0.1:18116\nAccept=yes\n' > tend-each-taken.socket
systemctl daemon-reload`,
			`systemctl stop tend-each-taken.socket; systemctl stop 'tend-each@*.service'
rm -f /etc/systemd/system/tend-each@.service /etc/systemd/system/tend-each-taken.socket; systemctl daemon-reload`)
		cfg := func(listen string) *graph.Graph {
			return h.graph(`
systemd_service "socket" {
  name      = "tend-each.socket"
  unit_file = <<-EOT
    [Socket]
    ListenStream=` + listen + `
    Accept=yes
    [Install]
    WantedBy=sockets.target
  EOT
}`)
		}
		pids := func() string { return h.sh("pgrep -fx '/usr/bin/sleep 10115' || true") }
		connect := func(port string) {
			t.Helper()
			before := pids()
			h.sh("bash -c ': < /dev/tcp/127.0.0.1/" + port + "'")
			for i := 0; pids() == before; i++ {
				if i == 50 {
					t.Fatal("the socket did not start a service")
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		h.apply(cfg("127.0.0.1:18115"))
		connect("18115")
		before := pids()
		h.apply(cfg("127.0.0.1:18116"))
		if got := pids(); got != before {
			t.Fatalf("another ListenStream: processes %q, want %q", got, before)
		}

		connect("18116")
		before = pids()
		h.sh("systemctl stop tend-each.socket; systemctl start tend-each-taken.socket")
		if err := mountApplyErr(h, cfg("127.0.0.1:18116")); err == nil {
			t.Fatal("listens on a port in use")
		}
		if got := pids(); got != before {
			t.Fatalf("a port in use: processes %q, want %q", got, before)
		}
		h.sh("systemctl stop tend-each-taken.socket")
		h.apply(cfg("127.0.0.1:18116"))
		if got := pids(); got != before {
			t.Fatalf("started again: processes %q, want %q", got, before)
		}
	})
}

// The same in a user's service manager, for a socket whose file is not tend's.
func TestUserServiceSocketOfARunningService(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.lingering("tend-linger")
		h.as("tend-linger", `mkdir -p ~/.config/systemd/user && cd ~/.config/systemd/user && printf "[Service]\nExecStart=/usr/bin/sleep infinity\n" > tend-user.service && printf "[Socket]\nListenStream=%%t/tend-user.sock\n[Install]\nWantedBy=sockets.target\n" > tend-user.socket && printf "[Socket]\nListenStream=%%t/tend-user-2.sock\nService=tend-user.service\n" > tend-user-2.socket`)
		userctl := func(cmd string) string {
			t.Helper()
			return h.as("tend-linger", "export XDG_RUNTIME_DIR=/run/user/$(id -u); systemctl --user "+cmd)
		}
		userctl("daemon-reload")
		cfg := func(conf string) *graph.Graph {
			return h.graph(`
file "conf" {
  path    = "/etc/tend-user.conf"
  content = "` + conf + `"
}

systemd_service "mine" {
  name         = "tend-user.socket"
  running      = true
  user         = "tend-linger"
  restarted_by = file.conf
}`)
		}
		h.apply(cfg("1"))
		userctl("start tend-user-2.socket")
		userctl("start tend-user.service")
		pid := userctl("show -p MainPID tend-user.service")
		h.apply(cfg("2"))
		if got := userctl("is-active tend-user.socket tend-user-2.socket tend-user.service || true"); got != "active\nactive\nactive\n" {
			t.Fatalf("the socket, the other one and the service: %q", got)
		}
		if userctl("show -p MainPID tend-user.service") == pid {
			t.Fatal("the service did not start again")
		}
	})
}

// The same in a user's service manager, for a unit whose file is not tend's.
func TestUserServiceIgnoredState(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.lingering("tend-linger")
		h.as("tend-linger", `mkdir -p ~/.config/systemd/user && printf "[Service]\nExecStart=/usr/bin/sleep infinity\nExecReload=/usr/bin/true\n[Install]\nWantedBy=default.target\n" > ~/.config/systemd/user/tend-user.service`)
		userctl := func(cmd string) string {
			t.Helper()
			return h.as("tend-linger", "export XDG_RUNTIME_DIR=/run/user/$(id -u); systemctl --user "+cmd)
		}
		userctl("daemon-reload")
		cfg := func(conf, argument, extra string) *graph.Graph {
			return h.graph(`
file "conf" {
  path    = "/etc/tend-user.conf"
  content = "` + conf + `"
}

systemd_service "mine" {
  name    = "tend-user"
  running = true
  user    = "tend-linger"
  ` + argument + ` = file.conf
  ` + extra + `
  lifecycle {
    ignore_changes = ["running"]
  }
}`)
		}
		state := func(want string) {
			t.Helper()
			if got := userctl("is-enabled tend-user || true") + userctl("is-active tend-user || true"); got != want {
				t.Fatalf("state: %q, want %q", got, want)
			}
		}
		h.apply(cfg("1", "restarted_by", ""))
		state("enabled\nactive\n")

		userctl("stop tend-user")
		h.apply(cfg("2", "restarted_by", ""))
		state("enabled\ninactive\n")
		h.apply(cfg("3", "reloaded_by", ""))
		state("enabled\ninactive\n")
		h.apply(cfg("3", "restarted_by", "enabled = false"))
		state("disabled\ninactive\n")
		h.apply(cfg("3", "restarted_by", ""))
		state("enabled\ninactive\n")

		userctl("start tend-user")
		pid := userctl("show -p MainPID tend-user")
		h.apply(cfg("4", "restarted_by", ""))
		state("enabled\nactive\n")
		if userctl("show -p MainPID tend-user") == pid {
			t.Fatal("not restarted")
		}
	})
}

// An earlier resource of the same apply stops the service, such as for a
// migration, and triggers it: it runs again after, with either action.
func TestSystemdServiceStoppedInTheSameApply(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture("true", "rm -f /run/tend-migrated-*") // undo removes the last one
		cfg := func(version, argument, extra string) *graph.Graph {
			return h.graph(`
exec "migrate" {
  command = "systemctl stop tend-migrated; touch /run/tend-migrated-` + version + `"
  creates = "/run/tend-migrated-` + version + `"
  undo    = "rm -f /run/tend-migrated-` + version + `"
}

systemd_service "s" {
  name      = "tend-migrated"
  unit_file = <<-EOT
    [Service]
    ExecStart=/usr/bin/sleep 10001
    ExecReload=/usr/bin/true
    [Install]
    WantedBy=multi-user.target
  EOT
  ` + argument + ` = exec.migrate
  ` + extra + `
}`)
		}
		h.apply(cfg("1", "restarted_by", ""))
		for _, k := range []struct{ version, argument, extra, want string }{
			{"2", "restarted_by", "", "enabled active 10001"},
			{"3", "reloaded_by", "", "enabled active 10001"},
			{"4", "restarted_by", "lifecycle {\nignore_changes = [\"enabled\"]\n}", "enabled active 10001"},
			{"5", "restarted_by", "lifecycle {\nignore_changes = [\"running\"]\n}", "enabled inactive"},
		} {
			if got := summary(h.apply(cfg(k.version, k.argument, k.extra))); got != "exec.migrate:update systemd_service.s:trigger" {
				t.Fatalf("%s: got %q", k.version, got)
			}
			if got := strings.TrimSpace(serviceState(h, "tend-migrated")); got != k.want {
				t.Fatalf("%s: %q, want %q", k.version, got, k.want)
			}
		}
	})
}

// A service that is still starting when something changes may have read the
// old configuration: it is restarted, also with running ignored.
func TestSystemdServiceChangedWhileStarting(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		// ExecStartPost keeps the unit activating while its process runs.
		starting := "\nExecStartPost=/usr/bin/sleep 5"
		step := func(g *graph.Graph, changes, sleep string) {
			t.Helper()
			h.sh("systemctl stop tend-ignored; systemctl start --no-block tend-ignored")
			pid := "0"
			for i := 0; pid == "0" && i < 50; i++ {
				time.Sleep(50 * time.Millisecond)
				pid = strings.TrimSpace(h.sh("systemctl show -p MainPID --value tend-ignored"))
			}
			if got := h.sh("systemctl is-active tend-ignored || true"); got != "activating\n" {
				t.Fatalf("before %s: %q", changes, got)
			}
			if got := summary(h.apply(g)); got != changes {
				t.Fatalf("got %q, want %q", got, changes)
			}
			if got := strings.TrimSpace(h.sh("systemctl show -p MainPID --value tend-ignored")); got == pid {
				t.Fatalf("after %s: not restarted", changes)
			}
			if got := serviceState(h, "tend-ignored"); got != "enabled active "+sleep {
				t.Fatalf("after %s: %q", changes, got)
			}
		}
		const trigger = "file.conf:update systemd_service.s:trigger"
		h.apply(ignoredService(h, `"running"`, "1", "10001"+starting, ""))
		step(ignoredService(h, `"running"`, "2", "10001"+starting, ""), trigger, "10001")
		step(ignoredService(h, `"running"`, "3", "10001"+starting, reloads), trigger, "10001")
		step(ignoredService(h, `"running"`, "3", "10002"+starting, ""), "systemd_service.s:update", "10002")
		step(ignoredService(h, "", "3", "10003"+starting, ""), "systemd_service.s:update", "10003")
	})
}

// A oneshot unit is activating while it does its work, such as a backup that
// a timer started: a change does not interrupt it, and the next run has it.
func TestSystemdServiceOneshotAtWork(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		for _, attrs := range []string{"", `"running"`} {
			h.apply(ignoredService(h, attrs, "1", "10001\nType=oneshot", "enabled = false\nrunning = false"))
			h.sh("systemctl start --no-block tend-ignored")
			for i := 0; sleeping(h, "tend-ignored") == "" && i < 50; i++ {
				time.Sleep(50 * time.Millisecond)
			}
			h.apply(ignoredService(h, attrs, "2", "10002\nType=oneshot", "enabled = false\nrunning = false"))
			h.apply(ignoredService(h, attrs, "3", "10002\nType=oneshot", "enabled = false\nrunning = false"))
			if got := serviceState(h, "tend-ignored"); got != "disabled activating 10001" {
				t.Fatalf("ignoring %s: %q", attrs, got)
			}
			h.sh("systemctl stop tend-ignored")
		}
	})
}

// With running ignored, a service that a bad unit file keeps crashing gets
// the corrected one while systemd still restarts it. One systemd gave up on
// counts as stopped: a stop can leave a service failed too.
func TestSystemdServiceIgnoredCrash(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		crash := "10001\nExecStart=\nExecStart=/bin/sh -c 'sleep 1; exit 1'"
		becomes := func(want string) {
			t.Helper()
			got := ""
			for range 50 {
				if got = h.sh("systemctl show -p ActiveState,SubState --value tend-ignored | xargs"); got == want+"\n" {
					return
				}
				time.Sleep(200 * time.Millisecond)
			}
			t.Fatalf("state: %q, want %q", got, want)
		}
		h.apply(ignoredService(h, `"running"`, "1", "10001", ""))
		h.apply(ignoredService(h, `"running"`, "1", crash+"\nRestart=always\nRestartSec=60", ""))
		becomes("activating auto-restart")
		h.apply(ignoredService(h, `"running"`, "1", "10002\nRestartSec=60", ""))
		if got := serviceState(h, "tend-ignored"); got != "enabled active 10002" {
			t.Fatalf("state: %q", got)
		}

		h.apply(ignoredService(h, `"running"`, "1", crash, ""))
		becomes("failed failed")
		h.apply(ignoredService(h, `"running"`, "1", "10003", ""))
		if got := strings.TrimSpace(serviceState(h, "tend-ignored")); got != "enabled failed" {
			t.Fatalf("state: %q", got)
		}
	})
}
