package resources

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// FlatpakRemoteSpec is a flatpak remote pinned to its signing keys.
type FlatpakRemoteSpec struct {
	Name string `hcl:"name" json:"name" doc:"Remote name, as flatpak install takes it, such as \"flathub\"."`
	URL  string `hcl:"url" json:"url" doc:"Repository URL, the Url line of its .flatpakrepo file, such as \"https://dl.flathub.org/repo/\". It holds no credentials: plans show it. A redirect in the repository's summary does not change it."`
	Key  string `hcl:"key" json:"key" doc:"The ASCII-armored signing key, or several. Keep it in the config, with file(), so it is pinned and reviewed; convert Flathub's flathub.gpg with gpg --no-default-keyring --keyring ./flathub.gpg --export --armor."`
	User string `hcl:"user,optional" json:"user,omitempty" doc:"Add it for this user: to their flatpak installation, ~/.local/share/flatpak (flatpak --user). Their home directory must exist. Omit it to add it for every user: to the system's installation, /var/lib/flatpak."`

	// keys are Key's keys, parsed by Normalize.
	keys []pgpKey
}

func (s *FlatpakRemoteSpec) Normalize() error {
	if err := checkRemoteName("name", s.Name); err != nil {
		return err
	}
	if err := checkFlatpakURL(s.URL); err != nil {
		return err
	}
	keys, err := parsePGPKeys(s.Key)
	if err != nil {
		return err
	}
	s.keys = keys
	if s.User != "" {
		return checkAccountName("user", s.User)
	}
	return nil
}

