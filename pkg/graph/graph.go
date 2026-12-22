// Package graph defines the desired-state graph: the only contract between a
// config front end (HCL, or Go code using the SDK) and the engine.
package graph

import (
	"encoding/json"
	"fmt"
	"strings"
)

// OnRemove says what happens to a resource that leaves the config.
const (
	OnRemoveDelete = "delete" // delete it from the host
	OnRemoveForget = "forget" // drop it from state and leave the host as it is
)

// OnRemoveHelp says what on_remove takes.
const OnRemoveHelp = `on_remove must be "delete" or "forget"`

// ValidOnRemove reports whether v is a value of on_remove.
func ValidOnRemove(v string) bool { return v == OnRemoveDelete || v == OnRemoveForget }

// Graph is the full desired state of one host.
type Graph struct {
	Resources []Resource `json:"resources"`
	// Imports lists the resources that are tend's own though they are on
	// the host already.
	Imports []Import `json:"imports,omitempty"`
	// Removed says what happens to resources that left the config.
	Removed []Removed `json:"removed,omitempty"`
}

// Import makes the resource at To tend's own if it is on the host already,
// as if tend had created it: removing it then deletes it.
type Import struct {
	To string `json:"to"`
	// ID names what to take over, for a type that cannot tell by itself,
	// such as a cron job's command.
	ID string `json:"id,omitempty"`
}

// Removed is the on_remove of a resource that is not in the graph. From is
// its address, or that of a for_each block for all its instances.
type Removed struct {
	From     string `json:"from"`
	OnRemove string `json:"on_remove"`
}

// OnRemove returns the on_remove the graph has for a resource that left it,
// or "": an entry for the address itself goes before one for its block.
func (g *Graph) OnRemove(addr string) string {
	block, _, _ := strings.Cut(addr, "[")
	for _, from := range []string{addr, block} {
		for _, r := range g.Removed {
			if r.From == from {
				return r.OnRemove
			}
		}
	}
	return ""
}

// Resource is one managed thing. Its address is "<type>.<name>".
type Resource struct {
	Type string          `json:"type"`
	Name string          `json:"name"`
	Spec json.RawMessage `json:"spec"`
	// DependsOn lists addresses that must be applied before this resource,
	// including those referenced in its spec.
	DependsOn []string `json:"depends_on,omitempty"`
	// Triggers lists addresses whose change during an apply fires this
	// resource's trigger action (for example, restarting a service).
	Triggers  []string  `json:"triggers,omitempty"`
	Lifecycle Lifecycle `json:"lifecycle"`
}

// Lifecycle holds per-resource policies.
type Lifecycle struct {
	// PreventDestroy turns a planned delete, a replace's included, into an error.
	PreventDestroy bool `json:"prevent_destroy,omitempty"`
	// OnRemove is OnRemoveDelete or OnRemoveForget. Without it, a resource
	// tend created is deleted, and removing one it adopted is an error.
	OnRemove string `json:"on_remove,omitempty"`
	// IgnoreChanges lists observed attributes whose manual changes are left
	// alone; "all" ignores every attribute.
	IgnoreChanges []string `json:"ignore_changes,omitempty"`
}

// Address returns the resource's address, "<type>.<name>".
func (r Resource) Address() string { return r.Type + "." + r.Name }

// Ignores reports whether manual changes to attr are ignored.
func (l Lifecycle) Ignores(attr string) bool {
	for _, a := range l.IgnoreChanges {
		if a == attr || a == "all" {
			return true
		}
	}
	return false
}

// New builds a resource from a typed spec, for SDK callers that build graphs
// in Go instead of HCL.
func New(typ, name string, spec any) (Resource, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return Resource{}, fmt.Errorf("%s.%s: encode spec: %w", typ, name, err)
	}
	return Resource{Type: typ, Name: name, Spec: raw}, nil
}

// Add appends a resource built with New.
func (g *Graph) Add(typ, name string, spec any) error {
	r, err := New(typ, name, spec)
	if err != nil {
		return err
	}
	g.Resources = append(g.Resources, r)
	return nil
}

// Validate checks addresses are unique and every reference and import
// points at a resource in the graph.
func (g *Graph) Validate() error {
	seen := make(map[string]bool, len(g.Resources))
	for _, r := range g.Resources {
		if r.Type == "" || r.Name == "" {
			return fmt.Errorf("resource %q: type and name are required", r.Address())
		}
		if seen[r.Address()] {
			return fmt.Errorf("duplicate resource %s", r.Address())
		}
		seen[r.Address()] = true
		if on := r.Lifecycle.OnRemove; on != "" && !ValidOnRemove(on) {
			return fmt.Errorf("%s: %s", r.Address(), OnRemoveHelp)
		}
	}
	for _, i := range g.Imports {
		if !seen[i.To] {
			return fmt.Errorf("import: %s is not in the config", i.To)
		}
	}
	for _, r := range g.Removed {
		if !ValidOnRemove(r.OnRemove) {
			return fmt.Errorf("removed %s: %s", r.From, OnRemoveHelp)
		}
	}
	for _, r := range g.Resources {
		for _, d := range append(append([]string{}, r.DependsOn...), r.Triggers...) {
			if !seen[d] {
				return fmt.Errorf("%s: refers to unknown resource %s", r.Address(), d)
			}
		}
	}
	_, err := g.Order()
	return err
}

// Order returns the resources in dependency order: every resource comes
// after everything it depends on or is triggered by.
func (g *Graph) Order() ([]Resource, error) {
	byAddr := make(map[string]Resource, len(g.Resources))
	for _, r := range g.Resources {
		byAddr[r.Address()] = r
	}
	const (
		unvisited = iota
		visiting
		done
	)
	mark := make(map[string]int, len(g.Resources))
	out := make([]Resource, 0, len(g.Resources))
	var visit func(addr string, path []string) error
	visit = func(addr string, path []string) error {
		switch mark[addr] {
		case done:
			return nil
		case visiting:
			return fmt.Errorf("dependency cycle: %v", append(path, addr))
		}
		mark[addr] = visiting
		r := byAddr[addr]
		for _, d := range append(append([]string{}, r.DependsOn...), r.Triggers...) {
			if _, ok := byAddr[d]; !ok {
				continue // reported by Validate
			}
			if err := visit(d, append(path, addr)); err != nil {
				return err
			}
		}
		mark[addr] = done
		out = append(out, r)
		return nil
	}
	// Visit in input order so the result is deterministic.
	for _, r := range g.Resources {
		if err := visit(r.Address(), nil); err != nil {
			return nil, err
		}
	}
	return out, nil
}
