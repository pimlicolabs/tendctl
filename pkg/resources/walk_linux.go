package resources

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// dirOnly opens a directory only to reach what is in it: O_PATH needs no
// permission to list it, as an NFS home may refuse root.
const dirOnly = unix.O_PATH

// openLink opens the symbolic link tend made at p, a path through a
// descriptor, itself, to change its owner or label: by name, the user whose
// directory it is in could swap it for something else first, such as a hard
// link to a file of root's.
func openLink(p string) (*os.File, error) {
	f, err := openAt(unix.AT_FDCWD, p, unix.O_PATH, p)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && (statOf(fi).Nlink != 1 || int(statOf(fi).Uid) != os.Geteuid()) {
		err = fmt.Errorf("%s was replaced while tend made it", p)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// chownLink sets the owner and group of the symbolic link tend made at p,
// as openLink opens it.
func chownLink(p string, uid, gid int) error {
	f, err := openLink(p)
	if err != nil {
		return err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return errors.Join(err, fmt.Errorf("%s is not the link tend made", p))
	}
	if err := unix.Fchownat(int(f.Fd()), "", uid, gid, unix.AT_EMPTY_PATH); err != nil {
		return &os.PathError{Op: "lchown", Path: p, Err: err}
	}
	return nil
}
