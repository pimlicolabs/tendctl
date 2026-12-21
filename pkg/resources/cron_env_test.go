package resources

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func decodeCronEnv(t *testing.T, raw string) (*CronEnvSpec, error) {
	t.Helper()
	s, err := CronEnv.Decode(json.RawMessage(raw))
	if err != nil {
		return nil, err
	}
	return s.(*CronEnvSpec), nil
}

func TestCronEnvSpecNormalize(t *testing.T) {
	spec := func(user, name, value string) string {
		b, _ := json.Marshal(CronEnvSpec{User: user, Name: name, Value: value})
		return string(b)
	}
	for _, raw := range []string{
		spec("root", "MAILTO", ""),
		spec("tend-cron", "MAILTO", "ops@example.com"),
		spec("app.svc", "PATH", "/usr/local/bin:/usr/bin:$HOME/bin"),
		spec("root", "_x1", `a"b`),
		spec("root", "S", "it's"),
		spec("root", "CRON_TZ", "Europe/Amsterdam"),
		spec("root", "HOME", "/srv/app"),
		spec("root", "SHELL", "/bin/bash"),
		spec("root", "logname", "x"),
		spec("root", "A", "x y"),
		spec("root", "A", "こんにちは"),
		// Debian's crontab takes a variable line of 998 bytes.
		spec("root", "V", strings.Repeat("a", 994)),
		spec("root", "V", strings.Repeat("a", 993)+`"`),
	} {
		s, err := decodeCronEnv(t, raw)
		if err != nil {
			t.Errorf("%s: %v", raw, err)
			continue
		}
		if got, _ := json.Marshal(s); string(got) != raw {
			t.Errorf("%s: %s", raw, got)
		}
	}
	// value has no omitempty: "" is kept in state.
	if got, _ := json.Marshal(CronEnvSpec{User: "root", Name: "MAILTO"}); !strings.Contains(string(got), `"value":""`) {
		t.Errorf("empty value: %s", got)
	}
	for _, tc := range []struct {
		raw, err string
	}{
		{spec("", "A", "x"), `user ""`},
		{spec("x; reboot", "A", "x"), `user "x; reboot"`},
		{spec("1000", "A", "x"), `user "1000"`},
		{spec("-x", "A", "x"), `user "-x"`},
		{spec("root", "", "x"), `name "" must be a variable name`},
		{spec("root", "1A", "x"), `name "1A" must be a variable name`},
		{spec("root", "A-B", "x"), `name "A-B"`},
		{spec("root", "A B", "x"), `name "A B"`},
		{spec("root", `"A"`, "x"), `name "\"A\""`},
		// cron sets them from the account: jobs never see the value.
		{spec("root", "LOGNAME", "x"), "name LOGNAME cannot be set: cron sets it from the user's account, and its jobs never see another value"},
		{spec("root", "USER", "x"), "name USER cannot be set: cronie (RHEL family) sets it from the user's account, and its jobs never see another value"},
		{spec("root", "A", "a\nb"), "value must be one line"},
		{spec("root", "A", "a\tb"), "value must be one line"},
		{spec("root", "A", " a"), "value must not start or end with a blank"},
		{spec("root", "A", "a "), "value must not start or end with a blank"},
		{spec("root", "A", `a"b'c`), `value must not hold both " and '`},
		// Debian's crontab reads a longer one as a job: "bad minute".
		{spec("root", "V", strings.Repeat("a", 995)), "value is too long: the line that sets V would be 999 bytes, and crontab takes at most 998"},
		{spec("root", "V", strings.Repeat("a", 994)+`"`), "value is too long: the line that sets V would be 999 bytes"},
		{spec("root", "LONGER", strings.Repeat("a", 991)), "value is too long: the line that sets LONGER would be 1000 bytes"},
		{`{"user":"root","name":"A"}`, ""}, // value is required by HCL, not by JSON
	} {
		_, err := decodeCronEnv(t, tc.raw)
		if tc.err == "" {
			if err != nil {
				t.Errorf("%s: %v", tc.raw, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v, want %q", tc.raw, err, tc.err)
		}
	}
}

// TestVarLine: what varLine writes, classifyLine reads back.
func TestVarLine(t *testing.T) {
	for _, tc := range []struct{ value, line string }{
		{"", `MAILTO=""`},
		{"me@example.com", `MAILTO="me@example.com"`},
		{`a"b`, `MAILTO='a"b'`},
		{"it's", `MAILTO="it's"`},
		{"$HOME/bin", `MAILTO="$HOME/bin"`},
		{`"`, `MAILTO='"'`},
	} {
		line := varLine("MAILTO", tc.value)
		if line != tc.line {
			t.Errorf("%q: %s, want %s", tc.value, line, tc.line)
		}
		if got := classifyLine(line); got.kind != cronVariable || got.name != "MAILTO" || got.value != tc.value {
			t.Errorf("%s: read back %+v", line, got)
		}
	}
}

func TestFindVar(t *testing.T) {
	mailto := func(value string) *CronEnvSpec {
		return &CronEnvSpec{User: "tend-cron", Name: "MAILTO", Value: value}
	}
	const two = `tend-cron's crontab sets MAILTO 2 times above its first entry: delete the extra lines`
	for _, tc := range []struct {
		name  string
		lines []string
		s     *CronEnvSpec
		want  int
		err   string
	}{
		{"none", nil, mailto(""), -1, ""},
		{"above every entry", []string{"# MAILTO=a", `"MAILTO" = c`, "0 0 * * * MAILTO=b", "MAILTO=d"}, mailto(""), 1, ""},
		{"names are case-sensitive", []string{"mailto=e", "MAILTO=x"}, &CronEnvSpec{User: "u", Name: "mailto", Value: "e"}, 0, ""},
		{"only under an entry: someone's own", []string{"@daily x", "MAILTO=a"}, mailto("a"), -1, ""},
		{"no entry", []string{"PATH=/bin", "MAILTO=a"}, mailto(""), 1, ""},
		// Of two lines above every entry, cron uses the last: tend's while
		// it holds the value, else it cannot tell which is its own.
		{"two, the last with the value", []string{"MAILTO=me@example.com", `MAILTO=""`, "@daily x"}, mailto(""), 1, ""},
		{"two, the first with the value", []string{`MAILTO=""`, "MAILTO=me@example.com", "@daily x"}, mailto(""), -1, two},
		{"two, neither with the value", []string{"MAILTO=a", "MAILTO=b"}, mailto(""), -1, two},
		{"one with another value, one under an entry", []string{"MAILTO=a", "@daily x", "MAILTO=b"}, mailto(""), 0, ""},
	} {
		got, err := findVar(tc.lines, tc.s)
		if tc.err != "" {
			if err == nil || err.Error() != tc.err {
				t.Errorf("%s: %d, %v; want %q", tc.name, got, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: %d, %v; want %d", tc.name, got, err, tc.want)
		}
	}
}

// TestConvergeAndRemoveVar converges the variable, converges again
// (nothing changes) and removes it: the crontab is as it was.
func TestConvergeAndRemoveVar(t *testing.T) {
	s := &CronEnvSpec{User: "tend-cron", Name: "MAILTO", Value: "ops@example.com"}
	for _, tc := range []struct {
		name  string
		lines []string
		out   []string
		d     cronEnvData
	}{
		{"empty", nil, []string{`MAILTO="ops@example.com"`}, cronEnvData{}},
		{"on top, over a marker", []string{"# tend: x", "@daily x"}, []string{`MAILTO="ops@example.com"`, "# tend: x", "@daily x"}, cronEnvData{}},
		{"adopted as it is", []string{"MAILTO = ops@example.com", "@daily x"}, []string{"MAILTO = ops@example.com", "@daily x"}, cronEnvData{Line: "MAILTO = ops@example.com"}},
		{"adopted, the last of two above every entry", []string{"MAILTO=me@example.com", "MAILTO = ops@example.com", "@daily x"}, []string{"MAILTO=me@example.com", "MAILTO = ops@example.com", "@daily x"}, cronEnvData{Line: "MAILTO = ops@example.com"}},
		{
			"one under an entry is someone's own: one goes on top",
			[]string{"@daily x", "MAILTO = me@example.com"},
			[]string{`MAILTO="ops@example.com"`, "@daily x", "MAILTO = me@example.com"},
			cronEnvData{},
		},
		{
			"adopted, rewritten; a later one stays",
			[]string{"MAILTO = me@example.com", "cron_tz = Europe/Amsterdam", "@daily x", "MAILTO=late@example.com"},
			[]string{`MAILTO="ops@example.com"`, "cron_tz = Europe/Amsterdam", "@daily x", "MAILTO=late@example.com"},
			cronEnvData{Line: "MAILTO = me@example.com"},
		},
	} {
		out, d, err := convergeVar(tc.lines, s)
		if err != nil || !reflect.DeepEqual(out, tc.out) || d != tc.d {
			t.Errorf("%s: %q, %+v, %v; want %q, %+v", tc.name, out, d, err, tc.out, tc.d)
			continue
		}
		if again, _, err := convergeVar(out, s); err != nil || !reflect.DeepEqual(again, out) {
			t.Errorf("%s: converged again: %q, %v", tc.name, again, err)
		}
		removed, err := removeVar(out, s, d)
		if err != nil || strings.Join(removed, "\n") != strings.Join(tc.lines, "\n") {
			t.Errorf("%s: removed: %q, %v", tc.name, removed, err)
		}
		if again, err := removeVar(removed, s, d); err != nil || !reflect.DeepEqual(again, removed) {
			t.Errorf("%s: removed again: %q, %v", tc.name, again, err)
		}
	}
	// Deleted by hand: nothing to put back, nothing added.
	if got, err := removeVar([]string{"@daily x"}, s, cronEnvData{Line: "MAILTO=me"}); err != nil || !reflect.DeepEqual(got, []string{"@daily x"}) {
		t.Errorf("deleted by hand: %q, %v", got, err)
	}
}

// TestCronEnvOthersLines: lines someone adds or deletes beside tend's.
func TestCronEnvOthersLines(t *testing.T) {
	const job = "0 0 31 2 * true"
	off := &CronEnvSpec{User: "tend-cron", Name: "MAILTO", Value: ""}

	// An earlier line someone adds above the one tend created: cron uses
	// tend's, nothing changes, and removal deletes tend's alone.
	out, d, err := convergeVar([]string{job}, off)
	if want := []string{`MAILTO=""`, job}; err != nil || !reflect.DeepEqual(out, want) || d != (cronEnvData{}) {
		t.Fatalf("created: %q, %+v, %v", out, d, err)
	}
	earlier := []string{"MAILTO=me@example.com", `MAILTO=""`, job}
	if again, _, err := convergeVar(earlier, off); err != nil || !reflect.DeepEqual(again, earlier) {
		t.Errorf("an earlier line: converged %q, %v", again, err)
	}
	if removed, err := removeVar(earlier, off, d); err != nil || !reflect.DeepEqual(removed, []string{"MAILTO=me@example.com", job}) {
		t.Errorf("an earlier line: removed %q, %v", removed, err)
	}

	// A line someone adds under tend's, above every entry: cron uses theirs,
	// and tend cannot tell its own line: it changes and removes nothing.
	later := []string{`MAILTO=""`, "MAILTO=me@example.com", job}
	const two = `tend-cron's crontab sets MAILTO 2 times above its first entry: delete the extra lines`
	if _, _, err := convergeVar(later, off); err == nil || err.Error() != two {
		t.Errorf("a line under tend's: converged, %v", err)
	}
	if _, err := removeVar(later, off, d); err == nil || err.Error() != two {
		t.Errorf("a line under tend's: removed, %v", err)
	}

	// The adopted line deleted by hand: a line under an entry is someone's
	// own, never rewritten; a line goes on top, and removal puts back the
	// adopted one there.
	me := &CronEnvSpec{User: "tend-cron", Name: "MAILTO", Value: "me@example.com"}
	fixture := []string{"MAILTO=me@example.com", job, "MAILTO=late@example.com", "0 0 30 2 * true"}
	out, d, err = convergeVar(fixture, me)
	if err != nil || !reflect.DeepEqual(out, fixture) || d != (cronEnvData{Line: "MAILTO=me@example.com"}) {
		t.Fatalf("adopted: %q, %+v, %v", out, d, err)
	}
	if i, err := findVar(fixture[1:], me); err != nil || i != -1 {
		t.Errorf("the adopted line deleted: found %d, %v", i, err)
	}
	out, _, err = convergeVar(fixture[1:], me)
	if want := append([]string{`MAILTO="me@example.com"`}, fixture[1:]...); err != nil || !reflect.DeepEqual(out, want) {
		t.Errorf("the adopted line deleted: converged %q, %v; want %q", out, err, want)
	}
	if removed, err := removeVar(out, me, d); err != nil || !reflect.DeepEqual(removed, fixture) {
		t.Errorf("the adopted line deleted: removed %q, %v", removed, err)
	}
}
