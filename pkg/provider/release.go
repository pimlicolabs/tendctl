package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// sumsFile has the SHA-256 of every other file of a release, as sha256sum prints
// them. A config names the hash of this file, which so covers them all.
const sumsFile = "SHA256SUMS"

// schemaFile is the file of a release with what the provider called name prints
// for "schema".
func schemaFile(name string) string { return "tend-" + name + "-schema.json" }

// Release is a provider in a release: a directory with tend-<name>-schema.json and
// a binary tend-<name>-<os>-<arch> for each platform. Other providers can be in the
// same directory.
type Release struct {
	Dir    string
	Schema Schema

	// For one that is downloaded, fetch gets a file of it that is not in Dir
	// yet, and sums has what each must be.
	fetch func(ctx context.Context, file string) ([]byte, error)
	sums  map[string]string
	mu    sync.Mutex // of what is in Dir
}

// OpenRelease reads the release of the provider called name in dir. It has all
// its files, and needs no SHA256SUMS.
func OpenRelease(name, dir string) (*Release, error) {
	r := &Release{Dir: dir}
	return r, r.open(context.Background(), name)
}

// open reads the schema.
func (r *Release) open(ctx context.Context, name string) error {
	path, err := r.file(ctx, schemaFile(name))
	if r.fetch != nil && errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the release has no provider %s: %w", name, err)
	}
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &r.Schema); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := r.Schema.check(); err != nil {
		return err
	}
	if r.Schema.Name != name {
		return fmt.Errorf("%s is of the provider %s", path, r.Schema.Name)
	}
	return nil
}

// Types are the provider's types, for evaluating a config: nothing runs.
func (r *Release) Types() (resource.Registry, error) {
	return r.Schema.registry(func(_ Type, spec reflect.Type) resource.Operations { return described{spec: spec} })
}

// ErrNoBinary means that a release has nothing for the host's platform.
var ErrNoBinary = errors.New("no binary for this platform")

// noBinary is an ErrNoBinary that says more.
type noBinary string

func (e noBinary) Error() string { return string(e) }
func (e noBinary) Unwrap() error { return ErrNoBinary }

// Binary returns the path of the provider's binary for a host, or ErrNoBinary.
func (r *Release) Binary(ctx context.Context, goos, goarch string) (string, error) {
	if goos == "darwin" { // as every type of a provider (resource.Portable)
		return "", noBinary(fmt.Sprintf("the provider %s does not work on macOS: guard its resources with when = host.os.family != \"macos\"", r.Schema.Name))
	}
	path, err := r.file(ctx, fmt.Sprintf("tend-%s-%s-%s", r.Schema.Name, goos, goarch))
	if errors.Is(err, os.ErrNotExist) {
		return "", noBinary(fmt.Sprintf("provider %s has no binary for %s/%s: %v", r.Schema.Name, goos, goarch, err))
	}
	if err != nil {
		return "", fmt.Errorf("provider %s: %w", r.Schema.Name, err)
	}
	return path, nil
}

// missing is an os.ErrNotExist that says what is not there.
type missing string

func (e missing) Error() string { return string(e) }
func (e missing) Unwrap() error { return os.ErrNotExist }

// file returns the path of a file of the release, once it is there, or an error
// that wraps os.ErrNotExist when the release has none of that name.
func (r *Release) file(ctx context.Context, name string) (string, error) {
	path := filepath.Join(r.Dir, name)
	if r.fetch == nil {
		_, err := os.Stat(path)
		return path, err
	}
	sum, ok := r.sums[name]
	if !ok {
		return "", missing(fmt.Sprintf("its %s does not list %s", sumsFile, name))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if content, err := os.ReadFile(path); err == nil && Sum(content) == sum {
		return path, nil
	}
	content, err := r.fetch(ctx, name)
	if err != nil {
		return "", err
	}
	if got := Sum(content); got != sum {
		return "", wrongSum{name, got, sum}
	}
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return "", err
	}
	return path, writeFile(path, content, 0o600)
}

// wrongSum is why a file that was downloaded is not used.
type wrongSum struct{ file, got, want string }

func (e wrongSum) Error() string {
	return fmt.Sprintf("%s has the SHA-256 %s, and must have %s", e.file, e.got, e.want)
}

// readSums reads the text of a SHA256SUMS.
func readSums(text string) (map[string]string, error) {
	sums := map[string]string{}
	for line := range strings.Lines(text) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		// sha256sum marks the name of a file that it read as binary with a *.
		if len(fields) != 2 || !isSum(fields[0]) {
			return nil, fmt.Errorf("its %s has a line that is no hash and file name: %q", sumsFile, strings.TrimSpace(line))
		}
		sums[strings.TrimPrefix(fields[1], "*")] = fields[0]
	}
	return sums, nil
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
