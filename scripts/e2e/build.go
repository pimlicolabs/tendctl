package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// test is a top-level test and the hosts it can run on.
type test struct {
	name string
	// family is "debian", "rhel" or "macos", or empty when any host will do.
	family string
	// droplet is set when the test cannot run in a container.
	droplet bool
	// dropletToo is set when a container leaves out a part of the test.
	dropletToo bool
	// docker is set when the test runs only in a container, one with Docker.
	docker bool
	// mac is set when the test runs on the Mac.
	mac bool
}

// build is what every test process of a run uses: a copy, so the checkout can
// change while the run goes on.
type build struct {
	dir   string
	tests []test
	// pack makes the file that goes to the builders.
	pack    sync.Once
	packErr error
}

// bin holds e2e.test and what the tests' TestMain builds: tend and the
// providers.
func (b *build) bin() string { return filepath.Join(b.dir, "bin") }

// src holds the files the tests read, as they lie in the repository.
func (b *build) src() string { return filepath.Join(b.dir, "src") }

// testdata are the directories the tests read, from e2e/.
var testdata = []string{"e2e/testdata", "pkg/resources/testdata"}

// checkout is the root of the repository the command runs in.
func checkout() (string, error) {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", fmt.Errorf("not in a checkout of tendctl: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// make builds the tests and tend of the checkout top, and asks the tests where
// they can run.
func (b *build) make(ctx context.Context, top string) error {
	if err := os.Mkdir(b.bin(), 0o755); err != nil {
		return err
	}
	for _, d := range testdata {
		if err := os.CopyFS(filepath.Join(b.src(), d), os.DirFS(filepath.Join(top, d))); err != nil {
			return err
		}
	}
	compile := exec.CommandContext(ctx, "go", "test", "-c", "-o", filepath.Join(b.bin(), "e2e.test"), "./e2e")
	compile.Dir = top
	if out, err := compile.CombinedOutput(); err != nil {
		return fmt.Errorf("build the tests: %w\n%s", err, out)
	}
	// The first process also builds tend and the providers, which needs the
	// checkout.
	ask := exec.CommandContext(ctx, filepath.Join(b.bin(), "e2e.test"))
	ask.Dir = filepath.Join(top, "e2e")
	ask.Env = append(b.env(), "TEND_E2E_LIST=1")
	out, err := ask.CombinedOutput()
	if err != nil {
		return fmt.Errorf("list the tests: %w\n%s", err, out)
	}
	names := exec.CommandContext(ctx, filepath.Join(b.bin(), "e2e.test"), "-test.list", ".")
	names.Dir, names.Env = ask.Dir, b.env()
	all, err := names.Output()
	if err != nil {
		return fmt.Errorf("list the tests: %w", err)
	}
	b.tests, err = parseList(string(out), strings.Fields(string(all)))
	return err
}

// env is the environment of a test's process, which names no host yet.
func (b *build) env() []string {
	return append(os.Environ(), "TEND_E2E=1", "TEND_E2E_IMAGES=none", "TEND_E2E_SSH=", "TEND_E2E_MAC=", "TEND_E2E_BUILD="+b.bin())
}

// process runs a test on the host that env names, and writes what it prints to
// log. The test has the files too, from descriptor 3 on.
func (b *build) process(ctx context.Context, name, log string, files []*os.File, env ...string) (outcome, string) {
	// The process stops itself, and says where it was.
	ctx, cancel := context.WithTimeout(ctx, testLimit+time.Minute)
	defer cancel()
	out, err := os.Create(log)
	if err != nil {
		return failed, err.Error()
	}
	defer out.Close()
	cmd := exec.CommandContext(ctx, filepath.Join(b.bin(), "e2e.test"), "-test.v", "-test.count=1", "-test.timeout="+testLimit.String(), "-test.run=^"+name+"$")
	cmd.Dir = filepath.Join(b.src(), "e2e")
	cmd.Env = append(b.env(), env...)
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = out, out, files
	// Without a terminal, which ssh would ask on, and in a group of its own, so
	// that a Ctrl-C ends the run's way and the ssh processes end with the test.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	err = cmd.Run()
	printed, readErr := os.ReadFile(log)
	if readErr != nil {
		return failed, readErr.Error()
	}
	return judge(name, string(printed), err)
}

// remove removes the build and leaves the run's results.
func (b *build) remove() {
	os.RemoveAll(b.bin())
	os.RemoveAll(b.src())
	os.Remove(filepath.Join(b.dir, "build.tar.gz"))
}

// claim marks the directory of a run as in use, until the file it returns is
// closed or the process ends, however it ends. When another process has it in
// use, claim waits if wait is set, and fails otherwise.
func claim(dir string, wait bool) (*os.File, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, fmt.Errorf("claim %s: %w", dir, err)
	}
	return f, nil
}

// reapBuilds removes what runs built that ended without removing it.
func reapBuilds() error {
	runs, err := cacheDir("runs")
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(runs)
	if err != nil {
		return err
	}
	for _, e := range entries {
		dir := filepath.Join(runs, e.Name())
		if f, err := claim(dir, false); err == nil {
			(&build{dir: dir}).remove()
			f.Close()
		}
	}
	return nil
}

// parseList reads what the tests answered with TEND_E2E_LIST=1. Each of names
// must have answered: one that does not would never run.
func parseList(out string, names []string) ([]test, error) {
	said := map[string]test{}
	for line := range strings.Lines(out) {
		var t test
		if n, _ := fmt.Sscanf(line, "onHosts: %s family=%q droplet=%t dropletToo=%t docker=%t mac=%t", &t.name, &t.family, &t.droplet, &t.dropletToo, &t.docker, &t.mac); n == 6 {
			said[t.name] = t
		}
	}
	var tests []test
	for _, name := range names {
		t, ok := said[name]
		if !ok {
			return nil, fmt.Errorf("%s does not say where it can run: it must call onHosts, before anything that can end it", name)
		}
		tests = append(tests, t)
	}
	return tests, nil
}
