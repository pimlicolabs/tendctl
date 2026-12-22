package resources

import (
	"errors"
	"fmt"
	"os"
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

// numberName is a name shadow takes for a number: only digits everywhere,
// and on Ubuntu (22.04 to 26.04, Ubuntu's own patch) also "0x" and hex
// digits or "0o" and octal digits, the bare prefixes included. Debian,
// Fedora and EL accept those, but one rule for every host makes a name
// that fails on some fail the plan instead.
var numberName = regexp.MustCompile(`^([0-9]+|0x[0-9A-Fa-f]*|0o[0-7]*)$`)

// checkAccountName checks name against shadow's rule for user and group
// names: letters, digits, ".", "_" and "-", not starting with "-", an
// optional final "$", at most 32 characters, not a number (numberName),
// and not "." or "..". attr starts the error, such as "user" or "group".
func checkAccountName(attr, name string) error {
	if len(name) > 32 || !accountName.MatchString(name) || numberName.MatchString(name) || name == "." || name == ".." {
		return fmt.Errorf("%s %q must be a user or group name: letters, digits, \".\", \"_\" and \"-\", not starting with \"-\", not a number such as 123, 0x1f or 0o17, at most 32 characters", attr, name)
	}
	return nil
}

// loginUser is the user tend connects as, or who ran sudo for a local run:
// root, or a user who became root through sudo.
func loginUser() string {
	if name := os.Getenv("SUDO_USER"); name != "" {
		return name
	}
	return "root"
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

// userdel deletes a user; one already gone is not an error. userdel also
// deletes the group of the user's name when it is the user's primary group
// and has no other members (USERGROUPS_ENAB, on every supported host), and
// has no option to keep it. With keepGroup, that group comes back as it was
// just before: its gid, and the password and administrators of its
// /etc/gshadow entry, which groupadd does not set. It must outlive the
// user, as one that was there before the user or one a group resource
// manages.
func userdel(c *resource.Ctx, name string, keepGroup bool) error {
	var gid int
	var kept bool
	var shadow []string
	if keepGroup {
		var err error
		if gid, kept, err = groupGID(c, name); err != nil {
			return err
		}
		if kept {
			if shadow, _, err = getentEntry(c, "gshadow", name, 4); err != nil {
				return err
			}
		}
	}
	_, err := c.Exec("userdel", name)
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 6) {
		return err
	}
	if !kept {
		return nil
	}
	if _, ok, err := groupGID(c, name); err != nil || ok {
		return err
	}
	if _, err := c.Exec("groupadd", "--gid", strconv.Itoa(gid), name); err != nil {
		return fmt.Errorf("userdel deleted the group %s (gid %d) with the user, and putting it back failed: %w", name, gid, err)
	}
	if shadow == nil {
		return nil // a host without /etc/gshadow
	}
	return restoreGroupShadow(c, name, shadow)
}

// restoreGroupShadow gives the group groupadd just put back the password
// and administrators of saved, its /etc/gshadow entry before userdel. Its
// members were none: userdel deletes only a group with no other member.
func restoreGroupShadow(c *resource.Ctx, name string, saved []string) error {
	now, ok, err := getentEntry(c, "gshadow", name, 4)
	if err != nil || !ok {
		return err
	}
	// gpasswd -A refuses a user who does not exist, such as the user just
	// deleted.
	var admins []string
	for _, a := range strings.Split(saved[2], ",") {
		if checkAccountName("user", a) != nil {
			continue
		}
		_, ok, err := getentEntry(c, "passwd", a, 7)
		if err != nil {
			return err
		}
		if ok {
			admins = append(admins, a)
		}
	}
	for _, cmd := range groupShadowCommands(name, saved[1], admins, now) {
		if _, err := c.Run(cmd); err != nil {
			return err
		}
	}
	return nil
}

// groupShadowCommands set a group's /etc/gshadow password and
// administrators where they differ from now, its entry. The password goes
// on stdin, as chpasswd's does; chgpasswd -e writes any field.
func groupShadowCommands(name, password string, admins, now []string) []resource.Command {
	var cmds []resource.Command
	if now[1] != password {
		cmds = append(cmds, resource.Command{Name: "chgpasswd", Args: []string{"-e"}, Stdin: name + ":" + password + "\n"})
	}
	if a := strings.Join(admins, ","); a != now[2] {
		cmds = append(cmds, resource.Command{Name: "gpasswd", Args: []string{"-A", a, name}})
	}
	return cmds
}

// parseID parses a uid or gid field.
func parseID(s string) (int, error) {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("uid or gid %q is not a number from 0 to 4294967295", s)
	}
	return int(n), nil
}
