package resources

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// FileSpec is a regular file with fixed content.
type FileSpec struct {
	Path    string `hcl:"path" json:"path" doc:"Absolute path of the file. Its parent directory must exist."`
	Content string `hcl:"content,optional" json:"content,omitempty" doc:"The file's full content, as UTF-8 text. Use file() or templatefile() to read it from the config directory. With neither content nor content_base64, the file is empty."`
	Mode    string `hcl:"mode,optional" json:"mode,omitempty" doc:"Permissions as four octal digits. Default \"0644\"."`
	Owner   string `hcl:"owner,optional" json:"owner,omitempty" doc:"Owning user. Default \"root\"."`
	Group   string `hcl:"group,optional" json:"group,omitempty" doc:"Owning group. Default \"root\"."`
	// ContentBase64 is decoded by Normalize: bytes() is what is written.
	ContentBase64 string `hcl:"content_base64,optional" json:"content_base64,omitempty" doc:"The file's full content, base64-encoded, for binary files: use filebase64() to read it from the config directory. Set content or content_base64, not both."`
	// Sensitive is not observed: it only hides the content in plans.
	Sensitive bool `hcl:"sensitive,optional" json:"sensitive,omitempty" doc:"Hide the content in plans: a change to the file, by this or another resource, shows as sensitive, without a diff, also in the plan that turns sensitive off. Set it on files that hold secrets."`
	// Validate is not observed: it guards writes and changes nothing.
	Validate string `hcl:"validate,optional" json:"validate,omitempty" doc:"Shell command that must accept new content before it replaces the file; %s in it is the path of the new content, as in \"visudo -cf %s\"."`

	// decoded holds content_base64's bytes, set by Normalize.
	decoded []byte
}

// bytes returns the content to write.
func (s *FileSpec) bytes() []byte {
	if s.ContentBase64 != "" {
		return s.decoded
	}
	return []byte(s.Content)
}

func (s *FileSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.Content != "" && s.ContentBase64 != "" {
		return fmt.Errorf("set content or content_base64, not both")
	}
	if s.ContentBase64 != "" {
		b, err := base64.StdEncoding.DecodeString(s.ContentBase64)
		if err != nil {
			return fmt.Errorf("content_base64 is not valid base64: %w", err)
		}
		s.decoded = b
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
	return fileObserved{SHA256: sha256Hex(s.bytes()), meta: s.meta()}, nil
}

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
	return textPreview(s.Path, current, s.bytes(), s.Sensitive || hidden(c, s.Path)), nil
}

// SecretPaths: a sensitive file's content stays out of every plan, also of
// another resource's diff of the file.
func (fileImpl) SecretPaths(c *resource.Ctx, s *FileSpec) []string {
	if !s.Sensitive {
		return nil
	}
	return followLinks(s.Path)
}

func (fileImpl) Create(c *resource.Ctx, s *FileSpec, existing *fileObserved) (fileData, error) {
	var d fileData
	if err := checkParent(s.Path); err != nil {
		return d, err
	}
	if existing != nil {
		// A file locked by hand is refused before anything is taken.
		if err := refuseLocked(s.Path, filepath.Dir(s.Path)); err != nil {
			return d, err
		}
		original, err := os.ReadFile(s.Path)
		if err != nil {
			return d, err
		}
		if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
			return d, err
		}
		d.Backup = backupPath(c, s.Path, s.Path)
		if err := os.WriteFile(d.Backup, original, 0o600); err != nil {
			return d, fmt.Errorf("back up %s: %w", s.Path, err)
		}
		m := existing.meta
		d.Original = &m
	}
	return d, writeFile(s.Path, s.bytes(), s.meta(), nil, s.Validate)
}

func (fileImpl) Update(c *resource.Ctx, s *FileSpec, current fileObserved, _ fileData) error {
	if current.SHA256 != sha256Hex(s.bytes()) {
		return writeFile(s.Path, s.bytes(), s.meta(), nil, s.Validate)
	}
	return applyMeta(s.Path, s.meta())
}

func (fileImpl) Delete(c *resource.Ctx, s *FileSpec, own state.Ownership, d fileData) error {
	if own == state.Adopted && d.Backup != "" {
		original, err := os.ReadFile(d.Backup)
		if err != nil {
			return fmt.Errorf("read backup: %w", err)
		}
		if err := writeFile(s.Path, original, *d.Original, nil, ""); err != nil {
			return err
		}
		return os.Remove(d.Backup)
	}
	return removeFile(s.Path)
}
