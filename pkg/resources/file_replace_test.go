package resources

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func decodeFileReplace(t *testing.T, raw string) (*FileReplaceSpec, error) {
	t.Helper()
	spec, err := FileReplace.Decode(json.RawMessage(raw))
	if err != nil {
		return nil, err
	}
	return spec.(*FileReplaceSpec), nil
}

func mustFileReplace(t *testing.T, raw string) *FileReplaceSpec {
	t.Helper()
	s, err := decodeFileReplace(t, raw)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFileReplaceNormalize(t *testing.T) {
	for _, tc := range []struct{ raw, id string }{
		{`{"path":"/etc/ssh/sshd_config","regexp":"^#?PermitRootLogin .*$","replacement":"PermitRootLogin no"}`,
			`/etc/ssh/sshd_config: /^#?PermitRootLogin .*$/ -> "PermitRootLogin no"`},
		{`{"path":"/etc/x","regexp":"^old[^\\n]*\\n","replacement":""}`, `/etc/x: /^old[^\n]*\n/ -> ""`},
		{`{"path":"/etc/x","regexp":"(a)(?P<b>b)","replacement":"$1 ${1} ${b} $b $0 $$ $$1 \\D & '\"/\t"}`,
			`/etc/x: /(a)(?P<b>b)/ -> "$1 ${1} ${b} $b $0 $$ $$1 \\D & '\"/\t"`},
		{`{"path":"/etc/sudoers","regexp":"x","replacement":"y","validate":"visudo -cf %s"}`, `/etc/sudoers: /x/ -> "y"`},
		{`{"path":"/etc/redis.conf","regexp":"^requirepass .*$","replacement":"requirepass s3cret","sensitive":true}`,
			`/etc/redis.conf: /^requirepass .*$/ -> sha256:` + sha256Hex([]byte("requirepass s3cret"))},
	} {
		s, err := decodeFileReplace(t, tc.raw)
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		if id := FileReplace.ID(s); id != tc.id {
			t.Errorf("%s: ID %q, want %q", tc.raw, id, tc.id)
		}
	}

	for _, tc := range []struct{ raw, err string }{
		{`{"path":"etc/x","regexp":"a","replacement":"b"}`, "must be absolute"},
		{`{"path":"/etc/../etc/x","regexp":"a","replacement":"b"}`, "is not clean"},
		{`{"path":"/etc/x","regexp":"","replacement":"b"}`, "regexp must not be empty"},
		{`{"path":"/etc/x","replacement":"b"}`, "regexp must not be empty"},
		{`{"path":"/etc/x","regexp":"(a","replacement":"b"}`, "regexp: error parsing regexp: missing closing ): `(a`"},
		{`{"path":"/etc/x","regexp":"a(?=b)","replacement":"b"}`, "regexp: "},
		{`{"path":"/etc/x","regexp":"(a)","replacement":"$2"}`, `replacement: $2 refers to group "2", which regexp does not have`},
		{`{"path":"/etc/x","regexp":"a","replacement":"b","validate":"true"}`, "validate must contain %s"},
		{`{"path":"/etc/x","regexp":"a","replacement":"pass Xq7$k3LpZ9wR!t","sensitive":true}`, `replacement: a $ in it is not $$ or a reference to a group regexp has (not shown: it is sensitive); write $$ for a literal $`},
	} {
		if _, err := decodeFileReplace(t, tc.raw); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: err = %v, want %q", tc.raw, err, tc.err)
		}
	}
}

// A sensitive replacement with a $ that is no reference, as a generated
// password from env() has, fails without showing any of it: tend validate
// and tend plan print the error.
func TestFileReplaceSensitiveReferenceError(t *testing.T) {
	for _, secret := range []string{"Xq7$k3LpZ9wR!t", "Xq7${k3Lp Z9wR!t", "Xq7$-k3Lp", "Xq7$1k3Lp"} {
		_, err := decodeFileReplace(t, `{"path":"/etc/redis.conf","regexp":"^requirepass (.*)$","replacement":"requirepass `+secret+`","sensitive":true}`)
		if err == nil || strings.Contains(err.Error(), "k3Lp") || strings.Contains(err.Error(), "Xq7") || strings.Contains(err.Error(), "requirepass") {
			t.Errorf("%s: err = %v", secret, err)
		}
	}
}

