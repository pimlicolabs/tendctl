package resources

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestPnpmPackageSpecNormalize(t *testing.T) {
	for _, s := range []PnpmPackageSpec{
		{User: "dev", Name: "typescript"},
		{User: "root", Name: "typescript", Version: "5.4.5"},
		{User: "dev", Name: "@biomejs/biome", Version: "1.0.0-beta.1"},
		{User: "dev", Name: "JSONStream", Version: "1.0.0"},
		{User: "tend_test", Name: "esbuild", BuildScripts: true},
		{User: "dev", Name: "@Scope/Pkg"},
	} {
		want := s
		if err := s.Normalize(); err != nil {
			t.Errorf("%+v: %v", want, err)
		}
		if s != want {
			t.Errorf("%+v normalized to %+v", want, s)
		}
		if id := (pnpmPackageImpl{}).ID(&s); id != s.User+": "+s.Name {
			t.Errorf("ID %q", id)
		}
	}
	const nameHint = `: the version goes in version; URLs, paths and aliases are not supported`
	for _, c := range []struct {
		s   PnpmPackageSpec
		err string
	}{
		{PnpmPackageSpec{Name: "typescript"}, "user must be set: pnpm keeps global packages in a user's home; packages for every user are npm_package's"},
		{PnpmPackageSpec{User: "-dev", Name: "typescript"}, `user "-dev" must be a user or group name`},
		{PnpmPackageSpec{User: "a b", Name: "typescript"}, `user "a b" must be a user or group name`},
		{PnpmPackageSpec{User: "123", Name: "typescript"}, `user "123" must be a user or group name`},
		{PnpmPackageSpec{User: "dev"}, `name "" must be an npm package name`},
		{PnpmPackageSpec{User: "dev", Name: "typescript@5"}, `name "typescript@5" must be an npm package name, such as "typescript" or "@vue/cli"` + nameHint},
		{PnpmPackageSpec{User: "dev", Name: "react; rm -rf /"}, nameHint},
		{PnpmPackageSpec{User: "dev", Name: "https://example.com/x.tgz"}, nameHint},
		{PnpmPackageSpec{User: "dev", Name: "./pkg"}, nameHint},
		{PnpmPackageSpec{User: "dev", Name: "/opt/pkg"}, nameHint},
		{PnpmPackageSpec{User: "dev", Name: "github:user/repo"}, nameHint},
		{PnpmPackageSpec{User: "dev", Name: "npm:typescript"}, nameHint},
		{PnpmPackageSpec{User: "dev", Name: "@scope"}, nameHint},
		{PnpmPackageSpec{User: "dev", Name: ".hidden"}, nameHint},
		{PnpmPackageSpec{User: "dev", Name: "_x"}, nameHint},
		{PnpmPackageSpec{User: "dev", Name: "-x"}, nameHint},
		{PnpmPackageSpec{User: "dev", Name: strings.Repeat("a", 215)}, nameHint},
		{PnpmPackageSpec{User: "dev", Name: "typescript", Version: "latest"}, `version "latest" must be one exact version, such as "1.2.3": not a range or a tag`},
		{PnpmPackageSpec{User: "dev", Name: "typescript", Version: "^5"}, `not a range or a tag`},
		{PnpmPackageSpec{User: "dev", Name: "typescript", Version: "~5.4"}, `not a range or a tag`},
		{PnpmPackageSpec{User: "dev", Name: "typescript", Version: "5"}, `not a range or a tag`},
		{PnpmPackageSpec{User: "dev", Name: "typescript", Version: "5.4"}, `not a range or a tag`},
		{PnpmPackageSpec{User: "dev", Name: "typescript", Version: "5.4.5 || 6"}, `not a range or a tag`},
		{PnpmPackageSpec{User: "dev", Name: "typescript", Version: "v5.4.5"}, `version "v5.4.5" must be one exact version: write it without the "v"`},
		{PnpmPackageSpec{User: "dev", Name: "typescript", Version: "=5.4.5"}, `version "=5.4.5" must be one exact version: write it without the "="`},
		// Publishing drops build metadata, and pnpm installs and lists
		// 7.6.0 for 7.6.0+build.1.
		{PnpmPackageSpec{User: "dev", Name: "semver", Version: "7.6.0+build.1"}, `version "7.6.0+build.1" must have no build metadata (+build.1): packages are published without it; write "7.6.0"`},
		{PnpmPackageSpec{User: "dev", Name: "semver", Version: "1.0.0-beta.1+exp.sha.5114f85"}, `write "1.0.0-beta.1"`},
	} {
		if err := c.s.Normalize(); err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%+v: %v, want %q", c.s, err, c.err)
		}
	}
}

