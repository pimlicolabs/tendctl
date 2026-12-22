package resources

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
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

func TestRevert(t *testing.T) {
	sshd := regexp.MustCompile(`(?m)^#?PermitRootLogin .*$`)
	const orig = "Port 22\n#PermitRootLogin prohibit-password\nPasswordAuthentication yes\nUsePAM yes\n"
	const mine = "Port 22\nPermitRootLogin no\nPasswordAuthentication yes\nUsePAM yes\n"
	if out, _, _ := replaceAll(sshd, "PermitRootLogin no", []byte(orig), false); string(out) != mine {
		t.Fatalf("mine: %q", out)
	}
	for _, tc := range []struct {
		name, orig, mine, cur, want string
		skipped                     int
	}{
		{"untouched", orig, mine, mine, orig, 0},
		{"edits around it kept", orig, mine,
			"Port 2222\nAddressFamily any\nPermitRootLogin no\nMaxAuthTries 3\nPasswordAuthentication yes\nUsePAM yes\nBanner none\n",
			"Port 2222\nAddressFamily any\n#PermitRootLogin prohibit-password\nMaxAuthTries 3\nPasswordAuthentication yes\nUsePAM yes\nBanner none\n", 0},
		{"neighbours deleted", orig, mine, "PermitRootLogin no\nUsePAM yes\n", "#PermitRootLogin prohibit-password\nUsePAM yes\n", 0},
		{"replaced line edited by hand", orig, mine,
			"Port 22\n# PermitRootLogin no\nPasswordAuthentication yes\nUsePAM yes\n",
			"Port 22\n# PermitRootLogin no\nPasswordAuthentication yes\nUsePAM yes\n", 1},
		{"replaced line deleted by hand", orig, mine, "Port 22\nPasswordAuthentication yes\nUsePAM yes\n", "Port 22\nPasswordAuthentication yes\nUsePAM yes\n", 1},
		{"already put back by hand", orig, mine, orig, orig, 0},
		{"put back by hand, a line added after it", orig, mine,
			"Port 22\n#PermitRootLogin prohibit-password\nMaxAuthTries 3\nPasswordAuthentication yes\nUsePAM yes\n",
			"Port 22\n#PermitRootLogin prohibit-password\nMaxAuthTries 3\nPasswordAuthentication yes\nUsePAM yes\n", 0},
		{"the original added by hand before tend's line", orig, mine,
			"Port 22\n#PermitRootLogin prohibit-password\nPermitRootLogin no\nPasswordAuthentication yes\nUsePAM yes\n",
			"Port 22\n#PermitRootLogin prohibit-password\n#PermitRootLogin prohibit-password\nPasswordAuthentication yes\nUsePAM yes\n", 0},
		{"deleted line back in place", "a\nold.host x\nb\n", "a\nb\n", "a\nb\nc\n", "a\nold.host x\nb\nc\n", 0},
		{"deleted line, insertion at its place", "a\nold.host x\nb\n", "a\nb\n", "a\nnew\nb\n", "a\nnew\nold.host x\nb\n", 0},
		// A deleted line goes back next to a neighbour that is still there;
		// with both changed or gone it has no place, and is left out.
		{"deleted line, both neighbours gone", "a\nold.host x\nb\n", "a\nb\n", "", "", 1},
		{"deleted line, one neighbour deleted", "top=1\n[a]\nx=1\n[b]\ny=2\n", "top=1\n[a]\n[b]\ny=2\n",
			"top=1\n[b]\ny=2\n", "top=1\nx=1\n[b]\ny=2\n", 0},
		{"deleted line, one neighbour edited", "top=1\n[a]\nx=1\n[b]\ny=2\n", "top=1\n[a]\n[b]\ny=2\n",
			"top=1\n[A]\n[b]\ny=2\n", "top=1\n[A]\nx=1\n[b]\ny=2\n", 0},
		{"deleted line, both neighbours edited", "top=1\n[a]\nx=1\n[b]\ny=2\n", "top=1\n[a]\n[b]\ny=2\n",
			"top=1\n[A]\n[B]\ny=2\n", "top=1\n[A]\n[B]\ny=2\n", 1},
		{"deleted line, its section deleted", "[A]\na=1\n[B]\nport=80\ndebug=true\ncolor=1\n[C]\nc=1\n", "[A]\na=1\n[B]\nport=80\ncolor=1\n[C]\nc=1\n",
			"[A]\na=1\n[C]\nc=1\n", "[A]\na=1\n[C]\nc=1\n", 1},
		{"line inserted among lines tend wrote", "start\nhost a\nport b\nend\n", "start\nhost:\n  a\nport:\n  b\nend\n",
			"start\nhost:\n  a\nmine=1\nport:\n  b\nend\n", "start\nhost:\n  a\nmine=1\nport:\n  b\nend\n", 1},
		{"line inserted among lines tend added", "x\n", "x\nn1\nn2\n", "x\nn1\nmine\nn2\n", "x\nn1\nmine\nn2\n", 1},
		{"line inserted between two lines tend replaced", "a=1\nb=1\n", "a=2\nb=2\n", "a=2\nmine\nb=2\n", "a=1\nmine\nb=1\n", 0},
		{"(?s) match", "[a]\nx\ny\n[b]\nz\n", "[a]\n[b]\nz\n", "[a]\n[b]\nz\nw\n", "[a]\nx\ny\n[b]\nz\nw\n", 0},
		{"one of two adjacent lines changed",
			"deb http://deb.debian.org/debian trixie main\ndeb-src http://deb.debian.org/debian trixie main\n",
			"deb http://mirror/debian trixie main\ndeb-src http://mirror/debian trixie main\n",
			"deb http://mirror/debian trixie main\n# deb-src http://mirror/debian trixie main\n",
			"deb http://deb.debian.org/debian trixie main\n# deb-src http://mirror/debian trixie main\n", 1},
		{"one line became two", "a b\n", "a\nb\n", "a\nb\nc\n", "a b\nc\n", 0},
		{"no final newline", "x=1", "x=2", "x=2", "x=1", 0},
		// A last line without a line break is the same line once a line
		// break follows it, as an editor adds one when it saves.
		{"final line break added by an editor", "a=1\nPermitRootLogin yes", "a=1\nPermitRootLogin no",
			"a=1\nPermitRootLogin no\n", "a=1\nPermitRootLogin yes\n", 0},
		{"line appended after a last line without line break", "a=1\nPermitRootLogin yes", "a=1\nPermitRootLogin no",
			"a=1\nPermitRootLogin no\nBanner none\n", "a=1\nPermitRootLogin yes\nBanner none\n", 0},
		{"line appended, still without final line break", "a=1\nPermitRootLogin yes", "a=1\nPermitRootLogin no",
			"a=1\nPermitRootLogin no\nBanner none", "a=1\nPermitRootLogin yes\nBanner none", 0},
		{"final line break removed by hand", "a=1\nb=1\n", "a=1\nb=2\n", "a=1\nb=2", "a=1\nb=1", 0},
		{"final line break tend removed", "a\nb\n", "a\nb", "a\nb", "a\nb\n", 0},
		{"final line break tend removed, added back by hand", "a\nb\n", "a\nb", "a\nb\n", "a\nb\n", 0},
		{"final line break tend added", "a\nb", "a\nb\n", "a\nb\n", "a\nb", 0},
		{"last line edited into text that starts with the original", "x\na=1", "x\na=2", "x\na=10", "x\na=10", 1},
		{"line edited into text that starts with the original", "a=1\nx\n", "a=2\nx\n", "a=10\nx\n", "a=10\nx\n", 1},
		{"whole file without line break, emptied by tend", "x", "", "", "x", 0},
		{"file emptied", orig, mine, "", "", 1},
	} {
		out, skipped, err := revert([]byte(tc.orig), []byte(tc.mine), []byte(tc.cur))
		if err != nil || string(out) != tc.want || len(skipped) != tc.skipped {
			t.Errorf("%s: got %q, %d skipped, %v; want %q, %d", tc.name, out, len(skipped), err, tc.want, tc.skipped)
		}
		// Reverting twice equals reverting once.
		if again, _, _ := revert([]byte(tc.orig), []byte(tc.mine), out); string(again) != string(out) {
			t.Errorf("%s: again: %q, want %q", tc.name, again, out)
		}
	}
}