func TestFileReplaceIDChanges(t *testing.T) {
	base := `{"path":"/etc/x","regexp":"a","replacement":"b"}`
	id := FileReplace.ID(mustFileReplace(t, base))
	for _, raw := range []string{
		`{"path":"/etc/y","regexp":"a","replacement":"b"}`,
		`{"path":"/etc/x","regexp":"a+","replacement":"b"}`,
		`{"path":"/etc/x","regexp":"a","replacement":"c"}`,
		`{"path":"/etc/x","regexp":"a","replacement":"b","sensitive":true}`,
	} {
		if other := FileReplace.ID(mustFileReplace(t, raw)); other == id {
			t.Errorf("%s: same ID %q", raw, id)
		}
	}
	if FileReplace.ID(mustFileReplace(t, `{"path":"/etc/x","regexp":"a","replacement":"b","validate":"test -s %s"}`)) != id {
		t.Error("validate changed the ID")
	}
	sensitive := FileReplace.ID(mustFileReplace(t, `{"path":"/etc/x","regexp":"a","replacement":"hunter2","sensitive":true}`))
	if !regexp.MustCompile(`-> sha256:[0-9a-f]{64}$`).MatchString(sensitive) || strings.Contains(sensitive, "hunter2") {
		t.Errorf("sensitive ID %q", sensitive)
	}
}

// Two decodes of one spec are equal, compiled regexp included: drift
// under the stored spec relies on it.
func TestFileReplaceSpecsCompareEqual(t *testing.T) {
	raw := `{"path":"/etc/x","regexp":"^(?P<k>a)=.*$","replacement":"${k}=1"}`
	if a, b := mustFileReplace(t, raw), mustFileReplace(t, raw); !reflect.DeepEqual(a, b) {
		t.Fatal("two decodes differ")
	}
}

func TestFileReplaceReferences(t *testing.T) {
	re := regexp.MustCompile(`(?m)^(?P<key>\w+)=(.*)$`)
	for _, repl := range []string{"", "x", "$1", "${1}", "$2", "${key}", "$key", "$0", "$$", "$$1", "$$$1", "a$1-${2}b", "${1}_old", "$1 x", "$key.x", "100$$"} {
		if err := checkReplacement(re, repl); err != nil {
			t.Errorf("%q: %v", repl, err)
		}
	}
	for _, tc := range []struct{ repl, err string }{
		{"$3", `$3 refers to group "3", which regexp does not have; write $$ for a literal $`},
		{"$1_old", `$1_old refers to group "1_old", which regexp does not have; write ${1}_old (in HCL $${1}_old), or $$ for a literal $`},
		{"${2x}", `${2x} refers to group "2x", which regexp does not have; write ${2}x (in HCL $${2}x)`},
		{"$PATH", `$PATH refers to group "PATH", which regexp does not have; write $$ for a literal $`},
		{"$keys", `$keys refers to group "keys"`},
		{"$01", `$01 refers to group "01", which regexp does not have; write ${0}1`},
		{"$1é", `$1é refers to group "1é"`},
		{"$", `"$" is not a group reference: write $1, ${1} or ${name} for a group, or $$ for a literal $`},
		{"a $ b", `"$ " is not a group reference`},
		{"${", `"${" is not a group reference`},
		{"${}", `"${}" is not a group reference`},
		{"${a b}", `"${a b}" is not a group reference`},
		{"${1", `"${1" is not a group reference`},
		{"$-", `"$-" is not a group reference`},
		{"$$$", `"$" is not a group reference`},
	} {
		if err := checkReplacement(re, tc.repl); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q: err = %v, want %q", tc.repl, err, tc.err)
		}
	}
	// A group with a leading zero in its name is a name, as regexp.Expand
	// reads it.
	if err := checkReplacement(regexp.MustCompile(`(?P<01>a)`), "$01"); err != nil {
		t.Error(err)
	}
}