// Outputs of pnpm list --global --depth=0 --json, captured.
const (
	pnpm10Empty = `[
  {
    "path": "/home/tester/.local/share/pnpm/global/5",
    "private": false
  }
]
`
	pnpm10List = `[
  {
    "path": "/home/tester/.local/share/pnpm/global/5",
    "private": false,
    "dependencies": {
      "@types/semver": {
        "from": "@types/semver",
        "version": "7.5.8",
        "resolved": "https://registry.npmjs.org/@types/semver/-/semver-7.5.8.tgz",
        "path": "/home/tester/.local/share/pnpm/global/5/.pnpm/@types+semver@7.5.8/node_modules/@types/semver"
      },
      "semver": {
        "from": "semver",
        "version": "7.6.0",
        "resolved": "https://registry.npmjs.org/semver/-/semver-7.6.0.tgz",
        "path": "/home/tester/.local/share/pnpm/global/5/.pnpm/semver@7.6.0/node_modules/semver"
      }
    }
  }
]
`
	pnpm11List = `[
  {
    "path": "/home/tester/.local/share/pnpm/global/v11",
    "private": true,
    "dependencies": {
      "@types/semver": {
        "from": "@types/semver",
        "version": "7.5.8",
        "path": "/home/tester/.local/share/pnpm/global/v11/c2-1a297f1e430-5b410239e51a0faa/node_modules/@types/semver"
      },
      "semver": {
        "from": "semver",
        "version": "7.6.0",
        "path": "/home/tester/.local/share/pnpm/global/v11/b0-1a297f1d743-f95efd3e4c85db10/node_modules/semver"
      }
    }
  }
]
`
	pnpm12Empty = `[
  {
    "path": "/home/tester/.local/share/pnpm/global/v11",
    "private": true,
    "dependencies": {}
  }
]
`
	pnpm12List = `[
  {
    "path": "/home/tester/.local/share/pnpm/global/v11",
    "private": true,
    "dependencies": {
      "@types/semver": {
        "from": "@types/semver",
        "version": "7.5.8",
        "path": "/home/tester/.local/share/pnpm/global/v11/14dd-18f33add95856bfe-0/node_modules/@types/semver"
      },
      "semver": {
        "from": "semver",
        "version": "7.6.2",
        "path": "/home/tester/.local/share/pnpm/global/v11/155c-18f33adeca2e8f4e-0/node_modules/semver"
      }
    }
  }
]
`
)

