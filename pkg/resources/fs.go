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
	"unicode/utf8"

	udiff "github.com/aymanbagabas/go-udiff"
	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/nss"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// meta is the ownership and permissions of a path.
type meta struct {
	Mode  string `json:"mode,omitempty"`
	Owner string `json:"owner,omitempty"`
	Group string `json:"group,omitempty"`
}

// keep is m, with live's value of each field that c.Ignored has: what an
// update writes, as it leaves those as they are.
func (m meta) keep(c *resource.Ctx, live meta) meta {
	if ignored(c, "mode") {
		m.Mode = live.Mode
	}
	if ignored(c, "owner") {
		m.Owner = live.Owner
	}
	if ignored(c, "group") {
		m.Group = live.Group
	}
	return m
}

// ignored reports whether an update leaves the observed attribute attr as it
// is on the host (resource.Ctx.Ignored).
func ignored(c *resource.Ctx, attr string) bool {
	_, ok := c.Ignored[attr]
	return ok
}

// idMeta is a new file's numeric owner, group and permissions.
type idMeta struct {
	UID, GID int
	Mode     fs.FileMode
}

// apply gives f the owner, the group and then the mode: chown clears the
// setuid and setgid bits.
func (m *idMeta) apply(f *os.File) error { return chownDir(f, m.UID, m.GID, m.Mode) }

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
// A parent that is a symlink to a directory, such as /var/run, is followed
// as walk follows it. The error has the whole path: a part of a sensitive one
// would not be found.
func checkParent(path string) error {
	e, err := walkTo(path)
	if isGone(err) {
		return fmt.Errorf("the parent directory of %s does not exist: create it first, with a directory resource in depends_on", path)
	}
	if err != nil {
		return err
	}
	return e.Close()
}

// staying reports whether a resource that stays in the config manages p:
// it is in c.Managed, and not only because a record leaving the config
// deletes it (c.Leaving), or a resource keeps it off the host (c.Absent).
func staying(c *resource.Ctx, p string) bool {
	return c.Managed[p] && !c.Leaving[p] && !c.Absent[p]
}

// stayingUnder reports whether a resource that stays in the config manages
// a path under dir.
func stayingUnder(c *resource.Ctx, dir string) bool {
	for p := range c.Managed {
		if strings.HasPrefix(p, dir+"/") && staying(c, p) {
			return true
		}
	}
	return false
}

// leftToAnother reports whether the file at path stays when a resource's
// removal would delete it: another resource, which stays in the config,
// manages it by now.
func leftToAnother(c *resource.Ctx, path string) bool {
	if !staying(c, path) {
		return false
	}
	c.Logf("keeping %s: another resource manages it", path)
	return true
}

// defaultGroup is the group of a path whose config names none, on a host of
// the family: "", for checkMeta's "root", but on macOS "wheel", as the group
// of gid 0 is called there.
func defaultGroup(family string) string {
	if family == "macos" {
		return "wheel"
	}
	return ""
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
	st := statOf(fi)
	return meta{
		Mode:  modeString(fi.Mode()),
		Owner: userName(st.Uid),
		Group: groupName(st.Gid),
	}
}

func userName(uid uint32) string {
	if u, err := nss.LookupID(int(uid)); err == nil {
		return u.Username
	}
	return strconv.FormatUint(uint64(uid), 10)
}

func groupName(gid uint32) string {
	if g, err := nss.LookupGroupID(int(gid)); err == nil {
		return g.Name
	}
	return strconv.FormatUint(uint64(gid), 10)
}

