package e2e

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/resources"
)

// archiveEntry is an entry of a test archive.
type archiveEntry struct {
	name string
	mode int64
	body string
	link string // a symlink's target
	hard string // a hard link's file
	dir  bool
	typ  byte // another tar type, such as tar.TypeFifo
}

var archiveTime = time.Date(2024, 5, 6, 7, 8, 10, 0, time.UTC)

// archiveTreeV1 is the tree of pkg/resources' format tests, which
// ../pkg/resources/testdata/archive-tree.tar.bz2 holds: no entries for the
// top folder, bin and share, which are implied.
var archiveTreeV1 = []archiveEntry{
	{name: "app-1.0/bin/tool", mode: 0o755, body: "#!/bin/sh\necho tool 1.0\n"},
	{name: "app-1.0/share/doc.txt", mode: 0o644, body: "the documentation\n"},
	{name: "app-1.0/share/link", mode: 0o777, link: "doc.txt"},
	{name: "app-1.0/lib/", mode: 0o750, dir: true},
	{name: "app-1.0/lib/data", mode: 0o600, body: "data"},
}

func tarOf(t *testing.T, entries []archiveEntry) []byte {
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
			tw.Write([]byte(e.body))
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func gzipOf(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

func xzOf(t *testing.T, b []byte) []byte {
	var buf bytes.Buffer
	w, err := xz.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

func zstdOf(t *testing.T, b []byte) []byte {
	var buf bytes.Buffer
	w, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

// zipOf builds a zip made on Unix, with the entries' modes, or on FAT,
// without any.
func zipOf(t *testing.T, entries []archiveEntry, unix bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		fh := &zip.FileHeader{Name: e.name, Method: zip.Deflate, Modified: archiveTime}
		mode, body := fs.FileMode(e.mode&0o777), e.body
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

// putArchive writes an archive to /root/tend-e2e-<name> on the host, as a
// fixture, and returns its path and SHA-256.
func putArchive(h *host, name string, b []byte) (path, sum string) {
	h.t.Helper()
	path = "/root/tend-e2e-" + name
	h.fixture("echo "+base64.StdEncoding.EncodeToString(b)+" | base64 -d > "+path, "rm -f "+path)
	s := sha256.Sum256(b)
	return path, hex.EncodeToString(s[:])
}

// archiveBlock is an archive resource.
func archiveBlock(name, path, source, sum string, strip int, extra ...string) string {
	return fmt.Sprintf(`
archive %q {
  path             = %q
  source           = %q
  sha256           = %q
  strip_components = %d
  %s
}`, name, path, source, sum, strip, strings.Join(extra, "\n  "))
}

// archiveListing lists dir on the host: the directory's own mode, owner and
// group, then each entry as "path type mode owner group[ -> target]", then
// each file's SHA-256 and path, in byte order.
func archiveListing(h *host, dir string) string {
	h.t.Helper()
	return h.sh("cd " + dir + " && stat -c '%a %U %G' . && find . -mindepth 1 -printf '%P %y %m %u %g -> %l\\n' | sed 's/ -> $//' | LC_ALL=C sort && find . -type f -exec sha256sum {} + | LC_ALL=C sort -k2")
}

// manifestOf is the path of the manifest of the archive extracted into dir.
func manifestOf(dir string) string {
	s := sha256.Sum256([]byte(dir))
	return "/var/lib/tend/data/archive-" + hex.EncodeToString(s[:])[:16] + ".json"
}

// changedDrift returns the "changed" attribute that drift reports for addr.
func changedDrift(p *engine.Plan, addr string) []string {
	for _, d := range p.Drift {
		if d.Address != addr {
			continue
		}
		for _, f := range d.Diff {
			if f.Attr == "changed" {
				var out []string
				for _, v := range f.New.([]any) {
					out = append(out, v.(string))
				}
				return out
			}
		}
	}
	return nil
}

func TestArchiveLifecycle(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const dir = "/opt/tend-e2e-app"
		v1, v1sum := putArchive(h, "app-1.tgz", gzipOf(tarOf(t, []archiveEntry{
			{name: "app-1.0/bin/tool", mode: 0o755, body: "#!/bin/sh\necho 1.0\n"},
			{name: "app-1.0/share/doc.txt", mode: 0o644, body: "docs\n"},
			{name: "app-1.0/share/other.txt", mode: 0o644, body: "other\n"},
			{name: "app-1.0/share/link", mode: 0o777, link: "doc.txt"},
			{name: "app-1.0/lib/tool", hard: "app-1.0/bin/tool"},
		})))
		v2, v2sum := putArchive(h, "app-2.tgz", gzipOf(tarOf(t, []archiveEntry{
			{name: "app-2.0/bin/tool", mode: 0o755, body: "#!/bin/sh\necho 2.0\n"},
			{name: "app-2.0/share/other.txt", mode: 0o644, body: "other\n"},
			{name: "app-2.0/share/new.txt", mode: 0o644, body: "new\n"},
		})))
		cfg := func(source, sum, owner string) string {
			return archiveBlock("app", dir, source, sum, 1, `owner = "`+owner+`"`, `group = "`+owner+`"`)
		}
		g := h.graph(cfg(v1, v1sum, "daemon"))
		if got := summary(h.apply(g)); got != "archive.app:create" {
			t.Fatalf("got %s", got)
		}
		want := `755 daemon daemon
bin d 755 daemon daemon
bin/tool f 755 daemon daemon
lib d 755 daemon daemon
lib/tool f 755 daemon daemon
share d 755 daemon daemon
share/doc.txt f 644 daemon daemon
share/link l 777 daemon daemon -> doc.txt
share/other.txt f 644 daemon daemon
`
		listing := archiveListing(h, dir)
		if !strings.HasPrefix(listing, want) {
			t.Fatalf("listing:\n%s", listing)
		}
		if got := h.sh("stat -c %h " + dir + "/lib/tool"); got != "2\n" {
			t.Fatalf("lib/tool is not a hard link: %s", got)
		}
		if got := h.sh("stat -c %a " + manifestOf(dir)); got != "600\n" {
			t.Fatalf("manifest mode %s", got)
		}

		// Changes by hand are drift, each named; the apply puts them back.
		h.sh("cd " + dir + " && echo more >> share/doc.txt && rm bin/tool && chmod 0700 share && chown root:root share/other.txt")
		p := h.plan(g)
		if got := summary(p); got != "archive.app:update" {
			t.Fatalf("got %s", got)
		}
		if got, want := changedDrift(p, "archive.app"), []string{"bin/tool: missing", "share: mode", "share/doc.txt: content", "share/other.txt: owner, group"}; !slices.Equal(got, want) {
			t.Fatalf("drift %q\nwant %q", got, want)
		}
		h.apply(g)
		if got := archiveListing(h, dir); got != listing {
			t.Fatalf("not put back:\n%s\nwant:\n%s", got, listing)
		}

		// What the software writes, and a touch, are no change.
		h.sh("cd " + dir + " && mkdir logs && echo a > logs/a && touch share/doc.txt")
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan %+v", p)
		}

		// A new archive deletes only the old one's entries.
		if got := summary(h.apply(h.graph(cfg(v2, v2sum, "daemon")))); got != "archive.app:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cd " + dir + " && find . -mindepth 1 | LC_ALL=C sort && cat bin/tool logs/a"); got != "./bin\n./bin/tool\n./logs\n./logs/a\n./share\n./share/new.txt\n./share/other.txt\n#!/bin/sh\necho 2.0\na\n" {
			t.Fatalf("after v2:\n%s", got)
		}

		// A new owner is an update.
		if got := summary(h.apply(h.graph(cfg(v2, v2sum, "root")))); got != "archive.app:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cd " + dir + " && stat -c %U:%G . bin/tool share share/new.txt logs/a"); got != "root:root\nroot:root\nroot:root\nroot:root\nroot:root\n" {
			t.Fatalf("owners:\n%s", got)
		}

		// Removing it deletes the directory and the manifest.
		if got := summary(h.apply(h.graph(""))); got != "archive.app:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(dir) || h.exists(manifestOf(dir)) {
			t.Fatal("not deleted")
		}
	})
}

