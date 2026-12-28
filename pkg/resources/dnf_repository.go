package resources

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// DnfRepositorySpec is a third-party dnf repository with its signing keys.
type DnfRepositorySpec struct {
	Name           string `hcl:"name" json:"name" doc:"Names the repository, as dnf --repo takes it, and its files: /etc/yum.repos.d/<name>.repo and /etc/pki/rpm-gpg/RPM-GPG-KEY-<name>."`
	URL            string `hcl:"url" json:"url" doc:"Repository URL: the directory that holds repodata/ (dnf's baseurl). dnf expands $releasever and $basearch in it. It holds no credentials: plans show it."`
	Key            string `hcl:"key" json:"key" doc:"The ASCII-armored signing key, or several. Keep it in the config, with file(), so it is pinned and reviewed. The rpm keyring trusts each key that has not expired while the repository exists, and holds all this copy says of it, such as a renewal, a revocation or a new subkey. It keeps what earlier copies said too: going back to an older copy does not undo a revocation. To start over, delete the key with rpmkeys --delete, which EL10 and Fedora have; the rpm of EL8 and EL9 does not heed a revocation."`
	Enabled        *bool  `hcl:"enabled,optional" json:"enabled" doc:"Use the repository in every dnf command; false keeps it for dnf --enablerepo=<name>. Default true."`
	RepoGPGCheck   bool   `hcl:"repo_gpgcheck,optional" json:"repo_gpgcheck,omitempty" doc:"Also check the signature of the repository's metadata (repodata/repomd.xml.asc) with the key, for repositories that sign it. Default false: dnf checks each package's signature."`
	ModuleHotfixes bool   `hcl:"module_hotfixes,optional" json:"module_hotfixes,omitempty" doc:"Let its packages replace those of module streams, as nginx.org's and MariaDB's repositories need on EL8. Default false."`

	// keys are Key's keys, set by Normalize.
	keys []pgpKey
}

var dnfRepoName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func (s *DnfRepositorySpec) Normalize() error {
	if !dnfRepoName.MatchString(s.Name) {
		return fmt.Errorf(`name %q must be letters, digits, "-" and "_", such as "docker-ce"`, s.Name)
	}
	if s.Name == "main" {
		// dnf reads no repository from a [main] section.
		return errors.New(`name "main" is dnf's section for its own options, never a repository: choose another name`)
	}
	if err := checkRepoURL(s.URL); err != nil {
		return err
	}
	if s.Enabled == nil {
		t := true
		s.Enabled = &t
	}
	keys, err := parsePGPKeys(s.Key)
	if err != nil {
		return err
	}
	s.keys = keys
	return nil
}

// checkRepoURL accepts the URLs librepo downloads from, without
// credentials: plans show the URL. Line breaks would add lines to the
// .repo file, such as gpgcheck=0.
func checkRepoURL(u string) error {
	scheme, rest, ok := strings.Cut(u, "://")
	if !ok || !slices.Contains([]string{"http", "https", "ftp", "file"}, scheme) {
		return fmt.Errorf("url %q must be an http, https, ftp or file URL", u)
	}
	if strings.ContainsFunc(u, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("url %q must not contain whitespace or control characters", u)
	}
	if urlCredentials(rest) {
		return fmt.Errorf("url %q must not hold credentials: plans show it", u)
	}
	return nil
}

