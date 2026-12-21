package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// scope is where a language tool installs and as whom it runs. User ""
// means every user: Owner root, Prefix /usr/local, Bin /usr/local/bin. A
// user gets Prefix <home>/.local and Bin <home>/.local/bin, and the tool
// runs as them.
type scope struct {
	User   string
	Owner  account
	Prefix string
	Bin    string
}

// everyUser is the scope of user "": root installs in /usr/local.
var everyUser = scope{
	Owner:  account{Name: "root", Home: "/root"},
	Prefix: "/usr/local",
	Bin:    "/usr/local/bin",
}

// toolScope gives user's scope. ok is false when the user does not exist
// or their home is not a directory (missing, a file, or not an absolute
// path): Read then reports absent. Errors are lookupAccount's and those
// of looking at the home other than its absence.
func toolScope(c *resource.Ctx, user string) (sc scope, ok bool, err error) {
	sc, _, ok, err = lookupScope(c, user)
	return sc, ok, err
}

// needScope is toolScope for Create and Update: a missing user or home is
// an error with the conventions' messages.
func needScope(c *resource.Ctx, user string) (scope, error) {
	sc, exists, ok, err := lookupScope(c, user)
	switch {
	case err != nil:
		return scope{}, err
	case !exists:
		return scope{}, fmt.Errorf("user %s does not exist", user)
	case !ok:
		return scope{}, fmt.Errorf("home directory %s of %s does not exist: create it first, with a directory resource in depends_on", sc.Owner.Home, user)
	}
	return sc, nil
}

// lookupScope is toolScope that also tells a missing user (exists false)
// from a home that is not a directory (exists true, ok false, sc.Owner
// set).
func lookupScope(c *resource.Ctx, user string) (sc scope, exists, ok bool, err error) {
	if user == "" {
		return everyUser, true, true, nil
	}
	a, exists, err := lookupAccount(c, user)
	if err != nil || !exists {
		return scope{}, false, false, err
	}
	sc.Owner = a
	if !filepath.IsAbs(a.Home) {
		return sc, true, false, nil
	}
	fi, err := os.Stat(a.Home)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || err == nil && !fi.IsDir() {
		return sc, true, false, nil
	}
	if err != nil {
		return scope{}, true, false, err
	}
	sc.User = user
	sc.Prefix = filepath.Join(a.Home, ".local")
	sc.Bin = filepath.Join(sc.Prefix, "bin")
	return sc, true, true, nil
}

// command runs name as sc.Owner.Name, root for every user, with E9's
// clean environment, then env, from the owner's home.
func (sc scope) command(name string, args []string, env ...string) resource.Command {
	return resource.Command{Name: name, Args: args, Env: env, User: sc.Owner.Name}
}

// lookTool finds a tool: each candidate in first that is an absolute path
// to a regular file with an execute bit, in order, then name on the
// agent's PATH (E8), as an absolute path. ok is false when neither has it.
// Callers run the path it returns.
func (sc scope) lookTool(name string, first ...string) (path string, ok bool) {
	for _, p := range first {
		if !filepath.IsAbs(p) {
			continue
		}
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p, true
		}
	}
	p, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(p) {
		return "", false
	}
	return p, true
}
