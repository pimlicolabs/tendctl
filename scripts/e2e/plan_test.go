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
		jobs := jobsFor(testsNamed(4), []string{"debian-13", "fedora-45"}, test.runsOn, timings)
		if got := estimate(jobs, tc.limit, 1, timings); got != tc.want {
			t.Errorf("limit %d: %s, want %s", tc.limit, got, tc.want)
		}
	}
	// 400 tests of 48 seconds are 20 minutes of a builder.
	timings = map[string]float64{"boot containers": 120, "Test0 debian:13": 48}
	jobs := jobsFor(testsNamed(400), []string{"debian:13"}, test.runsOn, timings)
	if got, want := estimate(jobs, 88, 1, timings), "400 jobs, 2 builders, about 13 min, about $0.20, and up to $0.75 for 2 builders that wait for the next run"; got != want {
		t.Errorf("containers: %s, want %s", got, want)
	}
	// There is one Mac, however much work it has.
	macs := []test{{name: "Test0", mac: true}, {name: "Test1", mac: true}}
	timings = map[string]float64{"Test0 mac": 600, "Test1 mac": 600}
	if got, want := estimate(jobsFor(macs, []string{"mac"}, test.runsOn, timings), 88, 1, timings), "2 jobs, the Mac, about 20 min, about $0.00"; got != want {
		t.Errorf("the Mac: %s, want %s", got, want)
	}
}

// Changing the droplet budget cannot shorten the Mac's part of a run.
func TestEstimateWithMac(t *testing.T) {
	tests := []test{{name: "Test0", mac: true}, {name: "Test1", mac: true}}
	timings := map[string]float64{"Test0 mac": 600, "Test1 mac": 600, "Test0 debian-13": 300, "Test1 debian-13": 300, "boot debian-13": 60}
	jobs := jobsFor(tests, []string{"mac", "debian-13"}, test.runsOn, timings)
	for limit, want := range map[int]string{
		1: "about 31 min,",
		2: "about 20 min (Linux 11 min, Mac 20 min)",
		3: "about 20 min (Linux 6 min, Mac 20 min)",
	} {
		if got := estimate(jobs, limit, 1, timings); !strings.Contains(got, want) {
			t.Errorf("limit %d: %s, want %s", limit, got, want)
		}
	}
}

func TestJobsWhereTestsBelong(t *testing.T) {
	tests := []test{{name: "TestAny"}, {name: "TestReal", droplet: true}, {name: "TestBoth", dropletToo: true}, {name: "TestDnf", family: "rhel", dropletToo: true}, {name: "TestDocker", docker: true},
		{name: "TestMac", family: "macos", mac: true}, {name: "TestDebianAndMac", family: "debian", mac: true}}
	// Two images of every full run, one of every full run's real-host tests, and
	// one of a release.
	on := []string{"debian-13", "almalinux-10", "ubuntu-26-04", "fedora-44", "debian:13", "fedora:44", "mac"}
	for _, tc := range []struct {
		name  string
		where func(test, string) bool
		want  []string
	}{
		{"belongs", test.belongs, []string{
			"TestAny: debian:13 fedora:44",
			"TestReal: debian-13 almalinux-10 ubuntu-26-04 fedora-44",
			"TestBoth: debian-13 almalinux-10 debian:13 fedora:44",
			"TestDnf: almalinux-10 fedora:44",
			"TestDocker: debian:13 fedora:44",
			"TestMac: mac",
			"TestDebianAndMac: debian:13 mac",
		}},
		{"beforeRelease", test.beforeRelease, []string{
			"TestAny: debian-13 almalinux-10 debian:13 fedora:44",
			"TestReal: debian-13 almalinux-10 ubuntu-26-04 fedora-44",
			"TestBoth: debian-13 almalinux-10 ubuntu-26-04 fedora-44 debian:13 fedora:44",
			"TestDnf: almalinux-10 fedora-44 fedora:44",
			"TestDocker: debian:13 fedora:44",
			"TestMac: mac",
			"TestDebianAndMac: debian-13 debian:13 mac",
		}},
		{"runsOn", test.runsOn, []string{
			"TestAny: debian-13 almalinux-10 ubuntu-26-04 fedora-44 debian:13 fedora:44",
			"TestReal: debian-13 almalinux-10 ubuntu-26-04 fedora-44",
			"TestBoth: debian-13 almalinux-10 ubuntu-26-04 fedora-44 debian:13 fedora:44",
			"TestDnf: almalinux-10 fedora-44 fedora:44",
			"TestDocker: debian:13 fedora:44",
			"TestMac: mac",
			"TestDebianAndMac: debian-13 ubuntu-26-04 debian:13 mac",
		}},
	} {
		var got []string
		for _, one := range tests {
			var chosen []string
			for _, j := range jobsFor([]test{one}, on, tc.where, nil) {
				chosen = append(chosen, j.image)
			}
			got = append(got, one.name+": "+strings.Join(chosen, " "))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n%s\nwant\n%s", tc.name, strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
		}
	}
}

