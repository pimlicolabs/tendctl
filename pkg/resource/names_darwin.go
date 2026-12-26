package resource

import (
	"encoding/binary"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// macOS's file systems find a file by its name in any spelling: "é" is one
// letter or an "e" and an accent, and, unless the volume was made to tell them
// apart, "README" is "readme". A directory lists the one that the file was made
// with.

// OnDisk is the last name of path, which is relative to the open directory dir,
// as the directory has it, or as path has it while nothing is there. A link is
// not followed.
func OnDisk(dir int, path string) string {
	asked := filepath.Base(path)
	at, err := unix.BytePtrFromString(path)
	if err != nil {
		return asked
	}
	// golang.org/x/sys/unix has no getattrlistat.
	list := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_NAME}
	// The size of it all, where the name is from here, its size, and the name:
	// 255 characters of at most 3 bytes, and a zero.
	const head = 4 + 4 + 4
	var buf [head + 255*3 + 1 + 3]byte
	_, _, errno := unix.Syscall6(unix.SYS_GETATTRLISTAT, uintptr(dir), uintptr(unsafe.Pointer(at)),
		uintptr(unsafe.Pointer(&list)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), unix.FSOPT_NOFOLLOW)
	if errno != 0 {
		return asked
	}
	from, size := 4+int(int32(binary.LittleEndian.Uint32(buf[4:]))), int(binary.LittleEndian.Uint32(buf[8:]))
	if from < head || size < 1 || from+size > len(buf) {
		return asked
	}
	// The top of a volume has the volume's name instead.
	if name := unix.ByteSliceToString(buf[from : from+size]); SameName(name, asked) {
		return name
	}
	return asked
}

// OnDiskIn is rel, a path in the directory dir, with each name as its directory
// has it.
func OnDiskIn(dir, rel string) string {
	at := dir
	for name := range strings.SplitSeq(rel, "/") {
		at = onDisk(filepath.Join(at, name))
	}
	if at, ok := strings.CutPrefix(at, strings.TrimSuffix(dir, "/")+"/"); ok {
		return at
	}
	return rel // "."
}

// SameName reports whether two names can be of one directory entry.
func SameName(a, b string) bool { return a == b || foldName(a, true) == foldName(b, true) }

// foldName is the same for every spelling of a name, also in capitals when
// anyCase.
func foldName(name string, anyCase bool) string {
	name = norm.NFD.String(name)
	if anyCase {
		name = norm.NFD.String(cases.Fold().String(name))
	}
	return name
}

// PathKey is the same for all paths that name one file, whether it exists or
// not, when they have no symlink on the way (RealFile).
func PathKey(path string) string {
	key, dir, anyCase := "", "/", true
	for name := range strings.SplitSeq(path, "/") {
		if name == "" {
			continue
		}
		// What does not exist yet will be on the volume of what does.
		if at, err := unix.BytePtrFromString(dir); err == nil {
			const caseSensitive = 11 // _PC_CASE_SENSITIVE
			if tells, _, errno := unix.Syscall(unix.SYS_PATHCONF, uintptr(unsafe.Pointer(at)), caseSensitive, 0); errno == 0 {
				anyCase = tells == 0
			}
		}
		key += "/" + foldName(name, anyCase)
		dir = filepath.Join(dir, name)
	}
	if key == "" {
		return "/"
	}
	return key
}
