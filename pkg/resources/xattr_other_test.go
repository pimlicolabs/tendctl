//go:build !linux

package resources

import "testing"

// labelAs skips the test: labels are extended attributes, which only
// Linux builds read and write.
func labelAs(t *testing.T, name string) {
	t.Skip("SELinux labels are only supported on linux")
}
