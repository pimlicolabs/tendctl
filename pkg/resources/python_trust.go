package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/hostenv"
	"github.com/pimlicolabs/tendctl/pkg/nss"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// Root runs a Python only when nobody else can change what it runs. That is more
// than its file: at every start, also with -I, Python runs what is in its
// environment, such as a .pth file in site-packages, which can name any directory.
// pip takes its index from the environment's pip.conf, and keeps the code of a
// "pip install -e git+https://..." in its src. So before tend runs one as root, it
// looks at everything in the environment and at the way to the interpreter. What
// somebody could change may be changed already, and a new mode or owner keeps
// that: only an environment built anew is root's alone.
//
// The Python of another user runs as them, and who can change it is theirs to say.

// uvLock is the entry of an environment that does not count: a file that uv makes
// for everyone to write, to lock the environment. Nothing reads it.
const uvLock = ".lock"

// othersCheck finds who besides root can change something: its owner, everyone, a
// user in its group, or whom an ACL names. Unlike rootsAlone, it asks who is in
// the group: one that only root is in is nobody else's, such as Debian's staff,
// which can write /usr/local.
type othersCheck struct {
	groups map[int]bool // whether a user besides root is in the group
}

// change says who besides root can change what is at path, which st describes: a
// file's content, a directory's entries, or a link. "" is nobody.
func (o *othersCheck) change(st *unix.Stat_t, path string) (string, error) {
	can := false
	switch {
	case st.Mode&unix.S_IFMT == unix.S_IFLNK && rootsAlone(st):
		return "", nil
	case !rootsAlone(st):
		can = st.Uid != 0 || st.Mode&0o002 != 0
		if !can {
			var err error
			if can, err = o.in(int(st.Gid)); err != nil {
				return "", err
			}
		}
	}
	if !can {
		acl, err := aclLetsChangeAt(path, st)
		if err != nil || !acl {
			return "", err
		}
	}
	return whoChanges(st, path), nil
}

// in reports whether a user besides root is in the group gid.
func (o *othersCheck) in(gid int) (bool, error) {
	if in, ok := o.groups[gid]; ok {
		return in, nil
	}
	in, err := nss.OthersIn(gid)
	if err != nil {
		return false, err
	}
	if o.groups == nil {
		o.groups = map[int]bool{}
	}
	o.groups[gid] = in
	return in, nil
}

// way says who besides root can change where path, an absolute one, leads: a
// directory or a link on the way, / itself included, or what is there. What is
// missing counts as theirs where they can make it.
func (o *othersCheck) way(path string) (string, error) { return o.wayFrom("/", path) }

// wayFrom is way for a path in the directory from, which was looked at before.
func (o *othersCheck) wayFrom(from, path string) (string, error) {
	at, todo := from, wayNames(path)
	makes := "" // who can make what is missing in at, which is sticky
	for links := 0; len(todo) > 0; {
		p := filepath.Join(at, todo[0]) // at has no links, so ".." is the one above
		if todo[0] == "/" {
			p = "/"
		}
		todo = todo[1:]
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); isGone(err) {
			return makes, nil
		} else if err != nil {
			return "", &fs.PathError{Op: "lstat", Path: p, Err: err}
		}
		who, err := o.change(&st, p)
		if err != nil {
			return "", err
		}
		makes = ""
		if who != "" && len(todo) > 0 && st.Mode&unix.S_IFMT == unix.S_IFDIR {
			// In /tmp, only its owner moves an entry, and that is looked at next.
			if sticky, err := stickyAt(p); err != nil {
				return "", err
			} else if sticky {
				who, makes = "", who
			}
		}
		if who != "" {
			return who, nil
		}
		if st.Mode&unix.S_IFMT != unix.S_IFLNK {
			at = p
			continue
		}
		if links++; links > maxWalkLinks {
			return "", &fs.PathError{Op: "open", Path: filepath.Join(from, path), Err: syscall.ELOOP}
		}
		target, err := os.Readlink(p)
		if err != nil {
			return "", err
		}
		todo = append(wayNames(target), todo...)
	}
	return "", nil
}

// wayNames is pathNames, with / first for an absolute path.
func wayNames(path string) []string {
	if filepath.IsAbs(path) {
		return append([]string{"/"}, pathNames(path)...)
	}
	return pathNames(path)
}

// stickyAt reports whether those besides root who can write the directory at path
// cannot put something else in place of what root has there (changedBy).
func stickyAt(path string) (bool, error) {
	d, err := openAt(unix.AT_FDCWD, path, unix.O_DIRECTORY, path)
	if err != nil {
		return false, err
	}
	defer d.Close()
	_, sticky, err := changedBy(d, path)
	return sticky, err
}

