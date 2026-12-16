package resources

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// AptRepositorySpec is a third-party apt repository with its signing key.
type AptRepositorySpec struct {
	Name       string   `hcl:"name" json:"name" doc:"Names the files: /etc/apt/sources.list.d/<name>.sources and /etc/apt/keyrings/<name>.asc."`
	URI        string   `hcl:"uri" json:"uri" doc:"Repository URL."`
	Suite      string   `hcl:"suite" json:"suite" doc:"Suite, such as host.os.codename or \"stable\"."`
	Components []string `hcl:"components,optional" json:"components" doc:"Components. Default [\"main\"]."`
	Key        string   `hcl:"key" json:"key" doc:"The ASCII-armored signing key. Keep it in the config, with file(), so it is pinned and reviewed."`
}

func (s *AptRepositorySpec) Normalize() error {
	if s.Name == "" || strings.ContainsAny(s.Name, "/ .") {
		return fmt.Errorf("name %q must be a plain name, such as \"docker\"", s.Name)
	}
	if !strings.Contains(s.URI, "://") {
		return fmt.Errorf("uri %q must be a URL", s.URI)
	}
	if s.Suite == "" {
		return errors.New("suite must not be empty")
	}
	if len(s.Components) == 0 {
		s.Components = []string{"main"}
	}
	if !strings.Contains(s.Key, "-----BEGIN PGP PUBLIC KEY BLOCK-----") {
		return errors.New("key must be an ASCII-armored public key; convert a binary key with gpg --enarmor or gpg --export --armor")
	}
	return nil
}

func (s *AptRepositorySpec) keyPath() string {
	return filepath.Join("/etc/apt/keyrings", s.Name+".asc")
}

func (s *AptRepositorySpec) sourcesPath() string {
	return filepath.Join("/etc/apt/sources.list.d", s.Name+".sources")
}

// sources renders the deb822 source. Architectures is the host's, so apt
// does not look for packages of foreign architectures the repository lacks.
func (s *AptRepositorySpec) sources() string {
	return fmt.Sprintf("Types: deb\nURIs: %s\nSuites: %s\nComponents: %s\nArchitectures: %s\nSigned-By: %s\n",
		s.URI, s.Suite, strings.Join(s.Components, " "), runtime.GOARCH, s.keyPath())
}

func (s *AptRepositorySpec) files() map[string]string {
	return map[string]string{s.keyPath(): s.Key, s.sourcesPath(): s.sources()}
}

type repoObserved struct {
	KeySHA256     string `json:"key_sha256"`
	SourcesSHA256 string `json:"sources_sha256"`
	// Duplicates are other source files that define only this repository,
	// such as one an earlier tool wrote. apt refuses to read any source when
	// two definitions of a repository disagree, so they are removed.
	Duplicates []string `json:"duplicates,omitempty"`
}

type repoData struct {
	// Backups maps each file that existed before tend wrote or removed it
	// to its backup: tend's own files that it adopted, and duplicates it
	// removed. Files not listed were created by tend.
	Backups map[string]string `json:"backups,omitempty"`
}

const sourcesDir = "/etc/apt/sources.list.d"

type repoImpl struct{}

// AptRepository manages an apt repository source and its key.
var AptRepository = resource.Define[AptRepositorySpec, repoObserved, repoData]("apt_repository",
	"A third-party apt repository: a deb822 source pinned to its signing key. Changing it refreshes the package lists; apt_package resources that refer to it install from it. Removing it deletes its files, or restores the ones that existed before.",
	false, repoImpl{})

func (repoImpl) ID(s *AptRepositorySpec) string { return s.Name }

func (repoImpl) Read(c *resource.Ctx, s *AptRepositorySpec) (repoObserved, bool, error) {
	var o repoObserved
	exists := false
	for path, sum := range map[string]*string{s.keyPath(): &o.KeySHA256, s.sourcesPath(): &o.SourcesSHA256} {
		v, err := sha256File(path)
		switch {
		case err == nil:
			*sum, exists = v, true
		case !errors.Is(err, os.ErrNotExist):
			return o, false, err
		}
	}
	dups, err := duplicates(s)
	if err != nil {
		return o, false, err
	}
	o.Duplicates = dups
	// Another file defining the repository means it is there already: tend
	// adopts it, and removing it from the config restores that file.
	return o, exists || len(dups) > 0, nil
}

