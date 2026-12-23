package agent

import (
	"context"
	"io"
	"os"
	"syscall"
	"testing"
)

func TestHostEnv(t *testing.T) {
	t.Setenv("PATH", "/x")
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("LANGUAGE", "de")
	old := syscall.Umask(0o027) // a hardened host's, through sudo
	t.Cleanup(func() { syscall.Umask(old) })
	hostEnv()
	if got := os.Getenv("PATH"); got != "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" {
		t.Errorf("PATH = %q", got)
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

func TestWhileOpen(t *testing.T) {
	in, controller := io.Pipe()
	ctx := whileOpen(context.Background(), in)
	// The password sudo left does not count.
	if _, err := io.WriteString(controller, "password\n"); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("ended with the input open")
	}
	controller.Close()
	<-ctx.Done()
	if got := context.Cause(ctx); got != ErrInputEnded {
		t.Fatalf("cause: %v", got)
	}
}
