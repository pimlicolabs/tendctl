package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/resources"
)

// providersDir holds tend's own providers, one directory each.
const providersDir = "../../providers"

// docType is the documentation of a resource type.
type docType struct {
	resource.TypeSchema
	// Provider is the provider that has the type, or empty for tend itself.
	Provider string
}

// providers returns the types of tend's own providers, by provider.
var providers = sync.OnceValues(func() (map[string]resource.Registry, error) {
	entries, err := os.ReadDir(providersDir)
	if err != nil {
		return nil, err
	}
	out := map[string]resource.Registry{}
	for _, e := range entries {
		if e.IsDir() {
			if out[e.Name()], err = providerTypes(e.Name()); err != nil {
				return nil, fmt.Errorf("provider %s: %w", e.Name(), err)
			}
		}
	}
	return out, nil
})

// providerTypes reads a provider's types as tend does, from its schema.
func providerTypes(name string) (resource.Registry, error) {
	cmd := exec.Command("go", "run", "./"+name, "schema")
	cmd.Dir, cmd.Stderr = providersDir, os.Stderr
	schema, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "tend-docs-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "tend-"+name+"-schema.json"), schema, 0o644); err != nil {
		return nil, err
	}
	release, err := provider.OpenRelease(name, dir)
	if err != nil {
		return nil, err
	}
	return release.Types()
}

// docTypes returns every resource type, of tend and of its providers.
func docTypes() ([]docType, error) {
	var out []docType
	for _, s := range resources.Registry().Schemas() {
		out = append(out, docType{TypeSchema: s})
	}
	byProvider, err := providers()
	if err != nil {
		return nil, err
	}
	for name, reg := range byProvider {
		for _, s := range reg.Schemas() {
			out = append(out, docType{s, name})
		}
	}
	return out, nil
}
