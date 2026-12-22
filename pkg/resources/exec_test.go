package resources

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// TestExecDelete: removal runs undo, whatever the guard says, but not for a
// user who is gone. A command that cannot be undone is a setting.
func TestExecDelete(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	undo := "echo undo >> " + ran
	for _, tc := range []struct {
		name    string
		s       ExecSpec
		setting bool
		runs    bool
	}{
		{"undo", ExecSpec{Creates: "/nonexistent", Undo: undo}, false, true},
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
