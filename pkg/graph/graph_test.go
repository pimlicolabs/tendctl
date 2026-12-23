package graph

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// resources builds a graph of "address: dependency dependency" lines.
func resources(lines ...string) *Graph {
	g := &Graph{}
	for _, l := range lines {
		addr, deps, _ := strings.Cut(l, ":")
		a, err := ParseAddress(addr)
		if err != nil {
			panic(err)
		}
		r := Resource{Module: a[:len(a)-1].String(), Type: a[len(a)-1].Type, DependsOn: strings.Fields(deps)}
		_, r.Name, _ = strings.Cut(a[len(a)-1].String(), ".")
		g.Resources = append(g.Resources, r)
	}
	return g
}

// TestOrder: a resource comes after what it depends on; the address of a
// for_each block stands for every instance, and that of a module for all that
// is in it.
func TestOrder(t *testing.T) {
	for _, tc := range []struct {
		name string
		g    *Graph
		want string // the order, or the error
	}{
		{"a resource", resources("f.a: d.b", "d.b"), "d.b f.a"},
		{"an instance", resources(`f.a: d.b["y"]`, `d.b["x"]`, `d.b["y"]`), `d.b["y"] f.a d.b["x"]`},
		{"a block", resources(`f.a["1"]: d.b`, `f.a["2"]: d.b`, `d.b["x"]: s.c`, `d.b["y"]`, "s.c"), `s.c d.b["x"] d.b["y"] f.a["1"] f.a["2"]`},
		{"an unknown block", resources("f.a: d.b", `d.bb["x"]`), "f.a: refers to unknown resource d.b"},
		{"a cycle through a block", resources(`f.a["1"]: d.b`, `d.b["x"]: f.a`), `dependency cycle: [f.a["1"] d.b d.b["x"] f.a f.a["1"]]`},
		{"a module", resources("f.a: module.m", "d.b", "module.m.d.x: module.m.module.n", `module.m.module.n["k"].d.y["z"]`),
			`module.m.module.n["k"].d.y["z"] module.m.d.x f.a d.b`},
		{"a copy of a module", resources(`f.a: module.m["2"]`, `module.m["1"].d.x`, `module.m["2"].d.x`), `module.m["2"].d.x f.a module.m["1"].d.x`},
		{"every copy of a module", resources("f.a: module.m", `module.m["1"].d.x`, `module.m["2"].d.x`), `module.m["1"].d.x module.m["2"].d.x f.a`},
		{"a copy that is not there", resources(`f.a: module.m["3"]`, `module.m["1"].d.x`), `f.a: refers to unknown resource module.m["3"]`},
		{"a cycle through a module", resources("f.a: module.m", "module.m.d.x: f.a"), "dependency cycle: [f.a module.m module.m.d.x f.a]"},
		{"an instance of its own block", resources(`f.a["1"]: f.a`), `dependency cycle: [f.a["1"] f.a f.a["1"]]`},
	} {
		var got []string
		err := tc.g.Validate()
		if err == nil {
			var order []Resource
			if order, err = tc.g.Order(); err == nil {
				for _, r := range order {
					got = append(got, r.Address())
				}
			}
		}
		if s := strings.Join(got, " "); err != nil && err.Error() != tc.want || err == nil && s != tc.want {
			t.Errorf("%s: %s, %v; want %s", tc.name, s, err, tc.want)
		}
	}
}

