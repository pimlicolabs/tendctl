package resources

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// tarEntry is an entry of a test archive.
type tarEntry struct {
	name string
	mode int64
	body string
	link string // a symlink's target
	hard string // a hard link's file
	dir  bool
	typ  byte // another tar type, such as tar.TypeFifo
}

var archiveTime = time.Date(2024, 5, 6, 7, 8, 10, 0, time.UTC)

// treeV1 is the tree the format tests extract, with strip_components 1. It
// has no entry for its top folder, bin or share: they are implied.
// testdata/archive-tree.tar.bz2 holds it.
var treeV1 = []tarEntry{
	{name: "app-1.0/bin/tool", mode: 0o755, body: "#!/bin/sh\necho tool 1.0\n"},
	{name: "app-1.0/share/doc.txt", mode: 0o644, body: "the documentation\n"},
	{name: "app-1.0/share/link", mode: 0o777, link: "doc.txt"},
	{name: "app-1.0/lib/", mode: 0o750, dir: true},
	{name: "app-1.0/lib/data", mode: 0o600, body: "data"},
}

// treeV2 is the next version of treeV1: a new tool, no share, no lib/data,
// a new etc/new.txt.
var treeV2 = []tarEntry{
	{name: "app-2.0/bin/tool", mode: 0o755, body: "#!/bin/sh\necho tool 2.0\n"},
	{name: "app-2.0/lib/", mode: 0o750, dir: true},
	{name: "app-2.0/etc/new.txt", mode: 0o644, body: "new\n"},
}

