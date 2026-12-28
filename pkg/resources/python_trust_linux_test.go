package resources

import (
	"os"
	"os/user"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

// inRoot runs do on a thread of its own whose / is dir.
func inRoot(t *testing.T, dir string, do func()) {
	t.Helper()
	// It keeps its first answer for the whole process, and dir has no users.
	_, err := user.Current()
	must(t, err)
	done := make(chan error)
	var run func()
	run = func() {
		// Never unlocked, so the thread ends with this, unless it is the first of
		// the process, whose / is also /proc/self's: that one only waits.
		runtime.LockOSThread()
		if unix.Gettid() == unix.Getpid() {
			go run()
			select {}
		}
		err := unix.Unshare(unix.CLONE_FS)
		if err == nil {
			if err = unix.Chroot(dir); err == nil {
				do()
			}
		}
		done <- err
	}
	go run()
	if err := <-done; err == unix.EPERM {
		t.Skip("needs to unshare, which a container may forbid")
	} else if err != nil {
		t.Fatal(err)
	}
}

// Who can change / can put another directory in place of each one in it.
func TestOthersWayFromRoot(t *testing.T) {
	testGroups(t)
	for name, tc := range map[string]struct {
		change func(dir string) error
		want   string
	}{
		"root's":       {func(string) error { return nil }, ""},
		"a user's":     {func(dir string) error { return os.Chown(dir, walkUID, 0) }, "12345 owns /"},
		"for everyone": {func(dir string) error { return os.Chmod(dir, 0o777) }, "every user can write /"},
		"sticky":       {func(dir string) error { return os.Chmod(dir, 0o777|os.ModeSticky) }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := strict(t)
			mkTree(t, dir, "opt/venv/pyvenv.cfg", "opt/link>/opt/venv", "opt/up>../../opt")
			must(t, tc.change(dir))
			for _, path := range []string{"/opt/venv", "/opt/link/pyvenv.cfg", "/opt/up/venv"} {
				var got string
				var err error
				inRoot(t, dir, func() { got, err = new(othersCheck).way(path) })
				if err != nil || got != tc.want {
					t.Errorf("%s: %q, %v, want %q", path, got, err, tc.want)
				}
			}
		})
	}
}
