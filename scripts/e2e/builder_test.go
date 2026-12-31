package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// at gives a droplet an address.
func at(address string, d droplet) droplet {
	data := fmt.Sprintf(`{"v4":[{"ip_address":%q,"type":"public"}]}`, address)
	if err := json.Unmarshal([]byte(data), &d.Networks); err != nil {
		panic(err)
	}
	return d
}

// fakeSSH is the ssh that the tests find on PATH: it runs the command on this
// machine, with a directory of $FAKE_BUILDERS as the home of each address.
func fakeSSH(args []string) {
	address, command := strings.TrimPrefix(args[len(args)-2], "dev@"), args[len(args)-1]
	home := filepath.Join(os.Getenv("FAKE_BUILDERS"), address)
	if _, err := os.Stat(filepath.Join(home, "denied")); err == nil {
		fmt.Fprintln(os.Stderr, "Permission denied (publickey).")
		os.Exit(255)
	}
	if err := os.Chdir(home); address == "" || err != nil {
		os.Exit(255)
	}
	os.Setenv("HOME", home)
	bash, err := exec.LookPath("bash")
	if err == nil {
		err = syscall.Exec(bash, []string{"bash", "-c", command}, os.Environ())
	}
	panic(err)
}

// fakeTest is the e2e.test that a builder runs. It notes in the builder's
// directory "most" how many ran at once; TestHang does not end.
func fakeTest(args []string) {
	home, _ := os.UserHomeDir()
	os.MkdirAll(filepath.Join(home, "now"), 0o755)
	os.MkdirAll(filepath.Join(home, "most"), 0o755)
	mine := filepath.Join(home, "now", fmt.Sprint(os.Getpid()))
	os.WriteFile(mine, nil, 0o644)
	now, _ := os.ReadDir(filepath.Join(home, "now"))
	os.WriteFile(filepath.Join(home, "most", fmt.Sprint(len(now))), nil, 0o644)
	name := ""
	for _, a := range args {
		if n, ok := strings.CutPrefix(a, "-test.run=^"); ok {
			name = strings.TrimSuffix(n, "$")
		}
	}
	if name == "TestHang" {
		time.Sleep(time.Minute)
	}
	time.Sleep(100 * time.Millisecond)
	os.Remove(mine)
	fmt.Printf("--- PASS: %s (0.10s)\n    --- PASS: %s/%s (0.10s)\n", name, name, os.Getenv("TEND_E2E_IMAGES"))
}

