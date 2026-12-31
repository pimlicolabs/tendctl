package main

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
)

// pick chooses the tests that changes need, and says why.
func (s *suite) pick(c changes) (tests, reasons []string) {
	picked := map[string]bool{}
	say := func(n int, why string, because []string) {
		slices.Sort(because)
		because = slices.Compact(because)
		if more := len(because) - 5; more > 0 {
			because = append(slices.Clone(because[:5]), fmt.Sprintf("%d more", more))
		}
		reasons = append(reasons, fmt.Sprintf("%s (%d): %s", why, n, strings.Join(because, ", ")))
	}
	var none []string // what no test covers
	take := func(names map[string]bool, why string, because []string) {
		if len(names) == 0 {
			none = append(none, because...)
			return
		}
		maps.Copy(picked, names)
		say(len(names), why, because)
	}

	byType := map[string][]string{}
	coreTests := s.core()
	var core, own []string
	ownTests := map[string]bool{}
	typeChanged := slices.ContainsFunc(c.decls, func(d string) bool { return s.defines[d] != "" })
	for _, d := range c.decls {
		types, users := s.types[d], s.testsReaching(d)
		switch {
		case s.harness[d] || len(users) > len(coreTests):
			core = append(core, d)
		case len(users) > 0:
			own = append(own, strings.TrimPrefix(d, "e2e."))
			maps.Copy(ownTests, users)
		case strings.HasPrefix(d, "e2e.") || ofTool(d):
			none = append(none, d)
		case !s.decls[d]:
			// A type that is gone with its methods: what used it changed too.
		case d == registry && typeChanged:
			// It gained that type, whose tests are picked.
		case len(types) == 0 || len(types) > shared:
			// What nothing seems to reach is taken for the engine's: more
			// likely this program missed a use than there is none.
			core = append(core, d)
		default:
			for t := range types {
				byType[t] = append(byType[t], d)
			}
			if s.engine[d] {
				core = append(core, d)
			}
		}
	}
	for _, f := range c.files {
		switch {
		case strings.Contains(f, "/testdata/"):
			take(s.testsReading(f), "tests that read a changed file", []string{f})
		case f == "go.mod" || f == "scripts/build-provider" || built(f):
			core = append(core, f)
		default:
			none = append(none, f)
		}
	}
	take(ownTests, "changed in e2e", own)
	for _, t := range slices.Sorted(maps.Keys(byType)) {
		take(s.testsUsing(t), t, byType[t])
	}
	if len(core) > 0 {
		take(coreTests, "core", core)
	}
	if len(none) > 0 {
		say(0, "no e2e test", none)
	}
	return sorted(picked), reasons
}

// built reports whether a file that is not Go source can be part of a program
// that runs on a host, as an embedded one is.
func built(file string) bool {
	return slices.ContainsFunc([]string{"cmd/", "internal/", "pkg/", "providers/"}, func(dir string) bool { return strings.HasPrefix(file, dir) }) &&
		!slices.ContainsFunc(tools, func(dir string) bool { return strings.HasPrefix(file, dir+"/") })
}

// core is a small set of tests for a change that every type may feel: the
// lifecycle test of each type, and tests of the engine and the harness.
func (s *suite) core() map[string]bool {
	names := map[string]bool{}
	for name, t := range s.tests {
		if slices.Contains(engineFiles, t.file) || slices.Contains(extraCoreTests, name) {
			names[name] = true
		}
	}
	for _, typ := range s.registered {
		if name := s.lifecycle(typ); name != "" {
			names[name] = true
		}
	}
	return names
}

// lifecycle is the test that takes a resource type through its life. It is
// named after the type, TestFileBlockLifecycle or TestFileBlock for
// file_block, or listed in pairs.
func (s *suite) lifecycle(typ string) string {
	if test := pairs[typ]; s.tests[test] != nil {
		return test
	}
	name := "test" + strings.ReplaceAll(typ, "_", "")
	for _, want := range []string{name + "lifecycle", name} {
		for test := range s.tests {
			if strings.ToLower(test) == want {
				return test
			}
		}
	}
	return ""
}

// testsUsing are the tests with a resource of type typ in their configs.
func (s *suite) testsUsing(typ string) map[string]bool {
	return s.testsWhere(func(t *test) bool { return t.types[typ] })
}

// testsReaching are the tests that use a declaration of the e2e package, a
// test itself included.
func (s *suite) testsReaching(decl string) map[string]bool {
	return s.testsWhere(func(t *test) bool { return t.decls[decl] })
}

// testsReading are the tests that name a file of a testdata directory, or a
// directory of it.
func (s *suite) testsReading(file string) map[string]bool {
	names := []string{file}
	if in, ok := strings.CutPrefix(file, "e2e/"); ok {
		names = []string{path.Base(file)}
		for ; path.Dir(in) != "."; in = path.Dir(in) {
			names = append(names, in)
		}
	}
	return s.testsWhere(func(t *test) bool {
		return slices.ContainsFunc(t.strings, func(lit string) bool {
			return slices.ContainsFunc(names, func(n string) bool { return strings.Contains(lit, n) })
		})
	})
}

func (s *suite) testsWhere(ok func(*test) bool) map[string]bool {
	names := map[string]bool{}
	for name, t := range s.tests {
		if ok(t) {
			names[name] = true
		}
	}
	return names
}
