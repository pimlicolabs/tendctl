package hostenv

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestDeveloperTools: git in /usr/bin runs the xcrun of the tools that are
// selected. Those of a user are not run as root.
func TestDeveloperTools(t *testing.T) {
	theirs := t.TempDir()
	if err := os.MkdirAll(theirs+"/usr/bin", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(theirs+"/usr/bin/xcrun", []byte("#!/bin/sh\necho theirs\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	version := func(dir string) string {
		cmd := exec.Command("/usr/bin/git", "--version")
		cmd.Env = append(os.Environ(), "DEVELOPER_DIR="+dir)
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	if got := version(theirs); got != "theirs\n" {
		t.Fatalf("git ran something else: %q", got)
	}
	if got := version(developerDir(theirs)); !strings.HasPrefix(got, "git version") {
		t.Errorf("git: %q", got)
	}

	// Nor those that the person who starts tend has set.
	t.Setenv("DEVELOPER_DIR", theirs)
	t.Setenv("PATH", os.Getenv("PATH"))
	setTools()
	if got, ok := os.LookupEnv("DEVELOPER_DIR"); ok && got != commandLineTools {
		t.Errorf("DEVELOPER_DIR = %q", got)
	}

	ours = true
	t.Cleanup(func() { ours = false })
	os.Setenv("DEVELOPER_DIR", commandLineTools)
	if env := EnvOf(0); !slices.Contains(env, "DEVELOPER_DIR="+commandLineTools) {
		t.Errorf("a command as root: %q", env)
	}
	if env := EnvOf(3999000001); len(env) != 1 {
		t.Errorf("a command as a user: %q", env)
	}
}
