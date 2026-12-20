package resources

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// blockSpec decodes and normalizes a file_block spec given as JSON.
func blockSpec(t *testing.T, spec string) *FileBlockSpec {
	t.Helper()
	s, err := FileBlock.Decode([]byte(spec))
	if err != nil {
		t.Fatal(err)
	}
	return s.(*FileBlockSpec)
}

// blockOf is a spec at path with content and the given placement.
func blockOf(t *testing.T, path, content, after, before string) *FileBlockSpec {
	t.Helper()
	raw, _ := json.Marshal(FileBlockSpec{Path: path, Content: content, InsertAfter: after, InsertBefore: before})
	return blockSpec(t, string(raw))
}

func TestFileBlockNormalize(t *testing.T) {
	ok := []struct {
		in, content, marker string
	}{
		{`{"path":"/etc/x","content":"a\nb"}`, "a\nb\n", "# {mark} TEND MANAGED BLOCK"},
		{`{"path":"/etc/x","content":"a\nb\n"}`, "a\nb\n", "# {mark} TEND MANAGED BLOCK"},
		{`{"path":"/etc/x","content":""}`, "", "# {mark} TEND MANAGED BLOCK"},
		{`{"path":"/etc/x","content":"a\r\n","marker":"<!-- {mark} [web] (/x) -->"}`, "a\r\n", "<!-- {mark} [web] (/x) -->"},
		{`{"path":"/etc/x","content":"# BEGIN TEND MANAGED BLOCKS\n"}`, "# BEGIN TEND MANAGED BLOCKS\n", "# {mark} TEND MANAGED BLOCK"},
		{`{"path":"/etc/x","content":"x","insert_before":"^","validate":"sshd -t -f %s"}`, "x\n", "# {mark} TEND MANAGED BLOCK"},
	}
	for _, c := range ok {
		s := blockSpec(t, c.in)
		if s.Content != c.content || s.Marker != c.marker {
			t.Errorf("%s: content %q, marker %q", c.in, s.Content, s.Marker)
		}
		// Normalizing the normalized spec changes nothing.
		raw, _ := json.Marshal(s)
		if again := blockSpec(t, string(raw)); again.Content != s.Content || again.Marker != s.Marker {
			t.Errorf("%s: not stable: %+v", c.in, again)
		}
	}
	if s := blockSpec(t, `{"path":"/etc/x","content":"","insert_after":"^a","marker":"; {mark} {mark}"}`); s.after == nil || s.before != nil || s.begin() != "; BEGIN BEGIN" || s.end() != "; END END" {
		t.Errorf("after %v, before %v, %q %q", s.after, s.before, s.begin(), s.end())
	}

	// Two decodes of one spec compare equal, compiled regexps included, so
	// a plan knows an unchanged spec (drift under the stored spec).
	for _, raw := range []string{`{"path":"/etc/x","content":"a","insert_after":"^b"}`, `{"path":"/etc/x","content":"a","insert_before":"^"}`} {
		if !reflect.DeepEqual(blockSpec(t, raw), blockSpec(t, raw)) {
			t.Errorf("%s: two decodes differ", raw)
		}
	}

	bad := []struct{ in, err string }{
		{`{"path":"etc/x","content":""}`, "must be absolute"},
		{`{"path":"/etc/../x","content":""}`, "is not clean"},
		{`{"path":"/etc/x","content":"","marker":"# TEND"}`, "marker must contain {mark}, which becomes BEGIN and END"},
		{`{"path":"/etc/x","content":"","marker":"# {mark}\nx"}`, "marker must be one line"},
		{`{"path":"/etc/x","content":"","marker":"# {mark}\r"}`, "marker must be one line"},
		{`{"path":"/etc/x","content":"a\n# END TEND MANAGED BLOCK\nb"}`, `content must not contain the marker line "# END TEND MANAGED BLOCK"`},
		{`{"path":"/etc/x","content":"# BEGIN TEND MANAGED BLOCK\r\n"}`, `content must not contain the marker line "# BEGIN TEND MANAGED BLOCK"`},
		{`{"path":"/etc/x","content":"<!-- BEGIN -->","marker":"<!-- {mark} -->"}`, "content must not contain the marker line"},
		{`{"path":"/etc/x","content":"","insert_after":"("}`, "insert_after: error parsing regexp"},
		{`{"path":"/etc/x","content":"","insert_before":"[a"}`, "insert_before: error parsing regexp"},
		{`{"path":"/etc/x","content":"","insert_after":"a","insert_before":"b"}`, "set insert_after or insert_before, not both"},
		{`{"path":"/etc/x","content":"","validate":"grep"}`, "validate must contain %s, the path of the content to check"},
	}
	for _, c := range bad {
		if _, err := FileBlock.Decode([]byte(c.in)); err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: err %v, want %q", c.in, err, c.err)
		}
	}
}

