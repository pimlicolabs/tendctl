package resources

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	udiff "github.com/aymanbagabas/go-udiff"
	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// meta is the ownership and permissions of a path.
type meta struct {
	Mode  string `json:"mode"`
	Owner string `json:"owner"`
	Group string `json:"group"`
}

// idMeta is a new file's numeric owner, group and permissions.
type idMeta struct {
	UID, GID int
	Mode     fs.FileMode
}

// checkPath requires an absolute, clean path.
func checkPath(p string) error {
	if !filepath.IsAbs(p) {
		return fmt.Errorf("path %q must be absolute", p)
	}
	if filepath.Clean(p) != p {
		return fmt.Errorf("path %q is not clean; write %q", p, filepath.Clean(p))
	}
	return nil
}

// checkParent requires path's parent to be a directory, so a type can
// tell a missing parent apart from its own errors. tend never creates it.
// A parent that is a symlink to a directory, such as /var/run, is followed.
func checkParent(path string) error {
	dir := filepath.Dir(path)
	fi, err := os.Stat(dir)
	switch {
	case err == nil && fi.IsDir():
		return nil
	case err == nil, errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return fmt.Errorf("parent directory %s does not exist: create it first, with a directory resource in depends_on", dir)
	}
	return err
}

// staying reports whether a resource that stays in the config manages p:
// it is in c.Managed, and not only because a record leaving the config
// deletes it (c.Leaving).
func staying(c *resource.Ctx, p string) bool { return c.Managed[p] && !c.Leaving[p] }

// stayingUnder reports whether a resource that stays in the config manages
// a path under dir.
func stayingUnder(c *resource.Ctx, dir string) bool {
	for p := range c.Managed {
		if strings.HasPrefix(p, dir+"/") && !c.Leaving[p] {
			return true
		}
	}
	return false
}

// checkMeta fills in defaults and validates permissions and ownership.
// Owners and groups are names: Read reports an id that has a name by its
// name, so a spec that wrote its number would differ on every plan.
func checkMeta(m *meta, defaultMode string) error {
	if m.Mode == "" {
		m.Mode = defaultMode
	}
	v, err := strconv.ParseUint(m.Mode, 8, 32)
	if err != nil || v > 0o7777 || len(m.Mode) != 4 {
		return fmt.Errorf("mode %q must be four octal digits, such as \"0644\"", m.Mode)
	}
	if m.Owner == "" {
		m.Owner = "root"
	}
	if m.Group == "" {
		m.Group = "root"
	}
	if digits(m.Owner) {
		return fmt.Errorf("owner %q must be a user name, not a uid", m.Owner)
	}
	if digits(m.Group) {
		return fmt.Errorf("group %q must be a group name, not a gid", m.Group)
	}
	return nil
}

// digits reports whether s holds decimal digits only, which useradd and
// groupadd refuse as a name.
func digits(s string) bool { return strings.Trim(s, "0123456789") == "" }

// fileMode converts a mode string to Go's representation, including the
// setuid, setgid and sticky bits.
func fileMode(s string) os.FileMode {
	v, _ := strconv.ParseUint(s, 8, 32)
	mode := os.FileMode(v & 0o777)
	if v&0o4000 != 0 {
		mode |= os.ModeSetuid
	}
	if v&0o2000 != 0 {
		mode |= os.ModeSetgid
	}
	if v&0o1000 != 0 {
		mode |= os.ModeSticky
	}
	return mode
}

// permBits is what chmod sets of a Go mode: permissions, setuid, setgid and
// sticky.
const permBits = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky

// modeString converts Go's mode to four octal digits.
func modeString(m os.FileMode) string {
	v := uint32(m.Perm())
	if m&os.ModeSetuid != 0 {
		v |= 0o4000
	}
	if m&os.ModeSetgid != 0 {
		v |= 0o2000
	}
	if m&os.ModeSticky != 0 {
		v |= 0o1000
	}
	return fmt.Sprintf("%04o", v)
}

// statMeta reads a path's permissions and ownership without following a
// final symlink.
func statMeta(fi os.FileInfo) meta {
	st := fi.Sys().(*syscall.Stat_t)
	return meta{
		Mode:  modeString(fi.Mode()),
		Owner: userName(st.Uid),
		Group: groupName(st.Gid),
	}
}

func userName(uid uint32) string {
	id := strconv.FormatUint(uint64(uid), 10)
	if u, err := user.LookupId(id); err == nil {
		return u.Username
	}
	return id
}

func groupName(gid uint32) string {
	id := strconv.FormatUint(uint64(gid), 10)
	if g, err := user.LookupGroupId(id); err == nil {
		return g.Name
	}
	return id
}

