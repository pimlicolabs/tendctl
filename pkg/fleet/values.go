package fleet

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/secret"
)

// fromEnv marks a value that was read from the environment variable name. The
// mark follows it through locals, functions and templates.
type fromEnv struct{ name string }

// fromEnvironment is printed in the place of what was read there.
const fromEnvironment = "(from the environment)"

// functions returns the functions of a fleet file in dir: those of configs,
// with an env that marks what it returns and without errors that show such a
// value. That of an unset variable is unknown, so that it is an error only for
// a host that needs it.
func functions(dir string) map[string]function.Function {
	fns := config.Functions(dir, true)
	// In this map, since templates call functions through it.
	for name, f := range fns {
		fns[name] = config.Wrap(f, hideArguments, func(_ []cty.Value, v cty.Value) cty.Value { return v })
	}
	fns["env"] = function.New(&function.Spec{
		Params: []function.Parameter{{Name: "name", Type: cty.String, AllowMarked: true, AllowUnknown: true}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			// A name that is itself from the environment keeps the marks it
			// has: its own would show it.
			name, marks := args[0].Unmark()
			out := cty.UnknownVal(cty.String)
			if name.IsKnown() {
				if v, ok := os.LookupEnv(name.AsString()); ok {
					out = cty.StringVal(v)
				}
				if len(marks) == 0 {
					marks = cty.NewValueMarks(fromEnv{name.AsString()})
				}
			}
			return out.WithMarks(marks), nil
		},
	})
	return fns
}

// hideArguments returns the error of a call with args without what is from the
// environment in it. That of a template has the errors in the template, which
// can read the environment itself. The functions of configs hide what is
// sensitive.
func hideArguments(args []cty.Value, err error) error {
	if slices.ContainsFunc(args, config.IsSensitive) {
		return err
	}
	if slices.ContainsFunc(args, cty.Value.ContainsMarked) {
		return errors.New("an argument was read from the environment, and is not shown")
	}
	if diags, ok := errors.AsType[hcl.Diagnostics](err); ok {
		for _, d := range diags {
			quoteNothing(d)
		}
	}
	return err
}

