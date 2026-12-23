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
	"time"
)

const (
	// perDroplet is the work worth a droplet: a run takes more droplets for an
	// image while each has more than this to do.
	perDroplet = 3 * time.Minute
	// A droplet costs dropletHour an hour by the second, and at least
	// dropletLeast.
	dropletHour, dropletLeast = 0.0417, 0.01
)

// job is one test on one image.
type job struct {
	test, image string
	// takes is how long the test took there before, or a guess.
	takes time.Duration

	tries int
	// lost counts the tries that ended with the droplet.
	lost int
	// result is how the job ended; empty until then.
	result outcome
	// These are of the try that says most: the first failure, or else the
	// last try.
	reason    string
	seconds   float64
	log, host string
}

func (j *job) String() string { return j.test + " " + j.image }

// jobsFor pairs tests with the images they can run on.
func jobsFor(tests []test, images []string, timings map[string]float64) []*job {
	var jobs []*job
	for _, t := range tests {
		if t.docker {
			continue // no droplet runs it
		}
		for _, image := range images {
			if t.family == "" || t.family == family(image) {
				jobs = append(jobs, &job{test: t.name, image: image})
			}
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

// wanted is how many droplets are worth making for this much work.
func wanted(work time.Duration) int {
	return int(math.Ceil(float64(work) / float64(perDroplet)))
}

// neediest is the image that the next droplet helps most: of those with fewer
// droplets than they want, the one with the most work for each.
func neediest(work map[string]time.Duration, have map[string]int) (string, bool) {
	best, most := "", -1.0
	for _, image := range slices.Sorted(maps.Keys(work)) {
		if have[image] >= wanted(work[image]) {
			continue
		}
		if each := float64(work[image]) / float64(have[image]); each > most {
			best, most = image, each
		}
	}
	return best, best != ""
}

// estimate says what a run of jobs takes: droplets, time and money.
func estimate(jobs []*job, limit int, timings map[string]float64) string {
	work := map[string]time.Duration{}
	perImage := map[string][]*job{}
	for _, j := range jobs {
		work[j.image] += j.takes
		perImage[j.image] = append(perImage[j.image], j)
	}
	have, total := map[string]int{}, 0
	for total < limit {
		image, ok := neediest(work, have)
		if !ok {
			break
		}
		have[image]++
		total++
	}
	var longest, sum time.Duration
	cost := 0.0
	for image, jobs := range perImage {
		boot := 100 * time.Second
		if s, ok := timings["boot "+image]; ok {
			boot = seconds(s)
		}
		busy := make([]time.Duration, max(1, have[image]))
		for i := range busy {
			busy[i] = boot
		}
		for _, j := range byLength(jobs) {
			i := slices.Index(busy, slices.Min(busy))
			busy[i] += j.takes
		}
		longest = max(longest, slices.Max(busy))
		for _, b := range busy {
			cost += price(b)
			sum += b
		}
	}
	// With fewer droplets than images, one image waits for another.
	longest = max(longest, sum/time.Duration(max(1, total)))
	return fmt.Sprintf("%d jobs, %d droplets, about %d min, about $%.2f", len(jobs), total, int(math.Ceil(longest.Minutes())), cost)
}

func price(lived time.Duration) float64 { return max(dropletLeast, lived.Hours()*dropletHour) }

// byLength sorts jobs, the longest first.
func byLength(jobs []*job) []*job {
	return slices.SortedStableFunc(slices.Values(jobs), func(a, b *job) int { return cmp.Compare(b.takes, a.takes) })
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// Timings are the seconds that each job took when it last ended without a
// failure, and "boot <image>" the seconds until a droplet was ready.

func timingsFile() (string, error) {
	dir, err := cacheDir()
	return filepath.Join(dir, "timings.json"), err
}

func loadTimings() map[string]float64 {
	timings := map[string]float64{}
	if file, err := timingsFile(); err == nil {
		if data, err := os.ReadFile(file); err == nil {
			json.Unmarshal(data, &timings)
		}
	}
	return timings
}

// saveTimings adds newer timings to the file. Without it a run is only
// slower, so a failure is no more than a warning.
func saveTimings(newer map[string]float64) {
	timings := loadTimings()
	maps.Copy(timings, newer)
	data, err := json.MarshalIndent(timings, "", " ")
	if err == nil {
		var file string
		if file, err = timingsFile(); err == nil {
			// Another run may read it now.
			temp := fmt.Sprintf("%s.%d", file, os.Getpid())
			if err = os.WriteFile(temp, data, 0o644); err == nil {
				err = os.Rename(temp, file)
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: keep the times:", err)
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
