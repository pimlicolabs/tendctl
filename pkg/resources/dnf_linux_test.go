package resources

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestProcessName(t *testing.T) {
	comm, err := os.ReadFile("/proc/self/comm")
	if err != nil {
		t.Fatal(err)
	}
	for pid, want := range map[int]string{
		os.Getpid(): fmt.Sprintf("%s (pid %d)", strings.TrimSpace(string(comm)), os.Getpid()),
		0:           "another process",
		1 << 30:     "another process", // there is none
	} {
		if got := processName(pid); got != want {
			t.Errorf("processName(%d) = %q, want %q", pid, got, want)
		}
	}
}
