package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Droplets made by up, to work on by hand. They carry neither a run's tag nor
// the builders', so only down deletes them.

// byHand finds the droplet that up made with a name.
func byHand(name string) (droplet, bool, error) {
	all, err := droplets(ownTag)
	i := slices.IndexFunc(all, func(d droplet) bool { return d.Name == name && !d.ofRun() && !d.builder() })
	if err != nil || i < 0 {
		return droplet{}, false, err
	}
	return all[i], true, nil
}

// up makes a droplet, or finds the one of that name, waits until it is ready
// and prints its address, and on standard error how to run tests on it.
func up(ctx context.Context, name, image string) error {
	if !regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`).MatchString(name) {
		return fmt.Errorf("%q does not make a host name: use lowercase letters, digits and dashes", name)
	}
	l, err := newLogin()
	if err != nil {
		return err
	}
	dir, err := loginDir()
	if err != nil {
		return err
	}
	d, found, err := byHand(name)
	if err != nil {
		return err
	}
	if !found {
		key, err := l.register()
		if err != nil {
			return err
		}
		userData, err := l.userData(image)
		if err != nil {
			return err
		}
		if d, err = create(name, image, "", key, userData, sizes); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "made droplet %s (%d)\n", name, d.ID)
	}
	ctx, cancel := context.WithTimeout(ctx, bootLimit)
	defer cancel()
	for d.address() == "" {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s has no address: %w", name, ctx.Err())
		case <-time.After(3 * time.Second):
		}
		if again, ok, err := byHand(name); err == nil && ok {
			d = again
		}
	}
	knownHosts := filepath.Join(dir, name+".known_hosts")
	if err := l.boot(ctx, d.address(), knownHosts); err != nil {
		return err
	}
	fmt.Println(d.address())
	fmt.Fprintf(os.Stderr, `run tests on it with:
TEND_E2E=1 TEND_E2E_IMAGES=none TEND_E2E_SSH=dev@%s \
  TEND_E2E_SSH_OPTIONS="%s" \
  TEND_E2E_SUDO_PASSWORD=$(cat %s) \
  go test -count=1 -timeout 0 ./e2e/ -run '^TestFileLifecycle$'
`, d.address(), strings.Join(l.options(knownHosts), " "), filepath.Join(dir, "password"))
	return nil
}

// ip prints the address of a droplet that up made.
func ip(name string) error {
	d, found, err := byHand(name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("no droplet %s; e2e list shows those there are", name)
	}
	fmt.Println(d.address())
	return nil
}

// down deletes a droplet that up made.
func down(name string) error {
	d, found, err := byHand(name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("no droplet %s that up made; e2e list shows those there are", name)
	}
	if err := destroy(d); err != nil {
		return err
	}
	if dir, err := loginDir(); err == nil {
		if err := os.Remove(filepath.Join(dir, name+".known_hosts")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	fmt.Fprintln(os.Stderr, "deleted", name)
	return nil
}

// list prints every droplet of this program.
func list() error {
	all, err := droplets(ownTag)
	for _, d := range all {
		what := "by hand"
		switch {
		case d.ofRun():
			what = "of a run"
		case d.builder():
			what = "builder"
		}
		fmt.Println(d.Name, d.Image.Slug, d.address(), what, time.Since(d.Created).Round(time.Minute))
	}
	return err
}