// lookupIDs resolves an owner and a group: names, or, for a uid or gid
// without a name, its decimal number, as chown takes it and as statMeta
// records it, so an original owned by an unnamed id can be put back, also
// once the id has a name. Specs name owners and groups (checkMeta), so only
// recorded originals come here as numbers.
func lookupIDs(owner, group string) (uid, gid int, err error) {
	u, err := user.Lookup(owner)
	switch {
	case err == nil:
		uid, _ = strconv.Atoi(u.Uid)
	case errors.As(err, new(user.UnknownUserError)) && isID(owner):
		uid, _ = strconv.Atoi(owner)
	default:
		return 0, 0, fmt.Errorf("owner: %w", err)
	}
	g, err := user.LookupGroup(group)
	switch {
	case err == nil:
		gid, _ = strconv.Atoi(g.Gid)
	case errors.As(err, new(user.UnknownGroupError)) && isID(group):
		gid, _ = strconv.Atoi(group)
	default:
		return 0, 0, fmt.Errorf("group: %w", err)
	}
	return uid, gid, nil
}

// isID reports whether s is a uid or gid written in decimal.
func isID(s string) bool {
	v, err := strconv.ParseUint(s, 10, 32)
	return err == nil && strconv.FormatUint(v, 10) == s
}

// dirMeta gives a file created at path its directory's uid and gid, and
// mode 0644. A directory that is a symlink is followed, as checkParent
// follows it.
func dirMeta(path string) (idMeta, error) {
	fi, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return idMeta{}, err
	}
	st := fi.Sys().(*syscall.Stat_t)
	return idMeta{UID: int(st.Uid), GID: int(st.Gid), Mode: 0o644}, nil
}

