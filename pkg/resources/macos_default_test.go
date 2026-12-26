package resources

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	lib "howett.net/plist"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// macosDefault decodes a spec as the engine does.
func macosDefault(spec string) (*MacOSDefaultSpec, error) {
	s, err := MacOSDefault.Decode(json.RawMessage(spec))
	if err != nil {
		return nil, err
	}
	return s.(*MacOSDefaultSpec), nil
}

func TestMacOSDefaultNormalize(t *testing.T) {
	// The ID, and how defaults is called.
	for spec, want := range map[string][2]string{
		`{"domain": "com.apple.dock", "key": "autohide", "value": true, "user": "nik"}`:                           {"com.apple.dock: autohide (user nik)", "export com.apple.dock -"},
		`{"domain": "com.apple.screensaver", "key": "idleTime", "value": 1, "user": "nik", "current_host": true}`: {"com.apple.screensaver: idleTime (user nik, current host)", "-currentHost export com.apple.screensaver -"},
		`{"domain": "com.apple.loginwindow", "key": "k", "value": ""}`:                                            {"com.apple.loginwindow: k", "export /Library/Preferences/com.apple.loginwindow -"},
		`{"domain": "/Library/Preferences/com.apple.loginwindow", "key": "k", "value": ""}`:                       {"com.apple.loginwindow: k", "export /Library/Preferences/com.apple.loginwindow -"},
		`{"domain": "/Library/Preferences/a/b", "key": "k", "value": ""}`:                                         {"/library/preferences/a/b: k", "export /Library/Preferences/a/b -"},
		`{"domain": "NSGlobalDomain", "key": "k", "value": ""}`:                                                   {"NSGlobalDomain: k", "export /Library/Preferences/.GlobalPreferences -"},
		`{"domain": "/Library/Preferences/.GlobalPreferences", "key": "k", "value": ""}`:                          {"NSGlobalDomain: k", "export /Library/Preferences/.GlobalPreferences -"},
		`{"domain": "Apple Global Domain", "key": "k", "value": "", "user": "nik"}`:                               {"NSGlobalDomain: k (user nik)", "export NSGlobalDomain -"},
		`{"domain": ".globalpreferences", "key": "k", "value": ""}`:                                               {"NSGlobalDomain: k", "export /Library/Preferences/.GlobalPreferences -"},
		`{"domain": "com.apple.Terminal", "key": "Startup", "value": "", "user": "nik"}`:                          {"com.apple.terminal: Startup (user nik)", "export com.apple.Terminal -"},
		`{"domain": "/Library/Preferences/A/b", "key": "k", "value": ""}`:                                         {"/library/preferences/a/b: k", "export /Library/Preferences/A/b -"},
	} {
		s, err := macosDefault(spec)
		if err != nil {
			t.Errorf("%s: %v", spec, err)
			continue
		}
		cmd := s.command(scope{Owner: account{Name: "x"}}, "export", "-")
		if id, args := MacOSDefault.ID(s), strings.Join(cmd.Args, " "); id != want[0] || args != want[1] || cmd.User != "x" {
			t.Errorf("%s: %q, %q as %q", spec, id, args, cmd.User)
		}
	}
	for spec, want := range map[string]string{
		`{"domain": "", "key": "k", "value": 1}`:                                      "must be a name",
		`{"domain": "-g", "key": "k", "value": 1}`:                                    "must be a name",
		`{"domain": "~/Library/Preferences/x", "key": "k", "value": 1}`:               "must be a name",
		`{"domain": "a/b", "key": "k", "value": 1}`:                                   "must be a name",
		`{"domain": "/Users/nik/Library/Preferences/x", "key": "k", "value": 1}`:      "give the name and user",
		`{"domain": "/Library/Preferences/../x", "key": "k", "value": 1}`:             "is not clean",
		`{"domain": "/Library/Preferences", "key": "k", "value": 1}`:                  "must be a name",
		`{"domain": "/Library/Preferences/x", "key": "k", "value": 1, "user": "nik"}`: "omit user",
		`{"domain": "com.apple.dock.plist", "key": "k", "value": 1}`:                  "without .plist",
		`{"domain": "x", "key": "", "value": 1}`:                                      `key "" must be`,
		`{"domain": "x", "key": "k", "value": 1, "current_host": true}`:               "current_host needs user",
		`{"domain": "x", "key": "k", "value": 1, "user": "-x"}`:                       "must be a user",
		`{"domain": "x", "key": "k"}`:                                                 "value: the value is null",
		`{"domain": "x", "key": "k", "value": {"a": [null]}}`:                         "value: a[0] is null",
		`{"domain": "x", "key": "k", "value": "a\u0000"}`:                             "NUL",
		`{"domain": "x", "key": "k", "value": 9007199254740992}`:                      "more than 53 bits",
		`{"domain": "x", "key": "k", "value": [{"a": 18446744073709551615}]}`:         "more than 53 bits",
	} {
		if _, err := macosDefault(spec); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", spec, err, want)
		}
	}
}