// checkFlatpakURL checks a remote's URL: http, https or file, without
// credentials, which plans would show.
func checkFlatpakURL(u string) error {
	if strings.HasPrefix(u, "oci+") {
		return errors.New("OCI remotes are not supported")
	}
	bad := strings.ContainsFunc(u, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
	scheme, _, _ := strings.Cut(u, "://")
	if bad || !strings.Contains(u, "://") || scheme != "http" && scheme != "https" && scheme != "file" {
		return fmt.Errorf("url %q must be an http, https or file URL, such as \"https://dl.flathub.org/repo/\"", u)
	}
	p, err := url.Parse(u)
	if err != nil {
		return fmt.Errorf("url %q: %v", u, err)
	}
	if p.User != nil {
		return fmt.Errorf("url %q must not hold credentials: plans show it", u)
	}
	return nil
}

// keyringName is the remote's keyring, relative to the installation:
// ostree keeps its keys there, in gpg's keyring format.
func keyringName(remote string) string { return "repo/" + remote + ".trustedkeys.gpg" }

type flatpakRemoteObserved struct {
	URL       string `json:"url"`
	Enabled   bool   `json:"enabled"`
	GPGVerify bool   `json:"gpg_verify"`
	// Keys are the keyring's primary-key fingerprints, uppercase hex,
	// sorted, never null.
	Keys []string `json:"keys"`
}

type flatpakRemoteImpl struct{}

// FlatpakRemote manages a flatpak remote.
var FlatpakRemote = resource.Define[FlatpakRemoteSpec, flatpakRemoteObserved, struct{}]("flatpak_remote",
	"A flatpak remote: a repository URL pinned to its signing key, in the system's flatpak installation or a user's. flatpak_package resources that refer to it install from it. Removing it deletes the remote after the rest of the config is applied, and fails while refs installed from it remain.",
	false, flatpakRemoteImpl{})

func (flatpakRemoteImpl) ID(s *FlatpakRemoteSpec) string { return flatpakID(s.Name, s.User) }

// DeleteLast: flatpak refuses to delete a remote while refs installed from
// it remain, and a flatpak_package that moves to another remote in the same
// apply no longer refers to it, so nothing else orders its move first.
func (flatpakRemoteImpl) DeleteLast() {}

// Read reports the remote absent while its user, their home, the
// installation's repository or flatpak is missing.
func (flatpakRemoteImpl) Read(c *resource.Ctx, s *FlatpakRemoteSpec) (flatpakRemoteObserved, bool, error) {
	in, ok, err := flatpakInstallation(c, s.User)
	if err != nil || !ok {
		return flatpakRemoteObserved{}, false, err
	}
	defer in.Close()
	o, ok, err := in.readRemote(c, s.Name)
	if resource.CommandMissing(err) {
		c.Unseen, c.Unmet.Now = true, "flatpak is not installed"
		return flatpakRemoteObserved{}, false, nil
	}
	return o, ok, err
}

// readRemote observes the remote name. flatpak missing is the command's
// error (resource.CommandMissing).
func (in *installation) readRemote(c *resource.Ctx, name string) (flatpakRemoteObserved, bool, error) {
	if ok, err := in.hasRepo(); err != nil || !ok {
		return flatpakRemoteObserved{}, false, err
	}
	out, err := in.run(c, "remote-list", "--show-disabled", "--columns=name:f,url:f,options:f")
	if err != nil {
		return flatpakRemoteObserved{}, false, err
	}
	r, ok := parseRemoteList(out)[name]
	if !ok {
		return flatpakRemoteObserved{}, false, nil
	}
	o := flatpakRemoteObserved{
		URL:       r.URL,
		Enabled:   !slices.Contains(r.Options, "disabled"),
		GPGVerify: !slices.Contains(r.Options, "no-gpg-verify"),
		Keys:      []string{},
	}
	keyring, ok, err := in.readFile(keyringName(name))
	if err != nil {
		return flatpakRemoteObserved{}, false, err
	}
	// A keyring that holds no key tend can read, such as an emptied or
	// garbled one, has none: the apply rewrites it.
	if ok {
		if fps, err := keyringContentFingerprints(in.path(keyringName(name)), keyring); err == nil {
			o.Keys = fps
		}
	}
	return o, true, nil
}

// Desired is the remote enabled and verified, with exactly the spec's
// keys: a disabled or unverified remote is not the pinned one.
func (flatpakRemoteImpl) Desired(c *resource.Ctx, s *FlatpakRemoteSpec) (flatpakRemoteObserved, error) {
	return flatpakRemoteObserved{URL: s.URL, Enabled: true, GPGVerify: true, Keys: s.fingerprints()}, nil
}

// fingerprints are the spec's keys' fingerprints, sorted.
func (s *FlatpakRemoteSpec) fingerprints() []string {
	fps := []string{}
	for _, k := range s.keys {
		fps = append(fps, k.Fingerprint)
	}
	slices.Sort(fps)
	return fps
}

func (flatpakRemoteImpl) Create(c *resource.Ctx, s *FlatpakRemoteSpec, existing *flatpakRemoteObserved) (struct{}, error) {
	var none struct{}
	in, err := needInstallation(c, s.User)
	if err != nil {
		return none, err
	}
	defer in.Close()
	if existing != nil {
		return none, in.convergeRemote(c, s, *existing)
	}
	return none, in.addRemote(c, s)
}

// addRemote adds the remote with its keys. flatpak imports them from a
// file: --gpg-import=- fails in remote-add on every version. remote-add
// lets the summary's xa.redirect-url replace the URL (Flathub's moves
// https://dl.flathub.org/repo to .../repo/), and so may every later
// update, since it leaves url-is-set unset; remote-modify --url sets it,
// which keeps the config's URL. A remote that a failed step left behind,
// as remote-add does when the URL's summary fails to verify, is deleted.
func (in *installation) addRemote(c *resource.Ctx, s *FlatpakRemoteSpec) error {
	f, err := os.CreateTemp("", "tend-flatpak-*.gpg")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	// A public key, read by the user's flatpak for a user's remote.
	_, err = f.Write(joinBytes(s.keys))
	if err == nil {
		err = f.Chmod(0o644)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	_, err = in.mustRun(c, "remote-add", "--gpg-import="+f.Name(), s.Name, s.URL)
	if err == nil {
		_, err = in.mustRun(c, "remote-modify", "--url="+s.URL, s.Name)
	}
	if err == nil || errors.Is(err, errFlatpakMissing) {
		return err
	}
	if _, ok, rerr := in.readRemote(c, s.Name); rerr != nil {
		return errors.Join(err, rerr)
	} else if ok {
		if _, derr := in.run(c, "remote-delete", "--force", s.Name); derr != nil {
			return errors.Join(err, derr)
		}
	}
	return err
}

func (flatpakRemoteImpl) Update(c *resource.Ctx, s *FlatpakRemoteSpec, current flatpakRemoteObserved, _ struct{}) error {
	in, err := needInstallation(c, s.User)
	if err != nil {
		return err
	}
	defer in.Close()
	return in.convergeRemote(c, s, current)
}

// convergeRemote makes the remote current the spec's. The keyring is
// rewritten first, so the summary at a new URL verifies: remote-modify
// --gpg-import only adds keys.
func (in *installation) convergeRemote(c *resource.Ctx, s *FlatpakRemoteSpec, current flatpakRemoteObserved) error {
	if !slices.Equal(current.Keys, s.fingerprints()) {
		if err := in.writeFile(keyringName(s.Name), joinBytes(s.keys)); err != nil {
			return err
		}
	}
	args := remoteModifyArgs(current, s.URL)
	if len(args) == 0 {
		return nil
	}
	_, err := in.mustRun(c, append(append([]string{"remote-modify"}, args...), s.Name)...)
	return err
}

// remoteModifyArgs are the remote-modify options that take the remote
// current to url, enabled and verified; none when it is.
func remoteModifyArgs(current flatpakRemoteObserved, url string) []string {
	var args []string
	if current.URL != url {
		args = append(args, "--url="+url)
	}
	if !current.Enabled {
		args = append(args, "--enable")
	}
	if !current.GPGVerify {
		args = append(args, "--gpg-verify")
	}
	return args
}

// Delete deletes the remote with its keyring, which flatpak refuses while
// refs installed from it remain.
func (flatpakRemoteImpl) Delete(c *resource.Ctx, s *FlatpakRemoteSpec, _ struct{}) error {
	in, ok, err := flatpakInstallation(c, s.User)
	if err != nil || !ok {
		return err
	}
	defer in.Close()
	_, exists, err := in.readRemote(c, s.Name)
	if resource.CommandMissing(err) {
		config, _, cerr := in.readFile("repo/config")
		if cerr != nil {
			return cerr
		}
		if remoteInConfig(config, s.Name) {
			return flatpakNeeded("flatpak_remote", flatpakID(s.Name, s.User))
		}
		return nil
	}
	if err != nil || !exists {
		return err
	}
	// Without --force: it would cut the refs installed from it off their
	// updates. flatpak's prompt reads no from the empty stdin and lists them.
	out, err := in.mustRun(c, "remote-delete", s.Name)
	if err != nil && strings.Contains(out, "with installed refs") {
		return fmt.Errorf("%w\nuninstall them first, or forget it (on_remove = \"forget\")", err)
	}
	return err
}