func TestArchiveFormats(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		bz2, err := os.ReadFile("../pkg/resources/testdata/archive-tree.tar.bz2")
		if err != nil {
			t.Fatal(err)
		}
		plain := tarOf(t, archiveTreeV1)
		dotted, absolute := slices.Clone(archiveTreeV1), slices.Clone(archiveTreeV1)
		for i := range dotted {
			dotted[i].name = "./" + strings.TrimPrefix(dotted[i].name, "app-1.0/")
			absolute[i].name = "/" + strings.TrimPrefix(absolute[i].name, "app-1.0/")
		}
		formats := []struct {
			name  string
			b     []byte
			strip int
		}{
			{"tar", plain, 1},
			{"tgz", gzipOf(plain), 1},
			{"tbz2", bz2, 1},
			{"txz", xzOf(t, plain), 1},
			{"tzst", zstdOf(t, plain), 1},
			{"zip", zipOf(t, archiveTreeV1, true), 1},
			{"dotted", tarOf(t, dotted), 1},
			{"absolute", tarOf(t, absolute), 0},
		}
		var cfg strings.Builder
		for _, f := range formats {
			src, sum := putArchive(h, "fmt."+f.name, f.b)
			cfg.WriteString(archiveBlock(f.name, "/opt/tend-e2e-"+f.name, src, sum, f.strip))
		}
		fat, fatSum := putArchive(h, "fmt.fat.zip", zipOf(t, []archiveEntry{
			{name: "DIR/", dir: true}, {name: "DIR/FOO-UNAR.TXT", body: "fat"},
		}, false))
		cfg.WriteString(archiveBlock("fat", "/opt/tend-e2e-fat", fat, fatSum, 0))
		misc, miscSum := putArchive(h, "fmt.misc.txz", xzOf(t, tarOf(t, []archiveEntry{
			{name: "くらとみ/ファイル.txt", mode: 0o644, body: "non-ASCII"},
			{name: "a b/'q\"$x", mode: 0o644, body: "quotable"},
			{name: "ro/", mode: 0o555, dir: true},
			{name: "ro/f", mode: 0o444, body: "read only"},
			{name: "bin/su", mode: 0o4755, body: "setuid"},
		})))
		cfg.WriteString(archiveBlock("misc", "/opt/tend-e2e-misc", misc, miscSum, 0))
		h.apply(h.graph(cfg.String()))

		want := archiveListing(h, "/opt/tend-e2e-tar")
		if !strings.HasPrefix(want, `755 root root
bin d 755 root root
bin/tool f 755 root root
lib d 750 root root
lib/data f 600 root root
share d 755 root root
share/doc.txt f 644 root root
share/link l 777 root root -> doc.txt
`) {
			t.Fatalf("tar:\n%s", want)
		}
		for _, f := range formats[1:] {
			if got := archiveListing(h, "/opt/tend-e2e-"+f.name); got != want {
				t.Errorf("%s:\n%s\nwant:\n%s", f.name, got, want)
			}
		}
		if got := h.sh("cd /opt/tend-e2e-fat && find . -mindepth 1 -printf '%P %m\\n' | LC_ALL=C sort"); got != "DIR 755\nDIR/FOO-UNAR.TXT 644\n" {
			t.Errorf("fat:\n%s", got)
		}
		if got := h.sh("cd /opt/tend-e2e-misc && find . -mindepth 1 -printf '%P %y %m\\n' | LC_ALL=C sort && cat 'a b/'\\''q\"$x' くらとみ/ファイル.txt"); got != `a b d 755
a b/'q"$x f 644
bin d 755
bin/su f 4755
ro d 555
ro/f f 444
くらとみ d 755
くらとみ/ファイル.txt f 644
quotablenon-ASCII` {
			t.Errorf("misc:\n%s", got)
		}
	})
}