// asJSON is an observation as the engine has it.
func asJSON(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMacOSDefaultObserved(t *testing.T) {
	// Written with defaults write on macOS 27, then read as read does.
	domain, err := os.ReadFile("testdata/macos_default/domain.plist")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := domainKeys(domain)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"bool":       `true`,
		"int":        `5`,
		"float32":    `0.1`, // -float 0.1
		"wholefloat": `48.0`,
		"real":       `0.1`,
		"text":       `"1"`,
		"escape":     `"a\u001bOH\rb"`,
		"unicode":    `"é 日本 👍"`,
		"nested":     `{"none": {}, "list": [1, "x", false]}`,
		"old":        `{"b": ["x", "y z"], "a": "1"}`,
		// These a config cannot have.
		"date":  `"date 2026-01-02T03:04:05Z"`,
		"data":  `"data of 2 bytes, sha256:8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"`,
		"large": `18446744073709551615`,
	} {
		v, exists := keys[key]
		if !exists {
			t.Errorf("%s: not there", key)
			continue
		}
		got := asJSON(t, observeDefault(v))
		if key == "large" {
			if got != float64(1<<64) {
				t.Errorf("%s: %v", key, got)
			}
			continue
		}
		s, err := macosDefault(`{"domain": "x", "key": "k", "value": ` + want + `}`)
		if err != nil {
			t.Errorf("%s: %v", key, err)
			continue
		}
		o, err := macosDefaultImpl{}.Desired(nil, s)
		if wanted := asJSON(t, o.Value); err != nil || !reflect.DeepEqual(got, wanted) {
			t.Errorf("%s: %#v, want %#v (%v)", key, got, wanted, err)
		}
	}
	if v, exists := keys["Bool"]; exists {
		t.Errorf("a key that is not there: %v", v)
	}
	if _, err := domainKeys([]byte("nonsense")); err == nil {
		t.Error("no property list: no error")
	}
}

func TestSameDefault(t *testing.T) {
	for _, c := range []struct {
		a, b any
		same bool
	}{
		{int64(1), 1.0, true},
		{int64(1), uint64(1), true},
		{int64(1), "1", false},
		{int64(1), true, false},
		{"", nil, false},
		{0.1, float32(0.1), true},
		{0.1, float64(float32(0.1)), true},
		{0.1, 0.1000001, false},
		{lib.UID(5), map[string]any{"CF$UID": int64(5)}, true}, // how plutil gives such a map
		{math.NaN(), math.NaN(), true},
		{math.Inf(1), math.Inf(-1), false},
		{map[string]any{"a": int64(1), "b": "x"}, map[string]any{"b": "x", "a": 1.0}, true},
		{map[string]any{"a": int64(1)}, map[string]any{"a": int64(1), "b": "x"}, false},
		{[]any{int64(1), int64(2)}, []any{int64(2), int64(1)}, false},
	} {
		if got := sameDefault(c.a, c.b); got != c.same {
			t.Errorf("%#v and %#v: %v", c.a, c.b, got)
		}
	}
}

func TestMacOSDefaultSchema(t *testing.T) {
	for _, f := range resource.Fields(MacOSDefault.SpecType) {
		if f.Name == "value" && f.Required {
			return
		}
	}
	t.Error("value is no required attribute")
}

// TestMacOSDefaultFailedCreate: a create that fails deletes the key, which the
// next plan would adopt otherwise, unless the key was there before.
func TestMacOSDefaultFailedCreate(t *testing.T) {
	u, err := user.Current()
	must(t, err)
	me, dir := u.Username, t.TempDir()
	fakeAccounts(t, map[string]string{me: dir})
	onPath(t, dir)
	domain := filepath.Join(dir, "domain")
	// An app writes its own value over each that is imported.
	const other = `<plist version="1.0"><dict><key>k</key><integer>2</integer></dict></plist>`
	log := fakeTool(t, dir, "defaults", `case $1 in
export) if [ -e `+domain+` ]; then cat `+domain+`; else echo '<plist version="1.0"><dict/></plist>'; fi ;;
import) cat >/dev/null; echo '`+other+`' >`+domain+` ;;
delete) rm `+domain+` ;;
esac`)
	fakeTool(t, dir, "plutil", "cat")
	s, err := macosDefault(`{"domain": "x", "key": "k", "value": 1, "user": "` + me + `"}`)
	if err != nil {
		t.Fatal(err)
	}
	c := &resource.Ctx{Context: t.Context()}
	for _, existing := range []*macosDefaultObserved{nil, {Value: 3}} {
		_, err := macosDefaultImpl{}.Create(c, s, existing)
		if err == nil || !strings.Contains(err.Error(), "does not have the value") || strings.Contains(err.Error(), "undoing") {
			t.Fatalf("err = %v", err)
		}
		if _, err := os.Stat(domain); (err == nil) != (existing != nil) {
			runs, _ := os.ReadFile(log)
			t.Errorf("there before: %t, there now: %t, ran:\n%s", existing != nil, err == nil, runs)
		}
	}
}

