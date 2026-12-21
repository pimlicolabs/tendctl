package e2e

import (
	"context"
	"os"
	"strings"
	"testing"
)

// planFails plans src on h and fails the test unless the plan fails with
// an error holding every one of want.
func planFails(t *testing.T, h *host, src string, want []string, extra ...string) {
	t.Helper()
	_, err := h.target.Plan(context.Background(), h.graph(src, extra...))
	if err == nil {
		t.Fatal("the plan succeeded")
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("err = %v, want %q in it", err, w)
		}
	}
}

func TestAptPackageNeedsDebian(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		planFails(t, h, `
apt_package "hello" {
  name = "hello"
}`, []string{"apt_package works only on the debian family, and this host is ", `guard it with when = host.os.family == "debian"`})
	})
}

func TestAptRepositoryNeedsDebian(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		key, err := os.ReadFile("testdata/github-cli.asc")
		if err != nil {
			t.Fatal(err)
		}
		planFails(t, h, `
apt_repository "github_cli" {
  name  = "github-cli"
  url   = "https://cli.github.com/packages"
  suite = "stable"
  key   = file("github-cli.asc")
}`, []string{"apt_repository works only on the debian family, and this host is ", `guard it with when = host.os.family == "debian"`}, "github-cli.asc", string(key))
	})
}