func TestArchiveRejects(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		random := make([]byte, 1000)
		for i := range random {
			random[i] = byte(i*7919 + i/3)
		}
		tree := tarOf(t, archiveTreeV1)
		cases := []struct {
			name    string
			archive []byte
			strip   int
			path    string
			sum     string
			want    string
		}{
			{name: "sha256", archive: tree, sum: strings.Repeat("0", 64), want: "not the expected " + strings.Repeat("0", 64)},
			{name: "missing", want: "/root/tend-e2e-bad.missing does not exist: refer to the resource that makes it"},
			{name: "text.gz", archive: gzipOf([]byte("just text\n")), want: "is not a tar or zip archive"},
			{name: "random", archive: random, want: "is not a tar or zip archive"},
			{name: "empty", archive: []byte{}, want: "is not a tar or zip archive"},
			{name: "dotdot", archive: tarOf(t, []archiveEntry{{name: "a", mode: 0o644, body: "a"}, {name: "../x", mode: 0o644, body: "x"}}),
				want: `entry "../x" leaves the directory`},
			{name: "symlinked", archive: tarOf(t, []archiveEntry{{name: "a", link: "/etc"}, {name: "a/passwd", mode: 0o644, body: "x"}}),
				want: `entry "a/passwd" is inside "a", which is not a directory`},
			{name: "fifo", archive: tarOf(t, []archiveEntry{{name: "f", mode: 0o644, typ: tar.TypeFifo}}),
				want: `entry "f" is a FIFO, which tend does not extract`},
			{name: "empty.tar", archive: tarOf(t, nil), want: "holds no entries"},
			{name: "stripped", archive: tree, strip: 3, want: "holds no entries after removing 3 components"},
			{name: "parent", archive: tree, path: "/opt/tend-e2e-missing/app",
				want: "parent directory /opt/tend-e2e-missing does not exist: create it first, with a directory resource in depends_on"},
		}
		for _, c := range cases {
			src, sum := "/root/tend-e2e-bad."+c.name, strings.Repeat("a", 64)
			if c.archive != nil {
				src, sum = putArchive(h, "bad."+c.name, c.archive)
			}
			if c.sum != "" {
				sum = c.sum
			}
			path := "/opt/tend-e2e-bad"
			if c.path != "" {
				path = c.path
			}
			g := h.graph(archiveBlock("bad", path, src, sum, c.strip))
			if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%s: err = %v, want %q", c.name, err, c.want)
			}
			if h.exists(path) || h.exists(manifestOf(path)) || h.sh("ls -A /opt | grep tend-extract || true") != "" {
				t.Fatalf("%s: left something", c.name)
			}
		}
	})
}

func TestArchiveAdoptsAndRestores(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const dir = "/opt/tend-e2e-app"
		h.fixture("mkdir -p "+dir+"/bin "+dir+"/share "+dir+"/conf && cd "+dir+
			" && printf old > bin/tool && chmod 0700 bin/tool && touch -d 2020-01-02 bin/tool"+
			" && printf local > conf/local.cfg && chmod 0750 share . && chown daemon:daemon .",
			"rm -rf "+dir)
		before := archiveListing(h, dir)
		src, sum := putArchive(h, "app.tar", tarOf(t, archiveTreeV1))
		g := h.graph(archiveBlock("app", dir, src, sum, 1))
		if got := summary(h.apply(g)); got != "archive.app:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cd " + dir + " && stat -c '%a %U' . bin/tool && cat bin/tool conf/local.cfg"); got != "755 root\n755 root\n#!/bin/sh\necho tool 1.0\nlocal" {
			t.Fatalf("adopted:\n%s", got)
		}
		// Drift on an adopted archive is put back too.
		h.sh("rm " + dir + "/share/doc.txt")
		if p := h.plan(g); !slices.Equal(changedDrift(p, "archive.app"), []string{"share/doc.txt: missing"}) {
			t.Fatalf("drift %+v", p.Drift)
		}
		h.apply(g)

		// Removing it restores the directory as it was, byte for byte.
		h.apply(h.graph(""))
		if got := archiveListing(h, dir); got != before {
			t.Fatalf("not restored:\n%s\nwant:\n%s", got, before)
		}
		if got := h.sh("stat -c %y " + dir + "/bin/tool"); !strings.HasPrefix(got, "2020-01-02 00:00:00") {
			t.Fatalf("mtime %s", got)
		}
		if h.exists(manifestOf(dir)) || h.sh("ls -A /var/lib/tend/backups") != "" {
			t.Fatal("manifest or backup left behind")
		}

		// A directory shared with other things: removal leaves only them.
		const bin = "/opt/tend-e2e-bin"
		h.fixture("mkdir -p "+bin+" && printf other > "+bin+"/other", "rm -rf "+bin)
		before = archiveListing(h, bin)
		src, sum = putArchive(h, "bin.tgz", gzipOf(tarOf(t, []archiveEntry{
			{name: "tool", mode: 0o755, body: "tool"},
			{name: "README", mode: 0o644, body: "readme"},
		})))
		if got := summary(h.apply(h.graph(archiveBlock("bin", bin, src, sum, 0)))); got != "archive.bin:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if got := archiveListing(h, bin); got != before {
			t.Fatalf("not restored:\n%s\nwant:\n%s", got, before)
		}
	})
}

