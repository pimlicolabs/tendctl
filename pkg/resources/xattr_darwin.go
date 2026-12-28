package resources

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// errNoXattr says that a file lacks an extended attribute.
const errNoXattr = unix.ENOATTR

// isACL reports whether the extended attribute name is an ACL: macOS keeps ACLs
// apart.
func isACL(name string) bool { return false }

// systemXattr reports whether err is macOS's refusal to let anybody set the
// extended attribute name, one of its own.
func systemXattr(name string, err error) bool {
	return errors.Is(err, unix.EPERM) && strings.HasPrefix(name, "com.apple.")
}

// copyLinkLabel copies nothing: macOS has no SELinux.
func copyLinkLabel(src, dst *entry) error { return nil }

func linkLabel(path string) (string, error) { return "", nil }

// acl is a file's ACL as the system calls take it, the kauth_filesec of
// sys/kauth.h: a magic number, two empty GUIDs, the number of entries, flags,
// and the entries, each a GUID, flags and rights. It is nil when a file has none.
//
// golang.org/x/sys/unix has none of this. An ACL does not show in a file's mode,
// and is not limited by it, unlike one on Linux: with mode 0600, whoever it
// lets read reads the file.
type acl []byte

const (
	aclCount   = 4 + 16 + 16      // where the number of entries is
	aclEntries = aclCount + 4 + 4 // where they start
	aclEntry   = 16 + 4 + 4       // the size of one
	aclMax     = 128              // the most of them
	aclNone    = 0xffffffff       // the number that says there is no ACL
	aclPermit  = 1                // the kinds, in the flags' lowest 4 bits
	aclDeny    = 2                //
	aclInherit = 1<<5 | 1<<6      // flags: files, directories made in it get it
	aclOnly    = 1 << 8           // and it says nothing of the directory itself
	aclRead    = 1 << 1           // rights: to read a file, to list a directory
	aclLooks   = aclRead | 1<<3 | // rights that change nothing: this, to run
		1<<7 | 1<<9 | 1<<11 | 1<<20 // it, to read its attributes and its ACL
)

// has reports whether an entry of the ACL is what is says.
func (a acl) has(is func(kind, flags, rights uint32) bool) bool {
	for rest := a[min(len(a), aclEntries):]; len(rest) >= aclEntry; rest = rest[aclEntry:] {
		flags := binary.LittleEndian.Uint32(rest[16:])
		if is(flags&0xf, flags, binary.LittleEndian.Uint32(rest[20:])) {
			return true
		}
	}
	return false
}

// readACL reads an ACL with get, which runs getattrlist or one like it.
func readACL(path string, get func(list, buf unsafe.Pointer, size uintptr) unix.Errno) (acl, error) {
	list := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_EXTENDED_SECURITY}
	// The size of it all, where the ACL is from here, and its size.
	const head = 4 + 4 + 4
	var buf [head + aclEntries + aclMax*aclEntry]byte
	if errno := get(unsafe.Pointer(&list), unsafe.Pointer(&buf[0]), uintptr(len(buf))); unsupported(errno) || errno == unix.EINVAL {
		return nil, nil
	} else if errno != 0 {
		return nil, &fs.PathError{Op: "read the ACL of", Path: path, Err: errno}
	}
	from, size := 4+int(int32(binary.LittleEndian.Uint32(buf[4:]))), int(binary.LittleEndian.Uint32(buf[8:]))
	if size == 0 {
		return nil, nil
	}
	if from < head || size < aclEntries || from+size > len(buf) {
		return nil, fmt.Errorf("the ACL of %s is not one tend can read", path)
	}
	a := acl(buf[from : from+size])
	if n := binary.LittleEndian.Uint32(a[aclCount:]); n == aclNone || n == 0 {
		return nil, nil
	}
	return a, nil
}

// aclOf is the ACL of the open file f.
func aclOf(f *os.File) (acl, error) {
	return readACL(f.Name(), func(list, buf unsafe.Pointer, size uintptr) unix.Errno {
		_, _, errno := unix.Syscall6(unix.SYS_FGETATTRLIST, f.Fd(), uintptr(list), uintptr(buf), size, 0, 0)
		return errno
	})
}

// What setSecurity leaves as it is.
const (
	keepID   = 0xffffff9b // KAUTH_UID_NONE, KAUTH_GID_NONE
	keepMode = 0xffffffff
)

// setSecurity gives the open file f an owner, a mode and the ACL a, or none, all
// at once: nobody can use what the old ones let them in between.
func setSecurity(f *os.File, uid, mode uint32, a acl) error {
	sec := uintptr(1) // _FILESEC_REMOVE_ACL
	if a != nil {
		sec = uintptr(unsafe.Pointer(&a[0]))
	}
	if _, _, errno := unix.Syscall6(unix.SYS_FCHMOD_EXTENDED, f.Fd(), uintptr(uid), keepID, uintptr(mode), sec, 0); errno != 0 {
		return &fs.PathError{Op: "set the ACL of", Path: f.Name(), Err: errno}
	}
	return nil
}

// setACL gives the open file f the ACL a, or none.
func setACL(f *os.File, a acl) error { return setSecurity(f, keepID, keepMode, a) }

