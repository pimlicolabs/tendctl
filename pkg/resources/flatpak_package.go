package resources

import (
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// FlatpakPackageSpec is a flatpak application or runtime.
type FlatpakPackageSpec struct {
	Name   string `hcl:"name" json:"name" doc:"Application or runtime ID, such as \"org.videolan.VLC\" or \"org.freedesktop.Platform\"."`
	Remote string `hcl:"remote" json:"remote" doc:"Remote to install from, in the same installation: refer to a flatpak_remote, as flatpak_remote.flathub.name, so it is added first and removed last. Changing it reinstalls it from the new remote, with the runtime and extensions flatpak installed along with it from the old one."`
	Branch string `hcl:"branch,optional" json:"branch" doc:"Branch: \"stable\" (default) for applications, the version for runtimes, such as \"24.08\"."`
	User   string `hcl:"user,optional" json:"user,omitempty" doc:"Install it for this user: in their flatpak installation, ~/.local/share/flatpak (flatpak --user), from one of their remotes. Their home directory must exist. Omit it to install it for every user: in the system's installation, /var/lib/flatpak."`
}

// flatpakBranch is a branch as ostree takes it in a ref.
var flatpakBranch = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func (s *FlatpakPackageSpec) Normalize() error {
	if err := checkFlatpakName(s.Name); err != nil {
		return err
	}
	if err := checkRemoteName("remote", s.Remote); err != nil {
		return err
	}
	if s.Branch == "" {
		s.Branch = "stable"
	}
	if !flatpakBranch.MatchString(s.Branch) {
		return fmt.Errorf(`branch %q must be a branch: letters, digits and "._-", not starting with "." or "-", such as "stable" or "24.08"`, s.Branch)
	}
	if s.User != "" {
		return checkAccountName("user", s.User)
	}
	return nil
}

// checkFlatpakName checks an application or runtime ID against flatpak's
// rule: at most 255 bytes, three or more dot-separated parts of letters,
// digits and "_", none starting with a digit, "-" only in the last.
func checkFlatpakName(name string) error {
	if strings.Contains(name, "://") || strings.HasSuffix(name, ".flatpakref") {
		return errors.New("flatpakref files are not supported: add the remote with flatpak_remote")
	}
	if strings.Contains(name, "/") {
		return fmt.Errorf(`name %q must be an ID such as "org.videolan.VLC"; set branch, not name//branch`, name)
	}
	if !validFlatpakName(name) {
		return fmt.Errorf(`name %q must be an ID such as "org.videolan.VLC": three or more parts of letters, digits and "_" separated by dots, none starting with a digit, "-" only in the last`, name)
	}
	return nil
}

// validFlatpakName is flatpak_is_valid_name.
func validFlatpakName(name string) bool {
	parts := strings.Split(name, ".")
	if len(name) > 255 || len(parts) < 3 {
		return false
	}
	for i, p := range parts {
		last := i == len(parts)-1
		if p == "" || p[0] >= '0' && p[0] <= '9' {
			return false
		}
		for _, r := range p {
			ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' && last
			if !ok {
				return false
			}
		}
	}
	return true
}

type flatpakPackageObserved struct {
	// Origin is the remote it was installed from.
	Origin string `json:"origin"`
}

type flatpakPackageData struct {
	// Ref is kind/name/arch/branch, as installed.
	Ref string `json:"ref"`
	// Origin is an adopted ref's remote, as found; set only for an adopted
	// ref, which Delete tells by it.
	Origin string `json:"origin,omitempty"`
	// Pinned is set for a runtime tend pinned.
	Pinned bool `json:"pinned,omitempty"`
}

type flatpakPackageImpl struct{}

// FlatpakPackage manages a flatpak application or runtime.
var FlatpakPackage = resource.Define[FlatpakPackageSpec, flatpakPackageObserved, flatpakPackageData]("flatpak_package",
	"A flatpak application or runtime, installed from a remote into the system's flatpak installation or a user's. tend does not update it: flatpak update does. Removing one tend installed uninstalls it, then the runtimes nothing in that installation uses any more (flatpak uninstall --unused); a runtime an app still needs stays. Removing an adopted one reinstalls it from its original remote if tend changed that; an adopted runtime that came in as a dependency, which tend pins, is unpinned again and goes with flatpak uninstall --unused once nothing uses it.",
	false, flatpakPackageImpl{})

func (flatpakPackageImpl) ID(s *FlatpakPackageSpec) string {
	return flatpakID(s.Name+"//"+s.Branch, s.User)
}

// DeleteBeforeReplace: a user's install takes the runtimes the system's
// installation has, and the system's --unused does not look at users' apps.
// Created first, a ref that moves from the system to a user would find its
// runtime there, which the old ref's removal then takes. The old ref goes
// first, as when one resource leaves the config and another comes in. Its
// Delete works from D and the old spec, not from the ownership: the plan's
// Adopt flag is computed while the old ref is installed, and its removal
// can take the new one, such as the runtime an app pulled in, which Create
// then installs.
func (flatpakPackageImpl) DeleteBeforeReplace() {}

// Read reports the ref absent while its user, their home, the
// installation's repository or flatpak is missing.
func (flatpakPackageImpl) Read(c *resource.Ctx, s *FlatpakPackageSpec) (flatpakPackageObserved, bool, error) {
	in, ok, err := flatpakInstallation(c, s.User)
	if err != nil || !ok {
		return flatpakPackageObserved{}, false, err
	}
	defer in.Close()
	r, ok, err := in.installed(c, s)
	if resource.CommandMissing(err) {
		return flatpakPackageObserved{}, false, nil
	}
	return flatpakPackageObserved{Origin: r.Origin}, ok, err
}

// installed finds s's ref among those installed, of the host's
// architecture. flatpak missing is the command's error
// (resource.CommandMissing).
func (in *installation) installed(c *resource.Ctx, s *FlatpakPackageSpec) (flatpakRef, bool, error) {
	if ok, err := in.hasRepo(); err != nil || !ok {
		return flatpakRef{}, false, err
	}
	out, err := in.run(c, "list", "--all", "--columns=application:f,arch:f,branch:f,origin:f,options:f")
	if err != nil {
		return flatpakRef{}, false, err
	}
	arch := flatpakArch(runtime.GOARCH)
	for _, r := range parseInstalled(out) {
		if r.App == s.Name && r.Branch == s.Branch && r.Arch == arch {
			return r, true, nil
		}
	}
	return flatpakRef{}, false, nil
}

func (flatpakPackageImpl) Desired(c *resource.Ctx, s *FlatpakPackageSpec) (flatpakPackageObserved, error) {
	return flatpakPackageObserved{Origin: s.Remote}, nil
}

// checkRemote fails unless remote is an enabled remote of the
// installation: flatpak takes an unknown remote for one more ref and
// searches every remote, so it could install from another.
func (in *installation) checkRemote(c *resource.Ctx, remote string) error {
	ok, err := in.hasRemote(c, remote)
	if err != nil || ok {
		return err
	}
	return fmt.Errorf("%s: add it with flatpak_remote", in.noRemote(remote))
}

// hasRemote reports whether remote is an enabled remote of the
// installation.
func (in *installation) hasRemote(c *resource.Ctx, remote string) (bool, error) {
	out, err := in.mustRun(c, "remote-list", "--columns=name:f")
	if err != nil {
		return false, err
	}
	return slices.Contains(enabledRemotes(out), remote), nil
}

// noRemote says that remote is not in the installation.
func (in *installation) noRemote(remote string) string {
	return fmt.Sprintf("remote %q is not in %s flatpak installation", remote, in.whose())
}

// pins lists the installation's pinned patterns.
func (in *installation) pins(c *resource.Ctx) ([]string, error) {
	out, err := in.mustRun(c, "pin")
	if err != nil {
		return nil, err
	}
	return parsePins(out), nil
}

// pin pins ref unless it is pinned, and reports whether it did.
func (in *installation) pin(c *resource.Ctx, ref string) (bool, error) {
	pins, err := in.pins(c)
	if err != nil || slices.Contains(pins, ref) {
		return false, err
	}
	_, err = in.mustRun(c, "pin", ref)
	return err == nil, err
}

// unpin removes the pin of ref; one already gone is fine.
func (in *installation) unpin(c *resource.Ctx, ref string) error {
	out, err := in.mustRun(c, "pin", "--remove", ref)
	if err != nil && !noPin(out) {
		return err
	}
	return nil
}

// Create installs the ref from the remote, or adopts the one installed,
// pinning an adopted runtime so that another removal's --unused keeps it,
// and reinstalling it from the remote when it came from another.
func (flatpakPackageImpl) Create(c *resource.Ctx, s *FlatpakPackageSpec, existing *flatpakPackageObserved) (flatpakPackageData, error) {
	in, err := needInstallation(c, s.User)
	if err != nil {
		return flatpakPackageData{}, err
	}
	defer in.Close()
	if existing != nil {
		return in.adoptRef(c, s)
	}
	if err := in.checkRemote(c, s.Remote); err != nil {
		return flatpakPackageData{}, err
	}
	pins, err := in.pins(c)
	if err != nil {
		return flatpakPackageData{}, err
	}
	_, ierr := in.mustRun(c, "install", "--noninteractive", s.Remote, s.Name+"//"+s.Branch)
	r, ok, err := in.installed(c, s)
	if err != nil {
		return flatpakPackageData{}, errors.Join(ierr, err)
	}
	pinned := ok && r.Runtime && !slices.Contains(pins, r.String())
	if ierr == nil && ok && r.Origin == s.Remote {
		d := flatpakPackageData{Ref: r.String(), Pinned: pinned}
		// flatpak pins a runtime it installs on request; tend makes sure,
		// so that another removal's --unused keeps it.
		if pinned {
			_, ierr = in.pin(c, d.Ref)
		}
		if ierr == nil {
			return d, nil
		}
	}
	if ierr == nil {
		ierr = fmt.Errorf("flatpak install succeeded, but %s//%s is not installed from %s", s.Name, s.Branch, s.Remote)
	}
	// A failed Create leaves nothing.
	if ok {
		if _, err := in.run(c, "uninstall", "--noninteractive", r.String()); err != nil {
			return flatpakPackageData{}, errors.Join(ierr, err)
		}
		if pinned {
			if err := in.unpin(c, r.String()); err != nil {
				return flatpakPackageData{}, errors.Join(ierr, err)
			}
		}
	}
	return flatpakPackageData{}, ierr
}

// adoptRef records the installed ref and its origin, pins it if it is a
// runtime nothing pinned, and reinstalls it from the spec's remote when it
// came from another.
func (in *installation) adoptRef(c *resource.Ctx, s *FlatpakPackageSpec) (flatpakPackageData, error) {
	r, ok, err := in.installed(c, s)
	if resource.CommandMissing(err) {
		return flatpakPackageData{}, errFlatpakMissing
	}
	if err != nil {
		return flatpakPackageData{}, err
	}
	if !ok {
		return flatpakPackageData{}, fmt.Errorf("%s//%s disappeared during apply", s.Name, s.Branch)
	}
	d := flatpakPackageData{Ref: r.String(), Origin: r.Origin}
	// Before any reinstall, which pins a runtime too.
	if r.Runtime {
		if d.Pinned, err = in.pin(c, d.Ref); err != nil {
			return flatpakPackageData{}, err
		}
	}
	if r.Origin == s.Remote {
		return d, nil
	}
	if err := in.reinstall(c, s.Remote, d.Ref); err != nil {
		// A failed Create leaves nothing.
		if d.Pinned {
			if uerr := in.unpin(c, d.Ref); uerr != nil {
				return flatpakPackageData{}, errors.Join(err, uerr)
			}
		}
		return flatpakPackageData{}, err
	}
	return d, nil
}

// reinstall installs ref again, from remote. Without --reinstall flatpak
// refuses a ref installed from another remote; with it, a runtime in use
// switches too.
func (in *installation) reinstall(c *resource.Ctx, remote, ref string) error {
	if err := in.checkRemote(c, remote); err != nil {
		return err
	}
	_, err := in.mustRun(c, "install", "--noninteractive", "--reinstall", remote, ref)
	return err
}

// move reinstalls the installed ref r from remote, with what flatpak
// installed along with it from its origin (pulledIn): install --reinstall
// moves only the refs it names, and the old remote's removal fails while
// any remains. Those come back unpinned, as they were: flatpak pins a
// runtime it installs by name.
func (in *installation) move(c *resource.Ctx, remote string, r flatpakRef) error {
	if err := in.checkRemote(c, remote); err != nil {
		return err
	}
	deps, err := in.pulledIn(c, r, remote)
	if err != nil {
		return err
	}
	if _, err := in.mustRun(c, append([]string{"install", "--noninteractive", "--reinstall", remote, r.String()}, deps...)...); err != nil {
		return err
	}
	for _, ref := range deps {
		if err := in.unpin(c, ref); err != nil {
			return err
		}
	}
	return nil
}

// pulledIn lists what flatpak installed along with the installed ref r
// and remote has: the extensions of r, and r's runtime, when r is an
// application, with its extensions, those in the installation from r's
// origin and not pinned (flatpak info). flatpak pins what it installs by
// request, so an unpinned runtime is a dependency; a pinned one is the
// person's, or another resource's, which moves it itself. A runtime that
// another application from r's origin uses stays with it: that one keeps
// the old remote in use anyway, and moved, the runtime would keep the new
// remote in use once r leaves it. What remote lacks stays, and the old
// remote's removal names it.
func (in *installation) pulledIn(c *resource.Ctx, r flatpakRef, remote string) ([]string, error) {
	out, err := in.mustRun(c, "list", "--all", "--columns=application:f,arch:f,branch:f,origin:f,options:f")
	if err != nil {
		return nil, err
	}
	installed := map[string]flatpakRef{}
	for _, x := range parseInstalled(out) {
		installed[x.String()] = x
	}
	pins, err := in.pins(c)
	if err != nil {
		return nil, err
	}
	var deps []string
	// add adds ref, if it is a dependency from r's origin that remote has,
	// and reports whether it is among deps.
	add := func(ref string) bool {
		if slices.Contains(deps, ref) {
			return true
		}
		x, ok := installed[ref]
		if !ok || x.Origin != r.Origin || slices.Contains(pins, ref) {
			return false
		}
		if _, err := in.run(c, "remote-info", remote, ref); err != nil {
			return false
		}
		deps = append(deps, ref)
		return true
	}
	// extensions adds ref's installed extensions.
	extensions := func(ref string) error {
		out, err := in.mustRun(c, "info", "--show-extensions", ref)
		if err != nil {
			return err
		}
		for _, ext := range infoExtensions(out) {
			add(ext)
		}
		return nil
	}
	if err := extensions(r.String()); err != nil {
		return nil, err
	}
	if r.Runtime {
		return deps, nil
	}
	out, err = in.mustRun(c, "info", "--show-runtime", r.String())
	if err != nil {
		return nil, err
	}
	rt, ok := infoRuntime(out)
	if !ok {
		return deps, nil
	}
	if shared, err := in.sharesRuntime(c, rt, r); err != nil || shared {
		return deps, err
	}
	if add("runtime/" + rt) {
		if err := extensions("runtime/" + rt); err != nil {
			return nil, err
		}
	}
	return deps, nil
}

// sharesRuntime reports whether an application other than the installed
// ref r, installed from r's origin, uses the runtime rt (name/arch/branch).
func (in *installation) sharesRuntime(c *resource.Ctx, rt string, r flatpakRef) (bool, error) {
	out, err := in.mustRun(c, "list", "--app", "--app-runtime="+rt, "--columns=application:f,arch:f,branch:f,origin:f")
	if err != nil {
		return false, err
	}
	for _, app := range parseInstalled(out) {
		if app.String() != r.String() && app.Origin == r.Origin {
			return true, nil
		}
	}
	return false, nil
}

// Update reinstalls the ref from the spec's remote, with what flatpak
// installed along with it from the old one.
func (flatpakPackageImpl) Update(c *resource.Ctx, s *FlatpakPackageSpec, _ flatpakPackageObserved, _ flatpakPackageData) error {
	in, err := needInstallation(c, s.User)
	if err != nil {
		return err
	}
	defer in.Close()
	r, ok, err := in.installed(c, s)
	if resource.CommandMissing(err) {
		return errFlatpakMissing
	}
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s//%s disappeared during apply", s.Name, s.Branch)
	}
	return in.move(c, s.Remote, r)
}

