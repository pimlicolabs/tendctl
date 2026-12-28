package resources

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// TestSealDirRefusesACLs: no mode limits an ACL on macOS, so one that lets
// somebody write in the directory where root is to build is refused as much as
// one that what is made there inherits, and stays. One that lets nobody change
// it does no harm.
func TestSealDirRefusesACLs(t *testing.T) {
	for entry, refused := range map[string]bool{
		"nobody allow list,add_file,search,add_subdirectory,delete_child": true,
		"nobody allow writesecurity":                                      true,
		"nobody allow list,file_inherit,directory_inherit":                true,
		"nobody allow list,search":                                        false,
		"everyone deny delete":                                            false,
	} {
		dir := t.TempDir()
		must(t, os.Chmod(dir, 0o755))
		allow(t, dir, entry)
		err := sealDir(opened(t, dir), dir)
		if !refused {
			must(t, err)
		} else if err == nil || !strings.HasPrefix(err.Error(), dir+" has an ACL that gives other users access to it, or to what root builds in it: remove it with chmod -N, ") {
			t.Errorf("%s: err = %v", entry, err)
		}
		if acls(t, dir) == "" {
			t.Errorf("%s: the ACL is gone", entry)
		}
		must(t, dropACLs(opened(t, dir))) // one of them denies its removal
	}
}

// TestSealInRefusesACLs: so is one on a directory that a rebuild keeps.
func TestSealInRefusesACLs(t *testing.T) {
	root := t.TempDir()
	mkTree(t, root, "pyvenv.cfg", "etc/conf")
	allow(t, filepath.Join(root, "etc"), "nobody allow add_file")
	c := &resource.Ctx{Managed: paths(root, "", "etc/conf")}
	if err := sealIn(c, openTestVenv(t, root), "."); err == nil || !strings.HasPrefix(err.Error(), root+"/etc has an ACL ") {
		t.Fatalf("err = %v", err)
	}
}

// TestBuildInGivesBackACL: after a build that fails, the directory has the ACL it
// had, not one that its user gave it meanwhile, which would let them in for good.
func TestBuildInGivesBackACL(t *testing.T) {
	for _, had := range []string{"", "nobody allow list,search"} {
		dir := t.TempDir()
		if had != "" {
			allow(t, dir, had)
		}
		before := acls(t, dir)
		failed := errors.New("ensurepip is not available")
		a := account{Name: "app", UID: os.Getuid(), GID: os.Getgid()}
		err := buildIn(&resource.Ctx{}, openTestVenv(t, dir), a, func() error {
			allow(t, dir, "everyone allow list,add_file,writesecurity,chown,file_inherit")
			return failed
		})
		if !errors.Is(err, failed) || err.Error() != failed.Error() {
			t.Fatalf("err = %v", err)
		}
		if got := acls(t, dir); got != before {
			t.Errorf("ACL %q, want %q", got, before)
		}
	}
}
