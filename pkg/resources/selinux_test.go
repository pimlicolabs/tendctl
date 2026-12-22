package resources

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// selinuxFSAt points selinuxFS at dir for one test.
func selinuxFSAt(t *testing.T, dir string) {
	old := selinuxFS
	selinuxFS = dir
	t.Cleanup(func() { selinuxFS = old })
}

func TestParseSELinuxType(t *testing.T) {
	for _, tc := range []struct{ name, content, want string }{
		{"targeted", "SELINUX=enforcing\nSELINUXTYPE=targeted\n", "targeted"},
		{"case and blanks", "  selinuxtype=mls  \n", "mls"},
		{"tabs and CRLF", "\tSELINUXTYPE=minimum\t\r\n", "minimum"},
		{"the last wins", "SELINUXTYPE=targeted\nSELINUXTYPE=mls\n", "mls"},
		{"a comment", "# SELINUXTYPE=mls\nSELINUXTYPE=default\n", "default"},
		{"no line", "SELINUX=enforcing\n", "targeted"},
		{"an empty value", "SELINUXTYPE=\n", "targeted"},
		{"an empty file", "", "targeted"},
		{"another key", "SELINUXTYPES=mls\n", "targeted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseSELinuxType(tc.content); got != tc.want {
				t.Errorf("parseSELinuxType(%q) = %q, want %q", tc.content, got, tc.want)
			}
		})
	}
}

func TestSELinuxEnabled(t *testing.T) {
	dir := t.TempDir()
	selinuxFSAt(t, dir)
	want := `SELinux is disabled on this host: selinux_x needs it enabled; guard it with when = host.selinux != "disabled"`
	if err := selinuxEnabled("selinux_x"); err == nil || err.Error() != want {
		t.Fatalf("without enforce: %v", err)
	}
	for _, mode := range []string{"1", "0"} { // enforcing, permissive
		if err := os.WriteFile(filepath.Join(dir, "enforce"), []byte(mode), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := selinuxEnabled("selinux_x"); err != nil {
			t.Fatalf("enforce %s: %v", mode, err)
		}
	}
	selinuxFSAt(t, filepath.Join(dir, "missing"))
	if err := selinuxEnabled("selinux_x"); err == nil || err.Error() != want {
		t.Fatalf("without selinuxfs: %v", err)
	}
}

func TestSemanageMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	c := &resource.Ctx{Context: context.Background()}
	_, err := semanage(c, "boolean", "-l")
	if !errors.Is(err, errSemanageMissing) {
		t.Fatalf("err = %v", err)
	}
	if want := "policycoreutils-python-utils is not installed: install it first, with an apt_package or dnf_package in depends_on"; err.Error() != want {
		t.Fatalf("message %q", err)
	}
}

func TestSemanage(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	dir := t.TempDir()
	onPath(t, dir)
	args := fakeTool(t, dir, "semanage", `case "$1" in
boolean) echo "httpd_can_network_connect      (off  ,  off)  Allow httpd to can network connect" ;;
*) echo "ValueError: Port tcp/8080 already defined" >&2; exit 1 ;;
esac
`)
	out, err := semanage(c, "boolean", "--list", "--noheading")
	if err != nil || !strings.HasPrefix(out, "httpd_can_network_connect ") {
		t.Fatalf("out %q, err %v", out, err)
	}
	out, err = semanage(c, "port", "-a", "-t", "http_port_t", "-p", "tcp", "8080")
	if err == nil || errors.Is(err, errSemanageMissing) || !strings.Contains(err.Error(), "already defined") || !strings.Contains(out, "already defined") {
		t.Fatalf("a failure: out %q, err %v", out, err)
	}
	if got := readLines(t, args); len(got) != 2 || got[1] != "port -a -t http_port_t -p tcp 8080" {
		t.Fatalf("semanage ran with %q", got)
	}
}

func TestContextType(t *testing.T) {
	for _, tc := range []struct{ context, want string }{
		{"system_u:object_r:neutron_port_t:s0\x00", "neutron_port_t"},
		{"system_u:object_r:container_file_t:s0", "container_file_t"},
		{"system_u:object_r:httpd_sys_content_t:s0-s0:c0.c1023\x00", "httpd_sys_content_t"},
	} {
		if got, err := contextType(tc.context); err != nil || got != tc.want {
			t.Errorf("contextType(%q) = %q, %v; want %q", tc.context, got, err, tc.want)
		}
	}
	for _, context := range []string{"x:y", "", "\x00", "a:b:c", "a:b::s0"} {
		if got, err := contextType(context); err == nil {
			t.Errorf("contextType(%q) = %q, want an error", context, got)
		}
	}
}