// lookupIDs resolves an owner and a group: names, or, for a uid or gid
// without a name, its decimal number, as chown takes it and as statMeta
// records it, so what an unnamed id owns can be replaced and keep its owner.
// Specs name owners and groups (checkMeta), so only what was read from the
// host comes here as numbers.
func lookupIDs(owner, group string) (uid, gid int, err error) {
	u, err := nss.Lookup(owner)
	switch {
	case err == nil:
		uid, _ = strconv.Atoi(u.Uid)
	case errors.As(err, new(user.UnknownUserError)) && isID(owner):
		uid, _ = strconv.Atoi(owner)
	default:
		return 0, 0, fmt.Errorf("owner: %w", err)
	}
	g, err := nss.LookupGroup(group)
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
	e, err := walkTo(path)
	if err != nil {
		return idMeta{}, err
	}
	defer e.Close()
	fi, err := e.dir.Stat()
	if err != nil {
		return idMeta{}, err
	}
	st := statOf(fi)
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
//
// What it looks at is what it gives, whatever is at the name by then: it holds
// the entry open. And a directory goes to uid after what is in it: until then
// only those can put something there who could before.
func ownTree(c *resource.Ctx, root string, uid, gid int) error {
	return ownTreeExcept(c, root, uid, gid, nil)
}

// ownTreeExcept is ownTree, leaving the entries at the paths in keep as
// they are.
func ownTreeExcept(c *resource.Ctx, root string, uid, gid int, keep map[string]bool) error {
	// What an owner is called and their primary group, looked up once each:
	// a tree can hold many entries of one that no account has.
	names, primary := map[uint32]string{}, map[uint32]int{}
	groups := accountGroups(uid, gid)
	var refused []error
	err := walkTreeUp(c, root, func(e treeEntry) error {
		if int(e.stat.Uid) == uid || keep[e.path] {
			return nil
		}
		why := refuseGive(e, uid, groups)
		if why == "" && e.f == nil {
			var err error
			if e, err = e.open(); errors.Is(err, unix.EOPNOTSUPP) {
				why = "it is a socket, which macOS lets nobody open"
			} else if err != nil {
				return err
			} else {
				defer e.f.Close()
				if int(e.stat.Uid) == uid {
					return nil
				}
				why = refuseGive(e, uid, groups)
			}
		}
		if why != "" {
			owner, ok := names[e.stat.Uid]
			if !ok {
				owner = userName(e.stat.Uid)
				names[e.stat.Uid] = owner
			}
			refused = append(refused, fmt.Errorf("%s is %s's, and %s: tend does not give it to %s, since whoever may write %s could have moved it there; remove it, or change its owner by hand",
				e.path, owner, why, userName(uint32(uid)), filepath.Dir(e.path)))
			return nil
		}
		pg, ok := primary[e.stat.Uid]
		if !ok {
			var err error
			if pg, err = primaryGID(e.stat.Uid); err != nil {
				return err
			}
			primary[e.stat.Uid] = pg
		}
		return chownItself(e.f, uid, ownGID(e.stat.Gid, pg, gid))
	})
	return errors.Join(append([]error{err}, refused...)...)
}

// refuseGive says why ownTree must not give uid, in groups, the entry e,
// which another account owns, or "" when it may. An entry only its owner
// could have put where it is may go: its directory was its owner's, and
// writable by no one else, before the walk changed it. Any other entry
// goes only when uid may read it already, by its permission bits (and no ACL
// denies it to anybody), and nothing else reaches it: no device, no file with other hard links. A
// link may always go: its owner grants nothing. Root may have anything.
func refuseGive(e treeEntry, uid int, groups []int) string {
	placedByOwner := e.parent.Uid == e.stat.Uid && e.parent.Mode&0o022 == 0 && !e.parent.acl
	kind := e.stat.Mode & unix.S_IFMT
	switch {
	case uid == 0 || placedByOwner || kind == unix.S_IFLNK:
		return ""
	case kind == unix.S_IFCHR || kind == unix.S_IFBLK:
		return "it is a device"
	case kind == unix.S_IFREG && e.stat.Nlink > 1:
		return fmt.Sprintf("it has %d hard links", e.stat.Nlink)
	case e.denied || !mayRead(e.stat, uid, groups):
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
	u, err := nss.LookupID(uid)
	if err != nil {
		return groups
	}
	ids, _ := nss.GroupIDs(u)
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
func primaryGID(uid uint32) (int, error) {
	u, err := nss.LookupID(int(uid))
	if errors.As(err, new(user.UnknownUserIdError)) {
		return -1, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(u.Gid)
}

// treeEntry is an entry walkTree visits: its path and its lstat.
type treeEntry struct {
	path string
	stat unix.Stat_t
	// parent is the directory that holds the entry, as it was before visit
	// could change it.
	parent treeDir
	// f is the entry itself, open, also a link: stat and denied are of that. For
	// what is no directory it is nil, and denied not known, until open.
	f *os.File
	// denied says that an ACL keeps somebody from reading the entry, which its
	// mode does not show.
	denied bool
}

// treeEntryOf is the entry at path in parent that is open as f, and still there.
func treeEntryOf(f *os.File, path string, parent treeDir) (treeEntry, error) {
	e := treeEntry{path: path, parent: parent, f: f}
	fi, err := statThere(f, path, (&entry{dir: parent.f, name: filepath.Base(path), path: path}).lstat)
	if err != nil {
		return e, err
	}
	e.stat = *fi.Sys().(*unix.Stat_t)
	e.denied, err = aclDeniesRead(f)
	return e, err
}

// open opens what is at the entry by now, which can be something else than was
// visited. The caller closes f.
func (e treeEntry) open() (treeEntry, error) {
	f, err := (&entry{dir: e.parent.f, name: filepath.Base(e.path), path: e.path}).openItself()
	if err != nil {
		return e, err
	}
	now, err := treeEntryOf(f, e.path, e.parent)
	if err != nil {
		f.Close()
	}
	return now, err
}

// treeDir is a directory that holds an entry that walkTree visits.
type treeDir struct {
	unix.Stat_t
	f *os.File
	// acl says that an ACL lets others change what is in it, which its mode
	// does not show.
	acl bool
}

func treeDirOf(f *os.File) (treeDir, error) {
	d := treeDir{f: f}
	if err := unix.Fstat(int(f.Fd()), &d.Stat_t); err != nil {
		return d, &fs.PathError{Op: "fstat", Path: f.Name(), Err: err}
	}
	var err error
	d.acl, err = aclLetsChange(f)
	return d, err
}

// walkTree calls visit with root and every entry under it, directories
// before what they hold, in lexical order. Links are visited, not
// followed. It goes through descriptors: root is reached by walkTo, each
// directory is opened without following a link, and what it holds is reached
// through it, so the user who owns the tree, swapping a directory for a link
// while tend walks it as root, never leads the walk outside the tree.
//
// A path in c.Managed other than root is skipped, with what is under it;
// root is in c.Managed as the caller's own ID. An entry other than root
// that vanishes during the walk, as a push or a gc can make one vanish, is
// skipped: the walk's error, or visit's, is fs.ErrNotExist. So is a
// directory that is a link or a file by the time it is opened.
func walkTree(c *resource.Ctx, root string, visit func(e treeEntry) error) error {
	return walkTreeBy(c, root, false, visit)
}

// walkTreeUp is walkTree, but visits a directory after what it holds.
func walkTreeUp(c *resource.Ctx, root string, visit func(e treeEntry) error) error {
	return walkTreeBy(c, root, true, visit)
}

func walkTreeBy(c *resource.Ctx, root string, up bool, visit func(e treeEntry) error) error {
	e, err := walkTo(root)
	if err != nil {
		return err
	}
	defer e.Close()
	parent, err := treeDirOf(e.dir)
	if err != nil {
		return err
	}
	return walkEntry(c, parent, root, true, up, visit)
}

// walkEntry visits p, the entry of parent named by p's last element, and, when
// it is a directory, everything under it, with up before it.
func walkEntry(c *resource.Ctx, parent treeDir, p string, isRoot, up bool, visit func(e treeEntry) error) error {
	dirfd := int(parent.f.Fd())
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
		return gone(visit(treeEntry{path: p, stat: st, parent: parent}))
	}
	d, err := openAt(dirfd, name, unix.O_DIRECTORY, p)
	if err != nil {
		if !isRoot && (errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)) {
			// Replaced by a link or a file since its lstat.
			return nil
		}
		return gone(err)
	}
	defer d.Close()
	dir, err := treeDirOf(d)
	if err != nil {
		return err
	}
	self := treeEntry{path: p, stat: dir.Stat_t, parent: parent, f: d}
	if self.denied, err = aclDeniesRead(d); err != nil {
		return err
	}
	if !up {
		if err := gone(visit(self)); err != nil {
			return err
		}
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
		if err := walkEntry(c, dir, q, false, up, visit); err != nil {
			return err
		}
	}
	if up {
		return gone(visit(self))
	}
	return nil
}

// applyMeta sets the ownership of the regular file or directory f, then its
// permissions (chown clears setuid bits). A locked one is refused: a caller
// that manages its attributes lifts the lock first.
func applyMeta(f *os.File, m meta) error {
	if err := refuseLockedFile(f); err != nil {
		return err
	}
	uid, gid, err := lookupIDs(m.Owner, m.Group)
	if err != nil {
		return err
	}
	if err := f.Chown(uid, gid); err != nil {
		return err
	}
	return f.Chmod(fileMode(m.Mode))
}

// writeFile replaces path's content atomically with the given metadata. The
// new file keeps what the regular file it replaces has besides content,
// owner and mode: its extended attributes (ACLs, the SELinux label, user.*)
// and its inode flags (keepInode). A new file, or one replacing a link,
// keeps what it inherits from its directory. ACLs that may be another
// user's are not kept (entry.keepsACLs).
//
// attrs nil keeps the replaced file's flags and refuses a locked file.
// attrs non-nil sets exactly those of the four flags attributes manages,
// lifting the replaced file's lock to rename over it; only file passes it.
//
// A non-empty validate is a shell command that must accept the new content
// first; %s in it is the path of the new content.
func writeFile(path string, content []byte, m meta, attrs []string, validate string) error {
	e, err := walkTo(path)
	if err != nil {
		return err
	}
	defer e.Close()
	return e.write(path, content, m, attrs, validate)
}

// write is writeFile for the entry, which the config names path.
func (e *entry) write(path string, content []byte, m meta, attrs []string, validate string) error {
	return e.replace(path, bytes.NewReader(content), m, attrs, func(tmp *entry) error {
		return runValidate(validate, content, tmp, e, path, func(f *os.File) error { return applyMeta(f, m) })
	})
}

// replace is write for content that is read as it is written, where check
// must accept the temporary file that holds it.
func (e *entry) replace(path string, content io.Reader, m meta, attrs []string, check func(tmp *entry) error) error {
	uid, _, err := lookupIDs(m.Owner, m.Group)
	if err != nil {
		return err
	}
	old, err := e.open()
	if err != nil {
		return err
	}
	if old != nil {
		defer old.Close()
		if attrs == nil {
			if err := refuseLockedFile(old); err != nil {
				return err
			}
		}
	}
	if err := e.refuseLockedDir(); err != nil {
		return err
	}
	tmp, beside, err := e.temp()
	if err != nil {
		return err
	}
	defer beside.unlink()
	defer tmp.Close()

	var managed, want uint32
	if attrs != nil {
		managed, want = attrFlags, attrBits(attrs)
	}
	acls := false
	if old != nil {
		if fi, err := old.Stat(); err != nil {
			return err
		} else if fi.Mode().IsRegular() {
			if acls, err = e.keepsACLs(old, uid); err != nil {
				return err
			}
			if err := keepInode(tmp, old, managed, acls); err != nil {
				return err
			}
		}
	}
	if !acls {
		if err := e.dropOthersACLs(tmp, uid); err != nil {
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

	// Until it has its owner and mode, the file is root's alone: its ACLs
	// grant what its group's bits let them.
	if err := tmp.Chmod(0o600); err != nil {
		return named(err, path)
	}
	if _, err := io.Copy(tmp, content); err != nil {
		return named(err, path)
	}
	if err := tmp.Sync(); err != nil {
		return named(err, path)
	}
	// Where others can write the directory, they could open the file by its
	// name: its owner gets it only once nothing is written or checked any more.
	if e.shared == "" {
		if err := applyMeta(tmp, m); err != nil {
			return named(err, path)
		}
	}
	if err := check(beside); err != nil {
		return err
	}
	if e.shared != "" {
		if err := applyMeta(tmp, m); err != nil {
			return named(err, path)
		}
	}
	var replaced lifted
	if attrs != nil && old != nil {
		if replaced, err = liftLock(old); err != nil {
			return err
		}
	}
	if err := e.rename(beside); err != nil {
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

// runValidate runs a validate command on content, the new content of path,
// kept in tmp beside e: %s in it becomes a shell-quoted path of tmp, so what
// the content refers to beside it is found. Where someone besides root could
// put another file there meanwhile, it is the path of a copy elsewhere
// (copyToValidate), to which own gives the owner and mode of the new file.
func runValidate(validate string, content []byte, tmp, e *entry, path string, own func(*os.File) error) error {
	if validate == "" {
		return nil
	}
	cmd := exec.Command("sh", "-c")
	at, hint := tmp.path, ""
	if e.shared != "" {
		c, err := copyToValidate(content, own)
		if err != nil {
			return fmt.Errorf("validate %s: %w", path, err)
		}
		defer c.drop()
		at, cmd.ExtraFiles = c.path, c.files
		hint = fmt.Sprintf("\n%%s was a copy of the new content outside %s, as not only root can change that (%s): name other files by their full path, and %s", filepath.Dir(e.path), e.shared, copyHint)
	}
	cmd.Args = append(cmd.Args, strings.ReplaceAll(validate, "%s", "'"+strings.ReplaceAll(at, "'", `'\''`)+"'"))
	if out, err := cmd.CombinedOutput(); err != nil {
		return &validateError{path: path, output: strings.TrimSpace(string(out)), hint: hint, err: err}
	}
	return nil
}

// validateError is a validate command that rejected new content for path.
type validateError struct {
	path, output string
	hint         string // about %s, shown after the output
	err          error
}

func (e *validateError) Error() string {
	if e.output == resource.OutputHidden {
		return fmt.Sprintf("validate %s: %v %s%s", e.path, e.err, e.output, e.hint)
	}
	return fmt.Sprintf("validate %s: %v\n%s%s", e.path, e.err, e.output, e.hint)
}

func (e *validateError) Unwrap() error { return e.err }

// concealOutput is err, from a write of the file at path, without what a
// validate command printed when a resource hides the file, or this one holds a
// sensitive value: checkers quote the lines they reject.
func concealOutput(c *resource.Ctx, path string, err error) error {
	var rejected *validateError
	if !errors.As(err, &rejected) || rejected.output == "" || c.ShowOutput || !c.HideOutput && !hidden(c, path) {
		return err
	}
	return &validateError{path: rejected.path, output: resource.OutputHidden, hint: rejected.hint, err: rejected.err}
}

// validateCopy is the copy of new content that a validate command reads: one
// that nobody can put another file in place of, that a command running as the
// new file's owner can read, and that no other user can reach.
type validateCopy struct {
	path  string
	files []*os.File // for the command to inherit (exec.Cmd.ExtraFiles)
	drop  func()     // once the command is done
}

// openTextAt reaches the file path names (walkToFile) and opens it, a regular
// file. f is nil when nothing is there, and e too when its directory is
// missing; a dangling symlink, a directory or any other non-regular file is
// an error. The caller closes both.
func openTextAt(path string) (e *entry, f *os.File, err error) {
	e, err = walkToFile(path)
	if err == nil {
		if f, err = e.open(); err != nil {
			e.Close()
			return nil, nil, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	if f != nil {
		fi, err := f.Stat()
		if err == nil && !fi.Mode().IsRegular() {
			err = fmt.Errorf("%s is not a regular file", path)
		}
		if err != nil {
			f.Close()
			e.Close()
			return nil, nil, err
		}
		return e, f, nil
	}
	fi, err := lstat(path)
	switch {
	case err != nil:
	case fi != nil && fi.Mode()&os.ModeSymlink != 0:
		err = fmt.Errorf("%s is a symlink to a missing file", path)
	case fi != nil:
		err = fmt.Errorf("%s is not a regular file", path)
	default:
		return e, nil, nil
	}
	if e != nil {
		e.Close()
	}
	return nil, nil, err
}

// openText opens the regular file path names for reading, following a
// symlink as walk does, without blocking on a FIFO. f is nil when nothing is
// at path; a dangling symlink, a directory or any other non-regular file is
// an error.
func openText(path string) (*os.File, error) {
	e, f, err := openTextAt(path)
	if e != nil {
		e.Close()
	}
	return f, err
}

// readText reads a regular file, as openText opens it. exists is false when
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
// directory.
func followLinks(path string) []string {
	paths := []string{path}
	for range 40 { // the most links Linux follows for one path
		path = resource.RealEntry(path)
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
		target, err := os.Readlink(path)
		if err != nil {
			break // the file itself, or nothing yet
		}
		if !filepath.IsAbs(target) {
			// Not cleaned: a ".." goes up from where a link before it leads.
			target = filepath.Dir(path) + "/" + target
		}
		path = target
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

// text is the content of the text file that path led to when a resource added to
// it, the one that removeText takes that out of: empty when it is gone.
func (d placed) text(path string) ([]byte, error) {
	e, err := d.reach(&resource.Ctx{}, path, "regular file", os.FileMode.IsRegular)
	if err != nil || e == nil {
		return nil, err
	}
	defer e.Close()
	f, err := e.open()
	if err != nil || f == nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// removeText takes what a resource added to the text file its path led to
// when it was made (made) out of that file, wherever the path leads now.
// remove returns the content without it. A file tend created is deleted once
// nothing is left in it, as dropEmptied says.
func removeText(c *resource.Ctx, path string, made placed, validate string, remove func(old []byte) ([]byte, error)) error {
	e, err := made.reach(c, path, "regular file", os.FileMode.IsRegular)
	if err != nil || e == nil {
		return err
	}
	defer e.Close()
	f, err := e.open()
	if err != nil || f == nil {
		return err
	}
	defer f.Close()
	name := path
	if !slices.Contains(followLinks(path), e.path) {
		name = e.path
	}
	drop, err := dropEmptied(c, name)
	if err != nil {
		return err
	}
	emptied := false
	_, err = editOpened(e, f, name, nil, validate, func(old []byte) ([]byte, error) {
		out, err := remove(old)
		// Deleted rather than written: no content is left to validate.
		if err == nil && drop && len(out) == 0 {
			emptied = true
			return old, nil
		}
		return out, err
	})
	if err != nil || !emptied {
		// A resource that hides the file can name it either way.
		return removalRejected(name, concealOutput(c, path, concealOutput(c, name, err)))
	}
	return e.remove()
}

// removalRejected is err, from editFile in a removal, with the way out
// when validate rejected what the removal writes: a merge of tend's undo
// with everyone else's edits since, which nobody has checked. Other errors
// are returned as they are.
func removalRejected(path string, err error) error {
	var rejected *exec.ExitError
	if errors.As(err, &rejected) {
		return fmt.Errorf("%w\nnothing was written: fix %s so that validate accepts what the removal writes, or forget it (on_remove = \"forget\")", err, path)
	}
	return err
}

// editFile replaces the file path names (openTextAt), with what edit
// returns for its content, atomically, keeping uid, gid, mode, xattrs,
// label and flags. A missing file reaches edit as nil and is created with
// newMeta and marked as tend's (markCreated), or is an error when newMeta
// is nil. Unchanged bytes are not written; validate runs on the temp file;
// on EBUSY it writes in place. A write to an immutable or append-only file,
// or directory, is refused; an edit that changes nothing is not.
func editFile(path string, newMeta *idMeta, validate string, edit func(old []byte) ([]byte, error)) (created bool, err error) {
	_, created, err = editFileAt(path, newMeta, validate, edit)
	return created, err
}

// editFileAt is editFile, and returns the placed of the file it edited, which
// path need not lead to any more: validate may run for long.
func editFileAt(path string, newMeta *idMeta, validate string, edit func(old []byte) ([]byte, error)) (at placed, created bool, err error) {
	// A link stays a link: its target is what gets replaced.
	e, f, err := openTextAt(path)
	if err != nil {
		return placed{}, false, err
	}
	if e != nil {
		defer e.Close()
		at = e.placed()
	}
	if f != nil {
		defer f.Close()
	}
	created, err = editOpened(e, f, path, newMeta, validate, edit)
	return at, created, err
}

// editOpened is editFile for the file at path, opened: e and f are
// openTextAt's.
func editOpened(e *entry, f *os.File, path string, newMeta *idMeta, validate string, edit func(old []byte) ([]byte, error)) (created bool, err error) {
	var old []byte
	var fi os.FileInfo
	if f == nil {
		if newMeta == nil {
			return false, fmt.Errorf("%s does not exist", path)
		}
	} else {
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
	if e == nil {
		return false, checkParent(path)
	}
	// A lock refuses writes, not edits that change nothing, such as adopting
	// what a locked file already holds.
	if f != nil {
		if err := refuseLockedFile(f); err != nil {
			return false, err
		}
	}
	if err := e.refuseLockedDir(); err != nil {
		return false, err
	}

	tmp, beside, err := e.temp()
	if err != nil {
		return false, err
	}
	defer beside.unlink()
	defer tmp.Close()
	// Owner and mode while the file is empty. A new file gets its directory's
	// label.
	m := newMeta
	if f != nil {
		st := statOf(fi)
		m = &idMeta{UID: int(st.Uid), GID: int(st.Gid), Mode: fi.Mode() & permBits}
	}
	if err := m.apply(tmp); err != nil {
		return false, named(err, path)
	}
	if f != nil {
		err = keepInode(tmp, f, 0, true)
	} else {
		err = markCreated(tmp)
	}
	if err != nil {
		return false, named(err, path)
	}
	if _, err := tmp.Write(content); err != nil {
		return false, named(err, path)
	}
	if err := tmp.Sync(); err != nil {
		return false, named(err, path)
	}
	if err := runValidate(validate, content, beside, e, path, m.apply); err != nil {
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, named(err, path)
	}
	err = e.rename(beside)
	if errors.Is(err, syscall.EBUSY) && f != nil {
		// A bind-mounted file, such as a container's /etc/hosts: write it in
		// place, so the inode keeps its metadata and label.
		err = named(e.writeInPlace(f, content), path)
	}
	if err != nil {
		return false, err
	}
	return f == nil, nil
}

// writeInPlace truncates f, the file at the entry, and writes content into it.
func (e *entry) writeInPlace(f *os.File, content []byte) error {
	w, err := openAt(int(e.dir.Fd()), e.name, unix.O_WRONLY, e.path)
	if err != nil {
		return err
	}
	defer w.Close()
	was, err := f.Stat()
	if err != nil {
		return err
	}
	if is, err := w.Stat(); err != nil {
		return err
	} else if !os.SameFile(was, is) {
		return fmt.Errorf("%s was replaced while tend edited it", e.path)
	}
	if err := w.Truncate(0); err != nil {
		return err
	}
	if _, err := w.Write(content); err != nil {
		return err
	}
	if err := w.Sync(); err != nil {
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

// edits is p, the Preview of a type that edits part of a file, with whether that
// file is there (resource.Preview.Edits).
func edits(p resource.Preview, exists bool) resource.Preview {
	p.Edits = exists && p.TextDiff != ""
	return p
}

// hidden reports whether a resource hides the content of the file at path
// from plans (resource.Ctx.Secret), under any name that leads to it: a
// change to it then shows no diff, whichever resource makes it.
func hidden(c *resource.Ctx, path string) bool {
	return slices.ContainsFunc(followLinks(path), func(p string) bool { return c.Secret[p] })
}

// hides reports whether a preview hides the file at path: its spec says so
// (sensitive), or a resource does.
func hides(c *resource.Ctx, sensitive bool, path string) bool {
	return !c.Reveal && (sensitive || hidden(c, path))
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// sha256File hashes the file path names, reached by walkToFile.
func sha256File(path string) (string, error) {
	e, err := walkToFile(path)
	if err != nil {
		return "", err
	}
	defer e.Close()
	f, err := e.open()
	if err != nil {
		return "", err
	}
	if f == nil {
		return "", &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
	}
	defer f.Close()
	return sha256Of(f)
}

func sha256Of(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// openRegular opens the regular file at path and describes it. A link there
// is not followed: it is an error, as anything else but a regular file is.
// f is nil when nothing is there.
func openRegular(path string) (f *os.File, fi os.FileInfo, err error) {
	e, err := walkTo(path)
	if isGone(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer e.Close()
	if fi, err = e.lstat(); err != nil || fi == nil {
		return nil, nil, err
	}
	if fi.Mode().IsRegular() {
		if f, err = e.open(); err != nil || f == nil {
			return nil, nil, err
		}
		if fi, err = f.Stat(); err != nil {
			f.Close()
			return nil, nil, err
		}
	}
	if !fi.Mode().IsRegular() {
		if f != nil {
			f.Close()
		}
		return nil, nil, fmt.Errorf("%s exists but is not a regular file", path)
	}
	return f, fi, nil
}

// fileHas reports whether the regular file at path, not one that a link there leads
// to, has content with this SHA-256, as sha256Hex gives it.
func fileHas(path, sum string) (bool, error) {
	f, _, err := openRegular(path)
	if err != nil || f == nil {
		return false, err
	}
	defer f.Close()
	got, err := sha256Of(f)
	return err == nil && got == sum, err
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

// lstat returns the file info, or nil when nothing exists at path,
// including when something on the way is not a directory (ENOTDIR): a path
// under a file that becomes a directory in the same apply does not exist
// yet. The links on the way are followed as walkTo follows them.
func lstat(path string) (os.FileInfo, error) {
	e, err := walkTo(path)
	if isGone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer e.Close()
	return e.lstat()
}

// lstatPlain is lstat with every link on the way followed, as the kernel
// does, whoever made it. It is for looking at what a tool that runs as a user
// keeps in their home, where it follows their links: what that says of a file
// is no secret, and root changes nothing by such a path.
func lstatPlain(path string) (os.FileInfo, error) {
	fi, err := os.Lstat(path)
	if isGone(err) {
		return nil, nil
	}
	return fi, err
}

// keepInode gives tmp what the file it replaces has besides content, owner
// and mode: every extended attribute (ACLs, the SELinux label, user.*,
// file capabilities) and the kept inode flags (FS_FL_USER_MODIFIABLE and
// FS_NOCOW_FL), never the lock bits. Bits in managed are left as tmp has
// them: the caller sets them. Without acls, src's ACLs stay behind.
func keepInode(tmp, src *os.File, managed uint32, acls bool) error {
	if err := copyFdXattrs(tmp, src, src.Name(), acls); err != nil {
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

// keepsACLs reports whether what tend puts at the entry, as uid's, keeps the
// ACLs of from: what is there, or what root just made there. Another user may
// have set them, to read or write what tend keeps from them: who owns from,
// or, when it is root's, who owns the entry's directory, whose default ACL it
// inherited. What uid set stays, and what root did, in a directory that only
// root can move.
func (e *entry) keepsACLs(from *os.File, uid int) (bool, error) {
	ffi, err := from.Stat()
	if err != nil {
		return false, err
	}
	dfi, err := e.dir.Stat()
	if err != nil {
		return false, err
	}
	owner, dir := int(statOf(ffi).Uid), int(statOf(dfi).Uid)
	switch {
	case owner != 0:
		return owner == uid, nil
	case e.shared == "":
		return true, nil
	case dir != 0:
		return dir == uid, nil
	}
	// Others may write root's directory, but not move it.
	return e.shared == e.writable, nil
}

// dropOthersACLs removes the ACLs of f, at the entry and about to be uid's,
// unless keepsACLs says they stay.
func (e *entry) dropOthersACLs(f *os.File, uid int) error {
	if keep, err := e.keepsACLs(f, uid); keep || err != nil {
		return err
	}
	return dropACLs(f)
}

// readFlags returns path's inode flags, without following a final link.
// ok is false when nothing is at path, it is neither a regular file nor a
// directory, or its filesystem has no flags.
func readFlags(path string) (flags uint32, ok bool, err error) {
	e, err := walkTo(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer e.Close()
	return e.flags()
}

// refuseLockedFile returns lockedError when f, a regular file or directory,
// has a lock bit.
func refuseLockedFile(f *os.File) error {
	flags, ok, err := fdFlags(f)
	if err != nil || !ok {
		return err
	}
	return lockedError(f.Name(), flags)
}

// refuseLockedDir is refuseLockedFile for the entry's directory, in which a
// writer creates, renames or removes an entry. The error names the
// directory the walk reached, which chattr takes, not a link to it, such as
// /var/run, or /lib on merged-/usr hosts.
func (e *entry) refuseLockedDir() error {
	d, err := e.openDir()
	if err != nil {
		return err
	}
	defer d.Close()
	return refuseLockedFile(d)
}

// refuseLocked refuses a write that replaces or removes the entry: what is
// there (a link is not followed: it is what changes) and its directory
// (refuseLockedDir).
func (e *entry) refuseLocked() error {
	flags, ok, err := e.flags()
	if err != nil {
		return err
	}
	if ok {
		if err := lockedError(e.path, flags); err != nil {
			return err
		}
	}
	return e.refuseLockedDir()
}

// lifted is the inode whose lock bits liftLock cleared, held open; the zero
// value holds none. The lock belongs to the inode, which other hard links
// may reach: tend lifts it only for the change it makes at its own path.
type lifted struct {
	f    *os.File
	lock uint32
}

// liftLock clears the lock bits of the regular file or directory f, if it
// has any. No lock bit or no flags support: nothing is done, and the lifted
// lock holds none. f stays open until the lock is restored.
func liftLock(f *os.File) (lifted, error) {
	flags, ok, err := fdFlags(f)
	if err != nil || !ok || flags&lockFlags == 0 {
		return lifted{}, err
	}
	if err := setFlags(f, 0, flags&lockFlags); err != nil {
		return lifted{}, err
	}
	return lifted{f: f, lock: flags & lockFlags}, nil
}

// restore sets the lifted bits again on the inode, unless no link to it is
// left. Call it when the change fails, and after a change that took the
// inode away from its path (renaming over it, removing it): a hard link
// elsewhere, which tend does not manage, keeps its lock.
func (l lifted) restore() error {
	if l.f == nil {
		return nil
	}
	fi, err := l.f.Stat()
	if err != nil {
		return err
	}
	if statOf(fi).Nlink == 0 {
		return nil
	}
	return setFlags(l.f, l.lock, 0)
}

// removeFile removes the file or link at path, unless it or its directory is
// locked; nothing there is no error.
func removeFile(path string) error {
	e, err := walkTo(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer e.Close()
	return e.remove()
}

// remove is removeFile for the entry. It takes a name, not what is there:
// other hard links keep that, whoever made them.
func (e *entry) remove() error {
	if err := e.refuseLocked(); err != nil {
		return err
	}
	if err := e.unlink(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// refuseMounted fails when a file system is mounted at path, which has no
// link on the way, or under it: removing the tree would delete what that
// holds, and still fail at the mount point.
func refuseMounted(path string) error {
	mounts, err := listMounts()
	if err != nil {
		return err
	}
	for _, m := range mounts {
		if m.point == path || strings.HasPrefix(m.point, path+"/") {
			return fmt.Errorf("tend does not delete %s while %s is mounted at %s: unmount it first", path, m.source, m.point)
		}
	}
	return nil
}

// mounted is a file system, or a part of one, mounted on the host.
type mounted struct{ source, point string }

// listMounts is hostMounts. Unit tests replace it.
var listMounts = hostMounts

// removeTree removes what is at path with everything in it, unless it or
// its directory is locked (refuseLocked) or something is mounted in it
// (refuseMounted). An entry inside that was locked by hand fails it with
// lockedError of that entry, or of the directory that holds it: tend lifts
// no lock it did not set. Entries removed before it stay removed.
func removeTree(path string) error {
	e, err := walkTo(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer e.Close()
	return e.removeAll()
}

// removeAll is removeTree for the entry.
func (e *entry) removeAll() error {
	if err := e.refuseLocked(); err != nil {
		return err
	}
	if err := refuseMounted(e.path); err != nil {
		return err
	}
	mount, err := mountID(e.dir)
	if err != nil {
		return err
	}
	err = e.removeOn(mount)
	if errors.Is(err, fs.ErrPermission) {
		// Name what is locked among what is left.
		if locked := e.lockedUnder(); locked != nil {
			return locked
		}
	}
	return err
}

// removeOn removes the entry with everything in it, all on the mount with the
// ID mount. It looks at each directory it opened, not at paths: a user who
// renames a directory above a mount point after refuseMounted carries the
// mount along. What cannot be removed stays, with the directories that hold
// it, and the rest goes: the error is that of the first.
func (e *entry) removeOn(mount string) error {
	err := unix.Unlinkat(int(e.dir.Fd()), e.name, 0)
	if err == nil || err == unix.ENOENT {
		return nil
	}
	d, derr := e.openAsDir()
	if isGone(derr) || errors.Is(derr, syscall.ELOOP) {
		return &fs.PathError{Op: "unlink", Path: e.path, Err: explained(err, e.path)} // no directory
	}
	if derr != nil {
		return derr
	}
	defer d.Close()
	if on, err := mountID(d); err != nil {
		return err
	} else if on != mount {
		return fmt.Errorf("tend does not delete %s: a file system is mounted there; unmount it first", e.path)
	}
	names, err := d.Readdirnames(-1)
	if err != nil {
		return named(err, e.path)
	}
	var failed error
	for _, n := range names {
		if err := e.in(d, n).removeOn(mount); err != nil && failed == nil {
			failed = err
		}
	}
	if failed != nil {
		return failed
	}
	if err := e.removeEmpty(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// readAttributes returns the names of the four flags f, a regular file or
// directory, has, in table order, never nil, or an error when the
// filesystem has no flags.
func readAttributes(f *os.File) ([]string, error) {
	flags, ok, err := fdFlags(f)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s: the filesystem does not support attributes", f.Name())
	}
	return attrNames(flags), nil
}

// setAttributes sets exactly the four flags of names on f, a regular file
// or directory. Call it with the lock lifted: ext4 refuses any other change
// to an inode that stays immutable.
func setAttributes(f *os.File, names []string) error {
	want := attrBits(names)
	return setFlags(f, want, attrFlags&^want)
}
