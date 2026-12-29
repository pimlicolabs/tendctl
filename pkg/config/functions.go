package config

import (
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	yaml "github.com/zclconf/go-cty-yaml"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
	yamlv3 "go.yaml.in/yaml/v3"

	"github.com/pimlicolabs/tendctl/pkg/plist"
)

// Functions returns the functions available to a config file in dir, by name.
// The set is fixed: configs cannot define their own. env() returns an unknown
// value for unset variables when partial is true. Templates can call what is
// in the map that it returns.
func Functions(dir string, partial bool) map[string]function.Function {
	fns := functionsOver(files{dir: dir})
	fns["env"] = discreet("env", envFunc(partial))
	return fns
}

// moduleFunctions returns the functions available to the files of a module.
// What a module takes from the machine that runs tend, its call shows: it has
// no env, and reads only what is in dir.
func moduleFunctions(dir *directory) map[string]function.Function {
	return functionsOver(files{dir: dir.path, within: dir.real})
}

const noEnv = `env cannot be used in a module: pass the value in from the call, such as token = env("TOKEN")`

// functionsOver returns the functions but for env. Templates can call what is
// in the map that it returns.
func functionsOver(dir files) map[string]function.Function {
	fns := map[string]function.Function{
		"can":        canFunc,
		"coalesce":   stdlib.CoalesceFunc,
		"concat":     stdlib.ConcatFunc,
		"contains":   stdlib.ContainsFunc,
		"distinct":   stdlib.DistinctFunc,
		"flatten":    stdlib.FlattenFunc,
		"format":     describe(stdlib.FormatFunc, "Formats the arguments with a printf-style format string, such as \"%s:%d\"."),
		"indent":     stdlib.IndentFunc,
		"join":       stdlib.JoinFunc,
		"jsondecode": jsonDecodeFunc,
		"jsonencode": stdlib.JSONEncodeFunc,
		"keys":       stdlib.KeysFunc,
		"length":     stdlib.LengthFunc,
		"lookup":     stdlib.LookupFunc,
		"lower":      stdlib.LowerFunc,
		"merge":      stdlib.MergeFunc,
		"one":        oneFunc,
		"range":      describe(stdlib.RangeFunc, "Returns a list of numbers: range(limit), range(start, limit) or range(start, limit, step). It starts at start, or 0, and ends before limit, which is not in the list. The step is 1 if none is given, or -1 if limit is below start. Fails if the list would have more than 1024 numbers."),
		"regex":      describe(stdlib.RegexFunc, "Returns the first match of a pattern in a string: its text, or a list of what the groups of the pattern matched, or an object of that if the groups have names. Fails without a match."),
		"replace":    replaceFunc,
		"sort":       stdlib.SortFunc,
		"split":      stdlib.SplitFunc,
		"tolist":     describe(stdlib.MakeToFunc(cty.List(cty.DynamicPseudoType)), "Converts a set or tuple to a list."),
		"tomap":      describe(stdlib.MakeToFunc(cty.Map(cty.DynamicPseudoType)), "Converts an object to a map, whose values all have one type."),
		"toset":      describe(stdlib.MakeToFunc(cty.Set(cty.DynamicPseudoType)), "Converts a list or tuple to a set, dropping duplicates and order."),
		"trimprefix": stdlib.TrimPrefixFunc,
		"trimspace":  stdlib.TrimSpaceFunc,
		"trimsuffix": describe(stdlib.TrimSuffixFunc, "Removes the given suffix from the end of the given string, if present."),
		"try":        tryFunc,
		"upper":      stdlib.UpperFunc,
		"values":     stdlib.ValuesFunc,
		"yamldecode": yamlDecodeFunc,
		"yamlencode": describe(yaml.YAMLEncodeFunc, "Returns a value as YAML. The keys of a map or object are sorted, and texts are in quotes, so that one such as \"yes\" or \"0644\" stays a text."),
		"file":       fileFunc(dir),
	}
	fns["base64decode"] = base64DecodeFunc
	fns["base64encode"] = base64EncodeFunc
	fns["urlencode"] = urlEncodeFunc
	// Listing and reading a directory of the config, to mirror it.
	fns["fileset"] = listFunc(dir, filesetDoc, listFiles)
	fns["dirset"] = listFunc(dir, dirsetDoc, listDirs)
	fns["symlinkset"] = listFunc(dir, symlinksetDoc, listLinks)
	fns["filebase64"] = fileBase64Func(dir)
	fns["fileexecutable"] = fileExecutableFunc(dir)
	fns["fileexists"] = fileExistsFunc(dir)
	fns["plistencode"] = plistEncodeFunc
	fns["setsubtract"] = stdlib.SetSubtractFunc
	fns["templatefile"] = templateFileFunc(dir, fns)
	// In this map, since templates call functions through it.
	for name, f := range fns {
		fns[name] = discreet(name, f)
	}
	fns["sensitive"] = sensitiveFunc
	return fns
}

