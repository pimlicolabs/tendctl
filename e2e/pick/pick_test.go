package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// containersDo are the tests that call host.selinux or host.daemon and have no
// part for a droplet: they are about a host without SELinux, or start
// supervisord in a way that systemd would not.
var containersDo = []string{
	"TestSELinuxBooleanNeedsSELinux",
	"TestSELinuxFileContextNeedsSELinux",
	"TestSELinuxPortNeedsSELinux",
	"TestSupervisorProgramIgnoredNoProcesses",
	"TestSupervisorProgramNeedsSupervisord",
	"TestSupervisorProgramNoProcesses",
}

// TestSuite holds the e2e tests to what pick relies on.
func TestSuite(t *testing.T) {
	s, err := load("../..", "linux")
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range s.registered {
		if s.lifecycle(typ) == "" {
			t.Errorf("%s has no lifecycle test: name the test that creates, changes and removes one TestX or TestXLifecycle, after the type, or list it in pairs", typ)
		}
	}
	core := s.core()
	for name, test := range s.tests {
		if name == "TestSupervisorProgramDaemonUndo" {
			continue // it tests h.daemon, not tend
		}
		if len(test.types) == 0 && !core[name] {
			t.Errorf("%s (%s) has no resource type pick can find in its strings, and is not in the core set: a change to what it tests would not run it", name, test.file)
		}
	}
	// A full run takes a test to a droplet only when its onHosts says so.
	for name, test := range s.tests {
		partly := test.decls["e2e.host.selinux"] || test.decls["e2e.host.daemon"]
		if partly && (test.decls["e2e.anyHost"] || test.decls["e2e.debianHosts"] || test.decls["e2e.rhelHosts"]) && !slices.Contains(containersDo, name) {
			t.Errorf("%s (%s) has a part for SELinux or systemd, which only a real host runs: give onHosts dropletToo, or droplets when a container runs none of it", name, test.file)
		}
	}
	for _, d := range onMac {
		if len(s.testsReaching(d)) == 0 {
			t.Errorf("no test uses %s, by which pick finds the tests of the Mac", d)
		}
	}
	for _, f := range engineFiles {
		if _, err := os.Stat(filepath.Join("..", f)); err != nil {
			t.Error(err)
		}
	}
	for _, name := range extraCoreTests {
		if test := s.tests[name]; test == nil {
			t.Errorf("extraCoreTests names %s, which is no test", name)
		} else if slices.Contains(engineFiles, test.file) {
			t.Errorf("extraCoreTests names %s, whose file is in engineFiles", name)
		}
	}
}

// TestNames holds compare and load to the same names for declarations: pick
// would miss one they name differently.
func TestNames(t *testing.T) {
	s, err := load("../..", "linux")
	if err != nil {
		t.Fatal(err)
	}
	out, err := git("../..", "ls-files", "-z", "--", "*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00") {
		if strings.Contains(f, "/testdata/") || strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join("../..", f))
		if err != nil {
			t.Fatal(err)
		}
		decls := map[string]string{}
		if err := declarations(decls, "linux", f, src); err != nil {
			t.Fatal(err)
		}
		for d := range decls {
			if !s.decls[d] {
				t.Errorf("load does not know %s of %s", d, f)
			}
		}
	}
}

