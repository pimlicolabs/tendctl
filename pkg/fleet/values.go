package fleet

import (
	"os"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/pimlicolabs/tendctl/pkg/config"
)

// fromEnv marks a value that was read from the environment variable name. The
// mark follows it through locals, functions and templates.
type fromEnv struct{ name string }

// functions returns the functions of a fleet file in dir: those of configs,
// with an env that marks what it returns. That of an unset variable is unknown,
// so that it is an error only for a host that needs it.
func functions(dir string) map[string]function.Function {
	fns := config.Functions(dir, true)
	// In this map, since templates call env through it.
	fns["env"] = function.New(&function.Spec{
		Params: []function.Parameter{{Name: "name", Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			name := args[0].AsString()
			out := cty.UnknownVal(cty.String)
			if v, ok := os.LookupEnv(name); ok {
				out = cty.StringVal(v)
			}
			return out.Mark(fromEnv{name}), nil
		},
	})
	return fns
}

// newValue takes the marks off v, which is written at rng.
func newValue(v cty.Value, rng hcl.Range) Value {
	v, marks := v.UnmarkDeep()
	out := Value{Value: v, Range: rng, Env: len(marks) > 0}
	// Marks alone do not say that something is missing: a conditional has
	// those of the branch that is not taken too.
	if v.IsWhollyKnown() {
		return out
	}
	for m := range marks {
		if e, ok := m.(fromEnv); ok {
			if _, set := os.LookupEnv(e.name); !set {
				out.unset = append(out.unset, e.name)
			}
		}
	}
	slices.Sort(out.unset)
	return out
}

// needs says what a value that is not wholly known lacks.
func (v Value) needs() string {
	switch len(v.unset) {
	case 0: // HCL drops the marks of an unknown key, for one
		return "needs an environment variable that is not set"
	case 1:
		return "needs the environment variable " + v.unset[0] + ", which is not set"
	}
	return "needs the environment variables " + strings.Join(v.unset, ", ") + ", which are not set"
}