// jsonDecodeFunc is the library's function for a text that is one JSON value and
// has no key twice in an object. The library takes the last of these, and what
// the others say would be lost without a word.
var jsonDecodeFunc = function.New(&function.Spec{
	Description: "Parses a string as JSON. An object of it becomes an object, and an array a list whose elements can have different types. Fails if an object has a key twice.",
	Params:      []function.Parameter{{Name: "str", Type: cty.String}},
	Type: func(args []cty.Value) (cty.Type, error) {
		if args[0].IsKnown() {
			text := jsontext.Value(args[0].AsString())
			if err := text.Compact(jsontext.AllowDuplicateNames(false)); err != nil {
				return cty.NilType, fmt.Errorf("the text is not valid JSON: %w", err)
			}
		}
		return stdlib.JSONDecodeFunc.ReturnTypeForValues(args)
	},
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) { return stdlib.JSONDecodeFunc.Call(args) },
})

// yamlDecodeFunc is the library's function for a text that has no key twice in a
// mapping, for the reason that jsonDecodeFunc has. The library cannot tell, and the
// other parser of YAML can.
var yamlDecodeFunc = function.New(&function.Spec{
	Description: "Parses a string as YAML. A mapping of it becomes an object, and a sequence a list whose elements can have different types. As in Terraform, yes, no, on, off, y and n without quotes are true and false, also as keys. Fails if a mapping has a key twice, or if there is more than one document.",
	Params:      []function.Parameter{{Name: "str", Type: cty.String}},
	Type: func(args []cty.Value) (cty.Type, error) {
		if args[0].IsKnown() {
			var ignored any
			if err := yamlv3.Unmarshal([]byte(args[0].AsString()), &ignored); err != nil {
				return cty.NilType, fmt.Errorf("the text is not valid YAML: %w", err)
			}
		}
		return yaml.YAMLDecodeFunc.ReturnTypeForValues(args)
	},
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) { return yaml.YAMLDecodeFunc.Call(args) },
})

var base64EncodeFunc = function.New(&function.Spec{
	Description: "Returns a string base64-encoded. For the content of a file use filebase64, which also reads binary files.",
	Params:      []function.Parameter{{Name: "str", Type: cty.String}},
	Type:        function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		return cty.StringVal(base64.StdEncoding.EncodeToString([]byte(args[0].AsString()))), nil
	},
})

var base64DecodeFunc = function.New(&function.Spec{
	Description: "Returns the text that a base64-encoded string holds. Fails if that is not valid UTF-8.",
	Params:      []function.Parameter{{Name: "str", Type: cty.String}},
	Type:        function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		raw, err := base64.StdEncoding.DecodeString(args[0].AsString())
		if err != nil {
			return cty.NilVal, err
		}
		if !utf8.Valid(raw) {
			return cty.NilVal, errors.New("what the string holds is not valid UTF-8")
		}
		return cty.StringVal(string(raw)), nil
	},
})

var urlEncodeFunc = function.New(&function.Spec{
	Description: "Returns a string as it is written in the query of a URL: every character that means something in a URL becomes % and its code, and a space +.",
	Params:      []function.Parameter{{Name: "str", Type: cty.String}},
	Type:        function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		return cty.StringVal(url.QueryEscape(args[0].AsString())), nil
	},
})

// replaceFunc is what Terraform has: the library's two functions in one. Of a //
// Terraform makes a pattern that matches between all characters.
var replaceFunc = function.New(&function.Spec{
	Description: "Replaces substr wherever it is in a string. A substr between slashes is a pattern, and $1 in replace is then what its first group matched. So a directory with a slash at both ends is a pattern too: leave out the last slash in both.",
	Params:      stdlib.ReplaceFunc.Params(),
	Type:        function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		if p := args[1].AsString(); len(p) > 2 && strings.HasPrefix(p, "/") && strings.HasSuffix(p, "/") {
			return stdlib.RegexReplace(args[0], cty.StringVal(p[1:len(p)-1]), args[2])
		}
		return stdlib.ReplaceFunc.Call(args)
	},
})

