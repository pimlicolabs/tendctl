package cli

import (
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// The plan shows what a resource that leaves the config is to tend, and what
// happens to it and with it.
func TestRenderOwnership(t *testing.T) {
	p := &engine.Plan{Changes: []engine.Change{
		{Address: "file.a", ID: "/a", Action: engine.Delete, Ownership: state.Owned, Takes: []string{"/x", "/y"}},
		{Address: "file.b", ID: "/b", Action: engine.Forget, Ownership: state.Adopted},
		{Address: "file.c", ID: "/c", Action: engine.Undecided, Ownership: state.Adopted},
		{Address: "hostname.h", ID: "hostname", Action: engine.Delete, Setting: true},
		{Address: "file.d", ID: "/d2", OldID: "/d1", Action: engine.Replace, OldAction: engine.Undecided},
		{Address: "file.d", ID: "/d4", OldID: "/d3", Action: engine.Replace, OldAction: engine.Delete, Takes: []string{"/z"}},
		{Address: "file.e", ID: "/e", Action: engine.Create, Adopt: true, Diff: []engine.FieldDiff{{Attr: "mode", Old: "0600", New: "0644"}}},
		{Address: "file.f", ID: "/f", Action: engine.Create, Import: true},
		{Address: "file.g", ID: "/g", Action: engine.Import, Import: true},
	}}
	var out strings.Builder
	renderPlan(&out, p)
	want := `Changes:
  - file.a (/a), owned: deleted
      takes along: /x, /y
  - file.b (/b), adopted: forgotten, left on the host
  ? file.c (/c), adopted: needs a decision
  - hostname.h (hostname): its value stays
  -/+ file.d (/d2, replacing /d1: needs a decision)
  -/+ file.d (/d4, replacing /d3: deleted)
      takes along: /z
  + file.e (/e), adopting what is there
      mode: "0600" → "0644"
  + file.f (/f), importing what is there
  > file.g (/g), importing what is there

Plan: 2 to create, 2 to replace, 2 to delete, 1 to forget, 1 undecided, 1 to import.
`
	if out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}