// urlCredentials reports whether the URL holds user information: an @ in
// its authority, which follows its "://", as net/url reads it. url.Parse
// itself would reject dnf's ${var} in a host name.
func urlCredentials(u string) bool {
	_, rest, ok := strings.Cut(u, "://")
	if !ok {
		rest = u
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	return strings.Contains(rest, "@")
}

// repoCredentials reports whether the text of a .repo file holds
// credentials, a private repository's: a user name or password, the
// repository's or its proxy's, commented out or not, or a URL with user
// information. A plan must not show them.
func repoCredentials(text []byte) bool {
	for line := range strings.Lines(string(text)) {
		k, _, ok := strings.Cut(line, "=")
		k = strings.ToLower(strings.Trim(k, "#; \t"))
		if ok && slices.Contains([]string{"username", "password", "proxy_username", "proxy_password"}, k) {
			return true
		}
		for _, f := range splitKeyList(line) {
			if strings.Contains(f, "://") && urlCredentials(f) {
				return true
			}
		}
	}
	return false
}

func (s *DnfRepositorySpec) repoPath() string { return "/etc/yum.repos.d/" + s.Name + ".repo" }

func (s *DnfRepositorySpec) keyPath() string { return "/etc/pki/rpm-gpg/RPM-GPG-KEY-" + s.Name }

// repoFile renders the .repo file, its gpgkey the key file at keyPath.
// Every value is explicit, so dnf.conf's defaults do not change its
// meaning; dnf5 reads gpgcheck as pkg_gpgcheck.
func (s *DnfRepositorySpec) repoFile(keyPath string) string {
	flag := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	text := fmt.Sprintf("[%s]\nname=%s\nbaseurl=%s\nenabled=%d\ngpgcheck=1\nrepo_gpgcheck=%d\ngpgkey=file://%s\n",
		s.Name, s.Name, s.URL, flag(*s.Enabled), flag(s.RepoGPGCheck), keyPath)
	if s.ModuleHotfixes {
		text += "module_hotfixes=1\n"
	}
	return text
}

// files are the repository's paths with their content, the key first: a
// .repo file never names a key file that is not there yet.
func (s *DnfRepositorySpec) files() [][2]string {
	return [][2]string{{s.keyPath(), s.Key}, {s.repoPath(), s.repoFile(s.keyPath())}}
}

// fingerprints are the spec's keys' fingerprints, sorted.
func (s *DnfRepositorySpec) fingerprints() []string {
	return keyFingerprints(s.keys)
}

// ownKeys are the fingerprints, sorted, of the spec's keys tend answers for:
// those the keyring, which lists ids, does not hold, so that tend adds them,
// and those tend added before, for this repository or another (ours, the
// trust records').
func (s *DnfRepositorySpec) ownKeys(ids, ours []string) []string {
	return slices.DeleteFunc(s.fingerprints(), func(fp string) bool {
		return listsKey(ids, fp) && !slices.Contains(ours, fp)
	})
}

// liveKeys are the spec's keys that have not expired at now: those the rpm
// keyring is to trust. rpm 4.19 and later reject an expired key, and dnf5's
// expired-pgp-keys plugin takes it out of the keyring at each transaction.
func (s *DnfRepositorySpec) liveKeys(now time.Time) []pgpKey {
	return slices.DeleteFunc(slices.Clone(s.keys), func(k pgpKey) bool { return !pgpLive(k, now) })
}

// keyFingerprints are the keys' fingerprints, sorted. Never nil.
func keyFingerprints(keys []pgpKey) []string {
	fps := []string{}
	for _, k := range keys {
		fps = append(fps, k.Fingerprint)
	}
	slices.Sort(fps)
	return fps
}

type dnfRepoObserved struct {
	KeySHA256  string `json:"key_sha256"`
	RepoSHA256 string `json:"repo_sha256"`
	// Trusted holds the fingerprints (uppercase hex, sorted) of the keys
	// the rpm keyring trusts for the repository: the spec's unexpired keys
	// that it holds in a copy holding every packet of the spec's
	// (pgpCovers), and those an earlier spec held that tend had it trust
	// and has not taken out (the trust record's). Never null.
	Trusted []string `json:"trusted"`
}

type dnfRepoImpl struct{}

// DnfRepository manages a dnf repository, its key file and the keys the
// rpm keyring trusts for it.
var DnfRepository = resource.Define[DnfRepositorySpec, dnfRepoObserved, struct{}]("dnf_repository",
	"A third-party dnf repository on the RHEL family: a .repo file pinned to its signing key, which the rpm keyring trusts. A change to an enabled one is written only once dnf has downloaded the repository's metadata with it; dnf_package resources that refer to it install from it. Removing it deletes its files and takes the keys tend added out of the rpm keyring, unless another repository's key file holds them; it fails while its .repo file defines another repository, or another takes its key from its key file.",
	false, dnfRepoImpl{})

func (dnfRepoImpl) ID(s *DnfRepositorySpec) string { return s.Name }

// OwnedFiles keeps the repository's files a purging directory would
// otherwise delete.
func (dnfRepoImpl) OwnedFiles(c *resource.Ctx, s *DnfRepositorySpec) ([]string, error) {
	return []string{s.repoPath(), s.keyPath()}, nil
}

// FilesUnchanged: that the rpm keyring lost a key says nothing about the files.
func (dnfRepoImpl) FilesUnchanged(_ *resource.Ctx, s *DnfRepositorySpec, was dnfRepoObserved) (bool, error) {
	repo, err := fileHas(s.repoPath(), was.RepoSHA256)
	if err != nil || !repo {
		return false, err
	}
	return fileHas(s.keyPath(), was.KeySHA256)
}

func (dnfRepoImpl) Read(c *resource.Ctx, s *DnfRepositorySpec) (dnfRepoObserved, bool, error) {
	o := dnfRepoObserved{Trusted: []string{}}
	if err := requireFamily("dnf_repository", "rhel"); err != nil {
		return o, false, err
	}
	own, others, err := scanRepos(s.Name)
	if err != nil {
		return o, false, err
	}
	if err := checkRepoConflicts(s, own, others); err != nil {
		return o, false, err
	}
	exists := false
	for path, sum := range map[string]*string{s.keyPath(): &o.KeySHA256, s.repoPath(): &o.RepoSHA256} {
		v, err := sha256File(path)
		switch {
		case err == nil:
			*sum, exists = v, true
		case !errors.Is(err, os.ErrNotExist):
			return o, false, err
		}
	}
	kr, err := readKeyring(c)
	if err != nil {
		return o, false, err
	}
	record, err := readTrustRecord(c, s.Name)
	if err != nil {
		return o, false, err
	}
	o.Trusted = union(trustedKeys(s, kr.keys, time.Now()), leftKeys(s, record, kr.ids, func() map[string]bool { return heldIn(s, others) }))
	return o, exists, nil
}

// leftKeys returns the fingerprints, sorted, of the keys of the trust
// record that the spec no longer holds and that the keyring still lists
// (ids), unless another repository's key file holds them: those Update
// takes out. held is called only when there is such a key.
func leftKeys(s *DnfRepositorySpec, record, ids []string, held func() map[string]bool) []string {
	var left []string
	for _, fp := range record {
		if !slices.Contains(s.fingerprints(), fp) && listsKey(ids, fp) {
			left = append(left, fp)
		}
	}
	if len(left) == 0 {
		return nil
	}
	h := held()
	return slices.DeleteFunc(left, func(fp string) bool { return h[fp] })
}

// checkRepoConflicts fails when writing the repository would change
// others: its .repo file defines other repositories, which the file tend
// writes would drop; another file defines its id, which dnf5 would let one
// replace the other; or another repository takes its key from the
// repository's key file, which tend would overwrite and remove. own are the
// sections of the repository's own .repo file, others those of every
// other .repo file.
func checkRepoConflicts(s *DnfRepositorySpec, own, others []repoSection) error {
	for _, sec := range own {
		if sec.ID != s.Name {
			return fmt.Errorf("repository %s is defined in %s, which this resource would replace: name this resource differently", sec.ID, sec.File)
		}
	}
	for _, sec := range others {
		if sec.ID == s.Name {
			return fmt.Errorf("repository %s is already defined in %s: name this resource differently, or remove that file", s.Name, sec.File)
		}
		for _, k := range sec.GPGKeys {
			if namesKeyFile(k, s.keyPath()) {
				return fmt.Errorf("repository %s in %s takes its key from %s, this resource's key file: name this resource differently", sec.ID, sec.File, k)
			}
		}
	}
	return nil
}

// checkRepoRemoval fails when deleting the repository's files would take
// more than the repository: another one a person put in its .repo file, or
// the key file another one names. own and others are as for
// checkRepoConflicts, whose error stops every plan meanwhile; but its advice
// to name the resource differently, like dropping it, ends in this removal.
func checkRepoRemoval(s *DnfRepositorySpec, own, others []repoSection) error {
	for _, sec := range own {
		if sec.ID != s.Name {
			return fmt.Errorf("repository %s is defined in %s, which removing this resource deletes: move it to a file of its own", sec.ID, sec.File)
		}
	}
	for _, sec := range others {
		for _, k := range sec.GPGKeys {
			if namesKeyFile(k, s.keyPath()) {
				return fmt.Errorf("repository %s in %s takes its key from %s, which removing this resource deletes: give it a key file of its own", sec.ID, sec.File, k)
			}
		}
	}
	return nil
}

// namesKeyFile reports whether the gpgkey value names the key file at
// path, a dnf variable in it matching any text: Fedora's
// RPM-GPG-KEY-fedora-$releasever-$basearch names every release's.
func namesKeyFile(gpgkey, path string) bool {
	p, ok := strings.CutPrefix(gpgkey, "file://")
	if !ok {
		return false
	}
	match, _ := filepath.Match(dnfVar.ReplaceAllString(filepath.Clean(p), "*"), path)
	return match
}

// Follows: a key is no longer to be trusted once it has expired.
func (dnfRepoImpl) Follows() map[string][]string {
	return map[string][]string{"trusted": {"key"}}
}

func (dnfRepoImpl) Desired(c *resource.Ctx, s *DnfRepositorySpec) (dnfRepoObserved, error) {
	return dnfRepoObserved{
		KeySHA256:  sha256Hex([]byte(s.Key)),
		RepoSHA256: sha256Hex([]byte(s.repoFile(s.keyPath()))),
		Trusted:    keyFingerprints(s.liveKeys(time.Now())),
	}, nil
}

// Preview shows the .repo file's changes: where packages come from. It
// shows none when a resource hides the file's content (Ctx.Secret) or the
// file it replaces holds credentials.
func (dnfRepoImpl) Preview(c *resource.Ctx, s *DnfRepositorySpec) (resource.Preview, error) {
	if ignored(c, "repo_sha256") {
		return resource.Preview{}, nil
	}
	old, _, err := readText(s.repoPath())
	if err != nil {
		return resource.Preview{}, err
	}
	hide := hides(c, repoCredentials(old), s.repoPath())
	return textPreview(s.repoPath(), old, []byte(s.repoFile(s.keyPath())), hide), nil
}

func (dnfRepoImpl) Create(c *resource.Ctx, s *DnfRepositorySpec, existing *dnfRepoObserved) (struct{}, error) {
	var none struct{}
	kr, record, own, err := repoKeys(c, s)
	if err != nil {
		return none, err
	}
	cur := dnfRepoObserved{Trusted: trustedKeys(s, kr.keys, time.Now())}
	if existing != nil {
		cur = *existing
	}
	if err := noteKeys(c, s, record, own); err != nil {
		return none, err
	}
	untrust, err := stageRepo(c, s, cur, kr)
	if err != nil {
		return none, errors.Join(err, saveTrustRecord(c, s.Name, record))
	}
	err = writeRepoFiles(s, cur)
	if err == nil {
		err = retireKeys(c, s, kr, record, own)
	}
	if err != nil {
		// No record in state says what a failed Create did: it leaves no
		// key trusted, and none of the files when there were none before.
		err = errors.Join(err, untrust(), saveTrustRecord(c, s.Name, record))
		if existing == nil {
			err = errors.Join(err, removeRepoFiles(s))
		}
	}
	return none, err
}

// Update takes the keys that the spec dropped out of the keyring: those of
// the trust record, not the key file's, which a person may have edited or
// removed.
func (dnfRepoImpl) Update(c *resource.Ctx, s *DnfRepositorySpec, cur dnfRepoObserved, _ struct{}) error {
	kr, record, own, err := repoKeys(c, s)
	if err != nil {
		return err
	}
	if err := noteKeys(c, s, record, own); err != nil {
		return err
	}
	untrust, err := stageRepo(c, s, cur, kr)
	if err != nil {
		return err
	}
	if err := writeRepoFiles(s, cur); err != nil {
		return errors.Join(err, untrust())
	}
	return retireKeys(c, s, kr, record, own)
}

// repoKeys reads what a Create or an Update starts from: the keyring, the
// repository's trust record, and which of the spec's keys tend answers for
// (ownKeys).
func repoKeys(c *resource.Ctx, s *DnfRepositorySpec) (kr rpmKeyring, record, own []string, err error) {
	if kr, err = readKeyring(c); err != nil {
		return kr, nil, nil, err
	}
	if record, err = readTrustRecord(c, s.Name); err != nil {
		return kr, nil, nil, err
	}
	ours, err := tendKeys(c)
	if err != nil {
		return kr, nil, nil, err
	}
	return kr, record, s.ownKeys(kr.ids, ours), nil
}

// noteKeys adds own to the trust record, ahead of the keys' import: a run
// that fails after it still takes them out at removal.
func noteKeys(c *resource.Ctx, s *DnfRepositorySpec, record, own []string) error {
	have := union(record, nil)
	if all := union(have, own); !slices.Equal(all, have) {
		return saveTrustRecord(c, s.Name, all)
	}
	return nil
}

// retireKeys takes out of the keyring (kr, as read before the import) the
// keys of the trust record that the spec no longer holds, except those
// another repository's key file holds, which the record keeps for later. It
// then saves the record: own, and those kept.
func retireKeys(c *resource.Ctx, s *DnfRepositorySpec, kr rpmKeyring, record, own []string) error {
	var kept []string
	if dropped := slices.DeleteFunc(slices.Clone(record), func(fp string) bool { return slices.Contains(s.fingerprints(), fp) }); len(dropped) > 0 {
		held, err := heldKeys(s)
		if err != nil {
			return err
		}
		if err := kr.remove(c, keysToRemove(dropped, kr.ids, held)); err != nil {
			return err
		}
		for _, fp := range dropped {
			if held[fp] && listsKey(kr.ids, fp) {
				kept = append(kept, fp)
			}
		}
	}
	return saveTrustRecord(c, s.Name, union(own, kept))
}

// Delete takes the trust record's keys, those tend added, out of the
// keyring, then deletes the files. Running it again after a failure skips
// the keys no longer listed and the files already gone. A file that another
// resource in the config manages by now stays.
func (dnfRepoImpl) Delete(c *resource.Ctx, s *DnfRepositorySpec, _ struct{}) error {
	own, others, err := scanRepos(s.Name)
	if err != nil {
		return err
	}
	keepRepo, keepKey := leftToAnother(c, s.repoPath()), leftToAnother(c, s.keyPath())
	sections, users := own, others
	if keepRepo {
		sections = nil
	}
	if keepKey {
		users = nil
	}
	if err := checkRepoRemoval(s, sections, users); err != nil {
		return err
	}
	record, err := readTrustRecord(c, s.Name)
	if err != nil {
		return err
	}
	if len(record) > 0 {
		kr, err := readKeyring(c)
		if err != nil {
			return err
		}
		if err := kr.remove(c, keysToRemove(record, kr.ids, heldIn(s, others))); err != nil {
			return err
		}
	}
	if !keepRepo {
		if err := removeFile(s.repoPath()); err != nil {
			return err
		}
	}
	if !keepKey {
		if err := removeFile(s.keyPath()); err != nil {
			return err
		}
	}
	return saveTrustRecord(c, s.Name, nil)
}

// removeRepoFiles deletes the .repo file, then the key file it names.
func removeRepoFiles(s *DnfRepositorySpec) error {
	if err := removeFile(s.repoPath()); err != nil {
		return err
	}
	return removeFile(s.keyPath())
}

// stageRepo does what must succeed before any file is written: when the
// .repo or key file changes and the repository is enabled, dnf downloads
// its metadata with them from a temporary directory, which fills the
// cache the repository uses; then the keyring trusts the spec's unexpired
// keys that it lacks (trustKeys). It returns a function that undoes its
// changes to the keyring.
func stageRepo(c *resource.Ctx, s *DnfRepositorySpec, cur dnfRepoObserved, kr rpmKeyring) (func() error, error) {
	nothing := func() error { return nil }
	now := time.Now()
	for _, k := range s.keys {
		if !pgpLive(k, now) {
			c.Logf("key %s expired on %s: not imported", k.Fingerprint, k.Expires.UTC().Format(time.DateOnly))
		}
	}
	want, _ := dnfRepoImpl{}.Desired(c, s)
	if *s.Enabled && (cur.RepoSHA256 != want.RepoSHA256 || cur.KeySHA256 != want.KeySHA256) {
		if err := validateRepo(c, s); err != nil {
			return nothing, err
		}
	}
	var missing []pgpKey
	for _, k := range s.liveKeys(now) {
		if !slices.Contains(cur.Trusted, k.Fingerprint) {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		return nothing, nil
	}
	return trustKeys(c, kr, missing)
}

// validateRepo has dnf download the repository's metadata with the spec's
// files, from a temporary directory.
func validateRepo(c *resource.Ctx, s *DnfRepositorySpec) error {
	tmp, err := os.MkdirTemp("", "tend-dnf-repository-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	key := filepath.Join(tmp, "key")
	if err := os.WriteFile(key, []byte(s.Key), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, s.Name+".repo"), []byte(s.repoFile(key)), 0o644); err != nil {
		return err
	}
	c.Logf("dnf makecache --repo %s", s.Name)
	// Fedora's skip_if_unavailable=True would make a 404 succeed.
	_, err = dnf(c, "makecache", "--refresh", "--repo", s.Name, "--setopt=reposdir="+tmp, "--setopt="+s.Name+".skip_if_unavailable=0")
	return err
}

// trustKeys has rpm import keys. A copy of one that the keyring holds
// already lacks some of its packets, such as a renewal, a revocation or a
// subkey, or the keyring would not lack the key: rpm 4 keeps the copy it
// holds, so that copy goes first, and rpm imports the two merged, as rpm 6
// merges them itself. It returns a function that undoes it: the keys leave
// the keyring and the copies come back. A failed import undoes itself.
func trustKeys(c *resource.Ctx, kr rpmKeyring, keys []pgpKey) (func() error, error) {
	var stale []string
	var copies, imports []pgpKey
	for _, k := range keys {
		merged, had := k, false
		for _, ck := range kr.keys {
			if ck.Fingerprint != k.Fingerprint {
				continue
			}
			copies = append(copies, ck)
			m, err := mergePGPKeys(ck, merged)
			if err != nil {
				return nil, err
			}
			merged, had = m, true
		}
		imports = append(imports, merged)
		if !had {
			continue
		}
		c.Logf("the rpm keyring's copy of key %s lacks part of this one: replace it with the two merged", k.Fingerprint)
		for _, id := range kr.ids {
			if keyIDMatches(id, k.Fingerprint) && !slices.Contains(stale, id) {
				stale = append(stale, id)
			}
		}
	}
	restore := func() error {
		if len(copies) == 0 {
			return nil
		}
		c.Logf("rpm --import %s (the keyring's copies)", strings.Join(keyFingerprints(copies), " "))
		return importKeys(c, copies)
	}
	if err := kr.remove(c, stale); err != nil {
		return nil, errors.Join(err, restore())
	}
	c.Logf("rpm --import %s", strings.Join(keyFingerprints(keys), " "))
	err := importKeys(c, imports)
	after, lerr := readKeyring(c)
	if lerr != nil {
		return nil, errors.Join(err, lerr)
	}
	var added []string
	for _, id := range after.ids {
		if (!slices.Contains(kr.ids, id) || slices.Contains(stale, id)) && slices.ContainsFunc(keys, func(k pgpKey) bool { return keyIDMatches(id, k.Fingerprint) }) {
			added = append(added, id)
		}
	}
	undo := func() error { return errors.Join(after.remove(c, added), restore()) }
	if err != nil {
		return nil, errors.Join(err, undo())
	}
	return undo, nil
}

// importKeys has rpm import keys, written to a temporary file.
func importKeys(c *resource.Ctx, keys []pgpKey) error {
	text, err := armorPGPKeys(keys)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp("", "tend-dnf-repository-*.asc")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(text)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	_, err = c.Run(resource.Command{Name: "rpm", Args: []string{"--import", f.Name()}})
	return err
}

// writeRepoFiles writes the files whose content differs from cur, what
// Read observed. The directories it creates on the way stay at removal, as
// apt_repository's do.
func writeRepoFiles(s *DnfRepositorySpec, cur dnfRepoObserved) error {
	sums := map[string]string{s.keyPath(): cur.KeySHA256, s.repoPath(): cur.RepoSHA256}
	for _, f := range s.files() {
		if sums[f[0]] == sha256Hex([]byte(f[1])) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(f[0]), 0o755); err != nil {
			return err
		}
		if err := writeFile(f[0], []byte(f[1]), meta{Mode: "0644", Owner: "root", Group: "root"}, nil, ""); err != nil {
			return err
		}
	}
	return nil
}

// trustRecordPath is the trust record of repository name: the fingerprints
// of the keys tend has had the rpm keyring trust for it and has not taken
// out, the spec's and an earlier spec's that another repository's key file
// still holds, but none the keyring held without tend. Read shows those an
// earlier spec held, Update takes them out, and Delete every one: the key
// file cannot tell them, since a person may edit or remove it. It is a file
// of its own rather than the resource's data in state, which Read does not
// see and Update cannot change.
func trustRecordPath(c *resource.Ctx, name string) string {
	return filepath.Join(c.DataDir, "dnf_repository-"+name+".keys")
}

// readTrustRecord reads the trust record of repository name: none when
// there is no record.
func readTrustRecord(c *resource.Ctx, name string) ([]string, error) {
	b, err := os.ReadFile(trustRecordPath(c, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(b)), nil
}

// saveTrustRecord saves the trust record of repository name, readable by
// root alone; no key removes it.
func saveTrustRecord(c *resource.Ctx, name string, fps []string) error {
	if len(fps) == 0 {
		if err := os.Remove(trustRecordPath(c, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		return err
	}
	var b strings.Builder
	for _, fp := range fps {
		b.WriteString(fp + "\n")
	}
	self := meta{Mode: "0600", Owner: userName(uint32(os.Getuid())), Group: groupName(uint32(os.Getgid()))}
	return writeFile(trustRecordPath(c, name), []byte(b.String()), self, nil, "")
}

// tendKeys returns the fingerprints, sorted, in every repository's trust
// record: the keys tend had the rpm keyring trust and has not taken out.
func tendKeys(c *resource.Ctx) ([]string, error) {
	entries, err := os.ReadDir(c.DataDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var fps []string
	for _, e := range entries {
		name, prefixed := strings.CutPrefix(e.Name(), "dnf_repository-")
		name, suffixed := strings.CutSuffix(name, ".keys")
		if !prefixed || !suffixed || !e.Type().IsRegular() {
			continue
		}
		record, err := readTrustRecord(c, name)
		if err != nil {
			return nil, err
		}
		fps = append(fps, record...)
	}
	return union(fps, nil), nil
}

// union returns the strings of a and b, sorted, each once. Never nil.
func union(a, b []string) []string {
	out := append(append([]string{}, a...), b...)
	slices.Sort(out)
	return slices.Compact(out)
}

// rpmKeyring is the rpm keyring as rpm lists it.
type rpmKeyring struct {
	// ids name the keys as rpm lists them, in lowercase hex: the
	// fingerprint (rpm 6), or the last 8 hex digits of the key id (rpm 4).
	ids []string
	// keys are the keys as rpm holds them: a key renewed since rpm
	// imported it is there in the copy that expires earlier.
	keys []pgpKey
	// rpmkeys is set when rpmkeys --list works, from rpm 4.19 on; keys are
	// then removed with rpmkeys --delete, else with rpm -e.
	rpmkeys bool
}

// readKeyring lists the rpm keyring: with rpmkeys --list, or rpm -q
// gpg-pubkey where rpmkeys does not know --list (rpm 4.14 and 4.16); and
// reads the keys themselves out of their gpg-pubkey headers, which the
// rpmdb keyring every supported release uses keeps.
func readKeyring(c *resource.Ctx) (rpmKeyring, error) {
	var kr rpmKeyring
	out, err := c.Run(resource.Command{Name: "rpmkeys", Args: []string{"--list"}})
	switch {
	case err == nil:
		kr.ids, kr.rpmkeys = parseKeyIDs(out), true
	case !strings.Contains(out, "--list: unknown option"):
		return kr, err
	default:
		if out, err = queryPubkeys(c, "%{VERSION}\n"); err != nil {
			return kr, err
		}
		kr.ids = parseKeyIDs(out)
	}
	if out, err = queryPubkeys(c, "%{DESCRIPTION}\n"); err != nil {
		return kr, err
	}
	kr.keys = readPGPKeys(out)
	return kr, nil
}

// queryPubkeys runs rpm -q gpg-pubkey with the query format qf. No key at
// all is no output.
func queryPubkeys(c *resource.Ctx, qf string) (string, error) {
	out, err := c.Run(resource.Command{Name: "rpm", Args: []string{"-q", "gpg-pubkey", "--qf", qf}})
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && rpmNotInstalled(out, "gpg-pubkey") {
			return "", nil
		}
		return "", err
	}
	return out, nil
}

var hexDigits = regexp.MustCompile(`^[0-9a-f]+$`)

// parseKeyIDs reads the keyring ids out of rpmkeys --list, whose lines
// start with "<fingerprint> " (rpm 6) or "<8 hex>-<release>: " (rpm 4.19),
// or out of rpm -q gpg-pubkey's VERSION lines. The release is never used:
// for one key rpm 4.16 records the newest self-signature's date, rpm 4.19
// the key's creation. Other lines, such as warnings, are skipped.
func parseKeyIDs(out string) []string {
	var ids []string
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		id, _, _ := strings.Cut(strings.TrimSuffix(f[0], ":"), "-")
		id = strings.ToLower(id)
		if (len(id) == 8 || len(id) == 40 || len(id) == 64) && hexDigits.MatchString(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// keyIDMatches reports whether the keyring id names the key with
// fingerprint fp: the fingerprint itself, or the last 8 hex digits of its
// 64-bit key id, which is the end of a v4 fingerprint and the start of a
// v6 one.
func keyIDMatches(id, fp string) bool {
	id, fp = strings.ToUpper(id), strings.ToUpper(fp)
	switch {
	case id == fp:
		return true
	case len(id) != 8:
		return false
	case len(fp) == 40:
		return fp[32:] == id
	case len(fp) == 64:
		return fp[8:16] == id
	}
	return false
}

// listsKey reports whether one of the keyring ids names the key with
// fingerprint fp.
func listsKey(ids []string, fp string) bool {
	return slices.ContainsFunc(ids, func(id string) bool { return keyIDMatches(id, fp) })
}

// trustedKeys returns the fingerprints, sorted, of the spec's keys that
// have not expired at now and that the keyring holds in a copy holding
// every packet of the spec's (pgpCovers): rpm uses the copy it holds, so a
// renewal, a revocation or a new subkey reaches rpm only in that copy, and
// rpm 4.19 and later reject an expired key.
func trustedKeys(s *DnfRepositorySpec, keyring []pgpKey, now time.Time) []string {
	var trusted []pgpKey
	for _, k := range s.liveKeys(now) {
		if slices.ContainsFunc(keyring, func(c pgpKey) bool { return c.Fingerprint == k.Fingerprint && pgpCovers(c, k) }) {
			trusted = append(trusted, k)
		}
	}
	return keyFingerprints(trusted)
}

// keysToRemove returns the keyring ids, sorted, to delete with the keys
// whose fingerprints are fps: those the keyring lists (ids), but not those
// that another repository's key file holds (held).
func keysToRemove(fps, ids []string, held map[string]bool) []string {
	var out []string
	for _, id := range ids {
		if slices.ContainsFunc(fps, func(fp string) bool { return !held[fp] && keyIDMatches(id, fp) }) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// remove takes the keys named by ids out of the keyring. rpm waits for
// its own transaction lock.
func (k rpmKeyring) remove(c *resource.Ctx, ids []string) error {
	for _, id := range ids {
		c.Logf("remove key %s from the rpm keyring", id)
		cmd := resource.Command{Name: "rpm", Args: []string{"-e", "--allmatches", "gpg-pubkey-" + id}}
		if k.rpmkeys {
			cmd = resource.Command{Name: "rpmkeys", Args: []string{"--delete", id}}
		}
		if _, err := c.Run(cmd); err != nil {
			return err
		}
	}
	return nil
}

// repoDirs are the directories dnf 4 and dnf5 read .repo files from; the
// first holds the repositories tend writes. A var for tests.
var repoDirs = []string{"/etc/yum.repos.d", "/etc/yum/repos.d", "/etc/distro.repos.d", "/usr/share/dnf5/repos.d"}

// repoSection is one [id] section of a .repo file.
type repoSection struct {
	File    string
	ID      string
	GPGKeys []string
}

// scanRepos reads the sections of every .repo file in repoDirs: own are
// those of the repository name's own file, others those of the others.
func scanRepos(name string) (own, others []repoSection, err error) {
	ownFile := filepath.Join(evalDir(repoDirs[0]), name+".repo")
	seen := map[string]bool{}
	for _, dir := range repoDirs {
		dir = evalDir(dir)
		if seen[dir] {
			continue
		}
		seen[dir] = true
		files, err := filepath.Glob(filepath.Join(dir, "*.repo"))
		if err != nil {
			return nil, nil, err
		}
		for _, file := range files {
			content, err := os.ReadFile(file)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			if file == ownFile {
				own = parseRepoFile(file, string(content))
			} else {
				others = append(others, parseRepoFile(file, string(content))...)
			}
		}
	}
	return own, others, nil
}

// evalDir resolves the links in dir, so a directory reached by two names
// is read once; a directory that cannot be resolved stays as it is.
func evalDir(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	return dir
}

// parseRepoFile reads the sections of a .repo file and their gpgkey
// values, as dnf 4 and dnf5 read them: a line whose first character past
// any blanks is "[" starts a section, its id up to the first "]", whatever
// follows, such as a comment ("[id] # text"); a gpgkey value continues on
// the lines that start with a blank, and splits on blanks and commas.
func parseRepoFile(file, content string) []repoSection {
	var secs []repoSection
	inKey := false
	for line := range strings.Lines(content) {
		text := strings.TrimSpace(line)
		switch {
		case text == "":
			inKey = false
		case strings.HasPrefix(text, "#") || strings.HasPrefix(text, ";"):
		case strings.HasPrefix(text, "["):
			// dnf takes no section without its "]".
			if id, _, ok := strings.Cut(text[1:], "]"); ok {
				secs = append(secs, repoSection{File: file, ID: id})
			}
			inKey = false
		case line[0] == ' ' || line[0] == '\t':
			if inKey {
				last := &secs[len(secs)-1]
				last.GPGKeys = append(last.GPGKeys, splitKeyList(text)...)
			}
		default:
			k, v, _ := strings.Cut(text, "=")
			inKey = len(secs) > 0 && strings.TrimSpace(k) == "gpgkey"
			if inKey {
				last := &secs[len(secs)-1]
				last.GPGKeys = append(last.GPGKeys, splitKeyList(v)...)
			}
		}
	}
	return secs
}

func splitKeyList(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

// dnfVar is a dnf variable in a path: $releasever, ${basearch}.
var dnfVar = regexp.MustCompile(`\$(\{[A-Za-z0-9_]+\}|[A-Za-z0-9_]+)`)

// heldKeys returns the fingerprints of the keys in the key files that the
// .repo files other than the repository's own name as file:// gpgkeys,
// its own key file aside: tend replaces or removes that one. A variable in
// a path matches any text, as Fedora's
// RPM-GPG-KEY-fedora-$releasever-$basearch: matching too much only keeps
// keys. A file that holds no key tend can read is skipped.
func heldKeys(s *DnfRepositorySpec) (map[string]bool, error) {
	_, others, err := scanRepos(s.Name)
	if err != nil {
		return nil, err
	}
	return heldIn(s, others), nil
}

// heldIn is heldKeys over the sections of the other .repo files.
func heldIn(s *DnfRepositorySpec, others []repoSection) map[string]bool {
	held := map[string]bool{}
	for _, sec := range others {
		for _, k := range sec.GPGKeys {
			path, ok := strings.CutPrefix(k, "file://")
			if !ok || namesKeyFile(k, s.keyPath()) {
				continue
			}
			matches, _ := filepath.Glob(dnfVar.ReplaceAllString(path, "*"))
			for _, m := range matches {
				fps, err := keyringFingerprints(m)
				if err != nil {
					continue
				}
				for _, fp := range fps {
					held[fp] = true
				}
			}
		}
	}
	return held
}
