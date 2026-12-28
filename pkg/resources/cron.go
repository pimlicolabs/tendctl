package resources

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// A user's crontab, shared by cron_job and cron_env. tend reads and writes
// it with the crontab command alone, never the spool files: their paths,
// owners and SELinux labels differ by family, and crontab checks every line
// before it installs them.

// What keeps tend from reading a user's crontab. Read reports the resource
// absent on each: the same apply can create the user, install crontab or
// allow the user in /etc/cron.allow. readCrontab names the user before what
// errNoUser and errDenied say.
var (
	errNoUser    = errors.New("does not exist")
	errNoCrontab = errors.New("crontab is not installed")
	errDenied    = errors.New("may not use crontab")
)

// readCrontab returns the lines of user's crontab, without their line
// breaks: none when the user has no crontab. It fails with errNoUser,
// errNoCrontab or errDenied when it cannot know them.
func readCrontab(c *resource.Ctx, user string) ([]string, error) {
	if _, ok, err := getentEntry(c, "passwd", user, 7); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("user %s %w", user, errNoUser)
	}
	// Standard output alone: crontab says on stderr what it does on the
	// way, such as creating /var/spool/cron on Fedora's first -l.
	out, err := c.Output(resource.Command{Name: "crontab", Args: []string{"-l", "-u", user}})
	if err := crontabListError(user, err); err != nil {
		return nil, err
	}
	return splitCrontab(out), nil
}

// crontabListError is what an error of crontab -l for user says: nil when it
// ran, and when the user has no crontab; errNoCrontab, errDenied, or err itself.
// The agent's LC_ALL=C keeps crontab's messages untranslated.
func crontabListError(user string, err error) error {
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case resource.CommandMissing(err):
		return errNoCrontab
	case !errors.As(err, &exit) || exit.ExitCode() != 1:
		return err
	case strings.Contains(resource.Printed(err), "no crontab for "):
		return nil
	case strings.Contains(resource.Printed(err), "cannot use this program"):
		// Debian's cron: /etc/cron.allow or /etc/cron.deny binds root's -u.
		return fmt.Errorf("%s %w", user, errDenied)
	}
	return err
}

// splitCrontab splits crontab -l's output into lines.
func splitCrontab(out string) []string {
	if out == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(out, "\n"), "\n")
}

// writeCrontab installs lines as user's crontab, read as old: nothing when
// they are the same, crontab -r when only blank lines are left. crontab
// installs a crontab whole, or nothing when a line is wrong, anyone's.
func writeCrontab(c *resource.Ctx, user string, old, lines []string) error {
	if slices.Equal(old, lines) || blankLines(lines) && blankLines(old) {
		return nil
	}
	// cronie 1.6 and later (EL10, Fedora) copy the replaced crontab to the
	// caller's ~/.cache/crontab on every write: give it a directory that
	// goes with the write.
	cache, err := os.MkdirTemp("", "tend-crontab-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(cache)
	cmd := resource.Command{Name: "crontab", Env: []string{"XDG_CACHE_HOME=" + cache}}
	if blankLines(lines) {
		cmd.Args = []string{"-r", "-u", user}
	} else {
		// crontab refuses a last line without its line break.
		cmd.Args, cmd.Stdin = []string{"-u", user, "-"}, strings.Join(lines, "\n")+"\n"
	}
	_, err = c.Run(cmd)
	return err
}

// blankLines reports whether every line is empty or blanks.
func blankLines(lines []string) bool {
	for _, l := range lines {
		if strings.Trim(l, cronBlanks) != "" {
			return false
		}
	}
	return true
}

// crontabToChange reads user's crontab for Create and Update, with the
// message that says what to do when it cannot.
func crontabToChange(c *resource.Ctx, user string) ([]string, error) {
	lines, err := readCrontab(c, user)
	switch {
	case errors.Is(err, errNoCrontab):
		return nil, fmt.Errorf(`%w: install it first, with apt_package "cron" (Debian family) or dnf_package "cronie" (RHEL family) in depends_on`, err)
	case errors.Is(err, errDenied):
		return nil, deniedError(err)
	}
	return lines, err
}

// deniedError is err, an errDenied, with what to do about it.
func deniedError(err error) error {
	return fmt.Errorf("%w: list it in /etc/cron.allow, or remove it from /etc/cron.deny", err)
}

// crontabToDeleteFrom reads user's crontab for Delete; what is the resource,
// as `cron_job "root: backup"`. ok is false when there is nothing to
// remove: the user is gone, or crontab is and so is the user's spool file.
// With crontab gone but the spool file there, what the resource wrote
// remains, and removing it needs crontab back.
func crontabToDeleteFrom(c *resource.Ctx, user, what string) (lines []string, ok bool, err error) {
	lines, err = readCrontab(c, user)
	switch {
	case errors.Is(err, errNoUser):
		return nil, false, nil
	case errors.Is(err, errNoCrontab):
		o, err := facts.ReadOS()
		if err != nil {
			return nil, false, err
		}
		if _, err := os.Lstat(cronSpool(o.Family, user)); errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		} else if err != nil {
			return nil, false, err
		}
		return nil, false, fmt.Errorf(`crontab is needed to remove %s: remove it before the cron or cronie package (depends_on), or forget it with a removed block (on_remove = "forget")`, what)
	case errors.Is(err, errDenied):
		return nil, false, deniedError(err)
	case err != nil:
		return nil, false, err
	}
	return lines, true, nil
}

