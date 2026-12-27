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
	if err := os.WriteFile(filepath.Join(dir, "main.hcl"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := testCmd()
	cmd.SetArgs([]string{"-c", dir})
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
	if err := os.WriteFile(filepath.Join(dir, "main.hcl"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DIR", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, _, err := runTend(t, "test", "-c", dir); err == nil || !strings.Contains(err.Error(), "--agent-binary linux/riscv64=") {
		t.Errorf("without a tend for the container: %v", err)
	}
	if _, _, err := runTend(t, "test", "-c", dir, "--agent-binary", "linux/riscv64="+dir+"/agent"); err == nil || !strings.Contains(err.Error(), "this is the agent") {
		t.Errorf("with one: %v", err)
	}
}

// TestTestNeedsSystemd: tend test starts no container for a config with resources
// that need systemd there.
func TestTestNeedsSystemd(t *testing.T) {
	const says = ": a container of tend test does not run systemd\n" +
		"Check this config on a real host: tend apply, then tend plan --detailed-exitcode"
	service := func(name, more string) string {
		return "systemd_service \"" + name + "\" {\n  name = \"" + name + "\"\n" + more + "}\n"
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\necho \"$1\" >> "+dir+"/ran\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ config, needs string }{
		"one":             {service("a", ""), "systemd_service.a"},
		"four":            {service("a", "") + "hostname \"b\" { name = \"b\" }\nfirewall \"c\" {}\nsnap_package \"d\" { name = \"jq\" }\n", "systemd_service.a, hostname.b, firewall.c and 1 more"},
		"a value to come": {service("a", "  user = host.user\n"), "systemd_service.a"},
		"disabled":        {service("a", "  when = false\n"), ""},
		"by the facts":    {service("a", "  when = host.os.family == \"rhel\"\n"), ""},
		"none":            {"timezone \"utc\" { zone = \"Etc/UTC\" }\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			ran := filepath.Join(dir, "ran")
			os.Remove(ran)
			config := t.TempDir()
			if err := os.WriteFile(filepath.Join(config, "main.hcl"), []byte(c.config), 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, err := runTend(t, "test", "-c", config)
			started, _ := os.ReadFile(ran)
			if c.needs != "" {
				if want := "tend test cannot apply " + c.needs + says; err == nil || err.Error() != want || len(started) > 0 {
					t.Fatalf("err = %v, docker ran %q; want %s", err, started, want)
				}
			} else if err == nil || !strings.HasPrefix(err.Error(), "start container: ") || string(started) != "run\n" {
				t.Fatalf("err = %v, docker ran %q", err, started)
			}
		})
	}
}
