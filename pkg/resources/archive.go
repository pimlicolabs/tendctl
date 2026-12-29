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
)

// ArchiveSpec is an archive extracted into a directory.
type ArchiveSpec struct {
	Path            string `hcl:"path" json:"path" doc:"Absolute path of the directory to extract into. Its parent directory must exist. The directory gets mode 0755 and the given owner and group. Entries that are not in the archive are left alone; a file or link in the way of one that is gets replaced, and a directory with other things in it in the way of a file or link is an error. An entry with a symlink resource at its path is not extracted. If the archive has extracted a directory there already, delete that first, in an apply with a directory resource at the path and absent = true."`
	Source          string `hcl:"source" json:"source" doc:"Absolute path of the archive on the host, such as a download resource's path. The format is read from the content: tar, plain or compressed with gzip, bzip2, xz or zstd, or zip."`
	SHA256          string `hcl:"sha256" json:"sha256" doc:"SHA-256 of the archive, in hex, such as download.<name>.sha256. It is checked before extracting; changing it extracts the new archive."`
	StripComponents int    `hcl:"strip_components,optional" json:"strip_components,omitempty" doc:"Leading components to remove from each entry's name, as tar's --strip-components: 1 extracts \"node-v22.12.0-linux-x64/bin/node\" as \"bin/node\". Entries left without a name are skipped. Default 0."`
	Owner           string `hcl:"owner,optional" json:"owner,omitempty" doc:"Owner of the directory and of every extracted entry. Default \"root\"."`
	Group           string `hcl:"group,optional" json:"group,omitempty" doc:"Group of the directory and of every extracted entry. Default \"root\", on macOS \"wheel\"."`
}

func (s *ArchiveSpec) HostDefaults(family string) {
	if s.Group == "" {
		s.Group = defaultGroup(family)
	}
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
	// TakenBack lists the entries, cut as Changed is, whose place another
	// resource has until this apply: it leaves the config, its removal clears
	// the place, and the archive puts its own there. Nobody changed them by
	// hand, so ignoring Changed leaves them out.
	TakenBack []string `json:"taken_back,omitempty"`
}

type archiveData struct {
	placed
	// Made says that tend made the directory, so removal deletes it with
	// everything in it, and not only the extracted entries.
	Made bool `json:"made,omitempty"`
}

// archiveManifest records what tend extracted into a directory. It is kept
// in the data directory, not in state: Read needs it.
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
	// Found is set for a directory that was there before tend extracted
	// one: tend did not make it, so it does not delete it.
	Found bool `json:"found,omitempty"`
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

	// edited, of a new entry, says that the content there stays: it was
	// changed by hand, and that is ignored.
	edited bool
}

// maxChanged is how many changed entries an observation names.
const maxChanged = 10

type archiveImpl struct{}

// Archive manages an archive extracted into a directory.
var Archive = resource.Define[ArchiveSpec, archiveObserved, archiveData]("archive",
	"An archive extracted into a directory: a tar (plain, or compressed with gzip, bzip2, xz or zstd) or zip file on the host, such as a download resource's path, pinned by its SHA-256. Every extracted entry gets the given owner and group. tend records what it extracted, so an entry changed, replaced or deleted by hand is drift; entries the archive does not have, such as files the software writes, are left alone, and a new archive deletes only the old one's entries and replaces only those that differ. Removing it deletes a directory tend made with everything in it but what other resources manage there, such as another archive extracted into one of its directories, and fails while a file system is mounted in it; use lifecycle { on_remove = \"forget\" } for directories that hold data. In a directory that was there before, it deletes only the extracted entries. When another archive is extracted into one of its directories, remove that one first, or both in one apply: what this one extracted there stays when it goes first, and when a new version drops it.",
	true, archiveImpl{})

func (archiveImpl) Refills() {}

// DeleteUnused: as a directory.
func (archiveImpl) DeleteUnused() {}

