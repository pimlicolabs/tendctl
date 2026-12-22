package resources

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// CronEnvSpec is a variable in a user's crontab.
type CronEnvSpec struct {
	User  string `hcl:"user" json:"user" doc:"Whose crontab."`
	Name  string `hcl:"name" json:"name" doc:"Variable name, such as \"MAILTO\", \"PATH\", \"SHELL\" or \"CRON_TZ\" (cronie only). Not LOGNAME or USER: cron sets them from the account."`
	Value string `hcl:"value" json:"value" doc:"Its value; \"\" for MAILTO turns mail off. Plans show it and state keeps it: keep secrets out."`
}

// cronEnvName is a variable name every supported cron and shell take.
var cronEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// cronAccountVars are the variables cron sets from the user's account,
// whatever the crontab says, and which cron does it.
var cronAccountVars = map[string]string{"LOGNAME": "cron", "USER": "cronie (RHEL family)"}

// cronEnvLineMax is the longest variable line Debian's crontab installs: a
// longer one is read as a job, and refused as a "bad minute". cronie takes
// longer ones.
const cronEnvLineMax = 998

func (s *CronEnvSpec) Normalize() error {
	if err := checkAccountName("user", s.User); err != nil {
		return err
	}
	switch {
	case !cronEnvName.MatchString(s.Name):
		return fmt.Errorf("name %q must be a variable name: letters, digits and _, not starting with a digit", s.Name)
	case cronAccountVars[s.Name] != "":
		return fmt.Errorf("name %s cannot be set: %s sets it from the user's account, and its jobs never see another value", s.Name, cronAccountVars[s.Name])
	case strings.IndexFunc(s.Value, unicode.IsControl) >= 0:
		return errors.New("value must be one line, without control characters")
	case strings.Trim(s.Value, cronBlanks) != s.Value:
		// Debian 13's cron drops trailing blanks even inside quotes.
		return errors.New("value must not start or end with a blank: cron drops them")
	case strings.Contains(s.Value, `"`) && strings.Contains(s.Value, "'"):
		return errors.New(`value must not hold both " and ': cron reads no escapes`)
	case len(varLine(s.Name, s.Value)) > cronEnvLineMax:
		return fmt.Errorf("value is too long: the line that sets %s would be %d bytes, and crontab takes at most %d", s.Name, len(varLine(s.Name, s.Value)), cronEnvLineMax)
	}
	return nil
}

type cronEnvObserved struct {
	Value string `json:"value"`
}

type cronEnvData struct {
	// Line is an adopted variable's line, as it was.
	Line string `json:"line,omitempty"`
}

type cronEnvImpl struct{}

// CronEnv manages a variable in a user's crontab.
var CronEnv = resource.Define[CronEnvSpec, cronEnvObserved, cronEnvData]("cron_env",
	`A variable in a user's crontab, such as MAILTO or PATH: the line above every entry that sets it, or a NAME="value" line added at the top. It applies to every entry down to a later line that sets it again, which tend leaves alone. Cron passes the value to jobs as is, without expanding $. Removing it deletes the line, or puts back the line it replaced; a crontab left empty is removed.`,
	false, cronEnvImpl{})

func (cronEnvImpl) ID(s *CronEnvSpec) string { return s.User + ": " + s.Name }

// DeleteBeforeReplace: under a new name or user, the line must come back as
// it was before tend took it on, to be adopted again, not duplicated.
func (cronEnvImpl) DeleteBeforeReplace() {}

// findVar returns the index of the line of the variable of s, or -1: the
// line above every entry that sets it. cron gives each entry the variables
// set above it, so that line reaches every entry; a line below an entry
// sets it again for the entries under it, someone's own, and is never
// tend's. Of several lines above every entry, cron uses the last; tend can
// tell it as its own only while it holds the spec's value, and fails
// otherwise rather than change a line someone added.
func findVar(lines []string, s *CronEnvSpec) (int, error) {
	i, n := -1, 0
	for k, l := range lines {
		cl := classifyLine(l)
		if cl.kind == cronJob {
			break
		}
		if cl.kind == cronVariable && cl.name == s.Name {
			i, n = k, n+1
		}
	}
	if n > 1 && classifyLine(lines[i]).value != s.Value {
		return -1, fmt.Errorf("%s's crontab sets %s %d times above its first entry: delete the extra lines", s.User, s.Name, n)
	}
	return i, nil
}

