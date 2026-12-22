package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// refused plans g, which must fail with want in the error.
func (h *host) refused(g *graph.Graph, want string) {
	h.t.Helper()
	if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), want) {
		h.t.Fatalf("plan: %v, want %q", err, want)
	}
}

// Two resources of different types that write one file are refused: they
// would rewrite each other on every apply. A record of one of them whose
// path the other takes over leaves the other's file in place.
func TestTwoTypesWriteOneFile(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.supervisor()
		_, path := supervisorFiles(h, "tend-web")
		file := func(path, seconds string) string {
			return `
file "web" {
  path    = "` + path + `"
  content = "[program:tend-web]\ncommand=/bin/sleep ` + seconds + `\n"
  lifecycle {
    on_remove = "delete"
  }
}`
		}
		program := func(name string) string {
			return `
supervisor_program "web" {
  name    = "` + name + `"
  command = "/bin/sleep 5555"
  lifecycle {
    on_remove = "delete"
  }
}`
		}
		both := h.graph(file(path, "4444") + program("tend-web"))
		h.refused(both, "file.web and supervisor_program.web both manage "+path+": keep one")
		if h.exists(path) {
			t.Fatal("a refused plan wrote the file")
		}

		// From one type to the other in one apply.
		h.apply(h.graph(file(path, "4444")))
		h.refused(both, "both manage "+path)
		h.apply(h.graph(program("tend-web")))

		// The program takes the path of a file that moves: h.apply checks
		// that removing the file's old path, after that, leaves it alone.
		h.apply(h.graph(file(path, "4444")))
		h.apply(h.graph(file("/etc/tend-elsewhere", "4444") + program("tend-web")))
		if got := h.sh("cat " + path); !strings.Contains(got, "sleep 5555") {
			t.Fatalf("the program's file: %q", got)
		}
		if got := h.programStates("tend-web"); !slices.Equal(got, []string{"STARTING"}) && !slices.Equal(got, []string{"RUNNING"}) {
			t.Fatalf("states %q", got)
		}

		// The same the other way round: a program renamed while a file
		// takes its old path.
		h.apply(h.graph(program("tend-web")))
		h.apply(h.graph(file(path, "4444") + program("tend-web2")))
		if got := h.sh("cat " + path); !strings.Contains(got, "sleep 4444") {
			t.Fatalf("the file: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("not deleted")
		}
	})
}

// A file resource and a symlink or a download at one path are refused, and
// so is a file at a drop-in another type writes; a resource that edits part
// of the file is not.
func TestOneFileOneWriter(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		file := func(path string) string {
			return `
file "f" {
  path    = "` + path + `"
  content = "a\n"
}`
		}
		for path, other := range map[string]string{
			"/etc/tend-one": `
symlink "x" {
  path   = "/etc/tend-one"
  target = "/etc/hosts"
}`,
			"/etc/tend-two": `
download "x" {
  path = "/etc/tend-two"
  url  = "https://example.com/"
}`,
			"/etc/sysctl.d/tend-vm.swappiness.conf": `
sysctl "x" {
  key   = "vm.swappiness"
  value = "10"
}`,
			"/etc/hostname": `
hostname "x" {
  name = "tend"
}`,
			"/etc/tend-three": `
directory "x" {
  path = "/etc/tend-three"
}`,
		} {
			h.refused(h.graph(file(path)+other), "both manage "+path+": keep one")
		}
		h.apply(h.graph(file("/etc/tend-one") + `
file_line "x" {
  path       = "/etc/tend-one"
  line       = "a"
  depends_on = [file.f]
}`))
	})
}

// A sysctl whose key changes leaves its old drop-in to the file resource
// that takes that over.
func TestDropInTakenOver(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		swappiness, pressure := strings.TrimSpace(h.sh("sysctl -n vm.swappiness")), strings.TrimSpace(h.sh("sysctl -n vm.vfs_cache_pressure"))
		// The file resource adopts the drop-in, so the end of the test leaves it.
		h.fixture("true", "rm -f /etc/sysctl.d/tend-vm.swappiness.conf && sysctl -w vm.swappiness="+swappiness+" vm.vfs_cache_pressure="+pressure)
		tuned := func(key string) string {
			return `
sysctl "x" {
  key   = "` + key + `"
  value = "77"
}`
		}
		h.apply(h.graph(tuned("vm.swappiness")))
		h.apply(h.graph(`
file "f" {
  path    = "/etc/sysctl.d/tend-vm.swappiness.conf"
  content = "# mine\n"
}` + tuned("vm.vfs_cache_pressure")))
		if got := h.sh("cat /etc/sysctl.d/tend-vm.swappiness.conf"); got != "# mine\n" {
			t.Fatalf("the drop-in: %q", got)
		}
	})
}
