package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"golang.org/x/sys/unix"
)

// errNoXattr says that a file lacks an extended attribute.
const errNoXattr = unix.ENODATA

// aclNames are the POSIX ACLs, which a new file or directory inherits from
// its directory's default ACL.
var aclNames = []string{"system.posix_acl_access", "system.posix_acl_default"}

// defaultACL reports whether the directory f has a default ACL, which what
// is made in it inherits; a filesystem without ACLs has none.
func defaultACL(f *os.File) (bool, error) {
	_, err := unix.Fgetxattr(int(f.Fd()), "system.posix_acl_default", nil)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENODATA) || unsupported(err):
		return false, nil
	}
	return false, fmt.Errorf("read the default ACL of %s: %w", f.Name(), err)
}

// refusedACL is what sealDir refuses, and what removes it. An ACL of the
// directory's own lets nobody write there once its mode, the ACL's mask, does not.
const refusedACL = "a default ACL, which would give other users write access to what root builds in it: remove it with setfacl -k"

// isACL reports whether the extended attribute name is an ACL.
func isACL(name string) bool { return slices.Contains(aclNames, name) }

// systemXattr reports whether err is the system's refusal to let anybody set the
// extended attribute name.
func systemXattr(name string, err error) bool { return false }

// aclLetsChange: an ACL that lets somebody change the directory f shows in its
// mode, as its mask is the group's bits.
func aclLetsChange(f *os.File) (bool, error) { return false, nil }

// aclLetsChangeAt reports whether the group's bits of what is at path, which st
// describes, let somebody change it as the mask of an ACL, which names others than
// the group.
func aclLetsChangeAt(path string, st *unix.Stat_t) (bool, error) {
	if st.Mode&0o020 == 0 {
		return false, nil
	}
	_, err := unix.Lgetxattr(path, "system.posix_acl_access", nil)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOENT) || unsupported(err):
		return false, nil
	}
	return false, fmt.Errorf("read the ACL of %s: %w", path, err)
}

// aclDeniesRead: on Linux, the mode alone says who may read (mayRead).
func aclDeniesRead(f *os.File) (bool, error) { return false, nil }

// dropInherited: the ACL that f, which tend just made at the entry with a mode
// for root alone, inherited lets nobody in: the mode is its mask too.
func (e *entry) dropInherited(f *os.File, uid int, mode fs.FileMode) error { return nil }

// makeAlone runs make on the entry: as dropInherited, nobody gets in by an
// inherited ACL.
func (e *entry) makeAlone(make func(*entry) (*os.File, error)) (*os.File, error) { return make(e) }

// aclOf is the ACLs of f, a file or directory, by their names (aclNames).
func aclOf(f *os.File) (map[string][]byte, error) {
	acls := map[string][]byte{}
	for _, name := range aclNames {
		v, err := xattrBuf(func(b []byte) (int, error) { return unix.Fgetxattr(int(f.Fd()), name, b) })
		switch {
		case err == nil:
			acls[name] = v
		case !errors.Is(err, unix.ENODATA) && !unsupported(err):
			return nil, fmt.Errorf("read %s of %s: %w", name, f.Name(), err)
		}
	}
	return acls, nil
}

// setACL gives f the ACLs acls, by their names, and removes another that it has.
// Without its access ACL it keeps the mode's bits: the group's become its own, not
// a mask's.
func setACL(f *os.File, acls map[string][]byte) error {
	for _, name := range aclNames {
		var err error
		if v, ok := acls[name]; ok {
			err = unix.Fsetxattr(int(f.Fd()), name, v, 0)
		} else if err = unix.Fremovexattr(int(f.Fd()), name); errors.Is(err, unix.ENODATA) {
			err = nil
		}
		if err != nil && !unsupported(err) {
			return fmt.Errorf("set %s of %s: %w", name, f.Name(), err)
		}
	}
	return nil
}

// copyACLs gives dst the ACLs of src: one that dst inherited from its
// directory's default ACL is removed when src has none.
func copyACLs(dst, src *os.File) error {
	acls, err := aclOf(src)
	if err != nil {
		return err
	}
	return setACL(dst, acls)
}

// dropACLs leaves f, a file or directory, without ACLs.
func dropACLs(f *os.File) error { return setACL(f, nil) }

// ownWithACL gives the directory f to uid, with the ACLs acls and no others. Who
// owned it can set one until it is uid's, so they come after that.
func ownWithACL(f *os.File, uid int, acls map[string][]byte) error {
	if err := f.Chown(uid, -1); err != nil {
		return err
	}
	return setACL(f, acls)
}

// labelXattr is the extended attribute that holds the SELinux label. Unit
// tests, which cannot set it, use a user attribute in its place.
var labelXattr = "security.selinux"

// copyLinkLabel gives the link tend made at dst the SELinux label of what
// is at src, its own inode, a link's or a file's. Nothing is copied when src
// is missing, has no label, or the filesystem has none.
func copyLinkLabel(src, dst *entry) error {
	label, err := linkLabel(fdPath(src.dir) + "/" + src.name)
	if err != nil || label == "" {
		return err
	}
	f, err := dst.openLink()
	if err != nil {
		return fmt.Errorf("set the SELinux label of %s: %w", dst.path, err)
	}
	defer f.Close()
	// A descriptor of the link itself takes no fsetxattr; its path in /proc
	// leads to the link, and not on.
	if err := unix.Setxattr(fdPath(f), labelXattr, []byte(label), 0); err != nil {
		return fmt.Errorf("set the SELinux label of %s: %w", dst.path, err)
	}
	return nil
}

// linkLabel is the SELinux label of path's own inode, not following a
// link; "" when path is missing, has no label, or its filesystem has none.
func linkLabel(path string) (string, error) {
	label, err := xattrBuf(func(b []byte) (int, error) { return unix.Lgetxattr(path, labelXattr, b) })
	switch {
	case errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENODATA) || unsupported(err):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("read the SELinux label of %s: %w", path, err)
	}
	return string(label), nil
}
