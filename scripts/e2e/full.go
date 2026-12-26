package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// fullRun is what the cache keeps of each full run, in full/<run>.json: how
// every job ended, so that a later failure can be told from one that was there
// before, and what the picker of the affected tests would have missed.
type fullRun struct {
	// Commit was checked out, and Tree is the files as they were. A branch that
	// is squashed into main leaves main with a commit of its own, but the tree.
	Commit  string            `json:"commit"`
	Tree    string            `json:"tree"`
	Ended   time.Time         `json:"ended"`
	Results map[string]result `json:"results"` // by job
	// Since is the commit of the last full run before the change, when there was
	// one with other files. New are the tests with a new failure since then, and
	// Missed those of them that e2e/pick would not have chosen for the change.
	Since  string   `json:"since,omitempty"`
	New    []string `json:"new,omitempty"`
	Missed []string `json:"missed,omitempty"`
	// earlier is how the jobs that the run did not have ended in the newest one
	// before it that had them: a run with -on all has more than the others.
	earlier map[string]result
}

// result is how a job ended, and why it failed.
type result struct {
	Outcome outcome `json:"outcome"`
	Reason  string  `json:"reason,omitempty"`
}

// was is how a job ended in the run, or in the last before it that had the job.
// It is empty when none had it or there was no run.
func (f *fullRun) was(j *job) result {
	if f == nil {
		return result{}
	}
	if ended, ok := f.earlier[j.String()]; ok {
		return ended
	}
	return f.Results[j.String()]
}

// The names of a failure: the change may have caused it, or it was there before.
// Without one it is only "FAILED": this run or the last did not find out.
const isNew, isKnown = "NEW", "KNOWN"

// name says whose a failure is, for a run on the change since f.
func (f *fullRun) name(j *job) string {
	switch was := f.was(j).Outcome; {
	case j.result == lost || was == lost:
	case was == failed:
		return isKnown
	case was != "":
		return isNew
	case f != nil && !f.had(j.test):
		return isNew // as the test is
	}
	return "FAILED"
}

// had reports whether the run had a test, on any image.
func (f *fullRun) had(test string) bool {
	for job := range f.Results {
		if strings.HasPrefix(job, test+" ") {
			return true
		}
	}
	return false
}

const (
	// missWindow is how many full runs count for missLimit, the tests that the
	// picker may miss in them before its rule has to change.
	missWindow, missLimit = 5, 1
)

// fullRuns are the full runs that are kept, the oldest first.
func fullRuns() ([]*fullRun, error) {
	dir, err := cacheDir("full")
	if err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var runs []*fullRun
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		f := &fullRun{}
		if err := json.Unmarshal(data, f); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		runs = append(runs, f)
	}
	slices.SortFunc(runs, func(a, b *fullRun) int { return a.Ended.Compare(b.Ended) })
	return runs, nil
}

// lastFull is the last full run before the change that is checked out: the
// newest for a commit from the merge base with base on back, where e2e/pick sees
// the change begin too. What base got since is not in the files of the change,
// and says nothing about its failures. A run is for a commit when it had the same
// files; Commit is then that commit. It is nil when there is none. The runs before
// it answer for the jobs that it did not have.
func lastFull(top, base string) (*fullRun, error) {
	runs, err := fullRuns()
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	byTree := map[string][]*fullRun{}
	for _, f := range slices.Backward(runs) {
		byTree[f.Tree] = append(byTree[f.Tree], f)
	}
	from, err := git(top, nil, "merge-base", base, "HEAD")
	if err != nil {
		return nil, err
	}
	commits, err := git(top, nil, "log", "--format=%H %T", from)
	if err != nil {
		return nil, err
	}
	var last *fullRun
	for line := range strings.Lines(commits) {
		commit, tree, _ := strings.Cut(strings.TrimSpace(line), " ")
		for _, f := range byTree[tree] {
			if last == nil {
				last = f
				last.Commit, last.earlier = commit, map[string]result{}
				continue
			}
			for job, ended := range f.Results {
				_, own := last.Results[job]
				if _, newer := last.earlier[job]; !own && !newer {
					last.earlier[job] = ended
				}
			}
		}
		delete(byTree, tree) // a revert brings the same files back
	}
	return last, nil
}

