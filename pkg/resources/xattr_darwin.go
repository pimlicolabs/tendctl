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

// setACL gives the open file f the ACL a, or none.
func setACL(f *os.File, a acl) error {
	const (
		keepID   = 0xffffff9b // KAUTH_UID_NONE, KAUTH_GID_NONE
		keepMode = 0xffffffff
		remove   = 1 // _FILESEC_REMOVE_ACL
	)
	var errno unix.Errno
	if a == nil {
		_, _, errno = unix.Syscall6(unix.SYS_FCHMOD_EXTENDED, f.Fd(), keepID, keepID, keepMode, remove, 0)
	} else {
		_, _, errno = unix.Syscall6(unix.SYS_FCHMOD_EXTENDED, f.Fd(), keepID, keepID, keepMode, uintptr(unsafe.Pointer(&a[0])), 0)
	}
	if errno != 0 {
		return &fs.PathError{Op: "set the ACL of", Path: f.Name(), Err: errno}
	}
	return nil
}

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

// defaultACL reports whether what is made in the directory f inherits an ACL.
func defaultACL(f *os.File) (bool, error) {
	a, err := aclOf(f)
	return a.has(func(_, flags, _ uint32) bool { return flags&aclInherit != 0 }), err
}

// aclLetsChange reports whether an ACL lets somebody change the open directory
// f or what is in it, which its mode does not show.
func aclLetsChange(f *os.File) (bool, error) {
	a, err := aclOf(f)
	return a.has(func(kind, _, rights uint32) bool { return kind == aclPermit && rights&^aclLooks != 0 }), err
}

// aclDeniesRead reports whether an ACL keeps somebody from reading what is at
// name in the directory dirfd, whatever its mode says. A link is not followed.
func aclDeniesRead(dirfd int, name string) (bool, error) {
	at, err := unix.BytePtrFromString(name)
	if err != nil {
		return false, err
	}
	a, err := readACL(name, func(list, buf unsafe.Pointer, size uintptr) unix.Errno {
		_, _, errno := unix.Syscall6(unix.SYS_GETATTRLISTAT, uintptr(dirfd), uintptr(unsafe.Pointer(at)), uintptr(list), uintptr(buf), size, unix.FSOPT_NOFOLLOW)
		return errno
	})
	return a.has(func(kind, _, rights uint32) bool { return kind == aclDeny && rights&aclRead != 0 }), err
}

// takesACL reports whether what is made in the entry's directory inherits an ACL
// from it that not only root decided on.
func (e *entry) takesACL() (bool, error) {
	if e.shared == "" {
		if fi, err := e.dir.Stat(); err != nil || statOf(fi).Uid == 0 {
			return false, err
		}
	}
	return defaultACL(e.dir)
}

// dropInherited takes off d, the directory that tend just made at the entry,
// the ACL that it inherited from one that not only root decided on.
func (e *entry) dropInherited(d *os.File) error {
	if takes, err := e.takesACL(); err != nil || !takes {
		return err
	}
	return dropACLs(d)
}

// createAlone is create, where the file inherits no ACL that not only root
// decided on. Dropping it from the file afterwards would be late: whom it lets
// read could have the file open by then, and see what tend writes. So the file
// is made in a directory that has lost its own, and moved from there.
func (e *entry) createAlone() (*os.File, error) {
	if takes, err := e.takesACL(); err != nil || !takes {
		return e.create()
	}
	alone := e.beside(e.name + ".d")
	d, err := alone.mkdir(0o700)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	defer alone.removeEmpty()
	in := alone.in(d, "f")
	in.path = e.path // the name that errors give it
	f, err := in.create()
	if err != nil {
		return nil, err
	}
	if err := e.rename(in); err != nil {
		f.Close()
		in.unlink()
		return nil, err
	}
	return f, nil
}
