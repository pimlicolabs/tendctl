package resources

import (
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// TestExecDelete: removal runs undo, whatever the guard says, but not for a
// user who is gone. A command that cannot be undone is a setting.
func TestExecDelete(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	undo := "echo undo >> " + ran
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		s       ExecSpec
		setting bool
		runs    bool
	}{
		{"undo", ExecSpec{Creates: "/nonexistent", Undo: undo, User: me.Username}, false, true},
		{"irreversible", ExecSpec{Creates: "/", Irreversible: true}, true, false},
		{"no such user", ExecSpec{Creates: "/", Undo: undo, User: "tend-no-such-user"}, false, false},
	} {
		os.Remove(ran)
		c := &resource.Ctx{Context: t.Context()}
		if got := Exec.IsSetting(c, &tc.s); got != tc.setting {
			t.Errorf("%s: setting %v", tc.name, got)
		}
		if err := (execImpl{}).Delete(c, &tc.s, struct{}{}); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if _, err := os.Stat(ran); (err == nil) != tc.runs {
			t.Errorf("%s: undo ran: %v, want %v", tc.name, err == nil, tc.runs)
		}
	}
}

func TestExecInputs(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	c := &resource.Ctx{Context: t.Context()}
	s := &ExecSpec{
		User:    me.Username,
		Command: `[ "$(cat; printf !)" = "hello!" ]`,
		Stdin:   "hello",
	}
	if err := runCommand(c, s); err != nil {
		t.Fatal(err)
	}
	s.Command = "#!/bin/sh\n" + `[ "$(cat /dev/stdin)" = "$PASSWORD" ] && [ "$PUBLIC" = ok ]`
	s.Stdin = ""
	s.Env = map[string]string{"PUBLIC": "ok"}
	s.Ephemeral = []string{"env.PASSWORD", "stdin"}
	if err := runCommand(c, s); err == nil {
		t.Fatal("ran without an input resolver")
	}
	values := map[string]string{"stdin": "text with $ and ' and \""}
	c.Ephemeral = func() (map[string]string, error) { return values, nil }
	if err := runCommand(c, s); err == nil || !strings.Contains(err.Error(), "env.PASSWORD") {
		t.Fatalf("missing password: %v", err)
	}
	values["env.PASSWORD"] = "not\x00allowed"
	if err := runCommand(c, s); err == nil || !strings.Contains(err.Error(), "NUL") || strings.Contains(err.Error(), "allowed") {
		t.Fatalf("invalid password: %v", err)
	}
	values["env.PASSWORD"] = values["stdin"]
	if err := runCommand(c, s); err != nil {
		t.Fatal(err)
	}
	if len(s.Env) != 1 || s.Stdin != "" || c.HideOutput {
		t.Fatal("command left inputs or output hiding behind")
	}
}

func TestShebang(t *testing.T) {
	for _, tc := range []struct {
		command, name string
		args          []string
		err           string
	}{
		{"echo hi", "", nil, ""},
		{"\n#!/bin/bash", "", nil, ""},
		{"#!/bin/bash\necho hi\n", "/bin/bash", nil, ""},
		{"#!/bin/sh", "/bin/sh", nil, ""},
		{"#! /bin/bash -eu \necho hi", "/bin/bash", []string{"-eu"}, ""},
		{"#!/usr/bin/env -S python3 -u\n", "/usr/bin/env", []string{"-S python3 -u"}, ""},
		{"#!/bin/bash\r\necho hi\r\n", "", nil, "Windows line endings"},
		{"#!bash\n", "", nil, "full path"},
		{"#!\n", "", nil, "full path"},
	} {
		name, args, err := shebang(tc.command)
		if name != tc.name || !slices.Equal(args, tc.args) {
			t.Errorf("%q: got %q %q", tc.command, name, args)
		}
		if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q: error %v, want %q", tc.command, err, tc.err)
		}
	}
	for _, s := range []ExecSpec{
		{Command: "#!bash", Creates: "/x", Irreversible: true},
		{Command: "true", Unless: "#!bash", Irreversible: true},
		{Command: "true", Creates: "/x", Undo: "#!bash"},
	} {
		if err := s.Normalize(); err == nil {
			t.Errorf("%+v: accepted", s)
		}
	}
}

// TestExecScript: a script is run by its interpreter, from a directory only
// the user can reach, which is gone afterwards. An unless whose interpreter is
// not installed yet has not run.
func TestExecScript(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	c := &resource.Ctx{Context: t.Context()}
	out := filepath.Join(t.TempDir(), "out")
	s := &ExecSpec{User: me.Username, Env: map[string]string{"OUT": out}, Command: `#!/bin/sh -e
printf '%s\n' "$0" "$(ls -ld "$(dirname "$0")" | cut -c 1-10)" > "$OUT"
false
echo not reached >> "$OUT"
`}
	if _, err := (execImpl{}).Create(c, s, nil); err == nil || !strings.HasPrefix(err.Error(), "/bin/sh: exit status 1") {
		t.Errorf("error %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	script, mode, _ := strings.Cut(string(got), "\n")
	if mode != "drwx------\n" {
		t.Errorf("got %q", got)
	}
	if _, err := os.Stat(filepath.Dir(script)); !os.IsNotExist(err) {
		t.Errorf("%s is left: %v", script, err)
	}

	s.Unless = "#!/nonexistent/python3\n"
	if _, exists, err := (execImpl{}).Read(c, s); exists || err != nil {
		t.Errorf("missing interpreter: exists %v, %v", exists, err)
	}
}
