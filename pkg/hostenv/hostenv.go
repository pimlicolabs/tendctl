// Package hostenv is the environment of a run on a host: what every command
// that tend runs there inherits, however the run was started. The operator's
// session, ssh and sudo change neither where tools are found, nor how they
// print, nor whose home they use, nor who can read what they make.
package hostenv

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// linuxPath is systemd's default PATH. sudo's secure_path on the RHEL
// family lacks /usr/local/bin, where uv, Go archives and pip-installed
// tools go.
const linuxPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// On macOS, tend as root runs no program from a directory that another user
// can write: they could put theirs there. Homebrew's directories belong to the
// user who installed it, and on an Intel Mac those are the ones in /usr/local.
const (
	macPath = "/usr/bin:/bin:/usr/sbin:/sbin"
	// macUserPath is the PATH of a command that runs as a user: the programs
	// that Homebrew installed come first, as in their own shell.
	macUserPath = "/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/local/sbin:" + macPath
)

// umask is what systemd gives services: what a tool installs for every user
// (in /usr/local, /opt/uv, /opt/pipx) is readable by every user.
const umask = 0o022

// ours says that the environment is the one Set made.
var ours bool

// Set gives this process, and so every command it starts, the environment of a
// run: HOME of the user it runs as, which sudo leaves the caller's on macOS,
// the PATH above, the C locale and umask 022. LANGUAGE goes: Python's gettext,
// which dnf 4, semanage, ufw and firewalld's tools use, reads it before LC_ALL.
func Set() error {
	me, err := user.Current()
	if err != nil {
		return fmt.Errorf("the user tend runs as: %w", err)
	}
	os.Setenv("HOME", me.HomeDir)
	os.Setenv("PATH", path())
	os.Setenv("LC_ALL", "C")
	os.Unsetenv("LANGUAGE")
	syscall.Umask(umask)
	ours = true
	return nil
}

// Refresh sets PATH again once a run has changed the host: on macOS it can have
// made /usr/local/bin, or given it to a user, as installing Homebrew does on an
// Intel Mac. Without Set before it, it does nothing.
func Refresh() {
	if ours && runtime.GOOS == "darwin" {
		os.Setenv("PATH", path())
	}
}

func path() string {
	if runtime.GOOS != "darwin" {
		return linuxPath
	}
	return rootsPath(rootsAlone)
}

// rootsPath is root's PATH on macOS: the system's directories, after those of
// /usr/local that trusted accepts.
func rootsPath(trusted func(dir string) bool) string {
	var dirs []string
	for _, dir := range []string{"/usr/local/bin", "/usr/local/sbin"} {
		if trusted(dir) {
			dirs = append(dirs, dir)
		}
	}
	return strings.Join(append(dirs, macPath), ":")
}

// rootsAlone reports whether dir is there and nobody but root can change what
// is in it, or put something else in its place. A link on the way is refused,
// wherever it leads.
func rootsAlone(dir string) bool {
	for {
		fi, err := os.Lstat(dir)
		if err != nil || !fi.IsDir() || fi.Sys().(*syscall.Stat_t).Uid != 0 || fi.Mode()&0o022 != 0 || hasACL(dir) {
			return false
		}
		if dir == "/" {
			return true
		}
		dir = filepath.Dir(dir)
	}
}

// PathOf is the PATH of a command that tend runs as the user uid: its own for
// root and for the user tend runs as.
func PathOf(uid int) string {
	if runtime.GOOS != "darwin" || uid == 0 || uid == os.Getuid() {
		return os.Getenv("PATH")
	}
	return macUserPath
}

// LookPath finds the program name, which has no slash, as exec.LookPath does,
// but in the PATH that PathOf gives.
func LookPath(name string, uid int) (string, error) {
	path := PathOf(uid)
	if path == os.Getenv("PATH") {
		return exec.LookPath(name)
	}
	return lookIn(path, name)
}

func lookIn(path, name string) (string, error) {
	for _, dir := range filepath.SplitList(path) {
		if p, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return p, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}
