package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/facts"
)

// HCL keeps the last value of a key that is in a map twice, and says nothing.
func TestRepeatedKeys(t *testing.T) {
	file := func(forEach, content string) string {
		return "file \"x\" {\n for_each = " + forEach + "\n path = \"/x/${each.key}\"\n content = jsonencode(" + content + ")\n}\n"
	}
	run := func(env string) string {
		return "exec \"x\" {\n command = \"true\"\n unless = \"true\"\n irreversible = true\n env = " + env + "\n}\n"
	}
	const k = "locals { k = \"a\" }\n"
	for name, c := range map[string]struct {
		main string
		// want is where a key is that is there already, and where it is first.
		want [][2]string
	}{
		"for_each":           {file("{\n  a = 1\n  a = 2\n }", "each.value"), [][2]string{{"4,3-4", "3,3-4"}}},
		"locals":             {"locals {\n m = {\n  a = 1\n  b = 2\n  a = 3\n }\n}", [][2]string{{"5,3-4", "3,3-4"}}},
		"argument":           {run("{ A = \"1\", A = \"2\" }"), [][2]string{{"5,19-20", "5,10-11"}}},
		"variable":           {"variable \"m\" {\n default = {\n  a = 1\n  a = 2\n }\n}", [][2]string{{"4,3-4", "3,3-4"}}},
		"three times":        {"locals {\n m = {\n  a = 1\n  a = 2\n  a = 3\n }\n}", [][2]string{{"4,3-4", "3,3-4"}, {"5,3-4", "3,3-4"}}},
		"nested":             {"locals {\n m = { x = [{ y = {\n  a = 1\n  a = 2\n } }] }\n}", [][2]string{{"4,3-4", "3,3-4"}}},
		"nested, and around": {"locals {\n m = {\n  a = {\n   a = 1\n   a = 2\n  }\n  a = 3\n }\n}", [][2]string{{"5,4-5", "4,4-5"}, {"7,3-4", "3,3-4"}}},
		"in a key":           {"locals {\n m = { (jsonencode({\n  a = 1\n  a = 2\n })) = 1 }\n}", [][2]string{{"4,3-4", "3,3-4"}}},
		"quoted":             {"locals {\n m = {\n  a = 1\n  \"a\" = 2\n }\n}", [][2]string{{"4,3-6", "3,3-4"}}},
		"with a space":       {"locals {\n m = {\n  \"a b\" : 1\n  \"a b\" : 2\n }\n}", [][2]string{{"4,3-8", "3,3-8"}}},
		"escaped":            {"locals {\n m = {\n  a = 1\n  \"\\u0061\" = 2\n }\n}", [][2]string{{"4,3-11", "3,3-4"}}},
		"in parentheses":     {"locals {\n m = {\n  a = 1\n  (\"a\") = 2\n }\n}", [][2]string{{"4,3-8", "3,3-4"}}},
		"number":             {"locals {\n m = {\n  1 = 1\n  \"1\" = 2\n }\n}", [][2]string{{"4,3-6", "3,3-4"}}},
		"word of HCL":        {"locals {\n m = {\n  true = 1\n  \"true\" = 2\n }\n}", [][2]string{{"4,3-9", "3,3-7"}}},

		// Also where nothing evaluates it.
		"disabled":     {strings.Replace(run("{\n  A = \"1\"\n  A = \"2\"\n }"), "\n", "\n when = false\n", 1), [][2]string{{"8,3-4", "7,3-4"}}},
		"no instances": {file("{}", "{\n  a = 1\n  a = 2\n }"), [][2]string{{"6,3-4", "5,3-4"}}},
		"no elements":  {"locals {\n m = [for x in [] : {\n  a = 1\n  a = 2\n }]\n}", [][2]string{{"4,3-4", "3,3-4"}}},

		"expressions":            {k + file("{ x = 1 }", "{\n  (local.k) = 1\n  \"${local.k}\" = 2\n }"), [][2]string{{"7,3-15", "6,3-12"}}},
		"expression and text":    {k + file("{ x = 1 }", "{\n  (local.k) = 1\n  a = 2\n }"), [][2]string{{"7,3-4", "6,3-12"}}},
		"expression in for_each": {k + file("{\n  a = 1\n  (local.k) = 2\n }", "each.value"), [][2]string{{"5,3-12", "4,3-4"}}},
		"in a local":             {k + "locals {\n m = {\n  a = 1\n  (local.k) = 2\n }\n}", [][2]string{{"5,3-12", "4,3-4"}}},
		"one instance":           {file("toset([\"a\", \"b\"])", "{\n  (each.key) = 1\n  b = 2\n }"), [][2]string{{"6,3-4", "5,3-13"}}},
		"one element":            {"locals {\n m = [for x in [\"b\", \"a\"] : {\n  (x) = 1\n  a = 2\n }]\n}", [][2]string{{"4,3-4", "3,3-6"}}},

		"none": {k + file("toset([\"b\", \"c\"])", "{\n  a = 1\n  (each.key) = { a = 1, (each.key) = 2 }\n  x = { a = 1 }\n }") +
			run("{ a = \"1\", A = \"2\" }") + "locals {\n m = [for x in [\"b\", \"c\", \"b\"] : { a = 1, (x) = 2 }]\n n = merge({ a = 1 }, { a = 2 })\n}", nil},
	} {
		t.Chdir(write(t, map[string]string{"main.hcl": c.main}))
		var want []string
		for _, at := range c.want {
			want = append(want, "main.hcl:"+at[0]+": this key is the same as the one at main.hcl:"+at[1]+": write each key once; ")
		}
		for _, facts := range []*facts.Facts{testFacts, nil} {
			_, errs := load(t, Options{Dirs: []string{"."}, Facts: facts})
			got := strings.Split(errs, "\n") // those of two arguments are in no order
			if slices.Sort(got); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("%s:\ngot\n%s\nwant\n%s", name, errs, strings.Join(want, "\n"))
			}
		}
	}
}

