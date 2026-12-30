// Package state stores what tend has done to a host: which resources it
// manages, whether it created or adopted each one, and what each looked like
// after the last apply. The state lives on the host it describes.
package state

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// DefaultDir is the root of all states and their lock on a host. Only the
// linker sets another: the e2e tests' tend for the Mac has one of its own
// (e2e/mac.StateDir).
var DefaultDir = "/var/lib/tend"

// DefaultName selects the state directly in the host's state directory.
const DefaultName = "default"

// A name is one path component. Keep it lowercase so that names also refer
// to distinct directories on case-insensitive filesystems.
var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,254}$`)

// ValidateName checks an explicit state name, including one from --state.
func ValidateName(name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("invalid state name %q: use 1 to 255 lowercase letters, digits, underscores or hyphens, starting with a letter or digit", name)
	}
	return nil
}

// Version is the state format version. A different version is refused.
const Version = 1

// Ownership says how a resource came under tend's management.
type Ownership string

const (
	// Owned: tend created it, or it was imported, so removing it from the
	// config deletes it.
	Owned Ownership = "owned"
	// Adopted: it was on the host before tend managed it, so removing it
	// from the config needs a decision: on_remove, or a removed block.
	Adopted Ownership = "adopted"
)

// Record is one managed resource as of the last apply.
type Record struct {
	Address   string    `json:"address"`
	Type      string    `json:"type"`
	ID        string    `json:"id"`
	Ownership Ownership `json:"ownership"`
	// Provider is the SHA-256 of the provider binary that last applied the
	// resource, or "" for one of tend's own types.
	Provider string `json:"provider,omitempty"`
	// Spec is the spec as of the last apply, with a digest in place of each
	// value that a provider marks sensitive.
	Spec json.RawMessage `json:"spec"`
	// Sensitive and Secrets say what in Spec is not printed, as those of
	// graph.Resource do.
	Sensitive []string `json:"sensitive,omitempty"`
	Secrets   []string `json:"secrets,omitempty"`
	// Observed is the resource's live state right after it was last applied.
	// A difference from the live state now means someone changed it by hand.
	Observed map[string]any `json:"observed"`
	// Data is what the resource's type keeps for deleting it.
	Data json.RawMessage `json:"data,omitempty"`
	// DependsOn is what the resource depended on or was triggered by, as
	// graph.Resource names it.
	DependsOn []string `json:"depends_on,omitempty"`
	// TriggeredBy is what triggered the resource as of the last apply: a change of
	// one of them fires the resource's trigger action, also when the config no
	// longer lists it. An apply that fails keeps what it was to drop.
	TriggeredBy []string `json:"triggered_by,omitempty"`
	// TriggerActions is graph.Resource's. One of TriggeredBy that is not in it
	// was recorded when the type had a single action.
	TriggerActions map[string]string `json:"trigger_actions,omitempty"`
	Lifecycle      graph.Lifecycle   `json:"lifecycle"`
	// Serial is the state's Serial when tend created or adopted the
	// resource. Removal goes in reverse of it, so changes that overlap on
	// the host, such as lines in one file, are deleted in the reverse order
	// of being made. In State.Forgotten it is the Serial at which the record
	// was forgotten.
	Serial int `json:"serial"`
}

// Due is the trigger action that is owed to a resource that tend manages, or is
// to adopt: a source that triggers it changed, and the action has not run since.
type Due struct {
	// Address is where the resource was in the config.
	Address string `json:"address"`
	// By has the sources, by their addresses.
	By map[string]Owed `json:"by"`
}

// Owed is what the change of one source asks for.
type Owed struct {
	// Action is the trigger action that it fires, "" for a type with one.
	Action string `json:"action,omitempty"`
	// Since is when the source first changed without the action after it.
	Since time.Time `json:"since"`
}

// State is the full record of one state on a host.
type State struct {
	Version int `json:"version"`
	// Serial increases with every save and every commit.
	Serial    int                `json:"serial"`
	Resources map[string]*Record `json:"resources"`
	// Deposed holds records that were replaced and still need deleting.
	Deposed []*Record `json:"deposed,omitempty"`
	// Forgotten holds the records that an apply forgot, until one is done. tend
	// manages none of them any more, but an apply that stops before leaves the
	// next one to know what no removal may take along. What a later record is of
	// is managed again, though it stays on this list as well.
	Forgotten []*Record `json:"forgotten,omitempty"`
	// Imports maps the addresses that `tend import` named, and the next
	// apply takes over, to the import's ID.
	Imports map[string]string `json:"imports,omitempty"`
	// Due holds the trigger actions that are owed, by "<type> <id>" of the
	// resource whose action it is: it can have no record yet, and while one is
	// replaced, its address stands for two. Owe and Settle change it.
	Due map[string]*Due `json:"due,omitempty"`
	// Listed holds, until an apply is done, what triggered the resources that one
	// is to make, by their addresses: the record of what such a resource replaces
	// can be gone before it has its own. A commit does not write it: Save does.
	Listed map[string]Triggers `json:"listed,omitempty"`
	// Providers has the source of each provider that the config declared at the
	// last apply, by its name.
	Providers map[string]string `json:"providers,omitempty"`
	// dues are the changes to Due that are not saved yet.
	dues []dueChange
}

// Triggers is what Record.TriggeredBy and Record.TriggerActions say.
type Triggers struct {
	By      []string          `json:"by"`
	Actions map[string]string `json:"actions,omitempty"`
}

// dueChange adds to what is owed to a resource, or, without Due, says that
// nothing is.
type dueChange struct {
	To  string `json:"to"` // "<type> <id>"
	Due *Due   `json:"due"`
}

func (st *State) changeDue(ch dueChange) {
	if ch.Due == nil {
		delete(st.Due, ch.To)
		return
	}
	if st.Due == nil {
		st.Due = map[string]*Due{}
	}
	due := &Due{Address: ch.Due.Address, By: map[string]Owed{}}
	if was := st.Due[ch.To]; was != nil {
		maps.Copy(due.By, was.By)
	}
	maps.Copy(due.By, ch.Due.By)
	st.Due[ch.To] = due
}

// Owe notes that a resource, "<type> <id>" at addr, is owed what the change of
// source asks for. What the source asked for earlier is owed since then. The
// next Commit or Save writes it.
func (st *State) Owe(to, addr, source string, owed Owed) {
	if due := st.Due[to]; due != nil {
		if was, ok := due.By[source]; ok && was.Since.Before(owed.Since) {
			owed.Since = was.Since
		}
	}
	ch := dueChange{to, &Due{addr, map[string]Owed{source: owed}}}
	st.changeDue(ch)
	st.dues = append(st.dues, ch)
}

// Settle notes that nothing is owed to a resource, "<type> <id>", any more. The
// next Commit or Save writes it.
func (st *State) Settle(to string) {
	if st.Due[to] == nil {
		return
	}
	ch := dueChange{To: to}
	st.changeDue(ch)
	st.dues = append(st.dues, ch)
}

// Store reads and writes the state in one directory: state.json, the whole
// state, and state.journal, the changes committed since state.json was
// written, one JSON line each.
type Store struct {
	// Dir holds this state's records, provider binaries and resource data.
	Dir  string
	root string
	name string
}

// NewStore selects a state under root. An empty root means DefaultDir.
// The default state (name "" or "default") lives directly in root, and all
// states under root use its lock.
func NewStore(root, name string) (Store, error) {
	root = cmp.Or(root, DefaultDir)
	if name == "" || name == DefaultName {
		return Store{Dir: root}, nil
	}
	if err := ValidateName(name); err != nil {
		return Store{}, err
	}
	return Store{Dir: filepath.Join(root, "states", name), root: root, name: name}, nil
}

// Name identifies the state in a saved plan. It is empty for the default state.
func (s Store) Name() string { return s.name }

func (s Store) path() string { return filepath.Join(s.Dir, "state.json") }

func (s Store) journal() string { return filepath.Join(s.Dir, "state.journal") }

// change is one line of the journal: the records it sets, nil for one it
// removes, the deposed records after it, the record it forgets, and what it
// changes about State.Due, in order.
type change struct {
	Serial    int                `json:"serial"`
	Resources map[string]*Record `json:"resources"`
	Deposed   []*Record          `json:"deposed"`
	Forgotten *Record            `json:"forgotten,omitempty"`
	Due       []dueChange        `json:"due,omitempty"`
}

// DataDir is where resource types keep records of their own that reading
// the host needs, such as archive's manifests.
func (s Store) DataDir() string { return filepath.Join(s.Dir, "data") }

// Load reads the state, returning an empty state when none exists yet.
func (s Store) Load() (*State, error) {
	st := State{Version: Version}
	raw, err := os.ReadFile(s.path())
	switch {
	case err == nil:
		if err := json.Unmarshal(raw, &st); err != nil {
			return nil, fmt.Errorf("parse %s: %w", s.path(), err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("read state: %w", err)
	}
	if st.Version != Version {
		return nil, fmt.Errorf("%s has state version %d; this tend reads version %d", s.path(), st.Version, Version)
	}
	if st.Resources == nil {
		st.Resources = map[string]*Record{}
	}
	if err := s.replay(&st); err != nil {
		return nil, err
	}
	return &st, nil
}

// replay applies the journal's changes to st. A change state.json already
// holds (a serial not above st's) is skipped, and a last line without its
// newline was cut short before its commit returned: it is not a change.
func (s Store) replay(st *State) error {
	f, err := os.Open(s.journal())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read state: %w", err)
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read state: %w", err)
		}
		var ch change
		if err := json.Unmarshal(line, &ch); err != nil {
			return fmt.Errorf("parse %s: %w", s.journal(), err)
		}
		if ch.Serial <= st.Serial {
			continue
		}
		for addr, rec := range ch.Resources {
			if rec == nil {
				delete(st.Resources, addr)
			} else {
				st.Resources[addr] = rec
			}
		}
		if ch.Forgotten != nil {
			st.Forgotten = append(st.Forgotten, ch.Forgotten)
		}
		for _, due := range ch.Due {
			st.changeDue(due)
		}
		st.Serial, st.Deposed = ch.Serial, ch.Deposed
	}
}

// Commit saves the records at addrs as st holds them, removed when st has
// none, st's deposed records and what changed in its Due, by appending them to
// the journal: saving after each resource costs what changed, not the whole
// state.
func (s Store) Commit(st *State, addrs ...string) error { return s.commit(st, nil, addrs...) }

// Forget adds rec, which st no longer manages, to its forgotten records, and
// commits that.
func (s Store) Forget(st *State, rec *Record) error {
	forgotten := *rec
	forgotten.Serial = st.Serial
	st.Forgotten = append(st.Forgotten, &forgotten)
	return s.commit(st, &forgotten, rec.Address)
}

func (s Store) commit(st *State, forgotten *Record, addrs ...string) error {
	st.Serial++
	ch := change{Serial: st.Serial, Resources: map[string]*Record{}, Deposed: st.Deposed, Forgotten: forgotten, Due: st.dues}
	for _, a := range addrs {
		ch.Resources[a] = st.Resources[a]
	}
	raw, err := json.Marshal(ch)
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	f, err := os.OpenFile(s.journal(), os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	if err := dropTorn(f); err != nil {
		f.Close()
		return fmt.Errorf("write state: %w", err)
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		f.Close()
		return fmt.Errorf("write state: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("write state: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	st.dues = nil
	return nil
}

// dropTorn truncates the journal after its last newline: a line cut short
// by a crash was never committed, and the next one must start on a line of
// its own.
func dropTorn(f *os.File) error {
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return err
	}
	last := make([]byte, 1)
	if _, err := f.ReadAt(last, fi.Size()-1); err != nil || last[0] == '\n' {
		return err
	}
	all, err := io.ReadAll(io.NewSectionReader(f, 0, fi.Size()))
	if err != nil {
		return err
	}
	return f.Truncate(int64(bytes.LastIndexByte(all, '\n') + 1))
}

// Save writes the whole state atomically, increments its serial, and
// empties the journal.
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
	st.dues = nil
	// state.json now holds every change in the journal, and a higher
	// serial: should this removal not happen, Load skips them.
	if err := os.Remove(s.journal()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("write state: %w", err)
	}
	return nil
}

// Lock takes the host-wide lock, so only one tend run changes a host at a
// time. It fails at once instead of waiting if another run holds it.
func (s Store) Lock() (unlock func(), err error) {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", needsRoot(err))
	}
	f, err := os.OpenFile(filepath.Join(cmp.Or(s.root, s.Dir), "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock: %w", needsRoot(err))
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

// needsRoot adds to err, of a user who may not reach the state, what tend needs:
// every run starts here, so it is where one without root ends.
func needsRoot(err error) error {
	if errors.Is(err, os.ErrPermission) && os.Geteuid() != 0 {
		return fmt.Errorf("%w: tend needs root, so run it with sudo", err)
	}
	return err
}
