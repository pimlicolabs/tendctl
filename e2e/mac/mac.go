// Package mac is what the e2e tests and their runner share about the Macs
// they run on. These hosts live beyond a run and people use them too.
package mac

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// LockFD is the descriptor at which a process of a test finds the lock that the
// runner took for it.
const LockFD = 3

// Lock waits until no other test runs on the Mac, of this run or another one on
// this machine. The Mac is the caller's until the file is closed, by each process
// that has it open.
func Lock(ctx context.Context, id string) (*os.File, error) {
	if !uuid.MatchString(id) {
		return nil, fmt.Errorf("invalid Mac hardware UUID %q", id)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(cache, "tend-e2e")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "mac-"+id+".lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		return f, nil
	}
	fmt.Fprintln(os.Stderr, "waiting for the Mac: something else runs on it")
	locked := make(chan error, 1)
	go func() { locked <- syscall.Flock(int(f.Fd()), syscall.LOCK_EX) }()
	select {
	case err := <-locked:
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
		}
		return f, nil
	case <-ctx.Done():
		go func() { <-locked; f.Close() }()
		return nil, context.Cause(ctx)
	}
}

// StateDir is where the tests' tend keeps its state on the Mac, instead of in
// /var/lib/tend: what a person applies there is not in it, and no test removes
// that.
const StateDir = "/var/lib/tend-e2e"

// binary is what Build names the tend it makes, after its platform.
const binary = "tend-darwin-"

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Identify returns the hardware UUID and Go architecture. Two SSH aliases or
// accounts can reach the same Mac and must take the same lock.
func Identify(ctx context.Context, dest string) (id, arch string, err error) {
	if strings.Contains(dest, ",") || strings.HasPrefix(dest, "-") {
		return "", "", fmt.Errorf("expected one SSH destination, got %q", dest)
	}
	const probe = `uname -sm && /usr/sbin/ioreg -rd1 -c IOPlatformExpertDevice | /usr/bin/awk -F '"' '/"IOPlatformUUID"/ {print $4}'`
	out, err := exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", dest, probe).Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && len(exit.Stderr) > 0 {
			return "", "", fmt.Errorf("reach the Mac %s: %w: %s", dest, err, strings.TrimSpace(string(exit.Stderr)))
		}
		return "", "", fmt.Errorf("reach the Mac %s: %w", dest, err)
	}
	system, value, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	switch system {
	case "Darwin arm64":
		arch = "arm64"
	case "Darwin x86_64":
		arch = "amd64"
	default:
		return "", "", fmt.Errorf("%s is no Mac: uname says %q", dest, system)
	}
	id = strings.ToLower(strings.TrimSpace(value))
	if !uuid.MatchString(id) {
		return "", "", fmt.Errorf("cannot read the hardware UUID of %s", dest)
	}
	return id, arch, nil
}

// Build builds tend in the run's directory, once per architecture. Its state
// on the Mac is in StateDir.
func Build(ctx context.Context, top, arch, dir string) error {
	if _, err := os.Stat(filepath.Join(dir, binary+arch)); err == nil {
		return nil
	}
	build := exec.CommandContext(ctx, "go", "build", "-ldflags", "-X github.com/pimlicolabs/tendctl/pkg/state.DefaultDir="+StateDir, "-o", filepath.Join(dir, binary+arch), "./cmd/tend")
	build.Dir = top
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=darwin", "GOARCH="+arch)
	if out, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("build tend for the Mac: %w\n%s", err, out)
	}
	return nil
}

// Binaries are what Build made in dir, by platform, such as "darwin/arm64".
func Binaries(dir string) (map[string]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, binary+"*"))
	built := map[string]string{}
	for _, f := range files {
		built["darwin/"+strings.TrimPrefix(filepath.Base(f), binary)] = f
	}
	return built, err
}