// Delete uninstalls a ref tend installed, unless an app still needs it,
// then the runtimes nothing uses any more; it reinstalls an adopted one
// from its original remote if tend changed that. Pins tend made go. It
// works from D, not from the ownership, which a replace that deletes first
// computes before the old ref's removal (resource.DeleteBeforeReplace):
// D.Origin is set when Create adopted the ref.
func (flatpakPackageImpl) Delete(c *resource.Ctx, s *FlatpakPackageSpec, _ state.Ownership, d flatpakPackageData) error {
	in, ok, err := flatpakInstallation(c, s.User)
	if err != nil || !ok {
		return err
	}
	defer in.Close()
	if ok, err := in.hasRepo(); err != nil || !ok {
		return err
	}
	r, exists, err := in.installed(c, s)
	if resource.CommandMissing(err) {
		if d.Ref == "" {
			return nil
		}
		if fi, err := in.lstat(d.Ref); err != nil || fi == nil {
			return err
		}
		return flatpakNeeded("flatpak_package", flatpakID(s.Name+"//"+s.Branch, s.User))
	}
	if err != nil {
		return err
	}
	if d.Origin != "" {
		if exists && r.Origin != d.Origin {
			ok, err := in.hasRemote(c, d.Origin)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("cannot restore %s from %s: %s; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", r, d.Origin, in.noRemote(d.Origin))
			}
			if err := in.move(c, d.Origin, r); err != nil {
				return err
			}
		}
		if !d.Pinned {
			return nil
		}
		// After the reinstall, which pins a runtime.
		if err := in.unpin(c, d.Ref); err != nil {
			return err
		}
		// Unpinned, it is a dependency again, as Create found it: it goes
		// once nothing uses it, as it would have gone with the app that
		// pulled it in had tend not pinned it, such as an app of the config
		// removed before it.
		_, err = in.mustRun(c, "uninstall", "--noninteractive", "--unused")
		return err
	}
	// tend own drops D: the ref goes as one tend installed, and Create pins
	// a runtime it installs.
	if d.Ref == "" {
		d.Ref = flatpakRef{App: s.Name, Arch: flatpakArch(runtime.GOARCH), Branch: s.Branch, Runtime: true}.String()
		d.Pinned = !exists || r.Runtime
	}
	if d.Pinned {
		if err := in.unpin(c, d.Ref); err != nil {
			return err
		}
	}
	if exists {
		out, err := in.mustRun(c, "uninstall", "--noninteractive", r.String())
		if apps, needed := neededFor(out); err != nil && needed {
			c.Logf("keeping %s: %s needs it", r, apps)
		} else if err != nil {
			return err
		}
	}
	_, err = in.mustRun(c, "uninstall", "--noninteractive", "--unused")
	return err
}
