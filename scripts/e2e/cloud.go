package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// testLimit is the time one test gets, half more than the longest needs:
// TestKernelModuleInitramfs, 17 minutes on a slow droplet. A container test that
// got a slow mirror took 23 once, and a minute or two in every other run.
const testLimit = 25 * time.Minute

// bootLimit is the time a droplet gets until tests can run on it.
var bootLimit = 10 * time.Minute

// errGone is why a machine's work ends when its droplet is no longer there.
var errGone = errors.New("the droplet is gone")

// cloud makes the droplets of one run.
type cloud struct {
	id, dir string
	build   *build
	login   login
	key     string // the login key's fingerprint at DigitalOcean
	// making limits how many doctl processes make or delete droplets at once.
	making chan struct{}

	mu sync.Mutex
	// machines are the droplets in use, by ID, and builders those of them that
	// run containers.
	machines map[int]*machine
	builders map[int]*builder
	offers   offers
}

// machine is a droplet of a run.
type machine struct {
	cloud      *cloud
	droplet    droplet
	knownHosts string
	// address is set when addressed is closed.
	address   string
	addressed chan struct{}
	missed    int // how many lists in a row did not have it
	// ctx ends when the droplet is gone.
	ctx  context.Context
	lose context.CancelCauseFunc
}

// runID names a run: its label, the time, and something no other run has.
func runID(label string, now time.Time) string {
	label = strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(label), "-"), "-")
	label = strings.TrimRight(label[:min(len(label), 20)], "-")
	return fmt.Sprintf("%s-%s-%04x", label, now.Format("0102-150405"), os.Getpid()&0xffff)
}

func newCloud(id, dir string, b *build) (*cloud, error) {
	l, err := newLogin()
	if err != nil {
		return nil, err
	}
	key, err := l.register()
	if err != nil {
		return nil, err
	}
	return &cloud{id: id, dir: dir, build: b, login: l, key: key, making: make(chan struct{}, 8),
		machines: map[int]*machine{}, builders: map[int]*builder{}}, nil
}

// create makes a droplet for the run, or finds a builder.
func (c *cloud) create(ctx context.Context, name, pool string) (host, error) {
	if pool == containers {
		return c.builder(ctx, name)
	}
	image := pool
	userData, err := c.login.userData(image)
	if err != nil {
		return nil, err
	}
	c.making <- struct{}{}
	defer func() { <-c.making }()
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	d, err := create(c.id+"-"+name, image, runTag(c.id), c.key, userData, sizes)
	if err != nil {
		return nil, err
	}
	return c.add(d, name), nil
}

// add puts a droplet under watch.
func (c *cloud) add(d droplet, name string) *machine {
	m := &machine{cloud: c, droplet: d, address: d.address(), addressed: make(chan struct{}), knownHosts: filepath.Join(c.dir, "known_hosts-"+name)}
	m.ctx, m.lose = context.WithCancelCause(context.Background())
	if m.address != "" {
		close(m.addressed)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.machines[d.ID] = m
	return m
}

// watch looks at the run's machines until ctx ends, with one request for all:
// it finds their addresses, and those that somebody else deleted.
func (c *cloud) watch(ctx context.Context) {
	soon, late := 5*time.Second, 15*time.Second
	for wait := soon; ; {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		// The account may ask 5000 times an hour, for everybody.
		wait = late
		c.mu.Lock()
		before := make(map[int]*machine, len(c.machines))
		for id, m := range c.machines {
			before[id] = m
			if m.address == "" {
				wait = soon
			}
		}
		c.mu.Unlock()
		ds, err := droplets(ownTag)
		if err != nil {
			continue
		}
		c.mu.Lock()
		for _, d := range ds {
			m := before[d.ID]
			if m == nil {
				continue
			}
			delete(before, d.ID)
			m.missed = 0
			if m.address == "" && d.address() != "" {
				m.address = d.address()
				close(m.addressed)
			}
		}
		for _, m := range before {
			// The list can be behind for a moment.
			wait = soon
			if m.missed++; m.missed >= 3 {
				m.lose(errGone)
			}
		}
		c.mu.Unlock()
	}
}

func (m *machine) name() string { return m.droplet.Name }

func (m *machine) ours() bool { return true }

// within is ctx, but it also ends when the droplet is gone.
func (m *machine) within(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(m.ctx, func() { cancel(context.Cause(m.ctx)) })
	return ctx, func() { stop(); cancel(nil) }
}

// boot waits until tests can run on the droplet.
func (m *machine) boot(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, bootLimit)
	defer cancel()
	ctx, done := m.within(ctx)
	defer done()
	select {
	case <-m.addressed:
	case <-ctx.Done():
		return fmt.Errorf("%s has no address: %w", m.name(), context.Cause(ctx))
	}
	return m.cloud.login.boot(ctx, m.address, m.knownHosts)
}

func (m *machine) slots() int { return 1 }

// test runs one test on the droplet and writes what it prints to log.
func (m *machine) test(ctx context.Context, j *job, log string) verdict {
	start := time.Now()
	how, why := m.process(ctx, j.test, log)
	return verdict{how: how, why: why, took: time.Since(start)}
}

