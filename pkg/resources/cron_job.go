package resources

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// CronJobSpec is an entry in a user's crontab.
type CronJobSpec struct {
	Name     string `hcl:"name" json:"name" doc:"Identifies the entry: tend writes \"# tend: <name>\" on the line above it. Unique in the user's crontab."`
	User     string `hcl:"user" json:"user" doc:"Whose crontab."`
	Schedule string `hcl:"schedule" json:"schedule" doc:"When it runs: five fields (minute, hour, day of month, month, day of week), as in \"30 2 * * 1-5\", or one of @reboot, @hourly, @daily, @midnight, @weekly, @monthly, @yearly, @annually."`
	Command  string `hcl:"command" json:"command" doc:"The command, run with the crontab's SHELL (default /bin/sh) from the user's home. Written as is: an unescaped % ends it and starts its standard input, so write \\% for a literal one. Plans show it and state keeps it: keep secrets out, in a file it reads."`
}

// cronCommandMax is the longest command Debian's crontab installs; cronie
// takes longer ones.
const cronCommandMax = 998

func (s *CronJobSpec) Normalize() error {
	if err := checkAccountName("user", s.User); err != nil {
		return err
	}
	switch {
	case s.Name == "":
		return errors.New("name must not be empty")
	case strings.IndexFunc(s.Name, unicode.IsControl) >= 0:
		return errors.New("name must be one line, without control characters")
	case strings.TrimSpace(s.Name) != s.Name:
		return errors.New("name must not start or end with a blank")
	}
	schedule, err := checkSchedule(s.Schedule)
	if err != nil {
		return err
	}
	s.Schedule = schedule
	// file() keeps the final newline.
	s.Command = strings.TrimSpace(s.Command)
	switch {
	case s.Command == "":
		return errors.New("command must not be empty")
	case strings.IndexFunc(s.Command, func(r rune) bool { return r != '\t' && unicode.IsControl(r) }) >= 0:
		return errors.New("command must be one line, without control characters other than tab")
	case len(s.Command) > cronCommandMax:
		return fmt.Errorf("command is %d bytes: crontab takes at most %d; put a longer one in a script", len(s.Command), cronCommandMax)
	case strings.HasPrefix(s.Schedule, "@") && strings.HasPrefix(s.Command, "="):
		// cron, like classifyLine, reads "@daily =x" as a variable named
		// @daily: the entry would never be found again.
		return fmt.Errorf(`command must not start with "=" after %s: cron reads the line as a variable; quote the word, as in "'=x'"`, s.Schedule)
	}
	return nil
}

// cronNicknames are the schedules every supported cron takes for five
// fields, lowercase only.
var cronNicknames = []string{"@reboot", "@hourly", "@daily", "@midnight", "@weekly", "@monthly", "@yearly", "@annually"}

// cronField is one of a schedule's five fields: its values, and the names
// it also takes, from min on.
type cronField struct {
	name     string
	min, max int
	names    []string
}

var cronFields = []cronField{
	{"minute", 0, 59, nil},
	{"hour", 0, 23, nil},
	{"day of month", 1, 31, nil},
	{"month", 1, 12, []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}},
	{"day of week", 0, 7, []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}},
}

// checkSchedule checks a schedule against what every supported cron reads
// alike, and returns it with its blank runs made one space.
func checkSchedule(schedule string) (string, error) {
	fields := strings.FieldsFunc(schedule, func(r rune) bool { return strings.ContainsRune(cronBlanks, r) })
	s := strings.Join(fields, " ")
	switch {
	case s == "":
		return "", errors.New(`schedule must not be empty: write five fields, such as "30 2 * * *", or a nickname, such as "@daily"`)
	case strings.HasPrefix(s, "@"):
		if !slices.Contains(cronNicknames, s) {
			return "", fmt.Errorf("schedule %q must be one of %s, in lowercase", s, strings.Join(cronNicknames, ", "))
		}
		return s, nil
	case len(fields) != len(cronFields):
		return "", fmt.Errorf("schedule %q must have five fields (minute, hour, day of month, month, day of week), or be a nickname, such as \"@daily\"", s)
	}
	for i, f := range cronFields {
		for item := range strings.SplitSeq(fields[i], ",") {
			if err := f.checkItem(item); err != nil {
				return "", fmt.Errorf("schedule %q: %s %q: %w", s, f.name, item, err)
			}
		}
	}
	return s, nil
}

