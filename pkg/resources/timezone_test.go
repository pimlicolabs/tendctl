package resources

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func TestCheckZoneName(t *testing.T) {
	for _, zone := range []string{
		"UTC",
		"Etc/UTC",
		"Europe/Amsterdam",
		"America/Argentina/Buenos_Aires",
		"America/Port-au-Prince",
		"Etc/GMT+5",
		"Etc/GMT-14",
		"EST5EDT",
		"US/Eastern",
		"GMT0",
		"W-SU",
	} {
		s := TimezoneSpec{Zone: zone}
		if err := s.Normalize(); err != nil || s.Zone != zone {
			t.Errorf("%q: %v, zone %q", zone, err, s.Zone)
		}
	}

	notZone := `must be an IANA zone name, such as "Europe/Amsterdam": parts separated by "/", each starting with a capital letter, of letters, digits, "_", "-" and "+"`
	for _, tc := range []struct{ zone, want string }{
		{"", `zone "" ` + notZone},
		{"/Europe/Paris", `zone "/Europe/Paris" ` + notZone},
		{"Europe/Paris/", notZone},
		{"Europe//Paris", notZone},
		{"../etc/passwd", notZone},
		{"Europe/../UTC", notZone},
		{"Europe/./Paris", notZone},
		{"europe/paris", notZone},
		{"x; reboot", notZone},
		{"Europe/Paris; reboot", notZone},
		{"Europe/Paris\n", notZone},
		{"Europe/Paris ", notZone},
		{"Asia/Ürümqi", notZone},
		{"localtime", notZone},
		{"posixrules", notZone},
		{"posix/Europe/Paris", notZone},
		{"right/Europe/Paris", notZone},
		{"zone.tab", notZone},
		{"leapseconds", notZone},
		{"Factory", `zone "Factory" is tzdata's placeholder for a zone not yet chosen`},
	} {
		s := TimezoneSpec{Zone: tc.zone}
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: error %v, want %q", tc.zone, err, tc.want)
		}
	}
}

