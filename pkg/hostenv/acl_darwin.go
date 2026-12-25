package hostenv

import (
	"encoding/binary"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// hasACL reports whether path has an access control list, which the mode does
// not show on macOS, or whether it has cannot be known.
func hasACL(path string) bool {
	const extendedSecurity = 0x00400000 // ATTR_CMN_EXTENDED_SECURITY
	p, err := unix.BytePtrFromString(path)
	if err != nil {
		return true
	}
	list := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: extendedSecurity}
	// The answer's length, then the offset and the length of the list, which
	// does not have to fit.
	var buf [12]byte
	_, _, errno := syscall.Syscall6(unix.SYS_GETATTRLIST, uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&list)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), unix.FSOPT_NOFOLLOW, 0)
	return errno != 0 || binary.NativeEndian.Uint32(buf[8:]) != 0
}
