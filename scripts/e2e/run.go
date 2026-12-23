package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// outcome is how a try of a job ended, or the job itself.
type outcome string

const (
	passed  outcome = "passed"
	failed  outcome = "failed"
	skipped outcome = "skipped"
	// flaky is a job that failed, and then passed on a fresh droplet.
	flaky outcome = "flaky"
	// lost is a try that says nothing: its droplet stopped answering.
	lost outcome = "lost"
)

const (
	// failLimit is how many tests may fail before the run stops: each costs
	// a droplet, and so many have one cause.
	failLimit = 20
	// loseLimit is how many droplets a job may lose. One can always go away; a
	// test that loses them all cuts them off itself.
	loseLimit = 2
	// errorLimit is how many times in a row droplets may fail to come up.
	errorLimit = 10
	// again is how long to wait before asking for a droplet after a refusal.
	again = 30 * time.Second
	// useFor is how old a droplet may be when it takes another job. The job may
	// take testLimit, and reap must not find the droplet at staleAfter.
	useFor = staleAfter - 2*testLimit
)

// machines makes the hosts of a run.
type machines interface {
	create(ctx context.Context, name, image string) (host, error)
}

// host is a machine that runs one test at a time.
type host interface {
	name() string
	boot(ctx context.Context) error
	test(ctx context.Context, name, log string) (outcome, string)
	answers(ctx context.Context) bool
	destroy()
}

// run gives jobs to droplets until none is left. Each image has a queue, and
// its droplets take the longest job from it when they are free.
type run struct {
	machines machines
	limit    int
	out      io.Writer // what it prints
	results  io.Writer // a line of JSON for each try
	dir      string    // for the tests' output
	start    time.Time
	jobs     []*job
	wg       sync.WaitGroup
	// wake says that something changed that can call for a droplet.
	wake chan struct{}

	mu sync.Mutex
	// queue holds the jobs of an image that any droplet can take. retries are
	// those that failed: they need a droplet that no test has used.
	queue, retries map[string][]*job
	// alive counts an image's droplets, those being made too; fresh the ones
	// that have not run a test yet.
	alive, fresh map[string]int
	total        int
	asked, made  int // droplets so far
	making       int // droplets asked for and not yet there
	left         int // jobs without a result
	failing      map[string]int
	// refused is set while the last droplet asked for could not be made, until
	// when to wait.
	refused  bool
	waitTill time.Time
	toldFull time.Time
	errors   int
	err      error // why the run stops early
	boots    map[string]time.Duration
	lived    time.Duration
	cost     float64
}

func newRun(m machines, jobs []*job, limit int, dir string, out, results io.Writer) *run {
	r := &run{
		machines: m, limit: limit, dir: dir, out: out, results: results, jobs: jobs, left: len(jobs), start: time.Now(), wake: make(chan struct{}, 1),
		queue: map[string][]*job{}, retries: map[string][]*job{}, alive: map[string]int{}, fresh: map[string]int{},
		failing: map[string]int{}, boots: map[string]time.Duration{},
	}
	for _, j := range byLength(jobs) {
		r.queue[j.image] = append(r.queue[j.image], j)
	}
	return r
}

// run runs every job. It returns why it stopped, when it did before the end.
func (r *run) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	told := time.Now()
	for {
		r.mu.Lock()
		r.fill(ctx)
		left, stop := r.left, r.err
		if time.Since(told) >= 2*time.Minute {
			told = time.Now()
			r.say("%d of %d jobs done, %d droplets", len(r.jobs)-left, len(r.jobs), r.total)
		}
		r.mu.Unlock()
		if left == 0 || stop != nil {
			cancel()
			r.wg.Wait()
			return stop
		}
		select {
		case <-ctx.Done():
			r.wg.Wait()
			return errors.New("interrupted")
		case <-r.wake:
		case <-tick.C:
		}
	}
}

// changed wakes run.
func (r *run) changed() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// say prints a line with the time since the start.
func (r *run) say(format string, args ...any) {
	fmt.Fprintf(r.out, "%5s  %s\n", clock(time.Since(r.start)), fmt.Sprintf(format, args...))
}

func clock(d time.Duration) string {
	return fmt.Sprintf("%d:%02d", int(d.Minutes()), int(d.Seconds())%60)
}

// fill asks for the droplets that the work left is worth.
func (r *run) fill(ctx context.Context) {
	for r.total < r.limit && r.err == nil {
		// While the account refuses, one at a time.
		if r.refused && (r.making > 0 || time.Now().Before(r.waitTill)) {
			return
		}
		image, ok := r.wants()
		if !ok {
			return
		}
		r.total++
		r.asked++
		r.making++
		r.alive[image]++
		r.fresh[image]++
		name := fmt.Sprintf("%s-%d", image, r.asked)
		r.wg.Go(func() { r.serve(ctx, name, image) })
	}
}

