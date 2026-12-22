package resources

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

const (
	// flatpakSystemDir is the system's flatpak installation.
	flatpakSystemDir = "/var/lib/flatpak"
	// flatpakUserDir is a user's flatpak installation, in their home.
	flatpakUserDir = ".local/share/flatpak"
)

// remoteName is ostree's rule for remote names: flatpak refuses "bad name"
// and "a/b", and takes "-x" for an option.
var remoteName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// checkRemoteName checks a remote name; attr starts the error.
func checkRemoteName(attr, name string) error {
	if !remoteName.MatchString(name) {
		return fmt.Errorf(`%s %q must be a remote name: letters, digits and "._-", such as "flathub"`, attr, name)
	}
	return nil
}

// errFlatpakMissing is Create's and Update's error while flatpak is not
// installed.
var errFlatpakMissing = fmt.Errorf("%s is not installed: install it first, with an apt_package or dnf_package in depends_on", "flatpak")

// flatpakNeeded is Delete's error while flatpak is not installed and what
// the resource made remains.
func flatpakNeeded(typeName, id string) error {
	return fmt.Errorf(`%s is needed to remove %s %q: remove it before %s (depends_on), or set lifecycle { on_remove = "forget" }`, "flatpak", typeName, id, "flatpak")
}

// flatpakID is the ID of a remote or ref in user's installation, or the
// system's when user is empty.
func flatpakID(x, user string) string {
	if user != "" {
		return x + " (user " + user + ")"
	}
	return x
}

// flatpakArch is flatpak's name for a Go architecture.
func flatpakArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "386":
		return "i386"
	}
	return goarch
}

// installation is a flatpak installation: the system's, or a user's in
// their home. A user's files are reached through their home's os.Root, so
// a link the user plants cannot lead tend's root writes out of the home.
type installation struct {
	// user is empty for the system's installation.
	user string
	acct account
	// root is the user's home; nil for the system's installation.
	root *os.Root
}

// flatpakInstallation opens user's installation, or the system's when user
// is empty; the caller closes it. ok is false when the user does not exist
// or their home is not a directory: what would be in it is absent.
func flatpakInstallation(c *resource.Ctx, user string) (in *installation, ok bool, err error) {
	if user == "" {
		return &installation{}, true, nil
	}
	a, ok, err := lookupAccount(c, user)
	if err != nil || !ok {
		return nil, false, err
	}
	r, ok, err := openHome(a)
	if err != nil || !ok {
		return nil, false, err
	}
	return &installation{user: user, acct: a, root: r}, true, nil
}

// needInstallation is flatpakInstallation for Create and Update: a missing
// user or home is an error.
func needInstallation(c *resource.Ctx, user string) (*installation, error) {
	if user == "" {
		return &installation{}, nil
	}
	a, ok, err := lookupAccount(c, user)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("user %s does not exist", user)
	}
	r, ok, err := openHome(a)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("home directory %s of %s does not exist: create it first, with a directory resource in depends_on", a.Home, user)
	}
	return &installation{user: user, acct: a, root: r}, nil
}

func (in *installation) Close() {
	if in.root != nil {
		in.root.Close()
	}
}

// whose names the installation in messages: "the system's" or "alice's".
func (in *installation) whose() string {
	if in.user == "" {
		return "the system's"
	}
	return in.user + "'s"
}

// path is the absolute path of name, relative to the installation.
func (in *installation) path(name string) string {
	if in.root == nil {
		return filepath.Join(flatpakSystemDir, name)
	}
	return filepath.Join(in.root.Name(), flatpakUserDir, name)
}

// rel is name, relative to the installation, relative to the user's home.
func (in *installation) rel(name string) string {
	return flatpakUserDir + "/" + name
}

// command runs flatpak in the installation: as root with --system, or as
// the user with --user, its location fixed by XDG_DATA_HOME.
func (in *installation) command(args ...string) resource.Command {
	if in.user == "" {
		return resource.Command{Name: "flatpak", Args: append([]string{"--system"}, args...)}
	}
	return resource.Command{
		Name: "flatpak",
		Args: append([]string{"--user"}, args...),
		User: asUser(in.acct.Name),
		Env:  []string{"XDG_DATA_HOME=" + filepath.Join(in.root.Name(), ".local/share")},
	}
}

