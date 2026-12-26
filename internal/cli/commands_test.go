package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestTestCancelled: a Ctrl-C while the container starts is reported as one,
// which gives exit code 130, and leaves no container.
func TestTestCancelled(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = run ]; then exec sleep 60; fi\necho \"$1\" >> " + dir + "/ran\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancelCause(context.Background())
	time.AfterFunc(300*time.Millisecond, func() { cancel(cancelled{syscall.SIGINT}) })
	cmd := testCmd()
	cmd.SetArgs([]string{})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.ExecuteContext(ctx)
	if c, ok := errors.AsType[cancelled](err); !ok || c.signal != syscall.SIGINT {
		t.Errorf("err = %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "ran")); string(b) != "rm\n" {
		t.Errorf("docker then ran %q", b)
	}
}

// TestTestAgentBinary: Docker's containers can be of another platform than tend,
// as on a Mac.
func TestTestAgentBinary(t *testing.T) {
	dir := t.TempDir()
	for name, script := range map[string]string{
		"docker": `[ "$1" != exec ] || eval "exec env HOME=$DIR sh -c \"\${$#}\""`,
		"uname":  "echo Linux riscv64",
		"agent":  `echo '{"error":"this is the agent"}'`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DIR", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, _, err := runTend(t, "test"); err == nil || !strings.Contains(err.Error(), "--agent-binary linux/riscv64=") {
		t.Errorf("without a tend for the container: %v", err)
	}
	if _, _, err := runTend(t, "test", "--agent-binary", "linux/riscv64="+dir+"/agent"); err == nil || !strings.Contains(err.Error(), "this is the agent") {
		t.Errorf("with one: %v", err)
	}
}