func TestParsePnpmList(t *testing.T) {
	semver := func(version, path string) map[string]pnpmGlobal {
		return map[string]pnpmGlobal{"semver": {Version: version, Path: path}}
	}
	types := func(m map[string]pnpmGlobal, path string) map[string]pnpmGlobal {
		m["@types/semver"] = pnpmGlobal{Version: "7.5.8", Path: path}
		return m
	}
	for _, c := range []struct {
		name, out string
		want      map[string]pnpmGlobal
	}{
		{"pnpm 10, none", pnpm10Empty, map[string]pnpmGlobal{}},
		{"pnpm 10", pnpm10List, types(semver("7.6.0", "/home/tester/.local/share/pnpm/global/5/.pnpm/semver@7.6.0/node_modules/semver"),
			"/home/tester/.local/share/pnpm/global/5/.pnpm/@types+semver@7.5.8/node_modules/@types/semver")},
		{"pnpm 11", pnpm11List, types(semver("7.6.0", "/home/tester/.local/share/pnpm/global/v11/b0-1a297f1d743-f95efd3e4c85db10/node_modules/semver"),
			"/home/tester/.local/share/pnpm/global/v11/c2-1a297f1e430-5b410239e51a0faa/node_modules/@types/semver")},
		{"pnpm 12, none", pnpm12Empty, map[string]pnpmGlobal{}},
		{"pnpm 12", pnpm12List, types(semver("7.6.2", "/home/tester/.local/share/pnpm/global/v11/155c-18f33adeca2e8f4e-0/node_modules/semver"),
			"/home/tester/.local/share/pnpm/global/v11/14dd-18f33add95856bfe-0/node_modules/@types/semver")},
		{"a warning first", "[WARN] Using --global skips the package manager check for this project\n" + pnpm12List,
			types(semver("7.6.2", "/home/tester/.local/share/pnpm/global/v11/155c-18f33adeca2e8f4e-0/node_modules/semver"),
				"/home/tester/.local/share/pnpm/global/v11/14dd-18f33add95856bfe-0/node_modules/@types/semver")},
		{"corepack's notice first", "! Corepack is about to download https://registry.npmjs.org/pnpm/-/pnpm-10.34.10.tgz\n" + pnpm10Empty, map[string]pnpmGlobal{}},
		{"text after it", pnpm10Empty + "Update available! 10.34.10 → 12.30.1.\n", map[string]pnpmGlobal{}},
		{"an empty array", "[]\n", map[string]pnpmGlobal{}},
		{"on one line", `[{"path":"/g","dependencies":{"semver":{"version":"7.6.0","path":"/g/semver"}}}]`, semver("7.6.0", "/g/semver")},
		{"CRLF", "[\r\n]\r\n", map[string]pnpmGlobal{}},
		// pyinfra's fact fixtures: a project's own list, with groups pnpm add
		// --global does not use, linked and unsaved dependencies.
		{"pyinfra's packages", `[
  {
    "path": "/root/.local/share/pnpm/global/5",
    "private": true,
    "dependencies": {
      "@types/node": {
        "from": "@types/node",
        "version": "22.10.2",
        "path": "/root/.local/share/pnpm/global/5/node_modules/@types/node"
      },
      "typescript": {
        "from": "typescript",
        "version": "5.7.2",
        "path": "/root/.local/share/pnpm/global/5/node_modules/typescript"
      }
    }
  }
]
`, map[string]pnpmGlobal{
			"@types/node": {Version: "22.10.2", Path: "/root/.local/share/pnpm/global/5/node_modules/@types/node"},
			"typescript":  {Version: "5.7.2", Path: "/root/.local/share/pnpm/global/5/node_modules/typescript"},
		}},
		{"pyinfra's unsaved and linked", `[
  {
    "name": "app",
    "version": "1.0.0",
    "path": "/opt/app",
    "private": false,
    "dependencies": {
      "shared": {
        "from": "shared",
        "version": "link:../shared",
        "path": "/opt/shared"
      }
    },
    "devDependencies": {
      "typescript": {"from": "typescript", "version": "5.4.5", "path": "/opt/app/node_modules/typescript"}
    },
    "unsavedDependencies": {
      "cowsay": {
        "from": "cowsay",
        "version": "1.6.0",
        "path": "/opt/app/node_modules/cowsay"
      }
    }
  }
]
`, map[string]pnpmGlobal{"shared": {Version: "link:../shared", Path: "/opt/shared"}}},
		{"two projects: the first wins", `[{"dependencies":{"a":{"version":"1.0.0"}}},{"dependencies":{"a":{"version":"2.0.0"},"b":{"version":"3.0.0"}}}]`,
			map[string]pnpmGlobal{"a": {Version: "1.0.0"}, "b": {Version: "3.0.0"}}},
	} {
		got, err := parsePnpmList(c.out)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, %v; want %v", c.name, got, err, c.want)
		}
	}
	for _, c := range []struct{ name, out, err string }{
		{"pnpm's error", "ERR_PNPM_NO_GLOBAL_BIN_DIR  Unable to find the global bin directory\n", "pnpm list --global printed no list of packages: "},
		{"nothing", "", "pnpm list --global printed no list of packages"},
		{"an object", `{"error": {"code": "ERR_PNPM_UNEXPECTED"}}` + "\n", "printed no list of packages"},
		{"cut short", "[\n  {\n    \"path\": \"/g\",\n", "pnpm list --global printed \"[\\n  {\\n    \\\"path\\\": \\\"/g\\\",\\n\": unexpected EOF"},
		{"not an array of projects", "[1, 2]\n", "pnpm list --global printed"},
		{"a version that is not a string", `[{"dependencies":{"a":{"version":1}}}]`, "pnpm list --global printed"},
	} {
		if _, err := parsePnpmList(c.out); err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %v, want %q", c.name, err, c.err)
		}
	}
}

func TestPnpmEnv(t *testing.T) {
	const path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	if got := pnpmHome("darwin", "/Users/dev"); got != "/Users/dev/Library/pnpm" {
		t.Errorf("pnpmHome on a Mac: %q", got)
	}
	home := pnpmHome("linux", "/home/dev")
	if home != "/home/dev/.local/share/pnpm" {
		t.Fatalf("pnpmHome: %q", home)
	}
	if got, want := pnpmEnv(home, path, false), []string{
		"PNPM_HOME=/home/dev/.local/share/pnpm",
		"PATH=/home/dev/.local/share/pnpm/bin:/home/dev/.local/share/pnpm:" + path,
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("env %q, want %q", got, want)
	}
	if got, want := pnpmEnv(pnpmHome("linux", "/root"), path, true), []string{
		"PNPM_HOME=/root/.local/share/pnpm",
		"PATH=/root/.local/share/pnpm/bin:/root/.local/share/pnpm:" + path,
		"npm_config_dangerously_allow_all_builds=true",
		"pnpm_config_dangerously_allow_all_builds=true",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("env with build scripts %q, want %q", got, want)
	}

	// The command runs as the user, from their home (Dir empty), and its
	// PATH comes after the clean environment's, so it wins.
	p := pnpm{sc: scope{User: "dev", Owner: account{Name: "dev", Home: "/home/dev"}}, path: "/usr/local/bin/pnpm", home: home}
	cmd := p.command(true, "add", "--global", "esbuild")
	if cmd.Name != "/usr/local/bin/pnpm" || cmd.User != "dev" || cmd.Dir != "" || cmd.Stdin != "" ||
		!reflect.DeepEqual(cmd.Args, []string{"add", "--global", "esbuild"}) || len(cmd.Env) != 4 || cmd.Env[0] != "PNPM_HOME="+home {
		t.Errorf("command %+v", cmd)
	}
}