func TestFileBlockID(t *testing.T) {
	s := blockSpec(t, `{"path":"/etc/ssh/sshd_config","content":"x"}`)
	if got := FileBlock.ID(s); got != "/etc/ssh/sshd_config: # {mark} TEND MANAGED BLOCK" {
		t.Fatalf("id %q", got)
	}
	paths, err := FileBlock.ManagedPaths(nil, s)
	if err != nil || strings.Join(paths, " ") != "/etc/ssh/sshd_config" {
		t.Fatalf("managed paths %v, %v", paths, err)
	}
	// Through a link, or a linked directory, the file the block is in is
	// kept too, under its own name, as its sensitive content is hidden.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(real, "app.conf"), "", 0o644)
	os.Symlink(filepath.Join(real, "app.conf"), filepath.Join(root, "link.conf"))
	os.Symlink(real, filepath.Join(root, "dir"))
	for path, want := range map[string]string{
		filepath.Join(root, "link.conf"):    filepath.Join(root, "link.conf") + " " + filepath.Join(real, "app.conf"),
		filepath.Join(root, "dir/app.conf"): filepath.Join(root, "dir/app.conf") + " " + filepath.Join(real, "app.conf"),
	} {
		s := blockOf(t, path, "x", "", "")
		if paths, err := FileBlock.ManagedPaths(nil, s); err != nil || strings.Join(paths, " ") != want {
			t.Errorf("managed paths of %s: %v, %v", path, paths, err)
		}
		if paths := FileBlock.SecretPaths(nil, s); paths != nil {
			t.Errorf("secret paths of %s, not sensitive: %v", path, paths)
		}
		s.Sensitive = true
		if paths := FileBlock.SecretPaths(nil, s); strings.Join(paths, " ") != want {
			t.Errorf("secret paths of %s: %v", path, paths)
		}
	}
	if FileBlock.Triggerable() || FileBlock.ClaimsPath {
		t.Fatal("file_block is not triggerable and claims no path")
	}
	// A new path or marker can name the old block: the old record goes
	// first, or the new one would adopt tend's own block.
	if !FileBlock.DeletesBeforeReplace() {
		t.Fatal("file_block replaces create-first")
	}
}

// The default marker lines, and a file to put blocks in.
const (
	blockBegin = "# BEGIN TEND MANAGED BLOCK\n"
	blockEnd   = "# END TEND MANAGED BLOCK\n"
	blockLines = "line1\nline2\nline3\n"
)