// TestArchiveWithManagedEntries puts a file and a directory resource on
// entries of an archive: the archive writes them only where nothing is,
// and leaves them to their resources.
func TestArchiveWithManagedEntries(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const dir = "/opt/tend-e2e-app"
		tree := func(version string) []archiveEntry {
			return []archiveEntry{
				{name: "app/bin/tool", mode: 0o755, body: "tool " + version},
				{name: "app/etc/app.conf", mode: 0o644, body: "archive " + version},
				{name: "app/logs/", mode: 0o755, dir: true},
			}
		}
		v1, v1sum := putArchive(h, "app-1.tar", tarOf(t, tree("v1")))
		v2, v2sum := putArchive(h, "app-2.tar", tarOf(t, tree("v2")))
		const managed = `
file "conf" {
  path    = "${archive.app.path}/etc/app.conf"
  content = "tend's conf"
}
directory "logs" {
  path  = "${archive.app.path}/logs"
  owner = "daemon"
  group = "daemon"
}`
		h.apply(h.graph(archiveBlock("app", dir, v1, v1sum, 1)))
		// The file and directory adopt the archive's entries.
		if got := summary(h.apply(h.graph(archiveBlock("app", dir, v1, v1sum, 1) + managed))); got != "file.conf:create(adopt) directory.logs:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		// A new archive leaves them alone: no drift on either.
		if got := summary(h.apply(h.graph(archiveBlock("app", dir, v2, v2sum, 1) + managed))); got != "archive.app:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cd " + dir + " && cat bin/tool etc/app.conf && stat -c %U logs"); got != "tool v2tend's confdaemon\n" {
			t.Fatalf("after v2:\n%s", got)
		}
		// The file removed: one apply puts the archive's version back.
		const logsOnly = `
directory "logs" {
  path  = "${archive.app.path}/logs"
  owner = "daemon"
  group = "daemon"
}`
		g := h.graph(archiveBlock("app", dir, v2, v2sum, 1) + logsOnly)
		if got := summary(h.plan(g)); got != "file.conf:delete archive.app:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(g)
		if got := h.sh("cat " + dir + "/etc/app.conf"); got != "archive v2" {
			t.Fatalf("app.conf: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(dir) {
			t.Fatal("not deleted")
		}
	})
}

// TestArchiveFromDownload extracts a release a download resource fetches,
// and upgrades both in one apply.
func TestArchiveFromDownload(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("ca-certificates")
		h.fixture("true", "rm -f /usr/local/bin/fzf /var/tmp/tend-e2e-fzf.tgz; rm -rf /opt/tend-e2e-fzf")
		cfg := func(version, sum string) string {
			return `
download "fzf" {
  url    = "https://github.com/junegunn/fzf/releases/download/v` + version + `/fzf-` + version + `-linux_amd64.tar.gz"
  path   = "/var/tmp/tend-e2e-fzf.tgz"
  sha256 = "` + sum + `"
}
archive "fzf" {
  path   = "/opt/tend-e2e-fzf"
  source = download.fzf.path
  sha256 = download.fzf.sha256
}
symlink "fzf" {
  path   = "/usr/local/bin/fzf"
  target = "${archive.fzf.path}/fzf"
}`
		}
		if got := summary(h.apply(h.graph(cfg("0.56.3", "78e96a88cecfbdb3ff65df89cc47c02573407aee0edd08c87e18a8033d498fef")))); got != "download.fzf:create archive.fzf:create symlink.fzf:create" {
			t.Fatalf("got %s", got)
		}
		// The archive's owner, uid 501 and group staff, is not kept.
		if got := h.sh("/usr/local/bin/fzf --version | cut -d' ' -f1; stat -c %U:%G /opt/tend-e2e-fzf/fzf"); got != "0.56.3\nroot:root\n" {
			t.Fatalf("fzf: %q", got)
		}
		if got := summary(h.apply(h.graph(cfg("0.57.0", "a3c087a5f40e8bb4d9bfb26faffa094643df111a469646bef53154a54af9ff92")))); got != "download.fzf:update archive.fzf:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("/usr/local/bin/fzf --version | cut -d' ' -f1"); got != "0.57.0\n" {
			t.Fatalf("fzf: %q", got)
		}
	})
}

// TestArchiveSELinuxLabels extracts, upgrades and repairs an archive in
// /etc: every entry keeps the label the policy gives it.
func TestArchiveSELinuxLabels(t *testing.T) {
	onHosts(t, hosts{family: "rhel", droplet: true}, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("SELinux is not enabled")
		}
		const dir = "/etc/tend-e2e-app"
		v1, v1sum := putArchive(h, "app-1.tgz", gzipOf(tarOf(t, archiveTreeV1)))
		v2, v2sum := putArchive(h, "app-2.tgz", gzipOf(tarOf(t, append(slices.Clone(archiveTreeV1),
			archiveEntry{name: "app-1.0/share/new.txt", mode: 0o644, body: "new"}))))
		check := func(when string) {
			t.Helper()
			if got := h.sh("restorecon -R -n -v " + dir); got != "" {
				t.Fatalf("%s: labels differ from the policy:\n%s", when, got)
			}
		}
		h.apply(h.graph(archiveBlock("app", dir, v1, v1sum, 1)))
		check("created")
		g := h.graph(archiveBlock("app", dir, v2, v2sum, 1))
		h.apply(g)
		check("upgraded")
		h.sh("rm " + dir + "/share/doc.txt")
		h.apply(g)
		check("repaired")
	})
}