// tzAt points the type at a host under a temporary directory, without
// systemd: <dir>/etc holds localtime and timezone (neither made here), and
// <dir>/zoneinfo a few zones, laid out as Debian lays them out (aliases as
// symlinks), plus a hard link, as RHEL ships aliases, a file that is no
// zone and a directory.
func tzAt(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	oldLocaltime, oldTimezone, oldZoneinfo := etcLocaltime, etcTimezone, zoneinfoDir
	etcLocaltime, etcTimezone, zoneinfoDir = dir+"/etc/localtime", dir+"/etc/timezone", dir+"/zoneinfo"
	t.Cleanup(func() { etcLocaltime, etcTimezone, zoneinfoDir = oldLocaltime, oldTimezone, oldZoneinfo })
	bootedAt(t, dir+"/no-systemd")
	for _, d := range []string{"etc", "zoneinfo/Etc", "zoneinfo/Europe", "zoneinfo/America", "zoneinfo/Asia", "zoneinfo/US"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, zone := range []string{"Etc/UTC", "Europe/Amsterdam", "Europe/Belgrade", "America/New_York", "Asia/Tokyo"} {
		tzWrite(t, zoneinfoDir+"/"+zone, "TZif2 "+zone+"\n")
	}
	tzWrite(t, zoneinfoDir+"/Etc/Bad", "not a zone\n")
	for name, target := range map[string]string{
		"UTC":        "Etc/UTC",
		"US/Eastern": "../America/New_York",
		"Gone":       "Etc/Gone",
		"Outside":    dir + "/etc/outside",
	} {
		if err := os.Symlink(target, zoneinfoDir+"/"+name); err != nil {
			t.Fatal(err)
		}
	}
	tzWrite(t, dir+"/etc/outside", "TZif2 outside\n")
	if err := os.Link(zoneinfoDir+"/Etc/UTC", zoneinfoDir+"/Zulu"); err != nil {
		t.Fatal(err)
	}
	return dir
}

func tzWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func tzLink(t *testing.T, target string) {
	t.Helper()
	os.Remove(etcLocaltime)
	if err := os.Symlink(target, etcLocaltime); err != nil {
		t.Fatal(err)
	}
}

func tzReadlink(t *testing.T) string {
	t.Helper()
	got, err := os.Readlink(etcLocaltime)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func tzContent(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestResolveZone(t *testing.T) {
	tzAt(t)
	if err := os.MkdirAll(zoneinfoDir+"/Antarctica", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, want string }{
		{"Europe/Amsterdam", "Europe/Amsterdam"}, // a file
		{"UTC", "Etc/UTC"},                       // an alias
		{"US/Eastern", "America/New_York"},       // an alias, relative across directories
		{"Zulu", "Zulu"},                         // a hard link keeps its name
		{"Gone", "Gone"},                         // dangling
		{"Outside", "Outside"},                   // a link out of the tree
		{"Antarctica", "Antarctica"},             // a directory
		{"Europe/Paris", "Europe/Paris"},         // not installed
		{"", ""},                                 // not a name
		{"./UTC", "./UTC"},                       // not a name
		{"../zoneinfo/UTC", "../zoneinfo/UTC"},   // not a name
		{"Europe/Paris extra", "Europe/Paris extra"},
	} {
		if got := resolveZone(tc.name); got != tc.want {
			t.Errorf("resolveZone(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestLocaltimeZone(t *testing.T) {
	dir := tzAt(t)
	for _, tc := range []struct{ target, want string }{
		{zoneinfoDir + "/Europe/Amsterdam", "Europe/Amsterdam"},
		{"../zoneinfo/Europe/Amsterdam", "Europe/Amsterdam"}, // relative, as EL8 writes it
		{zoneinfoDir + "/UTC", "Etc/UTC"},                    // an alias
		{zoneinfoDir + "/Zulu", "Zulu"},                      // a hard link
		{zoneinfoDir + "/Europe/Paris", ""},                  // dangling
		{dir + "/etc/outside", ""},                           // outside
		{zoneinfoDir + "/Outside", ""},                       // through the tree to outside
		{zoneinfoDir + "/Europe", ""},                        // a directory
	} {
		tzLink(t, tc.target)
		o, ok, err := readTimezone()
		if err != nil || !ok || o.Zone != tc.want {
			t.Errorf("link to %s: %+v, %v, %v; want zone %q", tc.target, o, ok, err, tc.want)
		}
	}

	// A regular file: a copy of a zone is no zone.
	os.Remove(etcLocaltime)
	tzWrite(t, etcLocaltime, tzContent(t, zoneinfoDir+"/Europe/Amsterdam"))
	if o, ok, err := readTimezone(); err != nil || !ok || o.Zone != "" {
		t.Errorf("a regular file: %+v, %v, %v", o, ok, err)
	}

	// Nothing there: absent.
	os.Remove(etcLocaltime)
	if o, ok, err := readTimezone(); err != nil || ok {
		t.Errorf("nothing: %+v, %v, %v", o, ok, err)
	}
}

func TestEtcTimezoneLine(t *testing.T) {
	for _, tc := range []struct{ content, want string }{
		{"Europe/Amsterdam\n", "Europe/Amsterdam"},
		{"Europe/Amsterdam", "Europe/Amsterdam"},
		{"  Etc/UTC  \n\nx", "Etc/UTC"},
		{"Etc/UTC\r\n", "Etc/UTC"},
		{"Europe/Paris extra\n", "Europe/Paris extra"},
		{"", ""},
		{"\n", ""},
		{"\nEtc/UTC\n", ""},
	} {
		if got := etcTimezoneLine([]byte(tc.content)); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.content, got, tc.want)
		}
	}
}

func TestReadEtcTimezone(t *testing.T) {
	tzAt(t)
	tzLink(t, zoneinfoDir+"/Etc/UTC")
	for _, tc := range []struct {
		content string
		want    *string
	}{
		{"Europe/Amsterdam\n", ptr("Europe/Amsterdam")},
		{"UTC\n", ptr("Etc/UTC")}, // an alias
		{"Europe/Paris extra\n", ptr("Europe/Paris extra")},
		{"", ptr("")},
	} {
		tzWrite(t, etcTimezone, tc.content)
		o, _, err := readTimezone()
		if err != nil || !reflect.DeepEqual(o.EtcTimezone, tc.want) {
			t.Errorf("%q: %v, %v; want %q", tc.content, tzShow(o.EtcTimezone), err, *tc.want)
		}
	}
	os.Remove(etcTimezone)
	if o, _, err := readTimezone(); err != nil || o.EtcTimezone != nil {
		t.Errorf("no /etc/timezone: %v, %v", tzShow(o.EtcTimezone), err)
	}
	// A link, to a file naming a zone or dangling, is not observed.
	tzWrite(t, filepath.Dir(etcTimezone)+"/real", "Europe/Amsterdam\n")
	for _, target := range []string{"real", "nowhere"} {
		if err := os.Symlink(target, etcTimezone); err != nil {
			t.Fatal(err)
		}
		if o, _, err := readTimezone(); err != nil || o.EtcTimezone != nil {
			t.Errorf("a link to %s: %v, %v", target, tzShow(o.EtcTimezone), err)
		}
		os.Remove(etcTimezone)
	}
	if err := os.Mkdir(etcTimezone, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readTimezone(); err == nil {
		t.Error("a directory at /etc/timezone: no error")
	}
}

// tzShow prints an observed /etc/timezone.
func tzShow(p *string) string {
	if p == nil {
		return "nil"
	}
	return "&" + *p
}

func TestTimezoneIdentity(t *testing.T) {
	s := TimezoneSpec{Zone: "Europe/Amsterdam"}
	if got := Timezone.ID(&s); got != "timezone" {
		t.Errorf("ID = %q", got)
	}
	paths, err := Timezone.ManagedPaths(nil, &s)
	if err != nil || !slices.Equal(paths, []string{"/etc/localtime", "/etc/timezone"}) {
		t.Errorf("ManagedPaths = %q, %v", paths, err)
	}
	if Timezone.Triggerable() {
		t.Error("triggerable")
	}
}

func TestTimezoneDesired(t *testing.T) {
	tzAt(t)
	for _, tc := range []struct {
		zone, etc string
		want      timezoneObserved
	}{
		{"Europe/Amsterdam", "", timezoneObserved{Zone: "Europe/Amsterdam"}},
		{"UTC", "", timezoneObserved{Zone: "Etc/UTC"}},
		{"Europe/Paris", "", timezoneObserved{Zone: "Europe/Paris"}}, // not installed yet
		{"UTC", "x\n", timezoneObserved{Zone: "Etc/UTC", EtcTimezone: ptr("Etc/UTC")}},
		{"UTC", "-> x", timezoneObserved{Zone: "Etc/UTC"}}, // a link
	} {
		os.Remove(etcTimezone)
		if target, ok := strings.CutPrefix(tc.etc, "-> "); ok {
			tzWrite(t, filepath.Dir(etcTimezone)+"/"+target, "Europe/Amsterdam\n")
			if err := os.Symlink(target, etcTimezone); err != nil {
				t.Fatal(err)
			}
		} else if tc.etc != "" {
			tzWrite(t, etcTimezone, tc.etc)
		}
		got, err := timezoneImpl{}.Desired(nil, &TimezoneSpec{Zone: tc.zone})
		if err != nil || !sameTimezone(got, tc.want) {
			t.Errorf("%s: %+v (%s), %v; want %+v", tc.zone, got, tzShow(got.EtcTimezone), err, tc.want)
		}
	}
}

func TestCheckZoneFile(t *testing.T) {
	tzAt(t)
	for _, zone := range []string{"Etc/UTC", "Zulu"} {
		if err := checkZoneFile(zone); err != nil {
			t.Errorf("%s: %v", zone, err)
		}
	}
	for _, zone := range []string{"Europe/Paris", "Etc/Bad", "Europe", "UTC", "Etc/UTC/x"} {
		want := `zone "` + zone + `" is not installed: no zone file ` + zoneinfoDir + "/" + zone + `. Install tzdata; on Debian 13 and Ubuntu 24.04 and later, old names such as "US/Eastern" are in tzdata-legacy`
		if err := checkZoneFile(zone); err == nil || err.Error() != want {
			t.Errorf("%s: %v\nwant %s", zone, err, want)
		}
	}
}

// tzCreate creates the resource as the engine does: Read, then Create with
// what it found.
func tzCreate(t *testing.T, c *resource.Ctx, zone string) (timezoneData, error) {
	t.Helper()
	s := &TimezoneSpec{Zone: zone}
	o, ok, err := timezoneImpl{}.Read(c, s)
	if err != nil {
		t.Fatal(err)
	}
	var existing *timezoneObserved
	if ok {
		existing = &o
	}
	return timezoneImpl{}.Create(c, s, existing)
}

// tzStored is d as Delete gets it from state: through JSON, as the engine
// keeps it.
func tzStored(t *testing.T, d timezoneData) timezoneData {
	t.Helper()
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var out timezoneData
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// tzFile is an /etc/timezone found as a regular file with content.
func tzFile(content string) *etcTimezoneEntry {
	return &etcTimezoneEntry{Content: []byte(content)}
}

// tzConverged fails the test unless Read gives Desired.
func tzConverged(t *testing.T, c *resource.Ctx, zone string) {
	t.Helper()
	s := &TimezoneSpec{Zone: zone}
	o, ok, err := timezoneImpl{}.Read(c, s)
	if err != nil || !ok {
		t.Fatalf("read: %v, %v", ok, err)
	}
	want, err := timezoneImpl{}.Desired(c, s)
	if err != nil || !sameTimezone(o, want) {
		t.Fatalf("read %+v (%s), desired %+v (%s), %v", o, tzShow(o.EtcTimezone), want, tzShow(want.EtcTimezone), err)
	}
}

func tzCtx(dir string) *resource.Ctx {
	return &resource.Ctx{Context: context.Background(), BackupDir: dir + "/backups"}
}

func tzBackups(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir + "/backups")
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestTimezoneAdoptsALink(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)
	tzLink(t, "../zoneinfo/UTC")
	tzWrite(t, etcTimezone, "Etc/UTC\n")

	d, err := tzCreate(t, c, "Europe/Amsterdam")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d, timezoneData{Link: []byte("../zoneinfo/UTC"), EtcTimezone: tzFile("Etc/UTC\n")}) {
		t.Fatalf("data %+v", d)
	}
	if got := tzReadlink(t); got != zoneinfoDir+"/Europe/Amsterdam" {
		t.Fatalf("link %q", got)
	}
	if got := tzContent(t, etcTimezone); got != "Europe/Amsterdam\n" {
		t.Fatalf("/etc/timezone %q", got)
	}
	tzConverged(t, c, "Europe/Amsterdam")

	// An update, then the removal: both files as they were.
	s := &TimezoneSpec{Zone: "Asia/Tokyo"}
	cur, _, _ := timezoneImpl{}.Read(c, s)
	if err := (timezoneImpl{}).Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	tzConverged(t, c, "Asia/Tokyo")
	for range 2 { // a second Delete changes nothing
		if err := (timezoneImpl{}).Delete(c, s, state.Adopted, d); err != nil {
			t.Fatal(err)
		}
		if got := tzReadlink(t); got != "../zoneinfo/UTC" {
			t.Fatalf("link not restored: %q", got)
		}
		if got := tzContent(t, etcTimezone); got != "Etc/UTC\n" {
			t.Fatalf("/etc/timezone not restored: %q", got)
		}
	}
}

// An alias that resolves to the zone tend would write is the zone: nothing
// is written, yet removal still knows the link text to restore.
func TestTimezoneAdoptsTheSameZone(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)
	tzLink(t, zoneinfoDir+"/UTC")
	tzWrite(t, etcTimezone, "UTC\n")

	d, err := tzCreate(t, c, "Etc/UTC")
	if err != nil {
		t.Fatal(err)
	}
	if got := tzReadlink(t); got != zoneinfoDir+"/UTC" {
		t.Fatalf("link rewritten: %q", got)
	}
	if got := tzContent(t, etcTimezone); got != "UTC\n" {
		t.Fatalf("/etc/timezone rewritten: %q", got)
	}
	if string(d.Link) != zoneinfoDir+"/UTC" {
		t.Fatalf("link text not recorded: %+v", d)
	}
	tzConverged(t, c, "UTC")

	// Changed by hand after, removal puts the original back.
	tzLink(t, zoneinfoDir+"/Asia/Tokyo")
	if err := (timezoneImpl{}).Delete(c, &TimezoneSpec{Zone: "Etc/UTC"}, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	if got := tzReadlink(t); got != zoneinfoDir+"/UTC" {
		t.Fatalf("link not restored: %q", got)
	}
}

func TestTimezoneAdoptsACopiedFile(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)
	copied := tzContent(t, zoneinfoDir+"/Asia/Tokyo")
	tzWrite(t, etcLocaltime, copied)
	if err := os.Chmod(etcLocaltime, 0o600); err != nil {
		t.Fatal(err)
	}

	d, err := tzCreate(t, c, "Europe/Belgrade")
	if err != nil {
		t.Fatal(err)
	}
	if d.Link != nil || d.Backup == "" || d.EtcTimezone != nil {
		t.Fatalf("data %+v", d)
	}
	if got := tzReadlink(t); got != zoneinfoDir+"/Europe/Belgrade" {
		t.Fatalf("link %q", got)
	}
	if _, err := os.Lstat(etcTimezone); !os.IsNotExist(err) {
		t.Fatalf("/etc/timezone created: %v", err)
	}
	tzConverged(t, c, "Europe/Belgrade")

	for range 2 {
		if err := (timezoneImpl{}).Delete(c, &TimezoneSpec{Zone: "Europe/Belgrade"}, state.Adopted, d); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Lstat(etcLocaltime)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
			t.Fatalf("not restored: %v, %v", fi, err)
		}
		if got := tzContent(t, etcLocaltime); got != copied {
			t.Fatalf("content %q", got)
		}
		if got := tzBackups(t, dir); len(got) != 0 {
			t.Fatalf("backups left: %q", got)
		}
	}
}

func TestTimezoneCreatesAndRemoves(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)

	d, err := tzCreate(t, c, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d, timezoneData{}) {
		t.Fatalf("data %+v", d)
	}
	if got := tzReadlink(t); got != zoneinfoDir+"/Etc/UTC" {
		t.Fatalf("link %q: the alias's target is written", got)
	}
	tzConverged(t, c, "UTC")
	for range 2 {
		if err := (timezoneImpl{}).Delete(c, &TimezoneSpec{Zone: "UTC"}, state.Owned, d); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(etcLocaltime); !os.IsNotExist(err) {
			t.Fatalf("not removed: %v", err)
		}
	}
}

func TestTimezoneUpdate(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)
	s := &TimezoneSpec{Zone: "Europe/Amsterdam"}
	tzLink(t, zoneinfoDir+"/Europe/Amsterdam")
	tzWrite(t, etcTimezone, "Etc/UTC\n")
	fi, err := os.Lstat(etcLocaltime)
	if err != nil {
		t.Fatal(err)
	}

	// Only /etc/timezone differs: only it is written.
	cur, _, _ := timezoneImpl{}.Read(c, s)
	if err := (timezoneImpl{}).Update(c, s, cur, timezoneData{}); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Lstat(etcLocaltime); err != nil || !os.SameFile(fi, after) {
		t.Fatalf("link rewritten: %v", err)
	}
	if got := tzContent(t, etcTimezone); got != "Europe/Amsterdam\n" {
		t.Fatalf("/etc/timezone %q", got)
	}

	// A copied file and a broken link are relinked.
	for _, change := range []func(){
		func() { os.Remove(etcLocaltime); tzWrite(t, etcLocaltime, "TZif2 copy\n") },
		func() { tzLink(t, "/nowhere") },
	} {
		change()
		cur, _, _ := timezoneImpl{}.Read(c, s)
		if err := (timezoneImpl{}).Update(c, s, cur, timezoneData{}); err != nil {
			t.Fatal(err)
		}
		tzConverged(t, c, s.Zone)
	}
}