func TestPnpmAddArgs(t *testing.T) {
	for _, c := range []struct {
		name, version string
		want          []string
	}{
		{"typescript", "5.4.5", []string{"add", "--global", "typescript@5.4.5"}},
		{"@biomejs/biome", "1.9.4", []string{"add", "--global", "@biomejs/biome@1.9.4"}},
		{"typescript", "", []string{"add", "--global", "typescript"}},
		{"@types/semver", "", []string{"add", "--global", "@types/semver"}},
		{"x", "1.0.0-rc.1+build.5", []string{"add", "--global", "x@1.0.0-rc.1+build.5"}},
	} {
		if got := pnpmAddArgs(c.name, c.version); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %s: %q, want %q", c.name, c.version, got, c.want)
		}
	}
}

func TestPnpmObserved(t *testing.T) {
	g := pnpmGlobal{Version: "7.6.0", BinDir: "/home/dev/.local/share/pnpm/bin", Missing: []string{"semver", "tsc"}, Foreign: []string{"sem", "tsserver"}}
	problems := []string{"/home/dev/.local/share/pnpm/bin/sem is not semver's command", "/home/dev/.local/share/pnpm/bin/semver is missing",
		"/home/dev/.local/share/pnpm/bin/tsc is missing", "/home/dev/.local/share/pnpm/bin/tsserver is not semver's command"}
	if got, want := g.observed(&PnpmPackageSpec{Name: "semver", Version: "7.6.2"}), (pnpmObserved{Version: "7.6.0", Problems: problems}); !reflect.DeepEqual(got, want) {
		t.Errorf("pinned: %+v, want %+v", got, want)
	}
	// Unpinned, the version is not observed, so an upgrade is no drift.
	if got, want := g.observed(&PnpmPackageSpec{Name: "semver"}), (pnpmObserved{Problems: problems}); !reflect.DeepEqual(got, want) {
		t.Errorf("unpinned: %+v, want %+v", got, want)
	}
	if got := (pnpmGlobal{Version: "7.6.0"}).observed(&PnpmPackageSpec{Version: "7.6.0"}); !reflect.DeepEqual(got, pnpmObserved{Version: "7.6.0"}) {
		t.Errorf("no problems: %+v", got)
	}
}

