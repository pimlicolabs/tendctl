package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