// TestArchiveAcrossFilesystems adopts a mount point: the originals go to a
// backup on another filesystem and come back with their metadata.
func TestArchiveAcrossFilesystems(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const dir = "/mnt/tend-e2e"
		h.fixture("mkdir -p "+dir+" && mount -t tmpfs -o size=16m tmpfs "+dir+
			" && mkdir "+dir+"/bin "+dir+"/share && printf old > "+dir+"/bin/tool && chmod 0700 "+dir+"/bin/tool"+
			" && touch -d 2020-01-02 "+dir+"/bin/tool && printf mine > "+dir+"/share/link && chmod 0750 "+dir+"/share",
			"umount "+dir+" && rmdir "+dir)
		labels := func() string {
			if !h.selinux() {
				return ""
			}
			return h.sh("cd " + dir + " && ls -dZ . bin bin/tool share share/link")
		}
		before, beforeLabels := archiveListing(h, dir), labels()
		if !strings.HasPrefix(before, "1777 root root\n") {
			t.Fatalf("tmpfs root:\n%s", before)
		}
		v1, v1sum := putArchive(h, "app-1.tgz", gzipOf(tarOf(t, archiveTreeV1)))
		v2, v2sum := putArchive(h, "app-2.tgz", gzipOf(tarOf(t, append(slices.Clone(archiveTreeV1),
			archiveEntry{name: "app-1.0/share/new.txt", mode: 0o644, body: "new"}))))
		if got := summary(h.apply(h.graph(archiveBlock("app", dir, v1, v1sum, 1)))); got != "archive.app:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(archiveBlock("app", dir, v2, v2sum, 1)))); got != "archive.app:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if got := archiveListing(h, dir); got != before {
			t.Fatalf("not restored:\n%s\nwant:\n%s", got, before)
		}
		if got := labels(); got != beforeLabels {
			t.Fatalf("labels:\n%s\nwant:\n%s", got, beforeLabels)
		}
		if got := h.sh("stat -c %y " + dir + "/bin/tool"); !strings.HasPrefix(got, "2020-01-02 00:00:00") {
			t.Fatalf("mtime %s", got)
		}
	})
}

// TestArchiveLinkInPlaceOfDirectory replaces a directory of the archive by
// a link, to another directory of the tree or out of it, holding a file of
// the name of an entry: an upgrade that drops the entry, and removing an
// adopted archive, leave that file alone and succeed.
func TestArchiveLinkInPlaceOfDirectory(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		v1, s1 := putArchive(h, "link1.tar", tarOf(t, []archiveEntry{{name: "lib/old", mode: 0o644, body: "old"}, {name: "bin/tool", mode: 0o755, body: "1"}}))
		v2, s2 := putArchive(h, "link2.tar", tarOf(t, []archiveEntry{{name: "bin/tool", mode: 0o755, body: "2"}}))
		for _, c := range []struct{ name, mine string }{
			{"inside", "mine"},
			{"outside", "/opt/tend-e2e-link-out"},
		} {
			const dir = "/opt/tend-e2e-link"
			mine := c.mine
			if !strings.HasPrefix(mine, "/") {
				mine = dir + "/" + mine
			}
			replace := "mkdir " + mine + " && printf precious > " + mine + "/old && rm -rf " + dir + "/lib && ln -s " + c.mine + " " + dir + "/lib"
			intact := func(when string) {
				t.Helper()
				if got := h.sh("cat " + mine + "/old 2>&1 || true"); got != "precious" {
					t.Fatalf("%s, %s: %s/old is %q", c.name, when, mine, got)
				}
			}

			// Owned: the upgrade drops lib/old.
			h.fixture("true", "rm -rf "+dir+" /opt/tend-e2e-link-out")
			h.apply(h.graph(archiveBlock("l", dir, v1, s1, 0)))
			h.sh(replace)
			if got := changedDrift(h.plan(h.graph(archiveBlock("l", dir, v1, s1, 0))), "archive.l"); !slices.Equal(got, []string{"lib: type", "lib/old: missing"}) {
				t.Fatalf("%s: drift %q", c.name, got)
			}
			if got := summary(h.apply(h.graph(archiveBlock("l", dir, v2, s2, 0)))); got != "archive.l:update" {
				t.Fatalf("%s: got %s", c.name, got)
			}
			intact("upgraded")
			h.apply(h.graph(""))
			h.sh("rm -rf " + dir + " /opt/tend-e2e-link-out")

			// Adopted: removal deletes the extracted entries.
			h.sh("mkdir " + dir + " && printf mine > " + dir + "/keep")
			if got := summary(h.apply(h.graph(archiveBlock("l", dir, v1, s1, 0)))); got != "archive.l:create(adopt)" {
				t.Fatalf("%s: got %s", c.name, got)
			}
			h.sh(replace)
			h.apply(h.graph(""))
			intact("removed")
			if got := h.sh("cd " + dir + " && ls -A | LC_ALL=C sort && cat keep"); !strings.HasPrefix(got, "keep\n") || strings.Contains(got, "bin") {
				t.Fatalf("%s: after removal:\n%s", c.name, got)
			}
			h.sh("rm -rf " + dir + " /opt/tend-e2e-link-out")
		}
	})
}

// TestArchiveUnnamedOwner adopts a directory owned by a uid and gid without
// names, as GNU tar leaves a tree it extracted as root (fzf's 501 and
// staff), and puts them back at removal.
func TestArchiveUnnamedOwner(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const dir = "/opt/tend-e2e-uid"
		h.fixture("mkdir -p "+dir+" && printf mine > "+dir+"/keep && chown -R 4242:4243 "+dir+" && chmod 0750 "+dir, "rm -rf "+dir)
		before := archiveListing(h, dir)
		src, sum := putArchive(h, "uid.tar", tarOf(t, []archiveEntry{{name: "tool", mode: 0o755, body: "tool"}}))
		if got := summary(h.apply(h.graph(archiveBlock("uid", dir, src, sum, 0)))); got != "archive.uid:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if got := archiveListing(h, dir); got != before {
			t.Fatalf("not restored:\n%s\nwant:\n%s", got, before)
		}
	})
}

// TestArchiveMovesIntoItself changes the path to a directory inside the old
// one: the old archive's removal keeps the new one.
func TestArchiveMovesIntoItself(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const dir = "/opt/tend-e2e-nest"
		h.fixture("true", "rm -rf "+dir)
		src, sum := putArchive(h, "nest.tar", tarOf(t, []archiveEntry{{name: "a", mode: 0o644, body: "a"}}))
		h.apply(h.graph(archiveBlock("m", dir, src, sum, 0)))
		if got := summary(h.apply(h.graph(archiveBlock("m", dir+"/v2", src, sum, 0)))); got != "archive.m:replace" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cd " + dir + " && find . | LC_ALL=C sort"); got != ".\n./v2\n./v2/a\n" {
			t.Fatalf("after the move:\n%s", got)
		}
		h.apply(h.graph(""))
	})
}