func TestFileBlockRender(t *testing.T) {
	cases := []struct {
		name, in, content, after, before, want string
	}{
		{"end", blockLines, "a\nb", "", "", blockLines + blockBegin + "a\nb\n" + blockEnd},
		{"after the last match", "x\nline\ny\nline\nz\n", "a", "^line", "", "x\nline\ny\nline\n" + blockBegin + "a\n" + blockEnd + "z\n"},
		{"before the first match", "x\nMatch a\ny\nMatch b\nz\n", "a", "", "^Match", "x\n" + blockBegin + "a\n" + blockEnd + "Match a\ny\nMatch b\nz\n"},
		{"after, no match", blockLines, "a", "nothing", "", blockLines + blockBegin + "a\n" + blockEnd},
		{"before, no match", blockLines, "a", "", "nothing", blockLines + blockBegin + "a\n" + blockEnd},
		{"before ^ is the start", blockLines, "a", "", "^", blockBegin + "a\n" + blockEnd + blockLines},
		{"after the last line", blockLines, "a", "line3", "", blockLines + blockBegin + "a\n" + blockEnd},
		{"empty file", "", "a", "", "", blockBegin + "a\n" + blockEnd},
		{"empty file, before ^", "", "a", "", "^", blockBegin + "a\n" + blockEnd},
		{"empty content", blockLines, "", "", "", blockLines + blockBegin + blockEnd},
		{"file without final newline", "# File with no newline", "one\ntwo\nthree\n", "", "", "# File with no newline\n" + blockBegin + "one\ntwo\nthree\n" + blockEnd},
		{"after a last line without newline", "x\ny", "a", "^y$", "", "x\ny\n" + blockBegin + "a\n" + blockEnd},
		{"crlf lines kept", "a\r\nb\r\n", "c\n", "^a$", "", "a\r\n" + blockBegin + "c\n" + blockEnd + "b\r\n"},
		{"present: content replaced", "x\n" + blockBegin + "old\n" + blockEnd + "y\n", "new", "", "^", "x\n" + blockBegin + "new\n" + blockEnd + "y\n"},
		{"present: emptied", "x\n" + blockBegin + "old\n" + blockEnd, "", "", "", "x\n" + blockBegin + blockEnd},
		{"present: crlf markers kept", "x\r\n# BEGIN TEND MANAGED BLOCK\r\nold\r\n# END TEND MANAGED BLOCK\r\ny\r\n", "new\n", "", "",
			"x\r\n# BEGIN TEND MANAGED BLOCK\r\nnew\n# END TEND MANAGED BLOCK\r\ny\r\n"},
		{"present: end marker without newline", "x\n" + blockBegin + "old\n# END TEND MANAGED BLOCK", "new", "", "", "x\n" + blockBegin + "new\n# END TEND MANAGED BLOCK"},
		// A block never goes inside another, whoever wrote it.
		{"after a line inside another block", "# BEGIN A\nPasswordAuthentication no\n# END A\nPort 22\n", "PermitRootLogin no", "^PasswordAuthentication", "",
			"# BEGIN A\nPasswordAuthentication no\n# END A\n" + blockBegin + "PermitRootLogin no\n" + blockEnd + "Port 22\n"},
		{"after another block's begin line", "x\n# BEGIN A\ny\n# END A\n", "a", "^# BEGIN A$", "", "x\n# BEGIN A\ny\n# END A\n" + blockBegin + "a\n" + blockEnd},
		{"after another block's end line", "# BEGIN A\ny\n# END A\nz\n", "a", "^# END A$", "", "# BEGIN A\ny\n# END A\n" + blockBegin + "a\n" + blockEnd + "z\n"},
		{"before a line inside another block", "x\n# BEGIN A\ny\n# END A\n", "a", "", "^y$", "x\n" + blockBegin + "a\n" + blockEnd + "# BEGIN A\ny\n# END A\n"},
		{"before another block's end line", "x\n# BEGIN A\ny\n# END A\n", "a", "", "^# END A$", "x\n" + blockBegin + "a\n" + blockEnd + "# BEGIN A\ny\n# END A\n"},
		{"before another block's begin line", "x\n# BEGIN A\ny\n# END A\n", "a", "", "^# BEGIN", "x\n" + blockBegin + "a\n" + blockEnd + "# BEGIN A\ny\n# END A\n"},
		{"inside nested blocks", "<!-- BEGIN o -->\n; BEGIN i\nm\n; END i\n<!-- END o -->\n", "a", "^m$", "",
			"<!-- BEGIN o -->\n; BEGIN i\nm\n; END i\n<!-- END o -->\n" + blockBegin + "a\n" + blockEnd},
		{"inside a PEM block", "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n", "a", "^MII", "",
			"-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n" + blockBegin + "a\n" + blockEnd},
		{"inside a block with two marks", "; BEGIN x BEGIN\nm\n; END x END\nz\n", "a", "^m$", "", "; BEGIN x BEGIN\nm\n; END x END\n" + blockBegin + "a\n" + blockEnd + "z\n"},
		{"a mark in another word", "# BEGIN BEGINNER\nm\n# END BEGINNER\nz\n", "a", "^m$", "", "# BEGIN BEGINNER\nm\n# END BEGINNER\n" + blockBegin + "a\n" + blockEnd + "z\n"},
		{"crlf block", "# BEGIN A\r\nm\r\n# END A\r\nz\r\n", "a", "^m", "", "# BEGIN A\r\nm\r\n# END A\r\n" + blockBegin + "a\n" + blockEnd + "z\r\n"},
		{"a BEGIN without its END is no block", "# BEGIN A\nm\nz\n", "a", "^m$", "", "# BEGIN A\nm\n" + blockBegin + "a\n" + blockEnd + "z\n"},
		{"an END before its BEGIN is no block", "# END A\nm\n# BEGIN A\nz\n", "a", "^m$", "", "# END A\nm\n" + blockBegin + "a\n" + blockEnd + "# BEGIN A\nz\n"},
	}
	for _, c := range cases {
		s := blockOf(t, "/etc/x", c.content, c.after, c.before)
		got, err := renderBlock([]byte(c.in), s)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if string(got) != c.want {
			t.Errorf("%s:\ngot  %q\nwant %q", c.name, got, c.want)
		}
		if again, _ := renderBlock(got, s); string(again) != string(got) {
			t.Errorf("%s: rendering twice: %q", c.name, again)
		}
	}
	if got, _ := renderBlock(nil, blockOf(t, "/etc/x", "a", "", "")); string(got) != blockBegin+"a\n"+blockEnd {
		t.Errorf("nil file: %q", got)
	}
}

