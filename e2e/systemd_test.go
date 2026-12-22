package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// A small service, which restarts when a file in its triggers changes.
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
  triggers  = [file.page]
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

// A unit file that went from unit_file to a file resource is that resource's:
// when both leave the config and the file is forgotten, the unit runs on.
func TestSystemdUnitFileForgotten(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const file = "/etc/systemd/system/tend-handed.service"
		h.fixture("true", "systemctl disable --now tend-handed; rm -f "+file+"; systemctl daemon-reload")
		h.apply(sleepService(h, "tend-handed", "10001"))
		g := h.graph(`
systemd_service "s" {
  name = "tend-handed"
}

file "unit" {
  path    = "` + file + `"
  content = "[Service]\nExecStart=/usr/bin/sleep 10001\n[Install]\nWantedBy=multi-user.target\n"
}`)
		if got := summary(h.apply(g)); got != "file.unit:create(adopt)" {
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

		fail("tend-fails")
		if got := h.sh("ls -A /etc/systemd/system /etc/systemd/system/multi-user.target.wants | grep tend-fails || true; systemctl show -p LoadState --value tend-fails"); got != "not-found\n" {
			t.Fatalf("left: %s", got)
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

// A unit in a user's service manager: the user lingers, so their manager runs
// without a login.
func TestUserService(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.user("tend-linger")
		h.fixture(`loginctl enable-linger tend-linger
uid=$(id -u tend-linger)
for i in $(seq 30); do test -S /run/user/$uid/systemd/private && break; sleep 1; done`,
			"loginctl disable-linger tend-linger; loginctl terminate-user tend-linger 2>/dev/null; sleep 1")
		h.as("tend-linger", `mkdir -p ~/.config/systemd/user && printf "[Service]\nExecStart=/usr/bin/sleep infinity\n[Install]\nWantedBy=default.target\n" > ~/.config/systemd/user/tend-user.service`)
		userctl := func() string {
			return h.as("tend-linger", "export XDG_RUNTIME_DIR=/run/user/$(id -u); systemctl --user daemon-reload; systemctl --user is-enabled tend-user; systemctl --user is-active tend-user || true")
		}
		if got := userctl(); got != "disabled\ninactive\n" {
			t.Fatalf("before: %q", got)
		}
		g := h.graph(`
systemd_service "mine" {
  name = "tend-user"
  user = "tend-linger"
}`)
		if got := summary(h.apply(g)); got != "systemd_service.mine:create" {
			t.Fatalf("got %s", got)
		}
		if got := userctl(); got != "enabled\nactive\n" {
			t.Fatalf("after apply: %q", got)
		}
		h.apply(h.graph(""))
		if got := userctl(); got != "enabled\nactive\n" {
			t.Fatalf("after removal: %q", got)
		}
	})
}
