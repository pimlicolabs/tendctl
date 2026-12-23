package resources

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func decodeCronJob(t *testing.T, raw string) (*CronJobSpec, error) {
	t.Helper()
	s, err := CronJob.Decode(json.RawMessage(raw))
	if err != nil {
		return nil, err
	}
	return s.(*CronJobSpec), nil
}

// cronJobSpec is a normalized spec, for tests of the pure functions.
func cronJobSpec(t *testing.T, name, schedule, command string) *CronJobSpec {
	t.Helper()
	s := &CronJobSpec{Name: name, User: "tend-cron", Schedule: schedule, Command: command}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCronJobSpecNormalize(t *testing.T) {
	spec := func(user, name, schedule, command string) string {
		b, _ := json.Marshal(CronJobSpec{User: user, Name: name, Schedule: schedule, Command: command})
		return string(b)
	}
	long := strings.Repeat("a", 998)
	for _, tc := range []struct {
		raw  string
		want string // the spec as JSON after Normalize
	}{
		{spec("root", "backup", "30 2 * * 1-5", "/usr/local/bin/backup"), spec("root", "backup", "30 2 * * 1-5", "/usr/local/bin/backup")},
		{spec("tend-cron", "b", "0 0 31 2 *", "x"), spec("tend-cron", "b", "0 0 31 2 *", "x")},
		{spec("app.svc", "b", "0 0 31 2 *", "x"), spec("app.svc", "b", "0 0 31 2 *", "x")},
		// Blank runs collapse; the command is trimmed (file() ends it with a
		// newline) and keeps its inner tabs.
		{spec("root", "b", "  0\t0  31 2\t* ", "\techo\ta \n"), spec("root", "b", "0 0 31 2 *", "echo\ta")},
		{spec("root", "evil job; $(whoami)", "@reboot", "backup /etc; rm -rf /"), spec("root", "evil job; $(whoami)", "@reboot", "backup /etc; rm -rf /")},
		{spec("root", "これは日本語です", "@daily", `echo "うどんは好きだがお化け👻は苦手である。"`), spec("root", "これは日本語です", "@daily", `echo "うどんは好きだがお化け👻は苦手である。"`)},
		{spec("root", "b", "* * * * *", long), spec("root", "b", "* * * * *", long)},
		{spec("root", "b", "* * * * *", `printf 'a\%b'`), spec("root", "b", "* * * * *", `printf 'a\%b'`)},
		// "=" starts a command only after five fields, or quoted.
		{spec("root", "b", "0 0 31 2 *", "=x"), spec("root", "b", "0 0 31 2 *", "=x")},
		{spec("root", "b", "@daily", "'=x'"), spec("root", "b", "@daily", "'=x'")},
		{spec("root", "b", "@daily", "x =y"), spec("root", "b", "@daily", "x =y")},
	} {
		s, err := decodeCronJob(t, tc.raw)
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		if got, _ := json.Marshal(s); string(got) != tc.want {
			t.Errorf("%s: %s, want %s", tc.raw, got, tc.want)
		}
		// The line tend writes reads back as the job.
		if cl := classifyLine(s.Schedule + " " + s.Command); cl.kind != cronJob || cl.schedule != s.Schedule || cl.command != s.Command {
			t.Errorf("%s: the line reads back as %+v", tc.raw, cl)
		}
	}
	for _, tc := range []struct {
		raw, err string
	}{
		{spec("", "b", "@daily", "x"), `user ""`},
		{spec("x; reboot", "b", "@daily", "x"), `user "x; reboot"`},
		{spec("1000", "b", "@daily", "x"), `user "1000"`},
		{spec("-x", "b", "@daily", "x"), `user "-x"`},
		{spec("root", "", "@daily", "x"), "name must not be empty"},
		{spec("root", "a\nb", "@daily", "x"), "name must be one line"},
		{spec("root", "a\tb", "@daily", "x"), "name must be one line"},
		{spec("root", " b", "@daily", "x"), "name must not start or end with a blank"},
		{spec("root", "b ", "@daily", "x"), "name must not start or end with a blank"},
		{spec("root", "b", "@daily", ""), "command must not be empty"},
		{spec("root", "b", "@daily", " \n"), "command must not be empty"},
		{spec("root", "b", "@daily", "a\nb"), "command must be one line"},
		{spec("root", "b", "@daily", "a\rb"), "command must be one line"},
		{spec("root", "b", "@daily", long+"a"), "command is 999 bytes: crontab takes at most 998"},
		// cron reads "@daily =x" as a variable named @daily.
		{spec("root", "b", "@daily", "=x"), `command must not start with "=" after @daily: cron reads the line as a variable`},
		{spec("root", "b", "@reboot", "= x"), `command must not start with "=" after @reboot`},
		{spec("root", "b", "@annually", " ="), `command must not start with "=" after @annually`},
		{spec("root", "b", "@DAILY", "x"), `schedule "@DAILY" must be one of @reboot`},
		{`{"user":"root","name":"b","command":"x"}`, "schedule must not be empty"},
	} {
		if _, err := decodeCronJob(t, tc.raw); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v, want %q", tc.raw, err, tc.err)
		}
	}
}

