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
	"sync/atomic"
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
	// silent is set when the Mac does not answer, from macAfter on.
	macs       []string
	silent     bool
	silentDest string
	macAfter   time.Duration
	macWait    time.Duration // waiting for the lock before each test
	// found is set when the hosts were there before the run.
	found bool
	// run is what a test does on a host; nil passes in a minute.
	run func(ctx context.Context, h *fakeHost, test string) outcome

	start time.Time
	mu    sync.Mutex
	hosts []*fakeHost
	up    int
	most  int
}

type fakeHost struct {
	farm    *farm
	id      string
	pool    string
	made    time.Time
	ran     []string
	busy    int
	most    int
	found   bool
	dead    atomic.Bool
	deleted bool
}

func (f *farm) create(ctx context.Context, name, pool string) (host, error) {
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
	h := &fakeHost{farm: f, id: name, pool: pool, made: time.Now(), found: f.found}
	f.hosts = append(f.hosts, h)
	f.up++
	f.most = max(f.most, f.up)
	return h, nil
}

func (h *fakeHost) name() string { return h.id }

func (h *fakeHost) ours() bool { return !h.found }

func (h *fakeHost) boot(ctx context.Context) error {
	if h.pool == macImage && (h.farm.silent || h.id == h.farm.silentDest) {
		time.Sleep(200 * time.Millisecond)
		if h.farm.macAfter == 0 || time.Since(h.farm.start) < h.farm.macAfter {
			return errors.New("the Mac does not answer")
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(90 * time.Second):
		return nil
	}
}

func (h *fakeHost) slots() int { return slots(h.pool) }

func (h *fakeHost) test(ctx context.Context, j *job, log string) verdict {
	name := j.test
	h.farm.mu.Lock()
	if h.busy == h.slots() || h.deleted {
		h.farm.t.Errorf("%s runs %s while %d others run or deleted (%t)", h.id, name, h.busy, h.deleted)
	}
	h.busy++
	h.most = max(h.most, h.busy)
	start := time.Now()
	h.ran = append(h.ran, name)
	h.farm.mu.Unlock()
	var waited time.Duration
	if h.pool == macImage {
		waited = h.farm.macWait
		time.Sleep(waited)
	}
	how := passed
	if h.farm.run != nil {
		how = h.farm.run(ctx, h, name)
	} else {
		time.Sleep(time.Minute)
	}
	h.farm.mu.Lock()
	h.busy--
	h.farm.mu.Unlock()
	v := verdict{how: how, took: time.Since(start) - waited, waited: waited}
	if how != passed {
		v.why = "because"
	}
	return v
}

func (h *fakeHost) answers(context.Context) bool { return !h.dead.Load() }

func (h *fakeHost) destroy() {
	h.farm.mu.Lock()
	defer h.farm.mu.Unlock()
	if h.deleted {
		h.farm.t.Errorf("%s deleted twice", h.id)
	}
	h.deleted = true
	h.farm.up--
}

// tried is the hosts of a pool that ran a test, in order.
func (f *farm) tried(test, pool string) []*fakeHost {
	var hosts []*fakeHost
	for _, h := range f.hosts {
		if h.pool == pool && slices.Contains(h.ran, test) {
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
	f.t, f.start = t, time.Now()
	var printed, results bytes.Buffer
	if f.macs == nil {
		f.macs = []string{"mac-1"}
	}
	r = newRun(f, jobsFor(tests, on, test.runsOn, map[string]float64{}), limit, f.macs, t.TempDir(), &printed, &results)
	stopped = r.run(ctx)
	green = r.report(tests, true, nil, defaultBase, time.Since(r.start))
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
			if h.busy > 0 {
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
				!strings.Contains(out, "-run '^(Test3)$' -on 'debian-13'") {
				t.Errorf("report:\n%s", out)
			}
		})
	}
}

// There is one Mac: the tests run there one after the other, also those that ran
// after a failed one, and the second try of that.
func TestRunOnTheMac(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tries := map[string]int{}
		f := &farm{found: true, run: func(_ context.Context, h *fakeHost, name string) outcome {
			time.Sleep(4 * time.Minute)
			tries[name]++
			if name == "Test1" || name == "Test2" && tries[name] == 1 {
				return failed
			}
			return passed
		}}
		tests := testsNamed(9)
		for i := range tests {
			tests[i].mac = true
		}
		r, err, green, out := play(t, t.Context(), f, tests, []string{"mac"}, 88)
		if err != nil || green || !strings.Contains(out, "7 passed, 1 failed, 1 flaky") || !strings.Contains(out, " min, the Mac, 0 droplet-minutes, 0 builder-minutes, $0.00") {
			t.Fatalf("err %v, green %t\n%s", err, green, out)
		}
		if len(f.hosts) != 1 || tries["Test1"] != 2 || tries["Test2"] != 2 {
			t.Errorf("%d machines, tries %v", len(f.hosts), tries)
		}
		if _, ok := r.timings()["boot mac"]; ok {
			t.Error("the Mac does not boot for a run")
		}
	})
}

