// Package e2e runs tend against real hosts. The test runner and individual
// tests share the setup of SSH connections used by fixtures.
package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
)

// FixtureSocket makes a private place for an SSH control socket. The first
// command opens the connection. Close it after the last test that uses it.
func FixtureSocket(dest string) (socket string, closeConn func(), err error) {
	// In /tmp, as a socket's path has at most 104 bytes on macOS.
	dir, err := os.MkdirTemp("/tmp", "tend-e2e-")
	if err != nil {
		return "", nil, err
	}
	socket = filepath.Join(dir, "s")
	return socket, func() {
		exec.Command("ssh", "-S", socket, "-O", "exit", dest).Run()
		os.RemoveAll(dir)
	}, nil
}
