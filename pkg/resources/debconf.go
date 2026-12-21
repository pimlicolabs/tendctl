package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// DebconfSpec is a preseeded debconf answer.
type DebconfSpec struct {
	Package  string `hcl:"package" json:"package" doc:"Package that asks the question, such as \"postfix\": the question's owner, the first field of a debconf-get-selections line."`
	Question string `hcl:"question" json:"question" doc:"Question name, such as \"postfix/main_mailer_type\"."`
	Type     string `hcl:"type" json:"type" doc:"Question type: \"string\", \"password\", \"boolean\", \"select\" or \"multiselect\". Once the package is installed, it must be the type in the package's template."`
	// Value has no omitempty: "" is an answer. The stored spec keeps a
	// password, in the root-only state directory; plans show its digest.
	Value string `hcl:"value" json:"value" doc:"The answer: \"true\" or \"false\" for a boolean; for a multiselect, the choices separated by \", \", in any order. For a password, plans show only its SHA-256: pass it through a variable or env(), and use a strong one, since a weak one can be guessed from its SHA-256. Packages such as mysql-server, slapd and ddclient clear a password once they have used it: list value in ignore_changes, or tend writes it back."`
}

// debconfPackage is a package name, with an architecture as in
// "libssl3:amd64", or an owner such as "d-i".
var debconfPackage = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+(:[a-z0-9-]+)?$`)

// Normalize checks the spec and lower-cases a boolean. Its errors never
// quote value, which may be a password.
func (s *DebconfSpec) Normalize() error {
	if !debconfPackage.MatchString(s.Package) {
		return fmt.Errorf("package %q must be a package name, such as \"postfix\" or \"libssl3:amd64\"", s.Package)
	}
	// debconf-set-selections splits its lines at whitespace.
	if !strings.Contains(s.Question, "/") || strings.ContainsFunc(s.Question, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("question %q must be a question name without blanks, such as \"postfix/main_mailer_type\"", s.Question)
	}
	switch s.Type {
	case "string", "password", "boolean", "select", "multiselect":
	case "note", "text", "title", "error":
		return fmt.Errorf("type %q holds no answer", s.Type)
	case "seen":
		return errors.New("seen is a flag, not a type: tend marks every answer seen")
	default:
		return fmt.Errorf(`type %q must be "string", "password", "boolean", "select" or "multiselect"`, s.Type)
	}
	// debconf-set-selections reads one line and drops a final "\r".
	if strings.ContainsAny(s.Value, "\n\r\x00") {
		return errors.New("value must be one line, without a carriage return or NUL")
	}
	// debconf's database files escape a line break as "\n" and unescape
	// every "\n" they read, so it cannot keep these two characters.
	if strings.Contains(s.Value, `\n`) {
		return errors.New(`value must not hold a backslash followed by "n": debconf reads it back as a line break`)
	}
	switch s.Type {
	case "boolean":
		// debconf and package scripts compare with "true": "TRUE" is false.
		s.Value = strings.ToLower(s.Value)
		if s.Value != "true" && s.Value != "false" {
			return errors.New(`a boolean value is "true" or "false"`)
		}
	case "multiselect":
		if _, ok := splitChoices(s.Value); !ok {
			return errors.New(`separate multiselect choices with ", "; write \, for a comma inside a choice`)
		}
	}
	return nil
}

// debconfObserved is the question's type and its answer as plans show it
// (answerView).
type debconfObserved struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type debconfData struct {
	// Original is an adopted question before tend answered it; nil when
	// tend created the question.
	Original *debconfOriginal `json:"original,omitempty"`
}

type debconfOriginal struct {
	Type string `json:"type"`
	Seen bool   `json:"seen"`
	// Unset is set when the question held no answer of its own: debconf
	// showed its template's default, which a package's next version may
	// change.
	Unset bool `json:"unset,omitempty"`
	// Value is the original answer, unless it was a password.
	Value string `json:"value,omitempty"`
	// Backup is the file that holds an original password answer.
	Backup string `json:"backup,omitempty"`
	// Owners are the packages that owned the question. tend's writes
	// register the package of the spec they apply, which the config can
	// change: removal tells tend's owners from these.
	Owners []string `json:"owners"`
}

type debconfImpl struct{}

// Debconf manages a preseeded debconf answer.
var Debconf = resource.Define[DebconfSpec, debconfObserved, debconfData]("debconf",
	"A preseeded debconf answer on the Debian family: the value debconf holds for a package's question, which the package reads when it is installed or reconfigured. tend reconfigures nothing: list the answer in the apt_package's depends_on, so it is in place before the package is installed. Removing an answer tend created deletes it, or resets the question to the package's default once the package has registered it; removing an adopted answer restores the original. For tzdata/* and locales/* questions, use the timezone and locale types instead.",
	false, debconfImpl{})

// Questions are global in debconf's database: one value, any number of
// owners. The package is not in the ID: owners come and go with packages.
func (debconfImpl) ID(s *DebconfSpec) string { return s.Question }

// debconfPasswords is the database debconf.conf keeps password answers in,
// root-only; a password's backup is named after it.
const debconfPasswords = "/var/cache/debconf/passwords.dat"

// debconfReadScript prints a question's type, seen flag, owners, template
// description, whether it holds an answer of its own, and its value (the
// template's default when it holds none), each ending in NUL, or exits 3
// when there is no such question. A question without its template counts
// as none: debconf saves config.dat before templates.dat, so a write it
// could not finish saving leaves one, by tend only when the undo of a
// failed create fails too, and debconf-set-selections gives it a template
// again when tend writes the answer. The script loads the database
// read-only, as debconf-show does, so it takes no lock and waits for no
// other debconf.
const debconfReadScript = `use strict; use Debconf::Db; use Debconf::Question;
Debconf::Db->load(readonly => "true");
my $q = Debconf::Question->get($ARGV[0]) or exit 3;
ref $q->template or exit 3;
my $answered = defined $Debconf::Db::config->getfield($ARGV[0], "value") ? "true" : "false";
my $v = $q->value;
print join("\0", $q->type, $q->flag("seen"), $q->owners, $q->description // "", $answered, $v // ""), "\0";`

// debconfQuestion is a question as debconf's database holds it.
type debconfQuestion struct {
	Type        string
	Seen        bool
	Owners      []string
	Description string
	// Answered is set when the question holds an answer of its own; else
	// Value is its template's default.
	Answered bool
	Value    string
}

// dummy reports whether the question's template is the one
// debconf-set-selections makes for a question no package registered.
func (q debconfQuestion) dummy() bool { return q.Description == "Dummy template" }

// readQuestion reads a question through debconf's Perl modules, which
// follow debconf.conf: debconf-show hides passwords and types, and
// debconf-get-selections is in debconf-utils, which few hosts have.
func readQuestion(c *resource.Ctx, name string) (debconfQuestion, bool, error) {
	out, err := c.Exec("perl", "-e", debconfReadScript, "--", name)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 3 {
		return debconfQuestion{}, false, nil
	}
	if err != nil {
		return debconfQuestion{}, false, fmt.Errorf("read debconf question %s: %w", name, err)
	}
	q, err := parseQuestion(out)
	if err != nil {
		return debconfQuestion{}, false, fmt.Errorf("read debconf question %s: %w", name, err)
	}
	return q, true, nil
}

// parseQuestion parses debconfReadScript's output: exactly six fields,
// each ending in NUL. An error quotes the output with what follows the
// description of a password replaced by "(password)", also after a warning
// in front of the type.
func parseQuestion(out string) (debconfQuestion, error) {
	f := strings.Split(out, "\x00")
	if len(f) != 7 || f[6] != "" {
		if len(f) > 4 && strings.HasSuffix(f[0], "password") {
			f = append(f[:4], "(password)")
		}
		return debconfQuestion{}, fmt.Errorf("unexpected output %q", strings.Join(f, "\x00"))
	}
	q := debconfQuestion{Type: f[0], Seen: f[1] == "true", Description: f[3], Answered: f[4] == "true", Value: f[5]}
	if f[2] != "" {
		q.Owners = strings.Split(f[2], ", ")
	}
	return q, nil
}

func (debconfImpl) Read(c *resource.Ctx, s *DebconfSpec) (debconfObserved, bool, error) {
	if err := requireFamily("debconf", "debian"); err != nil {
		return debconfObserved{}, false, err
	}
	q, ok, err := readQuestion(c, s.Question)
	if err != nil || !ok {
		return debconfObserved{}, false, err
	}
	o, err := observeQuestion(s, q)
	return o, err == nil, err
}

// observeQuestion is what Read observes of question q for s. A dummy
// template's type is observed, for an update to set; a package's template
// of another type fails: debconf-set-selections would retype it. The
// answer is compared as the spec's type compares it, since an update gives
// the question that type; a password the host holds shows only its digest,
// whatever the spec's type.
func observeQuestion(s *DebconfSpec, q debconfQuestion) (debconfObserved, error) {
	if !q.dummy() && q.Type != s.Type {
		return debconfObserved{}, fmt.Errorf("question %s is a %s in its package's template, not a %s: set type = %q", s.Question, q.Type, s.Type, q.Type)
	}
	typ := s.Type
	if q.Type == "password" {
		typ = q.Type
	}
	return debconfObserved{Type: q.Type, Value: answerView(q.Value, typ)}, nil
}

// Conceal shows an answer observed under a spec of another type as Read
// under to shows it: a password the config now declares shows only its
// digest, also in the drift since the last apply, which is read under that
// apply's spec. A digest cannot be shown in clear again.
func (debconfImpl) Conceal(from, to *DebconfSpec, o debconfObserved) debconfObserved {
	if to.Type == "password" && from.Type != "password" && o.Type != "password" {
		o.Value = answerView(o.Value, "password")
	}
	return o
}

// Desired runs nothing: Read, which the plan runs first, checks the family.
func (debconfImpl) Desired(_ *resource.Ctx, s *DebconfSpec) (debconfObserved, error) {
	return debconfObserved{Type: s.Type, Value: answerView(s.Value, s.Type)}, nil
}

// answerView is an answer of type typ as plans show it: a password as
// "sha256:<hex>", a multiselect's choices sorted (canonicalMultiselect),
// anything else as it is.
func answerView(value, typ string) string {
	switch typ {
	case "password":
		return "sha256:" + sha256Hex([]byte(value))
	case "multiselect":
		return canonicalMultiselect(value)
	}
	return value
}

// canonicalMultiselect is a multiselect answer's choices sorted and
// deduplicated, joined with ", ": packages rewrite their order.
func canonicalMultiselect(value string) string {
	choices, _ := splitChoices(value)
	slices.Sort(choices)
	return strings.Join(slices.Compact(choices), ", ")
}

// splitChoices splits a multiselect answer into its choices as debconf's
// value_split does: at each "," followed by whitespace, except an escaped
// "\,". Choices keep their escapes ("\," and "\ "), so joining them with
// ", " gives an answer debconf splits the same way. ok is false when an
// unescaped comma has no whitespace after it: debconf keeps it inside a
// choice.
func splitChoices(value string) (choices []string, ok bool) {
	ok = true
	var cur strings.Builder
	for i := 0; i < len(value); i++ {
		switch b := value[i]; {
		case b == '\\' && i+1 < len(value) && (value[i+1] == ',' || value[i+1] == ' '):
			cur.WriteString(value[i : i+2])
			i++
		case b == ',' && i+1 < len(value) && perlSpace(value[i+1]):
			choices = append(choices, cur.String())
			cur.Reset()
			for i+1 < len(value) && perlSpace(value[i+1]) {
				i++
			}
		default:
			if b == ',' {
				ok = false
			}
			cur.WriteByte(b)
		}
	}
	if cur.Len() > 0 {
		choices = append(choices, cur.String())
	}
	return choices, ok
}

// perlSpace reports whether b is whitespace to Perl's \s.
func perlSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\v' || b == '\f' || b == '\r'
}