// cronSpool is the file crontab keeps user's crontab in. Removing the cron
// or cronie package leaves it.
func cronSpool(family, user string) string {
	if family == "debian" {
		return "/var/spool/cron/crontabs/" + user
	}
	return "/var/spool/cron/" + user
}

// cronBlanks separate the fields of a crontab line.
const cronBlanks = " \t"

// cronLineKind is what a crontab line is to cron.
type cronLineKind int

const (
	cronOther cronLineKind = iota
	cronBlank
	cronComment
	cronVariable
	cronJob
)

// cronLine is a crontab line as cron reads it.
type cronLine struct {
	kind cronLineKind
	// A job's schedule, its fields joined by one space, and its command,
	// without the blanks that end it.
	schedule, command string
	// A variable's name and value, without their quotes.
	name, value string
}

// cronVariableStart is the start of a variable line, after its leading
// blanks: a name, in quotes or not, then "=". cron tries it before a job.
var cronVariableStart = regexp.MustCompile(`^("[^"]*"|'[^']*'|[^ \t=]+)[ \t]*=`)

// classifyLine reads a crontab line, without its line break, as cron does.
// A \r stays in the command or value it ends.
func classifyLine(text string) cronLine {
	s := strings.TrimLeft(text, cronBlanks)
	switch {
	case s == "":
		return cronLine{kind: cronBlank}
	case s[0] == '#':
		return cronLine{kind: cronComment}
	}
	if m := cronVariableStart.FindStringSubmatch(s); m != nil {
		return cronLine{kind: cronVariable, name: unquote(m[1]), value: unquote(strings.Trim(s[len(m[0]):], cronBlanks))}
	}
	n := 5
	if s[0] == '@' {
		n = 1
	}
	var fields []string
	rest := s
	for range n {
		var f string
		f, rest = cutCronField(rest)
		fields = append(fields, f)
	}
	command := strings.TrimRight(rest, cronBlanks)
	if fields[n-1] == "" || command == "" || n == 1 && len(fields[0]) == 1 {
		return cronLine{kind: cronOther}
	}
	return cronLine{kind: cronJob, schedule: strings.Join(fields, " "), command: command}
}

// cutCronField returns the first field of s, which starts with no blank,
// and what follows it, without the blanks after the field.
func cutCronField(s string) (field, rest string) {
	i := strings.IndexAny(s, cronBlanks)
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimLeft(s[i:], cronBlanks)
}

// unquote removes one pair of matching outer quotes.
func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}