var oneFunc = function.New(&function.Spec{
	Description: "Returns the only element of a list or set, or null if it is empty. Fails if there are more.",
	Params:      []function.Parameter{{Name: "list", Type: cty.DynamicPseudoType}},
	Type: func(args []cty.Value) (cty.Type, error) {
		ty := args[0].Type()
		switch {
		case ty.IsListType() || ty.IsSetType():
			return ty.ElementType(), nil
		case ty.IsTupleType() && ty.Length() == 0:
			return cty.DynamicPseudoType, nil
		case ty.IsTupleType() && ty.Length() == 1:
			return ty.TupleElementType(0), nil
		case ty.IsTupleType():
			return cty.NilType, fmt.Errorf("the list has %d elements, not one or none", ty.Length())
		}
		return cty.NilType, fmt.Errorf("it takes a list or a set, not %s", ty.FriendlyName())
	},
	Impl: func(args []cty.Value, ty cty.Type) (cty.Value, error) {
		if !args[0].Length().IsKnown() { // a set with something unknown
			return cty.UnknownVal(ty), nil
		}
		switch n := args[0].LengthInt(); n {
		case 0:
			return cty.NullVal(ty), nil
		case 1:
			return args[0].AsValueSlice()[0], nil
		default:
			return cty.NilVal, fmt.Errorf("the list has %d elements, not one or none", n)
		}
	},
})

var plistEncodeFunc = function.New(&function.Spec{
	Description: "Returns a value as an XML property list, the format of macOS's settings and of launchd's jobs. A map or object becomes a dict with sorted keys, a list an array, a whole number an integer and any other number a real. Fails on null, which a property list cannot have.",
	Params:      []function.Parameter{{Name: "val", Type: cty.DynamicPseudoType}},
	Type:        function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		if !args[0].IsWhollyKnown() {
			return cty.UnknownVal(cty.String), nil
		}
		v, err := toJSON(args[0])
		if err != nil {
			return cty.NilVal, err
		}
		out, err := plist.XML(v)
		return cty.StringVal(string(out)), err
	},
})

// describe replaces a library function's description, where the original is
// wrong or unclear in tend's reference.
func describe(f function.Function, doc string) function.Function {
	return f.WithNewDescriptions(doc, make([]string, len(f.Params())))
}

// files are what the functions of a config file can read.
type files struct {
	// dir is the directory that paths are relative to.
	dir string
	// within is the one directory that can be read, without links in its path,
	// or "" for any.
	within string
}

// resolve returns where path is, and refuses what is not within f. In a module
// it returns the path without links that it checked, so that nothing else can
// be read.
func (f files) resolve(path string) (string, error) {
	at := path
	if !filepath.IsAbs(path) {
		at = filepath.Join(f.dir, path)
	}
	if f.within == "" {
		return at, nil
	}
	real, err := realPath(at)
	if err != nil {
		return "", err
	}
	if !isIn(f.within, real) {
		return "", fmt.Errorf("%s is outside the directory of the module, %s, and a module reads only its own files: pass the content in from the call", path, f.dir)
	}
	return real, nil
}

// isIn reports whether path is dir or in it, both without links.
func isIn(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

// realPath returns the absolute path without links that path leads to. As when
// it is opened, a .. goes up from where the links before it lead, the working
// directory's included, so path is not cleaned before. Where path stops to
// exist, the rest is taken as it is. A link is not: opening it can lead to what
// has no path, such as a pipe behind /dev/stdin.
func realPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = wd + "/" + path
	}
	real, err := filepath.EvalSymlinks(path)
	if err == nil || path == "/" {
		return real, err
	}
	path = strings.TrimRight(path, "/")
	if to, lerr := os.Readlink(path); lerr == nil {
		return "", fmt.Errorf("%s is a link to %s: %w", path, to, err)
	}
	parent, name := filepath.Split(path)
	real, err = realPath(parent)
	return filepath.Join(real, name), err
}

