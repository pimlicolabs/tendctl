package resources

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// PythonVenvSpec is a Python virtual environment.
type PythonVenvSpec struct {
	Path               string `hcl:"path" json:"path" doc:"Absolute path of the environment, such as \"/opt/app/venv\". Its parent directory must exist, and with user \"root\" be one that no other user can change."`
	Python             string `hcl:"python,optional" json:"python" doc:"Interpreter to build it with, run as user: a command in PATH, such as \"python3.12\", or an absolute path, such as \"/usr/local/bin/python3.12\" from a uv_python. On the Debian family its venv module is the python3-venv package (python3.X-venv for another version). On a Mac python3 is Homebrew's for the user who installed Homebrew, once it has one, and Apple's for root and other users. For root it must be one that only root can change: none of Homebrew's is, nor Apple's while Xcode is selected instead of the Command Line Tools. Default \"python3\"."`
	SystemSitePackages bool   `hcl:"system_site_packages,optional" json:"system_site_packages,omitempty" doc:"Let the environment import the packages installed for the interpreter itself, such as the distribution's python3-* packages, besides its own (include-system-site-packages in pyvenv.cfg)."`
	User               string `hcl:"user,optional" json:"user" doc:"Owns the environment and everything in it: venv builds it, and pip_package runs pip in it, as this user. For root, its parent directory must be one that no other user can change, and tend leaves only root able to write in the environment's directory before building it. For any other user too, whoever can rename entries in the parent directory can swap the environment, during the build or later: choose a directory that only that user and root can change. Default \"root\"."`
}

// pythonCommand is an interpreter named without a path, as PATH finds it:
// it starts with a letter or digit, as every interpreter's name does, so
// ".", ".." or "+" are not taken for one.
var pythonCommand = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

func (s *PythonVenvSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.Path == "/" {
		return errors.New("path must not be /")
	}
	if s.Python == "" {
		s.Python = "python3"
	}
	if strings.Contains(s.Python, "/") {
		if err := checkPath(s.Python); err != nil {
			return fmt.Errorf("python: %w", err)
		}
	} else if !pythonCommand.MatchString(s.Python) {
		return fmt.Errorf("python %q must be a command name, such as \"python3.12\", or an absolute path", s.Python)
	}
	if s.User == "" {
		s.User = "root"
	}
	return checkAccountName("user", s.User)
}

type venvObserved struct {
	// Python is the interpreter the environment runs on, as its pyvenv.cfg
	// says: "3.12 (/usr/bin)", major.minor and its home with symlinks
	// resolved, with its file's name when that is not python<X.Y> ("3.14
	// (/usr/bin, python3.14t)"; pythonLabel), then ", bin/python missing"
	// when that is gone or dangles.
	Python             string `json:"python"`
	SystemSitePackages bool   `json:"system_site_packages"`
	// Owners are the distinct owners of everything in it, sorted, except
	// what other resources manage. When tend rebuilds root's environment for
	// them (takenPython), the last one says so instead, and what goes: that can
	// be more than packages, such as an application's data.
	Owners []string `json:"owners"`
}

type venvImpl struct{}

// PythonVenv manages a Python virtual environment.
var PythonVenv = resource.Define[PythonVenvSpec, venvObserved, placed]("python_venv",
	"A Python virtual environment, built by the venv module of an interpreter as the one user who owns it. tend manages the Python it is built on, whether it sees the interpreter's own packages, and that the user owns everything in it; its packages are pip_package resources. When that Python changes version, place or build (such as free-threaded or PyPy), by a change of python or an upgrade of the host's Python, or when it is for root and someone else can change anything in it, or its interpreter, as the owner or by a mode or an ACL, tend rebuilds it empty, keeping files other resources manage in it: list it in the triggered_by of its pip_package resources so they install again; without that, the next apply installs them. Removing it deletes the environment with everything in it, but what other resources manage; anything else that has taken its place since, such as a directory without a pyvenv.cfg, stays.",
	true, venvImpl{})

