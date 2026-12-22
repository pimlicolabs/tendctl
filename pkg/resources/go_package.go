package resources

import (
	"crypto/rand"
	"debug/buildinfo"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/mod/module"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// GoPackageSpec is a Go program go install builds, for every user or for
// one. Tags has no omitempty: null (the go configuration's tags, any
// accepted) and [] (none) differ.
type GoPackageSpec struct {
	Package string   `hcl:"package" json:"package" doc:"Path of the main package to build, such as \"golang.org/x/tools/gopls\" or \"github.com/golang-migrate/migrate/v4/cmd/migrate\". The program is named after its last element, or the one before a major-version suffix such as /v2."`
	Version string   `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this module version installed, with its \"v\", such as \"v0.20.0\", or a pseudo-version such as \"v0.0.0-20240101000000-abcdefabcdef\". Omit it to install the latest version and accept any version after, so changes by hand are not drift."`
	Tags    []string `hcl:"tags,optional" json:"tags" doc:"Build tags, such as [\"postgres\"] for golang-migrate's database drivers. When set, the program is built with exactly these, in place of any -tags in GOFLAGS, and must have been, besides the fips140 tag go adds for GOFIPS140; [] builds it with none. Omit it to build with the go configuration's tags, none by default, and accept any."`
	User    string   `hcl:"user,optional" json:"user,omitempty" doc:"Install it for this user, building as them, into ~/.local/bin, which login shells put on PATH. Their home directory must exist. Omit it to install it for every user, building as root, into /usr/local/bin."`
}

var (
	// goTag is a build tag as go/build/constraint takes it.
	goTag = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)
	// goFIPSTag is the tag go adds to a build when GOFIPS140 names a
	// module version, such as fips140v1.26 for v1.26.0, the default of Red
	// Hat's go. The program records it with the tags asked for.
	goFIPSTag = regexp.MustCompile(`^fips140v[0-9]+\.[0-9]+$`)
)

func (s *GoPackageSpec) Normalize() error {
	if err := checkGoPackage(s.Package); err != nil {
		return err
	}
	if s.Version != "" && !goVersionOK(s.Version) {
		if !strings.HasPrefix(s.Version, "v") && goVersionOK("v"+s.Version) {
			return fmt.Errorf("version %q must be one exact version: write it with its v: %q", s.Version, "v"+s.Version)
		}
		return fmt.Errorf("version %q must be one exact version, such as \"v1.2.3\" or a pseudo-version: not a query such as \"v1.2\" or \"latest\", a branch or a commit", s.Version)
	}
	for i, t := range s.Tags {
		if !goTag.MatchString(t) {
			return fmt.Errorf("tag %q must be one build tag: letters, digits, \"_\" and \".\"", t)
		}
		if goFIPSTag.MatchString(t) {
			return fmt.Errorf("tag %q is the one go adds for GOFIPS140: set GOFIPS140 in the go configuration instead (go env -w)", t)
		}
		if slices.Contains(s.Tags[:i], t) {
			return fmt.Errorf("tag %q is listed twice", t)
		}
	}
	// Sorted, as tend reads them from a program. Sorted in place: [] stays
	// [], set to none, apart from unset.
	slices.Sort(s.Tags)
	if s.User != "" {
		return checkAccountName("user", s.User)
	}
	return nil
}

// checkGoPackage requires the path of a package in a module, as go install
// takes it with @version: an import path whose first element is a domain
// name, as a module path's is, and no pattern.
func checkGoPackage(p string) error {
	if strings.Contains(p, "@") {
		return fmt.Errorf("package %q must be a package path: put the version in version", p)
	}
	first, _, _ := strings.Cut(p, "/")
	if module.CheckImportPath(p) != nil || strings.Contains(p, "...") || module.CheckPath(first) != nil {
		return fmt.Errorf("package %q must be the path of a package in a module, such as \"golang.org/x/tools/gopls\": not a pattern (...), a local path or a standard-library command", p)
	}
	return nil
}

// goVersionOK reports whether v is one exact module version, as go install
// takes it and a program records it: a canonical semantic version with its
// "v", a pseudo-version, or either with +incompatible.
func goVersionOK(v string) bool {
	return v != "" && module.CanonicalVersion(v) == v
}

