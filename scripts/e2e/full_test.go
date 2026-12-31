package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestRepeatFlakyJob(t *testing.T) {
	var out bytes.Buffer
	r := &run{out: &out, jobs: []*job{
		{test: "TestCancel", image: "debian-13", result: passed, tries: 1},
		{test: "TestCancel", image: "rockylinux/rockylinux:10", result: flaky, tries: 2},
	}}
	if r.report([]test{{name: "TestCancel"}}, false, nil, "tend/base", 0) {
		t.Error("a focused run passed with a flaky test")
	}
	const want = "go run ./scripts/e2e -run '^TestCancel$' -on 'rockylinux/rockylinux:10' -base 'tend/base'\n"
	if !strings.Contains(out.String(), want) || strings.Count(out.String(), "go run") != 1 {
		t.Fatalf("want a command for just the flaky job, got\n%s", out.String())
	}
}

// A failure is known when the last full run before the change had it too.
func TestReportNamesFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tries := map[string]int{}
		f := &farm{run: func(_ context.Context, h *fakeHost, name string) outcome {
			tries[name]++
			if name == "Test0" || name == "Test4" && tries[name] > 1 {
				return passed
			}
			return failed
		}}
		// One droplet at a time: tries is not locked.
		r, _, _, out := play(t, t.Context(), f, testsNamed(6), []string{"debian-13"}, 1)
		if strings.Count(out, "FAILED   ") != 4 || !strings.Contains(out, "4 failed, 1 flaky") {
			t.Errorf("without a full run to compare with:\n%s", out)
		}
		last := &fullRun{Results: map[string]result{
			"Test1 debian-13":  {Outcome: failed, Reason: "the old reason"},
			"Test2 debian-13":  {Outcome: passed},
			"Test3 fedora-45":  {Outcome: passed},
			"Test4 debian-13":  {Outcome: flaky},
			"Test50 debian-13": {Outcome: passed},
		}}
		var named bytes.Buffer
		r.out = &named
		if r.report(testsNamed(6), false, last, defaultBase, 0) {
			t.Error("a run is green with a failure that was there before")
		}
		for _, want := range []string{
			"KNOWN    Test1 debian-13 (failed in the last full run): because\n         the reason then: the old reason\n",
			"NEW      Test2 debian-13 (passed in the last full run): because\n",
			"FAILED   Test3 debian-13 (not in the last full run): because\n", // it had the test, but not there
			"FLAKY    Test4 debian-13 (flaky in the last full run): because\n",
			"NEW      Test5 debian-13 (not in the last full run): because\n",
			"4 failed (2 new, 1 known), 1 flaky",
		} {
			if !strings.Contains(named.String(), want) {
				t.Errorf("no %q in\n%s", want, named.String())
			}
		}
	})
}