func TestReplaceAll(t *testing.T) {
	const sshd = "Port 22\n#PermitRootLogin prohibit-password\nPasswordAuthentication yes\n"
	for _, tc := range []struct {
		name, re, repl, in, out string
		pending                 int
	}{
		{"sshd", `^#?PermitRootLogin .*$`, "PermitRootLogin no", sshd, "Port 22\nPermitRootLogin no\nPasswordAuthentication yes\n", 1},
		{"converged", `^#?PermitRootLogin .*$`, "PermitRootLogin no", "Port 22\nPermitRootLogin no\n", "Port 22\nPermitRootLogin no\n", 0},
		{"no match", `^Banner .*$`, "Banner none", sshd, sshd, 0},
		{"empty file", `^a$`, "b", "", "", 0},
		{"equal to their expansion", `^(\w+) (yes|no)$`, "$1 $2", "a yes\nb no\n", "a yes\nb no\n", 0},
		{"several per line", `o`, "0", "foo boo\nno\n", "f00 b00\nn0\n", 5},
		{"only some differ", `^(\w+)=\d+$`, "${1}=1", "a=1\nb=2\nc=1\nd=3\n", "a=1\nb=1\nc=1\nd=1\n", 2},
		{"named groups", `^(?P<k>\w+) *= *(?P<v>.*)$`, "${k} = ${v}", "a=1\nb = 2\n", "a = 1\nb = 2\n", 1},
		{"(?s) across lines", `(?s)\[a\]\n.*?\n\[b\]`, "[a]\n[b]", "[a]\nx\ny\n[b]\nz\n", "[a]\n[b]\nz\n", 1},
		{"deletes lines", `^old\.host[^\n]*\n`, "", "a\nold.host x\nb\nold.host y\n", "a\nb\n", 2},
		{"section key", `(?s)(\[mysqld\][^\[]*?)^bind-address.*?$`, "${1}bind-address = 0.0.0.0",
			"[client]\nbind-address = 1.1.1.1\n[mysqld]\nport = 1\nbind-address = 127.0.0.1\n",
			"[client]\nbind-address = 1.1.1.1\n[mysqld]\nport = 1\nbind-address = 0.0.0.0\n", 1},
		{"literal & and backslash", `x`, `a&\1$$`, "x\n", `a&\1$` + "\n", 1},
		{"case-insensitive", `(?i)^permitrootlogin .*$`, "PermitRootLogin no", "PERMITROOTLOGIN yes\n", "PermitRootLogin no\n", 1},
		{"CRLF: .* takes the \\r", `^PermitRootLogin .*$`, "PermitRootLogin no", "PermitRootLogin yes\r\nX\r\n", "PermitRootLogin no\nX\r\n", 1},
		{"CRLF kept", `^PermitRootLogin [^\r\n]*`, "PermitRootLogin no", "PermitRootLogin yes\r\nX\r\n", "PermitRootLogin no\r\nX\r\n", 1},
		{"not UTF-8", `(?m)^a=.*$`, "a=2", "a=\xff\x00\n", "a=2\n", 1},
	} {
		out, pending, err := replaceAll(regexp.MustCompile("(?m)"+tc.re), tc.repl, []byte(tc.in), false)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if string(out) != tc.out || pending != tc.pending {
			t.Errorf("%s: got %q, %d; want %q, %d", tc.name, out, pending, tc.out, tc.pending)
		}
	}

	for _, tc := range []struct{ name, re, repl, in, err string }{
		{"quotes every run", `^(.+)$`, `"$1"`, "abc\n", `replacing again would turn "\"abc\"" into "\"\"abc\"\"": make regexp stop matching the text it writes`},
		{"whole file", `^([\S\s]+)$`, `"$1"`, "abc", `replacing again would turn`},
		{"adds a line every run", `^(?P<dctv>ListenAddress[ ]+)(?P<host>[^\n]+)$`, "#${dctv}${host}\n${dctv}0.0.0.0", "ListenAddress 1.2.3.4\n",
			`replacing again would turn "ListenAddress 0.0.0.0" into "#ListenAddress 0.0.0.0\nListenAddress 0.0.0.0"`},
		{"empty matches", `x*`, "-", "ab", `replacing again would turn "" into "-"`},
	} {
		if _, _, err := replaceAll(regexp.MustCompile("(?m)"+tc.re), tc.repl, []byte(tc.in), false); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
		}
	}
	// A sensitive replacement keeps its text out of the error.
	_, _, err := replaceAll(regexp.MustCompile(`(?m)^(.+)$`), `"$1"`, []byte("hunter2\n"), true)
	if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "replacing again would change the text it writes") {
		t.Errorf("sensitive: err = %v", err)
	}
}

