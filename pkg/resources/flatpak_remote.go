package resources

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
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

type flatpakRemoteData struct {
	// Original is an adopted remote as found.
	Original *flatpakRemoteObserved `json:"original,omitempty"`
	// Keyring is an adopted remote's keyring file as found, its bytes; nil
	// when it had none. A public keyring of a few KB.
	Keyring []byte `json:"keyring,omitempty"`
	// URLIsSet is set when an adopted remote's config had url-is-set, which
	// remote-modify --url sets and no flatpak command unsets: it keeps the
	// URL a summary's xa.redirect-url would change.
	URLIsSet bool `json:"url_is_set,omitempty"`
}

// urlIsSet is the key of a remote's config that remote-modify --url sets.
const urlIsSet = "url-is-set"

type flatpakRemoteImpl struct{}

// FlatpakRemote manages a flatpak remote.
var FlatpakRemote = resource.Define[FlatpakRemoteSpec, flatpakRemoteObserved, flatpakRemoteData]("flatpak_remote",
	"A flatpak remote: a repository URL pinned to its signing key, in the system's flatpak installation or a user's. flatpak_package resources that refer to it install from it. Removing a remote tend added deletes it after the rest of the config is applied, and fails while refs installed from it remain; removing an adopted one restores its URL, keys and state.",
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

// Create adds the remote, or adopts the one there, recording it and its
// keyring, and converges it.
func (flatpakRemoteImpl) Create(c *resource.Ctx, s *FlatpakRemoteSpec, existing *flatpakRemoteObserved) (flatpakRemoteData, error) {
	in, err := needInstallation(c, s.User)
	if err != nil {
		return flatpakRemoteData{}, err
	}
	defer in.Close()
	if existing == nil {
		return flatpakRemoteData{}, in.addRemote(c, s)
	}
	d := flatpakRemoteData{Original: existing}
	keyring, ok, err := in.readFile(keyringName(s.Name))
	if err != nil {
		return flatpakRemoteData{}, err
	}
	if ok {
		d.Keyring = keyring
	}
	config, _, err := in.readFile("repo/config")
	if err != nil {
		return flatpakRemoteData{}, err
	}
	_, d.URLIsSet = withoutRemoteKey(config, s.Name, urlIsSet)
	if err := in.convergeRemote(c, s, *existing); err != nil {
		// A failed Create leaves nothing: the next plan must not adopt a
		// half-converged remote as the original.
		if rerr := in.restoreRemote(c, s.Name, d); rerr != nil {
			return flatpakRemoteData{}, errors.Join(err, rerr)
		}
		return flatpakRemoteData{}, err
	}
	return d, nil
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

func (flatpakRemoteImpl) Update(c *resource.Ctx, s *FlatpakRemoteSpec, current flatpakRemoteObserved, _ flatpakRemoteData) error {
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
	args := remoteModifyArgs(current, flatpakRemoteObserved{URL: s.URL, Enabled: true, GPGVerify: true})
	if len(args) == 0 {
		return nil
	}
	_, err := in.mustRun(c, append(append([]string{"remote-modify"}, args...), s.Name)...)
	return err
}

// remoteModifyArgs are the remote-modify options that take a remote from
// current to want's URL and state; none when they agree.
func remoteModifyArgs(current, want flatpakRemoteObserved) []string {
	var args []string
	if current.URL != want.URL {
		args = append(args, "--url="+want.URL)
	}
	switch {
	case current.Enabled == want.Enabled:
	case want.Enabled:
		args = append(args, "--enable")
	default:
		args = append(args, "--disable")
	}
	switch {
	case current.GPGVerify == want.GPGVerify:
	case want.GPGVerify:
		args = append(args, "--gpg-verify")
	default:
		args = append(args, "--no-gpg-verify")
	}
	return args
}

// Delete deletes a remote tend added, which flatpak refuses while refs
// installed from it remain, and restores an adopted one's keyring, URL and
// state as Create found them.
func (flatpakRemoteImpl) Delete(c *resource.Ctx, s *FlatpakRemoteSpec, d flatpakRemoteData) error {
	own := state.Owned // TODO(ownership): remove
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
	if own == state.Adopted {
		return in.restoreRemote(c, s.Name, d)
	}
	// Without --force: it would cut the refs installed from it off their
	// updates. flatpak's prompt reads no from the empty stdin and lists them.
	_, err = in.mustRun(c, "remote-delete", s.Name)
	return err
}

// restoreRemote puts back an adopted remote's keyring, URL and state where
// they differ from d's, and takes out the url-is-set it did not have.
func (in *installation) restoreRemote(c *resource.Ctx, name string, d flatpakRemoteData) error {
	if d.Original == nil {
		return nil
	}
	current, ok, err := in.readRemote(c, name)
	if resource.CommandMissing(err) {
		return errFlatpakMissing
	}
	if err != nil || !ok {
		return err
	}
	keyring, ok, err := in.readFile(keyringName(name))
	if err != nil {
		return err
	}
	switch {
	case d.Keyring == nil && ok:
		if err := in.removeFile(keyringName(name)); err != nil {
			return err
		}
	case d.Keyring != nil && !bytes.Equal(keyring, d.Keyring):
		if err := in.writeFile(keyringName(name), d.Keyring); err != nil {
			return err
		}
	}
	if args := remoteModifyArgs(current, *d.Original); len(args) > 0 {
		if _, err := in.mustRun(c, append(append([]string{"remote-modify"}, args...), name)...); err != nil {
			return err
		}
	}
	if d.URLIsSet {
		return nil
	}
	config, _, err := in.readFile("repo/config")
	if err != nil {
		return err
	}
	if config, set := withoutRemoteKey(config, name, urlIsSet); set {
		return in.writeFile("repo/config", config)
	}
	return nil
}
