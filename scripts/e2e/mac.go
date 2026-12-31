package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"time"

	"github.com/pimlicolabs/tendctl/e2e/mac"
)

// macImage names the Mac in -on and in the results, as an image names other
// hosts. It is a pool of one machine, which TEND_E2E_MAC names.
const macImage = "mac"

// renews reports whether each test finds a machine of a pool as if no other had
// used it: a container is new, and a test leaves the Mac as it was.
func renews(pool string) bool { return pool == containers || pool == macImage }

// theMac is the host in TEND_E2E_MAC, an ssh destination. The run did not make
// it, and leaves it.
type theMac struct {
	dest   string
	build  *build
	socket string // the fixture connection, separate from tend's
}

func (m *theMac) name() string { return m.dest }

func (m *theMac) ours() bool { return false }

func (m *theMac) boot(ctx context.Context) error {
	if !m.answers(ctx) {
		return fmt.Errorf("the Mac %s does not answer", m.dest)
	}
	return nil
}

func (m *theMac) slots() int { return 1 }

// test runs one test on the Mac once no other run has one there.
func (m *theMac) test(ctx context.Context, j *job, log string) verdict {
	start := time.Now()
	lock, err := mac.Lock(ctx)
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

func (m *theMac) answers(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=30", m.dest, "true").Run() == nil
}

func (m *theMac) destroy() {}

// fleet is the machines of a run: the cloud's, which is nil when the run needs
// none, and the Mac.
type fleet struct {
	*cloud
	mac *theMac
}

func (f fleet) create(ctx context.Context, name, pool string) (host, error) {
	if pool == macImage {
		again := *f.mac // it can have lost a test and come back
		return &again, nil
	}
	return f.cloud.create(ctx, name, pool)
}

// errNoMac is why the tests of the Mac do not run.
var errNoMac = errors.New("TEND_E2E_MAC names no Mac: set it to an ssh destination whose user has sudo without a password")

// withMac adds the Mac to the images of a run that names none.
func withMac(images []string) []string {
	if os.Getenv("TEND_E2E_MAC") == "" {
		return images
	}
	return append(slices.Clone(images), macImage)
}
