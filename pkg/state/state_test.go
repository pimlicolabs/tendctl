package state

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func rec(addr string) *Record {
	return &Record{Address: addr, Type: "kv", ID: addr, Ownership: Owned, Spec: []byte(`{"key":"` + addr + `"}`)}
}

// addrs lists the state's resources, then its deposed and forgotten records.
func addrs(t *testing.T, s Store) string {
	t.Helper()
	st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for a := range st.Resources {
		out = append(out, a)
	}
	slices.Sort(out)
	for _, r := range st.Deposed {
		out = append(out, "deposed "+r.Address)
	}
	for _, r := range st.Forgotten {
		out = append(out, "forgotten "+r.Address)
	}
	return strings.Join(out, " ")
}

func TestStateNames(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "/foo", "../apps", "foo/bar", "foo bar", "-foo", "Apps", "apps\n", "a;b", strings.Repeat("a", 256)} {
		if ValidateName(bad) == nil {
			t.Errorf("accepted --state %q", bad)
		}
		if _, err := NewStore(t.TempDir(), bad); bad != "" && err == nil {
			t.Errorf("opened state %q", bad)
		}
	}
}

func TestNamedStores(t *testing.T) {
	root := t.TempDir()
	store := func(name string) Store {
		t.Helper()
		s, err := NewStore(root, name)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	base, app, other := store("default"), store("app_2-prod"), store("other")
	if base != store("") || base != (Store{Dir: root}) || app.Dir != filepath.Join(root, "states", "app_2-prod") {
		t.Fatalf("default %+v, named %+v", base, app)
	}
	for _, s := range []Store{base, app, other} {
		unlock, err := s.Lock()
		if err != nil {
			t.Fatal(err)
		}
		for _, second := range []Store{base, app, other} {
			if release, err := second.Lock(); err == nil {
				release()
				t.Errorf("%s and %s ran together", s.Dir, second.Dir)
			} else if !strings.Contains(err.Error(), "another tend run") {
				t.Error(err)
			}
		}
		unlock()
	}
	st, err := app.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Resources["x"] = rec("x")
	if err := app.Commit(st, "x"); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		if addrs(t, app) != "x" || addrs(t, base) != "" || addrs(t, other) != "" {
			t.Fatal("a record escaped its state")
		}
	}
	check()
	if err := app.Save(st); err != nil {
		t.Fatal(err)
	}
	check()
}

// A user who may not reach the state is told to use sudo, whether tend ran here
// before or not. Any other failure says nothing of it.
func TestLockNeedsRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may reach every state")
	}
	parent := t.TempDir()
	dir := filepath.Join(parent, "tend")
	if err := os.Mkdir(dir, 0); err != nil {
		t.Fatal(err)
	}
	const hint = "permission denied: tend needs root, so run it with sudo"
	if _, err := (Store{Dir: dir}).Lock(); err == nil || !strings.HasSuffix(err.Error(), hint) {
		t.Errorf("with a state: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := (Store{Dir: dir}).Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := (Store{Dir: dir}).Lock(); err == nil || strings.Contains(err.Error(), "sudo") {
		t.Errorf("locked: %v", err)
	}
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(parent, 0o700)
	if _, err := (Store{Dir: filepath.Join(parent, "new")}).Lock(); err == nil || !strings.HasSuffix(err.Error(), hint) {
		t.Errorf("without a state: %v", err)
	}
}

func TestCommitAndSave(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	// Commits alone, before any state.json: a first apply that stopped.
	st.Resources["a"], st.Resources["b"] = rec("a"), rec("b")
	if err := s.Commit(st, "a", "b"); err != nil {
		t.Fatal(err)
	}
	if got := addrs(t, s); got != "a b" {
		t.Fatalf("got %s", got)
	}
	if err := s.Save(st); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.journal()); !os.IsNotExist(err) {
		t.Fatalf("journal left after save: %v", err)
	}
	saved, err := os.ReadFile(s.path())
	if err != nil {
		t.Fatal(err)
	}

	// A commit writes the records it names, not the whole state: a move,
	// a replace that deposes, a forget, which is on the list from then on but
	// written once, and a create.
	st.Resources["c"] = st.Resources["b"]
	delete(st.Resources, "b")
	if err := s.Commit(st, "b", "c"); err != nil {
		t.Fatal(err)
	}
	st.Deposed = append(st.Deposed, st.Resources["a"])
	delete(st.Resources, "a")
	if err := s.Commit(st, "a"); err != nil {
		t.Fatal(err)
	}
	was, serial := st.Deposed[0], st.Serial
	st.Deposed = nil
	if err := s.Forget(st, was); err != nil {
		t.Fatal(err)
	}
	st.Resources["a"] = rec("a")
	st.Resources["a"].Serial = st.Serial
	if err := s.Commit(st, "a"); err != nil {
		t.Fatal(err)
	}
	if now, _ := os.ReadFile(s.path()); string(now) != string(saved) {
		t.Fatal("a commit rewrote state.json")
	}
	journal, err := os.ReadFile(s.journal())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(journal), "\n"); n != 4 {
		t.Fatalf("%d journal lines", n)
	}
	if got := addrs(t, s); got != "a c forgotten a" {
		t.Fatalf("got %s", got)
	}
	if n := strings.Count(string(journal), `"forgotten":`); n != 1 {
		t.Fatalf("the forgotten record is in %d journal lines", n)
	}
	loaded, _ := s.Load()
	if loaded.Serial != st.Serial {
		t.Fatalf("serial %d, want %d", loaded.Serial, st.Serial)
	}
	if got := loaded.Forgotten[0].Serial; got != serial || got >= loaded.Resources["a"].Serial {
		t.Fatalf("forgotten at %d, want %d, before %d", got, serial, loaded.Resources["a"].Serial)
	}
}

