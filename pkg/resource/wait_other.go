//go:build !linux

package resource

// awaitExit cannot tell an exit without waiting for the process elsewhere than
// on Linux, the only system tend manages: there a command is done when its
// output ends.
func awaitExit(pid int) {}
