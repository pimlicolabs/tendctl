package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/pimlicolabs/tendctl/e2e/mac"
)

// macImage names the Mac in -on and in the results, as an image names other
// hosts. Each test runs once, on any of the Macs in TEND_E2E_MAC.
const macImage = "mac"

// renews reports whether each test finds a machine of a pool as if no other had
// used it: a container is new, and a test leaves the Mac as it was.
func renews(pool string) bool { return pool == containers || pool == macImage }

// A macHost is one SSH destination. It outlives the run.
type macHost struct {
	dest, id, arch string
	build          *build
	socket         string // the fixture connection, separate from tend's
}

func (m *macHost) name() string { return m.dest }

func (m *macHost) ours() bool { return false }

func (m *macHost) boot(ctx context.Context) error {
	if !m.answers(ctx) {
		return fmt.Errorf("the Mac %s does not answer", m.dest)
	}
	return nil
}

func (m *macHost) slots() int { return 1 }

// test runs one test on the Mac once no other run has one there.
func (m *macHost) test(ctx context.Context, j *job, log string) verdict {
	start := time.Now()
	lock, err := mac.Lock(ctx, m.id)
	waited := time.Since(start)
	if err != nil {
		return verdict{how: lost, why: err.Error(), waited: waited}
	}
	defer lock.Close()
	// The test has the lock too: it goes on for a moment when this process is
	// killed.
	how, why := m.build.process(ctx, j.test, log, []*os.File{lock},
		"TEND_E2E_MAC="+m.dest, "TEND_E2E_MAC_LOCKED=1", "TEND_E2E_MAC_SOCKET="+m.socket)
	return verdict{how: how, why: why, took: time.Since(start) - waited, waited: waited}
}

func (m *macHost) answers(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=30", m.dest, "true").Run() == nil
}

func (m *macHost) destroy() {}

// fleet is the machines of a run: the cloud's, which is nil when the run needs
// none, and the Macs by destination.
type fleet struct {
	*cloud
	macs map[string]macHost
}

func (f fleet) create(ctx context.Context, name, pool string) (host, error) {
	if pool == macImage {
		again := f.macs[name] // it can have lost a test and come back
		return &again, nil
	}
	return f.cloud.create(ctx, name, pool)
}

// destinations reads the Mac pool once. The test process sees just its own
// destination, including when a job is retried on another Mac.
func destinations(value string) ([]string, error) {
	var dests []string
	if value == "" {
		return nil, nil
	}
	for dest := range strings.SplitSeq(value, ",") {
		dest = strings.TrimSpace(dest)
		if dest == "" || strings.HasPrefix(dest, "-") || strings.ContainsAny(dest, " \t\r\n") {
			return nil, fmt.Errorf("TEND_E2E_MAC: invalid SSH destination %q", dest)
		}
		if slices.Contains(dests, dest) {
			return nil, fmt.Errorf("TEND_E2E_MAC names %s twice", dest)
		}
		dests = append(dests, dest)
	}
	return dests, nil
}

// The remaining Macs can run every job when one is offline. A bad probe or two
// names for one host are configuration errors. Check before building.
func identifyMacs(ctx context.Context, dests []string) ([]macHost, error) {
	var macs []macHost
	byID := map[string]string{}
	for _, dest := range dests {
		id, arch, err := mac.Identify(ctx, dest)
		if err != nil {
			if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 255 && len(dests) > 1 {
				fmt.Fprintf(os.Stderr, "e2e: leaving out %s: %v\n", dest, err)
				continue
			}
			return nil, err
		}
		if other := byID[id]; other != "" {
			return nil, fmt.Errorf("%s and %s have the same Mac hardware UUID", other, dest)
		}
		byID[id] = dest
		macs = append(macs, macHost{dest: dest, id: id, arch: arch})
	}
	if len(macs) == 0 {
		return nil, errors.New("none of the Macs answered")
	}
	return macs, nil
}

// A macSlot records whether a worker can take more jobs. One Mac that goes
// away must not stop the others draining the queue.
type macSlot struct {
	dest       string
	busy, used bool
	errors     int
	retry      time.Time
}

func (r *run) freeMac() *macSlot {
	for i := range r.macs {
		m := &r.macs[i]
		if !m.busy && m.errors < errorLimit && !time.Now().Before(m.retry) {
			return m
		}
	}
	return nil
}

// errNoMac is why the tests of the Mac do not run.
var errNoMac = errors.New("TEND_E2E_MAC names no Mac: set it to one or more SSH destinations whose users have sudo without a password")

// withMac adds the Mac to the images of a run that names none.
func withMac(images []string) []string {
	if os.Getenv("TEND_E2E_MAC") == "" {
		return images
	}
	return append(slices.Clone(images), macImage)
}
