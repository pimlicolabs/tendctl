package resources

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// TestGemInstallRefusesAUsersBin: root installs no commands in a directory that
// a user can change, as /usr/local/bin is on an Intel Mac with Homebrew.
func TestGemInstallRefusesAUsersBin(t *testing.T) {
	dir := strict(t)
	bin := userDir(t, filepath.Join(dir, "bin"))
	c := &resource.Ctx{Context: context.Background(), Log: func(l string) { t.Error(l) }}
	s := &GemPackageSpec{Name: "tend-none", Version: "1.0"}
	refused := func(why string) {
		t.Helper()
		err := gemInstall(c, scope{Owner: account{Name: "root"}, Bin: bin}, s)
		if err == nil || !strings.HasPrefix(err.Error(), "root does not work in "+bin+", ") || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), ": set user to the user it is for") {
			t.Errorf("err = %v, want %s", err, why)
		}
	}
	refused("owns " + bin)
	must(t, os.Chown(bin, 0, 0))
	refused(letUserWrite(t, bin))
}
