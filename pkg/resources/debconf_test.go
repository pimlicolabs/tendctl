package resources

import (
	"context"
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

// debconfSecret is a password the tests check errors never quote.
const debconfSecret = "s3cret-Ω"

func decodeDebconf(raw string) (*DebconfSpec, error) {
	s, err := Debconf.Decode([]byte(raw))
	if err != nil {
		return nil, err
	}
	return s.(*DebconfSpec), nil
}

func TestDebconfSpecNormalize(t *testing.T) {
	spec := func(pkg, q, typ, value string) string {
		return `{"package":` + jsonString(pkg) + `,"question":` + jsonString(q) + `,"type":` + jsonString(typ) + `,"value":` + jsonString(value) + `}`
	}
	for _, tc := range []struct {
		raw, value string
	}{
		{spec("tzdata", "tzdata/Areas", "select", "Etc"), "Etc"},
		{spec("libssl3:amd64", "libssl3/restart-services", "string", ""), ""},
		{spec("d-i", "d-i/x", "string", "x"), "x"},
		{spec("mysql-server-8.0", "mysql-server/root_password", "password", debconfSecret), debconfSecret},
		{spec("postfix", "postfix/main_mailer_type", "select", "Internet Site"), "Internet Site"},
		// Whitespace, UTF-8 and a final backslash are kept.
		{spec("p1", "p/q", "string", "  two  spaces\t\\"), "  two  spaces\t\\"},
		{spec("p1", "p/q", "string", "café"), "café"},
		{spec("p1", "p/q", "boolean", "TRUE"), "true"},
		{spec("p1", "p/q", "boolean", "False"), "false"},
		// Multiselect: written as given.
		{spec("p1", "p/q", "multiselect", "b, a"), "b, a"},
		{spec("p1", "p/q", "multiselect", `a\,b, c`), `a\,b, c`},
		{spec("p1", "p/q", "multiselect", "a,\tb"), "a,\tb"},
		{spec("p1", "p/q", "multiselect", ""), ""},
	} {
		s, err := decodeDebconf(tc.raw)
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		if s.Value != tc.value {
			t.Errorf("%s: value %q, want %q", tc.raw, s.Value, tc.value)
		}
		if got := (debconfImpl{}).ID(s); got != s.Question {
			t.Errorf("%s: ID %q", tc.raw, got)
		}
	}
	for _, tc := range []struct {
		raw, want string
	}{
		{spec("", "p/q", "string", "x"), `package "" must be a package name`},
		{spec("Foo", "p/q", "string", "x"), `package "Foo" must be a package name`},
		{spec("a b", "p/q", "string", "x"), `package "a b" must be a package name`},
		{spec("a", "p/q", "string", "x"), `package "a" must be a package name`},
		{spec("libssl3:AMD64", "p/q", "string", "x"), `package "libssl3:AMD64" must be a package name`},
		{spec("p1", "pq", "string", "x"), `question "pq" must be a question name without blanks`},
		{spec("p1", "p/a b", "string", "x"), `question "p/a b" must be a question name without blanks`},
		{spec("p1", "p/a\tb", "string", "x"), `must be a question name without blanks`},
		{spec("p1", "p/a\x01", "string", "x"), `must be a question name without blanks`},
		{spec("p1", "p/q", "note", "x"), `type "note" holds no answer`},
		{spec("p1", "p/q", "text", "x"), `type "text" holds no answer`},
		{spec("p1", "p/q", "title", "x"), `type "title" holds no answer`},
		{spec("p1", "p/q", "error", "x"), `type "error" holds no answer`},
		{spec("p1", "p/q", "seen", "true"), "seen is a flag, not a type: tend marks every answer seen"},
		{spec("p1", "p/q", "bool", "true"), `type "bool" must be "string", "password", "boolean", "select" or "multiselect"`},
		{spec("p1", "p/q", "", "true"), `type "" must be`},
		{spec("p1", "p/q", "password", debconfSecret+"\n"), "value must be one line, without a carriage return or NUL"},
		{spec("p1", "p/q", "password", debconfSecret+"\r"), "value must be one line"},
		{spec("p1", "p/q", "password", "a\x00"+debconfSecret), "value must be one line"},
		// debconf reads "\n" back as a line break.
		{spec("p1", "p/q", "string", `C:\new\table`), `value must not hold a backslash followed by "n": debconf reads it back as a line break`},
		{spec("p1", "p/q", "password", debconfSecret+`\\n`), `value must not hold a backslash followed by "n"`},
		{spec("p1", "p/q", "boolean", "yes"), `a boolean value is "true" or "false"`},
		{spec("p1", "p/q", "boolean", ""), `a boolean value is "true" or "false"`},
		{spec("p1", "p/q", "multiselect", "a,b"), `separate multiselect choices with ", "; write \, for a comma inside a choice`},
		{spec("p1", "p/q", "multiselect", "a, b,"), `separate multiselect choices with ", "`},
	} {
		_, err := decodeDebconf(tc.raw)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.raw, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: the error quotes the password: %v", tc.raw, err)
		}
	}
}

