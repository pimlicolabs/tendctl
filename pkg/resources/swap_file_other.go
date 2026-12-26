//go:build !linux

package resources

import "os"

// Swap files are a Linux interface; elsewhere tend only builds.

func isBtrfs(dir *os.File) (bool, error) { return false, nil }

func allocate(f *os.File, n int64) error { return writeZeros(f, n) }
