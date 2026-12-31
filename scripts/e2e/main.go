// Command e2e runs tend's end-to-end tests on machines of its own, as many as
// the work needs: droplets, and containers on builders.
//
//	go run ./scripts/e2e                          every test where it belongs
//	go run ./scripts/e2e -on all                  on every distribution, for a release
//	go run ./scripts/e2e -run '^TestSysctl'       some tests
//	go run ./scripts/e2e -on containers           only in containers, or droplets
//	go run ./scripts/e2e -on fedora-45,debian:13  a droplet and a container image
//	go run ./scripts/e2e -on mac                  on the Macs in TEND_E2E_MAC
//	go run ./scripts/e2e -n -run '^TestSysctl'    only print what that takes
//	go run ./scripts/e2e affected                 the tests that your change needs
//
//	go run ./scripts/e2e up <name> [image]        a droplet to work on by hand
//	go run ./scripts/e2e ip|down <name>           its address; delete it
//	go run ./scripts/e2e list                     the droplets this program made
//	go run ./scripts/e2e reap                     delete what killed runs left, and idle builders
//
// A test belongs in a container of each distribution, or on a droplet of each
// when it needs a real host. One that a container can run only in part belongs
// on a droplet of each family too. Before a release, with -on all, there are
// more distributions, and what containers can run also runs on droplets. With
// images in -on a test runs on every one of them that can run it.
//
// TEND_E2E_MAC lists SSH destinations separated by commas. Each macOS test
// runs once, on one of them. A test locks its Mac against other runs too
// and leaves it as it was. Without a Mac the run says how many tests it leaves out.
//
// Each test runs in a process of its own on each image: one at a time on a
// droplet, which the run deletes at the end, and one for each CPU of a builder,
// which it shares with the other runs. A run leaves two builders for the next,
// and reap deletes them when none came for half an hour.
//
// A droplet on which a test failed is not used again. The test runs once more
// on a fresh host: it "failed" when it fails there too, and is "flaky" when it
// passes. A test whose machine went away runs on another.
//
// The results of full runs are kept. A failure is "known" when the last full run
// before the change had it too, and "new" when it did not. The change is what the
// checkout has since it left -base, origin/main by default, and a run is before it
// when it had the files of a commit from there on back.
//
// It needs doctl, signed in to the account that holds the droplets, but for a run
// on the Mac alone.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/pimlicolabs/tendctl/e2e"
	"github.com/pimlicolabs/tendctl/e2e/mac"
)

// Every distribution that tend supports is here, as a droplet image, by the slug
// of DigitalOcean's image without its -x64, and as a container image. Seven are
// in every full run in both forms: images and containerImages. Of the others,
// hostImages are in it for the tests that need a real host, and moreImages only
// in a run before a release. bothImages are the droplets, one of each family, of
// the tests that containers run only in part: almalinux-10 has SELinux,
// debian-13 has not.
var (
	images          = []string{"ubuntu-22-04", "ubuntu-24-04", "debian-13", "fedora-45", "rockylinux-8", "rockylinux-9", "almalinux-10"}
	containerImages = []string{"ubuntu:22.04", "ubuntu:24.04", "debian:13", "fedora:45", "rockylinux/rockylinux:8", "rockylinux/rockylinux:9", "almalinux:10"}
	hostImages      = []string{"ubuntu-26-04", "centos-stream-10"}
	moreImages      = []string{"fedora-44", "centos-stream-9", "almalinux-8", "almalinux-9", "rockylinux-10",
		"ubuntu:26.04", "fedora:44", "quay.io/centos/centos:stream9", "quay.io/centos/centos:stream10", "almalinux:8", "almalinux:9", "rockylinux/rockylinux:10"}
	bothImages = []string{"debian-13", "almalinux-10"}

	normalImages  = slices.Concat(images, hostImages, containerImages)
	releaseImages = slices.Concat(normalImages, moreImages)
)

// supported lists the droplet or the container images of all distributions.
func supported(containers bool) []string {
	return slices.DeleteFunc(slices.Clone(releaseImages), func(image string) bool { return contained(image) != containers })
}