func TestPnpmGroup(t *testing.T) {
	const g = "/home/dev/.local/share/pnpm/global/"
	for _, c := range []struct {
		name  string
		paths map[string]string
		want  []string
	}{
		{"pnpm 11, grouped", map[string]string{"semver": g + "v11/a/node_modules/semver", "rimraf": g + "v11/a/node_modules/rimraf",
			"@types/semver": g + "v11/a/node_modules/@types/semver", "is-odd": g + "v11/b/node_modules/is-odd"}, []string{"@types/semver", "rimraf"}},
		{"pnpm 11, on its own", map[string]string{"semver": g + "v11/a/node_modules/semver", "rimraf": g + "v11/b/node_modules/rimraf"}, nil},
		{"pnpm 10", map[string]string{"semver": g + "5/.pnpm/semver@7.6.0/node_modules/semver", "rimraf": g + "5/.pnpm/rimraf@5.0.0/node_modules/rimraf"}, nil},
		{"pnpm 10, hoisted", map[string]string{"semver": g + "5/node_modules/semver", "rimraf": g + "5/node_modules/rimraf"}, nil},
		{"linked, or no path", map[string]string{"semver": "", "rimraf": "", "is-odd": "/srv/is-odd"}, nil},
	} {
		pkgs := map[string]pnpmGlobal{}
		for n, p := range c.paths {
			pkgs[n] = pnpmGlobal{Path: p}
		}
		if got := pnpmGroup(pkgs, "semver"); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// findPnpm gives pnpm PNPM_HOME under the home's real path, where pnpm 10
// finds the store it recorded, and looks for pnpm there first.
func TestFindPnpm(t *testing.T) {
	realHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(realHome, link); err != nil {
		t.Fatal(err)
	}
	pnpmBin := filepath.Join(pnpmHome(runtime.GOOS, realHome), "bin/pnpm")
	if err := os.MkdirAll(filepath.Dir(pnpmBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pnpmBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	for _, home := range []string{realHome, link} {
		p, ok, err := findPnpm(scope{User: "dev", Owner: account{Name: "dev", Home: home}})
		if err != nil || !ok || p.home != pnpmHome(runtime.GOOS, realHome) || p.path != pnpmBin {
			t.Errorf("home %s: %+v, %v, %v", home, p, ok, err)
		}
	}
	if _, _, err := findPnpm(scope{User: "dev", Owner: account{Name: "dev", Home: filepath.Join(realHome, "gone")}}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a home removed meanwhile: %v", err)
	}
}

// The files of directories.bin that pnpm links as commands.
func TestPnpmBinFiles(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"b c", "a", "more/d", ".hidden", ".git/e"} {
		npmWriteFile(t, filepath.Join(dir, "cmds", f), "")
	}
	if err := os.Symlink("a", dir+"/cmds/link"); err != nil {
		t.Fatal(err)
	}
	npmWriteFile(t, dir+"/package.json", `{"name":"x","directories":{"bin":"./cmds"}}`)
	p := pnpm{sc: scope{Owner: account{Name: goCurrentUser(t)}}}
	c := &resource.Ctx{Context: context.Background()}
	pj, ok, err := p.manifest(c, dir)
	if want := []string{"cmds/a", "cmds/b c", "cmds/more/d"}; err != nil || !ok || !slices.Equal(pj.BinFiles, want) {
		t.Errorf("files %q, %v, %v, want %q", pj.BinFiles, ok, err, want)
	}
	if err := os.RemoveAll(dir + "/cmds"); err != nil {
		t.Fatal(err)
	}
	if pj, ok, err := p.manifest(c, dir); err != nil || !ok || pj.BinFiles != nil {
		t.Errorf("no directory: %q, %v, %v", pj.BinFiles, ok, err)
	}
}

// pnpmHomeFor makes pnpm's home with the package x at version 1.0.0 as pnpm 10 has
// it, or as pnpm 11 and later do, and a pnpm that prints the directory of commands
// alone. It returns the pnpm, what it would list, and that directory.
func pnpmHomeFor(t *testing.T, major int) (p pnpm, pkgs map[string]pnpmGlobal, bin string) {
	t.Helper()
	home := t.TempDir()
	const manifest = `{"name":"x","version":"1.0.0","bin":{"js":"js.js","it's":"it's.js","gone":"gone.js","mine":"mine.js","link":"link.js","runs":"runs.js","dir":"dir.js","old":"old.js","other":"other.js","dead":"dead.js","elf":"elf.js","pnpx":"pnpx.js","pn":"pn.js"}}`
	link := func(target, name string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o755), os.Symlink(target, name)); err != nil {
			t.Fatal(err)
		}
	}
	pkgs = map[string]pnpmGlobal{"x": {Version: "1.0.0"}, "y": {Version: "2.0.0"}, "linked": {Version: "link:../linked"}}
	if major == 10 {
		bin = home
		for name, g := range pkgs {
			if g.Path = home + "/global/5/.pnpm/" + name + "@" + g.Version + "/node_modules/" + name; name != "linked" {
				npmWriteFile(t, g.Path+"/package.json", manifest)
				pkgs[name] = g
			}
		}
	} else {
		// The scripts name a link to the group's directory, which pnpm lists,
		// and there the package is a link into the store.
		bin = home + "/bin"
		for name, g := range pkgs {
			if g.Path = home + "/global/v11/g-" + name + "/node_modules/" + name; name != "linked" {
				npmWriteFile(t, home+"/store/v11/links/@/"+name+"/h/node_modules/"+name+"/package.json", manifest)
				link("../../../../store/v11/links/@/"+name+"/h/node_modules/"+name, g.Path)
				link("g-"+name, home+"/global/v11/hash-"+name)
				pkgs[name] = g
			}
		}
	}
	npmWriteFile(t, home+"/tool/pnpm", "#!/bin/sh\n[ \"$*\" = 'bin --global' ] && echo "+bin+"\n")
	if err := errors.Join(os.Chmod(home+"/tool/pnpm", 0o755), os.MkdirAll(bin, 0o755)); err != nil {
		t.Fatal(err)
	}
	return pnpm{sc: scope{Owner: account{Name: goCurrentUser(t)}}, path: home + "/tool/pnpm", home: home}, pkgs, bin
}

// Whose the commands of a package are, by the scripts of every pnpm: a wrong
// answer shows a problem on every plan, or loses a program of the user's.
func TestPnpmCommands(t *testing.T) {
	// The lines of a script that name the file it runs, "@" being the file.
	const (
		node10   = "if [ -x \"$basedir/node\" ]; then\n  exec \"$basedir/node\"  \"$basedir/@\" \"$@\"\nelse\n  exec node  \"$basedir/@\" \"$@\"\nfi\n"
		plain10  = "\"$basedir/@\"   \"$@\"\nexit $?\n"
		node1122 = "if [ -n \"$exe\" ] && [ -x \"$basedir/node.exe\" ]; then\n  exec \"$basedir/node.exe\"  \"$basedir_win/@\" \"$@\"\n" +
			"elif [ -x \"$basedir/node\" ]; then\n  exec \"$basedir/node\"  \"$basedir/@\" \"$@\"\nelse\n  exec node  \"$basedir/@\" \"$@\"\nfi\n# cmd-shim-target=HOME/bin/@\n"
		node1210 = "if [ -n \"$exe\" ] && [ -x \"$basedir/node.exe\" ]; then\n  exec \"$basedir/node.exe\"  \"$basedir_win/@\" \"$@\"\n" +
			"else\n  exec node --no-warnings \"$basedir_abs/@\" \"$@\"\nfi\n# cmd-shim-target=HOME/bin/@\n"
		node1129 = "if [ -n \"$exe\" ] && [ -x \"$basedir/node.exe\" ]; then\n  exec \"$basedir/node.exe\"  \"$basedir_win\"/'@' \"$@\"\n" +
			"elif [ -x \"$basedir/node\" ]; then\n  exec \"$basedir/node\"  \"$basedir_abs\"/'@' \"$@\"\nelse\n  exec node  \"$basedir_abs\"/'@' \"$@\"\nfi\n# cmd-shim-target=HOME/bin/@\n"
		plain1231 = "exec \"$basedir_abs\"/'@'  \"$@\"\nexit $?\n# cmd-shim-target=HOME/bin/@\n"
		unknown   = "exec run-with-node \"$@\"\n# cmd-shim-target=HOME/bin/@\n"
		// No script: pnpm's own program, with the file named beside it.
		shim = "\x7fELF\x00\n.pnpm-shim-v1\x00\n"
	)
	for _, v := range []struct {
		name  string
		major int
		lines string
	}{
		{"pnpm 10", 10, node10}, {"pnpm 10, no interpreter", 10, plain10}, {"pnpm 11.22 and 12.0", 11, node1122},
		{"pnpm 12.10", 12, node1210}, {"pnpm 11.29 and 12.20", 11, node1129}, {"pnpm 12.31, no interpreter", 12, plain1231},
		{"a project-aware command of pnpm 12.3 and later", 12, shim}, {"a line of a later pnpm", 13, unknown},
	} {
		t.Run(v.name, func(t *testing.T) {
			p, pkgs, bin := pnpmHomeFor(t, v.major)
			to := func(pkg, file string) string {
				if v.major == 10 {
					return "global/5/.pnpm/" + pkg + "@" + pkgs[pkg].Version + "/node_modules/" + pkg + "/" + file
				}
				return "../global/v11/hash-" + pkg + "/node_modules/" + pkg + "/" + file
			}
			beside := func(cmd, target string) {
				t.Helper()
				npmWriteFile(t, bin+"/.pnpm-shim-v1-"+cmd+"-target", filepath.Join(bin, target))
			}
			script := func(cmd, target string) {
				t.Helper()
				if v.lines == shim {
					npmWriteFile(t, filepath.Join(bin, cmd), shim)
					beside(cmd, target)
					return
				}
				quoted := target
				if strings.Contains(v.lines, "'@'") {
					quoted = strings.ReplaceAll(target, "'", `'\''`)
				}
				lines, comment, _ := strings.Cut(strings.ReplaceAll(v.lines, "\"$@\"", "ARGS"), "# cmd-shim-target=")
				text := "#!/bin/sh\nbasedir=$(dirname \"$0\")\nexport NODE_PATH='" + p.home + "/x'\n" + strings.ReplaceAll(lines, "@", quoted)
				if comment != "" {
					text += "# cmd-shim-target=" + strings.NewReplacer("HOME", p.home, "@", target).Replace(comment)
				}
				npmWriteFile(t, filepath.Join(bin, cmd), strings.ReplaceAll(text, "ARGS", "\"$@\""))
			}
			script("js", to("x", "js.js"))
			script("it's", to("x", "it's.js"))
			script("other", to("y", "js.js"))
			script("dead", to("z", "dead.js"))
			script("pn", to("x", "pn.js"))
			npmWriteFile(t, bin+"/pnpx", "#!/bin/sh\nexec \"${0%/*}/pnpm\" dlx \"$@\"\n") // pnpm setup's
			npmWriteFile(t, bin+"/mine", "#!/bin/sh\necho mine # .pnpm-shim-v1\x00\n")
			npmWriteFile(t, bin+"/runs", "#!/bin/sh\nbasedir=/x\nexec "+pkgs["x"].Path+"/runs.js --mine \"$@\"\n\"$basedir/"+to("x", "runs.js")+"\" --mine \"$@\"\n")
			for name, target := range map[string]string{"link": to("x", "link.js"), "old": "/nowhere/old"} {
				if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
					t.Fatal(err)
				}
			}
			npmWriteFile(t, bin+"/dir/file", "")
			npmWriteFile(t, bin+"/elf", "\x7fELF\x00mine")
			if v.lines == shim {
				// pnpm's files stay when the user puts something else at the name.
				for _, cmd := range []string{"mine", "runs", "old", "dir", "elf", "gone"} {
					beside(cmd, to("x", cmd+".js"))
				}
			}

			c := &resource.Ctx{Context: context.Background()}
			// Also when pnpm says the directory through a link.
			through := p
			linked := filepath.Join(t.TempDir(), "linked")
			npmWriteFile(t, linked+"-pnpm", "#!/bin/sh\necho "+linked+strings.TrimPrefix(bin, p.home)+"\n")
			if err := errors.Join(os.Symlink(p.home, linked), os.Chmod(linked+"-pnpm", 0o755)); err != nil {
				t.Fatal(err)
			}
			through.path = linked + "-pnpm"
			for _, p := range []pnpm{p, through} {
				g, err := p.commands(c, pkgs, "x")
				if err != nil {
					t.Fatal(err)
				}
				if got, want := slices.Sorted(maps.Keys(g.Own)), []string{"it's", "js", "link", "pn"}; !slices.Equal(got, want) {
					t.Errorf("own %q, want %q", got, want)
				}
				if want := []string{"gone"}; !slices.Equal(g.Missing, want) {
					t.Errorf("missing %q, want %q", g.Missing, want)
				}
				if want := []string{"dead", "dir", "elf", "mine", "old", "other", "pnpx", "runs"}; !slices.Equal(g.Others, want) {
					t.Errorf("others %q, want %q", g.Others, want)
				}
				if want := []string{"dead", "dir", "elf", "mine", "old", "runs"}; !slices.Equal(g.Foreign, want) {
					t.Errorf("foreign %q, want %q", g.Foreign, want)
				}
			}

			// What pnpm leaves of the package goes, but for a command that the
			// next version has, and one that leads elsewhere since.
			g, err := p.commands(c, pkgs, "x")
			if err != nil {
				t.Fatal(err)
			}
			script("it's", to("y", "it's.js"))
			if err := p.unlinkLeft(c, g, map[string]string{"link": "link.js"}); err != nil {
				t.Fatal(err)
			}
			for cmd, want := range map[string]bool{"js": false, "it's": true, "link": true, "mine": true, "runs": true, "other": true, "dir": true, "elf": true, "pn": false, "pnpx": true} {
				if _, err := os.Lstat(filepath.Join(bin, cmd)); (err == nil) != want {
					t.Errorf("%s left: %v, want %v", cmd, err == nil, want)
				}
			}
			if err := p.unlinkLeft(c, g, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(bin + "/link"); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("link: %v", err)
			}
		})
	}
}

