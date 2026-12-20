package resources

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

// attrTable names the flags attributes manages, in lsattr's order.
var attrTable = []struct {
	name string
	bit  uint32
}{
	{"immutable", FS_IMMUTABLE_FL},
	{"append_only", FS_APPEND_FL},
	{"nodump", FS_NODUMP_FL},
	{"noatime", FS_NOATIME_FL},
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
