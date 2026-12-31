package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// perDroplet and perBuilder are the work worth another droplet of an image,
	// and another builder: a run takes more while each has more than this to do.
	perDroplet = 3 * time.Minute
	perBuilder = 10 * time.Minute
	// A droplet costs dropletHour an hour by the second, a builder builderHour,
	// and each at least dropletLeast.
	dropletHour, builderHour, dropletLeast = 0.0417, 0.50, 0.01
)

// containers is the pool of the tests that run in containers of any image, on
// builders. The Mac is another, and the others are named after the image of
// their droplets.
const containers = "containers"

// contained reports whether an image is one of a container, such as
// "debian:13", and not of a droplet, such as "debian-13".
func contained(image string) bool { return strings.Contains(image, ":") }

// slots is how many tests run at once on a machine of a pool.
func slots(pool string) int {
	if pool == containers {
		return builderCPUs
	}
	return 1
}

// job is one test on one image, of a droplet or of a container, or on the Mac.
type job struct {
	test, image string
	// pool names the machines that can run it.
	pool string
	// takes is how long the test took there before, or a guess.
	takes time.Duration

	tries int
	lost  int // how many of the tries say nothing
	// result is how the job ended; empty until then.
	result outcome
	// These are of the try that says most: the first failure, or else the
	// last try.
	reason    string
	seconds   float64
	log, host string
}

func (j *job) String() string { return j.test + " " + j.image }

// runsOn reports whether a test can run on an image.
func (t test) runsOn(image string) bool {
	if image == macImage {
		return t.mac
	}
	if contained(image) && t.droplet || !contained(image) && t.docker {
		return false
	}
	return t.family == "" || t.family == family(image)
}

// belongs reports whether a full run has a test on an image: in containers and
// on the Mac what they can hold, and on droplets the rest, and what a container holds only in
// part, once for each family.
func (t test) belongs(image string) bool {
	return t.runsOn(image) && (renews(poolOf(image)) || t.droplet || t.dropletToo && slices.Contains(bothImages, image))
}

// beforeRelease reports whether the full run before a release has a test on an
// image: all that can run there, except that a droplet of hostImages or
// moreImages leaves out what a container holds as well.
func (t test) beforeRelease(image string) bool {
	return t.runsOn(image) && (renews(poolOf(image)) || t.droplet || t.dropletToo || slices.Contains(images, image))
}

// poolOf names the machines that run the tests on an image.
func poolOf(image string) string {
	if contained(image) {
		return containers
	}
	return image
}

// jobsFor pairs tests with those of the images where they are to run.
func jobsFor(tests []test, images []string, where func(test, string) bool, timings map[string]float64) []*job {
	var jobs []*job
	for _, t := range tests {
		for _, image := range images {
			if !where(t, image) {
				continue
			}
			jobs = append(jobs, &job{test: t.name, image: image, pool: poolOf(image)})
		}
	}
	// A test that is new, or new on an image, counts as an average one.
	var known, sum float64
	for _, j := range jobs {
		if s, ok := timings[j.String()]; ok {
			known, sum = known+1, sum+s
		}
	}
	average := 20.0
	if known > 0 {
		average = sum / known
	}
	for _, j := range jobs {
		s, ok := timings[j.String()]
		if !ok {
			s = average
		}
		j.takes = seconds(s)
	}
	return jobs
}

// share is the time a machine of the job's pool spends on it.
func (j *job) share() time.Duration { return j.takes / time.Duration(slots(j.pool)) }

// wanted is how many machines of a pool are worth having for this much work.
func wanted(pool string, work time.Duration, macs int) int {
	if pool == macImage {
		return macs
	}
	per := perDroplet
	if pool == containers {
		per = perBuilder
	}
	return int(math.Ceil(float64(work) / float64(per)))
}

// Start each pool, then fill the Macs before renting extra Linux hosts.
// A short queue on a Mac gives the slot back as soon as it finishes.
// Among the Linux pools, prefer the one with the most work per machine.
func neediest(work map[string]time.Duration, have map[string]int, macs int) (string, bool) {
	best, most := "", -1.0
	for _, pool := range slices.Sorted(maps.Keys(work)) {
		if have[pool] >= wanted(pool, work[pool], macs) {
			continue
		}
		if have[pool] == 0 {
			return pool, true
		}
		each := float64(work[pool]) / float64(have[pool])
		if pool == macImage || best != macImage && each > most {
			best, most = pool, each
		}
	}
	return best, best != ""
}

