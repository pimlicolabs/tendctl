package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resources"
)

// TestConfigs loads the configs of this example with the provider's schema, as
// tend validate does.
func TestConfigs(t *testing.T) {
	schema, err := exec.Command("go", "run", ".", "schema").Output()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tend-redis-schema.json"), schema, 0o600); err != nil {
		t.Fatal(err)
	}
	release, err := provider.OpenRelease("redis", dir)
	if err != nil {
		t.Fatal(err)
	}
	providers := &provider.Releases{Overrides: map[string]*provider.Release{"redis": release}}
	t.Setenv("APP_REDIS_PASSWORD", "secret")
	for _, configDir := range []string{"config", "test"} {
		res, diags := config.Load(config.Options{
			Dirs:      []string{configDir},
			Registry:  resources.Registry(),
			Providers: providers.Types(t.Context()),
		})
		if diags.HasErrors() {
			t.Errorf("%s: %v", configDir, diags)
		} else if err := res.Graph.Validate(); err != nil {
			t.Errorf("%s: %v", configDir, err)
		}
	}
}
