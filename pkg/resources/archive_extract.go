package resources

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// Names tend keeps for itself in a directory it extracts into: the new
// archive is extracted into scratchName first, and what installing it
// moves out of the way waits in asideName until it is done.
const (
	scratchName = ".tend-extract"
	asideName   = ".tend-old"
)

// archiveEntry is one entry of a tar or zip archive.
type archiveEntry struct {
	name string
	kind entryKind
	// mode holds permissions, setuid, setgid and sticky.
	mode    fs.FileMode
	modTime time.Time
	// link is a symlink's target, or the name of the entry a hard link is to.
	link string
	// other names an entry of a kind tend does not extract.
	other string
	// content reads a file's content.
	content func() (io.ReadCloser, error)
}

type entryKind int

const (
	kindDir entryKind = iota
	kindFile
	kindSymlink
	kindHardlink
	kindOther
)

// archiveReader lists the entries of an archive.
type archiveReader struct {
	source string
	tr     *tar.Reader
	// read counts what the tar reader consumed, to tell an empty stream
	// from an empty archive.
	read  *countingReader
	first bool
	zr    *zip.Reader
	zi    int
	close func()
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// archiveFormat names the format of an archive from its first bytes, up to
// a tar block: "tar" when they start with a tar header, whatever its name
// (a first entry named "BZh..." is no bzip2 stream), as GNU tar checks
// first; else "gzip", "bzip2", "xz" or "zstd" for a compressed tar by its
// magic number, "zip", "tar" for anything else, and "" for nothing.
func archiveFormat(head []byte) string {
	switch {
	case len(head) == 0:
		return ""
	case tarHeader(head):
		return "tar"
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		return "gzip"
	case bytes.HasPrefix(head, []byte("BZh")):
		return "bzip2"
	case bytes.HasPrefix(head, []byte{0xfd, '7', 'z', 'X', 'Z', 0}):
		return "xz"
	case bytes.HasPrefix(head, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		return "zstd"
	case bytes.HasPrefix(head, []byte("PK\x03\x04")), bytes.HasPrefix(head, []byte("PK\x05\x06")):
		return "zip"
	}
	return "tar"
}

// tarHeader reports whether b starts with a tar header block whose checksum
// is right: the octal number at offset 148 is the sum of the block's bytes,
// unsigned or, as some old tars wrote it, signed, the checksum field itself
// counted as spaces.
func tarHeader(b []byte) bool {
	if len(b) < tarBlock {
		return false
	}
	field := strings.Trim(string(b[148:156]), " \x00")
	want, err := strconv.ParseInt(field, 8, 64)
	if err != nil {
		return false
	}
	var unsigned, signed int64
	for i, c := range b[:tarBlock] {
		if i >= 148 && i < 156 {
			c = ' '
		}
		unsigned += int64(c)
		signed += int64(int8(c))
	}
	return want == unsigned || want == signed
}

// tarBlock is the size of a tar header.
const tarBlock = 512

// openArchive reads the archive in f, whose format it tells from the
// content.
func openArchive(f *os.File, source string) (*archiveReader, error) {
	notArchive := fmt.Errorf("%s is not a tar or zip archive", source)
	br := bufio.NewReader(f)
	head, _ := br.Peek(tarBlock)
	ar := &archiveReader{source: source, first: true, close: func() {}}
	var r io.Reader
	switch archiveFormat(head) {
	case "":
		return nil, notArchive
	case "zip":
		fi, err := f.Stat()
		if err != nil {
			return nil, err
		}
		zr, err := zip.NewReader(f, fi.Size())
		// An insecure name is entryPath's to judge.
		if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
			return nil, fmt.Errorf("%s: %w", source, err)
		}
		ar.zr = zr
		return ar, nil
	case "gzip":
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", source, err)
		}
		r = gz
	case "bzip2":
		r = bzip2.NewReader(br)
	case "xz":
		xr, err := xz.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", source, err)
		}
		r = xr
	case "zstd":
		zr, err := zstd.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", source, err)
		}
		r, ar.close = zr, zr.Close
	default:
		r = br
	}
	ar.read = &countingReader{r: r}
	ar.tr = tar.NewReader(ar.read)
	return ar, nil
}