// inEnv says who besides root can change what the Python of the environment at
// env runs: its directory, what is in it, and the way to the interpreter. Paths
// in managed are other resources', and left out.
func (o *othersCheck) inEnv(env string, managed map[string]bool) (who string, err error) {
	found := errors.New("found")
	err = walkTree(&resource.Ctx{Managed: managed}, env, func(e treeEntry) error {
		if e.path == filepath.Join(env, uvLock) {
			return nil
		}
		if who, err = o.change(&e.stat, e.path); err == nil && who != "" {
			err = found
		}
		return err
	})
	if err == found {
		return who, nil
	}
	if err != nil {
		return "", err
	}
	// uv starts python3, the others python.
	for _, python := range []string{"bin/python", "bin/python3"} {
		if who == "" && err == nil {
			who, err = o.wayFrom(env, python)
		}
		if errors.Is(err, syscall.ELOOP) {
			err = nil // root's links alone, which lead to no Python
		}
	}
	// What the interpreter itself loads is beside it, or here when it is a copy.
	if cfg, cerr := parsePyvenvCfg(filepath.Join(env, "pyvenv.cfg")); who == "" && err == nil && cerr == nil {
		who, err = o.way(cfg.Home)
	}
	if err != nil || who == "" {
		return "", err
	}
	return who + ", where its Python is", nil
}

// env says who besides root can change what the Python of the environment at path
// runs, but for paths in managed, or put another environment there. "" is nobody,
// or that none is there.
func (o *othersCheck) env(path string, managed map[string]bool) (string, error) {
	who, err := o.way(path)
	if err != nil || who != "" {
		return who, err
	}
	who, err = o.inEnv(resolvedDir(path), managed)
	if isGone(err) {
		return "", nil
	}
	return who, err
}

// refusePython refuses to run python, a command or a path that the config names,
// as root when not only root can change it, or one of the paths in runs, which it
// said it runs from. For another user, and for a command that is missing, which is
// for the caller to tell, there is no error.
func refusePython(python, user string, runs ...string) error {
	u, err := nss.Lookup(user)
	if err != nil || u.Uid != "0" {
		return nil
	}
	path := python
	if !strings.Contains(python, "/") {
		if path, err = hostenv.LookPath(python, 0); err != nil {
			return nil
		}
	}
	var o othersCheck
	who := ""
	for _, p := range append([]string{path}, runs...) {
		if who == "" && err == nil {
			who, err = o.way(p)
		}
	}
	if env := filepath.Dir(filepath.Dir(path)); who == "" && err == nil {
		// It can be an environment's.
		if fi, _ := os.Stat(filepath.Join(env, "pyvenv.cfg")); fi != nil {
			who, err = o.env(env, nil)
		}
	}
	if err == nil && who != "" {
		err = fmt.Errorf("root does not run %s, as not only root can change it (%s): set python to one that only root can change, or user to the user it is for", python, who)
	}
	return err
}

// noPython begins the error for the Pythons in path, which root does not run
// because of who, whom othersCheck names.
func noPython(path, who string) string {
	return fmt.Sprintf("root runs no Python in %s, as not only root can change it (%s): ", path, who)
}

// errOthersApp is the error of root's applications, or of one of them, that not
// only root can change.
type errOthersApp struct{ path, who string }

func (e errOthersApp) Error() string {
	return noPython(e.path, e.who) + "delete it, and install it anew where only root can change it: a new mode or owner would keep what others put there"
}

// refuseOthersApps gives errOthersApp for the first of dirs that others can change
// or could put there, or of the environments envs that others can change.
func refuseOthersApps(dirs, envs []string) error {
	var o othersCheck
	for _, dir := range dirs {
		if who, err := o.way(dir); err != nil {
			return err
		} else if who != "" {
			return errOthersApp{dir, who}
		}
	}
	for _, env := range envs {
		if who, err := o.env(env, nil); err != nil {
			return err
		} else if who != "" {
			return errOthersApp{env, who}
		}
	}
	return nil
}

// removeApp removes the links to the commands of an application of sc's with the
// environment env, and env, where others can change that: pipx and uv would do what
// its records say by now. What others put in place of the directory, such as a link,
// stays, and so do the links that lead where theirs does.
func removeApp(c *resource.Ctx, sc scope, env string) error {
	prefixes := []string{env + "/"}
	e, werr := walkTo(env)
	if werr == nil {
		defer e.Close()
		// As pipx links them: by where root's links lead.
		prefixes = append(prefixes, e.path+"/")
	}
	links, err := pipxUnlinkTo(sc, prefixes)
	for _, l := range links {
		c.Logf("remove %s: it leads to %s", filepath.Join(l.Dir, l.Name), l.Target)
	}
	if err := errors.Join(err, werr); err != nil {
		return err
	}
	fi, err := e.lstat()
	if err != nil || fi == nil {
		return err
	}
	if !fi.IsDir() {
		c.Logf("keeping %s: it is no longer a directory", env)
		return nil
	}
	c.Logf("remove %s", env)
	return e.removeAll()
}
