package resources

import (
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/unix"
)

// asWalkUID runs the command after it as walkUID, in a shell.
// macOS's chroot starts no program of the system's.
const asWalkUID = `/usr/bin/perl -e '$( = 12345; $) = "12345 12345"; $< = $> = 12345; exec @ARGV'`

// hostLinks are links of the host's own, by where they lead.
var hostLinks = map[string]string{"/etc/hosts": "/private/etc/hosts", "/var/db/tend-x": "/private/var/db/tend-x", "/ETC/../var/run": "/private/var/run"}

// rootsDir is a directory that only root can change, as is all above it.
func rootsDir(t *testing.T) string {
	t.Helper()
	const dir = "/opt/tend-e2e/unit"
	must(t, os.MkdirAll(dir, 0o755))
	return dir
}

// exchange swaps what is at two paths.
func exchange(a, b string) error {
	return unix.RenameatxNp(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_SWAP)
}

// allow adds an entry to the ACL of what is at path, as chmod +a takes it.
func allow(t *testing.T, path, entry string) {
	t.Helper()
	if out, err := exec.Command("chmod", "+a", entry, path).CombinedOutput(); err != nil {
		t.Fatalf("chmod +a %s: %v: %s", entry, err, out)
	}
}

// letUserWrite gives a user the directory at path to write, by an ACL, and
// returns what tend says of it.
func letUserWrite(t *testing.T, path string) string {
	t.Helper()
	allow(t, path, "nobody allow add_file")
	return "an ACL lets others change"
}