// A removal does not let pnpm loose on names that it could not look at; without
// a package.json that can be read, pnpm finds no names itself.
func TestPnpmUninstallUnread(t *testing.T) {
	for _, tt := range []struct{ name, manifest, bin, want string }{
		{"no directory of commands", `{"name":"x","version":"1.0.0","bin":"x.js"}`, "exit 3", "exit status 3"},
		{"broken package.json", `{"name":"x",`, "exit 3", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			npmWriteFile(t, home+"/x/package.json", tt.manifest)
			npmWriteFile(t, home+"/pnpm", `#!/bin/sh
case $1 in
list) echo '[{"dependencies":{"x":{"version":"1.0.0","path":"`+home+`/x"}}}]' ;;
bin) `+tt.bin+` ;;
remove) touch `+home+`/removed ;;
esac
`)
			if err := os.Chmod(home+"/pnpm", 0o755); err != nil {
				t.Fatal(err)
			}
			p := pnpm{sc: scope{Owner: account{Name: goCurrentUser(t)}}, path: home + "/pnpm", home: home}
			err := p.uninstall(&resource.Ctx{Context: context.Background()}, "x")
			if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
			if _, err := os.Stat(home + "/removed"); (err == nil) != (tt.want == "") {
				t.Errorf("pnpm remove ran: %v", err == nil)
			}
		})
	}
}

