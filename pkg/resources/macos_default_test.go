package resources

import (
	"encoding/json"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"

	lib "howett.net/plist"

	"github.com/pimlicolabs/tendctl/pkg/resource"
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
		`{"domain": "/Library/Preferences/a/b", "key": "k", "value": ""}`:                                         {"/Library/Preferences/a/b: k", "export /Library/Preferences/a/b -"},
		`{"domain": "NSGlobalDomain", "key": "k", "value": ""}`:                                                   {"NSGlobalDomain: k", "export /Library/Preferences/.GlobalPreferences -"},
		`{"domain": "/Library/Preferences/.GlobalPreferences", "key": "k", "value": ""}`:                          {"NSGlobalDomain: k", "export /Library/Preferences/.GlobalPreferences -"},
		`{"domain": "Apple Global Domain", "key": "k", "value": "", "user": "nik"}`:                               {"NSGlobalDomain: k (user nik)", "export NSGlobalDomain -"},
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
		v, exists, err := defaultIn(domain, key)
		if err != nil || !exists {
			t.Errorf("%s: %v %v", key, exists, err)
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
	if v, exists, err := defaultIn(domain, "Bool"); err != nil || exists {
		t.Errorf("a key that is not there: %v %v %v", v, exists, err)
	}
	if _, _, err := defaultIn([]byte("nonsense"), "k"); err == nil {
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
