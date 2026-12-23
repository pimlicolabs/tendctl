package provider

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// Secret is the type of a spec's attribute that no plan and no state may hold,
// such as a password. The state keeps its digest in its place, which is what a
// spec read back from the state has: see Kept.
type Secret string

const digestPrefix = "hmac:"

// Kept reports whether s is the digest of a value that is known no more. A
// type's Read, given one, observes it as it is when it cannot tell whether the
// host still has the value; its Delete must do without the value.
func (s Secret) Kept() bool { return strings.HasPrefix(string(s), digestPrefix) }

// Digest stands for a secret value in what a type observes. It is the same for
// the same value on one host, and useless elsewhere for guessing the value: it
// is made with a random key that only root can read there.
func Digest(c *resource.Ctx, value string) (string, error) {
	key, err := c.Keep("provider digest key", func() (string, error) { return digestKey(c.DataDir) })
	if err != nil {
		return "", fmt.Errorf("the key for digests of secrets: %w", err)
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(value))
	return digestPrefix + hex.EncodeToString(mac.Sum(nil)[:16]), nil
}

// digestKey reads the host's key, and makes one the first time.
func digestKey(dir string) (string, error) {
	path := filepath.Join(dir, "digest-key")
	key, err := os.ReadFile(path)
	if err == nil && len(key) != sha256.Size {
		return "", fmt.Errorf("%s is damaged", path)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return string(key), err
	}
	key = make([]byte, sha256.Size)
	rand.Read(key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return string(key), writeFile(path, key, 0o600)
}

// writeFile writes a file that is there whole or not at all, also after a
// crash.
func writeFile(path string, content []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(content)
	err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