// A removal takes time linear in the lines tend replaced: an ad-block
// hosts file of 100000 lines, every one replaced, with lines edited by hand
// all through it.
func TestRevertLinear(t *testing.T) {
	var b, edited, want strings.Builder
	for i := range 100000 {
		fmt.Fprintf(&b, "0.0.0.0 ads%d.example.com\n", i)
		if i%100 == 0 {
			fmt.Fprintf(&edited, "# 127.0.0.1 ads%d.example.com\n", i)
			fmt.Fprintf(&want, "# 127.0.0.1 ads%d.example.com\n", i)
		} else {
			fmt.Fprintf(&edited, "127.0.0.1 ads%d.example.com\n", i)
			fmt.Fprintf(&want, "0.0.0.0 ads%d.example.com\n", i)
		}
	}
	orig := []byte(b.String())
	re := regexp.MustCompile(`(?m)^0\.0\.0\.0 `)
	mine, _, err := replaceAll(re, "127.0.0.1 ", orig, false)
	if err != nil {
		t.Fatal(err)
	}
	cur := []byte("added\n" + edited.String())
	start := time.Now()
	out, left, err := revert(orig, mine, cur)
	took := time.Since(start)
	if err != nil || len(left) != 1000 {
		t.Fatalf("err %v, %d left", err, len(left))
	}
	if string(out) != "added\n"+want.String() {
		t.Fatalf("out: %.200q", out)
	}
	// Quadratic, it took minutes; linear, well under a second.
	if took > 5*time.Second {
		t.Fatalf("revert of 100000 replaced lines took %v", took)
	}
}