// hostile are for_each keys that look like parts of an address.
var hostile = []string{"", ".", "a.b", "[", "]", `"`, `"]`, `"].file.x["`, `\`, `\"`, "a b", "\n", "\t", "é", "日本", "\u00a0", "\u200b", "\x00", "\xff", "'", "`", "${x}", "module.a", "%"}

// TestAddresses: an address reads back as it was written, whatever its keys
// hold, and Names finds the addresses that stand for it.
func TestAddresses(t *testing.T) {
	check := func(a Address, names ...string) {
		t.Helper()
		text := a.String()
		got, err := ParseAddress(text)
		if err != nil || !slices.Equal(got, a) {
			t.Errorf("%s reads as %#v, %v", text, got, err)
		}
		if got := Names(text); !slices.Equal(got, names) {
			t.Errorf("names of %s:\n%q, want\n%q", text, got, names)
		}
	}
	file := Step{Type: "file", Name: "x"}
	check(Address{file}, "file.x")
	check(Address{Module("m"), file}, "module.m.file.x", "module.m")
	for i, k := range hostile {
		q, other := strconv.Quote(k), hostile[len(hostile)-1-i]
		o := strconv.Quote(other)
		check(Address{file.At(k)}, "file.x["+q+"]", "file.x")
		check(Address{Module("m").At(k)}, "module.m["+q+"]", "module.m")
		check(Address{Module("a-b").At(k), Module("n"), Module("é").At(other), file.At(k)},
			"module.a-b["+q+"].module.n.module.é["+o+"].file.x["+q+"]",
			"module.a-b["+q+"].module.n.module.é["+o+"].file.x",
			"module.a-b["+q+"].module.n.module.é["+o+"]",
			"module.a-b["+q+"].module.n.module.é",
			"module.a-b["+q+"].module.n",
			"module.a-b["+q+"]",
			"module.a-b")
	}
	for _, bad := range []string{"", "file", "file.", ".x", "file.x.", "file.x.y", "file.x.file.y", "file..x", "file.x[]", "file.x[1]", `file.x["a"`, `file.x["a]`,
		`file.x["a"]b`, `file.x["a"]["b"]`, "file.x['a']", "file.x[`a`]", `file.x["a"].file.y`, "module", "module.m.file", "module.m.", " file.x", "file.x ", `file["a"].x`} {
		if a, err := ParseAddress(bad); err == nil {
			t.Errorf("%q reads as %#v", bad, a)
		}
		if got := Names(bad); len(got) != 1 || got[0] != bad {
			t.Errorf("names of %q: %q", bad, got)
		}
	}
	if _, err := ParseAddress("nope"); err == nil || err.Error() != `"nope" is not an address, such as file.caddyfile or module.site["blog"].file.vhost` {
		t.Errorf("got %v", err)
	}
}

func TestCovers(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"f.x", "f.x", true},
		{"f.x", `f.x["k"]`, true},
		{`f.x["k"]`, "f.x", false},
		{`f.x["k"]`, `f.x["l"]`, false},
		{`f.x[""]`, "f.x", false},
		{"f.x", `f.xy["k"]`, false},
		{"module.m", "module.m.f.x", true},
		{"module.m.f.x", "module.m", false},
		{"module.m.f.x", `module.m["a"].f.x["k"]`, true},
		{`module.m.f.x["k"]`, `module.m["a"].f.x["k"]`, true},
		{`module.m["a"].f.x`, `module.m["a"].f.x["k"]`, true},
		{`module.m["a"].f.x`, `module.m["b"].f.x["k"]`, false},
		{"module.m.module.n", `module.m["a"].module.n["b"].f.x`, true},
		{"module.n", `module.m["a"].module.n["b"].f.x`, false},
		{"f.x", "module.m.f.x", false},
	} {
		a, err := ParseAddress(tc.a)
		b, berr := ParseAddress(tc.b)
		if err != nil || berr != nil {
			t.Fatal(err, berr)
		}
		if got := a.Covers(b); got != tc.want {
			t.Errorf("%s covers %s: %v", tc.a, tc.b, got)
		}
	}
}

