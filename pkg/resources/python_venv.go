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
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// PythonVenvSpec is a Python virtual environment.
type PythonVenvSpec struct {
	Path               string `hcl:"path" json:"path" doc:"Absolute path of the environment, such as \"/opt/app/venv\". Its parent directory must exist."`
	Python             string `hcl:"python,optional" json:"python" doc:"Interpreter to build it with, run as user: a command in PATH, such as \"python3.12\", or an absolute path, such as \"/usr/local/bin/python3.12\" from a uv_python. On the Debian family its venv module is the python3-venv package (python3.X-venv for another version). Default \"python3\"."`
	SystemSitePackages bool   `hcl:"system_site_packages,optional" json:"system_site_packages,omitempty" doc:"Let the environment import the packages installed for the interpreter itself, such as the distribution's python3-* packages, besides its own (include-system-site-packages in pyvenv.cfg)."`
	User               string `hcl:"user,optional" json:"user" doc:"Owns the environment and everything in it: venv builds it, and pip_package runs pip in it, as this user. For root, its parent directory must be one that no other user can change, and tend leaves only root able to write in the environment's directory before building it. Default \"root\"."`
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
	// what other resources manage.
	Owners []string `json:"owners"`
}

type venvData struct {
	// SystemSitePackages is an adopted environment's setting, kept when
	// tend changed it.
	SystemSitePackages *bool `json:"system_site_packages,omitempty"`
	// Owner is an adopted environment directory's "uid:gid", kept when
	// tend changed ownership.
	Owner string `json:"owner,omitempty"`
}

type venvImpl struct{}

// PythonVenv manages a Python virtual environment.
var PythonVenv = resource.Define[PythonVenvSpec, venvObserved, venvData]("python_venv",
	"A Python virtual environment, built by the venv module of an interpreter as the one user who owns it. tend manages the Python it is built on, whether it sees the interpreter's own packages, and that the user owns everything in it; its packages are pip_package resources. When that Python changes version, place or build (such as free-threaded or PyPy), by a change of python or an upgrade of the host's Python, tend rebuilds it empty, keeping files other resources manage in it: list it in the triggers of its pip_package resources so they install again. Removing an environment tend created deletes it; removing an adopted one restores its owner and system_site_packages.",
	true, venvImpl{})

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
	return o, true, nil
}

// openVenv opens the directory at path, an environment, as an os.Root:
// tend reads and changes what is in it through r, so a link its user puts
// in it leads nowhere outside. A link at path itself is not followed,
// since the user may own the parent directory too: r is the directory
// that was at path when it was opened. r is nil when nothing is at path.
func openVenv(path string) (*os.Root, error) {
	fi, err := lstat(path)
	if err != nil || fi == nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s exists but is not a directory", path)
	}
	parent, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	// OpenRoot follows a link inside parent: what it opened must be what
	// is at path now.
	base := filepath.Base(path)
	r, err := parent.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	now, err := parent.Lstat(base)
	if err == nil {
		var opened os.FileInfo
		if opened, err = r.Stat("."); err == nil && !os.SameFile(now, opened) {
			err = fmt.Errorf("%s was replaced while tend opened it", path)
		}
	}
	if err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// openVenvCfg opens the pyvenv.cfg of the environment r, not following a
// link there: its user could point one at any file. f is nil when there is
// none.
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

func pythonMissing(python string) error {
	return fmt.Errorf("%s is not installed: install it first, with an apt_package or dnf_package in depends_on", python)
}

// venvOwner is the account of the user who owns the environment.
func venvOwner(c *resource.Ctx, user string) (account, error) {
	a, ok, err := lookupAccount(c, user)
	if err == nil && !ok {
		err = fmt.Errorf("user %s does not exist", user)
	}
	return a, err
}

func (venvImpl) Create(c *resource.Ctx, s *PythonVenvSpec, existing *venvObserved) (venvData, error) {
	if existing != nil {
		return adoptVenv(c, s, *existing)
	}
	// venv would make missing parents, root's, which nothing removes.
	if err := checkParent(s.Path); err != nil {
		return venvData{}, err
	}
	a, err := venvOwner(c, s.User)
	if err != nil {
		return venvData{}, err
	}
	if err := mayBuild(s.Path, a); err != nil {
		return venvData{}, err
	}
	// Read found nothing, or an empty directory, which is built in.
	fi, err := lstat(s.Path)
	if err != nil {
		return venvData{}, err
	}
	made := fi == nil
	if made {
		// venv's own mode: 0777, less the umask.
		if err := os.Mkdir(s.Path, 0o777); err != nil {
			return venvData{}, err
		}
	}
	r, err := openVenv(s.Path)
	if err == nil && r == nil {
		err = fmt.Errorf("%s was removed while tend built it", s.Path)
	}
	if err != nil {
		if made {
			err = errors.Join(err, removeTree(s.Path))
		}
		return venvData{}, err
	}
	defer r.Close()
	before, err := handOver(r, a)
	if err != nil {
		if made {
			err = errors.Join(err, removeTree(s.Path))
		}
		return venvData{}, err
	}
	if err := makeVenv(c, s); err != nil {
		// A failed Create leaves nothing: Debian's venv without
		// python3-venv leaves an environment without pip, which the next
		// plan would adopt.
		if made {
			return venvData{}, errors.Join(err, removeTree(s.Path))
		}
		return venvData{}, errors.Join(err, clearIn(c, r), giveBack(r, before))
	}
	return venvData{}, nil
}

