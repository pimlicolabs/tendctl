package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// farm makes hosts in memory. Tests run in synctest's time, so what takes an
// hour here takes none.
type farm struct {
	t *testing.T
	// limit is how many hosts there may be, or 0.
	limit int
	// refuse, when set, is asked before a host is made.
	refuse func(made int) error
	// run is what a test does on a host; nil passes in a minute.
	run func(ctx context.Context, h *fakeHost, test string) outcome

	mu    sync.Mutex
	hosts []*fakeHost
	up    int
	most  int
}

type fakeHost struct {
	farm    *farm
	id      string
	image   string
	made    time.Time
	ran     []string
	busy    bool
	dead    bool
	deleted bool
}

func (f *farm) create(ctx context.Context, name, image string) (host, error) {
	time.Sleep(2 * time.Second)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refuse != nil {
		if err := f.refuse(len(f.hosts)); err != nil {
			return nil, err
		}
	}
	if f.limit > 0 && f.up >= f.limit {
		return nil, errFull
	}
	h := &fakeHost{farm: f, id: name, image: image, made: time.Now()}
	f.hosts = append(f.hosts, h)
	f.up++
	f.most = max(f.most, f.up)
	return h, nil
}

func (h *fakeHost) name() string { return h.id }

func (h *fakeHost) boot(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(90 * time.Second):
		return nil
	}
}

func (h *fakeHost) test(ctx context.Context, name, log string) (outcome, string) {
	h.farm.mu.Lock()
	if h.busy || h.deleted {
		h.farm.t.Errorf("%s runs %s while busy (%t) or deleted (%t)", h.id, name, h.busy, h.deleted)
	}
	h.busy = true
	h.ran = append(h.ran, name)
	h.farm.mu.Unlock()
	how := passed
	if h.farm.run != nil {
		how = h.farm.run(ctx, h, name)
	} else {
		time.Sleep(time.Minute)
	}
	h.farm.mu.Lock()
	h.busy = false
	h.farm.mu.Unlock()
	if how == passed {
		return how, ""
	}
	return how, "because"
}

func (h *fakeHost) answers(context.Context) bool { return !h.dead }

func (h *fakeHost) destroy() {
	h.farm.mu.Lock()
	defer h.farm.mu.Unlock()
	if h.deleted {
		h.farm.t.Errorf("%s deleted twice", h.id)
	}
	h.deleted = true
	h.farm.up--
}

// tried is the hosts that ran a job, in order.
func (f *farm) tried(test, image string) []*fakeHost {
	var hosts []*fakeHost
	for _, h := range f.hosts {
		if h.image == image && slices.Contains(h.ran, test) {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

func testsNamed(n int) []test {
	var tests []test
	for i := range n {
		tests = append(tests, test{name: fmt.Sprintf("Test%d", i)})
	}
	return tests
}

// play runs tests on f and returns the run, what stopped it, whether it was
// green as a full run, and what it printed.
func play(t *testing.T, ctx context.Context, f *farm, tests []test, on []string, limit int) (r *run, stopped error, green bool, out string) {
	t.Helper()
	f.t = t
	var printed, results bytes.Buffer
	r = newRun(f, jobsFor(tests, on, map[string]float64{}), limit, t.TempDir(), &printed, &results)
	stopped = r.run(ctx)
	green = r.report(tests, true, time.Since(r.start))
	tries := 0
	for _, j := range r.jobs {
		tries += j.tries
	}
	if got := strings.Count(results.String(), "\n"); got != tries && stopped == nil {
		t.Errorf("%d results for %d tries", got, tries)
	}
	if stopped == nil {
		for _, h := range f.hosts {
			// Those still there when the last job ends go with the run's tag.
			if h.busy {
				t.Errorf("%s still runs a test", h.id)
			}
		}
	}
	return r, stopped, green, printed.String()
}

func TestRunRunsEachJobOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tests := testsNamed(60)
		tests = append(tests, test{name: "TestApt", family: "debian"}, test{name: "TestDnf", family: "rhel"})
		f := &farm{run: func(_ context.Context, _ *fakeHost, _ string) outcome {
			time.Sleep(time.Duration(rand.Intn(100)) * time.Second)
			return passed
		}}
		r, err, green, out := play(t, t.Context(), f, tests, images, 30)
		if err != nil || !green {
			t.Fatalf("err %v, green %t\n%s", err, green, out)
		}
		if want := 60*7 + 3 + 4; len(r.jobs) != want {
			t.Fatalf("%d jobs, want %d", len(r.jobs), want)
		}
		for _, j := range r.jobs {
			if hosts := f.tried(j.test, j.image); len(hosts) != 1 || j.tries != 1 || j.result != passed {
				t.Errorf("%s: %d hosts, %d tries, %s", j, len(hosts), j.tries, j.result)
			}
		}
		if f.most > 30 {
			t.Errorf("%d droplets at once", f.most)
		}
	})
}

func TestRunTakesDropletsByTheWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 10 tests of 20 seconds are 3 minutes and 20 seconds of work.
		f := &farm{}
		play(t, t.Context(), f, testsNamed(10), []string{"debian-13", "fedora-45"}, 88)
		if len(f.hosts) != 4 {
			t.Errorf("%d droplets, want 2 for each image", len(f.hosts))
		}
		f = &farm{}
		play(t, t.Context(), f, testsNamed(2), []string{"debian-13", "fedora-45"}, 1)
		if len(f.hosts) != 2 || f.most != 1 {
			t.Errorf("%d droplets, %d at once, want 2 and 1", len(f.hosts), f.most)
		}
	})
}

// reap takes a droplet that is staleAfter old for one whose run is dead, so a
// run that goes on for longer must not have one.
func TestRunGivesDropletsUpBeforeReapDoes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &farm{run: func(_ context.Context, h *fakeHost, _ string) outcome {
			time.Sleep(testLimit)
			if age := time.Since(h.made); age >= staleAfter {
				t.Errorf("a test ended on a droplet that was %s old", age)
			}
			return passed
		}}
		r, err, green, out := play(t, t.Context(), f, testsNamed(40), []string{"debian-13"}, 2)
		if err != nil || !green {
			t.Fatalf("err %v, green %t\n%s", err, green, out)
		}
		if took := time.Since(r.start); took < 2*staleAfter || f.most != 2 {
			t.Errorf("it took %s on %d droplets at once: too short to show anything", took, f.most)
		}
	})
}

func TestRunRetriesOnAFreshDroplet(t *testing.T) {
	for _, limit := range []int{1, 3, 88} {
		synctest.Test(t, func(t *testing.T) {
			tries := map[string]int{}
			var mu sync.Mutex
			f := &farm{run: func(_ context.Context, h *fakeHost, name string) outcome {
				time.Sleep(20 * time.Second)
				mu.Lock()
				defer mu.Unlock()
				tries[name]++
				if name == "Test3" || name == "Test4" && tries[name] == 1 {
					return failed
				}
				return passed
			}}
			r, err, green, out := play(t, t.Context(), f, testsNamed(30), []string{"debian-13"}, limit)
			if err != nil || green {
				t.Fatalf("err %v, green %t\n%s", err, green, out)
			}
			for _, j := range r.jobs {
				want, wantTries := passed, 1
				switch j.test {
				case "Test3":
					want, wantTries = failed, 2
				case "Test4":
					want, wantTries = flaky, 2
				}
				if j.result != want || j.tries != wantTries {
					t.Errorf("limit %d: %s: %s after %d tries, want %s after %d", limit, j, j.result, j.tries, want, wantTries)
				}
			}
			for _, name := range []string{"Test3", "Test4"} {
				hosts := f.tried(name, "debian-13")
				if len(hosts) != 2 {
					t.Fatalf("limit %d: %s ran on %d droplets", limit, name, len(hosts))
				}
				if last := hosts[0].ran[len(hosts[0].ran)-1]; last != name {
					t.Errorf("limit %d: the droplet on which %s failed then ran %s", limit, name, last)
				}
				if hosts[1].ran[0] != name {
					t.Errorf("limit %d: %s ran again on a droplet that had run %s", limit, name, hosts[1].ran[0])
				}
			}
			if !strings.Contains(out, "FAILED   Test3 debian-13: because") || !strings.Contains(out, "FLAKY    Test4 debian-13: because") ||
				!strings.Contains(out, "-run '^(Test3)$' -on debian-13") {
				t.Errorf("report:\n%s", out)
			}
		})
	}
}

func TestRunMovesTheTestsOfALostDroplet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var once sync.Once
		f := &farm{run: func(_ context.Context, h *fakeHost, name string) outcome {
			time.Sleep(20 * time.Second)
			if name == "Test7" {
				once.Do(func() { h.dead = true })
			}
			if h.dead {
				return failed
			}
			return passed
		}}
		r, err, green, out := play(t, t.Context(), f, testsNamed(20), []string{"debian-13"}, 88)
		if err != nil || !green {
			t.Fatalf("err %v, green %t\n%s", err, green, out)
		}
		for _, j := range r.jobs {
			if j.result != passed {
				t.Errorf("%s: %s", j, j.result)
			}
		}
		hosts := f.tried("Test7", "debian-13")
		if len(hosts) != 2 {
			t.Fatalf("Test7 ran on %d droplets", len(hosts))
		}
		for _, h := range hosts {
			if last := h.ran[len(h.ran)-1]; h.dead && last != "Test7" {
				t.Errorf("the lost droplet was given %s", last)
			}
		}
	})
}

// A test that cuts off its droplet each time is a failure, not bad luck.
func TestRunFailsATestThatLosesItsDroplets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &farm{run: func(_ context.Context, h *fakeHost, name string) outcome {
			if name == "Test1" {
				h.dead = true
				return failed
			}
			return passed
		}}
		r, err, green, out := play(t, t.Context(), f, testsNamed(3), []string{"debian-13"}, 88)
		if err != nil || green || r.jobs[1].result != failed || r.jobs[1].tries != 2 {
			t.Fatalf("err %v, green %t, %+v\n%s", err, green, r.jobs[1], out)
		}
	})
}

func TestRunGoesOnWhenTheAccountIsFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &farm{limit: 3}
		_, err, green, out := play(t, t.Context(), f, testsNamed(60), []string{"debian-13", "fedora-45"}, 88)
		if err != nil || !green || f.most != 3 {
			t.Fatalf("err %v, green %t, %d droplets at most\n%s", err, green, f.most, out)
		}
	})
	// It also waits when there is no room for a first one.
	synctest.Test(t, func(t *testing.T) {
		start, asked := time.Now(), 0
		f := &farm{refuse: func(int) error {
			if asked++; time.Since(start) < time.Hour {
				return errFull
			}
			return nil
		}}
		_, err, green, out := play(t, t.Context(), f, testsNamed(60), []string{"debian-13"}, 88)
		if err != nil || !green {
			t.Fatalf("err %v, green %t\n%s", err, green, out)
		}
		if asked > 200 {
			t.Errorf("asked for a droplet %d times", asked)
		}
	})
}

func TestRunOutlastsAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		f := &farm{refuse: func(int) error {
			if time.Since(start) < 3*time.Minute {
				return errors.New("503")
			}
			return nil
		}}
		if _, err, green, out := play(t, t.Context(), f, testsNamed(100), images, 88); err != nil || !green {
			t.Fatalf("err %v, green %t\n%s", err, green, out)
		}
	})
}

func TestRunStops(t *testing.T) {
	t.Run("when many tests fail", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := &farm{run: func(_ context.Context, _ *fakeHost, _ string) outcome {
				time.Sleep(20 * time.Second)
				return failed
			}}
			r, err, green, out := play(t, t.Context(), f, testsNamed(100), images, 88)
			if err == nil || !strings.Contains(err.Error(), "20 tests failed") || green {
				t.Fatalf("err %v, green %t\n%s", err, green, out)
			}
			// Each test takes two on each of 7 images.
			if len(f.hosts) > 88+20*14 {
				t.Errorf("it made %d droplets", len(f.hosts))
			}
			if !strings.Contains(out, "not run") || r.left == 0 {
				t.Errorf("report:\n%s", out)
			}
		})
	})
	t.Run("when no droplet can be made", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := &farm{refuse: func(int) error { return errors.New("no such image") }}
			_, err, green, _ := play(t, t.Context(), f, testsNamed(100), images, 88)
			if err == nil || !strings.Contains(err.Error(), "no such image") || green {
				t.Fatalf("err %v, green %t", err, green)
			}
		})
	})
	t.Run("at once when DigitalOcean refuses the droplet", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := &farm{refuse: func(int) error { return fmt.Errorf("%w: invalid image", errRefused) }}
			r, err, green, _ := play(t, t.Context(), f, testsNamed(100), images, 88)
			if !errors.Is(err, errRefused) || green || time.Since(r.start) > again {
				t.Fatalf("err %v after %s, green %t", err, time.Since(r.start), green)
			}
		})
	})
	t.Run("when it is interrupted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			f := &farm{run: func(ctx context.Context, _ *fakeHost, _ string) outcome {
				select {
				case <-ctx.Done():
					return failed
				case <-time.After(time.Minute):
					return passed
				}
			}}
			_, err, green, out := play(t, ctx, f, testsNamed(100), images, 20)
			if err == nil || green || strings.Contains(out, "FAIL") {
				t.Fatalf("err %v, green %t\n%s", err, green, out)
			}
		})
	})
}

// No droplet runs a test that needs a container with Docker in it.
func TestRunLeavesDockerTestsToContainers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tests := append(testsNamed(2), test{name: "TestDocker", docker: true})
		r, err, green, out := play(t, t.Context(), &farm{}, tests, images, 88)
		if err != nil || !green || len(r.jobs) != 2*len(images) || !strings.Contains(out, "CONTAINER TestDocker: ") {
			t.Fatalf("err %v, green %t, %d jobs\n%s", err, green, len(r.jobs), out)
		}
		if jobs := jobsFor(tests[2:], images, nil); len(jobs) != 0 {
			t.Errorf("%d jobs for the test alone", len(jobs))
		}
	})
}

func TestReportATestThatRanNowhere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &farm{run: func(_ context.Context, h *fakeHost, name string) outcome {
			if name == "Test1" || name == "Test2" && h.image == "debian-13" {
				return skipped
			}
			return passed
		}}
		tests := testsNamed(3)
		_, _, green, out := play(t, t.Context(), f, tests, []string{"debian-13", "fedora-45"}, 88)
		if !green || !strings.Contains(out, "CONTAINER Test1: no droplet runs it: because") {
			t.Fatalf("a test that can run in a container: green %t\n%s", green, out)
		}
		tests[1].droplet, tests[2].droplet = true, true
		r, _, green, out := play(t, t.Context(), f, tests, []string{"debian-13", "fedora-45"}, 88)
		if green || !strings.Contains(out, "NOWHERE  Test1: because") || strings.Contains(out, "NOWHERE  Test2") {
			t.Fatalf("a test that needs a droplet: green %t\n%s", green, out)
		}
		// A run of some tests need not cover them all.
		if !r.report(tests, false, 0) {
			t.Error("a run of some tests is red for a test that skipped itself")
		}
	})
}
