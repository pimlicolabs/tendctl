package target

import (
	"bytes"
	"context"
	"os"
	"os/exec"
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
	if len(lines) != 3 || strings.TrimSpace(lines[0]) != ownPgid() || lines[1] != "jump host" || !strings.HasSuffix(lines[2], "host -- sh -c 'a  command'") {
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

// TestSSHDir: every client runs in Dir, where the relative paths in its options
// start: the one that opens the shared connection, those that use it, and the
// one that closes it. Without Dir that is the working directory.
func TestSSHDir(t *testing.T) {
	work := t.TempDir()
	infra := filepath.Join(work, "infra")
	if err := os.Mkdir(infra, 0o755); err != nil {
		t.Fatal(err)
	}
	for dir, name := range map[string]string{work: "work", infra: "infra"} {
		if err := os.WriteFile(filepath.Join(dir, "name"), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(work)
	for dir, name := range map[string]string{"": "work", "infra": "infra", infra: "infra"} {
		s := &SSH{Destination: "host", Dir: dir, controlDir: t.TempDir()}
		log := filepath.Join(t.TempDir(), "log")
		fakeClient(t, "ssh", `for last; do :; done
echo "$(cat name) $last" >> `+log+`
touch `+s.socket()+"\n")
		for _, command := range []string{"connect", "share"} {
			if err := s.Run(context.Background(), command, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Close(); err != nil { // ssh -O exit host
			t.Fatal(err)
		}
		out, err := os.ReadFile(log)
		if want := name + " sh -c 'connect'\n" + name + " sh -c 'share'\n" + name + " host\n"; err != nil || string(out) != want {
			t.Errorf("in %q: %v, got %q, want %q", dir, err, out, want)
		}
	}
}

// TestSSHKeepAlive: every client, the one that opens the shared connection
// included, gives up on a host that no longer answers. The person's own
// options come first.
func TestSSHKeepAlive(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip(err)
	}
	for _, tc := range []struct{ options, want []string }{
		{nil, []string{"serveraliveinterval 15", "serveralivecountmax 8"}},
		{[]string{"-o", "ServerAliveInterval=60"}, []string{"serveraliveinterval 60", "serveralivecountmax 8"}},
		{[]string{"-o", "ServerAliveInterval=0", "-oServerAliveCountMax=3"}, []string{"serveraliveinterval 0", "serveralivecountmax 3"}},
	} {
		s := &SSH{Destination: "host", Options: append([]string{"-F", "/dev/null"}, tc.options...), controlDir: t.TempDir()}
		args, err := s.args(s.Destination)
		if err != nil {
			t.Fatal(err)
		}
		// -G prints the options in effect.
		out, err := exec.Command("ssh", append([]string{"-G"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("ssh -G: %v: %s", err, out)
		}
		for _, want := range tc.want {
			if !strings.Contains(string(out), "\n"+want+"\n") {
				t.Errorf("with %q, not %q", tc.options, want)
			}
		}
	}
}

// TestQuote: every login shell gives sh the command as it was, also one that
// reads quotes and backslashes in its own way. (No command of tend has a "!",
// which csh expands everywhere.) Those that are not installed here are left out.
func TestQuote(t *testing.T) {
	const command = `printf '%s|' "a  b" 'it'"'"'s' '\' '\\' '\'"'" '\n' '$HOME' "\"" '*' '~' '#' '' 'x\'''`
	const want = `a  b|it's|\|\\|\'|\n|$HOME|"|*|~|#||x\|`
	for _, shell := range []string{"sh", "bash", "zsh", "dash", "ksh", "fish", "tcsh"} {
		if _, err := exec.LookPath(shell); err != nil {
			t.Logf("no %s here", shell)
			continue
		}
		out, err := exec.Command(shell, "-c", "sh -c "+quote(command)).CombinedOutput()
		if err != nil || string(out) != want {
			t.Errorf("%s: %v, got %q, want %q", shell, err, out, want)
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
