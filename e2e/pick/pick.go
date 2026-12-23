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
	take := func(names map[string]bool, why string, because []string) {
		if len(names) == 0 {
			return
		}
		for t := range names {
			picked[t] = true
		}
		slices.Sort(because)
		because = slices.Compact(because)
		if more := len(because) - 5; more > 0 {
			because = append(slices.Clone(because[:5]), fmt.Sprintf("%d more", more))
		}
		reasons = append(reasons, fmt.Sprintf("%s (%d): %s", why, len(names), strings.Join(because, ", ")))
	}

	byType := map[string][]string{}
	coreTests := s.core()
	var core, own []string
	ownTests := map[string]bool{}
	for _, d := range c.decls {
		if strings.HasPrefix(d, "e2e.") {
			names := s.testsReaching(d)
			if d == "e2e.TestMain" || len(names) > len(coreTests) {
				core = append(core, d)
			} else {
				own = append(own, strings.TrimPrefix(d, "e2e."))
				maps.Copy(ownTests, names)
			}
			continue
		}
		types := s.types[d]
		if len(types) <= shared {
			for t := range types {
				byType[t] = append(byType[t], d)
			}
		}
		if len(types) > shared || s.engine[d] && !s.lists[d] {
			core = append(core, d)
		}
	}
	for _, f := range c.files {
		switch {
		case strings.Contains(f, "/testdata/"):
			take(s.testsReading(f), "tests that read a changed file", []string{f})
		case f == "go.mod" || strings.HasPrefix(f, "pkg/") || strings.HasPrefix(f, "cmd/"):
			core = append(core, f)
		}
	}
	take(ownTests, "changed in e2e", own)
	for _, t := range slices.Sorted(maps.Keys(byType)) {
		take(s.testsUsing(t), t, byType[t])
	}
	if len(core) > 0 {
		take(coreTests, "core", core)
	}
	return sorted(picked), reasons
}

// core is a small set of tests for a change that every type may feel: the
// lifecycle test of each type, and the engine's own tests.
func (s *suite) core() map[string]bool {
	names := map[string]bool{}
	for name, t := range s.tests {
		if slices.Contains(engineFiles, t.file) {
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
// named after the type: TestFileBlockLifecycle or TestFileBlock for
// file_block.
func (s *suite) lifecycle(typ string) string {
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