// A zone not installed fails before anything changes.
func TestTimezoneNotInstalledChangesNothing(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)
	tzWrite(t, etcLocaltime, "TZif2 copy\n")
	tzWrite(t, etcTimezone, "Etc/UTC\n")
	for _, zone := range []string{"Europe/Paris", "Etc/Bad"} {
		_, err := tzCreate(t, c, zone)
		if err == nil || !strings.Contains(err.Error(), "is not installed") {
			t.Fatalf("%s: %v", zone, err)
		}
		if got := tzContent(t, etcLocaltime); got != "TZif2 copy\n" {
			t.Fatalf("%s: /etc/localtime %q", zone, got)
		}
		if got := tzContent(t, etcTimezone); got != "Etc/UTC\n" {
			t.Fatalf("%s: /etc/timezone %q", zone, got)
		}
		if got := tzBackups(t, dir); len(got) != 0 {
			t.Fatalf("%s: backups %q", zone, got)
		}
	}
}

// A Create that fails after moving the copied file puts it back.
func TestTimezoneFailedCreateRestores(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	dir := tzAt(t)
	c := tzCtx(dir)
	// /etc/timezone in a directory tend cannot write to: its write fails
	// after the link is made.
	ro := dir + "/ro"
	if err := os.Mkdir(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	etcTimezone = ro + "/timezone"
	tzWrite(t, etcTimezone, "Etc/UTC\n")
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o755) })

	for _, tc := range []struct {
		name  string
		setup func()
		check func()
	}{
		{"a copied file", func() { tzWrite(t, etcLocaltime, "TZif2 copy\n") }, func() {
			if got := tzContent(t, etcLocaltime); got != "TZif2 copy\n" {
				t.Fatalf("/etc/localtime %q", got)
			}
		}},
		{"a link", func() { tzLink(t, "../zoneinfo/UTC") }, func() {
			if got := tzReadlink(t); got != "../zoneinfo/UTC" {
				t.Fatalf("link %q", got)
			}
		}},
		{"nothing", func() {}, func() {
			if _, err := os.Lstat(etcLocaltime); !os.IsNotExist(err) {
				t.Fatalf("/etc/localtime left: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Remove(etcLocaltime)
			tc.setup()
			if _, err := tzCreate(t, c, "Europe/Amsterdam"); err == nil {
				t.Fatal("no error")
			}
			tc.check()
			if got := tzContent(t, etcTimezone); got != "Etc/UTC\n" {
				t.Fatalf("/etc/timezone %q", got)
			}
			if got := tzBackups(t, dir); len(got) != 0 {
				t.Fatalf("backups left: %q", got)
			}
		})
	}
}

func TestTimezoneRefusesADirectory(t *testing.T) {
	dir := tzAt(t)
	if err := os.Mkdir(etcLocaltime, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := tzCreate(t, tzCtx(dir), "Europe/Amsterdam")
	if want := etcLocaltime + " is a directory; tend replaces only a link or a file"; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

// Delete writes /etc/timezone back where a person removed it, and never
// creates one that was absent.
func TestTimezoneDeleteEtcTimezone(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)
	tzLink(t, zoneinfoDir+"/Europe/Amsterdam")
	d := timezoneData{Link: []byte(zoneinfoDir + "/Etc/UTC"), EtcTimezone: tzFile("Etc/UTC\n")}
	if err := (timezoneImpl{}).Delete(c, nil, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	if got := tzContent(t, etcTimezone); got != "Etc/UTC\n" {
		t.Fatalf("/etc/timezone %q", got)
	}
	if fi, err := os.Stat(etcTimezone); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode: %v, %v", fi, err)
	}

	os.Remove(etcTimezone)
	d.EtcTimezone = nil
	if err := (timezoneImpl{}).Delete(c, nil, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(etcTimezone); !os.IsNotExist(err) {
		t.Fatalf("/etc/timezone created: %v", err)
	}
}

// timedated is stopped where it runs, after a change only.
func TestTimezoneStopsTimedated(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)
	bin := t.TempDir()
	onPath(t, bin)
	active := filepath.Join(bin, "active")
	args := fakeTool(t, bin, "systemctl", `case "$1" in is-active) test -e `+active+`;; esac
`)
	bootedAt(t, dir)
	tzLink(t, zoneinfoDir+"/Etc/UTC")
	runs := func() []string {
		t.Helper()
		b, err := os.ReadFile(args)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		os.Remove(args)
		return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	isActive := "is-active --quiet systemd-timedated.service"
	stop := "stop systemd-timedated.service"
	tzWrite(t, active, "")

	d, err := tzCreate(t, c, "UTC") // the zone it has
	if got := runs(); err != nil || got != nil {
		t.Fatalf("nothing written, yet: %v, %q", err, got)
	}
	s := &TimezoneSpec{Zone: "Asia/Tokyo"}
	cur, _, _ := timezoneImpl{}.Read(c, s)
	if err := (timezoneImpl{}).Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	if got := runs(); !slices.Equal(got, []string{isActive, stop}) {
		t.Fatalf("update: %q", got)
	}
	if err := (timezoneImpl{}).Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	if got := runs(); !slices.Equal(got, []string{isActive, stop}) {
		t.Fatalf("delete: %q", got)
	}
	if err := (timezoneImpl{}).Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	if got := runs(); got != nil {
		t.Fatalf("a delete that changes nothing: %q", got)
	}

	// Not running: nothing stopped.
	os.Remove(active)
	cur, _, _ = timezoneImpl{}.Read(c, s)
	if err := (timezoneImpl{}).Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	if got := runs(); !slices.Equal(got, []string{isActive}) {
		t.Fatalf("not running: %q", got)
	}
}

// /etc/timezone absent when Create ran, then made by a person or by
// tzdata's maintainer scripts: tend writes its zone into it, as into any
// /etc/timezone, so removal deletes it again rather than leave tend's zone
// beside the link it restores.
func TestTimezoneRemovesEtcTimezoneMadeSince(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)
	tzLink(t, zoneinfoDir+"/Etc/UTC")
	s := &TimezoneSpec{Zone: "Europe/Belgrade"}

	d, err := tzCreate(t, c, s.Zone)
	if err != nil {
		t.Fatal(err)
	}
	if d.EtcTimezone != nil {
		t.Fatalf("data %+v", d)
	}
	tzWrite(t, etcTimezone, "Etc/UTC\n")
	cur, _, _ := timezoneImpl{}.Read(c, s)
	if err := (timezoneImpl{}).Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	if got := tzContent(t, etcTimezone); got != "Europe/Belgrade\n" {
		t.Fatalf("/etc/timezone %q", got)
	}
	for range 2 { // a second Delete changes nothing
		if err := (timezoneImpl{}).Delete(c, s, state.Adopted, d); err != nil {
			t.Fatal(err)
		}
		if got := tzReadlink(t); got != zoneinfoDir+"/Etc/UTC" {
			t.Fatalf("link not restored: %q", got)
		}
		if _, err := os.Lstat(etcTimezone); !os.IsNotExist(err) {
			t.Fatalf("/etc/timezone left: %v", err)
		}
	}
}

// A dangling /etc/timezone link is no /etc/timezone, as for every program
// that reads it: neither observed nor written, also once its target
// appears, and put back as it was.
func TestTimezoneDanglingEtcTimezone(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)
	tzLink(t, zoneinfoDir+"/Etc/UTC")
	real := dir + "/real"
	if err := os.Symlink(real, etcTimezone); err != nil {
		t.Fatal(err)
	}
	linked := func() {
		t.Helper()
		if got, err := os.Readlink(etcTimezone); err != nil || got != real {
			t.Fatalf("/etc/timezone's link: %q, %v", got, err)
		}
	}
	s := &TimezoneSpec{Zone: "Europe/Belgrade"}
	o, ok, err := timezoneImpl{}.Read(c, s)
	if err != nil || !ok || o.EtcTimezone != nil {
		t.Fatalf("read %+v (%s), %v, %v", o, tzShow(o.EtcTimezone), ok, err)
	}
	want, err := timezoneImpl{}.Desired(c, s)
	if err != nil || want.EtcTimezone != nil {
		t.Fatalf("desired %+v (%s), %v", want, tzShow(want.EtcTimezone), err)
	}

	d, err := tzCreate(t, c, s.Zone)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d.EtcTimezone, &etcTimezoneEntry{Link: []byte(real)}) {
		t.Fatalf("data %+v", d.EtcTimezone)
	}
	tzConverged(t, c, s.Zone)
	linked()
	if _, err := os.Lstat(real); !os.IsNotExist(err) {
		t.Fatalf("the link's target made: %v", err)
	}

	// Its target made by hand: still a link, neither observed nor written.
	tzWrite(t, real, "Etc/UTC\n")
	tzConverged(t, c, s.Zone)
	s = &TimezoneSpec{Zone: "Asia/Tokyo"}
	cur, _, _ := timezoneImpl{}.Read(c, s)
	if err := (timezoneImpl{}).Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	tzConverged(t, c, s.Zone)
	for range 2 {
		if err := (timezoneImpl{}).Delete(c, s, state.Adopted, tzStored(t, d)); err != nil {
			t.Fatal(err)
		}
		if got := tzReadlink(t); got != zoneinfoDir+"/Etc/UTC" {
			t.Fatalf("link not restored: %q", got)
		}
		linked()
		if got := tzContent(t, real); got != "Etc/UTC\n" {
			t.Fatalf("the link's target %q", got)
		}
	}

	// Replaced by a file since, which tend writes: the link goes back.
	os.Remove(etcTimezone)
	tzWrite(t, etcTimezone, "Etc/UTC\n")
	cur, _, _ = timezoneImpl{}.Read(c, s)
	if err := (timezoneImpl{}).Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	if got := tzContent(t, etcTimezone); got != "Asia/Tokyo\n" {
		t.Fatalf("/etc/timezone %q", got)
	}
	if err := (timezoneImpl{}).Delete(c, s, state.Adopted, tzStored(t, d)); err != nil {
		t.Fatal(err)
	}
	linked()

	// A file Create found, a dangling link at removal: the file goes back in
	// the link's place.
	os.Remove(real)
	d.EtcTimezone = tzFile("Etc/UTC\n")
	if err := (timezoneImpl{}).Delete(c, s, state.Adopted, tzStored(t, d)); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(etcTimezone); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("/etc/timezone: %v, %v", fi, err)
	}
	if got := tzContent(t, etcTimezone); got != "Etc/UTC\n" {
		t.Fatalf("/etc/timezone %q", got)
	}
	if _, err := os.Lstat(real); !os.IsNotExist(err) {
		t.Fatalf("the link's target made: %v", err)
	}
}

