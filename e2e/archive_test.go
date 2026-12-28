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

// putArchive writes an archive to tend-e2e-<name> in root's home on the host, as a
// fixture, and returns its path and SHA-256.
func putArchive(h *host, name string, b []byte) (path, sum string) {
	h.t.Helper()
	path = h.home("root") + "/tend-e2e-" + name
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
	h.findutils()
	return h.sh("cd "+dir+" && stat -c '%a %U %G' . && find . -mindepth 1 -printf '%P %y %m %u %g -> %l\\n' | sed 's/ -> $//' | LC_ALL=C sort") +
		h.sh("cd "+dir+" && find . -type f -exec sha256sum {} + | LC_ALL=C sort -k2")
}

// manifestOf is the path of the manifest of the archive extracted into dir.
func manifestOf(h *host, dir string) string {
	s := sha256.Sum256([]byte(dir))
	return h.stateDir() + "/data/archive-" + hex.EncodeToString(s[:])[:16] + ".json"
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
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("archive") + "/app"
		h.findutils()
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
			return archiveBlock("app", dir, source, sum, 1, `owner = "`+owner+`"`, `group = "`+h.group(owner)+`"`)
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
		if got := h.sh("stat -c %a " + manifestOf(h, dir)); got != "600\n" {
			t.Fatalf("manifest mode %s", got)
		}

		// Changes by hand are drift, each named; the apply puts them back,
		// and writes nothing through a link in a file's place.
		victim := h.scratch("archive-victim") + "/f"
		h.sh("echo mine > " + victim)
		h.sh("cd " + dir + " && echo more >> share/doc.txt && rm bin/tool && chmod 0700 share && chown root:" + h.group("root") + " share/other.txt" +
			" && chmod 0700 . && chown root . && chgrp -h " + h.group("root") + " share/link && ln -sf " + victim + " lib/tool")
		p := h.plan(g)
		if got := summary(p); got != "archive.app:update" {
			t.Fatalf("got %s", got)
		}
		if got, want := changedDrift(p, "archive.app"), []string{".: mode, owner", "bin/tool: missing", "lib/tool: type", "share: mode",
			"share/doc.txt: content", "share/link: group", "share/other.txt: owner, group"}; !slices.Equal(got, want) {
			t.Fatalf("drift %q\nwant %q", got, want)
		}
		h.apply(g)
		if got := archiveListing(h, dir); got != listing {
			t.Fatalf("not put back:\n%s\nwant:\n%s", got, listing)
		}
		if got := h.sh("cat " + victim); got != "mine\n" {
			t.Fatalf("written through a link: %q", got)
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
		if got := h.sh("cd " + dir + " && stat -c %U:%G . bin/tool share share/new.txt && stat -c %U logs/a"); got != strings.Repeat("root:"+h.group("root")+"\n", 4)+"root\n" {
			t.Fatalf("owners:\n%s", got)
		}

		// Removing it deletes the directory and the manifest.
		if got := summary(h.apply(h.graph(""))); got != "archive.app:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(dir) || h.exists(manifestOf(h, dir)) {
			t.Fatal("not deleted")
		}
	})
}

