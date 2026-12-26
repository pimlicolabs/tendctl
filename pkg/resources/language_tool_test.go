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

func TestPythonTool(t *testing.T) {
	for python, want := range map[string]string{
		"python3":                         "python",
		"python3.12":                      "python@3.12",
		"/opt/homebrew/bin/python3.13":    "python@3.13",
		"/usr/bin/python3":                "python",
		"/opt/uv/python/x/bin/python3.14": "python@3.14",
	} {
		if got := pythonTool(python); got.Name != python || got.Formula != want {
			t.Errorf("pythonTool(%q) = %+v, want formula %s", python, got, want)
		}
	}
}
