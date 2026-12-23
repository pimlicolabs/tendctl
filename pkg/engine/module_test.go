package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// in puts a resource in a module.
func in(module string, r graph.Resource, dependsOn ...string) graph.Resource {
	r.Module, r.DependsOn = module, dependsOn
	return r
}

// TestMovesBetweenModules: moving a resource into a module, renaming the call
// and moving it to another module or copy move its record, and nothing else.
func TestMovesBetweenModules(t *testing.T) {
	f := newFixture(t)
	f.host["k1"] = "original"
	at := func(module string) []graph.Resource {
		return []graph.Resource{in(module, res(t, "a", "k1", "v")), in(module, res(t, `b["x"]`, "k2", "v"))}
	}
	f.apply(at("")...)
	from := []string{"kv.a", `kv.b["x"]`}
	for _, module := range []string{"module.m", "module.renamed", `module.app["]."].module.m`, `module.app["[\""].module.m`, ""} {
		f.calls = nil
		a, b := graph.Resource{Module: module, Type: "kv", Name: "a"}.Address(), graph.Resource{Module: module, Type: "kv", Name: `b["x"]`}.Address()
		if p := f.plan(at(module)...); actions(p) != a+":move "+b+":move" || p.Changes[0].MovedFrom != from[0] || p.Changes[1].MovedFrom != from[1] {
			t.Fatalf("to %q: %+v", module, p.Changes)
		}
		f.apply(at(module)...)
		if p := f.plan(at(module)...); !p.Done() || len(f.calls) != 0 || f.ownership(a) != state.Adopted || f.ownership(b) != state.Owned {
			t.Fatalf("to %q: plan %s, calls %v", module, actions(p), f.calls)
		}
		from = []string{a, b}
	}
}

// TestRemoveModule: what leaves with a call is removed in reverse order, also
// where only the module's name says what comes first.
func TestRemoveModule(t *testing.T) {
	f := newFixture(t)
	f.apply(
		in("module.db", res(t, "a", "db", "v")),
		in("module.db", res(t, "b", "db-conf", "v"), "module.db.kv.a"),
		in(`module.app["x"]`, res(t, "a", "app-x", "v"), "module.db"),
		in(`module.app["y"]`, res(t, "a", "app-y", "v"), "module.db"),
		in("", res(t, "last", "last", "v"), "module.app"),
	)
	f.calls = nil
	f.apply()
	if got := strings.Join(f.calls, ", "); got != "delete last, delete app-y, delete app-x, delete db-conf, delete db" {
		t.Errorf("calls %s", got)
	}
}

// TestRemovedCopyTriggers: what lists a module is triggered when a copy of it
// leaves, also when that is the last one and the config lists none any more.
func TestRemovedCopyTriggers(t *testing.T) {
	f := newFixture(t)
	site := func(key string) graph.Resource {
		return in(graph.Module("site").At(key).String(), res(t, "vhost", key, "v"))
	}
	service := func(triggeredBy ...string) graph.Resource {
		s := in("module.caddy", res(t, "service", "service", "on"))
		s.TriggeredBy = triggeredBy
		return s
	}
	f.apply(site("blog"), site(`"shop"].`), service("module.site"))

	p := f.apply(site("blog"), service("module.site"))
	if got := actions(p); got != `module.site["\"shop\"]."].kv.vhost:delete module.caddy.kv.service:trigger` || !slices.Equal(p.Changes[1].TriggeredBy, []string{`module.site["\"shop\"]."].kv.vhost`}) {
		t.Fatalf("plan %+v", p.Changes)
	}
	if got := actions(f.apply(service())); got != `module.site["blog"].kv.vhost:delete module.caddy.kv.service:trigger` || len(f.triggers) != 2 {
		t.Fatalf("plan %s, triggers %v", got, f.triggers)
	}
	if p := f.plan(service()); !p.Done() {
		t.Fatalf("not converged: %s", actions(p))
	}
}

