package resources

import (
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// DebconfSpec is a preseeded debconf answer.
type DebconfSpec struct {
	Package  string `hcl:"package" json:"package" doc:"Package that asks the question, such as \"postfix\": the question's owner, the first field of a debconf-get-selections line."`
	Question string `hcl:"question" json:"question" doc:"Question name, such as \"postfix/main_mailer_type\"."`
	Type     string `hcl:"type" json:"type" doc:"Question type: \"string\", \"password\", \"boolean\", \"select\" or \"multiselect\". Once the package is installed, it must be the type in the package's template."`
	// Value has no omitempty: "" is an answer. The stored spec keeps a
	// password, in the root-only state directory; plans show its digest.
	Value string `hcl:"value" json:"value" doc:"The answer: \"true\" or \"false\" for a boolean; for a multiselect, the choices separated by \", \", in any order. For a password, plans show only its SHA-256, from which a weak one can be guessed: pass it through a variable with sensitive = true, and they show a digest that says nothing about it. Packages such as mysql-server, slapd and ddclient clear a password once they have used it: list value in ignore_changes, or tend writes it back."`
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

type debconfImpl struct{}

// Debconf manages a preseeded debconf answer.
var Debconf = resource.Define[DebconfSpec, debconfObserved, struct{}]("debconf",
	"A preseeded debconf answer on the Debian family: the value debconf holds for a package's question, which the package reads when it is installed or reconfigured. tend reconfigures nothing: list the answer in the apt_package's depends_on, so it is in place before the package is installed. For tzdata/* and locales/* questions, use the timezone and locale types instead. Removing it leaves the answer.",
	false, debconfImpl{})

// Questions are global in debconf's database: one value, any number of
// owners. The package is not in the ID: owners come and go with packages.
func (debconfImpl) ID(s *DebconfSpec) string { return s.Question }

// Setting: debconf keeps one answer per question, for the package that
// asks it.
func (debconfImpl) Setting(*resource.Ctx, *DebconfSpec) bool { return true }

// debconfReadScript prints a question's type, its template's description
// and its value (the template's default when it holds no answer), each
// ending in NUL, or exits 3 when there is no such question. A question
// without its template counts as none: debconf saves config.dat before
// templates.dat, so a write it could not finish saving leaves one, and
// debconf-set-selections gives it a template again when tend writes the
// answer. The script loads the database read-only, as debconf-show does, so
// it takes no lock and waits for no other debconf.
const debconfReadScript = `use strict; use Debconf::Db; use Debconf::Question;
Debconf::Db->load(readonly => "true");
my $q = Debconf::Question->get($ARGV[0]) or exit 3;
ref $q->template or exit 3;
print join("\0", $q->type, $q->description // "", $q->value // ""), "\0";`

// debconfQuestion is a question as debconf's database holds it.
type debconfQuestion struct {
	Type        string
	Description string
	Value       string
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
	if err = c.Misread("perl", err); err != nil {
		return debconfQuestion{}, false, fmt.Errorf("read debconf question %s: %w", name, err)
	}
	return q, true, nil
}

// parseQuestion parses debconfReadScript's output: exactly three fields,
// each ending in NUL. An error quotes the output with what follows the
// description of a password replaced by "(password)", also after a warning
// in front of the type.
func parseQuestion(out string) (debconfQuestion, error) {
	f := strings.Split(out, "\x00")
	if len(f) != 4 || f[3] != "" {
		if len(f) > 2 && strings.HasSuffix(f[0], "password") {
			f = append(f[:2], "(password)")
		}
		return debconfQuestion{}, fmt.Errorf("unexpected output %q", strings.Join(f, "\x00"))
	}
	return debconfQuestion{Type: f[0], Description: f[1], Value: f[2]}, nil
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
// whatever the spec's type, unless it is the answer the spec has in clear.
func observeQuestion(s *DebconfSpec, q debconfQuestion) (debconfObserved, error) {
	if !q.dummy() && q.Type != s.Type {
		return debconfObserved{}, fmt.Errorf("question %s is a %s in its package's template, not a %s: set type = %q", s.Question, q.Type, s.Type, q.Type)
	}
	typ := s.Type
	if q.Type == "password" && answerView(q.Value, typ) != answerView(s.Value, typ) {
		typ = q.Type
	}
	return debconfObserved{Type: q.Type, Value: answerView(q.Value, typ)}, nil
}

// Conceal shows an answer observed under a spec of another type as Read
// under to shows it: a password the config now declares shows only its
// digest, also in the drift since the last apply, which is read under that
// apply's spec. A digest cannot be shown in clear again.
func (debconfImpl) Conceal(_ *resource.Ctx, from, to *DebconfSpec, o debconfObserved) debconfObserved {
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

func (debconfImpl) Create(c *resource.Ctx, s *DebconfSpec, existing *debconfObserved) (struct{}, error) {
	if existing == nil {
		if err := dropOrphanTemplate(c, s.Question); err != nil {
			return struct{}{}, err
		}
	} else if want, err := (debconfImpl{}).Desired(c, s); err != nil || *existing == want {
		return struct{}{}, err
	}
	return struct{}{}, writeAnswer(c, s.Package, s.Question, s.Type, s.Value)
}

func (debconfImpl) Update(c *resource.Ctx, s *DebconfSpec, current debconfObserved, _ struct{}) error {
	q, ok, err := readQuestion(c, s.Question)
	if err != nil {
		return err
	}
	typ, value := s.Type, s.Value
	if ok {
		if typ, value, err = updatedAnswer(s, q, current); err != nil {
			return err
		}
	}
	return writeAnswer(c, s.Package, s.Question, typ, value)
}

// updatedAnswer is the type and answer an update of question q writes: the
// spec's, but what current already has equal stays as q has it, which
// differs when ignore_changes lists it. A password is never written as
// another type, which every user could read.
func updatedAnswer(s *DebconfSpec, q debconfQuestion, current debconfObserved) (typ, value string, err error) {
	typ, value = s.Type, s.Value
	if current.Type == s.Type {
		typ = q.Type
	}
	if current.Value == answerView(s.Value, s.Type) {
		value = q.Value
	}
	if s.Type == "password" && typ != "password" {
		return "", "", fmt.Errorf("question %s is a %s on the host, whose answers every user can read: take type out of ignore_changes, so tend makes it a password", s.Question, typ)
	}
	return typ, value, nil
}

func (debconfImpl) Delete(*resource.Ctx, *DebconfSpec, struct{}) error { return nil }

// writeAnswer answers question q of owner with value, of type typ, through
// debconf-set-selections, waiting for other debconf, apt and dpkg runs
// (aptRun). It adds the owner, makes a dummy template when the question
// has no template, sets the template's type, and marks the question seen.
// Debconf's commands split their input at whitespace;
// debconf-set-selections alone takes the rest of the line as the value, so
// whitespace in it is kept. A line break, which only an answer the host
// holds can have (Update), is written as "\n": debconf's database files
// keep it so, and read it back as a line break. A password first moves the
// question to the database that keeps passwords (debconfMoveScript).
func writeAnswer(c *resource.Ctx, owner, q, typ, value string) error {
	if typ == "password" {
		if err := debconfSave(c, resource.Command{Name: "perl", Args: []string{"-e", debconfMoveScript, "--", q}}); err != nil {
			return fmt.Errorf("move debconf question %s to the passwords database: %w", q, err)
		}
	}
	line := owner + " " + q + " " + typ + " " + strings.ReplaceAll(value, "\n", `\n`) + "\n"
	return debconfSave(c, resource.Command{Name: "debconf-set-selections", Stdin: line})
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
	return saveError(c, cmd.Name, out)
}

// saveError is an error holding debconf's database warnings in the output
// of a command that exited 0, or nil. debconf only warns when it cannot
// write a database, as on a full disk, and keeps the answers it had.
func saveError(c *resource.Ctx, name, out string) error {
	var warnings []string
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "debconf: DbDriver ") && strings.Contains(line, " warning: ") {
			warnings = append(warnings, strings.TrimSpace(line))
		}
	}
	if warnings == nil {
		return nil
	}
	return fmt.Errorf("%s: %s", name, c.Shown(strings.Join(warnings, "\n")))
}

// dropOrphanTemplate removes question q's dummy template when there is no
// such question, through debconfSave: debconf saves templates.dat after
// warning that it could not save passwords.dat, and debconf-set-selections
// cannot answer a question left so ("Cannot find a question").
func dropOrphanTemplate(c *resource.Ctx, q string) error {
	if err := debconfSave(c, resource.Command{Name: "perl", Args: []string{"-e", debconfOrphanScript, "--", q}}); err != nil {
		return fmt.Errorf("remove the template left of debconf question %s: %w", q, err)
	}
	return nil
}

// debconfOrphanScript is dropOrphanTemplate's. It saves nothing when
// nothing changed.
const debconfOrphanScript = `use strict; use Debconf::Db;
Debconf::Db->load;
my $name = $ARGV[0];
my ($config, $templates) = ($Debconf::Db::config, $Debconf::Db::templates);
if (!$config->exists($name) && ($templates->getfield($name, "description") // "") eq "Dummy template") {
	$templates->removeowner($name, $_) for grep { !$config->exists($_) } $templates->owners($name);
}
Debconf::Db->save;`
