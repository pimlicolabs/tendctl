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

func TestAdoptedServiceIsRestored(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		// A service set up by hand, enabled and running.
		h.fixture(`printf '[Service]\nExecStart=/usr/bin/sleep infinity\n[Install]\nWantedBy=multi-user.target\n' > /etc/systemd/system/tend-fixture.service && systemctl daemon-reload && systemctl enable --now tend-fixture 2>/dev/null`,
			"systemctl disable --now tend-fixture 2>/dev/null; rm -f /etc/systemd/system/tend-fixture.service; systemctl daemon-reload")
		g := h.graph(`
systemd_service "fixture" {
  name    = "tend-fixture"
  enabled = false
  running = false
}`)
		if got := summary(h.apply(g)); got != "systemd_service.fixture:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("systemctl is-enabled tend-fixture; systemctl is-active tend-fixture || true"); got != "disabled\ninactive\n" {
			t.Fatalf("state: %q", got)
		}
		h.apply(h.graph(""))
		if got := h.sh("systemctl is-enabled tend-fixture; systemctl is-active tend-fixture"); got != "enabled\nactive\n" {
			t.Fatalf("not restored: %q", got)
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
		if got := summary(h.apply(g)); got != "systemd_service.mine:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := userctl(); got != "enabled\nactive\n" {
			t.Fatalf("after apply: %q", got)
		}
		h.apply(h.graph(""))
		if got := userctl(); got != "disabled\ninactive\n" {
			t.Fatalf("not restored: %q", got)
		}
	})
}
