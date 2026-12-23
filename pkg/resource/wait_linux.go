package resource

import "golang.org/x/sys/unix"

// awaitExit returns when the child pid has exited, and leaves it to be waited
// for: until then its pid is not given to another process.
func awaitExit(pid int) {
	for unix.Waitid(unix.P_PID, pid, nil, unix.WEXITED|unix.WNOWAIT, nil) == unix.EINTR {
	}
}
