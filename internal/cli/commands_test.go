package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/provider"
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
		return "systemd_service \"" + name + "\" {\n  name = \"" + name + "\"\n  running = true\n" + more + "}\n"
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

// TestFmtDirectories: a directory that validate refuses is refused by fmt in the
// same words, before it writes a file. Only with a fleet file and no -c can the
// current directory be without a config.
func TestFmtDirectories(t *testing.T) {
	const ugly, pretty = "locals {\na=1\n}\n", "locals {\n  a = 1\n}\n"
	t.Chdir(t.TempDir())
	for name, text := range map[string]string{
		"config/main.hcl":     ugly,
		"web[1]/main.hcl":     ugly, // no pattern
		"empty/main.hcl":      "",
		"backup/main.hcl.bak": ugly,
		"infra/fleet.hcl":     ugly,
	} {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	is := func(name, want string) {
		t.Helper()
		if got, err := os.ReadFile(name); string(got) != want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}

	const noFiles = ": it has no *.hcl files: if it is meant to be empty, put an empty main.hcl in it"
	for dir, want := range map[string]string{
		"nosuch":          ": open nosuch: no such file or directory",
		"nosuch/":         ": open nosuch: no such file or directory",
		"config/main.hcl": ": open config/main.hcl: not a directory",
		"backup":          noFiles,
		".":               noFiles,
	} {
		want = "config directory " + dir + want
		if _, stderr, err := runTend(t, "validate", "-c", dir); err == nil || stderr != "Error: "+want+"\n\n" {
			t.Errorf("validate -c %s: %v: %s", dir, err, stderr)
		}
		for _, args := range [][]string{
			{"fmt", "-c", dir},
			{"fmt", "--check", "-c", dir},
			{"fmt", "-c", "config", "-c", dir},
			{"fmt", "-c", dir, "-f", "infra/fleet.hcl"},
		} {
			if out, _, err := runTend(t, args...); err == nil || err.Error() != want || out != "" {
				t.Errorf("%q: %v: %s", args, err, out)
			}
		}
	}
	for _, args := range [][]string{{"fmt"}, {"fmt", "--check"}} {
		if out, _, err := runTend(t, args...); err == nil || err.Error() != "config directory ."+noFiles || out != "" {
			t.Errorf("%q: %v: %s", args, err, out)
		}
	}
	is("config/main.hcl", ugly)
	is("infra/fleet.hcl", ugly)

	if out, _, err := runTend(t, "fmt", "--check", "-f", "infra/fleet.hcl"); err == nil || err.Error() != "these files are not formatted; run tend fmt" || out != "infra/fleet.hcl\n" {
		t.Errorf("a fleet file, checked: %v: %s", err, out)
	}
	if out, _, err := runTend(t, "fmt", "-f", "infra/fleet.hcl"); err != nil || out != "infra/fleet.hcl\n" {
		t.Errorf("a fleet file: %v: %s", err, out)
	}
	is("infra/fleet.hcl", pretty)
	if out, _, err := runTend(t, "fmt", "-c", "config", "-c", "web[1]", "-c", "empty"); err != nil || out != "config/main.hcl\nweb[1]/main.hcl\n" {
		t.Errorf("configs: %v: %s", err, out)
	}
	is("config/main.hcl", pretty)
	is("web[1]/main.hcl", pretty)
	if out, _, err := runTend(t, "fmt", "--check", "-c", "config", "-c", "empty"); err != nil || out != "" {
		t.Errorf("formatted: %v: %s", err, out)
	}
}

// TestValidateProviders: a config needs no flag for a provider whose source is a
// directory. --provider takes the place of what a config declares.
func TestValidateProviders(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("acme/tend-acme-schema.json", fmt.Sprintf(`{"protocol": %d, "name": "acme", "types": [{"name": "acme_thing", "attributes": [{"name": "name", "type": "string", "required": true}]}]}`, provider.Protocol))
	const thing = "acme_thing \"x\" { name = \"x\" }\n"
	write("local/main.hcl", "provider \"acme\" { source = \"../acme\" }\n"+thing)
	write("remote/main.hcl", "provider \"acme\" { source = \"github.com/acme/tend-acme\" }\n"+thing)
	write("fleet.hcl", "host \"a\" {\n  ssh = \"a\"\n  config = [\"./local\"]\n}\n")
	for _, args := range [][]string{
		{"-c", dir + "/local"},
		{"-c", dir + "/remote", "--provider", "acme=" + dir + "/acme"},
		{"-f", dir + "/fleet.hcl"},
	} {
		if _, stderr, err := runTend(t, append([]string{"validate"}, args...)...); err != nil {
			t.Errorf("%v: %v\n%s", args, err, stderr)
		}
	}
	if _, stderr, err := runTend(t, "validate", "-c", dir+"/remote"); err == nil || !strings.Contains(stderr, "provider acme: it has no version") {
		t.Errorf("got %v\n%s", err, stderr)
	}
}
