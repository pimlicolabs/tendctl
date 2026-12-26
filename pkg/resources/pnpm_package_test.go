package resources

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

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
	g := pnpmGlobal{Version: "7.6.0", BinDir: "/home/dev/.local/share/pnpm/bin", Missing: []string{"semver", "tsc"}}
	problems := []string{"/home/dev/.local/share/pnpm/bin/semver is missing", "/home/dev/.local/share/pnpm/bin/tsc is missing"}
	if got, want := g.observed(&PnpmPackageSpec{Version: "7.6.2"}), (pnpmObserved{Version: "7.6.0", Problems: problems}); !reflect.DeepEqual(got, want) {
		t.Errorf("pinned: %+v, want %+v", got, want)
	}
	// Unpinned, the version is not observed, so an upgrade is no drift.
	if got, want := g.observed(&PnpmPackageSpec{}), (pnpmObserved{Problems: problems}); !reflect.DeepEqual(got, want) {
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

// The commands pnpm left behind are deleted when they lead into the package.
func TestPnpmUnlinkLeft(t *testing.T) {
	home := t.TempDir()
	pkg := home + "/global/5/.pnpm/x@1.0.0/node_modules/x"
	script := func(target string) string {
		return "#!/bin/sh\nexec node  \"$basedir/global/5/.pnpm/" + target + "\" \"$@\"\n"
	}
	npmWriteFile(t, home+"/script", script("x@1.0.0/node_modules/x/cmds/script"))
	npmWriteFile(t, home+"/other", script("x@2.0.0/node_modules/x/cmds/other"))
	npmWriteFile(t, home+"/script11", "#!/bin/sh\nexec node  \"$basedir_abs\"/'global/5/.pnpm/x@1.0.0/node_modules/x/cmds/script11' \"$@\"\n")
	npmWriteFile(t, home+"/mine", "#!/bin/sh\necho mine\n")
	npmWriteFile(t, home+"/runs", "#!/bin/sh\nexec "+pkg+"/cmds/runs --mine \"$@\"\n")
	npmWriteFile(t, home+"/more", script("x@1.0.0/node_modules/x/cmds/more"))
	if err := os.Mkdir(home+"/dir", 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"link": "x@1.0.0", "otherlink": "x@2.0.0"} {
		if err := os.Symlink("global/5/.pnpm/"+target+"/node_modules/x/cmds/"+name, filepath.Join(home, name)); err != nil {
			t.Fatal(err)
		}
	}
	g := pnpmGlobal{Path: pkg, BinDir: home, Bins: map[string]string{}}
	for _, cmd := range []string{"script", "script11", "other", "mine", "runs", "dir", "link", "otherlink", "gone"} {
		g.Bins[cmd] = "cmds/" + cmd
	}
	p := pnpm{sc: scope{Owner: account{Name: goCurrentUser(t)}}}
	c := &resource.Ctx{Context: context.Background()}
	left := func() []string {
		t.Helper()
		entries, err := os.ReadDir(home)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	if err := p.unlinkLeft(c, g); err != nil {
		t.Fatal(err)
	}
	if got, want := left(), []string{"dir", "mine", "more", "other", "otherlink", "runs"}; !slices.Equal(got, want) {
		t.Errorf("left %q, want %q", got, want)
	}
	// What was missing, and is a command of the package now.
	if err := p.unlinkAgain(c, g, []string{"mine", "more", "gone"}); err != nil {
		t.Fatal(err)
	}
	if got, want := left(), []string{"dir", "more", "other", "otherlink", "runs"}; !slices.Equal(got, want) {
		t.Errorf("left %q, want %q", got, want)
	}
	g.BinDir = home + "/none"
	if err := p.unlinkLeft(c, g); err != nil {
		t.Errorf("no global bin directory: %v", err)
	}
}