// varLine is the line that sets name to value, in double quotes, or in
// single quotes when the value holds a double one. An empty value needs
// them: Ubuntu 24.04's cron refuses NAME=.
func varLine(name, value string) string {
	if strings.Contains(value, `"`) {
		return name + "='" + value + "'"
	}
	return name + `="` + value + `"`
}

func (cronEnvImpl) Read(c *resource.Ctx, s *CronEnvSpec) (cronEnvObserved, bool, error) {
	lines, err := readCrontab(c, s.User)
	if errors.Is(err, errNoUser) || errors.Is(err, errNoCrontab) || errors.Is(err, errDenied) {
		return cronEnvObserved{}, false, nil
	}
	if err != nil {
		return cronEnvObserved{}, false, err
	}
	i, err := findVar(lines, s)
	if err != nil || i < 0 {
		return cronEnvObserved{}, false, err
	}
	return cronEnvObserved{Value: classifyLine(lines[i]).value}, true, nil
}

func (cronEnvImpl) Desired(c *resource.Ctx, s *CronEnvSpec) (cronEnvObserved, error) {
	return cronEnvObserved{Value: s.Value}, nil
}

func (cronEnvImpl) Create(c *resource.Ctx, s *CronEnvSpec, _ *cronEnvObserved) (cronEnvData, error) {
	return convergeCronEnv(c, s)
}

// Update sets the variable again; the undo data stays as Create recorded
// it.
func (cronEnvImpl) Update(c *resource.Ctx, s *CronEnvSpec, _ cronEnvObserved, _ cronEnvData) error {
	_, err := convergeCronEnv(c, s)
	return err
}

// convergeCronEnv sets the variable in the user's crontab, read anew, and
// returns the line it replaced.
func convergeCronEnv(c *resource.Ctx, s *CronEnvSpec) (cronEnvData, error) {
	lines, err := crontabToChange(c, s.User)
	if err != nil {
		return cronEnvData{}, err
	}
	out, d, err := convergeVar(lines, s)
	if err != nil {
		return cronEnvData{}, err
	}
	return d, writeCrontab(c, s.User, lines, out)
}

// convergeVar is lines with the variable of s set: its line rewritten when
// the value differs, else a line added at the top, above every entry. d
// holds the line it found.
func convergeVar(lines []string, s *CronEnvSpec) (out []string, d cronEnvData, err error) {
	i, err := findVar(lines, s)
	if err != nil {
		return nil, d, err
	}
	out = slices.Clone(lines)
	if i < 0 {
		return slices.Insert(out, 0, varLine(s.Name, s.Value)), d, nil
	}
	if classifyLine(lines[i]).value != s.Value {
		out[i] = varLine(s.Name, s.Value)
	}
	return out, cronEnvData{Line: lines[i]}, nil
}

// Delete puts back the line Create found, from the undo data alone,
// whatever the ownership, or deletes the variable's line.
func (cronEnvImpl) Delete(c *resource.Ctx, s *CronEnvSpec, _ state.Ownership, d cronEnvData) error {
	lines, ok, err := crontabToRestore(c, s.User, fmt.Sprintf("cron_env %q", cronEnvImpl{}.ID(s)))
	if err != nil || !ok {
		return err
	}
	out, err := removeVar(lines, s, d)
	if err != nil {
		return err
	}
	return writeCrontab(c, s.User, lines, out)
}

// removeVar undoes the variable of s in lines: its line becomes d's, or
// goes. Lines below an entry that set it are not tend's.
func removeVar(lines []string, s *CronEnvSpec, d cronEnvData) ([]string, error) {
	i, err := findVar(lines, s)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(lines)
	switch {
	case i < 0:
	case d.Line == "":
		out = slices.Delete(out, i, i+1)
	default:
		out[i] = d.Line
	}
	return out, nil
}
