package resources

import (
	"context"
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
	if files, err := Timezone.OwnedFiles(nil, &s); err != nil || !slices.Equal(files, []string{"/etc/localtime"}) {
		t.Errorf("OwnedFiles = %q, %v", files, err)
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
		if err != nil || !reflect.DeepEqual(got, tc.want) {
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
func tzCreate(t *testing.T, c *resource.Ctx, zone string) error {
	t.Helper()
	_, _, err := Timezone.Create(c, &TimezoneSpec{Zone: zone})
	return err
}

// tzUpdate updates the resource as the engine does.
func tzUpdate(t *testing.T, c *resource.Ctx, zone string) {
	t.Helper()
	if err := Timezone.Update(c, &TimezoneSpec{Zone: zone}, nil, nil); err != nil {
		t.Fatal(err)
	}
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
	if err != nil || !reflect.DeepEqual(o, want) {
		t.Fatalf("read %+v (%s), desired %+v (%s), %v", o, tzShow(o.EtcTimezone), want, tzShow(want.EtcTimezone), err)
	}
}

func tzCtx() *resource.Ctx { return &resource.Ctx{Context: context.Background()} }

// The link and /etc/timezone are set, and set again; removal leaves both.
func TestTimezoneLifecycle(t *testing.T) {
	tzAt(t)
	c := tzCtx()
	tzLink(t, "../zoneinfo/UTC")
	tzWrite(t, etcTimezone, "Etc/UTC\n")

	if err := tzCreate(t, c, "Europe/Amsterdam"); err != nil {
		t.Fatal(err)
	}
	if got := tzReadlink(t); got != zoneinfoDir+"/Europe/Amsterdam" {
		t.Fatalf("link %q", got)
	}
	if got := tzContent(t, etcTimezone); got != "Europe/Amsterdam\n" {
		t.Fatalf("/etc/timezone %q", got)
	}
	tzConverged(t, c, "Europe/Amsterdam")
	tzUpdate(t, c, "Asia/Tokyo")
	tzConverged(t, c, "Asia/Tokyo")

	if !Timezone.IsSetting(c, &TimezoneSpec{Zone: "Asia/Tokyo"}) {
		t.Error("not a setting")
	}
	if err := Timezone.Delete(c, &state.Record{Spec: []byte(`{"zone":"Asia/Tokyo"}`), Data: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	tzConverged(t, c, "Asia/Tokyo")
}

// An alias that resolves to the zone tend would write is the zone: nothing
// is written.
func TestTimezoneSameZone(t *testing.T) {
	tzAt(t)
	c := tzCtx()
	tzLink(t, zoneinfoDir+"/UTC")
	tzWrite(t, etcTimezone, "UTC\n")
	if err := tzCreate(t, c, "Etc/UTC"); err != nil {
		t.Fatal(err)
	}
	if got := tzReadlink(t); got != zoneinfoDir+"/UTC" {
		t.Fatalf("link rewritten: %q", got)
	}
	if got := tzContent(t, etcTimezone); got != "UTC\n" {
		t.Fatalf("/etc/timezone rewritten: %q", got)
	}
	tzConverged(t, c, "UTC")
}

// A copied zone file is replaced by the link, and /etc/timezone is never
// created.
func TestTimezoneReplacesACopiedFile(t *testing.T) {
	tzAt(t)
	c := tzCtx()
	tzWrite(t, etcLocaltime, tzContent(t, zoneinfoDir+"/Asia/Tokyo"))
	if err := tzCreate(t, c, "Europe/Belgrade"); err != nil {
		t.Fatal(err)
	}
	if got := tzReadlink(t); got != zoneinfoDir+"/Europe/Belgrade" {
		t.Fatalf("link %q", got)
	}
	if _, err := os.Lstat(etcTimezone); !os.IsNotExist(err) {
		t.Fatalf("/etc/timezone created: %v", err)
	}
	tzConverged(t, c, "Europe/Belgrade")
}

func TestTimezoneCreates(t *testing.T) {
	tzAt(t)
	c := tzCtx()
	if err := tzCreate(t, c, "UTC"); err != nil {
		t.Fatal(err)
	}
	if got := tzReadlink(t); got != zoneinfoDir+"/Etc/UTC" {
		t.Fatalf("link %q: the alias's target is written", got)
	}
	tzConverged(t, c, "UTC")
}

func TestTimezoneUpdate(t *testing.T) {
	tzAt(t)
	c := tzCtx()
	const zone = "Europe/Amsterdam"
	tzLink(t, zoneinfoDir+"/Europe/Amsterdam")
	tzWrite(t, etcTimezone, "Etc/UTC\n")
	fi, err := os.Lstat(etcLocaltime)
	if err != nil {
		t.Fatal(err)
	}

	// Only /etc/timezone differs: only it is written.
	tzUpdate(t, c, zone)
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
		tzUpdate(t, c, zone)
		tzConverged(t, c, zone)
	}
}

// A zone not installed fails before anything changes.
func TestTimezoneNotInstalledChangesNothing(t *testing.T) {
	tzAt(t)
	c := tzCtx()
	tzWrite(t, etcLocaltime, "TZif2 copy\n")
	tzWrite(t, etcTimezone, "Etc/UTC\n")
	for _, zone := range []string{"Europe/Paris", "Etc/Bad"} {
		if err := tzCreate(t, c, zone); err == nil || !strings.Contains(err.Error(), "is not installed") {
			t.Fatalf("%s: %v", zone, err)
		}
		if got := tzContent(t, etcLocaltime); got != "TZif2 copy\n" {
			t.Fatalf("%s: /etc/localtime %q", zone, got)
		}
		if got := tzContent(t, etcTimezone); got != "Etc/UTC\n" {
			t.Fatalf("%s: /etc/timezone %q", zone, got)
		}
	}
}

// timedated is stopped where it runs, after a change only.
func TestTimezoneStopsTimedated(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx()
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

	if err := tzCreate(t, c, "UTC"); err != nil { // the zone it has
		t.Fatal(err)
	}
	if got := runs(); got != nil {
		t.Fatalf("nothing written, yet: %q", got)
	}
	tzUpdate(t, c, "Asia/Tokyo")
	if got := runs(); !slices.Equal(got, []string{isActive, stop}) {
		t.Fatalf("update: %q", got)
	}

	// Not running: nothing stopped.
	os.Remove(active)
	tzUpdate(t, c, "UTC")
	if got := runs(); !slices.Equal(got, []string{isActive}) {
		t.Fatalf("not running: %q", got)
	}
}

// A dangling /etc/timezone link is no /etc/timezone, as for every program
// that reads it: neither observed nor written, also once its target
// appears.
func TestTimezoneDanglingEtcTimezone(t *testing.T) {
	dir := tzAt(t)
	c := tzCtx()
	tzLink(t, zoneinfoDir+"/Etc/UTC")
	real := dir + "/real"
	if err := os.Symlink(real, etcTimezone); err != nil {
		t.Fatal(err)
	}
	if err := tzCreate(t, c, "Europe/Belgrade"); err != nil {
		t.Fatal(err)
	}
	tzConverged(t, c, "Europe/Belgrade")
	if _, err := os.Lstat(real); !os.IsNotExist(err) {
		t.Fatalf("the link's target made: %v", err)
	}

	tzWrite(t, real, "Etc/UTC\n")
	tzConverged(t, c, "Europe/Belgrade")
	tzUpdate(t, c, "Asia/Tokyo")
	tzConverged(t, c, "Asia/Tokyo")
	if got, err := os.Readlink(etcTimezone); err != nil || got != real {
		t.Fatalf("/etc/timezone's link: %q, %v", got, err)
	}
	if got := tzContent(t, real); got != "Etc/UTC\n" {
		t.Fatalf("the link's target %q", got)
	}
}

// An /etc/timezone linked to a zone file, localtime's form by mistake: the
// zone file is tzdata's, never written, and the plan shows none of it.
func TestTimezoneEtcTimezoneLinkedToZoneFile(t *testing.T) {
	tzAt(t)
	c := tzCtx()
	tzLink(t, zoneinfoDir+"/Etc/UTC")
	tokyo := zoneinfoDir + "/Asia/Tokyo"
	zoneData := tzContent(t, tokyo)
	if err := os.Symlink(tokyo, etcTimezone); err != nil {
		t.Fatal(err)
	}
	if o, _, err := readTimezone(); err != nil || o.EtcTimezone != nil {
		t.Fatalf("read %+v (%s), %v", o, tzShow(o.EtcTimezone), err)
	}
	if err := tzCreate(t, c, "Europe/Belgrade"); err != nil {
		t.Fatal(err)
	}
	tzConverged(t, c, "Europe/Belgrade")
	tzUpdate(t, c, "America/New_York")
	tzConverged(t, c, "America/New_York")
	if got := tzContent(t, tokyo); got != zoneData {
		t.Fatalf("the zone file holds %q", got)
	}
	if got, err := os.Readlink(etcTimezone); err != nil || got != tokyo {
		t.Fatalf("/etc/timezone's link: %q, %v", got, err)
	}
}

// A timedated that refuses to stop fails nothing: the files are the zone,
// and the records keep up with them.
func TestTimezoneTimedatedRefusesToStop(t *testing.T) {
	dir := tzAt(t)
	var logs []string
	c := tzCtx()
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

	if err := tzCreate(t, c, "Europe/Belgrade"); err != nil {
		t.Fatal(err)
	}
	tzConverged(t, c, "Europe/Belgrade")
	refused("create")
	tzUpdate(t, c, "Asia/Tokyo")
	tzConverged(t, c, "Asia/Tokyo")
	refused("update")
}
