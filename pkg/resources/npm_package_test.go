package resources

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func TestNpmPackageSpecNormalize(t *testing.T) {
	for _, ok := range []NpmPackageSpec{
		{Name: "typescript"},
		{Name: "@vue/cli"},
		{Name: "JSONStream"},
		{Name: "lodash.merge"},
		{Name: "@s/x.tgz"}, // a scoped name is never a file to npm
		{Name: "x.tgz2"},
		{Name: "xtgz"},
		{Name: "semver", User: "dev", Version: "7.6.3"},
		{Name: "x", Version: "1.0.0-beta.1"},
		{Name: "x", Version: "2.0.0-rc.1+build.5", Source: "/var/tmp/t.tgz"},
		{Name: "x", Source: "/var/tmp/t.tgz"},
		{Name: "x", Source: "/opt/a.tar.gz"},
		{Name: "x", Source: "/opt/w x/a.tar"},
		{Name: "x", Source: "/opt/A.TGZ"},
		{Name: "x", Source: "/opt/a@b:c;d'e/t.tgz"},
		{Name: "x", Source: "https://h/t.tgz"},
		{Name: "x", Source: "http://h:8080/t.tgz"},
		{Name: "x", Source: "git://h/o/r.git"},
		{Name: "x", Source: "git+https://github.com/org/tool.git#v1.2.0"},
		{Name: "x", Source: "git+ssh://git@github.com/o/r.git#v1"},
		{Name: "x", Source: "git+file:///srv/git/r.git"},
	} {
		s := ok
		if err := s.Normalize(); err != nil || s != ok {
			t.Errorf("Normalize(%+v) = %v, %+v", ok, err, s)
		}
	}

	const nameHint = `: put the version in version, a path or URL in source`
	const badSource = ` must be the absolute path of a tarball (.tgz, .tar.gz or .tar) or a URL; write git@host:org/repo as git+ssh://git@host/org/repo`
	const credentials = ` holds credentials, which plans, state and logs would show: put them in .npmrc or a git credential helper, with a sensitive file`
	for _, tc := range []struct {
		spec NpmPackageSpec
		want string
	}{
		{NpmPackageSpec{Name: "semver@7.6.3"}, `name "semver@7.6.3" must be an npm package name, such as "typescript" or "@vue/cli"` + nameHint},
		{NpmPackageSpec{Name: "git@1.1"}, `name "git@1.1"` + " must be an npm package name, such as \"typescript\" or \"@vue/cli\"" + nameHint},
		{NpmPackageSpec{Name: "/app dir; rm -rf /"}, `name "/app dir; rm -rf /" must be`},
		{NpmPackageSpec{Name: ""}, `name "" must be`},
		{NpmPackageSpec{Name: ".x"}, `name ".x" must be`},
		{NpmPackageSpec{Name: "_x"}, `name "_x" must be`},
		{NpmPackageSpec{Name: "-x"}, `name "-x" must be`},
		{NpmPackageSpec{Name: "@scope"}, `name "@scope" must be`},
		{NpmPackageSpec{Name: "@a/b/c"}, `name "@a/b/c" must be`},
		{NpmPackageSpec{Name: "@x/.."}, `name "@x/.." must be`},
		{NpmPackageSpec{Name: strings.Repeat("a", 215)}, `must be an npm package name`},
		{NpmPackageSpec{Name: "node_modules"}, `name "node_modules" must be`},
		{NpmPackageSpec{Name: "tend-npm-v2.tgz"}, `name "tend-npm-v2.tgz" ends like a tarball, which npm reads as the path of a file, never as a name in the registry: give a tarball's path in source, and the package it holds in name`},
		{NpmPackageSpec{Name: "x.TAR", Version: "1.0.0"}, `name "x.TAR" ends like a tarball`},
		{NpmPackageSpec{Name: "x.tar.gz", Source: "/var/tmp/x.tgz"}, `name "x.tar.gz" ends like a tarball`},
		{NpmPackageSpec{Name: "x.tar-gz"}, `name "x.tar-gz" ends like a tarball`}, // npm's "." matches any character
		{NpmPackageSpec{Name: "x", User: "-dev"}, `user "-dev" must be a user or group name`},
		{NpmPackageSpec{Name: "x", User: "123"}, `user "123" must be a user or group name`},
		{NpmPackageSpec{Name: "x", User: "a b"}, `user "a b" must be a user or group name`},
		{NpmPackageSpec{Name: "x", Version: "^7.6.0"}, `version "^7.6.0" must be one exact version, such as "1.2.3"`},
		{NpmPackageSpec{Name: "x", Version: "~1.2"}, `version "~1.2" must be one exact version, such as`},
		{NpmPackageSpec{Name: "x", Version: "7.x"}, `version "7.x" must be one exact version, such as`},
		{NpmPackageSpec{Name: "x", Version: ">=1.0.0"}, `version ">=1.0.0" must be one exact version, such as`},
		{NpmPackageSpec{Name: "x", Version: "latest"}, `version "latest" must be one exact version, such as`},
		{NpmPackageSpec{Name: "x", Version: "7.6"}, `version "7.6" must be one exact version, such as`},
		{NpmPackageSpec{Name: "x", Version: "01.2.3"}, `version "01.2.3" must be one exact version, such as`},
		{NpmPackageSpec{Name: "x", Version: "v7.6.3"}, `version "v7.6.3" must be one exact version: write it without the "v"`},
		{NpmPackageSpec{Name: "x", Version: "=7.6.3"}, `version "=7.6.3" must be one exact version: write it without the "="`},
		{NpmPackageSpec{Name: "x", Version: "2.0.0-rc.1+build.5"}, `version "2.0.0-rc.1+build.5" has build metadata, which the registry drops: write "2.0.0-rc.1"`},
		{NpmPackageSpec{Name: "x", Version: "7.6.3+build.1", Source: "https://h/t.tgz", User: "-"}, `user "-" must be`},
		{NpmPackageSpec{Name: "x", Source: "t.tgz"}, `source "t.tgz"` + badSource},
		{NpmPackageSpec{Name: "x", Source: "./t.tgz"}, `source "./t.tgz"` + badSource},
		{NpmPackageSpec{Name: "x", Source: "/opt/../t.tgz"}, `source: path "/opt/../t.tgz" is not clean; write "/t.tgz"`},
		{NpmPackageSpec{Name: "x", Source: "/opt/tool"}, `source "/opt/tool"` + badSource},
		{NpmPackageSpec{Name: "x", Source: "/var/tmp/a#b/t.tgz"}, `source "/var/tmp/a#b/t.tgz" holds "#", which npm does not read literally in a path: put the tarball at a path without "#", "?", "%", "\", tabs or line breaks`},
		{NpmPackageSpec{Name: "x", Source: "/var/tmp/q?x/t.tgz"}, `source "/var/tmp/q?x/t.tgz" holds "?", which npm does not`},
		{NpmPackageSpec{Name: "x", Source: "/var/tmp/p%20q/t.tgz"}, `source "/var/tmp/p%20q/t.tgz" holds "%", which npm does not`},
		{NpmPackageSpec{Name: "x", Source: `/var/tmp/a\b/t.tgz`}, `source "/var/tmp/a\\b/t.tgz" holds "\\", which npm does not`},
		{NpmPackageSpec{Name: "x", Source: "/var/tmp/a\tb/t.tgz"}, `source "/var/tmp/a\tb/t.tgz" holds "\t", which npm does not`},
		{NpmPackageSpec{Name: "x", Source: "/var/tmp/a\nb/t.tgz"}, `holds "\n", which npm does not`},
		{NpmPackageSpec{Name: "x", Source: "/opt/tool.zip"}, `source "/opt/tool.zip"` + badSource},
		{NpmPackageSpec{Name: "x", Source: "git@github.com:o/r.git"}, `source "git@github.com:o/r.git"` + badSource},
		{NpmPackageSpec{Name: "x", Source: "github:o/r"}, `source "github:o/r"` + badSource},
		{NpmPackageSpec{Name: "x", Source: "npm:y@1.0.0"}, `source "npm:y@1.0.0"` + badSource},
		{NpmPackageSpec{Name: "x", Source: "file:/opt/t.tgz"}, `source "file:/opt/t.tgz"` + badSource},
		{NpmPackageSpec{Name: "x", Source: "ftp://h/t.tgz"}, `source "ftp://h/t.tgz"` + badSource},
		{NpmPackageSpec{Name: "x", Source: "https://h/a b.tgz"}, `source "https://h/a b.tgz"` + badSource},
		{NpmPackageSpec{Name: "x", Source: "https://h/%zz.tgz"}, `source "https://h/%zz.tgz"` + badSource},
		{NpmPackageSpec{Name: "x", Source: "https://u:t@h/t.tgz"}, `source "https://u:t@h/t.tgz"` + credentials},
		{NpmPackageSpec{Name: "x", Source: "https://tok@h/t.tgz"}, `source "https://tok@h/t.tgz"` + credentials},
		{NpmPackageSpec{Name: "x", Source: "git+https://tok@github.com/o/r.git"}, `source "git+https://tok@github.com/o/r.git"` + credentials},
		{NpmPackageSpec{Name: "x", Source: "git+ssh://git:pw@h/o/r.git"}, `source "git+ssh://git:pw@h/o/r.git"` + credentials},
	} {
		s := tc.spec
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Normalize(%+v) = %v, want %s", tc.spec, err, tc.want)
		}
	}
}

