package resources

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// dnfLockWait is how long a dnf command waits for another dnf, dnf5,
// PackageKit or dnf-makecache run to release its locks.
const dnfLockWait = 10 * time.Minute

// dnf5Lock is the file dnf5 locks for the system repository: an fcntl write
// lock while a command that may run a transaction is running, also while it
// waits at its prompt. A var so tests can point it elsewhere.
var dnf5Lock = "/var/lib/dnf/system-repo.lock"

// dnf runs dnf -y with args through retryBusy: while another process
// holds a lock it needs, it runs again every 5 seconds, until
// dnfLockWait has passed since the first try. It returns the combined
// output and error of the last try.
//
// dnf 4 waits for another dnf without bound; with exit_on_lock it fails at
// once, printing "<lock> already locked by <pid>" (dnfLocked). dnf5 ignores
// exit_on_lock and has no other way to fail fast, so tend does not start it
// while another process write-locks the system repository (dnf5Holder). A
// lock taken between that check and dnf5's start makes dnf5 wait on its
// own: the window is the time it takes to start a process.
//
// Once started, dnf finishes a transaction though the run is stopped:
// interrupted, dnf 4 cuts short a package's script and still succeeds, and
// dnf5 leaves half of the transaction.
func dnf(c *resource.Ctx, args ...string) (string, error) {
	finish := !slices.Contains(args, "makecache")
	if dnf5(c) {
		held := ""
		return retryBusy(c, dnfLockWait, func(time.Duration) (string, error) {
			var err error
			if held, err = dnf5Holder(); err != nil {
				return "", err
			}
			if held != "" {
				return "", fmt.Errorf("dnf: %s", held)
			}
			return c.Run(resource.Command{Name: "dnf", Args: append([]string{"-y"}, args...), Finish: finish})
		}, func(string) string { return held })
	}
	return retryBusy(c, dnfLockWait, func(time.Duration) (string, error) {
		return c.Run(resource.Command{Name: "dnf", Args: append([]string{"-y", "--setopt=exit_on_lock=True"}, args...), Finish: finish})
	}, dnfLocked)
}

// dnfLocked returns the line of dnf 4's output that says another process
// holds one of its locks, trimmed, such as "RPMDB already locked by 4242",
// or "".
func dnfLocked(out string) string {
	for line := range strings.Lines(out) {
		if strings.Contains(line, " already locked") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// errNotDnf5 is dnf5's answer, kept for the run, when dnf is not dnf5.
var errNotDnf5 = errors.New("dnf is not dnf5")

// dnf5 reports whether dnf is dnf5, decided once per run: /usr/bin/dnf
// links to dnf5 on Fedora, to dnf-3 on EL.
func dnf5(c *resource.Ctx) bool {
	return c.Once("dnf is dnf5", func() error {
		path, err := exec.LookPath("dnf")
		if err != nil || !isDnf5(path) {
			return errNotDnf5
		}
		return nil
	}) == nil
}

// isDnf5 reports whether the dnf at path resolves to a program named dnf5.
func isDnf5(path string) bool {
	real, err := filepath.EvalSymlinks(path)
	return err == nil && filepath.Base(real) == "dnf5"
}

// dnf5Holder says who write-locks dnf5's system repository, as
// "the system repository is locked by dnf (pid 4242)", or "" when nobody
// does. Read locks are ignored: dnf5 waits for those itself, briefly.
func dnf5Holder() (string, error) {
	pid, locked, err := fcntlWriter(dnf5Lock)
	if err != nil || !locked {
		return "", err
	}
	return "the system repository is locked by " + processName(pid), nil
}

// fcntlWriter reports whether a process holds an fcntl write lock on the
// file at path, one that would keep a read lock from being placed, and its
// pid: 0 when the kernel cannot tell, as for a process in another pid
// namespace or an open file description lock. A missing file holds no lock.
// It opens the file read-only: F_GETLK needs no write access.
func fcntlWriter(path string) (pid int, locked bool, err error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	lk := syscall.Flock_t{Type: syscall.F_RDLCK, Whence: io.SeekStart}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lk); err != nil {
		return 0, false, fmt.Errorf("lock of %s: %w", path, err)
	}
	if lk.Type == syscall.F_UNLCK {
		return 0, false, nil
	}
	return max(int(lk.Pid), 0), true, nil
}

// processName names a process as "<comm> (pid <pid>)", or "another
// process" when its pid is unknown or its name unreadable.
func processName(pid int) string {
	if pid > 0 {
		if comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); err == nil {
			return fmt.Sprintf("%s (pid %d)", strings.TrimSpace(string(comm)), pid)
		}
	}
	return "another process"
}

// dnfMakecache runs dnf makecache --refresh once per run, before the
// first install, or again when force is set.
func dnfMakecache(c *resource.Ctx, force bool) error {
	refresh := func() error {
		c.Logf("dnf makecache")
		_, err := dnf(c, "makecache", "--refresh")
		return err
	}
	ran := false
	err := c.Once("dnf makecache", func() error {
		ran = true
		return refresh()
	})
	if err == nil && force && !ran {
		err = refresh()
	}
	return err
}

// rpmQueryFormat is the query format parseRPMQuery reads.
const rpmQueryFormat = "%{NAME}\t%{EPOCHNUM}\t%{VERSION}\t%{RELEASE}\n"

// rpmInstalled reports whether a package named name is installed, and
// evr: the distinct [epoch:]version-release of its installed instances
// (several arches of a multilib package, or installonly versions such as
// kernels), epoch 0 omitted, sorted and joined by spaces.
func rpmInstalled(c *resource.Ctx, name string) (evr string, ok bool, err error) {
	out, err := c.Run(resource.Command{Name: "rpm", Args: []string{"-q", "--qf", rpmQueryFormat, name}})
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && rpmNotInstalled(out, name) {
			return "", false, nil
		}
		return "", false, err
	}
	evrs := parseRPMQuery(out, name)
	return strings.Join(evrs, " "), len(evrs) > 0, nil
}

// rpmNotInstalled reports whether rpm -q's output says name is not
// installed.
func rpmNotInstalled(out, name string) bool {
	for line := range strings.Lines(out) {
		if strings.TrimSpace(line) == "package "+name+" is not installed" {
			return true
		}
	}
	return false
}

// parseRPMQuery reads rpm -q's lines in rpmQueryFormat and returns the
// EVRs of the packages named name, as "E:V-R", or "V-R" for epoch 0,
// deduplicated and sorted. Lines of other packages are dropped: rpm also
// matches a label, so querying "tt-1.0-1" finds the package tt. Lines in
// another format, such as warnings, are ignored.
func parseRPMQuery(out, name string) []string {
	var evrs []string
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		if len(f) != 4 || f[0] != name {
			continue
		}
		evr := f[2] + "-" + f[3]
		if f[1] != "0" && f[1] != "" {
			evr = f[1] + ":" + evr
		}
		evrs = append(evrs, evr)
	}
	slices.Sort(evrs)
	return slices.Compact(evrs)
}
