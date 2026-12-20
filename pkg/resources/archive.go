package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// ArchiveSpec is an archive extracted into a directory.
type ArchiveSpec struct {
	Path            string `hcl:"path" json:"path" doc:"Absolute path of the directory to extract into. Its parent directory must exist. The directory gets mode 0755 and the given owner and group; entries that are not in the archive are left alone."`
	Source          string `hcl:"source" json:"source" doc:"Absolute path of the archive on the host, such as a download resource's path. The format is read from the content: tar, plain or compressed with gzip, bzip2, xz or zstd, or zip."`
	SHA256          string `hcl:"sha256" json:"sha256" doc:"SHA-256 of the archive, in hex, such as download.<name>.sha256. It is checked before extracting; changing it extracts the new archive."`
	StripComponents int    `hcl:"strip_components,optional" json:"strip_components,omitempty" doc:"Leading components to remove from each entry's name, as tar's --strip-components: 1 extracts node-v22.12.0-linux-x64/bin/node as bin/node. Entries left without a name are skipped. Default 0."`
	Owner           string `hcl:"owner,optional" json:"owner,omitempty" doc:"Owner of the directory and of every extracted entry. Default \"root\"."`
	Group           string `hcl:"group,optional" json:"group,omitempty" doc:"Group of the directory and of every extracted entry. Default \"root\"."`
}

func (s *ArchiveSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.Path == "/" {
		return fmt.Errorf("path must not be /: extract into a directory of its own")
	}
	if err := checkPath(s.Source); err != nil {
		return fmt.Errorf("source: %w", err)
	}
	if s.Source == s.Path || strings.HasPrefix(s.Source, s.Path+"/") {
		return fmt.Errorf("source %s is inside path %s: keep the archive outside the directory it is extracted into", s.Source, s.Path)
	}
	s.SHA256 = strings.ToLower(s.SHA256)
	if !hexSHA256.MatchString(s.SHA256) {
		return fmt.Errorf("sha256 %q must be 64 hex digits: pin the archive, and its download", s.SHA256)
	}
	if s.StripComponents < 0 {
		return fmt.Errorf("strip_components must not be negative")
	}
	m := meta{Owner: s.Owner, Group: s.Group}
	if err := checkMeta(&m, "0755"); err != nil {
		return err
	}
	s.Owner, s.Group = m.Owner, m.Group
	return nil
}

// archiveObserved is what tend extracted, from its manifest, and which of
// the extracted entries differ from it now. The archive's source is not
// observed: the pinned hash says what the content is.
type archiveObserved struct {
	SHA256          string `json:"sha256"`
	StripComponents int    `json:"strip_components"`
	Owner           string `json:"owner"`
	Group           string `json:"group"`
	// Changed lists extracted entries that differ from what tend extracted,
	// as "<entry>: <what>", at most maxChanged, then "and N more".
	Changed []string `json:"changed,omitempty"`
}

type archiveData struct {
	// Backup (adopted) is a directory in the backup directory holding, at
	// their relative paths, what extraction replaced; its directories carry
	// the originals' mode, owner and group.
	Backup string `json:"backup,omitempty"`
	// Original is the adopted directory's own mode, owner and group.
	Original *meta `json:"original,omitempty"`
}

// archiveManifest records what tend extracted into a directory. It is kept
// in the data directory, not in undo data: Read needs it.
type archiveManifest struct {
	SHA256          string `json:"sha256"`
	StripComponents int    `json:"strip_components"`
	Owner           string `json:"owner"`
	Group           string `json:"group"`
	// Entries, parents first, "." being the directory itself.
	Entries []extracted `json:"entries"`
}

