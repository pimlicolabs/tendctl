package resources

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestUvDirs(t *testing.T) {
	python, tools, bin := uvDirs("", "/root")
	if python != "/opt/uv/python" || tools != "/opt/uv/tools" || bin != "/usr/local/bin" {
		t.Errorf("every user: %s %s %s", python, tools, bin)
	}
	python, tools, bin = uvDirs("dev", "/home/dev")
	if python != "/home/dev/.local/share/uv/python" || tools != "/home/dev/.local/share/uv/tools" || bin != "/home/dev/.local/bin" {
		t.Errorf("a user: %s %s %s", python, tools, bin)
	}
	if python, _, bin = uvDirs("dev", "/home/dev/"); python != "/home/dev/.local/share/uv/python" || bin != "/home/dev/.local/bin" {
		t.Errorf("an unclean home: %s %s", python, bin)
	}
}

func TestUvCmd(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	every := scope{Owner: account{Name: "root", Home: "/root"}, Prefix: "/usr/local", Bin: "/usr/local/bin"}
	got := uvCmd(c, every, "python", "install", "--no-cache", "3.12.4")
	if got.Name != "uv" || got.User != "root" ||
		!slices.Equal(got.Args, []string{"--no-progress", "--color", "never", "python", "install", "--no-cache", "3.12.4"}) ||
		!slices.Equal(got.Env, []string{"UV_PYTHON_INSTALL_DIR=/opt/uv/python", "UV_PYTHON_BIN_DIR=/usr/local/bin", "UV_TOOL_DIR=/opt/uv/tools", "UV_TOOL_BIN_DIR=/usr/local/bin"}) {
		t.Errorf("every user's uv = %+v", got)
	}
	dev := scope{User: "dev", Owner: account{Name: "dev", Home: "/home/dev"}, Prefix: "/home/dev/.local", Bin: "/home/dev/.local/bin"}
	got = uvCmd(c, dev, "tool", "list")
	if got.Name != "uv" || got.User != "dev" || got.Env != nil ||
		!slices.Equal(got.Args, []string{"--no-progress", "--color", "never", "tool", "list"}) {
		t.Errorf("a user's uv = %+v", got)
	}
	// pip_package's scope: the venv's owner, root included, with no
	// directories of its own.
	got = uvCmd(c, scope{User: "root", Owner: account{Name: "root", Home: "/root"}}, "pip", "list")
	if got.User != "root" || got.Env != nil {
		t.Errorf("a venv owner's uv = %+v", got)
	}
}

func TestParseUvVersion(t *testing.T) {
	for out, want := range map[string]string{
		"uv 0.14.0 (x86_64-unknown-linux-gnu)\n": "0.14.0",
		"uv 0.13.14\n":                           "0.13.14",
		"uv 0.8.0":                               "0.8.0",
		"uv 0.7.22 (Homebrew 2025-06-01)\n":      "0.7.22",
	} {
		if got, err := parseUvVersion(out); err != nil || got != want {
			t.Errorf("parseUvVersion(%q) = %q, %v; want %q", out, got, err, want)
		}
	}
	for _, out := range []string{"", "uv\n", "ruff 0.14.0\n", "error: unexpected argument\n"} {
		if _, err := parseUvVersion(out); err == nil {
			t.Errorf("parseUvVersion(%q): no error", out)
		}
	}
}

// TestUvVersion runs a fake uv for every user, so as root: as root only.
func TestUvVersion(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("uv for every user runs as root")
	}
	c := &resource.Ctx{Context: context.Background()}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	onPath(t, dir)

	// No uv yet: CommandMissing, and not kept.
	if _, err := uvVersion(c, everyUser); !resource.CommandMissing(err) {
		t.Fatalf("no uv: %v", err)
	}
	args := fakeTool(t, dir, "uv", "echo 'uv 0.14.0 (x86_64-unknown-linux-gnu)'; echo warning >&2\n")
	if v, err := uvVersion(c, everyUser); err != nil || v != "0.14.0" {
		t.Fatalf("uv installed meanwhile: %q, %v", v, err)
	}
	// A success is kept for the run.
	fakeTool(t, dir, "uv", "echo 'uv 0.15.0'\n")
	if v, err := uvVersion(c, everyUser); err != nil || v != "0.14.0" {
		t.Fatalf("second call: %q, %v", v, err)
	}
	if got := readLines(t, args); !slices.Equal(got, []string{"--version"}) {
		t.Fatalf("uv ran %q", got)
	}
	if v, err := uvVersion(&resource.Ctx{Context: context.Background()}, everyUser); err != nil || v != "0.15.0" {
		t.Fatalf("a new run: %q, %v", v, err)
	}
	// A failure is returned with uv's output, and not kept.
	fakeTool(t, dir, "uv", "echo 'uv: broken' >&2; exit 2\n")
	c = &resource.Ctx{Context: context.Background()}
	if _, err := uvVersion(c, everyUser); err == nil || resource.CommandMissing(err) {
		t.Fatalf("failing uv: %v", err)
	}
	fakeTool(t, dir, "uv", "echo 'uv 0.9.2'\n")
	if v, err := uvVersion(c, everyUser); err != nil || v != "0.9.2" {
		t.Fatalf("after a failure: %q, %v", v, err)
	}
}

func TestCheckUv(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	c.Keep(uvVersionKey("root"), func() (string, error) { return "0.7.22", nil })
	if err := checkUv(c, everyUser, "0.8", "uv_python"); err == nil || err.Error() != "uv 0.7.22 is too old: uv_python needs 0.8 or later" {
		t.Errorf("0.7.22: %v", err)
	}
	for _, v := range []string{"0.8.0", "0.12.7", "0.13.14", "0.14.0", "1.0.0"} {
		c := &resource.Ctx{Context: context.Background()}
		c.Keep(uvVersionKey("root"), func() (string, error) { return v, nil })
		if err := checkUv(c, everyUser, "0.8", "uv_python"); err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
}