// Two resources on one file, each with its own backup, restore the
// original whichever is removed first.
func TestRevertTwoResources(t *testing.T) {
	r1 := regexp.MustCompile(`(?m)^#?PermitRootLogin .*$`)
	r2 := regexp.MustCompile(`(?m)^PasswordAuthentication .*$`)
	const f0 = "Port 22\n#PermitRootLogin prohibit-password\nPasswordAuthentication yes\n"
	f1, _, _ := replaceAll(r1, "PermitRootLogin no", []byte(f0), false)
	f2, _, _ := replaceAll(r2, "PasswordAuthentication no", f1, false)
	if string(f2) != "Port 22\nPermitRootLogin no\nPasswordAuthentication no\n" {
		t.Fatalf("f2: %q", f2)
	}
	// r1 first: its backup is f0, it wrote f1.
	g, _, _ := revert([]byte(f0), f1, f2)
	if string(g) != "Port 22\n#PermitRootLogin prohibit-password\nPasswordAuthentication no\n" {
		t.Fatalf("r1 removed: %q", g)
	}
	if out, _, _ := revert(f1, f2, g); string(out) != f0 {
		t.Fatalf("then r2: %q", out)
	}
	// r2 first: its backup is f1, it wrote f2.
	g, _, _ = revert(f1, f2, f2)
	if out, _, _ := revert([]byte(f0), f1, g); string(out) != f0 {
		t.Fatalf("r2 then r1: %q", out)
	}
}