// handOver gives the directory r, where the environment is to be built, to
// a, who builds it, and returns its owner, group and mode before. For root
// it is sealed (sealDir). Once it is a's, it must still be empty: whatever
// anyone who could write in it put there since Read, such as a link, would
// lead the build. On an error it is given back.
func handOver(r *os.Root, a account) (before idMeta, err error) {
	d, err := r.Open(".")
	if err != nil {
		return before, err
	}
	defer d.Close()
	fi, err := d.Stat()
	if err != nil {
		return before, err
	}
	st := fi.Sys().(*syscall.Stat_t)
	before = idMeta{UID: int(st.Uid), GID: int(st.Gid), Mode: fi.Mode()}
	if err := d.Chown(a.UID, a.GID); err != nil {
		return before, err
	}
	if a.UID == 0 {
		err = sealDir(d, r.Name())
	}
	if err == nil {
		if _, err = d.Readdirnames(1); err == io.EOF {
			return before, nil
		}
		if err == nil {
			err = fmt.Errorf("%s is not empty any more: tend builds an environment only in an empty directory", r.Name())
		}
	}
	return before, errors.Join(err, setDirMeta(d, before))
}

// giveBack gives the directory r itself the owner, group and mode in m.
func giveBack(r *os.Root, m idMeta) error {
	d, err := r.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return setDirMeta(d, m)
}

// setDirMeta gives the directory d the owner, group and mode in m: the
// mode last, since a chown can clear its setgid bit.
func setDirMeta(d *os.File, m idMeta) error {
	if err := d.Chown(m.UID, m.GID); err != nil {
		return err
	}
	return d.Chmod(m.Mode)
}