// Waiting for the Mac counts towards the run time, but an uncontested
// run tomorrow still needs just a minute for each test.
func TestFinishTimesWithMac(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &farm{macWait: 30 * time.Second}
		tests := []test{{name: "Test0", mac: true}, {name: "Test1", mac: true}}
		r, err, green, out := play(t, t.Context(), f, tests, []string{"mac", "debian-13"}, 2)
		if err != nil || !green || !strings.Contains(out, "Linux finished in 3:32, Mac in 4:32 (including 1:00 waiting for the Mac)") {
			t.Fatalf("err %v, green %t\n%s", err, green, out)
		}
		if seconds := r.timings()["Test0 mac"]; seconds != 60 {
			t.Errorf("got %.0fs per test, want 60s", seconds)
		}
	})
}

// A Mac that does not answer costs its own tests, and no other. One that comes back
// soon costs none.
func TestRunWithoutTheMac(t *testing.T) {
	for back, want := range map[time.Duration]string{0: "6 passed, 3 failed", 3 * time.Minute: "9 passed, 0 failed"} {
		synctest.Test(t, func(t *testing.T) {
			f := &farm{silent: true, macAfter: back, run: func(context.Context, *fakeHost, string) outcome {
				time.Sleep(4 * time.Minute)
				return passed
			}}
			tests := testsNamed(6)
			for i := range 3 {
				tests = append(tests, test{name: fmt.Sprintf("TestMac%d", i), family: "macos", mac: true})
			}
			_, err, green, out := play(t, t.Context(), f, tests, []string{"debian-13", "mac"}, 88)
			if err != nil || green != (back != 0) || !strings.Contains(out, want) {
				t.Fatalf("back after %s: err %v, green %t\n%s", back, err, green, out)
			}
			if tried := strings.Count(out, "does not answer\n"); back == 0 && tried != errorLimit+3 { // and the three tests
				t.Errorf("%d times:\n%s", tried, out)
			}
			t.Log(out)
		})
	}
}

// The rest of the queue does not wait until a test has failed twice.
func TestRunGoesOnWhileATestRunsAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &farm{run: func(_ context.Context, _ *fakeHost, name string) outcome {
			time.Sleep(20 * time.Second)
			if name == "Test0" || name == "Test1" || name == "Test2" {
				return failed
			}
			return passed
		}}
		r, err, green, out := play(t, t.Context(), f, testsNamed(6), []string{"debian-13"}, 88)
		if err != nil || green || !strings.Contains(out, "3 passed, 3 failed, 0 flaky") {
			t.Fatalf("err %v, green %t\n%s", err, green, out)
		}
		// Each failure takes a droplet from the queue, 92 seconds to replace,
		// and the last second try takes one more.
		if took, most := time.Since(r.start), 5*92*time.Second+6*20*time.Second; took > most {
			t.Errorf("it took %s, more than %s\n%s", took, most, out)
		}
	})
}

func TestRunMovesTheTestsOfALostDroplet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var once sync.Once
		f := &farm{run: func(_ context.Context, h *fakeHost, name string) outcome {
			time.Sleep(20 * time.Second)
			if name == "Test7" {
				once.Do(func() { h.dead.Store(true) })
			}
			if h.dead.Load() {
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
			if last := h.ran[len(h.ran)-1]; h.dead.Load() && last != "Test7" {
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
				h.dead.Store(true)
				return failed
			}
			return passed
		}}
		r, err, green, out := play(t, t.Context(), f, testsNamed(3), []string{"debian-13"}, 88)
		if err != nil || green || r.jobs[1].result != lost || r.jobs[1].tries != 2 {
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

// A builder runs a test in each of its slots, of any image, and goes on after a
// failure: the container goes, not the builder.
func TestRunFillsTheSlotsOfBuilders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tries := map[string]int{}
		var mu sync.Mutex
		f := &farm{run: func(_ context.Context, _ *fakeHost, name string) outcome {
			time.Sleep(time.Minute)
			mu.Lock()
			defer mu.Unlock()
			if tries[name]++; name == "Test1" || name == "Test2" && tries[name] == 1 {
				return failed
			}
			return passed
		}}
		// 480 tests of 20 seconds are 10 minutes of a builder's work.
		r, err, green, out := play(t, t.Context(), f, testsNamed(480), []string{"debian:13"}, 88)
		if err != nil || green {
			t.Fatalf("err %v, green %t\n%s", err, green, out)
		}
		if len(f.hosts) != 1 || f.hosts[0].most != builderCPUs {
			t.Fatalf("%d builders, the first with %d tests at once", len(f.hosts), f.hosts[0].most)
		}
		for i, want := range []outcome{passed, failed, flaky} {
			if r.jobs[i].result != want {
				t.Errorf("%s: %s, want %s", r.jobs[i], r.jobs[i].result, want)
			}
		}
		if took := time.Since(r.start); took > 33*time.Minute {
			t.Errorf("it took %s", took)
		}
	})
}

