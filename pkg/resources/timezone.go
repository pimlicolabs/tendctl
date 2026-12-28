package resources

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// TimezoneSpec is the host's time zone.
type TimezoneSpec struct {
	Zone string `hcl:"zone" json:"zone" doc:"The zone's IANA name, as under /usr/share/zoneinfo, such as \"Europe/Amsterdam\" or \"Etc/UTC\"."`
}

func (s *TimezoneSpec) Normalize() error { return checkZoneName(s.Zone) }

// zonePart is one part of a zone's name, as tz names them. Names tzdata
// installs besides zones (localtime, posixrules, posix/ and right/, zone.tab,
// leapseconds) all start with a small letter.
var zonePart = regexp.MustCompile(`^[A-Z][A-Za-z0-9_+-]*$`)

// checkZoneName accepts the names of tz's zones and links, so a name never
// leads out of /usr/share/zoneinfo, to one of its data files, or to the
// posix/ and right/ copies that Debian's and Ubuntu's tzdata rewrite. Case
// is kept: names are file names.
func checkZoneName(zone string) error {
	for part := range strings.SplitSeq(zone, "/") {
		if !zonePart.MatchString(part) {
			return fmt.Errorf(`zone %q must be an IANA zone name, such as "Europe/Amsterdam": parts separated by "/", each starting with a capital letter, of letters, digits, "_", "-" and "+"`, zone)
		}
	}
	if zone == "Factory" {
		return fmt.Errorf("zone %q is tzdata's placeholder for a zone not yet chosen", zone)
	}
	return nil
}

type timezoneObserved struct {
	// Zone is the zone /etc/localtime resolves to: its file's path under
	// /usr/share/zoneinfo, symlinks followed; empty when it resolves to no
	// regular file there (a copied file, a broken link, a link elsewhere).
	Zone string `json:"zone"`
	// EtcTimezone is /etc/timezone's first line, resolved as a zone name is;
	// nil when /etc/timezone is no regular file (nothing there, or a link),
	// "" when the line is empty.
	EtcTimezone *string `json:"etc_timezone,omitempty"`
}

type timezoneImpl struct{}

// Timezone manages the host's time zone.
var Timezone = resource.Define[TimezoneSpec, timezoneObserved, struct{}]("timezone",
	`The host's time zone: /etc/localtime, a link to the zone's file in /usr/share/zoneinfo, and /etc/timezone where it is a file, not a link (Debian and Ubuntu; Java reads it). An alias counts as the zone it links to, as tzdata's upgrades on Debian and Ubuntu rewrite it: there "UTC" is "Etc/UTC". Needs tzdata, and tzdata-legacy for old names such as "US/Eastern" on Debian 13 and Ubuntu 24.04 and later. Programs that read the zone once, such as cron, keep the old one: list this resource in the restarted_by of their systemd_service. One per host. Removing it leaves the zone as it is.`,
	false, timezoneImpl{})

// The files the zone is read from and written to. Unit tests point them
// elsewhere.
var (
	etcLocaltime = "/etc/localtime"
	etcTimezone  = "/etc/timezone"
	zoneinfoDir  = "/usr/share/zoneinfo"
)

// Setting: every host has a zone, UTC without /etc/localtime.
func (timezoneImpl) Setting(*resource.Ctx, *TimezoneSpec) bool { return true }

// ID is the type's name: a host has one zone, and the plan refuses a second
// resource with the same ID. A changed zone is then an update.
func (timezoneImpl) ID(*TimezoneSpec) string { return "timezone" }

func (timezoneImpl) OwnedFiles(*resource.Ctx, *TimezoneSpec) ([]string, error) {
	return []string{etcLocaltime}, nil
}

// ManagedPaths keeps /etc/timezone from a purging directory, also where it
// does not exist. It is not an owned file: tend never makes it, so where the
// distribution has none, a file resource can.
func (timezoneImpl) ManagedPaths(*resource.Ctx, *TimezoneSpec) ([]string, error) {
	return []string{etcTimezone}, nil
}

// zoneOf is the zone of the file at path, symlinks followed: the file's
// path under zoneinfoDir, when it is a regular file there.
func zoneOf(path string) (string, bool) {
	file, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	root, err := filepath.EvalSymlinks(zoneinfoDir)
	if err != nil {
		return "", false
	}
	zone, ok := strings.CutPrefix(file, root+"/")
	if !ok {
		return "", false
	}
	fi, err := os.Lstat(file)
	if err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	return zone, true
}

// resolveZone is the zone a name stands for: an alias that tzdata installs
// as a symlink (Debian, Ubuntu: "UTC" is "Etc/UTC") resolves to its target.
// A name tzdata installs as a hard link or a copy (RHEL), a name not
// installed, and any text that is not a zone name stay as they are.
func resolveZone(name string) string {
	if checkZoneName(name) != nil {
		return name
	}
	if zone, ok := zoneOf(zoneinfoDir + "/" + name); ok {
		return zone
	}
	return name
}

// etcTimezoneLine is the zone /etc/timezone names: its first line, trimmed.
func etcTimezoneLine(content []byte) string {
	line, _, _ := strings.Cut(string(content), "\n")
	return strings.TrimSpace(line)
}

