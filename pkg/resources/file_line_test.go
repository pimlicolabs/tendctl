package resources

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func decodeFileLine(t *testing.T, raw string) (*FileLineSpec, error) {
	t.Helper()
	spec, err := FileLine.Decode(json.RawMessage(raw))
	if err != nil {
		return nil, err
	}
	return spec.(*FileLineSpec), nil
}

func TestFileLineNormalize(t *testing.T) {
	for _, tc := range []struct {
		raw string
		id  string
	}{
		{`{"path":"/etc/x","line":"a=1"}`, `/etc/x: "a=1"`},
		{`{"path":"/etc/x","line":"a=1","regexp":""}`, `/etc/x: "a=1"`},
		{`{"path":"/etc/x","line":"say \"hi\"\t$x"}`, `/etc/x: "say \"hi\"\t$x"`},
		{`{"path":"/etc/ssh/sshd_config","line":"PermitRootLogin no","regexp":"^#?PermitRootLogin\\s"}`, `/etc/ssh/sshd_config: /^#?PermitRootLogin\s/`},
		{`{"path":"/etc/x","line":"a=1","regexp":"(?i)^A=","insert_before":"^"}`, `/etc/x: /(?i)^A=/`},
		{`{"path":"/etc/x","line":"a=1","insert_after":"^\\[main\\]","create":true}`, `/etc/x: "a=1"`},
		{`{"path":"/etc/fstab","regexp":"\\sswap\\s","absent":true}`, `/etc/fstab: /\sswap\s/`},
		{`{"path":"/etc/redis.conf","line":"requirepass x","regexp":"^requirepass\\s","sensitive":true}`, `/etc/redis.conf: /^requirepass\s/`},
		{`{"path":"/etc/sudoers","line":"Defaults env_reset","validate":"visudo -cf %s"}`, `/etc/sudoers: "Defaults env_reset"`},
	} {
		s, err := decodeFileLine(t, tc.raw)
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		if id := FileLine.ID(s); id != tc.id {
			t.Errorf("%s: ID %q, want %q", tc.raw, id, tc.id)
		}
	}

	for _, tc := range []struct{ raw, err string }{
		{`{"path":"etc/x","line":"a"}`, "must be absolute"},
		{`{"path":"/etc/../etc/x","line":"a"}`, "is not clean"},
		{`{"path":"/etc/x"}`, "line is required unless absent is set"},
		{`{"path":"/etc/x","line":"a\nb"}`, "line must be one line: use file_block"},
		{`{"path":"/etc/x","line":"a\r"}`, "line must be one line"},
		{`{"path":"/etc/x","line":"a","regexp":"("}`, "regexp: error parsing regexp"},
		{`{"path":"/etc/x","line":"a","regexp":"^b"}`, "regexp must match line"},
		{`{"path":"/etc/x","line":"a","regexp":"a(?=b)"}`, "regexp: "},
		{`{"path":"/etc/x","line":"aa","regexp":"(a)\\1"}`, "regexp: "},
		{`{"path":"/etc/x","line":"a","regexp":"a\\Z"}`, "regexp: "},
		{`{"path":"/etc/x","line":"a","insert_after":"^b","insert_before":"^c"}`, "set insert_after or insert_before, not both"},
		{`{"path":"/etc/x","line":"a","insert_after":"["}`, "insert_after: "},
		{`{"path":"/etc/x","line":"a","insert_before":"["}`, "insert_before: "},
		{`{"path":"/etc/x","absent":true}`, "absent needs regexp"},
		{`{"path":"/etc/x","line":"a","absent":true}`, "absent needs regexp"},
		{`{"path":"/etc/x","regexp":"^a","line":"a","create":true,"absent":true}`, "absent excludes line, create"},
		{`{"path":"/etc/x","regexp":"^a","insert_after":"^b","insert_before":"^c","absent":true}`, "absent excludes insert_after, insert_before"},
		{`{"path":"/etc/x","line":"secret","sensitive":true}`, "sensitive needs regexp"},
		{`{"path":"/etc/x","line":"a","validate":"visudo -cf"}`, "validate must contain %s"},
	} {
		if _, err := decodeFileLine(t, tc.raw); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: err %v, want %q", tc.raw, err, tc.err)
		}
	}
}

// The plan compares a stored spec with the config's after decoding both:
// equal specs, with their compiled regexps, must compare equal.
func TestFileLineSpecsCompareEqual(t *testing.T) {
	raw := `{"path":"/etc/x","line":"a=1","regexp":"^a=","insert_after":"^b"}`
	a, _ := decodeFileLine(t, raw)
	b, _ := decodeFileLine(t, raw)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("two decodes of one spec differ")
	}
}