func (archiveImpl) Systems() []string { return linuxAndMacOS }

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
	changed, back, err := changes(c, s.Path, m.Entries)
	if err != nil {
		return archiveObserved{}, false, err
	}
	for _, rel := range back {
		taken := takenBack(c, s.Path)
		if *taken == nil {
			*taken = map[string]bool{}
		}
		(*taken)[rel] = true
	}
	return archiveObserved{SHA256: m.SHA256, StripComponents: m.StripComponents, Owner: m.Owner, Group: m.Group,
		Changed: atMost(changed), TakenBack: atMost(back)}, true, nil
}

// takenBack holds the entries of the archive at dir that Read observed as
// TakenBack in this run. By the time Update puts them back, their removal is
// done, and nothing else tells them from entries deleted by hand.
func takenBack(c *resource.Ctx, dir string) *map[string]bool {
	return resource.RunValue[map[string]bool](c, "archive taken back "+dir)
}

// atMost is list, cut after maxChanged with a last "and N more".
func atMost(list []string) []string {
	if len(list) > maxChanged {
		return append(list[:maxChanged:maxChanged], fmt.Sprintf("and %d more", len(list)-maxChanged))
	}
	return list
}

func (archiveImpl) Desired(c *resource.Ctx, s *ArchiveSpec) (archiveObserved, error) {
	return archiveObserved{SHA256: s.SHA256, StripComponents: s.StripComponents, Owner: s.Owner, Group: s.Group}, nil
}

func (archiveImpl) Create(c *resource.Ctx, s *ArchiveSpec, existing *archiveObserved) (archiveData, error) {
	if err := checkParent(s.Path); err != nil {
		return archiveData{}, err
	}
	d := archiveData{Made: existing == nil}
	var err error
	if d.Made {
		d.placed, err = extractNew(c, s)
	} else {
		d.placed, err = install(c, s, nil, false)
	}
	return d, err
}

// Update puts back entries changed by hand, unless the lifecycle ignores
// them.
func (archiveImpl) Update(c *resource.Ctx, s *ArchiveSpec, _ archiveObserved, _ archiveData) error {
	m, err := readManifest(c, s.Path)
	if err != nil {
		return err
	}
	_, err = install(c, s, m, ignored(c, "changed"))
	return err
}

// Deletes: the directory goes when tend made it. Otherwise only what was
// extracted into it does.
func (archiveImpl) Deletes(_ *resource.Ctx, _ *ArchiveSpec, d archiveData) (bool, error) {
	return d.Made, nil
}

func (archiveImpl) Delete(c *resource.Ctx, s *ArchiveSpec, d archiveData) error {
	e, err := d.reach(c, s.Path, "directory", fs.FileMode.IsDir)
	if err != nil {
		return err
	}
	if e != nil {
		defer e.Close()
		name := d.name(s.Path)
		if d.Made && !staying(c, name) {
			err = removeMade(c, e, name)
		} else {
			err = removeExtracted(c, e, name)
		}
		if err != nil {
			return err
		}
	}
	return removeManifest(c, d.path(s.Path))
}

// manifestPath is where the manifest of the archive extracted into dir is
// kept. dir has no link on the way, so that an archive has one manifest
// whichever path leads to it. It is not resolved here: a link that took the
// place of what a record names may lead to another archive.
func manifestPath(c *resource.Ctx, dir string) string {
	return filepath.Join(c.DataDir, "archive-"+sha256Hex([]byte(resource.PathKey(dir)))[:16]+".json")
}

