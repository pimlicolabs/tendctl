package facts

import (
	"os"
	"path/filepath"
	"strings"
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

func TestReadSELinux(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct{ content, want string }{
		{"1\n", "enforcing"},
		{"1", "enforcing"},
		{"0", "permissive"},
		{"0\n", "permissive"},
	} {
		path := filepath.Join(dir, "enforce")
		if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, err := readSELinux(path); err != nil || got != tc.want {
			t.Errorf("readSELinux of %q = %q, %v; want %q", tc.content, got, err, tc.want)
		}
	}
	if got, err := readSELinux(filepath.Join(dir, "missing", "enforce")); err != nil || got != "disabled" {
		t.Errorf("a missing file gives %q, %v; want disabled", got, err)
	}
	path := filepath.Join(dir, "enforce")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := readSELinux(path); err == nil || err.Error() != `selinux: unexpected "x" in `+path {
		t.Errorf("x gives %q, %v", got, err)
	}
	if got, err := readSELinux(dir); err == nil || !strings.HasPrefix(err.Error(), "selinux: ") {
		t.Errorf("a directory gives %q, %v", got, err)
	}
}

// Someone who logs in through sssd or LDAP is in no /etc/passwd.
func TestLoginUserOutsideEtcPasswd(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\n[ \"$1 $2\" = 'passwd tend-nss' ] || exit 2\necho 'tend-nss:*:3999000001:3999000001::/home/nss:/bin/sh'\n"
	if err := os.WriteFile(filepath.Join(dir, "getent"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("SUDO_USER", "tend-nss")
	if u, err := loginUser(); err != nil || u.HomeDir != "/home/nss" {
		t.Fatalf("loginUser = %+v, %v", u, err)
	}
}