// An /etc/timezone linked to a zone file, localtime's form by mistake: the
// zone file is tzdata's, never written, and the plan shows none of it.
func TestTimezoneEtcTimezoneLinkedToZoneFile(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)
	tzLink(t, zoneinfoDir+"/Etc/UTC")
	tokyo := zoneinfoDir + "/Asia/Tokyo"
	zoneData := tzContent(t, tokyo)
	if err := os.Symlink(tokyo, etcTimezone); err != nil {
		t.Fatal(err)
	}
	untouched := func(what string) {
		t.Helper()
		if got := tzContent(t, tokyo); got != zoneData {
			t.Fatalf("%s: the zone file holds %q", what, got)
		}
		if got, err := os.Readlink(etcTimezone); err != nil || got != tokyo {
			t.Fatalf("%s: /etc/timezone's link: %q, %v", what, got, err)
		}
	}
	s := &TimezoneSpec{Zone: "Europe/Belgrade"}
	if o, _, err := (timezoneImpl{}).Read(c, s); err != nil || o.EtcTimezone != nil {
		t.Fatalf("read %+v (%s), %v", o, tzShow(o.EtcTimezone), err)
	}
	d, err := tzCreate(t, c, s.Zone)
	if err != nil {
		t.Fatal(err)
	}
	tzConverged(t, c, s.Zone)
	untouched("create")

	s = &TimezoneSpec{Zone: "America/New_York"}
	cur, _, _ := timezoneImpl{}.Read(c, s)
	if err := (timezoneImpl{}).Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	tzConverged(t, c, s.Zone)
	untouched("update")

	if err := (timezoneImpl{}).Delete(c, s, state.Adopted, tzStored(t, d)); err != nil {
		t.Fatal(err)
	}
	untouched("delete")
	if got := tzReadlink(t); got != zoneinfoDir+"/Etc/UTC" {
		t.Fatalf("link not restored: %q", got)
	}
}

