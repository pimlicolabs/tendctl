package resources

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestAptLocked(t *testing.T) {
	for _, tc := range []struct{ out, want string }{
		// apt-get's own locks.
		{"E: Could not get lock /var/lib/apt/lists/lock. It is held by process 4242 (perl)\n",
			"Could not get lock /var/lib/apt/lists/lock. It is held by process 4242 (perl)"},
		{"Reading package lists...\nE: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 4242 (apt-get)\nE: Unable to acquire the dpkg frontend lock (/var/lib/dpkg/lock-frontend), is another process using it?",
			"Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 4242 (apt-get)"},
		// dpkg's, as apt-mark passes them on: dpkg 1.21 and 1.22.6, then
		// 1.22.22 and 1.23, for the frontend and the database lock.
		{"dpkg: error: dpkg frontend lock was locked by another process with pid 4242\nNote: removing the lock file is always wrong, and can end up damaging the\nlocked area and the entire system. See <https://wiki.debian.org/Teams/Dpkg/FAQ#db-lock>.\nE: Executing dpkg failed. Are you root?\n",
			"dpkg: error: dpkg frontend lock was locked by another process with pid 4242"},
		{"dpkg: error: dpkg database lock was locked by another process with pid 4242\n",
			"dpkg: error: dpkg database lock was locked by another process with pid 4242"},
		{"dpkg: error: dpkg frontend lock was locked by /usr/bin/perl process with pid 4242\nE: Executing dpkg failed. Are you root?",
			"dpkg: error: dpkg frontend lock was locked by /usr/bin/perl process with pid 4242"},
		{"dpkg: error: dpkg database lock was locked by /usr/bin/perl process with pid 4242",
			"dpkg: error: dpkg database lock was locked by /usr/bin/perl process with pid 4242"},
		// debconf's, for its config and passwords databases.
		{"debconf: DbDriver \"config\": /var/cache/debconf/config.dat is locked by another process: Resource temporarily unavailable\n",
			"debconf: DbDriver \"config\": /var/cache/debconf/config.dat is locked by another process: Resource temporarily unavailable"},
		{"debconf: DbDriver \"passwords\": /var/cache/debconf/passwords.dat is locked by another process: Resource temporarily unavailable",
			"debconf: DbDriver \"passwords\": /var/cache/debconf/passwords.dat is locked by another process: Resource temporarily unavailable"},
		// Failures that are no lock.
		{"E: Held packages were changed and -y was used without --allow-change-held-packages.\n", ""},
		{"E: Unable to locate package tend-nope\n", ""},
		{"dpkg: error: cannot access archive '/tmp/x.deb': No such file or directory\n", ""},
		{"debconf: unable to initialize frontend: Dialog\ndebconf: (TERM is not set, so the dialog frontend is not usable.)\n", ""},
		{"debconf: DbDriver \"config\": could not write /var/cache/debconf/config.dat-new: Permission denied\n", ""},
		{"", ""},
	} {
		if got := aptLocked(tc.out); got != tc.want {
			t.Errorf("aptLocked(%q)\n got %q\nwant %q", tc.out, got, tc.want)
		}
	}
}

func TestAptRun(t *testing.T) {
	shortBusyInterval(t, 10*time.Millisecond)
	var logs []string
	c := busyCtx(context.Background(), &logs)

	// The command gets DEBIAN_FRONTEND after its own Env, and the seconds
	// left of aptLockWait.
	var waits []int
	out, err := aptRun(c, func(wait int) resource.Command {
		waits = append(waits, wait)
		return resource.Command{Name: "sh", Args: []string{"-c", `printf '%s %s' "$DEBIAN_FRONTEND" "$X"`}, Env: []string{"X=y"}}
	})
	if err != nil || out != "noninteractive y" {
		t.Fatalf("out %q, err %v", out, err)
	}
	if len(waits) != 1 || waits[0] < int(aptLockWait.Seconds())-60 || waits[0] > int(aptLockWait.Seconds()) {
		t.Fatalf("waits %v", waits)
	}

	// A lock line makes it run again; the first try's line is logged.
	count := filepath.Join(t.TempDir(), "count")
	script := `n=$(cat "$1" 2>/dev/null || echo 0); echo $((n+1)) > "$1"
if [ "$n" -lt 2 ]; then echo "E: Could not get lock /var/lib/apt/lists/lock. It is held by process 4242 (perl)"; exit 100; fi
echo done`
	out, err = aptRun(c, func(int) resource.Command {
		return resource.Command{Name: "sh", Args: []string{"-c", script, "sh", count}}
	})
	if err != nil || out != "done\n" {
		t.Fatalf("out %q, err %v", out, err)
	}
	if n, _ := os.ReadFile(count); strings.TrimSpace(string(n)) != strconv.Itoa(3) {
		t.Fatalf("ran %s times", n)
	}
	if !reflect.DeepEqual(logs, []string{"waiting: Could not get lock /var/lib/apt/lists/lock. It is held by process 4242 (perl)"}) {
		t.Fatalf("logs %q", logs)
	}

	// Any other failure returns at once, with its output.
	logs = nil
	out, err = aptRun(c, func(int) resource.Command {
		return resource.Command{Name: "sh", Args: []string{"-c", "echo 'E: Unable to locate package tend-nope'; exit 100"}}
	})
	if err == nil || out != "E: Unable to locate package tend-nope" || len(logs) != 0 {
		t.Fatalf("out %q, err %v, logs %q", out, err, logs)
	}
}
