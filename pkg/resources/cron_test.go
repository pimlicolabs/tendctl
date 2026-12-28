package resources

import (
	"context"
	"errors"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestClassifyLine(t *testing.T) {
	job := func(schedule, command string) cronLine {
		return cronLine{kind: cronJob, schedule: schedule, command: command}
	}
	variable := func(name, value string) cronLine {
		return cronLine{kind: cronVariable, name: name, value: value}
	}
	for _, tc := range []struct {
		text string
		want cronLine
	}{
		// pyinfra's fact tests.
		{"* * * * * apt update", job("* * * * *", "apt update")},
		{"*\t*\t*\t*\t*\tapt update", job("* * * * *", "apt update")},
		{"0 0 * * * apt install -fy", job("0 0 * * *", "apt install -fy")},
		{"@daily echo daily", job("@daily", "echo daily")},
		{"@reboot echo rebooted", job("@reboot", "echo rebooted")},
		{"# this is a comment", cronLine{kind: cronComment}},
		{"MAILTO=me@example.com", variable("MAILTO", "me@example.com")},
		{"CRON_TZ=Europe/Amsterdam", variable("CRON_TZ", "Europe/Amsterdam")},
		{"MAILTO = me@example.com", variable("MAILTO", "me@example.com")},
		{"cron_tz = Europe/Amsterdam", variable("cron_tz", "Europe/Amsterdam")},
		{"SHELL=/bin/bash", variable("SHELL", "/bin/bash")},
		// Quoted names and values, blanks around them.
		{`"I"=3`, variable("I", "3")},
		{`'A B' = x`, variable("A B", "x")},
		{`  MAILTO=""  `, variable("MAILTO", "")},
		{`Q='a"b'`, variable("Q", `a"b`)},
		{`S="it's"`, variable("S", "it's")},
		{`S="half`, variable("S", `"half`)},
		{`P=a=b`, variable("P", "a=b")},
		{"\tX\t=\ty", variable("X", "y")},
		// Leading blanks, inner blanks of the command kept, trailing cut.
		{"  0   0  31 2 *   echo  a\tb \t", job("0 0 31 2 *", "echo  a\tb")},
		{"@weekly   borg prune --glob-archives weekly-* --keep-last 6", job("@weekly", "borg prune --glob-archives weekly-* --keep-last 6")},
		{"0 3 * * * echo a=b", job("0 3 * * *", "echo a=b")},
		// A CRLF line keeps its \r.
		{"0 0 * * * echo hi\r", job("0 0 * * *", "echo hi\r")},
		{"A=b\r", variable("A", "b\r")},
		// Not jobs.
		{"", cronLine{kind: cronBlank}},
		{" \t ", cronLine{kind: cronBlank}},
		{"   # indented", cronLine{kind: cronComment}},
		{"0 0 * * *", cronLine{kind: cronOther}},
		{"0 0 * * *   ", cronLine{kind: cronOther}},
		{"0 0 *", cronLine{kind: cronOther}},
		{"@daily", cronLine{kind: cronOther}},
		{"@ echo", cronLine{kind: cronOther}},
		{"\r", cronLine{kind: cronOther}},
	} {
		if got := classifyLine(tc.text); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: %+v, want %+v", tc.text, got, tc.want)
		}
	}
}

// TestCronLinesReadBack: the line of every job and variable that Normalize
// accepts reads back as that job or variable, else tend would not find it
// again. The texts are put together from what crontab's syntax is made of.
func TestCronLinesReadBack(t *testing.T) {
	parts := []string{"a", " ", "\t", "=", "\"", "'", "#", "@", "%", "\\", "$", "*", "5", "-", "/", ",", "ü"}
	r := rand.New(rand.NewPCG(1, 2))
	text := func() string {
		var b strings.Builder
		for range r.IntN(8) + 1 {
			b.WriteString(parts[r.IntN(len(parts))])
		}
		return b.String()
	}
	for range 20000 {
		for _, schedule := range []string{"0 0 31 2 *", "@daily"} {
			s := &CronJobSpec{Name: "n", User: "u", Schedule: schedule, Command: text()}
			if s.Normalize() != nil {
				continue
			}
			if got, want := classifyLine(s.Schedule+" "+s.Command), (cronLine{kind: cronJob, schedule: s.Schedule, command: s.Command}); got != want {
				t.Errorf("%q %q reads back as %+v", s.Schedule, s.Command, got)
			}
		}
		s := &CronEnvSpec{User: "u", Name: "N", Value: text()}
		if s.Normalize() != nil {
			continue
		}
		if got, want := classifyLine(varLine(s.Name, s.Value)), (cronLine{kind: cronVariable, name: s.Name, value: s.Value}); got != want {
			t.Errorf("%q reads back as %+v", s.Value, got)
		}
	}
}

