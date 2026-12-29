package resources

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// AptRepositorySpec is a third-party apt repository with its signing key.
type AptRepositorySpec struct {
	Name       string   `hcl:"name" json:"name" doc:"Names the files: /etc/apt/sources.list.d/<name>.sources and /etc/apt/keyrings/<name>.asc. Renaming a repository fails with lifecycle { on_remove = \"forget\" }: apt refuses the old and the new source side by side."`
	URL        string   `hcl:"url" json:"url" doc:"Repository URL. A password or token in it is not recommended: every user of the host can read it in the .sources file. Put it in a file in /etc/apt/auth.conf.d with mode 0600."`
	Suite      string   `hcl:"suite" json:"suite" doc:"Suite, such as host.os.codename or \"stable\"."`
	Components []string `hcl:"components,optional" json:"components" doc:"Components. Default [\"main\"]."`
	Key        string   `hcl:"key" json:"key" doc:"The ASCII-armored signing key. Keep it in the config, with file(), so it is pinned and reviewed."`
}

func (s *AptRepositorySpec) Normalize() error {
	if s.Name == "" || strings.ContainsAny(s.Name, "/ .") {
		return fmt.Errorf("name %q must be a plain name, such as \"docker\"", s.Name)
	}
	if !strings.Contains(s.URL, "://") {
		return fmt.Errorf("url %q must be a URL", s.URL)
	}
	if s.Suite == "" {
		return errors.New("suite must not be empty")
	}
	if len(s.Components) == 0 {
		s.Components = []string{"main"}
	}
	_, err := parsePGPKeys(s.Key)
	return err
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
		s.URL, s.Suite, strings.Join(s.Components, " "), runtime.GOARCH, s.keyPath())
}

func (s *AptRepositorySpec) files() map[string]string {
	return map[string]string{s.keyPath(): s.Key, s.sourcesPath(): s.sources()}
}

type repoObserved struct {
	KeySHA256     string `json:"key_sha256"`
	SourcesSHA256 string `json:"sources_sha256"`
}

type repoImpl struct{}

// AptRepository manages an apt repository source and its key.
var AptRepository = resource.Define[AptRepositorySpec, repoObserved, struct{}]("apt_repository",
	"A third-party apt repository: a deb822 source pinned to its signing key. Changing it refreshes the package lists, and fails, changing nothing, when apt cannot download the repository's; apt_package resources that refer to it install from it. Removing it deletes the source and the key, and leaves the packages installed from it.",
	false, repoImpl{})

func (repoImpl) ID(s *AptRepositorySpec) string { return s.Name }

// DeleteBeforeReplace: apt fails while two sources give one repository
// different keys, as the old and the new name's do.
func (repoImpl) DeleteBeforeReplace() {}

// OwnedFiles keeps the repository's files a purging directory would
// otherwise delete.
func (repoImpl) OwnedFiles(c *resource.Ctx, s *AptRepositorySpec) ([]string, error) {
	return []string{s.sourcesPath(), s.keyPath()}, nil
}

func (repoImpl) Read(c *resource.Ctx, s *AptRepositorySpec) (repoObserved, bool, error) {
	if err := requireFamily("apt_repository", "debian"); err != nil {
		return repoObserved{}, false, err
	}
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

func (repoImpl) Create(c *resource.Ctx, s *AptRepositorySpec, existing *repoObserved) (struct{}, error) {
	if want, err := (repoImpl{}).Desired(c, s); err != nil || existing != nil && *existing == want {
		return struct{}{}, err
	}
	return struct{}{}, writeRepo(c, s, s.files())
}

// Update writes only the file that differs: the other one may be a changed
// one that the lifecycle ignores.
func (i repoImpl) Update(c *resource.Ctx, s *AptRepositorySpec, current repoObserved, _ struct{}) error {
	want, err := i.Desired(c, s)
	if err != nil {
		return err
	}
	files := s.files()
	if current.KeySHA256 == want.KeySHA256 {
		delete(files, s.keyPath())
	}
	if current.SourcesSHA256 == want.SourcesSHA256 {
		delete(files, s.sourcesPath())
	}
	return writeRepo(c, s, files)
}

// writeRepo writes files, those of the repository's that are to change by
// path, and refreshes the package lists. When that
// fails, the files are as they were: a source apt cannot use fails every
// apt-get update on the host, and the next plan would find the files as
// specified, as if they had worked.
func writeRepo(c *resource.Ctx, s *AptRepositorySpec, files map[string]string) (err error) {
	for _, dir := range []string{"/etc/apt/keyrings", "/etc/apt/sources.list.d"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	write := func(path string, content []byte) error {
		return writeFile(path, content, meta{Mode: "0644", Owner: "root", Group: "root"}, nil, "")
	}
	for path, content := range files {
		before, rerr := os.ReadFile(path)
		if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		}
		defer func() {
			switch {
			case err == nil:
			case rerr != nil:
				err = errors.Join(err, removeFile(path))
			default:
				err = errors.Join(err, write(path, before))
			}
		}()
		if err := write(path, []byte(content)); err != nil {
			return err
		}
	}
	if err := aptReach(c, s); err != nil {
		return err
	}
	return aptUpdate(c, true)
}

// aptReach refreshes the package lists of the repository alone, and fails
// when apt cannot download them. A plain apt-get update only warns when a
// host name does not resolve, a connection fails or a certificate cannot be
// checked, and goes on with old lists or none: packages would then come from
// the distribution's repositories. Those of other repositories that cannot
// be reached are not this one's trouble.
func aptReach(c *resource.Ctx, s *AptRepositorySpec) error {
	_, err := aptGet(c, "update", "-q",
		"-o", "APT::Update::Error-Mode=any",
		"-o", "Dir::Etc::sourcelist="+s.sourcesPath(), "-o", "Dir::Etc::sourceparts=-",
		// The lists of the other repositories stay.
		"-o", "APT::Get::List-Cleanup=0")
	return err
}

// Delete removes the source before the key it names: apt fails on a source
// without its key. A file that another resource in the config manages by now
// stays.
func (repoImpl) Delete(c *resource.Ctx, s *AptRepositorySpec, _ struct{}) error {
	for _, path := range []string{s.sourcesPath(), s.keyPath()} {
		if staying(c, path) {
			continue
		}
		if err := removeFile(path); err != nil {
			return err
		}
	}
	return nil
}