// TestArchiveNested extracts an application into a directory of a server's
// archive, as into Tomcat's webapps/ROOT: everything under it is the
// application's, so one apply converges and a new server leaves it alone.
// Removing both leaves nothing, not the backup of the server's page that
// the application replaced either.
func TestArchiveNested(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("true", "rm -rf /opt/tend-e2e-outer "+archiveBackupOf("/opt/tend-e2e-outer/webapps/ROOT"))
		server := func(version string) (string, string) {
			return putArchive(h, "outer-"+version+".tar", tarOf(t, []archiveEntry{
				{name: "bin/tool", mode: 0o755, body: "tool " + version},
				{name: "webapps/ROOT/index.html", mode: 0o644, body: "server's page " + version},
			}))
		}
		inner, is := putArchive(h, "inner.tar", tarOf(t, []archiveEntry{
			{name: "index.html", mode: 0o644, body: "app's page"},
			{name: "app.jsp", mode: 0o644, body: "app"},
		}))
		cfg := func(outer, sum string) string {
			return archiveBlock("outer", "/opt/tend-e2e-outer", outer, sum, 0) +
				archiveBlock("inner", "${archive.outer.path}/webapps/ROOT", inner, is, 0)
		}
		if got := summary(h.apply(h.graph(cfg(server("1"))))); got != "archive.outer:create archive.inner:create" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(cfg(server("2"))))); got != "archive.outer:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cd /opt/tend-e2e-outer && cat bin/tool webapps/ROOT/index.html"); got != "tool 2app's page" {
			t.Fatalf("after the new server: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists("/opt/tend-e2e-outer") {
			t.Fatal("not deleted")
		}
		if b := archiveBackupOf("/opt/tend-e2e-outer/webapps/ROOT"); h.exists(b) {
			t.Fatalf("backup left: %s", b)
		}
	})
}

// TestArchiveOddTars extracts tars that are valid but look otherwise, as
// GNU tar extracts them: one whose first entry is named like bzip2's magic
// number, and a GNU sparse file (tar --format=gnu -S: "head", a hole to
// 1 MiB, "tail").
func TestArchiveOddTars(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		gz, err := base64.StdEncoding.DecodeString("H4sIAAAAAAACA+3QXQrCMAzA8RylR0hrFw/iCQoqKw4ftN7fzg/oEPVB5sP4/6AkJA0t2cv8tDKLY/TrTts4pvVE8d3Ke7NQG6JBNZi4zR/+JpdzSSfn5JgPuaT39771f9rOQ7ORex4n9VulqcfJ7McHngMv+l3aCgAAAAAAWLSS8sAWAAAAAAAAAGB5rpIaidgAKAAA")
		if err != nil {
			t.Fatal(err)
		}
		r, err := gzip.NewReader(bytes.NewReader(gz))
		if err != nil {
			t.Fatal(err)
		}
		sparse, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		h.fixture("true", "rm -rf /opt/tend-e2e-bzh /opt/tend-e2e-sparse")
		bzh, bzhSum := putArchive(h, "bzh.tar", tarOf(t, []archiveEntry{{name: "BZh-notes.txt", mode: 0o644, body: "notes"}}))
		sp, spSum := putArchive(h, "sparse.tar", sparse)
		h.apply(h.graph(archiveBlock("bzh", "/opt/tend-e2e-bzh", bzh, bzhSum, 0) + archiveBlock("sparse", "/opt/tend-e2e-sparse", sp, spSum, 0)))
		if got := h.sh("cat /opt/tend-e2e-bzh/BZh-notes.txt; echo; f=/opt/tend-e2e-sparse/f; stat -c %s $f; head -c 4 $f; tail -c 4 $f; echo; tr -d '\\000' < $f"); got != "notes\n1048580\nheadtail\nheadtail" {
			t.Fatalf("got %q", got)
		}
		h.apply(h.graph(""))
	})
}

// TestArchiveKeepsDirectoryLabels (RHEL droplets) gives directories of an
// archive their own SELinux types, as restorecon gives bin/ bin_t under
// /opt and chcon a web directory httpd_sys_content_t: a repair leaves the
// files it does not touch as they are, and what an upgrade puts in a
// directory gets its type, as tar extracting there gives it.
func TestArchiveKeepsDirectoryLabels(t *testing.T) {
	onHosts(t, hosts{family: "rhel", droplet: true}, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("SELinux is not enabled")
		}
		const dir = "/opt/tend-e2e-sel"
		h.fixture("true", "rm -rf "+dir)
		v1, s1 := putArchive(h, "sel1.tgz", gzipOf(tarOf(t, []archiveEntry{
			{name: "app/bin/tool", mode: 0o755, body: "1"},
			{name: "app/bin/other", mode: 0o755, body: "1"},
			{name: "app/www/index.html", mode: 0o644, body: "1"},
			{name: "app/README", mode: 0o644, body: "1"},
		})))
		v2, s2 := putArchive(h, "sel2.tgz", gzipOf(tarOf(t, []archiveEntry{
			{name: "app/bin/tool", mode: 0o755, body: "2"},
			{name: "app/bin/other", mode: 0o755, body: "1"},
			{name: "app/www/index.html", mode: 0o644, body: "2"},
			{name: "app/www/new.html", mode: 0o644, body: "2"},
			{name: "app/README", mode: 0o644, body: "1"},
		})))
		g := h.graph(archiveBlock("s", dir, v1, s1, 1))
		h.apply(g)
		h.sh("restorecon -R " + dir)
		if got := h.sh("stat -c %C " + dir + "/bin/tool"); !strings.Contains(got, ":bin_t:") {
			t.Fatalf("restorecon gave bin/tool %s", got)
		}
		h.sh("rm " + dir + "/README")
		h.apply(g)
		if got := h.sh("restorecon -R -n -v " + dir); got != "" {
			t.Fatalf("after repairing README, labels differ from the policy:\n%s", got)
		}

		h.sh("chcon -R -t httpd_sys_content_t " + dir + "/www")
		h.apply(h.graph(archiveBlock("s", dir, v2, s2, 1)))
		got := h.sh("cd " + dir + " && for f in bin/* www/*; do printf '%s %s\\n' $f $(stat -c %C $f | cut -d: -f3); done")
		if want := "bin/other bin_t\nbin/tool bin_t\nwww/index.html httpd_sys_content_t\nwww/new.html httpd_sys_content_t\n"; got != want {
			t.Fatalf("after the upgrade:\n%s\nwant:\n%s", got, want)
		}
		h.apply(h.graph(""))
	})
}

