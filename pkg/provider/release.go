package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// Release is the directory of a provider's release: schema.json, and a binary
// tend-<name>-<os>-<arch> for each platform.
type Release struct {
	Dir    string
	Schema Schema
}

// OpenRelease reads the release of the provider called name in dir.
func OpenRelease(name, dir string) (*Release, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "schema.json"))
	if err != nil {
		return nil, err
	}
	r := &Release{Dir: dir}
	if err := json.Unmarshal(raw, &r.Schema); err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Join(dir, "schema.json"), err)
	}
	if err := r.Schema.check(); err != nil {
		return nil, err
	}
	if r.Schema.Name != name {
		return nil, fmt.Errorf("%s has the provider %s", dir, r.Schema.Name)
	}
	return r, nil
}

// Types are the provider's types, for evaluating a config: nothing runs.
func (r *Release) Types() (resource.Registry, error) {
	return r.Schema.registry(func(_ Type, spec reflect.Type) resource.Operations { return described{spec: spec} })
}

// Binary returns the path of the provider's binary for a host.
func (r *Release) Binary(goos, goarch string) (string, error) {
	if goos == "darwin" { // as every type of a provider (resource.Portable)
		return "", fmt.Errorf("the provider %s does not work on macOS: guard its resources with when = host.os.family != \"macos\"", r.Schema.Name)
	}
	path := filepath.Join(r.Dir, fmt.Sprintf("tend-%s-%s-%s", r.Schema.Name, goos, goarch))
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("provider %s has no binary for %s/%s: %s is missing", r.Schema.Name, goos, goarch, path)
	} else if err != nil {
		return "", err
	}
	return path, nil
}

// described decodes specs by the schema alone. A config needs no more: what
// else the provider checks, it checks on the host when it plans.
type described struct {
	resource.Operations // nil: nothing else is called
	spec                reflect.Type
}

func (d described) Decode(raw json.RawMessage) (any, error) {
	s := reflect.New(d.spec).Interface()
	return s, json.Unmarshal(raw, s)
}