// TestOnRemove: what decides about a resource that left the config.
func TestOnRemove(t *testing.T) {
	const del, forget = OnRemoveDelete, OnRemoveForget
	entry := func(from, on string) Removed { return Removed{From: from, OnRemove: on} }
	declared := func(from, on string) Removed { return Removed{From: from, OnRemove: on, Declared: true} }
	for _, tc := range []struct {
		name       string
		removed    []Removed
		addr, last string
		want       string
	}{
		{"nothing", nil, "f.x", "", ""},
		{"its own", nil, "f.x", forget, forget},
		{"an entry over its own", []Removed{entry("f.x", del)}, "f.x", forget, del},
		{"another", []Removed{entry("f.y", del), entry("module.m", del)}, "f.x", "", ""},
		{"the instance over the block", []Removed{entry("f.x", forget), entry(`f.x["k"]`, del)}, `f.x["k"]`, "", del},
		{"more keys first", []Removed{entry("module.m.f.x", forget), entry(`module.m.f.x["k"]`, forget), entry(`module.m["a"].f.x["k"]`, del), entry(`module.m["a"].f.x`, forget)}, `module.m["a"].f.x["k"]`, "", del},
		{"as many keys: the inner first", []Removed{entry(`module.m["a"].f.x`, forget), entry(`module.m.f.x["k"]`, del)}, `module.m["a"].f.x["k"]`, "", del},
		{"the resource over its module", []Removed{entry(`module.m["a"]`, del), entry("module.m.f.x", forget)}, `module.m["a"].f.x["k"]`, "", forget},
		{"the resource over its module, to delete", []Removed{entry(`module.m["a"]`, forget), entry("module.m.f.x", del)}, `module.m["a"].f.x["k"]`, forget, del},
		{"a module", []Removed{entry("module.m", del)}, "module.m.f.x", "", del},
		{"a module, to forget", []Removed{entry("module.m", forget)}, "module.m.f.x", del, forget},
		{"the inner module first", []Removed{entry(`module.m["a"]`, forget), entry("module.m.module.n", del)}, `module.m["a"].module.n["b"].f.x`, "", del},
		{"the copy over the module", []Removed{entry("module.m", forget), entry(`module.m["a"]`, del)}, `module.m["a"].f.x`, "", del},
		{"its own forget over a module", []Removed{entry("module.m", del)}, "module.m.f.x", forget, forget},
		{"its declared forget over a module", []Removed{entry("module.m", del), declared("module.m.f.x", forget)}, "module.m.f.x", "", forget},
		{"a module over its declared delete", []Removed{declared("module.m.f.x", del), entry("module.m", forget)}, "module.m.f.x", "", forget},
		{"declared without: not what it was", []Removed{declared("module.m.f.x", ""), entry("module.m", del)}, "module.m.f.x", forget, del},
		{"declared, over what it was", []Removed{declared("module.m.f.x", del)}, `module.m["a"].f.x`, forget, del},
		{"declared without, and no other", []Removed{declared("module.m.f.x", "")}, `module.m["a"].f.x`, forget, forget},
		{"an entry over declared", []Removed{declared("module.m.f.x", forget), entry(`module.m["a"].f.x`, del)}, `module.m["a"].f.x`, "", del},
	} {
		g := &Graph{Removed: tc.removed}
		if err := g.Validate(); err != nil {
			t.Fatal(err)
		}
		if got := g.RemovalRules().OnRemove(tc.addr, tc.last); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestValidate(t *testing.T) {
	for want, g := range map[string]*Graph{
		`resource "f.a.b": its type, name or module is not valid`:             {Resources: []Resource{{Type: "f", Name: "a.b"}}},
		`resource "module.m.module.x": its type, name or module is not valid`: {Resources: []Resource{{Module: "module.m", Type: "module", Name: "x"}}},
		`resource "f.a.f.b": its type, name or module is not valid`:           {Resources: []Resource{{Module: "f.a", Type: "f", Name: "b"}}},
		"duplicate resource module.m.f.a":                                     resources("module.m.f.a", "module.m.f.a"),
		`removed: "f" is not an address`:                                      {Removed: []Removed{{From: "f", OnRemove: OnRemoveDelete}}},
		`removed f.a: on_remove must be "delete" or "forget"`:                 {Removed: []Removed{{From: "f.a"}}},
		`removed module.m.f.a: on_remove must be "delete" or "forget"`:        {Removed: []Removed{{From: "module.m.f.a", OnRemove: "x", Declared: true}}},
	} {
		if err := g.Validate(); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("got %v, want %s", err, want)
		}
	}
	// Outside a module, the JSON of a resource names none.
	raw, err := json.Marshal(Resource{Type: "f", Name: "a", Spec: json.RawMessage("{}")})
	if err != nil || string(raw) != `{"type":"f","name":"a","spec":{},"lifecycle":{}}` {
		t.Errorf("%s, %v", raw, err)
	}
}
