// Package graph defines the desired-state graph: the only contract between a
// config front end (HCL, or Go code using the SDK) and the engine.
package graph

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
)

// OnRemoveDelete and OnRemoveForget are the values of on_remove, which says
// what happens to a resource that leaves the config.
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
	// Providers are the providers that the config declares, also one that no
	// resource needs: the host can have records of its types.
	Providers []Provider `json:"providers,omitempty"`
	// Imports lists the resources that are tend's own though they are on
	// the host already.
	Imports []Import `json:"imports,omitempty"`
	// Removed says what happens to resources that left the config.
	Removed []Removed `json:"removed,omitempty"`
}

// Provider is a provider as a config declares it: which release of it to use.
type Provider struct {
	Name string `json:"name"`
	// Source says where its releases are, as the config writes it: see
	// provider.Releases.
	Source string `json:"source"`
	// Version is that of the release, and SHA256 the hash of its SHA256SUMS.
	Version string `json:"version,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
	// Dir is the directory of a Source that is one, on the machine that reads
	// the config. It has no Version and SHA256.
	Dir string `json:"dir,omitempty"`
}

// Import makes the resource at To tend's own if it is on the host already,
// as if tend had created it: removing it then deletes it.
type Import struct {
	To string `json:"to"`
	// ID names what to take over, for a type that cannot tell by itself,
	// such as a cron job's command.
	ID string `json:"id,omitempty"`
}

// Removed is the on_remove of resources that are not in the graph.
type Removed struct {
	// From is the address of a resource, or that of a for_each block or a
	// module for all that is in it. A key it leaves out stands for every one.
	From     string `json:"from"`
	OnRemove string `json:"on_remove"`
	// Declared is set for what the lifecycle of a block in a module says, which
	// is in the config without this or any instance: a removed block for the
	// module goes before it. OnRemove is empty when the lifecycle has none.
	Declared bool `json:"declared,omitempty"`
}

// RemovalRules are the Removed of a graph, in the order in which they decide.
type RemovalRules []removalRule

type removalRule struct {
	Removed
	from Address
}

// RemovalRules returns the rules in g.Removed.
func (g *Graph) RemovalRules() RemovalRules {
	var rs RemovalRules
	for _, r := range g.Removed {
		// Validate reports one that is not an address.
		if from, err := ParseAddress(r.From); err == nil {
			rs = append(rs, removalRule{r, from})
		}
	}
	slices.SortStableFunc(rs, func(a, b removalRule) int { return a.from.compare(b.from) })
	return rs
}

// OnRemove returns the on_remove of the resource at addr, which left the
// graph and had last at the last apply, or "". The first of these decides:
//
//  1. an entry for the resource or its for_each block, the one with more keys
//     first;
//  2. an entry for a module it is in, the innermost first. What the resource's
//     own lifecycle says to forget is forgotten even so: deleting a module
//     must not take data that its author marked to stay;
//  3. its own lifecycle: the config's while its block is declared, or last.
func (rs RemovalRules) OnRemove(addr, last string) string {
	at, err := ParseAddress(addr)
	if err != nil {
		return last
	}
	own := last
	for _, r := range rs {
		switch {
		case !r.from.Covers(at):
		case r.Declared:
			own = r.OnRemove
		case r.from.IsModule() && own == OnRemoveForget:
			return own
		default:
			return r.OnRemove
		}
	}
	return cmp.Or(own, last)
}

// Resource is one managed thing.
type Resource struct {
	// Module is the address of the module the resource is in, such as
	// module.site["blog"], or empty for one of the config that is run.
	Module string          `json:"module,omitempty"`
	Type   string          `json:"type"`
	Name   string          `json:"name"`
	Spec   json.RawMessage `json:"spec"`
	// Ephemeral evaluates the inputs of an exec's forward command on the
	// controller, only when it runs. Spec has just their names. A graph
	// read back from JSON needs this function supplied again. Its errors
	// must be safe to display, even when evaluation failed on a secret.
	Ephemeral func() (map[string]string, error) `json:"-"`
	// Sensitive names the attributes of Spec that hold a sensitive value, and
	// Secrets has the sensitive texts that are a part of one, such as a password
	// in a command. Neither is ever printed.
	Sensitive []string `json:"sensitive,omitempty"`
	Secrets   []string `json:"secrets,omitempty"`
	// DependsOn lists addresses that must be applied before this resource,
	// including those referenced in its spec. That of a for_each block or a
	// module stands for all that is in it (Names), here and in TriggeredBy.
	DependsOn []string `json:"depends_on,omitempty"`
	// TriggeredBy lists addresses whose change during an apply fires this
	// resource's trigger action (for example, restarting a service). A
	// config can also say it from the other side, with triggers.
	TriggeredBy []string `json:"triggered_by,omitempty"`
	// TriggerActions says which action each address in TriggeredBy fires, for
	// a type with several.
	TriggerActions map[string]string `json:"trigger_actions,omitempty"`
	Lifecycle      Lifecycle         `json:"lifecycle"`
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

// Address returns the resource's address: "<type>.<name>", after that of its
// module if it is in one.
func (r Resource) Address() string {
	if r.Module != "" {
		return r.Module + "." + r.Type + "." + r.Name
	}
	return r.Type + "." + r.Name
}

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
// in Go instead of HCL. The spec is a struct of the type, such as
// resources.FileSpec, or a map with the names of the type's attributes: it is
// kept as JSON. New checks only that it can be written as JSON: whether the
// type exists and takes these attributes shows in a plan.
func New(typ, name string, spec any) (Resource, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return Resource{}, fmt.Errorf("%s.%s: encode spec: %w", typ, name, err)
	}
	return Resource{Type: typ, Name: name, Spec: raw}, nil
}

// Add appends a resource built with New. A resource that needs more than a
// spec, such as DependsOn or TriggeredBy, is built with New, changed, and
// appended to Resources.
func (g *Graph) Add(typ, name string, spec any) error {
	r, err := New(typ, name, spec)
	if err != nil {
		return err
	}
	g.Resources = append(g.Resources, r)
	return nil
}

// Validate checks addresses are unique and every reference and import
// points at a resource in the graph, that on_remove has one of its values
// everywhere, and that the dependencies have no cycle. It does not look at the
// specs: a type that does not exist, or an attribute that it does not have,
// shows in a plan.
func (g *Graph) Validate() error {
	seen, named := make(map[string]bool, len(g.Resources)), map[string]bool{}
	for _, r := range g.Resources {
		if r.Type == "" || r.Name == "" {
			return fmt.Errorf("resource %q: type and name are required", r.Address())
		}
		if a, err := ParseAddress(r.Address()); err != nil || a.IsModule() {
			return fmt.Errorf("resource %q: its type, name or module is not valid", r.Address())
		}
		if seen[r.Address()] {
			return fmt.Errorf("duplicate resource %s", r.Address())
		}
		seen[r.Address()] = true
		for _, n := range Names(r.Address()) {
			named[n] = true
		}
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
		if _, err := ParseAddress(r.From); err != nil {
			return fmt.Errorf("removed: %w", err)
		}
		if !ValidOnRemove(r.OnRemove) && !(r.Declared && r.OnRemove == "") {
			return fmt.Errorf("removed %s: %s", r.From, OnRemoveHelp)
		}
	}
	for _, r := range g.Resources {
		for _, d := range slices.Concat(r.DependsOn, r.TriggeredBy) {
			if !named[d] {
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
	instances := map[string][]string{} // by the address of their block and modules
	for _, r := range g.Resources {
		addr := r.Address()
		byAddr[addr] = r
		for _, n := range Names(addr)[1:] {
			instances[n] = append(instances[n], addr)
		}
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
			return fmt.Errorf("dependency cycle: %v", append(path[slices.Index(path, addr):], addr))
		}
		mark[addr] = visiting
		// A block comes after its instances, and a module after what is in it.
		// An address that is none of those is reported by Validate.
		r, ok := byAddr[addr]
		before := instances[addr]
		if ok {
			before = slices.Concat(r.DependsOn, r.TriggeredBy)
		}
		for _, d := range before {
			if err := visit(d, append(path, addr)); err != nil {
				return err
			}
		}
		mark[addr] = done
		if ok {
			out = append(out, r)
		}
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