// goExe is the name go install gives the program of package p, as Go's
// exeFromImportPath does: its last element, or the one before it when the
// last is a major-version suffix, such as v2 (not v0, v1 or v02).
func goExe(p string) string {
	dir, elem := path.Split(p)
	if dir != "" && goMajor(elem) {
		elem = path.Base(dir)
	}
	return elem
}

// goMajor is Go's isVersionElement: v2, v3, v10, but not v0, v1 or v05.
func goMajor(s string) bool {
	if len(s) < 2 || s[0] != 'v' || s[1] == '0' || s[1] == '1' && len(s) == 2 {
		return false
	}
	return strings.Trim(s[1:], "0123456789") == ""
}

// goObserved is what a program was built from, as its build info records
// it. Version and tags are observed only when the spec sets them.
type goObserved struct {
	Package string   `json:"package"`
	Version string   `json:"version,omitempty"`
	Tags    []string `json:"tags,omitempty"`
}

// goPackageData is the undo data.
type goPackageData struct {
	// Backup holds the file that was at the path when tend adopted it.
	Backup string `json:"backup,omitempty"`
}

type goPackageImpl struct{}

var GoPackage = resource.Define[GoPackageSpec, goObserved, goPackageData]("go_package",
	"A Go program built with go install: for every user, as root, into /usr/local/bin; or for one user, as them, into ~/.local/bin. go must be on PATH first: Go's own archive or a versioned Debian toolchain is linked as /usr/local/bin/go. tend reads the package, version and build tags a program was built from out of the binary itself, so a program replaced or rebuilt by hand shows as drift. The host's Go configuration (go env: GOPROXY, GOPRIVATE, GOTOOLCHAIN) applies. Removing a program tend installed deletes it; removing an adopted one puts back the file that was there before. A change in triggers rebuilds it.",
	false, goPackageImpl{})

// ID is the program's file: its name, and whose it is.
func (goPackageImpl) ID(s *GoPackageSpec) string {
	if s.User != "" {
		return goExe(s.Package) + " (user " + s.User + ")"
	}
	return goExe(s.Package)
}

// Read reads the program's build info, so it needs no go: a plan works
// before go is installed.
func (goPackageImpl) Read(c *resource.Ctx, s *GoPackageSpec) (goObserved, bool, error) {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return goObserved{}, false, err
	}
	p, err := readGoBin(sc, goExe(s.Package))
	if err != nil || p == nil {
		return goObserved{}, false, err
	}
	o := goObserved{Package: p.Package}
	if s.Version != "" {
		o.Version = p.Version
	}
	if s.Tags != nil {
		o.Tags = p.Tags
	}
	return o, true, nil
}

func (goPackageImpl) Desired(c *resource.Ctx, s *GoPackageSpec) (goObserved, error) {
	return goObserved{Package: s.Package, Version: s.Version, Tags: s.Tags}, nil
}

// Create installs the program. An adopted file is copied to a backup
// first, whatever it holds, and left as it is when it is already what the
// spec asks for, or when the build fails.
func (g goPackageImpl) Create(c *resource.Ctx, s *GoPackageSpec, existing *goObserved) (goPackageData, error) {
	sc, err := needScope(c, s.User)
	if err != nil {
		return goPackageData{}, err
	}
	exe := goExe(s.Package)
	if existing == nil {
		return goPackageData{}, goInstall(c, s, sc, goTarget(s, nil, false, false))
	}
	backup, err := goBackup(c, sc, exe)
	if err != nil {
		return goPackageData{}, err
	}
	d := goPackageData{Backup: backup}
	desired, _ := g.Desired(c, s)
	if existing.Package == desired.Package && existing.Version == desired.Version && slices.Equal(existing.Tags, desired.Tags) {
		return d, nil
	}
	installed, err := readGoBin(sc, exe)
	if err == nil {
		err = goInstall(c, s, sc, goTarget(s, installed, false, false))
	}
	if err != nil {
		// A failed Create leaves nothing: the original is still in place.
		if rerr := os.Remove(backup); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return goPackageData{}, errors.Join(err, rerr)
		}
		return goPackageData{}, err
	}
	return d, nil
}