func TestRunMovesTheTestsOfALostBuilder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &farm{run: func(_ context.Context, h *fakeHost, name string) outcome {
			time.Sleep(20 * time.Second)
			if name == "Test30" && h.id == "containers-1" {
				h.dead.Store(true)
			}
			if h.dead.Load() {
				return failed
			}
			return passed
		}}
		r, err, green, out := play(t, t.Context(), f, testsNamed(100), []string{"debian:13"}, 88)
		if err != nil || !green {
			t.Fatalf("err %v, green %t, %d jobs\n%s", err, green, len(r.jobs), out)
		}
		if len(f.hosts) != 2 {
			t.Errorf("%d builders, want one for the lost one", len(f.hosts))
		}
	})
}

// The way to a builder can break while the builder goes on. It loses each of the
// tests under way once, and takes no other: whether it still answers says little.
func TestRunGivesUpABuilderThatLosesTests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		f := &farm{run: func(_ context.Context, h *fakeHost, name string) outcome {
			// The slots do not all find out at once.
			h.farm.mu.Lock()
			ran := len(h.ran)
			h.farm.mu.Unlock()
			time.Sleep(time.Duration(20+ran) * time.Second)
			if h.id == "containers-1" && time.Since(start) > 3*time.Minute {
				return lost
			}
			return passed
		}}
		r, err, green, out := play(t, t.Context(), f, testsNamed(200), []string{"debian:13"}, 88)
		if err != nil || !green {
			t.Fatalf("err %v, green %t\n%s", err, green, out)
		}
		gone := 0
		for _, j := range r.jobs {
			gone += j.lost
			if j.lost > 1 {
				t.Errorf("%s was lost %d times", j, j.lost)
			}
		}
		if gone == 0 || gone > builderCPUs || len(f.hosts) != 2 {
			t.Errorf("%d tests were lost, on %d builders", gone, len(f.hosts))
		}
	})
	// A run ends also when every builder answers and loses every test.
	synctest.Test(t, func(t *testing.T) {
		f := &farm{run: func(context.Context, *fakeHost, string) outcome {
			time.Sleep(time.Second)
			return lost
		}}
		r, err, green, out := play(t, t.Context(), f, testsNamed(100), []string{"debian:13"}, 88)
		if err == nil || green {
			t.Fatalf("err %v, green %t\n%s", err, green, out)
		}
		for _, j := range r.jobs {
			if j.tries > loseLimit {
				t.Errorf("%s: %d tries", j, j.tries)
			}
		}
	})
}

// The next run may have to make its builder, which takes longer than finding one.
func TestRunLearnsHowLongAMachineTakes(t *testing.T) {
	for _, found := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			r, _, _, _ := play(t, t.Context(), &farm{found: found}, testsNamed(1), []string{"debian:13"}, 1)
			if took, learned := r.timings()["boot containers"]; learned == found || learned && took != 92 {
				t.Errorf("found %t: learned %t, %.0f s", found, learned, took)
			}
		})
	}
}

