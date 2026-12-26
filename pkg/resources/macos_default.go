package resources

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	lib "howett.net/plist"

	"github.com/pimlicolabs/tendctl/pkg/plist"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// MacOSDefaultSpec is one key of one domain of macOS's settings.
type MacOSDefaultSpec struct {
	Domain      string `hcl:"domain" json:"domain" doc:"The domain that has the key: that of an app, such as \"com.apple.dock\", or \"NSGlobalDomain\" for what holds in every app. One that is in a directory below /Library/Preferences is given by its path without .plist, such as \"/Library/Preferences/SystemConfiguration/com.apple.smb.server\". Case does not matter: com.apple.Dock is com.apple.dock."`
	Key         string `hcl:"key" json:"key" doc:"The key, such as \"autohide\". Case matters."`
	Value       any    `hcl:"value" json:"value" doc:"The whole value: a boolean, a number, text, a list or a map, and lists and maps in these. It keeps its type: true, 1 and \"1\" are three values. A whole number is written as an integer, which apps take for a real too, and another as a real. Whole numbers can have up to 53 bits. A list or map replaces the one that is there, with all that is in it. Plans show the value and state keeps it: mark a secret with sensitive()."`
	User        string `hcl:"user,optional" json:"user,omitempty" doc:"Whose setting it is, also while they are not logged in. Omit it for the system's, in /Library/Preferences."`
	CurrentHost bool   `hcl:"current_host,optional" json:"current_host,omitempty" doc:"Whether it is the user's setting for this Mac alone, as defaults -currentHost has it. Some settings are only read there, such as idleTime of com.apple.screensaver. Needs user. Default false."`
}

const (
	systemPreferences = "/Library/Preferences"
	globalDomain      = "NSGlobalDomain"
)

func (s *MacOSDefaultSpec) Normalize() error {
	if err := s.normalizeDomain(); err != nil {
		return err
	}
	if s.Key == "" || strings.ContainsRune(s.Key, 0) {
		return fmt.Errorf("key %q must be the name of a setting, such as \"autohide\"", s.Key)
	}
	if s.User != "" {
		if err := checkAccountName("user", s.User); err != nil {
			return err
		}
	} else if s.CurrentHost {
		return errors.New("current_host needs user: the system's settings are for this Mac alone already")
	}
	v, err := plist.Value(s.Value)
	if err != nil {
		return fmt.Errorf("value: %w", err)
	}
	return checkExact(v)
}

// normalizeDomain gives each domain one name, so that no two resources have the
// same key without the plan knowing.
func (s *MacOSDefaultSpec) normalizeDomain() error {
	if strings.HasSuffix(s.Domain, ".plist") {
		return fmt.Errorf("domain %q must be without .plist", s.Domain)
	}
	if strings.HasPrefix(s.Domain, "/") {
		if err := checkPath(s.Domain); err != nil {
			return fmt.Errorf("domain: %w", err)
		}
		name, ok := strings.CutPrefix(s.Domain, systemPreferences+"/")
		switch {
		case !ok:
			return fmt.Errorf("domain %q must be a name, such as \"com.apple.dock\", or a path in %s: for a user's setting, give the name and user", s.Domain, systemPreferences)
		case s.User != "":
			return fmt.Errorf("domain %q is the system's: omit user", s.Domain)
		case !strings.Contains(name, "/"):
			s.Domain = name
		}
	} else if s.Domain == "" || strings.HasPrefix(s.Domain, "-") || strings.ContainsAny(s.Domain, "/\x00\n") {
		return fmt.Errorf("domain %q must be a name, such as \"com.apple.dock\" or %q, or a path in %s", s.Domain, globalDomain, systemPreferences)
	}
	if strings.EqualFold(s.Domain, ".GlobalPreferences") || s.Domain == "Apple Global Domain" {
		s.Domain = globalDomain
	}
	return nil
}