// TestArchiveDefaultACL (droplets): a directory's default ACL goes to what
// an upgrade puts in it, as tar extracting there gives it.
func TestArchiveDefaultACL(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("command -v setfacl").Run() != nil {
			h.install("acl")
		}
		const dir = "/opt/tend-e2e-acl"
		h.fixture("true", "rm -rf "+dir)
		v1, s1 := putArchive(h, "acl1.tar", tarOf(t, []archiveEntry{{name: "www/index.html", mode: 0o644, body: "1"}}))
		v2, s2 := putArchive(h, "acl2.tar", tarOf(t, []archiveEntry{{name: "www/index.html", mode: 0o644, body: "2"}, {name: "www/new.html", mode: 0o644, body: "2"}}))
		h.apply(h.graph(archiveBlock("a", dir, v1, s1, 0)))
		h.sh("setfacl -d -m u:daemon:rwx " + dir + "/www")
		h.apply(h.graph(archiveBlock("a", dir, v2, s2, 0)))
		for _, f := range []string{"index.html", "new.html"} {
			if got := h.sh("getfacl -cp " + dir + "/www/" + f); !strings.Contains(got, "user:daemon:rwx") {
				t.Errorf("www/%s has no ACL entry for daemon, which www's default ACL gives new files:\n%s", f, got)
			}
		}
		h.apply(h.graph(""))
	})
}

// TestArchiveImmutableEntry (droplets): an immutable entry the upgrade
// keeps is no matter; one it must replace fails the upgrade with
// lockedError's message, and the tree is as it was.
func TestArchiveImmutableEntry(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const dir = "/opt/tend-e2e-imm"
		h.fixture("true", "chattr -i "+dir+"/bin/tool 2>/dev/null; rm -rf "+dir)
		with := func(name string, extra ...archiveEntry) (string, string) {
			return putArchive(h, name, tarOf(t, append(slices.Clone(archiveTreeV1), extra...)))
		}
		v1, s1 := with("imm1.tar")
		v2, s2 := with("imm2.tar", archiveEntry{name: "app-1.0/share/new.txt", mode: 0o644, body: "new"})
		v3, s3 := with("imm3.tar", archiveEntry{name: "app-1.0/share/new.txt", mode: 0o644, body: "new"},
			archiveEntry{name: "app-1.0/bin/tool", mode: 0o755, body: "#!/bin/sh\necho tool 3.0\n"})
		h.apply(h.graph(archiveBlock("i", dir, v1, s1, 1)))
		h.sh("chattr +i " + dir + "/bin/tool")
		if got := summary(h.apply(h.graph(archiveBlock("i", dir, v2, s2, 1)))); got != "archive.i:update" {
			t.Fatalf("got %s", got)
		}
		listing := archiveListing(h, dir)
		g := h.graph(archiveBlock("i", dir, v3, s3, 1))
		_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
		if want := dir + "/bin/tool is immutable (chattr +i): clear the flag, or manage it with attributes on its file or directory resource"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %q", err, want)
		}
		if got := archiveListing(h, dir); got != listing {
			t.Fatalf("changed:\n%s\nwant:\n%s", got, listing)
		}
		if got := h.sh("find " + dir + " -name '.tend-*'"); got != "" {
			t.Fatalf("left %s", got)
		}
		h.sh("chattr -i " + dir + "/bin/tool")
		h.apply(h.graph(""))
	})
}

// archiveBackupOf is the backup directory of an archive adopted at dir.
func archiveBackupOf(dir string) string {
	s := sha256.Sum256([]byte(dir))
	return "/var/lib/tend/backups/" + hex.EncodeToString(s[:])[:16] + "-" + filepath.Base(dir)
}

// TestArchiveNestedRemoveInner removes the application of TestArchiveNested
// alone. Created in the apply that extracts the server, it backed up the
// server's page it replaced: its removal puts the page back, so one apply
// converges and the server shows no drift. Removing the server then leaves
// nothing, no backup either.
func TestArchiveNestedRemoveInner(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const outer = "/opt/tend-e2e-inner"
		inner := outer + "/webapps/ROOT"
		h.fixture("true", "rm -rf "+outer+" "+archiveBackupOf(inner))
		server, ss := putArchive(h, "inner-outer.tar", tarOf(t, []archiveEntry{
			{name: "bin/tool", mode: 0o755, body: "tool"},
			{name: "webapps/ROOT/index.html", mode: 0o644, body: "server's page"},
		}))
		app, as := putArchive(h, "inner-inner.tar", tarOf(t, []archiveEntry{{name: "index.html", mode: 0o644, body: "app's page"}}))
		cfg := archiveBlock("outer", outer, server, ss, 0)
		if got := summary(h.apply(h.graph(cfg + archiveBlock("inner", "${archive.outer.path}/webapps/ROOT", app, as, 0)))); got != "archive.outer:create archive.inner:create" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(cfg))); got != "archive.inner:delete" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + inner + "/index.html"); got != "server's page" {
			t.Fatalf("index.html: %q", got)
		}
		if h.exists(archiveBackupOf(inner)) || h.exists(manifestOf(inner)) {
			t.Fatal("the application's backup or manifest is left")
		}
		h.apply(h.graph(""))
		if h.exists(outer) {
			t.Fatal("not deleted")
		}
	})
}

