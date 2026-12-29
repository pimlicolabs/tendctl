package engine

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
)

// TestProviderFromElsewhere: a plan says when a provider is not from where it was
// at the last apply, and an apply records it.
func TestProviderFromElsewhere(t *testing.T) {
	f := newFixture(t)
	from := func(source string) *graph.Graph {
		g := graphOf(res(t, "a", "k1", "v"))
		if source != "" {
			g.Providers = []graph.Provider{{Name: "acme", Source: source, Version: "0.1.0"}}
		}
		return g
	}
	for _, step := range []struct {
		source string
		note   string
	}{
		{source: "github.com/a/acme"},
		{source: "github.com/a/acme"},
		{source: "github.com/b/acme", note: "it comes from github.com/b/acme now, and came from github.com/a/acme at the last apply. It goes on with what that one made"},
		{source: "github.com/b/acme"},
	} {
		p, err := f.engine.Plan(context.Background(), from(step.source))
		if err != nil {
			t.Fatal(err)
		}
		var notes []Note
		var records []string
		if step.note != "" {
			notes, records = []Note{{"provider.acme", step.note}}, []string{"provider.acme"}
		}
		if !slices.Equal(p.Notes, notes) || !slices.Equal(p.Unrecorded, records) {
			t.Errorf("%s: notes %v, records %v", step.source, p.Notes, p.Unrecorded)
		}
		if _, err := f.engine.Apply(context.Background(), from(step.source), p); err != nil {
			t.Fatal(err)
		}
	}
	// One that the config no longer declares is forgotten with the next change.
	g := from("")
	g.Resources = nil
	if _, err := f.engine.Apply(context.Background(), g, nil); err != nil {
		t.Fatal(err)
	}
	if st, err := f.engine.Store.Load(); err != nil || len(st.Providers) != 0 {
		t.Errorf("the state has %v, %v", st.Providers, err)
	}
}

// TestDeclaredProviderTakesOver: a provider that the config declares, though no
// resource needs it, removes what the kept program of an earlier release made.
// That one may no longer be there, or be too old for this tend.
func TestDeclaredProviderTakesOver(t *testing.T) {
	providersWork(t)
	bin, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	w := watch(t)
	g := w.graph("fake_note \"x\" {\n name = \"DIR/f\"\n text = \"plain\"\n}")
	delete(w.e.Registry, "fake_note")
	declared := []provider.Binary{{Name: "fake", SHA256: provider.Sum(bin), Path: os.Args[0]}}
	w.e.Providers = declared
	if _, err := w.e.Apply(context.Background(), g, nil); err != nil {
		t.Fatal(err)
	}
	st, err := w.e.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Resources["fake_note.x"].Provider = strings.Repeat("0", 64)
	if err := w.e.Store.Save(st); err != nil {
		t.Fatal(err)
	}
	w.e.Providers = nil
	if _, err := w.e.Plan(context.Background(), graphOf()); err == nil || !strings.HasSuffix(err.Error(), "Declare its provider in the config again: then that one is used") {
		t.Errorf("without it: %v", err)
	}
	w.e.Providers = declared
	if _, err := w.e.Apply(context.Background(), graphOf(), nil); err != nil {
		t.Fatal(err)
	}
	if st, err := w.e.Store.Load(); err != nil || len(st.Resources) != 0 {
		t.Errorf("the state still has %v, %v", st.Resources, err)
	}
}
