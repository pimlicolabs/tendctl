package fleet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/pimlicolabs/tendctl/pkg/config"
)

// fromEnv marks a value that was read from the environment variable name. The
// mark follows it through locals, functions and templates.
type fromEnv struct{ name string }

// fromEnvironment is printed in the place of what was read there.
const fromEnvironment = "(from the environment)"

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
	// Only the environment leaves something unknown, also where HCL drops the
	// marks, as of an unknown key.
	out := Value{Value: v, Range: rng, Env: len(marks) > 0 || !v.IsWhollyKnown()}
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
	case 0:
		return "needs an environment variable that is not set"
	case 1:
		return "needs the environment variable " + v.unset[0] + ", which is not set"
	}
	return "needs the environment variables " + strings.Join(v.unset, ", ") + ", which are not set"
}

// take gives h what its groups and its own block give.
func (h *Host) take(own gives) {
	h.Values = map[string]Value{}
	byGroups := map[string][]Value{}
	for _, name := range h.Groups {
		group := h.fleet.groups[name]
		h.addDirs(group.dirs)
		for variable, v := range group.values {
			if name == all {
				h.Values[variable] = v
			} else {
				byGroups[variable] = append(byGroups[variable], v)
			}
		}
	}
	h.addDirs(own.dirs)
	for _, variable := range slices.Sorted(maps.Keys(byGroups)) {
		if _, ok := own.values[variable]; ok {
			continue // which settles it
		}
		given := byGroups[variable]
		if v, ok := agreed(given); ok {
			h.Values[variable] = v
		} else {
			delete(h.Values, variable)
			h.conflicts = append(h.conflicts, conflict(h.Name, variable, given))
		}
	}
	maps.Copy(h.Values, own.values)
}

// addDirs adds the directories that h does not have, by whatever path.
func (h *Host) addDirs(dirs []Dir) {
	for _, d := range dirs {
		if !slices.ContainsFunc(h.Dirs, func(other Dir) bool { return os.SameFile(d.info, other.info) }) {
			h.Dirs = append(h.Dirs, d)
		}
	}
}

// agreed returns the one value that groups give a variable, and false when they
// give several. They are compared as they are printed, so that a list is the
// same however it was made. What a value that needs an unset environment
// variable would be is not known, so that one stands for all: a run then
// reports the environment variable.
func agreed(given []Value) (Value, bool) {
	out, known := given[0], ""
	for _, v := range given {
		if !v.IsWhollyKnown() {
			out = v
			continue
		}
		text := v.json()
		if known != "" && text != known {
			return Value{}, false
		}
		known = text
	}
	return out, true
}

// conflict says which values the groups of a host give a variable.
func conflict(host, variable string, given []Value) string {
	count := "two"
	if len(given) > 2 {
		count = fmt.Sprint(len(given))
	}
	var out strings.Builder
	fmt.Fprintf(&out, "%s gets %s from %s groups:\n", host, variable, count)
	table := tabwriter.NewWriter(&out, 0, 0, 2, ' ', 0)
	for _, v := range given {
		fmt.Fprintf(table, "  %s\t%s\t%s\n", v, v.From, line(v.Range))
	}
	table.Flush()
	out.WriteString("set it on the host, or in one group")
	return out.String()
}

// String returns the value as JSON on one line, or says that it is from the
// environment: it can be a secret then.
func (v Value) String() string {
	if v.Env {
		return fromEnvironment
	}
	return v.json()
}

// json returns a value that is wholly known as JSON, with the characters &, <
// and > as they are, which cty escapes. JSON has no infinite numbers: a fleet
// file cannot give one, but the default of a config's variable can.
func (v Value) json() string {
	raw, err := ctyjson.Marshal(v.Value, v.Type())
	if err != nil {
		return "(not finite)"
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // keeps every digit
	var plain any
	if err := dec.Decode(&plain); err != nil {
		panic(err)
	}
	var out strings.Builder
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(plain); err != nil {
		panic(err)
	}
	return strings.TrimSuffix(out.String(), "\n")
}