// checkExact refuses whole numbers that an observation, which has a number as
// JSON does, cannot tell from the next one.
func checkExact(v any) error {
	tooLong := errors.New("value: a whole number has more than 53 bits, and tend cannot compare it")
	switch v := v.(type) {
	case uint64: // more than an int64 has
		return tooLong
	case int64:
		if v >= 1<<53 || v <= -1<<53 {
			return tooLong
		}
	case []any:
		for _, e := range v {
			if err := checkExact(e); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, e := range v {
			if err := checkExact(e); err != nil {
				return err
			}
		}
	}
	return nil
}

type macosDefaultObserved struct {
	Value any `json:"value"`
}

type macosDefaultImpl struct{}

// MacOSDefault manages a key of macOS's settings.
var MacOSDefault = resource.Define[MacOSDefaultSpec, macosDefaultObserved, struct{}]("macos_default",
	"A setting of macOS or of an app: one key of a domain, as the defaults command reads and writes it. Most apps read their settings when they start, so a change shows once the app starts again: list this resource in the triggers of an exec that ends it, such as killall Dock. A value that a configuration profile (MDM) forces is not seen here, and wins in the app. Some domains are protected: macOS refuses them unless the program that runs tend has Full Disk Access, and the plan fails without it. Removing it deletes the key, which brings back the default of macOS or the app.",
	false, macosDefaultImpl{})

func (macosDefaultImpl) Systems() []string { return []string{"darwin"} }

// ID has the domain in lower case. macOS keeps each in a file of its name, and
// its disks take com.apple.Dock and com.apple.dock for one: as two resources they
// would undo each other. NSGlobalDomain is no file's name.
func (macosDefaultImpl) ID(s *MacOSDefaultSpec) string {
	domain := s.Domain
	if domain != globalDomain {
		domain = strings.ToLower(domain)
	}
	id := domain + ": " + s.Key
	switch {
	case s.CurrentHost:
		return id + " (user " + s.User + ", current host)"
	case s.User != "":
		return id + " (user " + s.User + ")"
	}
	return id
}

// command is defaults with the verb and args, for the domain of s.
func (s *MacOSDefaultSpec) command(sc scope, verb string, args ...string) resource.Command {
	domain := s.Domain
	if s.User == "" && !strings.HasPrefix(domain, "/") {
		if domain == globalDomain {
			domain = ".GlobalPreferences"
		}
		domain = systemPreferences + "/" + domain
	}
	args = append([]string{verb, domain}, args...)
	if s.CurrentHost {
		args = append([]string{"-currentHost"}, args...)
	}
	return sc.command("defaults", args)
}

// read returns what the host has for s, as plist.Value and the library have it.
// To defaults export, a domain that does not exist is an empty one, and so is one
// that it may not read, which is an error here: nobody can say that the key is gone.
func (s *MacOSDefaultSpec) read(c *resource.Ctx, sc scope) (v any, exists bool, err error) {
	out, err := c.Output(s.command(sc, "export", "-"))
	if err != nil {
		return nil, false, err
	}
	// defaults writes XML with control characters as they are, which only
	// Apple's parser takes: Terminal's settings have some.
	convert := sc.command("plutil", []string{"-convert", "binary1", "-o", "-", "-"})
	convert.Stdin = out
	if out, err = c.Output(convert); err != nil {
		return nil, false, err
	}
	keys, err := domainKeys([]byte(out))
	if err != nil {
		return nil, false, c.Misread("plutil", err)
	}
	if len(keys) == 0 {
		if err := s.checkReadable(c, sc); err != nil {
			return nil, false, err
		}
	}
	v, exists = keys[s.Key]
	return v, exists, nil
}

// domainKeys returns the keys of a domain, a property list, with their values.
func domainKeys(domain []byte) (keys map[string]any, err error) {
	_, err = lib.Unmarshal(domain, &keys)
	return keys, err
}

// checkReadable fails when a settings file of s is there and sc's owner cannot
// read it: for its mode, or since macOS protects it.
func (s *MacOSDefaultSpec) checkReadable(c *resource.Ctx, sc scope) error {
	files, err := s.files(c, sc)
	if err != nil {
		return err
	}
	out, err := c.Output(sc.command("sh", append([]string{"-c", unreadableScript, "sh"}, files...)))
	if err != nil {
		return err
	}
	if out = strings.TrimSpace(out); out != "" {
		return fmt.Errorf("macOS does not let %s read the domain %s: %s. If it is a protected domain, the program that runs tend needs Full Disk Access (System Settings, Privacy & Security)", sc.Owner.Name, s.Domain, c.Shown(out))
	}
	return nil
}

// unreadableScript prints why it cannot read those of the files $@ that are
// there. Only opening one tells: macOS lets everybody see that a protected file
// exists. Of what is no file, a FIFO would block head.
const unreadableScript = `for f; do
  [ ! -e "$f" ] || [ -f "$f" ] || continue
  why=$(head -c 1 -- "$f" 2>&1 >/dev/null) && continue
  case $why in
  *": No such file or directory" | *": Not a directory") ;;
  *) printf '%s\n' "$why" ;;
  esac
done`

// files returns the files that can hold the domain of s. An app in a sandbox
// has its settings in its container, and defaults reads and writes them there.
func (s *MacOSDefaultSpec) files(c *resource.Ctx, sc scope) ([]string, error) {
	name := s.Domain
	if name == globalDomain {
		name = ".GlobalPreferences"
	}
	if s.User == "" {
		if !strings.HasPrefix(name, "/") {
			name = systemPreferences + "/" + name
		}
		return []string{name + ".plist"}, nil
	}
	file := name + ".plist"
	if s.CurrentHost {
		id, err := macHardwareID(c)
		if err != nil {
			return nil, err
		}
		file = "ByHost/" + name + "." + id + ".plist"
	}
	library := filepath.Join(sc.Owner.Home, "Library")
	return []string{
		filepath.Join(library, "Preferences", file),
		filepath.Join(library, "Containers", name, "Data/Library/Preferences", file),
	}, nil
}

var hardwareID = regexp.MustCompile(`"IOPlatformUUID" = "([^"]+)"`)

// macHardwareID is the ID of this Mac, which the names of its settings for the
// current host have.
func macHardwareID(c *resource.Ctx) (string, error) {
	return c.Keep("mac hardware ID", func() (string, error) {
		out, err := c.Output(resource.Command{Name: "ioreg", Args: []string{"-rd1", "-c", "IOPlatformExpertDevice"}})
		if err != nil {
			return "", err
		}
		m := hardwareID.FindStringSubmatch(out)
		if m == nil {
			return "", errors.New("ioreg does not say the hardware ID of this Mac")
		}
		return m[1], nil
	})
}

// ManagedPaths keeps the settings file from a directory that purges, also by
// the spelling it has on the disk: that of who wrote the domain first.
func (macosDefaultImpl) ManagedPaths(c *resource.Ctx, s *MacOSDefaultSpec) ([]string, error) {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return nil, err
	}
	files, err := s.files(c, sc)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, f := range files {
		paths = append(paths, f)
		entries, _ := os.ReadDir(filepath.Dir(f)) // what tend cannot list, it does not purge
		for _, e := range entries {
			if n := e.Name(); n != filepath.Base(f) && strings.EqualFold(n, filepath.Base(f)) {
				paths = append(paths, filepath.Join(filepath.Dir(f), n))
			}
		}
	}
	return paths, nil
}

