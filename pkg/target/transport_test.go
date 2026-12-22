package target

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeClient puts a shell script in the place of a client on PATH.
func fakeClient(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func ownPgid() string { return strconv.Itoa(syscall.Getpgrp()) }

// TestSSHConnecting: what opens the connection can use the terminal, so it is
// in tend's process group, but a Ctrl-C there does not reach it, nor the jump
// host's ssh, which carries the connection from then on.
func TestSSHConnecting(t *testing.T) {
	fakeClient(t, "ssh", `ps -o pgid= -p $$
sh -c 'kill -INT $$; echo jump host'
kill -INT $$; echo "$@"
`)
	s := &SSH{Destination: "host", controlDir: t.TempDir()}
	var out bytes.Buffer
	if err := s.Run(context.Background(), "a  command", nil, &out, &out); err != nil {
		t.Fatalf("%v: %s", err, &out)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || strings.TrimSpace(lines[0]) != ownPgid() || lines[1] != "jump host" || !strings.HasSuffix(lines[2], "host -- a  command") {
		t.Errorf("got %q in group %s", lines, ownPgid())
	}
}

// TestSSHConnectingCancelled: nothing the connecting ssh runs outlives a
// cancel, such as a jump host's ssh that asks for a password.
func TestSSHConnectingCancelled(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	fakeClient(t, "ssh", `sh -c 'sh -c "echo \$\$ > `+pidFile+`; exec sleep 60"; true'; true`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(500*time.Millisecond, cancel)
	start := time.Now()
	var out bytes.Buffer
	if err := (&SSH{Destination: "host", controlDir: t.TempDir()}).Run(ctx, "true", nil, &out, &out); err == nil {
		t.Error("no error")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %s", took)
	}
	b, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if pid == 0 {
		t.Fatal("it did not start")
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	for deadline := time.Now().Add(2 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the jump host's ssh is left")
		}
	}
}

// TestDockerGroups: only the first docker can ask on the terminal, and the
// terminal's Ctrl-C does not reach the ones after it.
func TestDockerGroups(t *testing.T) {
	fakeClient(t, "docker", "ps -o pgid= -p $$")
	d := &Docker{Container: "c"}
	for i, own := range []bool{true, false} {
		var out bytes.Buffer
		if err := d.Run(context.Background(), "true", nil, &out, &out); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(out.String()); (got == ownPgid()) != own {
			t.Errorf("run %d: in group %s, tend in %s", i+1, got, ownPgid())
		}
	}
}