// treeOwners returns the sorted, distinct owner names of root and every
// entry under it, links not followed. Paths in c.Managed other than root,
// and what is under them, are skipped: another resource manages them.
func treeOwners(c *resource.Ctx, root string) ([]string, error) {
	uids := map[uint32]bool{}
	err := walkTree(c, root, func(e treeEntry) error {
		uids[e.stat.Uid] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	var names []string
	for uid := range uids {
		names = append(names, userName(uid))
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// ownTree gives uid every entry of root's tree that another uid owns, root
// included, links not followed (the link itself is chowned). Such an
// entry's group becomes gid when it is its old owner's primary group, as
// on what root made, and stays otherwise (ownGID): a shared repository
// keeps its group, so its members keep writing. An entry uid already owns
// is left as it is. Paths in c.Managed other than root, and what is under
// them, are skipped, as treeOwners skips them.
//
// An entry someone other than its owner may have put where it is, as its
// directory is another account's or writable by others, goes to uid only
// when that hands uid nothing its owner kept from them (mayGive): the
// user who can write a directory in the tree could move a file in, or
// link one, that root keeps from them. ownTree leaves such an entry as it
// is, gives uid the rest, and returns an error naming it.
func ownTree(c *resource.Ctx, root string, uid, gid int) error {
	return ownTreeExcept(c, root, uid, gid, nil)
}

// ownTreeExcept is ownTree, leaving the entries at the paths in keep as
// they are.
func ownTreeExcept(c *resource.Ctx, root string, uid, gid int, keep map[string]bool) error {
	primary := map[uint32]int{}
	groups := accountGroups(uid, gid)
	var refused []error
	err := walkTree(c, root, func(e treeEntry) error {
		if int(e.stat.Uid) == uid || keep[e.path] {
			return nil
		}
		if why := refuseGive(e, uid, groups); why != "" {
			refused = append(refused, fmt.Errorf("%s is %s's, and %s: tend does not give it to %s, since whoever may write %s could have moved it there; remove it, or change its owner by hand",
				e.path, userName(e.stat.Uid), why, userName(uint32(uid)), filepath.Dir(e.path)))
			return nil
		}
		pg, ok := primary[e.stat.Uid]
		if !ok {
			pg = primaryGID(e.stat.Uid)
			primary[e.stat.Uid] = pg
		}
		return e.chown(uid, ownGID(e.stat.Gid, pg, gid))
	})
	return errors.Join(append([]error{err}, refused...)...)
}

// refuseGive says why ownTree must not give uid, in groups, the entry e,
// which another account owns, or "" when it may. An entry only its owner
// could have put where it is may go: its directory was its owner's, and
// writable by no one else, before the walk changed it. Any other entry
// goes only when uid may read it already, by its permission bits, and
// nothing else reaches it: no device, no file with other hard links. A
// link may always go: its owner grants nothing. Root may have anything.
func refuseGive(e treeEntry, uid int, groups []int) string {
	placedByOwner := e.parent.Uid == e.stat.Uid && e.parent.Mode&0o022 == 0
	kind := e.stat.Mode & unix.S_IFMT
	switch {
	case uid == 0 || placedByOwner || kind == unix.S_IFLNK:
		return ""
	case kind == unix.S_IFCHR || kind == unix.S_IFBLK:
		return "it is a device"
	case kind == unix.S_IFREG && e.stat.Nlink > 1:
		return fmt.Sprintf("it has %d hard links", e.stat.Nlink)
	case !mayRead(e.stat, uid, groups):
		return userName(uint32(uid)) + " may not read it"
	}
	return ""
}

// mayRead reports whether the account uid, a member of groups, may read
// an entry with st's owner, group and permission bits: the owner's bits
// for its owner, the group's for a member, the others' for anyone else.
func mayRead(st unix.Stat_t, uid int, groups []int) bool {
	switch {
	case uid == 0:
		return true
	case int(st.Uid) == uid:
		return st.Mode&0o400 != 0
	case slices.Contains(groups, int(st.Gid)):
		return st.Mode&0o040 != 0
	}
	return st.Mode&0o004 != 0
}

// accountGroups is gid and the groups uid's account is a member of, or gid
// alone when uid has no account.
func accountGroups(uid, gid int) []int {
	groups := []int{gid}
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return groups
	}
	ids, _ := u.GroupIds()
	for _, id := range ids {
		if g, err := strconv.Atoi(id); err == nil {
			groups = append(groups, g)
		}
	}
	return groups
}

// ownGID is the group ownTree gives an entry in group old whose owner's
// primary group is primary (-1 for an owner without an account): gid when
// the entry's group came with its owner, and -1, which chown reads as
// "keep the group", otherwise.
func ownGID(old uint32, primary, gid int) int {
	if primary >= 0 && int(old) == primary {
		return gid
	}
	return -1
}

// primaryGID is the primary gid of uid's account, or -1 when uid has none.
func primaryGID(uid uint32) int {
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return -1
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return -1
	}
	return gid
}

// treeIDs returns the uid and gid of root and of every entry under it, by
// path, as walkTree visits them, for setTreeIDs to put back.
func treeIDs(c *resource.Ctx, root string) (map[string][2]uint32, error) {
	ids := map[string][2]uint32{}
	err := walkTree(c, root, func(e treeEntry) error {
		ids[e.path] = [2]uint32{e.stat.Uid, e.stat.Gid}
		return nil
	})
	return ids, err
}

// setTreeIDs gives every entry of root's tree at a path ids holds the uid
// and gid it holds for it, where they differ now. Other entries, such as
// those made since treeIDs, are left as they are.
func setTreeIDs(c *resource.Ctx, root string, ids map[string][2]uint32) error {
	return walkTree(c, root, func(e treeEntry) error {
		want, ok := ids[e.path]
		if !ok || want == [2]uint32{e.stat.Uid, e.stat.Gid} {
			return nil
		}
		return e.chown(int(want[0]), int(want[1]))
	})
}

// treeEntry is an entry walkTree visits: its path, its lstat, and chown,
// which changes the owner and group of the entry itself, never what a link
// leads to, through the directory that holds it.
type treeEntry struct {
	path string
	stat unix.Stat_t
	// parent is the lstat of the directory that holds the entry, taken
	// before visit could change it.
	parent unix.Stat_t
	chown  func(uid, gid int) error
}

// walkTree calls visit with root and every entry under it, directories
// before what they hold, in lexical order. Links are visited, not
// followed. It goes through descriptors: each directory is opened without
// following a link, and what it holds is reached through it, so the
// user who owns the tree, swapping a directory for a link while tend walks
// it as root, never leads the walk, or visit's chown, outside the tree.
//
// A path in c.Managed other than root is skipped, with what is under it;
// root is in c.Managed as the caller's own ID. An entry other than root
// that vanishes during the walk, as a push or a gc can make one vanish, is
// skipped: the walk's error, or visit's, is fs.ErrNotExist. So is a
// directory that is a link or a file by the time it is opened.
func walkTree(c *resource.Ctx, root string, visit func(e treeEntry) error) error {
	dir, err := os.Open(filepath.Dir(root))
	if err != nil {
		return err
	}
	defer dir.Close()
	var parent unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &parent); err != nil {
		return &fs.PathError{Op: "fstat", Path: dir.Name(), Err: err}
	}
	return walkEntry(c, int(dir.Fd()), parent, root, true, visit)
}

// walkEntry visits p, the entry of the directory open as dirfd, whose lstat
// is parent, named by p's last element, and, when it is a directory,
// everything under it.
func walkEntry(c *resource.Ctx, dirfd int, parent unix.Stat_t, p string, isRoot bool, visit func(e treeEntry) error) error {
	gone := func(err error) error {
		if !isRoot && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	name := filepath.Base(p)
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return gone(&fs.PathError{Op: "lstat", Path: p, Err: err})
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return gone(visit(treeEntry{path: p, stat: st, parent: parent, chown: func(uid, gid int) error {
			if err := unix.Fchownat(dirfd, name, uid, gid, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return &fs.PathError{Op: "lchown", Path: p, Err: err}
			}
			return nil
		}}))
	}
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	for err == unix.EINTR {
		fd, err = unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	}
	if err != nil {
		if !isRoot && (err == unix.ELOOP || err == unix.ENOTDIR) {
			// Replaced by a link or a file since its lstat.
			return nil
		}
		return gone(&fs.PathError{Op: "open", Path: p, Err: err})
	}
	d := os.NewFile(uintptr(fd), p)
	defer d.Close()
	if err := unix.Fstat(fd, &st); err != nil {
		return &fs.PathError{Op: "fstat", Path: p, Err: err}
	}
	err = gone(visit(treeEntry{path: p, stat: st, parent: parent, chown: func(uid, gid int) error {
		if err := unix.Fchown(fd, uid, gid); err != nil {
			return &fs.PathError{Op: "chown", Path: p, Err: err}
		}
		return nil
	}}))
	if err != nil {
		return err
	}
	names, err := d.Readdirnames(-1)
	if err != nil {
		return gone(err)
	}
	slices.Sort(names)
	for _, n := range names {
		q := filepath.Join(p, n)
		if c.Managed[q] {
			continue
		}
		if err := walkEntry(c, fd, st, q, false, visit); err != nil {
			return err
		}
	}
	return nil
}

// applyMeta sets ownership, then permissions (chown clears setuid bits). A
// locked path is refused: a caller that manages its attributes lifts the
// lock first.
func applyMeta(path string, m meta) error {
	if err := refuseLocked(path); err != nil {
		return err
	}
	uid, gid, err := lookupIDs(m.Owner, m.Group)
	if err != nil {
		return err
	}
	if err := os.Lchown(path, uid, gid); err != nil {
		return err
	}
	return os.Chmod(path, fileMode(m.Mode))
}

// writeFile replaces path's content atomically with the given metadata. The
// new file keeps what the regular file it replaces has besides content,
// owner and mode: its extended attributes (ACLs, the SELinux label, user.*)
// and its inode flags (keepInode). A new file, or one replacing a link,
// keeps what it inherits from its directory.
//
// attrs nil keeps the replaced file's flags and refuses a locked file.
// attrs non-nil sets exactly those of the four flags attributes manages,
// lifting the replaced file's lock to rename over it; only file passes it.
//
// A non-empty validate is a shell command that must accept the new content
// first; %s in it is the path of the new content.
func writeFile(path string, content []byte, m meta, attrs []string, validate string) error {
	dir := filepath.Dir(path)
	if attrs == nil {
		if err := refuseLocked(path); err != nil {
			return err
		}
	}
	if err := refuseLockedDir(dir); err != nil {
		return err
	}
	// The name starts with a dot and contains one, so directories that skip
	// such names, like sudoers.d, never read a half-written file.
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tend-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	var managed, want uint32
	if attrs != nil {
		managed, want = attrFlags, attrBits(attrs)
	}
	if fi, err := lstat(path); err != nil {
		return err
	} else if fi != nil && fi.Mode().IsRegular() {
		if err := keepInode(tmp, path, managed); err != nil {
			return err
		}
	}
	if attrs != nil {
		if err := setFlags(tmp, want&^lockFlags, attrFlags&^lockFlags&^want); err != nil {
			return err
		}
		// Prove on the empty temp file that the lock can be set, so a missing
		// capability fails before anything changes.
		if want&lockFlags != 0 {
			if err := setFlags(tmp, want&lockFlags, 0); err != nil {
				return err
			}
			if err := setFlags(tmp, 0, lockFlags); err != nil {
				return err
			}
		}
	}

	if _, err := tmp.Write(content); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := applyMeta(tmp.Name(), m); err != nil {
		return err
	}
	if err := runValidate(validate, tmp.Name(), path); err != nil {
		return err
	}
	var replaced lifted
	if attrs != nil {
		if replaced, err = liftLock(path); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		if rerr := replaced.restore(); rerr != nil {
			return fmt.Errorf("%w; and %w", err, rerr)
		}
		return err
	}
	// The replaced inode left path; a hard link to it elsewhere keeps its
	// lock.
	if err := replaced.restore(); err != nil {
		return err
	}
	if want&lockFlags != 0 {
		if err := setFlags(tmp, want&lockFlags, 0); err != nil {
			return err
		}
	}
	return tmp.Close()
}

// runValidate runs a validate command on the new content of path, kept at
// tmp: %s in it becomes the shell-quoted tmp.
func runValidate(validate, tmp, path string) error {
	if validate == "" {
		return nil
	}
	cmd := strings.ReplaceAll(validate, "%s", "'"+strings.ReplaceAll(tmp, "'", `'\''`)+"'")
	if out, err := exec.Command("sh", "-c", cmd).CombinedOutput(); err != nil {
		return fmt.Errorf("validate %s: %w\n%s", path, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// openText opens the regular file at path for reading, following symlinks,
// without blocking on a FIFO. f is nil when nothing is at path; a dangling
// symlink, a directory or any other non-regular file is an error.
func openText(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		if fi, lerr := os.Lstat(path); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s is a symlink to a missing file", path)
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return f, nil
}

// readText reads a regular file, following symlinks. exists is false when
// nothing is at path; a dangling symlink, a directory or any other
// non-regular file is an error.
func readText(path string) (content []byte, exists bool, err error) {
	f, err := openText(path)
	if err != nil || f == nil {
		return nil, false, err
	}
	defer f.Close()
	content, err = io.ReadAll(f)
	if err != nil {
		return nil, false, err
	}
	return content, true, nil
}

// followLinks is path and every path the kernel goes through to reach the
// file it names: each symlink on the way, with the directories that lead
// to it resolved, then the file, whether it exists or not. A type that
// edits the file a symlink names keeps all of them from a purging
// directory. The list stops where a directory on the way is missing.
func followLinks(path string) []string {
	paths := []string{path}
	for range 40 { // the most links Linux follows for one path
		dir, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			break
		}
		path = filepath.Join(dir, filepath.Base(path))
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
		target, err := os.Readlink(path)
		if err != nil {
			break // the file itself, or nothing yet
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		path = filepath.Clean(target)
	}
	return paths
}

// dropEmptied reports whether a file that removal empties is deleted: one
// tend created (createdByTend), whichever resource did, unless a resource
// in the config keeps it under any of its names, such as the block
// replacing this one; emptied instead, it keeps the owner, mode and label
// it has. Only a regular file at path goes: what it was replaced by since,
// such as a link, stays.
func dropEmptied(c *resource.Ctx, path string) (bool, error) {
	if slices.ContainsFunc(followLinks(path), func(p string) bool { return c.Managed[p] }) {
		return false, nil
	}
	fi, err := lstat(path)
	if err != nil || fi == nil || !fi.Mode().IsRegular() {
		return false, err
	}
	return createdByTend(path)
}

// removalRejected is err, from editFile in a removal, with the way out
// when validate rejected what the removal writes: a merge of tend's undo
// with everyone else's edits since, which nobody has checked. Other errors
// are returned as they are.
func removalRejected(path string, err error) error {
	var rejected *exec.ExitError
	if errors.As(err, &rejected) {
		return fmt.Errorf("%w\nnothing was written: fix %s so that validate accepts what the removal writes, or set lifecycle { on_remove = \"forget\" }", err, path)
	}
	return err
}

// editFile replaces the file at path, symlinks followed, with what edit
// returns for its content, atomically, keeping uid, gid, mode, xattrs,
// label and flags. A missing file reaches edit as nil and is created with
// newMeta and marked as tend's (markCreated), or is an error when newMeta
// is nil. Unchanged bytes are not written; validate runs on the temp file;
// on EBUSY it writes in place. A write to an immutable or append-only file,
// or directory, is refused; an edit that changes nothing is not.
func editFile(path string, newMeta *idMeta, validate string, edit func(old []byte) ([]byte, error)) (created bool, err error) {
	// A link stays a link: its target is what gets replaced.
	target, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		target = path
	} else if err != nil {
		return false, err
	}
	f, err := openText(target)
	if err != nil {
		return false, err
	}
	var old []byte
	var fi os.FileInfo
	if f == nil {
		if newMeta == nil {
			return false, fmt.Errorf("%s does not exist", path)
		}
	} else {
		defer f.Close()
		if fi, err = f.Stat(); err != nil {
			return false, err
		}
		if old, err = io.ReadAll(f); err != nil {
			return false, err
		}
	}
	content, err := edit(old)
	if err != nil {
		return false, err
	}
	if f != nil && bytes.Equal(old, content) {
		return false, nil
	}
	// A lock refuses writes, not edits that change nothing, such as adopting
	// what a locked file already holds.
	if f != nil {
		flags, ok, err := fdFlags(f)
		if err != nil {
			return false, err
		}
		if ok {
			if err := lockedError(target, flags); err != nil {
				return false, err
			}
		}
	}
	dir := filepath.Dir(target)
	if err := refuseLockedDir(dir); err != nil {
		return false, err
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(target)+".tend-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	// Owner and mode while the file is empty; chown clears setuid, so the
	// mode comes after it. A new file gets its directory's label.
	if f != nil {
		st := fi.Sys().(*syscall.Stat_t)
		if err := tmp.Chown(int(st.Uid), int(st.Gid)); err != nil {
			return false, err
		}
		if err := tmp.Chmod(fi.Mode() & permBits); err != nil {
			return false, err
		}
		if err := keepInode(tmp, target, 0); err != nil {
			return false, err
		}
	} else {
		if err := tmp.Chown(newMeta.UID, newMeta.GID); err != nil {
			return false, err
		}
		if err := tmp.Chmod(newMeta.Mode); err != nil {
			return false, err
		}
		if err := markCreated(tmp); err != nil {
			return false, err
		}
	}
	if _, err := tmp.Write(content); err != nil {
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := runValidate(validate, tmp.Name(), path); err != nil {
		return false, err
	}
	err = os.Rename(tmp.Name(), target)
	if errors.Is(err, syscall.EBUSY) {
		// A bind-mounted file, such as a container's /etc/hosts: write it in
		// place, so the inode keeps its metadata and label.
		err = writeInPlace(target, content)
	}
	if err != nil {
		return false, err
	}
	return f == nil, nil
}

// writeInPlace truncates the file at path and writes content into it.
func writeInPlace(path string, content []byte) error {
	w, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := w.Write(content); err != nil {
		w.Close()
		return err
	}
	if err := w.Sync(); err != nil {
		w.Close()
		return err
	}
	return w.Close()
}

// insertIndex is where a missing line or block goes among lines, the
// texts without line breaks: after the last line after matches, else
// before the first line before matches, else the end.
func insertIndex(lines []string, after, before *regexp.Regexp) int {
	if after != nil {
		for i := len(lines) - 1; i >= 0; i-- {
			if after.MatchString(lines[i]) {
				return i + 1
			}
		}
	}
	if before != nil {
		for i, l := range lines {
			if before.MatchString(l) {
				return i
			}
		}
	}
	return len(lines)
}

// maxDiffSize is the largest content a plan shows a diff of.
const maxDiffSize = 256 << 10

// isText reports whether content is small UTF-8 text without NUL bytes.
func isText(b []byte) bool {
	return len(b) <= maxDiffSize && utf8.Valid(b) && !bytes.Contains(b, []byte{0})
}

// textPreview is the Preview of replacing old with new at path: nothing
// when they are equal, Sensitive when sensitive, and a unified diff when
// both are text.
func textPreview(path string, old, new []byte, sensitive bool) resource.Preview {
	return diffPreview(path, old, new, sensitive, udiff.DefaultContextLines)
}

// editPreview is textPreview for a type that edits part of a file: the diff
// holds the changed lines alone, without context lines. The rest of the
// file may be another resource's, whose content is sensitive and must
// appear in no plan.
func editPreview(path string, old, new []byte, sensitive bool) resource.Preview {
	return diffPreview(path, old, new, sensitive, 0)
}

// diffPreview is the Preview of replacing old with new at path, with
// context unchanged lines around each change.
func diffPreview(path string, old, new []byte, sensitive bool, context int) resource.Preview {
	switch {
	case bytes.Equal(old, new):
		return resource.Preview{}
	case sensitive:
		return resource.Preview{Sensitive: true}
	case !isText(old) || !isText(new):
		return resource.Preview{}
	}
	d, err := udiff.ToUnified(path, path, string(old), udiff.Lines(string(old), string(new)), context)
	if err != nil {
		// Lines' edits always apply to old.
		panic(err)
	}
	return resource.Preview{TextDiff: d}
}

// hidden reports whether a resource hides the content of the file at path
// from plans (resource.Ctx.Secret), under any name that leads to it: a
// change to it then shows no diff, whichever resource makes it.
func hidden(c *resource.Ctx, path string) bool {
	return slices.ContainsFunc(followLinks(path), func(p string) bool { return c.Secret[p] })
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// backupPath is where a resource keeps an original: key says whose
// original it is, path gives the name's readable end. Whole-path types pass
// the path itself as key; types that edit part of a file pass
// "<type> <ID>", so several resources on one file keep separate backups.
func backupPath(c *resource.Ctx, key, path string) string {
	return filepath.Join(c.BackupDir, sha256Hex([]byte(key))[:16]+"-"+filepath.Base(path))
}

// writeBackup writes content, an entry of file such as a user's line of
// /etc/shadow, to backupPath(c, key, file), readable by root alone and
// replacing a stale backup, and returns the backup's path.
func writeBackup(c *resource.Ctx, key, file, content string) (string, error) {
	if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
		return "", err
	}
	p := backupPath(c, key, file)
	if err := removeTree(p); err != nil {
		return "", err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(content)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(p)
		return "", fmt.Errorf("back up the %s entry of %s: %w", file, key, err)
	}
	return p, nil
}

// removeBackup removes a backup writeBackup made; "" or one already gone
// is no error.
func removeBackup(path string) error {
	if path == "" {
		return nil
	}
	return removeFile(path)
}

// moveToBackup moves whatever is at path to backupPath(c, key, path).
func moveToBackup(c *resource.Ctx, key, path string) (string, error) {
	if err := refuseLockedEntry(path); err != nil {
		return "", err
	}
	if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
		return "", err
	}
	dst := backupPath(c, key, path)
	if err := removeTree(dst); err != nil {
		return "", err
	}
	if err := move(path, dst); err != nil {
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	return dst, nil
}

// copyToBackup copies what is at path to backupPath(c, key, path), as it
// is: a regular file with its permissions, ownership, mtime, xattrs and
// SELinux label, or a symlink, not the file it points to. A whole-file type
// manages the path itself, so restoreBackup puts back a link it replaced.
func copyToBackup(c *resource.Ctx, key, path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() && fi.Mode()&os.ModeSymlink == 0 {
		return "", fmt.Errorf("back up %s: not a regular file or a symlink", path)
	}
	if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
		return "", err
	}
	dst := backupPath(c, key, path)
	if err := removeTree(dst); err != nil {
		return "", err
	}
	if err := copyTree(path, dst); err != nil {
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	return dst, nil
}

// restoreBackup moves a backup back to path, replacing what is there. A
// backup that is gone was restored by an earlier run: nothing is done.
func restoreBackup(backup, path string) error {
	if fi, err := lstat(backup); err != nil || fi == nil {
		return err
	}
	if err := removeTree(path); err != nil {
		return err
	}
	return move(backup, path)
}

// move renames src to dst. When they are on different filesystems
// (EXDEV) it copies src, a regular file, a symlink or a directory tree,
// keeping each entry's owner, mode, mtime, xattrs and SELinux label, then
// removes src. The copy is made beside dst and renamed onto it, so dst is
// replaced as a rename replaces it, and a failed copy removes what it
// copied and leaves src and dst as they were.
func move(src, dst string) error {
	err := os.Rename(src, dst)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	scratch, err := os.MkdirTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tend-move-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	tmp := filepath.Join(scratch, filepath.Base(dst))
	if err := copyTree(src, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	return removeTree(src)
}

// copyTree copies src to dst, which does not exist, entry by entry and
// without following links: regular files, symlinks and directories, each
// with its owner, mode, mtime and xattrs. Hard links become separate files.
func copyTree(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	st := fi.Sys().(*syscall.Stat_t)
	switch mode := fi.Mode(); {
	case mode.IsRegular():
		if err := copyFile(src, dst); err != nil {
			return err
		}
		return os.Chtimes(dst, time.Time{}, fi.ModTime())
	case mode&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.Symlink(target, dst); err != nil {
			return err
		}
		if err := os.Lchown(dst, int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
		if err := copyXattrs(src, dst); err != nil {
			return err
		}
		return linkModTime(dst, fi.ModTime())
	case mode.IsDir():
		if err := os.Mkdir(dst, 0o700); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		}
		if err := os.Lchown(dst, int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
		if err := os.Chmod(dst, mode&permBits); err != nil {
			return err
		}
		if err := copyXattrs(src, dst); err != nil {
			return err
		}
		// Last: adding entries moved them.
		return os.Chtimes(dst, time.Time{}, fi.ModTime())
	default:
		return fmt.Errorf("%s: cannot copy a %s across filesystems", src, fileKind(mode))
	}
}

// fileKind names a file type that is neither a regular file, a directory
// nor a symlink.
func fileKind(m os.FileMode) string {
	switch {
	case m&os.ModeNamedPipe != 0:
		return "FIFO"
	case m&os.ModeSocket != 0:
		return "socket"
	case m&os.ModeDevice != 0:
		return "device"
	}
	return "special file"
}

// copyFile copies a regular file with its content, owner and mode, then
// everything else keepInode keeps (xattrs, so ACLs, the SELinux label and
// file capabilities; the inode flags but the lock bits). dst is created or
// truncated.
func copyFile(src, dst string) error {
	if err := refuseLockedEntry(dst); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	st := fi.Sys().(*syscall.Stat_t)
	if err := out.Chown(int(st.Uid), int(st.Gid)); err != nil {
		return err
	}
	if err := out.Chmod(fi.Mode() & permBits); err != nil {
		return err
	}
	// Last, so a copy of a program keeps its file capabilities, which
	// writing and chown drop.
	if err := keepInode(out, src, 0); err != nil {
		return err
	}
	return out.Close()
}

// lstat returns the file info, or nil when nothing exists at path,
// including when something on the way is not a directory (ENOTDIR): a path
// under a file that becomes a directory in the same apply does not exist
// yet.
func lstat(path string) (os.FileInfo, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	return fi, err
}

// isStill reports whether what is at path is of the kind a resource has
// there, named what, so its removal may delete it. Something else that took
// its place is not the resource's: it stays.
func isStill(c *resource.Ctx, path, what string, is func(fs.FileMode) bool) (bool, error) {
	fi, err := lstat(path)
	if err != nil || fi == nil {
		return false, err
	}
	if !is(fi.Mode()) {
		c.Logf("keeping %s: it is no longer a %s", path, what)
		return false, nil
	}
	return true, nil
}

// keepInode gives tmp what the file it replaces has besides content, owner
// and mode: every extended attribute (ACLs, the SELinux label, user.*,
// file capabilities) and the kept inode flags (FS_FL_USER_MODIFIABLE and
// FS_NOCOW_FL), never the lock bits. Bits in managed are left as tmp has
// them: the caller sets them. replaced is followed if it is a link, so
// callers may pass /proc/self/fd/<n>. Nothing at replaced: tmp keeps what it
// inherited from its directory.
func keepInode(tmp *os.File, replaced string, managed uint32) error {
	fi, err := os.Stat(replaced)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", replaced)
	}
	src, err := os.OpenFile(replaced, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer src.Close()
	if err := copyFdXattrs(tmp, src, replaced); err != nil {
		return err
	}
	from, ok, err := fdFlags(src)
	if err != nil || !ok {
		return err
	}
	cur, ok, err := fdFlags(tmp)
	if err != nil || !ok {
		return err
	}
	tfi, err := tmp.Stat()
	if err != nil {
		return err
	}
	target := replacementFlags(cur, from, managed, tfi.Size() == 0)
	if target == cur {
		return nil
	}
	return setFlags(tmp, target&^cur, cur&^target)
}

// lockedError is the one error for a path whose flags hold a lock bit, and
// nil when they hold none.
func lockedError(path string, flags uint32) error {
	what, letters := lockWords(flags)
	if what == "" {
		return nil
	}
	return fmt.Errorf("%s is %s (chattr +%s): clear the flag, or manage it with attributes on its file or directory resource", path, what, letters)
}

// openInode opens a regular file or directory for its flags, without
// following a final link. f is nil when nothing is at path or it is
// something else: devices and FIFOs are never opened.
func openInode(path string) (*os.File, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() && !fi.IsDir() {
		return nil, nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
		return nil, nil // replaced meanwhile
	}
	return f, err
}

// readFlags returns path's inode flags, without following a final link.
// ok is false when nothing is at path, it is neither a regular file nor a
// directory, or its filesystem has no flags.
func readFlags(path string) (flags uint32, ok bool, err error) {
	f, err := openInode(path)
	if err != nil || f == nil {
		return 0, false, err
	}
	defer f.Close()
	return fdFlags(f)
}

// refuseLocked returns lockedError for the first of paths that has a lock
// bit. Paths readFlags reports !ok for pass, a link among them: a directory
// reached through a link is refuseLockedDir's.
func refuseLocked(paths ...string) error {
	for _, p := range paths {
		flags, ok, err := readFlags(p)
		if err != nil {
			return err
		}
		if ok {
			if err := lockedError(p, flags); err != nil {
				return err
			}
		}
	}
	return nil
}

// refuseLockedDir is refuseLocked for a directory a writer creates, renames
// or removes an entry in. dir is followed if it is a link, as the kernel
// follows it (/var/run, or /lib on merged-/usr hosts), and the error names
// the directory it reaches, which chattr takes. Nothing at dir passes: the
// write fails with its own error.
func refuseLockedDir(dir string) error {
	reached, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return err
	}
	return refuseLocked(reached)
}

// refuseLockedEntry refuses a write that replaces or removes path: path
// itself (a final link is not followed: the link is what changes) and its
// directory (refuseLockedDir).
func refuseLockedEntry(path string) error {
	if err := refuseLocked(path); err != nil {
		return err
	}
	return refuseLockedDir(filepath.Dir(path))
}

// lifted is the inode whose lock bits liftLock cleared, held open; the zero
// value holds none. The lock belongs to the inode, which other hard links
// may reach: tend lifts it only for the change it makes at its own path.
type lifted struct {
	f    *os.File
	lock uint32
}

// liftLock clears the lock bits of the regular file or directory at path,
// if it has any, not following a final link. Nothing at path, no lock bit
// or no flags support: nothing is done, and the lifted lock holds none.
func liftLock(path string) (lifted, error) {
	f, err := openInode(path)
	if err != nil || f == nil {
		return lifted{}, err
	}
	flags, ok, err := fdFlags(f)
	if err == nil && ok && flags&lockFlags != 0 {
		err = setFlags(f, 0, flags&lockFlags)
		if err == nil {
			return lifted{f: f, lock: flags & lockFlags}, nil
		}
	}
	f.Close()
	return lifted{}, err
}

// restore sets the lifted bits again on the inode and lets it go, unless no
// link to it is left. Call it when the change fails, and after a change
// that took the inode away from its path (renaming over it, removing it): a
// hard link elsewhere, which tend does not manage, keeps its lock.
func (l lifted) restore() error {
	if l.f == nil {
		return nil
	}
	defer l.f.Close()
	fi, err := l.f.Stat()
	if err != nil {
		return err
	}
	if fi.Sys().(*syscall.Stat_t).Nlink == 0 {
		return nil
	}
	return setFlags(l.f, l.lock, 0)
}

// release lets the inode go as it is: the caller set its flags anew.
func (l lifted) release() {
	if l.f != nil {
		l.f.Close()
	}
}

// removeFile removes the file or link at path, after refuseLockedEntry;
// nothing there is no error.
func removeFile(path string) error {
	if err := refuseLockedEntry(path); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// refuseMounted fails when a file system is mounted at path or under it:
// removing the tree would delete what that holds, and still fail at the
// mount point.
func refuseMounted(path string) error {
	content, err := os.ReadFile(mountinfoPath)
	if err != nil {
		return err
	}
	at := kernelPath(path)
	for _, m := range parseMountinfo(content) {
		if m.Point == at || strings.HasPrefix(m.Point, at+"/") {
			return fmt.Errorf("tend does not delete %s while %s is mounted at %s: unmount it first", path, m.Source, m.Point)
		}
	}
	return nil
}

// removeTree is os.RemoveAll after refuseLockedEntry and refuseMounted. An
// entry inside that was locked by hand fails it with lockedError of that
// entry, or of the directory that holds it: tend lifts no lock it did not
// set. Entries removed before it stay removed.
func removeTree(path string) error {
	if err := refuseLockedEntry(path); err != nil {
		return err
	}
	if err := refuseMounted(path); err != nil {
		return err
	}
	err := os.RemoveAll(path)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	// Name what is locked among what is left.
	var locked error
	filepath.WalkDir(path, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if flags, ok, _ := readFlags(p); ok {
			locked = lockedError(p, flags)
		}
		if locked != nil {
			return filepath.SkipAll
		}
		return nil
	})
	if locked != nil {
		return locked
	}
	return err
}

// readAttributes returns the names of path's flags among the four
// attributes manages. A filesystem without flags is an error.
func readAttributes(path string) ([]string, error) {
	flags, ok, err := readFlags(path)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s: the filesystem does not support attributes", path)
	}
	return attrNames(flags), nil
}

// setAttributes sets exactly the four flags of names on path, a regular file
// or directory, not following a final link. Call it with the lock lifted:
// ext4 refuses any other change to an inode that stays immutable.
func setAttributes(path string, names []string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	want := attrBits(names)
	return setFlags(f, want, attrFlags&^want)
}
