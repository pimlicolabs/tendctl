// Command e2e runs tend's end-to-end tests on droplets of its own, as many at
// a time as the work needs, and deletes them.
//
//	go run ./scripts/e2e                          every test on every image
//	go run ./scripts/e2e -run '^TestSysctl'       some tests
//	go run ./scripts/e2e -on fedora-45,debian-13  on some images
//	go run ./scripts/e2e -n -run '^TestSysctl'    only print what that takes
//
//	go run ./scripts/e2e up <name> [image]        a droplet to work on by hand
//	go run ./scripts/e2e ip|down <name>           its address; delete it
//	go run ./scripts/e2e list                     the droplets this program made
//	go run ./scripts/e2e reap                     delete what killed runs left
//
// Each test runs in a process of its own, one at a time on a droplet. A
// droplet on which a test failed is not used again, and the test runs once
// more on a fresh one: it "failed" when it fails there too, and is "flaky"
// when it passes. A test whose droplet went away runs on another.
//
// It needs doctl, signed in to the account that holds the droplets.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// images are the droplet images a full run covers, by the slug of
// DigitalOcean's image without its -x64.
var images = []string{"ubuntu-22-04", "ubuntu-24-04", "debian-13", "fedora-45", "rockylinux-8", "rockylinux-9", "almalinux-10"}

// family is the family of an image's distribution, as the tests name it.
func family(image string) string {
	if strings.HasPrefix(image, "ubuntu-") || strings.HasPrefix(image, "debian-") {
		return "debian"
	}
	return "rhel"
}

func main() {
	if err := command(os.Args[1:]); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "e2e:", err)
		}
		os.Exit(1)
	}
}

func command(args []string) error {
	// Each of these ends a run in order: it deletes its droplets.
	ends := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // as nohup has it
		ends = append(ends, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), ends...)
	defer stop()
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return runTests(ctx, args)
	}
	usage := errors.New("usage: e2e [-run regexp] [-on images] [-max n] [-n] | up <name> [image] | ip <name> | down <name> | list | reap")
	name := ""
	if len(args) > 1 {
		name = args[1]
	}
	switch cmd := args[0]; {
	case cmd == "up" && (len(args) == 2 || len(args) == 3):
		image := "ubuntu-24-04"
		if len(args) == 3 {
			image = strings.TrimSuffix(args[2], "-x64")
		}
		return up(ctx, name, image)
	case cmd == "ip" && len(args) == 2:
		return ip(name)
	case cmd == "down" && len(args) == 2:
		return down(name)
	case cmd == "list" && len(args) == 1:
		return list()
	case cmd == "reap" && len(args) == 1:
		return reap(time.Now())
	}
	return usage
}

// runTests is the command without a name: it runs tests and reports them.
func runTests(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("e2e", flag.ContinueOnError)
	pattern := flags.String("run", "", "run the tests whose name matches this `regexp` (default all)")
	on := flags.String("on", strings.Join(images, ","), "the droplet `images` to run on, separated by commas")
	most := flags.Int("max", 88, "the most droplets at a time; the account holds 100, for everybody")
	dry := flags.Bool("n", false, "only print what the run takes")
	label := flags.String("name", "", "what the names of the droplets start with (default the name of the checkout's directory)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if *most < 1 {
		return errors.New("-max must be at least 1")
	}
	match, err := regexp.Compile(*pattern)
	if err != nil {
		return fmt.Errorf("-run: %w", err)
	}
	var chosen []string
	for image := range strings.SplitSeq(*on, ",") {
		if image = strings.TrimSuffix(strings.TrimSpace(image), "-x64"); image != "" && !slices.Contains(chosen, image) {
			chosen = append(chosen, image)
		}
	}
	// A run of everything also vouches that every test ran somewhere.
	full := *pattern == "" && !slices.ContainsFunc(images, func(i string) bool { return !slices.Contains(chosen, i) })

	top, err := checkout()
	if err != nil {
		return err
	}
	if *label == "" {
		*label = filepath.Base(top)
	}
	id := runID(*label, time.Now())
	dir, err := cacheDir("runs", id)
	if err != nil {
		return err
	}
	// Without results there is nothing to keep.
	defer os.Remove(dir)
	claimed, err := claim(dir, true) // reap may be looking at it
	if err != nil {
		return err
	}
	defer claimed.Close()
	b := &build{dir: dir}
	defer b.remove()
	if err := b.make(ctx, top); err != nil {
		return err
	}

	var tests []test
	for _, t := range b.tests {
		if match.MatchString(t.name) {
			tests = append(tests, t)
		}
	}
	timings := loadTimings()
	jobs := jobsFor(tests, chosen, timings)
	if len(jobs) == 0 {
		return errors.New("no test matches that can run on these images")
	}
	fmt.Printf("%d tests on %d images: %s\n", len(tests), len(chosen), estimate(jobs, *most, timings))
	if *dry {
		return nil
	}

	c, err := newCloud(id, dir, b)
	if err != nil {
		return err
	}
	fmt.Println("results:", filepath.Join(dir, "results.jsonl"))
	results, err := os.Create(filepath.Join(dir, "results.jsonl"))
	if err != nil {
		return err
	}
	defer results.Close()

	watching, stopWatching := context.WithCancel(context.Background())
	go c.watch(watching)
	r := newRun(c, jobs, *most, dir, os.Stdout, results)
	start := time.Now()
	stopped := r.run(ctx)
	stopWatching()
	swept := sweep(id)
	saveTimings(r.timings())
	ok := r.report(tests, full, time.Since(start))
	switch {
	case swept != nil:
		return swept
	case stopped != nil:
		return stopped
	case !ok:
		return errors.New("the run is not green")
	}
	return nil
}
