package resources

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func TestGoPackageSpecNormalize(t *testing.T) {
	for _, tc := range []struct {
		in   GoPackageSpec
		want GoPackageSpec
	}{
		{GoPackageSpec{Package: "golang.org/x/tools/gopls"}, GoPackageSpec{Package: "golang.org/x/tools/gopls"}},
		{
			GoPackageSpec{Package: "github.com/golang-migrate/migrate/v4/cmd/migrate", Version: "v4.18.3", Tags: []string{"postgres", "mysql"}, User: "dev"},
			GoPackageSpec{Package: "github.com/golang-migrate/migrate/v4/cmd/migrate", Version: "v4.18.3", Tags: []string{"mysql", "postgres"}, User: "dev"},
		},
		{GoPackageSpec{Package: "gopkg.in/yaml.v3"}, GoPackageSpec{Package: "gopkg.in/yaml.v3"}},
		{GoPackageSpec{Package: "example.com/Tool/cmd/X_y~z+"}, GoPackageSpec{Package: "example.com/Tool/cmd/X_y~z+"}},
		{GoPackageSpec{Package: "example.com", Version: "v1.0.0-rc.1"}, GoPackageSpec{Package: "example.com", Version: "v1.0.0-rc.1"}},
		{GoPackageSpec{Package: "example.com/x", Version: "v2.0.0+incompatible"}, GoPackageSpec{Package: "example.com/x", Version: "v2.0.0+incompatible"}},
		{GoPackageSpec{Package: "example.com/x", Version: "v0.0.0-20240101000000-abcdefabcdef"}, GoPackageSpec{Package: "example.com/x", Version: "v0.0.0-20240101000000-abcdefabcdef"}},
		// [] is set, to none: not unset.
		{GoPackageSpec{Package: "example.com/x", Tags: []string{}}, GoPackageSpec{Package: "example.com/x", Tags: []string{}}},
		{GoPackageSpec{Package: "example.com/x", Tags: []string{"b.1", "A_2"}}, GoPackageSpec{Package: "example.com/x", Tags: []string{"A_2", "b.1"}}},
	} {
		s := tc.in
		if err := s.Normalize(); err != nil {
			t.Errorf("%+v: %v", tc.in, err)
			continue
		}
		if s.Package != tc.want.Package || s.Version != tc.want.Version || !slices.Equal(s.Tags, tc.want.Tags) || (s.Tags == nil) != (tc.want.Tags == nil) || s.User != tc.want.User {
			t.Errorf("%#v: got %#v, want %#v", tc.in, s, tc.want)
		}
	}

	notPackage := func(p string) string {
		return "package " + strconv.Quote(p) + ` must be the path of a package in a module, such as "golang.org/x/tools/gopls": not a pattern (...), a local path or a standard-library command`
	}
	notVersion := func(v string) string {
		return "version " + strconv.Quote(v) + ` must be one exact version, such as "v1.2.3" or a pseudo-version: not a query such as "v1.2" or "latest", a branch or a commit`
	}
	rejected := map[string]GoPackageSpec{
		`package "golang.org/x/tools/gopls@v0.20.0" must be a package path: put the version in version`:      {Package: "golang.org/x/tools/gopls@v0.20.0"},
		`package "example.com/x@latest" must be a package path: put the version in version`:                  {Package: "example.com/x@latest"},
		`version "1.2.3" must be one exact version: write it with its v: "v1.2.3"`:                           {Package: "example.com/x", Version: "1.2.3"},
		`version "2.0.0+incompatible" must be one exact version: write it with its v: "v2.0.0+incompatible"`: {Package: "example.com/x", Version: "2.0.0+incompatible"},
		`tag "a,b" must be one build tag: letters, digits, "_" and "."`:                                      {Package: "example.com/x", Tags: []string{"a,b"}},
		`tag "a b" must be one build tag: letters, digits, "_" and "."`:                                      {Package: "example.com/x", Tags: []string{"a b"}},
		`tag "a-b" must be one build tag: letters, digits, "_" and "."`:                                      {Package: "example.com/x", Tags: []string{"a-b"}},
		`tag "" must be one build tag: letters, digits, "_" and "."`:                                         {Package: "example.com/x", Tags: []string{""}},
		`tag "pg" is listed twice`: {Package: "example.com/x", Tags: []string{"pg", "x", "pg"}},
		`tag "fips140v1.26" is the one go adds for GOFIPS140: set GOFIPS140 in the go configuration instead (go env -w)`: {Package: "example.com/x", Tags: []string{"fips140v1.26"}},
		`user "-dev" must be a user or group name`: {Package: "example.com/x", User: "-dev"},
		`user "1234" must be a user or group name`: {Package: "example.com/x", User: "1234"},
	}
	for _, p := range []string{"", "golang.org/x/tools/...", "golang.org/x/tools/cmd/...", "example.com/...x", "cmd/...", "a b.com/x",
		"example.com/x;rm", "example.com/x$y", "example.com/x y", "/example.com/x", "./x", "../x", "-x.com/y", "example.com//x",
		"example.com/x/", "GitHub.com/x", "cmd/gofmt", "fmt", "net/http", "example.com/./x", "example.com/x/..", "é.com/x"} {
		rejected[notPackage(p)] = GoPackageSpec{Package: p}
	}
	for _, v := range []string{"latest", "master", "abcdef1234567", "v1.2", "v1", ">=v1.0.0", "v1.2.3+meta", "v01.2.3", "v1.2.3 ", "1.2"} {
		rejected[notVersion(v)] = GoPackageSpec{Package: "example.com/x", Version: v}
	}
	for msg, s := range rejected {
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("%+v: got %v, want %s", s, err, msg)
		}
	}
}