func envFunc(partial bool) function.Function {
	return function.New(&function.Spec{
		Description: "Returns the value of an environment variable on the machine running tend. Fails if it is unset. A module cannot call it: the call passes the value in.",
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

func fileFunc(dir files) function.Function {
	return function.New(&function.Spec{
		Description: "Returns the content of a file, relative to the config file's directory. Fails if it is not valid UTF-8: use filebase64 for binary files. In a module this function, and every other that takes a path, reads only the module's own directory.",
		Params:      []function.Parameter{{Name: "path", Type: cty.String}},
		Type:        function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			path, err := dir.resolve(args[0].AsString())
			if err != nil {
				return cty.NilVal, err
			}
			raw, err := readUTF8(path)
			if err != nil {
				return cty.NilVal, err
			}
			return cty.StringVal(string(raw)), nil
		},
	})
}

// readUTF8 reads a text file. A string holds UTF-8 only: other bytes would
// reach the host as U+FFFD.
func readUTF8(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("%s is not valid UTF-8: use filebase64 for binary files", path)
	}
	return raw, nil
}

// regularFile resolves path and requires a regular file there, following
// symbolic links.
func regularFile(dir files, path string) (string, os.FileInfo, error) {
	p, err := dir.resolve(path)
	if err != nil {
		return "", nil, err
	}
	fi, err := os.Stat(p)
	if err != nil {
		return "", nil, err
	}
	if !fi.Mode().IsRegular() {
		return "", nil, fmt.Errorf("%s is not a regular file", p)
	}
	return p, fi, nil
}

func fileBase64Func(dir files) function.Function {
	return function.New(&function.Spec{
		Description: "Returns the content of a file, relative to the config file's directory, base64-encoded: use it for a file's content_base64.",
		Params:      []function.Parameter{{Name: "path", Type: cty.String}},
		Type:        function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			p, _, err := regularFile(dir, args[0].AsString())
			if err != nil {
				return cty.NilVal, err
			}
			raw, err := os.ReadFile(p)
			if err != nil {
				return cty.NilVal, err
			}
			return cty.StringVal(base64.StdEncoding.EncodeToString(raw)), nil
		},
	})
}

func fileExecutableFunc(dir files) function.Function {
	return function.New(&function.Spec{
		Description: `Reports whether a file, relative to the config file's directory, is executable by its owner, the one permission bit git keeps, as in mode = fileexecutable(p) ? "0755" : "0644".`,
		Params:      []function.Parameter{{Name: "path", Type: cty.String}},
		Type:        function.StaticReturnType(cty.Bool),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			_, fi, err := regularFile(dir, args[0].AsString())
			if err != nil {
				return cty.NilVal, err
			}
			return cty.BoolVal(fi.Mode()&0o100 != 0), nil
		},
	})
}

func fileExistsFunc(dir files) function.Function {
	return function.New(&function.Spec{
		Description: "Reports whether there is a file, relative to the config file's directory. Fails if there is something else, such as a directory.",
		Params:      []function.Parameter{{Name: "path", Type: cty.String}},
		Type:        function.StaticReturnType(cty.Bool),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			_, _, err := regularFile(dir, args[0].AsString())
			if errors.Is(err, fs.ErrNotExist) {
				return cty.False, nil
			}
			return cty.True, err
		},
	})
}

// templateFileFunc renders a file as an HCL template (${...} and %{...}),
// with the given variables and the same functions.
func templateFileFunc(dir files, fns map[string]function.Function) function.Function {
	return function.New(&function.Spec{
		Description: "Renders a file, relative to the config file's directory, as an HCL template with the given variables.",
		Params: []function.Parameter{
			{Name: "path", Type: cty.String},
			// With its marks, for the functions that the template calls.
			{Name: "vars", Type: cty.DynamicPseudoType, AllowMarked: true},
		},
		Type: function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			path, err := dir.resolve(args[0].AsString())
			if err != nil {
				return cty.NilVal, err
			}
			src, err := readUTF8(path)
			if err != nil {
				return cty.NilVal, err
			}
			vars, marks := args[1].Unmark()
			if !vars.Type().IsObjectType() && !vars.Type().IsMapType() {
				return cty.NilVal, fmt.Errorf("vars must be an object, such as { domain = var.domain }")
			}
			expr, diags := hclsyntax.ParseTemplate(src, path, hcl.InitialPos)
			if !diags.HasErrors() {
				var wrong hcl.Diagnostics
				if dir.within != "" {
					wrong = envCalls(expr)
				}
				if !wrong.HasErrors() {
					wrong = UnknownFunctions(expr, fns)
				}
				if wrong.HasErrors() {
					return cty.NilVal, wrong
				}
			}
			if !vars.IsWhollyKnown() {
				_, marks := args[1].UnmarkDeep()
				return cty.UnknownVal(cty.String).WithMarks(marks), nil
			}
			if diags.HasErrors() {
				return cty.NilVal, diags
			}
			named := vars.AsValueMap()
			for name, v := range named {
				named[name] = v.WithMarks(marks)
			}
			out, diags := Evaluate(expr, &hcl.EvalContext{Variables: named, Functions: fns})
			if diags.HasErrors() {
				return cty.NilVal, diags
			}
			if !out.IsKnown() {
				return cty.UnknownVal(cty.String).WithSameMarks(out), nil
			}
			return out, nil
		},
	})
}
