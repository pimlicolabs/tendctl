package target

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
)

// TestBinaries: the host gets every provider that the config declares. One that
// has nothing for the platform is missed only by a resource of its types.
func TestBinaries(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"tend-acme-schema.json": fmt.Sprintf(`{"protocol": %d, "name": "acme", "types": [{"name": "acme_thing", "attributes": []}]}`, provider.Protocol),
		"tend-acme-linux-amd64": "binary",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	declared := []graph.Provider{{Name: "acme", Source: "./acme", Dir: dir}}
	idle := &graph.Graph{Providers: declared}
	busy := &graph.Graph{Providers: declared, Resources: []graph.Resource{{Type: "acme_thing", Name: "x"}}}
	for _, c := range []struct {
		g            *graph.Graph
		goos, goarch string
		want         int
		missing      bool
	}{
		{idle, "linux", "amd64", 1, false},
		{busy, "linux", "amd64", 1, false},
		{idle, "linux", "arm64", 0, false},
		{busy, "linux", "arm64", 0, true},
		{idle, "darwin", "arm64", 0, false},
		{busy, "darwin", "arm64", 0, true},
	} {
		got, err := binaries(t.Context(), &provider.Releases{}, c.g, c.goos, c.goarch)
		if len(got) != c.want || errors.Is(err, provider.ErrNoBinary) != c.missing || err != nil && !c.missing {
			t.Errorf("%s/%s with %d resources: %v, %v", c.goos, c.goarch, len(c.g.Resources), got, err)
		}
	}
	if _, err := binaries(t.Context(), nil, idle, "linux", "amd64"); err == nil || !strings.HasPrefix(err.Error(), "provider acme: ") {
		t.Errorf("without releases: %v", err)
	}
}
