package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Binary is a provider's binary on the host.
type Binary struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	// Path is where the binary was put for the agent to take.
	Path string `json:"-"`
}

// Host keeps the provider binaries of a host, each under its SHA-256.
type Host struct {
	Dir     string
	DataDir string // resource.Ctx.DataDir of the types
}

func (h Host) path(sum string) string { return filepath.Join(h.Dir, sum) }

// Install takes b into the host's directory, once it is what it should be.
func (h Host) Install(b Binary) error {
	if _, err := os.Stat(h.path(b.SHA256)); err == nil {
		return nil
	}
	content, err := os.ReadFile(b.Path)
	if err != nil {
		return err
	}
	if sum := Sum(content); sum != b.SHA256 {
		return fmt.Errorf("%s has the SHA-256 %s, not %s", b.Path, sum, b.SHA256)
	}
	if err := os.MkdirAll(h.Dir, 0o700); err != nil {
		return err
	}
	return writeFile(h.path(b.SHA256), content, 0o700)
}

// Sum is the SHA-256 of a binary, in hexadecimal.
func Sum(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// sums holds the Sum of the files SumFile has read, for as long as a file keeps
// its size and time.
var sums = struct {
	sync.Mutex
	of map[sumKey]string
}{of: map[sumKey]string{}}

type sumKey struct {
	path string
	size int64
	mod  time.Time
}

// SumFile is Sum of the file at path. The file is read once, by one caller at
// a time: every host of a fleet gets the same binaries, and each takes a
// moment to hash.
func SumFile(path string) (string, error) {
	sums.Lock()
	defer sums.Unlock()
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	key := sumKey{path, info.Size(), info.ModTime()}
	if sum, ok := sums.of[key]; ok {
		return sum, nil
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sums.of[key] = Sum(content)
	return sums.of[key], nil
}

// Start runs the installed provider with that SHA-256.
func (h Host) Start(sum string) (*Process, error) {
	if _, err := os.Stat(h.path(sum)); err != nil {
		return nil, err
	}
	return start(h.path(sum), sum, h.DataDir)
}

// Prune deletes every installed binary that needed does not have.
func (h Host) Prune(needed map[string]bool) error {
	entries, err := os.ReadDir(h.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	for _, e := range entries {
		if !needed[e.Name()] {
			err = errors.Join(err, os.Remove(h.path(e.Name())))
		}
	}
	return err
}
