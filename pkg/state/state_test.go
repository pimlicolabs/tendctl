package state

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
