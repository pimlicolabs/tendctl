package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// everySystem is what the types of these tests work on.
var everySystem = []string{"linux", "darwin"}

// providersWork skips a test that applies types of a provider where they do not.
func providersWork(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the types of a provider work on Linux alone")
	}
}

// kvOn is kv for some systems.
type kvOn struct {
	kvImpl
	systems []string
}

func (k kvOn) Systems() []string { return k.systems }

// define makes a type of the fixture's host for these systems.
func (f *fixture) define(name string, systems ...string) *resource.Type {
	return resource.Define[kvSpec, kvObserved, kvData](name, "", false, kvOn{f.kv(), systems})
}

// away gives the fixture a type "away" that does not work on this system, but on
// the other one, and returns how its messages begin and the when that guards it.
func (f *fixture) away() (says, when string) {
	other, says, when := "darwin", "away works only on macOS", `host.os.family == "macos"`
	if runtime.GOOS == "darwin" {
		other, says, when = "linux", "away does not work on macOS", `host.os.family != "macos"`
	}
	f.engine.Registry["away"] = f.define("away", other)
	return says, when
}

// load evaluates a config on this system.
func (f *fixture) load(src string) *graph.Graph {
	f.t.Helper()
	dir := f.t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.hcl"), []byte(src), 0o600); err != nil {
		f.t.Fatal(err)
	}
	family := map[string]string{"linux": "debian", "darwin": "macos"}[runtime.GOOS]
	res, diags := config.Load(config.Options{Dirs: []string{dir}, Facts: &facts.Facts{OS: facts.OS{Family: family}}, Registry: f.engine.Registry})
	if diags.HasErrors() {
		f.t.Fatal(diags)
	}
	return res.Graph
}

func TestGuard(t *testing.T) {
	f := newFixture(t)
	for system, want := range map[string]string{
		"linux":  `x does not work on macOS: guard it with when = host.os.family != "macos"`,
		"darwin": `x works only on macOS: guard it with when = host.os.family == "macos"`,
	} {
		if got := guard(f.define("x", system)); got != want {
			t.Errorf("%s alone:\n got %s\nwant %s", system, got, want)
		}
	}
}

// Of a type that does not work here, a plan has a problem for each resource,
// and nothing is asked of it, nor of the others.
func TestTypeOfAnotherSystem(t *testing.T) {
	f := newFixture(t)
	says, when := f.away()
	here, there := res(t, "a", "k1", "v1"), res(t, "b", "unreadable", "unreadable")
	there.Type = "away"

	p, err := f.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{here, there}}, nil)
	want := says + ": guard it with when = " + when
	if !errors.Is(err, ErrUndecided) || len(p.Problems) != 1 || p.Problems[0] != (Problem{"away.b", want}) || !p.Empty() {
		t.Fatalf("err %v, plan %+v, want the problem %q", err, p, want)
	}
	if len(f.calls) != 0 || f.reads != 0 {
		t.Errorf("calls %v, %d reads", f.calls, f.reads)
	}
	_, err = f.engine.Import(context.Background(), &graph.Graph{Resources: []graph.Resource{there}}, graph.Import{To: "away.b"})
	if err == nil || err.Error() != "away.b: "+want {
		t.Errorf("import: %v", err)
	}
}

// A record whose type is nowhere stops the run before that, also here: only a tend
// that knows the type can say what the removal of the others has to leave.
func TestRecordOfNoSystem(t *testing.T) {
	f := newFixture(t)
	f.engine.Registry["newer"] = f.define("newer", everySystem...)
	newer := res(t, "n", "k1", "v1")
	newer.Type = "newer"
	f.apply(newer)
	delete(f.engine.Registry, "newer")
	f.away()
	there := res(t, "b", "k2", "v2")
	there.Type = "away"
	f.calls, f.reads = nil, 0

	g := &graph.Graph{Resources: []graph.Resource{there}}
	_, planned := f.engine.Plan(context.Background(), g)
	_, applied := f.engine.Apply(context.Background(), g, nil)
	_, imported := f.engine.Import(context.Background(), g, graph.Import{To: "away.b"})
	for _, err := range []error{planned, applied, imported} {
		if err == nil || !strings.HasPrefix(err.Error(), "newer.n: this tend has no resource type newer") {
			t.Errorf("err = %v", err)
		}
	}
	if len(f.calls) != 0 || f.reads != 0 {
		t.Errorf("calls %v, %d reads", f.calls, f.reads)
	}
}

// The when that the problem names settles it.
func TestTypeOfAnotherSystemGuarded(t *testing.T) {
	f := newFixture(t)
	_, when := f.away()
	for guarded, problems := range map[string]int{"": 1, "when = " + when: 0} {
		p, err := f.engine.Plan(context.Background(), f.load("kv \"a\" {\n key = \"k1\"\n value = \"v1\"\n}\naway \"b\" {\n key = \"k2\"\n value = \"v2\"\n "+guarded+"\n}"))
		if err != nil || len(p.Problems) != problems {
			t.Fatalf("with %q: %v, %+v", guarded, err, p)
		}
		if problems == 0 && actions(p) != "kv.a:create" {
			t.Errorf("got %s", actions(p))
		}
	}
}

// A record of a type that does not work here cannot be removed, only forgotten,
// and nothing is asked of its type for that either.
func TestRecordOfAnotherSystem(t *testing.T) {
	a, b := res(t, "a", "k1", "v1"), res(t, "b", "k2", "v2")
	b.Type = "away"
	recorded := func() (f *fixture, says, when string) {
		f = newFixture(t)
		f.engine.Registry["away"] = f.define("away", everySystem...)
		f.apply(a, b)
		says, when = f.away()
		f.calls, f.reads = nil, 0
		return f, says, when
	}

	f, says, when := recorded()

	p := f.plan(a)
	want := says + `, so tend cannot remove this resource here. To leave it on the host, set on_remove = "forget" in its lifecycle block or, when the config has no such block any more, add
  removed {
    from      = away.b
    on_remove = "forget"
  }`
	if len(p.Problems) != 1 || p.Problems[0] != (Problem{"away.b", want}) || f.reads != 0 {
		t.Fatalf("%d reads, problems %+v, want\n%s", f.reads, p.Problems, want)
	}
	// Still in the config, it has one problem, not two.
	if p := f.plan(a, b); len(p.Problems) != 1 || !strings.Contains(p.Problems[0].Message, "guard it with") {
		t.Errorf("problems %+v", p.Problems)
	}

	const kv = "kv \"a\" {\n key = \"k1\"\n value = \"v1\"\n}\n"
	for name, src := range map[string]string{
		"gone":    "removed {\n from = away.b\n on_remove = \"forget\"\n}",
		"guarded": "away \"b\" {\n key = \"k2\"\n value = \"v2\"\n when = " + when + "\n lifecycle {\n on_remove = \"forget\"\n }\n}",
	} {
		f, _, _ := recorded()
		if got := actions(f.applyGraph(f.load(kv + src))); got != "away.b:forget" {
			t.Errorf("%s: got %s", name, got)
		}
		if len(f.calls) != 0 || f.host["k2"] != "v2" {
			t.Errorf("%s: calls %v, host %v", name, f.calls, f.host)
		}
		if p := f.plan(a); !p.Done() || len(p.Problems) != 0 {
			t.Errorf("%s: not done: %+v", name, p)
		}
	}
}
