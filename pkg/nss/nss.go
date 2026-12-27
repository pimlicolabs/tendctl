// Package nss looks up users and groups as the host's name service switch
// knows them: those of sssd, LDAP or systemd-userdb too. tend is a static
// binary, in which os/user on Linux reads /etc/passwd and /etc/group alone.
//
// Each lookup reads those files first, then asks getent. So an account the
// run just made is seen, and only what the files do not name costs a process,
// once a run for each account found. A host without getent has the files only.
//
// On macOS, os/user asks the system, also in a static binary, and that knows
// the accounts of directory services. There is no getent, so a program of that
// name on PATH is somebody's own: tend, as root, does not run it.
package nss

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HasGetent says that the system has getent. Unit tests that put their own on
// PATH set it.
var HasGetent = runtime.GOOS != "darwin"

// Lookup finds a user by name; user.UnknownUserError: nobody knows it.
func Lookup(name string) (*user.User, error) {
	u, err := user.Lookup(name)
	switch {
	case err == nil && u.Username != name: // macOS takes "ALICE" and "Alice Smith" too
		return nil, otherName("user", name, u.Username)
	case err == nil || failed(err):
		return u, err
	}
	f, err := entry("passwd", name, 7)
	switch {
	case err != nil:
		return nil, err
	case f == nil || f[0] != name && isID(name): // getent took name for a uid
		return nil, user.UnknownUserError(name)
	case f[0] != name:
		return nil, otherName("user", name, f[0])
	}
	return passwdUser(f), nil
}

// LookupID finds a user by uid; user.UnknownUserIdError: nobody knows it.
func LookupID(uid int) (*user.User, error) {
	id := strconv.Itoa(uid)
	if u, err := user.LookupId(id); err == nil || failed(err) {
		return u, err
	}
	f, err := entry("passwd", id, 7)
	if err != nil {
		return nil, err
	}
	if f == nil || f[2] != id {
		return nil, user.UnknownUserIdError(uid)
	}
	return passwdUser(f), nil
}

// LookupGroup finds a group by name; user.UnknownGroupError: nobody knows it.
func LookupGroup(name string) (*user.Group, error) {
	g, err := user.LookupGroup(name)
	switch {
	case err == nil && g.Name != name:
		return nil, otherName("group", name, g.Name)
	case err == nil || failed(err):
		return g, err
	}
	f, err := entry("group", name, 4)
	switch {
	case err != nil:
		return nil, err
	case f == nil || f[0] != name && isID(name): // getent took name for a gid
		return nil, user.UnknownGroupError(name)
	case f[0] != name:
		return nil, otherName("group", name, f[0])
	}
	return &user.Group{Gid: f[2], Name: f[0]}, nil
}

// LookupGroupID finds a group by gid; user.UnknownGroupIdError: nobody knows
// it.
func LookupGroupID(gid int) (*user.Group, error) {
	id := strconv.Itoa(gid)
	if g, err := user.LookupGroupId(id); err == nil || failed(err) {
		return g, err
	}
	f, err := entry("group", id, 4)
	if err != nil {
		return nil, err
	}
	if f == nil || f[2] != id {
		return nil, user.UnknownGroupIdError(id)
	}
	return &user.Group{Gid: f[2], Name: f[0]}, nil
}

// failed reports whether err, of os/user, says that macOS could not answer,
// rather than that nobody has the account. On Linux getent is still to be asked.
func failed(err error) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	switch err.(type) {
	case user.UnknownUserError, user.UnknownUserIdError, user.UnknownGroupError, user.UnknownGroupIdError:
		return false
	}
	return true
}

func otherName(what, name, real string) error {
	return fmt.Errorf("%s %s is called %s on this host: use that name", what, name, real)
}

