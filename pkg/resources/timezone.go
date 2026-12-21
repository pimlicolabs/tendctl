package resources

import (
	"bytes"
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
	"github.com/pimlicolabs/tendctl/pkg/state"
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

// timezoneData holds what was at both paths when Create ran. Link text and
// content are bytes, which state keeps as JSON's base64: a JSON string
// cannot hold every byte, and they come back byte for byte.
type timezoneData struct {
	// Link is /etc/localtime's link text as found, when it was a symlink.
	Link []byte `json:"link,omitempty"`
	// Backup is where /etc/localtime was moved, when it was a regular file.
	Backup string `json:"backup,omitempty"`
	// EtcTimezone is what /etc/timezone was; nil when nothing was there,
	// and then removal deletes what is there since.
	EtcTimezone *etcTimezoneEntry `json:"etc_timezone,omitempty"`
}

// etcTimezoneEntry is what is at /etc/timezone, the path itself: a symlink,
// with its text, or else a regular file, with its bytes.
type etcTimezoneEntry struct {
	Link    []byte `json:"link,omitempty"`
	Content []byte `json:"content,omitempty"`
}

// file reports whether e is a regular file, the only /etc/timezone tend
// observes and writes.
func (e *etcTimezoneEntry) file() bool { return e != nil && e.Link == nil }

func sameEntry(a, b *etcTimezoneEntry) bool {
	if a == nil || b == nil {
		return a == b
	}
	return bytes.Equal(a.Link, b.Link) && bytes.Equal(a.Content, b.Content)
}

type timezoneImpl struct{}

// Timezone manages the host's time zone.
var Timezone = resource.Define[TimezoneSpec, timezoneObserved, timezoneData]("timezone",
	`The host's time zone: /etc/localtime, a link to the zone's file in /usr/share/zoneinfo, and /etc/timezone where it is a file, not a link (Debian and Ubuntu; Java reads it). An alias counts as the zone it links to, as tzdata's upgrades on Debian and Ubuntu rewrite it: there "UTC" is "Etc/UTC". Needs tzdata, and tzdata-legacy for old names such as "US/Eastern" on Debian 13 and Ubuntu 24.04 and later. Programs that read the zone once, such as cron, keep the old one: list this resource in their triggers. One per host. Removing it restores both files as they were.`,
	false, timezoneImpl{})

// The files the zone is read from and written to. Unit tests point them
// elsewhere.
var (
	etcLocaltime = "/etc/localtime"
	etcTimezone  = "/etc/timezone"
	zoneinfoDir  = "/usr/share/zoneinfo"
)

// ID is the type's name: a host has one zone, and E2 keeps the resource
// unique. A changed zone is then an update.
func (timezoneImpl) ID(*TimezoneSpec) string { return "timezone" }

// ManagedPaths keeps both files from a purging directory, /etc/timezone
// also where it does not exist.
func (timezoneImpl) ManagedPaths(*resource.Ctx, *TimezoneSpec) ([]string, error) {
	return []string{etcLocaltime, etcTimezone}, nil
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

// readEtcTimezone reads what is at /etc/timezone, not following a link:
// nil when nothing is there; anything but a link or a regular file is an
// error.
//
// tend writes the whole file, so it manages the path itself, as it does
// /etc/localtime: it never writes through a link. A link there, dangling
// or not, is someone's arrangement (a file kept elsewhere, or by mistake
// one of tzdata's zone files): neither observed, written nor replaced, as
// tend never creates the file, and put back at removal.
func readEtcTimezone() (*etcTimezoneEntry, error) {
	fi, err := lstat(etcTimezone)
	if err != nil || fi == nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(etcTimezone)
		if err != nil {
			return nil, err
		}
		return &etcTimezoneEntry{Link: []byte(target)}, nil
	}
	content, exists, err := readText(etcTimezone)
	if err != nil || !exists {
		return nil, err
	}
	return &etcTimezoneEntry{Content: content}, nil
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
	e, err := readEtcTimezone()
	if err != nil {
		return o, false, err
	}
	if e.file() {
		zone := resolveZone(etcTimezoneLine(e.Content))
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
	e, err := readEtcTimezone()
	if err != nil {
		return o, err
	}
	if e.file() {
		o.EtcTimezone = &zone
	}
	return o, nil
}

func (timezoneImpl) Desired(c *resource.Ctx, s *TimezoneSpec) (timezoneObserved, error) {
	return desiredTimezone(s)
}

func sameTimezone(a, b timezoneObserved) bool {
	if a.Zone != b.Zone || (a.EtcTimezone == nil) != (b.EtcTimezone == nil) {
		return false
	}
	return a.EtcTimezone == nil || *a.EtcTimezone == *b.EtcTimezone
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

// writeZone points /etc/localtime at the zone's file and writes the zone
// into /etc/timezone where it is a regular file (Desired), each only where
// it differs from cur.
// The link is absolute, as tzdata writes it, so its upgrades leave it be.
func writeZone(s *TimezoneSpec, cur timezoneObserved) (wrote bool, err error) {
	want, err := desiredTimezone(s)
	if err != nil {
		return false, err
	}
	if err := checkZoneFile(want.Zone); err != nil {
		return false, err
	}
	if cur.Zone != want.Zone {
		if err := link(etcLocaltime, zoneinfoDir+"/"+want.Zone); err != nil {
			return false, err
		}
		wrote = true
	}
	if want.EtcTimezone != nil && (cur.EtcTimezone == nil || *cur.EtcTimezone != want.Zone) {
		if _, err := editFile(etcTimezone, nil, "", func([]byte) ([]byte, error) {
			return []byte(want.Zone + "\n"), nil
		}); err != nil {
			return wrote, err
		}
		wrote = true
	}
	return wrote, nil
}

// stopTimedated stops a running systemd-timedated, which caches the zone:
// the next timedatectl or D-Bus call starts it again, and it reads the new
// one. A stop rather than a restart, which a few applies in a row run into
// systemd's start limit with. Where it is not running, systemd is not
// (containers), or EL8's timedatex, which reads the files at every call,
// masks it, nothing is done.
//
// It runs after the files are written, and a failed stop is logged, not
// returned: the files are the zone, which glibc and PID 1 already see, and
// timedated exits by itself 30 s after its last request. Failing would
// leave a Create's changes unrecorded and an Update's or a Delete's
// recorded as before, while the host has them.
func stopTimedated(c *resource.Ctx) {
	if !systemdBooted() {
		return
	}
	if _, err := c.Exec("systemctl", "is-active", "--quiet", "systemd-timedated.service"); err != nil {
		return
	}
	if _, err := c.Exec("systemctl", "stop", "systemd-timedated.service"); err != nil {
		c.Logf("timedatectl shows the old zone until systemd-timedated exits, 30 s after its last request: %v", err)
	}
}

// Create records both files as found, whatever is written, so removal puts
// them back. A regular /etc/localtime, a copied zone file, is moved to the
// backups.
func (timezoneImpl) Create(c *resource.Ctx, s *TimezoneSpec, existing *timezoneObserved) (timezoneData, error) {
	var d timezoneData
	var err error
	if d.EtcTimezone, err = readEtcTimezone(); err != nil {
		return d, err
	}
	var cur timezoneObserved
	regular := false
	if existing != nil {
		cur = *existing
		fi, err := lstat(etcLocaltime)
		switch {
		case err != nil:
			return timezoneData{}, err
		case fi == nil:
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(etcLocaltime)
			if err != nil {
				return timezoneData{}, err
			}
			d.Link = []byte(target)
		case fi.Mode().IsRegular():
			regular = true
		case fi.IsDir():
			return timezoneData{}, fmt.Errorf("%s is a directory; tend replaces only a link or a file", etcLocaltime)
		default:
			return timezoneData{}, fmt.Errorf("%s is a %s; tend replaces only a link or a file", etcLocaltime, fileKind(fi.Mode()))
		}
	}
	want, err := desiredTimezone(s)
	if err != nil {
		return timezoneData{}, err
	}
	if existing != nil && sameTimezone(*existing, want) {
		return d, nil
	}
	if err := checkZoneFile(want.Zone); err != nil {
		return timezoneData{}, err
	}
	if regular {
		if d.Backup, err = moveToBackup(c, etcLocaltime, etcLocaltime); err != nil {
			return timezoneData{}, err
		}
	}
	// A failed Create leaves nothing: what it changed goes back.
	undo := func(err error) (timezoneData, error) {
		if _, rerr := restoreTimezone(d); rerr != nil {
			return timezoneData{}, fmt.Errorf("%w; and %w", err, rerr)
		}
		return timezoneData{}, err
	}
	if _, err := writeZone(s, cur); err != nil {
		return undo(err)
	}
	// The moved file left nothing at the path for link to take a label
	// from: the new link gets the file's.
	if d.Backup != "" {
		if err := copyLinkLabel(d.Backup, etcLocaltime); err != nil {
			return undo(err)
		}
	}
	stopTimedated(c)
	return d, nil
}

func (timezoneImpl) Update(c *resource.Ctx, s *TimezoneSpec, cur timezoneObserved, _ timezoneData) error {
	wrote, err := writeZone(s, cur)
	if err != nil || !wrote {
		return err
	}
	stopTimedated(c)
	return nil
}

// Delete puts both files back as Create found them, from the undo data
// alone, whoever brought the zone into the config: a create planned
// without /etc/localtime can find the link a tzdata installed earlier in
// the same apply made, and keeps it.
func (timezoneImpl) Delete(c *resource.Ctx, s *TimezoneSpec, own state.Ownership, d timezoneData) error {
	changed, err := restoreTimezone(d)
	if err != nil || !changed {
		return err
	}
	stopTimedated(c)
	return nil
}

// restoreTimezone puts back both paths as Create found them, each only
// where it differs now: /etc/localtime's link text, moved file, or
// nothing; /etc/timezone's link text, file content, or nothing. An
// /etc/timezone file made after Create, by a person or by tzdata's
// maintainer scripts, had tend's zone written into it, as Desired manages
// any regular file there: it is removed, so it does not name tend's zone
// beside the link put back. Neither path is followed: what a link there
// points to was never written. Running it again changes nothing.
func restoreTimezone(d timezoneData) (changed bool, err error) {
	switch {
	case d.Link != nil:
		if cur, err := os.Readlink(etcLocaltime); err != nil || cur != string(d.Link) {
			if err := link(etcLocaltime, string(d.Link)); err != nil {
				return changed, err
			}
			changed = true
		}
	case d.Backup != "":
		// A backup that is gone was moved back by an earlier run.
		if fi, err := lstat(d.Backup); err != nil {
			return changed, err
		} else if fi != nil {
			if err := restoreBackup(d.Backup, etcLocaltime); err != nil {
				return changed, err
			}
			changed = true
		}
	default:
		if fi, err := lstat(etcLocaltime); err != nil {
			return changed, err
		} else if fi != nil {
			if err := removeFile(etcLocaltime); err != nil {
				return changed, err
			}
			changed = true
		}
	}
	cur, err := readEtcTimezone()
	was := d.EtcTimezone
	switch {
	case err != nil:
		return changed, err
	case sameEntry(cur, was):
		return changed, nil
	case was == nil:
		err = removeFile(etcTimezone)
	case !was.file():
		err = link(etcTimezone, string(was.Link))
	case cur.file():
		_, err = editFile(etcTimezone, nil, "", func([]byte) ([]byte, error) { return was.Content, nil })
	default:
		// Removed or replaced by a link since: written back in its place
		// with its directory's owner and group (root's on /etc) and mode
		// 0644, as tzdata makes it.
		var m idMeta
		if m, err = dirMeta(etcTimezone); err != nil {
			return changed, err
		}
		err = writeFile(etcTimezone, was.Content, meta{Mode: "0644", Owner: userName(uint32(m.UID)), Group: groupName(uint32(m.GID))}, nil, "")
	}
	if err != nil {
		return changed, err
	}
	return true, nil
}