func buildTar(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: e.mode, ModTime: archiveTime, Uid: 501, Gid: 20, Uname: "someone", Gname: "staff"}
		switch {
		case e.dir:
			h.Typeflag = tar.TypeDir
		case e.link != "":
			h.Typeflag, h.Linkname = tar.TypeSymlink, e.link
		case e.hard != "":
			h.Typeflag, h.Linkname = tar.TypeLink, e.hard
		case e.typ != 0:
			h.Typeflag = e.typ
		default:
			h.Typeflag, h.Size = tar.TypeReg, int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func gzipped(t *testing.T, b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Write(b)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func xzed(t *testing.T, b []byte) []byte {
	var buf bytes.Buffer
	w, err := xz.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(b)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zstded(t *testing.T, b []byte) []byte {
	var buf bytes.Buffer
	w, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(b)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// zipped builds a zip of entries, made on Unix with their modes, or on FAT
// without any.
func zipped(t *testing.T, entries []tarEntry, unix bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		fh := &zip.FileHeader{Name: e.name, Method: zip.Deflate, Modified: archiveTime}
		mode := unixMode(uint32(e.mode))
		body := e.body
		switch {
		case e.dir:
			mode |= fs.ModeDir
			fh.Name = strings.TrimSuffix(fh.Name, "/") + "/"
		case e.link != "":
			mode, body = fs.ModeSymlink|0o777, e.link
		}
		if unix {
			fh.SetMode(mode)
		} else if e.dir {
			fh.ExternalAttrs = 0x10 // MS-DOS directory
		}
		w, err := zw.CreateHeader(fh)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// bzipped reads testdata/archive-tree.tar.bz2, which holds treeV1: Go
// writes no bzip2.
func bzipped(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/archive-tree.tar.bz2")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(bzip2.NewReader(bytes.NewReader(b)))
	if err != nil {
		t.Fatal(err)
	}
	if want := buildTar(t, treeV1); !bytes.Equal(plain, want) {
		out := filepath.Join(t.TempDir(), "tree.tar")
		os.WriteFile(out, want, 0o644)
		t.Fatalf("testdata/archive-tree.tar.bz2 does not hold treeV1: run\n  python3 -c 'import bz2,sys; sys.stdout.buffer.write(bz2.compress(sys.stdin.buffer.read()))' < %s > testdata/archive-tree.tar.bz2", out)
	}
	return b
}

func archiveCtx(t *testing.T) *resource.Ctx {
	dir := t.TempDir()
	return &resource.Ctx{Context: context.Background(), BackupDir: filepath.Join(dir, "backups"), DataDir: filepath.Join(dir, "data"), Managed: map[string]bool{}}
}

// archiveSpec keeps archive in a file of its own and returns the spec that
// extracts it into dir/app as the test's own user.
func archiveSpec(t *testing.T, dir string, archive []byte, strip int) *ArchiveSpec {
	t.Helper()
	src := filepath.Join(t.TempDir(), "archive")
	if err := os.WriteFile(src, archive, 0o644); err != nil {
		t.Fatal(err)
	}
	m := myMeta(t, "0755")
	s := &ArchiveSpec{Path: filepath.Join(dir, "app"), Source: src, SHA256: sha256Hex(archive), StripComponents: strip, Owner: m.Owner, Group: m.Group}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	return s
}

// createArchive does what the engine does to create a resource: Read, then
// Create, adopting what exists.
func createArchive(c *resource.Ctx, s *ArchiveSpec) (archiveData, state.Ownership, error) {
	o, exists, err := archiveImpl{}.Read(c, s)
	if err != nil {
		return archiveData{}, "", err
	}
	var existing *archiveObserved
	own := state.Owned
	if exists {
		existing, own = &o, state.Adopted
	}
	d, err := archiveImpl{}.Create(c, s, existing)
	return d, own, err
}

// converged fails the test unless s reads as its desired state.
func archiveConverged(t *testing.T, c *resource.Ctx, s *ArchiveSpec) {
	t.Helper()
	o, exists, err := archiveImpl{}.Read(c, s)
	want, _ := archiveImpl{}.Desired(c, s)
	if err != nil || !exists || !reflect.DeepEqual(o, want) {
		t.Fatalf("read %+v, %v, %v; want %+v", o, exists, err, want)
	}
}

// treeListing describes every entry under root: path, type and mode,
// owner, and a file's size, mtime and content or a link's target.
// Directories' times are left out: adding and removing entries moves them.
func treeListing(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		st := fi.Sys().(*syscall.Stat_t)
		e := fmt.Sprintf("%s %v %d:%d", rel, fi.Mode(), st.Uid, st.Gid)
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			e += " -> " + target
		case fi.Mode().IsRegular():
			e += fmt.Sprintf(" %d %s %q", fi.Size(), fi.ModTime(), read(t, p))
		}
		out = append(out, e)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func sameListing(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("listing:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestArchiveNormalize(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	ok := []struct {
		in, want ArchiveSpec
	}{
		{ArchiveSpec{Path: "/opt/node", Source: "/var/cache/node.tar.xz", SHA256: sum},
			ArchiveSpec{Path: "/opt/node", Source: "/var/cache/node.tar.xz", SHA256: sum, Owner: "root", Group: "root"}},
		{ArchiveSpec{Path: "/opt/node", Source: "/opt/node.tar.xz", SHA256: strings.ToUpper(sum), StripComponents: 1, Owner: "node", Group: "nogroup"},
			ArchiveSpec{Path: "/opt/node", Source: "/opt/node.tar.xz", SHA256: sum, StripComponents: 1, Owner: "node", Group: "nogroup"}},
	}
	for _, c := range ok {
		s := c.in
		if err := s.Normalize(); err != nil || s != c.want {
			t.Errorf("%+v: %+v, %v", c.in, s, err)
		}
	}
	bad := []struct {
		in   ArchiveSpec
		want string
	}{
		{ArchiveSpec{Path: "opt/node", Source: "/x.tgz", SHA256: sum}, "must be absolute"},
		{ArchiveSpec{Path: "/opt/node/", Source: "/x.tgz", SHA256: sum}, "not clean"},
		{ArchiveSpec{Path: "/", Source: "/x.tgz", SHA256: sum}, "path must not be /"},
		{ArchiveSpec{Path: "/opt/node", Source: "x.tgz", SHA256: sum}, `source: path "x.tgz" must be absolute`},
		{ArchiveSpec{Path: "/opt/node", Source: "/opt/node", SHA256: sum}, "is inside path"},
		{ArchiveSpec{Path: "/opt/node", Source: "/opt/node/x.tgz", SHA256: sum}, "is inside path"},
		{ArchiveSpec{Path: "/opt/node", Source: "/x.tgz"}, `sha256 "" must be 64 hex digits: pin the archive, and its download`},
		{ArchiveSpec{Path: "/opt/node", Source: "/x.tgz", SHA256: "abc"}, "must be 64 hex digits"},
		{ArchiveSpec{Path: "/opt/node", Source: "/x.tgz", SHA256: sum, StripComponents: -1}, "must not be negative"},
		{ArchiveSpec{Path: "/opt/node", Source: "/x.tgz", SHA256: sum, Owner: "0"}, `owner "0" must be a user name, not a uid`},
		{ArchiveSpec{Path: "/opt/node", Source: "/x.tgz", SHA256: sum, Group: "1000"}, `group "1000" must be a group name, not a gid`},
	}
	for _, c := range bad {
		s := c.in
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.in, err, c.want)
		}
	}
	// /opt/node-src is not inside /opt/node.
	s := ArchiveSpec{Path: "/opt/node", Source: "/opt/node-src.tgz", SHA256: sum}
	if err := s.Normalize(); err != nil {
		t.Error(err)
	}
}

func TestEntryPath(t *testing.T) {
	cases := []struct {
		name  string
		strip int
		want  string // "" for skipped
		err   string
	}{
		{"bin/tool", 0, "bin/tool", ""},
		{"app-1.0/bin/tool", 1, "bin/tool", ""},
		{"./app-1.0/bin/tool", 1, "app-1.0/bin/tool", ""},
		{"./bin/tool", 1, "bin/tool", ""},
		{"./bin/tool", 0, "bin/tool", ""},
		{"/abs/f", 0, "abs/f", ""},
		{"//a//b/", 0, "a/b", ""},
		{"a/./b", 0, "a/b", ""},
		{"a/./b/c", 2, "b/c", ""},
		{"app-1.0/", 1, "", ""},
		{"./", 0, "", ""},
		{".", 0, "", ""},
		{"a/b", 5, "", ""},
		{"くらとみ/ファイル.txt", 0, "くらとみ/ファイル.txt", ""},
		{"a b/'q\"$x", 0, "a b/'q\"$x", ""},
		{"../x", 0, "", "leaves the directory"},
		{"a/../../x", 1, "", "leaves the directory"},
		{"a/..", 0, "", "leaves the directory"},
		{"a/\xff", 0, "", "is not UTF-8"},
		{".tend-extract/x", 0, "", "a name tend keeps for itself"},
		{"app/.tend-old", 1, "", "a name tend keeps for itself"},
		{"app/.tend-old/x", 0, "app/.tend-old/x", ""},
	}
	for _, c := range cases {
		rel, ok, err := entryPath(c.name, c.strip)
		switch {
		case c.err != "":
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q strip %d: %v, want %q", c.name, c.strip, err, c.err)
			}
		case err != nil:
			t.Errorf("%q strip %d: %v", c.name, c.strip, err)
		case ok != (c.want != "") || rel != c.want:
			t.Errorf("%q strip %d: %q, %v; want %q", c.name, c.strip, rel, ok, c.want)
		}
	}
}

func TestArchiveFormat(t *testing.T) {
	tarball := buildTar(t, treeV1)
	// A plain tar whose first entry is named like the magic numbers is a
	// tar, as GNU tar reads it: its header's checksum is checked first.
	bzh := buildTar(t, []tarEntry{{name: "BZh-notes.txt", mode: 0o644, body: "notes"}})
	gzName := buildTar(t, []tarEntry{{name: "\x1f\x8b", mode: 0o644, body: "x"}})
	// A header whose checksum is wrong is not one.
	broken := slices.Clone(bzh)
	broken[100]++
	// Old tars summed the header's bytes as signed.
	signed := buildTar(t, []tarEntry{{name: "\xe2\x82\xac", mode: 0o644, body: "x"}})
	var sum int64
	for i, c := range signed[:512] {
		if i >= 148 && i < 156 {
			c = ' '
		}
		sum += int64(int8(c))
	}
	copy(signed[148:156], fmt.Sprintf("%06o\x00 ", sum))
	cases := []struct {
		name string
		head []byte
		want string
	}{
		{"nothing", nil, ""},
		{"gzip", gzipped(t, tarball), "gzip"},
		{"bzip2", []byte("BZh91AY&SY"), "bzip2"},
		{"xz", xzed(t, tarball), "xz"},
		{"zstd", zstded(t, tarball), "zstd"},
		{"zip", zipped(t, treeV1, true), "zip"},
		{"empty zip", []byte("PK\x05\x06\x00\x00"), "zip"},
		{"tar", tarball, "tar"},
		{"text", []byte("hello"), "tar"},
		{"tar named BZh", bzh, "tar"},
		{"tar named like gzip", gzName, "tar"},
		{"bad checksum", broken, "bzip2"},
		{"signed checksum", signed, "tar"},
	}
	for _, c := range cases {
		head := c.head
		if len(head) > tarBlock {
			head = head[:tarBlock]
		}
		if got := archiveFormat(head); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestArchiveOddTars extracts tars that are valid but look otherwise: one
// whose first entry is named like bzip2's magic number, and a GNU sparse
// file (tar --format=gnu -S of "head", a hole to 1 MiB, then "tail").
func TestArchiveOddTars(t *testing.T) {
	c := archiveCtx(t)
	dir := t.TempDir()
	s := archiveSpec(t, dir, buildTar(t, []tarEntry{{name: "BZh-notes.txt", mode: 0o644, body: "notes"}}), 0)
	if _, _, err := createArchive(c, s); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(s.Path, "BZh-notes.txt")); got != "notes" {
		t.Fatalf("BZh-notes.txt: %q", got)
	}

	sparse := archiveSpec(t, t.TempDir(), gnuSparseTar(t), 0)
	if _, _, err := createArchive(c, sparse); err != nil {
		t.Fatal(err)
	}
	archiveConverged(t, c, sparse)
	got := read(t, filepath.Join(sparse.Path, "f"))
	if len(got) != 1048580 || !strings.HasPrefix(got, "head\x00") || !strings.HasSuffix(got, "\x00tail") || strings.Trim(got[4:len(got)-4], "\x00") != "" {
		t.Fatalf("f: %d bytes, %q...%q", len(got), got[:8], got[len(got)-8:])
	}
}

// gnuSparseTar is a tar GNU tar 1.35 made with --format=gnu -S of a file f
// holding "head", a hole up to 1 MiB, then "tail": its entry has type 'S'.
func gnuSparseTar(t *testing.T) []byte {
	t.Helper()
	gz, err := base64.StdEncoding.DecodeString("H4sIAAAAAAACA+3QXQrCMAzA8RylR0hrFw/iCQoqKw4ftN7fzg/oEPVB5sP4/6AkJA0t2cv8tDKLY/TrTts4pvVE8d3Ke7NQG6JBNZi4zR/+JpdzSSfn5JgPuaT39771f9rOQ7ORex4n9VulqcfJ7McHngMv+l3aCgAAAAAAWLSS8sAWAAAAAAAAAGB5rpIaidgAKAAA")
	if err != nil {
		t.Fatal(err)
	}
	r, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if b[156] != tar.TypeGNUSparse {
		t.Fatalf("type %q", b[156])
	}
	return b
}

func TestZipMode(t *testing.T) {
	unix := func(m fs.FileMode) *zip.FileHeader {
		fh := &zip.FileHeader{Name: "x"}
		fh.SetMode(m)
		return fh
	}
	fat := func(name string, attrs uint32) *zip.FileHeader {
		return &zip.FileHeader{Name: name, ExternalAttrs: attrs}
	}
	cases := []struct {
		h    *zip.FileHeader
		want fs.FileMode
	}{
		{unix(0o750), 0o750},
		{unix(0o755 | fs.ModeSetuid), 0o755 | fs.ModeSetuid},
		{unix(fs.ModeDir | 0o700), 0o700},
		{unix(0), 0o644},
		{unix(fs.ModeDir), 0o755},
		{fat("FOO-UNAR.TXT", 0), 0o644},
		{fat("DIR/", 0x10), 0o755},
		{fat("RO.TXT", 0x01), 0o444},
	}
	for _, c := range cases {
		if got := zipMode(c.h); got != c.want {
			t.Errorf("%s %o: %v, want %v", c.h.Name, c.h.ExternalAttrs>>16, got, c.want)
		}
	}
}

// TestZipName reads backslashes as separators where unzip does: in names
// made on MS-DOS (FAT) that hold no "/".
func TestZipName(t *testing.T) {
	cases := []struct {
		name    string
		creator uint16
		want    string
	}{
		{`dir\file.txt`, 0, "dir/file.txt"},
		{`dir\sub\`, 0, "dir/sub/"},
		{`a/b\c`, 0, `a/b\c`},
		{`dir\file.txt`, 3 << 8, `dir\file.txt`},  // Unix
		{`dir\file.txt`, 11 << 8, `dir\file.txt`}, // NTFS
		{"dir/file.txt", 0, "dir/file.txt"},
	}
	for _, c := range cases {
		if got := zipName(&zip.FileHeader{Name: c.name, CreatorVersion: c.creator | 20}); got != c.want {
			t.Errorf("%q made on %d: %q, want %q", c.name, c.creator>>8, got, c.want)
		}
	}
}

// TestArchiveZipBackslashes extracts a zip a Windows tool made with
// backslashes between the components of its names, as unzip extracts it,
// and keeps a backslash in the name of an entry made on Unix.
func TestArchiveZipBackslashes(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, h := range []*zip.FileHeader{
		{Name: `dir\`, ExternalAttrs: 0x10},
		{Name: `dir\sub\file.txt`},
		{Name: `top.txt`},
	} {
		h.Method = zip.Store
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if h.ExternalAttrs == 0 {
			w.Write([]byte("x"))
		}
	}
	unix := &zip.FileHeader{Name: `back\slash`, Method: zip.Store}
	unix.SetMode(0o644)
	w, err := zw.CreateHeader(unix)
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("y"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	c := archiveCtx(t)
	s := archiveSpec(t, t.TempDir(), buf.Bytes(), 0)
	if _, _, err := createArchive(c, s); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range treeListing(t, s.Path) {
		f := strings.Fields(l)
		got = append(got, f[0]+" "+f[1])
	}
	want := []string{". drwxr-xr-x", `back\slash -rw-r--r--`, "dir drwxr-xr-x", "dir/sub drwxr-xr-x", "dir/sub/file.txt -rw-r--r--", "top.txt -rw-r--r--"}
	sameListing(t, got, want)
}

// TestArchiveFormats extracts one tree from every format into one
// manifest.
func TestArchiveFormats(t *testing.T) {
	tarball := buildTar(t, treeV1)
	formats := []struct {
		name string
		b    []byte
	}{
		{"tar", tarball},
		{"gzip", gzipped(t, tarball)},
		{"bzip2", bzipped(t)},
		{"xz", xzed(t, tarball)},
		{"zstd", zstded(t, tarball)},
		{"zip", zipped(t, treeV1, true)},
	}
	var want []extracted
	for _, f := range formats {
		c := archiveCtx(t)
		s := archiveSpec(t, t.TempDir(), f.b, 1)
		if _, own, err := createArchive(c, s); err != nil || own != state.Owned {
			t.Fatalf("%s: %v, %s", f.name, err, own)
		}
		archiveConverged(t, c, s)
		m, err := readManifest(c, s.Path)
		if err != nil || m == nil {
			t.Fatalf("%s: manifest %v", f.name, err)
		}
		if want == nil {
			want = m.Entries
			continue
		}
		if !reflect.DeepEqual(m.Entries, want) {
			t.Errorf("%s: %+v\nwant %+v", f.name, m.Entries, want)
		}
	}
	paths := []string{}
	for _, e := range want {
		paths = append(paths, strings.Join(slices.DeleteFunc([]string{e.Path, e.Type, e.Mode, e.Target}, func(s string) bool { return s == "" }), " "))
	}
	if got := strings.Join(paths, "\n"); got != strings.TrimSpace(`
. dir 0755
bin dir 0755
bin/tool file 0755
lib dir 0750
lib/data file 0600
share dir 0755
share/doc.txt file 0644
share/link symlink doc.txt`) {
		t.Errorf("manifest:\n%s", got)
	}
	if want[2].MTime != archiveTime.UnixNano() || want[2].SHA256 != sha256Hex([]byte("#!/bin/sh\necho tool 1.0\n")) || want[2].Size != 24 {
		t.Errorf("tool: %+v", want[2])
	}

	// A zip made on FAT has no modes: 0644 and 0755.
	c := archiveCtx(t)
	s := archiveSpec(t, t.TempDir(), zipped(t, []tarEntry{
		{name: "DIR/", dir: true}, {name: "DIR/FOO-UNAR.TXT", body: "x"},
	}, false), 0)
	if _, _, err := createArchive(c, s); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]fs.FileMode{"DIR": fs.ModeDir | 0o755, "DIR/FOO-UNAR.TXT": 0o644} {
		if fi, err := os.Lstat(filepath.Join(s.Path, p)); err != nil || fi.Mode() != want {
			t.Errorf("%s: %v, want %v", p, fi.Mode(), want)
		}
	}
}

func TestArchiveExtract(t *testing.T) {
	c := archiveCtx(t)
	s := archiveSpec(t, t.TempDir(), gzipped(t, buildTar(t, []tarEntry{
		{name: "./", mode: 0o700, dir: true},
		{name: "./a/f", mode: 0o644, body: "first"},
		{name: "./a/f", mode: 0o640, body: "second"},
		{name: "./a/g", hard: "./a/f"},
		{name: "./a/l", link: "/nowhere"},
		{name: "./a/l", mode: 0o644, body: "a file now"},
		{name: "./a/m", mode: 0o644, body: "a link next"},
		{name: "./a/m", link: "f"},
		{name: "./ro/", mode: 0o555, dir: true},
		{name: "./ro/f", mode: 0o444, body: "read only"},
		{name: "./ro/", mode: 0o555, dir: true},
		{name: "./bin/su", mode: 0o4755, body: "setuid"},
		{name: "/abs/f", mode: 0o644, body: "absolute"},
		{name: "./くらとみ/ファイル.txt", mode: 0o644, body: "non-ASCII"},
		{name: "./a b/'q\"$x", mode: 0o644, body: "quotable"},
	})), 0)
	if _, _, err := createArchive(c, s); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(s.Path, "ro"), 0o755) })
	archiveConverged(t, c, s)
	got := treeListing(t, s.Path)
	uid := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	mtime := archiveTime.Local().String()
	want := []string{
		". drwxr-xr-x " + uid,
		"a b drwxr-xr-x " + uid,
		fmt.Sprintf("a b/'q\"$x -rw-r--r-- %s 8 %s \"quotable\"", uid, mtime),
		"a drwxr-xr-x " + uid,
		fmt.Sprintf("a/f -rw-r----- %s 6 %s \"second\"", uid, mtime),
		fmt.Sprintf("a/g -rw-r----- %s 6 %s \"second\"", uid, mtime),
		fmt.Sprintf("a/l -rw-r--r-- %s 10 %s \"a file now\"", uid, mtime),
		"a/m Lrwxrwxrwx " + uid + " -> f",
		"abs drwxr-xr-x " + uid,
		fmt.Sprintf("abs/f -rw-r--r-- %s 8 %s \"absolute\"", uid, mtime),
		"bin drwxr-xr-x " + uid,
		fmt.Sprintf("bin/su urwxr-xr-x %s 6 %s \"setuid\"", uid, mtime),
		"ro dr-xr-xr-x " + uid,
		fmt.Sprintf("ro/f -r--r--r-- %s 9 %s \"read only\"", uid, mtime),
		"くらとみ drwxr-xr-x " + uid,
		fmt.Sprintf("くらとみ/ファイル.txt -rw-r--r-- %s 9 %s \"non-ASCII\"", uid, mtime),
	}
	sort.Strings(want)
	sameListing(t, got, want)
	f, _ := os.Stat(filepath.Join(s.Path, "a/f"))
	g, _ := os.Stat(filepath.Join(s.Path, "a/g"))
	if !os.SameFile(f, g) {
		t.Error("a/g is not a hard link of a/f")
	}
	// Removing an owned archive deletes the directory and its manifest. (The
	// test's user cannot delete from a read-only directory, root can.)
	os.Chmod(filepath.Join(s.Path, "ro"), 0o755)
	if err := (archiveImpl{}).Delete(c, s, state.Owned, archiveData{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(s.Path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("directory left: %v", err)
	}
	if _, err := os.Lstat(manifestPath(c, s.Path)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("manifest left: %v", err)
	}
	// Again: nothing to do.
	if err := (archiveImpl{}).Delete(c, s, state.Owned, archiveData{}); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveManifest(t *testing.T) {
	c := archiveCtx(t)
	s := archiveSpec(t, t.TempDir(), buildTar(t, treeV1), 1)
	if _, _, err := createArchive(c, s); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(c.DataDir, "archive-"+sha256Hex([]byte(s.Path))[:16]+".json")
	fi, err := os.Stat(p)
	if err != nil || fi.Mode() != 0o600 {
		t.Fatalf("manifest %v, %v", fi, err)
	}
	if fi, err := os.Stat(c.DataDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("data dir %v, %v", fi, err)
	}
	// A manifest that does not parse reads as none: the directory is there,
	// with nothing known extracted.
	os.WriteFile(p, []byte("{"), 0o600)
	if o, exists, err := (archiveImpl{}).Read(c, s); err != nil || !exists || !reflect.DeepEqual(o, archiveObserved{}) {
		t.Fatalf("read %+v, %v, %v", o, exists, err)
	}
}

func TestArchiveReadsAFileAsAnError(t *testing.T) {
	c := archiveCtx(t)
	dir := t.TempDir()
	s := archiveSpec(t, dir, buildTar(t, treeV1), 1)
	write(t, s.Path, "file", 0o644)
	if _, _, err := (archiveImpl{}).Read(c, s); err == nil || !strings.Contains(err.Error(), "exists but is not a directory") {
		t.Fatalf("file: %v", err)
	}
	os.Remove(s.Path)
	os.Mkdir(filepath.Join(dir, "real"), 0o755)
	os.Symlink("real", s.Path)
	if _, _, err := (archiveImpl{}).Read(c, s); err == nil || !strings.Contains(err.Error(), "exists but is not a directory") {
		t.Fatalf("symlink: %v", err)
	}
}

func TestArchiveExtractErrors(t *testing.T) {
	random := make([]byte, 1000)
	rand.NewChaCha8([32]byte{1}).Read(random)
	cases := []struct {
		name    string
		archive []byte
		strip   int
		spec    func(s *ArchiveSpec)
		want    string
	}{
		{"wrong sha256", buildTar(t, treeV1), 0, func(s *ArchiveSpec) { s.SHA256 = strings.Repeat("0", 64) },
			"has SHA-256 " + sha256Hex(buildTar(t, treeV1)) + ", not the expected " + strings.Repeat("0", 64)},
		{"missing source", nil, 0, func(s *ArchiveSpec) { s.Source = "/nonexistent/x.tgz" },
			"/nonexistent/x.tgz does not exist: refer to the resource that makes it, as in source = download.<name>.path"},
		{"gzip of text", gzipped(t, []byte("just text\n")), 0, nil, "is not a tar or zip archive"},
		{"gzip of nothing", gzipped(t, nil), 0, nil, "is not a tar or zip archive"},
		{"random bytes", random, 0, nil, "is not a tar or zip archive"},
		{"0 bytes", []byte{}, 0, nil, "is not a tar or zip archive"},
		{"text", []byte("hello\n"), 0, nil, "is not a tar or zip archive"},
		{"dot dot", buildTar(t, []tarEntry{{name: "a", mode: 0o644, body: "a"}, {name: "../x", mode: 0o644, body: "x"}}), 0, nil,
			`entry "../x" leaves the directory`},
		{"zip slip", zipped(t, []tarEntry{{name: "../../x", mode: 0o644, body: "x"}}, true), 0, nil,
			`entry "../../x" leaves the directory`},
		{"entry under a symlink", buildTar(t, []tarEntry{{name: "a", link: "/etc"}, {name: "a/passwd", mode: 0o644, body: "x"}}), 0, nil,
			`entry "a/passwd" is inside "a", which is not a directory`},
		{"FIFO", buildTar(t, []tarEntry{{name: "f", mode: 0o644, typ: tar.TypeFifo}}), 0, nil,
			`entry "f" is a FIFO, which tend does not extract`},
		{"device", buildTar(t, []tarEntry{{name: "d", mode: 0o644, typ: tar.TypeBlock}}), 0, nil,
			`entry "d" is a block device, which tend does not extract`},
		{"empty tar", buildTar(t, nil), 0, nil, "holds no entries"},
		{"strip too high", buildTar(t, treeV1), 3, nil, "holds no entries after removing 3 components"},
		{"not UTF-8", buildTar(t, []tarEntry{{name: "a\xff", mode: 0o644, body: "x"}}), 0, nil, "is not UTF-8"},
		{"hard link to nothing", buildTar(t, []tarEntry{{name: "g", hard: "f"}}), 0, nil, `entry "g" links to "f", which is not an earlier file`},
		{"file over a directory", buildTar(t, []tarEntry{{name: "a/", mode: 0o755, dir: true}, {name: "a", mode: 0o644, body: "x"}}), 0, nil,
			`entry "a" would replace a directory`},
		{"a name tend keeps", buildTar(t, []tarEntry{{name: ".tend-old/x", mode: 0o644, body: "x"}}), 0, nil, "a name tend keeps for itself"},
		{"missing parent", buildTar(t, treeV1), 1, func(s *ArchiveSpec) { s.Path = filepath.Join(filepath.Dir(s.Path), "missing", "app") },
			"does not exist: create it first, with a directory resource in depends_on"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := archiveCtx(t)
			dir := t.TempDir()
			s := archiveSpec(t, dir, tc.archive, tc.strip)
			if tc.spec != nil {
				tc.spec(s)
			}
			_, _, err := createArchive(c, s)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if entries, _ := os.ReadDir(dir); len(entries) > 0 {
				t.Fatalf("left %v", entries)
			}
			if entries, _ := os.ReadDir(c.DataDir); len(entries) > 0 {
				t.Fatalf("left a manifest: %v", entries)
			}

			// Adopting a directory with the same archive changes nothing in
			// it either.
			if tc.name == "missing parent" {
				return
			}
			os.Mkdir(s.Path, 0o750)
			write(t, filepath.Join(s.Path, "kept"), "kept", 0o600)
			before := treeListing(t, s.Path)
			if _, _, err := createArchive(c, s); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("adopting: err = %v, want %q", err, tc.want)
			}
			sameListing(t, treeListing(t, s.Path), before)
			if entries, _ := os.ReadDir(c.BackupDir); len(entries) > 0 {
				t.Fatalf("left a backup: %v", entries)
			}
		})
	}
}

func TestArchiveChanges(t *testing.T) {
	c := archiveCtx(t)
	s := archiveSpec(t, t.TempDir(), buildTar(t, append(slices.Clone(treeV1),
		tarEntry{name: "app-1.0/share/same", mode: 0o644, body: "1234"},
		tarEntry{name: "app-1.0/share/touched", mode: 0o644, body: "touched"},
		tarEntry{name: "app-1.0/share/managed", mode: 0o644, body: "managed"},
		tarEntry{name: "app-1.0/more/a", mode: 0o644, body: "a"},
		tarEntry{name: "app-1.0/more/b", mode: 0o644, body: "b"},
	)), 1)
	if _, _, err := createArchive(c, s); err != nil {
		t.Fatal(err)
	}
	archiveConverged(t, c, s)
	p := func(rel string) string { return filepath.Join(s.Path, rel) }
	f, _ := os.OpenFile(p("share/doc.txt"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("appended\n")
	f.Close()
	os.Remove(p("bin/tool"))
	os.Chmod(p("share"), 0o700)
	os.Remove(p("share/link"))
	os.Symlink("elsewhere", p("share/link"))
	os.Remove(p("lib/data"))
	os.Mkdir(p("lib/data"), 0o755)
	// Same size, other content: the moved mtime makes it hashed.
	os.WriteFile(p("share/same"), []byte("abcd"), 0o644)
	// A touch alone is no change.
	now := time.Now()
	os.Chtimes(p("share/touched"), now, now)
	// What another resource manages is not the archive's to report, and
	// what is in another resource's directory still is.
	os.WriteFile(p("share/managed"), []byte("tend's own"), 0o644)
	c.Managed[p("share/managed")] = true
	os.Chmod(p("lib"), 0o700)
	c.Managed[p("lib")] = true

	o, _, err := archiveImpl{}.Read(c, s)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"bin/tool: missing", "lib/data: type", "share: mode", "share/doc.txt: content", "share/link: target", "share/same: content"}
	if !slices.Equal(o.Changed, want) {
		t.Fatalf("changed %q\nwant %q", o.Changed, want)
	}
	// Under another resource's link, nothing is the archive's.
	os.RemoveAll(p("lib"))
	os.Symlink(".", p("lib"))
	want = slices.Delete(want, 1, 2)
	if o, _, _ = (archiveImpl{}).Read(c, s); !slices.Equal(o.Changed, want) {
		t.Fatalf("under a managed link: changed %q\nwant %q", o.Changed, want)
	}
	delete(c.Managed, p("lib"))
	if o, _, _ = (archiveImpl{}).Read(c, s); !slices.Contains(o.Changed, "lib: type") || !slices.Contains(o.Changed, "lib/data: missing") {
		t.Fatalf("lib replaced: %q", o.Changed)
	}

	// Update puts every change back, and leaves the managed entry alone.
	if err := (archiveImpl{}).Update(c, s, o, archiveData{}); err != nil {
		t.Fatal(err)
	}
	archiveConverged(t, c, s)
	if read(t, p("share/managed")) != "tend's own" || read(t, p("share/doc.txt")) != "the documentation\n" {
		t.Fatal("not converged")
	}

	// At most 10 entries are named.
	for _, rel := range []string{"bin", "lib", "more", "share"} {
		os.RemoveAll(p(rel))
	}
	delete(c.Managed, p("share/managed"))
	o, _, _ = archiveImpl{}.Read(c, s)
	if len(o.Changed) != 11 || o.Changed[9] != "share/link: missing" || o.Changed[10] != "and 3 more" {
		t.Fatalf("changed %q", o.Changed)
	}
}

func TestArchiveUpdate(t *testing.T) {
	c := archiveCtx(t)
	dir := t.TempDir()
	s := archiveSpec(t, dir, buildTar(t, treeV1), 1)
	d, _, err := createArchive(c, s)
	if err != nil {
		t.Fatal(err)
	}
	p := func(rel string) string { return filepath.Join(s.Path, rel) }
	// What the software writes stays: a new file, and one in lib, which v2
	// keeps.
	os.Mkdir(p("logs"), 0o755)
	write(t, p("logs/a"), "log", 0o644)
	write(t, p("lib/extra"), "extra", 0o644)
	v2 := archiveSpec(t, dir, buildTar(t, treeV2), 1)
	o, _, _ := archiveImpl{}.Read(c, v2)
	if err := (archiveImpl{}).Update(c, v2, o, d); err != nil {
		t.Fatal(err)
	}
	archiveConverged(t, c, v2)
	if read(t, p("bin/tool")) != "#!/bin/sh\necho tool 2.0\n" || read(t, p("etc/new.txt")) != "new\n" ||
		read(t, p("logs/a")) != "log" || read(t, p("lib/extra")) != "extra" {
		t.Fatal("not updated")
	}
	for _, gone := range []string{"share", "lib/data"} {
		if _, err := os.Lstat(p(gone)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s left: %v", gone, err)
		}
	}
	if left, _ := filepath.Glob(p(".tend-*")); len(left) > 0 {
		t.Fatalf("left %v", left)
	}
	// Removing it deletes everything.
	if err := (archiveImpl{}).Delete(c, v2, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) > 0 {
		t.Fatalf("left %v", entries)
	}
}

// adoptFixture makes dir/app as it is before tend adopts it: an older
// bin/tool, share 0750, an extra conf/local.cfg, the directory 0750.
func adoptFixture(t *testing.T, dir string) string {
	t.Helper()
	app := filepath.Join(dir, "app")
	for _, d := range []string{"app", "app/bin", "app/share", "app/conf"} {
		os.Mkdir(filepath.Join(dir, d), 0o755)
	}
	write(t, filepath.Join(app, "bin/tool"), "old tool", 0o700)
	write(t, filepath.Join(app, "conf/local.cfg"), "local", 0o600)
	write(t, filepath.Join(app, "share/link"), "a file where the archive has a link", 0o644)
	os.Chmod(filepath.Join(app, "share"), 0o750)
	os.Chmod(app, 0o750)
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	os.Chtimes(filepath.Join(app, "bin/tool"), old, old)
	return app
}

func TestArchiveAdoptsAndRestores(t *testing.T) {
	c := archiveCtx(t)
	dir := t.TempDir()
	app := adoptFixture(t, dir)
	before := treeListing(t, app)
	s := archiveSpec(t, dir, buildTar(t, treeV1), 1)
	d, own, err := createArchive(c, s)
	if err != nil || own != state.Adopted {
		t.Fatalf("%v, %s", err, own)
	}
	archiveConverged(t, c, s)
	if d.Backup != backupPath(c, s.Path, s.Path) || d.Original == nil || d.Original.Mode != "0750" {
		t.Fatalf("data %+v", d)
	}
	if read(t, filepath.Join(app, "bin/tool")) != "#!/bin/sh\necho tool 1.0\n" || read(t, filepath.Join(app, "conf/local.cfg")) != "local" {
		t.Fatal("not extracted")
	}
	if got := treeListing(t, d.Backup); len(got) != 5 { // ., bin, bin/tool, share, share/link
		t.Fatalf("backup: %q", got)
	}

	// Update: v2 drops share and lib/data. share/link was original: it stays
	// in the backup.
	v2 := archiveSpec(t, dir, buildTar(t, treeV2), 1)
	o, _, _ := archiveImpl{}.Read(c, v2)
	if err := (archiveImpl{}).Update(c, v2, o, d); err != nil {
		t.Fatal(err)
	}
	archiveConverged(t, c, v2)

	if err := (archiveImpl{}).Delete(c, v2, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	sameListing(t, treeListing(t, app), before)
	if _, err := os.Lstat(d.Backup); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("backup left: %v", err)
	}
	if _, err := os.Lstat(manifestPath(c, s.Path)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("manifest left: %v", err)
	}
	// Again: nothing to do, nothing lost.
	if err := (archiveImpl{}).Delete(c, v2, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	sameListing(t, treeListing(t, app), before)
}

// TestArchiveSharedDirectory adopts a directory that holds other things:
// removal leaves only them.
func TestArchiveSharedDirectory(t *testing.T) {
	c := archiveCtx(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "app")
	os.Mkdir(bin, 0o755)
	write(t, filepath.Join(bin, "other"), "other", 0o755)
	before := treeListing(t, bin)
	s := archiveSpec(t, dir, gzipped(t, buildTar(t, []tarEntry{
		{name: "tool", mode: 0o755, body: "tool"},
		{name: "README", mode: 0o644, body: "readme"},
	})), 0)
	d, own, err := createArchive(c, s)
	if err != nil || own != state.Adopted {
		t.Fatalf("%v, %s", err, own)
	}
	if err := (archiveImpl{}).Delete(c, s, own, d); err != nil {
		t.Fatal(err)
	}
	sameListing(t, treeListing(t, bin), before)
}

// TestArchiveInstallUndo fails installs halfway: the tree is as it was.
func TestArchiveInstallUndo(t *testing.T) {
	failAt := func(n int) {
		i := 0
		placeHook = func(rel string) error {
			if i++; i == n {
				return fmt.Errorf("injected failure at %s", rel)
			}
			return nil
		}
		t.Cleanup(func() { placeHook = nil })
	}
	noScratch := func(app string) {
		t.Helper()
		if left, _ := filepath.Glob(filepath.Join(app, ".tend-*")); len(left) > 0 {
			t.Fatalf("left %v", left)
		}
	}

	// An update of an owned archive, with extras and a hand-made file in
	// the way.
	c := archiveCtx(t)
	dir := t.TempDir()
	s := archiveSpec(t, dir, buildTar(t, treeV1), 1)
	d, _, err := createArchive(c, s)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(s.Path, "lib/extra"), "extra", 0o644)
	os.Mkdir(filepath.Join(s.Path, "etc"), 0o700)
	write(t, filepath.Join(s.Path, "etc/new.txt"), "by hand", 0o600)
	os.Chmod(filepath.Join(s.Path, "lib"), 0o700)
	before := treeListing(t, s.Path)
	manifest, _ := os.ReadFile(manifestPath(c, s.Path))
	v2 := archiveSpec(t, dir, buildTar(t, treeV2), 1)
	// Placed are bin/tool, then etc/new.txt, once the hand-made one is set
	// aside.
	failAt(2)
	o, _, _ := archiveImpl{}.Read(c, v2)
	if err := (archiveImpl{}).Update(c, v2, o, d); err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("err = %v", err)
	}
	sameListing(t, treeListing(t, s.Path), before)
	noScratch(s.Path)
	if now, _ := os.ReadFile(manifestPath(c, s.Path)); !bytes.Equal(now, manifest) {
		t.Fatal("manifest changed")
	}

	// An adoption.
	c = archiveCtx(t)
	dir = t.TempDir()
	app := adoptFixture(t, dir)
	before = treeListing(t, app)
	// The fifth placed is share/link, once the original is backed up.
	failAt(5)
	s = archiveSpec(t, dir, buildTar(t, treeV1), 1)
	if _, _, err := createArchive(c, s); err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("err = %v", err)
	}
	sameListing(t, treeListing(t, app), before)
	noScratch(app)
	if entries, _ := os.ReadDir(c.BackupDir); len(entries) > 0 {
		t.Fatalf("left a backup: %v", entries)
	}
	if _, err := os.Lstat(manifestPath(c, s.Path)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("left a manifest: %v", err)
	}
}

// TestArchiveBackupOnAnotherFilesystem adopts a directory whose backup is
// on another filesystem: originals are copied there and back.
func TestArchiveBackupOnAnotherFilesystem(t *testing.T) {
	dir := t.TempDir()
	c := archiveCtx(t)
	c.BackupDir = filepath.Join(otherFilesystem(t, dir), "backups")
	app := adoptFixture(t, dir)
	before := treeListing(t, app)
	s := archiveSpec(t, dir, buildTar(t, treeV1), 1)
	d, own, err := createArchive(c, s)
	if err != nil || own != state.Adopted {
		t.Fatalf("%v, %s", err, own)
	}
	archiveConverged(t, c, s)
	if err := (archiveImpl{}).Delete(c, s, own, d); err != nil {
		t.Fatal(err)
	}
	sameListing(t, treeListing(t, app), before)
}

// TestArchiveLinkInPlaceOfDirectory replaces a directory of the archive by
// a link, to another directory of the tree or out of it: what is under the
// link is not the archive's, so Read reports it missing, an upgrade that
// drops it deletes nothing there, a repair puts the directory back, and
// removing an adopted archive deletes nothing there either.
func TestArchiveLinkInPlaceOfDirectory(t *testing.T) {
	v1 := buildTar(t, []tarEntry{{name: "lib/old", mode: 0o644, body: "old"}, {name: "bin/tool", mode: 0o755, body: "1"}})
	v2 := buildTar(t, []tarEntry{{name: "bin/tool", mode: 0o755, body: "2"}})
	for _, target := range []string{"inside", "outside"} {
		t.Run(target, func(t *testing.T) {
			setup := func(t *testing.T, adopt bool) (*resource.Ctx, string, *ArchiveSpec, archiveData, string) {
				c := archiveCtx(t)
				dir := t.TempDir()
				app := filepath.Join(dir, "app")
				if adopt {
					os.Mkdir(app, 0o755)
				}
				s := archiveSpec(t, dir, v1, 0)
				d, _, err := createArchive(c, s)
				if err != nil {
					t.Fatal(err)
				}
				// mine/old is not the archive's, whatever its name.
				mine := filepath.Join(app, "mine")
				if target == "outside" {
					mine = filepath.Join(t.TempDir(), "mine")
				}
				os.Mkdir(mine, 0o755)
				write(t, filepath.Join(mine, "old"), "precious", 0o644)
				os.RemoveAll(filepath.Join(app, "lib"))
				os.Symlink(mine, filepath.Join(app, "lib"))
				return c, dir, s, d, mine
			}
			intact := func(t *testing.T, mine string) {
				t.Helper()
				if got := read(t, filepath.Join(mine, "old")); got != "precious" {
					t.Fatalf("mine/old: %q", got)
				}
			}

			c, dir, s, d, mine := setup(t, false)
			o, _, err := archiveImpl{}.Read(c, s)
			if err != nil || !slices.Equal(o.Changed, []string{"lib: type", "lib/old: missing"}) {
				t.Fatalf("changed %q, %v", o.Changed, err)
			}
			// A repair puts the directory back, setting the link aside.
			if err := (archiveImpl{}).Update(c, s, o, d); err != nil {
				t.Fatal(err)
			}
			archiveConverged(t, c, s)
			intact(t, mine)
			if read(t, filepath.Join(s.Path, "lib/old")) != "old" {
				t.Fatal("lib not put back")
			}
			// An upgrade dropping lib/old, with the link back in place.
			os.RemoveAll(filepath.Join(s.Path, "lib"))
			os.Symlink(mine, filepath.Join(s.Path, "lib"))
			up := archiveSpec(t, dir, v2, 0)
			if err := (archiveImpl{}).Update(c, up, o, d); err != nil {
				t.Fatal(err)
			}
			archiveConverged(t, c, up)
			intact(t, mine)
			if fi, err := os.Lstat(filepath.Join(s.Path, "lib")); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
				t.Fatalf("lib: %v, %v", fi, err)
			}

			// Removing an adopted archive.
			c, _, s, d, mine = setup(t, true)
			if err := (archiveImpl{}).Delete(c, s, state.Adopted, d); err != nil {
				t.Fatal(err)
			}
			intact(t, mine)
			if _, err := os.Lstat(filepath.Join(s.Path, "bin/tool")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("bin/tool left: %v", err)
			}
		})
	}
}

// TestArchiveReplacesOnlyWhatDiffers repairs and upgrades: entries already
// as the archive has them keep their inode, so their label and ACLs; what
// differs is replaced.
func TestArchiveReplacesOnlyWhatDiffers(t *testing.T) {
	c := archiveCtx(t)
	dir := t.TempDir()
	s := archiveSpec(t, dir, buildTar(t, treeV1), 1)
	d, _, err := createArchive(c, s)
	if err != nil {
		t.Fatal(err)
	}
	p := func(rel string) string { return filepath.Join(s.Path, rel) }
	inode := func(rel string) uint64 {
		t.Helper()
		fi, err := os.Lstat(p(rel))
		if err != nil {
			t.Fatal(err)
		}
		return statOf(fi).Ino
	}
	before := map[string]uint64{}
	for _, rel := range []string{"bin/tool", "share/link", "lib/data"} {
		before[rel] = inode(rel)
	}
	os.Remove(p("share/doc.txt"))
	o, _, _ := archiveImpl{}.Read(c, s)
	if err := (archiveImpl{}).Update(c, s, o, d); err != nil {
		t.Fatal(err)
	}
	archiveConverged(t, c, s)
	for rel, ino := range before {
		if inode(rel) != ino {
			t.Errorf("repairing share/doc.txt replaced %s", rel)
		}
	}
	// v2 changes bin/tool (same size, same mtime: only the hash differs)
	// and keeps lib as it is.
	v2 := archiveSpec(t, dir, buildTar(t, treeV2), 1)
	o, _, _ = archiveImpl{}.Read(c, v2)
	if err := (archiveImpl{}).Update(c, v2, o, d); err != nil {
		t.Fatal(err)
	}
	archiveConverged(t, c, v2)
	if inode("bin/tool") == before["bin/tool"] || read(t, p("bin/tool")) != "#!/bin/sh\necho tool 2.0\n" {
		t.Error("bin/tool not replaced")
	}
	// A touched file whose content is the archive's stays too; its new
	// mtime is recorded, so it is not hashed again.
	now := time.Now()
	os.Chtimes(p("etc/new.txt"), now, now)
	ino := inode("etc/new.txt")
	o, _, _ = archiveImpl{}.Read(c, v2)
	if err := (archiveImpl{}).Update(c, v2, o, d); err != nil {
		t.Fatal(err)
	}
	m, _ := readManifest(c, s.Path)
	for _, e := range m.Entries {
		if e.Path == "etc/new.txt" && e.MTime != now.UnixNano() {
			t.Errorf("etc/new.txt recorded with mtime %d, not %d", e.MTime, now.UnixNano())
		}
	}
	if inode("etc/new.txt") != ino {
		t.Error("etc/new.txt replaced")
	}
}

// nestedPair returns a server's archive, extracted into dir/app, and an
// application's archive into its webapps/ROOT, both in c.Managed: the
// application is created after the server, as in one apply where its path
// refers to the server's, so its Create finds the server's page there and
// backs it up, though the engine records it owned.
func nestedPair(t *testing.T, c *resource.Ctx, dir, page string) (outer, inner *ArchiveSpec, d archiveData) {
	t.Helper()
	outer = archiveSpec(t, dir, buildTar(t, []tarEntry{
		{name: "bin/tool", mode: 0o755, body: "tool"},
		{name: "webapps/ROOT/index.html", mode: 0o644, body: page},
	}), 0)
	inner = archiveSpec(t, dir, buildTar(t, []tarEntry{
		{name: "index.html", mode: 0o644, body: "app's page"},
		{name: "app.jsp", mode: 0o644, body: "app"},
	}), 0)
	inner.Path = filepath.Join(outer.Path, "webapps/ROOT")
	c.Managed[outer.Path], c.Managed[inner.Path] = true, true
	if _, _, err := createArchive(c, outer); err != nil {
		t.Fatal(err)
	}
	d, _, err := createArchive(c, inner)
	if err != nil {
		t.Fatal(err)
	}
	if d.Backup == "" {
		t.Fatal("the application's Create backed up nothing")
	}
	archiveConverged(t, c, outer)
	archiveConverged(t, c, inner)
	return outer, inner, d
}

// gone fails the test unless nothing is at each path.
func gone(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s is left: %v", p, err)
		}
	}
}

// TestArchiveNested extracts an application into a directory of a server's
// archive, as into Tomcat's webapps/ROOT: a new server leaves the
// application alone, removing the server keeps the application, which stays
// in the config, and removing the application then puts back the server's
// page it replaced, as for a directory that was there before it.
func TestArchiveNested(t *testing.T) {
	c := archiveCtx(t)
	dir := t.TempDir()
	outer, inner, d := nestedPair(t, c, dir, "server's page")
	// A new server leaves the application alone.
	v2 := archiveSpec(t, dir, buildTar(t, []tarEntry{
		{name: "bin/tool", mode: 0o755, body: "tool"},
		{name: "webapps/ROOT/index.html", mode: 0o644, body: "server's page 2"},
	}), 0)
	o, _, _ := archiveImpl{}.Read(c, v2)
	if err := (archiveImpl{}).Update(c, v2, o, archiveData{}); err != nil {
		t.Fatal(err)
	}
	archiveConverged(t, c, v2)
	archiveConverged(t, c, inner)
	if got := read(t, filepath.Join(inner.Path, "index.html")); got != "app's page" {
		t.Fatalf("index.html: %q", got)
	}
	// Removing the server keeps the application.
	if err := (archiveImpl{}).Delete(c, v2, state.Owned, archiveData{}); err != nil {
		t.Fatal(err)
	}
	archiveConverged(t, c, inner)
	gone(t, filepath.Join(outer.Path, "bin"))
	// Removing the application, recorded owned, puts back what it replaced.
	c.Leaving = map[string]bool{inner.Path: true}
	if err := (archiveImpl{}).Delete(c, inner, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(inner.Path, "index.html")); got != "server's page" {
		t.Fatalf("index.html: %q", got)
	}
	gone(t, filepath.Join(inner.Path, "app.jsp"), d.Backup, manifestPath(c, inner.Path))
}

// TestArchiveNestedRemoval removes, in one apply, the application of
// TestArchiveNested alone, which gives the server its page back so the
// server converges, and both, in either order, which leaves nothing: no
// tree, no backup, no manifest.
func TestArchiveNestedRemoval(t *testing.T) {
	t.Run("application", func(t *testing.T) {
		c := archiveCtx(t)
		outer, inner, d := nestedPair(t, c, t.TempDir(), "server's page")
		c.Leaving = map[string]bool{inner.Path: true}
		if err := (archiveImpl{}).Delete(c, inner, state.Owned, d); err != nil {
			t.Fatal(err)
		}
		c.Managed, c.Leaving = map[string]bool{outer.Path: true}, nil
		archiveConverged(t, c, outer)
		gone(t, d.Backup, manifestPath(c, inner.Path))
	})
	// The application refers to the server, so it goes first.
	t.Run("application first", func(t *testing.T) {
		c := archiveCtx(t)
		outer, inner, d := nestedPair(t, c, t.TempDir(), "server's page")
		c.Leaving = map[string]bool{outer.Path: true, inner.Path: true}
		if err := (archiveImpl{}).Delete(c, inner, state.Owned, d); err != nil {
			t.Fatal(err)
		}
		if err := (archiveImpl{}).Delete(c, outer, state.Owned, archiveData{}); err != nil {
			t.Fatal(err)
		}
		gone(t, outer.Path, d.Backup, manifestPath(c, inner.Path), manifestPath(c, outer.Path))
	})
	// Written as literal paths, they go in the order of their addresses.
	t.Run("server first", func(t *testing.T) {
		c := archiveCtx(t)
		outer, inner, d := nestedPair(t, c, t.TempDir(), "server's page")
		c.Leaving = map[string]bool{outer.Path: true, inner.Path: true}
		if err := (archiveImpl{}).Delete(c, outer, state.Owned, archiveData{}); err != nil {
			t.Fatal(err)
		}
		if err := (archiveImpl{}).Delete(c, inner, state.Owned, d); err != nil {
			t.Fatal(err)
		}
		gone(t, outer.Path, d.Backup, manifestPath(c, inner.Path), manifestPath(c, outer.Path))
	})
}

// TestArchiveRemovesWhatLeavesWithIt removes an owned archive while a link
// in its directory, written with a literal path, leaves the config in the
// same apply, so it is in c.Managed and c.Leaving: the archive deletes it
// with the rest, whichever goes first. A link that stays is kept.
func TestArchiveRemovesWhatLeavesWithIt(t *testing.T) {
	c := archiveCtx(t)
	s := archiveSpec(t, t.TempDir(), buildTar(t, []tarEntry{{name: "v1/bin/tool", mode: 0o755, body: "tool"}}), 0)
	if _, _, err := createArchive(c, s); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(s.Path, "current")
	if err := os.Symlink("v1", link); err != nil {
		t.Fatal(err)
	}
	c.Managed[link] = true
	c.Leaving = map[string]bool{link: true}
	if err := (archiveImpl{}).Delete(c, s, state.Owned, archiveData{}); err != nil {
		t.Fatal(err)
	}
	gone(t, s.Path)

	if _, _, err := createArchive(c, s); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("v1", link); err != nil {
		t.Fatal(err)
	}
	c.Leaving = nil
	if err := (archiveImpl{}).Delete(c, s, state.Owned, archiveData{}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(link); err != nil || got != "v1" {
		t.Fatalf("the link that stays: %q, %v", got, err)
	}
	gone(t, filepath.Join(s.Path, "v1"))
}

// adoptReplacedFile makes dir/app holding a file conf, where the archives
// of the tests below have a directory conf/, and adopts it with one whose
// conf/ holds a.
func adoptReplacedFile(t *testing.T, c *resource.Ctx, dir string) (app string, before []string, d archiveData) {
	t.Helper()
	app = filepath.Join(dir, "app")
	os.Mkdir(app, 0o755)
	write(t, filepath.Join(app, "conf"), "original", 0o640)
	before = treeListing(t, app)
	s := archiveSpec(t, dir, buildTar(t, []tarEntry{{name: "conf/a", mode: 0o644, body: "a"}}), 0)
	d, own, err := createArchive(c, s)
	if err != nil || own != state.Adopted {
		t.Fatalf("%v, %s", err, own)
	}
	return app, before, d
}

// TestArchiveAdoptedUpgradeUnderReplacedFile upgrades an archive adopted
// where its directory conf/ replaced an original file conf. What someone
// put in conf/ since then is in the way of the new version's entries: it
// cannot be an original, as conf/ was not there before, so it is replaced,
// as in a directory tend created, and removal puts the file conf back.
func TestArchiveAdoptedUpgradeUnderReplacedFile(t *testing.T) {
	c := archiveCtx(t)
	dir := t.TempDir()
	app, before, d := adoptReplacedFile(t, c, dir)
	write(t, filepath.Join(app, "conf/b"), "mine", 0o644)
	os.Mkdir(filepath.Join(app, "conf/sub"), 0o700)
	v2 := archiveSpec(t, dir, buildTar(t, []tarEntry{
		{name: "conf/a", mode: 0o644, body: "a"},
		{name: "conf/b", mode: 0o644, body: "b from v2"},
		{name: "conf/sub/x", mode: 0o644, body: "x"},
	}), 0)
	o, _, _ := archiveImpl{}.Read(c, v2)
	if err := (archiveImpl{}).Update(c, v2, o, d); err != nil {
		t.Fatal(err)
	}
	archiveConverged(t, c, v2)
	if got := read(t, filepath.Join(app, "conf/b")); got != "b from v2" {
		t.Fatalf("conf/b: %q", got)
	}
	if got := treeListing(t, d.Backup); len(got) != 2 { // ., conf
		t.Fatalf("backup: %q", got)
	}
	if err := (archiveImpl{}).Delete(c, v2, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	sameListing(t, treeListing(t, app), before)
	gone(t, d.Backup)
}

// TestArchiveRemovalKeepsWhatItDidNotExtract removes an archive adopted
// where its directory conf/ replaced an original file conf, after the
// software wrote conf/local: the file cannot go back without deleting
// conf/local, so the removal fails, naming it, and changes nothing. Once
// conf/local is moved away, it restores.
func TestArchiveRemovalKeepsWhatItDidNotExtract(t *testing.T) {
	c := archiveCtx(t)
	app, before, d := adoptReplacedFile(t, c, t.TempDir())
	s := archiveSpec(t, filepath.Dir(app), buildTar(t, []tarEntry{{name: "conf/a", mode: 0o644, body: "a"}}), 0)
	write(t, filepath.Join(app, "conf/local"), "precious", 0o600)
	held := treeListing(t, app)
	err := archiveImpl{}.Delete(c, s, state.Adopted, d)
	want := fmt.Sprintf("cannot restore %s/conf: the archive's directory there holds %s/conf/local, which it did not extract: move that away first; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", app, app)
	if err == nil || err.Error() != want {
		t.Fatalf("got %v\nwant %s", err, want)
	}
	sameListing(t, treeListing(t, app), held)
	archiveConverged(t, c, s)

	if err := os.Remove(filepath.Join(app, "conf/local")); err != nil {
		t.Fatal(err)
	}
	if err := (archiveImpl{}).Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	sameListing(t, treeListing(t, app), before)
	gone(t, d.Backup, manifestPath(c, s.Path))
}

// TestArchivePutBackKeepsADirectoryThatHoldsSomething runs the removal of
// TestArchiveRemovalKeepsWhatItDidNotExtract again after a failure that
// came after the extracted entries were deleted: the manifest is gone, and
// putting the backup back still refuses to delete what conf/ holds.
func TestArchivePutBackKeepsADirectoryThatHoldsSomething(t *testing.T) {
	c := archiveCtx(t)
	app, _, d := adoptReplacedFile(t, c, t.TempDir())
	s := archiveSpec(t, filepath.Dir(app), buildTar(t, []tarEntry{{name: "conf/a", mode: 0o644, body: "a"}}), 0)
	write(t, filepath.Join(app, "conf/local"), "precious", 0o600)
	os.Remove(filepath.Join(app, "conf/a"))
	if err := removeManifest(c, s.Path); err != nil {
		t.Fatal(err)
	}
	err := archiveImpl{}.Delete(c, s, state.Adopted, d)
	if err == nil || !strings.Contains(err.Error(), "holds "+app+"/conf/local, which it did not extract") {
		t.Fatalf("got %v", err)
	}
	if got := read(t, filepath.Join(app, "conf/local")); got != "precious" {
		t.Fatalf("conf/local: %q", got)
	}
}

// TestArchiveMovesIntoItself changes an archive's path to a directory
// inside the old one: the old one's removal, after the new extraction,
// keeps it.
func TestArchiveMovesIntoItself(t *testing.T) {
	c := archiveCtx(t)
	dir := t.TempDir()
	tarball := buildTar(t, []tarEntry{{name: "a", mode: 0o644, body: "a"}})
	old := archiveSpec(t, dir, tarball, 0)
	if _, _, err := createArchive(c, old); err != nil {
		t.Fatal(err)
	}
	moved := archiveSpec(t, dir, tarball, 0)
	moved.Path = filepath.Join(old.Path, "v2")
	c.Managed = map[string]bool{moved.Path: true}
	if _, _, err := createArchive(c, moved); err != nil {
		t.Fatal(err)
	}
	if err := (archiveImpl{}).Delete(c, old, state.Owned, archiveData{}); err != nil {
		t.Fatal(err)
	}
	archiveConverged(t, c, moved)
	if _, err := os.Lstat(filepath.Join(old.Path, "a")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the old a is left: %v", err)
	}
	if _, err := os.Lstat(manifestPath(c, old.Path)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the old manifest is left: %v", err)
	}
}

// TestArchiveRestoresUnnamedOwner adopts a directory owned by a uid and a
// gid without names, as tar leaves one it extracted by hand, and puts them
// back at removal. It needs root, to chown.
func TestArchiveRestoresUnnamedOwner(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	uid, gid := unnamedIDs(t)
	c := archiveCtx(t)
	dir := t.TempDir()
	app := filepath.Join(dir, "app")
	os.Mkdir(app, 0o750)
	write(t, filepath.Join(app, "keep"), "mine", 0o644)
	for _, p := range []string{app, filepath.Join(app, "keep")} {
		if err := os.Lchown(p, uid, gid); err != nil {
			t.Fatal(err)
		}
	}
	before := treeListing(t, app)
	s := archiveSpec(t, dir, buildTar(t, []tarEntry{{name: "tool", mode: 0o755, body: "tool"}}), 0)
	d, own, err := createArchive(c, s)
	if err != nil || own != state.Adopted {
		t.Fatalf("%v, %s", err, own)
	}
	if want := (meta{Mode: "0750", Owner: strconv.Itoa(uid), Group: strconv.Itoa(gid)}); *d.Original != want {
		t.Fatalf("original %+v, want %+v", *d.Original, want)
	}
	if err := (archiveImpl{}).Delete(c, s, own, d); err != nil {
		t.Fatal(err)
	}
	sameListing(t, treeListing(t, app), before)
}

// unnamedIDs returns a uid and a gid that have no name on this host.
func unnamedIDs(t *testing.T) (uid, gid int) {
	t.Helper()
	for id := 4242; id < 5000; id++ {
		_, uerr := user.LookupId(strconv.Itoa(id))
		_, gerr := user.LookupGroupId(strconv.Itoa(id + 1))
		if uerr != nil && gerr != nil {
			return id, id + 1
		}
	}
	t.Skip("no unnamed uid and gid")
	return 0, 0
}
