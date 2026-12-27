package resources

import "testing"

func TestLanguageToolMissing(t *testing.T) {
	npm := languageTool{Name: "npm", Linux: linuxPackages("npm", "nodejs"), Formula: "node"}
	uv := languageTool{Name: "uv", Linux: anyLinuxPackage, Formula: "uv"}
	ruby := languageTool{Name: "ruby", Linux: anyLinuxPackage}
	const root = "root has no npm: tend runs nothing from Homebrew's directories as root, because a user can change what is in them. " +
		`Set user, such as user = host.user, and install npm for that user first, with brew_package "node" in depends_on`
	for _, tc := range []struct {
		tool languageTool
		goos string
		user string
		want string
	}{
		{npm, "linux", "root", `npm is not installed: install it first, with apt_package "npm" (Debian family) or dnf_package "nodejs" (RHEL family) in depends_on`},
		{uv, "linux", "dev", "uv is not installed: install it first, with an apt_package or dnf_package in depends_on"},
		{npm, "darwin", "dev", `npm is not installed: install it first, with brew_package "node" in depends_on`},
		{npm, "darwin", "root", root},
		{ruby, "darwin", "root", "there is no ruby in /usr/bin, where macOS has it"},
	} {
		if got := tc.tool.missingOn(tc.goos, tc.user).Error(); got != tc.want {
			t.Errorf("%s on %s for %s:\n%s\nwant\n%s", tc.tool.Name, tc.goos, tc.user, got, tc.want)
		}
	}
}

func TestPythonMissing(t *testing.T) {
	const (
		tools = " is not installed: install Apple's Command Line Tools first, which have it, with xcode-select --install"
		root  = ": tend runs nothing from Homebrew's directories as root, because a user can change what is in them. "
		other = " is not installed: install it first, with what provides it, such as a uv_python, in depends_on"
		named = ` is not installed: set python to a command that is, such as "python3.13" with brew_package "python@3.13" in depends_on, or to a full path`
	)
	for _, tc := range []struct{ goos, python, user, want string }{
		{"linux", "python3.12", "root", "python3.12 is not installed: install it first, with an apt_package or dnf_package in depends_on"},
		{"linux", "/usr/local/bin/python3.12", "dev", "/usr/local/bin/python3.12 is not installed: install it first, with an apt_package or dnf_package in depends_on"},
		{"darwin", "python3", "root", "python3" + tools},
		{"darwin", "python3", "dev", "python3" + tools},
		{"darwin", "/usr/bin/python3", "root", "/usr/bin/python3" + tools},
		{"darwin", "python3.12", "dev", `python3.12 is not installed: install it first, with brew_package "python@3.12" in depends_on`},
		{"darwin", "python3.12", "root", "root has no python3.12" + root + `Set user, such as user = host.user, and install python3.12 for that user first, with brew_package "python@3.12" in depends_on`},
		// Root runs none of Homebrew's, by a path either.
		{"darwin", "/opt/homebrew/bin/python3.12", "root", "root has no /opt/homebrew/bin/python3.12" + root + `Set python = "python3", which is Apple's, or the full path of another`},
		{"darwin", "/opt/homebrew/bin/python3.12", "dev", `/opt/homebrew/bin/python3.12 is not installed: install it first, with brew_package "python@3.12" in depends_on`},
		{"darwin", "/usr/local/bin/python3.12", "root", "/usr/local/bin/python3.12" + other},
		{"darwin", "/opt/homebrew/bin/python3", "dev", "/opt/homebrew/bin/python3" + other},
		// No formula has these names.
		{"darwin", "python", "dev", "python" + named},
		{"darwin", "python3.14t", "dev", "python3.14t" + named},
		{"darwin", "pypy3", "root", "root has no pypy3" + root + `Set python = "python3", which is Apple's, or the full path of another`},
	} {
		if got := pythonMissingOn(tc.goos, tc.python, tc.user).Error(); got != tc.want {
			t.Errorf("%s on %s for %s:\n%s\nwant\n%s", tc.python, tc.goos, tc.user, got, tc.want)
		}
	}
}

// pip_package has no user to set.
func TestUvMissing(t *testing.T) {
	for _, tc := range []struct{ goos, owner, want string }{
		{"linux", "root", "uv is not installed: install it first, with an apt_package or dnf_package in depends_on"},
		{"darwin", "dev", `uv is not installed: install it first, with brew_package "uv" in depends_on`},
		{"darwin", "root", "root has no uv: tend runs nothing from Homebrew's directories as root, because a user can change what is in them. " +
			`Set installer = "pip", or build the environment for a user, with user on its python_venv, and install uv for that user first, with brew_package "uv" in depends_on`},
	} {
		if got := uvMissing(tc.goos, tc.owner).Error(); got != tc.want {
			t.Errorf("on %s for %s:\n%s\nwant\n%s", tc.goos, tc.owner, got, tc.want)
		}
	}
}