// family is the family of an image's distribution, as the tests name it.
func family(image string) string {
	if image == macImage {
		return "macos"
	}
	if strings.HasPrefix(image, "ubuntu") || strings.HasPrefix(image, "debian") {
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
	// Each of these ends a run in order: it gives up its machines.
	ends := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // as nohup has it
		ends = append(ends, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), ends...)
	defer stop()
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return runTests(ctx, args, false)
	}
	usage := errors.New("usage: e2e [affected] [-base commit] [-run regexp] [-on images] [-max n] [-n] | up <name> [image] | ip <name> | down <name> | list | reap")
	name := ""
	if len(args) > 1 {
		name = args[1]
	}
	switch cmd := args[0]; {
	case cmd == "affected":
		return runTests(ctx, args[1:], true)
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

// imagesNamed reads -on: images, and the words for all of a kind. The word all
// is not for a list: a release has rules of its own for what runs where.
func imagesNamed(on string) ([]string, error) {
	var chosen []string
	for name := range strings.SplitSeq(on, ",") {
		named := []string{strings.TrimSuffix(strings.TrimSpace(name), "-x64")}
		switch named[0] {
		case "droplets":
			named = supported(false)
		case "containers":
			named = supported(true)
		case macImage:
			if os.Getenv("TEND_E2E_MAC") == "" {
				return nil, errNoMac
			}
		case "all":
			return nil, errors.New("-on all is the run for a release, and takes no other images beside it")
		}
		for _, image := range named {
			if image != "" && !slices.Contains(chosen, image) {
				chosen = append(chosen, image)
			}
		}
	}
	return chosen, nil
}

const defaultBase = "origin/main"

// runTests is the command without a name: it runs tests and reports them. With
// affected set they are those that the change since -base needs.
func runTests(ctx context.Context, args []string, affected bool) error {
	flags := flag.NewFlagSet("e2e", flag.ContinueOnError)
	pattern := flags.String("run", "", "run the tests whose name matches this `regexp` (default all)")
	on := flags.String("on", "", "run each test on every one of these `images` that can run it, separated by commas: debian-13 is a droplet, debian:13 a container, droplets and containers are all of a kind, mac distributes tests over TEND_E2E_MAC, and all alone is what a release needs (default each test where it belongs)")
	most := flags.Int("max", 88, "the most machines at a time, including builders and Macs")
	dry := flags.Bool("n", false, "only print what the run takes")
	label := flags.String("name", "", "what the names of the droplets start with (default the name of the checkout's directory)")
	base := flags.String("base", defaultBase, "the `commit` or branch that the change started from: a failure is known when the last full run before the change had it too")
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
	release := *on == "all"
	chosen, where := withMac(normalImages), test.belongs
	switch {
	case release:
		chosen, where = withMac(releaseImages), test.beforeRelease
	case *on != "":
		if chosen, err = imagesNamed(*on); err != nil {
			return err
		}
		where = test.runsOn
	}
	// A run of every test also vouches that each ran somewhere.
	full := !affected && *pattern == "" && (*on == "" || release)
	if platform := runtime.GOOS + "/" + runtime.GOARCH; platform != "linux/amd64" && slices.ContainsFunc(chosen, contained) {
		return fmt.Errorf("the builders run linux/amd64, and the tests built here are for %s: use -on droplets", platform)
	}

	var dests []string
	if slices.Contains(chosen, macImage) {
		dests, err = destinations(os.Getenv("TEND_E2E_MAC"))
		if err != nil {
			return err
		}
	}

	top, err := checkout()
	if err != nil {
		return err
	}
	var picked []string
	if affected {
		if picked, err = pick(ctx, top, *base, os.Stderr); err != nil {
			return err
		}
		if len(picked) == 0 {
			fmt.Println("the change needs no e2e test")
			return nil
		}
	}
	last, err := lastFull(top, *base)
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
	kept := &fullRun{}
	if full {
		// Now, as the checkout may change during the run.
		if kept.Commit, kept.Tree, err = filesOf(top, dir); err != nil {
			return err
		}
		if last != nil && last.Tree != kept.Tree {
			kept.Since = last.Commit
			if picked, err = pick(ctx, top, kept.Since, io.Discard); err != nil {
				return err
			}
		}
	}
	b := &build{dir: dir}
	defer b.remove()
	if err := b.make(ctx, top); err != nil {
		return err
	}

	var tests []test
	noMac := os.Getenv("TEND_E2E_MAC") == "" && (*on == "" || release)
	without := 0 // tests that would run on a Mac
	for _, t := range b.tests {
		if !match.MatchString(t.name) || affected && !picks(picked, t.name, macImage) {
			continue
		}
		if *on != "" && !release && !slices.ContainsFunc(chosen, t.runsOn) {
			continue
		}
		if t.mac && noMac {
			without++
			if t.family == family(macImage) || affected && !slices.Contains(picked, t.name) {
				continue // it runs nowhere else
			}
		}
		tests = append(tests, t)
	}
	if without > 0 {
		fmt.Printf("%d tests are not run on a Mac: %v\n", without, errNoMac)
	}
	if affected {
		all := where
		where = func(t test, image string) bool { return all(t, image) && picks(picked, t.name, image) }
	}
	timings := load[float64](timingsFile)
	jobs := jobsFor(tests, chosen, where, timings)
	if len(jobs) == 0 {
		return errors.New("no test matches that can run on these images")
	}
	fmt.Printf("%d tests on %d images: %s\n", len(tests), len(chosen), estimate(jobs, *most, len(dests), timings))
	if last != nil {
		fmt.Printf("last full run before the change: %.7s, on %s\n", last.Commit, last.Ended.Format("2 January 15:04"))
	} else {
		fmt.Printf("no full run of %s from before the change is kept: a failure may be older than it\n", *base)
	}
	if *dry {
		return nil
	}

	machines := fleet{}
	if slices.ContainsFunc(jobs, func(j *job) bool { return j.pool == macImage }) {
		macs, err := identifyMacs(ctx, dests)
		if err != nil {
			return err
		}
		machines.macs = make(map[string]macHost)
		dests = nil
		for _, m := range macs {
			if err := mac.Build(ctx, top, m.arch, b.bin()); err != nil {
				return err
			}
			socket, closeFixtures, err := e2e.FixtureSocket(m.dest)
			if err != nil {
				return err
			}
			defer closeFixtures()
			m.build, m.socket = b, socket
			machines.macs[m.dest] = m
			dests = append(dests, m.dest)
		}
	}
	if slices.ContainsFunc(jobs, func(j *job) bool { return j.pool != macImage }) {
		if machines.cloud, err = newCloud(id, dir, b); err != nil {
			return err
		}
	}
	fmt.Println("results:", filepath.Join(dir, "results.jsonl"))
	results, err := os.Create(filepath.Join(dir, "results.jsonl"))
	if err != nil {
		return err
	}
	defer results.Close()

	watching, stopWatching := context.WithCancel(context.Background())
	if machines.cloud != nil {
		go machines.watch(watching)
	}
	r := newRun(machines, jobs, *most, dests, dir, os.Stdout, results)
	start := time.Now()
	stopped := r.run(ctx)
	stopWatching()
	var swept error
	if machines.cloud != nil {
		machines.leaveBuilders()
		swept = sweep(id)
	}
	save(timingsFile, r.timings())
	ok := r.report(tests, full, last, *base, time.Since(start))
	if full && stopped == nil {
		kept.Ended = time.Now()
		if err := kept.keep(id, r, last, picked); err != nil {
			fmt.Fprintln(os.Stderr, "e2e: keep the results:", err)
		}
	}
	switch {
	case swept != nil:
		return swept
	case stopped != nil:
		return stopped
	case !ok:
		return errors.New("the run is not green")
	case full && release && slices.Contains(slices.Collect(maps.Values(r.outcomes())), flaky):
		return errors.New("the run is not green: a release has no flaky tests")
	}
	return nil
}
