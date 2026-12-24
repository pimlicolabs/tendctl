package config

import (
	"strings"
	"testing"
)

// diags loads a config and returns its errors, each as "<file>:<line>:
// <message>" with the file relative to dir, one per line.
func diags(t *testing.T, dir string, opts Options) string {
	t.Helper()
	opts.Dirs = []string{dir}
	_, errs := load(t, opts)
	return strings.ReplaceAll(errs, dir+"/", "")
}

func TestVariableTypes(t *testing.T) {
	const show = `file "out" {
  path    = "/out"
  content = jsonencode(var.x)
}
`
	for name, c := range map[string]struct {
		variable string
		text     string // given with --var, unless it is "-"
		want     string
	}{
		"string default":         {`type = string`, "3.10", `"3.10"`},
		"default to string":      {"type = string\n default = 8080", "-", `"8080"`},
		"default to list":        {"type = list(string)\n default = []", "-", `[]`},
		"default list to set":    {"type = set(string)\n default = [\"b\", \"a\", \"b\"]", "-", `["a","b"]`},
		"null default":           {"type = list(string)\n default = null", "-", `null`},
		"given over the default": {"type = number\n default = 1", "2", `2`},
		"number":                 {`type = number`, "-2.5", `-2.5`},
		"bool":                   {`type = bool`, "false", `false`},
		"list":                   {`type = list(string)`, `["a", "3.10", 5]`, `["a","3.10","5"]`},
		"map":                    {`type = map(number)`, `{"a": 1, "b": "2"}`, `{"a":1,"b":2}`},
		"object":                 {`type = object({ name = string, port = number })`, `{"name": "x", "port": 80, "more": true}`, `{"name":"x","port":80}`},
		"tuple":                  {`type = tuple([string, bool])`, `["a", true]`, `["a",true]`},
		"any keeps the text":     {`type = any`, `["a"]`, `"[\"a\"]"`},
		"any keeps a number":     {`type = any`, `3.10`, `"3.10"`},
		"any with a default":     {"type = any\n default = [1, \"a\"]", `-`, `[1,"a"]`},
		"no type keeps the text": {``, `["a"]`, `"[\"a\"]"`},
		"no type, any default":   {`default = { a = 1 }`, `-`, `{"a":1}`},
		"list of any":            {`type = list(any)`, `[1, 2]`, `[1,2]`},
	} {
		dir := write(t, map[string]string{"main.hcl": "variable \"x\" {\n " + c.variable + "\n}\n" + show})
		vars := map[string]string{"x": c.text}
		if c.text == "-" {
			vars = nil
		}
		// --var and TEND_VAR_ read alike.
		for _, opts := range []Options{{Vars: vars}, {EnvVars: vars}} {
			opts.Dirs, opts.Facts = []string{dir}, testFacts
			g, err := load(t, opts)
			if err != "" {
				t.Errorf("%s: %s", name, err)
				continue
			}
			if got := spec(t, g, "file.out")["content"]; got != c.want {
				t.Errorf("%s: %v, want %s", name, got, c.want)
			}
		}
		if c.text != "-" {
			if err := diags(t, dir, Options{}); err != "" { // without a value it is unknown
				t.Errorf("%s: only checking: %s", name, err)
			}
		}
	}
}