// estimate says what a run of jobs takes: machines, time and money.
func estimate(jobs []*job, limit, macs int, timings map[string]float64) string {
	work := map[string]time.Duration{}
	perPool := map[string][]*job{}
	for _, j := range jobs {
		work[j.pool] += j.share()
		perPool[j.pool] = append(perPool[j.pool], j)
	}
	have, total := map[string]int{}, 0
	for total < limit {
		pool, ok := neediest(work, have, min(macs, len(perPool[macImage])))
		if !ok {
			break
		}
		have[pool]++
		total++
	}
	var linux, mac, sum time.Duration
	cost := 0.0
	for pool, jobs := range perPool {
		boot := 100 * time.Second
		if s, ok := timings["boot "+pool]; ok {
			boot = seconds(s)
		} else if pool == macImage {
			boot = 0
		}
		busy := make([]time.Duration, max(1, have[pool])*slots(pool))
		for i := range busy {
			busy[i] = boot
		}
		for _, j := range byLength(jobs) {
			i := slices.Index(busy, slices.Min(busy))
			busy[i] += j.takes
		}
		if pool == macImage {
			mac = slices.Max(busy)
		} else {
			linux = max(linux, slices.Max(busy))
		}
		for slot := range slices.Chunk(busy, slots(pool)) {
			lived := slices.Max(slot)
			cost += price(pool, lived)
			sum += lived
		}
	}
	// With fewer machines than pools, one pool waits for another.
	longest := max(linux, mac, sum/time.Duration(max(1, total)))
	minutes := func(d time.Duration) int { return int(math.Ceil(d.Minutes())) }
	text := fmt.Sprintf("%d jobs, %s, about %d min", len(jobs), machineCount(have), minutes(longest))
	// Only split the estimate when all pools can start together.
	if linux > 0 && mac > 0 && len(have) == len(perPool) {
		text += fmt.Sprintf(" (Linux %d min, Mac %d min)", minutes(linux), minutes(mac))
	}
	text += fmt.Sprintf(", about $%.2f", cost)
	if n := min(warm, have[containers]); n > 0 {
		text += fmt.Sprintf(", and up to $%.2f for %d builders that wait for the next run", float64(n)*price(containers, idleAfter+reapEvery), n)
	}
	return text
}

func price(pool string, lived time.Duration) float64 {
	if pool == macImage {
		return 0
	}
	hour := dropletHour
	if pool == containers {
		hour = builderHour
	}
	return max(dropletLeast, lived.Hours()*hour)
}

// machineCount says how many machines there are, by pool.
func machineCount(have map[string]int) string {
	droplets := 0
	for pool, n := range have {
		if pool != containers && pool != macImage {
			droplets += n
		}
	}
	var parts []string
	if droplets > 0 || have[containers]+have[macImage] == 0 {
		parts = append(parts, fmt.Sprintf("%d droplets", droplets))
	}
	if n := have[containers]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d builders", n))
	}
	if n := have[macImage]; n > 1 {
		parts = append(parts, fmt.Sprintf("%d Macs", n))
	} else if n == 1 {
		parts = append(parts, "the Mac")
	}
	return strings.Join(parts, ", ")
}

// byLength sorts jobs, the longest first.
func byLength(jobs []*job) []*job {
	return slices.SortedStableFunc(slices.Values(jobs), func(a, b *job) int { return cmp.Compare(b.takes, a.takes) })
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// timingsFile, in the cache, has the seconds that each job took when it last
// ended without a failure, and "boot <pool>" the seconds until a machine that a
// run made was ready.
const timingsFile = "timings.json"

func load[V any](name string) map[string]V {
	kept := map[string]V{}
	if dir, err := cacheDir(); err == nil {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			json.Unmarshal(data, &kept)
		}
	}
	return kept
}

// save adds what a run learned to a file of the cache, and keeps what the file
// has of other jobs. Without it a run is only slower or says less, so a failure
// is no more than a warning.
func save[V any](name string, learned map[string]V) {
	kept := load[V](name)
	maps.Copy(kept, learned)
	data, err := json.MarshalIndent(kept, "", " ")
	if err == nil {
		var dir string
		if dir, err = cacheDir(); err == nil {
			// Another run may read it now.
			file := filepath.Join(dir, name)
			temp := fmt.Sprintf("%s.%d", file, os.Getpid())
			if err = os.WriteFile(temp, data, 0o644); err == nil {
				err = os.Rename(temp, file)
			}
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e: keep %s: %v\n", name, err)
	}
}

// cacheDir makes a directory in this program's cache.
func cacheDir(elem ...string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(append([]string{cache, "tend-e2e"}, elem...)...)
	return dir, os.MkdirAll(dir, 0o755)
}
