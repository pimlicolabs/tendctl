package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	// staleAfter is how old a run's droplet is when its run must be gone.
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
	if err := cmd.Run(); err != nil {
		// With -o json the error is on standard output.
		said := strings.Join(strings.Fields(stderr.String()+" "+stdout.String()), " ")
		return nil, fmt.Errorf("doctl compute %s %s: %w: %s", args[0], args[1], err, said)
	}
	return stdout.Bytes(), nil
}

// droplets lists the droplets of this program, those of a run when id is set.
func droplets(id string) ([]droplet, error) {
	tag := ownTag
	if id != "" {
		tag = runTag(id)
	}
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

// create makes a droplet, for a run when id is set.
func create(name, image, id, key, userData string) (droplet, error) {
	tags := ownTag
	if id != "" {
		tags += "," + runTag(id)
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
		if left, err = droplets(id); err != nil {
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

// reap deletes the droplets of runs that ended without doing so, and what
// those runs built.
func reap(now time.Time) error {
	all, err := droplets("")
	if err != nil {
		return err
	}
	stale := slices.DeleteFunc(all, func(d droplet) bool { return !d.ofRun() || now.Sub(d.Created) < staleAfter })
	for _, d := range stale {
		fmt.Printf("deleting %s, made %s ago\n", d.Name, now.Sub(d.Created).Round(time.Minute))
	}
	runs, err := cacheDir("runs")
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(runs)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) >= staleAfter {
			(&build{dir: filepath.Join(runs, e.Name())}).remove()
		}
	}
	return destroy(stale...)
}