// TestRemovedModule: one entry for a module decides about all that left with
// it, but for what its lifecycle says to forget; both hold after an apply
// that fails before it gets there.
func TestRemovedModule(t *testing.T) {
	const module = `module.site["a.b"]`
	setup := func(t *testing.T) *fixture {
		f := newFixture(t)
		f.host["k1"], f.host["k2"] = "original", "original"
		keep := in(module, res(t, "data", "k2", "v"))
		keep.Lifecycle.OnRemove = graph.OnRemoveForget
		f.apply(in(module, res(t, "conf", "k1", "v")), keep, in(module, res(t, "new", "k3", "v")))
		return f
	}
	decide := func(rs ...graph.Removed) *graph.Graph { return &graph.Graph{Removed: rs} }
	conf, data, made := module+".kv.conf", module+".kv.data", module+".kv.new"
	for name, tc := range map[string]struct {
		g    *graph.Graph
		want string
	}{
		"no decision":     {decide(), made + ":delete " + data + ":forget " + conf + ":undecided"},
		"another copy":    {decide(graph.Removed{From: `module.site["a"]`, OnRemove: graph.OnRemoveDelete}), made + ":delete " + data + ":forget " + conf + ":undecided"},
		"delete the copy": {decide(graph.Removed{From: module, OnRemove: graph.OnRemoveDelete}), made + ":delete " + data + ":forget " + conf + ":delete"},
		"delete the call": {decide(graph.Removed{From: "module.site", OnRemove: graph.OnRemoveDelete}), made + ":delete " + data + ":forget " + conf + ":delete"},
		"forget the copy": {decide(graph.Removed{From: module, OnRemove: graph.OnRemoveForget}), made + ":forget " + data + ":forget " + conf + ":forget"},
		"delete the copy and what it keeps": {decide(graph.Removed{From: module, OnRemove: graph.OnRemoveDelete}, graph.Removed{From: "module.site.kv.data", OnRemove: graph.OnRemoveDelete}),
			made + ":delete " + data + ":delete " + conf + ":delete"},
		"its lifecycle no longer keeps it": {decide(graph.Removed{From: module, OnRemove: graph.OnRemoveDelete}, graph.Removed{From: "module.site.kv.data", Declared: true}),
			made + ":delete " + data + ":delete " + conf + ":delete"},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			p, err := f.engine.Apply(context.Background(), tc.g, nil)
			if got := actions(p); got != tc.want {
				t.Errorf("plan\n%s, want\n%s", got, tc.want)
			}
			if undecided := strings.Contains(tc.want, "undecided"); undecided != errors.Is(err, ErrUndecided) || !undecided && err != nil {
				t.Errorf("err = %v", err)
			} else if undecided && !strings.Contains(err.Error(), "from      = "+conf+"\n") {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// TestImportInModules: a key that the address leaves out, of a copy or of an
// instance, stands for every one, and a module is not a resource.
func TestImportInModules(t *testing.T) {
	g := graphOf(
		in(`module.site["a"]`, res(t, `vhost["x"]`, "ax", "v")),
		in(`module.site["a"]`, res(t, `vhost["y"]`, "ay", "v")),
		in(`module.site["b"]`, res(t, `vhost["x"]`, "bx", "v")),
		in(`module.site["b"]`, res(t, "other", "bo", "v")),
		res(t, "vhost", "top", "v"),
	)
	for to, want := range map[string]string{
		`module.site["a"].kv.vhost["x"]`: `module.site["a"].kv.vhost["x"]`,
		`module.site["a"].kv.vhost`:      `module.site["a"].kv.vhost["x"] module.site["a"].kv.vhost["y"]`,
		`module.site.kv.vhost["x"]`:      `module.site["a"].kv.vhost["x"] module.site["b"].kv.vhost["x"]`,
		"module.site.kv.vhost":           `module.site["a"].kv.vhost["x"] module.site["a"].kv.vhost["y"] module.site["b"].kv.vhost["x"]`,
		"kv.vhost":                       "kv.vhost",
	} {
		f := newFixture(t)
		got, err := f.engine.Import(context.Background(), g, graph.Import{To: to})
		var addrs []string
		for _, i := range got {
			addrs = append(addrs, i.Address)
		}
		if err != nil || strings.Join(addrs, " ") != want {
			t.Errorf("%s: %v, %v", to, addrs, err)
		}
	}
	for _, tc := range []struct {
		imp  graph.Import
		want string
	}{
		{graph.Import{To: "module.site"}, `module.site is a module: import its resources one by one, such as module.site["a"].kv.vhost["x"]`},
		{graph.Import{To: `module.site["b"]`}, `module.site["b"] is a module: import its resources one by one, such as module.site["b"].kv.vhost["x"]`},
		{graph.Import{To: "module.nope"}, "module.nope is not in the config, or not on this host (when)"},
		{graph.Import{To: "module.site.kv.nope"}, "module.site.kv.nope is not in the config, or not on this host (when)"},
		{graph.Import{To: "vhost"}, `"vhost" is not an address`},
		{graph.Import{To: "module.site.kv.vhost", ID: "z"}, `module.site.kv.vhost has for_each: name one instance, such as module.site["a"].kv.vhost["x"], to import by id`},
	} {
		f := newFixture(t)
		if got, err := f.engine.Import(context.Background(), g, tc.imp); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%+v: %v, %v", tc.imp, got, err)
		}
	}
}