// Programs wait aside, and come back over what pnpm put at their names
// meanwhile; those of a killed run only where nothing is. pnpm stays there, too.
func TestPnpmSetAside(t *testing.T) {
	bin := t.TempDir()
	p := pnpm{sc: scope{Owner: account{Name: goCurrentUser(t)}}}
	c := &resource.Ctx{Context: context.Background()}
	npmWriteFile(t, bin+"/-mine", "mine")
	npmWriteFile(t, bin+"/dir/file", "in dir")
	if err := errors.Join(os.Symlink("/nowhere", bin+"/link"), os.Symlink("other", bin+"/pnpm")); err != nil {
		t.Fatal(err)
	}
	npmWriteFile(t, bin+"/other", "other")
	npmWriteFile(t, bin+"/"+keptPrefix+"killed", "killed")
	npmWriteFile(t, bin+"/"+keptPrefix+"other", "other's")
	look := func() string { return pnpmLook(t, bin) }
	was := look()
	if err := p.setAside(c, bin, []string{"-mine", "other"}); err == nil || err.Error() != bin+"/.tend-kept-other was at "+bin+"/other before an interrupted run, and another program is there now: move one of them elsewhere first" {
		t.Fatalf("err = %v", err)
	}
	if got := look(); got != was {
		t.Fatalf("after a refusal: %s, was %s", got, was)
	}
	cmds := []string{"-mine", "dir", "link", "pnpm"}
	if err := p.setAside(c, bin, cmds); err != nil {
		t.Fatal(err)
	}
	if got, want := look(), ".tend-kept--mine=mine .tend-kept-dir= .tend-kept-killed=killed .tend-kept-link=/nowhere .tend-kept-other=other's .tend-kept-pnpm=otherother other=other pnpm=otherother"; got != want {
		t.Fatalf("aside: %s, want %s", got, want)
	}
	npmWriteFile(t, bin+"/-mine", "pnpm's")
	npmWriteFile(t, bin+"/dir", "pnpm's")
	if err := errors.Join(os.Remove(bin+"/pnpm"), p.putBack(c, bin, cmds)); err != nil {
		t.Fatal(err)
	}
	if got, want := look(), "-mine=mine .tend-kept-other=other's dir= killed=killed link=/nowhere other=other pnpm=otherother"; got != want {
		t.Fatalf("back: %s, want %s", got, want)
	}
	if err := errors.Join(p.setAside(c, bin+"/none", nil), p.putBack(c, bin+"/none", nil), p.putBack(c, "", nil)); err != nil {
		t.Fatal(err)
	}
	// One that cannot be moved leaves the others where they were.
	if err := p.setAside(c, bin, []string{"-mine", "pnpm", "gone"}); err == nil {
		t.Fatal("no error for a program that is gone")
	}
	if got, want := look(), "-mine=mine .tend-kept-other=other's dir= killed=killed link=/nowhere other=other pnpm=otherother"; got != want {
		t.Fatalf("after a failure: %s, want %s", got, want)
	}
}

