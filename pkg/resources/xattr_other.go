//go:build !linux

package resources

import "errors"

// Resources are applied on Linux hosts. Elsewhere the package only has to
// compile, so that a program built for another OS, such as one that drives
// tend over ssh from a Mac, can embed it.
var errXattr = errors.New("extended attributes are only supported on linux")

func setXattr(path, name, value string) error { return errXattr }

func getXattr(path, name string) (string, error) { return "", errXattr }

func copyLabel(src, dst string) error { return nil }