// Keys that are not known, since the config is only checked, can be different ones.
func TestRepeatedKeysNotKnown(t *testing.T) {
	const main = "variable \"a\" {}\nvariable \"b\" {}\nlocals {\n m = { (var.a) = 1, (var.b) = 2 }\n}"
	dir := write(t, map[string]string{"main.hcl": main})
	if _, errs := load(t, Options{Dirs: []string{dir}}); errs != "" {
		t.Error(errs)
	}
	for b, wrong := range map[string]bool{"x": true, "y": false} {
		if _, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts, Vars: map[string]string{"a": "x", "b": b}}); strings.Contains(errs, "this key is the same") != wrong {
			t.Errorf("%s: %q", b, errs)
		}
	}
}

func TestRepeatedKeysInOtherFiles(t *testing.T) {
	for name, c := range map[string]struct {
		files map[string]string
		want  string
	}{
		"module": {map[string]string{"main.hcl": "module \"m\" { source = \"./m\" }", "m/main.hcl": "locals {\n m = {\n  a = 1\n  a = 2\n }\n}"},
			"m/main.hcl:4,3-4: this key is the same as the one at m/main.hcl:3,3-4: write each key once; "},
		"call of a module": {map[string]string{"main.hcl": "module \"m\" {\n source = \"./m\"\n v = {\n  a = 1\n  a = 2\n }\n}", "m/main.hcl": "variable \"v\" {}"},
			"main.hcl:5,3-4: this key is the same as the one at main.hcl:4,3-4: write each key once; "},
		"template": {map[string]string{"main.hcl": "locals {\n t = templatefile(\"x.tmpl\", {})\n}", "x.tmpl": "${jsonencode({\n  a = 1\n  a = 2\n})}"},
			"x.tmpl:3,3-4: this key is the same as the one at x.tmpl:2,3-4: write each key once; "},
	} {
		t.Chdir(write(t, c.files))
		if _, errs := load(t, Options{Dirs: []string{"."}, Facts: testFacts}); !strings.Contains(errs, c.want) {
			t.Errorf("%s: got %q, want %q", name, errs, c.want)
		}
	}
}

// The error of a key that is sensitive says what is wrong, and not the key.
func TestRepeatedKeysSensitive(t *testing.T) {
	const s = "variable \"s\" {\n sensitive = true\n default = \"" + hunter + "\"\n}\n"
	for _, main := range []string{
		"locals { m = sensitive({ \"" + hunter + "\" = 1, \"" + hunter + "\" = 2 }) }",
		"variable \"m\" {\n sensitive = true\n default = { \"" + hunter + "\" = 1, \"" + hunter + "\" = 2 }\n}",
		s + "locals { m = { (var.s) = 1, (var.s) = 2 } }",
		s + "locals { m = { \"${var.s}\" = 1, (var.s) = 2 } }",
		s + "locals { m = [for x in toset([var.s]) : { (x) = 1, (x) = 2 }] }",
		s + "locals { m = [for x, y in { (var.s) = 1 } : { (x) = 1, (x) = 2 }] }",
		s + "file \"x\" {\n for_each = { (var.s) = 1, (var.s) = 2 }\n path = \"/x\"\n content = \"\"\n}",
	} {
		got := printed(t, Options{Dirs: []string{write(t, map[string]string{"main.hcl": main})}, Facts: testFacts})
		if !strings.Contains(got, "this key is the same as the one at") || strings.Contains(got, hunter) {
			t.Errorf("%s:\n%s", main, got)
		}
	}
	// Of one that is not sensitive the variables in it are shown.
	const plain = "locals {\n k = \"a\"\n m = { a = 1, (local.k) = 2 }\n}"
	if got := printed(t, Options{Dirs: []string{write(t, map[string]string{"main.hcl": plain})}, Facts: testFacts}); !strings.Contains(got, `with local.k as "a"`) {
		t.Error(got)
	}
}