// pnpmLook shows what is in the directory bin.
func pnpmLook(t *testing.T, bin string) string {
	t.Helper()
	entries, err := os.ReadDir(bin)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		content, _ := os.ReadFile(filepath.Join(bin, e.Name()))
		to, _ := os.Readlink(filepath.Join(bin, e.Name()))
		out = append(out, e.Name()+"="+to+string(content))
	}
	return strings.Join(out, " ")
}

// A run that is stopped while it copies pnpm never has the part for the copy:
// after a Ctrl-C all is back as it was, and after a kill the next removal
// does that.
func TestPnpmSetAsideStopped(t *testing.T) {
	for _, tt := range []struct {
		name string
		// run makes the context of the run. The end of one without
		// WithInterrupt kills the script, and nothing runs after it, as when
		// tend is killed.
		run  func(context.Context) context.Context
		back bool
	}{
		{"interrupted", resource.WithInterrupt, true},
		{"killed", func(ctx context.Context) context.Context { return ctx }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin, tools := t.TempDir(), t.TempDir()
			npmWriteFile(t, bin+"/mine", "mine")
			npmWriteFile(t, bin+"/pnpm", "whole")
			was := pnpmLook(t, bin)
			onPath(t, tools)
			fakeTool(t, tools, "cp", `for to; do :; done
printf part > "$to"
touch `+tools+`/half
sleep 60
`)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				for ctx.Err() == nil {
					if _, err := os.Stat(tools + "/half"); err == nil {
						cancel()
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
			p := pnpm{sc: scope{Owner: account{Name: goCurrentUser(t)}}}
			if err := p.setAside(&resource.Ctx{Context: tt.run(ctx)}, bin, []string{"mine", "pnpm"}); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v", err)
			}
			if got, _ := os.ReadFile(bin + "/pnpm"); string(got) != "whole" {
				t.Fatalf("pnpm is %q", got)
			}
			if got := pnpmLook(t, bin); tt.back && got != was {
				t.Fatalf("after the stop: %s, was %s", got, was)
			}
			if err := os.Remove(tools + "/cp"); err != nil {
				t.Fatal(err)
			}
			c := &resource.Ctx{Context: context.Background()}
			if err := p.setAside(c, bin, []string{"pnpm"}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.Remove(bin+"/pnpm"), p.putBack(c, bin, []string{"pnpm"})); err != nil {
				t.Fatal(err)
			}
			if got := pnpmLook(t, bin); got != was {
				t.Fatalf("after the next removal: %s, was %s", got, was)
			}
		})
	}
}

// The commands that were missing before are deleted when pnpm linked them.
func TestPnpmUnlinkAgain(t *testing.T) {
	bin := t.TempDir()
	for _, cmd := range []string{"mine", "more"} {
		npmWriteFile(t, filepath.Join(bin, cmd), "")
	}
	p := pnpm{sc: scope{Owner: account{Name: goCurrentUser(t)}}}
	c := &resource.Ctx{Context: context.Background()}
	g := pnpmGlobal{BinDir: bin, Bins: map[string]string{"mine": "cmds/mine", "gone": "cmds/gone"}}
	if err := p.unlinkAgain(c, g, []string{"mine", "more", "gone"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bin + "/mine"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("mine: %v", err)
	}
	if _, err := os.Stat(bin + "/more"); err != nil {
		t.Errorf("more: %v", err)
	}
}