func (debconfImpl) Create(c *resource.Ctx, s *DebconfSpec, existing *debconfObserved) (debconfData, error) {
	if existing == nil {
		// debconf-set-selections cannot answer a question whose dummy
		// template is left without it, by a write or a removal debconf
		// could not finish saving.
		if err := clearQuestion(c, s.Question, false, false); err != nil {
			return debconfData{}, err
		}
		if err := writeAnswer(c, s.Package, s.Question, s.Type, s.Value, nil); err != nil {
			return debconfData{}, errors.Join(err, undoFailedWrite(c, s, debconfData{}))
		}
		return debconfData{}, nil
	}
	q, ok, err := readQuestion(c, s.Question)
	if err != nil {
		return debconfData{}, err
	}
	if !ok {
		return debconfData{}, fmt.Errorf("debconf question %s disappeared during apply", s.Question)
	}
	// Recorded whether or not tend writes now: a later update may register
	// the package, or another one, and cannot change the undo data.
	o := &debconfOriginal{Type: q.Type, Seen: q.Seen, Owners: q.Owners, Unset: !q.Answered}
	switch {
	case !q.Answered:
	case q.Type == "password":
		if o.Backup, err = writeBackup(c, "debconf "+s.Question, debconfPasswords, q.Value); err != nil {
			return debconfData{}, err
		}
	default:
		o.Value = q.Value
	}
	d := debconfData{Original: o}
	if want, _ := (debconfImpl{}).Desired(c, s); *existing != want {
		if err := writeAnswer(c, s.Package, s.Question, s.Type, s.Value, nil); err != nil {
			return debconfData{}, errors.Join(err, undoFailedWrite(c, s, d), removeBackup(o.Backup))
		}
	}
	return d, nil
}

