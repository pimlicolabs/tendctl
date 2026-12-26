package resource

import "path/filepath"

// OnDisk is the last name of path, which is relative to the open directory dir,
// as the directory has it. On Linux that is the name that finds it.
func OnDisk(dir int, path string) string { return filepath.Base(path) }

// OnDiskIn is rel, a path in the directory dir, with each name as its directory
// has it.
func OnDiskIn(dir, rel string) string { return rel }

// SameName reports whether two names can be of one directory entry.
func SameName(a, b string) bool { return a == b }

// PathKey is the same for all paths that name one file, whether it exists or
// not, when they have no symlink on the way (RealFile).
func PathKey(path string) string { return path }