// A resource that rewrites what another wrote on the same line: removing
// it first puts the original back; removing the other first finds its text
// changed, as a hand edit would have changed it, and leaves it. depends_on
// orders the removals (the type's doc).
func TestRevertStackedOnOneLine(t *testing.T) {
	a := regexp.MustCompile(`(?m)PasswordAuthentication yes`)
	b := regexp.MustCompile(`(?m)^PasswordAuthentication`)
	const f0 = "Port 22\nPasswordAuthentication yes\nUsePAM yes\n"
	f1, _, _ := replaceAll(a, "PasswordAuthentication no", []byte(f0), false)
	f2, _, _ := replaceAll(b, "#PasswordAuthentication", f1, false)
	if string(f2) != "Port 22\n#PasswordAuthentication no\nUsePAM yes\n" {
		t.Fatalf("f2: %q", f2)
	}
	g, _, _ := revert(f1, f2, f2)
	if out, left, _ := revert([]byte(f0), f1, g); string(out) != f0 || len(left) != 0 {
		t.Fatalf("b then a: %q, left %q", out, left)
	}
	g, left, _ := revert([]byte(f0), f1, f2)
	if string(g) != string(f2) || len(left) != 1 || left[0] != (undoLeft{Orig: "PasswordAuthentication yes\n", Mine: "PasswordAuthentication no\n"}) {
		t.Fatalf("a first: %q, left %q", g, left)
	}
	if out, _, _ := revert(f1, f2, g); string(out) != string(f1) {
		t.Fatalf("a then b: %q", out)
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
	if pv, err := FileReplace.Preview(c, s); err != nil || pv != (resource.Preview{}) {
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
	if pv, err := FileReplace.Preview(c, secret); err != nil || pv != (resource.Preview{Sensitive: true}) {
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
	if pv, err := FileReplace.Preview(hides, s); err != nil || pv != (resource.Preview{Sensitive: true}) {
		t.Fatalf("preview of a hidden file: %+v %v", pv, err)
	}
	if paths, err := FileReplace.ManagedPaths(c, s); err != nil || !reflect.DeepEqual(paths, []string{path}) {
		t.Fatalf("managed paths: %v %v", paths, err)
	}
	if !FileReplace.DeletesBeforeReplace() || FileReplace.Triggerable() || FileReplace.ClaimsPath {
		t.Fatal("file_replace deletes before replacing, is not triggerable and claims no path")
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
	var logs []string
	c := &resource.Ctx{BackupDir: filepath.Join(t.TempDir(), "backups"), Log: func(m string) { logs = append(logs, m) }}
	dir := t.TempDir()
	path := filepath.Join(dir, "sshd_config")
	const orig = "Port 22\n#PermitRootLogin prohibit-password\nUsePAM yes\n"
	if err := os.WriteFile(path, []byte(orig), 0o640); err != nil {
		t.Fatal(err)
	}
	raw := `{"path":"` + path + `","regexp":"^#?PermitRootLogin .*$","replacement":"PermitRootLogin no"}`
	s := mustFileReplace(t, raw)
	content := func(want string) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("file: %q, %v; want %q", got, err, want)
		}
	}

	d, err := fileReplaceImpl{}.Create(c, s, &fileReplaceObserved{Pending: 1})
	if err != nil {
		t.Fatal(err)
	}
	if want := backupPath(c, "file_replace "+FileReplace.ID(s), path); d.Backup != want {
		t.Fatalf("backup %q, want %q", d.Backup, want)
	}
	if b, err := os.ReadFile(d.Backup); err != nil || string(b) != orig {
		t.Fatalf("backup holds %q, %v", b, err)
	}
	if fi, _ := os.Stat(d.Backup); fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode %v", fi.Mode())
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Fatalf("file mode %v", fi.Mode())
	}
	content("Port 22\nPermitRootLogin no\nUsePAM yes\n")

	// What comes back is replaced again; the undo data stays.
	if err := os.WriteFile(path, []byte("Port 22\nPermitRootLogin no\nUsePAM yes\nPermitRootLogin yes\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := (fileReplaceImpl{}).Update(c, s, fileReplaceObserved{Pending: 1}, d); err != nil {
		t.Fatal(err)
	}
	content("Port 22\nPermitRootLogin no\nUsePAM yes\nPermitRootLogin no\n")

	// Removal puts back what Create replaced, not what Update did, and
	// keeps the rest.
	if err := (fileReplaceImpl{}).Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	content("Port 22\n#PermitRootLogin prohibit-password\nUsePAM yes\nPermitRootLogin no\n")
	if _, err := os.Stat(d.Backup); !os.IsNotExist(err) {
		t.Fatalf("backup left: %v", err)
	}
	// Again: the backup is gone, nothing happens.
	if err := (fileReplaceImpl{}).Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	content("Port 22\n#PermitRootLogin prohibit-password\nUsePAM yes\nPermitRootLogin no\n")

	// Nothing to change: nothing written, no backup.
	if err := os.WriteFile(path, []byte("PermitRootLogin no\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	d, err = fileReplaceImpl{}.Create(c, s, &fileReplaceObserved{})
	if err != nil || d.Backup != "" {
		t.Fatalf("no change: %+v, %v", d, err)
	}
	if entries, _ := os.ReadDir(c.BackupDir); len(entries) != 0 {
		t.Fatalf("backups: %v", entries)
	}
	if err := (fileReplaceImpl{}).Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	content("PermitRootLogin no\n")

	// A replaced line edited by hand stays, and the removal says so.
	if err := os.WriteFile(path, []byte(orig), 0o640); err != nil {
		t.Fatal(err)
	}
	if d, err = (fileReplaceImpl{}).Create(c, s, &fileReplaceObserved{Pending: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("Port 22\n# PermitRootLogin no\nUsePAM yes\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	logs = nil
	if err := (fileReplaceImpl{}).Delete(c, s, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	content("Port 22\n# PermitRootLogin no\nUsePAM yes\n")
	if want := path + `: did not put back "#PermitRootLogin prohibit-password": "PermitRootLogin no", which tend wrote there, was changed since`; len(logs) != 1 || logs[0] != want {
		t.Fatalf("logs: %q, want %q", logs, want)
	}

	// A last line without a line break, edited into text that starts with
	// the original: left, and logged as any edited line.
	if err := os.WriteFile(path, []byte("x\nPermitRootLogin yes"), 0o640); err != nil {
		t.Fatal(err)
	}
	if d, err = (fileReplaceImpl{}).Create(c, s, &fileReplaceObserved{Pending: 1}); err != nil {
		t.Fatal(err)
	}
	content("x\nPermitRootLogin no")
	if err := os.WriteFile(path, []byte("x\nPermitRootLogin no-more"), 0o640); err != nil {
		t.Fatal(err)
	}
	logs = nil
	if err := (fileReplaceImpl{}).Delete(c, s, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	content("x\nPermitRootLogin no-more")
	if want := path + `: did not put back "PermitRootLogin yes": "PermitRootLogin no", which tend wrote there, was changed since`; len(logs) != 1 || logs[0] != want {
		t.Fatalf("logs: %q, want %q", logs, want)
	}

	// The file gone: the backup is removed.
	if err := os.WriteFile(path, []byte(orig), 0o640); err != nil {
		t.Fatal(err)
	}
	if d, err = (fileReplaceImpl{}).Create(c, s, &fileReplaceObserved{Pending: 1}); err != nil {
		t.Fatal(err)
	}
	os.Remove(path)
	logs = nil
	if err := (fileReplaceImpl{}).Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.Backup); !os.IsNotExist(err) || len(logs) != 1 || logs[0] != path+" is gone: nothing to put back" {
		t.Fatalf("backup: %v, logs %q", err, logs)
	}

	// A missing file fails Create.
	if _, err := (fileReplaceImpl{}).Create(c, s, nil); err == nil || err.Error() != path+" does not exist: make the resource that provides it run first (depends_on)" {
		t.Fatalf("missing file: %v", err)
	}
}

// A line tend deleted, whose section was deleted since: removal does not
// put it into the section before, and says so.
func TestFileReplaceDeletedLineLeft(t *testing.T) {
	for _, sensitive := range []bool{false, true} {
		var logs []string
		c := &resource.Ctx{BackupDir: t.TempDir(), Log: func(m string) { logs = append(logs, m) }}
		path := filepath.Join(t.TempDir(), "app.ini")
		if err := os.WriteFile(path, []byte("[A]\na=1\n[B]\nport=80\ndebug=true\ncolor=1\n[C]\nc=1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		s := mustFileReplace(t, fmt.Sprintf(`{"path":%q,"regexp":"^debug=true\\n","replacement":"","sensitive":%v}`, path, sensitive))
		d, err := fileReplaceImpl{}.Create(c, s, &fileReplaceObserved{Pending: 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("[A]\na=1\n[C]\nc=1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := (fileReplaceImpl{}).Delete(c, s, state.Adopted, d); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(path); string(got) != "[A]\na=1\n[C]\nc=1\n" {
			t.Errorf("sensitive %v: %q", sensitive, got)
		}
		want := path + `: did not put back "debug=true", which tend deleted: the lines around it were changed since`
		if sensitive {
			want = path + ": did not put back text tend deleted: the lines around it were changed since"
		}
		if len(logs) != 1 || logs[0] != want {
			t.Errorf("sensitive %v: logs %q, want %q", sensitive, logs, want)
		}
	}
}

func TestFileReplaceSensitiveLogs(t *testing.T) {
	var logs []string
	c := &resource.Ctx{BackupDir: t.TempDir(), Log: func(m string) { logs = append(logs, m) }}
	path := filepath.Join(t.TempDir(), "redis.conf")
	if err := os.WriteFile(path, []byte("requirepass old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := mustFileReplace(t, `{"path":"`+path+`","regexp":"^requirepass .*$","replacement":"requirepass hunter2","sensitive":true}`)
	d, err := fileReplaceImpl{}.Create(c, s, &fileReplaceObserved{Pending: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("requirepass hunter3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (fileReplaceImpl{}).Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || strings.Contains(logs[0], "hunter") || strings.Contains(logs[0], "old") {
		t.Fatalf("logs: %q", logs)
	}
}

func TestFileReplaceValidate(t *testing.T) {
	c := &resource.Ctx{BackupDir: filepath.Join(t.TempDir(), "backups")}
	dir := t.TempDir()
	path := filepath.Join(dir, "conf")
	const orig = "a=1\nb=1\n"
	if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	content := func(want string) {
		t.Helper()
		if got, _ := os.ReadFile(path); string(got) != want {
			t.Fatalf("file: %q, want %q", got, want)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 1 {
			t.Fatalf("left in %s: %v", dir, entries)
		}
	}

	// A rejected Create writes nothing and keeps no backup.
	never := mustFileReplace(t, `{"path":"`+path+`","regexp":"^a=1$","replacement":"a=2","validate":"grep -q never %s"}`)
	if _, err := (fileReplaceImpl{}).Create(c, never, &fileReplaceObserved{Pending: 1}); err == nil || !strings.Contains(err.Error(), "validate "+path) {
		t.Fatalf("err = %v", err)
	}
	content(orig)
	if entries, _ := os.ReadDir(c.BackupDir); len(entries) != 0 {
		t.Fatalf("backups: %v", entries)
	}

	// Validate runs on what removal writes too: a rejection writes nothing
	// and keeps the backup.
	s := mustFileReplace(t, `{"path":"`+path+`","regexp":"^a=1$","replacement":"a=2","validate":"grep -q '^a=2$' %s"}`)
	d, err := fileReplaceImpl{}.Create(c, s, &fileReplaceObserved{Pending: 1})
	if err != nil {
		t.Fatal(err)
	}
	content("a=2\nb=1\n")
	err = fileReplaceImpl{}.Delete(c, s, state.Adopted, d)
	if err == nil || !strings.HasSuffix(err.Error(), `or set lifecycle { on_remove = "forget" }`) {
		t.Fatalf("err = %v", err)
	}
	content("a=2\nb=1\n")
	if _, err := os.Stat(d.Backup); err != nil {
		t.Fatalf("backup: %v", err)
	}
}

func TestFileReplaceFollowsSymlinks(t *testing.T) {
	c := &resource.Ctx{BackupDir: t.TempDir()}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target, link := filepath.Join(dir, "target"), filepath.Join(dir, "link")
	if err := os.WriteFile(target, []byte("a=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", link); err != nil {
		t.Fatal(err)
	}
	s := mustFileReplace(t, `{"path":"`+link+`","regexp":"^a=1$","replacement":"a=2"}`)
	// A purging directory keeps the link and the file it edits.
	if paths, err := FileReplace.ManagedPaths(c, s); err != nil || !reflect.DeepEqual(paths, []string{link, target}) {
		t.Fatalf("managed paths: %q %v", paths, err)
	}
	d, err := fileReplaceImpl{}.Create(c, s, &fileReplaceObserved{Pending: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(target); string(got) != "a=2\n" {
		t.Fatalf("target: %q", got)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("link replaced")
	}
	if d.File != target {
		t.Fatalf("file %q, want %q", d.File, target)
	}
	if err := (fileReplaceImpl{}).Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(target); string(got) != "a=1\n" {
		t.Fatalf("target: %q", got)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("link replaced")
	}

	// The link pointed at another file before removal, as
	// update-alternatives does: removal puts the text back in the file it
	// changed, and leaves the other alone.
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, []byte("a=2\nb=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if d, err = (fileReplaceImpl{}).Create(c, s, &fileReplaceObserved{Pending: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", link); err != nil {
		t.Fatal(err)
	}
	if err := (fileReplaceImpl{}).Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(target); string(got) != "a=1\n" {
		t.Fatalf("target: %q", got)
	}
	if got, _ := os.ReadFile(other); string(got) != "a=2\nb=1\n" {
		t.Fatalf("other: %q", got)
	}
}
