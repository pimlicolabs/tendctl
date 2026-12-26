// Package hostenv is the environment of a run on a host: what every command
// that tend runs there inherits, however the run was started. The operator's
// session, ssh and sudo change neither where tools are found, nor how they
// print, nor whose home they use, nor who can read what they make.
package hostenv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
)

// linuxPath is systemd's default PATH. sudo's secure_path on the RHEL
// family lacks /usr/local/bin, where uv, Go archives and pip-installed
// tools go.
const linuxPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// macPath has the system's directories on macOS. As root, tend runs no program
// there that another user can change: they could put theirs in its place. So
// what stands before these is looked at first (rootsPath).
const macPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// The directories on macOS for what is not the system's: Homebrew's, which
// belong to the user who installed it, and those in /usr/local, which are
// Homebrew's on an Intel Mac.
var (
	homebrewDirs = []string{"/opt/homebrew/bin", "/opt/homebrew/sbin"}
	localDirs    = []string{"/usr/local/bin", "/usr/local/sbin"}
)

// commandLineTools are Apple's own, which only root can change.
const commandLineTools = "/Library/Developer/CommandLineTools"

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
	os.Setenv("LC_ALL", "C")
	os.Unsetenv("LANGUAGE")
	syscall.Umask(umask)
	setTools()
	ours = true
	return nil
}

// Refresh sets where programs are found again, once a run has changed the host:
// on macOS it can have made /usr/local/bin, put a link to a user's program there,
// or given it to a user, as installing Homebrew does on an Intel Mac. Without Set
// before it, it does nothing.
func Refresh() {
	if ours && runtime.GOOS == "darwin" {
		setTools()
	}
}

// setTools sets PATH and, on macOS, DEVELOPER_DIR.
func setTools() {
	if runtime.GOOS != "darwin" {
		os.Setenv("PATH", linuxPath)
		return
	}
	os.Setenv("PATH", rootsPath(rootsAlone))
	os.Unsetenv("DEVELOPER_DIR")
	// It fails when there are no tools at all: then git says so.
	out, _ := exec.Command("/usr/bin/xcode-select", "-p").Output()
	if dir := developerDir(strings.TrimSpace(string(out))); dir != "" {
		os.Setenv("DEVELOPER_DIR", dir)
	}
}

// developerDir is what DEVELOPER_DIR is to be while the tools in active are
// selected, or "" when it is not needed. git, python3, make and more in /usr/bin
// only start the program of that name in the selected tools, and an Xcode in
// /Applications is one that an admin can change without being root.
func developerDir(active string) string {
	if active == "" || onlyRoots(filepath.Join(active, "usr/bin")) {
		return ""
	}
	return commandLineTools
}

// rootsPath is root's PATH on macOS: the system's directories, after those of
// /usr/local that trusted accepts.
func rootsPath(trusted func(dir string) bool) string {
	var dirs []string
	for _, dir := range localDirs {
		if trusted(dir) {
			dirs = append(dirs, dir)
		}
	}
	return strings.Join(append(dirs, macPath), ":")
}

// usersPath is the PATH of a command that runs as a user on macOS. The programs
// that they installed come first, as in their own shell, and what only root can
// change. Those of another user come after the system's: a command finds what is
// nowhere else there, but nobody gets their own sh or git run as somebody else.
func usersPath(trusted func(dir string) bool) string {
	var first, last []string
	for _, dir := range slices.Concat(homebrewDirs, localDirs) {
		if trusted(dir) {
			first = append(first, dir)
		} else {
			last = append(last, dir)
		}
	}
	return strings.Join(slices.Concat(first, []string{macPath}, last), ":")
}

// theirs reports whether dir is one of the user uid's own, or nobody but root can
// change what is in it, also when it is not there yet.
func theirs(dir string, uid int) bool {
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return onlyRoots(dir)
	}
	return err == nil && fi.IsDir() && int(fi.Sys().(*syscall.Stat_t).Uid) == uid || rootsAlone(dir)
}

// rootsAlone reports whether dir is there and nobody but root can change the
// programs in it: put one there, or write one that a link in it leads to, such as
// a link to an app in /Applications. A link in place of dir is refused, wherever
// it leads.
func rootsAlone(dir string) bool {
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() || !onlyRoots(dir) {
		return false
	}
	entries, err := os.ReadDir(dir)
	return err == nil && !slices.ContainsFunc(entries, func(e fs.DirEntry) bool {
		return !e.IsDir() && !onlyRoots(filepath.Join(dir, e.Name()))
	})
}

// onlyRoots reports whether nobody but root can change what is at path: it, or a
// directory or link on the way to it. Where there is nothing, only root can put
// something.
func onlyRoots(path string) bool {
	done, rest, links := "/", strings.Split(path, "/"), 0
	for {
		fi, err := os.Lstat(done)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return true
		case err != nil:
			return false
		case fi.Mode()&fs.ModeSymlink != 0:
			to, err := os.Readlink(done)
			if links++; err != nil || links > maxLinks {
				return false
			}
			rest = append(strings.Split(to, "/"), rest...)
			if done = filepath.Dir(done); filepath.IsAbs(to) {
				done = "/"
			}
		case fi.Sys().(*syscall.Stat_t).Uid != 0 || fi.Mode()&0o022 != 0 || hasACL(done):
			return false
		}
		if len(rest) == 0 {
			return true
		}
		// Join takes "", "." and "..": done has no links.
		done, rest = filepath.Join(done, rest[0]), rest[1:]
	}
}

// maxLinks is the most links that macOS follows for one path.
const maxLinks = 32

// PathOf is the PATH of a command that tend runs as the user uid: its own for
// root and for the user tend runs as.
func PathOf(uid int) string {
	if runtime.GOOS != "darwin" || uid == 0 || uid == os.Getuid() {
		return os.Getenv("PATH")
	}
	return usersPath(func(dir string) bool { return theirs(dir, uid) })
}

// EnvOf is what a command that tend runs as the user uid gets besides its HOME
// and locale: PathOf, and DEVELOPER_DIR where tend has its own.
func EnvOf(uid int) []string {
	env := []string{"PATH=" + PathOf(uid)}
	if dir, ok := os.LookupEnv("DEVELOPER_DIR"); ok && ours && (uid == 0 || uid == os.Getuid()) {
		env = append(env, "DEVELOPER_DIR="+dir)
	}
	return env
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
