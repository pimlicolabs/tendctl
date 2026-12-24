package main

import (
	"testing"
	"time"
)

func TestEstimate(t *testing.T) {
	timings := map[string]float64{"boot debian-13": 60, "boot fedora-45": 60, "Test0 debian-13": 300}
	for _, tc := range []struct {
		limit int
		want  string
	}{
		// A test without a time counts as the average, here 5 minutes: 20
		// minutes of work for each image.
		{88, "8 jobs, 14 droplets, about 6 min, about $0.14"},
		{1, "8 jobs, 1 droplets, about 42 min, about $0.03"},
	} {
		jobs := jobsFor(testsNamed(4), []string{"debian-13", "fedora-45"}, timings)
		if got := estimate(jobs, tc.limit, timings); got != tc.want {
			t.Errorf("limit %d: %s, want %s", tc.limit, got, tc.want)
		}
	}
	// 400 tests of 48 seconds are 20 minutes of a builder.
	timings = map[string]float64{"boot containers": 120, "Test0 debian:13": 48}
	jobs := jobsFor(testsNamed(400), []string{"debian:13"}, timings)
	if got, want := estimate(jobs, 88, timings), "400 jobs, 2 builders, about 13 min, about $0.20, and up to $0.75 for 2 builders that wait for the next run"; got != want {
		t.Errorf("containers: %s, want %s", got, want)
	}
}

func TestNeediest(t *testing.T) {
	work := map[string]time.Duration{"a": 9 * time.Minute, "b": 4 * time.Minute, "c": 0}
	have := map[string]int{}
	var got string
	for image, ok := neediest(work, have); ok; image, ok = neediest(work, have) {
		have[image]++
		got += image
	}
	if got != "abaab" {
		t.Errorf("droplets go to %s", got)
	}
}