// builders sets up an account whose builders, ds, are directories here, each
// with 3 CPUs. home is the directory of an address.
func builders(t *testing.T, ds ...droplet) (names func() []string, home func(address string) string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("a builder's commands need Linux")
	}
	names = account(t, ds...)
	dir := t.TempDir()
	t.Setenv("FAKE_BUILDERS", filepath.Join(dir, "builders"))
	home = func(address string) string { return filepath.Join(dir, "builders", address) }
	bin, _, _ := strings.Cut(os.Getenv("PATH"), ":")
	self, _ := os.Executable()
	if err := os.Symlink(self, filepath.Join(bin, "ssh")); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"nproc":      "echo 3",
		"cloud-init": "exit 0",
		"docker":     `echo "$*" >>$HOME/docker.log; [ $1 = rm ] || [ -e $HOME/removed ] || { touch $HOME/removed; echo left; }`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	keys := filepath.Join(os.Getenv("HOME"), ".ssh")
	if err := errors.Join(os.Mkdir(keys, 0o700), os.WriteFile(filepath.Join(keys, "tend-sandbox"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		if d.address() != "" {
			if err := os.MkdirAll(home(d.address()), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	return names, home
}

// runOn is the cloud of a run whose tests are fakeTest's.
func runOn(t *testing.T, id string) *cloud {
	t.Helper()
	dir := t.TempDir()
	b := &build{dir: dir}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	for file, data := range map[string][]byte{"bin/e2e.test": program, "src/e2e/testdata/a": nil, "key.pub": []byte("ssh-ed25519 AAAA test")} {
		file = filepath.Join(dir, file)
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, data, 0o755)); err != nil {
			t.Fatal(err)
		}
	}
	return &cloud{id: id, dir: dir, build: b, login: login{key: filepath.Join(dir, "key"), password: "x"}, making: make(chan struct{}, 8),
		machines: map[int]*machine{}, builders: map[int]*builder{}}
}

func builderAt(id int, address string, age time.Duration) droplet {
	return at(address, droplet{ID: id, Name: fmt.Sprintf("builder-%d", id), Tags: []string{ownTag, builderTag}, Created: time.Now().Add(-age)})
}

// Runs that start together with no builder make one and share its slots.
func TestRunsShareABuilder(t *testing.T) {
	names, home := builders(t)
	var wg sync.WaitGroup
	for i := range 3 {
		c := runOn(t, fmt.Sprintf("run-%d", i))
		wg.Go(func() {
			var out strings.Builder
			r := newRun(c, jobsFor(testsNamed(10), []string{"debian:13"}, test.runsOn, nil), 88, nil, t.TempDir(), &out, &out)
			watching, stop := context.WithCancel(t.Context())
			go c.watch(watching)
			err := r.run(t.Context())
			stop()
			c.leaveBuilders()
			if green := r.report(testsNamed(10), true, nil, defaultBase, 0); err != nil || !green {
				t.Errorf("err %v, green %t\n%s", err, green, out.String())
			}
		})
	}
	wg.Wait()
	if got := names(); len(got) != len(others)+1 {
		t.Fatalf("there are %q, want one builder", got)
	}
	address := fmt.Sprintf("10.0.0.%d", len(others))
	most, err := os.ReadDir(filepath.Join(home(address), "most"))
	if err != nil {
		t.Fatal(err)
	}
	if last := most[len(most)-1].Name(); last != "3" {
		t.Errorf("%s tests ran at once in 3 slots", last)
	}
	if left, err := os.ReadDir(filepath.Join(home(address), "e2e", "runs")); err != nil || len(left) > 0 {
		t.Errorf("the runs left %v: %v", left, err)
	}
}

// What a run has on a builder goes with it, also in the middle of a test.
func TestBuilderAfterAnInterruptedRun(t *testing.T) {
	names, home := builders(t, builderAt(10, "10.0.0.10", time.Hour))
	c := runOn(t, "interrupted")
	h, err := c.create(t.Context(), "containers-1", containers)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := reap(time.Now().Add(100 * time.Hour)); err != nil || !slices.Contains(names(), "builder-10") {
		t.Fatalf("reap while a run uses the builder: %v, there are %q", err, names())
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan verdict)
	go func() {
		done <- h.test(ctx, &job{test: "TestHang", image: "debian:13"}, filepath.Join(t.TempDir(), "log"))
	}()
	running := hanging(t, home("10.0.0.10"))
	cancel()
	<-done
	c.leaveBuilders()
	if runs(running) {
		t.Error("the test still runs")
	}
	if left, _ := os.ReadDir(filepath.Join(home("10.0.0.10"), "e2e", "runs")); len(left) > 0 {
		t.Errorf("the run left %v", left)
	}
	log, _ := os.ReadFile(filepath.Join(home("10.0.0.10"), "docker.log"))
	if !strings.Contains(string(log), "ps -aq --filter label=tend-e2e-run=interrupted-containers-1\n") || !strings.Contains(string(log), "rm -fv left\n") {
		t.Errorf("docker was told:\n%s", log)
	}
	if !slices.Contains(names(), "builder-10") {
		t.Error("the only builder was deleted")
	}
}

// hanging waits for the TestHang on the builder whose directory is home, and
// returns its process.
func hanging(t *testing.T, home string) string {
	t.Helper()
	for range 100 {
		if running, _ := os.ReadDir(filepath.Join(home, "now")); len(running) == 1 {
			return running[0].Name()
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("no test runs")
	return ""
}

func runs(process string) bool {
	_, err := os.Stat(filepath.Join("/proc", process, "exe"))
	return err == nil
}

// After a break in the network a run can take the builder that it has just
// given up, whose session of before ends only then.
func TestBuilderTakenAgain(t *testing.T) {
	_, home := builders(t, builderAt(10, "10.0.0.10", time.Hour))
	c := runOn(t, "run")
	take := func(name string) *builder {
		t.Helper()
		h, err := c.create(t.Context(), name, containers)
		if err == nil {
			err = h.boot(t.Context())
		}
		if err != nil {
			t.Fatal(err)
		}
		return h.(*builder)
	}
	first := take("containers-1")
	delete(c.machines, first.droplet.ID)
	delete(c.builders, first.droplet.ID)
	second := take("containers-2")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan verdict)
	go func() {
		done <- second.test(ctx, &job{test: "TestHang", image: "debian:13"}, filepath.Join(t.TempDir(), "log"))
	}()
	running := hanging(t, home("10.0.0.10"))
	first.leave()
	if !runs(running) {
		t.Error("the end of the first session killed a test of the second")
	}
	if v := second.test(t.Context(), &job{test: "TestX", image: "debian:13"}, filepath.Join(t.TempDir(), "log")); v.how != passed {
		t.Errorf("a test after the end of the first session: %+v", v)
	}
	if log, _ := os.ReadFile(filepath.Join(home("10.0.0.10"), "docker.log")); strings.Contains(string(log), "containers-2") {
		t.Errorf("the first session removed containers of the second:\n%s", log)
	}
	cancel()
	<-done
	// Without its files a test says nothing.
	if err := os.RemoveAll(filepath.Join(home("10.0.0.10"), "e2e", "runs", second.id)); err != nil {
		t.Fatal(err)
	}
	if v := second.test(t.Context(), &job{test: "TestX", image: "debian:13"}, filepath.Join(t.TempDir(), "log")); v.how != lost {
		t.Errorf("a test without the run's files: %+v", v)
	}
	c.leaveBuilders()
}

// A builder that a run made and that did not come up serves nobody.
func TestRunDeletesABuilderThatDoesNotBoot(t *testing.T) {
	defer func(d time.Duration) { bootLimit = d }(bootLimit)
	bootLimit = time.Second
	names, _ := builders(t)
	t.Setenv("FAKE_BROKEN", "1")
	c := runOn(t, "run")
	h, err := c.create(t.Context(), "containers-1", containers)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.boot(t.Context()); err == nil {
		t.Fatal("it booted")
	}
	h.destroy()
	if got := names(); !slices.Equal(got, others) {
		t.Errorf("there are %q, want %q", got, others)
	}
	// One that was only interrupted may come up for the next run.
	if h, err = c.create(t.Context(), "containers-2", containers); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := h.boot(ctx); err == nil {
		t.Fatal("it booted")
	}
	h.destroy()
	if got := names(); len(got) != len(others)+1 {
		t.Errorf("there are %q, want one builder", got)
	}
}

// A run waits for the moment in which reap looks at a builder.
func TestRunTakesABuilderThatReapLooksAt(t *testing.T) {
	builders(t, builderAt(10, "10.0.0.10", time.Hour))
	c := runOn(t, "run")
	look := c.login.ssh(t.Context(), "10.0.0.10", os.DevNull, alone)
	input, err := look.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := look.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := look.Start(); err != nil {
		t.Fatal(err)
	}
	if said, err := bufio.NewReader(output).ReadString('\n'); said != "new\n" {
		t.Fatalf("%q, %v", said, err)
	}
	time.AfterFunc(500*time.Millisecond, func() { input.Close() })
	h, err := c.create(t.Context(), "containers-1", containers)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.boot(t.Context()); err != nil {
		t.Error(err)
	}
	c.leaveBuilders()
	look.Wait()
}

// No run gets a builder while it is deleted, however long that takes.
func TestRetireKeepsTheLock(t *testing.T) {
	defer func(d time.Duration) { answerIn = d }(answerIn)
	answerIn = time.Second
	d := builderAt(10, "10.0.0.10", time.Hour)
	names, home := builders(t, d)
	t.Setenv("FAKE_DELETE_TAKES", "2s")
	l := runOn(t, "run").login
	done := make(chan error)
	go func() {
		_, err := l.retire(d, 0)
		done <- err
	}()
	time.Sleep(1500 * time.Millisecond)
	if err := exec.Command("flock", "-ns", filepath.Join(home("10.0.0.10"), "e2e", "use.lock"), "true").Run(); err == nil {
		t.Error("a run could take the builder")
	}
	if err := <-done; err != nil || slices.Contains(names(), "builder-10") {
		t.Errorf("err %v, there are %q", err, names())
	}
}

// Every builder over the two that wait for the next run goes with the last run
// that uses it.
func TestRunLeavesTwoBuilders(t *testing.T) {
	names, _ := builders(t, builderAt(10, "10.0.0.10", time.Hour), builderAt(11, "10.0.0.11", time.Hour), builderAt(12, "10.0.0.12", time.Hour))
	a, b := runOn(t, "a"), runOn(t, "b")
	use := func(c *cloud) *builder {
		t.Helper()
		h, err := c.create(t.Context(), "containers-1", containers)
		if err == nil {
			err = h.boot(t.Context())
		}
		if err != nil {
			t.Fatal(err)
		}
		return h.(*builder)
	}
	use(a)
	for range 3 {
		use(b)
	}
	a.leaveBuilders()
	if got := len(names()) - len(others); got != 3 {
		t.Fatalf("%d builders after the first run, want 3: the other run uses them all", got)
	}
	b.leaveBuilders()
	if got := len(names()) - len(others); got != 2 {
		t.Fatalf("%d builders after both, want 2", got)
	}
}

// reap deletes a builder only when no run has used it for half an hour.
func TestReapBuilders(t *testing.T) {
	defer func(d time.Duration) { askAgain = d }(askAgain)
	askAgain = 10 * time.Millisecond
	names, home := builders(t,
		builderAt(10, "10.0.0.10", 3*time.Hour), // idle
		builderAt(11, "10.0.0.11", 3*time.Hour), // used a short time ago
		builderAt(12, "10.0.0.12", 3*time.Hour), // never used
		builderAt(13, "10.0.0.13", time.Minute), // being made
		builderAt(14, "10.0.0.14", 3*time.Hour), // silent
		builderAt(15, "10.0.0.15", 3*time.Hour), // of another machine
		builderAt(16, "10.0.0.16", foreignFor),  // the same, too old for a run to use it
		builderAt(17, "10.0.0.17", 7*time.Hour), // used a short time ago, too old for another run
	)
	for address, age := range map[string]time.Duration{"10.0.0.10": 31 * time.Minute, "10.0.0.11": 29 * time.Minute, "10.0.0.17": 29 * time.Minute} {
		file := filepath.Join(home(address), "e2e", "used")
		when := time.Now().Add(-age)
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, nil, 0o644), os.Chtimes(file, when, when)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Remove(home("10.0.0.14")), os.WriteFile(filepath.Join(home("10.0.0.15"), "denied"), nil, 0o644),
		os.WriteFile(filepath.Join(home("10.0.0.16"), "denied"), nil, 0o644)); err != nil {
		t.Fatal(err)
	}
	if err := reap(time.Now()); err == nil || !strings.Contains(err.Error(), "builder-15") {
		t.Errorf("a builder that does not know the key: %v", err)
	}
	if got, want := names(), append(slices.Clone(others), "builder-11", "builder-13", "builder-15", "builder-17"); !slices.Equal(got, want) {
		t.Errorf("after reap: %q, want %q", got, want)
	}
	// Runs take neither what they cannot log in to nor what is old.
	c := runOn(t, "run")
	if found, err := c.free(t.Context()); err != nil || len(found) != 2 {
		t.Errorf("free: %d builders, %v", len(found), err)
	}
	if err := down("builder-11"); err == nil {
		t.Error("down deletes a builder that runs may use")
	}
}