// Each test goes where it can run, and a full run is red for one that cannot.
func TestRunGivesEachTestItsKindOfHost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tests := []test{{name: "TestAny"}, {name: "TestReal", droplet: true}, {name: "TestDocker", docker: true}, {name: "TestApt", family: "debian"}}
		f := &farm{}
		r, err, green, out := play(t, t.Context(), f, tests, []string{"debian-13", "fedora-45", "ubuntu:24.04", "fedora:45"}, 88)
		if err != nil || !green {
			t.Fatalf("err %v, green %t\n%s", err, green, out)
		}
		var got []string
		for _, j := range r.jobs {
			got = append(got, strings.TrimPrefix(j.String(), "Test"))
		}
		if got, want := strings.Join(got, ", "), "Any debian-13, Any fedora-45, Any ubuntu:24.04, Any fedora:45, Real debian-13, Real fedora-45, "+
			"Docker ubuntu:24.04, Docker fedora:45, Apt debian-13, Apt ubuntu:24.04"; got != want {
			t.Errorf("jobs %s\nwant %s", got, want)
		}
		for _, h := range f.hosts {
			if slices.Contains(h.ran, "TestReal") && h.pool == containers || slices.Contains(h.ran, "TestDocker") && h.pool != containers {
				t.Errorf("%s ran %q", h.id, h.ran)
			}
		}
		_, _, green, out = play(t, t.Context(), &farm{}, tests, images, 88)
		if green || !strings.Contains(out, "NOWHERE  TestDocker: none of the images can run it") {
			t.Errorf("without containers: green %t\n%s", green, out)
		}
	})
}

func TestReportATestThatRanNowhere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &farm{run: func(_ context.Context, h *fakeHost, name string) outcome {
			if name == "Test1" || name == "Test2" && h.pool == "debian-13" {
				return skipped
			}
			return passed
		}}
		tests := testsNamed(3)
		r, _, green, out := play(t, t.Context(), f, tests, []string{"debian-13", "fedora-45"}, 88)
		if green || !strings.Contains(out, "NOWHERE  Test1: because") || strings.Contains(out, "NOWHERE  Test2") {
			t.Fatalf("green %t\n%s", green, out)
		}
		// A run of some tests need not cover them all.
		if !r.report(tests, false, nil, defaultBase, 0) {
			t.Error("a run of some tests is red for a test that skipped itself")
		}
		// A test that skips itself now and did not before is listed.
		var again bytes.Buffer
		r.out = &again
		last := &fullRun{Results: map[string]result{"Test1 debian-13": {Outcome: skipped}, "Test1 fedora-45": {Outcome: skipped}, "Test2 debian-13": {Outcome: passed}}}
		r.report(tests, true, last, defaultBase, 0)
		if out := again.String(); !strings.Contains(out, "SKIPPED  Test2 debian-13 (passed in the last full run): because") ||
			strings.Contains(out, "SKIPPED  Test1") || !strings.Contains(out, "3 skipped (1 that ran in the last full run)") {
			t.Errorf("against the last full run:\n%s", out)
		}
	})
}

// The three SSH destinations share the jobs of a single image. Each gets a
// test at a time and counts against the same limit as a droplet.
func TestRunOnSeveralMacs(t *testing.T) {
	for _, limit := range []int{1, 2, 3, 88} {
		synctest.Test(t, func(t *testing.T) {
			f := &farm{macs: []string{"mini", "vm1", "vm2"}, found: true}
			tests := testsNamed(12)
			for i := range tests {
				tests[i].mac = true
			}
			r, err, green, out := play(t, t.Context(), f, tests, []string{macImage}, limit)
			n := min(limit, 3)
			if err != nil || !green || f.most != n || len(f.hosts) != n || len(r.jobs) != len(tests) {
				t.Fatalf("limit %d, %d at once, %v\n%s", limit, f.most, err, out)
			}
			seen := map[string]bool{}
			for _, h := range f.hosts {
				if !slices.Contains(f.macs, h.id) || seen[h.id] || h.most != 1 || len(h.ran) != len(tests)/n {
					t.Errorf("limit %d, %s ran %q", limit, h.id, h.ran)
				}
				seen[h.id] = true
			}
			for _, j := range r.jobs {
				if j.tries != 1 || j.image != macImage || !seen[j.host] {
					t.Errorf("job %+v", j)
				}
			}
		})
	}
}

func TestSilentMacLeavesTheQueueToTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &farm{macs: []string{"down", "up"}, silentDest: "down", found: true}
		tests := testsNamed(20)
		for i := range tests {
			tests[i].mac = true
		}
		r, err, green, out := play(t, t.Context(), f, tests, []string{macImage}, 3)
		if err != nil || !green || !strings.Contains(out, "2 Macs") || len(f.hosts) != errorLimit+1 {
			t.Fatalf("err %v, %d attempts\n%s", err, len(f.hosts), out)
		}
		for _, j := range r.jobs {
			if j.host != "up" || j.tries != 1 {
				t.Errorf("job %+v", j)
			}
		}
	})
}
