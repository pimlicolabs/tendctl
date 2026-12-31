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
	// flaky is a job that failed, and then passed on a fresh host, or on the Mac.
	flaky outcome = "flaky"
	// lost is a try that says nothing: its machine went away, or the way to it.
	// A job is lost when that leaves it without a result, or with one failure and
	// no second try to confirm it. It counts as failed, but nobody knows whose
	// failure it is.
	lost outcome = "lost"
)

// verdict is how a try ended, and why.
type verdict struct {
	how outcome
	why string
	// took leaves out the time that the try waited for a slot, waited.
	took, waited time.Duration
}

const (
	// failLimit is how many tests may fail before the run stops: each costs
	// a droplet, and so many have one cause.
	failLimit = 20
	// loseLimit is how many machines a job may lose. One can always go away; a
	// test that loses them all cuts them off itself.
	loseLimit = 2
	// errorLimit is how many times in a row machines may fail to come up.
	errorLimit = 10
	// again is how long to wait before asking for a machine after a refusal.
	again = 30 * time.Second
	// useFor is how old a droplet may be when it takes another job. The job may
	// take testLimit, and reap must not find the droplet at staleAfter. A
	// builder has no such age: reap sees that a run uses it.
	useFor = staleAfter - 2*testLimit
)

// machines makes the hosts of a run, or finds them, by their pool.
type machines interface {
	create(ctx context.Context, name, pool string) (host, error)
}

// host is a machine that runs as many tests at a time as it has slots, once it
// has booted: a droplet, which the tests share, a builder, on which each has a
// container of its own, or the Mac.
type host interface {
	name() string
	// ours says that the run made it, and did not find it.
	ours() bool
	boot(ctx context.Context) error
	slots() int
	test(ctx context.Context, j *job, log string) verdict
	answers(ctx context.Context) bool
	// destroy ends the run's use of it.
	destroy()
}

// run gives jobs to machines until none is left. Each pool has a queue, and its
// machines take the longest job from it when they have a free slot.
type run struct {
	machines machines
	limit    int
	out      io.Writer // what it prints
	results  io.Writer // a line of JSON for each try
	dir      string    // for the tests' output
	start    time.Time
	jobs     []*job
	wg       sync.WaitGroup
	// wake says that something changed that can call for a machine.
	wake chan struct{}

	mu sync.Mutex
	// queue holds the jobs of a pool that any of its machines can take. retries
	// are those that failed on a droplet: they need one that no test has used.
	queue, retries map[string][]*job
	// alive counts a pool's machines, those being made too; fresh the ones
	// that have not run a test yet.
	alive, fresh map[string]int
	// retrying counts those that run a job again. Most are of no use after it.
	retrying map[string]int
	total    int
	asked    int            // machines so far
	made     map[string]int // machines that there were, by pool
	making   int            // machines asked for and not yet there
	left     int            // jobs without a result
	failing  map[string]int
	// losing has the machines that lost a test. They get no other: their other
	// slots may not know yet that something is wrong.
	losing map[host]bool
	// refused is set while the last machine asked for could not be made, until
	// when to wait.
	refused  bool
	waitTill time.Time
	toldFull time.Time
	errors   int
	err      error // why the run stops early
	macs     []macSlot
	boots    map[string]time.Duration
	lived    map[string]time.Duration // by pool
	cost     float64
	// Finish times include waiting for the Mac, unlike the per-test
	// timings that inform the next run.
	linuxEnd, macEnd, macWait time.Duration
}