func TestCheckSchedule(t *testing.T) {
	for in, want := range map[string]string{
		"* * * * *":             "* * * * *",
		"30 2 * * 1-5":          "30 2 * * 1-5",
		"*/5 0-23/2 1,15 * 0":   "*/5 0-23/2 1,15 * 0",
		"* * * 1 1,2,3":         "* * * 1 1,2,3",
		"0 0 * jan-mar mon-fri": "0 0 * jan-mar mon-fri",
		"0 0 * JAN Sun":         "0 0 * JAN Sun",
		"0 0 * * 7":             "0 0 * * 7",
		"0 0 * * sun-sat":       "0 0 * * sun-sat",
		"0 0 * jan-mar/2 *":     "0 0 * jan-mar/2 *",
		"00 3 * * *":            "00 3 * * *", // literal: not 0
		"1,*/5 * * * *":         "1,*/5 * * * *",
		"*/59 * * * *":          "*/59 * * * *",
		"0-59/59 * * * *":       "0-59/59 * * * *",
		"5-6/1 * * * *":         "5-6/1 * * * *",
		"5-5/1 * * * *":         "5-5/1 * * * *",
		"0 */23 * * *":          "0 */23 * * *",
		"0 0 */30 * *":          "0 0 */30 * *",
		"0 0 1 */11 *":          "0 0 1 */11 *",
		"0 0 1 jan-dec/11 *":    "0 0 1 jan-dec/11 *",
		"0 0 * * */7":           "0 0 * * */7",
		"0 0 * * mon-fri/4":     "0 0 * * mon-fri/4",
		"59 23 31 12 0-7":       "59 23 31 12 0-7",
		"0 0 31 2 *":            "0 0 31 2 *",
		"\t0\t0 31  2 * ":       "0 0 31 2 *",
		"@reboot":               "@reboot",
		"@hourly":               "@hourly",
		"@daily":                "@daily",
		"@midnight":             "@midnight",
		"@weekly":               "@weekly",
		"@monthly":              "@monthly",
		"@yearly":               "@yearly",
		"@annually":             "@annually",
		" @daily ":              "@daily",
	} {
		got, err := checkSchedule(in)
		if err != nil || got != want {
			t.Errorf("%q: %q, %v; want %q", in, got, err, want)
		}
	}
	for in, want := range map[string]string{
		"":                             "schedule must not be empty",
		"@DAILY":                       `schedule "@DAILY" must be one of`,
		"@every 5m":                    `schedule "@every 5m" must be one of`,
		"@daily x":                     `schedule "@daily x" must be one of`,
		"* * * *":                      "must have five fields",
		"* * * * * *":                  "must have five fields",
		"0 0\n* * *":                   "must have five fields",
		"61 * * * *":                   `schedule "61 * * * *": minute "61": "61" is not a number from 0 to 59`,
		"* 24 * * *":                   `hour "24": "24" is not a number from 0 to 23`,
		"* * 0 * *":                    `day of month "0": "0" is not a number from 1 to 31`,
		"* * 32 * *":                   `day of month "32"`,
		"* * * 13 *":                   `month "13": "13" is not a number from 1 to 12, or a name such as jan`,
		"* * * 0 *":                    `month "0"`,
		"* * * * 8":                    `day of week "8": "8" is not a number from 0 to 7, or a name such as sun`,
		"* * * * monday":               `day of week "monday"`,
		"* * * * -1":                   `day of week "-1"`,
		"jan * * * *":                  `minute "jan"`,
		"*/0 * * * *":                  `minute "*/0": the step must be at least 1`,
		"0-59/0 * * * *":               "the step must be at least 1",
		"*/x * * * *":                  "the step must be a whole number",
		"*/ * * * *":                   "the step must be a whole number",
		"*/-1 * * * *":                 "the step must be a whole number",
		"5/10 * * * *":                 `minute "5/10": a step needs a range or *, such as 5-59/10`,
		"* * * jan/2 *":                "a step needs a range or *, such as jan-12/2",
		"5-3 * * * *":                  `minute "5-3": the range must go from low to high`,
		"* * * * sat-sun":              "the range must go from low to high",
		"~ * * * *":                    "~ (a random value) is cronie's alone",
		"1~30 * * * *":                 "~ (a random value) is cronie's alone",
		"1,,2 * * * *":                 `minute "": "" is not a number`,
		"1- * * * *":                   `minute "1-": "" is not a number`,
		"1-2-3 * * * *":                `"2-3" is not a number`,
		"*-5 * * * *":                  `"*" is not a number`,
		"? * * * *":                    `"?" is not a number`,
		"+5 * * * *":                   `"+5" is not a number`,
		"L * * * *":                    `"L" is not a number`,
		"99999999999999999999 * * * *": "is not a number from 0 to 59",
		// Past the range's span, crontab warns, and the step selects only
		// the range's start; past 2^31 it is misread or refused.
		"*/60 * * * *":                   `minute "*/60": the step must be at most 59: a larger one selects only 0`,
		"*/90 * * * *":                   "the step must be at most 59",
		"*/2147483647 * * * *":           "the step must be at most 59",
		"*/4294967296 * * * *":           "the step must be at most 59",
		"*/4294967297 * * * *":           "the step must be at most 59",
		"*/99999999999999999999 * * * *": "the step must be at most 59",
		"1-59/59 * * * *":                "the step must be at most 58: a larger one selects only 1",
		"5-59/2147483643 * * * *":        "the step must be at most 54",
		"5-6/2 * * * *":                  "the step must be at most 1: a larger one selects only 5",
		"0-0/5 * * * *":                  "the step must be at most 1",
		"0 */24 * * *":                   `hour "*/24": the step must be at most 23`,
		"0 0 */31 * *":                   `day of month "*/31": the step must be at most 30: a larger one selects only 1`,
		"0 0 1 */12 *":                   `month "*/12": the step must be at most 11`,
		"0 0 * * */8":                    `day of week "*/8": the step must be at most 7`,
		"0 0 * * sun-sat/7":              "the step must be at most 6",
		"0 0 * * mon-fri/5":              "the step must be at most 4: a larger one selects only 1",
	} {
		if _, err := checkSchedule(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", in, err, want)
		}
	}
}

