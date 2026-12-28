package resources

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// A preview shows no change to a file whose attribute is ignored, and says
// nothing of its content being hidden, but shows it when another attribute is.
func TestPreviewLeavesOutIgnored(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	fstabAt(t, filepath.Join(dir, "fstab"))
	for p, content := range map[string]string{path: "by hand\n", fstabPath: "# by hand\n"} {
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	yes := true
	type preview struct {
		typ         *resource.Type
		spec        any
		attr, other string
		hidden      bool
	}
	previews := []preview{
		{File, &FileSpec{Path: path, Content: "wanted\n"}, "sha256", "mode", false},
		{File, &FileSpec{Path: path, Content: "wanted\n", Sensitive: true}, "sha256", "mode", true},
		{Mount, &MountSpec{Path: "/mnt/x", Source: "tmpfs", FSType: "tmpfs", Options: []string{"defaults"}}, "fstab", "mounted", false},
		{SwapFile, &SwapFileSpec{Path: "/swapfile", Size: "1G"}, "fstab", "active", false},
	}
	// These write below /etc, by the host's family of Linux.
	if o, err := facts.ReadOS(); err == nil && (o.Family == "debian" || o.Family == "rhel") {
		previews = append(previews,
			preview{SupervisorProgram, &SupervisorProgramSpec{Name: "tend-preview", Command: "sleep 1", Running: &yes}, "config_sha256", "running", false},
			preview{DnfRepository, &DnfRepositorySpec{Name: "tend-preview", URL: "https://example.com", Enabled: &yes}, "repo_sha256", "trusted", false})
	}
	for _, p := range previews {
		for _, tc := range []struct {
			ignored map[string]any
			shown   bool
		}{
			{nil, true},
			{map[string]any{p.other: nil}, true},
			{map[string]any{p.attr: "x"}, false},
			{map[string]any{p.attr: "x", p.other: nil}, false},
		} {
			got, err := p.typ.Preview(&resource.Ctx{Context: context.Background(), Ignored: tc.ignored}, p.spec)
			if err != nil {
				t.Fatalf("%s: %v", p.typ.Name, err)
			}
			if (got.TextDiff != "") != (tc.shown && !p.hidden) || got.Sensitive != (tc.shown && p.hidden) {
				t.Errorf("%s, ignoring %v: %+v", p.typ.Name, tc.ignored, got)
			}
		}
	}
	// Each of the two files a hosts_entry edits has an attribute of its own.
	for _, attr := range []string{"lines", "template_lines"} {
		c := &resource.Ctx{Context: context.Background(), Ignored: map[string]any{"lines": nil}}
		got, err := namesPreview(c, path, attr, hrule(t, "192.0.2.1", "preview.tend.test"), false)
		if err != nil || (got.TextDiff != "") != (attr != "lines") {
			t.Errorf("hosts_entry, %s with lines ignored: %+v, %v", attr, got, err)
		}
	}
}

// The preview of a type that edits part of a file says whether that file is there:
// the lines of a new one, and the whole of a file, are in the config.
func TestPreviewOfAPart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	fstabAt(t, path)
	line, err := decodeFileLine(t, `{"path":"`+path+`","line":"new","create":true}`)
	if err != nil {
		t.Fatal(err)
	}
	c := &resource.Ctx{Context: context.Background()}
	of := func(typ *resource.Type, spec any) func() (resource.Preview, error) {
		return func() (resource.Preview, error) { return typ.Preview(c, spec) }
	}
	previews := []struct {
		name string
		// part is set for the types that edit part of a file, and made for those
		// that make a missing one.
		part, made bool
		preview    func() (resource.Preview, error)
	}{
		{"file", false, true, of(File, &FileSpec{Path: path, Content: "new\n"})},
		{"file_line", true, true, of(FileLine, line)},
		{"file_block", true, true, of(FileBlock, blockOf(t, path, "new", "", ""))},
		{"file_replace", true, false, of(FileReplace, mustFileReplace(t, `{"path":"`+path+`","regexp":"^old$","replacement":"new"}`))},
		{"mount", true, true, of(Mount, &MountSpec{Path: "/mnt/x", Source: "tmpfs", FSType: "tmpfs", Options: []string{"defaults"}})},
		{"swap_file", true, true, of(SwapFile, &SwapFileSpec{Path: "/swapfile", Size: "1G"})},
		{"hosts_entry", true, true, func() (resource.Preview, error) {
			return namesPreview(c, path, "lines", hrule(t, "192.0.2.1", "preview.tend.test"), false)
		}},
	}
	for _, there := range []bool{false, true} {
		if there {
			if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for _, p := range previews {
			got, err := p.preview()
			if err != nil || (got.TextDiff != "") != (there || p.made) || got.Edits != (there && p.part) {
				t.Errorf("%s, the file there %v: %+v, %v", p.name, there, got, err)
			}
		}
	}
}