func TestSplitCrontab(t *testing.T) {
	for _, tc := range []struct {
		out  string
		want []string
	}{
		{"", nil},
		{"\n", []string{""}},
		{"a\n", []string{"a"}},
		{"a\n\nb\n", []string{"a", "", "b"}},
		{"a\nb", []string{"a", "b"}},
	} {
		if got := splitCrontab(tc.out); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: %q, want %q", tc.out, got, tc.want)
		}
	}
}

func TestBlankLines(t *testing.T) {
	for _, tc := range []struct {
		lines []string
		want  bool
	}{
		{nil, true},
		{[]string{"", " \t"}, true},
		{[]string{"", "# c"}, false},
		{[]string{"\r"}, false},
	} {
		if got := blankLines(tc.lines); got != tc.want {
			t.Errorf("%q: %v", tc.lines, got)
		}
	}
}

// TestCrontabListError reads the errors of commands that print what
// crontab -l prints, exit as it does, or are missing.
func TestCrontabListError(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	run := func(script string) error {
		_, err := c.Output(resource.Command{Name: "sh", Args: []string{"-c", script}})
		return err
	}
	if err := crontabListError("tend-cron", nil); err != nil {
		t.Errorf("nil: %v", err)
	}
	if err := crontabListError("tend-cron", run("echo 'no crontab for tend-cron' >&2; exit 1")); err != nil {
		t.Errorf("no crontab: %v", err)
	}
	if err := crontabListError("tend-cron", run("echo 'The user tend-cron cannot use this program (crontab)' >&2; exit 1")); !errors.Is(err, errDenied) {
		t.Errorf("denied: %v", err)
	}
	_, missing := c.Output(resource.Command{Name: "tend-no-such-crontab"})
	if err := crontabListError("tend-cron", missing); !errors.Is(err, errNoCrontab) {
		t.Errorf("missing: %v", err)
	}
	for _, script := range []string{
		"echo 'no crontab for tend-cron' >&2; exit 2", // another status
		"echo 'something else' >&2; exit 1",
		"exit 1",
	} {
		err := run(script)
		if got := crontabListError("tend-cron", err); got != err {
			t.Errorf("%s: %v, want the error itself", script, got)
		}
	}
}

// TestCrontabUnread: the plan says why tend cannot read a crontab in the words
// that the other types have for it, with the user's name.
func TestCrontabUnread(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	fakeAccounts(t, map[string]string{"dev": t.TempDir()})
	check := func(user, why string) {
		t.Helper()
		for typ, read := range map[string]func() (bool, error){
			"cron_job": func() (bool, error) {
				_, exists, err := cronJobImpl{}.Read(c, &CronJobSpec{User: user, Name: "backup"})
				return exists, err
			},
			"cron_env": func() (bool, error) {
				_, exists, err := cronEnvImpl{}.Read(c, &CronEnvSpec{User: user, Name: "MAILTO"})
				return exists, err
			},
		} {
			c.Unseen, c.Unmet = false, resource.Unmet{}
			if exists, err := read(); exists || err != nil || !c.Unseen || c.Unmet.Now != why {
				t.Errorf("%s: exists %v, unseen %v, %q, %v; want unseen, %q", typ, exists, c.Unseen, c.Unmet.Now, err, why)
			}
		}
	}
	check("nobody-here", "user nobody-here does not exist")
	dir := t.TempDir()
	fakeTool(t, dir, "crontab", "echo \"The user $3 cannot use this program (crontab)\" >&2; exit 1\n")
	onPath(t, dir)
	check("dev", "dev may not use crontab")
	offPath(t, "crontab")
	check("dev", "crontab is not installed")
}

func TestCronSpool(t *testing.T) {
	for family, want := range map[string]string{
		"debian": "/var/spool/cron/crontabs/tend-cron",
		"rhel":   "/var/spool/cron/tend-cron",
	} {
		if got := cronSpool(family, "tend-cron"); got != want {
			t.Errorf("%s: %s, want %s", family, got, want)
		}
	}
}
