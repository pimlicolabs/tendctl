package resources

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestMountNormalize(t *testing.T) {
	ok := []struct {
		in, want MountSpec
	}{
		{MountSpec{Path: "/data", Source: "/dev/vdb1", FSType: "ext4"},
			MountSpec{Path: "/data", Source: "/dev/vdb1", FSType: "ext4", Options: []string{"defaults"}}},
		{MountSpec{Path: "/data", Source: "UUID=0a1b", FSType: "xfs", Options: []string{}, Passno: 2},
			MountSpec{Path: "/data", Source: "UUID=0a1b", FSType: "xfs", Options: []string{"defaults"}, Passno: 2}},
		{MountSpec{Path: "/mnt/tend dir;x", Source: "tmpfs", FSType: "tmpfs", Options: []string{"noauto", "size=16m"}},
			MountSpec{Path: "/mnt/tend dir;x", Source: "tmpfs", FSType: "tmpfs", Options: []string{"noauto", "size=16m"}}},
		{MountSpec{Path: "/mnt/b", Source: "/srv/a", FSType: "none", Options: []string{"bind", "ro"}},
			MountSpec{Path: "/mnt/b", Source: "/srv/a", FSType: "none", Options: []string{"bind", "ro"}}},
		{MountSpec{Path: "/srv/www", Source: "/var/www", FSType: "none", Options: []string{"rbind"}, FstabOnly: true},
			MountSpec{Path: "/srv/www", Source: "/var/www", FSType: "none", Options: []string{"rbind"}, FstabOnly: true}},
		{MountSpec{Path: "/mnt/x", Source: "/dev/vdb1", FSType: "ext4", Options: []string{`context="system_u:object_r:httpd_sys_content_t:s0:c1,c2"`}},
			MountSpec{Path: "/mnt/x", Source: "/dev/vdb1", FSType: "ext4", Options: []string{`context="system_u:object_r:httpd_sys_content_t:s0:c1,c2"`}}},
		{MountSpec{Path: "/mnt/nfs", Source: "host:/export", FSType: "nfs4", Options: []string{"_netdev", "x-systemd.automount"}},
			MountSpec{Path: "/mnt/nfs", Source: "host:/export", FSType: "nfs4", Options: []string{"_netdev", "x-systemd.automount"}}},
		{MountSpec{Path: "/mnt/smb", Source: "//host/share", FSType: "cifs", Options: []string{"credentials=/etc/tend-smb"}},
			MountSpec{Path: "/mnt/smb", Source: "//host/share", FSType: "cifs", Options: []string{"credentials=/etc/tend-smb"}}},
		{MountSpec{Path: "/mnt/smb", Source: "//host/share", FSType: "cifs", Options: []string{"username=WORKGROUP/bob", "uid=0", "user"}},
			MountSpec{Path: "/mnt/smb", Source: "//host/share", FSType: "cifs", Options: []string{"username=WORKGROUP/bob", "uid=0", "user"}}},
		{MountSpec{Path: "/mnt/tend-nb\u00a0sp", Source: "tmpfs", FSType: "tmpfs"},
			MountSpec{Path: "/mnt/tend-nb\u00a0sp", Source: "tmpfs", FSType: "tmpfs", Options: []string{"defaults"}}},
		{MountSpec{Path: "/", Source: "LABEL=root", FSType: "fuse.sshfs", Passno: 1},
			MountSpec{Path: "/", Source: "LABEL=root", FSType: "fuse.sshfs", Options: []string{"defaults"}, Passno: 1}},
	}
	for _, c := range ok {
		s := c.in
		if err := s.Normalize(); err != nil {
			t.Errorf("%+v: %v", c.in, err)
			continue
		}
		if !reflect.DeepEqual(s, c.want) {
			t.Errorf("%+v: got %+v, want %+v", c.in, s, c.want)
		}
	}
	bad := []struct {
		s    MountSpec
		want string
	}{
		{MountSpec{Path: "data", Source: "tmpfs", FSType: "tmpfs"}, "must be absolute"},
		{MountSpec{Path: "/data/", Source: "tmpfs", FSType: "tmpfs"}, "is not clean"},
		{MountSpec{Path: "/da\nta", Source: "tmpfs", FSType: "tmpfs"}, "control character"},
		{MountSpec{Path: "/data", Source: "tm\tpfs", FSType: "tmpfs"}, "control character"},
		{MountSpec{Path: "/data", Source: "tmpfs", FSType: "tmpfs", Options: []string{"size=1m\x7f"}}, "control character"},
		{MountSpec{Path: "/data", Source: "", FSType: "tmpfs"}, "source must not be empty"},
		{MountSpec{Path: "/data", Source: "#tmpfs", FSType: "tmpfs"}, "starts with #"},
		{MountSpec{Path: "/data", Source: "srv/a", FSType: "none", Options: []string{"bind"}}, "source of a bind mount: path \"srv/a\" must be absolute"},
		{MountSpec{Path: "/data", Source: "/srv/a/", FSType: "none", Options: []string{"rbind"}}, "is not clean"},
		{MountSpec{Path: "/data", Source: "tmpfs", FSType: ""}, "must be a filesystem type"},
		{MountSpec{Path: "/data", Source: "tmpfs", FSType: "ext 4"}, "must be a filesystem type"},
		{MountSpec{Path: "/data", Source: "tmpfs", FSType: "ext4,xfs"}, "must be a filesystem type"},
		{MountSpec{Path: "/swap", Source: "/swapfile", FSType: "swap"}, "use a swap_file resource"},
		{MountSpec{Path: "/data", Source: "tmpfs", FSType: "tmpfs", Options: []string{"noatime", ""}}, "empty option"},
		{MountSpec{Path: "/data", Source: "tmpfs", FSType: "tmpfs", Options: []string{"size=16m noexec"}}, "holds whitespace"},
		{MountSpec{Path: "/data", Source: "tmpfs", FSType: "tmpfs", Options: []string{"size=16m,noexec"}}, "holds a comma"},
		{MountSpec{Path: "/data", Source: "tmpfs", FSType: "tmpfs", Options: []string{`context="a,b`}}, "does not close"},
		{MountSpec{Path: "/data", Source: "tmpfs", FSType: "tmpfs", Options: []string{"#noatime"}}, "starts with #"},
		{MountSpec{Path: "/data", Source: "tmpfs", FSType: "tmpfs", Options: []string{"remount"}}, "tend remounts when the entry changes"},
		{MountSpec{Path: "/mnt/smb", Source: "//h/s", FSType: "cifs", Options: []string{"password=hunter2"}}, `option "password" holds a password`},
		{MountSpec{Path: "/mnt/smb", Source: "//h/s", FSType: "cifs", Options: []string{"pass=hunter2"}}, "use credentials=<file>"},
		{MountSpec{Path: "/mnt/smb", Source: "//h/s", FSType: "cifs", Options: []string{"Password2=x"}}, "holds a password"},
		{MountSpec{Path: "/mnt/smb", Source: "//h/s", FSType: "cifs", Options: []string{"username=bob%hunter2"}}, `option "username" holds a password`},
		{MountSpec{Path: "/mnt/smb", Source: "//h/s", FSType: "cifs", Options: []string{"user=bob%hunter2"}}, "use credentials=<file>"},
		{MountSpec{Path: "/mnt/smb", Source: "//h/s", FSType: "cifs", Options: []string{"username=WORKGROUP/bob%hunter2"}}, "holds a password"},
		{MountSpec{Path: "/mnt/smb", Source: "//h/s", FSType: "cifs", Options: []string{"USER=bob%"}}, "holds a password"},
		{MountSpec{Path: "/data", Source: "tmpfs", FSType: "tmpfs", Passno: 3}, "passno 3 must be 0, 1 or 2"},
		{MountSpec{Path: "/data", Source: "tmpfs", FSType: "tmpfs", Passno: -1}, "passno -1"},
	}
	for _, c := range bad {
		s := c.s
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.s, err, c.want)
		}
	}
}

func TestMountLine(t *testing.T) {
	for _, c := range []struct {
		s    MountSpec
		want string
	}{
		{MountSpec{Path: "/data", Source: "/dev/vdb1", FSType: "ext4", Options: []string{"defaults"}, Passno: 2}, "/dev/vdb1 /data ext4 defaults 0 2"},
		{MountSpec{Path: "/mnt/tend dir;x", Source: "tmpfs", FSType: "tmpfs", Options: []string{"noauto", "size=16m"}}, `tmpfs /mnt/tend\040dir;x tmpfs noauto,size=16m 0 0`},
		{MountSpec{Path: `/mnt/a\b`, Source: "//host/my share", FSType: "cifs", Options: []string{"credentials=/etc/a b"}}, `//host/my\040share /mnt/a\134b cifs credentials=/etc/a\040b 0 0`},
	} {
		if got := c.s.line(); got != c.want {
			t.Errorf("line: %q, want %q", got, c.want)
		}
		// Read shows the line tend writes as it is: no endless update.
		if got := fstabEntries([]byte(c.want+"\n"), fstabMountKey, c.s.Path); !reflect.DeepEqual(got, []string{c.want}) {
			t.Errorf("read back: %q, want %q", got, c.want)
		}
	}
}

func TestRemountOptions(t *testing.T) {
	for opts, want := range map[string]string{
		"defaults":          "remount,relatime",
		"bind,ro":           "remount,bind,relatime",
		"rbind":             "remount,bind,relatime",
		"noatime":           "remount",
		"size=32m,noexec":   "remount,relatime",
		"relatime,nodev":    "remount",
		"strictatime":       "remount",
		"bind,noatime":      "remount,bind",
		"x-bind,lazytime":   "remount,relatime",
		"x-systemd.noatime": "remount,relatime",
	} {
		if got := remountOptions(strings.Split(opts, ",")); got != want {
			t.Errorf("remountOptions(%s) = %q, want %q", opts, got, want)
		}
	}
}

