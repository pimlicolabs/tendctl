package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// TestConfigs loads the configs of this example with the provider's schema, as
// tend validate does.
func TestConfigs(t *testing.T) {
	schema, err := exec.Command("go", "run", ".", "schema").Output()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "schema.json"), schema, 0o600); err != nil {
		t.Fatal(err)
	}
	release, err := provider.OpenRelease("redis", dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("APP_REDIS_PASSWORD", "secret")
	for _, configDir := range []string{"config", "test"} {
		res, diags := config.Load(config.Options{
			Dirs:      []string{configDir},
			Registry:  resources.Registry(),
			Providers: target.Providers{"redis": release}.Types,
		})
		if diags.HasErrors() {
			t.Errorf("%s: %v", configDir, diags)
		} else if err := res.Graph.Validate(); err != nil {
			t.Errorf("%s: %v", configDir, err)
		}
	}
}