// next returns the next entry, or io.EOF after the last.
func (ar *archiveReader) next() (archiveEntry, error) {
	if ar.zr != nil {
		return ar.nextZip()
	}
	for {
		h, err := ar.tr.Next()
		if errors.Is(err, tar.ErrInsecurePath) {
			err = nil // entryPath judges names
		}
		first := ar.first
		ar.first = false
		switch {
		case first && errors.Is(err, io.EOF) && ar.read.n == 0,
			first && (errors.Is(err, tar.ErrHeader) || errors.Is(err, io.ErrUnexpectedEOF)):
			return archiveEntry{}, fmt.Errorf("%s is not a tar or zip archive", ar.source)
		case errors.Is(err, io.EOF):
			return archiveEntry{}, io.EOF
		case err != nil:
			return archiveEntry{}, fmt.Errorf("%s: %w", ar.source, err)
		}
		e := archiveEntry{name: h.Name, mode: unixMode(uint32(h.Mode)), modTime: h.ModTime, link: h.Linkname}
		switch h.Typeflag {
		case tar.TypeXGlobalHeader:
			continue
		case tar.TypeDir:
			e.kind = kindDir
		case tar.TypeReg, tar.TypeCont, tar.TypeGNUSparse:
			// archive/tar expands a GNU sparse file (tar -S) to its
			// content, holes as zeros.
			e.kind = kindFile
			e.content = func() (io.ReadCloser, error) { return io.NopCloser(ar.tr), nil }
		case tar.TypeSymlink:
			e.kind = kindSymlink
		case tar.TypeLink:
			e.kind = kindHardlink
		case tar.TypeChar:
			e.kind, e.other = kindOther, "character device"
		case tar.TypeBlock:
			e.kind, e.other = kindOther, "block device"
		case tar.TypeFifo:
			e.kind, e.other = kindOther, "FIFO"
		default:
			e.kind, e.other = kindOther, fmt.Sprintf("tar entry of type %q", h.Typeflag)
		}
		return e, nil
	}
}

func (ar *archiveReader) nextZip() (archiveEntry, error) {
	if ar.zi >= len(ar.zr.File) {
		return archiveEntry{}, io.EOF
	}
	f := ar.zr.File[ar.zi]
	ar.zi++
	h := f.FileHeader
	h.Name = zipName(&h)
	m := h.Mode()
	e := archiveEntry{name: h.Name, mode: zipMode(&h), modTime: f.Modified, content: f.Open}
	switch {
	case m.IsDir():
		e.kind = kindDir
	case m&fs.ModeSymlink != 0:
		e.kind = kindSymlink
		rc, err := f.Open()
		if err != nil {
			return e, fmt.Errorf("%s: %w", ar.source, err)
		}
		target, err := io.ReadAll(io.LimitReader(rc, 4096))
		rc.Close()
		if err != nil {
			return e, fmt.Errorf("%s: %w", ar.source, err)
		}
		e.link = string(target)
	case m.Type() != 0:
		e.kind, e.other = kindOther, fileKind(m)
	default:
		e.kind = kindFile
	}
	return e, nil
}