// pyinfra's fixture (tests/facts/server.Mounts), with stacked mounts, an
// automount and a mount point holding a no-break space (U+00A0) added.
const mountinfoFixture = `2 1 0:26 / / ro,noatime - ext4 /dev/sdb1 rw
33 29 8:1 / /boot rw,relatime - vfat /dev/sda1 rw,lazytime,fmask=0022,dmask=0022,codepage=437,iocharset=iso8859-1,shortname=mixed,utf8,errors=remount-ro
408 35 0:352 / /mnt/overlay/overlay,dir\040with\040spaces\040and\040\134backslashes ro,relatime shared:27 - overlay none ro,lowerdir=lower\054dir,upperdir=upper\054dir,workdir=work\054dir
500 2 0:60 / /mnt/stack rw,relatime shared:300 - tmpfs tmpfs rw,size=1024k
502 501 7:1 / /mnt/stack rw,relatime - ext4 /dev/loop1 rw
501 500 7:0 / /mnt/stack rw,relatime - ext4 /dev/loop0 rw
600 2 0:61 / /mnt/auto rw,relatime shared:400 - autofs systemd-1 rw,fd=50,pgrp=1,timeout=0,minproto=5,maxproto=5,direct
601 600 0:62 / /mnt/auto rw,relatime shared:401 - tmpfs tmpfs rw
700 2 0:63 / /mnt/a\040b master:1 propagate_from:2 unbindable - nfs4 127.0.0.1:/srv/tend\040export rw,vers=4.2
701 2 0:64 / /mnt/nb sp rw,relatime - tmpfs tmp fs rw
not a mountinfo line
`