func TestFileLineRule(t *testing.T) {
	s, _ := decodeFileLine(t, `{"path":"/etc/x","line":"a=1","regexp":"a=","insert_after":"^b"}`)
	r := s.rule()
	if !r.Match("# a=0") || r.Match("b") || *r.Want != "a=1" || r.After == nil || r.Before != nil {
		t.Fatalf("regexp rule: %+v", r)
	}
	s, _ = decodeFileLine(t, `{"path":"/etc/x","line":"a=1"}`)
	if r := s.rule(); !r.Match("a=1") || r.Match("a=1 ") || r.Match("xa=1") {
		t.Fatal("exact mode matches more than the line")
	}
	s, _ = decodeFileLine(t, `{"path":"/etc/x","regexp":"^a=","absent":true}`)
	if r := s.rule(); r.Want != nil || !r.Match("a=1") {
		t.Fatalf("absent rule: %+v", r)
	}
}

var sha256Line = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func TestFileLineReadAndDesired(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conf")
	c := &resource.Ctx{}
	for _, tc := range []struct {
		name    string
		spec    string
		content *string // nil: no file
		exists  bool
		lines   []string
		desired []string
	}{
		{"present, missing file", `"line":"a=1","regexp":"^a="`, nil, false, []string{}, []string{"a=1"}},
		{"present, no match", `"line":"a=1","regexp":"^a="`, ptr("b=1\n"), false, []string{}, []string{"a=1"}},
		{"present, matches", `"line":"a=1","regexp":"^#?a="`, ptr("#a=0\r\nb\na=2"), true, []string{"#a=0", "a=2"}, []string{"a=1"}},
		{"exact, matches", `"line":"a=1"`, ptr("a=1\na=10\na=1\n"), true, []string{"a=1", "a=1"}, []string{"a=1"}},
		{"absent, missing file", `"regexp":"^a=","absent":true`, nil, true, []string{}, []string{}},
		{"absent, no match", `"regexp":"^a=","absent":true`, ptr("b\n"), true, []string{}, []string{}},
		{"absent, matches", `"regexp":"^a=","absent":true`, ptr("a=1\nb\n"), true, []string{"a=1"}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Remove(path)
			if tc.content != nil {
				if err := os.WriteFile(path, []byte(*tc.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			s, err := decodeFileLine(t, `{"path":"`+path+`",`+tc.spec+`}`)
			if err != nil {
				t.Fatal(err)
			}
			o, exists, err := fileLineImpl{}.Read(c, s)
			if err != nil || exists != tc.exists || !reflect.DeepEqual(o.Lines, tc.lines) {
				t.Fatalf("Read: %q %v %v, want %q %v", o.Lines, exists, err, tc.lines, tc.exists)
			}
			d, err := fileLineImpl{}.Desired(c, s)
			if err != nil || !reflect.DeepEqual(d.Lines, tc.desired) {
				t.Fatalf("Desired: %q %v, want %q", d.Lines, err, tc.desired)
			}
			for _, v := range []fileLineObserved{o, d} {
				if raw, _ := json.Marshal(v); strings.Contains(string(raw), "null") {
					t.Fatalf("lines is null: %s", raw)
				}
			}
		})
	}
}

func TestFileLineSensitiveShowsOnlyDigests(t *testing.T) {
	path := filepath.Join(t.TempDir(), "redis.conf")
	if err := os.WriteFile(path, []byte("bind 127.0.0.1\nrequirepass old-secret\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	s, err := decodeFileLine(t, `{"path":"`+path+`","line":"requirepass new-secret","regexp":"^requirepass\\s","sensitive":true}`)
	if err != nil {
		t.Fatal(err)
	}
	c := &resource.Ctx{}
	o, _, _ := fileLineImpl{}.Read(c, s)
	d, _ := fileLineImpl{}.Desired(c, s)
	if len(o.Lines) != 1 || !sha256Line.MatchString(o.Lines[0]) || o.Lines[0] != "sha256:"+sha256Hex([]byte("requirepass old-secret")) {
		t.Fatalf("observed %q", o.Lines)
	}
	if len(d.Lines) != 1 || d.Lines[0] != "sha256:"+sha256Hex([]byte("requirepass new-secret")) {
		t.Fatalf("desired %q", d.Lines)
	}
	pv, err := fileLineImpl{}.Preview(c, s)
	if err != nil || !pv.Sensitive || pv.TextDiff != "" {
		t.Fatalf("preview %+v %v", pv, err)
	}
	if id := FileLine.ID(s); strings.Contains(id, "secret") {
		t.Fatalf("ID shows the line: %s", id)
	}
}

// Lines the last apply observed in clear are shown as digests once
// sensitive is on, through the type the engine sees.
func TestFileLineConceal(t *testing.T) {
	plain, _ := decodeFileLine(t, `{"path":"/etc/x","line":"requirepass a","regexp":"^requirepass\\s"}`)
	hidden, _ := decodeFileLine(t, `{"path":"/etc/x","line":"requirepass a","regexp":"^requirepass\\s","sensitive":true}`)
	observed := map[string]any{"lines": []any{"requirepass a", "requirepass b"}}
	got := FileLine.Conceal(&resource.Ctx{}, plain, hidden, observed)
	want := map[string]any{"lines": []any{"sha256:" + sha256Hex([]byte("requirepass a")), "sha256:" + sha256Hex([]byte("requirepass b"))}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("concealed %v", got)
	}
	// Already digests, or shown in clear by the new spec: unchanged.
	for _, specs := range [][2]*FileLineSpec{{hidden, hidden}, {hidden, plain}, {plain, plain}} {
		if got := FileLine.Conceal(&resource.Ctx{}, specs[0], specs[1], want); !reflect.DeepEqual(got, want) {
			t.Fatalf("from %v to %v: %v", specs[0].Sensitive, specs[1].Sensitive, got)
		}
	}

	// Another resource hides the file: only the config's own line is shown.
	c := &resource.Ctx{Secret: map[string]bool{"/etc/x": true}}
	want = map[string]any{"lines": []any{"requirepass a", "sha256:" + sha256Hex([]byte("requirepass b"))}}
	if got := FileLine.Conceal(c, plain, plain, observed); !reflect.DeepEqual(got, want) {
		t.Fatalf("hidden by another: %v", got)
	}
	if got := FileLine.Conceal(c, hidden, hidden, want); !reflect.DeepEqual(got, want) {
		t.Fatalf("digests changed: %v", got)
	}
}

// The ID of a line found by its text shows its digest once the file is
// hidden and the line leaves the config.
func TestFileLineConcealID(t *testing.T) {
	c := &resource.Ctx{Secret: map[string]bool{"/etc/x": true}}
	rec := func(raw string) *state.Record {
		s, err := decodeFileLine(t, raw)
		if err != nil {
			t.Fatal(err)
		}
		return &state.Record{ID: FileLine.ID(s), Spec: json.RawMessage(raw)}
	}
	text := rec(`{"path":"/etc/x","line":"requirepass a"}`)
	if got, want := FileLine.ConcealID(c, text), "/etc/x: sha256:"+sha256Hex([]byte("requirepass a")); got != want {
		t.Errorf("hidden: %s, want %s", got, want)
	}
	re := rec(`{"path":"/etc/x","line":"requirepass a","regexp":"^requirepass"}`)
	for ctx, r := range map[*resource.Ctx]*state.Record{{}: text, c: re} {
		if got := FileLine.ConcealID(ctx, r); got != r.ID {
			t.Errorf("%s shown as %s", r.ID, got)
		}
	}
}

func TestFileLineCreateUpdateDelete(t *testing.T) {
	dir := t.TempDir()
	c := &resource.Ctx{}
	impl := fileLineImpl{}
	spec := func(path, rest string) *FileLineSpec {
		t.Helper()
		s, err := decodeFileLine(t, `{"path":"`+path+`",`+rest+`}`)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	t.Run("a line it changed stays", func(t *testing.T) {
		path := filepath.Join(dir, "sshd")
		os.WriteFile(path, []byte("#PermitRootLogin prohibit-password\nUsePAM yes\nPermitRootLogin yes\n"), 0o600)
		s := spec(path, `"line":"PermitRootLogin no","regexp":"^#?PermitRootLogin\\s"`)
		d, err := impl.Create(c, s, &fileLineObserved{})
		if err != nil {
			t.Fatal(err)
		}
		if got := read(path); got != "PermitRootLogin no\nUsePAM yes\n" {
			t.Fatalf("converged %q", got)
		}
		if d.Added {
			t.Fatalf("data %+v", d)
		}
		// A duplicate added by hand is deleted.
		os.WriteFile(path, []byte("PermitRootLogin no\nUsePAM yes\nPermitRootLogin yes\n"), 0o600)
		if err := impl.Update(c, s, fileLineObserved{}, d); err != nil {
			t.Fatal(err)
		}
		if got := read(path); got != "PermitRootLogin no\nUsePAM yes\n" {
			t.Fatalf("updated %q", got)
		}
		if err := impl.Delete(c, s, d); err != nil {
			t.Fatal(err)
		}
		if got := read(path); got != "PermitRootLogin no\nUsePAM yes\n" {
			t.Fatalf("removed %q", got)
		}
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", fi.Mode())
		}
	})

	t.Run("a line it added is deleted", func(t *testing.T) {
		path := filepath.Join(dir, "added")
		os.WriteFile(path, []byte("a\nb"), 0o644)
		s := spec(path, `"line":"X=1","regexp":"^X="`)
		d, err := impl.Create(c, s, nil)
		if err != nil || !d.Added || read(path) != "a\nb\nX=1\n" {
			t.Fatalf("%+v %v %q", d, err, read(path))
		}
		// It is the line of the last apply that goes.
		s = spec(path, `"line":"X=2","regexp":"^X="`)
		if err := impl.Update(c, s, fileLineObserved{}, d); err != nil {
			t.Fatal(err)
		}
		// Lines that match and are not it are someone else's.
		os.WriteFile(path, []byte("X=9\na\nb\nX=2\r\nX=20\n"), 0o644)
		for range 2 {
			if err := impl.Delete(c, s, d); err != nil || read(path) != "X=9\na\nb\nX=20\n" {
				t.Fatalf("%v %q", err, read(path))
			}
		}
	})

	t.Run("a line that was there already stays", func(t *testing.T) {
		path := filepath.Join(dir, "found")
		os.WriteFile(path, []byte("a=1\n"), 0o644)
		s := spec(path, `"line":"a=1"`)
		d, err := impl.Create(c, s, &fileLineObserved{})
		if err != nil || d.Added {
			t.Fatalf("%+v %v", d, err)
		}
		if err := impl.Delete(c, s, d); err != nil || read(path) != "a=1\n" {
			t.Fatalf("%v %q", err, read(path))
		}
	})

	t.Run("absent leaves the file as it is", func(t *testing.T) {
		path := filepath.Join(dir, "absent")
		os.WriteFile(path, []byte("a=1\nb\n"), 0o644)
		s := spec(path, `"regexp":"^a=","absent":true`)
		d, err := impl.Create(c, s, &fileLineObserved{})
		if err != nil || d.Added || read(path) != "b\n" {
			t.Fatalf("%+v %v %q", d, err, read(path))
		}
		// Added stays in the record of a line that absent deleted since.
		for _, d := range []fileLineData{d, {Added: true}} {
			if err := impl.Delete(c, s, d); err != nil || read(path) != "b\n" {
				t.Fatalf("%v %q", err, read(path))
			}
		}
	})

	t.Run("a line another file_line keeps stays, and is tend's own there", func(t *testing.T) {
		path := filepath.Join(dir, "shared")
		os.WriteFile(path, []byte("a\n"), 0o644)
		old, by := spec(path, `"line":"x=1"`), spec(path, `"line":"x=1","regexp":"^x="`)
		d, err := impl.Create(&resource.Ctx{}, old, nil)
		if err != nil {
			t.Fatal(err)
		}
		run := &resource.Ctx{Declared: map[string]any{"file_line other": by, "file_line absent": spec(path, `"regexp":"^y","absent":true`)}}
		if err := impl.Delete(run, old, d); err != nil || read(path) != "a\nx=1\n" {
			t.Fatalf("%v %q", err, read(path))
		}
		if d, err = impl.Create(run, by, &fileLineObserved{}); err != nil || !d.Added {
			t.Fatalf("%+v %v", d, err)
		}
		// Only one that finds the line, in the same file, counts.
		other := &resource.Ctx{Declared: map[string]any{
			"file_line line": spec(path, `"line":"x=2"`),
			"file_line path": spec(filepath.Join(dir, "elsewhere"), `"line":"x=1"`),
		}}
		if err := impl.Delete(other, by, d); err != nil || read(path) != "a\n" {
			t.Fatalf("%v %q", err, read(path))
		}
	})

	t.Run("missing file without create", func(t *testing.T) {
		path := filepath.Join(dir, "missing")
		_, err := impl.Create(c, spec(path, `"line":"a=1"`), nil)
		if err == nil || !strings.Contains(err.Error(), "does not exist: set create = true") {
			t.Fatalf("err %v", err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("file created")
		}
	})

	t.Run("missing parent with create", func(t *testing.T) {
		path := filepath.Join(dir, "nodir", "f")
		_, err := impl.Create(c, spec(path, `"line":"a=1","create":true`), nil)
		if err == nil || !strings.Contains(err.Error(), "parent directory "+filepath.Join(dir, "nodir")+" does not exist") {
			t.Fatalf("err %v", err)
		}
	})

	t.Run("a line it added stays for the one that changes it", func(t *testing.T) {
		path := filepath.Join(dir, "successor")
		old := spec(path, `"line":"X=1","regexp":"^X="`)
		next := spec(path, `"line":"X=2","regexp":"^#?X="`)
		for name, tc := range map[string]struct {
			run           *resource.Ctx
			content, left string
			added         bool
		}{
			"the replacement":            {&resource.Ctx{Replacement: next}, "a\nX=1\nb\n", "a\nX=1\nb\n", true},
			"another resource":           {&resource.Ctx{Declared: map[string]any{"file_line next": next}}, "a\nX=1\nb\n", "a\nX=1\nb\n", true},
			"it changes an earlier line": {&resource.Ctx{Replacement: next}, "#X=0\nX=1\nb\n", "#X=0\nb\n", false},
			"the line was changed":       {&resource.Ctx{Replacement: next}, "a\nX=7\nb\n", "a\nX=7\nb\n", true},
			"it was, and not the first":  {&resource.Ctx{Replacement: next}, "#X=0\nX=7\nb\n", "#X=0\nX=7\nb\n", false},
			"the line was deleted":       {&resource.Ctx{Replacement: next}, "a\nb\n", "a\nb\n", true},
			"it matches another line":    {&resource.Ctx{Replacement: spec(path, `"line":"Y=2","regexp":"^Y="`)}, "a\nX=1\nb\n", "a\nb\n", true},
			"it wants the line off":      {&resource.Ctx{Replacement: spec(path, `"regexp":"^X=","absent":true`)}, "a\nX=1\nb\n", "a\nb\n", false},
			"it is about another file":   {&resource.Ctx{Replacement: spec(path+"2", `"line":"X=2","regexp":"^X="`)}, "a\nX=1\nb\n", "a\nb\n", true},
			"it is of another type":      {&resource.Ctx{Replacement: &FileSpec{Path: path}}, "a\nX=1\nb\n", "a\nb\n", true},
		} {
			os.WriteFile(path, []byte(tc.content), 0o644)
			os.WriteFile(path+"2", []byte("a\n"), 0o644)
			if err := impl.Delete(tc.run, old, fileLineData{Added: true}); err != nil || read(path) != tc.left {
				t.Errorf("%s: %v, left %q, want %q", name, err, read(path), tc.left)
			}
			if stays := len(*keptLines(tc.run)) > 0; tc.run.Left != stays {
				t.Errorf("%s: Left %v, kept %v", name, tc.run.Left, *keptLines(tc.run))
			}
			s, ok := tc.run.Replacement.(*FileLineSpec)
			if !ok {
				s = next
			}
			if d, err := impl.Create(tc.run, s, nil); err != nil || d.Added != tc.added {
				t.Errorf("%s: created with %+v, %v", name, d, err)
			}
		}
	})

	t.Run("absent on a missing file", func(t *testing.T) {
		path := filepath.Join(dir, "missing-absent")
		s := spec(path, `"regexp":"^a=","absent":true`)
		d, err := impl.Create(c, s, &fileLineObserved{})
		if err != nil || d.Added {
			t.Fatalf("%+v %v", d, err)
		}
		if err := impl.Delete(c, s, d); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("file created")
		}
	})

	t.Run("created file emptied is deleted", func(t *testing.T) {
		path := filepath.Join(dir, "created")
		s := spec(path, `"line":"a=1","create":true`)
		d, err := impl.Create(c, s, nil)
		if err != nil {
			t.Fatalf("%+v %v", d, err)
		}
		if got := read(path); got != "a=1\n" {
			t.Fatalf("created %q", got)
		}
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o644 {
			t.Fatalf("mode %v", fi.Mode())
		}
		if err := impl.Delete(c, s, d); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("emptied file kept")
		}
		// A missing file is nothing to do.
		if err := impl.Delete(c, s, d); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("created file emptied but managed by a resource in the config is kept", func(t *testing.T) {
		// The replacement of a resource whose regexp changed: the file
		// keeps what it got since it was created.
		path := filepath.Join(dir, "created-replaced")
		s := spec(path, `"line":"a=1","regexp":"^a=","create":true`)
		d, err := impl.Create(c, s, nil)
		if err != nil {
			t.Fatalf("%+v %v", d, err)
		}
		os.Chmod(path, 0o600)
		managed := &resource.Ctx{Managed: map[string]bool{path: true}}
		if err := impl.Delete(managed, s, d); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(path)
		if err != nil || fi.Size() != 0 || fi.Mode().Perm() != 0o600 {
			t.Fatalf("kept file: %v %v", fi, err)
		}
	})

	t.Run("created file emptied by others is deleted without a line of its own", func(t *testing.T) {
		path := filepath.Join(dir, "created-absent")
		if _, err := impl.Create(c, spec(path, `"line":"a=1","create":true`), nil); err != nil {
			t.Fatal(err)
		}
		absent := spec(path, `"regexp":"^b=","absent":true`)
		if err := impl.Delete(c, absent, fileLineData{}); err != nil || read(path) != "a=1\n" {
			t.Fatalf("%v %q", err, read(path))
		}
		os.Truncate(path, 0)
		if err := impl.Delete(c, absent, fileLineData{}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("emptied file kept")
		}
	})

	t.Run("created file with other lines is kept", func(t *testing.T) {
		path := filepath.Join(dir, "created-shared")
		s := spec(path, `"line":"a=1","create":true`)
		d, err := impl.Create(c, s, nil)
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(path, []byte("a=1\nb=2\n"), 0o644)
		if err := impl.Delete(c, s, d); err != nil {
			t.Fatal(err)
		}
		if got := read(path); got != "b=2\n" {
			t.Fatalf("kept %q", got)
		}
	})

	t.Run("validate rejects", func(t *testing.T) {
		path := filepath.Join(dir, "validated")
		os.WriteFile(path, []byte("ok\n"), 0o644)
		s := spec(path, `"line":"bad","validate":"! grep -q bad %s"`)
		if _, err := impl.Create(c, s, nil); err == nil || !strings.Contains(err.Error(), "validate") {
			t.Fatalf("err %v", err)
		}
		if got := read(path); got != "ok\n" {
			t.Fatalf("written %q", got)
		}
		// Delete validates what it writes too.
		os.WriteFile(path, []byte("ok\nbad\n"), 0o644)
		s = spec(path, `"line":"bad","validate":"grep -q bad %s"`)
		err := impl.Delete(c, s, fileLineData{Added: true})
		if err == nil || !strings.HasSuffix(err.Error(), `or forget it (on_remove = "forget")`) {
			t.Fatalf("err %v", err)
		}
		if got := read(path); got != "ok\nbad\n" {
			t.Fatalf("written %q", got)
		}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tend-") {
				t.Fatalf("temp file left: %s", e.Name())
			}
		}
	})

	t.Run("symlink is followed", func(t *testing.T) {
		target := filepath.Join(dir, "target")
		link := filepath.Join(dir, "link")
		os.WriteFile(target, []byte("b\n"), 0o644)
		os.Symlink(target, link)
		s := spec(link, `"line":"a=1","regexp":"^a="`)
		d, err := impl.Create(c, s, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := read(target); got != "b\na=1\n" {
			t.Fatalf("target %q", got)
		}
		if err := impl.Delete(c, s, d); err != nil {
			t.Fatal(err)
		}
		if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 || read(target) != "b\n" {
			t.Fatalf("link replaced, or target %q", read(target))
		}
	})
}

// A file a sensitive file_line keeps a line in shows no diff in any plan,
// whichever resource changes it, under any of its names.
func TestFileLineHiddenFileShowsNoDiff(t *testing.T) {
	dir := t.TempDir()
	path, link := filepath.Join(dir, "redis.conf"), filepath.Join(dir, "link.conf")
	if err := os.WriteFile(path, []byte("bind 127.0.0.1\nport 6379\nrequirepass s3cret\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("redis.conf", link); err != nil {
		t.Fatal(err)
	}
	secret := func(at string) *resource.Ctx {
		s, err := decodeFileLine(t, `{"path":"`+at+`","regexp":"^requirepass\\s","line":"requirepass s3cret","sensitive":true}`)
		if err != nil {
			t.Fatal(err)
		}
		c := &resource.Ctx{Secret: map[string]bool{}}
		for _, p := range FileLine.SecretPaths(c, s) {
			c.Secret[p] = true
		}
		return c
	}
	port := func(at string) *FileLineSpec {
		s, err := decodeFileLine(t, `{"path":"`+at+`","regexp":"^port\\s","line":"port 6380"}`)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if pv, err := FileLine.Preview(&resource.Ctx{}, port(path)); err != nil || !strings.Contains(pv.TextDiff, "+port 6380") || pv.Sensitive {
		t.Fatalf("nothing hidden: %+v %v", pv, err)
	}
	for _, names := range [][2]string{{path, path}, {link, path}, {path, link}} {
		pv, err := FileLine.Preview(secret(names[0]), port(names[1]))
		if err != nil || !pv.Sensitive || pv.TextDiff != "" {
			t.Fatalf("sensitive line at %s, another at %s: %+v %v", names[0], names[1], pv, err)
		}
	}
	if paths := FileLine.SecretPaths(&resource.Ctx{}, port(path)); paths != nil {
		t.Fatalf("a plain line hides %v", paths)
	}
}

// What validate prints when it rejects a removal is not in the error while a
// resource hides the file, also once its path leads to another file.
func TestFileEditsRemovalHidesTheFile(t *testing.T) {
	for typ, text := range map[*resource.Type]string{
		FileLine:  `"line":"pass=s3cret","regexp":"^pass="`,
		FileBlock: `"content":"pass=s3cret"`,
	} {
		for _, moved := range []bool{false, true} {
			dir := t.TempDir()
			mkTree(t, dir, "a/conf", "b/conf", "current>a")
			current := filepath.Join(dir, "current")
			// validate rejects the file without what is removed.
			raw := json.RawMessage(`{"path":"` + current + `/conf",` + text + `,"sensitive":true,"validate":"cat %s; grep -q s3cret %s"}`)
			spec, err := typ.Decode(raw)
			if err != nil {
				t.Fatal(err)
			}
			data, _, err := typ.Create(&resource.Ctx{}, spec)
			if err != nil {
				t.Fatal(err)
			}
			if moved {
				os.Remove(current)
				mkTree(t, dir, "current>b")
			}
			for by, paths := range map[string][]string{
				"itself":               typ.SecretPaths(&resource.Ctx{}, spec),
				"another, by its name": {filepath.Join(dir, "a/conf")},
			} {
				c := &resource.Ctx{Secret: map[string]bool{}}
				for _, p := range paths {
					c.Secret[p] = true
				}
				// a/conf holds its own name.
				err = typ.Delete(c, &state.Record{Spec: raw, Data: data})
				if err == nil || strings.Contains(err.Error(), "\na/conf") || !strings.Contains(err.Error(), "exit status 1 (output hidden)") || !strings.Contains(err.Error(), "nothing was written") {
					t.Errorf("%s hidden by %s, link moved %v: %v", typ.Name, by, moved, err)
				}
			}
		}
	}
}

// A line is in the file a link leads to: the link, and that file under its
// own name, are kept from a purging directory.
func TestFileLineManagedPathsFollowLinks(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(root, "real.conf")
	link := filepath.Join(root, "link.conf")
	if err := os.WriteFile(real, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{real: real, link: link + " " + real} {
		raw := `{"path":"` + path + `","line":"a=1"}`
		spec, err := FileLine.Decode(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		if paths, err := FileLine.ManagedPaths(nil, spec); err != nil || strings.Join(paths, " ") != want {
			t.Errorf("managed paths of %s: %v, %v", path, paths, err)
		}
	}
}

// Any line that matches is only a value the file has: file_line is always a
// setting.
func TestFileLineIsASetting(t *testing.T) {
	for _, raw := range []string{`{"path":"/etc/x","line":"a=1"}`, `{"path":"/etc/x","regexp":"^a=","absent":true}`} {
		s, err := decodeFileLine(t, raw)
		if err != nil {
			t.Fatal(err)
		}
		if !FileLine.IsSetting(nil, s) {
			t.Errorf("%s is not a setting", raw)
		}
	}
}

// Removal finds nothing to do when the directory the file was in is gone,
// or is a file by now.
func TestFileLineAndBlockDeleteWithoutTheirDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	c := &resource.Ctx{}
	for _, path := range []string{filepath.Join(dir, "gone", "x.conf"), filepath.Join(dir, "file", "x.conf")} {
		s, err := decodeFileLine(t, `{"path":"`+path+`","line":"a=1"}`)
		if err != nil {
			t.Fatal(err)
		}
		if err := (fileLineImpl{}).Delete(c, s, fileLineData{Added: true}); err != nil {
			t.Errorf("file_line %s: %v", path, err)
		}
		if err := (fileBlockImpl{}).Delete(c, blockOf(t, path, "x", "", ""), placed{}); err != nil {
			t.Errorf("file_block %s: %v", path, err)
		}
	}
}

// retarget makes a resource in a file reached through a link, in release a,
// moves the link to release b, whose file holds inB, and removes the
// resource: a's file is then as it was, inA, and b's holds wantB. With inA
// "", a has no file at first where only a directory on the way is a link, and
// none in the end.
func retarget(t *testing.T, inA string, create func(path string) (remove func()), inB, wantB string) {
	t.Helper()
	for name, link := range map[string]struct{ at, a, b, path string }{
		"a directory on the way": {"current", "a", "b", "current/app.ini"},
		"the file itself":        {"app.ini", "a/app.ini", "b/app.ini", "app.ini"},
	} {
		dir := t.TempDir()
		for _, r := range []string{"a", "b"} {
			if err := os.Mkdir(filepath.Join(dir, r), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		a, b := filepath.Join(dir, "a/app.ini"), filepath.Join(dir, "b/app.ini")
		write(t, b, inB, 0o644)
		// A missing file is made only where no link leads to it.
		made := inA == "" && name == "a directory on the way"
		if !made {
			write(t, a, inA, 0o644)
		}
		at := filepath.Join(dir, link.at)
		if err := os.Symlink(link.a, at); err != nil {
			t.Fatal(err)
		}
		remove := create(filepath.Join(dir, link.path))
		if read(t, a) == inA {
			t.Fatalf("%s: a unchanged", name)
		}
		if err := os.Remove(at); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(link.b, at); err != nil {
			t.Fatal(err)
		}
		remove()
		if made {
			if _, err := os.Lstat(a); err == nil {
				t.Errorf("%s: left the file it made in a: %q", name, read(t, a))
			}
		} else if got := read(t, a); got != inA {
			t.Errorf("%s: a holds %q, want %q", name, got, inA)
		}
		if got := read(t, b); got != wantB {
			t.Errorf("%s: b holds %q, want %q", name, got, wantB)
		}
	}
}

// A line is deleted from the file it was added to, not from the one the path
// leads to since, whose own line it can be.
func TestFileLineDeleteAfterRetarget(t *testing.T) {
	impl := fileLineImpl{}
	c := &resource.Ctx{Log: func(string) {}}
	for _, inA := range []string{"other=1\n", ""} {
		retarget(t, inA, func(path string) func() {
			s := &FileLineSpec{Path: path, Line: "log=warn", Regexp: "^log=", Create: true}
			if err := s.Normalize(); err != nil {
				t.Fatal(err)
			}
			d, err := impl.Create(c, s, nil)
			if err != nil {
				t.Fatal(err)
			}
			return func() {
				if err := impl.Update(c, s, fileLineObserved{}, d); err != nil {
					t.Fatal(err)
				}
				if err := impl.Delete(c, s, d); err != nil {
					t.Fatal(err)
				}
			}
		}, "log=info\n", "log=warn\n")
	}
}

// The file that Create edited is recorded, also when the link that led there
// is moved while validate runs.
func TestFileEditsRecordTheFileTheyEdited(t *testing.T) {
	dir := t.TempDir()
	c := &resource.Ctx{Log: func(string) {}}
	path, current := filepath.Join(dir, "current", "f"), filepath.Join(dir, "current")
	validate := "test -e %s && ln -sfn b " + current
	line := &FileLineSpec{Path: path, Line: "x=1", Validate: validate}
	block := &FileBlockSpec{Path: path, Content: "x=1", Validate: validate}
	for name, k := range map[string]struct {
		create func() (placed, error)
		remove func(placed) error
	}{
		"file_line": {
			func() (placed, error) { d, err := fileLineImpl{}.Create(c, line, nil); return d.placed, err },
			func(d placed) error { return fileLineImpl{}.Delete(c, line, fileLineData{placed: d, Added: true}) },
		},
		"file_block": {
			func() (placed, error) { return fileBlockImpl{}.Create(c, block, nil) },
			func(d placed) error { return fileBlockImpl{}.Delete(c, block, d) },
		},
	} {
		if err := errors.Join(line.Normalize(), block.Normalize()); err != nil {
			t.Fatal(err)
		}
		os.Remove(current)
		mkTree(t, dir, "a/", "b/", "current>a")
		write(t, filepath.Join(dir, "a", "f"), "a=1\n", 0o644)
		write(t, filepath.Join(dir, "b", "f"), "x=1\n", 0o644)
		d, err := k.create()
		if err != nil || d.At != filepath.Join(dir, "a", "f") {
			t.Errorf("%s: recorded %+v, %v", name, d, err)
		}
		if err := k.remove(d); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if a, b := read(t, filepath.Join(dir, "a", "f")), read(t, filepath.Join(dir, "b", "f")); a != "a=1\n" || b != "x=1\n" {
			t.Errorf("%s: a holds %q, b %q", name, a, b)
		}
	}
}
