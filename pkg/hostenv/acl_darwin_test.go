package hostenv

import (
	"os/exec"
	"testing"
)

func TestHasACL(t *testing.T) {
	dir := t.TempDir()
	if hasACL(dir) {
		t.Fatal("a new directory has an ACL")
	}
	if out, err := exec.Command("/bin/chmod", "+a", "everyone allow add_file", dir).CombinedOutput(); err != nil {
		t.Fatalf("chmod: %v: %s", err, out)
	}
	if !hasACL(dir) {
		t.Fatal("its ACL is not seen")
	}
	if !hasACL(dir + "/missing") {
		t.Fatal("what cannot be read counts as one")
	}
}
