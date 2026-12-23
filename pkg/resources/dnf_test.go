package resources

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestDnfLocked(t *testing.T) {
	for _, tc := range []struct{ out, want string }{
		{"RPMDB already locked by 24\n  The application with PID 24 is: dnf\n", "RPMDB already locked by 24"},
		{"Last metadata expiration check: 0:01:02 ago.\nmetadata already locked by 7\n", "metadata already locked by 7"},
		{"cachedir already locked by 31", "cachedir already locked by 31"},
		{"log already locked by 9\n", "log already locked by 9"},
		{"clean command already locked\n", "clean command already locked"},
		{"Waiting for process with pid 24 to finish.\n", ""},
		{"Error: Unable to find a match: x\n", ""},
		{"No match for argument: tend-test-missing\nError: Unable to find a match: tend-test-missing\n", ""},
		{"", ""},
	} {
		if got := dnfLocked(tc.out); got != tc.want {
			t.Errorf("dnfLocked(%q) = %q, want %q", tc.out, got, tc.want)
		}
	}
}

func TestParseRPMQuery(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		want      []string
	}{
		{"tend-test", "tend-test\t0\t1.0\t1\n", []string{"1.0-1"}},
		{"tend-test", "tend-test\t1\t2.0\t1\n", []string{"1:2.0-1"}},
		// rpm matched a label: tt-1.0-1 is the package tt, not tt-1.0-1.
		{"tt-1.0-1", "tt\t0\t1.0\t1\n", nil},
		// Multilib: one EVR for both arches.
		{"zlib", "zlib\t0\t1.2.11\t40.el9\nzlib\t0\t1.2.11\t40.el9\n", []string{"1.2.11-40.el9"}},
		// Installonly kernels, sorted.
		{"kernel", "kernel\t0\t5.14.0\t70.13.1.el9_0\nkernel\t0\t5.14.0\t503.14.1.el9_5\nkernel\t0\t5.14.0\t427.13.1.el9_4\n",
			[]string{"5.14.0-427.13.1.el9_4", "5.14.0-503.14.1.el9_5", "5.14.0-70.13.1.el9_0"}},
		// Other lines, such as warnings, are ignored.
		{"gh", "warning: Found bdb_ro Packages database while attempting sqlite backend\ngh\t0\t2.83.1\t1\n", []string{"2.83.1-1"}},
		{"gh", "", nil},
	} {
		if got := parseRPMQuery(tc.out, tc.name); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseRPMQuery(%q, %q) = %q, want %q", tc.out, tc.name, got, tc.want)
		}
	}
}

func TestIsDnf5(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"dnf5", "dnf-3", "dnf"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"fedora": "dnf5", "el": "dnf-3", "chain": "fedora"} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]bool{"fedora": true, "chain": true, "dnf5": true, "el": false, "dnf": false, "missing": false} {
		if got := isDnf5(filepath.Join(dir, name)); got != want {
			t.Errorf("isDnf5(%s) = %v", name, got)
		}
	}
}

