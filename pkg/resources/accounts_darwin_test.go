package resources

import (
	"context"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// TestSystemEntry: macOS has no getent, and the system itself knows accounts
// by more names than one.
func TestSystemEntry(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	if a, ok, err := lookupAccount(c, "root"); err != nil || !ok || a != (account{Name: "root", Home: "/var/root"}) {
		t.Errorf("root: %+v, %v, %v", a, ok, err)
	}
	if gid, ok, err := groupGID(c, "wheel"); err != nil || !ok || gid != 0 {
		t.Errorf("wheel: %d, %v, %v", gid, ok, err)
	}
	if _, ok, err := lookupAccount(c, "tend-no-such"); err != nil || ok {
		t.Errorf("a user who does not exist: %v, %v", ok, err)
	}
	if _, ok, err := groupGID(c, "tend-no-such"); err != nil || ok {
		t.Errorf("a group that does not exist: %v, %v", ok, err)
	}
	if _, _, err := lookupAccount(c, "ROOT"); err == nil || !strings.Contains(err.Error(), "is called root on this host") {
		t.Errorf("ROOT: %v", err)
	}
	if _, _, err := groupGID(c, "WHEEL"); err == nil || !strings.Contains(err.Error(), "is called wheel on this host") {
		t.Errorf("WHEEL: %v", err)
	}
	if _, _, err := getentEntry(c, "shadow", "root", 9); err == nil || !strings.Contains(err.Error(), "macOS has no shadow database") {
		t.Errorf("shadow: %v", err)
	}
}