// observeDefault is v, a value of a property list, as plans show and compare
// it: one of JSON. What a config cannot say, a date and data, is a text.
func observeDefault(v any) any {
	switch v := v.(type) {
	case float32:
		return observeDefault(float64(v))
	case float64:
		switch {
		case math.IsNaN(v) || math.IsInf(v, 0):
			return "real " + strconv.FormatFloat(v, 'g', -1, 64)
		case v != math.Trunc(v) && float64(float32(v)) == v:
			// defaults write -float and many apps keep 32 bits. Theirs of
			// 0.1 is 0.1 here too, not 0.10000000149011612.
			return float32(v)
		}
		return v
	case time.Time:
		return "date " + v.UTC().Format(time.RFC3339)
	case []byte:
		return fmt.Sprintf("data of %d bytes, sha256:%x", len(v), sha256.Sum256(v))
	case lib.UID:
		return map[string]any{"CF$UID": uint64(v)}
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = observeDefault(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = observeDefault(e)
		}
		return out
	}
	return v
}

// sameDefault reports whether two values are the same to a plan.
func sameDefault(a, b any) bool {
	x, xerr := json.Marshal(observeDefault(a))
	y, yerr := json.Marshal(observeDefault(b))
	return xerr == nil && yerr == nil && bytes.Equal(x, y)
}

