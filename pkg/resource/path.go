package resource

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// maxLinks is the most symlinks Linux follows for one path.
const maxLinks = 40

// RealEntry is path with the symlinks on the way to its last element
// resolved, as the kernel does: the one name of the directory entry that
// path leads to, which may be a symlink itself, each name as its directory has
// it (OnDisk). What does not exist yet is kept as written, after what does. Two paths of one file, such as /bin/x and
// /usr/bin/x, have the same RealEntry.
func RealEntry(path string) string {
	i := strings.LastIndexByte(path, '/')
	switch name := path[i+1:]; name {
	case "", ".", "..":
		return RealFile(path) // a directory, which has no name here
	default:
		return onDisk(filepath.Join(RealFile(path[:i+1]), name))
	}
}

// onDisk is path, whose directory is resolved, with its last name as the
// directory has it.
func onDisk(path string) string {
	return filepath.Join(filepath.Dir(path), OnDisk(unix.AT_FDCWD, path))
}

// SamePath reports whether two paths without a symlink on the way name one
// file.
func SamePath(a, b string) bool { return a == b || PathKey(a) == PathKey(b) }

// RealFile is path with every symlink resolved, also at its last element: the
// file that opening path reaches. What does not exist yet is kept as
// written, and so is a path with more links than the kernel follows.
func RealFile(path string) string {
	real, _ := follow(path)
	return real
}

// Links returns the symlinks that opening path follows, each by its
// RealEntry.
func Links(path string) []string {
	_, links := follow(path)
	return links
}

// follow is RealFile and Links in one.
func follow(path string) (real string, links []string) {
	done, rest := "/", strings.Split(path, "/")
	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			// Of the directory a link led to, not of the one that holds
			// the link.
			done = filepath.Dir(done)
			continue
		}
		next := onDisk(filepath.Join(done, name))
		target, err := os.Readlink(next)
		if err != nil {
			done = next // no link, or nothing yet
			continue
		}
		if links = append(links, next); len(links) > maxLinks {
			return path, links
		}
		if filepath.IsAbs(target) {
			done = "/"
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	return done, links
}