// repo makes a repository with a file and returns a function that runs git in
// it, and one that writes the file.
func repo(t *testing.T) (dir string, run func(args ...string) string, write func(string)) {
	t.Helper()
	dir = t.TempDir()
	cacheIn(t, t.TempDir())
	run = func(args ...string) string {
		t.Helper()
		out, err := git(dir, []string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t"}, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	write = func(s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main")
	write("1")
	run("add", ".")
	run("commit", "-qm", "1")
	return dir, run, write
}

// The full run of a branch becomes one of main when main gets the same files,
// whatever the commit is called there.
func TestLastFull(t *testing.T) {
	dir, git, write := repo(t)
	keep := func(id string, ended time.Time) {
		t.Helper()
		f := &fullRun{Ended: ended}
		var err error
		if f.Commit, f.Tree, err = filesOf(dir, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		if err := f.keep(id, &run{}, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when, commit string) {
		t.Helper()
		f, err := lastFull(dir, "main")
		if err != nil {
			t.Fatal(err)
		}
		if got := func() string {
			if f == nil {
				return ""
			}
			return f.Commit
		}(); got != commit {
			t.Errorf("%s: the last full run is of %q, want %q", when, got, commit)
		}
	}
	now := time.Now()
	want("without a run", "")
	keep("a", now)
	first := git("rev-parse", "HEAD")
	want("after a run on main", first)

	git("checkout", "-qb", "branch")
	write("2")
	keep("b", now.Add(time.Hour)) // before the commit
	git("commit", "-qam", "2")
	want("after a run on a branch", first)

	git("checkout", "-q", "main")
	git("merge", "-q", "--squash", "branch")
	git("commit", "-qm", "2, squashed")
	want("once the branch is merged", git("rev-parse", "HEAD"))
	if git("status", "--porcelain") != "" {
		t.Error("the index of the checkout changed")
	}

	merged := git("rev-parse", "HEAD")
	keep("c", now.Add(2*time.Hour))
	write("3")
	git("commit", "-qam", "3")
	want("after a commit without a run", merged)

	// A change is compared with what it is built on, and not with what main got
	// since: a test broken there would hide that the change breaks it too.
	git("checkout", "-qb", "change")
	git("checkout", "-q", "main")
	write("4")
	git("commit", "-qam", "4")
	keep("d", now.Add(3*time.Hour))
	ahead := git("rev-parse", "HEAD")
	want("on main, after a run there", ahead)
	git("checkout", "-q", "change")
	want("on a branch that main has left behind", merged)
	git("merge", "-q", "main")
	want("once the branch has it too", ahead)
}

// A test that has no two results of its own is red, but no failure to blame on
// the change, nor one to excuse a later failure with.
func TestReportNamesNoFailureWithoutTwoResults(t *testing.T) {
	last := &fullRun{Results: map[string]result{"Test0 debian-13": {Outcome: passed}, "Test1 debian-13": {Outcome: passed}, "Test2 debian-13": {Outcome: passed}}}
	named := func(r *run, last *fullRun) string {
		t.Helper()
		var out bytes.Buffer
		r.out = &out
		if r.report(testsNamed(3), true, last, defaultBase, 0) {
			t.Errorf("the run is green:\n%s", out.String())
		}
		return out.String()
	}
	t.Run("its machines went away", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cacheIn(t, t.TempDir())
			tries := map[string]int{}
			f := &farm{run: func(_ context.Context, _ *fakeHost, name string) outcome {
				tries[name]++
				switch {
				case name == "Test0", name == "Test1" && tries[name] > 1:
					return lost
				case name == "Test1":
					return failed
				}
				return passed
			}}
			r, err, _, _ := play(t, t.Context(), f, testsNamed(3), []string{"debian-13"}, 1)
			if err != nil {
				t.Fatal(err)
			}
			out := named(r, last)
			for _, want := range []string{
				"FAILED   Test0 debian-13 (passed in the last full run): lost 2 times, the last time because because\n",
				"FAILED   Test1 debian-13 (passed in the last full run): because\n         it failed once, and has no second result\n",
				"1 passed, 2 failed (0 new, 0 known), 0 flaky",
				"0 ran nowhere",
				"-run '^(Test0|Test1)$' -on 'debian-13'",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("no %q in\n%s", want, out)
				}
			}
			kept := &fullRun{Since: "0123456789", Ended: time.Now()}
			if err := kept.keep("a", r, last, nil); err != nil {
				t.Fatal(err)
			}
			if kept.New != nil || kept.Missed != nil {
				t.Errorf("new %q, missed %q", kept.New, kept.Missed)
			}
			// Both fail for good in the next run.
			for _, j := range r.jobs[:2] {
				j.result = failed
			}
			if out := named(r, kept); !strings.Contains(out, "FAILED   Test0 debian-13 (lost in the last full run)") || !strings.Contains(out, "2 failed (0 new, 0 known)") {
				t.Errorf("after a run that lost them:\n%s", out)
			}
		})
	})
	t.Run("the run stopped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			tries := 0
			f := &farm{run: func(context.Context, *fakeHost, string) outcome {
				if tries++; tries > 1 {
					cancel()
				}
				return failed
			}}
			r, err, _, _ := play(t, ctx, f, testsNamed(1), []string{"debian-13"}, 1)
			if err == nil {
				t.Fatal("the run did not stop")
			}
			out := named(r, last)
			if !strings.Contains(out, "FAILED   Test0 debian-13 (passed in the last full run): because\n         it failed once, and has no second result\n") {
				t.Errorf("after an interrupt in the second try:\n%s", out)
			}
		})
	})
}

// A full run counts the new failures of tests that the picker would not have
// chosen, over the last five that had something to compare with.
func TestKeepCountsWhatThePickerMissed(t *testing.T) {
	cacheIn(t, t.TempDir())
	last := &fullRun{Commit: "0123456789", Results: map[string]result{
		"Test0 debian-13": {Outcome: passed}, "Test1 debian-13": {Outcome: passed}, "Test2 debian-13": {Outcome: failed}, "Test3 debian-13": {Outcome: passed}, "Test4 debian-13": {Outcome: passed}}}
	now := time.Now()
	n := 0
	keep := func(since string, failing ...string) (*fullRun, string) {
		t.Helper()
		var out bytes.Buffer
		r := &run{out: &out}
		for _, one := range testsNamed(5) {
			how := passed
			if slices.Contains(failing, one.name) {
				how = failed
			}
			r.jobs = append(r.jobs, &job{test: one.name, image: "debian-13", result: how, reason: "because"})
		}
		n++
		f := &fullRun{Since: since, Ended: now.Add(time.Duration(n) * time.Hour)}
		if err := f.keep(string(rune('a'+n)), r, last, []string{"Test0"}); err != nil {
			t.Fatal(err)
		}
		return f, out.String()
	}
	f, out := keep(last.Commit, "Test0", "Test1", "Test2")
	if !slices.Equal(f.New, []string{"Test0", "Test1"}) || !slices.Equal(f.Missed, []string{"Test1"}) ||
		!strings.Contains(out, "since 0123456, e2e/pick would have chosen 1 of the 2 tests") || !strings.Contains(out, "missed 1 such tests in the last 1 full runs: Test1\n") {
		t.Errorf("%+v\n%s", f, out)
	}
	if f.Results["Test2 debian-13"] != (result{failed, "because"}) || f.Results["Test3 debian-13"] != (result{Outcome: passed}) {
		t.Errorf("results %v", f.Results)
	}
	// Nothing changed since the last one, so the picker has nothing to miss.
	if f, out := keep("", "Test3"); f.New != nil || out != "" {
		t.Errorf("without a change: %+v\n%s", f, out)
	}
	// The same miss again is one.
	if _, out := keep(last.Commit, "Test1"); strings.Contains(out, "has to change") {
		t.Errorf("one missed twice:\n%s", out)
	}
	if _, out := keep(last.Commit, "Test4"); !strings.Contains(out, "missed 2 such tests in the last 3 full runs: Test1, Test4\n") || !strings.Contains(out, "has to change") {
		t.Errorf("two missed:\n%s", out)
	}
	for range 4 {
		keep(last.Commit)
	}
	if _, out := keep(last.Commit); !strings.Contains(out, "missed 0 such tests in the last 5 full runs\n") {
		t.Errorf("five runs later:\n%s", out)
	}
}

