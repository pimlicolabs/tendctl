// Command pick prints the e2e tests that a change needs, one name per line, with
// " mac" after it when only the Mac needs to run it:
//
//	go run ./e2e/pick                   # this tree against origin/main
//	go run ./e2e/pick -base HEAD^       # against another commit
//
// The change is everything between the merge base with -base and the working
// tree, uncommitted and new files included. Why each test was picked goes to
// standard error, with what no test covers. No name on standard output means
// that the change needs no e2e test.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

func main() {
	base := flag.String("base", "origin/main", "commit to compare the tree with")
	flag.Parse()
	if flag.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "pick: takes no arguments")
		os.Exit(2)
	}
	tests, reasons, err := run(".", *base)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pick:", err)
		os.Exit(1)
	}
	for _, r := range reasons {
		fmt.Fprintln(os.Stderr, r)
	}
	fmt.Fprintf(os.Stderr, "%d tests\n", len(tests))
	for _, t := range tests {
		fmt.Println(t)
	}
}

// run picks the tests for the repository that holds dir.
func run(dir, base string) (tests, reasons []string, err error) {
	root, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, nil, err
	}
	root = strings.TrimSpace(root)
	from, err := git(root, "merge-base", base, "HEAD")
	if err != nil {
		return nil, nil, err
	}
	files, err := changedFiles(root, strings.TrimSpace(from))
	if err != nil {
		return nil, nil, err
	}
	s, err := load(root, "linux")
	if err != nil {
		return nil, nil, err
	}
	onLinux, err := compare(files, "linux")
	if err != nil {
		return nil, nil, err
	}
	tests, reasons = s.pick(onLinux)

	// What changed for macOS alone needs the tests that the Mac runs.
	onMac, err := compare(files, "darwin")
	if err != nil || slices.Equal(onMac.decls, onLinux.decls) {
		return tests, reasons, err
	}
	if s, err = load(root, "darwin"); err != nil {
		return nil, nil, err
	}
	s.onlyMac()
	more, why := s.pick(changes{decls: onMac.decls})
	for _, t := range more {
		if !slices.Contains(tests, t) {
			tests = append(tests, t+" mac")
		}
	}
	for _, r := range why {
		reasons = append(reasons, "on the Mac: "+r)
	}
	return tests, reasons, nil
}

// file is a changed file: its path in the repository, and its content before
// and after the change, nil where there is none.
type file struct {
	path     string
	old, new []byte
}

// changedFiles reads the files that differ between the commit from and the
// working tree.
func changedFiles(root, from string) ([]file, error) {
	changed, err := git(root, "diff", "--name-only", "--no-renames", "-z", from)
	if err != nil {
		return nil, err
	}
	added, err := git(root, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	before, err := git(root, "ls-tree", "-r", "--name-only", "-z", from)
	if err != nil {
		return nil, err
	}
	had := map[string]bool{}
	for _, p := range strings.Split(before, "\x00") {
		had[p] = true
	}
	paths := strings.FieldsFunc(changed+added, func(r rune) bool { return r == 0 })
	slices.Sort(paths)
	var files []file
	for _, p := range slices.Compact(paths) {
		f := file{path: p}
		// Only Go files are compared by content.
		if strings.HasSuffix(p, ".go") {
			if had[p] {
				old, err := git(root, "show", from+":"+p)
				if err != nil {
					return nil, err
				}
				f.old = []byte(old)
			}
			if f.new, err = os.ReadFile(filepath.Join(root, p)); err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		}
		files = append(files, f)
	}
	return files, nil
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}
