package config

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
)

// Functions returns the functions configs can call, by name, for
// documentation.
func Functions() map[string]function.Function { return functions(".", true) }

// functions returns the functions available to a config file in dir. The
// set is fixed: configs cannot define their own. env() returns an unknown
// value for unset variables when partial is true.
func functions(dir string, partial bool) map[string]function.Function {
	fns := map[string]function.Function{
		"coalesce":   stdlib.CoalesceFunc,
		"concat":     stdlib.ConcatFunc,
		"contains":   stdlib.ContainsFunc,
		"distinct":   stdlib.DistinctFunc,
		"flatten":    stdlib.FlattenFunc,
		"format":     describe(stdlib.FormatFunc, "Formats the arguments with a printf-style format string, such as \"%s:%d\"."),
		"indent":     stdlib.IndentFunc,
		"join":       stdlib.JoinFunc,
		"jsonencode": stdlib.JSONEncodeFunc,
		"keys":       stdlib.KeysFunc,
		"length":     stdlib.LengthFunc,
		"lookup":     stdlib.LookupFunc,
		"lower":      stdlib.LowerFunc,
		"merge":      stdlib.MergeFunc,
		"replace":    stdlib.ReplaceFunc,
		"sort":       stdlib.SortFunc,
		"split":      stdlib.SplitFunc,
		"tolist":     describe(stdlib.MakeToFunc(cty.List(cty.DynamicPseudoType)), "Converts a set or tuple to a list."),
		"tomap":      describe(stdlib.MakeToFunc(cty.Map(cty.DynamicPseudoType)), "Converts an object to a map, whose values all have one type."),
		"toset":      describe(stdlib.MakeToFunc(cty.Set(cty.DynamicPseudoType)), "Converts a list or tuple to a set, dropping duplicates and order."),
		"trimprefix": stdlib.TrimPrefixFunc,
		"trimspace":  stdlib.TrimSpaceFunc,
		"trimsuffix": describe(stdlib.TrimSuffixFunc, "Removes the given suffix from the end of the given string, if present."),
		"upper":      stdlib.UpperFunc,
		"values":     stdlib.ValuesFunc,
		"env":        envFunc(partial),
		"file":       fileFunc(dir),
	}
	fns["templatefile"] = templateFileFunc(dir, fns)
	return fns
}

// describe replaces a library function's description, where the original is
// wrong or unclear in tend's reference.
func describe(f function.Function, doc string) function.Function {
	return f.WithNewDescriptions(doc, make([]string, len(f.Params())))
}

// resolve makes a path relative to the config file's directory.
func resolve(dir, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(dir, p)
}

func envFunc(partial bool) function.Function {
	return function.New(&function.Spec{
		Description: "Returns the value of an environment variable on the machine running tend. Fails if it is unset.",
		Params:      []function.Parameter{{Name: "name", Type: cty.String}},
		Type:        function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			name := args[0].AsString()
			v, ok := os.LookupEnv(name)
			if !ok {
				if partial {
					return cty.UnknownVal(cty.String), nil
				}
				return cty.NilVal, fmt.Errorf("environment variable %s is not set", name)
			}
			return cty.StringVal(v), nil
		},
	})
}

func fileFunc(dir string) function.Function {
	return function.New(&function.Spec{
		Description: "Returns the content of a file, relative to the config file's directory.",
		Params:      []function.Parameter{{Name: "path", Type: cty.String}},
		Type:        function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			raw, err := os.ReadFile(resolve(dir, args[0].AsString()))
			if err != nil {
				return cty.NilVal, err
			}
			return cty.StringVal(string(raw)), nil
		},
	})
}

// templateFileFunc renders a file as an HCL template (${...} and %{...}),
// with the given variables and the same functions.
func templateFileFunc(dir string, fns map[string]function.Function) function.Function {
	return function.New(&function.Spec{
		Description: "Renders a file, relative to the config file's directory, as an HCL template with the given variables.",
		Params: []function.Parameter{
			{Name: "path", Type: cty.String},
			{Name: "vars", Type: cty.DynamicPseudoType},
		},
		Type: function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			path := resolve(dir, args[0].AsString())
			src, err := os.ReadFile(path)
			if err != nil {
				return cty.NilVal, err
			}
			vars := args[1]
			if !vars.Type().IsObjectType() && !vars.Type().IsMapType() {
				return cty.NilVal, fmt.Errorf("vars must be an object, such as { domain = var.domain }")
			}
			if !vars.IsWhollyKnown() {
				return cty.UnknownVal(cty.String), nil
			}
			expr, diags := hclsyntax.ParseTemplate(src, path, hcl.InitialPos)
			if diags.HasErrors() {
				return cty.NilVal, diags
			}
			out, diags := expr.Value(&hcl.EvalContext{Variables: vars.AsValueMap(), Functions: fns})
			if diags.HasErrors() {
				return cty.NilVal, diags
			}
			if !out.IsKnown() {
				return cty.UnknownVal(cty.String), nil
			}
			return out, nil
		},
	})
}
