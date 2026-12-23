package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ownTag is on every droplet this program makes, and on no other: the account
// also holds machines of other projects. Everything here that finds a droplet
// looks among those with the tag, and everything that deletes one goes through
// destroy or sweep, which refuse any other.
const ownTag = "tend-e2e"

// runTag is on the droplets of one run, beside ownTag.
func runTag(id string) string { return ownTag + "-run-" + id }

const (
	region = "fra1"
	// staleAfter is how old a run's droplet is when its run must be gone: a run
	// that is still going gives one up at useFor.
	staleAfter = 2 * time.Hour
)

// sizes are the droplet sizes to try: a region runs out of one at times, and
// these have the same number of CPUs and memory. Tests took 18 to 36% less time
// on the first than on the second.
var sizes = []string{"s-2vcpu-4gb-amd", "s-2vcpu-4gb", "s-2vcpu-4gb-intel"}

var (
	// errFull is returned when the account holds as many droplets as it may.
	errFull = errors.New("the account's droplet limit is reached")
	// errRefused is returned when DigitalOcean will never make such a droplet,
	// for example because there is no such image.
	errRefused = errors.New("DigitalOcean refuses the droplet")
)

// droplet is a droplet as doctl prints it.
type droplet struct {
	ID       int       `json:"id"`
	Name     string    `json:"name"`
	Tags     []string  `json:"tags"`
	Created  time.Time `json:"created_at"`
	Networks struct {
		V4 []struct {
			Address string `json:"ip_address"`
			Type    string `json:"type"`
		} `json:"v4"`
	} `json:"networks"`
	Image struct {
		Slug string `json:"slug"`
	} `json:"image"`
}

// address is the droplet's public address, empty until it has one.
func (d droplet) address() string {
	for _, n := range d.Networks.V4 {
		if n.Type == "public" {
			return n.Address
		}
	}
	return ""
}

func (d droplet) own() bool { return slices.Contains(d.Tags, ownTag) }

// ofRun reports whether a run made the droplet, as opposed to up.
func (d droplet) ofRun() bool {
	return d.own() && slices.ContainsFunc(d.Tags, func(t string) bool { return strings.HasPrefix(t, runTag("")) })
}

// doctl runs a doctl compute command. doctl repeats a request that the API
// refuses because there were too many.
func doctl(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "doctl", append([]string{"compute", "--http-retry-max", "8"}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// Apart from the terminal: a Ctrl-C must not end a request whose droplet
	// would then be known to nobody.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Run(); err != nil {
		// With -o json the error is on standard output.
		said := strings.Join(strings.Fields(stderr.String()+" "+stdout.String()), " ")
		return nil, fmt.Errorf("doctl compute %s %s: %w: %s", args[0], args[1], err, said)
	}
	return stdout.Bytes(), nil
}

// droplets lists the droplets of this program that have a tag: ownTag, for
// all of them, runTag or builderTag.
func droplets(tag string) ([]droplet, error) {
	out, err := doctl("droplet", "list", "--tag-name", tag, "-o", "json")
	if err != nil {
		return nil, err
	}
	var all []droplet
	if err := json.Unmarshal(out, &all); err != nil {
		return nil, fmt.Errorf("doctl's list of droplets: %w", err)
	}
	return slices.DeleteFunc(all, func(d droplet) bool { return !d.own() || !slices.Contains(d.Tags, tag) }), nil
}

// create makes a droplet of the first of sizes that there is, with ownTag and,
// when it is set, tag.
func create(name, image, tag, key, userData string, sizes []string) (droplet, error) {
	tags := ownTag
	if tag != "" {
		tags += "," + tag
	}
	var err error
	// Without DigitalOcean's agent, which only serves its console, the first
	// boot takes 20 to 90 seconds less.
	for _, size := range sizes {
		var out []byte
		out, err = doctl("droplet", "create", name, "--image", image+"-x64", "--size", size, "--region", region,
			"--ssh-keys", key, "--tag-names", tags, "--user-data", userData, "--droplet-agent=false", "-o", "json")
		if err == nil {
			var made []droplet
			if err := json.Unmarshal(out, &made); err != nil || len(made) != 1 {
				return droplet{}, fmt.Errorf("doctl made %d droplets for %s: %v", len(made), name, err)
			}
			return made[0], nil
		}
		if strings.Contains(err.Error(), "exceed your droplet limit") {
			return droplet{}, errFull
		}
		if !strings.Contains(err.Error(), "not available in this region") {
			if strings.Contains(err.Error(), ": 422 ") {
				err = fmt.Errorf("%w: %w", errRefused, err)
			}
			break
		}
	}
	return droplet{}, err
}

// destroy deletes droplets of this program, by ID.
func destroy(ds ...droplet) error {
	args := []string{"droplet", "delete", "--force"}
	for _, d := range ds {
		if !d.own() {
			return fmt.Errorf("droplet %s (%d) is not this program's: it has no tag %s", d.Name, d.ID, ownTag)
		}
		args = append(args, strconv.Itoa(d.ID))
	}
	if len(ds) == 0 {
		return nil
	}
	_, err := doctl(args...)
	return err
}

// sweep deletes every droplet of a run and waits until none is left.
func sweep(id string) error {
	if id == "" {
		return errors.New("no run to delete the droplets of")
	}
	var err error
	for try := range 10 {
		if try > 1 {
			time.Sleep(5 * time.Second)
		}
		var left []droplet
		if left, err = droplets(runTag(id)); err != nil {
			continue
		}
		if len(left) == 0 {
			return nil
		}
		// One request, however many there are.
		if _, err = doctl("droplet", "delete", "--force", "--tag-name", runTag(id)); err == nil {
			err = fmt.Errorf("%d droplets are still there", len(left))
		}
	}
	return fmt.Errorf("delete the droplets of run %s: %w; e2e reap deletes them once they are %s old", id, err, staleAfter)
}

// reap deletes the droplets of runs that ended without doing so, the builders
// that no run has used for a while, and what dead runs built.
func reap(now time.Time) error {
	all, err := droplets(ownTag)
	if err == nil {
		fmt.Printf("%d droplets have the tag %s\n", len(all), ownTag)
		err = errors.Join(destroyStale(all, now), reapBuilders(all, now))
	}
	return errors.Join(err, reapBuilds())
}

// stale picks the droplets of runs that must be over.
func stale(all []droplet, now time.Time) []droplet {
	return slices.DeleteFunc(slices.Clone(all), func(d droplet) bool { return !d.ofRun() || now.Sub(d.Created) < staleAfter })
}

func destroyStale(all []droplet, now time.Time) error {
	old := stale(all, now)
	for _, d := range old {
		fmt.Printf("deleting %s, made %s ago\n", d.Name, now.Sub(d.Created).Round(time.Minute))
	}
	return destroy(old...)
}