// undoFailedWrite undoes what a failed write of Create left, as removing
// the answer it would have recorded d for does: debconf saves config.dat
// (and passwords.dat) before templates.dat, so a write it could not finish
// saving has changed an adopted question's answer, or left a new question
// without its template, or its dummy template without the question.
func undoFailedWrite(c *resource.Ctx, s *DebconfSpec, d debconfData) error {
	return (debconfImpl{}).Delete(c, s, state.Owned, d)
}

func (debconfImpl) Update(c *resource.Ctx, s *DebconfSpec, current debconfObserved, _ debconfData) error {
	value := s.Value
	if current.Value == answerView(s.Value, s.Type) {
		// Only the type changes: the answer stays as the host has it, which
		// differs when value is in ignore_changes.
		q, ok, err := readQuestion(c, s.Question)
		if err != nil {
			return err
		}
		if ok {
			value = q.Value
		}
	}
	return writeAnswer(c, s.Package, s.Question, s.Type, value, nil)
}

// Delete works from the undo data, whatever the ownership: an answer is
// part of a database others own, so what Create found is put back. Each
// step can run again after a partial failure, and the backup goes last.
func (debconfImpl) Delete(c *resource.Ctx, s *DebconfSpec, _ state.Ownership, d debconfData) error {
	q, ok, err := readQuestion(c, s.Question)
	if err != nil {
		return err
	}
	o := d.Original
	var u debconfUndo
	switch {
	case ok:
		u = undoAnswer(s, d, q)
	case o == nil:
		// Gone: a purge's db_purge or a person removed it; or it is left
		// without its template, which reads as no question, by a create
		// whose write debconf could not finish saving: the package goes,
		// and the question with it.
		u.unregister = []string{s.Package}
	}
	if u.restore {
		value := ""
		if !o.Unset {
			if value, err = o.answer(s); err != nil {
				return err
			}
		}
		if err := writeAnswer(c, s.Package, s.Question, u.typ, value, &o.Seen); err != nil {
			return err
		}
	}
	// Also when the question is gone: an earlier removal that could not
	// save templates.dat left its dummy template, which goes now.
	if err := clearQuestion(c, s.Question, u.unset, u.unseen, u.unregister...); err != nil {
		return err
	}
	if o != nil {
		return removeBackup(o.Backup)
	}
	return nil
}

