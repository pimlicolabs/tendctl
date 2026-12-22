//go:build !linux

package resources

import (
	"errors"
	"os"
)

// Inode flags are a Linux interface. Elsewhere no file has any, so writers
// pass and a resource that manages attributes fails its plan.

func fdFlags(f *os.File) (flags uint32, ok bool, err error) { return 0, false, nil }

func setFlags(f *os.File, set, clear uint32) error {
	return errors.New("inode flags are only supported on linux")
}
