package resources

import (
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// accountName is shadow's rule for user and group names, as useradd and
// groupadd apply it on Debian 13, Ubuntu 26.04, Fedora 45 and EL8 to EL10.
// Go's $ matches only at the end of the text, so a name with a newline
// fails it.
var accountName = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*\$?$`)

// checkAccountName checks name against shadow's rule for user and group
// names: letters, digits, ".", "_" and "-", not starting with "-", an
// optional final "$", at most 32 characters, not only digits, and not "."
// or "..". attr starts the error, such as "user" or "group".
func checkAccountName(attr, name string) error {
	if len(name) > 32 || !accountName.MatchString(name) || digits(name) || name == "." || name == ".." {
		return fmt.Errorf("%s %q must be a user or group name: letters, digits, \".\", \"_\" and \"-\", not starting with \"-\", not only digits, at most 32 characters", attr, name)
	}
	return nil
}

// getentEntry looks key up in an NSS database through getent; db is
// "passwd", "group" or "shadow", and fields the number of fields its
// entries have. Not there (getent exits 2): exists false, no error. An
// entry with another field count, or whose first field is not key, is an
// error.
func getentEntry(c *resource.Ctx, db, key string, fields int) (f []string, exists bool, err error) {
	out, err := c.Exec("getent", db, key)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 2 {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	f, err = parseEntry(db, key, out, fields)
	if err != nil {
		return nil, false, err
	}
	return f, true, nil
}

// parseEntry is getentEntry's pure part: out is getent's output, one line.
func parseEntry(db, key, out string, fields int) ([]string, error) {
	line := strings.TrimSuffix(out, "\n")
	f := strings.Split(line, ":")
	if strings.Contains(line, "\n") || len(f) != fields || f[0] != key {
		return nil, fmt.Errorf("unexpected %s entry for %s: %q", db, key, line)
	}
	return f, nil
}

// parseID parses a uid or gid field.
func parseID(s string) (int, error) {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("uid or gid %q is not a number from 0 to 4294967295", s)
	}
	return int(n), nil
}