// Update rebuilds the program. What shows converged in current is rebuilt
// as installed, so an attribute ignore_changes holds keeps its value.
func (goPackageImpl) Update(c *resource.Ctx, s *GoPackageSpec, current goObserved, d goPackageData) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	installed, err := readGoBin(sc, goExe(s.Package))
	if err != nil {
		return err
	}
	return goInstall(c, s, sc, goTarget(s, installed, current.Version == s.Version, slices.Equal(current.Tags, s.Tags)))
}

// Trigger rebuilds the program as it is installed, such as with a new Go:
// a trigger never upgrades it.
func (goPackageImpl) Trigger(c *resource.Ctx, s *GoPackageSpec) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	installed, err := readGoBin(sc, goExe(s.Package))
	if err != nil {
		return err
	}
	return goInstall(c, s, sc, goTarget(s, installed, true, true))
}

// Delete removes a program tend installed, if it still holds the package,
// and puts back an adopted file from its backup. It needs no go.
func (goPackageImpl) Delete(c *resource.Ctx, s *GoPackageSpec, d goPackageData) error {
	own := state.Owned // TODO(ownership): remove
	adopted := own == state.Adopted && d.Backup != ""
	sc, ok, err := toolScope(c, s.User)
	if err != nil {
		return err
	}
	if !ok {
		// The user or their home is gone, with the program.
		if adopted {
			if err := os.Remove(d.Backup); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	}
	exe := goExe(s.Package)
	if adopted {
		if err := goMakeBin(c, sc); err != nil {
			return err
		}
		r, name, err := goBin(sc, exe)
		if err != nil {
			return err
		}
		if r == nil {
			return fmt.Errorf("%s does not exist", sc.Bin)
		}
		defer r.Close()
		return restoreIn(r, name, d.Backup)
	}
	r, name, err := goBin(sc, exe)
	if err != nil || r == nil {
		return err
	}
	defer r.Close()
	f, err := goOpenProgram(r, name)
	if errors.Is(err, errGoNotRegular) {
		return nil
	}
	if err != nil || f == nil {
		return err
	}
	p := readGoProgram(f)
	f.Close()
	if p.Package != s.Package {
		c.Logf("kept %s: it holds %s, not %s", filepath.Join(r.Name(), name), p.Package, s.Package)
		return nil
	}
	return r.Remove(name)
}

// ManagedPaths keeps the program from a directory that purges, present or
// not. A user who does not exist yet has none.
func (goPackageImpl) ManagedPaths(c *resource.Ctx, s *GoPackageSpec) ([]string, error) {
	if s.User == "" {
		return []string{filepath.Join(everyUser.Bin, goExe(s.Package))}, nil
	}
	a, ok, err := lookupAccount(c, s.User)
	if err != nil || !ok || !filepath.IsAbs(a.Home) {
		return nil, err
	}
	return []string{filepath.Join(a.Home, ".local/bin", goExe(s.Package))}, nil
}

// notGoProgram is the package of a file that holds no Go program, or one
// without build info.
const notGoProgram = "(not a Go program)"

// goProgram is what a Go program's build info records.
type goProgram struct {
	// Package is the main package's path, or notGoProgram.
	Package string
	// Version is its module's version: "(devel)" for a build in a checkout.
	Version string
	// Tags are its build tags, sorted.
	Tags []string
}

// readGoProgram reads the build info of a program file: Go's own reader,
// which needs no go and reads the build info of Go 1.18 and later.
func readGoProgram(f io.ReaderAt) goProgram {
	bi, err := buildinfo.Read(f)
	if err != nil {
		return goProgram{Package: notGoProgram}
	}
	return goProgramOf(bi)
}

// goProgramOf is what build info says a program was built from. The tag go
// adds for GOFIPS140 is the toolchain's, not one asked for: left out.
func goProgramOf(bi *debug.BuildInfo) goProgram {
	p := goProgram{Package: bi.Path, Version: bi.Main.Version}
	for _, s := range bi.Settings {
		if s.Key != "-tags" {
			continue
		}
		for _, t := range strings.Split(s.Value, ",") {
			if t != "" && !goFIPSTag.MatchString(t) {
				p.Tags = append(p.Tags, t)
			}
		}
		slices.Sort(p.Tags)
	}
	return p
}

// goBuild is what an install builds: a module version, or "latest", and
// build tags.
type goBuild struct {
	Version string
	// Tags are given to go install, which builds with exactly these, in
	// place of any -tags in GOFLAGS; empty builds without tags. Nil leaves
	// them to the go configuration, and accepts any.
	Tags []string
}

// goTarget is what an install of s builds, given the program installed
// now, nil when none. Without a version in s, the version installed is kept
// when the program holds s's package at a module version, so a repair, a
// change of tags or a trigger rebuilds it without upgrading; else it is
// s's version, or "latest". keepVersion and keepTags keep what is
// installed, also when s asks for another: Update passes them for what
// shows converged, so an attribute ignore_changes holds keeps its value,
// and Trigger passes both, to rebuild the program as it is. Tags s does
// not set are the go configuration's (b.Tags nil); tags s sets are given
// to go, the installed ones as well, none included.
func goTarget(s *GoPackageSpec, installed *goProgram, keepVersion, keepTags bool) goBuild {
	b := goBuild{Version: s.Version, Tags: s.Tags}
	same := installed != nil && installed.Package == s.Package
	if same && goVersionOK(installed.Version) && (s.Version == "" || keepVersion) {
		b.Version = installed.Version
	}
	if b.Version == "" {
		b.Version = "latest"
	}
	if same && keepTags && s.Tags != nil {
		b.Tags = append([]string{}, installed.Tags...)
	}
	return b
}

// goInstallArgs are go's arguments to build pkg as b says. -tags, even
// empty, replaces the -tags of GOFLAGS.
func goInstallArgs(pkg string, b goBuild) []string {
	args := []string{"install"}
	if b.Tags != nil {
		args = append(args, "-tags="+strings.Join(b.Tags, ","))
	}
	return append(args, pkg+"@"+b.Version)
}

// goCheckBuilt checks that go built what was asked: pkg, at b's version
// unless that is "latest", with b's tags unless they are the go
// configuration's.
func goCheckBuilt(pkg string, b goBuild, p goProgram) error {
	switch {
	case p.Package != pkg:
		return fmt.Errorf("go install built %s, not %s", p.Package, pkg)
	case b.Version != "latest" && p.Version != b.Version:
		return fmt.Errorf("go installed %s@%s, not %s: write version as the program records it", pkg, p.Version, b.Version)
	case b.Tags != nil && !slices.Equal(p.Tags, b.Tags):
		return fmt.Errorf("go built %s with tags [%s], not [%s]", pkg, strings.Join(p.Tags, ","), strings.Join(b.Tags, ","))
	}
	return nil
}

// goInstall builds s's program with go install as sc's owner, from their
// home, with the host's go configuration, into a directory of its own, and
// puts it in place once it is verified: a failed install leaves the
// program there as it was, or nothing where there was none.
func goInstall(c *resource.Ctx, s *GoPackageSpec, sc scope, b goBuild) error {
	gobin, ok := sc.lookTool("go")
	if !ok {
		return fmt.Errorf("%s is not installed: install it first, with apt_package %q (Debian family) or dnf_package %q (RHEL family) in depends_on", "go", "golang-go", "golang")
	}
	if err := goMakeBin(c, sc); err != nil {
		return err
	}
	// In /tmp, which every builder reaches and their go uses too (E9 passes
	// no TMPDIR), not under the agent's TMPDIR, which may be root's alone
	// (pam_tmpdir's /tmp/user/0).
	tmp, err := os.MkdirTemp("/tmp", "tend-go-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.Chown(tmp, sc.Owner.UID, sc.Owner.GID); err != nil {
		return err
	}
	args := goInstallArgs(s.Package, b)
	c.Logf("%s %s", gobin, strings.Join(args, " "))
	if _, err := c.Run(sc.command(gobin, args, "GOBIN="+tmp)); err != nil {
		return err
	}
	exe := goExe(s.Package)
	f, err := goOpenBuilt(filepath.Join(tmp, exe), sc.Owner.UID)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := goCheckBuilt(s.Package, b, readGoProgram(f)); err != nil {
		return err
	}
	r, name, err := goBin(sc, exe)
	if err != nil {
		return err
	}
	if r == nil {
		return fmt.Errorf("%s does not exist", sc.Bin)
	}
	defer r.Close()
	created, err := placeIn(r, name, f, sc.Owner.UID, sc.Owner.GID, 0o755, "", time.Time{})
	if err != nil || !created {
		return err
	}
	// A new program gets the label policy gives its path, as restorecon
	// would: a user's ~/.local/bin, made by mkdir, has ~/.local's label.
	// When it cannot, the program goes: a failed install leaves nothing
	// where there was nothing, which the next plan would adopt.
	if err := labelNew(c, filepath.Join(r.Name(), name)); err != nil {
		return errors.Join(err, r.Remove(name))
	}
	return nil
}

// goOpenBuilt opens the program go install wrote: a regular file of the
// builder's, so that a user who builds cannot have tend copy a file of
// someone else's, linked there, into their bin.
func goOpenBuilt(file string, uid int) (*os.File, error) {
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("go install built no %s", filepath.Base(file))
	}
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && (!fi.Mode().IsRegular() || int(fi.Sys().(*syscall.Stat_t).Uid) != uid) {
		err = fmt.Errorf("%s is not a file go install wrote", file)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// goMakeBin makes the directory sc's programs go in: /usr/local/bin, or
// for a user ~/.local/bin, made as them so that it is theirs. It stays at
// removal.
func goMakeBin(c *resource.Ctx, sc scope) error {
	if sc.User == "" {
		return os.MkdirAll(sc.Bin, 0o755)
	}
	_, err := c.Run(sc.command("mkdir", []string{"-p", sc.Bin}))
	return err
}

// goBin opens what holds sc's programs as an os.Root and gives the name in
// it of the program exe: /usr/local/bin and exe for every user; for a user
// their home and .local/bin/<exe>, so a link in the home cannot lead tend,
// which runs as root, out of it. r is nil when /usr/local/bin or the home
// is missing; the caller closes it.
func goBin(sc scope, exe string) (r *os.Root, name string, err error) {
	if sc.User != "" {
		r, ok, err := openHome(sc.Owner)
		if err != nil || !ok {
			return nil, "", err
		}
		return r, ".local/bin/" + exe, nil
	}
	r, err = os.OpenRoot(sc.Bin)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return r, exe, nil
}

// errGoNotRegular is goOpenProgram's error for something at the program's
// path that is not a regular file.
var errGoNotRegular = errors.New("not a regular file: go_package manages the program go install writes there")

// goOpenProgram opens the program file name in r, without following a link
// at it. f is nil when nothing is there, also when a directory on the way
// is missing or not a directory. A link, a directory or another file that
// is not regular is errGoNotRegular; a link on the way that leads out of r is
// an error.
func goOpenProgram(r *os.Root, name string) (*os.File, error) {
	path := filepath.Join(r.Name(), name)
	f, err := openNoFollowIn(r, name)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return nil, nil
	case errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENXIO):
		return nil, fmt.Errorf("%s is %w", path, errGoNotRegular)
	case escapes(err):
		return nil, leadsOutside(r, path)
	case err != nil:
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is %w", path, errGoNotRegular)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// readGoBin reads the build info of sc's program exe: nil when nothing is
// there.
func readGoBin(sc scope, exe string) (*goProgram, error) {
	r, name, err := goBin(sc, exe)
	if err != nil || r == nil {
		return nil, err
	}
	defer r.Close()
	f, err := goOpenProgram(r, name)
	if err != nil || f == nil {
		return nil, err
	}
	defer f.Close()
	p := readGoProgram(f)
	return &p, nil
}

// goBackup copies the program file of sc's exe, whatever it holds, to the
// backup of its path, with its owner, mode, mtime and label.
func goBackup(c *resource.Ctx, sc scope, exe string) (string, error) {
	r, name, err := goBin(sc, exe)
	if err != nil {
		return "", err
	}
	if r == nil {
		return "", fmt.Errorf("%s does not exist", sc.Bin)
	}
	defer r.Close()
	f, err := goOpenProgram(r, name)
	if err == nil && f == nil {
		err = fs.ErrNotExist
	}
	path := filepath.Join(r.Name(), name)
	if err != nil {
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
		return "", err
	}
	dst := backupPath(c, path, path)
	// The very file opened in r, never a path the user could swap.
	if err := copyFile("/proc/self/fd/"+strconv.Itoa(int(f.Fd())), dst); err != nil {
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	return dst, os.Chtimes(dst, time.Time{}, fi.ModTime())
}

// restoreIn puts the backup back at name in r, byte for byte, with its
// owner, mode, mtime, label and other extended attributes, and removes the
// backup. A backup already restored is no error.
func restoreIn(r *os.Root, name, backup string) error {
	src, err := os.Open(backup)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer src.Close()
	fi, err := src.Stat()
	if err != nil {
		return err
	}
	st := fi.Sys().(*syscall.Stat_t)
	if _, err := placeIn(r, name, src, int(st.Uid), int(st.Gid), fi.Mode()&permBits, backup, fi.ModTime()); err != nil {
		return err
	}
	return os.Remove(backup)
}

// placeIn puts a copy of src at name in r, replacing what is there
// atomically: a new file beside it is renamed over it, so a program running
// from the old file runs on, and a link on the way that leads out of r is
// refused. The copy is owned by uid:gid with mode, and gets the extended
// attributes (the SELinux label, ACLs, file capabilities) and inode flags
// of the file at like, or when like is "" of the regular file it replaces;
// a new file keeps what it inherits from its directory. A non-zero mtime is
// set. An immutable or append-only file or directory is refused. created
// is true when no regular file was at name.
func placeIn(r *os.Root, name string, src *os.File, uid, gid int, mode fs.FileMode, like string, mtime time.Time) (created bool, err error) {
	path := filepath.Join(r.Name(), name)
	dir := dirIn(name)
	if err := refuseLockedIn(r, dir); err != nil {
		if escapes(err) {
			return false, leadsOutside(r, path)
		}
		return false, err
	}
	created = true
	old, err := openNoFollowIn(r, name)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENXIO):
		// Nothing, or something the rename replaces without following.
	case escapes(err):
		return false, leadsOutside(r, path)
	case err != nil:
		return false, err
	default:
		defer old.Close()
		fi, err := old.Stat()
		if err != nil {
			return false, err
		}
		if fi.Mode().IsRegular() {
			created = false
			flags, ok, err := fdFlags(old)
			if err != nil {
				return false, err
			}
			if ok {
				if err := lockedError(path, flags); err != nil {
					return false, err
				}
			}
			if like == "" {
				like = "/proc/self/fd/" + strconv.Itoa(int(old.Fd()))
			}
		}
	}

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return false, err
	}
	tmpName := dir + "/." + baseIn(name) + ".tend-" + hex.EncodeToString(suffix[:])
	tmp, err := r.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	defer r.Remove(tmpName)
	defer tmp.Close()
	fi, err := src.Stat()
	if err != nil {
		return false, err
	}
	if _, err := io.Copy(tmp, io.NewSectionReader(src, 0, fi.Size())); err != nil {
		return false, err
	}
	// Owner, then mode: chown clears setuid. The extended attributes last,
	// so file capabilities, which writing and chown drop, stay.
	if err := tmp.Chown(uid, gid); err != nil {
		return false, err
	}
	if err := tmp.Chmod(mode); err != nil {
		return false, err
	}
	if like != "" {
		if err := keepInode(tmp, like, 0); err != nil {
			return false, err
		}
	}
	if err := tmp.Sync(); err != nil {
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if !mtime.IsZero() {
		if err := r.Chtimes(tmpName, mtime, mtime); err != nil {
			return false, err
		}
	}
	return created, r.Rename(tmpName, name)
}