// Each distribution is there once as a droplet and once as a container.
func TestImages(t *testing.T) {
	var droplets, inContainers []string
	for _, image := range supported(false) {
		droplets = append(droplets, sameName(image)+" "+family(image))
	}
	for _, image := range supported(true) {
		inContainers = append(inContainers, sameName(image)+" "+family(image))
	}
	slices.Sort(droplets)
	slices.Sort(inContainers)
	if len(droplets) != 14 || !slices.Equal(droplets, inContainers) {
		t.Errorf("droplets %q, containers %q", droplets, inContainers)
	}
	for _, image := range bothImages {
		if !slices.Contains(images, image) {
			t.Errorf("a full run has no %s", image)
		}
	}
}

func TestImagesNamed(t *testing.T) {
	got, err := imagesNamed("debian-13, fedora-45-x64,containers,debian:13")
	if want := append([]string{"debian-13", "fedora-45"}, supported(true)...); err != nil || !slices.Equal(got, want) {
		t.Errorf("%q, %v, want %q", got, err, want)
	}
	t.Setenv("TEND_E2E_MAC", "")
	if got, err := imagesNamed("mac"); err == nil {
		t.Errorf("without a Mac there is %q", got)
	}
	t.Setenv("TEND_E2E_MAC", "somebody@mac")
	if got, err := imagesNamed("debian:13,mac"); err != nil || !slices.Equal(got, []string{"debian:13", "mac"}) {
		t.Errorf("with a Mac: %q, %v", got, err)
	}
	if got, err := imagesNamed("all,fedora-46"); err == nil {
		t.Errorf("all in a list names %q", got)
	}
}

func TestNeediest(t *testing.T) {
	work := map[string]time.Duration{"a": 9 * time.Minute, "b": 4 * time.Minute, "c": 0}
	have := map[string]int{}
	var got string
	for image, ok := neediest(work, have, 0); ok; image, ok = neediest(work, have, 0) {
		have[image]++
		got += image
	}
	if got != "abaab" {
		t.Errorf("droplets go to %s", got)
	}
}

// Most runs have some of the jobs: the times of the others stay.
func TestSaveKeepsWhatARunDidNotHave(t *testing.T) {
	cacheIn(t, t.TempDir())
	save(timingsFile, map[string]float64{"TestA debian:13": 1, "TestA fedora-45": 2})
	save(timingsFile, map[string]float64{"TestA debian:13": 3})
	if got, want := load[float64](timingsFile), map[string]float64{"TestA debian:13": 3, "TestA fedora-45": 2}; !maps.Equal(got, want) {
		t.Errorf("kept %v, want %v", got, want)
	}
}

// sameName is what the names of a distribution's two images have in common.
func sameName(image string) string {
	name := image[strings.LastIndex(image, "/")+1:]
	return strings.NewReplacer("-", "", ":", "", ".", "").Replace(name)
}

func TestEstimateMacPool(t *testing.T) {
	tests := testsNamed(6)
	for i := range tests {
		tests[i].mac = true
	}
	timings := map[string]float64{"Test0 mac": 600}
	jobs := jobsFor(tests, []string{macImage}, test.runsOn, timings)
	for limit, want := range map[int]string{
		1: "6 jobs, the Mac, about 60 min",
		2: "6 jobs, 2 Macs, about 30 min",
		8: "6 jobs, 3 Macs, about 20 min",
	} {
		if got := estimate(jobs, limit, 3, timings); got != want+", about $0.00" {
			t.Errorf("limit %d: %s", limit, got)
		}
	}
	if got := estimate(jobs[:1], 8, 3, timings); got != "1 jobs, the Mac, about 10 min, about $0.00" {
		t.Errorf("one test: %s", got)
	}
	// Even when Linux has the longer queue, the Macs are ready to go.
	timings["Test0 debian-13"] = 3600
	mixed := jobsFor(tests, []string{macImage, "debian-13"}, test.runsOn, timings)
	if got := estimate(mixed, 4, 3, timings); !strings.HasPrefix(got, "12 jobs, 1 droplets, 3 Macs,") {
		t.Error(got)
	}
}
