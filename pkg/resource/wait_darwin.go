package resource

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// awaitExit returns when the child pid has exited, and leaves it to be waited
// for: until then its pid is not given to another process.
func awaitExit(pid int) {
	// golang.org/x/sys/unix has no waitid for macOS.
	const pPID = 1
	var info [104]byte // siginfo_t
	for {
		_, _, errno := unix.Syscall6(unix.SYS_WAITID, pPID, uintptr(pid), uintptr(unsafe.Pointer(&info[0])), unix.WEXITED|unix.WNOWAIT, 0, 0)
		if errno != unix.EINTR {
			return
		}
	}
}