// TestMacOSDefaultUnreadable: defaults takes a domain that it may not read for
// an empty one. To tend it is neither gone nor deleted.
func TestMacOSDefaultUnreadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	u, err := user.Current()
	must(t, err)
	me, home := u.Username, t.TempDir()
	fakeAccounts(t, map[string]string{me: home})
	bin := t.TempDir()
	onPath(t, bin)
	fakeTool(t, bin, "defaults", `echo '<plist version="1.0"><dict/></plist>'`)
	fakeTool(t, bin, "plutil", "cat")
	fakeTool(t, bin, "ioreg", `echo '      "IOPlatformUUID" = "8EC7FC87-1A46"'`)
	const container = "Library/Containers/dev.tend.x/Data/"
	for _, tc := range []struct {
		file string // in the home, none when empty
		mode os.FileMode
		host bool // current_host
		want string
	}{
		{"", 0, false, ""},
		{"Library/Preferences/dev.tend.x.plist", 0o600, false, ""},
		{"Library/Preferences/dev.tend.x.plist", 0, false, "Permission denied"},
		{"Library/Preferences/dev.tend.x.plist", 0, true, ""}, // another domain to macOS
		{"Library/Preferences/ByHost/dev.tend.x.8EC7FC87-1A46.plist", 0, true, "Permission denied"},
		{container + "Library/Preferences/dev.tend.x.plist", 0, false, "Permission denied"},
	} {
		must(t, os.RemoveAll(filepath.Join(home, "Library")))
		if tc.file != "" {
			file := filepath.Join(home, tc.file)
			must(t, os.MkdirAll(filepath.Dir(file), 0o755))
			must(t, os.WriteFile(file, nil, 0o600))
			must(t, os.Chmod(file, tc.mode))
		}
		s, err := macosDefault(fmt.Sprintf(`{"domain": "dev.tend.x", "key": "k", "value": 1, "user": %q, "current_host": %t}`, me, tc.host))
		must(t, err)
		c := &resource.Ctx{Context: t.Context()}
		_, exists, readErr := macosDefaultImpl{}.Read(c, s)
		deleteErr := macosDefaultImpl{}.Delete(c, s, struct{}{})
		for what, err := range map[string]error{"read": readErr, "delete": deleteErr} {
			if exists || (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%q, mode %o, current host %t: %s: exists %t, %v, want %q", tc.file, tc.mode, tc.host, what, exists, err, tc.want)
			}
		}
	}
}