func (macosDefaultImpl) Read(c *resource.Ctx, s *MacOSDefaultSpec) (macosDefaultObserved, bool, error) {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return macosDefaultObserved{}, false, err
	}
	v, exists, err := s.read(c, sc)
	return macosDefaultObserved{observeDefault(v)}, exists, err
}

func (macosDefaultImpl) Desired(_ *resource.Ctx, s *MacOSDefaultSpec) (macosDefaultObserved, error) {
	v, err := plist.Value(s.Value)
	return macosDefaultObserved{observeDefault(v)}, err
}

func (i macosDefaultImpl) Create(c *resource.Ctx, s *MacOSDefaultSpec, existing *macosDefaultObserved) (struct{}, error) {
	err := writeDefault(c, s)
	if err != nil && existing == nil {
		// Such as after an interrupt: a key that stays would be adopted.
		if undo := i.Delete(c, s, struct{}{}); undo != nil {
			err = errors.Join(err, fmt.Errorf("undoing it: %w", undo))
		}
	}
	return struct{}{}, err
}

func (macosDefaultImpl) Update(c *resource.Ctx, s *MacOSDefaultSpec, _ macosDefaultObserved, _ struct{}) error {
	return writeDefault(c, s)
}

// writeDefault sets the key. defaults import leaves the other keys of the domain
// as they are, and takes the value through its standard input: the arguments of
// defaults write are there for every user to read while it runs. It also writes
// true over 1, which defaults write takes for the same and leaves.
func writeDefault(c *resource.Ctx, s *MacOSDefaultSpec) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	if strings.HasPrefix(s.Domain, "/") { // defaults would make it, for root alone
		if err := checkParent(s.Domain); err != nil {
			return err
		}
	}
	want, err := plist.Value(s.Value)
	if err != nil {
		return err
	}
	domain, err := lib.Marshal(map[string]any{s.Key: want}, lib.BinaryFormat)
	if err != nil {
		return err
	}
	set := s.command(sc, "import", "-")
	set.Stdin = string(domain)
	if _, err := c.Run(set); err != nil {
		return err
	}
	// It reports success also when macOS did not let it write.
	got, exists, err := s.read(c, sc)
	if err != nil {
		return err
	}
	if !exists || !sameDefault(got, want) {
		return fmt.Errorf("defaults reported success, but the key does not have the value: %s", notWritten)
	}
	return nil
}

// notWritten says why macOS can leave a key as it is.
const notWritten = "macOS refuses some writes without saying so: to a protected domain, unless the program that runs tend has Full Disk Access (System Settings, Privacy & Security), and to a settings file that is locked or a link. A running app can also have changed it back"

func (macosDefaultImpl) Delete(c *resource.Ctx, s *MacOSDefaultSpec, _ struct{}) error {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	_, exists, err := s.read(c, sc)
	if err != nil || !exists {
		return err
	}
	if _, err := c.Run(s.command(sc, "delete", s.Key)); err != nil {
		return err
	}
	if _, exists, err = s.read(c, sc); err == nil && exists {
		err = fmt.Errorf("defaults reported success, but the key is still there: %s", notWritten)
	}
	return err
}
