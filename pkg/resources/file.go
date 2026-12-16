package resources

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	udiff "github.com/aymanbagabas/go-udiff"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// FileSpec is a regular file with fixed content.
type FileSpec struct {
	Path    string `hcl:"path" json:"path" doc:"Absolute path of the file. Its parent directory must exist."`
	Content string `hcl:"content" json:"content" doc:"The file's full content. Use file() or templatefile() to read it from the config directory."`
	Mode    string `hcl:"mode,optional" json:"mode,omitempty" doc:"Permissions as four octal digits. Default \"0644\"."`
	Owner   string `hcl:"owner,optional" json:"owner,omitempty" doc:"Owning user. Default \"root\"."`
	Group   string `hcl:"group,optional" json:"group,omitempty" doc:"Owning group. Default \"root\"."`
	// Sensitive is not observed: it only hides the content in plans.
	Sensitive bool `hcl:"sensitive,optional" json:"sensitive,omitempty" doc:"Hide the content in plans: a change shows as sensitive, without a diff. Set it on files that hold secrets."`
	// Validate is not observed: it guards writes and changes nothing.
	Validate string `hcl:"validate,optional" json:"validate,omitempty" doc:"Shell command that must accept new content before it replaces the file; %s in it is the path of the new content, as in \"visudo -cf %s\"."`
}

func (s *FileSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.Validate != "" && !strings.Contains(s.Validate, "%s") {
		return fmt.Errorf("validate must contain %%s, the path of the content to check")
	}
	m := s.meta()
	if err := checkMeta(&m, "0644"); err != nil {
		return err
	}
	s.Mode, s.Owner, s.Group = m.Mode, m.Owner, m.Group
	return nil
}

func (s *FileSpec) meta() meta { return meta{Mode: s.Mode, Owner: s.Owner, Group: s.Group} }

type fileObserved struct {
	SHA256 string `json:"sha256"`
	meta
}

type fileData struct {
	// Backup holds the original content of an adopted file.
	Backup string `json:"backup,omitempty"`
	// Original is the adopted file's metadata.
	Original *meta `json:"original,omitempty"`
}

type fileImpl struct{}

// File manages a regular file.
var File = resource.Define[FileSpec, fileObserved, fileData]("file",
	"A regular file with fixed content. Removing it deletes the file, or restores the original if the file existed before tend managed it.",
	true, fileImpl{})

func (fileImpl) ID(s *FileSpec) string { return s.Path }

func (fileImpl) Read(c *resource.Ctx, s *FileSpec) (fileObserved, bool, error) {
	fi, err := lstat(s.Path)
	if err != nil || fi == nil {
		return fileObserved{}, false, err
	}
	if !fi.Mode().IsRegular() {
		return fileObserved{}, false, fmt.Errorf("%s exists but is not a regular file", s.Path)
	}
	sum, err := sha256File(s.Path)
	if err != nil {
		return fileObserved{}, false, err
	}
	return fileObserved{SHA256: sum, meta: statMeta(fi)}, true, nil
}

func (fileImpl) Desired(c *resource.Ctx, s *FileSpec) (fileObserved, error) {
	return fileObserved{SHA256: sha256Hex([]byte(s.Content)), meta: s.meta()}, nil
}

// maxDiffSize is the largest content a plan shows a diff of.
const maxDiffSize = 256 << 10

func (fileImpl) Preview(c *resource.Ctx, s *FileSpec) (resource.Preview, error) {
	// What is at the path now; nothing when it is absent or not a regular
	// file (another resource type's path, deleted before this is created).
	var current []byte
	if fi, err := lstat(s.Path); err != nil {
		return resource.Preview{}, err
	} else if fi != nil && fi.Mode().IsRegular() {
		if current, err = os.ReadFile(s.Path); err != nil {
			return resource.Preview{}, err
		}
	}
	if string(current) == s.Content {
		return resource.Preview{}, nil
	}
	if s.Sensitive {
		return resource.Preview{Sensitive: true}, nil
	}
	if !isText(current) || !isText([]byte(s.Content)) {
		return resource.Preview{}, nil
	}
	return resource.Preview{TextDiff: udiff.Unified(s.Path, s.Path, string(current), s.Content)}, nil
}

// isText reports whether content is small UTF-8 text without NUL bytes.
func isText(b []byte) bool {
	return len(b) <= maxDiffSize && utf8.Valid(b) && !bytes.Contains(b, []byte{0})
}

func (fileImpl) Create(c *resource.Ctx, s *FileSpec, existing *fileObserved) (fileData, error) {
	var d fileData
	if existing != nil {
		original, err := os.ReadFile(s.Path)
		if err != nil {
			return d, err
		}
		if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
			return d, err
		}
		d.Backup = backupPath(c, s.Path)
		if err := os.WriteFile(d.Backup, original, 0o600); err != nil {
			return d, fmt.Errorf("back up %s: %w", s.Path, err)
		}
		m := existing.meta
		d.Original = &m
	}
	return d, writeFile(s.Path, []byte(s.Content), s.meta(), s.Validate)
}

func (fileImpl) Update(c *resource.Ctx, s *FileSpec, current fileObserved, _ fileData) error {
	if current.SHA256 != sha256Hex([]byte(s.Content)) {
		return writeFile(s.Path, []byte(s.Content), s.meta(), s.Validate)
	}
	return applyMeta(s.Path, s.meta())
}

func (fileImpl) Delete(c *resource.Ctx, s *FileSpec, own state.Ownership, d fileData) error {
	if own == state.Adopted && d.Backup != "" {
		original, err := os.ReadFile(d.Backup)
		if err != nil {
			return fmt.Errorf("read backup: %w", err)
		}
		if err := writeFile(s.Path, original, *d.Original, ""); err != nil {
			return err
		}
		return os.Remove(d.Backup)
	}
	if err := os.Remove(s.Path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