// A link made at /etc/timezone after Create, which found nothing there:
// what it points to is not written, and removal puts back nothing.
func TestTimezoneEtcTimezoneLinkMadeSince(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)
	tzLink(t, zoneinfoDir+"/Etc/UTC")
	s := &TimezoneSpec{Zone: "Europe/Belgrade"}
	d, err := tzCreate(t, c, s.Zone)
	if err != nil {
		t.Fatal(err)
	}
	real := dir + "/real"
	tzWrite(t, real, "Etc/UTC\n")
	if err := os.Symlink(real, etcTimezone); err != nil {
		t.Fatal(err)
	}
	tzConverged(t, c, s.Zone)
	cur, _, _ := timezoneImpl{}.Read(c, s)
	if err := (timezoneImpl{}).Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	if err := (timezoneImpl{}).Delete(c, s, state.Adopted, tzStored(t, d)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(etcTimezone); !os.IsNotExist(err) {
		t.Fatalf("/etc/timezone left: %v", err)
	}
	if got := tzContent(t, real); got != "Etc/UTC\n" {
		t.Fatalf("the link's target %q", got)
	}
}

// What removal puts back comes back byte for byte through state, which
// keeps it as JSON: /etc/timezone's bytes (not UTF-8, or none at all) and
// /etc/localtime's link text.
func TestTimezoneRestoresBytes(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx(dir)
	for _, tc := range []struct{ link, etc string }{
		{zoneinfoDir + "/Etc/UTC", "Etc/UTC\n# \xe9t\xe9\n"}, // a Latin-1 comment
		{zoneinfoDir + "/Etc/\xe9t\xe9", ""},                 // a name that is not UTF-8; an empty file
	} {
		tzLink(t, tc.link)
		tzWrite(t, etcTimezone, tc.etc)
		d, err := tzCreate(t, c, "Europe/Belgrade")
		if err != nil {
			t.Fatal(err)
		}
		tzConverged(t, c, "Europe/Belgrade")
		if err := (timezoneImpl{}).Delete(c, &TimezoneSpec{Zone: "Europe/Belgrade"}, state.Adopted, tzStored(t, d)); err != nil {
			t.Fatal(err)
		}
		if got := tzReadlink(t); got != tc.link {
			t.Errorf("link %q, want %q", got, tc.link)
		}
		if got := tzContent(t, etcTimezone); got != tc.etc {
			t.Errorf("/etc/timezone %q, want %q", got, tc.etc)
		}
	}
}

