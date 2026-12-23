//go:build !linux

package resources

import "os"

// dirOnly opens a directory only to reach what is in it.
const dirOnly = 0

func chownLink(p string, uid, gid int) error { return os.Lchown(p, uid, gid) }