// debconfUndo is what removing an answer does to its question: write the
// original answer back as the package, with type typ, when restore is set;
// then remove the question's own answer when unset is set, clear its seen
// flag when unseen is, and drop the owners in unregister (clearQuestion).
type debconfUndo struct {
	restore    bool
	typ        string
	unset      bool
	unseen     bool
	unregister []string
}

// undoAnswer decides from the undo data d, never from the ownership, how
// to remove the answer of s from question q, which is there.
//   - Adopted: the original answer is written back with its seen flag, as
//     its original type while the template is a dummy, else as the
//     template's, which tend never retypes. The write registers the
//     package. An original that was no answer of its own, but the
//     template's default, is removed again, so the template's default
//     applies, also the one a package's next version brings.
//   - Created: the answer is removed and seen cleared, as if the package
//     had been installed without it.
//
// Then the owners tend's writes added go, and debconf deletes a question
// left without owners, with its dummy template. While the template is a
// dummy, no package registered the question: every owner the question did
// not have before tend is a preseed's, tend's under whichever package the
// config named, so all go, and a question tend created is deleted. Once a
// package's template registered it, its owners are packages too, and only
// the spec's package goes, unless it owned the question before tend, or
// tend created the question and the package is its only owner: the
// package's own question then stays.
func undoAnswer(s *DebconfSpec, d debconfData, q debconfQuestion) debconfUndo {
	var u debconfUndo
	var before []string
	owners := q.Owners
	if o := d.Original; o != nil {
		u.restore, u.typ, u.unset, before = true, q.Type, o.Unset, o.Owners
		if q.dummy() {
			u.typ = o.Type
		}
		if !slices.Contains(owners, s.Package) {
			owners = append(slices.Clone(owners), s.Package)
		}
	} else {
		u.unset, u.unseen = true, true
	}
	for _, owner := range owners {
		switch {
		case slices.Contains(before, owner):
		case q.dummy(),
			owner == s.Package && (d.Original != nil || len(owners) > 1):
			u.unregister = append(u.unregister, owner)
		}
	}
	return u
}