// TestArchiveRemovesALinkInsideWithIt removes, in one apply, an archive and
// a symlink in its directory written with a literal path, with no
// depends_on between them: the link goes first, as a path goes before the
// directory that holds it, and the archive then deletes its directory.
func TestArchiveRemovesALinkInsideWithIt(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const dir = "/opt/tend-e2e-current"
		h.fixture("true", "rm -rf "+dir)
		src, sum := putArchive(h, "current.tar", tarOf(t, []archiveEntry{{name: "v1/bin/tool", mode: 0o755, body: "tool"}}))
		h.apply(h.graph(archiveBlock("app", dir, src, sum, 0)))
		h.apply(h.graph(archiveBlock("app", dir, src, sum, 0) + `
symlink "current" {
  path   = "` + dir + `/current"
  target = "v1"
}`))
		if got := summary(h.apply(h.graph(""))); got != "symlink.current:delete archive.app:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(dir) {
			t.Fatalf("left %s:\n%s", dir, h.sh("find "+dir))
		}
	})
}

// TestArchiveAdoptedUpgradeUnderReplacedFile upgrades an archive adopted
// where its directory conf/ replaced an original file conf. A file put in
// conf/ since then, in the way of the new version's conf/b, cannot be an
// original: it is replaced, and removal puts the file conf back.
func TestArchiveAdoptedUpgradeUnderReplacedFile(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const dir = "/opt/tend-e2e-under"
		h.fixture("mkdir -p "+dir+" && printf original > "+dir+"/conf && chmod 0640 "+dir+"/conf", "rm -rf "+dir+" "+archiveBackupOf(dir))
		before := archiveListing(h, dir)
		v1, s1 := putArchive(h, "under1.tar", tarOf(t, []archiveEntry{{name: "conf/a", mode: 0o644, body: "a"}}))
		v2, s2 := putArchive(h, "under2.tar", tarOf(t, []archiveEntry{
			{name: "conf/a", mode: 0o644, body: "a"},
			{name: "conf/b", mode: 0o644, body: "b from v2"},
			{name: "conf/sub/x", mode: 0o644, body: "x"},
		}))
		if got := summary(h.apply(h.graph(archiveBlock("u", dir, v1, s1, 0)))); got != "archive.u:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.sh("printf mine > " + dir + "/conf/b && mkdir " + dir + "/conf/sub")
		if got := summary(h.apply(h.graph(archiveBlock("u", dir, v2, s2, 0)))); got != "archive.u:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + dir + "/conf/b"); got != "b from v2" {
			t.Fatalf("conf/b: %q", got)
		}
		h.apply(h.graph(""))
		if got := archiveListing(h, dir); got != before {
			t.Fatalf("not restored:\n%s\nwant:\n%s", got, before)
		}
		if h.exists(archiveBackupOf(dir)) {
			t.Fatal("backup left")
		}
	})
}

// TestArchiveRemovalKeepsWhatItDidNotExtract removes an archive adopted
// where its directory conf/ replaced an original file conf, after the
// software wrote conf/local there: the file conf cannot go back without
// deleting conf/local, so the removal fails, naming it, and changes
// nothing. Once conf/local is moved away, the removal restores the
// directory as it was.
func TestArchiveRemovalKeepsWhatItDidNotExtract(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const dir = "/opt/tend-e2e-local"
		h.fixture("mkdir -p "+dir+" && printf original > "+dir+"/conf", "rm -rf "+dir+" "+archiveBackupOf(dir))
		before := archiveListing(h, dir)
		src, sum := putArchive(h, "local.tar", tarOf(t, []archiveEntry{{name: "conf/a", mode: 0o644, body: "a"}}))
		cfg := archiveBlock("d", dir, src, sum, 0)
		h.apply(h.graph(cfg))
		h.sh("printf precious > " + dir + "/conf/local")
		held := archiveListing(h, dir)
		g := h.graph("")
		want := "cannot restore " + dir + "/conf: the archive's directory there holds " + dir + "/conf/local, which it did not extract: move that away first; " +
			`set lifecycle { on_remove = "forget" } to remove the resource without restoring it`
		if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %q", err, want)
		}
		if got := archiveListing(h, dir); got != held {
			t.Fatalf("the failed removal changed the directory:\n%s\nwant:\n%s", got, held)
		}
		if p := h.plan(h.graph(cfg)); !p.Empty() || p.HasDrift() {
			t.Fatalf("the archive is not as it was: %s", summary(p))
		}
		h.sh("mv " + dir + "/conf/local /root/tend-e2e-local.saved && rm /root/tend-e2e-local.saved")
		h.apply(g)
		if got := archiveListing(h, dir); got != before {
			t.Fatalf("not restored:\n%s\nwant:\n%s", got, before)
		}
	})
}

// TestArchiveNumericOwner: owners and groups are names. A uid or gid
// written as a number fails the config, where Read, which reports names,
// would differ from it on every plan.
func TestArchiveNumericOwner(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		for cfg, want := range map[string]string{
			`file "n" {
  path    = "/etc/tend-e2e-numeric"
  content = "x"
  owner   = "0"
}`: `file.n: owner "0" must be a user name, not a uid`,
			archiveBlock("n", "/opt/tend-e2e-numeric", "/root/tend-e2e-numeric.tar", strings.Repeat("a", 64), 0, `group = "0"`): `archive.n: group "0" must be a group name, not a gid`,
		} {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "main.hcl"), []byte(cfg), 0o644); err != nil {
				t.Fatal(err)
			}
			facts, err := h.target.Facts(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			_, diags := config.Load(config.Options{Dirs: []string{dir}, Facts: &facts, Registry: resources.Registry()})
			if !diags.HasErrors() || !strings.Contains(diags.Error(), want) {
				t.Fatalf("got %v, want %q", diags, want)
			}
		}
	})
}
