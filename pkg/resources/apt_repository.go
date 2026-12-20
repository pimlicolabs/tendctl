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
}

type repoData struct {
	// Backups maps each file that existed before tend wrote it to its
	// backup; files not listed were created by tend.
	Backups map[string]string `json:"backups,omitempty"`
}

type repoImpl struct{}

// AptRepository manages an apt repository source and its key.
var AptRepository = resource.Define[AptRepositorySpec, repoObserved, repoData]("apt_repository",
	"A third-party apt repository: a deb822 source pinned to its signing key. Changing it refreshes the package lists; apt_package resources that refer to it install from it. Removing it deletes its files, or restores the ones that existed before.",
	false, repoImpl{})

func (repoImpl) ID(s *AptRepositorySpec) string { return s.Name }

// ManagedPaths keeps the repository's files a purging directory would
// otherwise delete.
func (repoImpl) ManagedPaths(c *resource.Ctx, s *AptRepositorySpec) ([]string, error) {
	return []string{s.sourcesPath(), s.keyPath()}, nil
}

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
	return o, exists, nil
}

func (repoImpl) Desired(c *resource.Ctx, s *AptRepositorySpec) (repoObserved, error) {
	return repoObserved{KeySHA256: sha256Hex([]byte(s.Key)), SourcesSHA256: sha256Hex([]byte(s.sources()))}, nil
}

func (repoImpl) Create(c *resource.Ctx, s *AptRepositorySpec, existing *repoObserved) (repoData, error) {
	d := repoData{Backups: map[string]string{}}
	for path := range s.files() {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		b, err := copyToBackup(c, path, path)
		if err != nil {
			return d, err
		}
		d.Backups[path] = b
	}
	if want, err := (repoImpl{}).Desired(c, s); err == nil && existing != nil && *existing == want {
		return d, nil // already as specified
	}
	return d, writeRepo(c, s)
}

func (repoImpl) Update(c *resource.Ctx, s *AptRepositorySpec, _ repoObserved, _ repoData) error {
	return writeRepo(c, s)
}

func writeRepo(c *resource.Ctx, s *AptRepositorySpec) error {
	for _, dir := range []string{"/etc/apt/keyrings", "/etc/apt/sources.list.d"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	for path, content := range s.files() {
		if err := writeFile(path, []byte(content), meta{Mode: "0644", Owner: "root", Group: "root"}, nil, ""); err != nil {
			return err
		}
	}
	return aptUpdate(c, true)
}

func (repoImpl) Delete(c *resource.Ctx, s *AptRepositorySpec, _ state.Ownership, d repoData) error {
	for path := range s.files() {
		if b, ok := d.Backups[path]; ok {
			if err := restoreBackup(b, path); err != nil {
				return err
			}
			continue
		}
		if err := removeFile(path); err != nil {
			return err
		}
	}
	return nil
}