// checkItem checks one comma-separated item of a field: *, */step, a
// value, low-high, or low-high/step.
func (f cronField) checkItem(item string) error {
	base, step, stepped := strings.Cut(item, "/")
	if stepped && (step == "" || !digits(step)) {
		return errors.New("the step must be a whole number")
	}
	low, high := f.min, f.max
	if base != "*" {
		first, last, ranged := strings.Cut(base, "-")
		a, err := f.value(first)
		if err != nil || !ranged {
			if err == nil && stepped {
				return fmt.Errorf("a step needs a range or *, such as %s-%d/%s", first, f.max, step)
			}
			return err
		}
		b, err := f.value(last)
		if err != nil {
			return err
		}
		if a > b {
			return errors.New("the range must go from low to high")
		}
		low, high = a, b
	}
	if !stepped {
		return nil
	}
	// crontab warns about a step past the range ("Step size 90 higher than
	// possible maximum of 59"), a warning tend never shows, and reads it
	// into a C int: 4294967297 is 1, every minute.
	limit := max(high-low, 1)
	switch n, err := strconv.Atoi(step); {
	case err == nil && n == 0:
		return errors.New("the step must be at least 1")
	case err != nil || n > limit:
		return fmt.Errorf("the step must be at most %d: a larger one selects only %d", limit, low)
	}
	return nil
}

// value reads a value of the field: a number in its range, or one of its
// names in any case.
func (f cronField) value(v string) (int, error) {
	if i := slices.IndexFunc(f.names, func(n string) bool { return strings.EqualFold(n, v) }); i >= 0 {
		return f.min + i, nil
	}
	want := fmt.Sprintf("a number from %d to %d", f.min, f.max)
	if f.names != nil {
		want += fmt.Sprintf(", or a name such as %s", f.names[0])
	}
	if strings.Contains(v, "~") {
		return 0, fmt.Errorf("~ (a random value) is cronie's alone: write %s", want)
	}
	n, err := strconv.Atoi(v)
	if err != nil || !digits(v) || n < f.min || n > f.max {
		return 0, fmt.Errorf("%q is not %s", v, want)
	}
	return n, nil
}

type cronJobObserved struct {
	Schedule string `json:"schedule"`
	Command  string `json:"command"`
	// Marked is set when the line above the job is the entry's marker.
	Marked bool `json:"marked"`
}

// cronJobData holds an adopted entry's job line, as it was. Its marker,
// when it had one already (the state was lost), is tend's own line, not an
// original: removal takes it away with every other marker, so the job can
// be adopted again under another name.
type cronJobData struct {
	Line string `json:"line,omitempty"`
}

type cronJobImpl struct{}

// CronJob manages an entry in a user's crontab.
var CronJob = resource.Define[CronJobSpec, cronJobObserved, cronJobData]("cron_job",
	`An entry in a user's crontab: a schedule and a command, under the comment line "# tend: <name>". Written with the crontab command, from the cron package (Debian, Ubuntu) or cronie (Fedora, EL); jobs run while the cron or crond service runs. An existing entry with the same schedule and command is adopted, not duplicated; other entries are left alone. Removing it deletes the entry, or puts back the one it adopted; a crontab left empty is removed. For a system job in /etc/cron.d, use a file resource.`,
	false, cronJobImpl{})

func (cronJobImpl) ID(s *CronJobSpec) string { return s.User + ": " + s.Name }

// DeleteBeforeReplace: under a new name or user, the entry must come back
// as it was before tend took it on, to be adopted again, not duplicated.
func (cronJobImpl) DeleteBeforeReplace() {}

// cronMarker is the comment line above an entry tend manages.
func cronMarker(name string) string { return "# tend: " + name }

// isCronMarker reports whether a line is the marker of some entry.
func isCronMarker(text string) bool { return strings.HasPrefix(strings.TrimSpace(text), "# tend: ") }

// findJob finds the entry of s in lines: its marker, then its job line, at
// indexes marker and job, -1 for none. The job is the line right under the
// marker when that line is a job. Otherwise it is the first job line that
// is the spec's, as cron reads it, and that is not right under another
// entry's marker: a marker someone parted from its job, with a comment, a
// blank line or a variable, or that lost its job, is found with the spec's
// job wherever that is. Two markers of the entry are an error.
func findJob(lines []string, s *CronJobSpec) (marker, job int, err error) {
	marker = -1
	n := 0
	for i, l := range lines {
		if strings.TrimSpace(l) == cronMarker(s.Name) {
			marker, n = i, n+1
		}
	}
	switch {
	case n > 1:
		return -1, -1, fmt.Errorf("%s's crontab has %q %d times: delete the extra entries", s.User, cronMarker(s.Name), n)
	case marker >= 0 && marker+1 < len(lines) && classifyLine(lines[marker+1]).kind == cronJob:
		return marker, marker + 1, nil
	}
	for i, l := range lines {
		if cl := classifyLine(l); cl.kind == cronJob && cl.schedule == s.Schedule && cl.command == s.Command && (i == 0 || !isCronMarker(lines[i-1])) {
			return marker, i, nil
		}
	}
	return marker, -1, nil
}