// filesOf names the commit that is checked out and the tree of the files as
// they are, those not committed included. Its index is made in dir.
func filesOf(top, dir string) (commit, tree string, err error) {
	if commit, err = git(top, nil, "rev-parse", "HEAD"); err != nil {
		return "", "", err
	}
	index := filepath.Join(dir, "index")
	defer os.Remove(index)
	for _, args := range [][]string{{"read-tree", "HEAD"}, {"add", "-A"}, {"write-tree"}} {
		if tree, err = git(top, []string{"GIT_INDEX_FILE=" + index}, args...); err != nil {
			return "", "", err
		}
	}
	return commit, tree, nil
}

func git(top string, env []string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = top, append(os.Environ(), env...)
	out, err := cmd.Output()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		err = fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(ee.Stderr)))
	}
	return strings.TrimSpace(string(out)), err
}

// pick asks e2e/pick which tests the change since base needs. Why it chose them
// goes to why.
func pick(ctx context.Context, top, base string, why io.Writer) ([]string, error) {
	cmd := exec.CommandContext(ctx, "go", "run", "./e2e/pick", "-base", base)
	cmd.Dir = top
	var problems strings.Builder
	cmd.Stderr = io.MultiWriter(why, &problems)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("choose the tests: %w\n%s", err, problems.String())
	}
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' }), nil
}

// picks reports whether e2e/pick chose a test for an image: it names a test, or
// one with " mac" after it that only the Mac needs. The other images are all the
// same to it.
func picks(picked []string, name, image string) bool {
	return slices.Contains(picked, name) || image == macImage && slices.Contains(picked, name+" "+macImage)
}

// keep writes how the jobs of r ended to the cache, and prints how well the
// picker does. For the change since last it would have chosen the tests picked.
func (f *fullRun) keep(id string, r *run, last *fullRun, picked []string) error {
	f.Results = map[string]result{}
	for _, j := range r.jobs {
		ended := result{Outcome: j.result}
		if j.result == failed || j.result == lost {
			ended.Reason = short(j.reason)
		}
		f.Results[j.String()] = ended
		if f.Since == "" || j.result != failed || last.name(j) != isNew || slices.Contains(f.New, j.test) {
			continue
		}
		if _, older := last.earlier[j.String()]; older {
			continue // it may have begun before Since, and the picker chose for what came after
		}
		f.New = append(f.New, j.test)
		if !picks(picked, j.test, j.image) {
			f.Missed = append(f.Missed, j.test)
		}
	}
	dir, err := cacheDir("full")
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		return err
	}
	// Another run may read it now.
	file := filepath.Join(dir, id+".json")
	if err := os.WriteFile(file+".new", data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(file+".new", file); err != nil {
		return err
	}
	if f.Since == "" {
		return nil
	}
	runs, err := fullRuns()
	if err != nil {
		return err
	}
	runs = slices.DeleteFunc(runs, func(f *fullRun) bool { return f.Since == "" })
	runs = runs[max(0, len(runs)-missWindow):]
	missed := map[string]bool{}
	for _, f := range runs {
		for _, t := range f.Missed {
			missed[t] = true
		}
	}
	if len(f.New) > 0 {
		fmt.Fprintf(r.out, "for the change since %.7s, e2e/pick would have chosen %d of the %d tests with a new failure\n", f.Since, len(f.New)-len(f.Missed), len(f.New))
	}
	names := ""
	if len(missed) > 0 {
		names = ": " + strings.Join(slices.Sorted(maps.Keys(missed)), ", ")
	}
	fmt.Fprintf(r.out, "e2e/pick missed %d such tests in the last %d full runs%s\n", len(missed), len(runs), names)
	if len(missed) > missLimit {
		fmt.Fprintf(r.out, "that is more than %d in %d: unless the change did not cause them, its rule has to change\n", missLimit, missWindow)
	}
	return nil
}
