package agent

import (
	"os"
	"testing"
)

func TestHostEnv(t *testing.T) {
	t.Setenv("PATH", "/x")
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("LANGUAGE", "de")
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
}