func (cronJobImpl) Read(c *resource.Ctx, s *CronJobSpec) (cronJobObserved, bool, error) {
	lines, err := readCrontab(c, s.User)
	if errors.Is(err, errNoUser) || errors.Is(err, errNoCrontab) || errors.Is(err, errDenied) {
		return cronJobObserved{}, false, nil
	}
	if err != nil {
		return cronJobObserved{}, false, err
	}
	return observeJob(lines, s)
}

// observeJob is Read's view of the entry of s in lines.
func observeJob(lines []string, s *CronJobSpec) (cronJobObserved, bool, error) {
	marker, job, err := findJob(lines, s)
	if err != nil || job < 0 {
		return cronJobObserved{}, false, err
	}
	cl := classifyLine(lines[job])
	return cronJobObserved{Schedule: cl.schedule, Command: cl.command, Marked: marker >= 0 && marker == job-1}, true, nil
}

func (cronJobImpl) Desired(c *resource.Ctx, s *CronJobSpec) (cronJobObserved, error) {
	return cronJobObserved{Schedule: s.Schedule, Command: s.Command, Marked: true}, nil
}

func (cronJobImpl) Create(c *resource.Ctx, s *CronJobSpec, _ *cronJobObserved) (cronJobData, error) {
	return convergeCronJob(c, s)
}

// Update converges the entry again; the undo data stays as Create
// recorded it.
func (cronJobImpl) Update(c *resource.Ctx, s *CronJobSpec, _ cronJobObserved, _ cronJobData) error {
	_, err := convergeCronJob(c, s)
	return err
}

// convergeCronJob writes the entry of s in the user's crontab, read anew,
// and returns what it found there to put back.
func convergeCronJob(c *resource.Ctx, s *CronJobSpec) (cronJobData, error) {
	lines, err := crontabToChange(c, s.User)
	if err != nil {
		return cronJobData{}, err
	}
	out, d, err := convergeJob(lines, s)
	if err != nil {
		return cronJobData{}, err
	}
	return d, writeCrontab(c, s.User, lines, out)
}

// convergeJob is the entry of s written in lines: the job line under the
// marker made the spec's, or put under a marker alone; the marker put
// above the spec's job line, and taken from where it was; else both added
// at the end. d holds the job line it replaced or marked.
func convergeJob(lines []string, s *CronJobSpec) (out []string, d cronJobData, err error) {
	marker, job, err := findJob(lines, s)
	if err != nil {
		return nil, d, err
	}
	want := s.Schedule + " " + s.Command
	out = slices.Clone(lines)
	switch {
	case marker >= 0 && marker == job-1:
		d = cronJobData{Line: lines[job]}
		if cl := classifyLine(lines[job]); cl.schedule != s.Schedule || cl.command != s.Command {
			out[job] = want
		}
	case job >= 0:
		d = cronJobData{Line: lines[job]}
		out = slices.Insert(out, job, cronMarker(s.Name))
		if marker > job {
			marker++
		}
		if marker >= 0 {
			out = slices.Delete(out, marker, marker+1)
		}
	case marker >= 0:
		out = slices.Insert(out, marker+1, want)
	default:
		out = append(out, cronMarker(s.Name), want)
	}
	return out, d, nil
}

// Delete puts back the job line Create found, from the undo data alone,
// whatever the ownership: the entry is part of a crontab others own.
func (cronJobImpl) Delete(c *resource.Ctx, s *CronJobSpec, _ state.Ownership, d cronJobData) error {
	lines, ok, err := crontabToRestore(c, s.User, fmt.Sprintf("cron_job %q", cronJobImpl{}.ID(s)))
	if err != nil || !ok {
		return err
	}
	out, err := removeJob(lines, s, d)
	if err != nil {
		return err
	}
	return writeCrontab(c, s.User, lines, out)
}

// removeJob undoes the entry of s in lines: its job line becomes d's, or
// goes, and its marker goes, also when it has no job under it; the job
// deleted by hand stays deleted.
func removeJob(lines []string, s *CronJobSpec, d cronJobData) ([]string, error) {
	marker, job, err := findJob(lines, s)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(lines)
	if job >= 0 && d.Line != "" {
		out[job] = d.Line
		job = -1
	}
	// The later line first, so the other keeps its index.
	for _, i := range []int{max(marker, job), min(marker, job)} {
		if i >= 0 {
			out = slices.Delete(out, i, i+1)
		}
	}
	return out, nil
}
