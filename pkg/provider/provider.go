// Package provider adds resource types to tend from programs of their own.
//
// A provider is a binary that calls Main with types made by resource.Define.
// tend copies it to the host, where the agent starts it and calls its types
// through JSON lines on its standard input and output. Only the agent runs
// providers: the controller reads their types from a file, their schema.
//
// A provider is for software with an API or server of its own. Its types find
// what they manage by a stable ID, and know of the host's files only what a
// HostFile attribute names: of resource.Ctx they have DataDir, Ignored, Logf,
// Once, Keep, RunValue, the commands, what tells tend how a Read, a Create or
// an Update went (Unseen, Unmet, Started), and what keeps the output of
// programs out of messages (HidesOutput, Shown, Misread, Conceal). They have
// no interface that resource.Type.CoreOnly names.
//
// For a resource that holds a sensitive value, tend shows nothing that a program
// printed. The errors of the commands of resource.Ctx see to that themselves: a
// type that makes a message of output passes it through Ctx.Shown, and one that
// has to know why a command failed asks resource.Printed.
package provider

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/zclconf/go-cty/cty"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// Protocol is the version of the protocol, the schema included, that this
// package speaks. tend works with the providers of this one and of the earlier
// ones since OldestProtocol: providers have releases of their own, and a new tend
// must not ask for a new release of each.
//
// A change to the messages or the schema raises Protocol. It also raises
// OldestProtocol when a provider that does not know the change would do harm:
// show what is to be hidden, or lead tend to a wrong plan. Otherwise the change
// only adds fields, which a provider that does not know them ignores, and tend
// takes their absence for what was so before.
const (
	Protocol       = 6
	OldestProtocol = 6
)

// Schema describes a provider: what its program prints for "schema".
type Schema struct {
	Protocol int    `json:"protocol"`
	Name     string `json:"name"`
	Types    []Type `json:"types"`
}

// Type describes one of a provider's resource types.
type Type struct {
	Name       string      `json:"name"`
	Doc        string      `json:"doc"`
	Attributes []Attribute `json:"attributes"`
	Observed   []string    `json:"observed"`
	resource.Traits
}

// Attribute is one attribute of a type's spec.
type Attribute struct {
	Name     string   `json:"name"`
	Type     cty.Type `json:"type"`
	Required bool     `json:"required"`
	// Sensitive is set for a Secret, and for a map of them.
	Sensitive bool `json:"sensitive,omitempty"`
	// HostFile is set for a HostFile.
	HostFile bool   `json:"host_file,omitempty"`
	Doc      string `json:"doc"`
}

// describe makes the schema of a provider, and refuses types that a provider
// cannot have.
func describe(name string, types []*resource.Type) (Schema, error) {
	s := Schema{Protocol: Protocol, Name: name}
	for _, t := range types {
		if only := t.CoreOnly(); len(only) > 0 {
			return s, fmt.Errorf("%s has what a provider's type cannot have: %s", t.Name, strings.Join(only, ", "))
		}
		d := Type{Name: t.Name, Doc: t.Doc, Attributes: []Attribute{}, Observed: t.ObservedAttributes(), Traits: t.Traits()}
		for _, f := range resource.Fields(t.SpecType) {
			ft := t.SpecType.Field(f.Index).Type
			if ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Map {
				ft = ft.Elem()
			}
			d.Attributes = append(d.Attributes, Attribute{
				Name: f.Name, Type: f.Type, Required: f.Required, Doc: f.Doc,
				Sensitive: ft == reflect.TypeFor[Secret](), HostFile: ft == reflect.TypeFor[HostFile](),
			})
		}
		s.Types = append(s.Types, d)
	}
	return s, s.check()
}

// check reports what is wrong with the schema of a provider.
func (s Schema) check() error {
	if err := speaks(s.Protocol, OldestProtocol, Protocol); err != nil {
		return err
	}
	if s.Name == "" {
		return errors.New("it has no name")
	}
	seen := map[string]bool{}
	for _, t := range s.Types {
		if !strings.HasPrefix(t.Name, s.Name+"_") {
			return fmt.Errorf("its type %s must have a name that starts with %s_", t.Name, s.Name)
		}
		if seen[t.Name] {
			return fmt.Errorf("it has the type %s twice", t.Name)
		}
		seen[t.Name] = true
		spec, err := t.spec()
		if err != nil {
			return err
		}
		if err := resource.CheckTriggerActions(spec, t.TriggerActions); err != nil {
			return fmt.Errorf("%s: %w", t.Name, err)
		}
	}
	return nil
}

// speaks reports whether a tend that works with the protocols from oldest to
// newest can use a provider of this one.
func speaks(protocol, oldest, newest int) error {
	mine := fmt.Sprint(newest)
	if oldest != newest {
		mine = fmt.Sprintf("%d to %d", oldest, newest)
	}
	switch {
	case protocol > newest:
		return fmt.Errorf("it needs a newer tend: it speaks protocol %d, and this tend %s", protocol, mine)
	case protocol < oldest:
		return fmt.Errorf("it is too old for this tend, which needs a newer release of it: it speaks protocol %d, and this tend %s", protocol, mine)
	}
	return nil
}

// spec is a struct type with the attributes of t, for evaluating a config:
// an optional attribute is a pointer, nil when the config does not set it.
func (t Type) spec() (reflect.Type, error) {
	var fields []reflect.StructField
	for i, a := range t.Attributes {
		ty, err := goType(a.Type)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", t.Name, a.Name, err)
		}
		hcl, js := a.Name, a.Name
		if !a.Required {
			ty, hcl, js = reflect.PointerTo(ty), hcl+",optional", js+",omitempty"
		}
		fields = append(fields, reflect.StructField{
			Name: fmt.Sprintf("F%d", i),
			Type: ty,
			Tag:  reflect.StructTag(fmt.Sprintf("hcl:%q json:%q doc:%q", hcl, js, a.Doc)),
		})
	}
	return reflect.StructOf(fields), nil
}

// goType is the Go type of a spec's attribute.
func goType(t cty.Type) (reflect.Type, error) {
	switch {
	case t == cty.String:
		return reflect.TypeFor[string](), nil
	case t == cty.Bool:
		return reflect.TypeFor[bool](), nil
	case t == cty.Number:
		return reflect.TypeFor[float64](), nil
	case t.IsListType(), t.IsMapType():
		elem, err := goType(t.ElementType())
		if err != nil {
			return nil, err
		}
		if t.IsMapType() {
			return reflect.MapOf(reflect.TypeFor[string](), elem), nil
		}
		return reflect.SliceOf(elem), nil
	}
	return nil, fmt.Errorf("a provider's attribute cannot be %s", t.FriendlyName())
}

// observed is a struct type with the names of what t observes.
func (t Type) observed() reflect.Type {
	var fields []reflect.StructField
	for i, name := range t.Observed {
		fields = append(fields, reflect.StructField{
			Name: fmt.Sprintf("F%d", i),
			Type: reflect.TypeFor[any](),
			Tag:  reflect.StructTag(fmt.Sprintf("json:%q", name)),
		})
	}
	return reflect.StructOf(fields)
}

// registry makes tend's types of the schema's, which ops runs.
func (s Schema) registry(ops func(t Type, spec reflect.Type) resource.Operations) (resource.Registry, error) {
	reg := resource.Registry{}
	for _, t := range s.Types {
		spec, err := t.spec()
		if err != nil {
			return nil, err
		}
		reg[t.Name] = resource.External(t.Name, t.Doc, spec, t.observed(), t.Traits, ops(t, spec))
	}
	return reg, nil
}
