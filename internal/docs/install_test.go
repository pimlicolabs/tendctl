package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestInstall serves a release from disk. The versioned directory is the only
// place to get the arm64 agent, even though the CLI came from latest.
func TestInstall(t *testing.T) {
	script, err := os.ReadFile("../../site/docs/public/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	const cli = "#!/bin/sh\necho 'tend version v1.2.3'\n"
	const agent = "linux arm64"
	sums := fmt.Sprintf("%x  tend-linux-amd64\n%x  tend-linux-arm64\n", sha256.Sum256([]byte(cli)), sha256.Sum256([]byte(agent)))
	writeFiles(t, dir, map[string]string{
		"latest/download/tend-linux-amd64": cli,
		"latest/download/SHA256SUMS":       sums,
		"download/v1.2.3/tend-linux-arm64": agent,
		"download/v1.2.3/SHA256SUMS":       sums,
	})
	const fake = `
uname() { case $1 in -s) echo Linux ;; -m) echo x86_64 ;; esac; }
curl() {
    while [ "$1" != -o ]; do shift; done
    cp "${3#https://github.com/pimlicolabs/tendctl/releases/}" "$2"
}
`
	home := filepath.Join(dir, "a home")
	bin := filepath.Join(home, ".local/bin")
	run := func(wantError string, args ...string) {
		t.Helper()
		cmd := exec.Command("sh", append([]string{"-s", "--"}, args...)...)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":" + os.Getenv("PATH")}
		cmd.Stdin = strings.NewReader(fake + string(script))
		out, err := cmd.CombinedOutput()
		if (err != nil) != (wantError != "") || !strings.Contains(string(out), wantError) {
			t.Fatalf("install %v: %v\n%s", args, err, out)
		}
	}
	run("")
	run("", "--agent", "linux/arm64")
	writeFiles(t, dir, map[string]string{"latest/download/tend-linux-amd64": "corrupt"})
	run("SHA-256 check failed")
	writeFiles(t, dir, map[string]string{"latest/download/SHA256SUMS": ""})
	run("SHA-256 check failed")
	for file, want := range map[string]string{
		filepath.Join(bin, "tend"):             cli,
		filepath.Join(dir, "tend-linux-arm64"): agent,
	} {
		if got, err := os.ReadFile(file); err != nil || string(got) != want {
			t.Errorf("%s: got %q, %v, want %q", file, got, err, want)
		}
	}
}
