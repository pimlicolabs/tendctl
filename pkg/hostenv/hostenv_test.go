package hostenv

import (
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestSet(t *testing.T) {
	t.Setenv("HOME", "/x")
	t.Setenv("PATH", "/x")
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("LANGUAGE", "de")
	old := syscall.Umask(0o027) // a hardened host's, through sudo
	t.Cleanup(func() { syscall.Umask(old); ours = false })
	if err := Set(); err != nil {
		t.Fatal(err)
	}
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("HOME"); got != me.HomeDir {
		t.Errorf("HOME = %q, want %q", got, me.HomeDir)
	}
	path := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	if runtime.GOOS == "darwin" {
		path = rootsPath(rootsAlone)
	}
	if got := os.Getenv("PATH"); got != path {
		t.Errorf("PATH = %q, want %q", got, path)
	}
	if got := os.Getenv("LC_ALL"); got != "C" {
		t.Errorf("LC_ALL = %q", got)
	}
	if v, ok := os.LookupEnv("LANGUAGE"); ok {
		t.Errorf("LANGUAGE = %q, want it unset", v)
	}
	if got := syscall.Umask(0o022); got != 0o022 {
		t.Errorf("umask = %#o, want 022", got)
	}
}

// Unit tests put tools of their own on PATH: it changes only in a run.
func TestRefreshWithoutSet(t *testing.T) {
	t.Setenv("PATH", "/x")
	Refresh()
	if got := os.Getenv("PATH"); got != "/x" {
		t.Errorf("PATH = %q", got)
	}
}

func TestRootsPath(t *testing.T) {
	const system = "/usr/bin:/bin:/usr/sbin:/sbin"
	for _, c := range []struct {
		trusted []string
		want    string
	}{
		{nil, system},
		{[]string{"/usr/local/bin"}, "/usr/local/bin:" + system},
		{[]string{"/usr/local/bin", "/usr/local/sbin"}, "/usr/local/bin:/usr/local/sbin:" + system},
	} {
		if got := rootsPath(func(dir string) bool { return slices.Contains(c.trusted, dir) }); got != c.want {
			t.Errorf("with %q: %q, want %q", c.trusted, got, c.want)
		}
	}
	// Homebrew's own directory is never root's to use.
	if got := rootsPath(func(string) bool { return true }); strings.Contains(got, "homebrew") {
		t.Errorf("root's PATH: %q", got)
	}
}

func TestRootsAlone(t *testing.T) {
	const system = "/usr" // on every host, without anybody's programs in it
	if !rootsAlone(system) {
		t.Errorf("%s is not root's alone", system)
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(system, link); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dir, link, filepath.Join(dir, "missing"), "/usr/missing", "/usr/bin/env", "/tmp"} {
		if rootsAlone(d) {
			t.Errorf("%s is root's alone", d)
		}
	}
}

func TestOnlyRoots(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink("/usr/bin/env", link); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{
		"/": true, "/usr/bin/env": true, "/usr/bin/../bin//./env": true, "/usr/missing/x": true,
		dir: false, dir + "/missing": false, link: false, "/tmp/tend-missing": false, "/usr/bin/env/x": false,
	} {
		if got := onlyRoots(path); got != want {
			t.Errorf("%s: %t", path, got)
		}
	}
}

// TestRootsPrograms: what a link in root's directory leads to counts as well, and
// every link on the way to it. As root only.
func TestRootsPrograms(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("making root's files needs root")
	}
	top := "/var/tend-hostenv-test" // not in a directory that all can write
	if runtime.GOOS == "darwin" {
		top = "/opt/tend-e2e/hostenv-test"
	}
	bin, app := top+"/bin", top+"/app"
	t.Cleanup(func() { os.RemoveAll(top) })
	for _, dir := range []string{bin, app, bin + "/sub"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A directory in it holds no program that PATH finds.
	if err := os.Chown(bin+"/sub", 1, 1); err != nil {
		t.Fatal(err)
	}
	tool, link, second := app+"/tool", bin+"/tool", app+"/second"
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../app/second", link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tool, second); err != nil {
		t.Fatal(err)
	}
	check := func(what string, want bool) {
		t.Helper()
		if got := rootsAlone(bin); got != want {
			t.Errorf("%s: %t", what, got)
		}
	}
	check("links to root's program", true)
	os.Chown(tool, 1, 1)
	check("a link to a user's program", false)
	os.Chown(tool, 0, 0)
	os.Chmod(app, 0o775)
	check("a link to a program in a directory that a group can write", false)
	os.Chmod(app, 0o755)
	check("root's again", true)
	os.Remove(tool)
	check("a link to nothing, where only root can put something", true)
	os.Chown(app, 1, 1)
	check("a link to nothing, where a user can", false)
}

func TestPathOf(t *testing.T) {
	t.Setenv("PATH", "/x")
	for _, uid := range []int{0, os.Getuid()} {
		if got := PathOf(uid); got != "/x" {
			t.Errorf("PathOf(%d) = %q", uid, got)
		}
	}
}

func TestUsersPath(t *testing.T) {
	const system = "/usr/bin:/bin:/usr/sbin:/sbin"
	for _, c := range []struct {
		theirs []string
		want   string
	}{
		{slices.Concat(homebrewDirs, localDirs), "/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/local/sbin:" + system},
		{localDirs, "/usr/local/bin:/usr/local/sbin:" + system + ":/opt/homebrew/bin:/opt/homebrew/sbin"},
		{nil, system + ":/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/local/sbin"},
	} {
		if got := usersPath(func(dir string) bool { return slices.Contains(c.theirs, dir) }); got != c.want {
			t.Errorf("with %q: %q, want %q", c.theirs, got, c.want)
		}
	}
}

func TestTheirs(t *testing.T) {
	dir := t.TempDir()
	const other = 3999000001
	for _, c := range []struct {
		dir  string
		uid  int
		want bool
	}{
		{dir, os.Getuid(), true}, {dir, other, false}, {dir + "/missing", other, false}, {"/usr/missing/bin", other, true}, {"/usr", other, true},
	} {
		if got := theirs(c.dir, c.uid); got != c.want {
			t.Errorf("%s for %d: %t", c.dir, c.uid, got)
		}
	}
}

func TestDeveloperDir(t *testing.T) {
	for active, want := range map[string]string{"": "", t.TempDir(): commandLineTools, "/usr": ""} {
		if got := developerDir(active); got != want {
			t.Errorf("%q: %q, want %q", active, got, want)
		}
	}
}

func TestLookIn(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	for p, mode := range map[string]os.FileMode{first + "/plain": 0o644, second + "/plain": 0o755, first + "/tool": 0o755, second + "/tool": 0o755} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	path := "/nonexistent:" + first + ":" + second
	for name, want := range map[string]string{"tool": first + "/tool", "plain": second + "/plain"} {
		if got, err := lookIn(path, name); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", name, got, err, want)
		}
	}
	if _, err := lookIn(path, "none"); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("a program that is not there: %v", err)
	}
}
