package resources

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Inode flags, as linux/fs.h names them. golang.org/x/sys/unix has the
// FS_IOC_GETFLAGS and FS_IOC_SETFLAGS ioctls but not these bits.
const (
	FS_IMMUTABLE_FL       = 0x00000010 // i
	FS_APPEND_FL          = 0x00000020 // a
	FS_NODUMP_FL          = 0x00000040 // d
	FS_NOATIME_FL         = 0x00000080 // A
	FS_NOCOW_FL           = 0x00800000 // C, btrfs
	FS_FL_USER_MODIFIABLE = 0x000380FF
)

const (
	lockFlags = FS_IMMUTABLE_FL | FS_APPEND_FL           // the lock bits
	attrFlags = lockFlags | FS_NODUMP_FL | FS_NOATIME_FL // what attributes manages
	keptFlags = FS_FL_USER_MODIFIABLE | FS_NOCOW_FL      // what a rewrite keeps
)

// attrTable names the flags attributes manages, in lsattr's order, with
// chattr's letter for each.
var attrTable = []struct {
	name   string
	letter rune
	bit    uint32
}{
	{"immutable", 'i', FS_IMMUTABLE_FL},
	{"append_only", 'a', FS_APPEND_FL},
	{"nodump", 'd', FS_NODUMP_FL},
	{"noatime", 'A', FS_NOATIME_FL},
}

// checkAttributes checks the attributes of a file or directory spec and
// returns them in lsattr's order. nil (not managed) stays nil, and an empty
// list (none set) stays a non-nil empty list.
func checkAttributes(names []string) ([]string, error) {
	if names == nil {
		return nil, nil
	}
	seen := map[string]bool{}
	for _, n := range names {
		if attrBits([]string{n}) == 0 {
			return nil, attributeError(n)
		}
		if seen[n] {
			return nil, fmt.Errorf("attribute %q is listed twice", n)
		}
		seen[n] = true
	}
	out := []string{}
	for _, a := range attrTable {
		if seen[a.name] {
			out = append(out, a.name)
		}
	}
	return out, nil
}

// attributeError explains a value that is not one of the four names, with
// the names to write when it is chattr's notation ("i", "+i", "-A", "=ai").
// Each name is given once, as the list takes it, however often its letter
// is repeated ("aa").
func attributeError(v string) error {
	op, letters := "", v
	if v != "" && strings.ContainsRune("+-=", rune(v[0])) {
		op, letters = v[:1], v[1:]
	}
	var names []string
	for _, l := range letters {
		name := ""
		for _, a := range attrTable {
			if a.letter == l {
				name = strconv.Quote(a.name)
			}
		}
		if name == "" {
			names = nil
			break
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	switch {
	case len(names) == 0:
		return fmt.Errorf("attribute %q must be one of \"immutable\", \"append_only\", \"nodump\", \"noatime\"", v)
	case op == "-":
		return fmt.Errorf("attribute %q is chattr's notation: leave %s out", v, strings.Join(names, " and "))
	case len(letters) == 1:
		return fmt.Errorf("attribute %q is chattr's letter: write %s", v, names[0])
	}
	return fmt.Errorf("attribute %q is chattr's notation: write %s", v, strings.Join(names, ", "))
}

// attrBits returns the flags of names; unknown names add nothing.
func attrBits(names []string) uint32 {
	var bits uint32
	for _, n := range names {
		for _, a := range attrTable {
			if a.name == n {
				bits |= a.bit
			}
		}
	}
	return bits
}

// attrNames returns the names of the set bits among the four attributes
// manages, in table order; every other bit is ignored. It is never nil.
func attrNames(flags uint32) []string {
	names := []string{}
	for _, a := range attrTable {
		if flags&a.bit != 0 {
			names = append(names, a.name)
		}
	}
	return names
}

// replacementFlags is tmp's flags with the governed bits taken from replaced.
// Governed: keptFlags minus lockFlags minus managed, and minus FS_NOCOW_FL
// unless tmp is empty (btrfs takes C only on an empty file, and ignores it
// on another without an error).
func replacementFlags(tmp, replaced, managed uint32, empty bool) uint32 {
	governed := uint32(keptFlags &^ lockFlags &^ managed)
	if !empty {
		governed &^= FS_NOCOW_FL
	}
	return tmp&^governed | replaced&governed
}

// lockWords names the lock bits of flags, as lsattr's letters and in words;
// what is empty without one.
func lockWords(flags uint32) (what, letters string) {
	switch flags & lockFlags {
	case FS_IMMUTABLE_FL:
		return "immutable", "i"
	case FS_APPEND_FL:
		return "append-only", "a"
	case lockFlags:
		return "immutable and append-only", "ia"
	}
	return "", ""
}

// withAttributes runs change on path, then sets exactly the flags of attrs.
// The lock is lifted around change, and set again if change or the flags
// fail. attrs nil: change runs alone, and refuses a locked path itself.
func withAttributes(path string, attrs []string, change func() error) error {
	if attrs == nil {
		return change()
	}
	l, err := liftLock(path)
	if err != nil {
		return err
	}
	if err := change(); err != nil {
		return errors.Join(err, l.restore())
	}
	if err := setAttributes(path, attrs); err != nil {
		return errors.Join(err, l.restore())
	}
	l.release()
	return nil
}

// removeUnlocked removes path with remove (removeFile or removeTree). When
// managed, its lock is lifted first, and set again if the removal fails, or
// on a hard link that is left; otherwise a locked path is refused.
func removeUnlocked(path string, managed bool, remove func(string) error) error {
	var l lifted
	if managed {
		var err error
		if l, err = liftLock(path); err != nil {
			return err
		}
	}
	return errors.Join(remove(path), l.restore())
}

// managedOriginal is the adopted flags a removal restores: original when
// the last spec managed attributes (spec not nil), else nil, which leaves
// the flags alone. It is never nil when spec is not.
func managedOriginal(spec, original []string) []string {
	if spec == nil {
		return nil
	}
	return append([]string{}, original...)
}

// restoreMeta puts back an adopted path's original owner and mode and, when
// attrs is not nil, exactly those flags. Nothing runs when they are as they
// were, so a lock set by hand on an unchanged path does not block a removal.
func restoreMeta(path string, fi os.FileInfo, orig meta, attrs []string) error {
	differs := statMeta(fi) != orig
	if attrs != nil && !differs {
		cur, err := readAttributes(path)
		if err != nil {
			return err
		}
		differs = !slices.Equal(cur, attrs)
	}
	if !differs {
		return nil
	}
	return withAttributes(path, attrs, func() error { return applyMeta(path, orig) })
}
