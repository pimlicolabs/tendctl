// Package state stores what tend has done to a host: which resources it
// manages, whether it created or adopted each one, and what each looked like
// after the last apply. The state lives on the host it describes.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// DefaultDir is where state, the lock, backups and type data live on a host.
const DefaultDir = "/var/lib/tend"

// Version is the state format version. A different version is refused.
const Version = 1

// Ownership says how a resource came under tend's management.
type Ownership string

const (
	// Owned: tend created it, so removing it from config deletes it.
	Owned Ownership = "owned"
	// Adopted: it existed before tend managed it, so removing it from config
	// restores what was there.
	Adopted Ownership = "adopted"
)

// Record is one managed resource as of the last apply.
type Record struct {
	Address   string          `json:"address"`
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Ownership Ownership       `json:"ownership"`
	Spec      json.RawMessage `json:"spec"`
	// Observed is the resource's live state right after it was last applied.
	// A difference from the live state now means someone changed it by hand.
	Observed map[string]any `json:"observed"`
	// Data is resource-type-specific undo information, such as a backup path.
	Data      json.RawMessage `json:"data,omitempty"`
	DependsOn []string        `json:"depends_on,omitempty"`
	// Triggers is the resource's triggers as of the last apply: removing
	// one of them fires the resource's trigger action.
	Triggers  []string        `json:"triggers,omitempty"`
	Lifecycle graph.Lifecycle `json:"lifecycle"`
	// Serial is the state's Serial when tend created or adopted the
	// resource. Removal goes in reverse of it, so changes that overlap on
	// the host, such as lines in one file, are undone in the reverse order
	// of being made.
	Serial int `json:"serial"`
}

// State is the full state of one host.
type State struct {
	Version int `json:"version"`
	// Serial increases with every save.
	Serial    int                `json:"serial"`
	Resources map[string]*Record `json:"resources"`
	// Deposed holds records that were replaced and still need deleting.
	Deposed []*Record `json:"deposed,omitempty"`
}

// Store reads and writes the state in one directory.
type Store struct {
	Dir string
}

func (s Store) path() string { return filepath.Join(s.Dir, "state.json") }

// BackupDir is where resources keep copies of what they adopted.
func (s Store) BackupDir() string { return filepath.Join(s.Dir, "backups") }

// DataDir is where resource types keep records of their own that reading
// the host needs, such as archive's manifests.
func (s Store) DataDir() string { return filepath.Join(s.Dir, "data") }

// Load reads the state, returning an empty state when none exists yet.
func (s Store) Load() (*State, error) {
	raw, err := os.ReadFile(s.path())
	if errors.Is(err, os.ErrNotExist) {
		return &State{Version: Version, Resources: map[string]*Record{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state: %w", err)
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("parse %s: %w", s.path(), err)
	}
	if st.Version != Version {
		return nil, fmt.Errorf("%s has state version %d; this tend reads version %d", s.path(), st.Version, Version)
	}
	if st.Resources == nil {
		st.Resources = map[string]*Record{}
	}
	return &st, nil
}

// Save writes the state atomically and increments its serial.
func (s Store) Save(st *State) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	st.Serial++
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	tmp, err := os.CreateTemp(s.Dir, ".state-*.json")
	if err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("write state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("write state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.path()); err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	return nil
}

// Lock takes the host-wide lock, so only one tend run changes a host at a
// time. It fails at once instead of waiting if another run holds it.
func (s Store) Lock() (unlock func(), err error) {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(s.Dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("another tend run holds the lock on this host")
		}
		return nil, fmt.Errorf("lock: %w", err)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