// newValue takes the marks off v, which is written at rng.
func newValue(v cty.Value, rng hcl.Range) Value {
	marked := config.OnlySensitive(v)
	v, marks := v.UnmarkDeep()
	// Only the environment leaves something unknown, also where HCL drops the
	// marks, as of an unknown key.
	out := Value{Value: v, Range: rng, Env: !v.IsWhollyKnown(), Sensitive: config.IsSensitive(marked), marked: marked}
	for m := range marks {
		if _, ok := m.(fromEnv); ok {
			out.Env = true
		}
	}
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

// lack is what Host.lacks says when the attribute called name is v, which is not
// wholly known.
func (v Value) lack(name string) string { return line(v.Range) + ": " + name + " " + v.needs() }

// With returns v with what a config's variable made of it.
func (v Value) With(made cty.Value) Value {
	v.Value, _ = made.UnmarkDeep()
	v.Sensitive = v.Sensitive || config.IsSensitive(made)
	return v
}

// secrets returns the texts of v that errors must not show.
func (v Value) secrets() []string {
	if v.Env && v.IsKnown() && v.Type() == cty.String {
		return []string{v.AsString()}
	}
	return config.SensitiveTexts(v.marked)
}

// quoted returns a text that is v or a part of it, as errors show it.
func (v Value) quoted(text string) string {
	if v.Sensitive {
		return secret.Shown
	}
	if v.Env {
		return fromEnvironment
	}
	return strconv.Quote(text)
}

// take gives h what its groups and its own block give. What its config marks as
// sensitive is so from here on: wherever a value is printed, and in the config of
// another host that reads it.
func (h *Host) take(own gives) {
	for _, name := range h.Groups {
		h.addDirs(h.fleet.groups[name].dirs)
	}
	h.addDirs(own.dirs)
	declared, err := config.SensitiveVariables(h.paths())
	mark := func(variable string, v Value) Value {
		if err != nil || declared[variable] { // what cannot be read is an error of the config
			v.Sensitive, v.marked = true, config.Sensitive(v.marked)
		}
		return v
	}

	h.Values = map[string]Value{}
	byGroups := map[string][]Value{}
	for _, name := range h.Groups {
		for variable, v := range h.fleet.groups[name].values {
			v = mark(variable, v)
			if name == all {
				h.Values[variable] = v
			} else {
				byGroups[variable] = append(byGroups[variable], v)
			}
		}
	}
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
	for variable, v := range own.values {
		h.Values[variable] = mark(variable, v)
	}
}

// takeSSHOptions gives h the ssh options of its own block, then those of its
// groups in their order, and those of all last.
func (h *Host) takeSSHOptions(own gives) {
	given := []sshOptions{own.sshOptions}
	for _, name := range h.Groups[1:] {
		given = append(given, h.fleet.groups[name].sshOptions)
	}
	for _, o := range append(given, h.fleet.groups[all].sshOptions) {
		h.sshOptions = append(h.sshOptions, o.args...)
		h.optionsHidden = h.optionsHidden || o.hidden
		if o.lack != "" {
			h.lacks = append(h.lacks, o.lack)
		}
	}
}

// paths returns where the config directories of h are.
func (h *Host) paths() []string {
	var out []string
	for _, d := range h.Dirs {
		out = append(out, d.Path)
	}
	return out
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
		if v.Sensitive && out.IsWhollyKnown() {
			out = v // the same, and not to be printed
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

// String returns the value as JSON on one line, or says that it is sensitive, or
// that it is from the environment: it can be a secret then.
func (v Value) String() string {
	switch {
	case v.Sensitive:
		return secret.Shown
	case v.Env:
		return fromEnvironment
	}
	return v.json()
}

// Clear is String, but shows a sensitive value.
func (v Value) Clear() string {
	if v.Sensitive && v.IsWhollyKnown() {
		return v.json()
	}
	return v.String()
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

// object returns what the config of h sees as fleet: what the file declares
// about every host, but not how one is reached. A variable that the groups of a
// host disagree on is missing, and a value that needs an unset environment
// variable is not known. The errors of f say so to a config that reads them.
func (f *Fleet) object(h *Host) cty.Value {
	members := map[string]map[string]cty.Value{}
	for name := range f.groups {
		members[name] = map[string]cty.Value{} // also without a host
	}
	for _, member := range f.Hosts {
		object := member.object()
		for _, name := range member.Groups {
			members[name][member.Name] = object
		}
	}
	groups := map[string]cty.Value{}
	for name, hosts := range members {
		groups[name] = cty.ObjectVal(hosts)
	}
	return cty.ObjectVal(map[string]cty.Value{"hosts": groups[all], "groups": cty.ObjectVal(groups), "host": h.object()})
}

func (h *Host) object() cty.Value {
	vars := map[string]cty.Value{}
	for name, v := range h.Values {
		vars[name] = v.marked
	}
	var groups []cty.Value
	for _, name := range h.Groups {
		groups = append(groups, cty.StringVal(name))
	}
	return cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal(h.Name), "groups": cty.ListVal(groups), "vars": cty.ObjectVal(vars)})
}

// errors returns what is wrong with the values of the hosts of each group, for
// a config that reads them.
func (f *Fleet) errors(run bool) map[string]hcl.Diagnostics {
	out := map[string]hcl.Diagnostics{}
	for _, h := range f.Hosts {
		diags := h.errors(run)
		for _, d := range diags {
			d.Detail = fmt.Sprintf("This config reads the values of %s through fleet.", h.Name)
		}
		for _, name := range h.Groups {
			out[name] = append(out[name], diags...)
		}
	}
	return out
}