func TestFileBlockRemoveAndSet(t *testing.T) {
	// Rendering then removing gives the file back, bar a newline added to
	// a last line that had none when the block went after it.
	for _, in := range []string{blockLines, "", "a\r\nb\r\n", "x\nMatch a\n", "no newline"} {
		for _, place := range [][2]string{{"", ""}, {"", "^"}, {"^a", ""}, {"", "^Match"}} {
			s := blockOf(t, "/etc/x", "c\nd", place[0], place[1])
			out, _ := renderBlock([]byte(in), s)
			back, err := removeBlock(out, s)
			want := in
			if in == "no newline" && place[1] != "^" {
				want += "\n"
			}
			if err != nil || string(back) != want {
				t.Errorf("%q %v: back %q, %v", in, place, back, err)
			}
		}
	}

	s := blockOf(t, "/etc/x", "new", "", "")
	cases := []struct{ name, in, removed, set string }{
		{"middle", "x\n" + blockBegin + "new\n" + blockEnd + "y\n", "x\ny\n", "x\n" + blockBegin + "old\n" + blockEnd + "y\n"},
		{"end marker without newline", "x\n" + blockBegin + "new\n# END TEND MANAGED BLOCK", "x\n", "x\n" + blockBegin + "old\n# END TEND MANAGED BLOCK"},
		{"crlf markers", "x\r\n# BEGIN TEND MANAGED BLOCK\r\nnew\n# END TEND MANAGED BLOCK\r\ny\r\n", "x\r\ny\r\n", "x\r\n# BEGIN TEND MANAGED BLOCK\r\nold\n# END TEND MANAGED BLOCK\r\ny\r\n"},
		{"moved and surrounded", blockBegin + "new\n" + blockEnd + "x\n", "x\n", blockBegin + "old\n" + blockEnd + "x\n"},
		{"no block", "x\ny\n", "x\ny\n", "x\ny\n"},
		{"empty", "", "", ""},
	}
	for _, c := range cases {
		got, err := removeBlock([]byte(c.in), s)
		if err != nil || string(got) != c.removed {
			t.Errorf("%s: removed %q, %v", c.name, got, err)
		}
		got, err = setBlock([]byte(c.in), s, "old\n")
		if err != nil || string(got) != c.set {
			t.Errorf("%s: set %q, %v", c.name, got, err)
		}
	}
	// An adopted empty block is set back empty.
	if got, _ := setBlock([]byte(blockBegin+"new\n"+blockEnd), s, ""); string(got) != blockBegin+blockEnd {
		t.Errorf("set empty: %q", got)
	}
}

func TestFileBlockMalformedMarkers(t *testing.T) {
	s := blockOf(t, "/etc/x", "a", "", "")
	for in, counts := range map[string]string{
		blockBegin + "x\n":                                    `found the line "# BEGIN TEND MANAGED BLOCK" once and "# END TEND MANAGED BLOCK" 0 times`,
		"x\n" + blockEnd:                                      `found the line "# BEGIN TEND MANAGED BLOCK" 0 times and "# END TEND MANAGED BLOCK" once`,
		blockEnd + "x\n" + blockBegin:                         `"# BEGIN TEND MANAGED BLOCK" once and "# END TEND MANAGED BLOCK" once`,
		blockBegin + blockEnd + blockBegin + blockEnd:         `"# BEGIN TEND MANAGED BLOCK" 2 times and "# END TEND MANAGED BLOCK" 2 times`,
		blockBegin + blockBegin + "x\n" + blockEnd + blockEnd: `2 times`,
		blockBegin + "x\n" + blockEnd + blockEnd + "y":        `"# END TEND MANAGED BLOCK" 2 times`,
	} {
		for _, f := range []func([]byte, *FileBlockSpec) ([]byte, error){renderBlock, removeBlock} {
			_, err := f([]byte(in), s)
			if err == nil || !strings.HasPrefix(err.Error(), "/etc/x: found the line") || !strings.Contains(err.Error(), counts) ||
				!strings.HasSuffix(err.Error(), "; a block needs one of each, begin first: fix the file") {
				t.Errorf("%q: %v", in, err)
			}
		}
	}
	// Markers are literal text, a whole line: regexp characters match only
	// themselves, and a line holding more is not a marker.
	lit := blockSpec(t, `{"path":"/etc/x","content":"a","marker":"<!-- {mark} [web] (/x) -->"}`)
	for _, in := range []string{"<!-- BEGIN [web] (/x) --> \n", "<!-- BEGIN web /x -->\n", " <!-- END [web] (/x) -->\n"} {
		if _, _, _, found, err := findBlock([]byte(in), lit); found || err != nil {
			t.Errorf("%q: found %v, %v", in, found, err)
		}
	}
	if _, inner, end, found, err := findBlock([]byte("<!-- BEGIN [web] (/x) -->\r\nz\n<!-- END [web] (/x) -->"), lit); !found || err != nil || inner != 27 || end != 29 {
		t.Errorf("literal markers: %d %d %v %v", inner, end, found, err)
	}
}

// blockFile writes content to a file in a new temp directory.
func blockFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "conf")
	write(t, path, content, 0o640)
	return path
}

func blockCtx(t *testing.T) *resource.Ctx {
	return &resource.Ctx{BackupDir: t.TempDir()}
}