// readManifest reads the manifest of the directory path leads to: nil when
// there is none or it does not parse, so it reads as not extracted.
func readManifest(c *resource.Ctx, path string) (*archiveManifest, error) {
	raw, err := os.ReadFile(manifestPath(c, resource.RealEntry(path)))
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
// one "<entry>: <what>" per entry, in the manifest's order. What another
// resource manages is skipped, but what is about to go with a record leaving
// the config is in back: the archive puts its own there once that record is
// removed.
// An entry under something that is no longer a directory, such as a link
// put in place of one, is missing: the link is not followed.
func changes(c *resource.Ctx, dir string, entries []extracted) (out, back []string, err error) {
	t, err := openTree(dir)
	if err != nil {
		return nil, nil, err
	}
	defer t.Close()
	for _, e := range entries {
		if going(c, dir, e.Path) {
			back = append(back, e.Path)
			continue
		}
		if e.Path != "." && others(c, dir, e.Path, t.lstat) {
			continue
		}
		var kinds []string
		err := t.at(e.Path, func(at *entry) error {
			fi, err := at.lstat()
			if err != nil || fi == nil {
				return err
			}
			kinds, err = differences(e, at, fi, true)
			return err
		})
		switch {
		case errors.Is(err, errNotReached):
		case err != nil:
			return nil, nil, t.fail(err, e.Path)
		}
		if kinds == nil {
			out = append(out, e.Path+": missing")
		} else if len(kinds) > 0 {
			out = append(out, e.Path+": "+strings.Join(kinds, ", "))
		}
	}
	return out, back, nil
}

// differences names what differs between an extracted entry and fi, what is
// at the entry now: "type", or any of "mode", "owner",
// "group", "content" and "target", and is empty, not nil, when nothing does.
// A file of another size has other content. With quick, a file whose size
// and mtime are e's has e's content, and only a moved mtime makes it hashed,
// so a touch alone is no change: that holds for a file tend wrote with those
// values.
func differences(e extracted, at *entry, fi fs.FileInfo, quick bool) ([]string, error) {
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
			f, err := openAt(int(at.dir.Fd()), at.name, 0, at.path)
			if err != nil {
				return nil, err
			}
			defer f.Close()
			sum, err := sha256Of(f)
			if err != nil {
				return nil, err
			}
			differs = sum != e.SHA256
		}
		if differs {
			kinds = append(kinds, "content")
		}
	case "symlink":
		target, err := at.readlink()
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
// is in c.Managed, or under what another resource has (underOthers).
func others(c *resource.Ctx, dir, rel string, lstat func(rel string) (fs.FileInfo, error)) bool {
	return c.Managed[filepath.Join(dir, resource.OnDiskIn(dir, rel))] || underOthers(c, dir, rel, lstat)
}

// underOthers reports whether the entry rel under dir is another resource's
// because of what is above it: something there is in c.Managed, and is not a
// directory there, is a symlink resource's, such as logs leading out of the
// archive's directory, is another archive's directory, such as an
// application extracted into a server's webapps/ROOT, or is kept off the host
// (c.Absent), such as the archive's docs. lstat describes a path
// relative to dir, nil when nothing is there.
func underOthers(c *resource.Ctx, dir, rel string, lstat func(rel string) (fs.FileInfo, error)) bool {
	for p := filepath.Dir(resource.OnDiskIn(dir, rel)); p != "."; p = filepath.Dir(p) {
		full := filepath.Join(dir, p)
		if !c.Managed[full] {
			continue
		}
		if c.Absent[full] || isLink(c, full) || declared(c, "archive", full) {
			return true
		}
		if fi, err := lstat(p); err == nil && fi != nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

// going reports whether the removal of a record leaving the config takes the
// entry rel under dir with it: the nearest path at or above rel that a
// resource manages, or managed until now, is one only such a record holds.
func going(c *resource.Ctx, dir, rel string) bool {
	for p := resource.OnDiskIn(dir, rel); p != "."; p = filepath.Dir(p) {
		if full := filepath.Join(dir, p); c.Managed[full] || c.Leaving[full] {
			return c.Leaving[full]
		}
	}
	return false
}

// isLink reports whether a symlink resource manages path.
func isLink(c *resource.Ctx, path string) bool {
	return c.Managed[path] && declared(c, "symlink", path)
}

// declared reports whether the config has a resource of the type with that ID.
func declared(c *resource.Ctx, typ, id string) bool {
	_, ok := c.Declared[typ+" "+id]
	return ok
}