func TestReplayAfterACrash(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	st, _ := s.Load()
	st.Resources["a"] = rec("a")
	if err := s.Commit(st, "a"); err != nil {
		t.Fatal(err)
	}
	journal, _ := os.ReadFile(s.journal())

	// Saved, but the journal stayed: its changes are in state.json
	// already, and a later one there must not be undone.
	st.Resources["a"].ID = "new"
	if err := s.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.journal(), journal, 0o600); err != nil {
		t.Fatal(err)
	}
	if loaded, err := s.Load(); err != nil || loaded.Resources["a"].ID != "new" {
		t.Fatalf("replayed a saved change: %v", err)
	}

	// A line cut short, without its newline, was never committed.
	st.Resources["b"] = rec("b")
	if err := s.Commit(st, "b"); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(s.journal(), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"serial":99,"resources":{"c":`)
	f.Close()
	if got := addrs(t, s); got != "a b" {
		t.Fatalf("got %s", got)
	}
	// The next commit drops it.
	st.Resources["d"] = rec("d")
	if err := s.Commit(st, "d"); err != nil {
		t.Fatal(err)
	}
	if got := addrs(t, s); got != "a b d" {
		t.Fatalf("got %s", got)
	}

	// A broken line that was committed is an error.
	f, _ = os.OpenFile(s.journal(), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("\n")
	f.Close()
	if _, err := s.Load(); err == nil || !strings.Contains(err.Error(), filepath.Join(s.Dir, "state.journal")) {
		t.Fatalf("err = %v", err)
	}
}

// TestDue: what is owed is written by the commit after it, in order, and read
// back from the journal as from the saved state. A state without any has none.
func TestDue(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Due != nil {
		t.Errorf("a new state has %v", st.Due)
	}
	at := func(min int) time.Time { return time.Date(2026, 12, 25, 14, min, 0, 0, time.UTC) }
	check := func(want map[string]*Due) {
		t.Helper()
		loaded, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		if !maps.EqualFunc(loaded.Due, want, func(a, b *Due) bool { return reflect.DeepEqual(a, b) }) || !reflect.DeepEqual(loaded.Due, st.Due) && len(want) > 0 {
			got, _ := json.Marshal(loaded.Due)
			t.Errorf("loaded %s", got)
		}
	}
	commit := func(addrs ...string) {
		t.Helper()
		if err := s.Commit(st, addrs...); err != nil {
			t.Fatal(err)
		}
	}

	st.Owe("svc a", "svc.a", "file.x", Owed{"reload", at(1)})
	check(nil) // not written yet
	st.Resources["file.x"] = &Record{Address: "file.x"}
	commit("file.x")
	st.Owe("svc a", "svc.a", "file.y", Owed{"restart", at(2)})
	st.Owe("svc b", "svc.b", "file.y", Owed{"", at(2)})
	// It changes again: due since the first time, with what it asks for now.
	st.Owe("svc a", "svc.a", "file.x", Owed{"restart", at(3)})
	commit()
	want := map[string]*Due{
		"svc a": {"svc.a", map[string]Owed{"file.x": {"restart", at(1)}, "file.y": {"restart", at(2)}}},
		"svc b": {"svc.b", map[string]Owed{"file.y": {"", at(2)}}},
	}
	check(want)
	if err := s.Save(st); err != nil {
		t.Fatal(err)
	}
	check(want)

	// Settled and owed anew in one commit: only the last holds.
	st.Settle("svc a")
	st.Settle("svc none")
	st.Owe("svc a", "svc.a", "file.z", Owed{"reload", at(4)})
	st.Settle("svc b")
	commit()
	check(map[string]*Due{"svc a": {"svc.a", map[string]Owed{"file.z": {"reload", at(4)}}}})
	st.Settle("svc a")
	commit()
	check(nil)
}