// TestGoPackageEmptyTags: tags = [] (none) and tags unset (the go
// configuration's) reach the resource apart through the JSON that carries
// a spec from the config to the plan and into state.
func TestGoPackageEmptyTags(t *testing.T) {
	for _, tags := range [][]string{nil, {}, {"pg"}} {
		// As the config does: the spec as decoded, then as normalized.
		raw, err := json.Marshal(GoPackageSpec{Package: "example.com/x", Tags: tags})
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			spec, err := GoPackage.Decode(raw)
			if err != nil {
				t.Fatal(err)
			}
			s := spec.(*GoPackageSpec)
			if !slices.Equal(s.Tags, tags) || (s.Tags == nil) != (tags == nil) {
				t.Fatalf("tags %#v: decoded %#v from %s", tags, s.Tags, raw)
			}
			if raw, err = json.Marshal(s); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestGoExe(t *testing.T) {
	for p, want := range map[string]string{
		"golang.org/x/tools/gopls":                         "gopls",
		"github.com/golang-migrate/migrate/v4/cmd/migrate": "migrate",
		"example.com/bar/v2":                               "bar",
		"example.com/bar/v10":                              "bar",
		"example.com/bar/v1":                               "v1",
		"example.com/bar/v0":                               "v0",
		"example.com/bar/v02":                              "v02",
		"example.com/bar/v2x":                              "v2x",
		"example.com/bar/v":                                "v",
		"gopkg.in/yaml.v3":                                 "yaml.v3",
		"example.com":                                      "example.com",
		"example.com/v2":                                   "example.com",
		"mvdan.cc/gofumpt":                                 "gofumpt",
	} {
		if got := goExe(p); got != want {
			t.Errorf("goExe(%q) = %q, want %q", p, got, want)
		}
	}
}

func TestGoPackageID(t *testing.T) {
	for _, tc := range []struct {
		s    GoPackageSpec
		want string
	}{
		{GoPackageSpec{Package: "golang.org/x/tools/gopls"}, "gopls"},
		{GoPackageSpec{Package: "github.com/golang-migrate/migrate/v4/cmd/migrate", User: "dev"}, "migrate (user dev)"},
		{GoPackageSpec{Package: "example.com/hello/v2", Version: "v2.0.0"}, "hello"},
	} {
		if got := (goPackageImpl{}).ID(&tc.s); got != tc.want {
			t.Errorf("ID(%+v) = %q, want %q", tc.s, got, tc.want)
		}
	}
}

func TestGoTarget(t *testing.T) {
	const pkg = "example.com/hello"
	at := func(v string, tags ...string) *goProgram {
		return &goProgram{Package: pkg, Version: v, Tags: tags}
	}
	for _, tc := range []struct {
		name                  string
		s                     GoPackageSpec
		installed             *goProgram
		keepVersion, keepTags bool
		want                  goBuild
	}{
		{"nothing, unpinned", GoPackageSpec{Package: pkg}, nil, false, false, goBuild{Version: "latest"}},
		{"nothing, pinned", GoPackageSpec{Package: pkg, Version: "v1.0.0", Tags: []string{"pg"}}, nil, false, false, goBuild{Version: "v1.0.0", Tags: []string{"pg"}}},
		{"unpinned keeps the version", GoPackageSpec{Package: pkg, Tags: []string{"pg"}}, at("v1.0.0"), false, false, goBuild{Version: "v1.0.0", Tags: []string{"pg"}}},
		{"pinned changes it", GoPackageSpec{Package: pkg, Version: "v1.1.0"}, at("v1.0.0"), false, false, goBuild{Version: "v1.1.0"}},
		{"an ignored version is kept", GoPackageSpec{Package: pkg, Version: "v1.1.0", Tags: []string{"pg"}}, at("v1.0.0"), true, false, goBuild{Version: "v1.0.0", Tags: []string{"pg"}}},
		{"ignored tags are kept", GoPackageSpec{Package: pkg, Version: "v1.1.0", Tags: []string{"pg"}}, at("v1.0.0", "a", "b"), false, true, goBuild{Version: "v1.1.0", Tags: []string{"a", "b"}}},
		{"ignored tags, none installed: none, given to go", GoPackageSpec{Package: pkg, Tags: []string{"pg"}}, at("v1.0.0"), false, true, goBuild{Version: "v1.0.0", Tags: []string{}}},
		{"tags not set: the go configuration's", GoPackageSpec{Package: pkg}, at("v1.0.0", "a"), true, true, goBuild{Version: "v1.0.0"}},
		{"tags = []: none, given to go", GoPackageSpec{Package: pkg, Tags: []string{}}, at("v1.0.0", "a"), true, false, goBuild{Version: "v1.0.0", Tags: []string{}}},
		{"a trigger rebuilds as installed", GoPackageSpec{Package: pkg, Version: "v1.1.0", Tags: []string{"pg"}}, at("v1.0.0", "pg"), true, true, goBuild{Version: "v1.0.0", Tags: []string{"pg"}}},
		{"pseudo-version kept", GoPackageSpec{Package: pkg}, at("v0.0.0-20240101000000-abcdefabcdef"), false, false, goBuild{Version: "v0.0.0-20240101000000-abcdefabcdef"}},
		{"+incompatible kept", GoPackageSpec{Package: pkg}, at("v2.0.0+incompatible"), false, false, goBuild{Version: "v2.0.0+incompatible"}},
		{"(devel): latest", GoPackageSpec{Package: pkg}, at("(devel)"), true, true, goBuild{Version: "latest"}},
		{"(devel), pinned", GoPackageSpec{Package: pkg, Version: "v1.0.0"}, at("(devel)"), true, true, goBuild{Version: "v1.0.0"}},
		{"a dirty build: latest", GoPackageSpec{Package: pkg}, at("v1.0.0+dirty"), false, false, goBuild{Version: "latest"}},
		{"another package", GoPackageSpec{Package: pkg + "/v2", Tags: []string{"pg"}}, at("v1.0.0", "x"), true, true, goBuild{Version: "latest", Tags: []string{"pg"}}},
		{"not a Go program", GoPackageSpec{Package: pkg}, &goProgram{Package: notGoProgram}, true, true, goBuild{Version: "latest"}},
	} {
		got := goTarget(&tc.s, tc.installed, tc.keepVersion, tc.keepTags)
		// Nil tags are the go configuration's; empty ones are none.
		if got.Version != tc.want.Version || !slices.Equal(got.Tags, tc.want.Tags) || (got.Tags == nil) != (tc.want.Tags == nil) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestGoInstallArgs(t *testing.T) {
	if got := goInstallArgs("example.com/hello", goBuild{Version: "latest"}); !slices.Equal(got, []string{"install", "example.com/hello@latest"}) {
		t.Errorf("got %q", got)
	}
	if got := goInstallArgs("example.com/m/v4/cmd/m", goBuild{Version: "v4.18.3", Tags: []string{"mysql", "postgres"}}); !slices.Equal(got, []string{"install", "-tags=mysql,postgres", "example.com/m/v4/cmd/m@v4.18.3"}) {
		t.Errorf("got %q", got)
	}
	// No tags, given: they replace those of GOFLAGS in the go configuration.
	if got := goInstallArgs("example.com/hello", goBuild{Version: "v1.0.0", Tags: []string{}}); !slices.Equal(got, []string{"install", "-tags=", "example.com/hello@v1.0.0"}) {
		t.Errorf("got %q", got)
	}
}

func TestGoCheckBuilt(t *testing.T) {
	const pkg = "example.com/hello"
	for _, tc := range []struct {
		b    goBuild
		p    goProgram
		want string
	}{
		{goBuild{Version: "latest"}, goProgram{Package: pkg, Version: "v1.1.0"}, ""},
		{goBuild{Version: "v1.0.0", Tags: []string{"pg"}}, goProgram{Package: pkg, Version: "v1.0.0", Tags: []string{"pg"}}, ""},
		{goBuild{Version: "latest"}, goProgram{Package: notGoProgram}, "go install built (not a Go program), not example.com/hello"},
		{goBuild{Version: "latest"}, goProgram{Package: "example.com/other"}, "go install built example.com/other, not example.com/hello"},
		{goBuild{Version: "v2.0.0"}, goProgram{Package: pkg, Version: "v2.0.0+incompatible"}, "go installed example.com/hello@v2.0.0+incompatible, not v2.0.0: write version as the program records it"},
		{goBuild{Version: "latest", Tags: []string{"a", "b"}}, goProgram{Package: pkg, Version: "v1.0.0", Tags: []string{"a"}}, "go built example.com/hello with tags [a], not [a,b]"},
		// Tags left to the go configuration, such as GOFLAGS=-tags=netgo:
		// any. Tags given, none included: exactly those.
		{goBuild{Version: "v1.0.0"}, goProgram{Package: pkg, Version: "v1.0.0", Tags: []string{"netgo"}}, ""},
		{goBuild{Version: "v1.0.0", Tags: []string{}}, goProgram{Package: pkg, Version: "v1.0.0"}, ""},
		{goBuild{Version: "v1.0.0", Tags: []string{}}, goProgram{Package: pkg, Version: "v1.0.0", Tags: []string{"netgo"}}, "go built example.com/hello with tags [netgo], not []"},
	} {
		err := goCheckBuilt(pkg, tc.b, tc.p)
		if got := goErr(err); got != tc.want {
			t.Errorf("goCheckBuilt(%+v, %+v) = %q, want %q", tc.b, tc.p, got, tc.want)
		}
	}
}

func goErr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestGoProgramOf(t *testing.T) {
	bi := &debug.BuildInfo{
		Path: "example.com/m/v4/cmd/m",
		Main: debug.Module{Path: "example.com/m/v4", Version: "v4.18.3"},
		Settings: []debug.BuildSetting{
			{Key: "-buildmode", Value: "exe"},
			{Key: "-tags", Value: "postgres,fips140v1.26,mysql"},
			{Key: "CGO_ENABLED", Value: "0"},
		},
	}
	p := goProgramOf(bi)
	if p.Package != "example.com/m/v4/cmd/m" || p.Version != "v4.18.3" || !slices.Equal(p.Tags, []string{"mysql", "postgres"}) {
		t.Errorf("got %+v", p)
	}
	bi.Settings = nil
	if p := goProgramOf(bi); p.Tags != nil {
		t.Errorf("no tags: got %+v", p)
	}
	// Red Hat's go: GOFIPS140=v1.26.0 adds its tag to every build.
	bi.Settings = []debug.BuildSetting{{Key: "-tags", Value: "fips140v1.26"}, {Key: "GOFIPS140", Value: "v1.26.0"}}
	if p := goProgramOf(bi); p.Tags != nil {
		t.Errorf("the FIPS tag alone: got %+v", p)
	}
}

// goTestProgram is the running test binary, a Go program: its package and
// path.
func goTestProgram(t *testing.T) (pkg, path string) {
	t.Helper()
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		t.Skip("no build info")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return bi.Path, exe
}

func TestReadGoProgram(t *testing.T) {
	pkg, exe := goTestProgram(t)
	f, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if p := readGoProgram(f); p.Package != pkg || p.Package == "" || p.Version == "" {
		t.Errorf("test binary: got %+v, want %s", p, pkg)
	}
	for name, content := range map[string]string{"script": "#!/bin/sh\necho hi\n", "empty": "", "elf-ish": "\x7fELF garbage"} {
		if p := readGoProgram(strings.NewReader(content)); p.Package != notGoProgram || p.Version != "" || p.Tags != nil {
			t.Errorf("%s: got %+v", name, p)
		}
	}
}

// goFakeUser puts a getent on PATH that gives name the home and the uid and
// gid of the user running the test, so that tend's commands run as them
// without switching, and files they get are theirs.
func goFakeUser(t *testing.T, name, home string) {
	t.Helper()
	dir := t.TempDir()
	entry := name + ":x:" + strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()) + "::" + home + ":/bin/sh"
	fakeTool(t, dir, "getent", "[ \"$1\" = passwd ] && [ \"$2\" = "+name+" ] || exit 2\necho '"+entry+"'\n")
	onPath(t, dir)
}

// goCurrentUser is the name of the user running the test.
func goCurrentUser(t *testing.T) string {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	return u.Username
}

func TestGoPackageRead(t *testing.T) {
	pkg, exe := goTestProgram(t)
	name := goCurrentUser(t)
	home := t.TempDir()
	goFakeUser(t, name, home)
	c := &resource.Ctx{Context: context.Background()}
	s := &GoPackageSpec{Package: pkg, User: name}
	read := func() (goObserved, bool, error) { return goPackageImpl{}.Read(c, s) }
	bin := filepath.Join(home, ".local/bin")
	prog := filepath.Join(bin, goExe(pkg))

	// Nothing there, also without ~/.local/bin, or with a file on the way.
	if _, ok, err := read(); ok || err != nil {
		t.Fatalf("no ~/.local/bin: %v, %v", ok, err)
	}
	mustWrite(t, filepath.Join(home, ".local"), "a file", 0o644)
	if _, ok, err := read(); ok || err != nil {
		t.Fatalf("~/.local a file: %v, %v", ok, err)
	}
	os.Remove(filepath.Join(home, ".local"))
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := read(); ok || err != nil {
		t.Fatalf("no program: %v, %v", ok, err)
	}

	// The test binary: its package; its version and tags only when the
	// spec sets them.
	goCopyFile(t, exe, prog)
	if o, ok, err := read(); !ok || err != nil || o.Package != pkg || o.Version != "" || o.Tags != nil {
		t.Fatalf("program: %+v, %v, %v", o, ok, err)
	}
	s.Version, s.Tags = "v1.0.0", []string{"pg"}
	if o, ok, err := read(); !ok || err != nil || o.Package != pkg || o.Version == "" || o.Version == "v1.0.0" || o.Tags != nil {
		t.Fatalf("pinned: %+v, %v, %v", o, ok, err)
	}
	s.Version, s.Tags = "", nil

	// Through a link inside the home.
	if err := os.Rename(bin, filepath.Join(home, "bin2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../bin2", bin); err != nil {
		t.Fatal(err)
	}
	if o, ok, err := read(); !ok || err != nil || o.Package != pkg {
		t.Fatalf("linked bin: %+v, %v, %v", o, ok, err)
	}

	// A link leading out of the home is an error.
	os.Remove(bin)
	if err := os.Symlink(filepath.Join(home, "bin2"), bin); err != nil {
		t.Fatal(err)
	}
	if _, _, err := read(); err == nil || !strings.Contains(err.Error(), "leads outside "+home) {
		t.Fatalf("absolute link: %v", err)
	}
	os.Remove(bin)
	if err := os.Rename(filepath.Join(home, "bin2"), bin); err != nil {
		t.Fatal(err)
	}

	// A script is no Go program.
	mustWrite(t, prog, "#!/bin/sh\n", 0o755)
	if o, ok, err := read(); !ok || err != nil || o.Package != notGoProgram {
		t.Fatalf("script: %+v, %v, %v", o, ok, err)
	}

	// A link, a directory, a FIFO: errors.
	notRegular := prog + " is not a regular file: go_package manages the program go install writes there"
	os.Remove(prog)
	if err := os.Symlink(exe, prog); err != nil {
		t.Fatal(err)
	}
	if _, _, err := read(); goErr(err) != notRegular {
		t.Errorf("link: %v", err)
	}
	os.Remove(prog)
	if err := os.Mkdir(prog, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := read(); goErr(err) != notRegular {
		t.Errorf("directory: %v", err)
	}
	os.Remove(prog)
	if err := syscall.Mkfifo(prog, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := read(); goErr(err) != notRegular {
		t.Errorf("FIFO: %v", err)
	}
	os.Remove(prog)

	// A user who does not exist, or whose home is gone: absent.
	s.User = "tend-nobody"
	if _, ok, err := read(); ok || err != nil {
		t.Errorf("missing user: %v, %v", ok, err)
	}
	s.User = name
	os.RemoveAll(home)
	if _, ok, err := read(); ok || err != nil {
		t.Errorf("missing home: %v, %v", ok, err)
	}
}

func goCopyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestGoPackageManagedPaths(t *testing.T) {
	home := t.TempDir()
	fakeAccounts(t, map[string]string{"dev": home + "/", "rel": "home/rel"})
	c := &resource.Ctx{Context: context.Background()}
	for _, tc := range []struct {
		s    GoPackageSpec
		want []string
	}{
		{GoPackageSpec{Package: "golang.org/x/tools/gopls"}, []string{"/usr/local/bin/gopls"}},
		{GoPackageSpec{Package: "example.com/hello/v2", User: "dev"}, []string{home + "/.local/bin/hello"}},
		{GoPackageSpec{Package: "example.com/hello", User: "rel"}, nil},
		{GoPackageSpec{Package: "example.com/hello", User: "tend-nobody"}, nil},
	} {
		got, err := goPackageImpl{}.ManagedPaths(c, &tc.s)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%+v: got %q, %v; want %q", tc.s, got, err, tc.want)
		}
	}
}

func TestPlaceIn(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".local/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	src := filepath.Join(t.TempDir(), "src")
	mustWrite(t, src, "new program", 0o600)
	place := func(name string, like string, mtime time.Time) (bool, error) {
		f, err := os.Open(src)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		return placeIn(r, name, f, os.Getuid(), os.Getgid(), 0o755, like, mtime)
	}
	prog := filepath.Join(home, ".local/bin/x")

	// A new file: the content, with the mode given, and no temporary file
	// left.
	if created, err := place(".local/bin/x", "", time.Time{}); err != nil || !created {
		t.Fatal(created, err)
	}
	goCheckFile(t, prog, "new program", 0o755)
	if entries, _ := os.ReadDir(filepath.Join(home, ".local/bin")); len(entries) != 1 {
		t.Errorf("entries: %v", entries)
	}

	// A replaced file: a new inode, so a program running from the old one
	// runs on; an mtime given is set.
	old, err := os.Open(prog)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	mustWrite(t, src, "newer program", 0o600)
	mtime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if created, err := place(".local/bin/x", "", mtime); err != nil || created {
		t.Fatal(created, err)
	}
	goCheckFile(t, prog, "newer program", 0o755)
	if b, _ := os.ReadFile("/proc/self/fd/" + strconv.Itoa(int(old.Fd()))); string(b) != "new program" {
		t.Errorf("old inode: %q", b)
	}
	if fi, _ := os.Stat(prog); !fi.ModTime().Equal(mtime) {
		t.Errorf("mtime %v", fi.ModTime())
	}

	// A link at the name is replaced, not followed.
	target := filepath.Join(home, "target")
	mustWrite(t, target, "target", 0o644)
	if err := os.Symlink("../../target", filepath.Join(home, ".local/bin/link")); err != nil {
		t.Fatal(err)
	}
	if created, err := place(".local/bin/link", "", time.Time{}); err != nil || !created {
		t.Fatal(created, err)
	}
	goCheckFile(t, filepath.Join(home, ".local/bin/link"), "newer program", 0o755)
	goCheckFile(t, target, "target", 0o644)

	// A directory on the way that leads out of the home is refused.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, "out")); err != nil {
		t.Fatal(err)
	}
	if _, err := place("out/x", "", time.Time{}); err == nil || !strings.Contains(err.Error(), "leads outside "+home) {
		t.Errorf("leading out: %v", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("wrote outside: %v", entries)
	}
}

func goCheckFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != content || fi.Mode() != mode {
		t.Errorf("%s: %q %v, want %q %v", path, b, fi.Mode(), content, mode)
	}
}

func TestRestoreIn(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".local/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	prog := filepath.Join(home, ".local/bin/x")
	mustWrite(t, prog, "tend's build", 0o755)
	backup := filepath.Join(t.TempDir(), "backup")
	mustWrite(t, backup, "#!/bin/sh\necho original\n", 0o700)
	mtime := time.Date(2021, 5, 6, 7, 8, 9, 0, time.UTC)
	if err := os.Chtimes(backup, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := restoreIn(r, ".local/bin/x", backup); err != nil {
		t.Fatal(err)
	}
	goCheckFile(t, prog, "#!/bin/sh\necho original\n", 0o700)
	if fi, _ := os.Stat(prog); !fi.ModTime().Equal(mtime) {
		t.Errorf("mtime %v", fi.ModTime())
	}
	if _, err := os.Lstat(backup); !os.IsNotExist(err) {
		t.Errorf("backup left: %v", err)
	}
	// Again: the backup is restored already.
	if err := restoreIn(r, ".local/bin/x", backup); err != nil {
		t.Fatal(err)
	}
	goCheckFile(t, prog, "#!/bin/sh\necho original\n", 0o700)
}

// goFakeGo puts a go on PATH that logs its arguments and copies the program
// at prog into $GOBIN as exe, or fails when dir/fail exists.
func goFakeGo(t *testing.T, prog, exe string) (dir, argsLog string) {
	t.Helper()
	dir = t.TempDir()
	argsLog = fakeTool(t, dir, "go", "if [ -e "+dir+"/fail ]; then echo 'go: boom' >&2; exit 1; fi\ncp "+prog+" \"$GOBIN/"+exe+"\"\n")
	onPath(t, dir)
	return dir, argsLog
}

// TestGoPackageInstallAndRemove runs Create, Update, Trigger and Delete for
// a user, the user running the test, with a go that copies the test binary
// in place of a build.
func TestGoPackageInstallAndRemove(t *testing.T) {
	// The agent's TMPDIR may be closed to the user who builds, such as
	// pam_tmpdir's /tmp/user/0: the build does not use it.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "closed"))
	pkg, exe := goTestProgram(t)
	name := goCurrentUser(t)
	home := t.TempDir()
	goFakeUser(t, name, home)
	dir, argsLog := goFakeGo(t, exe, goExe(pkg))
	var logs []string
	c := &resource.Ctx{Context: context.Background(), BackupDir: filepath.Join(t.TempDir(), "backups"), Log: func(m string) { logs = append(logs, m) }}
	s := &GoPackageSpec{Package: pkg, User: name}
	g := goPackageImpl{}
	prog := filepath.Join(home, ".local/bin", goExe(pkg))
	want, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	isProgram := func() bool {
		b, err := os.ReadFile(prog)
		return err == nil && bytes.Equal(b, want)
	}

	// Created, with ~/.local/bin: the build, 0755, the user's; no undo data.
	d, err := g.Create(c, s, nil)
	if err != nil || d.Backup != "" || !isProgram() {
		t.Fatalf("create: %+v, %v", d, err)
	}
	if fi, _ := os.Stat(prog); fi.Mode() != 0o755 {
		t.Errorf("mode %v", fi.Mode())
	}
	if args := readLines(t, argsLog); !slices.Equal(args, []string{"install " + pkg + "@latest"}) {
		t.Errorf("args: %q", args)
	}
	if len(logs) != 1 || logs[0] != filepath.Join(dir, "go")+" install "+pkg+"@latest" {
		t.Errorf("logs: %q", logs)
	}

	// A version the build does not record fails, and leaves the program.
	before, _ := os.Stat(prog)
	s.Version = "v1.0.0"
	current, _, _ := g.Read(c, s)
	err = g.Update(c, s, current, d)
	if err == nil || !strings.HasPrefix(err.Error(), "go installed "+pkg+"@(devel), not v1.0.0") {
		t.Errorf("update: %v", err)
	}
	if after, _ := os.Stat(prog); !os.SameFile(before, after) {
		t.Error("the program was replaced")
	}
	s.Version = ""

	// Trigger: rebuilt as installed, a new file.
	if err := g.Trigger(c, s); err != nil || !isProgram() {
		t.Fatalf("trigger: %v", err)
	}
	if after, _ := os.Stat(prog); os.SameFile(before, after) {
		t.Error("the trigger did not replace the program")
	}

	// Removed: deleted, ~/.local/bin stays.
	if err := g.Delete(c, s, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(prog); !os.IsNotExist(err) {
		t.Errorf("program left: %v", err)
	}
	if fi, err := os.Stat(filepath.Dir(prog)); err != nil || !fi.IsDir() {
		t.Errorf("~/.local/bin: %v", err)
	}
	// Again, and over another program: nothing, logged.
	if err := g.Delete(c, s, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, prog, "#!/bin/sh\n", 0o755)
	logs = nil
	if err := g.Delete(c, s, state.Owned, d); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(prog); string(b) != "#!/bin/sh\n" || len(logs) != 1 || logs[0] != "kept "+prog+": it holds (not a Go program), not "+pkg {
		t.Errorf("another program: %q, logs %q", b, logs)
	}

	// Adopted: backed up, replaced; the removal puts back the script, byte
	// for byte, with its mode and mtime, and drops the backup.
	mtime := time.Date(2022, 3, 4, 5, 6, 7, 0, time.UTC)
	mustWrite(t, prog, "#!/bin/sh\necho mine\n", 0o700)
	if err := os.Chtimes(prog, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	d, err = g.Create(c, s, &goObserved{Package: notGoProgram})
	if err != nil || d.Backup == "" || !isProgram() {
		t.Fatalf("adopt: %+v, %v", d, err)
	}
	if b, _ := os.ReadFile(d.Backup); string(b) != "#!/bin/sh\necho mine\n" {
		t.Errorf("backup: %q", b)
	}
	os.RemoveAll(filepath.Dir(prog)) // ~/.local/bin is made again
	if err := g.Delete(c, s, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	goCheckFile(t, prog, "#!/bin/sh\necho mine\n", 0o700)
	if fi, _ := os.Stat(prog); !fi.ModTime().Equal(mtime) {
		t.Errorf("mtime %v", fi.ModTime())
	}
	if _, err := os.Lstat(d.Backup); !os.IsNotExist(err) {
		t.Errorf("backup left: %v", err)
	}
	if err := g.Delete(c, s, state.Adopted, d); err != nil {
		t.Errorf("again: %v", err)
	}

	// Adopted as it is: backed up, not rebuilt.
	goCopyFile(t, exe, prog)
	before, _ = os.Stat(prog)
	runs := len(readLines(t, argsLog))
	d, err = g.Create(c, s, &goObserved{Package: pkg})
	if err != nil || d.Backup == "" || len(readLines(t, argsLog)) != runs {
		t.Fatalf("adopt as it is: %+v, %v", d, err)
	}
	if after, _ := os.Stat(prog); !os.SameFile(before, after) {
		t.Error("the program was replaced")
	}
	os.Remove(d.Backup)

	// A failed build leaves nothing: the adopted script, no backup; no
	// program where there was none.
	mustWrite(t, filepath.Join(dir, "fail"), "", 0o644)
	mustWrite(t, prog, "#!/bin/sh\necho mine\n", 0o700)
	if _, err := g.Create(c, s, &goObserved{Package: notGoProgram}); err == nil || !strings.Contains(err.Error(), "go: boom") {
		t.Errorf("failed adopt: %v", err)
	}
	goCheckFile(t, prog, "#!/bin/sh\necho mine\n", 0o700)
	if entries, _ := os.ReadDir(c.BackupDir); len(entries) != 0 {
		t.Errorf("backups left: %v", entries)
	}
	os.Remove(prog)
	if _, err := g.Create(c, s, nil); err == nil {
		t.Error("failed create: no error")
	}
	if _, err := os.Lstat(prog); !os.IsNotExist(err) {
		t.Errorf("failed create left %v", err)
	}

	// The new program cannot get its label: it goes, and nothing is left
	// for the next plan to adopt.
	os.Remove(filepath.Join(dir, "fail"))
	sefs := t.TempDir()
	mustWrite(t, filepath.Join(sefs, "enforce"), "1", 0o644)
	selinuxFSAt(t, sefs)
	labels := t.TempDir()
	restorecon := fakeTool(t, labels, "restorecon", "cat > "+labels+"/paths\necho 'restorecon: boom' >&2\nexit 1\n")
	onPath(t, labels)
	if _, err := g.Create(c, s, nil); err == nil || !strings.Contains(err.Error(), "restorecon: boom") {
		t.Errorf("failed label: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(labels, "paths")); string(b) != prog+"\x00" || !slices.Equal(readLines(t, restorecon), []string{"-i -0 -f -"}) {
		t.Errorf("restorecon got %q", b)
	}
	if _, err := os.Lstat(prog); !os.IsNotExist(err) {
		t.Errorf("failed label left %v", err)
	}

	// The home is gone: an adopted record drops its backup.
	backup := filepath.Join(c.BackupDir, "b")
	mustWrite(t, backup, "x", 0o600)
	os.RemoveAll(home)
	if err := g.Delete(c, s, state.Adopted, goPackageData{Backup: backup}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(backup); !os.IsNotExist(err) {
		t.Errorf("backup left: %v", err)
	}
	if _, err := g.Create(c, s, nil); goErr(err) != "home directory "+home+" of "+name+" does not exist: create it first, with a directory resource in depends_on" {
		t.Errorf("missing home: %v", err)
	}
}
