package resources

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// Where uv keeps every user's Pythons and tools, and links their commands.
const (
	uvPythonDir = "/opt/uv/python"
	uvToolDir   = "/opt/uv/tools"
	uvBinDir    = "/usr/local/bin"
)

// uvDirs gives where uv keeps Pythons and tools, and where it links their
// commands. Every user (user ""): /opt/uv/python, /opt/uv/tools,
// /usr/local/bin. A user: uv's defaults under home, which apply because
// a command run as a user gets no XDG_* or UV_* variable of the agent's.
func uvDirs(user string, home string) (python, tools, bin string) {
	if user == "" {
		return uvPythonDir, uvToolDir, uvBinDir
	}
	share := filepath.Join(home, ".local", "share", "uv")
	return filepath.Join(share, "python"), filepath.Join(share, "tools"), filepath.Join(home, ".local", "bin")
}

// uvCmd runs uv with args in sc: as sc.Owner, with --no-progress --color
// never before args, and for every user the directories of uvDirs in its
// environment. Without UV_PYTHON_BIN_DIR, uv would link every user's
// python3.X into root's ~/.local/bin. uv is found on the owner's PATH
// when the command starts; a missing uv gives an error that
// resource.CommandMissing recognises.
func uvCmd(c *resource.Ctx, sc scope, args ...string) resource.Command {
	var env []string
	if sc.User == "" {
		env = []string{
			"UV_PYTHON_INSTALL_DIR=" + uvPythonDir,
			"UV_PYTHON_BIN_DIR=" + uvBinDir,
			"UV_TOOL_DIR=" + uvToolDir,
			"UV_TOOL_BIN_DIR=" + uvBinDir,
		}
	}
	return sc.command("uv", append([]string{"--no-progress", "--color", "never"}, args...), env...)
}

// uvVersionKey is where the run keeps the version of the uv user runs.
func uvVersionKey(user string) string { return "uv --version as " + user }

// uvVersion is the version uv --version prints, such as "0.14.0", run as
// sc's owner: the uv they run can be another than root's, which root does not
// run. A success is kept for the run; an error is not, so a uv that an
// earlier resource of the apply installs is found. Its errors are Output's:
// resource.CommandMissing when uv is not on the owner's PATH.
func uvVersion(c *resource.Ctx, sc scope) (string, error) {
	return c.Keep(uvVersionKey(sc.Owner.Name), func() (string, error) {
		out, err := c.Output(sc.command("uv", []string{"--version"}))
		if err != nil {
			return "", err
		}
		v, err := parseUvVersion(out)
		return v, c.Misread("uv", err)
	})
}

// parseUvVersion reads "uv 0.14.0 (x86_64-unknown-linux-gnu)" or
// "uv 0.13.14": the second field.
func parseUvVersion(out string) (string, error) {
	f := strings.Fields(out)
	if len(f) < 2 || f[0] != "uv" {
		return "", fmt.Errorf("uv --version printed %q, not its version", out)
	}
	return f[1], nil
}

var uvTool = languageTool{Name: "uv", Linux: anyLinuxPackage, Formula: "uv"}

// checkUv checks that the uv sc's owner runs is min or later, the oldest uv
// typeName works with, and says what to do when there is none.
func checkUv(c *resource.Ctx, sc scope, min, typeName string) error {
	v, err := uvVersion(c, sc)
	if resource.CommandMissing(err) {
		return uvTool.missing(sc.Owner.Name)
	}
	if err != nil {
		return err
	}
	return requireVersion("uv", v, min, typeName)
}
