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

// TestInstall serves releases from disk. Only the versioned directory has
// the agent, even though the CLI came from latest.
func TestInstall(t *testing.T) {
	script, err := os.ReadFile("../../site/docs/public/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	const fake = `
uname() { case $1 in -s) echo "$SYSTEM" ;; -m) echo "$CPU" ;; esac; }
sysctl() { echo "$TRANSLATED"; }
curl() {
    while [ "$1" != -o ]; do shift; done
    cp "${3#https://github.com/pimlicolabs/tendctl/releases/}" "$2"
}
`
	for _, tc := range []struct {
		system, cpu, translated, cli, agent string
	}{
		{"Linux", "x86_64", "0", "linux-amd64", "darwin/arm64"},
		{"Linux", "aarch64", "0", "linux-arm64", "darwin/amd64"},
		{"Darwin", "arm64", "0", "darwin-arm64", "linux/amd64"},
		{"Darwin", "x86_64", "0", "darwin-amd64", "linux/arm64"},
		{"Darwin", "x86_64", "1", "darwin-arm64", "linux/arm64"},
	} {
		t.Run(tc.system+"-"+tc.cpu+"-"+tc.cli, func(t *testing.T) {
			dir := t.TempDir()
			home := filepath.Join(dir, "a home")
			bin := filepath.Join(home, ".local/bin")
			run := func(wantError string, args ...string) {
				t.Helper()
				cmd := exec.Command("sh", append([]string{"-s", "--"}, args...)...)
				cmd.Dir = dir
				cmd.Env = []string{
					"HOME=" + home, "PATH=" + bin + ":" + os.Getenv("PATH"),
					"SYSTEM=" + tc.system, "CPU=" + tc.cpu, "TRANSLATED=" + tc.translated,
				}
				cmd.Stdin = strings.NewReader(fake + string(script))
				out, err := cmd.CombinedOutput()
				if (err != nil) != (wantError != "") || !strings.Contains(string(out), wantError) {
					t.Fatalf("install %v: %v\n%s", args, err, out)
				}
			}
			release := func(path, data string) {
				writeFiles(t, dir, map[string]string{
					path:             data,
					path + ".sha256": fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(data)), filepath.Base(path)),
				})
			}
			const cli = "#!/bin/sh\necho 'tend version v1.2.3'\n"
			latest := "latest/download/tend-" + tc.cli
			agent := "tend-" + strings.ReplaceAll(tc.agent, "/", "-")
			release(latest, cli)
			release("download/v1.2.3/"+agent, tc.agent)
			run("")
			run("", "--agent", tc.agent)
			writeFiles(t, dir, map[string]string{latest: "corrupt"})
			run("SHA-256 check failed")
			writeFiles(t, dir, map[string]string{latest + ".sha256": ""})
			run("SHA-256 check failed")
			for file, want := range map[string]string{
				filepath.Join(bin, "tend"): cli,
				filepath.Join(dir, agent):  tc.agent,
			} {
				if got, err := os.ReadFile(file); err != nil || string(got) != want {
					t.Errorf("%s: got %q, %v, want %q", file, got, err, want)
				}
			}
		})
	}
}