func TestFileReplaceReadAndPreview(t *testing.T) {
	c := &resource.Ctx{}
	dir := t.TempDir()
	path := filepath.Join(dir, "sshd_config")
	s := mustFileReplace(t, `{"path":"`+path+`","regexp":"^#?PermitRootLogin .*$","replacement":"PermitRootLogin no"}`)

	if _, ok, err := FileReplace.Read(c, s); ok || err != nil {
		t.Fatalf("missing file: ok %v, err %v", ok, err)
	}
	if pv, err := FileReplace.Preview(c, s); err != nil || !reflect.DeepEqual(pv, resource.Preview{}) {
		t.Fatalf("missing file: preview %+v, %v", pv, err)
	}
	if err := os.WriteFile(path, []byte("#PermitRootLogin yes\nPermitRootLogin yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o, ok, err := FileReplace.Read(c, s)
	if err != nil || !ok || o["pending"] != float64(2) {
		t.Fatalf("read: %v %v %v", o, ok, err)
	}
	if d, _ := FileReplace.Desired(c, s); d["pending"] != float64(0) {
		t.Fatalf("desired: %v", d)
	}
	pv, err := FileReplace.Preview(c, s)
	if err != nil || !strings.Contains(pv.TextDiff, "-#PermitRootLogin yes\n") || !strings.Contains(pv.TextDiff, "+PermitRootLogin no\n") {
		t.Fatalf("preview: %+v %v", pv, err)
	}
	secret := mustFileReplace(t, `{"path":"`+path+`","regexp":"^#?PermitRootLogin .*$","replacement":"PermitRootLogin no","sensitive":true}`)
	if pv, err := FileReplace.Preview(c, secret); err != nil || !reflect.DeepEqual(pv, resource.Preview{Sensitive: true}) {
		t.Fatalf("sensitive preview: %+v %v", pv, err)
	}
	// A sensitive replacement hides the file, under any of its names, from
	// the plans of every resource that changes it; one that hides the file
	// hides this one's diff too.
	link := filepath.Join(filepath.Dir(path), "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if paths := FileReplace.SecretPaths(c, s); paths != nil {
		t.Fatalf("a plain replacement hides %v", paths)
	}
	viaLink := mustFileReplace(t, `{"path":"`+link+`","regexp":"^#?PermitRootLogin .*$","replacement":"PermitRootLogin no","sensitive":true}`)
	if paths := FileReplace.SecretPaths(c, viaLink); !reflect.DeepEqual(paths, []string{link, path}) {
		t.Fatalf("secret paths: %v", paths)
	}
	hides := &resource.Ctx{Secret: map[string]bool{path: true}}
	if pv, err := FileReplace.Preview(hides, s); err != nil || !reflect.DeepEqual(pv, resource.Preview{Sensitive: true}) {
		t.Fatalf("preview of a hidden file: %+v %v", pv, err)
	}
	// Nor does an error quote what it matched there.
	twice := mustFileReplace(t, `{"path":"`+path+`","regexp":"^PermitRootLogin.*$","replacement":"$0$0"}`)
	if _, _, err := (fileReplaceImpl{}).Read(c, twice); err == nil || !strings.Contains(err.Error(), `"PermitRootLogin`) {
		t.Errorf("error: %v", err)
	}
	if _, _, err := (fileReplaceImpl{}).Read(hides, twice); err == nil || strings.Contains(err.Error(), `"PermitRootLogin`) {
		t.Errorf("error on a hidden file: %v", err)
	}
	if paths, err := FileReplace.ManagedPaths(c, s); err != nil || !reflect.DeepEqual(paths, []string{path}) {
		t.Fatalf("managed paths: %v %v", paths, err)
	}
	if FileReplace.DeletesBeforeReplace() || FileReplace.Triggerable() || FileReplace.ClaimsPath {
		t.Fatal("file_replace does not delete before replacing, is not triggerable and claims no path")
	}

	// Not converging fails the read, so the plan.
	loop := mustFileReplace(t, `{"path":"`+path+`","regexp":"^(.+)$","replacement":"\"$1\""}`)
	if _, _, err := FileReplace.Read(c, loop); err == nil || !strings.HasPrefix(err.Error(), path+": replacing again") {
		t.Fatalf("not converging: %v", err)
	}

	// A directory and a dangling link fail.
	for _, p := range []string{dir, filepath.Join(dir, "dangling")} {
		if p != dir {
			os.Symlink(filepath.Join(dir, "nowhere"), p)
		}
		s := mustFileReplace(t, `{"path":"`+p+`","regexp":"a","replacement":"b"}`)
		if _, _, err := FileReplace.Read(c, s); err == nil {
			t.Errorf("%s: read did not fail", p)
		}
	}
}

func TestFileReplaceCreateUpdateDelete(t *testing.T) {
	c := &resource.Ctx{}
	path := filepath.Join(t.TempDir(), "sshd_config")
	write(t, path, "Port 22\n#PermitRootLogin prohibit-password\nUsePAM yes", 0o640)
	s := mustFileReplace(t, `{"path":"`+path+`","regexp":"^#?PermitRootLogin .*$","replacement":"PermitRootLogin no"}`)
	if !FileReplace.IsSetting(c, s) {
		t.Fatal("not a setting")
	}
	content := func(want string) {
		t.Helper()
		if got := read(t, path); got != want {
			t.Fatalf("file %q, want %q", got, want)
		}
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
			t.Fatalf("mode %v", fi.Mode())
		}
	}

	d, err := fileReplaceImpl{}.Create(c, s, &fileReplaceObserved{Pending: 1})
	if err != nil {
		t.Fatal(err)
	}
	content("Port 22\nPermitRootLogin no\nUsePAM yes")

	// What comes back is replaced again.
	write(t, path, "Port 22\nPermitRootLogin no\nPermitRootLogin yes\n", 0o640)
	if err := (fileReplaceImpl{}).Update(c, s, fileReplaceObserved{Pending: 1}, d); err != nil {
		t.Fatal(err)
	}
	content("Port 22\nPermitRootLogin no\nPermitRootLogin no\n")

	if err := (fileReplaceImpl{}).Delete(c, s, d); err != nil {
		t.Fatal(err)
	}
	content("Port 22\nPermitRootLogin no\nPermitRootLogin no\n")

	os.Remove(path)
	if err := (fileReplaceImpl{}).Delete(c, s, d); err != nil {
		t.Fatalf("delete with the file gone: %v", err)
	}
	if _, err := (fileReplaceImpl{}).Create(c, s, nil); err == nil || err.Error() != path+" does not exist: make the resource that provides it run first (depends_on)" {
		t.Fatalf("missing file: %v", err)
	}
}

func TestFileReplaceValidate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conf")
	write(t, path, "a=1\nb=1\n", 0o644)
	s := mustFileReplace(t, `{"path":"`+path+`","regexp":"^a=1$","replacement":"a=2","validate":"grep -q never %s"}`)
	if _, err := (fileReplaceImpl{}).Create(&resource.Ctx{}, s, &fileReplaceObserved{Pending: 1}); err == nil || !strings.Contains(err.Error(), "validate "+path) {
		t.Fatalf("err = %v", err)
	}
	if got := read(t, path); got != "a=1\nb=1\n" || len(tempFiles(t, dir)) != 0 {
		t.Fatalf("file %q, temp files %v", got, tempFiles(t, dir))
	}
}

func TestFileReplaceFollowsSymlinks(t *testing.T) {
	c := &resource.Ctx{}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target, link := filepath.Join(dir, "target"), filepath.Join(dir, "link")
	write(t, target, "a=1\n", 0o644)
	if err := os.Symlink("target", link); err != nil {
		t.Fatal(err)
	}
	s := mustFileReplace(t, `{"path":"`+link+`","regexp":"^a=1$","replacement":"a=2"}`)
	// A purging directory keeps the link and the file it edits.
	if paths, err := FileReplace.ManagedPaths(c, s); err != nil || !reflect.DeepEqual(paths, []string{link, target}) {
		t.Fatalf("managed paths: %q %v", paths, err)
	}
	if _, err := (fileReplaceImpl{}).Create(c, s, &fileReplaceObserved{Pending: 1}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, target); got != "a=2\n" {
		t.Fatalf("target: %q", got)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("link replaced")
	}
}