// TestMacOSDefaultHidden: what defaults, plutil and head print is hidden for a
// setting with a sensitive value, in every operation, and shown for another one.
func TestMacOSDefaultHidden(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	u, err := user.Current()
	must(t, err)
	me, home, bin := u.Username, t.TempDir(), t.TempDir()
	fakeAccounts(t, map[string]string{me: home})
	onPath(t, bin)
	prefs := filepath.Join(home, "Library/Preferences")
	must(t, os.MkdirAll(prefs, 0o755))
	// The key is there. This plutil passes it on, and defaults has what it says
	// of a value in a spelling of its own.
	const (
		export  = `echo '<plist version="1.0"><dict><key>k</key><string>TOK3N</string></dict></plist>'`
		refuses = `echo TOK3N not written >&2; exit 1`
		empty   = `echo '<plist version="1.0"><dict/></plist>'`
	)
	for name, tc := range map[string]struct {
		defaults, plutil string
		locked           bool
		run              func(c *resource.Ctx, spec any) error
		hidden, shown    string // how the errors end
	}{
		"a write that fails": {`case $1 in import) ` + refuses + ` ;; *) ` + empty + ` ;; esac`, "cat", false, func(c *resource.Ctx, spec any) error {
			_, _, err := MacOSDefault.Create(c, spec)
			return err
		}, "defaults: exit status 1 (output hidden)", "defaults: exit status 1\nTOK3N not written"},
		"a removal that fails": {`case $1 in delete) ` + refuses + ` ;; *) ` + export + ` ;; esac`, "cat", false, func(c *resource.Ctx, spec any) error {
			return MacOSDefault.Delete(c, &state.Record{ID: MacOSDefault.ID(spec), Spec: json.RawMessage(`{"domain": "dev.tend.x", "key": "k", "value": "tok3n", "user": "` + me + `"}`)})
		}, "defaults: exit status 1 (output hidden)", "defaults: exit status 1\nTOK3N not written"},
		"a read that fails":   {export, refuses, false, readDefault, "plutil: exit status 1 (output hidden)", "TOK3N not written"},
		"no property list":    {export, "echo TOK3N", false, readDefault, "tend cannot read what plutil printed (output hidden)", ""},
		"a domain it may not": {empty, "cat", true, readDefault, "read the domain dev.tend.x: (output hidden). If it is a protected domain, the program that runs tend needs Full Disk Access (System Settings, Privacy & Security)", "Privacy & Security)"},
	} {
		fakeTool(t, bin, "defaults", tc.defaults)
		fakeTool(t, bin, "plutil", tc.plutil)
		file := filepath.Join(prefs, "dev.tend.x.plist")
		must(t, os.RemoveAll(file))
		if tc.locked {
			must(t, os.WriteFile(file, nil, 0))
		}
		spec, err := macosDefault(`{"domain": "dev.tend.x", "key": "k", "value": "tok3n", "user": "` + me + `"}`)
		must(t, err)
		c := &resource.Ctx{Context: t.Context(), Holds: map[string]bool{"macos_default " + MacOSDefault.ID(spec): true}}
		if err := tc.run(c, spec); err == nil || !strings.HasSuffix(err.Error(), tc.hidden) || strings.Contains(err.Error(), "TOK3N") {
			t.Errorf("%s: %v, want %s", name, err, tc.hidden)
		}
		c = &resource.Ctx{Context: t.Context()}
		if err := tc.run(c, spec); err == nil || !strings.HasSuffix(err.Error(), tc.shown) || strings.Contains(err.Error(), "hidden") {
			t.Errorf("%s, of a value that is not sensitive: %v, want %s", name, err, tc.shown)
		}
	}
}

func readDefault(c *resource.Ctx, spec any) error {
	_, _, err := MacOSDefault.Read(c, spec)
	return err
}

// TestMacOSDefaultManagedPaths: a directory that purges keeps the settings file,
// also by the spelling that it has on the disk.
func TestMacOSDefaultManagedPaths(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	fakeAccounts(t, map[string]string{"nik": home})
	onPath(t, bin)
	fakeTool(t, bin, "ioreg", `echo '      "IOPlatformUUID" = "8EC7FC87-1A46"'`)
	prefs, container := home+"/Library/Preferences/", home+"/Library/Containers/"
	must(t, os.MkdirAll(prefs, 0o755))
	must(t, os.WriteFile(prefs+"com.apple.Dock.plist", nil, 0o600))
	for spec, want := range map[string][]string{
		`"domain": "com.apple.loginwindow"`:                           {"/Library/Preferences/com.apple.loginwindow.plist"},
		`"domain": "/Library/Preferences/a/b"`:                        {"/Library/Preferences/a/b.plist"},
		`"domain": "NSGlobalDomain"`:                                  {"/Library/Preferences/.GlobalPreferences.plist"},
		`"domain": "NSGlobalDomain", "user": "nik"`:                   {prefs + ".GlobalPreferences.plist", container + ".GlobalPreferences/Data/Library/Preferences/.GlobalPreferences.plist"},
		`"domain": "com.apple.dock", "user": "nik"`:                   {prefs + "com.apple.dock.plist", prefs + "com.apple.Dock.plist", container + "com.apple.dock/Data/Library/Preferences/com.apple.dock.plist"},
		`"domain": "dev.tend.x", "user": "nik", "current_host": true`: {prefs + "ByHost/dev.tend.x.8EC7FC87-1A46.plist", container + "dev.tend.x/Data/Library/Preferences/ByHost/dev.tend.x.8EC7FC87-1A46.plist"},
		`"domain": "dev.tend.x", "user": "tend-nobody"`:               nil,
	} {
		s, err := macosDefault(`{` + spec + `, "key": "k", "value": 1}`)
		must(t, err)
		got, err := MacOSDefault.ManagedPaths(&resource.Ctx{Context: t.Context()}, s)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q (%v)", spec, got, want, err)
		}
	}
}
