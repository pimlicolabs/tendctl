package resources

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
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

type cronJobImpl struct{}

// CronJob manages an entry in a user's crontab.
var CronJob = resource.Define[CronJobSpec, cronJobObserved, struct{}]("cron_job",
	`An entry in a user's crontab: a schedule and a command, under the comment line "# tend: <name>". Written with the crontab command, from the cron package (Debian, Ubuntu) or cronie (Fedora, EL); jobs run while the cron or crond service runs. tend finds its entry by that comment line, so keep it: without it the entry is anyone's, and the plan fails until an import takes it back. For the same reason an entry that is there already is never adopted: while one with the same schedule and command exists, the plan fails, unless an import block or tend import takes it over. An import looks for the entry whose command, or whole line, is its id; without an id, for one with the same schedule and command, then for one with the same command, whose schedule it then changes. Other entries are left alone. Removing it deletes the entry, or fails the plan while one with its command has lost the comment line; a crontab left empty is removed. For a system job in /etc/cron.d, use a file resource.`,
	false, cronJobImpl{})

func (cronJobImpl) ID(s *CronJobSpec) string { return s.User + ": " + s.Name }

// cronMarker is the comment line above an entry tend manages.
func cronMarker(name string) string { return "# tend: " + name }

// isCronMarker reports whether a line is the marker of some entry.
func isCronMarker(text string) bool { return strings.HasPrefix(strings.TrimSpace(text), "# tend: ") }

// findJob finds the entry of s in lines: its marker, then its job line, at
// indexes marker and job, -1 for none. The job is the line right under the
// marker when that line is a job. A marker someone parted from its job, with
// a comment, a blank line or a variable, goes with the first job line that
// is the spec's, as cron reads it, and that is not right under another
// entry's marker. Without the marker there is no entry of s. Two markers of
// the entry are an error.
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
	case marker < 0:
		return -1, -1, nil
	case marker+1 < len(lines) && classifyLine(lines[marker+1]).kind == cronJob:
		return marker, marker + 1, nil
	}
	if same := unmarkedJobs(lines, func(_, schedule, command string) bool {
		return schedule == s.Schedule && command == s.Command
	}); len(same) > 0 {
		return marker, same[0], nil
	}
	return marker, -1, nil
}

// unmarkedJobs returns the indexes of the job lines in lines, not right
// under an entry's marker, whose text without outer blanks, schedule and
// command match.
func unmarkedJobs(lines []string, match func(line, schedule, command string) bool) []int {
	var out []int
	for i, l := range lines {
		cl := classifyLine(l)
		if cl.kind == cronJob && (i == 0 || !isCronMarker(lines[i-1])) && match(strings.TrimSpace(l), cl.schedule, cl.command) {
			out = append(out, i)
		}
	}
	return out
}

// matchJob returns the index of the entry without a marker that looks like
// s, or -1. Without an import that is one that runs the same command at the
// same times. An import looks for the entry its ID names, by its command or
// its whole line, then for that same one, then for one with the command
// alone; more than one is an error, since it cannot tell which is meant.
func matchJob(lines []string, s *CronJobSpec, imp *resource.Import) (int, error) {
	same := func(_, schedule, command string) bool { return schedule == s.Schedule && command == s.Command }
	tries := []func(line, schedule, command string) bool{same}
	if imp != nil {
		tries = append(tries, func(_, _, command string) bool { return command == s.Command })
		if id := strings.TrimSpace(imp.ID); id != "" {
			tries = slices.Insert(tries, 0, func(line, _, command string) bool { return command == id || line == id })
		}
	}
	for _, match := range tries {
		found := unmarkedJobs(lines, match)
		if imp != nil && len(found) > 1 {
			return -1, fmt.Errorf("%s's crontab has %d entries like it: give an import the whole line of one as its id, or delete the extra ones", s.User, len(found))
		}
		if len(found) > 0 {
			return found[0], nil
		}
	}
	return -1, nil
}

func (cronJobImpl) Match(c *resource.Ctx, s *CronJobSpec, imp *resource.Import) (*cronJobObserved, error) {
	lines, err := readCrontab(c, s.User)
	if errors.Is(err, errNoUser) || errors.Is(err, errNoCrontab) || errors.Is(err, errDenied) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	i, err := matchJob(lines, s, imp)
	if err != nil || i < 0 {
		return nil, err
	}
	cl := classifyLine(lines[i])
	return &cronJobObserved{Schedule: cl.schedule, Command: cl.command}, nil
}

// Claim puts the marker of s above the entry Match finds, and takes away one
// that lost its job.
func (cronJobImpl) Claim(c *resource.Ctx, s *CronJobSpec, imp *resource.Import) error {
	lines, err := crontabToChange(c, s.User)
	if err != nil {
		return err
	}
	out, err := claimJob(lines, s, imp)
	if err != nil {
		return err
	}
	return writeCrontab(c, s.User, lines, out)
}