func TestNpmPackageID(t *testing.T) {
	for want, s := range map[string]NpmPackageSpec{
		"typescript":            {Name: "typescript", Version: "5.6.3"},
		"@vue/cli (user dev)":   {Name: "@vue/cli", User: "dev"},
		"semver (user tend-01)": {Name: "semver", User: "tend-01", Source: "/var/tmp/s.tgz"},
	} {
		if got := (npmImpl{}).ID(&s); got != want {
			t.Errorf("ID(%+v) = %q, want %q", s, got, want)
		}
	}
}

func TestNpmTarget(t *testing.T) {
	for _, tc := range []struct {
		spec      NpmPackageSpec
		installed string
		want      string
	}{
		{NpmPackageSpec{Name: "x", Source: "/var/tmp/t.tgz", Version: "1.0.0"}, "0.9.0", "x@/var/tmp/t.tgz"},
		{NpmPackageSpec{Name: "@s/x", Source: "git+https://h/o/r.git#v1"}, "", "@s/x@git+https://h/o/r.git#v1"},
		{NpmPackageSpec{Name: "x", Version: "1.0.0"}, "0.9.0", "x@1.0.0"},
		{NpmPackageSpec{Name: "x"}, "0.9.0", "x@0.9.0"},
		{NpmPackageSpec{Name: "@s/x"}, "", "@s/x"},
	} {
		if got := npmTarget(&tc.spec, tc.installed); got != tc.want {
			t.Errorf("npmTarget(%+v, %q) = %q, want %q", tc.spec, tc.installed, got, tc.want)
		}
	}
}

