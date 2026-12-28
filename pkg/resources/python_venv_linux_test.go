package resources

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// TestSealDirRefusesDefaultACL: what root's build made in a directory with
// a default ACL would inherit its grants, so sealDir refuses it, changing
// nothing.
func TestSealDirRefusesDefaultACL(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	grant := acl([3]int{aclUserObj, 7, -1}, [3]int{aclUser, 7, 65534}, [3]int{aclGroupObj, 5, -1}, [3]int{aclMask, 7, -1}, [3]int{aclOther, 5, -1})
	if err := setXattrAt(dir, "system.posix_acl_default", grant); err != nil {
		t.Skipf("no default ACLs here: %v", err)
	}
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	err = sealDir(d, dir)
	if want := dir + " has a default ACL, which would give other users write access to what root builds in it: remove it with setfacl -k, and its parent directory's, which a new directory inherits, or set user to the user the environment is for"; err == nil || err.Error() != want {
		t.Fatalf("err = %v", err)
	}
	if fi, _ := os.Stat(dir); fi.Mode() != fs.ModeDir|0o777 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if got, err := getXattrAt(dir, "system.posix_acl_default"); err != nil || !strings.HasPrefix(got, grant[:4]) {
		t.Fatalf("ACL %q, %v", got, err)
	}
}

// TestBuildInGivesBackACLs: after a build that fails, the directory has the ACLs
// it had, not those that its user gave it meanwhile, which would let them in for
// good.
func TestBuildInGivesBackACLs(t *testing.T) {
	a := account{Name: "app", UID: os.Getuid(), GID: os.Getgid()}
	if a.UID == 0 {
		a.UID, a.GID = unnamedIDs(t)
	}
	grant := func(uid int) string {
		return acl([3]int{aclUserObj, 7, -1}, [3]int{aclUser, 7, uid}, [3]int{aclGroupObj, 5, -1}, [3]int{aclMask, 7, -1}, [3]int{aclOther, 0, -1})
	}
	for _, had := range []string{"", grant(1)} {
		dir := t.TempDir()
		must(t, os.Chmod(dir, 0o770))
		for _, name := range aclNames {
			if had == "" {
				break
			}
			if err := setXattrAt(dir, name, had); err != nil {
				t.Skipf("no ACLs here: %v", err)
			}
		}
		failed := errors.New("ensurepip is not available")
		err := buildIn(&resource.Ctx{}, openTestVenv(t, dir), a, func() error {
			for _, name := range aclNames {
				if err := setXattrAt(dir, name, grant(65534)); err != nil {
					t.Skipf("no ACLs here: %v", err)
				}
			}
			return failed
		})
		if !errors.Is(err, failed) || err.Error() != failed.Error() {
			t.Fatalf("err = %v", err)
		}
		for _, name := range aclNames {
			if got, err := getXattrAt(dir, name); err != nil || got != had {
				t.Errorf("%s: %q, want %q (%v)", name, got, had, err)
			}
		}
		if fi, _ := os.Stat(dir); fi.Mode() != fs.ModeDir|0o770 {
			t.Errorf("mode %v", fi.Mode())
		}
	}
}
