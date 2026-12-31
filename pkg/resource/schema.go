package resource

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/gocty"
)

// Field is one attribute of a spec struct, read from its tags:
//
//	Path string `hcl:"path" json:"path" doc:"Absolute path."`
//	Mode string `hcl:"mode,optional" json:"mode,omitempty" doc:"..."`
//
// A field of type any takes every value, and has it as JSON: a list is an
// []any, a map or object a map[string]any, and a number a json.Number.
type Field struct {
	Name     string
	Index    int
	Required bool
	Doc      string
	Type     cty.Type
}

// MetaArguments are the attribute and block names every resource block
// takes in configs. Spec attributes cannot use them.
var MetaArguments = []string{"depends_on", "triggered_by", "triggers", "when", "for_each", "lifecycle"}

// Fields lists the attributes of a spec struct type.
func Fields(spec reflect.Type) []Field {
	var out []Field
	for i := range spec.NumField() {
		f := spec.Field(i)
		tag := f.Tag.Get("hcl")
		if tag == "" {
			continue
		}
		name, opt, _ := strings.Cut(tag, ",")
		if slices.Contains(MetaArguments, name) {
			panic(fmt.Sprintf("spec %s field %s: %q is a meta-argument name", spec.Name(), f.Name, name))
		}
		ty := cty.DynamicPseudoType
		if f.Type.Kind() != reflect.Interface {
			var err error
			if ty, err = gocty.ImpliedType(reflect.Zero(f.Type).Interface()); err != nil {
				panic(fmt.Sprintf("spec %s field %s: %v", spec.Name(), f.Name, err))
			}
		}
		out = append(out, Field{
			Name:     name,
			Index:    i,
			Required: opt != "optional",
			Doc:      f.Tag.Get("doc"),
			Type:     ty,
		})
	}
	return out
}

// Plural lets a config give a list in place of one required string. Each
// element is the key of an instance and the value of its singular attribute.
// A tag such as plural:"names,deb" on name gives the plural and any attributes
// that only make sense for a single item.
type Plural struct {
	Singular, Name string
	Excludes       []string
}

func pluralOf(spec reflect.Type) *Plural {
	fields := Fields(spec)
	has := func(name string) bool {
		return slices.ContainsFunc(fields, func(f Field) bool { return f.Name == name })
	}
	var p *Plural
	for _, f := range fields {
		tag := spec.Field(f.Index).Tag.Get("plural")
		if tag == "" {
			continue
		}
		parts := strings.Split(tag, ",")
		if p != nil || !f.Required || f.Type != cty.String {
			panic(fmt.Sprintf("spec %s: only one required string can have a plural", spec.Name()))
		}
		p = &Plural{Singular: f.Name, Name: parts[0], Excludes: parts[1:]}
		if !identifier.MatchString(p.Name) || slices.Contains(MetaArguments, p.Name) || has(p.Name) {
			panic(fmt.Sprintf("spec %s: invalid plural %q on %s", spec.Name(), p.Name, f.Name))
		}
		for _, name := range p.Excludes {
			if !has(name) {
				panic(fmt.Sprintf("spec %s: %s excludes unknown attribute %q", spec.Name(), p.Name, name))
			}
		}
	}
	return p
}

// Attribute describes one config attribute for agents and documentation.
type Attribute struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
	Doc      string `json:"doc"`
}

// TypeSchema describes a resource type for agents and documentation.
type TypeSchema struct {
	Name string `json:"name"`
	Doc  string `json:"doc"`
	// Systems are those the type works on: "linux", "darwin" (macOS).
	Systems    []string    `json:"systems"`
	Attributes []Attribute `json:"attributes"`
	// Observed names the attributes read from the live resource: what plans
	// compare and what ignore_changes takes.
	Observed    []string `json:"observed"`
	Triggerable bool     `json:"triggerable"`
	// TriggerActions is empty for a type with one, which has no name.
	TriggerActions []TriggerAction `json:"trigger_actions,omitempty"`
}

// Schema describes the type.
func (t *Type) Schema() TypeSchema {
	// A type without attributes, such as firewall, lists none: [], not null.
	s := TypeSchema{Name: t.Name, Doc: t.Doc, Systems: t.Systems, Attributes: []Attribute{}, Observed: []string{}, Triggerable: t.triggered, TriggerActions: t.triggerActions}
	for _, f := range Fields(t.SpecType) {
		typ := f.Type.FriendlyName()
		if f.Type == cty.DynamicPseudoType {
			typ = "any value"
		}
		a := Attribute{Name: f.Name, Type: typ, Required: f.Required, Doc: f.Doc}
		if p := t.Plural; p != nil && f.Name == p.Singular {
			a.Required = false
			a.Doc += fmt.Sprintf(" Set either %s or %s.", p.Singular, p.Name)
			s.Attributes = append(s.Attributes, a)
			excludes := append([]string{p.Singular, "for_each"}, p.Excludes...)
			doc := fmt.Sprintf("One instance per %s, keyed by the value in the list. Each has its own line in the plan and its own record. Excludes %s.", p.Singular, strings.Join(excludes, ", "))
			a = Attribute{Name: p.Name, Type: cty.List(cty.String).FriendlyName(), Doc: doc}
		}
		s.Attributes = append(s.Attributes, a)
	}
	s.Observed = append(s.Observed, t.ObservedAttributes()...)
	return s
}

// ObservedAttributes names the attributes of ObservedType, also those that
// an observation leaves out when they are empty or not managed.
func (t *Type) ObservedAttributes() []string {
	var names []string
	for _, f := range reflect.VisibleFields(t.ObservedType) {
		if f.Anonymous {
			continue // its fields are visible themselves
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		names = append(names, name)
	}
	return names
}

// Schemas describes every type in the registry, sorted by name.
func (r Registry) Schemas() []TypeSchema {
	out := make([]TypeSchema, 0, len(r))
	for _, t := range r {
		out = append(out, t.Schema())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
