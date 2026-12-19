package resources

import (
	"errors"
	"fmt"
	"syscall"
)

// selinuxLabel is the extended attribute that holds a path's SELinux label.
const selinuxLabel = "security.selinux"

// copyLabel gives dst the SELinux label of src, if src exists and has one.
// A file tend writes in place of another, or restores from a copy, keeps the
// original's label: a new file gets its directory's, which is wrong for files
// with their own, such as /etc/hosts.
func copyLabel(src, dst string) error {
	buf := make([]byte, 1024)
	n, err := syscall.Getxattr(src, selinuxLabel, buf)
	switch {
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ENODATA), errors.Is(err, syscall.ENOTSUP):
		return nil
	case err != nil:
		return fmt.Errorf("read the SELinux label of %s: %w", src, err)
	}
	if err := syscall.Setxattr(dst, selinuxLabel, buf[:n], 0); err != nil {
		return fmt.Errorf("set the SELinux label of %s: %w", dst, err)
	}
	return nil
}

// setXattr sets an extended attribute.
func setXattr(path, name, value string) error {
	return syscall.Setxattr(path, name, []byte(value), 0)
}

// getXattr reads an extended attribute; a missing one is empty.
func getXattr(path, name string) (string, error) {
	buf := make([]byte, 4096)
	n, err := syscall.Getxattr(path, name, buf)
	if errors.Is(err, syscall.ENODATA) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s of %s: %w", name, path, err)
	}
	return string(buf[:n]), nil
}
