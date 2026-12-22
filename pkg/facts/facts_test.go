package facts

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadOSRelease(t *testing.T) {
	for _, tc := range []struct {
		name, release string
		want          OS
	}{
		{"ubuntu", "ID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"24.04\"\nVERSION_CODENAME=noble\n",
			OS{ID: "ubuntu", VersionID: "24.04", Codename: "noble", Family: "debian"}},
		{"debian", "ID=debian\nVERSION_ID=\"13\"\nVERSION_CODENAME=trixie\n",
			OS{ID: "debian", VersionID: "13", Codename: "trixie", Family: "debian"}},
		{"fedora", "ID=fedora\nVERSION_ID=45\n",
			OS{ID: "fedora", VersionID: "45", Family: "rhel"}},
		{"rocky", "ID=\"rocky\"\nID_LIKE=\"rhel centos fedora\"\nVERSION_ID=\"9.6\"\n",
			OS{ID: "rocky", VersionID: "9.6", Family: "rhel"}},
		{"centos stream", "ID=\"centos\"\nID_LIKE=\"rhel fedora\"\nVERSION_ID=\"10\"\n",
			OS{ID: "centos", VersionID: "10", Family: "rhel"}},
		{"other", "ID=alpine\nVERSION_ID=3.22.0\n",
			OS{ID: "alpine", VersionID: "3.22.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "os-release")
			if err := os.WriteFile(path, []byte(tc.release), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := readOSRelease(path)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