func (venvImpl) Systems() []string { return linuxAndMacOS }

// DeleteUnused: as a directory.
func (venvImpl) DeleteUnused() {}

func (venvImpl) ID(s *PythonVenvSpec) string { return s.Path }

// Read reads pyvenv.cfg and the tree's owners; it runs nothing from the
// environment, which may be another user's code, and follows no link they
// could have put in it. An empty directory is absent: the environment is
// built in it.
func (venvImpl) Read(c *resource.Ctx, s *PythonVenvSpec) (venvObserved, bool, error) {
	r, err := openVenv(s.Path)
	if err != nil || r == nil {
		return venvObserved{}, false, err
	}
	defer r.Close()
	cfg, ok, err := readVenvCfg(r)
	if err != nil {
		return venvObserved{}, false, err
	}
	if !ok {
		empty, err := emptyDir(r)
		if err != nil || empty {
			return venvObserved{}, false, err
		}
		return venvObserved{}, false, fmt.Errorf("%s exists but is not a Python virtual environment (no pyvenv.cfg): remove it, or choose another path", s.Path)
	}
	o := venvObserved{Python: pythonLabel(cfg.Version, resolvedDir(cfg.Home), cfg.Executable), SystemSitePackages: cfg.SystemSite}
	if _, err := os.Stat(filepath.Join(s.Path, "bin", "python")); err != nil {
		o.Python += ", bin/python missing"
	}
	if o.Owners, err = treeOwners(c, s.Path); err != nil {
		return venvObserved{}, false, err
	}
	a, _, err := lookupAccount(c, s.User)
	if err != nil {
		return venvObserved{}, false, err
	}
	taken, err := takenPython(c, s.Path, a)
	if err != nil {
		return venvObserved{}, false, err
	}
	if taken != "" {
		o.Owners = append(o.Owners, "a rebuild removes everything in it that no other resource manages, since "+taken)
	}
	return o, true, nil
}

// takenPython says who besides root can change what the Python of the environment
// at path runs, when a, its user, is root: "alice owns /opt/app/lib/x.pth". What
// they put there would run as root whoever can change it by then, so such an
// environment is rebuilt rather than given to root or closed. It is "" when nobody
// can, and for another user than root. What other resources manage stays in a
// rebuild, and does not count.
func takenPython(c *resource.Ctx, path string, a account) (taken string, err error) {
	if a.Name == "" || a.UID != 0 {
		return "", nil
	}
	return new(othersCheck).inEnv(path, c.Managed)
}

// openVenv opens the directory at path, an environment, as an os.Root:
// tend reads and changes what is in it through r, so a link its user puts
// in it leads nowhere outside. A link at path itself is not followed,
// since the user may own the parent directory too: r is the directory
// that was at path when it was opened. r is nil when nothing is at path.
func openVenv(path string) (*os.Root, error) {
	e, err := walkTo(path)
	if isGone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer e.Close()
	fi, err := e.lstat()
	if err != nil || fi == nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s exists but is not a directory", path)
	}
	return e.openRoot(path)
}

