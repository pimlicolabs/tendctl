package graph

import (
	"strings"
	"testing"
)

// resources builds a graph of "address: dependency dependency" lines.
func resources(lines ...string) *Graph {
	g := &Graph{}
	for _, l := range lines {
		addr, deps, _ := strings.Cut(l, ":")
		typ, name, _ := strings.Cut(addr, ".")
		g.Resources = append(g.Resources, Resource{Type: typ, Name: name, DependsOn: strings.Fields(deps)})
	}
	return g
}

// TestOrder: a resource comes after what it depends on; the address of a
// for_each block stands for every instance.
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
