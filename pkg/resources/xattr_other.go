//go:build !linux

package resources

import (
	"errors"
	"os"
)

// Resources are applied on Linux hosts. Elsewhere the package only has to
// compile, so that a program built for another OS, such as one that drives
// tend over ssh from a Mac, can embed it.
var errXattr = errors.New("extended attributes are only supported on linux")

func setXattr(f *os.File, name, value string) error { return errXattr }

func getXattr(f *os.File, name string) (string, error) { return "", errXattr }

func markCreated(f *os.File) error { return nil }

func createdByTend(path string) (bool, error) { return false, nil }

func fdCreatedByTend(f *os.File) (bool, error) { return false, nil }

func copyFdXattrs(dst, src *os.File, name string, acls bool) error { return nil }

func dropACLs(f *os.File) error { return nil }

func defaultACL(f *os.File) (bool, error) { return false, nil }

func copyLinkLabel(src, dst string) error { return nil }

func linkLabel(path string) (string, error) { return "", nil }