// TestPick edits a small copy of tend's layout, and picks its tests. Its
// types are a1 to a9, all of which use resources.all, and only a1 and a2
// resources.two.
func TestPick(t *testing.T) {
	core := "TestA1Lifecycle TestA2 TestA3 TestA4 TestA5 TestA6 TestA7 TestA8 TestA9 TestCancel TestMac"
	// These change no declaration of tend.
	same := []string{"comment and layout", "a unit test"}
	for name, tc := range map[string]struct {
		file, old, new string // an empty old replaces the file, or adds to one of Go
		want           string
	}{
		"documentation":              {"README.md", "", "changed", ""},
		"comment and layout":         {"pkg/resources/a.go", "func two() int { return 2 }", "// two is 2.\nfunc two() int {\n\treturn 2 // two\n}", ""},
		"what one type uses":         {"pkg/resources/a.go", "return 1", "return 11", "TestA1File TestA1Lifecycle TestA1More TestBoth"},
		"what two types use":         {"pkg/resources/a.go", "return 2", "return 22", "TestA1File TestA1Lifecycle TestA1More TestA2 TestBoth"},
		"what more than 8 types use": {"pkg/resources/a.go", "return 9", "return 99", core},
		"an interface's method":      {"pkg/resources/a.go", "return true", "return false", "TestA1File TestA1Lifecycle TestA1More TestBoth"},
		"an interface's method gone": {"pkg/resources/a.go", "func (impl1) Trigger() bool { return true }", "", "TestA1File TestA1Lifecycle TestA1More TestBoth"},
		"the registry":               {"pkg/resources/a.go", "{A1, A2,", "{A2, A1,", core},
		"the registry, for a type":   {"pkg/resources/a.go", "A9} }", "A9, A10} }\n\nvar A10 = resource.Define[spec, int, struct{}](\"a10\", 1)", ""},
		"what nothing uses":          {"pkg/resources/a.go", "", "package resources\n\nvar unused = 1\n", core},
		"the engine":                 {"pkg/engine/engine.go", "return 5", "return 55", core},
		"what wraps an error":        {"pkg/resources/a.go", "return w.err", "return nil", "TestA1File TestA1Lifecycle TestA1More TestBoth"},
		"another program":            {"pkg/provider/provider.go", "return 7", "return 77", core},
		"a tool":                     {"internal/docs/main.go", "println(8)", "println(88)", ""},
		"macOS's file":               {"pkg/engine/engine_darwin.go", "return 6", "return 66", "TestA3 mac TestMac mac"},
		"what one type uses there":   {"pkg/resources/a_darwin.go", "return 3", "return 33", "TestA3 mac"},
		"a test of the Mac":          {"e2e/mac_test.go", "t, \"\"", "t, \"a\"", "TestMac"},
		"a unit test":                {"pkg/engine/engine_test.go", "", "package engine\n\nvar x = 1\n", ""},
		"a new embedded file":        {"pkg/engine/table.txt", "", "x", core},
		"go.mod":                     {"go.mod", "go 1.27", "go 1.27.1", core},
		"a test":                     {"e2e/a_test.go", "More of a1", "Still more of a1", "TestA1More"},
		"a new test":                 {"e2e/new_test.go", "", "package e2e\n\nimport \"testing\"\n\nfunc TestNew(t *testing.T) {}\n", "TestNew"},
		"a helper of tests":          {"e2e/a_test.go", "return typ", `return typ + "\n"`, "TestA1More TestBoth"},
		"the harness":                {"e2e/a_test.go", "t.Log(cfg)", "t.Log(cfg, 1)", core},
		"TestMain":                   {"e2e/a_test.go", "m.Run()", "m.Run() + 1", core},
		"a file of testdata":         {"e2e/testdata/key.asc", "", "x", "TestA1File"},
		"a directory of testdata":    {"e2e/testdata/repo/pkg.rpm", "", "x", "TestBoth"},
		"testdata of no e2e test":    {"pkg/resources/testdata/key.asc", "", "x", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.CopyFS(dir, os.DirFS("testdata/tend")); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(dir, "go.mod.txt"), filepath.Join(dir, "go.mod")); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{
				{"init", "-q"},
				{"add", "."},
				{"-c", "user.name=t", "-c", "user.email=t@tend.test", "commit", "-q", "-m", "x"},
			} {
				if _, err := git(dir, args...); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(dir, tc.file)
			content := tc.new
			if tc.old != "" {
				b, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Count(string(b), tc.old) != 1 {
					t.Fatalf("%s does not have %q once", tc.file, tc.old)
				}
				content = strings.Replace(string(b), tc.old, tc.new, 1)
			} else if b, err := os.ReadFile(file); err == nil && strings.HasSuffix(file, ".go") {
				content = string(b) + strings.TrimPrefix(tc.new, "package resources\n")
			}
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			tests, reasons, err := run(dir, "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(tests, " "); got != tc.want {
				t.Errorf("picked %s\nwant   %s\n%s", got, tc.want, strings.Join(reasons, "\n"))
			}
			if len(tests)+len(reasons) == 0 && !slices.Contains(same, name) {
				t.Error("picked no test, and did not say so")
			}
		})
	}
}

// TestCompare: a declaration that moves to another file of its package has
// not changed, and one of a removed file has.
func TestCompare(t *testing.T) {
	c, err := compare([]file{
		{path: "pkg/x/a.go", old: []byte("package x\n\nfunc moved() {}\n\ntype T struct{}\n\nfunc (*T) Gone() {}\n"), new: []byte("package x\n\ntype T struct{}\n")},
		{path: "pkg/x/b.go", new: []byte("package x\n\nfunc moved() {}\n\nconst (\n\ta = 1\n\tb = 2\n)\n")},
		{path: "pkg/x/c.go", old: []byte("package x\n\nconst (\n\ta = 1\n\tb = 3\n)\n\nfunc (l *list[E]) len() int { return 0 }\n")},
		{path: "pkg/x/d_linux.go", new: []byte("package x\n\nfunc (l *list[E]) len() int { return 1 }\n")},
	}, "linux")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"pkg/x.T", "pkg/x.b", "pkg/x.list.len"}; !slices.Equal(c.decls, want) {
		t.Fatalf("changed %q, want %q", c.decls, want)
	}
}

// TestLoadSaysWhy: what keeps go from reading the module is in the error.
func TestLoadSaysWhy(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod": "module " + modulePath + "\n\ngo 1.27\n\nrequire golang.org/x/tools v0.38.0\n",
		"go.sum": "broken\n",
		"a.go":   "package a\n\nimport _ \"golang.org/x/tools/go/packages\"\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := load(dir, "linux"); err == nil || !strings.Contains(err.Error(), "malformed go.sum") {
		t.Fatalf("load: %v", err)
	}
}