// A timedated that refuses to stop fails nothing: the files are the zone,
// and the records keep up with them.
func TestTimezoneTimedatedRefusesToStop(t *testing.T) {
	dir := tzAt(t)
	var logs []string
	c := tzCtx(dir)
	c.Log = func(msg string) { logs = append(logs, msg) }
	bin := t.TempDir()
	onPath(t, bin)
	fakeTool(t, bin, "systemctl", `case "$1" in stop) echo "Failed to stop systemd-timedated.service: Operation refused" >&2; exit 4;; esac
`)
	bootedAt(t, dir)
	tzLink(t, zoneinfoDir+"/Etc/UTC")
	refused := func(what string) {
		t.Helper()
		if len(logs) != 1 || !strings.HasPrefix(logs[0], "timedatectl shows the old zone until systemd-timedated exits, 30 s after its last request: ") || !strings.Contains(logs[0], "Operation refused") {
			t.Fatalf("%s: logs %q", what, logs)
		}
		logs = nil
	}

	d, err := tzCreate(t, c, "Europe/Belgrade")
	if err != nil {
		t.Fatal(err)
	}
	if string(d.Link) != zoneinfoDir+"/Etc/UTC" {
		t.Fatalf("data %+v", d)
	}
	tzConverged(t, c, "Europe/Belgrade")
	refused("create")

	s := &TimezoneSpec{Zone: "Asia/Tokyo"}
	cur, _, _ := timezoneImpl{}.Read(c, s)
	if err := (timezoneImpl{}).Update(c, s, cur, d); err != nil {
		t.Fatal(err)
	}
	tzConverged(t, c, s.Zone)
	refused("update")

	if err := (timezoneImpl{}).Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	if got := tzReadlink(t); got != zoneinfoDir+"/Etc/UTC" {
		t.Fatalf("link not restored: %q", got)
	}
	refused("delete")
}
