package resources

import (
	"errors"
	"fmt"
	"syscall"
)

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