// GroupIDs lists the gids of the groups u is in, the primary one first. It
// asks getent every time, for a local user too: a group of another source can
// list them, and the run can change what groups they are in.
func GroupIDs(u *user.User) ([]string, error) {
	out, err := getent("initgroups", u.Username)
	if errors.Is(err, exec.ErrNotFound) {
		return u.GroupIds()
	}
	if err != nil {
		return nil, err
	}
	// The name, then the gids of all but the primary group. A name nobody
	// knows has none.
	ids := []string{u.Gid}
	for _, id := range strings.Fields(strings.TrimPrefix(out, u.Username)) {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// OthersIn reports whether a user besides root is in the group gid, as one of its
// members or by their own primary group. What cannot be told counts: every group
// on a host that has users or groups of a server (servers), which can put them in
// a group of the host's files too and lists them only to who knows their names; a
// group of another source than the files; and every group on macOS, where nothing
// here asks.
func OthersIn(gid int) (bool, error) {
	id := strconv.Itoa(gid)
	if !HasGetent {
		return true, nil
	}
	if is, err := servers(etc); err != nil || is {
		return is, err
	}
	if _, err := user.LookupGroupId(id); err != nil {
		if f, err := entry("group", id, 4); err != nil || f != nil {
			return true, err
		}
	}
	// Two groups can have one gid, and root's name is not the only one of uid 0.
	for _, db := range []string{"group", "passwd"} {
		out, err := getent(db)
		if errors.Is(err, exec.ErrNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		for line := range strings.Lines(out) {
			f := strings.Split(strings.TrimSuffix(line, "\n"), ":")
			switch {
			case db == "group" && len(f) == 4 && f[2] == id:
				if slices.ContainsFunc(strings.Split(f[3], ","), func(name string) bool { return name != "" && name != "root" }) {
					return true, nil
				}
			case db == "passwd" && len(f) == 7 && f[3] == id && f[2] != "0":
				return true, nil
			}
		}
	}
	return false, nil
}

// etc is where the name service switch and sssd are configured. Unit tests replace it.
var etc = "/etc"

// listing are the sources of the name service switch that list all they have.
var listing = []string{"files", "compat", "db", "systemd", "altfiles", "extrausers"}

// servers reports whether the name service switch configured in etc takes users or
// groups from another source than listing. RHEL 8 and 9 name sssd's on every host,
// which has none before sssd is given a domain.
func servers(etc string) (bool, error) {
	conf, err := os.ReadFile(filepath.Join(etc, "nsswitch.conf"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) { // the files alone, without one
		return false, err
	}
	for line := range strings.Lines(string(conf)) {
		line, _, _ = strings.Cut(line, "#")
		db, sources, _ := strings.Cut(line, ":")
		if !slices.Contains([]string{"passwd", "group", "initgroups"}, strings.TrimSpace(db)) {
			continue
		}
		for _, source := range strings.Fields(nssAction.ReplaceAllString(sources, " ")) {
			if !slices.Contains(listing, source) && (source != "sss" || sssdConfigured(etc)) {
				return true, nil
			}
		}
	}
	return false, nil
}

// nssAction is what the name service switch does by a source's answer, such as
// [NOTFOUND=return].
var nssAction = regexp.MustCompile(`\[[^\]]*\]`)

// sssdConfigured reports whether sssd has a configuration, which it needs for a
// domain.
func sssdConfigured(etc string) bool {
	return slices.ContainsFunc([]string{"sssd.conf", "conf.d/*.conf"}, func(name string) bool {
		found, _ := filepath.Glob(filepath.Join(etc, "sssd", name))
		return len(found) > 0
	})
}

func passwdUser(f []string) *user.User {
	name, _, _ := strings.Cut(f[4], ",")
	return &user.User{Uid: f[2], Gid: f[3], Username: f[0], Name: name, HomeDir: f[5]}
}

// isID reports whether getent reads key as a uid or gid.
func isID(key string) bool {
	_, err := strconv.ParseUint(key, 10, 32)
	return err == nil
}

// found holds the entries getent gave, by database and key. What it did not
// know is asked again: the run may bring it into being.
var found sync.Map

// entry is the entry of a name or id in a database whose entries have that
// many fields, the third a uid or gid, or nil when there is none.
func entry(db, key string, fields int) ([]string, error) {
	if f, ok := found.Load(db + ":" + key); ok {
		return f.([]string), nil
	}
	out, err := getent(db, key)
	var exit *exec.ExitError
	if errors.Is(err, exec.ErrNotFound) || errors.As(err, &exit) && exit.ExitCode() == 2 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f := strings.Split(strings.TrimSuffix(out, "\n"), ":")
	if len(f) != fields || !isID(f[2]) {
		return nil, fmt.Errorf("getent %s %s: unexpected entry %q", db, key, out)
	}
	found.Store(db+":"+key, f)
	return f, nil
}

// getent runs getent and returns what it prints: the entry of a key, or all of the
// database without one. A directory server that does not answer must not hold up
// the run for good.
func getent(args ...string) (string, error) {
	if !HasGetent {
		return "", exec.ErrNotFound
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "getent", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		err = errors.New("no answer within a minute")
	}
	if err != nil {
		return "", fmt.Errorf("getent %s: %w%s", strings.Join(args, " "), err, strings.TrimRight("\n"+stderr.String(), "\n"))
	}
	return string(out), nil
}
