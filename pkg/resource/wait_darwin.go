package resource

import "golang.org/x/sys/unix"

// awaitExit returns when the child pid has exited, and leaves it to be waited
// for: until then its pid is not given to another process. waitid would do it
// here too, but it also returns for a process that was only stopped.
func awaitExit(pid int) {
	queue, err := unix.Kqueue()
	if err != nil {
		return
	}
	defer unix.Close(queue)
	exit := make([]unix.Kevent_t, 1)
	unix.SetKevent(&exit[0], pid, unix.EVFILT_PROC, unix.EV_ADD)
	exit[0].Fflags = unix.NOTE_EXIT
	// A process that has exited already is an error here, and no wait.
	for {
		if _, err := unix.Kevent(queue, exit, exit, nil); err != unix.EINTR {
			return
		}
	}
}
