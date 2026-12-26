package facts

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/nss"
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
	defer func(has bool) { nss.HasGetent = has }(nss.HasGetent)
	nss.HasGetent = true
	t.Setenv("SUDO_USER", "tend-nss")
	if u, err := loginUser(); err != nil || u.HomeDir != "/home/nss" {
		t.Fatalf("loginUser = %+v, %v", u, err)
	}
}

func TestReadSystemVersion(t *testing.T) {
	const plist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>ProductBuildVersion</key>
	<string>26C91</string>
	<key>ProductName</key>
	<string>macOS</string>
	<key>ProductVersion</key>
	<string>27.3.1</string>
	<key>iOSSupportVersion</key>
	<string>27.3</string>
</dict>
</plist>
`
	read := func(t *testing.T, content string) (OS, error) {
		path := filepath.Join(t.TempDir(), "SystemVersion.plist")
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return readSystemVersion(path)
	}
	got, err := read(t, plist)
	if err != nil {
		t.Fatal(err)
	}
	if want := (OS{ID: "macos", VersionID: "27.3.1", Family: "macos"}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if _, err := read(t, strings.Replace(plist, "ProductVersion", "Other", 1)); err == nil || !strings.Contains(err.Error(), "has no ProductVersion") {
		t.Fatalf("a file without the version: %v", err)
	}
	if _, err := readSystemVersion(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("a missing file is an error")
	}
}

func TestGroupName(t *testing.T) {
	want := "root"
	if runtime.GOOS == "darwin" {
		want = "wheel"
	}
	if got, err := groupName("0"); err != nil || got != want {
		t.Errorf("the group of gid 0 = %q, %v; want %q", got, err, want)
	}
	if got, err := groupName("3999000009"); err != nil || got != "3999000009" {
		t.Errorf("a gid without a name = %q, %v", got, err)
	}
}

func TestGather(t *testing.T) {
	t.Setenv("SUDO_USER", "")
	f, err := Gather()
	if err != nil {
		t.Fatal(err)
	}
	if f.User == "" || f.Group == "" || f.Home == "" {
		t.Errorf("user %q, group %q, home %q", f.User, f.Group, f.Home)
	}
}