// run runs flatpak in the installation and returns its combined output.
func (in *installation) run(c *resource.Ctx, args ...string) (string, error) {
	return c.Run(in.command(args...))
}

// mustRun is run for Create, Update and Delete: flatpak missing is
// errFlatpakMissing.
func (in *installation) mustRun(c *resource.Ctx, args ...string) (string, error) {
	out, err := in.run(c, args...)
	if resource.CommandMissing(err) {
		return out, errFlatpakMissing
	}
	return out, err
}

// lstat is Lstat of name, relative to the installation; nil when nothing
// is there, also when a directory on the way is missing. In a user's home
// a link on the way that leads out of it is an error.
func (in *installation) lstat(name string) (fs.FileInfo, error) {
	var fi fs.FileInfo
	var err error
	if in.root == nil {
		fi, err = os.Lstat(in.path(name))
	} else {
		fi, err = in.root.Lstat(in.rel(name))
	}
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return nil, nil
	case in.root != nil && escapes(err):
		return nil, leadsOutside(in.root, in.path(name))
	}
	return fi, err
}

// hasRepo reports whether the installation's repository exists. flatpak
// creates it on its first command, which a plan must not do, so this
// comes before any.
func (in *installation) hasRepo() (bool, error) {
	fi, err := in.lstat("repo/config")
	return fi != nil, err
}

// readFile reads the regular file name, relative to the installation.
// exists is false when nothing is there; a link or anything else that is
// not a regular file is an error.
func (in *installation) readFile(name string) (content []byte, exists bool, err error) {
	fi, err := in.lstat(name)
	if err != nil || fi == nil {
		return nil, false, err
	}
	if !fi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file", in.path(name))
	}
	if in.root == nil {
		return readText(in.path(name))
	}
	return readFileIn(in.root, in.rel(name))
}

// writeFile replaces the file name, relative to the installation, with
// content, atomically, keeping an existing file's owner, mode and label;
// a new one is the installation owner's, 0644. Unchanged bytes are not
// written.
func (in *installation) writeFile(name string, content []byte) error {
	edit := func([]byte) ([]byte, error) { return content, nil }
	if in.root == nil {
		_, err := editFile(in.path(name), &idMeta{UID: 0, GID: 0, Mode: 0o644}, "", edit)
		return err
	}
	_, err := editFileIn(in.root, in.rel(name), &idMeta{UID: in.acct.UID, GID: in.acct.GID, Mode: 0o644}, edit)
	return err
}

// removeFile removes the file name, relative to the installation; one
// already gone is fine.
func (in *installation) removeFile(name string) error {
	var err error
	if in.root == nil {
		err = os.Remove(in.path(name))
	} else {
		err = in.root.Remove(in.rel(name))
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// remoteLine is a line of flatpak remote-list --columns=name,url,options.
type remoteLine struct {
	URL     string
	Options []string
}

// parseRemoteList reads flatpak remote-list --columns=name:f,url:f,options:f
// output, by name: tab-separated, the options comma-separated, trailing
// empty columns left out. Lines that are not the table's, such as a
// warning on stderr, are skipped.
func parseRemoteList(out string) map[string]remoteLine {
	remotes := map[string]remoteLine{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 2 || len(f) > 3 || f[0] == "" || f[0] == "Name" && f[1] == "URL" {
			continue
		}
		r := remoteLine{URL: f[1], Options: []string{}}
		if len(f) == 3 && f[2] != "" {
			r.Options = strings.Split(f[2], ",")
		}
		remotes[f[0]] = r
	}
	return remotes
}

// enabledRemotes reads flatpak remote-list --columns=name:f output: one
// name a line.
func enabledRemotes(out string) []string {
	var names []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); remoteName.MatchString(line) {
			names = append(names, line)
		}
	}
	return names
}

