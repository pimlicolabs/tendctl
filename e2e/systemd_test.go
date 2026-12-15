package e2e

import (
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// A small service: python's HTTP server, serving a directory with a file
// that triggers a restart when it changes.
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
    Description=tend test web server

    [Service]
    ExecStart=/usr/bin/python3 -m http.server 8099 --directory ${directory.www.path}

    [Install]
    WantedBy=multi-user.target
  EOT
  triggers  = [file.page]
}`)
}

func TestSystemdServiceLifecycle(t *testing.T) {
	h := newSSHHost(t)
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
}

func TestAdoptedServiceIsRestored(t *testing.T) {
	h := newSSHHost(t)
	// cron ships with Ubuntu, enabled and running.
	g := h.graph(`
systemd_service "cron" {
  name    = "cron"
  enabled = false
  running = false
}`)
	if got := summary(h.apply(g)); got != "systemd_service.cron:create(adopt)" {
		t.Fatalf("got %s", got)
	}
	if got := h.sh("systemctl is-enabled cron; systemctl is-active cron || true"); got != "disabled\ninactive\n" {
		t.Fatalf("state: %q", got)
	}
	h.apply(h.graph(""))
	if got := h.sh("systemctl is-enabled cron; systemctl is-active cron"); got != "enabled\nactive\n" {
		t.Fatalf("not restored: %q", got)
	}
}