// What the picker prints for people is not taken for tests, and its failure not
// for a change that needs none.
func TestPick(t *testing.T) {
	dir, _, _ := repo(t)
	const program = `package main

import ("fmt"; "os")

func main() {
	fmt.Fprintln(os.Stderr, "TestWhy: because")
	if os.Args[2] == "none" { return }
	fmt.Println("TestA\nTestB")
	if os.Args[2] == "broken" { os.Exit(1) }
}
`
	if err := os.MkdirAll(filepath.Join(dir, "e2e", "pick"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"go.mod": "module x\n", "e2e/pick/main.go": program} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		base string
		want []string
		ok   bool
	}{{"some", []string{"TestA", "TestB"}, true}, {"none", nil, true}, {"broken", nil, false}} {
		var why bytes.Buffer
		tests, err := pick(t.Context(), dir, tc.base, &why)
		if !slices.Equal(tests, tc.want) || (err == nil) != tc.ok || !strings.Contains(why.String(), "TestWhy") {
			t.Errorf("%s: %q, %v, %q", tc.base, tests, err, why.String())
		}
	}
}

// A normal full run has no container tests on most droplets. For those the last
// run with -on all still says how they were, but not what the picker missed: it
// chose for the change since the newer run.
func TestLastFullKnowsWhatOnlyAnOlderRunHad(t *testing.T) {
	dir, git, write := repo(t)
	keep := func(id string, ended time.Time, jobs map[string]outcome, last *fullRun) (*fullRun, string) {
		t.Helper()
		var out bytes.Buffer
		r := &run{out: &out}
		for _, image := range []string{"debian:13", "fedora-45"} {
			if how := jobs[image]; how != "" {
				r.jobs = append(r.jobs, &job{test: "TestA", image: image, result: how})
			}
		}
		f := &fullRun{Ended: ended}
		var err error
		if f.Commit, f.Tree, err = filesOf(dir, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		if last != nil {
			f.Since = last.Commit
		}
		if err := f.keep(id, r, last, nil); err != nil {
			t.Fatal(err)
		}
		return f, out.String()
	}
	now := time.Now()
	keep("all", now, map[string]outcome{"debian:13": failed, "fedora-45": passed}, nil)
	check := func(when string) *fullRun {
		t.Helper()
		last, err := lastFull(dir, "main")
		if err != nil {
			t.Fatal(err)
		}
		if last.Commit != git("rev-parse", "HEAD") {
			t.Errorf("%s: the run is of %s", when, last.Commit)
		}
		for image, want := range map[string]outcome{"debian:13": passed, "fedora-45": passed} {
			if got := last.was(&job{test: "TestA", image: image}).Outcome; got != want {
				t.Errorf("%s: TestA %s was %q, want %q", when, image, got, want)
			}
		}
		return last
	}
	// On the same commit, and on a later one.
	keep("normal", now.Add(time.Hour), map[string]outcome{"debian:13": passed}, nil)
	check("after a normal run")
	write("2")
	git("commit", "-qam", "2")
	keep("later", now.Add(2*time.Hour), map[string]outcome{"debian:13": passed}, nil)
	last := check("after a normal run of a later commit")

	write("3")
	f, out := keep("all-again", now.Add(3*time.Hour), map[string]outcome{"debian:13": failed, "fedora-45": failed}, last)
	if !slices.Equal(f.New, []string{"TestA"}) {
		t.Errorf("new %q\n%s", f.New, out)
	}
	f, out = keep("all-again", now.Add(3*time.Hour), map[string]outcome{"debian:13": passed, "fedora-45": failed}, last)
	if len(f.New) != 0 || len(f.Missed) != 0 {
		t.Errorf("new %q, missed %q: the failure can be older than the change since %s\n%s", f.New, f.Missed, last.Commit, out)
	}
}
