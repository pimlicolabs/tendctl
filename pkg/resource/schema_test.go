package resource

import (
	"reflect"
	"slices"
	"testing"
)

func TestPluralIsConfigOnly(t *testing.T) {
	type spec struct {
		Name   string `hcl:"name" json:"name" plural:"names,source"`
		Source string `hcl:"source,optional" json:"source,omitempty"`
	}
	typ := Define[spec, struct{}, struct{}]("test", "", false, nil)
	want := &Plural{Singular: "name", Name: "names", Excludes: []string{"source"}}
	if !reflect.DeepEqual(typ.Plural, want) || !slices.Contains(typ.CoreOnly(), "Plural") {
		t.Fatalf("plural: %+v, core only: %v", typ.Plural, typ.CoreOnly())
	}
	if fields := Fields(typ.SpecType); len(fields) != 2 || !fields[0].Required {
		t.Fatalf("spec fields: %+v", fields)
	}
	if _, err := typ.Decode([]byte(`{"names":["a","b"]}`)); err == nil {
		t.Error("host accepted names as a spec attribute")
	}
	if err := CheckTriggerActions(typ.SpecType, []TriggerAction{{Name: "reload", Argument: "names"}}); err == nil {
		t.Error("a trigger action took the plural's name")
	}
}

func TestInvalidPluralTag(t *testing.T) {
	for name, spec := range map[string]any{
		"optional": struct {
			Name string `hcl:"name,optional" plural:"names"`
		}{},
		"number": struct {
			N int `hcl:"n" plural:"numbers"`
		}{},
		"meta": struct {
			Name string `hcl:"name" plural:"for_each"`
		}{},
		"unknown exclusion": struct {
			Name string `hcl:"name" plural:"names,source"`
		}{},
		"spec field": struct {
			Name  string   `hcl:"name" plural:"names"`
			Names []string `hcl:"names"`
		}{},
		"two": struct {
			Name string `hcl:"name" plural:"names"`
			Port string `hcl:"port" plural:"ports"`
		}{},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("accepted invalid plural tag")
				}
			}()
			pluralOf(reflect.TypeOf(spec))
		})
	}
}
