package resources

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// btrfsMagic is statfs(2)'s f_type of Btrfs.
const btrfsMagic = 0x9123683e

// isBtrfs reports whether dir is on Btrfs, where a swap file must be
// no-copy-on-write.
func isBtrfs(dir *os.File) (bool, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &st); err != nil {
		return false, err
	}
	return uint32(st.Type) == btrfsMagic, nil
}

// allocate gives f n bytes, all allocated: fallocate(2), or zeros written
// where the filesystem has no fallocate.
func allocate(f *os.File, n int64) error {
	err := unix.Fallocate(int(f.Fd()), 0, 0, n)
	if errors.Is(err, unix.EOPNOTSUPP) {
		return writeZeros(f, n)
	}
	return err
}
