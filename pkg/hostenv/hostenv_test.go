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
	if !rootsAlone("/usr/bin") {
		t.Error("/usr/bin is not root's alone")
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink("/usr/bin", link); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dir, link, filepath.Join(dir, "missing"), "/usr/bin/env", "/tmp"} {
		if rootsAlone(d) {
			t.Errorf("%s is root's alone", d)
		}
	}
}

func TestPathOf(t *testing.T) {
	t.Setenv("PATH", "/x")
	const other = 3999000001
	want := "/x"
	if runtime.GOOS == "darwin" {
		want = "/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/local/sbin:/usr/bin:/bin:/usr/sbin:/sbin"
	}
	for uid, want := range map[int]string{0: "/x", os.Getuid(): "/x", other: want} {
		if got := PathOf(uid); got != want {
			t.Errorf("PathOf(%d) = %q, want %q", uid, got, want)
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