// answer is the adopted answer, a password's from its backup.
func (o *debconfOriginal) answer(s *DebconfSpec) (string, error) {
	if o.Backup == "" {
		return o.Value, nil
	}
	b, err := os.ReadFile(o.Backup)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("cannot restore debconf %q: backup %s of its original password is missing; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", s.Question, o.Backup)
	}
	return string(b), err
}

// writeAnswer answers question q of owner with value, of type typ, through
// debconf-set-selections, waiting for other debconf, apt and dpkg runs
// (aptRun). It adds the owner, makes a dummy template when the question
// has no template, sets the template's type, and marks the question seen,
// or sets seen to *seen when it is not nil. Debconf's commands split their
// input at whitespace; debconf-set-selections alone takes the rest of the
// line as the value, so whitespace in it is kept. A password first moves
// the question to the database that keeps passwords (debconfMoveScript).
func writeAnswer(c *resource.Ctx, owner, q, typ, value string, seen *bool) error {
	if typ == "password" {
		if err := debconfSave(c, resource.Command{Name: "perl", Args: []string{"-e", debconfMoveScript, "--", q}}); err != nil {
			return fmt.Errorf("move debconf question %s to the passwords database: %w", q, err)
		}
	}
	args, input := selectionInput(owner, q, typ, value, seen)
	return debconfSave(c, resource.Command{Name: "debconf-set-selections", Args: args, Stdin: input})
}

// debconfMoveScript moves a question out of a database that rejects
// passwords into the first one that takes them: from the world-readable
// config.dat (Reject-Type: password) to the root-only passwords.dat, in
// debconf.conf's stack. debconf picks a question's database only when it
// creates the question, so a password written to a question that was
// another type would stay readable by every user. The owners, fields
// (template, value), flags and variables move along. The passwords
// database is saved first, and a failure to save it ends the script before
// config.dat drops the question, though debconf.conf does not require it.
const debconfMoveScript = `use strict; use Debconf::Db;
Debconf::Db->load;
my $name = $ARGV[0];
my $db = $Debconf::Db::config;
$db->isa("Debconf::DbDriver::Stack") or exit 0;
my ($from) = grep { $_->exists($name) } @{$db->{stack}};
exit 0 if !$from || $from->{readonly} || $from->accept($name, "password");
my ($to) = grep { !$_->{readonly} && $_->accept($name, "password") } @{$db->{stack}};
$to or die "no debconf database takes passwords\n";
my @owners = $from->owners($name);
$to->addowner($name, $_, "password") for @owners;
$to->setfield($name, $_, $from->getfield($name, $_)) for $from->fields($name);
$to->setflag($name, $_, $from->getflag($name, $_)) for $from->flags($name);
$to->setvariable($name, $_, $from->getvariable($name, $_)) for $from->variables($name);
$to->{required} = 1;
$to->shutdown;
$from->removeowner($name, $_) for @owners;
$from->shutdown;`

