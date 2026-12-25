package resources

import (
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// busyInterval is how long retryBusy waits between tries.
var busyInterval = 5 * time.Second

// retryBusy runs run until it succeeds, fails for a reason busy does not
// recognize, or wait has passed since the first try. When run fails and
// busy(out) names a reason, such as another process holding a lock run
// needs, it waits busyInterval and runs it again, logging
// "waiting: <reason>" the first time each reason is seen. run gets the time
// left, at least a second, for tools that wait by themselves. It returns
// the last try's output and error.
//
// apt, dpkg and debconf tools (aptRun), dnf (dnf.go) and snap wait for
// other runs of themselves through it, each with its own busy.
func retryBusy(c *resource.Ctx, wait time.Duration, run func(left time.Duration) (string, error), busy func(out string) string) (string, error) {
	deadline := time.Now().Add(wait)
	seen := map[string]bool{}
	for {
		out, err := run(max(time.Until(deadline), time.Second))
		if err == nil {
			return out, nil
		}
		reason := busy(out)
		if reason == "" || !time.Now().Before(deadline) {
			return out, err
		}
		if !seen[reason] {
			seen[reason] = true
			c.Logf("waiting: %s", c.Shown(reason))
		}
		select {
		case <-c.Done():
			return out, err
		case <-time.After(busyInterval):
		}
	}
}