// openVenvCfg opens the pyvenv.cfg of the environment r, not following a
// link there, nor a hard link that they could have made: its user could point
// one at any file. f is nil when there is none.
func openVenvCfg(r *os.Root) (*os.File, error) {
	path := filepath.Join(r.Name(), "pyvenv.cfg")
	f, err := openNoFollowIn(r, "pyvenv.cfg")
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case errors.Is(err, syscall.ELOOP):
		return nil, fmt.Errorf("%s is a symlink, which tend does not follow in an environment: replace it with the file, or remove the environment", path)
	case err != nil:
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", path)
	}
	if err == nil {
		err = refuseHardLinksIn(r, f, "pyvenv.cfg", path)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// readVenvCfg parses the pyvenv.cfg of the environment r, as openVenvCfg
// opens it; ok is false when there is none.
func readVenvCfg(r *os.Root) (cfg pyvenv, ok bool, err error) {
	f, err := openVenvCfg(r)
	if err != nil || f == nil {
		return pyvenv{}, false, err
	}
	defer f.Close()
	content, err := readAllIn(f, f.Name())
	if err != nil {
		return pyvenv{}, false, err
	}
	cfg, err = parsePyvenv(f.Name(), content)
	return cfg, err == nil, err
}

// emptyDir reports whether the directory r has no entries.
func emptyDir(r *os.Root) (bool, error) {
	d, err := r.Open(".")
	if err != nil {
		return false, err
	}
	defer d.Close()
	_, err = d.Readdirnames(1)
	if err == io.EOF {
		return true, nil
	}
	return false, err
}

// pythonLabel is how the observation names an interpreter: its version and
// its home, "3.12 (/usr/bin)", then the name of its file, the real one,
// when that is not python<version>: "3.14 (/usr/bin, python3.14t)", "3.12
// (/usr/bin, pypy3.12)". That tells apart builds of one version in one
// directory, such as the free-threaded one or PyPy, whose packages live
// elsewhere and are built for another ABI. venv records the file, as
// executable, from 3.11 on, so it is left out before; patch releases keep
// the name.
func pythonLabel(version, home, executable string) string {
	label := version + " (" + home
	if name := filepath.Base(executable); executable != "" && name != "python"+version && recordsExecutable(version) {
		label += ", " + name
	}
	return label + ")"
}

// recordsExecutable reports whether venv of the major.minor version writes
// executable in pyvenv.cfg: from 3.11 on.
func recordsExecutable(version string) bool {
	major, minor, _ := strings.Cut(version, ".")
	x, err1 := strconv.Atoi(major)
	y, err2 := strconv.Atoi(minor)
	return err1 == nil && err2 == nil && (x > 3 || x == 3 && y >= 11)
}

// resolvedDir is dir with its symlinks resolved, or cleaned when that
// fails: Fedora's /usr/sbin, where PATH finds python3, is a link to bin.
func resolvedDir(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	return filepath.Clean(dir)
}

// Follows: python leads to another interpreter once the host's is upgraded, and
// the owner has the first name of user's uid (ownerName).
func (venvImpl) Follows() map[string][]string {
	return map[string][]string{"python": {"python"}, "owners": {"user"}}
}

func (venvImpl) Desired(c *resource.Ctx, s *PythonVenvSpec) (venvObserved, error) {
	// The same apply may install the interpreter, or make the user.
	python, err := interpreter(c, s.Python, s.User)
	switch {
	case resource.CommandMissing(err):
		python = s.Python + " (not installed yet)"
	case resource.UserMissing(err):
		python = s.Python + " (user " + s.User + " does not exist yet)"
	case err != nil:
		return venvObserved{}, err
	}
	owner, err := ownerName(c, s.User)
	if err != nil {
		return venvObserved{}, err
	}
	return venvObserved{Python: python, SystemSitePackages: s.SystemSitePackages, Owners: []string{owner}}, nil
}

// ownerName is the name treeOwners gives what user owns: the first name of
// its uid, which is another one when two names share it. A user that does
// not exist yet keeps its name.
func ownerName(c *resource.Ctx, user string) (string, error) {
	a, ok, err := lookupAccount(c, user)
	if err != nil || !ok {
		return user, err
	}
	return userName(uint32(a.UID)), nil
}

// interpreter runs python as user, who builds the environment with it, and
// returns its label, as a venv built on it records it. Never as root for
// another user: their interpreter, or anything its site-packages hold, is
// theirs to change. A missing interpreter gives an error that
// resource.CommandMissing recognises; a missing user one that
// resource.UserMissing recognises.
func interpreter(c *resource.Ctx, python, user string) (string, error) {
	version, home, executable, err := probeInterpreter(c, python, user)
	if err != nil {
		return "", err
	}
	return pythonLabel(version, home, executable), nil
}

// venvOwner is the account of the user who owns the environment.
func venvOwner(c *resource.Ctx, user string) (account, error) {
	a, ok, err := lookupAccount(c, user)
	if err == nil && !ok {
		err = fmt.Errorf("user %s does not exist", user)
	}
	return a, err
}

func (venvImpl) Create(c *resource.Ctx, s *PythonVenvSpec, existing *venvObserved) (placed, error) {
	a, err := venvOwner(c, s.User)
	if err != nil {
		return placed{}, err
	}
	return madeAt(s.Path, func() error {
		if existing != nil {
			return convergeVenv(c, s, a, *existing)
		}
		return buildVenv(c, s, a)
	})
}

// buildVenv builds the environment where Read found nothing, or an empty
// directory. When that fails the directory is as it was, or gone if tend made
// it: Debian's venv without python3-venv leaves an environment without pip,
// which the next plan would adopt.
func buildVenv(c *resource.Ctx, s *PythonVenvSpec, a account) error {
	// venv would make missing parents, root's, which nothing removes.
	if err := checkParent(s.Path); err != nil {
		return err
	}
	if err := refuseRootBuild(s.Path, a.UID); err != nil {
		return err
	}
	// First: for a missing or broken Python, nothing changes.
	if _, err := interpreter(c, s.Python, s.User); resource.CommandMissing(err) {
		return pythonMissing(s.Python, s.User)
	} else if err != nil {
		return err
	}
	fi, err := lstat(s.Path)
	if err != nil {
		return err
	}
	made := fi == nil
	if made {
		// venv's own mode: 0777, less the umask.
		e, err := walkTo(s.Path)
		if err != nil {
			return err
		}
		defer e.Close()
		d, err := e.mkdir(0o777)
		if err != nil {
			return err
		}
		d.Close()
	}
	r, err := openVenv(s.Path)
	if err == nil && r == nil {
		err = fmt.Errorf("%s was removed while tend built it", s.Path)
	}
	if err == nil {
		defer r.Close()
		err = buildIn(c, r, a, func() error { return makeVenv(c, s) })
	}
	if err != nil && made {
		err = errors.Join(err, removeTree(s.Path))
	}
	return err
}

// buildIn gives the empty directory r to a (handOver) and runs build in it. When
// either fails, r gets back the owner, group, mode and ACL that it had, and what
// build left in it goes.
func buildIn(c *resource.Ctx, r *os.Root, a account, build func() error) error {
	d, err := r.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	had, err := d.Stat()
	if err != nil {
		return err
	}
	acl, err := aclOf(d)
	if err != nil {
		return err
	}
	uid, gid := int(statOf(had).Uid), int(statOf(had).Gid)
	giveBack := func() error {
		// The group first: what the ACL lets it do is not for a's.
		err := d.Chown(-1, gid)
		if err == nil {
			err = ownWithACL(d, uid, acl)
		}
		if err == nil {
			err = d.Chmod(had.Mode())
		}
		if err != nil {
			return fmt.Errorf("give %s back to %s: %w", r.Name(), userName(uint32(uid)), err)
		}
		return nil
	}
	if err := handOver(r, a); err != nil {
		now, serr := d.Stat()
		if serr == nil && int(statOf(now).Uid) == uid && int(statOf(now).Gid) == gid && now.Mode() == had.Mode() {
			return err // nothing to give back
		}
		return errors.Join(err, giveBack())
	}
	if err := build(); err != nil {
		// Emptied while it is tend's alone, and only then given back: a adds nothing
		// more to it, and nobody loses what they put in it once they can again.
		aerr := ownWithACL(d, os.Geteuid(), nil)
		if aerr == nil {
			aerr = d.Chmod(0o700)
		}
		return errors.Join(err, aerr, clearIn(c, r), giveBack())
	}
	return nil
}

// handOver gives the directory r, where the environment is to be built, to
// a, who builds it. For root it is sealed (sealDir). It must be empty, or
// what it holds, put there since Read, would be a's; and still once it is
// a's: whatever anyone who could write in it put there, such as a link,
// would lead the build.
func handOver(r *os.Root, a account) error {
	d, err := r.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	needEmpty := func() error {
		empty, err := isEmpty(d)
		if err == nil && !empty {
			err = fmt.Errorf("%s is not empty any more: tend builds an environment only in an empty directory", r.Name())
		}
		return err
	}
	if err := needEmpty(); err != nil {
		return err
	}
	if err := d.Chown(a.UID, a.GID); err != nil {
		return err
	}
	if a.UID == 0 {
		if err := sealDir(d, r.Name()); err != nil {
			return err
		}
	}
	return needEmpty()
}

// sealDir leaves only root able to write in the directory d, at path, which
// is root's, before root builds in it: anything another user put in it
// while the build runs could be run by it, such as a .pth file in
// site-packages, which ensurepip's Python runs as root. Its group and
// other users lose write, as venv's own mode leaves them without it; on Linux
// that also masks the entries of an ACL. An ACL that would still let them write
// in it, as on macOS, or would give them what the build makes in it, is refused
// rather than removed: someone set it on purpose. d is root's already, so nobody
// whom no ACL lets change it can give it one after this.
func sealDir(d *os.File, path string) error {
	inherited, err := defaultACL(d)
	if err != nil {
		return err
	}
	change, err := aclLetsChange(d)
	if err != nil {
		return err
	}
	if inherited || change {
		return fmt.Errorf("%s has "+refusedACL+", and its parent directory's, which a new directory inherits, or set user to the user the environment is for", path)
	}
	fi, err := d.Stat()
	if err != nil || fi.Mode()&0o022 == 0 {
		return err
	}
	return d.Chmod(fi.Mode() &^ 0o022)
}

// sealIn seals (sealDir) the directory dir of the environment r, root's,
// and every directory under it that a rebuild keeps (sweepIn) because a
// resource staying in the config manages a path in it: what the rebuild
// does not keep, it moves away before building.
func sealIn(c *resource.Ctx, r *os.Root, dir string) error {
	d, err := r.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	path := r.Name()
	if dir != "." {
		path = filepath.Join(path, dir)
	}
	if err := sealDir(d, path); err != nil {
		return err
	}
	entries, err := d.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if dir != "." {
			name = dir + "/" + name
		}
		p := filepath.Join(r.Name(), name)
		if e.IsDir() && !c.Managed[p] && stayingUnder(c, p) {
			if err := sealIn(c, r, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (venvImpl) Update(c *resource.Ctx, s *PythonVenvSpec, current venvObserved, _ placed) error {
	a, err := venvOwner(c, s.User)
	if err != nil {
		return err
	}
	return convergeVenv(c, s, a, current)
}

// convergeVenv gives everything in the environment to its user, a, when
// someone else owns some of it, then rebuilds it as a when its Python is
// not the one python names, else sets system_site_packages. For root, the
// rebuild first leaves only root able to write in what it keeps (sealIn), and
// one that others could change is always rebuilt (takenPython).
func convergeVenv(c *resource.Ctx, s *PythonVenvSpec, a account, current venvObserved) error {
	want, err := current.Python, error(nil)
	if !ignored(c, "python") { // an ignored one may lead elsewhere since the plan
		want, err = interpreter(c, s.Python, s.User)
	}
	if resource.CommandMissing(err) {
		return pythonMissing(s.Python, s.User)
	}
	if err != nil {
		return err
	}
	taken := ""
	if !ignored(c, "owners") {
		if taken, err = takenPython(c, s.Path, a); err != nil {
			return err
		}
	}
	rebuild := current.Python != want || taken != ""
	give := !slices.Equal(current.Owners, []string{userName(uint32(a.UID))})
	if rebuild || give {
		if err := refuseRootBuild(s.Path, a.UID); err != nil {
			return err
		}
	}
	r, err := openVenv(s.Path)
	if err == nil && r == nil {
		err = fmt.Errorf("%s does not exist", s.Path)
	}
	if err != nil {
		return err
	}
	defer r.Close()
	if taken != "" && ignored(c, "python") {
		if err := keepsPython(c, r, s); err != nil {
			return err
		}
	}
	// First: a rebuilds it in a tree that is theirs alone. What was another
	// user's stays so until it is gone: a failed build puts it back.
	if give && taken == "" {
		err = ownTree(c, s.Path, a.UID, a.GID)
	} else if rebuild {
		// The lifecycle may ignore the owners.
		err = ownKept(c, s.Path, a)
	}
	if err != nil {
		return err
	}
	switch {
	case rebuild:
		build := *s
		if current.SystemSitePackages == s.SystemSitePackages {
			// As the environment has it: the lifecycle may ignore what was
			// set by hand.
			cfg, ok, err := readVenvCfg(r)
			if err != nil {
				return err
			}
			if ok {
				build.SystemSitePackages = cfg.SystemSite
			}
		}
		if a.UID == 0 {
			if err := sealIn(c, r, "."); err != nil {
				return err
			}
		}
		why := fmt.Sprintf("Python %s → %s", current.Python, want)
		if taken != "" {
			why = taken
		}
		c.Logf("rebuild %s: %s; everything in it that no other resource manages is removed", s.Path, why)
		return rebuildVenv(c, r, func() error { return makeVenv(c, &build) })
	case current.SystemSitePackages != s.SystemSitePackages:
		// Python reads the line at each start.
		return setSystemSite(r, s.SystemSitePackages)
	}
	return nil
}

// keepsPython refuses to rebuild the environment r, which others could change, on
// another Python than it has, for a lifecycle that ignores python: root does not
// run the one it has on the word of a file that they could write.
func keepsPython(c *resource.Ctx, r *os.Root, s *PythonVenvSpec) error {
	cfg, ok, err := readVenvCfg(r)
	if err != nil || !ok {
		return err
	}
	want, err := interpreter(c, s.Python, s.User)
	if err != nil {
		return err
	}
	if has := pythonLabel(cfg.Version, resolvedDir(cfg.Home), cfg.Executable); has != want {
		return fmt.Errorf("%s has to be rebuilt, since not only root could change it, and python is in ignore_changes: it runs on Python %s, and %s is %s; set python to the one to build it with, or take it out of ignore_changes", s.Path, has, s.Python, want)
	}
	return nil
}

// ownKept gives a the environment at path and the directories under it that
// a rebuild keeps (sweepIn), as ownTree does: a could not build in them
// otherwise. What the rebuild throws away stays whose it is.
func ownKept(c *resource.Ctx, path string, a account) error {
	thrown := map[string]bool{}
	err := walkTree(c, path, func(e treeEntry) error {
		dir := e.stat.Mode&unix.S_IFMT == unix.S_IFDIR
		thrown[e.path] = e.path != path && !(dir && stayingUnder(c, e.path))
		return nil
	})
	if err != nil {
		return err
	}
	return ownTreeExcept(c, path, a.UID, a.GID, thrown)
}

// makeVenv builds the environment at s.Path with the venv module of
// s.Python, as s.User, the directory being theirs: what they or anyone
// they let write in it put there, a link included, leads the build only
// where s.User can write anyway. As root, refuseRootBuild has checked that
// nobody else can lead it. ensurepip installs pip offline, from wheels the
// interpreter carries. It starts in /: before 3.11, -m puts the working
// directory first in sys.path, and a venv.py in the home would be run.
func makeVenv(c *resource.Ctx, s *PythonVenvSpec) error {
	args := []string{"-m", "venv"}
	if s.SystemSitePackages {
		args = append(args, "--system-site-packages")
	}
	args = append(args, s.Path)
	c.Logf("%s %s", s.Python, strings.Join(args, " "))
	err := refusePython(s.Python, s.User)
	if err == nil {
		err = checkApplePython(c, runtime.GOOS, s.Python, s.User)
	}
	if err == nil {
		_, err = c.Run(resource.Command{Name: s.Python, Args: append([]string{"-I"}, args...), User: s.User, Dir: "/"})
	}
	if resource.CommandMissing(err) {
		return pythonMissing(s.Python, s.User)
	}
	return err
}

// setSystemSite sets include-system-site-packages in the pyvenv.cfg of the
// environment r, keeping the file's owner, mode and label. A link there is
// refused, not followed (openVenvCfg).
func setSystemSite(r *os.Root, v bool) error {
	f, err := openVenvCfg(r)
	if err != nil {
		return err
	}
	path := filepath.Join(r.Name(), "pyvenv.cfg")
	if f == nil {
		return fmt.Errorf("%s does not exist", path)
	}
	_, err = replaceFileIn(r, "pyvenv.cfg", path, f, nil, nil, func(old []byte) ([]byte, error) {
		return withSystemSite(old, v), nil
	})
	return err
}

// withSystemSite is the pyvenv.cfg cfg with every
// include-system-site-packages line set to v, keys found as site.py finds
// them; one is appended when there is none.
func withSystemSite(cfg []byte, v bool) []byte {
	value := strconv.FormatBool(v)
	var out strings.Builder
	found := false
	for line := range strings.Lines(string(cfg)) {
		k, _, ok := strings.Cut(line, "=")
		if ok && strings.ToLower(strings.TrimSpace(k)) == "include-system-site-packages" {
			end := line[len(strings.TrimRight(line, "\r\n")):]
			line = strings.TrimRight(k, " \t") + " = " + value + end
			found = true
		}
		out.WriteString(line)
	}
	if !found {
		if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
			out.WriteString("\n")
		}
		out.WriteString("include-system-site-packages = " + value + "\n")
	}
	return []byte(out.String())
}

// Delete deletes the environment, and nothing else that took its place: Read
// refuses that, and asks for another path in the config, which removes the
// record of this one.
func (venvImpl) Delete(c *resource.Ctx, s *PythonVenvSpec, d placed) error {
	e, err := d.reach(c, s.Path, "directory", fs.FileMode.IsDir)
	if err != nil || e == nil {
		return err
	}
	defer e.Close()
	name := d.name(s.Path)
	r, err := e.openRoot(name)
	if err != nil {
		return err
	}
	defer r.Close()
	if _, err := r.Lstat("pyvenv.cfg"); errors.Is(err, fs.ErrNotExist) {
		c.Logf("keeping %s: it is no longer a Python virtual environment (no pyvenv.cfg)", name)
		return nil
	} else if err != nil {
		return err
	}
	if err := removeOwnDir(c, e, name); err != nil {
		// What is left, such as a locked file, is still the environment's
		// for the next removal.
		if _, cerr := r.Lstat("pyvenv.cfg"); errors.Is(cerr, fs.ErrNotExist) {
			err = errors.Join(err, r.WriteFile("pyvenv.cfg", []byte("# tend could not delete all of this environment\n"), 0o644))
		}
		return err
	}
	return nil
}

// removeOwnDir removes the directory e, which the config names path, with
// everything in it, except what resources staying in the config manage and
// the directories that hold it. When one of them, such as a directory, has
// path too, only what is in it goes.
func removeOwnDir(c *resource.Ctx, e *entry, path string) error {
	if !staying(c, path) && !stayingUnder(c, path) {
		return e.removeAll()
	}
	// Its user may put links in it meanwhile: every step goes through r.
	r, err := e.openRoot(path)
	if err != nil {
		return err
	}
	defer r.Close()
	return sweepIn(c, r, ".", func(p string) bool {
		if staying(c, p) {
			c.Logf("keeping %s: %s needs it", path, p)
			return true
		}
		return false
	}, r.RemoveAll)
}

// sweepIn calls fn with the name inside r of every entry under dir ("."
// for all of r) that keep, given the entry's path, does not keep, except
// a directory, not a link, that holds a path a resource staying in the
// config manages: that one is entered instead. Every step goes through r.
func sweepIn(c *resource.Ctx, r *os.Root, dir string, keep func(p string) bool, fn func(name string) error) error {
	d, err := r.Open(dir)
	if err != nil {
		return err
	}
	entries, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if dir != "." {
			name = dir + "/" + name
		}
		p := filepath.Join(r.Name(), name)
		switch {
		case keep(p):
		case !stayingUnder(c, p):
			err = fn(name)
		case e.IsDir():
			err = sweepIn(c, r, name, keep, fn)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// clearIn removes everything in r but what other resources manage, keeping
// r itself.
func clearIn(c *resource.Ctx, r *os.Root) error {
	return sweepIn(c, r, ".", func(p string) bool { return c.Managed[p] }, r.RemoveAll)
}

// rebuildVenv clears the environment r as clearIn does, then runs build.
// What it clears waits in a stash inside r until build succeeds: a failed
// build is cleared in turn and the stash put back, so what was there
// stays. Every move goes through r, so the environment's user, putting
// links in it meanwhile, leads none outside it.
func rebuildVenv(c *resource.Ctx, r *os.Root, build func() error) error {
	stash, err := makeStash(r)
	if err != nil {
		return err
	}
	managed := func(p string) bool { return c.Managed[p] }
	err = sweepIn(c, r, ".", managed, func(name string) error {
		if name == stash {
			return nil
		}
		dst := stash + "/" + name
		if err := r.MkdirAll(dirIn(dst), 0o700); err != nil {
			return err
		}
		return r.Rename(name, dst)
	})
	if err != nil {
		return errors.Join(err, unstash(r, stash))
	}
	if err := build(); err != nil {
		cerr := sweepIn(c, r, ".", managed, func(name string) error {
			if name == stash {
				return nil
			}
			return r.RemoveAll(name)
		})
		if cerr != nil {
			return errors.Join(err, cerr, fmt.Errorf("what was in %s is in %s", r.Name(), filepath.Join(r.Name(), stash)))
		}
		return errors.Join(err, unstash(r, stash))
	}
	return r.RemoveAll(stash)
}

// makeStash makes the directory rebuildVenv stashes in, root's alone, in r.
func makeStash(r *os.Root) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	stash := ".tend-rebuild-" + hex.EncodeToString(b[:])
	return stash, r.Mkdir(stash, 0o700)
}

// unstash puts what rebuildVenv stashed back in r and removes the stash;
// it is kept when that fails.
func unstash(r *os.Root, stash string) error {
	if err := moveBack(r, stash, "."); err != nil {
		return fmt.Errorf("put back what was in %s: %w; the rest is in %s", r.Name(), err, filepath.Join(r.Name(), stash))
	}
	return r.RemoveAll(stash)
}

// moveBack moves each entry of from to the same name under to, inside r;
// a directory that is at both, one rebuildVenv entered, is entered too.
func moveBack(r *os.Root, from, to string) error {
	d, err := r.Open(from)
	if err != nil {
		return err
	}
	entries, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return err
	}
	for _, e := range entries {
		src, dst := from+"/"+e.Name(), e.Name()
		if to != "." {
			dst = to + "/" + dst
		}
		if e.IsDir() {
			if fi, err := r.Lstat(dst); err == nil && fi.IsDir() {
				if err := moveBack(r, src, dst); err != nil {
					return err
				}
				continue
			}
		}
		if err := r.Rename(src, dst); err != nil {
			return err
		}
	}
	return nil
}