func TestVariableTypeErrors(t *testing.T) {
	for name, c := range map[string]struct {
		src  string
		text string
		want string
	}{
		"default":               {"variable \"x\" {\n type = list(string)\n default = \"a\"\n}", "-", `main.hcl:3,12-15: variable "x" must be list(string): list of string required`},
		"default with a value":  {"variable \"x\" {\n type = number\n default = \"a\"\n}", "5", `main.hcl:3,12-15: variable "x" must be number: a number is required`},
		"element of a default":  {"variable \"x\" {\n type = map(bool)\n default = { a = \"no\" }\n}", "-", `variable "x" must be map(bool): ["a"]: a bool is required`},
		"deep in a default":     {"variable \"x\" {\n type = map(object({ ports = set(number) }))\n default = { \"y z\" = { ports = [1, \"no\"] } }\n}", "-", `variable "x" must be map(object({ports=set(number)})): ["y z"].ports[1]: a number is required`},
		"element of JSON":       {"variable \"x\" {\n type = list(object({ port = number }))\n}", `[{"port": 1}, {"port": "http"}]`, `variable "x" must be list(object({port=number})): [1].port: a number is required`},
		"attribute":             {"variable \"x\" {\n type = object({ port = number })\n}", `{"port": "http"}`, `variable "x" must be object({port=number}): .port: a number is required`},
		"unknown type":          {"variable \"x\" {\n type = text\n}", "a", `main.hcl:2,9-13: Invalid type specification`},
		"type in quotes":        {"variable \"x\" {\n type = \"string\"\n}", "a", `Invalid type specification`},
		"number":                {"variable \"x\" {\n type = number\n}", "many", `main.hcl:1,1-13: variable "x" must be number: a number is required`},
		"number that changes":   {"variable \"x\" {\n type = number\n}", "3.10", `variable "x" must be number: 3.10 reads as 3.1: write that, or give the variable the type string`},
		"bool":                  {"variable \"x\" {\n type = bool\n}", "yes", `variable "x" must be bool: a bool is required`},
		"not JSON":              {"variable \"x\" {\n type = list(string)\n}", "a,b", `variable "x" must be list(string): the value given is read as JSON: invalid character 'a'`},
		"more than JSON":        {"variable \"x\" {\n type = list(string)\n}", "[] []", `the value given is read as JSON`},
		"empty":                 {"variable \"x\" {\n type = list(string)\n}", "", `the value given is read as JSON`},
		"other JSON":            {"variable \"x\" {\n type = list(string)\n}", `{"a": "b"}`, `variable "x" must be list(string): list of string required`},
		"missing attribute":     {"variable \"x\" {\n type = object({ a = string, b = string })\n}", `{"a": "b"}`, `attribute "b" is required`},
		"JSON number, version":  {"variable \"x\" {\n type = list(string)\n}", `["a", 3.10]`, `3.10 is a number, which reads as 3.1: write "3.10", in quotes, for text, or 3.1 for the number`},
		"JSON number, nested":   {"variable \"x\" {\n type = map(list(string))\n}", `{"a": [1.0]}`, `1.0 is a number, which reads as 1`},
		"JSON number, exponent": {"variable \"x\" {\n type = list(number)\n}", `[1e3]`, `1e3 is a number, which reads as 1000`},
	} {
		dir := write(t, map[string]string{"main.hcl": c.src})
		vars := map[string]string{"x": c.text}
		if c.text == "-" {
			vars = nil
		}
		if got := diags(t, dir, Options{Vars: vars, Facts: testFacts}); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		if c.text == "-" {
			if got := diags(t, dir, Options{}); !strings.Contains(got, c.want) {
				t.Errorf("%s: only checking: %q, want %q", name, got, c.want)
			}
		}
	}
}

// An unknown variable is unknown of its type: what cannot take it is an error
// when only checking too.
func TestUnknownVariablesHaveTheirType(t *testing.T) {
	const use = "\nfile \"a\" {\n for_each = var.x\n path = \"/a\"\n}"
	if got := diags(t, write(t, map[string]string{"main.hcl": "variable \"x\" {\n type = list(string)\n}" + use}), Options{}); got != "" {
		t.Error(got)
	}
	const mode = "\nfile \"a\" {\n path = \"/a\"\n mode = var.x\n}"
	if got := diags(t, write(t, map[string]string{"main.hcl": "variable \"x\" {\n type = list(string)\n}" + mode}), Options{}); !strings.Contains(got, "main.hcl:6,9-14: mode: string required") {
		t.Error(got)
	}
	if got := diags(t, write(t, map[string]string{"main.hcl": "variable \"x\" {}" + mode}), Options{}); got != "" {
		t.Error(got)
	}
}