// zipName is the name of a zip entry with "/" between its components. The
// format says "/", but some Windows tools write "\": an entry made on
// MS-DOS (FAT) whose name holds no "/" has its backslashes read as
// separators, as unzip reads them. Elsewhere a backslash is a character of
// a name, as on Unix.
func zipName(h *zip.FileHeader) string {
	if h.CreatorVersion>>8 != 0 || strings.Contains(h.Name, "/") {
		return h.Name
	}
	return strings.ReplaceAll(h.Name, `\`, "/")
}

// zipMode is the mode a zip entry is extracted with. Entries made on Unix
// keep theirs, or get 0644 (0755 for directories) without permission bits;
// others, which Go gives 0666 or 0777 from their DOS attributes, lose the
// write bits for group and others, as unzip's umask would take them. Go gives
// 0666 to a directory that only the "/" ending its name marks, as Java and
// Go write them: whoever may read a directory may enter it.
func zipMode(h *zip.FileHeader) fs.FileMode {
	m := h.Mode()
	perm := m & permBits
	if creator := h.CreatorVersion >> 8; creator != 3 && creator != 19 { // Unix, macOS
		perm &^= 0o022
		if m.IsDir() {
			perm |= perm & 0o444 >> 2
		}
	}
	if perm.Perm() == 0 {
		perm |= 0o644
		if m.IsDir() {
			perm |= 0o111
		}
	}
	return perm
}

// unixMode converts permission bits as tar and stat give them, setuid,
// setgid and sticky included, to Go's form.
func unixMode(v uint32) fs.FileMode {
	mode := fs.FileMode(v & 0o777)
	if v&0o4000 != 0 {
		mode |= fs.ModeSetuid
	}
	if v&0o2000 != 0 {
		mode |= fs.ModeSetgid
	}
	if v&0o1000 != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}

// entryPath is where an entry named name goes, relative to the directory,
// once strip leading components are removed, as GNU tar names it: a leading
// "/" is dropped, empty components are ignored and "." counts as one when
// stripping. ok is false for an entry left without a name, which is
// skipped. A name with ".." is an error, never a path outside.
func entryPath(name string, strip int) (rel string, ok bool, err error) {
	if !utf8.ValidString(name) {
		return "", false, fmt.Errorf("entry %q is not UTF-8", name)
	}
	var parts []string
	for _, p := range strings.Split(name, "/") {
		switch p {
		case "":
			continue
		case "..":
			return "", false, fmt.Errorf("entry %q leaves the directory", name)
		}
		parts = append(parts, p)
	}
	if strip >= len(parts) {
		return "", false, nil
	}
	parts = slices.DeleteFunc(parts[strip:], func(p string) bool { return p == "." })
	if len(parts) == 0 {
		return "", false, nil
	}
	if resource.SameName(parts[0], scratchName) || resource.SameName(parts[0], asideName) {
		return "", false, fmt.Errorf("entry %q uses %s, a name tend keeps for itself", name, parts[0])
	}
	return strings.Join(parts, "/"), true, nil
}

// extraction extracts entries into a directory, through an os.Root, so no
// entry reaches outside it, whatever its name or the links before it.
type extraction struct {
	root     *os.Root
	source   string
	strip    int
	uid, gid int
	// types maps each path made to "dir", "file" or "symlink".
	types map[string]string
	// names maps each resource.PathKey to the path that the archive has for it
	// first: on macOS, README and readme are one file.
	names map[string]string
	// sums holds files' SHA-256, hashed while they were written.
	sums map[string]string
	// dirModes holds directories' modes, set once their entries are in.
	dirModes map[string]fs.FileMode
}

// extract checks the archive at s.Source against s.SHA256 and extracts it
// into dst, an empty directory, giving every entry s's owner and group. It
// returns the manifest of what it extracted, whose first entry is dst itself
// as it is to be, with mode 0755: until everything is in place it stays
// root's, or its owner could move something else into it.
func extract(s *ArchiveSpec, dst *os.Root) (*archiveManifest, error) {
	uid, gid, err := lookupIDs(s.Owner, s.Group)
	if err != nil {
		return nil, err
	}
	f, err := openText(s.Source)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, fmt.Errorf("%s does not exist: refer to the resource that makes it, as in source = download.<name>.path", s.Source)
	}
	defer f.Close()
	src, sum, err := copyHashed(dst, f)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	if sum != s.SHA256 {
		return nil, fmt.Errorf("%s has SHA-256 %s, not the expected %s", s.Source, sum, s.SHA256)
	}
	ar, err := openArchive(src, s.Source)
	if err != nil {
		return nil, err
	}
	defer ar.close()

	x := &extraction{root: dst, source: s.Source, strip: s.StripComponents, uid: uid, gid: gid,
		types: map[string]string{}, names: map[string]string{}, sums: map[string]string{}, dirModes: map[string]fs.FileMode{}}
	for {
		e, err := ar.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if err := x.add(e); err != nil {
			return nil, err
		}
	}
	if len(x.types) == 0 {
		if s.StripComponents > 0 {
			return nil, fmt.Errorf("%s holds no entries after removing %d components", s.Source, s.StripComponents)
		}
		return nil, fmt.Errorf("%s holds no entries", s.Source)
	}
	// Directory modes last, deepest first, so a read-only directory gets
	// its entries first.
	paths := make([]string, 0, len(x.types)+1)
	for p := range x.types {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range slices.Backward(paths) {
		if x.types[p] == "dir" {
			if err := dst.Chmod(p, x.dirModes[p]); err != nil {
				return nil, err
			}
		}
	}

	m := &archiveManifest{SHA256: s.SHA256, StripComponents: s.StripComponents, Owner: s.Owner, Group: s.Group,
		Entries: []extracted{{Path: ".", Type: "dir", UID: uid, GID: gid, Mode: "0755"}}}
	for _, p := range paths {
		e, err := x.lstat(p)
		if err != nil {
			return nil, err
		}
		m.Entries = append(m.Entries, e)
	}
	return m, nil
}

// copyHashed copies f into a file without a name on dst's filesystem, and
// returns that, rewound, with the SHA-256 of what is in it: whoever may write
// f could change it once it is hashed.
func copyHashed(dst *os.Root, f io.Reader) (*os.File, string, error) {
	const name = "source"
	src, err := dst.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, "", err
	}
	h := sha256.New()
	if err = dst.Remove(name); err == nil {
		_, err = io.Copy(io.MultiWriter(src, h), f)
	}
	if err == nil {
		_, err = src.Seek(0, io.SeekStart)
	}
	if err != nil {
		src.Close()
		return nil, "", err
	}
	return src, hex.EncodeToString(h.Sum(nil)), nil
}

// lstat describes the entry at rel as the manifest keeps it.
func (x *extraction) lstat(rel string) (extracted, error) {
	fi, err := x.root.Lstat(rel)
	if err != nil {
		return extracted{}, err
	}
	st := statOf(fi)
	e := extracted{Path: rel, Type: entryType(fi), UID: int(st.Uid), GID: int(st.Gid)}
	switch e.Type {
	case "symlink":
		if e.Target, err = x.root.Readlink(rel); err != nil {
			return extracted{}, err
		}
	case "file":
		e.Mode, e.Size, e.MTime, e.SHA256 = modeString(fi.Mode()), fi.Size(), fi.ModTime().UnixNano(), x.sums[rel]
	default:
		e.Mode = modeString(fi.Mode())
	}
	return e, nil
}

// named is rel as the archive spells its names first.
func (x *extraction) named(rel string) string {
	if x.types[rel] != "" {
		return rel
	}
	if dir, name := path.Split(rel); dir != "" {
		rel = path.Join(x.named(strings.TrimSuffix(dir, "/")), name)
	}
	key := resource.PathKey(filepath.Join(x.root.Name(), rel))
	if first, ok := x.names[key]; ok {
		return first
	}
	x.names[key] = rel
	return rel
}

// add extracts one entry.
func (x *extraction) add(e archiveEntry) error {
	rel, ok, err := entryPath(e.name, x.strip)
	if err != nil {
		return fmt.Errorf("%s: %w", x.source, err)
	}
	if !ok {
		return nil
	}
	rel = x.named(rel)
	// Ancestors are directories this extraction made; missing ones are
	// made, as tar makes them.
	for i, c := range rel {
		if c != '/' {
			continue
		}
		dir := rel[:i]
		switch x.types[dir] {
		case "dir":
		case "":
			if err := x.mkdir(dir, 0o755); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s: entry %q is inside %q, which is not a directory", x.source, e.name, dir)
		}
	}
	if e.kind == kindOther {
		return fmt.Errorf("%s: entry %q is a %s, which tend does not extract", x.source, e.name, e.other)
	}
	var target string
	if e.kind == kindHardlink {
		if target, err = x.linked(e); err != nil {
			return err
		}
		// tar -cf x.tar f f writes f, and then f as a link to itself.
		if target == rel {
			return nil
		}
	}
	// A later entry replaces an earlier file or symlink, as tar does.
	switch was := x.types[rel]; {
	case was == "dir" && e.kind == kindDir:
		x.dirModes[rel] = e.mode
		return nil
	case was == "dir":
		return fmt.Errorf("%s: entry %q would replace a directory", x.source, e.name)
	case was != "":
		if err := x.root.Remove(rel); err != nil {
			return err
		}
		delete(x.types, rel)
		delete(x.sums, rel)
	}
	switch e.kind {
	case kindDir:
		return x.mkdir(rel, e.mode)
	case kindSymlink:
		if err := x.root.Symlink(e.link, rel); err != nil {
			return err
		}
		x.types[rel] = "symlink"
		return x.root.Lchown(rel, x.uid, x.gid)
	case kindHardlink:
		// To a symlink itself, not to what it leads to, as GNU tar links.
		if err := x.root.Link(target, rel); err != nil {
			return err
		}
		x.types[rel], x.sums[rel] = x.types[target], x.sums[target]
		return nil
	}
	return x.file(rel, e)
}

// linked is the path of the entry that the hard link e is to: an earlier file
// or symlink. add refuses a name that entryPath does, so none came before.
func (x *extraction) linked(e archiveEntry) (string, error) {
	why := "the archive does not have before it"
	target, ok, err := entryPath(e.link, x.strip)
	switch {
	case ok:
		target = x.named(target)
		switch x.types[target] {
		case "file", "symlink":
			return target, nil
		case "dir":
			why = "is a directory"
		}
	case err == nil && x.strip > 0:
		why = "strip_components removes"
	}
	return "", fmt.Errorf("%s: entry %q links to %q, which %s", x.source, e.name, e.link, why)
}

// mkdir makes a directory owned by the archive's owner; its mode is set
// once everything is extracted.
func (x *extraction) mkdir(rel string, mode fs.FileMode) error {
	if err := x.root.Mkdir(rel, 0o700); err != nil {
		return err
	}
	x.types[rel], x.dirModes[rel] = "dir", mode
	return x.root.Lchown(rel, x.uid, x.gid)
}

// file writes a regular file, hashing its content.
func (x *extraction) file(rel string, e archiveEntry) error {
	r, err := e.content()
	if err != nil {
		return fmt.Errorf("%s: %s: %w", x.source, e.name, err)
	}
	defer r.Close()
	f, err := x.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	x.types[rel] = "file"
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), r); err != nil {
		f.Close()
		return fmt.Errorf("%s: %s: %w", x.source, e.name, err)
	}
	x.sums[rel] = hex.EncodeToString(h.Sum(nil))
	// chown clears setuid and setgid: the mode comes after it.
	if err := f.Chown(x.uid, x.gid); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(e.mode); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if e.modTime.IsZero() {
		return nil
	}
	return x.root.Chtimes(rel, time.Time{}, e.modTime)
}