func TestArchiveFormats(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		opt := h.scratch("formats")
		h.findutils()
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
			cfg.WriteString(archiveBlock(f.name, opt+"/"+f.name, src, sum, f.strip))
		}
		fat, fatSum := putArchive(h, "fmt.fat.zip", zipOf(t, []archiveEntry{
			{name: "DIR/", dir: true}, {name: "DIR/FOO-UNAR.TXT", body: "fat"},
		}, false))
		cfg.WriteString(archiveBlock("fat", opt+"/fat", fat, fatSum, 0))
		// A directory that only its trailing slash marks, as Java's jar and
		// Go's zip.Writer.Create write them.
		var slash bytes.Buffer
		zw := zip.NewWriter(&slash)
		for _, name := range []string{"static/", "static/app.css"} {
			w, err := zw.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if name == "static/app.css" {
				w.Write([]byte("css"))
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		slashed, slashedSum := putArchive(h, "fmt.slash.zip", slash.Bytes())
		cfg.WriteString(archiveBlock("slash", opt+"/slash", slashed, slashedSum, 0, `owner = "nobody"`))
		misc, miscSum := putArchive(h, "fmt.misc.txz", xzOf(t, tarOf(t, []archiveEntry{
			{name: "くらとみ/ファイル.txt", mode: 0o644, body: "non-ASCII"},
			{name: "a b/'q\"$x", mode: 0o644, body: "quotable"},
			{name: "ro/", mode: 0o555, dir: true},
			{name: "ro/f", mode: 0o444, body: "read only"},
			{name: "bin/su", mode: 0o4755, body: "setuid"},
		})))
		cfg.WriteString(archiveBlock("misc", opt+"/misc", misc, miscSum, 0))
		h.apply(h.graph(cfg.String()))

		want := archiveListing(h, opt+"/tar")
		if !strings.HasPrefix(want, strings.ReplaceAll(`755 root GROUP
bin d 755 root GROUP
bin/tool f 755 root GROUP
lib d 750 root GROUP
lib/data f 600 root GROUP
share d 755 root GROUP
share/doc.txt f 644 root GROUP
share/link l 777 root GROUP -> doc.txt
`, "GROUP", h.group("root"))) {
			t.Fatalf("tar:\n%s", want)
		}
		for _, f := range formats[1:] {
			if got := archiveListing(h, opt+"/"+f.name); got != want {
				t.Errorf("%s:\n%s\nwant:\n%s", f.name, got, want)
			}
		}
		if got := h.sh("cd " + opt + "/fat" + " && find . -mindepth 1 -printf '%P %m\\n' | LC_ALL=C sort"); got != "DIR 755\nDIR/FOO-UNAR.TXT 644\n" {
			t.Errorf("fat:\n%s", got)
		}
		asNobody := "chroot --userspec=nobody / "
		if h.mac {
			asNobody = "sudo -u nobody "
		}
		if got := h.sh("stat -c %a " + opt + "/slash" + "/static && " + asNobody + "cat " + opt + "/slash" + "/static/app.css"); got != "755\ncss" {
			t.Errorf("slash:\n%s", got)
		}
		if got := h.sh("cd " + opt + "/misc" + " && find . -mindepth 1 -printf '%P %y %m\\n' | LC_ALL=C sort && cat 'a b/'\\''q\"$x' くらとみ/ファイル.txt"); got != `a b d 755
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
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		opt := h.scratch("rejects")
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
			{name: "missing", want: h.home("root") + "/tend-e2e-bad.missing does not exist: refer to the resource that makes it"},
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
			{name: "parent", archive: tree, path: opt + "/missing/app",
				want: "the parent directory of " + opt + "/missing/app does not exist: create it first, with a directory resource in depends_on"},
		}
		for _, c := range cases {
			src, sum := h.home("root")+"/tend-e2e-bad."+c.name, strings.Repeat("a", 64)
			if c.archive != nil {
				src, sum = putArchive(h, "bad."+c.name, c.archive)
			}
			if c.sum != "" {
				sum = c.sum
			}
			path := opt + "/bad"
			if c.path != "" {
				path = c.path
			}
			g := h.graph(archiveBlock("bad", path, src, sum, c.strip))
			if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%s: err = %v, want %q", c.name, err, c.want)
			}
			if h.exists(path) || h.exists(manifestOf(h, path)) || h.sh("ls -A "+opt+" | grep tend-extract || true") != "" {
				t.Fatalf("%s: left something", c.name)
			}
		}
	})
}

// TestArchiveAdopted extracts into a directory that was there: it stays
// when the archive is deleted, with the directories tend did not make in it
// and what the archive does not have. Only the extracted entries go.
func TestArchiveAdopted(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("adopted") + "/app"
		h.findutils()
		h.sh("mkdir -p " + dir + "/bin " + dir + "/share " + dir + "/conf && cd " + dir +
			" && printf old > bin/tool && chmod 0700 bin/tool && printf local > conf/local.cfg && chown daemon:daemon .")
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
		h.sh("printf precious > " + dir + "/lib/written")

		// Removing it needs a decision: forget leaves everything.
		h.undecided(h.graph(""), "archive.app")
		listing := archiveListing(h, dir)
		h.apply(h.graph(removed("archive.app", "forget")))
		if got := archiveListing(h, dir); got != listing {
			t.Fatalf("forgotten:\n%s\nwant:\n%s", got, listing)
		}
		h.apply(g)
		h.apply(h.graph(removed("archive.app", "delete")))
		if got := h.sh("cd " + dir + " && find . -mindepth 1 | LC_ALL=C sort"); got != "./bin\n./conf\n./conf/local.cfg\n./lib\n./lib/written\n./share\n" {
			t.Fatalf("left:\n%s", got)
		}
		if h.exists(manifestOf(h, dir)) {
			t.Fatal("manifest left behind")
		}
	})
}

// TestArchiveWithManagedEntries puts a file and a directory resource on
// entries of an archive: the archive writes them only where nothing is,
// and leaves them to their resources.
func TestArchiveWithManagedEntries(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("managed") + "/app"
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
		g := h.graph(archiveBlock("app", dir, v2, v2sum, 1) + logsOnly + removed("file.conf", "delete"))
		if p := h.apply(g); summary(p) != "file.conf:delete archive.app:update" || p.HasDrift() {
			t.Fatalf("got %s, drift %+v", summary(p), p.Drift)
		}
		if got := h.sh("cat " + dir + "/etc/app.conf"); got != "archive v2" {
			t.Fatalf("app.conf: %q", got)
		}
		// So does the directory, with the archive's owner.
		g = h.graph(archiveBlock("app", dir, v2, v2sum, 1) + removed("directory.logs", "delete"))
		if got := summary(h.apply(g)); got != "directory.logs:delete archive.app:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c %U " + dir + "/logs"); got != "root\n" {
			t.Fatalf("logs: %q", got)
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
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("download")
		platform, sums := "linux_amd64", [2]string{"78e96a88cecfbdb3ff65df89cc47c02573407aee0edd08c87e18a8033d498fef", "a3c087a5f40e8bb4d9bfb26faffa094643df111a469646bef53154a54af9ff92"}
		if h.mac {
			platform, sums = "darwin_arm64", [2]string{"e626056343fd6814a13ab28b8530f771b80dca7c8393c56b82df4229a7424d63", "b4e1c5322652bc2672c32dc37993f8d501df7aecb3fa9e545a3d80eca8ae9a2f"}
		}
		h.sh("mkdir " + dir + "/bin")
		h.install("ca-certificates")
		cfg := func(version, sum string) string {
			return `
download "fzf" {
  url    = "https://github.com/junegunn/fzf/releases/download/v` + version + `/fzf-` + version + `-` + platform + `.tar.gz"
  path   = "` + dir + "/fzf.tgz" + `"
  sha256 = "` + sum + `"
}
archive "fzf" {
  path   = "` + dir + "/fzf" + `"
  source = download.fzf.path
  sha256 = download.fzf.sha256
}
symlink "fzf" {
  path   = "` + dir + "/bin/fzf" + `"
  target = "${archive.fzf.path}/fzf"
}`
		}
		if got := summary(h.apply(h.graph(cfg("0.56.3", sums[0])))); got != "download.fzf:create archive.fzf:create symlink.fzf:create" {
			t.Fatalf("got %s", got)
		}
		// The archive's owner, uid 501 and group staff, is not kept.
		if got := h.sh(dir + "/bin/fzf" + " --version | cut -d' ' -f1; stat -c %U:%G " + dir + "/fzf" + "/fzf"); got != "0.56.3\nroot:"+h.group("root")+"\n" {
			t.Fatalf("fzf: %q", got)
		}
		if got := summary(h.apply(h.graph(cfg("0.57.0", sums[1])))); got != "download.fzf:update archive.fzf:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh(dir + "/bin/fzf" + " --version | cut -d' ' -f1"); got != "0.57.0\n" {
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

// TestArchiveLinkInPlaceOfDirectory replaces a directory of the archive by
// a link, to another directory of the tree or out of it, holding a file of
// the name of an entry: an upgrade that drops the entry, and removing an
// adopted archive, leave that file alone and succeed.
func TestArchiveLinkInPlaceOfDirectory(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		opt := h.scratch("link")
		dir, out := opt+"/app", opt+"/out"
		v1, s1 := putArchive(h, "link1.tar", tarOf(t, []archiveEntry{{name: "lib/old", mode: 0o644, body: "old"}, {name: "bin/tool", mode: 0o755, body: "1"}}))
		v2, s2 := putArchive(h, "link2.tar", tarOf(t, []archiveEntry{{name: "bin/tool", mode: 0o755, body: "2"}}))
		for _, c := range []struct{ name, mine string }{
			{"inside", "mine"},
			{"outside", out},
		} {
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
			h.sh("rm -rf " + dir + " " + out)

			// Adopted: removal deletes the extracted entries.
			h.sh("mkdir " + dir + " && printf mine > " + dir + "/keep")
			if got := summary(h.apply(h.graph(archiveBlock("l", dir, v1, s1, 0)))); got != "archive.l:create(adopt)" {
				t.Fatalf("%s: got %s", c.name, got)
			}
			h.sh(replace)
			h.apply(h.graph(removed("archive.l", "delete")))
			intact("removed")
			if got := h.sh("cd " + dir + " && ls -A | LC_ALL=C sort && cat keep"); !strings.HasPrefix(got, "keep\n") || strings.Contains(got, "bin") {
				t.Fatalf("%s: after removal:\n%s", c.name, got)
			}
			h.sh("rm -rf " + dir + " " + out)
		}
	})
}

// TestArchiveMovesIntoItself changes the path to a directory inside the old
// one: the old archive's removal keeps the new one.
func TestArchiveMovesIntoItself(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("nest") + "/app"
		h.findutils()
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
// Removing both leaves nothing.
func TestArchiveNested(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("nested") + "/outer"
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
			return archiveBlock("outer", dir, outer, sum, 0) +
				archiveBlock("inner", "${archive.outer.path}/webapps/ROOT", inner, is, 0)
		}
		if got := summary(h.apply(h.graph(cfg(server("1"))))); got != "archive.outer:create archive.inner:create" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(cfg(server("2"))))); got != "archive.outer:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cd " + dir + " && cat bin/tool webapps/ROOT/index.html"); got != "tool 2app's page" {
			t.Fatalf("after the new server: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(dir) {
			t.Fatal("not deleted")
		}
	})
}

// TestArchiveOddTars extracts tars that are valid but look otherwise, as
// GNU tar extracts them: one whose first entry is named like bzip2's magic
// number, a GNU sparse file (tar --format=gnu -S: "head", a hole to
// 1 MiB, "tail"), and hard links to symlinks, also to one that leads out of the
// directory and to itself (tar -cf x.tar l l).
func TestArchiveOddTars(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		opt := h.scratch("odd")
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
		bzh, bzhSum := putArchive(h, "bzh.tar", tarOf(t, []archiveEntry{{name: "BZh-notes.txt", mode: 0o644, body: "notes"}}))
		sp, spSum := putArchive(h, "sparse.tar", sparse)
		h.apply(h.graph(archiveBlock("bzh", opt+"/bzh", bzh, bzhSum, 0) + archiveBlock("sparse", opt+"/sparse", sp, spSum, 0)))
		if got := h.sh("cat " + opt + "/bzh" + "/BZh-notes.txt; echo; f=" + opt + "/sparse" + "/f; stat -c %s $f; head -c 4 $f; tail -c 4 $f; echo; tr -d '\\000' < $f"); got != "notes\n1048580\nheadtail\nheadtail" {
			t.Fatalf("got %q", got)
		}

		links, linksSum := putArchive(h, "links.tar", tarOf(t, []archiveEntry{
			{name: "l", link: "target"}, {name: "h", hard: "l"}, {name: "l", hard: "l"},
			{name: "out", link: "/etc/passwd"}, {name: "out2", hard: "out"},
		}))
		g := h.graph(archiveBlock("links", opt+"/links", links, linksSum, 0))
		h.apply(g)
		show := "cd " + opt + "/links && for l in *; do echo $l $(stat -c %h $l) $(readlink $l); done"
		if got := h.sh(show); got != "h 2 target\nl 2 target\nout 2 /etc/passwd\nout2 2 /etc/passwd\n" {
			t.Fatalf("links: %q", got)
		}
		h.sh("cd " + opt + "/links && rm h && ln -sf elsewhere out2")
		p := h.plan(g)
		if got := changedDrift(p, "archive.links"); !slices.Equal(got, []string{"h: missing", "out2: target"}) {
			t.Fatalf("drift %q", got)
		}
		h.apply(g)
		if got := h.sh("cd " + opt + "/links && for l in *; do echo $l $(readlink $l); done"); got != "h target\nl target\nout /etc/passwd\nout2 /etc/passwd\n" {
			t.Fatalf("links put back: %q", got)
		}
		h.apply(h.graph(""))
	})
}

// TestArchiveKeepsDirectoryLabels (RHEL droplets): a new archive gets the
// SELinux type of the directory it is made in. Directories of it then get
// their own, as restorecon gives bin/ bin_t under /opt and chcon a web
// directory httpd_sys_content_t: a repair leaves the files it does not touch
// as they are, and what an upgrade puts in a directory gets its type, as tar
// extracting there gives it.
func TestArchiveKeepsDirectoryLabels(t *testing.T) {
	onHosts(t, hosts{family: "rhel", droplet: true}, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("SELinux is not enabled")
		}
		const parent = "/opt/tend-e2e-sel"
		const dir = parent + "/app"
		h.fixture("mkdir "+parent+" && chcon -t httpd_sys_content_t "+parent, "rm -rf "+parent)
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
		if got := h.sh("find " + dir + " -exec stat -c %C {} + | cut -d: -f3 | sort -u"); got != "httpd_sys_content_t\n" {
			t.Fatalf("a new archive has the types\n%s", got)
		}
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
	onHosts(t, droplets.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("acl") + "/app"
		v1, s1 := putArchive(h, "acl1.tar", tarOf(t, []archiveEntry{{name: "www/index.html", mode: 0o644, body: "1"}}))
		v2, s2 := putArchive(h, "acl2.tar", tarOf(t, []archiveEntry{{name: "www/index.html", mode: 0o644, body: "2"}, {name: "www/new.html", mode: 0o644, body: "2"}}))
		h.apply(h.graph(archiveBlock("a", dir, v1, s1, 0)))
		h.allow(dir+"/www", true)
		h.apply(h.graph(archiveBlock("a", dir, v2, s2, 0)))
		for _, f := range []string{"index.html", "new.html"} {
			if got := h.acl(dir + "/www/" + f); !strings.Contains(got, "user:daemon:rwx") && !strings.Contains(got, "user:daemon inherited allow read,write,execute") {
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

// TestArchiveNestedRemoveInner removes the application of TestArchiveNested
// alone: its entries go, and the server puts back its page that the
// application replaced, in the same apply. Removing the server then leaves
// nothing.
func TestArchiveNestedRemoveInner(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		outer := h.scratch("inner") + "/outer"
		inner := outer + "/webapps/ROOT"
		server, ss := putArchive(h, "inner-outer.tar", tarOf(t, []archiveEntry{
			{name: "bin/tool", mode: 0o755, body: "tool"},
			{name: "webapps/ROOT/index.html", mode: 0o644, body: "server's page"},
		}))
		app, as := putArchive(h, "inner-inner.tar", tarOf(t, []archiveEntry{{name: "index.html", mode: 0o644, body: "app's page"}}))
		cfg := archiveBlock("outer", outer, server, ss, 0)
		if got := summary(h.apply(h.graph(cfg + archiveBlock("inner", "${archive.outer.path}/webapps/ROOT", app, as, 0)))); got != "archive.outer:create archive.inner:create" {
			t.Fatalf("got %s", got)
		}
		if p := h.apply(h.graph(cfg)); summary(p) != "archive.inner:delete archive.outer:update" || p.HasDrift() {
			t.Fatalf("got %s, drift %+v", summary(p), p.Drift)
		}
		if got := h.sh("cat " + inner + "/index.html"); got != "server's page" {
			t.Fatalf("index.html: %q", got)
		}
		if h.exists(manifestOf(h, inner)) {
			t.Fatal("the application's manifest is left")
		}
		h.apply(h.graph(""))
		if h.exists(outer) {
			t.Fatal("not deleted")
		}
	})
}

// TestArchiveInAPurgedDirectory removes an archive that was extracted into a
// directory which a package made, as Tomcat's webapps/ROOT is: what the package
// left there is purged by the directory above in the same apply. An exec stands in
// for the package.
func TestArchiveInAPurgedDirectory(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("purged")
		root := dir + "/webapps/ROOT"
		src, sum := putArchive(h, "purged.tar", tarOf(t, []archiveEntry{{name: "index.html", mode: 0o644, body: "app's page"}}))
		cfg := `
exec "package" {
  command = "mkdir -p ` + root + ` && echo page > ` + root + `/index.html && echo logo > ` + root + `/logo && touch ` + dir + `/installed"
  creates = "` + dir + `/installed"

  irreversible = true
}

directory "webapps" {
  path            = "` + dir + `/webapps"
  purge_unmanaged = true
  depends_on      = [exec.package]
}`
		if got := summary(h.apply(h.graph(cfg + archiveBlock("root", root, src, sum, 0, "depends_on = [directory.webapps]")))); got != "exec.package:create directory.webapps:create archive.root:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + root + "/index.html " + root + "/logo"); got != "app's pagelogo\n" {
			t.Fatalf("got %q", got)
		}
		if p := h.apply(h.graph(cfg)); summary(p) != "archive.root:delete directory.webapps:update" || p.HasDrift() {
			t.Fatalf("got %s, drift %+v", summary(p), p.Drift)
		}
		if h.exists(root) {
			t.Fatalf("left:\n%s", h.sh("find "+root))
		}
	})
}

// TestArchiveRemovesALinkInsideWithIt removes, in one apply, an archive and
// a symlink in its directory written with a literal path, with no
// depends_on between them: the link goes first, as a path goes before the
// directory that holds it, and the archive then deletes its directory.
func TestArchiveRemovesALinkInsideWithIt(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("current") + "/app"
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

// TestArchiveTakesBackItsPaths moves what other resources have on an
// archive's entries out of it, a file and another archive, and changes the
// type of one: the archive's own entries are back after the same apply.
func TestArchiveTakesBackItsPaths(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("back") + "/app"
		src, sum := putArchive(h, "back.tar", tarOf(t, []archiveEntry{
			{name: "etc/app.conf", mode: 0o644, body: "archive's"},
			{name: "web/index.html", mode: 0o644, body: "archive's"},
		}))
		inner, is := putArchive(h, "back-in.tar", tarOf(t, []archiveEntry{{name: "index.html", mode: 0o644, body: "app's"}}))
		cfg := func(conf, web string) string {
			return archiveBlock("app", dir, src, sum, 0) + `
file "conf" {
  path       = "` + conf + `"
  content    = "tend's"
  depends_on = [archive.app]
}` + web
		}
		web := func(path string) string {
			return archiveBlock("web", path, inner, is, 0, "depends_on = [archive.app]")
		}
		check := func(want string) {
			t.Helper()
			if got := h.sh("cat " + dir + "/etc/app.conf " + dir + "/web/index.html"); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		}
		h.apply(h.graph(cfg(dir+"/etc/app.conf", web(dir+"/web"))))
		check("tend'sapp's")
		if p := h.apply(h.graph(cfg(dir+"-conf", web(dir+"-web")))); summary(p) != "archive.app:update file.conf:replace archive.web:replace" || p.HasDrift() {
			t.Fatalf("got %s, drift %+v", summary(p), p.Drift)
		}
		check("archive'sarchive's")
		h.apply(h.graph(cfg(dir+"-conf", web(dir+"/web"))))
		check("archive'sapp's")
		h.apply(h.graph(archiveBlock("app", dir, src, sum, 0) + removed("archive.web", "delete") + `
directory "web" {
  path  = "${archive.app.path}/web"
  owner = "daemon"
}`))
		check("archive'sarchive's")
		h.apply(h.graph(""))
		if got := h.sh("ls -d " + dir + "* 2>/dev/null || true"); got != "" {
			t.Fatalf("left %q", got)
		}
	})
}

// TestArchiveLeavesASymlinkItsPath puts a symlink where the archive has a
// directory, as for a server's logs: one apply makes both, and removing the
// symlink brings the archive's directory.
func TestArchiveLeavesASymlinkItsPath(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir, logs := h.scratch("logs")+"/app", h.scratch("logs-of-app")
		tree := func(version string) (string, string) {
			return putArchive(h, "logs-"+version+".tar", tarOf(t, []archiveEntry{
				{name: "tool", mode: 0o755, body: version},
				{name: "logs/README", mode: 0o644, body: version},
			}))
		}
		link := `
symlink "logs" {
  path   = "${archive.app.path}/logs"
  target = "` + logs + `"
}`
		v1, s1 := tree("v1")
		if got := summary(h.apply(h.graph(archiveBlock("app", dir, v1, s1, 0) + link))); got != "archive.app:create symlink.logs:create" {
			t.Fatalf("got %s", got)
		}
		v2, s2 := tree("v2")
		if got := summary(h.apply(h.graph(archiveBlock("app", dir, v2, s2, 0) + link))); got != "archive.app:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + dir + "/tool && readlink " + dir + "/logs"); got != "v2"+logs+"\n" || h.exists(logs+"/README") {
			t.Fatalf("got %q", got)
		}
		if got := summary(h.apply(h.graph(archiveBlock("app", dir, v2, s2, 0)))); got != "symlink.logs:delete archive.app:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + dir + "/logs/README"); got != "v2" {
			t.Fatalf("got %q", got)
		}
	})
}

// TestArchiveInADirectoryResource has an archive and a directory at one
// path, both of a user the same apply makes: the directory leaves the config,
// and what the archive put there stays.
func TestArchiveInADirectoryResource(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("both") + "/app"
		src, sum := putArchive(h, "both.tar", tarOf(t, []archiveEntry{{name: "a", mode: 0o644, body: "a"}}))
		user, owner := `
user "app" {
  name = "tend-e2e-app"
}`, `owner = user.app.name
  group = user.app.name`
		if h.mac { // which has no type user
			h.user("tend-e2e-app")
			user, owner = "", `owner = "tend-e2e-app"
  group = "`+h.group("tend-e2e-app")+`"`
		}
		if got := summary(h.apply(h.graph(user + `
directory "d" {
  path = "` + dir + `"
  ` + owner + `
}` + archiveBlock("app", "${directory.d.path}", src, sum, 0, owner)))); strings.TrimPrefix(got, "user.app:create ") != "directory.d:create archive.app:create" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(user + archiveBlock("app", dir, src, sum, 0, owner)))); got != "directory.d:delete" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + dir + "/a && stat -c ' %U:%G' " + dir + "/a"); got != "a tend-e2e-app:"+h.group("tend-e2e-app")+"\n" {
			t.Fatalf("got %q", got)
		}
	})
}

// TestArchiveNumericOwner: owners and groups are names. A uid or gid
// written as a number fails the config, where Read, which reports names,
// would differ from it on every plan.
func TestArchiveNumericOwner(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		for cfg, want := range map[string]string{
			`file "n" {
  path    = "/etc/tend-e2e-numeric"
  content = "x"
  owner   = "0"
}`: `file.n: owner "0" must be a user name, not a uid`,
			archiveBlock("n", "/opt/tend-e2e-numeric", h.home("root")+"/tend-e2e-numeric.tar", strings.Repeat("a", 64), 0, `group = "0"`): `archive.n: group "0" must be a group name, not a gid`,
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
