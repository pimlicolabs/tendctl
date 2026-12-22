package resource

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRealPaths(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"usr/bin", "etc/av", "srv/a/b"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"bin":      "usr/bin",
		"abs":      root + "/bin",
		"etc/on":   "av/x",
		"srv/deep": "a/b",
		// Up from where deep leads, not from where it is.
		"srv/up":     "deep/../f",
		"etc/onward": "../srv/deep/../../../etc/on",
		"loop":       "loop",
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ path, entry, file string }{
		{"/usr/bin/x", "/usr/bin/x", "/usr/bin/x"},
		{"/bin/x", "/usr/bin/x", "/usr/bin/x"},
		{"/abs/new/x", "/usr/bin/new/x", "/usr/bin/new/x"},
		{"/bin", "/bin", "/usr/bin"},
		{"/etc/on", "/etc/on", "/etc/av/x"},
		{"/etc/onward", "/etc/onward", "/etc/av/x"},
		{"/srv/up", "/srv/up", "/srv/a/f"},
		{"/srv/deep/..", "/srv/a", "/srv/a"},
		{"/new/dir/x", "/new/dir/x", "/new/dir/x"},
		{"/loop", "/loop", "/loop"},
		{"/loop/x", "/loop/x", "/loop/x"},
	} {
		if got := strings.TrimPrefix(RealEntry(root+tc.path), root); got != tc.entry {
			t.Errorf("RealEntry(%s) = %s, want %s", tc.path, got, tc.entry)
		}
		if got := strings.TrimPrefix(RealFile(root+tc.path), root); got != tc.file {
			t.Errorf("RealFile(%s) = %s, want %s", tc.path, got, tc.file)
		}
	}
	var links []string
	for _, l := range Links(root + "/etc/onward") {
		links = append(links, strings.TrimPrefix(l, root))
	}
	if got := strings.Join(links, " "); got != "/etc/onward /srv/deep /etc/on" {
		t.Errorf("Links = %s", got)
	}
	if got := RealEntry("/"); got != "/" {
		t.Errorf("RealEntry(/) = %s", got)
	}
}