// copyACLs gives dst the ACL of src, or none when src has none.
func copyACLs(dst, src *os.File) error {
	a, err := aclOf(src)
	if err != nil {
		return err
	}
	if a == nil {
		return dropACLs(dst)
	}
	return setACL(dst, a)
}

// dropACLs leaves f, a file or directory, without an ACL.
func dropACLs(f *os.File) error {
	if a, err := aclOf(f); err != nil || a == nil {
		return err
	}
	return setACL(f, nil)
}

// ownWithACL gives the directory f to uid, with the ACL a, or none. Both at once:
// who owned it can set an ACL until it is uid's, and take it back by one that is
// still there after that. A volume can have owners without ACLs, as over NFS: macOS
// then refuses both, and the owner is set alone.
func ownWithACL(f *os.File, uid int, a acl) error {
	err := setSecurity(f, uint32(uid), keepMode, a)
	if unsupported(err) {
		return f.Chown(uid, -1)
	}
	return err
}

// defaultACL reports whether what is made in the directory f inherits an ACL.
func defaultACL(f *os.File) (bool, error) {
	a, err := aclOf(f)
	return a.has(func(_, flags, _ uint32) bool { return flags&aclInherit != 0 }), err
}

// refusedACL is what sealDir refuses, and what removes it. No mode limits an
// ACL, so one of the directory's own counts too.
const refusedACL = "an ACL that gives other users access to it, or to what root builds in it: remove it with chmod -N"

// aclLetsChange reports whether an ACL lets somebody change the open directory
// f or what is in it, which its mode does not show.
func aclLetsChange(f *os.File) (bool, error) {
	a, err := aclOf(f)
	return a.letsChange(), err
}

func (a acl) letsChange() bool {
	return a.has(func(kind, flags, rights uint32) bool {
		return kind == aclPermit && flags&aclOnly == 0 && rights&^aclLooks != 0
	})
}

// aclLetsChangeAt is aclLetsChange for what is at path, also a file, not following
// a link there.
func aclLetsChangeAt(path string, _ *unix.Stat_t) (bool, error) {
	p, err := unix.BytePtrFromString(path)
	if err != nil {
		return false, err
	}
	a, err := readACL(path, func(list, buf unsafe.Pointer, size uintptr) unix.Errno {
		_, _, errno := unix.Syscall6(unix.SYS_GETATTRLIST, uintptr(unsafe.Pointer(p)), uintptr(list), uintptr(buf), size, unix.FSOPT_NOFOLLOW, 0)
		return errno
	})
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return a.letsChange(), err
}

// aclDeniesRead reports whether an ACL keeps somebody from reading what is open
// as f, whatever its mode says.
func aclDeniesRead(f *os.File) (bool, error) {
	a, err := aclOf(f)
	return a.has(func(kind, flags, rights uint32) bool {
		return kind == aclDeny && flags&aclOnly == 0 && rights&aclRead != 0
	}), err
}

// inheritsOthers reports whether not only root decides which ACL is inherited by
// what is made in the entry's directory. Whether it has one now tells nothing: it
// can have another a moment later.
func (e *entry) inheritsOthers() bool { return e.shared != "" || e.inTree }

// dropInherited takes from f, which tend just made at the entry, all rights that
// it inherited where not only root decides on them, and what somebody did with
// them: it gives it mode, and the owner uid, or leaves that when uid is -1.
func (e *entry) dropInherited(f *os.File, uid int, mode fs.FileMode) error {
	if !e.inheritsOthers() {
		return nil
	}
	owner := uint32(keepID)
	if uid >= 0 {
		owner = uint32(uid)
	}
	// A volume without ACLs, such as ExFAT, has no owners and modes either.
	if err := setSecurity(f, owner, uint32(mode.Perm()), nil); err != nil && !unsupported(err) {
		return err
	}
	return nil
}

// makeAlone runs make for a new file or directory at the entry, where nothing may
// be, so that it never has an ACL that not only root decided on. Dropping that
// afterwards would be late: whom it lets read could have the file or directory
// open by then, and see what tend puts there. So it is made in a directory of
// root's that has lost its own ACL, and moved from there.
func (e *entry) makeAlone(make func(*entry) (*os.File, error)) (*os.File, error) {
	if !e.inheritsOthers() {
		return make(e)
	}
	alone := e.beside(tempName())
	alone.path = e.path // the name that errors give all of it
	d, err := alone.mkdirHere(0o700)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	defer alone.removeEmpty()
	in := &entry{dir: d, name: "new", path: e.path}
	f, err := make(in)
	if err != nil {
		return nil, err
	}
	if err := e.renameNew(in); err != nil {
		f.Close()
		in.unlink()
		return nil, err
	}
	return f, nil
}

// renameNew moves what is at from onto the entry, where nothing may be.
func (e *entry) renameNew(from *entry) error {
	err := e.act("rename", func(dir int) error {
		return unix.RenameatxNp(int(from.dir.Fd()), from.name, dir, e.name, unix.RENAME_EXCL)
	})
	if unsupported(err) { // on ExFAT and MS-DOS
		return e.rename(from)
	}
	return err
}