func TestLastLine(t *testing.T) {
	for out, want := range map[string]string{
		"10.9.9\n":                  "10.9.9",
		"npm warn x\n\n 9.2.0 \n\n": "9.2.0",
		"":                          "",
	} {
		if got := lastLine(out); got != want {
			t.Errorf("lastLine(%q) = %q, want %q", out, got, want)
		}
	}
}

// npmTree makes a prefix with bin and lib/node_modules, and returns them.
func npmTree(t *testing.T) (prefix, bin, modules string) {
	t.Helper()
	prefix = t.TempDir()
	bin, modules = filepath.Join(prefix, "bin"), filepath.Join(prefix, "lib", "node_modules")
	for _, d := range []string{bin, modules} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return prefix, bin, modules
}

// npmWriteFile writes content at path, making its directory.
func npmWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// everyPlace is where npm_package keeps packages for every user, with
// prefix in place of /usr/local.
func everyPlace(prefix, name string) npmPlace {
	return npmPlace{sc: everyUser, within: "/", bin: filepath.Join(prefix, "bin"), dir: filepath.Join(prefix, "lib", "node_modules", name)}
}

func TestNpmInstalled(t *testing.T) {
	prefix, _, modules := npmTree(t)
	pl := everyPlace(prefix, "@s/x")
	pkg := filepath.Join(modules, "@s", "x")
	npmWriteFile(t, filepath.Join(pkg, "package.json"), `{"name":"@s/x","version":"1.2.3"}`)
	if p, ok, err := pl.installed(pkg); err != nil || !ok || p.Name != "@s/x" || p.Version != "1.2.3" {
		t.Errorf("installed: %+v, %v, %v", p, ok, err)
	}
	if v, ok, err := pl.version("@s/x"); v != "1.2.3" || !ok || err != nil {
		t.Errorf("version: %q, %v, %v", v, ok, err)
	}
	if v, ok, err := pl.version("@s/y"); v != "" || ok || err != nil {
		t.Errorf("version of another name: %q, %v, %v", v, ok, err)
	}
	// Nothing there, nothing under a file, a directory without a
	// package.json: not installed.
	if err := os.Mkdir(filepath.Join(modules, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	npmWriteFile(t, filepath.Join(modules, "file"), "")
	for _, dir := range []string{filepath.Join(modules, "none"), filepath.Join(modules, "file", "x"), filepath.Join(modules, "empty")} {
		if p, ok, err := pl.installed(dir); err != nil || ok {
			t.Errorf("%s: %+v, %v, %v", dir, p, ok, err)
		}
	}
	// A link npm link made, a file, a package.json that does not parse:
	// errors.
	if err := os.Symlink(pkg, filepath.Join(modules, "linked")); err != nil {
		t.Fatal(err)
	}
	npmWriteFile(t, filepath.Join(modules, "bad", "package.json"), "{")
	for dir, want := range map[string]string{
		filepath.Join(modules, "linked"): filepath.Join(modules, "linked") + " is a link made by npm link: tend manages installed packages only",
		filepath.Join(modules, "file"):   filepath.Join(modules, "file") + " is not a directory: tend manages installed packages only",
		filepath.Join(modules, "bad"):    filepath.Join(modules, "bad", "package.json") + ": unexpected end of JSON input",
	} {
		if _, ok, err := pl.installed(dir); err == nil || ok || err.Error() != want {
			t.Errorf("%s: %v, %v; want %s", dir, ok, err, want)
		}
	}
	// For every user, root's own tree: an absolute link is followed.
	npmWriteFile(t, filepath.Join(prefix, "elsewhere.json"), `{"name":"y","version":"2.0.0"}`)
	if err := os.MkdirAll(filepath.Join(modules, "y"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(prefix, "elsewhere.json"), filepath.Join(modules, "y", "package.json")); err != nil {
		t.Fatal(err)
	}
	if p, ok, err := pl.installed(filepath.Join(modules, "y")); err != nil || !ok || p.Version != "2.0.0" {
		t.Errorf("every user, linked package.json: %+v, %v, %v", p, ok, err)
	}
}

// userScope is the scope of a user u whose home is home.
func userScope(home string) scope {
	return scope{User: "u", Owner: account{Name: "u", Home: home, UID: os.Getuid(), GID: os.Getgid()}, Prefix: filepath.Join(home, ".local"), Bin: filepath.Join(home, ".local", "bin")}
}

// realTempDir is a new temporary directory, its links resolved.
func realTempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestNpmLocate(t *testing.T) {
	// Nothing in the home yet: the paths as written.
	home := realTempDir(t)
	pl, err := npmLocate(userScope(home), "@s/x")
	if err != nil || pl.within != home || pl.bin != home+"/.local/bin" || pl.dir != home+"/.local/lib/node_modules/@s/x" {
		t.Errorf("empty home: %+v, %v", pl, err)
	}

	// The home a link to another directory: resolved.
	link := filepath.Join(realTempDir(t), "home")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	if pl, err := npmLocate(userScope(link), "x"); err != nil || pl.within != home || pl.dir != home+"/.local/lib/node_modules/x" || pl.sc.Prefix != link+"/.local" {
		t.Errorf("linked home: %+v, %v", pl, err)
	}

	// ~/.local an absolute link to a directory in the home, as npm, run as
	// the user, follows it; ~/.local/bin missing there.
	if err := os.MkdirAll(home+"/dot-local/lib/node_modules", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home+"/dot-local", home+"/.local"); err != nil {
		t.Fatal(err)
	}
	pl, err = npmLocate(userScope(home), "x")
	if err != nil || pl.bin != home+"/dot-local/bin" || pl.dir != home+"/dot-local/lib/node_modules/x" {
		t.Errorf("~/.local linked in the home: %+v, %v", pl, err)
	}
	// Set aside and put back through it: os.Root alone refuses every
	// absolute link.
	npmWriteFile(t, pl.dir+"/package.json", `{"name":"x","version":"1.0.0"}`)
	a, err := setAside(pl.within, pl.bin, pl.dir, nil)
	if err != nil || a == nil {
		t.Fatalf("setAside = %v, %v", a, err)
	}
	if err := a.putBack(); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := pl.version("x"); v != "1.0.0" || !ok || err != nil {
		t.Errorf("put back: %q, %v, %v", v, ok, err)
	}

	// ~/.local, or its bin, a link out of the home: an error.
	out := realTempDir(t)
	other := realTempDir(t)
	if err := os.Symlink(out, other+"/.local"); err != nil {
		t.Fatal(err)
	}
	const outside = " leads outside %s: tend follows only links that stay inside the home"
	if _, err := npmLocate(userScope(other), "x"); err == nil || err.Error() != other+"/.local/lib/node_modules"+strings.ReplaceAll(outside, "%s", other) {
		t.Errorf("~/.local linked out: %v", err)
	}
	if err := os.Remove(other + "/.local"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(other+"/.local", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../"+filepath.Base(out), other+"/.local/bin"); err != nil {
		t.Fatal(err)
	}
	if _, err := npmLocate(userScope(other), "x"); err == nil || err.Error() != other+"/.local/bin"+strings.ReplaceAll(outside, "%s", other) {
		t.Errorf("~/.local/bin linked out: %v", err)
	}

	// For every user, any link is followed.
	prefix := realTempDir(t)
	if err := os.MkdirAll(prefix+"/real/lib/node_modules", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(prefix+"/real/lib", prefix+"/lib"); err != nil {
		t.Fatal(err)
	}
	every := scope{Owner: everyUser.Owner, Prefix: prefix, Bin: prefix + "/bin"}
	if pl, err := npmLocate(every, "x"); err != nil || pl.within != "/" || pl.dir != prefix+"/real/lib/node_modules/x" || pl.bin != prefix+"/bin" {
		t.Errorf("every user: %+v, %v", pl, err)
	}
}

// A user's package.json, read as root, stays in their home.
func TestNpmReadInHome(t *testing.T) {
	home := realTempDir(t)
	pl, err := npmLocate(userScope(home), "x")
	if err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(realTempDir(t), "secret.json")
	npmWriteFile(t, secret, `{"name":"x","version":"6.6.6-rootonly"}`)
	if err := os.MkdirAll(pl.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	pj := filepath.Join(pl.dir, "package.json")
	if err := os.Symlink(secret, pj); err != nil {
		t.Fatal(err)
	}
	want := pj + " leads outside " + home + ": tend follows only relative links inside the home"
	if p, ok, err := pl.installed(pl.dir); err == nil || ok || err.Error() != want {
		t.Errorf("a link out of the home: %+v, %v, %v; want %s", p, ok, err, want)
	}
	// A relative link that stays inside is followed.
	npmWriteFile(t, filepath.Join(home, "x.json"), `{"name":"x","version":"1.0.0"}`)
	if err := os.Remove(pj); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../../x.json", pj); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := pl.version("x"); v != "1.0.0" || !ok || err != nil {
		t.Errorf("a link inside the home: %q, %v, %v", v, ok, err)
	}
	// Over 16 MiB: refused.
	if err := os.Remove(pj); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pj, make([]byte, maxHomeFile+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pl.installed(pl.dir); err == nil || err.Error() != pj+" is larger than 16 MiB" {
		t.Errorf("a large package.json: %v", err)
	}
}

func TestKeepOriginal(t *testing.T) {
	for _, tc := range []struct {
		was, now, adopted string
		want              bool
	}{
		{"1.0.0", "2.0.0", "1.0.0", true},  // an adopted package changed
		{"1.0.0", "1.0.0", "1.0.0", false}, // repaired, triggered
		{"", "1.0.0", "", false},           // created
		{"1.0.0", "2.0.0", "", false},      // updated, created by tend
		{"1.5.0", "1.0.0", "1.0.0", false}, // a hand change put back
		{"1.5.0", "2.0.0", "1.0.0", true},  // upgraded by hand while unpinned, then pinned
	} {
		if got := keepOriginal(tc.was, tc.now, tc.adopted); got != tc.want {
			t.Errorf("keepOriginal(%q, %q, %q) = %v", tc.was, tc.now, tc.adopted, got)
		}
	}
}

func TestNpmRestores(t *testing.T) {
	pinned, unpinned := &NpmPackageSpec{Name: "x", Version: "2.0.0"}, &NpmPackageSpec{Name: "x"}
	orig := &pkgJSON{Name: "x", Version: "1.0.0"}
	for _, tc := range []struct {
		own       state.Ownership
		s         *NpmPackageSpec
		installed bool
		version   string
		orig      *pkgJSON
		want      bool
	}{
		{state.Adopted, pinned, true, "2.0.0", orig, true},
		{state.Adopted, pinned, false, "", orig, true}, // removed by hand, or a restore cut short
		{state.Adopted, pinned, true, "1.0.0", orig, false},
		{state.Adopted, pinned, true, "2.0.0", nil, false},
		{state.Adopted, unpinned, true, "2.0.0", orig, false},
		{state.Owned, pinned, true, "2.0.0", orig, false},
	} {
		if got := npmRestores(tc.own, tc.s, tc.installed, tc.version, tc.orig); got != tc.want {
			t.Errorf("npmRestores(%s, %+v, %v, %q, %+v) = %v", tc.own, tc.s, tc.installed, tc.version, tc.orig, got)
		}
	}
}

// npmRestore puts the kept original back, with its commands linked as npm
// links them, where their names are free.
func TestNpmRestore(t *testing.T) {
	prefix, bin, modules := npmTree(t)
	pl := everyPlace(prefix, "@s/x")
	pl.sc.Owner.UID, pl.sc.Owner.GID = os.Getuid(), os.Getgid()
	orig := npmOriginal(pl.dir)
	if orig != modules+"/@s/.x-tend-adopted" {
		t.Fatalf("original at %s", orig)
	}
	npmWriteFile(t, orig+"/package.json", `{"name":"@s/x","version":"1.0.0","bin":{"x":"bin/x.js","taken":"bin/t.js"}}`)
	npmWriteFile(t, orig+"/bin/x.js", "")
	npmWriteFile(t, bin+"/taken", "keep")
	p, ok, err := pl.original("@s/x")
	if err != nil || !ok || p.Version != "1.0.0" {
		t.Fatalf("original: %+v, %v, %v", p, ok, err)
	}
	if _, ok, _ := pl.original("@s/y"); ok {
		t.Error("an original of another name")
	}
	c := &resource.Ctx{Context: context.Background()}
	if err := npmRestore(c, pl, &NpmPackageSpec{Name: "@s/x", Version: "2.0.0"}, false, p); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := pl.version("@s/x"); v != "1.0.0" || !ok || err != nil {
		t.Errorf("restored: %q, %v, %v", v, ok, err)
	}
	if fi, _ := lstat(orig); fi != nil {
		t.Error("the original is still kept")
	}
	if got, err := os.Readlink(bin + "/x"); got != "../lib/node_modules/@s/x/bin/x.js" || err != nil {
		t.Errorf("x -> %q, %v", got, err)
	}
	if b, err := os.ReadFile(bin + "/taken"); string(b) != "keep" || err != nil {
		t.Errorf("taken: %q, %v", b, err)
	}
	if got := npmProblems(pl.bin, pl.dir, "@s/x", p); !slices.Equal(got, []string{bin + "/taken is not @s/x's command"}) {
		t.Errorf("problems %q", got)
	}
}

func TestNpmProblems(t *testing.T) {
	_, bin, modules := npmTree(t)
	dir := filepath.Join(modules, "x")
	npmWriteFile(t, filepath.Join(dir, "bin", "x.js"), "")
	npmWriteFile(t, filepath.Join(dir, "bin", "y.js"), "")
	npmWriteFile(t, filepath.Join(modules, "other", "bin", "x.js"), "")
	p := pkgJSON{Name: "x", Bin: []byte(`{"good":"bin/x.js","rel":"./bin/y.js","gone":"bin/x.js","foreign":"bin/x.js","file":"bin/x.js","dangling":"bin/x.js","target-gone":"bin/missing.js"}`)}
	for name, target := range map[string]string{
		"good":        "../lib/node_modules/x/bin/x.js",
		"x":           "../lib/node_modules/x/bin/x.js",
		"rel":         filepath.Join(dir, "bin", "y.js"),
		"foreign":     "../lib/node_modules/other/bin/x.js",
		"dangling":    "../lib/node_modules/x/bin/nothing.js",
		"target-gone": "../lib/node_modules/x/bin/missing.js",
	} {
		if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	npmWriteFile(t, filepath.Join(bin, "file"), "")
	want := []string{
		bin + "/dangling is not x's command",
		bin + "/file is not x's command",
		bin + "/foreign is not x's command",
		bin + "/gone is missing",
		bin + "/target-gone is not x's command",
	}
	if got := npmProblems(bin, dir, "x", p); !slices.Equal(got, want) {
		t.Errorf("npmProblems:\n%q\nwant\n%q", got, want)
	}
	// A string bin; no bin; a bin directory that is missing.
	if got := npmProblems(bin, dir, "x", pkgJSON{Name: "x", Bin: []byte(`"bin/x.js"`)}); got != nil {
		t.Errorf("string bin: %q", got)
	}
	if got := npmProblems(bin, dir, "x", pkgJSON{Name: "x"}); got != nil {
		t.Errorf("no bin: %q", got)
	}
	nobin := filepath.Join(t.TempDir(), "bin")
	if got := npmProblems(nobin, dir, "@s/x", pkgJSON{Name: "@s/x", Bin: []byte(`"bin/x.js"`)}); !slices.Equal(got, []string{nobin + "/x is missing"}) {
		t.Errorf("no bin directory: %q", got)
	}
}

func TestNpmLinksInto(t *testing.T) {
	prefix, bin, modules := npmTree(t)
	dir := filepath.Join(modules, "x")
	links := map[string]string{
		"x-rel":      "../lib/node_modules/x/bin/x.js", // npm's own, dangling
		"x-abs":      filepath.Join(dir, "bin", "y.js"),
		"x-deep":     "../lib/node_modules/x/a/../b.js",
		"xy":         "../lib/node_modules/xy/bin/x.js", // another package whose name starts alike
		"other":      "../lib/node_modules/other/bin/x.js",
		"dir-itself": "../lib/node_modules/x",
		"system":     "/usr/bin/true",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	npmWriteFile(t, filepath.Join(bin, "file"), "")
	if err := removeLinksInto(bin, bin, dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(bin)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if want := []string{"dir-itself", "file", "other", "system", "xy"}; !slices.Equal(left, want) {
		t.Errorf("left %q, want %q", left, want)
	}

	// Through a home: a bin that is a link out of it is refused, and what it
	// leads to stays.
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".local"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin, filepath.Join(home, ".local", "bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../lib/node_modules/x/bin/x.js", filepath.Join(bin, "x")); err != nil {
		t.Fatal(err)
	}
	if err := removeLinksInto(home, filepath.Join(home, ".local", "bin"), filepath.Join(home, ".local", "lib", "node_modules", "x")); err == nil {
		t.Error("a bin linked out of the home: no error")
	}
	if _, err := os.Lstat(filepath.Join(bin, "x")); err != nil {
		t.Errorf("the link out of the home was followed: %v", err)
	}

	// Inside a home, a missing bin or home: nothing to do.
	home = t.TempDir()
	hbin := filepath.Join(home, ".local", "bin")
	if err := removeLinksInto(home, hbin, filepath.Join(home, ".local", "lib", "node_modules", "x")); err != nil {
		t.Errorf("missing bin: %v", err)
	}
	if err := removeLinksInto(filepath.Join(home, "gone"), filepath.Join(home, "gone", ".local", "bin"), dir); err != nil {
		t.Errorf("missing home: %v", err)
	}
	if err := os.MkdirAll(hbin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../lib/node_modules/@s/x/x.js", filepath.Join(hbin, "x")); err != nil {
		t.Fatal(err)
	}
	if err := removeLinksInto(home, hbin, filepath.Join(home, ".local", "lib", "node_modules", "@s", "x")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(hbin, "x")); err == nil {
		t.Error("the user's link stayed")
	}
	// bin outside within: an error.
	if err := removeLinksInto(home, prefix, dir); err == nil {
		t.Error("bin outside within: no error")
	}
}

func TestNpmSetAside(t *testing.T) {
	prefix, bin, modules := npmTree(t)
	dir := filepath.Join(modules, "x")
	entries := func(d string) []string {
		t.Helper()
		es, err := os.ReadDir(d)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range es {
			names = append(names, e.Name())
		}
		return names
	}
	links := map[string]string{
		"y":     "../lib/node_modules/x/bin/y.js", // the alias's command
		"y-abs": filepath.Join(dir, "bin", "z.js"),
		"other": "../lib/node_modules/other/bin/o.js",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	npmWriteFile(t, filepath.Join(bin, "file"), "")
	// An alias: x installed as y.
	npmWriteFile(t, filepath.Join(dir, "package.json"), `{"name":"y"}`)

	a, err := setAside("/", bin, dir, nil)
	if err != nil || a == nil {
		t.Fatalf("setAside = %v, %v", a, err)
	}
	if fi, _ := lstat(dir); fi != nil {
		t.Error("dir is still there")
	}
	if !strings.HasPrefix(filepath.Base(a.path()), ".x-tend-") || filepath.Dir(a.path()) != modules {
		t.Errorf("set aside at %s", a.path())
	}
	if b, err := os.ReadFile(filepath.Join(a.path(), "package.json")); string(b) != `{"name":"y"}` {
		t.Errorf("aside: %q, %v", b, err)
	}
	if got, want := entries(bin), []string{"file", "other"}; !slices.Equal(got, want) {
		t.Errorf("bin %q, want %q", got, want)
	}

	// Another package took one of its names meanwhile: it keeps it.
	if err := os.Symlink("../lib/node_modules/other/bin/y.js", filepath.Join(bin, "y")); err != nil {
		t.Fatal(err)
	}
	if err := a.putBack(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "package.json")); string(b) != `{"name":"y"}` {
		t.Errorf("put back: %q, %v", b, err)
	}
	if got, want := entries(modules), []string{"x"}; !slices.Equal(got, want) {
		t.Errorf("node_modules %q, want %q", got, want)
	}
	for name, want := range map[string]string{"y": "../lib/node_modules/other/bin/y.js", "y-abs": links["y-abs"], "other": links["other"]} {
		if got, err := os.Readlink(filepath.Join(bin, name)); got != want {
			t.Errorf("%s -> %q (%v), want %q", name, got, err, want)
		}
	}

	// Set aside again, then dropped: what the install replaced is gone.
	if a, err = setAside("/", bin, dir, nil); err != nil || a == nil {
		t.Fatalf("setAside = %v, %v", a, err)
	}
	if err := a.drop(); err != nil {
		t.Fatal(err)
	}
	if got := entries(modules); len(got) != 0 {
		t.Errorf("node_modules %q after drop", got)
	}
	if got, want := entries(bin), []string{"file", "other", "y"}; !slices.Equal(got, want) {
		t.Errorf("bin %q, want %q", got, want)
	}

	// Set aside and kept: renamed, for removal to put back; a second one
	// is not kept over it.
	npmWriteFile(t, filepath.Join(dir, "package.json"), `{"name":"x","version":"1.0.0"}`)
	if a, err = setAside("/", bin, dir, nil); err != nil || a == nil {
		t.Fatalf("setAside = %v, %v", a, err)
	}
	if kept, err := a.keep(".x-tend-adopted"); !kept || err != nil || a.path() != filepath.Join(modules, ".x-tend-adopted") {
		t.Fatalf("keep = %v, %v, at %s", kept, err, a.path())
	}
	npmWriteFile(t, filepath.Join(dir, "package.json"), `{"name":"x","version":"2.0.0"}`)
	if a, err = setAside("/", bin, dir, nil); err != nil || a == nil {
		t.Fatalf("setAside = %v, %v", a, err)
	}
	if kept, err := a.keep(".x-tend-adopted"); kept || err != nil {
		t.Fatalf("keep over a kept one = %v, %v", kept, err)
	}
	if err := a.drop(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(modules, ".x-tend-adopted", "package.json")); string(b) != `{"name":"x","version":"1.0.0"}` {
		t.Errorf("kept: %q, %v", b, err)
	}
	if err := removeWithin("/", filepath.Join(modules, ".x-tend-adopted")); err != nil {
		t.Fatal(err)
	}
	if got := entries(modules); len(got) != 0 {
		t.Errorf("node_modules %q after removeWithin", got)
	}
	if err := removeWithin("/", filepath.Join(modules, ".x-tend-adopted")); err != nil {
		t.Errorf("removeWithin of nothing: %v", err)
	}

	// Nothing there, or no node_modules: nothing to set aside.
	for _, d := range []string{dir, filepath.Join(prefix, "gone", "node_modules", "x")} {
		if a, err := setAside("/", bin, d, nil); a != nil || err != nil {
			t.Errorf("setAside(%s) = %v, %v", d, a, err)
		}
	}

	// A scoped package in a home: confined to it, and put back.
	home := t.TempDir()
	hbin := filepath.Join(home, ".local", "bin")
	sdir := filepath.Join(home, ".local", "lib", "node_modules", "@s", "x")
	if err := os.MkdirAll(sdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(hbin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../lib/node_modules/@s/x/x.js", filepath.Join(hbin, "x")); err != nil {
		t.Fatal(err)
	}
	if a, err = setAside(home, hbin, sdir, nil); err != nil || a == nil {
		t.Fatalf("setAside = %v, %v", a, err)
	}
	if got := entries(hbin); len(got) != 0 {
		t.Errorf("home bin %q", got)
	}
	if err := a.putBack(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.Readlink(filepath.Join(hbin, "x")); got != "../lib/node_modules/@s/x/x.js" {
		t.Errorf("x -> %q", got)
	}
	if fi, err := os.Lstat(sdir); err != nil || !fi.IsDir() {
		t.Errorf("put back: %v", err)
	}

	// A bin linked out of the home: an error, and nothing moved, there or
	// where it leads.
	if err := os.RemoveAll(hbin); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin, hbin); err != nil {
		t.Fatal(err)
	}
	if a, err := setAside(home, hbin, sdir, nil); a != nil || err == nil {
		t.Errorf("a bin out of the home: setAside = %v, %v", a, err)
	}
	if fi, err := os.Lstat(sdir); err != nil || !fi.IsDir() {
		t.Errorf("not put back: %v", err)
	}
	if got := entries(filepath.Dir(sdir)); !slices.Equal(got, []string{"x"}) {
		t.Errorf("@s holds %q", got)
	}
}

// What is at the command names of the package set aside goes with it, a
// link elsewhere or a file, as npm replaces it installing over the
// package; a directory, and other names, stay.
func TestNpmSetAsideCommands(t *testing.T) {
	_, bin, modules := npmTree(t)
	dir := filepath.Join(modules, "x")
	npmWriteFile(t, filepath.Join(dir, "package.json"), `{"name":"x","version":"1.0.0"}`)
	setUp := func() {
		t.Helper()
		for _, n := range []string{"x", "f", "own"} {
			os.Remove(filepath.Join(bin, n))
		}
		for name, target := range map[string]string{"x": "/bin/true", "other": "/bin/false", "own": "../lib/node_modules/x/own.js"} {
			if err := os.Symlink(target, filepath.Join(bin, name)); err != nil && !os.IsExist(err) {
				t.Fatal(err)
			}
		}
		npmWriteFile(t, filepath.Join(bin, "f"), "mine")
	}
	setUp()
	if err := os.MkdirAll(filepath.Join(bin, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	left := func() []string {
		t.Helper()
		es, err := os.ReadDir(bin)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range es {
			n := e.Name()
			if strings.HasPrefix(n, ".f-tend-") {
				n = ".f-tend-*"
			}
			names = append(names, n)
		}
		return names
	}
	names := []string{"d", "f", "gone", "own", "x"}
	a, err := setAside("/", bin, dir, names)
	if err != nil || a == nil {
		t.Fatalf("setAside = %v, %v", a, err)
	}
	if got, want := left(), []string{".f-tend-*", "d", "other"}; !slices.Equal(got, want) {
		t.Errorf("bin %q, want %q", got, want)
	}
	if err := a.putBack(); err != nil {
		t.Fatal(err)
	}
	if got, want := left(), []string{"d", "f", "other", "own", "x"}; !slices.Equal(got, want) {
		t.Errorf("put back: bin %q, want %q", got, want)
	}
	if got, _ := os.Readlink(filepath.Join(bin, "x")); got != "/bin/true" {
		t.Errorf("x -> %q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(bin, "f")); string(b) != "mine" {
		t.Errorf("f: %q", b)
	}

	// The name of a moved file taken meanwhile: an error that says where
	// the file is.
	if a, err = setAside("/", bin, dir, names); err != nil || a == nil {
		t.Fatalf("setAside = %v, %v", a, err)
	}
	npmWriteFile(t, filepath.Join(bin, "f"), "npm's")
	if err := a.putBack(); err == nil || !strings.Contains(err.Error(), "putting back "+bin+"/f: the name is taken; it is at "+bin+"/.f-tend-") {
		t.Errorf("putBack over a taken name: %v", err)
	}
	if got, _ := os.Readlink(filepath.Join(bin, "x")); got != "/bin/true" {
		t.Errorf("x -> %q after an error", got)
	}
	if err := a.dropHidden(); err != nil {
		t.Fatal(err)
	}

	// Dropped, or kept: what was in the way goes, as npm replaced it.
	setUp()
	if a, err = setAside("/", bin, dir, names); err != nil || a == nil {
		t.Fatalf("setAside = %v, %v", a, err)
	}
	if err := a.drop(); err != nil {
		t.Fatal(err)
	}
	if got, want := left(), []string{"d", "other"}; !slices.Equal(got, want) {
		t.Errorf("dropped: bin %q, want %q", got, want)
	}
	npmWriteFile(t, filepath.Join(dir, "package.json"), `{"name":"x","version":"1.0.0"}`)
	setUp()
	if a, err = setAside("/", bin, dir, names); err != nil || a == nil {
		t.Fatalf("setAside = %v, %v", a, err)
	}
	if kept, err := a.keep(".x-tend-adopted"); !kept || err != nil {
		t.Fatalf("keep = %v, %v", kept, err)
	}
	if err := a.dropHidden(); err != nil {
		t.Fatal(err)
	}
	if got, want := left(), []string{"d", "other"}; !slices.Equal(got, want) {
		t.Errorf("kept: bin %q, want %q", got, want)
	}
}

func TestCheckNpm(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	c := &resource.Ctx{Context: context.Background()}
	const missing = `npm is not installed: install it first, with apt_package "npm" (Debian family) or dnf_package "nodejs" (RHEL family) in depends_on`
	if _, err := checkNpm(c, everyUser); err == nil || err.Error() != missing {
		t.Errorf("no npm: %v", err)
	}
	if os.Getuid() != 0 {
		t.Skip("npm --version runs as root")
	}
	for out, want := range map[string]string{
		`printf '\n6.14.11\n'`:                "npm 6.14.11 is too old: npm_package needs 7 or later",
		`echo 'npm warn x' >&2; echo 10.9.9`:  "",
		`echo 7.0.0`:                          "",
		`echo 'npm error broken' >&2; exit 1`: "npm: exit status 1\nnpm error broken",
	} {
		dir := t.TempDir()
		t.Setenv("PATH", dir+":/usr/bin:/bin")
		fakeTool(t, dir, "npm", out)
		c := &resource.Ctx{Context: context.Background()}
		npm, err := checkNpm(c, everyUser)
		if npm != filepath.Join(dir, "npm") || (want == "") != (err == nil) || err != nil && !strings.HasSuffix(err.Error(), want) {
			t.Errorf("%s: %q, %v; want %q", out, npm, err, want)
		}
		if args := readLines(t, filepath.Join(dir, "npm.args")); !slices.Equal(args, []string{"--version --no-update-notifier"}) {
			t.Errorf("%s: npm ran with %q", out, args)
		}
		// Kept for the run.
		if _, err2 := checkNpm(c, everyUser); (err == nil) != (err2 == nil) || len(readLines(t, filepath.Join(dir, "npm.args"))) != 1 {
			t.Errorf("%s: checked again: %v", out, err2)
		}
	}
}