func claimJob(lines []string, s *CronJobSpec, imp *resource.Import) ([]string, error) {
	i, err := matchJob(lines, s, imp)
	if err != nil || i < 0 {
		return lines, err
	}
	return markJob(lines, s, i), nil
}

// markJob is lines with the marker of s right above the job at index job,
// and nowhere else.
func markJob(lines []string, s *CronJobSpec, job int) []string {
	out := make([]string, 0, len(lines)+1)
	for i, l := range lines {
		if i == job {
			out = append(out, cronMarker(s.Name))
		}
		if strings.TrimSpace(l) != cronMarker(s.Name) {
			out = append(out, l)
		}
	}
	return out
}

func (cronJobImpl) Read(c *resource.Ctx, s *CronJobSpec) (cronJobObserved, bool, error) {
	lines, err := readCrontab(c, s.User)
	if errors.Is(err, errNoUser) || errors.Is(err, errNoCrontab) || errors.Is(err, errDenied) {
		c.Unseen, c.Unmet.Now = true, err.Error()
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

func (cronJobImpl) Create(c *resource.Ctx, s *CronJobSpec, _ *cronJobObserved) (struct{}, error) {
	return struct{}{}, convergeCronJob(c, s, nil)
}

func (cronJobImpl) Update(c *resource.Ctx, s *CronJobSpec, current cronJobObserved, _ struct{}) error {
	return convergeCronJob(c, s, &current)
}

// convergeCronJob writes the entry of s in the user's crontab, read anew;
// see convergeJob for current.
func convergeCronJob(c *resource.Ctx, s *CronJobSpec, current *cronJobObserved) error {
	lines, err := crontabToChange(c, s.User)
	if err != nil {
		return err
	}
	out, err := convergeJob(lines, s, current)
	if err != nil {
		return err
	}
	return writeCrontab(c, s.User, lines, out)
}

// convergeJob is the entry of s written in lines: the job line under the
// marker made the spec's, or put under a marker alone; the marker put right
// above its job line when it was parted from it; else both added at the end.
// An update passes current: what is as desired there stays as it is in
// lines, as Impl.Update says.
func convergeJob(lines []string, s *CronJobSpec, current *cronJobObserved) ([]string, error) {
	marker, job, err := findJob(lines, s)
	if err != nil {
		return nil, err
	}
	schedule, command := s.Schedule, s.Command
	out := slices.Clone(lines)
	switch {
	case marker < 0:
		return append(out, cronMarker(s.Name), schedule+" "+command), nil
	case job < 0:
		return slices.Insert(out, marker+1, schedule+" "+command), nil
	case marker != job-1:
		if current != nil && current.Marked {
			return out, nil
		}
		return markJob(lines, s, job), nil
	}
	cl := classifyLine(lines[job])
	if current != nil && current.Schedule == s.Schedule {
		schedule = cl.schedule
	}
	if current != nil && current.Command == s.Command {
		command = cl.command
	}
	if cl.schedule != schedule || cl.command != command {
		out[job] = schedule + " " + command
	}
	return out, nil
}

func (cronJobImpl) Delete(c *resource.Ctx, s *CronJobSpec, _ struct{}) error {
	lines, ok, err := crontabToDeleteFrom(c, s.User, fmt.Sprintf("cron_job %q", cronJobImpl{}.ID(s)))
	if err != nil || !ok {
		return err
	}
	out, err := removeJob(lines, s)
	if err != nil {
		return err
	}
	return writeCrontab(c, s.User, lines, out)
}

// removeJob is lines without the entry of s: its marker, also when it has no
// job under it, and its job line. A job without its marker is anyone's, so
// one that runs the command is an error: it could be the one tend wrote.
func removeJob(lines []string, s *CronJobSpec) ([]string, error) {
	marker, job, err := findJob(lines, s)
	if err != nil {
		return nil, err
	}
	if job < 0 {
		if left := unmarkedJobs(lines, func(_, _, command string) bool { return command == s.Command }); len(left) > 0 {
			return nil, fmt.Errorf("%s's crontab has %q without the line %q right above it: put that line back for tend to remove the entry, delete the entry by hand, or forget it with a removed block (on_remove = \"forget\")",
				s.User, lines[left[0]], cronMarker(s.Name))
		}
	}
	var out []string
	for i, l := range lines {
		if i != marker && i != job {
			out = append(out, l)
		}
	}
	return out, nil
}

// CheckRemovals finds the jobs removeJob cannot tell from anyone's. A crontab
// that cannot be read yet is left to Delete.
func (cronJobImpl) CheckRemovals(c *resource.Ctx, specs []*CronJobSpec) ([]resource.RemovalCheck, error) {
	checks := make([]resource.RemovalCheck, len(specs))
	for i, s := range specs {
		lines, err := readCrontab(c, s.User)
		if errors.Is(err, errNoUser) || errors.Is(err, errNoCrontab) || errors.Is(err, errDenied) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if _, err := removeJob(lines, s); err != nil {
			checks[i].Problem = err.Error()
		}
	}
	return checks, nil
}
