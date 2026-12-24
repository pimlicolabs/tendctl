package main

import (
	"maps"
	"slices"
	"strings"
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
		jobs := jobsFor(testsNamed(4), []string{"debian-13", "fedora-45"}, true, timings)
		if got := estimate(jobs, tc.limit, timings); got != tc.want {
			t.Errorf("limit %d: %s, want %s", tc.limit, got, tc.want)
		}
	}
	// 400 tests of 48 seconds are 20 minutes of a builder.
	timings = map[string]float64{"boot containers": 120, "Test0 debian:13": 48}
	jobs := jobsFor(testsNamed(400), []string{"debian:13"}, true, timings)
	if got, want := estimate(jobs, 88, timings), "400 jobs, 2 builders, about 13 min, about $0.20, and up to $0.75 for 2 builders that wait for the next run"; got != want {
		t.Errorf("containers: %s, want %s", got, want)
	}
}

func TestJobsWhereTestsBelong(t *testing.T) {
	tests := []test{{name: "TestAny"}, {name: "TestReal", droplet: true}, {name: "TestBoth", dropletToo: true}, {name: "TestDnf", family: "rhel", dropletToo: true}, {name: "TestDocker", docker: true}}
	on := []string{"debian-13", "fedora-45", "almalinux-10", "debian:13", "fedora:45"}
	for _, tc := range []struct {
		everywhere bool
		want       string
	}{
		{false, "TestAny: debian:13 fedora:45, TestReal: debian-13 fedora-45 almalinux-10, TestBoth: debian-13 almalinux-10 debian:13 fedora:45, " +
			"TestDnf: almalinux-10 fedora:45, TestDocker: debian:13 fedora:45"},
		{true, "TestAny: debian-13 fedora-45 almalinux-10 debian:13 fedora:45, TestReal: debian-13 fedora-45 almalinux-10, " +
			"TestBoth: debian-13 fedora-45 almalinux-10 debian:13 fedora:45, TestDnf: fedora-45 almalinux-10 fedora:45, TestDocker: debian:13 fedora:45"},
	} {
		var got []string
		for _, one := range tests {
			var images []string
			for _, j := range jobsFor([]test{one}, on, tc.everywhere, nil) {
				images = append(images, j.image)
			}
			got = append(got, one.name+": "+strings.Join(images, " "))
		}
		if got := strings.Join(got, ", "); got != tc.want {
			t.Errorf("everywhere %t:\n%s\nwant\n%s", tc.everywhere, got, tc.want)
		}
	}
	for _, image := range bothImages {
		if !slices.Contains(images, image) {
			t.Errorf("a full run has no %s", image)
		}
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

// A normal full run has fewer jobs than one with -on all. What the second said
// about the others stays, or the next one could not tell that they skip
// themselves now.
func TestSaveKeepsWhatARunDidNotHave(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	save(lastFullFile, map[string]outcome{"TestA debian:13": passed, "TestA fedora-45": passed})
	save(lastFullFile, map[string]outcome{"TestA debian:13": skipped})
	if got, want := load[outcome](lastFullFile), map[string]outcome{"TestA debian:13": skipped, "TestA fedora-45": passed}; !maps.Equal(got, want) {
		t.Errorf("kept %v, want %v", got, want)
	}
}