func newRun(m machines, jobs []*job, limit int, dests []string, dir string, out, results io.Writer) *run {
	r := &run{
		machines: m, limit: limit, dir: dir, out: out, results: results, jobs: jobs, left: len(jobs), start: time.Now(), wake: make(chan struct{}, 1),
		queue: map[string][]*job{}, retries: map[string][]*job{}, alive: map[string]int{}, fresh: map[string]int{}, retrying: map[string]int{},
		failing: map[string]int{}, losing: map[host]bool{}, made: map[string]int{}, boots: map[string]time.Duration{}, lived: map[string]time.Duration{},
	}
	for _, dest := range dests {
		r.macs = append(r.macs, macSlot{dest: dest})
	}
	for _, j := range byLength(jobs) {
		r.queue[j.pool] = append(r.queue[j.pool], j)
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
			r.say("%d of %d jobs done, %s", len(r.jobs)-left, len(r.jobs), machineCount(r.alive))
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

// fill asks for the machines that the work left is worth.
func (r *run) fill(ctx context.Context) {
	for r.total < r.limit && r.err == nil {
		// While the account refuses, one at a time.
		if r.refused && (r.making > 0 || time.Now().Before(r.waitTill)) {
			return
		}
		m := r.freeMac()
		pool, ok := r.wants(m != nil)
		if !ok {
			return
		}
		r.total++
		r.asked++
		r.making++
		r.alive[pool]++
		r.fresh[pool]++
		name := fmt.Sprintf("%s-%d", pool, r.asked)
		if pool == macImage {
			name = m.dest
			m.busy = true
			if !m.used {
				r.made[pool]++
				m.used = true
			}
		} else {
			m = nil
		}
		r.wg.Go(func() { r.serve(ctx, name, pool, m) })
	}
}

// wants is the pool to make a machine for.
func (r *run) wants(freeMac bool) (string, bool) {
	work, have := map[string]time.Duration{}, map[string]int{}
	for pool, jobs := range r.queue {
		if pool == macImage && (!freeMac || r.fresh[pool] >= len(jobs)) {
			continue
		}
		// First what failed: its droplet has just made room.
		if r.fresh[pool] < len(r.retries[pool]) {
			return pool, true
		}
		for _, j := range jobs {
			work[pool] += j.share()
		}
		// The queue does not wait for the second tries.
		have[pool] = r.alive[pool] - r.retrying[pool] - len(r.retries[pool])
	}
	return neediest(work, have, len(r.macs))
}

// serve makes a machine, runs jobs on it while it can, and gives it up.
func (r *run) serve(ctx context.Context, name, pool string, m *macSlot) {
	start := time.Now()
	h, err := r.machines.create(ctx, name, pool)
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
			r.say("%v: going on with fewer machines, and asking again", err)
		}
	}
	r.mu.Unlock()
	if err == nil {
		err = h.boot(ctx)
		r.mu.Lock()
		switch {
		case err == nil && pool == macImage:
			m.errors = 0
		case err == nil:
			r.errors = 0
			if h.ours() {
				r.boots[pool] = max(r.boots[pool], time.Since(start))
			}
		case ctx.Err() != nil:
		case pool == macImage:
			r.macSilent(m, err)
		default:
			r.trouble(err)
		}
		r.mu.Unlock()
	}
	work := func(fresh bool) {
		for j := r.next(h, pool, fresh, err == nil); j != nil; {
			fit := r.try(ctx, h, j)
			j = r.next(h, pool, false, fit && (renews(pool) || time.Since(start) < useFor))
		}
	}
	var slots sync.WaitGroup
	if err == nil {
		for range h.slots() - 1 {
			slots.Go(func() { work(false) })
		}
	}
	work(true)
	slots.Wait()
	// The end of the run deletes what is left, all at once.
	if h != nil && ctx.Err() == nil {
		h.destroy()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total--
	r.alive[pool]--
	if m != nil {
		m.busy = false
	} else if h != nil {
		r.made[pool]++
		r.lived[pool] += time.Since(start)
		r.cost += price(pool, time.Since(start))
	}
	r.changed()
}

// trouble counts a machine that did not come up.
func (r *run) trouble(err error) {
	r.say("%v", err)
	if r.errors++; r.errors >= errorLimit && r.err == nil {
		r.err = fmt.Errorf("no machine came up in %d tries; the last: %w", r.errors, err)
	}
}

// macSilent backs off only the Mac that did not answer. Give up on the
// remaining jobs once all of the Macs have stopped answering.
func (r *run) macSilent(m *macSlot, err error) {
	r.say("%v", err)
	m.retry = time.Now().Add(again)
	m.errors++
	for _, other := range r.macs {
		if other.errors < errorLimit {
			return
		}
	}
	for _, j := range r.queue[macImage] {
		j.reason = cmp.Or(j.reason, err.Error())
		r.end(j, lost)
	}
	r.queue[macImage] = nil
}

// next takes a job for a machine of a pool, if the machine is fit for one.
// fresh is set the first time a machine asks.
func (r *run) next(h host, pool string, fresh, fit bool) *job {
	r.mu.Lock()
	defer r.mu.Unlock()
	from := r.queue
	if fresh {
		r.fresh[pool]--
		if len(r.retries[pool]) > 0 {
			from = r.retries
		}
	}
	if !fit || r.losing[h] || len(from[pool]) == 0 || r.err != nil {
		return nil
	}
	j := from[pool][0]
	from[pool] = from[pool][1:]
	if !renews(pool) && j.reason != "" {
		r.retrying[pool]++
	}
	return j
}

// again puts a job back, for a host that no test has used.
func (r *run) again(j *job) {
	if j.reason != "" && !renews(j.pool) {
		r.retries[j.pool] = append(r.retries[j.pool], j)
	} else {
		r.queue[j.pool] = slices.Insert(r.queue[j.pool], 0, j)
	}
}

// try runs a job on a machine once, and reports whether the machine can take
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
	v := h.test(ctx, j, log)
	if ctx.Err() != nil {
		return false // the run ended, not the test
	}
	if v.how == failed {
		answers := h.answers(ctx)
		if ctx.Err() != nil {
			return false
		}
		if !answers {
			v.how, v.why = lost, "its machine stopped answering"
		}
	}
	// What failed can have left anything on a droplet. A machine that lost a test takes no other: see losing.
	fit := v.how != failed || renews(j.pool)

	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.changed()
	if j.reason != "" && !renews(j.pool) {
		r.retrying[j.pool]--
	}
	if j.pool == macImage {
		r.macWait += v.waited
	}
	json.NewEncoder(r.results).Encode(struct {
		Test    string  `json:"test"`
		Image   string  `json:"image"`
		Try     int     `json:"try"`
		Outcome outcome `json:"outcome"`
		Reason  string  `json:"reason,omitempty"`
		Seconds float64 `json:"seconds"`
		// Waited is for a slot on a builder or for the Mac's lock.
		Waited float64 `json:"waited,omitempty"`
		Host   string  `json:"host"`
	}{j.test, j.image, j.tries, v.how, v.why, v.took.Seconds(), v.waited.Seconds(), h.name()})

	retry := j.reason != ""
	if !retry {
		j.seconds, j.log, j.host = v.took.Seconds(), log, h.name()
	}
	switch v.how {
	case passed, skipped:
		if !retry {
			j.reason = v.why
			r.end(j, v.how)
			break
		}
		r.say("flaky  %s: it passed the second time", j)
		r.recovered(j)
		r.end(j, flaky)
	case lost:
		r.losing[h] = true
		j.lost++
		r.say("lost   %s on %s: %s", j, h.name(), v.why)
		if j.lost < loseLimit {
			r.again(j)
			break
		}
		if !retry {
			j.reason = fmt.Sprintf("lost %d times, the last time because %s", j.lost, v.why)
			r.failing[j.test]++
		}
		r.end(j, lost)
	case failed:
		if retry {
			r.say("FAIL   %s: a second time", j)
			r.end(j, failed)
			break
		}
		j.reason = v.why
		r.say("fail   %s (%.0f s): %s\n       %s", j, v.took.Seconds(), short(v.why), log)
		r.again(j)
		r.failing[j.test]++
	}
	if len(r.failing) >= failLimit && r.err == nil {
		r.err = fmt.Errorf("stopped: %d tests failed", len(r.failing))
	}
	return fit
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
	if j.pool == macImage {
		r.macEnd = time.Since(r.start)
	} else {
		r.linuxEnd = time.Since(r.start)
	}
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
	for pool, took := range r.boots {
		timings["boot "+pool] = took.Seconds()
	}
	return timings
}

