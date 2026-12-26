package resource

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSameName(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"f", "f", true}, {"README", "readme", true}, {"é", "e\u0301", true}, {"É", "e\u0301", true},
		{"straße", "STRASSE", true}, {"ﬁ", "FI", true}, {"ς", "Σ", true}, {"ı", "I", false},
		{"f", "g", false}, {"e", "é", false}, {"a b", "ab", false},
	} {
		if got := SameName(c.a, c.b); got != c.same {
			t.Errorf("%q, %q: %v", c.a, c.b, got)
		}
		// The disk agrees.
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, c.a), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(dir, c.b)); (err == nil) != c.same {
			t.Errorf("%q, %q on disk: %v", c.a, c.b, err)
		}
		if got, want := OnDisk(unix.AT_FDCWD, filepath.Join(dir, c.b)), c.a; c.same && got != want || !c.same && got != c.b {
			t.Errorf("OnDisk(%q) with %q there: %q", c.b, c.a, got)
		}
	}
}

func TestNamesOnDisk(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(p string) string { return filepath.Join(dir, p) }
	for _, d := range []string{"App/Café", "Links"} {
		if err := os.MkdirAll(at(d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(at("App/Café/Conf"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(at("app"), at("Links/ToApp")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"app/cafe\u0301/conf":         "App/Café/Conf",
		"APP/CAFÉ":                    "App/Café",
		"links/toapp":                 "Links/ToApp",
		"links/toapp/café/CONF":       "App/Café/Conf",
		"app/New/Conf":                "App/New/Conf", // as written, for what is not there
		"links/TOAPP/../app/café/new": "App/Café/new",
	} {
		if got := RealEntry(dir + "/" + path); got != at(want) {
			t.Errorf("RealEntry(%s) = %s, want %s", path, got, at(want))
		}
	}
	if got := RealFile(at("links/toapp")); got != at("App") {
		t.Errorf("RealFile: %s", got)
	}
	if got := Links(at("links/toapp/x")); !slices.Equal(got, []string{at("Links/ToApp")}) {
		t.Errorf("Links: %v", got)
	}
	if !SamePath(at("New/É"), at("new/e\u0301")) || SamePath(at("New/a"), at("New/b")) || SamePath("/a", "/a/b") || PathKey("/") != "/" {
		t.Error("SamePath")
	}
	for path, want := range map[string]string{"/": "/", "/PRIVATE/ETC": "/private/etc", "/etc/Hosts": "/private/etc/hosts", "/SYSTEM/x": "/System/x"} {
		if got := RealEntry(path); got != want {
			t.Errorf("RealEntry(%s) = %s, want %s", path, got, want)
		}
	}
}