// marked reports whether the file at path carries tend's created mark; the
// test is skipped where user xattrs are not supported.
func marked(t *testing.T, path string) bool {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "probe")
	write(t, probe, "", 0o644)
	needXattr(t, probe, "x")
	mine, err := createdByTend(path)
	if err != nil {
		t.Fatal(err)
	}
	return mine
}

func TestFileBlockCreateAndDelete(t *testing.T) {
	impl := fileBlockImpl{}
	c := blockCtx(t)

	// Inserted, then removed with its markers.
	path := blockFile(t, "a\nb")
	s := blockOf(t, path, "x", "", "")
	d, err := impl.Create(c, s, nil)
	if err != nil || d.Original != nil || marked(t, path) {
		t.Fatalf("create: %+v, %v", d, err)
	}
	if got := read(t, path); got != "a\nb\n"+blockBegin+"x\n"+blockEnd {
		t.Fatalf("created %q", got)
	}
	if o, ok, err := impl.Read(c, s); !ok || err != nil || o.SHA256 != sha256Hex([]byte("x\n")) {
		t.Fatalf("read %+v %v %v", o, ok, err)
	}
	write(t, path, "top\n"+read(t, path)+"more\n", 0o640)
	for range 2 {
		if err := impl.Delete(c, s, state.Owned, d); err != nil {
			t.Fatal(err)
		}
		if got := read(t, path); got != "top\na\nb\nmore\n" {
			t.Fatalf("deleted %q", got)
		}
	}

	// Found, then set back with the markers kept, whatever the ownership.
	path = blockFile(t, "a\n"+blockBegin+"old\n"+blockEnd+"b\n")
	s = blockOf(t, path, "new", "", "")
	d, err = impl.Create(c, s, nil)
	if err != nil || d.Original == nil || *d.Original != "old\n" || marked(t, path) {
		t.Fatalf("adopt: %+v, %v", d, err)
	}
	if got := read(t, path); got != "a\n"+blockBegin+"new\n"+blockEnd+"b\n" {
		t.Fatalf("adopted %q", got)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", fi.Mode())
	}
	for range 2 {
		if err := impl.Delete(c, s, state.Owned, d); err != nil {
			t.Fatal(err)
		}
		if got := read(t, path); got != "a\n"+blockBegin+"old\n"+blockEnd+"b\n" {
			t.Fatalf("restored %q", got)
		}
	}
	// An adopted empty block is recorded as "", not nil.
	path = blockFile(t, blockBegin+blockEnd)
	d, err = impl.Create(c, blockOf(t, path, "new", "", ""), nil)
	if err != nil || d.Original == nil || *d.Original != "" {
		t.Fatalf("adopt empty: %+v, %v", d, err)
	}

	// A missing file needs create.
	missing := filepath.Join(t.TempDir(), "new.conf")
	if _, err := impl.Create(c, blockOf(t, missing, "x", "", ""), nil); err == nil ||
		err.Error() != missing+" does not exist: set create = true, or make the resource that provides it run first" {
		t.Fatalf("missing: %v", err)
	}
	if _, err := os.Lstat(missing); err == nil {
		t.Fatal("created without create")
	}
	// ... and its parent directory.
	orphan := filepath.Join(t.TempDir(), "nodir", "new.conf")
	sc := blockSpec(t, `{"path":"`+orphan+`","content":"x","create":true}`)
	if _, err := impl.Create(c, sc, nil); err == nil || !strings.HasPrefix(err.Error(), "parent directory "+filepath.Dir(orphan)+" does not exist") {
		t.Fatalf("missing parent: %v", err)
	}

	// A created file is the block alone, 0644, marked as tend's, and goes
	// once emptied.
	sc = blockSpec(t, `{"path":"`+missing+`","content":"x","create":true}`)
	d, err = impl.Create(c, sc, nil)
	if err != nil || !marked(t, missing) || d.Original != nil {
		t.Fatalf("create file: %+v, %v", d, err)
	}
	if fi, _ := os.Stat(missing); fi.Mode().Perm() != 0o644 || read(t, missing) != blockBegin+"x\n"+blockEnd {
		t.Fatalf("created file %v %q", fi.Mode(), read(t, missing))
	}
	if err := impl.Delete(c, sc, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(missing); err == nil {
		t.Fatal("emptied created file kept")
	}
	if err := impl.Delete(c, sc, state.Owned, d); err != nil {
		t.Fatalf("again: %v", err)
	}
	// Nothing at path: nothing to do.
	if err := impl.Delete(c, blockOf(t, missing, "x", "", ""), state.Owned, fileBlockData{}); err != nil {
		t.Fatalf("missing: %v", err)
	}
	// A created file with others' lines stays.
	if d, err = impl.Create(c, sc, nil); err != nil {
		t.Fatal(err)
	}
	write(t, missing, read(t, missing)+"theirs\n", 0o644)
	if err := impl.Delete(c, sc, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if got := read(t, missing); got != "theirs\n" {
		t.Fatalf("kept %q", got)
	}
	// A created file whose block is already gone, and that is empty, goes.
	write(t, missing, "", 0o644)
	if err := impl.Delete(c, sc, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(missing); err == nil {
		t.Fatal("empty created file kept")
	}
	// While a resource in the config keeps the path, as the block replacing
	// this one does, a created file is emptied, not deleted: it keeps its
	// mode.
	if d, err = impl.Create(c, sc, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(missing, 0o600); err != nil {
		t.Fatal(err)
	}
	kept := &resource.Ctx{BackupDir: t.TempDir(), Managed: map[string]bool{missing: true}}
	if err := impl.Delete(kept, sc, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(missing); err != nil || fi.Size() != 0 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("managed created file: %v, %v", fi, err)
	}
	// A created file replaced by a link since: the link stays.
	write(t, missing, blockBegin+"x\n"+blockEnd, 0o644)
	moved := missing + ".moved"
	if err := os.Rename(missing, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, missing); err != nil {
		t.Fatal(err)
	}
	if err := impl.Delete(c, sc, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(missing); err != nil || fi.Mode()&os.ModeSymlink == 0 || read(t, moved) != "" {
		t.Fatalf("link: %v, %v, %q", fi, err, read(t, moved))
	}
	os.Remove(missing)

	// Kept for the block replacing it, as when a marker changes, the
	// emptied file is still tend's: the new block's removal deletes it.
	other := blockSpec(t, `{"path":"`+missing+`","content":"x","create":true,"marker":"# {mark} other"}`)
	if d, err = impl.Create(c, sc, nil); err != nil {
		t.Fatal(err)
	}
	kept = &resource.Ctx{BackupDir: t.TempDir(), Managed: map[string]bool{missing: true}}
	if err := impl.Delete(kept, sc, state.Owned, d); err != nil || read(t, missing) != "" {
		t.Fatalf("kept: %v", err)
	}
	if d, err = impl.Create(c, other, nil); err != nil || d.Original != nil {
		t.Fatalf("create in the kept file: %+v, %v", d, err)
	}
	if err := impl.Delete(c, other, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(missing); err == nil {
		t.Fatal("emptied created file kept after a marker change")
	}
	// Two blocks in a file one of them created: whichever goes last
	// deletes it, also when it did not create it.
	for _, first := range []*FileBlockSpec{sc, other} {
		d1, err := impl.Create(c, sc, nil)
		if err != nil {
			t.Fatal(err)
		}
		d2, err := impl.Create(c, other, nil)
		if err != nil {
			t.Fatal(err)
		}
		second, dFirst, dSecond := other, d1, d2
		if first == other {
			second, dFirst, dSecond = sc, d2, d1
		}
		if err := impl.Delete(c, first, state.Owned, dFirst); err != nil || !marked(t, missing) {
			t.Fatalf("first removal: %v", err)
		}
		if err := impl.Delete(c, second, state.Owned, dSecond); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(missing); err == nil {
			t.Fatalf("created file kept when %s went first", first.Marker)
		}
	}
	// Created again after it was deleted by hand, with the record's first
	// undo data, it is tend's file all the same.
	if d, err = impl.Create(c, sc, nil); err != nil {
		t.Fatal(err)
	}
	os.Remove(missing)
	if _, err = impl.Create(c, sc, nil); err != nil {
		t.Fatal(err)
	}
	if err := impl.Delete(c, sc, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(missing); err == nil {
		t.Fatal("file created again kept")
	}
	// A file that was there, even empty, is never deleted.
	write(t, missing, "", 0o644)
	if d, err = impl.Create(c, sc, nil); err != nil {
		t.Fatal(err)
	}
	if err := impl.Delete(c, sc, state.Owned, d); err != nil || read(t, missing) != "" {
		t.Fatalf("their empty file: %v", err)
	}
	// Kept for a resource that reaches it through a linked directory.
	linked := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(filepath.Dir(missing), linked); err != nil {
		t.Fatal(err)
	}
	os.Remove(missing)
	sl := blockSpec(t, `{"path":"`+filepath.Join(linked, "new.conf")+`","content":"x","create":true}`)
	if d, err = impl.Create(c, sl, nil); err != nil || !marked(t, missing) {
		t.Fatalf("create through a linked directory: %v", err)
	}
	kept = &resource.Ctx{BackupDir: t.TempDir(), Managed: map[string]bool{missing: true}}
	if err := impl.Delete(kept, sl, state.Owned, d); err != nil || read(t, missing) != "" {
		t.Fatalf("kept through the link: %v", err)
	}
	if err := impl.Delete(c, sl, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(missing); err == nil {
		t.Fatal("created file kept through a linked directory")
	}

	// A malformed file fails Create and Delete, and is not touched.
	path = blockFile(t, blockBegin+"x\n")
	s = blockOf(t, path, "x", "", "")
	if _, err := impl.Create(c, s, nil); err == nil || !strings.Contains(err.Error(), "fix the file") {
		t.Fatalf("create malformed: %v", err)
	}
	if err := impl.Delete(c, s, state.Owned, fileBlockData{}); err == nil || !strings.Contains(err.Error(), "fix the file") {
		t.Fatalf("delete malformed: %v", err)
	}
	if got := read(t, path); got != blockBegin+"x\n" {
		t.Fatalf("malformed file changed: %q", got)
	}
}

func TestFileBlockValidates(t *testing.T) {
	impl := fileBlockImpl{}
	c := blockCtx(t)
	path := blockFile(t, "a\n")
	dir := filepath.Dir(path)
	s := blockSpec(t, `{"path":"`+path+`","content":"bad","validate":"grep -q ok %s"}`)
	if _, err := impl.Create(c, s, nil); err == nil || !strings.HasPrefix(err.Error(), "validate "+path) {
		t.Fatalf("create: %v", err)
	}
	if got := read(t, path); got != "a\n" || len(tempFiles(t, dir)) != 0 {
		t.Fatalf("file %q, temp files %v", got, tempFiles(t, dir))
	}
	s = blockSpec(t, `{"path":"`+path+`","content":"ok","validate":"grep -q ok %s"}`)
	d, err := impl.Create(c, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Removal writes what validate rejects: nothing is written.
	err = impl.Delete(c, s, state.Owned, d)
	if err == nil || !strings.HasPrefix(err.Error(), "validate "+path) || !strings.HasSuffix(err.Error(), `so that validate accepts what the removal writes, or set lifecycle { on_remove = "forget" }`) {
		t.Fatalf("delete: %v", err)
	}
	if got := read(t, path); got != "a\n"+blockBegin+"ok\n"+blockEnd || len(tempFiles(t, dir)) != 0 {
		t.Fatalf("file %q, temp files %v", got, tempFiles(t, dir))
	}
	// Other errors are not a rejection.
	write(t, path, blockBegin, 0o640)
	if err := impl.Delete(c, s, state.Owned, d); err == nil || strings.Contains(err.Error(), "on_remove") {
		t.Fatalf("delete malformed: %v", err)
	}

	// A file tend created, which removal would leave empty, is deleted:
	// nothing is left in place for validate to check.
	created := filepath.Join(dir, "created.conf")
	sc := blockSpec(t, `{"path":"`+created+`","content":"ok","create":true,"validate":"grep -q ok %s"}`)
	if d, err = impl.Create(c, sc, nil); err != nil || !marked(t, created) {
		t.Fatalf("create: %+v, %v", d, err)
	}
	if err := impl.Delete(c, sc, state.Owned, d); err != nil {
		t.Fatalf("delete created: %v", err)
	}
	if _, err := os.Lstat(created); err == nil || len(tempFiles(t, dir)) != 0 {
		t.Fatalf("created file kept, temp files %v", tempFiles(t, dir))
	}
	// Kept for a resource in the config, the emptied file is validated.
	if d, err = impl.Create(c, sc, nil); err != nil {
		t.Fatal(err)
	}
	kept := &resource.Ctx{BackupDir: t.TempDir(), Managed: map[string]bool{created: true}}
	if err := impl.Delete(kept, sc, state.Owned, d); err == nil || !strings.HasPrefix(err.Error(), "validate "+created) {
		t.Fatalf("delete kept: %v", err)
	}
	if got := read(t, created); got != blockBegin+"ok\n"+blockEnd {
		t.Fatalf("kept file %q", got)
	}
}

func TestFileBlockFollowsSymlinks(t *testing.T) {
	impl := fileBlockImpl{}
	c := blockCtx(t)
	target := blockFile(t, "a\n")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	s := blockOf(t, link, "x", "", "")
	d, err := impl.Create(c, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.Readlink(link); got != target || read(t, target) != "a\n"+blockBegin+"x\n"+blockEnd {
		t.Fatalf("link %q, target %q", got, read(t, target))
	}
	if err := impl.Delete(c, s, state.Owned, d); err != nil || read(t, target) != "a\n" {
		t.Fatalf("delete: %v, %q", err, read(t, target))
	}
	// A dangling link, or a directory, is an error.
	dangling := filepath.Join(t.TempDir(), "dangling")
	os.Symlink(filepath.Join(t.TempDir(), "none"), dangling)
	if _, _, err := impl.Read(c, blockOf(t, dangling, "x", "", "")); err == nil || !strings.Contains(err.Error(), "is a symlink to a missing file") {
		t.Fatalf("dangling: %v", err)
	}
	dir := t.TempDir()
	if _, _, err := impl.Read(c, blockOf(t, dir, "x", "", "")); err == nil || !strings.Contains(err.Error(), "is not a regular file") {
		t.Fatalf("directory: %v", err)
	}
	// The file a link leads to deleted since the block went in: removal has
	// nothing to undo, and leaves the link.
	gone := filepath.Join(t.TempDir(), "gone")
	write(t, gone, "a\n", 0o644)
	glink := filepath.Join(t.TempDir(), "glink")
	if err := os.Symlink(gone, glink); err != nil {
		t.Fatal(err)
	}
	gs := blockOf(t, glink, "x", "", "")
	if d, err = impl.Create(c, gs, nil); err != nil {
		t.Fatal(err)
	}
	os.Remove(gone)
	for range 2 {
		if err := impl.Delete(c, gs, state.Owned, d); err != nil {
			t.Fatalf("delete through a dangling link: %v", err)
		}
	}
	if _, err := os.Lstat(glink); err != nil {
		t.Fatalf("link: %v", err)
	}
	// Nor through a directory that is gone.
	if err := impl.Delete(c, blockOf(t, filepath.Join(gone, "x"), "x", "", ""), state.Owned, d); err != nil {
		t.Fatalf("missing directory: %v", err)
	}
	if _, ok, err := impl.Read(c, blockOf(t, filepath.Join(dir, "none"), "x", "", "")); ok || err != nil {
		t.Fatalf("missing: %v, %v", ok, err)
	}
}

func TestFileBlockPreview(t *testing.T) {
	impl := fileBlockImpl{}
	c := blockCtx(t)
	path := blockFile(t, "a\n")
	pv, err := impl.Preview(c, blockOf(t, path, "x", "", ""))
	if err != nil || !strings.Contains(pv.TextDiff, "+# BEGIN TEND MANAGED BLOCK\n+x\n+# END TEND MANAGED BLOCK\n") || pv.Sensitive {
		t.Fatalf("diff: %+v, %v", pv, err)
	}
	s := blockSpec(t, `{"path":"`+path+`","content":"secret","sensitive":true}`)
	if pv, err := impl.Preview(c, s); err != nil || !pv.Sensitive || pv.TextDiff != "" {
		t.Fatalf("sensitive: %+v, %v", pv, err)
	}
	write(t, path, "a\n"+blockBegin+"x\n"+blockEnd, 0o640)
	if pv, err := impl.Preview(c, blockOf(t, path, "x", "", "")); err != nil || pv != (resource.Preview{}) {
		t.Fatalf("unchanged: %+v, %v", pv, err)
	}
	// The diff holds the block's own lines, never another block's, which
	// may be sensitive.
	write(t, path, "a\n# BEGIN secret\npassword=hunter2\n# END secret\n", 0o640)
	pub := func(content string) *FileBlockSpec {
		return blockSpec(t, `{"path":"`+path+`","marker":"# {mark} public","content":"`+content+`"}`)
	}
	pv, err = impl.Preview(c, pub("port=80"))
	if err != nil || strings.Contains(pv.TextDiff, "hunter2") || !strings.Contains(pv.TextDiff, "\n+# BEGIN public\n+port=80\n+# END public\n") {
		t.Fatalf("create beside a secret: %+v, %v", pv, err)
	}
	if _, err := impl.Create(c, pub("port=80"), nil); err != nil {
		t.Fatal(err)
	}
	pv, err = impl.Preview(c, pub("port=81"))
	if err != nil || strings.Contains(pv.TextDiff, "hunter2") || !strings.HasSuffix(pv.TextDiff, "\n-port=80\n+port=81\n") {
		t.Fatalf("update beside a secret: %+v, %v", pv, err)
	}
	// A file a resource hides, in the config or as last applied, shows no
	// diff, under any of its names: the lines a change removes, or its
	// context, may be the secret.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{path, link} {
		hides := &resource.Ctx{Secret: map[string]bool{}}
		for _, p := range FileBlock.SecretPaths(nil, blockSpec(t, `{"path":"`+secret+`","marker":"# {mark} secret","content":"x","sensitive":true}`)) {
			hides.Secret[p] = true
		}
		for _, s := range []*FileBlockSpec{pub("port=82"), blockSpec(t, `{"path":"`+link+`","marker":"# {mark} public","content":"port=82"}`)} {
			if pv, err := impl.Preview(hides, s); err != nil || !pv.Sensitive || pv.TextDiff != "" {
				t.Fatalf("%s hidden, preview of %s: %+v, %v", secret, s.Path, pv, err)
			}
		}
	}
	// A missing file shows the block alone.
	missing := filepath.Join(t.TempDir(), "new")
	if pv, err := impl.Preview(c, blockOf(t, missing, "x", "", "")); err != nil || !strings.Contains(pv.TextDiff, "+x\n") {
		t.Fatalf("missing: %+v, %v", pv, err)
	}
}