// readEtcTimezone reads /etc/timezone when it is a regular file; exists is
// false when nothing or a link is there, and anything else is an error.
//
// tend writes the whole file, so it manages the path itself, as it does
// /etc/localtime: it never writes through a link. A link there, dangling
// or not, is someone's arrangement (a file kept elsewhere, or by mistake
// one of tzdata's zone files): neither observed, written nor replaced.
func readEtcTimezone() (content []byte, exists bool, err error) {
	fi, err := lstat(etcTimezone)
	if err != nil || fi == nil || fi.Mode()&os.ModeSymlink != 0 {
		return nil, false, err
	}
	return readText(etcTimezone)
}

// readTimezone reads both files, not timedated, which caches the zone.
func readTimezone() (timezoneObserved, bool, error) {
	var o timezoneObserved
	fi, err := lstat(etcLocaltime)
	if err != nil || fi == nil {
		return o, false, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		o.Zone, _ = zoneOf(etcLocaltime)
	}
	content, exists, err := readEtcTimezone()
	if err != nil {
		return o, false, err
	}
	if exists {
		zone := resolveZone(etcTimezoneLine(content))
		o.EtcTimezone = &zone
	}
	return o, true, nil
}

// Read finds the zone wherever /etc/localtime exists, a broken link
// included.
func (timezoneImpl) Read(c *resource.Ctx, s *TimezoneSpec) (timezoneObserved, bool, error) {
	return readTimezone()
}

// desiredTimezone is the zone resolved as the host's tzdata resolves it:
// a name not installed yet stays as written, so one apply can install
// tzdata first. /etc/timezone is managed only where it is a regular file.
func desiredTimezone(s *TimezoneSpec) (timezoneObserved, error) {
	zone := resolveZone(s.Zone)
	o := timezoneObserved{Zone: zone}
	_, exists, err := readEtcTimezone()
	if err != nil {
		return o, err
	}
	if exists {
		o.EtcTimezone = &zone
	}
	return o, nil
}

// Follows: the host's tzdata says which zone an alias is, and /etc/timezone is
// managed only where it is a file.
func (timezoneImpl) Follows() map[string][]string {
	return map[string][]string{"zone": {"zone"}, "etc_timezone": {"zone"}}
}

func (timezoneImpl) Desired(c *resource.Ctx, s *TimezoneSpec) (timezoneObserved, error) {
	return desiredTimezone(s)
}

// checkZoneFile requires the zone's file to be installed: a regular file
// that starts with TZif, as systemd checks it.
func checkZoneFile(zone string) error {
	path := zoneinfoDir + "/" + zone
	notInstalled := fmt.Errorf(`zone %q is not installed: no zone file %s. Install tzdata; on Debian 13 and Ubuntu 24.04 and later, old names such as "US/Eastern" are in tzdata-legacy`, zone, path)
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return notInstalled
	case err != nil:
		return err
	case !fi.Mode().IsRegular():
		return notInstalled
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil || string(magic) != "TZif" {
		return notInstalled
	}
	return nil
}

// setZone points /etc/localtime at the zone's file and writes the zone
// into /etc/timezone where it is a regular file (Desired), each only where
// it differs from cur. An /etc/timezone made since the plan is left alone
// when the lifecycle ignores it, which cur does not tell.
// The link is absolute, as tzdata writes it, so its upgrades leave it be.
func setZone(c *resource.Ctx, s *TimezoneSpec, cur timezoneObserved) error {
	want, err := desiredTimezone(s)
	if err != nil {
		return err
	}
	relink := cur.Zone != want.Zone
	rewrite := want.EtcTimezone != nil && !ignored(c, "etc_timezone") && (cur.EtcTimezone == nil || *cur.EtcTimezone != want.Zone)
	if !relink && !rewrite {
		return nil
	}
	if err := checkZoneFile(want.Zone); err != nil {
		return err
	}
	if relink {
		if err := link(etcLocaltime, zoneinfoDir+"/"+want.Zone); err != nil {
			return err
		}
	}
	if rewrite {
		if _, err := editFile(etcTimezone, nil, "", func([]byte) ([]byte, error) {
			return []byte(want.Zone + "\n"), nil
		}); err != nil {
			return err
		}
	}
	stopTimedated(c)
	return nil
}

// stopTimedated stops a running systemd-timedated, which caches the zone,
// with stopRunning: the next timedatectl or D-Bus call starts it again,
// and it reads the new one. Where it is not running, systemd is not
// (containers), or EL8's timedatex, which reads the files at every call,
// masks it, nothing is done.
//
// It runs after the files are written, and a failed stop is logged, not
// returned: the files are the zone, which glibc and PID 1 already see, and
// timedated exits by itself 30 s after its last request. Failing would
// leave the change unrecorded, while the host has it.
func stopTimedated(c *resource.Ctx) {
	if !systemdBooted() {
		return
	}
	if err := stopRunning(c, "systemd-timedated.service"); err != nil {
		c.Logf("timedatectl shows the old zone until systemd-timedated exits, 30 s after its last request: %v", err)
	}
}

func (timezoneImpl) Create(c *resource.Ctx, s *TimezoneSpec, existing *timezoneObserved) (struct{}, error) {
	var cur timezoneObserved
	if existing != nil {
		cur = *existing
	}
	return struct{}{}, setZone(c, s, cur)
}

func (timezoneImpl) Update(c *resource.Ctx, s *TimezoneSpec, cur timezoneObserved, _ struct{}) error {
	return setZone(c, s, cur)
}

// Delete leaves the zone: a host always has one.
func (timezoneImpl) Delete(*resource.Ctx, *TimezoneSpec, struct{}) error { return nil }
