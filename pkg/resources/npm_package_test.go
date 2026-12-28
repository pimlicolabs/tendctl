package resources

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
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
	if p, ok, err := pl.installed(); err != nil || !ok || p.Name != "@s/x" || p.Version != "1.2.3" {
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
	for _, dir := range []string{"none", "file/x", "empty"} {
		if p, ok, err := everyPlace(prefix, dir).installed(); err != nil || ok {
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
		"linked": filepath.Join(modules, "linked") + " is a link made by npm link: tend manages installed packages only",
		"file":   filepath.Join(modules, "file") + " is not a directory: tend manages installed packages only",
		"bad":    filepath.Join(modules, "bad", "package.json") + ": unexpected end of JSON input",
	} {
		if _, ok, err := everyPlace(prefix, dir).installed(); err == nil || ok || err.Error() != want {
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
	if p, ok, err := everyPlace(prefix, "y").installed(); err != nil || !ok || p.Version != "2.0.0" {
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
	// npm names the hidden copy after the path with ~/.local resolved.
	if want := npmHidden(home + "/dot-local/lib/node_modules/x"); pl.hidden != want {
		t.Errorf("hidden: %q, want %q", pl.hidden, want)
	}
	// Read through it: os.Root alone refuses every absolute link.
	npmWriteFile(t, pl.dir+"/package.json", `{"name":"x","version":"1.0.0"}`)
	if v, ok, err := pl.version("x"); v != "1.0.0" || !ok || err != nil {
		t.Errorf("version: %q, %v, %v", v, ok, err)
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

// The names npm 10.9.4's retirePath gives.
func TestNpmHidden(t *testing.T) {
	for path, want := range map[string]string{
		"/usr/local/lib/node_modules/eslint":               ".eslint-cwY0eLdO",
		"/home/tester/dot-local/lib/node_modules/@vue/cli": ".cli-cSXTOVbG",
		"/usr/local/lib/node_modules/tend-npm-kill":        ".tend-npm-kill-Qr4Iuw3k",
	} {
		if got := npmHidden(path); got != want {
			t.Errorf("npmHidden(%s) = %q, want %q", path, got, want)
		}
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
	if p, ok, err := pl.installed(); err == nil || ok || err.Error() != want {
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
	if _, _, err := pl.installed(); err == nil || err.Error() != pj+" is larger than 16 MiB" {
		t.Errorf("a large package.json: %v", err)
	}
}

// The files of directories.bin that npm links, which stay inside the home.
func TestNpmBinFiles(t *testing.T) {
	home := realTempDir(t)
	pl, err := npmLocate(userScope(home), "x")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"b", "a", "more/c", ".hidden", ".git/d"} {
		npmWriteFile(t, filepath.Join(pl.dir, "cmds", f), "")
	}
	if err := os.Symlink("a", pl.dir+"/cmds/link"); err != nil {
		t.Fatal(err)
	}
	npmWriteFile(t, pl.dir+"/package.json", `{"name":"x","version":"1.0.0","directories":{"bin":"./cmds"}}`)
	p, ok, err := pl.installed()
	if want := []string{"cmds/a", "cmds/b", "cmds/more/c"}; err != nil || !ok || !slices.Equal(p.BinFiles, want) {
		t.Errorf("files %q, %v, %v, want %q", p.BinFiles, ok, err, want)
	}
	// Every user's: the same, from the root directory.
	every := everyPlace(home+"/.local", "x")
	if p, _, err := every.installed(); err != nil || len(p.BinFiles) != 3 {
		t.Errorf("every user: files %q, %v", p.BinFiles, err)
	}

	// The directory missing: no commands. A link out of the home: an error.
	if err := os.RemoveAll(pl.dir + "/cmds"); err != nil {
		t.Fatal(err)
	}
	if p, ok, err := pl.installed(); err != nil || !ok || p.BinFiles != nil {
		t.Errorf("no directory: %q, %v, %v", p.BinFiles, ok, err)
	}
	if err := os.Symlink("/etc", pl.dir+"/cmds"); err != nil {
		t.Fatal(err)
	}
	if p, _, err := pl.installed(); err == nil {
		t.Errorf("a link out of the home: files %q", p.BinFiles)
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

func TestNpmDeadLinks(t *testing.T) {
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
		"live":       "../lib/node_modules/x/live.js",
	}
	npmWriteFile(t, filepath.Join(dir, "live.js"), "")
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	npmWriteFile(t, filepath.Join(bin, "file"), "")
	if err := removeDeadLinks(bin, bin, dir); err != nil {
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
	if want := []string{"dir-itself", "file", "live", "other", "system", "xy"}; !slices.Equal(left, want) {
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
	if err := removeDeadLinks(home, filepath.Join(home, ".local", "bin"), filepath.Join(home, ".local", "lib", "node_modules", "x")); err == nil {
		t.Error("a bin linked out of the home: no error")
	}
	if _, err := os.Lstat(filepath.Join(bin, "x")); err != nil {
		t.Errorf("the link out of the home was followed: %v", err)
	}

	// Inside a home, a missing bin or home: nothing to do.
	home = t.TempDir()
	hbin := filepath.Join(home, ".local", "bin")
	if err := removeDeadLinks(home, hbin, filepath.Join(home, ".local", "lib", "node_modules", "x")); err != nil {
		t.Errorf("missing bin: %v", err)
	}
	if err := removeDeadLinks(filepath.Join(home, "gone"), filepath.Join(home, "gone", ".local", "bin"), dir); err != nil {
		t.Errorf("missing home: %v", err)
	}
	if err := os.MkdirAll(hbin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../lib/node_modules/@s/x/x.js", filepath.Join(hbin, "x")); err != nil {
		t.Fatal(err)
	}
	if err := removeDeadLinks(home, hbin, filepath.Join(home, ".local", "lib", "node_modules", "@s", "x")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(hbin, "x")); err == nil {
		t.Error("the user's link stayed")
	}
	// bin outside within: an error.
	if err := removeDeadLinks(home, prefix, dir); err == nil {
		t.Error("bin outside within: no error")
	}
}

// Create, Update and Delete for a user, the user running the test, with an
// npm that installs x 1.0.0 with a command, or fails after linking it.
func TestNpmPackageCreateAndDelete(t *testing.T) {
	home := realTempDir(t)
	goFakeUser(t, goCurrentUser(t), home)
	dir, bin := home+"/.local/lib/node_modules/x", home+"/.local/bin"
	tools := t.TempDir()
	argsLog := fakeTool(t, tools, "npm", `case $1 in
--version) echo 10.9.9 ;;
install)
	if [ -e `+tools+`/fail-early ]; then exit 1; fi
	mkdir -p `+dir+" "+bin+`
	ln -sf ../lib/node_modules/x/x.js `+bin+`/x
	if [ -e `+tools+`/fail ]; then rm -rf `+dir+`; echo 'npm error boom' >&2; exit 1; fi
	touch `+dir+`/x.js
	echo '{"name":"x","version":"1.0.0","bin":"x.js"}' > `+dir+`/package.json ;;
uninstall) rm -rf `+dir+" "+bin+`/x ;;
esac
`)
	onPath(t, tools)
	c := &resource.Ctx{Context: context.Background()}
	s := &NpmPackageSpec{Name: "x", User: goCurrentUser(t)}
	g := npmImpl{}
	uninstalls := func() int {
		n := 0
		for _, l := range readLines(t, argsLog) {
			if strings.HasPrefix(l, "uninstall ") {
				n++
			}
		}
		return n
	}
	gone := func(what string, paths ...string) {
		t.Helper()
		for _, p := range paths {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Errorf("%s left %s: %v", what, p, err)
			}
		}
	}

	// A failed create leaves nothing, the link npm leaves included.
	npmWriteFile(t, tools+"/fail", "")
	if _, err := g.Create(c, s, nil); err == nil || !strings.Contains(err.Error(), "npm error boom") {
		t.Fatalf("failed create: %v", err)
	}
	gone("a failed create", dir, bin+"/x")
	os.Remove(tools + "/fail")

	// What the check refuses goes too, also over an alias npm replaced.
	pinned := &NpmPackageSpec{Name: "x", User: s.User, Version: "2.0.0"}
	if _, err := g.Create(c, pinned, nil); err == nil || !strings.Contains(err.Error(), "installed version 1.0.0, not 2.0.0") {
		t.Fatalf("refused create: %v", err)
	}
	gone("a refused create", dir, bin+"/x")
	npmWriteFile(t, dir+"/package.json", `{"name":"y","version":"1.0.0"}`)
	if _, err := g.Create(c, pinned, nil); err == nil {
		t.Fatal("refused create over an alias: no error")
	}
	gone("a refused create over an alias", dir, bin+"/x")
	// An alias npm fails to replace stays.
	npmWriteFile(t, dir+"/package.json", `{"name":"y","version":"1.0.0"}`)
	npmWriteFile(t, tools+"/fail-early", "")
	runs := uninstalls()
	if _, err := g.Create(c, s, nil); err == nil || uninstalls() != runs {
		t.Fatalf("failed create over an alias: %v, %d uninstalls", err, uninstalls()-runs)
	}
	os.Remove(tools + "/fail-early")
	if _, err := g.Create(c, s, nil); err != nil {
		t.Fatal(err)
	}

	// Adopted as it is: npm does not run.
	runs = len(readLines(t, argsLog))
	if _, err := g.Create(c, s, &npmObserved{}); err != nil || len(readLines(t, argsLog)) != runs {
		t.Fatalf("adopt: %v", err)
	}

	// Deleted, with a link to its files that npm does not know; again:
	// nothing to do.
	if err := os.Symlink("../lib/node_modules/x/old.js", bin+"/old"); err != nil {
		t.Fatal(err)
	}
	if err := g.Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	gone("delete", dir, bin+"/x", bin+"/old")
	if err := g.Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}

	// npm deletes whatever is at the command's name: another program there
	// stays, and a link of the package's that leads to its file another way
	// goes.
	if _, err := g.Create(c, s, nil); err != nil {
		t.Fatal(err)
	}
	os.Remove(bin + "/x")
	npmWriteFile(t, bin+"/x", "mine")
	if err := g.Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(bin + "/x"); string(b) != "mine" {
		t.Errorf("another program at the command's name: %q, %v", b, err)
	}
	gone("delete beside another program", dir, bin+"/.tend-kept-x")
	os.Remove(bin + "/x")
	if _, err := g.Create(c, s, nil); err != nil {
		t.Fatal(err)
	}
	os.Remove(bin + "/x")
	if err := os.Symlink(home+"/.local", home+"/other"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../other/lib/node_modules/x/x.js", bin+"/x"); err != nil {
		t.Fatal(err)
	}
	if err := g.Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	gone("delete of a package linked another way", dir, bin+"/x")

	// What a killed npm left goes: the old version hidden beside the
	// package, whether npm installs or uninstalls next. A program that was
	// aside when an uninstall was killed gets its name back, unless
	// something else has it.
	hidden := filepath.Dir(dir) + "/" + npmHidden(dir)
	npmWriteFile(t, hidden+"/package.json", `{"name":"x","version":"0.9.0"}`)
	hiddenLink := bin + "/" + npmHidden(bin+"/x")
	if err := os.Symlink("../lib/node_modules/x/x.js", hiddenLink); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Create(c, s, nil); err != nil {
		t.Fatal(err)
	}
	gone("create after a killed npm", hidden, hiddenLink)
	npmWriteFile(t, hidden+"/package.json", `{"name":"x","version":"0.9.0"}`)
	os.Remove(bin + "/x")
	npmWriteFile(t, bin+"/.tend-kept-x", "mine")
	npmWriteFile(t, bin+"/.tend-kept-y", "old")
	npmWriteFile(t, bin+"/y", "new")
	if err := g.Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	gone("delete after a killed npm", dir, hidden, bin+"/.tend-kept-x")
	for name, want := range map[string]string{"x": "mine", "y": "new", ".tend-kept-y": "old"} {
		if b, err := os.ReadFile(filepath.Join(bin, name)); string(b) != want {
			t.Errorf("%s: %q, %v, want %q", name, b, err, want)
		}
	}
	// One that waits is never overwritten: the removal fails, and all stays.
	npmWriteFile(t, dir+"/package.json", `{"name":"x","version":"1.0.0","bin":"x.js"}`)
	npmWriteFile(t, bin+"/.tend-kept-x", "old")
	npmWriteFile(t, bin+"/x", "mine")
	runs = uninstalls()
	if err := g.Delete(c, s, struct{}{}); err == nil || !strings.Contains(err.Error(), bin+"/.tend-kept-x was at "+bin+"/x before") || uninstalls() != runs {
		t.Errorf("delete with a program aside and another at its name: %v", err)
	}
	for name, want := range map[string]string{"x": "mine", ".tend-kept-x": "old"} {
		if b, err := os.ReadFile(filepath.Join(bin, name)); string(b) != want {
			t.Errorf("%s: %q, %v, want %q", name, b, err, want)
		}
	}
	os.RemoveAll(dir)
	os.Remove(bin + "/x")
	os.Remove(bin + "/.tend-kept-x")

	// Killed before it had unpacked the new version's package.json, npm
	// leaves no package of the name: all of it goes, but an alias stays, and
	// so does a directory without a hidden copy beside it.
	npmWriteFile(t, hidden+"/package.json", `{"name":"x","version":"0.9.0"}`)
	npmWriteFile(t, dir+"/README", "")
	if err := g.Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	gone("delete after npm was killed unpacking", dir, hidden)
	npmWriteFile(t, dir+"/README", "")
	if err := g.Delete(c, s, struct{}{}); err != nil || !exists(dir+"/README") {
		t.Errorf("a directory that is no package's: %v", err)
	}
	npmWriteFile(t, hidden+"/package.json", `{"name":"x","version":"0.9.0"}`)
	npmWriteFile(t, dir+"/package.json", `{"name":"y","version":"1.0.0"}`)
	if err := g.Delete(c, s, struct{}{}); err != nil || !exists(dir+"/package.json") {
		t.Errorf("an alias beside a hidden copy: %v", err)
	}
	gone("delete beside an alias", hidden)
	os.RemoveAll(dir)

	// Deleted by hand but for its command, and npm gone: the link goes.
	if err := os.Symlink("../lib/node_modules/x/x.js", bin+"/x"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tools + "/npm"); err != nil {
		t.Fatal(err)
	}
	if err := g.Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	gone("delete without npm", bin+"/x")

	// An alias is not the package, nor is a link npm link made.
	npmWriteFile(t, dir+"/package.json", `{"name":"y","version":"1.0.0"}`)
	if err := g.Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir + "/package.json"); err != nil {
		t.Errorf("the alias: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, dir); err != nil {
		t.Fatal(err)
	}
	if err := g.Delete(c, s, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); err != nil {
		t.Errorf("the link: %v", err)
	}
}

func TestCheckNpm(t *testing.T) {
	path := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	c := &resource.Ctx{Context: context.Background()}
	if _, _, err := checkNpm(c, everyUser); err == nil || err.Error() != npmTool.missing("root").Error() {
		t.Errorf("no npm: %v", err)
	}
	// As the user running the test: only root runs a command as root.
	t.Setenv("PATH", path)
	home := realTempDir(t)
	goFakeUser(t, goCurrentUser(t), home)
	sc, _, err := toolScope(c, goCurrentUser(t))
	if err != nil {
		t.Fatal(err)
	}
	path = os.Getenv("PATH")
	for _, tc := range []struct{ out, version, want string }{
		{`printf '\n6.14.11\n'`, "6.14.11", "npm 6.14.11 is too old: npm_package needs 7 or later"},
		{`echo 'npm warn x' >&2; echo 10.9.9`, "10.9.9", ""},
		{`echo 7.0.0`, "7.0.0", ""},
		{`echo 'npm error broken' >&2; exit 1`, "", "npm: exit status 1\nnpm error broken"},
		{`echo $((n + 10)).0.0`, "11.0.0", ""},
	} {
		dir := t.TempDir()
		t.Setenv("PATH", dir+":"+path)
		fakeTool(t, dir, "npm", tc.out)
		c := &resource.Ctx{Context: context.Background()}
		npm, version, err := checkNpm(c, sc)
		if version != tc.version || (tc.want == "") != (err == nil) || err != nil && !strings.HasSuffix(err.Error(), tc.want) {
			t.Errorf("%s: %q, %q, %v; want %q", tc.out, npm, version, err, tc.want)
		}
		if err == nil && npm != filepath.Join(dir, "npm") {
			t.Errorf("%s: npm is %q", tc.out, npm)
		}
		if args := readLines(t, filepath.Join(dir, "npm.args")); !slices.Equal(args, []string{"--version --no-update-notifier"}) {
			t.Errorf("%s: npm ran with %q", tc.out, args)
		}
	}
	// Asked again in the same run, which may have installed another npm.
	if _, version, err := checkNpm(c, sc); err != nil || version != "12.0.0" {
		t.Errorf("checked again: %q, %v", version, err)
	}
}

// npm 12 runs no install script and fetches no URL unless it is allowed, and
// up to 11 a flag that allows them could only take something away.
func TestNpmAllow(t *testing.T) {
	home := realTempDir(t)
	goFakeUser(t, goCurrentUser(t), home)
	c := &resource.Ctx{Context: context.Background()}
	sc, _, err := toolScope(c, goCurrentUser(t))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	argsLog := fakeTool(t, dir, "npm", `printf 'allow-git=%s\nallow-remote=%s\n' $(cat `+dir+`/config)`)
	const git, tarball = "git+https://h/o/r.git#v1", "https://h/t.tgz"
	const strict, all = "--strict-allow-scripts", "--dangerously-allow-all-scripts"
	const none = "none none"
	for _, tc := range []struct {
		version string
		spec    NpmPackageSpec
		config  string // .npmrc's allow-git and allow-remote; "" when npm is not asked
		want    []string
	}{
		{"7.0.0", NpmPackageSpec{Name: "x"}, "", nil},
		{"11.21.3", NpmPackageSpec{Name: "x"}, "", nil},
		{"11.21.3", NpmPackageSpec{Name: "x", BuildScripts: true, Source: git}, "", nil},
		{"12.0.0", NpmPackageSpec{Name: "x"}, "", []string{strict}},
		{"12.2.3", NpmPackageSpec{Name: "x", BuildScripts: true}, "", []string{all}},
		{"13.0.0", NpmPackageSpec{Name: "x", Source: "/var/tmp/t.tgz"}, "", []string{strict}},
		{"12.2.3", NpmPackageSpec{Name: "x", Source: git}, none, []string{strict, "--allow-git=root", "--allow-remote=root"}},
		{"12.2.3", NpmPackageSpec{Name: "x", Source: tarball, BuildScripts: true}, none, []string{all, "--allow-git=root", "--allow-remote=root"}},
		// .npmrc allows the dependencies too.
		{"12.2.3", NpmPackageSpec{Name: "x", Source: git}, "all none", []string{strict, "--allow-remote=root"}},
		{"12.2.3", NpmPackageSpec{Name: "x", Source: git}, "root all", []string{strict}},
	} {
		os.Remove(argsLog)
		npmWriteFile(t, dir+"/config", tc.config)
		got, err := npmAllow(c, sc, dir+"/npm", tc.version, &tc.spec)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("npm %s, %+v, %q: %q, %v; want %q", tc.version, tc.spec, tc.config, got, err, tc.want)
		}
		asked := ""
		if tc.config != "" {
			asked = "config --global --prefix " + home + "/.local --no-fund --no-audit --no-update-notifier get allow-git allow-remote\n"
		}
		if args, _ := os.ReadFile(argsLog); string(args) != asked {
			t.Errorf("npm %s, %+v: npm ran with %q", tc.version, tc.spec, args)
		}
	}
}

// fakeNpm is an npm of the user who runs the test. Files in tools say what it does:
// version is its version, and config what npm config get prints. The scripts of
// the package in refused are not allowed; with gyp, x has a binding.gyp, which
// npm sees once x is unpacked. --strict-allow-scripts needs the prefix's lib, and
// says nothing of bundled packages, which query lists. The first run with the
// argument in slow hangs.
type fakeNpm struct {
	t                             *testing.T
	home, modules, tools, argsLog string
}

func newFakeNpm(t *testing.T, version string) fakeNpm {
	t.Helper()
	home := realTempDir(t)
	goFakeUser(t, goCurrentUser(t), home)
	modules := home + "/.local/lib/node_modules"
	tools := t.TempDir()
	argsLog := fakeTool(t, tools, "npm", `
strict() {
	case " $* " in *" --strict-allow-scripts "*) ;; *) return 0 ;; esac
	[ -d `+home+`/.local/lib ] || { echo 'npm error code ENOENT' >&2; exit 254; }
	if [ -e `+tools+`/refused ]; then
		scripts="$(cat `+tools+`/refused) (postinstall: node install.js)"
	elif [ -e `+modules+`/x/binding.gyp ]; then
		scripts='x@1.0.0 (install: node-gyp rebuild)'
	else
		return 0
	fi
	echo 'npm error code ESTRICTALLOWSCRIPTS' >&2
	echo "npm error   $scripts" >&2
	exit 1
}
case " $* " in *" $(cat `+tools+`/slow 2>/dev/null || echo none) "*)
	rm `+tools+`/slow
	sleep 60 ;;
esac
for name; do :; done
name=${name%@*}
case $1 in
--version) cat `+tools+`/version ;;
install)
	strict "$@"
	case " $* " in *" --dry-run "*) exit 0 ;; esac
	mkdir -p `+modules+`/$name
	[ ! -e `+tools+`/gyp ] || echo '{}' > `+modules+`/x/binding.gyp
	echo '{"name":"'$name'","version":"1.0.0"}' > `+modules+`/$name/package.json ;;
query) cat `+tools+`/bundled 2>/dev/null || echo '[]' ;;
config) cat `+tools+`/config ;;
rebuild) strict "$@" ;;
uninstall) rm -rf `+modules+`/$name ;;
esac
`)
	onPath(t, tools)
	n := fakeNpm{t, home, modules, tools, argsLog}
	n.set("version", version)
	return n
}

func (n fakeNpm) set(file, content string) {
	n.t.Helper()
	npmWriteFile(n.t, n.tools+"/"+file, content)
}

// ran are the subcommands that npm ran since the last call, each with its own
// flags.
func (n fakeNpm) ran() (cmds []string) {
	n.t.Helper()
	for _, l := range readLines(n.t, n.argsLog) {
		if sub, rest, ok := strings.Cut(l, " --global --prefix "+n.home+"/.local --no-fund --no-audit --no-update-notifier "); ok {
			cmds = append(cmds, sub+" "+rest)
		}
	}
	os.Remove(n.argsLog)
	return cmds
}

// What npm 12 runs to install x 1.0.0 without build_scripts, and to find what it
// left out then.
const (
	npmInstallX = "install --strict-allow-scripts x@1.0.0"
	npmCheckX   = "install --strict-allow-scripts --dry-run --prefer-offline x@1.0.0"
	npmBundledX = `query [name="x"] .bundled`
)

// Install scripts with an npm that is 11 at first and then 12.
func TestNpmPackageBuildScripts(t *testing.T) {
	n := newFakeNpm(t, "11.21.3")
	home, modules, tools, ran := n.home, n.modules, n.tools, n.ran
	c := &resource.Ctx{Context: context.Background()}
	g := npmImpl{}
	s := &NpmPackageSpec{Name: "x", User: goCurrentUser(t)}

	// Up to 11 npm runs them, and is told nothing.
	n.set("refused", "x@1.0.0")
	if _, err := g.Create(c, s, nil); err != nil {
		t.Fatal(err)
	}
	if got := ran(); !slices.Equal(got, []string{"install x"}) {
		t.Fatalf("npm 11: %q", got)
	}
	if err := os.RemoveAll(home + "/.local"); err != nil {
		t.Fatal(err)
	}

	// Another npm in the same run.
	n.set("version", "12.2.3")
	if _, err := g.Create(c, s, nil); err == nil || !strings.Contains(err.Error(), "x@1.0.0 (postinstall: node install.js)") || !strings.HasSuffix(err.Error(), npmScriptsHint) {
		t.Fatalf("npm 12: %v", err)
	}
	if got := ran(); !slices.Equal(got, []string{"install --strict-allow-scripts x"}) {
		t.Fatalf("npm 12: %q", got)
	}
	allowed := *s
	allowed.BuildScripts = true
	if _, err := g.Create(c, &allowed, nil); err != nil {
		t.Fatal(err)
	}
	if got := ran(); !slices.Equal(got, []string{"install --dangerously-allow-all-scripts x"}) {
		t.Fatalf("npm 12 with build_scripts: %q", got)
	}

	// A version that ignore_changes keeps, of a source that has another: built
	// again.
	kept := &NpmPackageSpec{Name: "x", User: s.User, Version: "2.0.0", Source: "/var/tmp/x.tgz"}
	current := npmObserved{Version: "2.0.0"}
	if err := g.Update(c, kept, current, struct{}{}); err == nil || !strings.HasSuffix(err.Error(), npmScriptsHint) {
		t.Fatalf("rebuild: %v", err)
	}
	if got := ran(); !slices.Equal(got, []string{npmBundledX, "rebuild --strict-allow-scripts x"}) {
		t.Fatalf("rebuild: %q", got)
	}
	// The scripts of another package, which npm does not build.
	n.set("refused", "@s/x@1.0.0")
	if err := g.Update(c, kept, current, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := ran(); !slices.Equal(got, []string{npmBundledX, "rebuild --strict-allow-scripts x", "rebuild x"}) {
		t.Fatalf("rebuild beside another: %q", got)
	}
	keptAllowed := *kept
	keptAllowed.BuildScripts = true
	if err := g.Update(c, &keptAllowed, current, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := ran(); !slices.Equal(got, []string{"rebuild --dangerously-allow-all-scripts x"}) {
		t.Fatalf("rebuild with build_scripts: %q", got)
	}

	// Nothing to run: npm is asked again once x is there.
	if err := os.Remove(tools + "/refused"); err != nil {
		t.Fatal(err)
	}
	pinned := &NpmPackageSpec{Name: "x", User: s.User, Version: "1.0.0"}
	if err := g.Update(c, pinned, npmObserved{Version: "0.9.0"}, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if got := ran(); !slices.Equal(got, []string{npmInstallX, npmCheckX, npmBundledX}) {
		t.Fatalf("without scripts: %q", got)
	}

	// A binding.gyp that npm meets only then. Neither an update nor a create
	// leaves x, which would read as installed.
	n.set("gyp", "")
	for what, apply := range map[string]func() error{
		"update": func() error { return g.Update(c, pinned, npmObserved{Version: "0.9.0"}, struct{}{}) },
		"create": func() error { _, err := g.Create(c, pinned, nil); return err },
	} {
		if err := os.RemoveAll(modules + "/x"); err != nil {
			t.Fatal(err)
		}
		if what == "update" {
			npmWriteFile(t, modules+"/x/package.json", `{"name":"x","version":"0.9.0"}`)
		}
		if err := apply(); err == nil || !strings.Contains(err.Error(), "x@1.0.0 (install: node-gyp rebuild)") || !strings.HasSuffix(err.Error(), npmScriptsHint) {
			t.Fatalf("%s with a binding.gyp: %v", what, err)
		}
		if got := ran(); !slices.Equal(got, []string{npmInstallX, npmCheckX, "uninstall x"}) {
			t.Fatalf("%s with a binding.gyp: %q", what, got)
		}
		if _, exists, err := g.Read(c, pinned); err != nil || exists {
			t.Fatalf("%s with a binding.gyp: x is there: %v", what, err)
		}
	}
}

// npm 12 leaves out the install scripts of what x and its dependencies bundle, and
// does not tell.
func TestNpmPackageBundledScripts(t *testing.T) {
	n := newFakeNpm(t, "12.2.3")
	c := &resource.Ctx{Context: context.Background()}
	g := npmImpl{}
	user := goCurrentUser(t)
	x := &NpmPackageSpec{Name: "x", User: user, Version: "1.0.0"}
	// A version that ignore_changes keeps, of a source that has another: built
	// again.
	kept := &NpmPackageSpec{Name: "x", User: user, Version: "2.0.0", Source: "/var/tmp/x.tgz"}
	const config = "config get dangerously-allow-all-scripts ignore-scripts"
	const none = "dangerously-allow-all-scripts=false\nignore-scripts=false\n"
	for _, tc := range []struct {
		name, bundled string
		config        string // "" when npm is not asked
		left          string // what the error names; "" for none
	}{
		{"nothing", `[]`, "", ""},
		{"install scripts", `[{"pkgid":"b@1.0.0","location":"node_modules/x/node_modules/b","scripts":{"postinstall":"node install.js"}},
			{"pkgid":"@s/o@1.0.0","location":"node_modules/x/node_modules/@s/o"},
			{"pkgid":"@s/a@2.0.0","location":"node_modules/x/node_modules/@s/o/node_modules/@s/a","scripts":{"preinstall":"true","postinstall":"make"}}]`, none, "  @s/a@2.0.0 (preinstall: true; postinstall: make)\n  b@1.0.0 (postinstall: node install.js)"},
		{"a binding.gyp", `[{"pkgid":"gyp@1.0.0","location":"node_modules/x/node_modules/gyp"}]`, none, "  gyp@1.0.0 (install: node-gyp rebuild)"},
		{"a binding.gyp that npm does not build", `[{"pkgid":"gyp@1.0.0","location":"node_modules/x/node_modules/gyp","gypfile":false}]`, "", ""},
		{"other scripts", `[{"pkgid":"b@1.0.0","location":"node_modules/x/node_modules/b","scripts":{"prepare":"tsc","test":"true"}}]`, "", ""},
		{"another package's x", `[{"pkgid":"b@1.0.0","location":"node_modules/y/node_modules/x/node_modules/b","scripts":{"install":"true"}}]`, "", ""},
		{".npmrc, which allows all", `[{"pkgid":"b@1.0.0","location":"node_modules/x/node_modules/b","scripts":{"install":"true"}}]`,
			"dangerously-allow-all-scripts=true\nignore-scripts=false\n", ""},
	} {
		n.set("bundled", tc.bundled)
		n.set("config", tc.config)
		asked := []string{npmBundledX}
		if tc.config != "" {
			asked = append(asked, config)
		}
		npmWriteFile(t, n.modules+"/x/package.json", `{"name":"x","version":"1.0.0"}`)
		npmWriteFile(t, n.modules+"/x/node_modules/gyp/binding.gyp", "{}")
		rebuild, update := asked, slices.Concat([]string{npmInstallX, npmCheckX}, asked)
		want := ""
		if tc.left == "" {
			rebuild = append(slices.Clone(rebuild), "rebuild --strict-allow-scripts x")
		} else {
			want = "npm leaves out the install scripts of packages that x bundles:\n" + tc.left + "\n" + npmScriptsHint
			update = append(update, "uninstall x")
		}
		// The rebuild first: it leaves x there.
		for _, step := range []struct {
			name string
			err  error
			ran  []string
			want []string
		}{
			{"rebuild", g.Update(c, kept, npmObserved{Version: "2.0.0"}, struct{}{}), n.ran(), rebuild},
			{"update", g.Update(c, x, npmObserved{Version: "0.9.0"}, struct{}{}), n.ran(), update},
		} {
			if (step.err == nil) != (want == "") || step.err != nil && step.err.Error() != want || !slices.Equal(step.ran, step.want) {
				t.Errorf("%s, %s: %v, ran %q; want %q, %q", tc.name, step.name, step.err, step.ran, want, step.want)
			}
		}
		if _, exists, err := g.Read(c, x); err != nil || exists != (want == "") {
			t.Errorf("%s: x is there: %v, %v", tc.name, exists, err)
		}
	}

	// What a dependency bundles and x does not: npm would run the script when it
	// installs x, and never when it builds x again.
	n.set("bundled", `[{"pkgid":"b@1.0.0","location":"node_modules/x/node_modules/@s/o/node_modules/b","scripts":{"install":"true"}}]`)
	n.set("config", none)
	npmWriteFile(t, n.modules+"/x/package.json", `{"name":"x","version":"1.0.0"}`)
	if err := g.Update(c, kept, npmObserved{Version: "2.0.0"}, struct{}{}); err != nil {
		t.Errorf("rebuild with a dependency's bundle: %v", err)
	}
	if got := n.ran(); !slices.Equal(got, []string{npmBundledX, "rebuild --strict-allow-scripts x"}) {
		t.Errorf("rebuild with a dependency's bundle: %q", got)
	}
	if err := g.Update(c, x, npmObserved{Version: "0.9.0"}, struct{}{}); err == nil || !strings.Contains(err.Error(), "\n  b@1.0.0 (install: true)\n") {
		t.Errorf("update with a dependency's bundle: %v", err)
	}
	if got := n.ran(); !slices.Equal(got, []string{npmInstallX, npmCheckX, npmBundledX, config, "uninstall x"}) {
		t.Errorf("update with a dependency's bundle: %q", got)
	}

	// npm itself is not asked: it may now be one that does not know the question,
	// and would be removed.
	if _, err := g.Create(c, &NpmPackageSpec{Name: "npm", User: user, Version: "1.0.0"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := n.ran(); !slices.Equal(got, []string{"install --strict-allow-scripts npm@1.0.0"}) {
		t.Fatalf("npm itself: %q", got)
	}
}

// The run is stopped while npm is asked what it left out: that is no answer, and x,
// which works, stays.
func TestNpmPackageInterruptedCheck(t *testing.T) {
	n := newFakeNpm(t, "12.2.3")
	g := npmImpl{}
	x := &NpmPackageSpec{Name: "x", User: goCurrentUser(t), Version: "1.0.0"}
	for slow, want := range map[string][]string{
		"--dry-run": {npmInstallX, npmCheckX, npmCheckX, npmBundledX},
		"query":     {npmInstallX, npmCheckX, npmBundledX, npmCheckX, npmBundledX},
	} {
		npmWriteFile(t, n.modules+"/x/package.json", `{"name":"x","version":"0.9.0"}`)
		n.set("slow", slow)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(n.tools + "/slow"); err != nil {
					cancel() // npm hangs
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		c := &resource.Ctx{Context: resource.WithInterrupt(ctx)}
		if err := g.Update(c, x, npmObserved{Version: "0.9.0"}, struct{}{}); err != nil {
			t.Errorf("%s: %v", slow, err)
		}
		if got := n.ran(); !slices.Equal(got, want) {
			t.Errorf("%s: ran %q", slow, got)
		}
		if o, exists, err := g.Read(c, x); err != nil || !exists || o.Version != "1.0.0" {
			t.Errorf("%s: x is %+v, %v, %v", slow, o, exists, err)
		}
	}
}