// debconfSave runs cmd, which writes debconf's database, through aptRun,
// and fails on the warnings of a database debconf could not save too
// (saveError).
func debconfSave(c *resource.Ctx, cmd resource.Command) error {
	out, err := aptRun(c, func(int) resource.Command { return cmd })
	if err != nil {
		return err
	}
	return saveError(cmd.Name, out)
}

// saveError is an error holding debconf's database warnings in the output
// of a command that exited 0, or nil. debconf only warns when it cannot
// write a database, as on a full disk, and keeps the answers it had.
func saveError(name, out string) error {
	var warnings []string
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "debconf: DbDriver ") && strings.Contains(line, " warning: ") {
			warnings = append(warnings, strings.TrimSpace(line))
		}
	}
	if warnings == nil {
		return nil
	}
	return fmt.Errorf("%s: %s", name, strings.Join(warnings, "\n"))
}

// selectionInput is debconf-set-selections' arguments and input for
// writeAnswer. With seen, -u keeps the answer line from marking the
// question seen, and a seen line before it sets the flag. The answer line
// comes last, since a line ending in "\" continues on the next. A line
// break, which only an original answer can hold, is written as "\n":
// debconf's database files keep it so, and read it back as a line break.
func selectionInput(owner, q, typ, value string, seen *bool) (args []string, input string) {
	line := owner + " " + q + " " + typ + " " + strings.ReplaceAll(value, "\n", `\n`) + "\n"
	if seen == nil {
		return nil, line
	}
	return []string{"-u"}, fmt.Sprintf("%s %s seen %t\n", owner, q, *seen) + line
}

// clearQuestion runs debconfClearScript on question q, through debconfSave:
// with unset, the question's own answer goes; with unseen, its seen flag;
// then the owners go, and a dummy template left without its question.
func clearQuestion(c *resource.Ctx, q string, unset, unseen bool, owners ...string) error {
	args := []string{"-e", debconfClearScript, "--", q, "", ""}
	if unset {
		args[4] = "unset"
	}
	if unseen {
		args[5] = "unseen"
	}
	if err := debconfSave(c, resource.Command{Name: "perl", Args: append(args, owners...)}); err != nil {
		return fmt.Errorf("clear debconf question %s: %w", q, err)
	}
	return nil
}

// debconfClearScript undoes what debconf-set-selections cannot to question
// ARGV[0]. With ARGV[1] "unset", it removes the question's own answer, so
// the template's default applies, also the one a package's next version
// brings (debconf-communicate's RESET would write the current default as
// the answer); with ARGV[2] "unseen", it clears the seen flag. The owners
// that follow go, and debconf deletes a question left without owners,
// with its template. Last, a dummy template left without its question
// goes, which debconf-set-selections could not answer again ("Cannot find
// a question"). It saves nothing when nothing changed. debconf saves the
// config databases before templates.dat, and every database is made
// required here, as config.dat and templates.dat are: a failed save exits
// before templates.dat is written, so a question never loses its template
// (passwords.dat would only warn and go on), and running the script again
// finishes the work.
const debconfClearScript = `use strict; use Debconf::Db; use Debconf::Question;
Debconf::Db->load;
my ($name, $unset, $unseen, @owners) = @ARGV;
my ($config, $templates) = ($Debconf::Db::config, $Debconf::Db::templates);
if (my $q = Debconf::Question->get($name)) {
	$config->removefield($name, "value") if $unset;
	$q->flag("seen", "false") if $unseen;
	$q->removeowner($_) for @owners;
}
if (!$config->exists($name) && ($templates->getfield($name, "description") // "") eq "Dummy template") {
	$templates->removeowner($name, $_) for grep { !$config->exists($_) } $templates->owners($name);
}
$_->{required} = 1 for $config, $templates, $config->isa("Debconf::DbDriver::Stack") ? @{$config->{stack}} : ();
Debconf::Db->save;`