func TestParseMountinfo(t *testing.T) {
	got := parseMountinfo([]byte(mountinfoFixture))
	want := []mountInfo{
		{2, 1, "/", "/", "ext4", "/dev/sdb1"},
		{33, 29, "/", "/boot", "vfat", "/dev/sda1"},
		{408, 35, "/", `/mnt/overlay/overlay,dir with spaces and \backslashes`, "overlay", "none"},
		{500, 2, "/", "/mnt/stack", "tmpfs", "tmpfs"},
		{502, 501, "/", "/mnt/stack", "ext4", "/dev/loop1"},
		{501, 500, "/", "/mnt/stack", "ext4", "/dev/loop0"},
		{600, 2, "/", "/mnt/auto", "autofs", "systemd-1"},
		{601, 600, "/", "/mnt/auto", "tmpfs", "tmpfs"},
		{700, 2, "/", "/mnt/a b", "nfs4", "127.0.0.1:/srv/tend export"},
		{701, 2, "/", "/mnt/nb\u00a0sp", "tmpfs", "tmp\u00a0fs"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got\n%+v\nwant\n%+v", got, want)
	}
	for point, want := range map[string]string{
		"/mnt/stack": "/dev/loop1", // the top, though listed before the one under it
		"/mnt/auto":  "tmpfs",
		"/boot":      "/dev/sda1",
		"/mnt/a b":   "127.0.0.1:/srv/tend export",
		"/mnt/none":  "",
	} {
		top := topMount(got, point)
		if (top == nil) != (want == "") || top != nil && top.Source != want {
			t.Errorf("top at %s: %+v, want %q", point, top, want)
		}
	}
}

// fakeProbe is a host for mounts: stat answers from files, blkid from tags,
// backingFile from loops, realPath from links.
func fakeProbe(files map[string][3]uint64, tags, loops, links map[string]string) mountProbe {
	return mountProbe{
		stat: func(path string) (uint64, uint64, bool, error) {
			f, ok := files[path]
			if !ok {
				return 0, 0, false, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
			}
			return f[0], f[1], f[2] == 1, nil
		},
		blkid: func(tag string) (string, bool, error) {
			if tag == "UUID=broken" {
				return "", false, errors.New("blkid: exit status 4")
			}
			dev, ok := tags[tag]
			return dev, ok, nil
		},
		backingFile: func(dev string) string { return loops[dev] },
		realPath: func(path string) (string, error) {
			if r, ok := links[path]; ok {
				return r, nil
			}
			if _, ok := files[path]; ok {
				return path, nil
			}
			return "", fs.ErrNotExist
		},
	}
}

func TestMountMatches(t *testing.T) {
	p := fakeProbe(
		map[string][3]uint64{
			"/mnt/b":          {1, 10, 0},
			"/srv/a":          {1, 10, 0},
			"/srv/c":          {1, 11, 0},
			"/var/tmp/i.img":  {1, 20, 1},
			"/var/tmp/j.img":  {1, 21, 1},
			"/dev/loop0":      {5, 1, 0},
			"/dev/dm-0":       {5, 2, 0},
			"/dev/vdb1":       {5, 3, 0},
			"/images/x.img":   {1, 20, 1},
			"/mnt/file-mount": {1, 30, 1},
			"/srv/file":       {1, 30, 1},
			"//host/files":    {1, 40, 1}, // as a local path
		},
		map[string]string{"UUID=aa": "/dev/loop0", "LABEL=data": "/dev/dm-0", "PARTUUID=p1": "/dev/vdb1"},
		map[string]string{"/dev/loop0": "/var/tmp/i.img", "/dev/loop1": "/var/tmp/j.img (deleted)"},
		map[string]string{"/dev/mapper/vg-lv": "/dev/dm-0", "/images/x.img": "/var/tmp/i.img"},
	)
	cases := []struct {
		name string
		s    MountSpec
		top  mountInfo
		want bool
	}{
		{"automount before access", MountSpec{Path: "/mnt/auto", Source: "tmpfs", Options: []string{"x-systemd.automount"}}, mountInfo{FSType: "autofs", Source: "systemd-1"}, true},
		{"automount after access", MountSpec{Path: "/mnt/auto", Source: "tmpfs", Options: []string{"x-systemd.automount"}}, mountInfo{FSType: "tmpfs", Source: "tmpfs"}, true},
		{"autofs without automount", MountSpec{Path: "/mnt/auto", Source: "tmpfs", Options: []string{"defaults"}}, mountInfo{FSType: "autofs", Source: "systemd-1"}, false},
		{"bind", MountSpec{Path: "/mnt/b", Source: "/srv/a", Options: []string{"bind", "ro"}}, mountInfo{Source: "/dev/vda1"}, true},
		{"bind of another directory", MountSpec{Path: "/mnt/b", Source: "/srv/c", Options: []string{"rbind"}}, mountInfo{Source: "/dev/vda1"}, false},
		{"bind of a missing source", MountSpec{Path: "/mnt/b", Source: "/srv/gone", Options: []string{"bind"}}, mountInfo{Source: "/dev/vda1"}, false},
		{"file bind", MountSpec{Path: "/mnt/file-mount", Source: "/srv/file", Options: []string{"bind"}}, mountInfo{Source: "/dev/vda1"}, true},
		{"uuid", MountSpec{Source: "UUID=aa"}, mountInfo{Source: "/dev/loop0"}, true},
		{"uuid of another device", MountSpec{Source: "UUID=aa"}, mountInfo{Source: "/dev/loop1"}, false},
		{"uuid nobody has", MountSpec{Source: "UUID=bb"}, mountInfo{Source: "/dev/loop0"}, false},
		{"label through a link", MountSpec{Source: "LABEL=data"}, mountInfo{Source: "/dev/mapper/vg-lv"}, true},
		{"partuuid", MountSpec{Source: "PARTUUID=p1"}, mountInfo{Source: "/dev/vdb1"}, true},
		{"device link", MountSpec{Source: "/dev/mapper/vg-lv"}, mountInfo{Source: "/dev/dm-0"}, true},
		{"device", MountSpec{Source: "/dev/vdb1"}, mountInfo{Source: "/dev/vdb1"}, true},
		{"other device", MountSpec{Source: "/dev/vdb1"}, mountInfo{Source: "/dev/dm-0"}, false},
		{"missing device as written", MountSpec{Source: "/dev/vdz9"}, mountInfo{Source: "/dev/vdz9"}, true},
		{"image file", MountSpec{Source: "/var/tmp/i.img", Options: []string{"loop"}}, mountInfo{Source: "/dev/loop0"}, true},
		{"image file through a link", MountSpec{Source: "/images/x.img"}, mountInfo{Source: "/dev/loop0"}, true},
		{"deleted image file", MountSpec{Source: "/var/tmp/j.img"}, mountInfo{Source: "/dev/loop1"}, false},
		{"image file on another loop", MountSpec{Source: "/var/tmp/j.img"}, mountInfo{Source: "/dev/loop0"}, false},
		{"tmpfs", MountSpec{Source: "tmpfs"}, mountInfo{FSType: "tmpfs", Source: "tmpfs"}, true},
		{"tmpfs under another name", MountSpec{Source: "tmpfs"}, mountInfo{FSType: "tmpfs", Source: "shm"}, false},
		{"nfs shown as nfs4", MountSpec{Source: "127.0.0.1:/srv/tend-export", FSType: "nfs"}, mountInfo{FSType: "nfs4", Source: "127.0.0.1:/srv/tend-export"}, true},
		{"cifs", MountSpec{Source: "//host/share"}, mountInfo{Source: "//host/share"}, true},
		// NFSv4 lists the export path rebuilt from its directories, NFSv3
		// as written; CIFS drops a trailing slash.
		{"nfs with a trailing slash", MountSpec{Source: "127.0.0.1:/srv/tend-export/"}, mountInfo{FSType: "nfs4", Source: "127.0.0.1:/srv/tend-export"}, true},
		{"nfs with doubled slashes", MountSpec{Source: "nas://srv//tend-export"}, mountInfo{FSType: "nfs4", Source: "nas:/srv/tend-export"}, true},
		{"nfsv3 as written", MountSpec{Source: "nas:/srv/tend-export/"}, mountInfo{FSType: "nfs", Source: "nas:/srv/tend-export/"}, true},
		{"nfs root", MountSpec{Source: "nas:/"}, mountInfo{FSType: "nfs4", Source: "nas:/"}, true},
		{"nfs over ipv6", MountSpec{Source: "[fd00::1]:/srv/x/"}, mountInfo{FSType: "nfs4", Source: "[fd00::1]:/srv/x"}, true},
		{"nfs of a subdirectory", MountSpec{Source: "nas:/srv/tend-export/a"}, mountInfo{FSType: "nfs4", Source: "nas:/srv/tend-export"}, false},
		{"nfs of another host", MountSpec{Source: "nas2:/srv/tend-export"}, mountInfo{FSType: "nfs4", Source: "nas:/srv/tend-export"}, false},
		{"cifs with a trailing slash", MountSpec{Source: "//host/share/"}, mountInfo{FSType: "cifs", Source: "//host/share"}, true},
		{"cifs of another share", MountSpec{Source: "//host/share2"}, mountInfo{FSType: "cifs", Source: "//host/share"}, false},
		// A share is never looked up as a local path, here a file.
		{"cifs named as a local file", MountSpec{Source: "//host/files/"}, mountInfo{FSType: "cifs", Source: "//host/files"}, true},
	}
	for _, c := range cases {
		got, err := c.s.mounts(c.top, p)
		if err != nil || got != c.want {
			t.Errorf("%s: %v %v, want %v", c.name, got, err, c.want)
		}
	}
	if _, err := (&MountSpec{Source: "UUID=broken"}).mounts(mountInfo{Source: "/dev/loop0"}, p); err == nil {
		t.Errorf("a failing blkid is no error")
	}
	if _, err := (&MountSpec{Path: "/mnt/gone", Source: "/srv/a", Options: []string{"bind"}}).mounts(mountInfo{}, p); err == nil {
		t.Errorf("a missing mount point is no error")
	}
}

// TestMountsGone: what mounts no longer recognizes, as its source was deleted
// or detached, is still the resource's own; what is mounted in its place is
// not.
func TestMountsGone(t *testing.T) {
	p := fakeProbe(
		map[string][3]uint64{"/dev/vda1": {5, 1, 0}, "/dev/loop1": {5, 2, 0}, "/dev/loop2": {5, 3, 0}, "/tend-new/a": {1, 9, 0}},
		map[string]string{"UUID=aa": "/dev/vdc1"},
		map[string]string{"/dev/loop1": "/tend-x/j.img (deleted)", "/dev/loop2": "/tend-x/j.img"}, nil)
	bind := []string{"bind"}
	for _, c := range []struct {
		name string
		s    MountSpec
		top  mountInfo
		want bool
	}{
		{"bind of a deleted directory", MountSpec{Source: "/tend-x/a", Options: bind}, mountInfo{Root: "/tend-x/a//deleted", Source: "/dev/vda1"}, true},
		{"on a filesystem of its own", MountSpec{Source: "/tend-x/a", Options: bind}, mountInfo{Root: "/a//deleted", Source: "/dev/vdb1"}, true},
		{"made again since", MountSpec{Source: "/tend-new/a", Options: bind}, mountInfo{Root: "/tend-new/a//deleted", Source: "/dev/vda1"}, true},
		{"bind of another deleted directory", MountSpec{Source: "/tend-x/a", Options: bind}, mountInfo{Root: "/tend-x/b//deleted", Source: "/dev/vda1"}, false},
		{"bind of another directory", MountSpec{Source: "/tend-x/a", Options: bind}, mountInfo{Root: "/tend-x/b", Source: "/dev/vda1"}, false},
		{"deleted image file", MountSpec{Source: "/tend-x/j.img"}, mountInfo{Root: "/", Source: "/dev/loop1"}, true},
		{"another image file", MountSpec{Source: "/tend-x/i.img"}, mountInfo{Root: "/", Source: "/dev/loop1"}, false},
		{"image file", MountSpec{Source: "/tend-x/i.img"}, mountInfo{Root: "/", Source: "/dev/loop2"}, false},
		{"detached, by tag", MountSpec{Source: "UUID=bb"}, mountInfo{Root: "/", Source: "/dev/sda"}, true},
		{"detached, by link", MountSpec{Source: "/dev/disk/by-id/x"}, mountInfo{Root: "/", Source: "/dev/sda"}, true},
		{"the tag's device is there", MountSpec{Source: "UUID=aa"}, mountInfo{Root: "/", Source: "/dev/sda"}, false},
		{"another device is mounted", MountSpec{Source: "UUID=bb"}, mountInfo{Root: "/", Source: "/dev/vda1"}, false},
		{"a failing blkid", MountSpec{Source: "UUID=broken"}, mountInfo{Root: "/", Source: "/dev/sda"}, false},
		{"tmpfs", MountSpec{Source: "tmpfs"}, mountInfo{Root: "/", Source: "/dev/sda"}, false},
		{"tmpfs in place of a device", MountSpec{Source: "UUID=bb"}, mountInfo{Root: "/", Source: "tmpfs"}, false},
	} {
		if got := c.s.mountsGone(c.top, p); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// mountinfoAt points mountinfoPath at a file holding content for one test.
func mountinfoAt(t *testing.T, content string) {
	path := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	old := mountinfoPath
	mountinfoPath = path
	t.Cleanup(func() { mountinfoPath = old })
}

func TestMountRead(t *testing.T) {
	dir := t.TempDir()
	point := filepath.Join(dir, "mnt", "tend x")
	if err := os.MkdirAll(point, 0o755); err != nil {
		t.Fatal(err)
	}
	escaped := fstabEscape(point)
	fstab := filepath.Join(dir, "fstab")
	fstabAt(t, fstab)
	c := &resource.Ctx{Context: context.Background()}
	s := &MountSpec{Path: point, Source: "tmpfs", FSType: "tmpfs", Options: []string{"size=16m"}}
	read := func() (mountObserved, bool) {
		t.Helper()
		o, ok, err := (mountImpl{}).Read(c, s)
		if err != nil {
			t.Fatal(err)
		}
		return o, ok
	}

	// Nothing: absent, no fstab file at all.
	mountinfoAt(t, "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n")
	if o, ok := read(); ok || len(o.Fstab) != 0 || o.Fstab == nil || o.Mounted == nil || *o.Mounted != "" {
		t.Fatalf("nothing: %+v %v", o, ok)
	}
	// Another filesystem mounted, no entry: it exists, adopted.
	mountinfoAt(t, "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n30 2 0:40 / "+escaped+" rw - ext4 /dev/vdb1 rw\n")
	if o, ok := read(); !ok || len(o.Fstab) != 0 || *o.Mounted != "/dev/vdb1" {
		t.Fatalf("other mount: %+v %v", o, ok)
	}
	// The spec's source, under the entry tend writes: converged.
	if err := os.WriteFile(fstab, []byte("# x\ntmpfs\t"+escaped+" tmpfs size=16m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mountinfoAt(t, "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n30 2 0:40 / "+escaped+" rw - tmpfs tmpfs rw\n")
	o, ok := read()
	want, _ := mountImpl{}.Desired(c, s)
	if !ok || !reflect.DeepEqual(o, want) {
		t.Fatalf("converged: %+v %v, want %+v", o, ok, want)
	}
	// fstab_only reads the entry alone.
	only := *s
	only.FstabOnly = true
	if o, ok, err := (mountImpl{}).Read(c, &only); err != nil || !ok || o.Mounted != nil {
		t.Fatalf("fstab_only: %+v %v %v", o, ok, err)
	}
	// A symlink at the mount point is an error.
	link := filepath.Join(dir, "link")
	if err := os.Symlink(point, link); err != nil {
		t.Fatal(err)
	}
	ls := &MountSpec{Path: link, Source: "tmpfs", FSType: "tmpfs", Options: []string{"defaults"}}
	if _, _, err := (mountImpl{}).Read(c, ls); err == nil || err.Error() != link+" is a symlink: mount at the path it points to" {
		t.Fatalf("symlink: %v", err)
	}
	// A symlink above it is followed, as the kernel lists the mount point.
	via := &MountSpec{Path: filepath.Join(link, "sub"), Source: "tmpfs", FSType: "tmpfs", Options: []string{"defaults"}}
	mountinfoAt(t, "30 2 0:40 / "+fstabEscape(filepath.Join(point, "sub"))+" rw - tmpfs tmpfs rw\n")
	if o, _, err := (mountImpl{}).Read(c, via); err != nil || *o.Mounted != "tmpfs" {
		t.Fatalf("through a link: %+v %v", o, err)
	}
}

func TestMountManagedPaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mnt", "data")
	got, err := mountImpl{}.ManagedPaths(nil, &MountSpec{Path: path})
	if err != nil || !reflect.DeepEqual(got, []string{path}) {
		t.Fatalf("%q %v", got, err)
	}
	// Under a symlink, the path it leads to counts too: a purging directory
	// there must not RemoveAll into the mounted filesystem.
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	via := filepath.Join(dir, "link", "data")
	got, err = mountImpl{}.ManagedPaths(nil, &MountSpec{Path: via})
	if err != nil || !reflect.DeepEqual(got, []string{via, filepath.Join(real, "data")}) {
		t.Fatalf("through a link: %q %v", got, err)
	}
}

func TestMountPoint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a", "b", "c")
	created, err := makeMountPoint(path)
	if err != nil || created != filepath.Join(dir, "a") {
		t.Fatalf("created %q %v", created, err)
	}
	for _, p := range []string{filepath.Join(dir, "a"), filepath.Join(dir, "a", "b"), path} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("%s: %v %v", p, fi.Mode(), err)
		}
	}
	if again, err := makeMountPoint(path); err != nil || again != "" {
		t.Fatalf("again: %q %v", again, err)
	}

	// A file someone left in a parent keeps it, and what is above it.
	if err := os.WriteFile(filepath.Join(dir, "a", "keep"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeMountPoint(nil, path, created, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a", "b")); !os.IsNotExist(err) {
		t.Fatalf("b stayed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a")); err != nil {
		t.Fatalf("a went: %v", err)
	}
	// Run again, with nothing left to remove, it does nothing.
	os.Remove(filepath.Join(dir, "a", "keep"))
	if err := removeMountPoint(nil, path, created, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a")); !os.IsNotExist(err) {
		t.Fatalf("a stayed: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the directory above went: %v", err)
	}

	// A directory a resource in the config keeps stays; created "" or
	// outside path removes nothing.
	if _, err := makeMountPoint(path); err != nil {
		t.Fatal(err)
	}
	c := &resource.Ctx{Managed: map[string]bool{filepath.Join(dir, "a", "b"): true}}
	if err := removeMountPoint(c, path, created, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a", "b")); err != nil {
		t.Fatalf("a kept directory went: %v", err)
	}
	for _, other := range []string{"", filepath.Join(dir, "x")} {
		if err := removeMountPoint(nil, filepath.Join(dir, "a", "b"), other, false); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "a", "b")); err != nil {
			t.Fatalf("created %q removed: %v", other, err)
		}
	}
}

func TestMountFileBind(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	point := filepath.Join(dir, "mnt", "resolv.conf")
	s := &MountSpec{Path: point, Source: file, FSType: "none", Options: []string{"bind"}}
	mountinfoAt(t, "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n")
	_, _, err := mountNow(&resource.Ctx{Context: context.Background()}, s, true, nil)
	if err == nil || err.Error() != "mount point "+point+" does not exist: a file is bind-mounted only onto a file; create it first, with a file resource in depends_on" {
		t.Fatalf("missing file mount point: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(point)); !os.IsNotExist(err) {
		t.Fatalf("a directory was made: %v", err)
	}
	// A directory source, or an existing mount point, passes.
	for _, ok := range []*MountSpec{
		{Path: point, Source: dir, Options: []string{"rbind"}},
		{Path: file, Source: file, Options: []string{"bind"}},
		{Path: point, Source: filepath.Join(dir, "gone"), Options: []string{"bind"}},
		{Path: point, Source: file, Options: []string{"defaults"}},
	} {
		if err := ok.checkFileBind(); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
}

// fakeMount puts mount and umount first on PATH, without anything else:
// each logs its name and arguments to the returned file, a line per run,
// and fails while TEND_FAIL names it ("umount": busy) or, for a remount,
// "remount" (the kernel refuses). mount --target writes the file
// $TEND_AFTER_MOUNT, when set, over $TEND_MOUNTINFO, and umount
// $TEND_AFTER_UMOUNT. unshare, which mounts a share to see how the kernel
// lists it, lists $TEND_LISTED, and fails without it.
func fakeMount(t *testing.T) (log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "log")
	for name, fail := range map[string]string{
		"mount": `case " $TEND_FAIL $1 $2" in *" remount -o remount"*) echo "mount: cannot remount" >&2; exit 32;; esac
case " $TEND_FAIL mount $1" in *" mount mount --target"*) echo "mount: wrong fs type" >&2; exit 32;; esac
if [ "$1" = --target ] && [ -n "$TEND_AFTER_MOUNT" ]; then cat "$TEND_AFTER_MOUNT" > "$TEND_MOUNTINFO"; fi`,
		"umount": `case " $TEND_FAIL " in *" umount "*) echo "umount: $1: target is busy." >&2; exit 32;; esac
if [ -n "$TEND_AFTER_UMOUNT" ]; then cat "$TEND_AFTER_UMOUNT" > "$TEND_MOUNTINFO"; fi`,
		"unshare": `[ -n "$TEND_LISTED" ] || exit 32
for dir; do :; done
echo "90 2 0:90 / $dir rw - nfs4 $TEND_LISTED rw"`,
	} {
		args := " $*"
		if name == "unshare" {
			args = "" // they hold a directory with a random name
		}
		script := "#!/bin/sh\necho \"" + name + args + "\" >> " + log + "\n" + fail + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEND_FAIL", "")
	return log
}

// mountRan lists the commands fakeMount logged, and forgets them.
func mountRan(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(log)
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestDroppedOptions(t *testing.T) {
	for _, c := range []struct {
		old, options, want []string
	}{
		{[]string{"size=8m"}, []string{"defaults"}, []string{"size=8m"}},
		{[]string{"size=8m", "mode=1777"}, []string{"size=16m"}, []string{"mode=1777"}},
		{[]string{"data=journal", "noatime"}, []string{"noatime"}, []string{"data=journal"}},
		// A remount resets VFS flags; mount's own options never reach the
		// kernel.
		{[]string{"ro", "noexec", "nosuid", "nodev", "sync", "noatime", "lazytime", "bind"}, []string{"defaults"}, nil},
		{[]string{"defaults", "noauto", "nofail", "_netdev", "user", "users", "loop", "offset=4096", "comment=x", "x-systemd.automount", "X-mount.mkdir", "verity.roothash=ab"}, []string{"rw"}, nil},
		// Named again, as such or turned around, it is not dropped.
		{[]string{"nobarrier", "acl", "commit=5"}, []string{"barrier", "noacl", "commit=60"}, nil},
		{[]string{`context="system_u:object_r:tmp_t:s0"`}, []string{"defaults"}, []string{`context="system_u:object_r:tmp_t:s0"`}},
		{nil, []string{"size=8m"}, nil},
	} {
		if got := droppedOptions(c.old, c.options); !reflect.DeepEqual(got, c.want) {
			t.Errorf("droppedOptions(%q, %q) = %q, want %q", c.old, c.options, got, c.want)
		}
	}
}

// TestRemount: a remount changes only what it names, so an option of the
// filesystem the new entry drops takes a fresh mount, unless the
// filesystem is busy or would lose its files.
func TestRemount(t *testing.T) {
	log := fakeMount(t)
	const p = "/mnt/x"
	for _, c := range []struct {
		name, fstype string
		old, options []string
		fail         string
		cmds         []string
		again        bool
		logged, err  string
	}{
		{"named options", "ext4", []string{"defaults"}, []string{"noatime"}, "",
			[]string{"mount -o remount --target /mnt/x"}, false, "", ""},
		{"a VFS flag dropped", "ext4", []string{"noexec", "nodev"}, []string{"defaults"}, "",
			[]string{"mount -o remount,relatime --target /mnt/x"}, false, "", ""},
		{"a value changed", "tmpfs", []string{"size=8m"}, []string{"size=16m", "noexec"}, "",
			[]string{"mount -o remount,relatime --target /mnt/x"}, false, "", ""},
		{"a bind mount", "ext4", []string{"bind", "ro"}, []string{"bind"}, "",
			[]string{"mount -o remount,bind,relatime --target /mnt/x"}, false, "", ""},
		{"ext4 data= dropped", "ext4", []string{"data=journal"}, []string{"defaults"}, "",
			[]string{"umount /mnt/x", "mount --target /mnt/x"}, true, "", ""},
		{"busy", "ext4", []string{"data=journal"}, []string{"defaults"}, "umount",
			[]string{"umount /mnt/x", "mount -o remount,relatime --target /mnt/x"}, false,
			"dropping data=journal from /mnt/x applies at its next mount: a remount keeps it, and it cannot be unmounted now: umount: /mnt/x: target is busy.", ""},
		{"busy, a password dropped", "cifs", []string{"password=hunter2", "vers=3.0"}, []string{"credentials=/etc/c"}, "umount",
			[]string{"umount /mnt/x", "mount -o remount,relatime --target /mnt/x"}, false,
			"dropping password=sha256:" + sha256Hex([]byte("hunter2")) + ",vers=3.0 from /mnt/x applies at its next mount: a remount keeps it, and it cannot be unmounted now: umount: /mnt/x: target is busy.", ""},
		{"tmpfs", "tmpfs", []string{"size=8m", "mode=1777"}, []string{"noexec"}, "",
			[]string{"mount -o remount,relatime --target /mnt/x"}, false,
			"dropping size=8m,mode=1777 from /mnt/x applies at its next mount: a remount keeps it, and unmounting tmpfs would delete its files", ""},
		{"the kernel refuses", "ext4", []string{"defaults"}, []string{"data=journal"}, "remount",
			[]string{"mount -o remount,relatime --target /mnt/x", "umount /mnt/x", "mount --target /mnt/x"}, true, "", ""},
		// A tmpfs is never mounted afresh: it would lose its files.
		{"the kernel refuses tmpfs", "tmpfs", []string{"size=32m"}, []string{"size=8m"}, "remount",
			[]string{"mount -o remount,relatime --target /mnt/x"}, false, "",
			"the kernel refuses to remount tmpfs at /mnt/x with size=8m: mount: cannot remount; tend does not unmount it, which would delete its files: unmount it yourself, and the next apply mounts it with these options"},
		{"the kernel refuses tmpfs, an option dropped", "tmpfs", []string{"size=32m", "mode=1777"}, []string{"size=8m"}, "remount",
			[]string{"mount -o remount,relatime --target /mnt/x"}, false, "",
			"the kernel refuses to remount tmpfs at /mnt/x with size=8m: mount: cannot remount; tend does not unmount it, which would delete its files: unmount it yourself, and the next apply mounts it with these options"},
	} {
		t.Setenv("TEND_FAIL", c.fail)
		var logged []string
		ctx := &resource.Ctx{Context: context.Background(), Log: func(m string) { logged = append(logged, m) }}
		again, err := remount(ctx, p, &mountInfo{Point: p, FSType: c.fstype}, c.old, c.options)
		if fmt.Sprint(err) != fmt.Sprint(errorOrNil(c.err)) || again != c.again {
			t.Errorf("%s: unmounted %v, %v, want %v, %q", c.name, again, err, c.again, c.err)
		}
		if got := mountRan(t, log); !reflect.DeepEqual(got, c.cmds) {
			t.Errorf("%s: ran %q, want %q", c.name, got, c.cmds)
		}
		if got := strings.Join(logged, "\n"); got != c.logged {
			t.Errorf("%s: logged %q, want %q", c.name, got, c.logged)
		}
	}
}

// What a plan or a progress message says of a hidden /etc/fstab is digests,
// but for what the config says itself.
func TestFstabHidden(t *testing.T) {
	digest := func(s string) string { return "sha256:" + sha256Hex([]byte(s)) }
	hides := &resource.Ctx{Context: context.Background(), Secret: map[string]bool{fstabPath: true}}
	const theirs, source = "//nas/k /mnt/x cifs username=k 0 0", "//nas/k"
	m := &MountSpec{Path: "/mnt/x", Source: "tmpfs", FSType: "tmpfs", Options: []string{"noauto"}}
	const own = "tmpfs /mnt/x tmpfs noauto 0 0"
	str := func(s string) *string { return &s }
	for _, tc := range []struct {
		c       *resource.Ctx
		o, want mountObserved
	}{
		{hides, mountObserved{[]string{theirs, own}, str(source)}, mountObserved{[]string{digest(theirs), own}, str(digest(source))}},
		{hides, mountObserved{[]string{own}, str("tmpfs")}, mountObserved{[]string{own}, str("tmpfs")}},
		{hides, mountObserved{[]string{}, str("")}, mountObserved{[]string{}, str("")}},
		{hides, mountObserved{[]string{theirs}, nil}, mountObserved{[]string{digest(theirs)}, nil}},
		{&resource.Ctx{}, mountObserved{[]string{theirs}, str(source)}, mountObserved{[]string{theirs}, str(source)}},
	} {
		if got := (mountImpl{}).Conceal(tc.c, m, m, tc.o); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("mount %+v shown as %+v, want %+v", tc.o, got, tc.want)
		}
	}

	s := &SwapFileSpec{Path: "/s", Size: "1G"}
	o := swapObserved{Size: "1G", Fstab: []string{"/s none swap k 0 0", s.line()}}
	if got := (swapFileImpl{}).Conceal(hides, s, s, o); got.Size != "1G" || !slices.Equal(got.Fstab, []string{digest("/s none swap k 0 0"), s.line()}) {
		t.Errorf("swap_file shown as %+v", got)
	}
	if got := (swapFileImpl{}).Conceal(&resource.Ctx{}, s, s, o); !reflect.DeepEqual(got, o) {
		t.Errorf("swap_file, not hidden: %+v", got)
	}

	fakeMount(t)
	var logged string
	hides.Log = func(m string) { logged = m }
	if _, err := remount(hides, "/mnt/x", &mountInfo{Point: "/mnt/x", FSType: "tmpfs"}, []string{"size=8m"}, []string{"noexec"}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(logged, "dropping "+digest("size=8m")+" from /mnt/x ") {
		t.Errorf("logged %q", logged)
	}
}

// errorOrNil is an error with the text, nil for "".
func errorOrNil(text string) error {
	if text == "" {
		return nil
	}
	return errors.New(text)
}

// TestMountPointMarked: the directories tend makes for a mount point
// carry its mark, so removal finds them without data in state, as when an
// Update made them.
func TestMountPointMarked(t *testing.T) {
	dir := t.TempDir()
	needXattr(t, dir, "x")
	path := filepath.Join(dir, "a", "b")
	gone := func(p string) bool {
		_, err := os.Lstat(p)
		return os.IsNotExist(err)
	}
	if _, err := makeMountPoint(path); err != nil {
		t.Fatal(err)
	}
	// Rolling back a failed mount removes only what that call made.
	if err := removeMountPoint(nil, path, "", false); err != nil || gone(path) {
		t.Fatalf("unmarked removal: %v, removed %v", err, gone(path))
	}
	if err := removeMountPoint(nil, path, "", true); err != nil || !gone(filepath.Join(dir, "a")) || gone(dir) {
		t.Fatalf("marked removal: %v", err)
	}
	// A directory someone else made stops it.
	if err := os.Mkdir(filepath.Join(dir, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if created, err := makeMountPoint(path); err != nil || created != path {
		t.Fatalf("created %q %v", created, err)
	}
	if err := removeMountPoint(nil, path, "", true); err != nil || !gone(path) || gone(filepath.Join(dir, "a")) {
		t.Fatalf("theirs: %v", err)
	}
	// What a removal run before removed is passed.
	deep := filepath.Join(dir, "c", "d")
	if _, err := makeMountPoint(deep); err != nil {
		t.Fatal(err)
	}
	os.Remove(deep)
	if err := removeMountPoint(nil, deep, "", true); err != nil || !gone(filepath.Join(dir, "c")) {
		t.Fatalf("run again: %v", err)
	}
}

// TestMountKeepUnlisted: another filesystem mounted at the path, which
// /etc/fstab does not list, is never unmounted: a failed mount could not put
// it back.
func TestMountKeepUnlisted(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	s := &MountSpec{Path: "/mnt/h", Source: "tmpfs", FSType: "tmpfs", Options: []string{"size=8m"}}
	loop, tmpfs, none := "/dev/loop0", "tmpfs", ""
	const refused = "/mnt/h has /dev/loop0 mounted, which /etc/fstab does not list: tend could not mount it again if mounting tmpfs failed; unmount it first, or list it in /etc/fstab"
	if _, err := (mountImpl{}).Create(c, s, &mountObserved{Fstab: []string{}, Mounted: &loop}); err == nil || err.Error() != refused {
		t.Fatalf("create: %v", err)
	}
	only := *s
	only.FstabOnly = true
	for _, k := range []struct {
		name    string
		s       *MountSpec
		cur     *mountObserved
		refused bool
	}{
		{"nothing there", s, nil, false},
		{"not mounted", s, &mountObserved{Mounted: &none}, false},
		{"the source", s, &mountObserved{Mounted: &tmpfs}, false},
		{"another, listed", s, &mountObserved{Fstab: []string{"x"}, Mounted: &loop}, false},
		{"another", s, &mountObserved{Mounted: &loop}, true},
		{"fstab_only", &only, &mountObserved{}, false},
	} {
		if err := k.s.keepUnlisted(k.cur); (err != nil) != k.refused {
			t.Errorf("%s: %v", k.name, err)
		}
	}
}

// TestMountDelete: removal unmounts the source and deletes its entries,
// tend's or not, from the spec alone.
func TestMountDelete(t *testing.T) {
	bootedAt(t, filepath.Join(t.TempDir(), "none"))
	log := fakeMount(t)
	dir := t.TempDir()
	fstab := filepath.Join(dir, "fstab")
	fstabAt(t, fstab)
	c := &resource.Ctx{Context: context.Background()}
	point := filepath.Join(dir, "m")
	const root = "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n"
	entries := "tmpfs " + point + " tmpfs size=8m 0 0\ntmpfs " + point + "/ tmpfs defaults\n"
	for _, k := range []struct {
		name, mounted, fail string
		only                bool
		cmds                []string
		kept                bool // the entries and the mount point
	}{
		{"mounted", "tmpfs tmpfs", "", false, []string{"umount " + point}, false},
		{"unmounted already", "", "", false, nil, false},
		{"another source since", "ext4 /dev/vdb1", "", false, nil, false},
		{"fstab_only", "tmpfs tmpfs", "", true, nil, false},
		{"busy", "tmpfs tmpfs", "umount", false, []string{"umount " + point}, true},
	} {
		t.Setenv("TEND_FAIL", k.fail)
		if err := os.MkdirAll(point, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fstab, []byte("# fstab\n"+entries), 0o644); err != nil {
			t.Fatal(err)
		}
		mounts := root
		if k.mounted != "" {
			mounts += "30 2 0:40 / " + point + " rw - " + k.mounted + " rw\n"
		}
		mountinfoAt(t, mounts)
		s := &MountSpec{Path: point, Source: "tmpfs", FSType: "tmpfs", Options: []string{"size=8m"}, FstabOnly: k.only}
		err := (mountImpl{}).Delete(c, s, mountData{CreatedDir: point})
		if (err != nil) != k.kept {
			t.Errorf("%s: %v", k.name, err)
		}
		if got := mountRan(t, log); !reflect.DeepEqual(got, k.cmds) {
			t.Errorf("%s: ran %q, want %q", k.name, got, k.cmds)
		}
		want := "# fstab\n"
		if k.kept {
			want += entries
		}
		if b, _ := os.ReadFile(fstab); string(b) != want {
			t.Errorf("%s: fstab %q, want %q", k.name, b, want)
		}
		if _, err := os.Stat(point); (err == nil) != (k.kept || k.only) {
			t.Errorf("%s: mount point: %v", k.name, err)
		}
	}
}

// TestUnmountServerDown: the unmount of a network share whose server does
// not answer, where umount's helper waits after the share is out of the
// mounts, is cut short; another filesystem's takes the time it needs.
func TestUnmountServerDown(t *testing.T) {
	old := serverTimeout
	serverTimeout = 300 * time.Millisecond
	t.Cleanup(func() { serverTimeout = old })
	dir := t.TempDir()
	// umount writes $TEND_AFTER_UMOUNT over mountinfo, as the kernel
	// detaches first, and waits for a child that takes $TEND_WAIT seconds
	// and holds the output.
	script := `#!/bin/sh
cat "$TEND_AFTER_UMOUNT" > "$TEND_MOUNTINFO"
sh -c 'trap "" TERM HUP; sleep $TEND_WAIT; true'
`
	if err := os.WriteFile(filepath.Join(dir, "umount"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const root = "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n"
	const share = "30 2 0:40 / /mnt/x rw - %s nas:/export rw\n"
	for _, k := range []struct {
		name, fstype, wait string
		detached           bool
		err, logged        string
	}{
		{"detached", "nfs4", "20", true, "",
			"/mnt/x is unmounted, but the server of nas:/export did not answer in 300ms: the kernel goes on releasing the share"},
		{"not detached", "nfs4", "20", false,
			"umount /mnt/x did not finish in 300ms: the server of nas:/export does not answer; bring it back, or detach the share with umount -l /mnt/x, and apply again", ""},
		{"a server that answers", "cifs", "0", true, "", ""},
		{"no network share", "ext4", "1", true, "", ""},
	} {
		mounts := root + fmt.Sprintf(share, k.fstype)
		after := filepath.Join(dir, "after")
		left := root
		if !k.detached {
			left = mounts
		}
		if err := os.WriteFile(after, []byte(left), 0o644); err != nil {
			t.Fatal(err)
		}
		mountinfoAt(t, mounts)
		t.Setenv("TEND_MOUNTINFO", mountinfoPath)
		t.Setenv("TEND_AFTER_UMOUNT", after)
		t.Setenv("TEND_WAIT", k.wait)
		var logged []string
		c := &resource.Ctx{Context: context.Background(), Log: func(m string) { logged = append(logged, m) }}
		start := time.Now()
		_, err := unmount(c, "/mnt/x", &mountInfo{ID: 30, Point: "/mnt/x", FSType: k.fstype, Source: "nas:/export"})
		if fmt.Sprint(err) != fmt.Sprint(errorOrNil(k.err)) {
			t.Errorf("%s: %v, want %q", k.name, err, k.err)
		}
		if got := strings.Join(logged, "\n"); got != k.logged {
			t.Errorf("%s: logged %q, want %q", k.name, got, k.logged)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("%s: took %s", k.name, took)
		}
	}
}

// TestMountTopReadsMountinfo: a mount listed at the path is read from
// mountinfo alone, never by a stat of the path, which waits for the
// server of a hard NFS mount that does not answer. A path the agent may
// not stat stands in for one.
func TestMountTopReadsMountinfo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may stat any path")
	}
	if runtime.GOOS == "darwin" {
		t.Skip("mount is Linux's; macOS does not even open a directory that the agent may not search")
	}
	dir := t.TempDir()
	fstabAt(t, filepath.Join(dir, "fstab"))
	locked := filepath.Join(dir, "locked")
	point := filepath.Join(locked, "nfs")
	if err := os.MkdirAll(point, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	c := &resource.Ctx{Context: context.Background()}
	s := &MountSpec{Path: point, Source: "127.0.0.1:/srv/tend-export", FSType: "nfs", Options: []string{"_netdev"}}
	mountinfoAt(t, "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n30 2 0:40 / "+fstabEscape(point)+" rw - nfs4 127.0.0.1:/srv/tend-export rw\n")
	if o, ok, err := (mountImpl{}).Read(c, s); err != nil || !ok || *o.Mounted != s.Source {
		t.Fatalf("listed: %+v %v %v", o, ok, err)
	}
	// Nothing listed: the path is looked at, for a symlink.
	mountinfoAt(t, "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n")
	if _, _, err := (mountImpl{}).Read(c, s); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("not listed: %v", err)
	}
}

// fakeSystemctl puts systemctl and systemd-escape on PATH: systemctl logs
// to log as fakeMount does, and its stop writes the file
// $TEND_AFTER_STOP over $TEND_MOUNTINFO, as stopping an automount
// unmounts what it mounted, and the verb $TEND_FAIL_SYSTEMCTL fails. Every
// unit is "tend-m.<suffix>".
func fakeSystemctl(t *testing.T, log string) {
	t.Helper()
	dir := t.TempDir()
	for name, script := range map[string]string{
		"systemctl": "echo \"systemctl $*\" >> " + log + "\n" + `if [ "$1" = stop ] && [ -n "$TEND_AFTER_STOP" ]; then cat "$TEND_AFTER_STOP" > "$TEND_MOUNTINFO"; fi
if [ "$1" = show ]; then echo "ActiveState=${TEND_UNIT_STATE:-inactive}"; fi
if [ "$1" = "$TEND_FAIL_SYSTEMCTL" ]; then echo "Job failed"; exit 1; fi`,
		"systemd-escape": `echo "tend-m.${2#--suffix=}"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestMountAutomountSwitchedOff: an entry that drops x-systemd.automount
// stops its automount first, while systemd still has the unit, which
// unmounts the autofs and what it mounted; the entry is then mounted. A
// remount would leave the autofs under it and the automount running. A
// tmpfs the automount mounted, which unmounting empties, is refused.
func TestMountAutomountSwitchedOff(t *testing.T) {
	dir := t.TempDir()
	bootedAt(t, dir)
	log := fakeMount(t)
	fakeSystemctl(t, log)
	fstab := filepath.Join(dir, "fstab")
	fstabAt(t, fstab)
	point := filepath.Join(dir, "m")
	if err := os.Mkdir(point, 0o755); err != nil {
		t.Fatal(err)
	}
	const root = "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n"
	autofs := "40 2 0:50 / " + point + " rw - autofs systemd-1 rw,fd=5,direct\n"
	afterStop := filepath.Join(dir, "after-stop")
	if err := os.WriteFile(afterStop, []byte(root), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &resource.Ctx{Context: context.Background()}
	for _, k := range []struct {
		name, was, source, fstype, onTop, fail string
		cmds                                   []string
		err                                    string
	}{
		{"idle", "tmpfs", "tmpfs", "tmpfs", "", "",
			[]string{"systemctl stop --job-mode=ignore-dependencies tend-m.automount", "systemctl daemon-reload", "mount --target " + point}, ""},
		// umount waits for the server, not systemd.
		{"an NFS share it mounted", "127.0.0.1:/srv/x", "127.0.0.1:/srv/x", "nfs", "41 40 0:51 / " + point + " rw - nfs4 127.0.0.1:/srv/x rw\n", "",
			[]string{"umount " + point, "systemctl stop --job-mode=ignore-dependencies tend-m.automount", "systemctl daemon-reload", "mount --target " + point}, ""},
		{"a busy NFS share", "127.0.0.1:/srv/x", "127.0.0.1:/srv/x", "nfs", "41 40 0:51 / " + point + " rw - nfs4 127.0.0.1:/srv/x rw\n", "umount",
			[]string{"umount " + point, "systemctl stop --job-mode=ignore-dependencies tend-m.automount", "systemctl daemon-reload", "mount --target " + point}, ""},
		{"an NFS share, and the source changes", "127.0.0.1:/srv/x", "127.0.0.2:/srv/x", "nfs", "41 40 0:51 / " + point + " rw - nfs4 127.0.0.1:/srv/x rw\n", "",
			[]string{"umount " + point, "systemctl stop --job-mode=ignore-dependencies tend-m.automount", "systemctl daemon-reload", "mount --target " + point}, ""},
		{"a tmpfs it mounted", "tmpfs", "tmpfs", "tmpfs", "41 40 0:51 / " + point + " rw - tmpfs tmpfs rw\n", "",
			nil, "x-systemd.automount dropped from " + point + ": stopping its automount unmounts the tmpfs it mounted, which deletes its files; stop tend-m.automount yourself, and the next apply mounts it"},
		// The new entry does not mount: the old one is back, its
		// automount started again.
		{"a failed mount", "tmpfs", "tmpfs", "tmpfs", "", "mount",
			[]string{"systemctl stop --job-mode=ignore-dependencies tend-m.automount", "systemctl daemon-reload", "mount --target " + point, "systemctl daemon-reload", "systemctl start tend-m.automount"},
			"mount: exit status 32\nmount: wrong fs type"},
	} {
		t.Setenv("TEND_FAIL", k.fail)
		old := k.was + " " + fstabEscape(point) + " " + k.fstype + " x-systemd.automount,size=8m 0 0\n"
		if err := os.WriteFile(fstab, []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
		mountinfoAt(t, root+autofs+k.onTop)
		t.Setenv("TEND_MOUNTINFO", mountinfoPath)
		t.Setenv("TEND_AFTER_STOP", afterStop)
		s := &MountSpec{Path: point, Source: k.source, FSType: k.fstype, Options: []string{"size=8m"}}
		cur, _, err := (mountImpl{}).Read(c, s)
		if err != nil {
			t.Fatal(err)
		}
		err = (mountImpl{}).Update(c, s, cur, mountData{})
		if fmt.Sprint(err) != fmt.Sprint(errorOrNil(k.err)) {
			t.Errorf("%s: %v, want %q", k.name, err, k.err)
		}
		if got := mountRan(t, log); !reflect.DeepEqual(got, k.cmds) {
			t.Errorf("%s: ran %q, want %q", k.name, got, k.cmds)
		}
		want := s.line() + "\n"
		if k.err != "" {
			want = old
		}
		if b, _ := os.ReadFile(fstab); string(b) != want {
			t.Errorf("%s: fstab %q, want %q", k.name, b, want)
		}
	}
}

// TestMountDeleteAutomount: removal stops the automount after umount took
// away the network share over it, also one listed under another source than
// the spec's.
func TestMountDeleteAutomount(t *testing.T) {
	dir := t.TempDir()
	bootedAt(t, dir)
	log := fakeMount(t)
	fakeSystemctl(t, log)
	fstabAt(t, filepath.Join(dir, "fstab"))
	point := filepath.Join(dir, "m")
	const root = "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n"
	autofs := "40 2 0:50 / " + point + " rw - autofs systemd-1 rw,fd=5,direct\n"
	idle := filepath.Join(dir, "idle")
	if err := os.WriteFile(idle, []byte(root+autofs), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &MountSpec{Path: point, Source: "nas:/export/media", FSType: "nfs", Options: []string{"x-systemd.automount"}}
	stop := "systemctl stop --job-mode=ignore-dependencies tend-m.automount"
	for _, k := range []struct {
		name, mounts string
		cmds         []string
	}{
		{"idle", autofs, []string{stop}},
		{"mounted", autofs + "41 40 0:51 / " + point + " rw - nfs4 nas:/export/media rw\n", []string{"umount " + point, stop}},
		{"listed under another source", autofs + "41 40 0:51 / " + point + " rw - nfs4 nas:/export/pool/media rw\n", []string{"umount " + point, stop}},
		{"another share, and no automount runs", "41 2 0:51 / " + point + " rw - nfs4 nas:/other rw\n", []string{stop}},
	} {
		mountinfoAt(t, root+k.mounts)
		t.Setenv("TEND_MOUNTINFO", mountinfoPath)
		t.Setenv("TEND_AFTER_UMOUNT", idle)
		if err := (mountImpl{}).Delete(&resource.Ctx{Context: context.Background()}, s, mountData{}); err != nil {
			t.Errorf("%s: %v", k.name, err)
		}
		if got := mountRan(t, log); !reflect.DeepEqual(got, k.cmds) {
			t.Errorf("%s: ran %q, want %q", k.name, got, k.cmds)
		}
	}
}

// TestMountAutomountSwitchedOn: an entry that gains x-systemd.automount
// while its source is mounted unmounts it and starts the automount, which
// systemd refuses over a mount. A busy one and a tmpfs stay mounted, and
// are remounted with the other new options.
func TestMountAutomountSwitchedOn(t *testing.T) {
	dir := t.TempDir()
	bootedAt(t, dir)
	log := fakeMount(t)
	fakeSystemctl(t, log)
	fstab := filepath.Join(dir, "fstab")
	fstabAt(t, fstab)
	point := filepath.Join(dir, "m")
	const root = "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n"
	autofs := "40 2 0:50 / " + point + " rw - autofs systemd-1 rw,fd=5,direct\n"
	unmount, reload := "umount "+point, "systemctl daemon-reload"
	start, remount := "systemctl start tend-m.automount", "mount -o remount,relatime --target "+point
	for _, k := range []struct {
		name, source, fstype, kernel, under, fail string
		old                                       string
		cmds                                      []string
		logged                                    string
	}{
		{"mounted", "127.0.0.1:/srv/x", "nfs", "nfs4", "", "", "_netdev",
			[]string{reload, unmount, start}, ""},
		{"busy", "127.0.0.1:/srv/x", "nfs", "nfs4", "", "umount", "_netdev",
			[]string{reload, unmount, remount},
			"the automount of " + point + " starts at the next boot: it cannot be unmounted now: umount: " + point + ": target is busy."},
		{"a tmpfs", "tmpfs", "tmpfs", "tmpfs", "", "", "_netdev",
			[]string{reload, remount},
			"the automount of " + point + " starts at the next boot: unmounting tmpfs would delete its files"},
		{"its automount runs", "127.0.0.1:/srv/x", "nfs", "nfs4", autofs, "", "x-systemd.automount",
			[]string{reload, remount}, ""},
	} {
		t.Setenv("TEND_FAIL", k.fail)
		if err := os.WriteFile(fstab, []byte(k.source+" "+point+" "+k.fstype+" "+k.old+" 0 0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mountinfoAt(t, root+k.under+"41 40 0:51 / "+point+" rw - "+k.kernel+" "+k.source+" rw\n")
		var logged []string
		c := &resource.Ctx{Context: context.Background(), Log: func(m string) { logged = append(logged, m) }}
		s := &MountSpec{Path: point, Source: k.source, FSType: k.fstype, Options: []string{"_netdev", "x-systemd.automount"}}
		cur, _, err := (mountImpl{}).Read(c, s)
		if err != nil {
			t.Fatal(err)
		}
		if err := (mountImpl{}).Update(c, s, cur, mountData{}); err != nil {
			t.Errorf("%s: %v", k.name, err)
		}
		if got := mountRan(t, log); !reflect.DeepEqual(got, k.cmds) {
			t.Errorf("%s: ran %q, want %q", k.name, got, k.cmds)
		}
		if got := strings.Join(logged, "\n"); got != k.logged {
			t.Errorf("%s: logged %q, want %q", k.name, got, k.logged)
		}
		if b, _ := os.ReadFile(fstab); string(b) != s.line()+"\n" {
			t.Errorf("%s: fstab %q", k.name, b)
		}
	}
}

// TestMountIdleTimeout: a new idle timeout restarts an automount that has
// nothing mounted, and waits, as logged, for one in use. When the restart
// fails, the entry is put back and the automount started again.
func TestMountIdleTimeout(t *testing.T) {
	dir := t.TempDir()
	bootedAt(t, dir)
	log := fakeMount(t)
	fakeSystemctl(t, log)
	fstab := filepath.Join(dir, "fstab")
	fstabAt(t, fstab)
	point := filepath.Join(dir, "m")
	idle := "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n40 2 0:50 / " + point + " rw - autofs systemd-1 rw,fd=5,timeout=600,direct\n"
	used := idle + "41 40 0:51 / " + point + " rw - nfs4 127.0.0.1:/srv/x rw\n"
	const reload, reset, start = "systemctl daemon-reload", "systemctl reset-failed tend-m.automount", "systemctl start tend-m.automount"
	const show, restart = "systemctl show -p ActiveState tend-m.mount", "systemctl restart --job-mode=ignore-dependencies tend-m.automount"
	remount := "mount -o remount,relatime --target " + point
	waits := "the new x-systemd.idle-timeout of " + point + " applies when its automount next starts, at the next boot at the latest: 127.0.0.1:/srv/x is in use now"
	for _, k := range []struct {
		name, mounts, fail, old, options string
		cmds                             []string
		logged, err                      string
	}{
		{"idle", idle, "", "x-systemd.idle-timeout=600", "x-systemd.idle-timeout=300", []string{reload, reset, show, restart}, "", ""},
		{"added", idle, "", "_netdev", "x-systemd.idle-timeout=300", []string{reload, reset, show, restart}, "", ""},
		{"dropped", idle, "", "x-systemd.idle-timeout=600", "_netdev", []string{reload, reset, show, restart}, "", ""},
		{"the same", idle, "", "x-systemd.idle-timeout=600", "x-systemd.idle-timeout=600,_netdev", []string{reload}, "", ""},
		{"used", used, "", "x-systemd.idle-timeout=600", "x-systemd.idle-timeout=300", []string{reload, remount}, waits, ""},
		{"being mounted", idle, "activating", "x-systemd.idle-timeout=600", "x-systemd.idle-timeout=300", []string{reload, reset, show}, waits, ""},
		{"used, the same", used, "", "x-systemd.idle-timeout=600", "x-systemd.idle-timeout=600,_netdev", []string{reload, remount}, "", ""},
		{"fails", idle, "restart", "x-systemd.idle-timeout=600", "x-systemd.idle-timeout=300", []string{reload, reset, show, restart, reload, start}, "", "Job failed"},
	} {
		t.Setenv("TEND_FAIL_SYSTEMCTL", k.fail)
		t.Setenv("TEND_UNIT_STATE", "")
		if k.fail == "activating" {
			t.Setenv("TEND_UNIT_STATE", k.fail)
		}
		line := func(options string) string {
			return "127.0.0.1:/srv/x " + point + " nfs x-systemd.automount," + options + " 0 0\n"
		}
		if err := os.WriteFile(fstab, []byte(line(k.old)), 0o644); err != nil {
			t.Fatal(err)
		}
		mountinfoAt(t, k.mounts)
		var logged []string
		c := &resource.Ctx{Context: context.Background(), Log: func(m string) { logged = append(logged, m) }}
		s := &MountSpec{Path: point, Source: "127.0.0.1:/srv/x", FSType: "nfs", Options: strings.Split("x-systemd.automount,"+k.options, ",")}
		cur, _, err := (mountImpl{}).Read(c, s)
		if err != nil {
			t.Fatal(err)
		}
		left := line(k.options)
		if k.err != "" {
			left = line(k.old)
		}
		if err := (mountImpl{}).Update(c, s, cur, mountData{}); (err == nil) != (k.err == "") || err != nil && !strings.Contains(err.Error(), k.err) {
			t.Errorf("%s: err = %v, want %q", k.name, err, k.err)
		}
		if got := mountRan(t, log); !reflect.DeepEqual(got, k.cmds) {
			t.Errorf("%s: ran %q, want %q", k.name, got, k.cmds)
		}
		if got := strings.Join(logged, "\n"); got != k.logged {
			t.Errorf("%s: logged %q, want %q", k.name, got, k.logged)
		}
		if b, _ := os.ReadFile(fstab); string(b) != left {
			t.Errorf("%s: fstab %q, want %q", k.name, b, left)
		}
	}
}

// TestMountListedElsewhere: a network share that the kernel lists under
// another source than the entry's, as NFSv4 does for a symlink in the
// export, fails the apply, which leaves the host as it was and says what to
// write. Another share over the entry's automount is unmounted.
func TestMountListedElsewhere(t *testing.T) {
	dir := t.TempDir()
	bootedAt(t, dir)
	log := fakeMount(t)
	fakeSystemctl(t, log)
	fstab := filepath.Join(dir, "fstab")
	fstabAt(t, fstab)
	point := filepath.Join(dir, "m")
	const root = "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n"
	autofs := "40 2 0:50 / " + point + " rw - autofs systemd-1 rw,fd=5,direct\n"
	share := "41 40 0:51 / " + point + " rw - nfs4 nas:/export/pool/media rw\n"
	for name, content := range map[string]string{"unmounted": root, "mounted": root + share, "idle": root + autofs} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mount, unmount, reload := "mount --target "+point, "umount "+point, "systemctl daemon-reload"
	old := "nas:/export/pool/media " + point + " nfs _netdev 0 0\n"
	auto := "nas:/export/media " + point + " nfs x-systemd.automount 0 0\n"
	for _, k := range []struct {
		name, source, options string
		fstab, mounted        string
		listed                string // how the kernel lists the entry's share
		cmds                  []string
		fails                 bool
	}{
		{"new", "nas:/export/media", "_netdev", "", "", "", []string{reload, mount, unmount, reload}, true},
		{"the source changed", "nas:/export/media", "_netdev", old, share, "",
			[]string{reload, unmount, mount, unmount, reload, mount}, true},
		{"what the automount of the entry mounted", "nas:/export/media", "x-systemd.automount",
			auto, autofs + share, "nas:/export/pool/media", []string{"unshare", reload}, true},
		// The automount of an earlier entry, or a person, mounted it.
		{"another share over the automount", "nas:/export/media", "x-systemd.automount",
			auto, autofs + share, "nas:/export/media", []string{"unshare", unmount}, false},
		{"another share, and the server is gone", "nas:/export/media", "x-systemd.automount",
			auto, autofs + share, "", []string{"unshare", unmount}, false},
		{"as listed", "nas:/export/pool/media", "_netdev", "", "", "", []string{reload, mount}, false},
	} {
		if err := os.WriteFile(fstab, []byte(k.fstab), 0o644); err != nil {
			t.Fatal(err)
		}
		os.Remove(point)
		if k.fstab != "" {
			if err := os.Mkdir(point, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		mountinfoAt(t, root+k.mounted)
		t.Setenv("TEND_MOUNTINFO", mountinfoPath)
		t.Setenv("TEND_AFTER_MOUNT", filepath.Join(dir, "mounted"))
		after := "unmounted"
		if k.fstab == auto {
			after = "idle"
		}
		t.Setenv("TEND_AFTER_UMOUNT", filepath.Join(dir, after))
		t.Setenv("TEND_LISTED", k.listed)
		c := &resource.Ctx{Context: context.Background()}
		s := &MountSpec{Path: point, Source: k.source, FSType: "nfs", Options: []string{k.options}}
		cur, exists, err := (mountImpl{}).Read(c, s)
		if err != nil {
			t.Fatal(err)
		}
		if exists {
			err = (mountImpl{}).Update(c, s, cur, mountData{})
		} else {
			_, err = (mountImpl{}).Create(c, s, nil)
		}
		want := ""
		if k.fails {
			want = "the kernel lists nas:/export/media, mounted at " + point + `, as nas:/export/pool/media: write source = "nas:/export/pool/media"`
		}
		if fmt.Sprint(err) != fmt.Sprint(errorOrNil(want)) {
			t.Errorf("%s: %v, want %q", k.name, err, want)
		}
		if got := mountRan(t, log); !reflect.DeepEqual(got, k.cmds) {
			t.Errorf("%s: ran %q, want %q", k.name, got, k.cmds)
		}
		if !k.fails {
			continue
		}
		if b, _ := os.ReadFile(fstab); string(b) != k.fstab {
			t.Errorf("%s: fstab %q, want %q", k.name, b, k.fstab)
		}
		if _, err := os.Stat(point); (err == nil) != (k.fstab != "") {
			t.Errorf("%s: mount point: %v", k.name, err)
		}
	}
}

// TestMountUpdateKeepsIgnored: where current shows the desired value of an
// attribute changed by hand, which the lifecycle ignores, an update
// converges the other one alone.
func TestMountUpdateKeepsIgnored(t *testing.T) {
	dir := t.TempDir()
	bootedAt(t, dir)
	log := fakeMount(t)
	fakeSystemctl(t, log)
	fstab := filepath.Join(dir, "fstab")
	fstabAt(t, fstab)
	point := filepath.Join(dir, "m")
	if err := os.Mkdir(point, 0o755); err != nil {
		t.Fatal(err)
	}
	const root = "2 1 0:26 / / rw - ext4 /dev/vda1 rw\n"
	const source = "nas:/x"
	at := func(what string) string { return "41 2 0:51 / " + point + " rw - " + what + " rw\n" }
	autofs := at("autofs systemd-1")
	entry := func(source, options string) string {
		return source + " " + point + " nfs " + options + " 0 0\n"
	}
	const reload = "systemctl daemon-reload"
	mount, umount := "mount --target "+point, "umount "+point
	direct := "mount -t nfs -o ro,x-systemd.automount --source " + source + " --target " + point
	for _, k := range []struct {
		name, options string
		fstab, mounts string // as they are
		ignored       string
		cmds          []string
		after         string // fstab
	}{
		{"fstab: other options", "ro", entry(source, "ro,noatime"), "", "fstab", []string{mount}, entry(source, "ro,noatime")},
		{"fstab: another mounted", "ro", entry(source, "ro,noatime"), at("tmpfs tmpfs"), "fstab", []string{umount, mount}, entry(source, "ro,noatime")},
		{"fstab: automount added", "ro", entry(source, "ro,x-systemd.automount"), "", "fstab", []string{mount}, entry(source, "ro,x-systemd.automount")},
		{"fstab: automount dropped", "ro,x-systemd.automount", entry(source, "ro"), "", "fstab", []string{mount}, entry(source, "ro")},
		{"fstab: automount, other options", "ro,x-systemd.automount", entry(source, "noatime,x-systemd.automount"), "", "fstab", []string{"systemctl start tend-m.automount"}, entry(source, "noatime,x-systemd.automount")},
		{"fstab: another source", "ro,x-systemd.automount", entry("nas:/y", "ro"), "", "fstab", []string{direct}, entry("nas:/y", "ro")},
		{"fstab: only blanks", "ro", strings.ReplaceAll(entry(source, "ro"), " ", "\t"), "", "fstab", []string{mount}, strings.ReplaceAll(entry(source, "ro"), " ", "\t")},
		{"fstab: removed", "ro,x-systemd.automount", "", "", "fstab", []string{direct}, ""},
		{"mounted: unmounted", "ro", entry(source, "rw"), "", "mounted", []string{reload}, entry(source, "ro")},
		{"mounted: another", "ro", entry(source, "rw"), at("tmpfs tmpfs"), "mounted", []string{reload}, entry(source, "ro")},
		{"mounted: the source", "ro", entry(source, "rw"), at("nfs4 " + source), "mounted", []string{reload, "mount -o remount,relatime --target " + point}, entry(source, "ro")},
		{"mounted: unmounted, automount dropped", "ro", entry(source, "ro,x-systemd.automount"), "", "mounted", []string{reload}, entry(source, "ro")},
	} {
		if err := os.WriteFile(fstab, []byte(k.fstab), 0o644); err != nil {
			t.Fatal(err)
		}
		mountinfoAt(t, root+k.mounts)
		unmounted := filepath.Join(dir, "unmounted")
		if err := os.WriteFile(unmounted, []byte(root), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TEND_MOUNTINFO", mountinfoPath)
		t.Setenv("TEND_AFTER_UMOUNT", unmounted)
		t.Setenv("TEND_AFTER_STOP", unmounted)
		c := &resource.Ctx{Context: context.Background()}
		s := &MountSpec{Path: point, Source: source, FSType: "nfs", Options: strings.Split(k.options, ",")}
		cur, _, err := (mountImpl{}).Read(c, s)
		if err != nil {
			t.Fatal(err)
		}
		desired, _ := (mountImpl{}).Desired(c, s)
		if k.ignored == "fstab" {
			cur.Fstab = desired.Fstab
		} else {
			cur.Mounted = desired.Mounted
		}
		c.Ignored = map[string]any{k.ignored: nil}
		if err := (mountImpl{}).Update(c, s, cur, mountData{}); err != nil {
			t.Errorf("%s: %v", k.name, err)
		}
		if got := mountRan(t, log); !reflect.DeepEqual(got, k.cmds) {
			t.Errorf("%s: ran %q, want %q", k.name, got, k.cmds)
		}
		if b, _ := os.ReadFile(fstab); string(b) != k.after {
			t.Errorf("%s: fstab %q, want %q", k.name, b, k.after)
		}
	}
	// An idle automount is what the entry mounted, not a change by hand.
	if err := os.WriteFile(fstab, []byte(entry(source, "ro,x-systemd.automount")), 0o644); err != nil {
		t.Fatal(err)
	}
	mountinfoAt(t, root+autofs)
	t.Setenv("TEND_MOUNTINFO", mountinfoPath)
	c := &resource.Ctx{Context: context.Background()}
	s := &MountSpec{Path: point, Source: source, FSType: "nfs", Options: []string{"ro"}}
	if err := (mountImpl{}).Update(c, s, mountObserved{Fstab: []string{"old"}, Mounted: &s.Source}, mountData{}); err != nil {
		t.Fatal(err)
	}
	if got, want := mountRan(t, log), []string{"systemctl stop --job-mode=ignore-dependencies tend-m.automount", reload, mount}; !reflect.DeepEqual(got, want) {
		t.Errorf("idle automount: ran %q, want %q", got, want)
	}
	// Another filesystem that no entry lists is kept, ignored or not.
	if err := os.WriteFile(fstab, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	mountinfoAt(t, root+at("tmpfs tmpfs"))
	other := "tmpfs"
	if err := (mountImpl{}).Update(c, s, mountObserved{Fstab: []string{s.line()}, Mounted: &other}, mountData{}); err == nil || !strings.Contains(err.Error(), "which /etc/fstab does not list") {
		t.Errorf("unlisted: %v", err)
	}
}