// extracted is one entry tend extracted, as Lstat saw it once extraction,
// chown and chmod were done.
type extracted struct {
	Path string `json:"path"`
	// Type is "dir", "file" or "symlink".
	Type string `json:"type"`
	// Mode is not kept for symlinks.
	Mode string `json:"mode,omitempty"`
	UID  int    `json:"uid"`
	GID  int    `json:"gid"`
	// Size, MTime (in nanoseconds) and SHA256 are a file's.
	Size   int64  `json:"size,omitempty"`
	MTime  int64  `json:"mtime,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	// Target is a symlink's.
	Target string `json:"target,omitempty"`
}

// maxChanged is how many changed entries an observation names.
const maxChanged = 10

type archiveImpl struct{}

// Archive manages an archive extracted into a directory.
var Archive = resource.Define[ArchiveSpec, archiveObserved, archiveData]("archive",
	"An archive extracted into a directory: a tar (plain, or compressed with gzip, bzip2, xz or zstd) or zip file on the host, such as a download resource's path, pinned by its SHA-256. Every extracted entry gets the given owner and group. tend records what it extracted, so an entry changed, replaced or deleted by hand is drift; entries the archive does not have, such as files the software writes, are left alone, and a new archive deletes only the old one's entries and replaces only those that differ. Removing it deletes a directory tend created with everything in it but what other resources manage there, such as another archive extracted into one of its directories (use lifecycle { on_remove = \"forget\" } for directories that hold data), or, for a directory that existed before, deletes the extracted entries and restores what they replaced.",
	true, archiveImpl{})

func (archiveImpl) ID(s *ArchiveSpec) string { return s.Path }

func (archiveImpl) Read(c *resource.Ctx, s *ArchiveSpec) (archiveObserved, bool, error) {
	fi, err := lstat(s.Path)
	if err != nil || fi == nil {
		return archiveObserved{}, false, err
	}
	if !fi.IsDir() {
		return archiveObserved{}, false, fmt.Errorf("%s exists but is not a directory", s.Path)
	}
	m, err := readManifest(c, s.Path)
	if err != nil || m == nil {
		return archiveObserved{}, true, err
	}
	changed, err := changes(c, s.Path, m.Entries)
	if err != nil {
		return archiveObserved{}, false, err
	}
	return archiveObserved{SHA256: m.SHA256, StripComponents: m.StripComponents, Owner: m.Owner, Group: m.Group, Changed: changed}, true, nil
}

func (archiveImpl) Desired(c *resource.Ctx, s *ArchiveSpec) (archiveObserved, error) {
	return archiveObserved{SHA256: s.SHA256, StripComponents: s.StripComponents, Owner: s.Owner, Group: s.Group}, nil
}

func (archiveImpl) Create(c *resource.Ctx, s *ArchiveSpec, existing *archiveObserved) (archiveData, error) {
	var d archiveData
	if err := checkParent(s.Path); err != nil {
		return d, err
	}
	if existing == nil {
		return d, extractNew(c, s)
	}
	fi, err := os.Lstat(s.Path)
	if err != nil {
		return d, err
	}
	original := statMeta(fi)
	// Everything there is original: what extraction replaces goes into the
	// backup, which starts empty.
	if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
		return d, err
	}
	backup := backupPath(c, s.Path, s.Path)
	if err := removeTree(backup); err != nil {
		return d, err
	}
	if err := os.Mkdir(backup, 0o700); err != nil {
		return d, err
	}
	if err := install(c, s, nil, backup); err != nil {
		os.RemoveAll(backup)
		return d, err
	}
	return archiveData{Backup: backup, Original: &original}, nil
}

func (archiveImpl) Update(c *resource.Ctx, s *ArchiveSpec, _ archiveObserved, d archiveData) error {
	m, err := readManifest(c, s.Path)
	if err != nil {
		return err
	}
	if d.Backup != "" {
		if err := os.MkdirAll(d.Backup, 0o700); err != nil {
			return err
		}
	}
	return install(c, s, m, d.Backup)
}

// Delete undoes what Create did, which the undo data says, as Update works
// from it: a backup means Create found the directory there, so removal
// deletes the extracted entries and puts back what they replaced; else
// Create made the directory, and removal deletes it. Ownership says the
// same, but for a directory an earlier resource of the same apply made,
// such as another archive's webapps/ROOT: the engine records the archive
// owned, and deleting the directory would delete that resource's entries.
// tend own drops the undo data, so removal then deletes.
func (archiveImpl) Delete(c *resource.Ctx, s *ArchiveSpec, _ state.Ownership, d archiveData) error {
	if d.Backup != "" {
		return restoreArchive(c, s, d)
	}
	if err := removeOwned(c, s.Path); err != nil {
		return err
	}
	return removeManifest(c, s.Path)
}

// manifestPath is where the manifest of the archive extracted into dir is
// kept.
func manifestPath(c *resource.Ctx, dir string) string {
	return filepath.Join(c.DataDir, "archive-"+sha256Hex([]byte(dir))[:16]+".json")
}

// readManifest reads the manifest of dir: nil when there is none or it does
// not parse, so the directory reads as not extracted.
func readManifest(c *resource.Ctx, dir string) (*archiveManifest, error) {
	raw, err := os.ReadFile(manifestPath(c, dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m archiveManifest
	if json.Unmarshal(raw, &m) != nil {
		return nil, nil
	}
	return &m, nil
}

// writeManifest saves the manifest of dir, readable by root alone.
func writeManifest(c *resource.Ctx, dir string, m *archiveManifest) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		return err
	}
	self := meta{Mode: "0600", Owner: userName(uint32(os.Getuid())), Group: groupName(uint32(os.Getgid()))}
	return writeFile(manifestPath(c, dir), raw, self, nil, "")
}

func removeManifest(c *resource.Ctx, dir string) error {
	if err := os.Remove(manifestPath(c, dir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// changes lists how the entries under dir differ from what tend extracted:
// one "<entry>: <what>" per entry, in the manifest's order, at most
// maxChanged, then "and N more". What another resource manages is skipped.
// An entry under something that is no longer a directory, such as a link
// put in place of one, is missing: the link is not followed.
func changes(c *resource.Ctx, dir string, entries []extracted) ([]string, error) {
	t, err := openTree(dir)
	if err != nil {
		return nil, err
	}
	defer t.Close()
	var out []string
	for _, e := range entries {
		if e.Path != "." && others(c, dir, e.Path, t.lstat) {
			continue
		}
		var kinds []string
		err := t.at(e.Path, func(p string) error {
			fi, err := lstat(p)
			if err != nil || fi == nil {
				return err
			}
			kinds, err = differences(e, p, fi, true)
			return err
		})
		switch {
		case errors.Is(err, errNotReached):
		case err != nil:
			return nil, t.fail(err, e.Path)
		}
		if kinds == nil {
			out = append(out, e.Path+": missing")
		} else if len(kinds) > 0 {
			out = append(out, e.Path+": "+strings.Join(kinds, ", "))
		}
	}
	if len(out) > maxChanged {
		out = append(out[:maxChanged], fmt.Sprintf("and %d more", len(out)-maxChanged))
	}
	return out, nil
}

// differences names what differs between an extracted entry and fi, what is
// at its path now: "type", or any of "mode", "owner", "group", "content"
// and "target", and is empty, not nil, when nothing does. A file of another
// size has other content. With quick, a file whose size and mtime are e's
// has e's content, and only a moved mtime makes it hashed, so a touch alone
// is no change: that holds for a file tend wrote with those values.
func differences(e extracted, path string, fi fs.FileInfo, quick bool) ([]string, error) {
	if entryType(fi) != e.Type {
		return []string{"type"}, nil
	}
	kinds := []string{}
	st := statOf(fi)
	if e.Type != "symlink" && modeString(fi.Mode()) != e.Mode {
		kinds = append(kinds, "mode")
	}
	if int(st.Uid) != e.UID {
		kinds = append(kinds, "owner")
	}
	if int(st.Gid) != e.GID {
		kinds = append(kinds, "group")
	}
	switch e.Type {
	case "file":
		differs := fi.Size() != e.Size
		if !differs && (!quick || fi.ModTime().UnixNano() != e.MTime) {
			sum, err := sha256File(path)
			if err != nil {
				return nil, err
			}
			differs = sum != e.SHA256
		}
		if differs {
			kinds = append(kinds, "content")
		}
	case "symlink":
		target, err := os.Readlink(path)
		if err != nil {
			return nil, err
		}
		if target != e.Target {
			kinds = append(kinds, "target")
		}
	}
	return kinds, nil
}

// entryType names the type of what fi describes as a manifest does.
func entryType(fi fs.FileInfo) string {
	switch {
	case fi.IsDir():
		return "dir"
	case fi.Mode().IsRegular():
		return "file"
	case fi.Mode()&fs.ModeSymlink != 0:
		return "symlink"
	}
	return fileKind(fi.Mode())
}

// others reports whether the entry rel under dir is another resource's: it
// is in c.Managed, or something above it is and is not a directory there,
// such as a symlink resource on a directory of the archive, or is another
// archive's directory, such as an application extracted into a server's
// webapps/ROOT: what is under those is theirs. lstat describes a path
// relative to dir, nil when nothing is there.
func others(c *resource.Ctx, dir, rel string, lstat func(rel string) (fs.FileInfo, error)) bool {
	if c.Managed[filepath.Join(dir, rel)] {
		return true
	}
	for p := filepath.Dir(rel); p != "."; p = filepath.Dir(p) {
		full := filepath.Join(dir, p)
		if !c.Managed[full] {
			continue
		}
		if hasManifest(c, full) {
			return true
		}
		if fi, err := lstat(p); err == nil && fi != nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

// hasManifest reports whether an archive is extracted into dir.
func hasManifest(c *resource.Ctx, dir string) bool {
	_, err := os.Lstat(manifestPath(c, dir))
	return err == nil
}
