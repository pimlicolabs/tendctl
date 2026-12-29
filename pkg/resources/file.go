package resources

import (
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// FileSpec is a regular file with fixed content.
type FileSpec struct {
	Path    string `hcl:"path" json:"path" doc:"Absolute path of the file. Its parent directory must exist, unless absent is set."`
	Content string `hcl:"content,optional" json:"content,omitempty" doc:"The file's full content, as UTF-8 text. Use file() or templatefile() to read it from the config directory. With neither content nor content_base64, the file is empty. tend writes a new file in place of the old one, so another hard link to it keeps the old content: use a symbolic link, or a bind mount of its directory, instead."`
	Mode    string `hcl:"mode,optional" json:"mode,omitempty" doc:"Permissions as four octal digits. Default \"0644\"."`
	Owner   string `hcl:"owner,optional" json:"owner,omitempty" doc:"Owning user. Default \"root\"."`
	Group   string `hcl:"group,optional" json:"group,omitempty" doc:"Owning group. Default \"root\", on macOS \"wheel\"."`
	// ContentBase64 is decoded by Normalize: bytes() is what is written.
	ContentBase64 string `hcl:"content_base64,optional" json:"content_base64,omitempty" doc:"The file's full content, base64-encoded, for binary files: use filebase64() to read it from the config directory. Set content or content_base64, not both."`
	// Sensitive is not observed: it only hides the content in plans.
	Sensitive bool `hcl:"sensitive,optional" json:"sensitive,omitempty" doc:"Hide the content in plans: a change to the file, by this or another resource, shows as sensitive, without a diff, also in the plan that turns sensitive off. Set it for a secret that has no mark: a value marked as sensitive, such as a variable with sensitive = true, hides the file by itself."`
	// Validate is not observed: it guards writes and changes nothing.
	Validate string `hcl:"validate,optional" json:"validate,omitempty" doc:"Shell command that must accept new content before it replaces the file; %s in it is the path of the new content, as in \"visudo -cf %s\". Where not only root can write the directory, %s is a copy that has no files beside it: the guide on files, Files in users' homes, has the rules."`
	// Attributes has no omitempty: null (not managed) and [] (none set)
	// differ.
	Attributes []string `hcl:"attributes,optional" json:"attributes" doc:"Inode flags of Linux, as chattr sets them (macOS has none of them): any of \"immutable\", \"append_only\", \"nodump\" and \"noatime\". The file has exactly those listed, and [] clears them; omit it to leave them as they are. tend lifts immutable and append_only to change the file, then sets them again, and to remove it."`
	Absent     bool     `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure no file is at path: one that is there is deleted, whoever made it, and again if it comes back. A directory or symbolic link there is an error. Removing the resource then changes nothing."`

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

func (s *FileSpec) HostDefaults(family string) {
	if s.Group == "" && !s.Absent {
		s.Group = defaultGroup(family)
	}
}

func (s *FileSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.Absent {
		return absentExcludes(map[string]bool{
			"content": s.Content != "", "content_base64": s.ContentBase64 != "", "mode": s.Mode != "", "owner": s.Owner != "", "group": s.Group != "",
			"sensitive": s.Sensitive, "validate": s.Validate != "", "attributes": s.Attributes != nil,
		})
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
	var err error
	s.Attributes, err = checkAttributes(s.Attributes)
	return err
}

func (s *FileSpec) meta() meta { return meta{Mode: s.Mode, Owner: s.Owner, Group: s.Group} }

// fileObserved is empty when no file is there, which absent wants; what one
// that is to be deleted holds is not read.
type fileObserved struct {
	SHA256 string `json:"sha256,omitempty"`
	meta
	// Attributes is observed only when the spec manages them: absent, which
	// differs from [] (none set).
	Attributes []string `json:"attributes,omitzero"`
}

type fileImpl struct{}

// File manages a regular file.
var File = resource.Define[FileSpec, fileObserved, placed]("file",
	"A regular file with fixed content. Removing it deletes the file.",
	true, fileImpl{})

func (fileImpl) Systems() []string { return linuxAndMacOS }

func (fileImpl) ID(s *FileSpec) string { return s.Path }

func (fileImpl) Absent(s *FileSpec) bool { return s.Absent }

func (fileImpl) GivesContent(s *FileSpec) ([]byte, string) {
	if s.Absent {
		return nil, ""
	}
	return s.bytes(), "sha256"
}

func (fileImpl) OwnedFiles(_ *resource.Ctx, s *FileSpec) ([]string, error) {
	return []string{s.Path}, nil
}

func (fileImpl) Read(c *resource.Ctx, s *FileSpec) (fileObserved, bool, error) {
	if s.Attributes != nil {
		if err := attributesWork(); err != nil {
			return fileObserved{}, false, err
		}
	}
	if s.Absent {
		e, fi, err := unwanted(s.Path, aFile)
		if err != nil || e == nil {
			return fileObserved{}, err == nil, err
		}
		defer e.Close()
		return fileObserved{meta: statMeta(fi)}, true, nil
	}
	f, fi, err := openRegular(s.Path)
	if err != nil || f == nil {
		return fileObserved{}, false, err
	}
	defer f.Close()
	sum, err := sha256Of(f)
	if err != nil {
		return fileObserved{}, false, err
	}
	o := fileObserved{SHA256: sum, meta: statMeta(fi)}
	if s.Attributes != nil {
		if o.Attributes, err = readAttributes(f); err != nil {
			return fileObserved{}, false, err
		}
	}
	return o, true, nil
}

func (fileImpl) Desired(c *resource.Ctx, s *FileSpec) (fileObserved, error) {
	if s.Absent {
		return fileObserved{}, nil
	}
	return fileObserved{SHA256: sha256Hex(s.bytes()), meta: s.meta(), Attributes: s.Attributes}, nil
}

func (fileImpl) Preview(c *resource.Ctx, s *FileSpec) (resource.Preview, error) {
	if s.Absent || ignored(c, "sha256") {
		return resource.Preview{}, nil
	}
	// What is at the path now; nothing when it is absent or not a regular
	// file (another resource type's path, deleted before this is created).
	var current []byte
	if fi, err := lstat(s.Path); err != nil {
		return resource.Preview{}, err
	} else if fi != nil && fi.Mode().IsRegular() {
		if current, _, err = readText(s.Path); err != nil {
			return resource.Preview{}, err
		}
	}
	return textPreview(s.Path, current, s.bytes(), hides(c, s.Sensitive, s.Path)), nil
}

// SecretPaths: a sensitive file's content stays out of every plan, also of
// another resource's diff of the file.
func (fileImpl) SecretPaths(c *resource.Ctx, s *FileSpec) []string {
	if !s.Sensitive {
		return nil
	}
	return followLinks(s.Path)
}

func (fileImpl) Create(c *resource.Ctx, s *FileSpec, _ *fileObserved) (placed, error) {
	if s.Absent {
		return s.clear(c)
	}
	if err := checkParent(s.Path); err != nil {
		return placed{}, err
	}
	e, err := walkTo(s.Path)
	if err != nil {
		return placed{}, err
	}
	defer e.Close()
	return e.placed(), concealOutput(c, s.Path, e.write(s.Path, s.bytes(), s.meta(), s.Attributes, s.Validate))
}

// clear deletes the file at the path of an absent one.
func (s *FileSpec) clear(c *resource.Ctx) (placed, error) {
	was, _ := c.Applied.(*FileSpec)
	return clearPath(c, s.Path, aFile, was != nil && was.Attributes != nil, (*entry).remove)
}

func (fileImpl) Update(c *resource.Ctx, s *FileSpec, current fileObserved, _ placed) error {
	if s.Absent {
		_, err := s.clear(c)
		return err
	}
	live, err := openLive(s.Path)
	if err != nil {
		return err
	}
	defer live.Close()
	m, err := live.keep(c, s.meta())
	if err != nil {
		return err
	}
	attrs := s.Attributes
	if attrs != nil && ignored(c, "attributes") {
		if attrs, err = readAttributes(live.f); err != nil {
			return err
		}
	}
	if current.SHA256 == sha256Hex(s.bytes()) {
		if done, err := setMeta(s.Path, m, attrs); done || err != nil {
			return err
		}
		if ignored(c, "sha256") {
			if sum, err := sha256Of(live.f); err != nil {
				return err
			} else if sum != current.SHA256 {
				return live.rewrite(s.Path, m, attrs)
			}
		}
	}
	return concealOutput(c, s.Path, writeFile(s.Path, s.bytes(), m, attrs, s.Validate))
}

// liveFile is a regular file about to be updated, as it is on the host. What
// the lifecycle ignores of it and is written along with the rest is taken from
// the file. Nothing else is: its owner can have changed it since the update
// read it, and may be about to lose it.
type liveFile struct {
	e  *entry
	f  *os.File
	fi os.FileInfo
}

func openLive(path string) (*liveFile, error) {
	e, err := walkTo(path)
	if err != nil {
		return nil, err
	}
	l := &liveFile{e: e}
	if l.f, err = e.open(); err == nil && l.f != nil {
		l.fi, err = l.f.Stat()
	}
	if err == nil && (l.fi == nil || !l.fi.Mode().IsRegular()) {
		err = fmt.Errorf("%s is no longer a regular file", path)
	}
	if err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func (l *liveFile) Close() {
	if l.f != nil {
		l.f.Close()
	}
	l.e.Close()
}

// keep is want, with the file's own value of each field that is ignored.
// Setuid and setgid bits that a user gave their file do not stay on one that
// gets another owner or group, as chown clears them: they would let that user
// act as the new one.
func (l *liveFile) keep(c *resource.Ctx, want meta) (meta, error) {
	m := want.keep(c, statMeta(l.fi))
	if m == want {
		return m, nil
	}
	uid, gid, err := lookupIDs(m.Owner, m.Group)
	if err != nil {
		return meta{}, err
	}
	if m.Mode != want.Mode || m.Group != want.Group {
		if err := l.refuseOthers(uid); err != nil {
			return meta{}, err
		}
	}
	if st := statOf(l.fi); m.Mode != want.Mode && st.Uid != 0 && (int(st.Uid) != uid || int(st.Gid) != gid) {
		m.Mode = modeString(l.fi.Mode() &^ (os.ModeSetuid | os.ModeSetgid))
	}
	return m, nil
}

// rewrite replaces the file at path with one that has its content, which was
// changed by hand and is ignored: it is not new content to validate.
func (l *liveFile) rewrite(path string, m meta, attrs []string) error {
	uid, _, err := lookupIDs(m.Owner, m.Group)
	if err != nil {
		return err
	}
	if err := l.refuseOthers(uid); err != nil {
		return err
	}
	if _, err := l.f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return l.e.replace(path, l.f, m, attrs, func(*entry) error { return nil })
}

// refuseOthers is an error when the file is another user's than root and its
// new owner, uid, and someone besides root could have put it there: what it
// has may then be that user's choice, not a change made by hand to keep.
func (l *liveFile) refuseOthers(uid int) error {
	owner := statOf(l.fi).Uid
	if l.e.movable == "" || owner == 0 || int(owner) == uid {
		return nil
	}
	return fmt.Errorf("%s is %s's, and not only root could have put it there (%s): tend does not keep what ignore_changes lists of it; remove it, or change its owner to %s by hand",
		l.e.path, userName(owner), l.e.movable, userName(uint32(uid)))
}

// setMeta gives the regular file at path its owner, group, mode and
// attributes. done is false when the file is another user's than root and its
// new owner: it stays as it is, to be replaced. That user may hold it open or
// mapped, and would go on writing it once it is, say, root's and setuid.
func setMeta(path string, m meta, attrs []string) (done bool, err error) {
	f, fi, err := openRegular(path)
	if err != nil {
		return false, err
	}
	if f == nil {
		return false, fmt.Errorf("%s does not exist", path)
	}
	defer f.Close()
	uid, _, err := lookupIDs(m.Owner, m.Group)
	if err != nil {
		return false, err
	}
	if owner := int(statOf(fi).Uid); owner != 0 && owner != uid {
		return false, nil
	}
	return true, withAttributes(f, attrs, func() error { return applyMeta(f, m) })
}

// Delete has nothing to delete when absent.
func (fileImpl) Delete(c *resource.Ctx, s *FileSpec, d placed) error {
	if s.Absent || leftToAnother(c, d.name(s.Path)) {
		return nil
	}
	e, err := d.reach(c, s.Path, "regular file", os.FileMode.IsRegular)
	if err != nil || e == nil {
		return err
	}
	defer e.Close()
	return e.removeUnlocked(s.Attributes != nil, e.remove)
}