// remoteInConfig reports whether an ostree repository config holds the
// section of remote name.
func remoteInConfig(config []byte, name string) bool {
	want := `[remote "` + name + `"]`
	for _, line := range strings.Split(string(config), "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

// withoutRemoteKey returns an ostree repository config without the lines
// that set key in the section of remote name, and whether it had any.
func withoutRemoteKey(config []byte, name, key string) ([]byte, bool) {
	section := `[remote "` + name + `"]`
	lines := strings.SplitAfter(string(config), "\n")
	in, found := false, false
	out := lines[:0]
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			in = t == section
		} else if k, _, ok := strings.Cut(t, "="); in && ok && strings.TrimSpace(k) == key {
			found = true
			continue
		}
		out = append(out, line)
	}
	return []byte(strings.Join(out, "")), found
}

// flatpakRef is an installed ref, as flatpak list
// --columns=application:f,arch:f,branch:f,origin:f,options:f prints it.
type flatpakRef struct {
	App, Arch, Branch, Origin string
	Runtime                   bool
}

// String is the full ref, kind/name/arch/branch.
func (r flatpakRef) String() string {
	kind := "app"
	if r.Runtime {
		kind = "runtime"
	}
	return kind + "/" + r.App + "/" + r.Arch + "/" + r.Branch
}

// parseInstalled reads flatpak list
// --columns=application:f,arch:f,branch:f,origin:f,options:f output:
// tab-separated, trailing empty columns left out, the options
// comma-separated, "runtime" among them for a runtime. A header line,
// which flatpak prints on a terminal, and lines that are not the table's
// are skipped.
func parseInstalled(out string) []flatpakRef {
	var refs []flatpakRef
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 4 || len(f) > 5 || f[0] == "Application ID" || f[0] == "" {
			continue
		}
		r := flatpakRef{App: f[0], Arch: f[1], Branch: f[2], Origin: f[3]}
		if len(f) == 5 {
			for _, o := range strings.Split(f[4], ",") {
				if o == "runtime" {
					r.Runtime = true
				}
			}
		}
		refs = append(refs, r)
	}
	return refs
}

// parsePins reads flatpak pin output: one pattern a line, indented. Lines
// with spaces, such as a warning, are no pattern.
func parsePins(out string) []string {
	var pins []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.ContainsAny(line, " \t") {
			pins = append(pins, line)
		}
	}
	return pins
}

// neededFor is what flatpak's refusal to uninstall a runtime names as
// needing it ("Can't remove <ref>, it is needed for: <apps>"), and whether
// out is that refusal.
func neededFor(out string) (string, bool) {
	const needed = "it is needed for: "
	i := strings.Index(out, needed)
	if i < 0 {
		return "", false
	}
	apps, _, _ := strings.Cut(out[i+len(needed):], "\n")
	return strings.TrimSpace(apps), true
}

// infoRuntime reads flatpak info --show-runtime output: the runtime,
// name/arch/branch, on a line of its own.
func infoRuntime(out string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if f := strings.Split(line, "/"); len(f) == 3 && !strings.ContainsAny(line, " \t") && f[0] != "" && f[1] != "" && f[2] != "" {
			return line, true
		}
	}
	return "", false
}

// infoExtensions reads flatpak info --show-extensions output: the refs on
// its "Extension: <ref>" lines, the installed extensions of the ref.
func infoExtensions(out string) []string {
	var refs []string
	for _, line := range strings.Split(out, "\n") {
		ref, ok := strings.CutPrefix(strings.TrimSpace(line), "Extension: ")
		if f := strings.Split(ref, "/"); ok && len(f) == 4 && !strings.ContainsAny(ref, " \t") {
			refs = append(refs, ref)
		}
	}
	return refs
}

// noPin reports whether out is flatpak pin --remove's refusal of a
// pattern that is not pinned.
func noPin(out string) bool {
	return strings.Contains(out, "No current pinned pattern")
}

// joinBytes concatenates keys' binary packets: what flatpak imports.
func joinBytes(keys []pgpKey) []byte {
	var b bytes.Buffer
	for _, k := range keys {
		b.Write(k.Packets)
	}
	return b.Bytes()
}