// duplicates lists the files in sources.list.d, besides this repository's
// own, whose every source is this repository's URI.
func duplicates(s *AptRepositorySpec) ([]string, error) {
	entries, err := os.ReadDir(sourcesDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		path := filepath.Join(sourcesDir, e.Name())
		if path == s.sourcesPath() || !e.Type().IsRegular() {
			continue
		}
		ext := filepath.Ext(e.Name())
		if ext != ".list" && ext != ".sources" {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		uris := sourceURIs(string(raw), ext)
		if len(uris) == 0 {
			continue
		}
		only := true
		for _, u := range uris {
			if normalizeURI(u) != normalizeURI(s.URI) {
				only = false
				break
			}
		}
		if only {
			out = append(out, path)
		}
	}
	return out, nil
}

// sourceURIs returns the repository URIs a sources file defines: the URI
// of each "deb"/"deb-src" line of a .list, or each URIs field of a deb822
// .sources.
func sourceURIs(content, ext string) []string {
	var uris []string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if ext == ".sources" {
			if v, ok := strings.CutPrefix(line, "URIs:"); ok {
				uris = append(uris, strings.Fields(v)...)
			}
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 || (f[0] != "deb" && f[0] != "deb-src") {
			continue
		}
		f = f[1:]
		if strings.HasPrefix(f[0], "[") { // options, such as [signed-by=...]
			for len(f) > 0 && !strings.HasSuffix(f[0], "]") {
				f = f[1:]
			}
			if len(f) > 0 {
				f = f[1:]
			}
		}
		if len(f) > 0 {
			uris = append(uris, f[0])
		}
	}
	return uris
}

func normalizeURI(u string) string { return strings.TrimSuffix(u, "/") }

func (repoImpl) Desired(c *resource.Ctx, s *AptRepositorySpec) (repoObserved, error) {
	return repoObserved{KeySHA256: sha256Hex([]byte(s.Key)), SourcesSHA256: sha256Hex([]byte(s.sources()))}, nil
}

func (repoImpl) Create(c *resource.Ctx, s *AptRepositorySpec, existing *repoObserved) (repoData, error) {
	d := repoData{Backups: map[string]string{}}
	for path := range s.files() {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		b, err := copyToBackup(c, path)
		if err != nil {
			return d, err
		}
		d.Backups[path] = b
	}
	dups, err := duplicates(s)
	if err != nil {
		return d, err
	}
	for _, path := range dups {
		b, err := copyToBackup(c, path)
		if err != nil {
			return d, err
		}
		d.Backups[path] = b
	}
	if want, err := (repoImpl{}).Desired(c, s); err == nil && existing != nil && existing.KeySHA256 == want.KeySHA256 &&
		existing.SourcesSHA256 == want.SourcesSHA256 && len(dups) == 0 {
		return d, nil // already as specified
	}
	return d, writeRepo(c, s, dups)
}

// Update removes duplicates that appeared since tend took the repository
// over without keeping them: the files tend owns already define it.
func (repoImpl) Update(c *resource.Ctx, s *AptRepositorySpec, current repoObserved, _ repoData) error {
	return writeRepo(c, s, current.Duplicates)
}

func writeRepo(c *resource.Ctx, s *AptRepositorySpec, dups []string) error {
	for _, dir := range []string{"/etc/apt/keyrings", sourcesDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	for _, path := range dups {
		c.Logf("remove %s, a duplicate definition of %s", path, s.URI)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for path, content := range s.files() {
		if err := writeFile(path, []byte(content), meta{Mode: "0644", Owner: "root", Group: "root"}, ""); err != nil {
			return err
		}
	}
	return aptUpdate(c, true)
}

func (repoImpl) Delete(c *resource.Ctx, s *AptRepositorySpec, _ state.Ownership, d repoData) error {
	for path := range s.files() {
		if _, ok := d.Backups[path]; ok {
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	// What was there before: adopted files and removed duplicates.
	for path, b := range d.Backups {
		if err := restoreBackup(b, path); err != nil {
			return err
		}
	}
	return nil
}