// sealDir leaves only root able to write in the directory d, at path, which
// is root's, before root builds in it: anything another user put in it
// while the build runs could be run by it, such as a .pth file in
// site-packages, which ensurepip's Python runs as root. Its group and
// other users lose write, as venv's own mode leaves them without it; that
// also masks the entries of an ACL. A default ACL, which would give them
// what the build makes in it, is refused rather than removed: someone set
// it on purpose.
func sealDir(d *os.File, path string) error {
	acl, err := defaultACL(d)
	if err != nil {
		return err
	}
	if acl {
		return fmt.Errorf("%s has a default ACL, which would give other users write access to what root builds in it: remove it with setfacl -k, and its parent directory's, which a new directory inherits, or set user to the user the environment is for", path)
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

// mayBuild refuses a build as root where another user could rename what is
// at path: venv works on the path, so they could swap the environment for
// a link to a directory of theirs, holding links to any file, while root
// writes into it. The user an environment is for builds it themselves,
// with only their own rights, wherever it is.
func mayBuild(path string, a account) error {
	if a.UID != 0 {
		return nil
	}
	dir := filepath.Dir(path)
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	switch st := fi.Sys().(*syscall.Stat_t); {
	case st.Uid != 0:
		owner := userName(st.Uid)
		return fmt.Errorf("parent directory %s is %s's, who could swap %s for a link while root builds it: set user = %q, or choose a directory only root can change", dir, owner, path, owner)
	case othersRename(fi.Mode()):
		return fmt.Errorf("parent directory %s is writable by other users, who could swap %s for a link while root builds it: choose a directory only root can change, or set user to the user it is for", dir, path)
	}
	return nil
}

// othersRename reports whether users besides its owner can rename the
// entries of a directory with mode m: its group or every user can write
// it, and no sticky bit leaves each entry to its own owner.
func othersRename(m fs.FileMode) bool {
	return m&0o022 != 0 && m&fs.ModeSticky == 0
}

// adoptVenv records what removal restores, then converges. A failed
// convergence puts that back.
func adoptVenv(c *resource.Ctx, s *PythonVenvSpec, existing venvObserved) (venvData, error) {
	a, err := venvOwner(c, s.User)
	if err != nil {
		return venvData{}, err
	}
	var d venvData
	if existing.SystemSitePackages != s.SystemSitePackages {
		v := existing.SystemSitePackages
		d.SystemSitePackages = &v
	}
	if !slices.Equal(existing.Owners, []string{userName(uint32(a.UID))}) {
		r, err := openVenv(s.Path)
		if err == nil && r == nil {
			err = fmt.Errorf("%s does not exist", s.Path)
		}
		if err != nil {
			return venvData{}, err
		}
		fi, err := r.Stat(".")
		r.Close()
		if err != nil {
			return venvData{}, err
		}
		st := fi.Sys().(*syscall.Stat_t)
		d.Owner = fmt.Sprintf("%d:%d", st.Uid, st.Gid)
	}
	if err := convergeVenv(c, s, a, existing); err != nil {
		return venvData{}, errors.Join(err, restoreVenv(c, s.Path, d))
	}
	return d, nil
}

func (venvImpl) Update(c *resource.Ctx, s *PythonVenvSpec, current venvObserved, _ venvData) error {
	a, err := venvOwner(c, s.User)
	if err != nil {
		return err
	}
	return convergeVenv(c, s, a, current)
}

// convergeVenv gives everything in the environment to its user, a, when
// someone else owns some of it, then rebuilds it as a when its Python is
// not the one python names, else sets system_site_packages. For root, the
// rebuild first leaves only root able to write in what it keeps (sealIn).
func convergeVenv(c *resource.Ctx, s *PythonVenvSpec, a account, current venvObserved) error {
	want, err := interpreter(c, s.Python, s.User)
	if resource.CommandMissing(err) {
		return pythonMissing(s.Python)
	}
	if err != nil {
		return err
	}
	rebuild := current.Python != want
	if rebuild {
		if err := mayBuild(s.Path, a); err != nil {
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
	// First: a rebuilds it in a tree that is theirs alone.
	if !slices.Equal(current.Owners, []string{userName(uint32(a.UID))}) {
		if err := ownTree(c, s.Path, a.UID, a.GID); err != nil {
			return err
		}
	}
	switch {
	case rebuild:
		if a.UID == 0 {
			if err := sealIn(c, r, "."); err != nil {
				return err
			}
		}
		c.Logf("rebuild %s: Python %s → %s; its packages are removed", s.Path, current.Python, want)
		return rebuildVenv(c, r, func() error { return makeVenv(c, s) })
	case current.SystemSitePackages != s.SystemSitePackages:
		// Python reads the line at each start.
		return setSystemSite(r, s.SystemSitePackages)
	}
	return nil
}

// makeVenv builds the environment at s.Path with the venv module of
// s.Python, as s.User, the directory being theirs: what they or anyone
// they let write in it put there, a link included, leads the build only
// where s.User can write anyway. As root, mayBuild has checked that nobody
// else can lead it. ensurepip installs pip offline, from wheels the
// interpreter carries. It starts in /: before 3.11, -m puts the working
// directory first in sys.path, and a venv.py in the home would be run.
func makeVenv(c *resource.Ctx, s *PythonVenvSpec) error {
	args := []string{"-m", "venv"}
	if s.SystemSitePackages {
		args = append(args, "--system-site-packages")
	}
	args = append(args, s.Path)
	c.Logf("%s %s", s.Python, strings.Join(args, " "))
	_, err := c.Run(resource.Command{Name: s.Python, Args: append([]string{"-I"}, args...), User: s.User, Dir: "/"})
	if resource.CommandMissing(err) {
		return pythonMissing(s.Python)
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
	_, err = replaceFileIn(r, "pyvenv.cfg", path, f, nil, func(old []byte) ([]byte, error) {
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

func (venvImpl) Delete(c *resource.Ctx, s *PythonVenvSpec, d venvData) error {
	own := state.Owned // TODO(ownership): remove
	if own == state.Adopted {
		return restoreVenv(c, s.Path, d)
	}
	if !stayingUnder(c, s.Path) {
		// os.RemoveAll follows no link, at path or under it.
		return removeTree(s.Path)
	}
	r, err := openVenv(s.Path)
	if err != nil || r == nil {
		return err
	}
	defer r.Close()
	// What a resource staying in the config manages in it stays, with the
	// directories that hold it, as directory's removal keeps them.
	return sweepIn(c, r, ".", func(p string) bool {
		if staying(c, p) {
			c.Logf("keeping %s: %s needs it", filepath.Dir(p), p)
			return true
		}
		return false
	}, r.RemoveAll)
}

// restoreVenv puts back what d recorded of an adopted environment. The
// environment stays, rebuilt if tend rebuilt it; without pyvenv.cfg there
// is nothing to restore.
func restoreVenv(c *resource.Ctx, path string, d venvData) error {
	r, err := openVenv(path)
	if err != nil || r == nil {
		return err
	}
	defer r.Close()
	f, err := openVenvCfg(r)
	if err != nil || f == nil {
		return err
	}
	f.Close()
	if d.SystemSitePackages != nil {
		if err := setSystemSite(r, *d.SystemSitePackages); err != nil {
			return err
		}
	}
	if d.Owner == "" {
		return nil
	}
	u, g, _ := strings.Cut(d.Owner, ":")
	uid, err := strconv.Atoi(u)
	if err != nil {
		return fmt.Errorf("recorded owner %q: %w", d.Owner, err)
	}
	gid, err := strconv.Atoi(g)
	if err != nil {
		return fmt.Errorf("recorded owner %q: %w", d.Owner, err)
	}
	return ownTree(c, path, uid, gid)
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