func (m *machine) process(ctx context.Context, name, log string) (outcome, string) {
	ctx, done := m.within(ctx)
	defer done()
	// The process stops itself, and says where it was.
	ctx, cancel := context.WithTimeout(ctx, testLimit+time.Minute)
	defer cancel()
	out, err := os.Create(log)
	if err != nil {
		return failed, err.Error()
	}
	defer out.Close()
	b := m.cloud.build
	cmd := exec.CommandContext(ctx, filepath.Join(b.bin(), "e2e.test"), "-test.v", "-test.count=1", "-test.timeout="+testLimit.String(), "-test.run=^"+name+"$")
	cmd.Dir = filepath.Join(b.src(), "e2e")
	cmd.Env = append(b.env(), "TEND_E2E_SSH=dev@"+m.address,
		"TEND_E2E_SSH_OPTIONS="+strings.Join(m.cloud.login.options(m.knownHosts), " "),
		"TEND_E2E_SUDO_PASSWORD="+m.cloud.login.password)
	cmd.Stdout, cmd.Stderr = out, out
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

// answers reports whether the droplet still takes commands. A test can leave
// it rebooting, so it gets a minute.
func (m *machine) answers(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	ctx, done := m.within(ctx)
	defer done()
	for {
		if m.cloud.login.ssh(ctx, m.address, m.knownHosts, "true").Run() == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(3 * time.Second):
		}
	}
}

// destroy deletes the droplet.
func (m *machine) destroy() {
	c := m.cloud
	c.mu.Lock()
	delete(c.machines, m.droplet.ID)
	c.mu.Unlock()
	if m.ctx.Err() != nil {
		return // it is gone
	}
	c.making <- struct{}{}
	defer func() { <-c.making }()
	if err := destroy(m.droplet); err != nil {
		fmt.Printf("%v; the end of the run deletes it\n", err)
	}
}

var (
	// The test's only host is "droplet" or an image, such as "debian-13".
	skipLine = regexp.MustCompile(`(?m)^ *--- SKIP: (Test\w+)(/[^/ ]+)? \(`)
	passLine = regexp.MustCompile(`(?m)^--- PASS: (Test\w+) \(`)
	// said is what a test logged, or failed with: a line, and those after it
	// that the testing package indents more.
	said     = regexp.MustCompile(`(?m)^ +\w+_test\.go:\d+: (.*(?:\n {8,}[^ -].*)*)`)
	panicked = regexp.MustCompile(`(?m)^panic: (.*)`)
	// of says whose the lines after it are.
	of       = regexp.MustCompile(`(?m)^=== \w+ +(\S+)$`)
	failLine = regexp.MustCompile(`(?m)^ *--- FAIL: (\S+) \(`)
)

// weights returns a function that says how near a line of what a test printed, by
// its place there, is to why the test failed: 2 for a line of a part that failed
// by itself, 1 for one of a test that has such a part, and 0 for one of a part
// that passed, which says nothing about it. Every line has 1 when what was
// printed does not say whose it is, or what failed.
func weights(printed string) func(at int) int {
	var failures []string
	for _, m := range failLine.FindAllStringSubmatch(printed, -1) {
		failures = append(failures, m[1])
	}
	owners := of.FindAllStringSubmatchIndex(printed, -1)
	if len(failures) == 0 || len(owners) == 0 {
		return func(int) int { return 1 }
	}
	return func(at int) int {
		owner := ""
		for _, m := range owners {
			if m[0] > at {
				break
			}
			owner = printed[m[2]:m[3]]
		}
		switch {
		case !slices.Contains(failures, owner):
			return 0
		case slices.ContainsFunc(failures, func(name string) bool { return strings.HasPrefix(name, owner+"/") }):
			return 1
		}
		return 2
	}
}

// judge reads what the process of a test printed, which ended with err.
func judge(name, printed string, err error) (outcome, string) {
	// What cannot be cleaned up often follows from the failure before it.
	last, left := "", ""
	near, weighs := 1, weights(printed)
	for _, m := range said.FindAllStringSubmatchIndex(printed, -1) {
		text := strings.Join(strings.Fields(printed[m[2]:m[3]]), " ")
		if !strings.HasPrefix(text, "remove what the test applied: ") && !strings.HasPrefix(text, "remove fixture: ") {
			if w := weighs(m[0]); w >= near {
				last, near = text, w
			}
		} else if left == "" {
			left = text
		}
	}
	if err != nil {
		if m := panicked.FindStringSubmatch(printed); m != nil {
			return failed, m[1]
		}
		if last == "" && left == "" {
			return failed, err.Error()
		}
		return failed, strings.Trim(last+"; "+left, "; ")
	}
	if m := skipLine.FindStringSubmatch(printed); m != nil && m[1] == name {
		return skipped, last
	}
	if m := passLine.FindStringSubmatch(printed); m != nil && m[1] == name {
		return passed, ""
	}
	return failed, "the test did not run"
}