// outcomes is how each job ended.
func (r *run) outcomes() map[string]outcome {
	outcomes := map[string]outcome{}
	for _, j := range r.jobs {
		outcomes[j.String()] = j.result
	}
	return outcomes
}

// report prints how the run ended, and reports whether it is green. tests are
// those that were chosen; full is set when they are all there are, on all the
// images: then each must have run somewhere, and a flaky one is only listed.
// last is the last full run before the change, or nil: it gives the failures
// their names. A test that skips itself by mistake is green, so only the
// comparison shows it.
func (r *run) report(tests []test, full bool, last *fullRun, base string, took time.Duration) bool {
	count := map[outcome]int{}
	images := map[string][]string{} // of each failed test
	var failedTests []string
	ran, why := map[string]bool{}, map[string]string{}
	again := func(pattern, on string) string {
		cmd := "go run ./scripts/e2e -run " + quote("^"+pattern+"$") + " -on " + quote(on)
		if base != defaultBase {
			cmd += " -base " + quote(base)
		}
		return cmd
	}
	line := func(label string, j *job) {
		before := ""
		was := last.was(j)
		if last != nil {
			before = fmt.Sprintf(" (%s in the last full run)", cmp.Or(was.Outcome, "not"))
		}
		fmt.Fprintf(r.out, "%-8s %s%s: %s\n", label, j, before, short(j.reason))
		if was.Reason != "" {
			fmt.Fprintf(r.out, "         the reason then: %s\n", was.Reason)
		}
		if j.result == lost && j.tries > j.lost {
			fmt.Fprintln(r.out, "         it failed once, and has no second result")
		}
		if j.tries == 0 {
			return // on the Mac, which did not answer
		}
		fmt.Fprintf(r.out, "         %s\n         on %s\n", j.log, j.host)
		// A single flaky test stops a release. Show how to investigate
		// it on the same image without running the whole suite again.
		if j.result == flaky {
			fmt.Fprintf(r.out, "         %s\n", again(j.test, j.image))
		}
	}
	fmt.Fprintln(r.out)
	newSkips, names := 0, map[string]int{}
	for _, j := range r.jobs {
		// A failure stands also when the run stopped before the second try.
		if j.result == "" && j.reason != "" {
			j.result = lost
		}
		if was := last.was(j).Outcome; j.result == skipped && was != "" && was != skipped && was != lost {
			newSkips++
			line("SKIPPED", j)
		}
	}
	for _, how := range []outcome{flaky, failed} {
		for _, j := range r.jobs {
			if j.result != how && (how != failed || j.result != lost) {
				continue
			}
			label := strings.ToUpper(string(how))
			if how == failed {
				label = last.name(j)
				names[label]++
			}
			line(label, j)
		}
	}
	for _, j := range r.jobs {
		count[j.result]++
		switch j.result {
		case passed, failed, lost, flaky:
			ran[j.test] = true
		case skipped:
			why[j.test] = short(j.reason)
		}
		if j.result == failed || j.result == lost {
			if images[j.test] == nil {
				failedTests = append(failedTests, j.test)
			}
			images[j.test] = append(images[j.test], j.image)
		}
	}
	nowhere := 0
	for _, t := range tests {
		if ran[t.name] {
			continue
		}
		nowhere++
		// There is no end to them when the run stopped early, and only a run on
		// all the images needs those that the chosen ones cannot run.
		if count[""] == 0 && (full || why[t.name] != "") {
			fmt.Fprintf(r.out, "NOWHERE  %s: %s\n", t.name, cmp.Or(why[t.name], "none of the images can run it"))
		}
	}
	red, ofFailed := count[failed]+count[lost], ""
	if last != nil && red > 0 {
		ofFailed = fmt.Sprintf(" (%d new, %d known)", names[isNew], names[isKnown])
	}
	fmt.Fprintf(r.out, "%d jobs: %d passed, %d failed%s, %d flaky, %d skipped (%d that ran in the last full run), %d not run\n",
		len(r.jobs), count[passed], red, ofFailed, count[flaky], count[skipped], newSkips, count[""])
	fmt.Fprintf(r.out, "%d tests: %d ran nowhere\n", len(tests), nowhere)
	dropletTime := time.Duration(0)
	for pool, lived := range r.lived {
		if pool != containers && pool != macImage {
			dropletTime += lived
		}
	}
	fmt.Fprintf(r.out, "%s min, %s, %.0f droplet-minutes, %.0f builder-minutes, $%.2f\n",
		clock(took), machineCount(r.made), dropletTime.Minutes(), r.lived[containers].Minutes(), r.cost)
	if r.linuxEnd > 0 && r.macEnd > 0 && r.left == 0 {
		if r.made[macImage] > 1 {
			fmt.Fprintf(r.out, "Linux finished in %s, Macs in %s (%s total waiting for locks across workers)\n",
				clock(r.linuxEnd), clock(r.macEnd), clock(r.macWait))
		} else {
			fmt.Fprintf(r.out, "Linux finished in %s, Mac in %s (including %s waiting for the Mac)\n",
				clock(r.linuxEnd), clock(r.macEnd), clock(r.macWait))
		}
	}
	if len(failedTests) > 0 {
		var on []string
		for _, name := range failedTests {
			for _, image := range images[name] {
				if !slices.Contains(on, image) {
					on = append(on, image)
				}
			}
		}
		fmt.Fprintln(r.out, "the failed ones again:", again("("+strings.Join(failedTests, "|")+")", strings.Join(on, ",")))
	}
	return red == 0 && count[""] == 0 && (full && nowhere == 0 || !full && count[flaky] == 0)
}