// TestFcntlLockHelper is not a test: holdLock runs the test binary as a
// process that, in this function, holds an fcntl lock on a file until its
// standard input closes.
func TestFcntlLockHelper(t *testing.T) {
	path := os.Getenv("TEND_TEST_FCNTL_LOCK")
	if path == "" {
		return
	}
	typ := int16(syscall.F_WRLCK)
	if os.Getenv("TEND_TEST_FCNTL_TYPE") == "read" {
		typ = syscall.F_RDLCK
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &syscall.Flock_t{Type: typ, Whence: io.SeekStart}); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println("locked")
	io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// holdLock starts a process that holds an fcntl lock on path, a read lock
// or a write lock, and returns its pid and a func that ends it.
func holdLock(t *testing.T, path string, read bool) (pid int, release func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestFcntlLockHelper$")
	cmd.Env = append(os.Environ(), "TEND_TEST_FCNTL_LOCK="+path)
	if read {
		cmd.Env = append(cmd.Env, "TEND_TEST_FCNTL_TYPE=read")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(func() {
		stdin.Close()
		cmd.Wait()
	})
	t.Cleanup(release)
	if line, _ := bufio.NewReader(stdout).ReadString('\n'); line != "locked\n" {
		t.Fatalf("lock helper: %q", line)
	}
	return cmd.Process.Pid, release
}

func TestFcntlWriter(t *testing.T) {
	dir := t.TempDir()
	if _, locked, err := fcntlWriter(filepath.Join(dir, "missing")); locked || err != nil {
		t.Fatalf("missing: locked %v, err %v", locked, err)
	}
	path := filepath.Join(dir, "system-repo.lock")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, locked, err := fcntlWriter(path); locked || err != nil {
		t.Fatalf("free: locked %v, err %v", locked, err)
	}

	_, release := holdLock(t, path, true)
	if _, locked, err := fcntlWriter(path); locked || err != nil {
		t.Fatalf("read-locked: locked %v, err %v", locked, err)
	}
	release()

	pid, release := holdLock(t, path, false)
	got, locked, err := fcntlWriter(path)
	if !locked || err != nil || got != pid {
		t.Fatalf("write-locked: pid %d (want %d), locked %v, err %v", got, pid, locked, err)
	}
	comm, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := processName(pid), strings.TrimSpace(string(comm))+" (pid "+strconv.Itoa(pid)+")"; got != want {
		t.Errorf("processName = %q, want %q", got, want)
	}
	release()
	if _, locked, err := fcntlWriter(path); locked || err != nil {
		t.Fatalf("released: locked %v, err %v", locked, err)
	}

	if got := processName(0); got != "another process" {
		t.Errorf("processName(0) = %q", got)
	}
	if got := processName(1 << 30); got != "another process" {
		t.Errorf("processName of no process = %q", got)
	}
}

// fakeTool writes an executable shell script named name in dir, which is
// first on PATH, and returns the file its arguments are logged to, a line
// per run.
func fakeTool(t *testing.T, dir, name, body string) (argsLog string) {
	t.Helper()
	argsLog = filepath.Join(dir, name+".args")
	script := "#!/bin/sh\necho \"$*\" >> " + argsLog + "\nn=$(wc -l < " + argsLog + ")\n" + body
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return argsLog
}

func onPath(t *testing.T, dir string) {
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// offPath takes the command name off PATH, a fake one and the machine's own,
// and leaves the others: a directory that holds it gives way to one with
// links to the rest, as /usr/bin has it beside the commands a test needs.
func offPath(t *testing.T, name string) {
	t.Helper()
	dirs := filepath.SplitList(os.Getenv("PATH"))
	for i, dir := range dirs {
		if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		dirs[i] = t.TempDir()
		for _, e := range entries {
			if e.Name() == name {
				continue
			}
			if err := os.Symlink(filepath.Join(dir, e.Name()), filepath.Join(dirs[i], e.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("PATH", strings.Join(dirs, string(os.PathListSeparator)))
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestDnf(t *testing.T) {
	shortBusyInterval(t, 10*time.Millisecond)

	t.Run("dnf 4 runs again while a lock is held", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		args := fakeTool(t, dir, "dnf", `if [ "$n" -le 2 ]; then echo "RPMDB already locked by 4242"; echo "  The application with PID 4242 is: dnf"; exit 200; fi
echo Complete!
`)
		var logs []string
		c := busyCtx(context.Background(), &logs)
		out, err := dnf(c, "install", "tend-test")
		if err != nil || out != "Complete!\n" {
			t.Fatalf("out %q, err %v", out, err)
		}
		want := "-y --setopt=exit_on_lock=True install tend-test"
		if got := readLines(t, args); !reflect.DeepEqual(got, []string{want, want, want}) {
			t.Fatalf("runs %q", got)
		}
		if !reflect.DeepEqual(logs, []string{"waiting: RPMDB already locked by 4242"}) {
			t.Fatalf("logs %q", logs)
		}
	})

	t.Run("dnf 4 fails at once for other errors", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		args := fakeTool(t, dir, "dnf", "echo 'No match for argument: tend-test-missing'; exit 1\n")
		var logs []string
		out, err := dnf(busyCtx(context.Background(), &logs), "install", "tend-test-missing")
		if err == nil || !strings.Contains(out, "No match for argument") || len(readLines(t, args)) != 1 || len(logs) != 0 {
			t.Fatalf("out %q, err %v, logs %q", out, err, logs)
		}
	})

	t.Run("dnf5 is not started while the system repository is write-locked", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		args := fakeTool(t, dir, "dnf5", "echo Complete!\n")
		if err := os.Symlink("dnf5", filepath.Join(dir, "dnf")); err != nil {
			t.Fatal(err)
		}
		old := dnf5Lock
		dnf5Lock = filepath.Join(dir, "system-repo.lock")
		t.Cleanup(func() { dnf5Lock = old })
		pid, release := holdLock(t, dnf5Lock, false)
		holder := processName(pid)

		// The lock goes once tend has said it waits for it.
		var logs []string
		c := &resource.Ctx{Context: context.Background(), Log: func(m string) {
			logs = append(logs, m)
			release()
		}}
		if !dnf5(c) {
			t.Fatal("dnf5 not detected")
		}
		out, err := dnf(c, "install", "tend-test")
		if err != nil || out != "Complete!\n" {
			t.Fatalf("out %q, err %v", out, err)
		}
		if got := readLines(t, args); !reflect.DeepEqual(got, []string{"-y install tend-test"}) {
			t.Fatalf("runs %q", got)
		}
		if want := []string{"waiting: the system repository is locked by " + holder}; !reflect.DeepEqual(logs, want) || !strings.Contains(holder, " (pid ") {
			t.Fatalf("logs %q, want %q", logs, want)
		}
	})

	t.Run("dnf5 still locked when the run is cancelled", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		args := fakeTool(t, dir, "dnf5", "echo Complete!\n")
		if err := os.Symlink("dnf5", filepath.Join(dir, "dnf")); err != nil {
			t.Fatal(err)
		}
		old := dnf5Lock
		dnf5Lock = filepath.Join(dir, "system-repo.lock")
		t.Cleanup(func() { dnf5Lock = old })
		pid, _ := holdLock(t, dnf5Lock, false)

		// A run cancelled while it waits: one look at the lock, and dnf5
		// never runs. The error says what it waited for.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var logs []string
		out, err := dnf(busyCtx(ctx, &logs), "install", "tend-test")
		held := "the system repository is locked by " + processName(pid)
		if out != "" || err == nil || err.Error() != "dnf: "+held {
			t.Fatalf("out %q, err %v", out, err)
		}
		if !reflect.DeepEqual(logs, []string{"waiting: " + held}) {
			t.Fatalf("logs %q", logs)
		}
		if _, err := os.Stat(args); !os.IsNotExist(err) {
			t.Fatalf("dnf5 ran: %v", err)
		}
	})

	t.Run("makecache runs once per run, again when forced", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		args := fakeTool(t, dir, "dnf", "")
		var logs []string
		c := busyCtx(context.Background(), &logs)
		for _, force := range []bool{false, false, true} {
			if err := dnfMakecache(c, force); err != nil {
				t.Fatal(err)
			}
		}
		want := "-y --setopt=exit_on_lock=True makecache --refresh"
		if got := readLines(t, args); !reflect.DeepEqual(got, []string{want, want}) {
			t.Fatalf("runs %q", got)
		}
		if !reflect.DeepEqual(logs, []string{"dnf makecache", "dnf makecache"}) {
			t.Fatalf("logs %q", logs)
		}
	})
}

func TestRPMInstalled(t *testing.T) {
	dir := t.TempDir()
	onPath(t, dir)
	args := fakeTool(t, dir, "rpm", `case "$4" in
tend-test) printf 'tend-test\t0\t1.0\t2\ntend-test\t0\t1.0\t2\n' ;;
epoch) printf 'epoch\t2\t1.0\t3\n' ;;
tt-1.0-1) printf 'tt\t0\t1.0\t1\n' ;;
broken) echo 'error: rpmdb: damaged header #42 retrieved -- skipping.'; exit 1 ;;
*) echo "package $4 is not installed"; exit 1 ;;
esac
`)
	c := busyCtx(context.Background(), new([]string))
	for _, tc := range []struct {
		name, evr string
		ok        bool
	}{
		{"tend-test", "1.0-2", true},
		{"epoch", "2:1.0-3", true},
		{"tt-1.0-1", "", false},
		{"tend-test-missing", "", false},
	} {
		evr, ok, err := rpmInstalled(c, tc.name)
		if evr != tc.evr || ok != tc.ok || err != nil {
			t.Errorf("rpmInstalled(%s) = %q, %v, %v", tc.name, evr, ok, err)
		}
	}
	if _, _, err := rpmInstalled(c, "broken"); err == nil || !strings.Contains(err.Error(), "damaged header") {
		t.Errorf("broken: %v", err)
	}
	if got := readLines(t, args)[0]; got != "-q --qf "+rpmQueryFormat[:len(rpmQueryFormat)-1] {
		t.Errorf("args %q", got)
	}
}