func TestFindJob(t *testing.T) {
	s := cronJobSpec(t, "backup", "0 0 31 2 *", "backup /etc")
	for _, tc := range []struct {
		name        string
		lines       []string
		marker, job int
		err         string
	}{
		{"none", []string{"MAILTO=x", "0 0 * * * other"}, -1, -1, ""},
		{"empty", nil, -1, -1, ""},
		{"marked", []string{"x=1", "# tend: backup", "0 0 31 2 * old"}, 1, 2, ""},
		{"marker indented", []string{"  # tend: backup  ", "0 0 31 2 * old"}, 0, 1, ""},
		{"dangling at the end", []string{"# tend: backup"}, 0, -1, ""},
		// A marker parted from the spec's job, or without its job, comes
		// with the spec's job wherever it is.
		{"over a comment", []string{"# tend: backup", "# c", "0 0 31 2 * backup /etc"}, 0, 2, ""},
		{"over a blank line", []string{"# tend: backup", "", "0 0 31 2 * backup /etc"}, 0, 2, ""},
		{"over a variable", []string{"# tend: backup", "A=1", "0 0 31 2 * backup /etc"}, 0, 2, ""},
		{"under the job", []string{"0 0 31 2 * backup /etc", "# tend: backup", "# c"}, 1, 0, ""},
		{"dangling over a comment and another job", []string{"# tend: backup", "# c", "@daily x"}, 0, -1, ""},
		{"dangling, the spec's job under another marker", []string{"# tend: backup", "# c", "# tend: other", "0 0 31 2 * backup /etc"}, 0, -1, ""},
		{"duplicate", []string{"# tend: backup", "@daily a", "# tend: backup", "@daily b"}, -1, -1, `tend-cron's crontab has "# tend: backup" 2 times: delete the extra entries`},
		{"identical unmarked", []string{"0 0 31 2 * backup /etc"}, -1, -1, ""},
		{"a longer name's marker", []string{"# tend: backup2", "0 0 31 2 * backup /etc"}, -1, -1, ""},
	} {
		marker, job, err := findJob(tc.lines, s)
		if tc.err != "" {
			if err == nil || err.Error() != tc.err {
				t.Errorf("%s: %v, want %q", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil || marker != tc.marker || job != tc.job {
			t.Errorf("%s: %d, %d, %v; want %d, %d", tc.name, marker, job, err, tc.marker, tc.job)
		}
	}
}

func TestObserveJob(t *testing.T) {
	s := cronJobSpec(t, "backup", "@daily", "backup")
	for _, tc := range []struct {
		lines  []string
		want   cronJobObserved
		exists bool
	}{
		{[]string{"# tend: backup", "0 0 * * *  backup  "}, cronJobObserved{"0 0 * * *", "backup", true}, true},
		{[]string{"@daily backup"}, cronJobObserved{}, false},
		{[]string{"# tend: backup", "# note", "@daily backup"}, cronJobObserved{"@daily", "backup", false}, true},
		{[]string{"@daily backup", "# tend: backup"}, cronJobObserved{"@daily", "backup", false}, true},
		{[]string{"# tend: backup"}, cronJobObserved{}, false},
		{nil, cronJobObserved{}, false},
	} {
		got, exists, err := observeJob(tc.lines, s)
		if err != nil || exists != tc.exists || got != tc.want {
			t.Errorf("%q: %+v, %v, %v", tc.lines, got, exists, err)
		}
	}
}

// TestMatchJob: what an entry without the marker must look like, without an
// import and with one, by id or not.
func TestMatchJob(t *testing.T) {
	s := cronJobSpec(t, "backup", "0 0 31 2 *", "backup /etc")
	none, plain := (*resource.Import)(nil), &resource.Import{}
	id := func(id string) *resource.Import { return &resource.Import{ID: id} }
	const twice = "tend-cron's crontab has 2 entries like it: give an import the whole line of one as its id, or delete the extra ones"
	for _, tc := range []struct {
		name  string
		lines []string
		imp   *resource.Import
		want  int
		err   string
	}{
		{"identical", []string{"@daily x", "0\t0  31 2 * backup /etc  "}, none, 1, ""},
		{"identical, imported", []string{"@daily x", "0\t0  31 2 * backup /etc  "}, plain, 1, ""},
		{"under another marker", []string{"# tend: other", "0 0 31 2 * backup /etc"}, plain, -1, ""},
		{"not under a marker of tend", []string{"# tend: other", "0 0 31 2 * backup /etc", "#Ansible: backup", "0 0 31 2 * backup /etc"}, plain, 3, ""},
		{"other schedule", []string{"@reboot backup /etc"}, none, -1, ""},
		{"other schedule, imported", []string{"@reboot backup /etc"}, plain, 0, ""},
		{"the same schedule goes first", []string{"@reboot backup /etc", "0 0 31 2 * backup /etc"}, plain, 1, ""},
		{"other command", []string{"0 0 31 2 * backup /srv"}, plain, -1, ""},
		{"by command", []string{"0 0 31 2 * backup /etc", "@daily old-backup"}, id("old-backup"), 1, ""},
		{"by line", []string{"@daily old", "@weekly  old"}, id("@weekly  old"), 1, ""},
		{"an id not there", []string{"@reboot backup /etc"}, id("old"), 0, ""},
		{"nothing", []string{"@daily x"}, id("old"), -1, ""},
		{"zero padded", []string{"00 0 31 2 * backup /etc"}, none, -1, ""},
		{"crlf", []string{"0 0 31 2 * backup /etc\r"}, none, -1, ""},
		{"twice", []string{"0 0 31 2 * backup /etc", "0 0 31 2 * backup /etc"}, none, 0, ""},
		{"twice, imported", []string{"0 0 31 2 * backup /etc", "0 0 31 2 * backup /etc"}, plain, -1, twice},
		{"two schedules", []string{"@daily backup /etc", "@weekly backup /etc"}, plain, -1, twice},
	} {
		got, err := matchJob(tc.lines, s, tc.imp)
		if (err != nil || tc.err != "") && (err == nil || err.Error() != tc.err) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.err)
		} else if got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestClaimJob: the marker goes above the entry, which stays as it is, and
// the entry is then found; converging it sets the schedule in place.
func TestClaimJob(t *testing.T) {
	s := cronJobSpec(t, "backup", "0 0 31 2 *", "backup /etc")
	for _, tc := range []struct{ lines, claimed, converged []string }{
		{
			[]string{"#Ansible: backup", "@daily  backup /etc", "@weekly y"},
			[]string{"#Ansible: backup", "# tend: backup", "@daily  backup /etc", "@weekly y"},
			[]string{"#Ansible: backup", "# tend: backup", "0 0 31 2 * backup /etc", "@weekly y"},
		},
		{ // a marker that lost its job
			[]string{"# tend: backup", "", "@daily backup /etc"},
			[]string{"", "# tend: backup", "@daily backup /etc"},
			[]string{"", "# tend: backup", "0 0 31 2 * backup /etc"},
		},
		{[]string{"@daily x"}, []string{"@daily x"}, []string{"@daily x", "# tend: backup", "0 0 31 2 * backup /etc"}},
	} {
		got, err := claimJob(tc.lines, s, &resource.Import{})
		if err != nil || !reflect.DeepEqual(got, tc.claimed) {
			t.Errorf("%q: claimed %q, %v", tc.lines, got, err)
		}
		if got, err = convergeJob(got, s, nil); err != nil || !reflect.DeepEqual(got, tc.converged) {
			t.Errorf("%q: converged %q, %v", tc.lines, got, err)
		}
	}
}

// TestConvergeAndRemoveJob converges the entry, checks what it writes,
// converges again (nothing changes), and removes it: only the entry goes.
func TestConvergeAndRemoveJob(t *testing.T) {
	s := cronJobSpec(t, "backup", "0 0 31 2 *", "backup /etc")
	const want = "0 0 31 2 * backup /etc"
	for _, tc := range []struct {
		name                string
		lines, out, removed []string
	}{
		{"empty", nil, []string{"# tend: backup", want}, nil},
		{"appended", []string{"MAILTO=x", "@daily other", ""}, []string{"MAILTO=x", "@daily other", "", "# tend: backup", want}, []string{"MAILTO=x", "@daily other", ""}},
		{
			"with Ansible's and pyinfra's comments",
			[]string{"#Ansible: backup", "# tend: backup", "0 0 31 2 *\tbackup /etc", "# pyinfra-name=x", "@weekly y"},
			[]string{"#Ansible: backup", "# tend: backup", "0 0 31 2 *\tbackup /etc", "# pyinfra-name=x", "@weekly y"},
			[]string{"#Ansible: backup", "# pyinfra-name=x", "@weekly y"},
		},
		{"a job under the marker is the entry's", []string{"# tend: backup", "@daily old", "@hourly x"}, []string{"# tend: backup", want, "@hourly x"}, []string{"@hourly x"}},
		{"a marker alone: the job goes under it", []string{"A=1", "# tend: backup", "# c", "@daily x"}, []string{"A=1", "# tend: backup", want, "# c", "@daily x"}, []string{"A=1", "# c", "@daily x"}},
		// A note or a blank line someone put under the marker: the marker
		// goes down to the spec's job, and the note stays where it is.
		{"a note under the marker", []string{"# tend: backup", "# note", want}, []string{"# note", "# tend: backup", want}, []string{"# note"}},
		{"a blank line under the marker", []string{"# tend: backup", "", want, "@hourly x"}, []string{"", "# tend: backup", want, "@hourly x"}, []string{"", "@hourly x"}},
		{"the marker under the job", []string{"@hourly x", want, "# tend: backup"}, []string{"@hourly x", "# tend: backup", want}, []string{"@hourly x"}},
		{"the same job under another marker is not taken", []string{"# tend: other", want}, []string{"# tend: other", want, "# tend: backup", want}, []string{"# tend: other", want}},
	} {
		out, err := convergeJob(tc.lines, s, nil)
		if err != nil || !reflect.DeepEqual(out, tc.out) {
			t.Errorf("%s: %q, %v; want %q", tc.name, out, err, tc.out)
			continue
		}
		if again, err := convergeJob(out, s, nil); err != nil || !reflect.DeepEqual(again, out) {
			t.Errorf("%s: converged again: %q, %v", tc.name, again, err)
		}
		if o, exists, err := observeJob(out, s); err != nil || !exists || o != (cronJobObserved{s.Schedule, s.Command, true}) {
			t.Errorf("%s: observed %+v, %v, %v", tc.name, o, exists, err)
		}
		removed, err := removeJob(out, s)
		if err != nil || !reflect.DeepEqual(removed, tc.removed) {
			t.Errorf("%s: removed: %q, %v; want %q", tc.name, removed, err, tc.removed)
		}
		if again, err := removeJob(removed, s); err != nil || !reflect.DeepEqual(again, removed) {
			t.Errorf("%s: removed again: %q, %v", tc.name, again, err)
		}
	}
}

// TestConvergeJobKeepsWhatIsSettled: an update changes only what differs in
// current, and takes the rest of the line from the crontab.
func TestConvergeJobKeepsWhatIsSettled(t *testing.T) {
	s := cronJobSpec(t, "backup", "0 6 * * *", "report --pdf")
	parted := []string{"# tend: backup", "# note", "0 6 * * * report --pdf"}
	for _, tc := range []struct {
		name    string
		lines   []string
		current cronJobObserved
		want    []string
	}{
		{"the schedule", []string{"# tend: backup", "0 9 * * * report"}, cronJobObserved{"0 6 * * *", "report", true}, []string{"# tend: backup", "0 9 * * * report --pdf"}},
		{"the command", []string{"# tend: backup", "0 9 * * * report -v"}, cronJobObserved{"0 9 * * *", "report --pdf", true}, []string{"# tend: backup", "0 6 * * * report -v"}},
		{"neither", []string{"# tend: backup", "0 9 * * * report -v"}, cronJobObserved{"0 9 * * *", "report -v", true}, []string{"# tend: backup", "0 6 * * * report --pdf"}},
		{"both", []string{"# tend: backup", "0 9 * * *\treport -v"}, cronJobObserved{"0 6 * * *", "report --pdf", true}, []string{"# tend: backup", "0 9 * * *\treport -v"}},
		{"the marker's place", parted, cronJobObserved{"0 6 * * *", "report --pdf", true}, parted},
		{"all but the marker's place", parted, cronJobObserved{"0 6 * * *", "report --pdf", false}, []string{"# note", "# tend: backup", "0 6 * * * report --pdf"}},
	} {
		if got, err := convergeJob(tc.lines, s, &tc.current); err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}

func TestRemoveJob(t *testing.T) {
	s := cronJobSpec(t, "backup", "@daily", "backup")
	for _, tc := range []struct {
		name        string
		lines, want []string
	}{
		{"gone", []string{"@hourly x"}, []string{"@hourly x"}},
		{"changed by hand", []string{"# tend: backup", "@weekly backup"}, nil},
		{"deleted by hand, its command under another marker", []string{"# tend: other", "@daily backup"}, []string{"# tend: other", "@daily backup"}},
		{"job deleted by hand", []string{"# tend: backup", "", "@hourly x"}, []string{"", "@hourly x"}},
		{"a note under the marker", []string{"# tend: backup", "# note", "@daily backup", "@hourly x"}, []string{"# note", "@hourly x"}},
		{"the marker moved under the job", []string{"@daily backup", "@hourly x", "# tend: backup"}, []string{"@hourly x"}},
	} {
		got, err := removeJob(tc.lines, s)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	if _, err := removeJob([]string{"# tend: backup", "# tend: backup"}, s); err == nil {
		t.Error("duplicate markers: no error")
	}
	// Without its marker it is anyone's, also when its schedule was changed.
	for _, lines := range [][]string{
		{"@hourly x", "@daily backup"},
		{"@hourly x", "@weekly backup"},
		{"# tend: backup", "# note", "@weekly backup"},
	} {
		want := fmt.Sprintf("tend-cron's crontab has %q without the line \"# tend: backup\" right above it: ", lines[len(lines)-1])
		if _, err := removeJob(lines, s); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q: %v, want %s", lines, err, want)
		}
	}
}
