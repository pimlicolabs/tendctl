package resource

import (
	"context"
	"testing"
)

func TestCommandMissing(t *testing.T) {
	c := &Ctx{Context: context.Background()}
	for _, tc := range []struct {
		cmd  Command
		want bool
	}{
		{Command{Name: "tend-no-such-command"}, true},
		{Command{Name: "/nonexistent/tend"}, true},
		{Command{Name: "sh", Args: []string{"-c", "exit 1"}}, false},
		// It ran and failed, printing "No such file or directory".
		{Command{Name: "ls", Args: []string{"/nonexistent"}}, false},
	} {
		_, err := c.Run(tc.cmd)
		if err == nil {
			t.Fatalf("%s: no error", tc.cmd.Name)
		}
		if got := CommandMissing(err); got != tc.want {
			t.Errorf("%s %v: CommandMissing(%v) = %v, want %v", tc.cmd.Name, tc.cmd.Args, err, got, tc.want)
		}
	}
	if CommandMissing(nil) {
		t.Error("CommandMissing(nil) = true")
	}
}