func TestCanonicalMultiselect(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"b, a", "a, b"},
		{"a,  b", "a, b"},
		{"a, a, b", "a, b"},
		{"a,\tb", "a, b"},
		{`c\, d, a`, `a, c\, d`},
		{`b\ x, a`, `a, b\ x`},
		{"", ""},
		{"only", "only"},
		// A comma debconf does not split at stays in its choice.
		{"a,b", "a,b"},
	} {
		if got := canonicalMultiselect(tc.in); got != tc.want {
			t.Errorf("canonicalMultiselect(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, tc := range []struct {
		in   string
		want []string
		ok   bool
	}{
		{"a, b", []string{"a", "b"}, true},
		{`a\, b, c`, []string{`a\, b`, "c"}, true},
		{", a", []string{"", "a"}, true},
		{"a, b, ", []string{"a", "b"}, true},
		{"a,b", []string{"a,b"}, false},
		{"a, b,", []string{"a", "b,"}, false},
	} {
		got, ok := splitChoices(tc.in)
		if !reflect.DeepEqual(got, tc.want) || ok != tc.ok {
			t.Errorf("splitChoices(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseQuestion(t *testing.T) {
	q, err := parseQuestion("select\x00false\x00debconf, tend-e2e-other\x00Ignore questions with a priority less than:\x00true\x00high\x00")
	if err != nil {
		t.Fatal(err)
	}
	want := debconfQuestion{Type: "select", Owners: []string{"debconf", "tend-e2e-other"}, Description: "Ignore questions with a priority less than:", Answered: true, Value: "high"}
	if !reflect.DeepEqual(q, want) {
		t.Errorf("got %+v", q)
	}
	if q.dummy() {
		t.Error("a package's template is a dummy")
	}
	// Whitespace in the value is kept; no owners, an empty value.
	q, err = parseQuestion("string\x00true\x00\x00Dummy template\x00true\x00  two  spaces \\\x00")
	if err != nil || q.Value != "  two  spaces \\" || !q.Seen || q.Owners != nil || !q.dummy() || !q.Answered {
		t.Errorf("got %+v, %v", q, err)
	}
	q, err = parseQuestion("password\x00true\x00p\x00Dummy template\x00true\x00\x00")
	if err != nil || q.Value != "" || q.Type != "password" {
		t.Errorf("got %+v, %v", q, err)
	}
	// No answer of its own: the value is the template's default.
	q, err = parseQuestion("string\x00false\x00p\x00An answer\x00false\x00default-answer\x00")
	if err != nil || q.Answered || q.Value != "default-answer" {
		t.Errorf("got %+v, %v", q, err)
	}
	for _, out := range []string{
		"",
		"string\x00true\x00p\x00d\x00true\x00",
		"string\x00true\x00p\x00d\x00true\x00v",
		"string\x00true\x00p\x00d\x00true\x00v\x00extra\x00",
		// The five fields of an older script.
		"string\x00true\x00p\x00d\x00v\x00",
		"password\x00true\x00p\x00d\x00" + debconfSecret + "\x00",
		"password\x00true\x00p\x00d\x00true\x00" + debconfSecret + "\x00extra\x00",
		"password\x00true\x00p\x00d\x00true\x00" + debconfSecret,
		"Use of uninitialized value at -e line 4.\npassword\x00true\x00p\x00d\x00true\x00" + debconfSecret + "\x00x\x00",
	} {
		_, err := parseQuestion(out)
		if err == nil {
			t.Errorf("%q parsed", out)
			continue
		}
		if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%q: the error quotes the password: %v", out, err)
		}
		if strings.HasPrefix(out, "password") && !strings.Contains(err.Error(), "(password)") {
			t.Errorf("%q: %v", out, err)
		}
	}
}

func TestDebconfObserved(t *testing.T) {
	digest := regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	for _, tc := range []struct {
		value, typ, want string
	}{
		{"high", "select", "high"},
		{"  x ", "string", "  x "},
		{"b, a", "multiselect", "a, b"},
		{"b, a", "string", "b, a"},
		{"TRUE", "boolean", "TRUE"},
		{debconfSecret, "password", "sha256:" + sha256Hex([]byte(debconfSecret))},
		{"", "password", "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
	} {
		got := answerView(tc.value, tc.typ)
		if got != tc.want {
			t.Errorf("answerView(%q, %q) = %q, want %q", tc.value, tc.typ, got, tc.want)
		}
		if strings.HasPrefix(got, "sha256:") && !digest.MatchString(got) {
			t.Errorf("digest %q", got)
		}
	}
	// Desired: the spec's value, by the same rule.
	for _, tc := range []struct {
		raw  string
		want debconfObserved
	}{
		{`{"package":"p1","question":"p/q","type":"multiselect","value":"b, a"}`, debconfObserved{"multiselect", "a, b"}},
		{`{"package":"p1","question":"p/q","type":"boolean","value":"TRUE"}`, debconfObserved{"boolean", "true"}},
		{`{"package":"p1","question":"p/q","type":"password","value":"` + debconfSecret + `"}`, debconfObserved{"password", "sha256:" + sha256Hex([]byte(debconfSecret))}},
	} {
		s, err := decodeDebconf(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := (debconfImpl{}).Desired(nil, s); err != nil || got != tc.want {
			t.Errorf("%s: desired %+v, %v", tc.raw, got, err)
		}
	}
}

// TestDebconfTemplateGuard: Read refuses a type that differs from a
// package's template, and observes a dummy's type, for an update to fix.
func TestDebconfTemplateGuard(t *testing.T) {
	s := &DebconfSpec{Package: "tzdata", Question: "tzdata/Areas", Type: "select", Value: "Etc"}
	for _, tc := range []struct {
		q    debconfQuestion
		want debconfObserved
		err  string
	}{
		{debconfQuestion{Type: "string", Description: "Geographic area:", Value: "Etc"}, debconfObserved{},
			`question tzdata/Areas is a string in its package's template, not a select: set type = "string"`},
		{debconfQuestion{Type: "string", Description: "Dummy template", Value: "Etc"}, debconfObserved{"string", "Etc"}, ""},
		{debconfQuestion{Type: "select", Description: "Geographic area:", Value: "Etc"}, debconfObserved{"select", "Etc"}, ""},
		// A dummy typed password by hand shows only the digest.
		{debconfQuestion{Type: "password", Description: "Dummy template", Value: debconfSecret}, debconfObserved{"password", "sha256:" + sha256Hex([]byte(debconfSecret))}, ""},
	} {
		o, err := observeQuestion(s, tc.q)
		if tc.err != "" {
			if err == nil || err.Error() != tc.err {
				t.Errorf("%+v: err = %v, want %s", tc.q, err, tc.err)
			}
			continue
		}
		if err != nil || o != tc.want {
			t.Errorf("%+v: %+v %v", tc.q, o, err)
		}
	}
	// The answer is compared as the spec's type compares it: a multiselect's
	// choices in any order, a string's exactly, though a dummy was retyped
	// by hand; a password the host holds shows only its digest.
	for _, tc := range []struct {
		typ  string
		q    debconfQuestion
		want debconfObserved
	}{
		{"string", debconfQuestion{Type: "multiselect", Description: "Dummy template", Value: "b, a"}, debconfObserved{"multiselect", "b, a"}},
		{"multiselect", debconfQuestion{Type: "string", Description: "Dummy template", Value: "b, a"}, debconfObserved{"string", "a, b"}},
		{"string", debconfQuestion{Type: "password", Description: "Dummy template", Value: debconfSecret}, debconfObserved{"password", "sha256:" + sha256Hex([]byte(debconfSecret))}},
		{"password", debconfQuestion{Type: "string", Description: "Dummy template", Value: debconfSecret}, debconfObserved{"string", "sha256:" + sha256Hex([]byte(debconfSecret))}},
	} {
		s := &DebconfSpec{Package: "p1", Question: "p/q", Type: tc.typ, Value: "a, b"}
		if o, err := observeQuestion(s, tc.q); err != nil || o != tc.want {
			t.Errorf("%s over %+v: %+v %v", tc.typ, tc.q, o, err)
		}
	}
}

// TestReadQuestion runs readQuestion against a fake perl: its output is
// parsed, and exit 3 is no such question.
func TestReadQuestion(t *testing.T) {
	dir := t.TempDir()
	onPath(t, dir)
	c := &resource.Ctx{Context: context.Background()}
	args := fakeTool(t, dir, "perl", `printf 'select\0false\0debconf\0Ignore questions with a priority less than:\0true\0high\0'`)
	q, ok, err := readQuestion(c, "debconf/priority")
	if err != nil || !ok || q.Value != "high" || q.Type != "select" || q.Seen {
		t.Fatalf("%+v %v %v", q, ok, err)
	}
	// The script, then "--", so a question cannot pass perl an option.
	if got := strings.Join(readLines(t, args), "\n"); !strings.HasPrefix(got, "-e use strict;") || !strings.HasSuffix(got, "; -- debconf/priority") {
		t.Errorf("args %q", got)
	}
	fakeTool(t, dir, "perl", "exit 3")
	if _, ok, err := readQuestion(c, "tend-e2e-debconf/none"); ok || err != nil {
		t.Errorf("exit 3: %v %v", ok, err)
	}
	fakeTool(t, dir, "perl", "echo \"Can't locate Debconf/Db.pm\"; exit 2")
	if _, _, err := readQuestion(c, "p/q"); err == nil || !strings.Contains(err.Error(), "read debconf question p/q: perl: exit status 2") {
		t.Errorf("exit 2: %v", err)
	}
}

func TestSelectionInput(t *testing.T) {
	args, input := selectionInput("tend-e2e-debconf", "tend-e2e-debconf/s", "string", "  two  spaces \\", nil)
	if args != nil || input != "tend-e2e-debconf tend-e2e-debconf/s string   two  spaces \\\n" {
		t.Errorf("%q %q", args, input)
	}
	args, input = selectionInput("p1", "p/q", "string", "", nil)
	if args != nil || input != "p1 p/q string \n" {
		t.Errorf("%q %q", args, input)
	}
	// A line break, which only an original answer holds, is written as
	// debconf's files keep it.
	args, input = selectionInput("p1", "p/q", "string", "a\nb\\\n", nil)
	if args != nil || input != "p1 p/q string a\\nb\\\\n\n" {
		t.Errorf("%q %q", args, input)
	}
	for _, seen := range []bool{false, true} {
		args, input = selectionInput("debconf", "debconf/priority", "select", "high\\", &seen)
		want := "debconf debconf/priority seen " + map[bool]string{false: "false", true: "true"}[seen] + "\ndebconf debconf/priority select high\\\n"
		if !reflect.DeepEqual(args, []string{"-u"}) || input != want {
			t.Errorf("seen %v: %q %q", seen, args, input)
		}
	}
}

func TestDebconfDeleteCommands(t *testing.T) {
	s := &DebconfSpec{Package: "pkg", Question: "pkg/q", Type: "string", Value: "v"}
	question := func(desc string, typ string, owners ...string) debconfQuestion {
		return debconfQuestion{Type: typ, Owners: owners, Description: desc}
	}
	const dummy, template = "Dummy template", "The package's question"
	original := func(typ string, owners ...string) debconfData {
		return debconfData{Original: &debconfOriginal{Type: typ, Value: "orig", Owners: owners}}
	}
	for _, tc := range []struct {
		name string
		d    debconfData
		q    debconfQuestion
		want debconfUndo
	}{
		{"created, dummy", debconfData{}, question(dummy, "string", "pkg"), debconfUndo{unset: true, unseen: true, unregister: []string{"pkg"}}},
		// The config named another package before: every owner goes.
		{"created, dummy, package changed", debconfData{}, question(dummy, "string", "earlier", "pkg"), debconfUndo{unset: true, unseen: true, unregister: []string{"earlier", "pkg"}}},
		{"created, the package's template, sole owner", debconfData{}, question(template, "string", "pkg"), debconfUndo{unset: true, unseen: true}},
		{"created, the package's template, other owners", debconfData{}, question(template, "string", "other", "pkg"), debconfUndo{unset: true, unseen: true, unregister: []string{"pkg"}}},
		{"created, the package's template, the package gone", debconfData{}, question(template, "string", "other"), debconfUndo{unset: true, unseen: true}},
		{"adopted, dummy: the original type", original("select", "pkg"), question(dummy, "password", "pkg"), debconfUndo{restore: true, typ: "select"}},
		{"adopted, the package's template: its type", original("select", "pkg"), question(template, "string", "pkg"), debconfUndo{restore: true, typ: "string"}},
		{"adopted, owner added", original("string", "other"), question(template, "string", "other", "pkg"), debconfUndo{restore: true, typ: "string", unregister: []string{"pkg"}}},
		// The restore registers the package again.
		{"adopted, owner added, then dropped by hand", original("string", "other"), question(template, "string", "other"), debconfUndo{restore: true, typ: "string", unregister: []string{"pkg"}}},
		// The package changed from one that was an owner: it stays.
		{"adopted, the package's template, an original owner", original("string", "other", "pkg"), question(template, "string", "earlier", "other", "pkg"), debconfUndo{restore: true, typ: "string"}},
		// On a dummy, every owner the question did not have goes, whichever
		// package the config named.
		{"adopted, dummy, package changed", original("string", "other"), question(dummy, "string", "earlier", "other", "pkg"), debconfUndo{restore: true, typ: "string", unregister: []string{"earlier", "pkg"}}},
		{"adopted, dummy, package changed to an original owner", original("string", "other", "pkg"), question(dummy, "string", "earlier", "other", "pkg"), debconfUndo{restore: true, typ: "string", unregister: []string{"earlier"}}},
		// No answer of its own: the template's default applies again.
		{"adopted, no answer of its own", debconfData{Original: &debconfOriginal{Type: "string", Unset: true, Owners: []string{"pkg"}}}, question(template, "string", "pkg"), debconfUndo{restore: true, typ: "string", unset: true}},
	} {
		if got := undoAnswer(s, tc.d, tc.q); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestDebconfBackupPath(t *testing.T) {
	c := &resource.Ctx{BackupDir: t.TempDir()}
	p := backupPath(c, "debconf tend-e2e-debconf/pw", debconfPasswords)
	if p != filepath.Join(c.BackupDir, sha256Hex([]byte("debconf tend-e2e-debconf/pw"))[:16]+"-passwords.dat") {
		t.Errorf("path %s", p)
	}
	if backupPath(c, "debconf tend-e2e-debconf/pw2", debconfPasswords) == p {
		t.Error("two questions share a backup")
	}
	// The password goes there, 0600, replacing a stale backup; answer
	// reads it back, and a missing one is an error that names it.
	for _, v := range []string{"stale and longer than the password", debconfSecret} {
		got, err := writeBackup(c, "debconf tend-e2e-debconf/pw", debconfPasswords, v)
		if err != nil || got != p {
			t.Fatalf("backup at %s, %v", got, err)
		}
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode() != 0o600 {
		t.Fatalf("mode %v, %v", fi, err)
	}
	s := &DebconfSpec{Question: "tend-e2e-debconf/pw"}
	o := &debconfOriginal{Type: "password", Backup: p}
	if v, err := o.answer(s); err != nil || v != debconfSecret {
		t.Errorf("answer %q, %v", v, err)
	}
	if err := removeBackup(p); err != nil {
		t.Fatal(err)
	}
	if _, err := o.answer(s); err == nil || err.Error() != `cannot restore debconf "tend-e2e-debconf/pw": backup `+p+` of its original password is missing; set lifecycle { on_remove = "forget" } to remove the resource without restoring it` {
		t.Errorf("missing backup: %v", err)
	}
	if v, err := (&debconfOriginal{Type: "string", Value: "high"}).answer(s); err != nil || v != "high" {
		t.Errorf("answer %q, %v", v, err)
	}
}

// dcSaveWarnings is what debconf prints, exiting 0, when it cannot write
// its passwords database.
const dcSaveWarnings = `debconf: DbDriver "passwords" warning: could not write /var/cache/debconf/passwords.dat-new: Is a directory
flock() on closed filehandle $fh at /usr/share/perl5/Debconf/DbDriver/File.pm line 116, <STDIN> line 1.
debconf: DbDriver "passwords" warning: rename failed: Not a directory
`

func TestSaveError(t *testing.T) {
	if err := saveError("debconf-set-selections", ""); err != nil {
		t.Error(err)
	}
	// A frontend's fallback notes are no database warnings.
	if err := saveError("perl", "debconf: unable to initialize frontend: Dialog\ndebconf: falling back to frontend: Readline\n0\n"); err != nil {
		t.Error(err)
	}
	err := saveError("debconf-set-selections", dcSaveWarnings)
	want := `debconf-set-selections: debconf: DbDriver "passwords" warning: could not write /var/cache/debconf/passwords.dat-new: Is a directory
debconf: DbDriver "passwords" warning: rename failed: Not a directory`
	if err == nil || err.Error() != want {
		t.Errorf("err = %v", err)
	}
}

// TestDebconfWrites runs the writes against fake debconf tools: the input
// goes on stdin, DEBIAN_FRONTEND is set, and a lock line is waited out.
func TestDebconfWrites(t *testing.T) {
	shortBusyInterval(t, 10*time.Millisecond)
	dir := t.TempDir()
	onPath(t, dir)
	stdin := filepath.Join(dir, "stdin")
	args := fakeTool(t, dir, "debconf-set-selections", `cat >> `+stdin+`
echo "$DEBIAN_FRONTEND" >> `+stdin+`
if [ "$n" -eq 1 ]; then echo 'debconf: DbDriver "config": /var/cache/debconf/config.dat is locked by another process: Resource temporarily unavailable' >&2; exit 1; fi`)
	var logs []string
	c := busyCtx(context.Background(), &logs)
	seen := false
	if err := writeAnswer(c, "debconf", "debconf/priority", "select", "high", &seen); err != nil {
		t.Fatal(err)
	}
	if got := readLines(t, args); !reflect.DeepEqual(got, []string{"-u", "-u"}) {
		t.Errorf("args %q", got)
	}
	in := "debconf debconf/priority seen false\ndebconf debconf/priority select high\nnoninteractive\n"
	if got, _ := os.ReadFile(stdin); string(got) != in+in {
		t.Errorf("stdin %q", got)
	}
	if !reflect.DeepEqual(logs, []string{`waiting: debconf: DbDriver "config": /var/cache/debconf/config.dat is locked by another process: Resource temporarily unavailable`}) {
		t.Errorf("logs %q", logs)
	}

	// clearQuestion passes the question, its two flags and the owners after
	// "--"; a save debconf cannot finish fails it with debconf's message.
	cl := filepath.Join(dir, "clear")
	fakeTool(t, dir, "perl", `case "$2" in *removefield*) ;; *) exit 9 ;; esac
shift 2; printf '[%s]' "$@" >> `+cl+`; echo " $DEBIAN_FRONTEND" >> `+cl)
	if err := clearQuestion(c, "pkg/q", true, true, "pkg", "other"); err != nil {
		t.Fatal(err)
	}
	if err := clearQuestion(c, "pkg/q", false, false); err != nil {
		t.Fatal(err)
	}
	if got := readLines(t, cl); !reflect.DeepEqual(got, []string{"[--][pkg/q][unset][unseen][pkg][other] noninteractive", "[--][pkg/q][][] noninteractive"}) {
		t.Errorf("clear %q", got)
	}
	fakeTool(t, dir, "perl", `echo 'debconf: DbDriver "templatedb": could not write /var/cache/debconf/templates.dat-new: Is a directory' >&2; exit 1`)
	if err := clearQuestion(c, "pkg/q", false, false, "pkg"); err == nil || err.Error() != "clear debconf question pkg/q: perl: exit status 1\n"+`debconf: DbDriver "templatedb": could not write /var/cache/debconf/templates.dat-new: Is a directory` {
		t.Errorf("err = %v", err)
	}
	fakeTool(t, dir, "debconf-set-selections", `cat > /dev/null; printf '%s' '`+dcSaveWarnings+`' >&2`)
	if err := writeAnswer(c, "pkg", "pkg/q", "string", "x", nil); err == nil || !strings.HasPrefix(err.Error(), `debconf-set-selections: debconf: DbDriver "passwords" warning: could not write`) {
		t.Errorf("err = %v", err)
	}

	// A password first moves its question to the passwords database, so
	// it never lands in config.dat; a failed move writes nothing.
	calls := filepath.Join(dir, "calls")
	fakeTool(t, dir, "perl", `for a; do last=$a; done; echo "perl $1 $3 $last" >> `+calls)
	fakeTool(t, dir, "debconf-set-selections", `cat > /dev/null; echo "debconf-set-selections $DEBIAN_FRONTEND" >> `+calls)
	for _, typ := range []string{"string", "password"} {
		if err := writeAnswer(c, "pkg", "pkg/q", typ, "x", nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := readLines(t, calls); !reflect.DeepEqual(got, []string{"debconf-set-selections noninteractive", "perl -e -- pkg/q", "debconf-set-selections noninteractive"}) {
		t.Errorf("calls %q", got)
	}
	os.Remove(calls)
	fakeTool(t, dir, "perl", `echo 'debconf: DbDriver "passwords": could not write /var/cache/debconf/passwords.dat-new: Is a directory' >&2; exit 1`)
	if err := writeAnswer(c, "pkg", "pkg/q", "password", "x", nil); err == nil || !strings.HasPrefix(err.Error(), "move debconf question pkg/q to the passwords database: perl: exit status 1") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(calls); err == nil {
		t.Errorf("wrote after a failed move: %q", readLines(t, calls))
	}
}

func TestDebconfConceal(t *testing.T) {
	spec := func(typ string) *DebconfSpec {
		return &DebconfSpec{Package: "p1", Question: "p/q", Type: typ, Value: "v"}
	}
	digest := "sha256:" + sha256Hex([]byte(debconfSecret))
	for _, tc := range []struct {
		from, to string
		o, want  debconfObserved
	}{
		// The config makes a string answer a password: the drift read
		// under the string spec shows only the digest.
		{"string", "password", debconfObserved{"string", debconfSecret}, debconfObserved{"string", digest}},
		{"multiselect", "password", debconfObserved{"multiselect", "a, b"}, debconfObserved{"multiselect", answerView("a, b", "password")}},
		// Already a digest: under a password spec, or a password the host
		// holds.
		{"password", "password", debconfObserved{"password", digest}, debconfObserved{"password", digest}},
		{"string", "password", debconfObserved{"password", digest}, debconfObserved{"password", digest}},
		{"password", "string", debconfObserved{"string", digest}, debconfObserved{"string", digest}},
		{"string", "select", debconfObserved{"string", "high"}, debconfObserved{"string", "high"}},
	} {
		if got := (debconfImpl{}).Conceal(spec(tc.from), spec(tc.to), tc.o); got != tc.want {
			t.Errorf("%s to %s, %+v: %+v, want %+v", tc.from, tc.to, tc.o, got, tc.want)
		}
	}
}

// TestDebconfCreateAndDelete runs Create and Delete against a fake perl
// and debconf-set-selections, which log what they are given: the commands
// each runs, the undo of a failed write, and the restore of a question
// that held no answer of its own.
func TestDebconfCreateAndDelete(t *testing.T) {
	dir := t.TempDir()
	onPath(t, dir)
	calls, question, fail := filepath.Join(dir, "calls"), filepath.Join(dir, "question"), filepath.Join(dir, "fail")
	// The read script prints the file question, or exits 3 without it;
	// the clear script logs its arguments; debconf-set-selections logs
	// its arguments and input, and fails once after the file fail is made.
	fakeTool(t, dir, "perl", `case "$2" in *readonly*)
	test -e `+question+` || exit 3
	printf "$(cat `+question+`)"
	exit
esac
case "$2" in
*removefield*) shift 2; printf 'clear '; printf '[%s]' "$@" ;;
*) shift 2; printf 'move %s' "$*" ;;
esac >> `+calls+`; echo >> `+calls)
	fakeTool(t, dir, "debconf-set-selections", `printf 'set %s: ' "$*" >> `+calls+`; tr '\n' '|' >> `+calls+`; echo >> `+calls+`
if [ -e `+fail+` ]; then rm `+fail+`; echo 'debconf: DbDriver "templatedb": could not write /var/cache/debconf/templates.dat-new: Is a directory' >&2; exit 1; fi`)
	var logs []string
	c := busyCtx(context.Background(), &logs)
	c.BackupDir = filepath.Join(dir, "backups")
	setQuestion := func(fields string) {
		t.Helper()
		if err := os.WriteFile(question, []byte(fields), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string, want ...string) {
		t.Helper()
		got := readLines(t, calls)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n%q\nwant\n%q", what, got, want)
		}
		os.Remove(calls)
	}
	s := &DebconfSpec{Package: "pkg", Question: "pkg/q", Type: "string", Value: "new"}

	// Create: a dummy template left without its question goes first.
	os.Remove(question)
	if d, err := (debconfImpl{}).Create(c, s, nil); err != nil || d.Original != nil {
		t.Fatalf("create: %+v %v", d, err)
	}
	check("create", "clear [--][pkg/q][][]", "set : pkg pkg/q string new|")

	// A failed write is undone: the package goes from the question it
	// left without its template, which reads as none.
	os.WriteFile(fail, nil, 0o644)
	if _, err := (debconfImpl{}).Create(c, s, nil); err == nil || !strings.Contains(err.Error(), "could not write /var/cache/debconf/templates.dat-new") {
		t.Fatalf("failed create: %v", err)
	}
	check("failed create", "clear [--][pkg/q][][]", "set : pkg pkg/q string new|", "clear [--][pkg/q][][][pkg]")

	// Adopting a question that holds no answer of its own records that,
	// not its template's default.
	os.Remove(fail)
	setQuestion(`string\0false\0pkg\0An answer\0false\0default-answer\0`)
	existing := &debconfObserved{Type: "string", Value: "default-answer"}
	d, err := (debconfImpl{}).Create(c, s, existing)
	if want := (debconfData{Original: &debconfOriginal{Type: "string", Unset: true, Owners: []string{"pkg"}}}); err != nil || !reflect.DeepEqual(d, want) {
		t.Fatalf("adopt: %+v %v", d.Original, err)
	}
	check("adopt", "set : pkg pkg/q string new|")
	// Removal writes the seen flag back, then removes the answer, so the
	// template's default applies again.
	setQuestion(`string\0true\0pkg\0An answer\0true\0new\0`)
	if err := (debconfImpl{}).Delete(c, s, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	check("restore", "set -u: pkg pkg/q seen false|pkg pkg/q string |", "clear [--][pkg/q][unset][]")

	// A failed adoption is undone as its removal would: the original
	// answer is written back, and the owner the write added goes.
	setQuestion(`string\0true\0other\0Dummy template\0true\0orig\0`)
	os.WriteFile(fail, nil, 0o644)
	if _, err := (debconfImpl{}).Create(c, s, &debconfObserved{Type: "string", Value: "orig"}); err == nil {
		t.Fatal("failed adoption: no error")
	}
	check("failed adoption", "set : pkg pkg/q string new|", "set -u: pkg pkg/q seen true|pkg pkg/q string orig|", "clear [--][pkg/q][][][pkg]")

	// Removing a created answer from its package's question: the answer
	// and the seen flag go, the question stays the package's.
	setQuestion(`string\0true\0pkg\0An answer\0true\0new\0`)
	if err := (debconfImpl{}).Delete(c, s, state.Owned, debconfData{}); err != nil {
		t.Fatal(err)
	}
	check("delete, package's question", "clear [--][pkg/q][unset][unseen]")
	// Gone: what an interrupted removal or create left goes.
	os.Remove(question)
	if err := (debconfImpl{}).Delete(c, s, state.Owned, debconfData{}); err != nil {
		t.Fatal(err)
	}
	if err := (debconfImpl{}).Delete(c, s, state.Owned, debconfData{Original: &debconfOriginal{Type: "string", Value: "orig"}}); err != nil {
		t.Fatal(err)
	}
	check("delete, gone", "clear [--][pkg/q][][][pkg]", "clear [--][pkg/q][][]")
}
