package agent

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"strings"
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

// TestReadInput: the input is the line with the run's mark, also after a
// password that sudo left, and a run stopped before that line changes nothing.
func TestReadInput(t *testing.T) {
	line := string(InputLine("m4rk", []byte(`{"graph":{}}`)))
	for _, tc := range []struct{ name, in, want string }{
		{"alone", line, `{"graph":{}}` + "\n"},
		{"after a password", "password\n" + line + "more\n", `{"graph":{}}` + "\n"},
		{"after a password that looks like it", `m4rk{"graph":1}` + "\n" + line, `{"graph":{}}` + "\n"},
		{"cut short", line[:len(line)-1], ""},
		{"none", "password\n", ""},
	} {
		got, err := readInput(bufio.NewReader(strings.NewReader(tc.in)), "m4rk")
		if string(got) != tc.want || (err == nil) != (tc.want != "") || err != nil && !errors.Is(err, ErrInputEnded) {
			t.Errorf("%s: %q, %v", tc.name, got, err)
		}
	}
}

func TestWhileOpen(t *testing.T) {
	in, controller := io.Pipe()
	ctx := whileOpen(context.Background(), in)
	// Nothing that still comes counts.
	if _, err := io.WriteString(controller, "more\n"); err != nil {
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
