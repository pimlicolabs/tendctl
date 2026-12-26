package resources

import (
	"fmt"
	"runtime"
)

// languageTool is a program a language's packages are installed with, and
// what installs it.
type languageTool struct {
	Name string
	// Linux is how a config installs it on Linux.
	Linux string
	// Formula is the Homebrew formula that has it, "" for one that tend takes
	// from macOS alone.
	Formula string
}

// anyLinuxPackage is languageTool.Linux for a tool whose package differs
// between releases, or is named after it.
const anyLinuxPackage = "an apt_package or dnf_package"

// linuxPackages is languageTool.Linux for a tool whose package is deb on the
// Debian family and rpm on the RHEL family.
func linuxPackages(deb, rpm string) string {
	return fmt.Sprintf("apt_package %q (Debian family) or dnf_package %q (RHEL family)", deb, rpm)
}

// missing is the error for a tool that user, who would run it, does not
// have on this host.
func (t languageTool) missing(user string) error {
	return t.missingOn(runtime.GOOS, user)
}

// missingOn is missing on the system goos.
// On a Mac a tool is Homebrew's, whose directories belong to a user: root
// runs nothing from them (hostenv.PathOf), so installing it does not help
// root.
func (t languageTool) missingOn(goos, user string) error {
	install := t.Linux
	if goos == "darwin" {
		if t.Formula == "" {
			return fmt.Errorf("there is no %s in /usr/bin, where macOS has it", t.Name)
		}
		install = fmt.Sprintf("brew_package %q", t.Formula)
		if user == "root" {
			return t.notForRoot(fmt.Sprintf("Set user, such as user = host.user, and install %s for that user first, with %s in depends_on", t.Name, install))
		}
	}
	return fmt.Errorf("%s is not installed: install it first, with %s in depends_on", t.Name, install)
}

// notForRoot is the error for a tool of Homebrew's that root would run, with
// what to do instead.
func (t languageTool) notForRoot(instead string) error {
	return fmt.Errorf("root has no %s: tend runs nothing from Homebrew's directories as root, because a user can change what is in them. %s", t.Name, instead)
}