// wants is the image to make a droplet for.
func (r *run) wants() (string, bool) {
	work := map[string]time.Duration{}
	for image, jobs := range r.queue {
		// First what failed: its droplet has just made room.
		if r.fresh[image] < len(r.retries[image]) {
			return image, true
		}
		for _, j := range jobs {
			work[image] += j.takes
		}
	}
	return neediest(work, r.alive)
}

// serve makes a droplet, runs jobs on it while it can, and deletes it.
func (r *run) serve(ctx context.Context, name, image string) {
	start := time.Now()
	h, err := r.machines.create(ctx, name, image)
	r.mu.Lock()
	r.making--
	r.refused = err != nil && ctx.Err() == nil
	if errors.Is(err, errRefused) && r.err == nil {
		r.err = err // asking again would not help
	}
	// Those asked for at the same time have the same trouble: it counts once.
	if r.refused && r.err == nil && time.Now().After(r.waitTill) {
		r.waitTill = time.Now().Add(again)
		if !errors.Is(err, errFull) {
			r.trouble(err)
		} else if time.Since(r.toldFull) >= 5*time.Minute {
			r.toldFull = time.Now()
			r.say("%v: going on with fewer droplets, and asking again", err)
		}
	}
	r.mu.Unlock()
	if err == nil {
		err = h.boot(ctx)
		r.mu.Lock()
		if err == nil {
			r.boots[image], r.errors = time.Since(start), 0
		} else if ctx.Err() == nil {
			r.trouble(err)
		}
		r.mu.Unlock()
	}
	for j := r.next(image, true, err == nil); j != nil; {
		fit := r.try(ctx, h, j)
		j = r.next(image, false, fit && time.Since(start) < useFor)
	}
	// The end of the run deletes what is left, all at once.
	if h != nil && ctx.Err() == nil {
		h.destroy()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total--
	r.alive[image]--
	if h != nil {
		r.made++
		r.lived += time.Since(start)
		r.cost += price(time.Since(start))
	}
	r.changed()
}

// trouble counts a droplet that did not come up.
func (r *run) trouble(err error) {
	r.say("%v", err)
	if r.errors++; r.errors >= errorLimit && r.err == nil {
		r.err = fmt.Errorf("no droplet came up in %d tries; the last: %w", r.errors, err)
	}
}

// next takes a job for a droplet of image, if the droplet is fit for one. fresh
// is set the first time a droplet asks.
func (r *run) next(image string, fresh, fit bool) *job {
	r.mu.Lock()
	defer r.mu.Unlock()
	from := r.queue
	if fresh {
		r.fresh[image]--
		if len(r.retries[image]) > 0 {
			from = r.retries
		}
	}
	if !fit || len(from[image]) == 0 || r.err != nil {
		return nil
	}
	j := from[image][0]
	from[image] = from[image][1:]
	return j
}

// try runs a job on a droplet once, and reports whether the droplet can take
// another.
func (r *run) try(ctx context.Context, h host, j *job) bool {
	r.mu.Lock()
	j.tries++
	log := filepath.Join(r.dir, j.image, fmt.Sprintf("%s.%d.log", j.test, j.tries))
	r.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(log), 0o755); err != nil {
		r.stop(err)
		return false
	}
	start := time.Now()
	how, why := h.test(ctx, j.test, log)
	took := time.Since(start)
	if ctx.Err() != nil {
		return false // the run ended, not the test
	}
	if how == failed && !h.answers(ctx) {
		if ctx.Err() != nil {
			return false
		}
		how, why = lost, "its droplet stopped answering"
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.changed()
	json.NewEncoder(r.results).Encode(struct {
		Test    string  `json:"test"`
		Image   string  `json:"image"`
		Try     int     `json:"try"`
		Outcome outcome `json:"outcome"`
		Reason  string  `json:"reason,omitempty"`
		Seconds float64 `json:"seconds"`
		Host    string  `json:"host"`
	}{j.test, j.image, j.tries, how, why, took.Seconds(), h.name()})

	retry := j.reason != ""
	if !retry {
		j.seconds, j.log, j.host = took.Seconds(), log, h.name()
	}
	switch how {
	case passed, skipped:
		if !retry {
			j.reason = why
			r.end(j, how)
			return true
		}
		r.say("flaky  %s: it passed on a fresh droplet", j)
		r.recovered(j)
		r.end(j, flaky)
		return true
	case lost:
		j.lost++
		r.say("lost   %s: %s stopped answering", j, h.name())
		if j.lost < loseLimit {
			if retry {
				r.retries[j.image] = append(r.retries[j.image], j)
			} else {
				r.queue[j.image] = slices.Insert(r.queue[j.image], 0, j)
			}
			return false
		}
		if !retry {
			j.reason = fmt.Sprintf("%d droplets stopped answering while it ran", j.lost)
			r.failing[j.test]++
		}
		r.end(j, failed)
	case failed:
		if retry {
			r.say("FAIL   %s: again on a fresh droplet", j)
			r.end(j, failed)
			return false
		}
		j.reason = why
		r.say("fail   %s (%.0f s): %s\n       %s", j, took.Seconds(), short(why), log)
		r.retries[j.image] = append(r.retries[j.image], j)
		r.failing[j.test]++
	}
	if len(r.failing) >= failLimit && r.err == nil {
		r.err = fmt.Errorf("stopped: %d tests failed", len(r.failing))
	}
	return false
}

func (r *run) stop(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
	r.changed()
}

func (r *run) end(j *job, how outcome) {
	j.result = how
	r.left--
}

// recovered takes a job off those that fail.
func (r *run) recovered(j *job) {
	if r.failing[j.test]--; r.failing[j.test] == 0 {
		delete(r.failing, j.test)
	}
}

// short is a reason without the end of a long one.
func short(why string) string {
	if len(why) > 300 {
		why = why[:300] + "..."
	}
	return why
}

// timings are what the run learned for the next.
func (r *run) timings() map[string]float64 {
	timings := map[string]float64{}
	for _, j := range r.jobs {
		if j.result == passed || j.result == skipped {
			timings[j.String()] = j.seconds
		}
	}
	for image, took := range r.boots {
		timings["boot "+image] = took.Seconds()
	}
	return timings
}

// report prints how the run ended, and reports whether it is green. tests are
// those that were chosen; full is set when they are all there are, on all the
// images: then each must have run or be left to containers, and a flaky one is
// only listed.
func (r *run) report(tests []test, full bool, took time.Duration) bool {
	count := map[outcome]int{}
	images := map[string][]string{} // of each failed test
	var failedTests []string
	ran, why := map[string]bool{}, map[string]string{}
	line := func(label string, j *job) {
		fmt.Fprintf(r.out, "%-8s %s: %s\n         %s\n         on %s\n", label, j, short(j.reason), j.log, j.host)
	}
	fmt.Fprintln(r.out)
	for _, how := range []outcome{flaky, failed} {
		for _, j := range r.jobs {
			// A failure stands also when the run stopped before the second try.
			if j.result == "" && j.reason != "" && how == failed {
				j.result = failed
			}
			if j.result == how {
				line(strings.ToUpper(string(how)), j)
			}
		}
	}
	for _, j := range r.jobs {
		count[j.result]++
		switch j.result {
		case passed, failed, flaky:
			ran[j.test] = true
		case skipped:
			why[j.test] = short(j.reason)
		}
		if j.result == failed {
			if images[j.test] == nil {
				failedTests = append(failedTests, j.test)
			}
			images[j.test] = append(images[j.test], j.image)
		}
	}
	// A test that every droplet skipped, and that needs a droplet, is run by
	// nothing. Others can still run in a container.
	nowhere, inContainers := 0, 0
	for _, t := range tests {
		reason, skippedAll := why[t.name]
		if t.docker {
			reason, skippedAll = "it needs a container with Docker", true
		}
		switch {
		case ran[t.name]:
		case skippedAll && !t.droplet:
			inContainers++
			fmt.Fprintf(r.out, "CONTAINER %s: no droplet runs it: %s\n", t.name, reason)
		default:
			nowhere++
			if count[""] == 0 { // else there is no end to them
				fmt.Fprintf(r.out, "NOWHERE  %s: %s\n", t.name, cmp.Or(reason, "it has no image to run on"))
			}
		}
	}
	fmt.Fprintf(r.out, "%d jobs: %d passed, %d failed, %d flaky, %d skipped, %d not run\n",
		len(r.jobs), count[passed], count[failed], count[flaky], count[skipped], count[""])
	fmt.Fprintf(r.out, "%d tests: %d ran nowhere, %d run only in containers\n", len(tests), nowhere, inContainers)
	fmt.Fprintf(r.out, "%s min, %d droplets, %.0f droplet-minutes, $%.2f\n", clock(took), r.made, r.lived.Minutes(), r.cost)
	if len(failedTests) > 0 {
		var on []string
		for _, name := range failedTests {
			for _, image := range images[name] {
				if !slices.Contains(on, image) {
					on = append(on, image)
				}
			}
		}
		fmt.Fprintf(r.out, "the failed ones again: go run ./scripts/e2e -run '^(%s)$' -on %s\n", strings.Join(failedTests, "|"), strings.Join(on, ","))
	}
	return count[failed] == 0 && count[""] == 0 && (full && nowhere == 0 || !full && count[flaky] == 0)
}