func TestSELinuxCanonicalType(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}

	t.Run("the kernel's answer", func(t *testing.T) {
		// A FIFO opened read-write answers with what was written to it, as
		// the kernel answers with the canonical context: a type the
		// policy names as itself.
		dir := t.TempDir()
		selinuxFSAt(t, dir)
		if err := syscall.Mkfifo(filepath.Join(dir, "context"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := selinuxCanonicalType(c, "http_port_t"); err != nil || got != "http_port_t" {
			t.Fatalf("got %q, %v", got, err)
		}
	})

	t.Run("without selinuxfs", func(t *testing.T) {
		selinuxFSAt(t, filepath.Join(t.TempDir(), "missing"))
		_, err := selinuxCanonicalType(c, "http_port_t")
		if err == nil || !strings.HasPrefix(err.Error(), "canonicalize type http_port_t: ") || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestLabelNew(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	dir := t.TempDir()
	onPath(t, dir)
	stdin := filepath.Join(dir, "stdin")
	args := fakeTool(t, dir, "restorecon", "cat > "+stdin+"\n")
	selinuxDir := t.TempDir()
	selinuxFSAt(t, selinuxDir)

	// SELinux disabled: nothing runs.
	if err := labelNew(c, "/usr/local/bin/bat"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(args); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restorecon ran without SELinux: %v", err)
	}

	// Enabled, enforcing or permissive: one run, the paths NUL-separated,
	// any byte in a name passing; restorecon expands globs, so their
	// characters are escaped.
	paths := []string{"/usr/local/bin/bat", "/home/dev/.local/bin/a b\nc", "/usr/local/bin/-rf", "/usr/local/bin/[*?{a,b}"}
	for i, mode := range []string{"1", "0"} {
		if err := os.WriteFile(filepath.Join(selinuxDir, "enforce"), []byte(mode), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := labelNew(c, paths...); err != nil {
			t.Fatalf("enforce %s: %v", mode, err)
		}
		if got := readLines(t, args); len(got) != i+1 || got[i] != "-i -0 -f -" {
			t.Fatalf("enforce %s: restorecon ran with %q", mode, got)
		}
		got, err := os.ReadFile(stdin)
		if want := "/usr/local/bin/bat\x00/home/dev/.local/bin/a b\nc\x00/usr/local/bin/-rf\x00/usr/local/bin/\\[\\*\\?\\{a,b\\}\x00"; err != nil || string(got) != want {
			t.Fatalf("enforce %s: stdin %q, %v; want %q", mode, got, err, want)
		}
	}

	// No paths: nothing runs.
	if err := labelNew(c); err != nil || len(readLines(t, args)) != 2 {
		t.Fatalf("no paths: %v, runs %q", err, readLines(t, args))
	}

	// labelTree: the same, recursive.
	if err := labelTree(c, "/usr/local/share/gems", "/usr/local/lib64/gems/ruby"); err != nil {
		t.Fatal(err)
	}
	if got := readLines(t, args); len(got) != 3 || got[2] != "-R -i -0 -f -" {
		t.Fatalf("labelTree: restorecon ran with %q", got)
	}
	if got, err := os.ReadFile(stdin); err != nil || string(got) != "/usr/local/share/gems\x00/usr/local/lib64/gems/ruby\x00" {
		t.Fatalf("labelTree: stdin %q, %v", got, err)
	}

	// restorecon's failure is returned with its output.
	fakeTool(t, dir, "restorecon", "echo 'restorecon: Could not set context' >&2\nexit 255\n")
	if err := labelNew(c, "/x"); err == nil || !strings.Contains(err.Error(), "Could not set context") {
		t.Fatalf("a failure: %v", err)
	}
	// restorecon missing, SELinux enabled: the start error.
	t.Setenv("PATH", t.TempDir())
	if err := labelNew(c, "/x"); !resource.CommandMissing(err) {
		t.Fatalf("restorecon missing: %v", err)
	}
}
