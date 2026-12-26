package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/hostenv"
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
	Owner:  account{Name: "root", Home: rootHome(runtime.GOOS)},
	Prefix: "/usr/local",
	Bin:    "/usr/local/bin",
}

// rootHome is root's home directory on the system goos.
func rootHome(goos string) string {
	if goos == "darwin" {
		return "/var/root"
	}
	return "/root"
}

// open opens dir, a directory where a tool keeps what it installs in the
// scope, as an os.Root; nil when it is missing. A user's is opened inside
// their home, with the links that lead there resolved first, as the tool,
// run as them, follows them: one that leads out of the home is refused, for
// tend works in it as root. Every user's is reached as walkToFile reaches it.
func (sc scope) open(dir string) (*os.Root, error) {
	if sc.User == "" {
		r, err := openRoot(dir)
		if isGone(err) {
			return nil, nil
		}
		return r, err
	}
	home, err := filepath.EvalSymlinks(sc.Owner.Home)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(dir)
	if isGone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(home, real); err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("%s leads outside %s: tend follows only links that stay inside the home", dir, sc.Owner.Home)
	}
	return openWithin(home, real)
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
// an error, with the message every type has for it.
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

// within is the directory that holds all of sc's: the user's home, with
// links resolved, or / for every user.
func (sc scope) within() (string, error) {
	if sc.User == "" {
		return "/", nil
	}
	return filepath.EvalSymlinks(sc.Owner.Home)
}

// resolve is p with the links on the part of it that exists resolved, and
// the rest as written. It must stay inside within, which sc.within gave.
func (sc scope) resolve(within, p string) (string, error) {
	got, rest := p, ""
	for {
		r, err := filepath.EvalSymlinks(got)
		if err == nil {
			got = filepath.Join(r, rest)
			break
		}
		parent := filepath.Dir(got)
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) || parent == got {
			return "", err
		}
		rest = filepath.Join(filepath.Base(got), rest)
		got = parent
	}
	if rel, err := filepath.Rel(within, got); err != nil || !filepath.IsLocal(rel) && rel != "." {
		return "", fmt.Errorf("%s leads outside %s: tend follows only links that stay inside the home", p, sc.Owner.Home)
	}
	return got, nil
}

// openBin opens sc's directory of commands: a user's inside their home,
// which no link on the way may lead out of. A missing one gives nil.
func (sc scope) openBin() (*os.Root, error) { return sc.open(sc.Bin) }

// command runs name as sc.Owner.Name, root for every user, with the clean
// environment of resource.Command.User, then env, from the owner's home.
func (sc scope) command(name string, args []string, env ...string) resource.Command {
	return resource.Command{Name: name, Args: args, Env: env, User: sc.Owner.Name}
}

// readFile reads the regular file path with the rights of sc.Owner, through
// a command run as them: a path their tool printed, such as a package's
// directory, can lead anywhere they choose, and tend, as root, would read
// whatever it named. So it reads only what they can read themselves, links
// to other volumes included. exists is false when they see nothing there:
// no file, a dangling link, or a directory on the way they cannot search.
// A file that is not regular, one they cannot read and one over 16 MiB are
// errors.
func (sc scope) readFile(c *resource.Ctx, path string) (content []byte, exists bool, err error) {
	out, err := c.Output(sc.command("sh", []string{"-c", readFileScript, "sh", path}))
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit) && exit.ExitCode() == 3:
		return nil, false, nil
	case errors.As(err, &exit) && exit.ExitCode() == 4:
		return nil, false, fmt.Errorf("%s is not a regular file", path)
	case err != nil:
		return nil, false, fmt.Errorf("cannot read %s as %s: %w", path, sc.Owner.Name, err)
	case len(out) > maxHomeFile:
		return nil, false, fmt.Errorf("%s is larger than 16 MiB", path)
	}
	return []byte(out), true, nil
}

// readFileScript prints the file $1, at most one byte past 16 MiB of it,
// and exits 3 when nothing is there, 4 when it is not a regular file (a
// FIFO would block head).
const readFileScript = `[ -e "$1" ] || exit 3
[ -f "$1" ] || exit 4
exec head -c 16777217 -- "$1"`

// lookTool finds a tool: each candidate in first that is an absolute path
// to a regular file with an execute bit, in order, then name on the PATH of
// sc's commands, as an absolute path. ok is false when neither has it.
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
	p, err := hostenv.LookPath(name, sc.Owner.UID)
	if err != nil || !filepath.IsAbs(p) {
		return "", false
	}
	return p, true
}
