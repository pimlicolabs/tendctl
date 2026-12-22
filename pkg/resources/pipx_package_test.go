package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func TestPipxPackageSpecNormalize(t *testing.T) {
	for _, tc := range []struct{ in, want PipxPackageSpec }{
		{PipxPackageSpec{Name: "black"}, PipxPackageSpec{Name: "black"}},
		{PipxPackageSpec{Name: "Jupyter_Core"}, PipxPackageSpec{Name: "jupyter-core"}},
		{PipxPackageSpec{Name: "zope.interface__x"}, PipxPackageSpec{Name: "zope-interface-x"}},
		{PipxPackageSpec{Name: "black", User: "dev", Version: "24.4.2"}, PipxPackageSpec{Name: "black", User: "dev", Version: "24.4.2"}},
		{PipxPackageSpec{Name: "x", Version: "1!2.0"}, PipxPackageSpec{Name: "x", Version: "1!2.0"}},
		{PipxPackageSpec{Name: "x", Version: "1.0+local"}, PipxPackageSpec{Name: "x", Version: "1.0+local"}},
		{PipxPackageSpec{Name: "x", Version: "1.0rc1"}, PipxPackageSpec{Name: "x", Version: "1.0rc1"}},
		{PipxPackageSpec{Name: "black", Source: "git+https://h/r@v1"}, PipxPackageSpec{Name: "black", Source: "git+https://h/r@v1"}},
		{PipxPackageSpec{Name: "black", Source: "git+ssh://git@github.com/psf/black@24.4.2"}, PipxPackageSpec{Name: "black", Source: "git+ssh://git@github.com/psf/black@24.4.2"}},
		{PipxPackageSpec{Name: "x", Source: "/var/tmp/w x/x-1.0-py3-none-any.whl"}, PipxPackageSpec{Name: "x", Source: "/var/tmp/w x/x-1.0-py3-none-any.whl"}},
		{PipxPackageSpec{Name: "x", Source: "/srv/project"}, PipxPackageSpec{Name: "x", Source: "/srv/project"}},
		{PipxPackageSpec{Name: "x", Source: "file://localhost/srv/x.whl"}, PipxPackageSpec{Name: "x", Source: "file://localhost/srv/x.whl"}},
		{PipxPackageSpec{Name: "x", Python: "python3.12"}, PipxPackageSpec{Name: "x", Python: "python3.12"}},
		{PipxPackageSpec{Name: "x", Python: "pypy3"}, PipxPackageSpec{Name: "x", Python: "pypy3"}},
		{PipxPackageSpec{Name: "x", Python: "/opt/python 3.12/bin/python3"}, PipxPackageSpec{Name: "x", Python: "/opt/python 3.12/bin/python3"}},
		{PipxPackageSpec{Name: "ansible", IncludeDeps: true}, PipxPackageSpec{Name: "ansible", IncludeDeps: true}},
		{PipxPackageSpec{Name: "x", Inject: []string{}}, PipxPackageSpec{Name: "x"}},
		{PipxPackageSpec{Name: "x", Inject: []string{"Typing_Extensions", "six"}}, PipxPackageSpec{Name: "x", Inject: []string{"six", "typing-extensions"}}},
	} {
		s := tc.in
		if err := s.Normalize(); err != nil || s.Name != tc.want.Name || s.User != tc.want.User || s.Version != tc.want.Version ||
			s.Source != tc.want.Source || s.Python != tc.want.Python || s.IncludeDeps != tc.want.IncludeDeps || !slices.Equal(s.Inject, tc.want.Inject) ||
			(s.Inject == nil) != (tc.want.Inject == nil) {
			t.Errorf("Normalize(%+v) = %v, %+v; want %+v", tc.in, err, s, tc.want)
		}
	}

	const nameHint = `: a version goes in version, a URL or path in source`
	const badSource = ` must be an absolute path or a URL; write git@host:org/repo as git+ssh://git@host/org/repo`
	const credentials = ` holds credentials, which plans, state and logs would show`
	const badPython = ` must be a command name, such as "python3.12", or an absolute path`
	for _, tc := range []struct {
		spec PipxPackageSpec
		want string
	}{
		{PipxPackageSpec{Name: "tox>>>>>3.27.0"}, `name "tox>>>>>3.27.0" must be a Python package name, such as "requests"` + nameHint},
		{PipxPackageSpec{Name: "tox>=3.22.0,<3.27.0"}, `name "tox>=3.22.0,<3.27.0" must be`},
		{PipxPackageSpec{Name: "black==24.4.2"}, `name "black==24.4.2" must be`},
		{PipxPackageSpec{Name: "black[d]"}, `name "black[d]" must be`},
		{PipxPackageSpec{Name: "black @ git+https://h/r"}, `name "black @ git+https://h/r" must be`},
		{PipxPackageSpec{Name: " black"}, `name " black" must be`},
		{PipxPackageSpec{Name: ""}, `name "" must be`},
		{PipxPackageSpec{Name: "-x"}, `name "-x" must be`},
		{PipxPackageSpec{Name: "x", User: "-dev"}, `user "-dev" must be a user or group name`},
		{PipxPackageSpec{Name: "x", User: "123"}, `user "123" must be a user or group name`},
		{PipxPackageSpec{Name: "x", Version: "24.04"}, `version "24.04" must be one exact version in PEP 440's normal form, as pip list shows it, such as "2.32.3", "1.0rc1" or "2024.1.15": write it as "24.4"`},
		{PipxPackageSpec{Name: "x", Version: ">=1.0"}, `version ">=1.0" must be one exact version`},
		{PipxPackageSpec{Name: "x", Version: "==1.0"}, `version "==1.0" must be one exact version`},
		{PipxPackageSpec{Name: "x", Version: "1.0.*"}, `version "1.0.*" must be one exact version`},
		{PipxPackageSpec{Name: "x", Version: "v1.0"}, `version "v1.0" must be one exact version`},
		{PipxPackageSpec{Name: "x", Source: "black"}, `source "black"` + badSource},
		{PipxPackageSpec{Name: "x", Source: "black[d]==24.4.2"}, `source "black[d]==24.4.2"` + badSource},
		{PipxPackageSpec{Name: "x", Source: "tox[docs]"}, `source "tox[docs]"` + badSource},
		{PipxPackageSpec{Name: "x", Source: "./dist/x.whl"}, `source "./dist/x.whl"` + badSource},
		{PipxPackageSpec{Name: "x", Source: "dist/x.whl"}, `source "dist/x.whl"` + badSource},
		{PipxPackageSpec{Name: "x", Source: "/srv/../x.whl"}, `source: path "/srv/../x.whl" is not clean; write "/x.whl"`},
		{PipxPackageSpec{Name: "x", Source: "/srv/project/"}, `source: path "/srv/project/" is not clean; write "/srv/project"`},
		{PipxPackageSpec{Name: "x", Source: "git@github.com:psf/black.git"}, `source "git@github.com:psf/black.git"` + badSource},
		{PipxPackageSpec{Name: "x", Source: "black @ git+https://h/r"}, `source "black @ git+https://h/r"` + badSource},
		{PipxPackageSpec{Name: "x", Source: "https://u:p@h/x.whl"}, `source "https://u:p@h/x.whl"` + credentials},
		{PipxPackageSpec{Name: "x", Source: "git+https://tok@github.com/o/r"}, `source "git+https://tok@github.com/o/r"` + credentials},
		// pipx 1.4 to 1.7 cannot parse a URL without a host.
		{PipxPackageSpec{Name: "x", Source: "file:///var/tmp/w%20x/x-1.0-py3-none-any.whl"}, `source "file:///var/tmp/w%20x/x-1.0-py3-none-any.whl" is a URL without a host, which pipx 1.4 to 1.7 cannot install: write its path, "/var/tmp/w x/x-1.0-py3-none-any.whl", instead`},
		{PipxPackageSpec{Name: "x", Source: "git+file:///srv/repo"}, `source "git+file:///srv/repo" is a URL without a host, which pipx 1.4 to 1.7 cannot install: write the path of the file or directory instead`},
		{PipxPackageSpec{Name: "x", Python: "3.12"}, `python "3.12"` + badPython},
		{PipxPackageSpec{Name: "x", Python: "-c"}, `python "-c"` + badPython},
		{PipxPackageSpec{Name: "x", Python: "python 3"}, `python "python 3"` + badPython},
		{PipxPackageSpec{Name: "x", Python: "python3;id"}, `python "python3;id"` + badPython},
		{PipxPackageSpec{Name: "x", Python: ""}, ``},
		{PipxPackageSpec{Name: "x", Python: "bin/python3"}, `python: path "bin/python3" must be absolute`},
		{PipxPackageSpec{Name: "x", Python: "./python3"}, `python: path "./python3" must be absolute`},
		{PipxPackageSpec{Name: "x", Python: "/usr/bin/../bin/python3"}, `python: path "/usr/bin/../bin/python3" is not clean; write "/usr/bin/python3"`},
		{PipxPackageSpec{Name: "x", Inject: []string{"six", "Six"}}, `inject lists "six" twice`},
		{PipxPackageSpec{Name: "x", Inject: []string{"a_b", "A.B"}}, `inject lists "a-b" twice`},
		{PipxPackageSpec{Name: "Black", Inject: []string{"black"}}, `inject lists "black", the application itself`},
		{PipxPackageSpec{Name: "x", Inject: []string{"six==1.16.0"}}, `inject "six==1.16.0" must be a Python package name`},
		{PipxPackageSpec{Name: "x", Inject: []string{""}}, `inject "" must be a Python package name`},
	} {
		s := tc.spec
		err := s.Normalize()
		if tc.want == "" {
			if err != nil {
				t.Errorf("Normalize(%+v) = %v", tc.spec, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Normalize(%+v) = %v, want %s", tc.spec, err, tc.want)
		}
	}
}

func TestPipxPackageID(t *testing.T) {
	if got := (pipxImpl{}).ID(&PipxPackageSpec{Name: "black"}); got != "black" {
		t.Errorf("every user: %q", got)
	}
	if got := (pipxImpl{}).ID(&PipxPackageSpec{Name: "black", User: "dev"}); got != "black (user dev)" {
		t.Errorf("a user: %q", got)
	}
}

func TestPipxHome(t *testing.T) {
	if got := pipxHome(everyUser); got != "/opt/pipx" {
		t.Errorf("every user: %q", got)
	}
	home := t.TempDir()
	sc := scope{User: "dev", Owner: account{Name: "dev", Home: home}, Prefix: filepath.Join(home, ".local"), Bin: filepath.Join(home, ".local", "bin")}
	if got := pipxHome(sc); got != filepath.Join(home, ".local", "share", "pipx") {
		t.Errorf("new user: %q", got)
	}
	// pipx 1.0's home is a file, not a directory: pipx's later default.
	if err := os.MkdirAll(filepath.Join(home, ".local"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".local", "pipx"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := pipxHome(sc); got != filepath.Join(home, ".local", "share", "pipx") {
		t.Errorf("a file at ~/.local/pipx: %q", got)
	}
	// pipx 1.0's home, which later pipx keep using.
	if err := os.Remove(filepath.Join(home, ".local", "pipx")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, ".local", "pipx"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := pipxHome(sc); got != filepath.Join(home, ".local", "pipx") {
		t.Errorf("pipx 1.0's home: %q", got)
	}
	if got := pipxVenv(sc, "black"); got != filepath.Join(home, ".local", "pipx", "venvs", "black") {
		t.Errorf("venv: %q", got)
	}
}

func TestParsePipxMetadata(t *testing.T) {
	for _, version := range []string{"1.0.0", "1.4.3", "1.7.1", "1.18.16", "1.21.4", "1.22.0"} {
		b, err := os.ReadFile(filepath.Join("testdata", "pipx", version+".json"))
		if err != nil {
			t.Fatal(err)
		}
		m, err := parsePipxMetadata(b)
		if err != nil {
			t.Errorf("%s: %v", version, err)
			continue
		}
		mp := m.MainPackage
		if mp.Package != "pycowsay" || mp.PackageOrURL != "pycowsay==0.0.0.1" || mp.PackageVersion != "0.0.0.1" ||
			mp.IncludeDependencies || !slices.Equal(mp.Apps, []string{"pycowsay"}) || len(mp.AppsOfDependencies) != 0 || mp.Suffix != "" {
			t.Errorf("%s: main package %+v", version, mp)
		}
		if err := m.check("/v", "pycowsay"); err != nil {
			t.Errorf("%s: %v", version, err)
		}
		// pipx 1.7.1's sample has nothing injected; the others have six,
		// injected as "Six".
		inject, record := []string{"six"}, &pipxRecord{Source: "pycowsay==0.0.0.1", Version: "0.0.0.1", Inject: []string{"six"}}
		if version == "1.7.1" {
			inject, record.Inject = nil, nil
		}
		if got := m.injected(); !slices.Equal(got, inject) {
			t.Errorf("%s: injected %q", version, got)
		}
		if got := m.record(); got.Source != record.Source || got.Version != record.Version || got.IncludeDeps || !slices.Equal(got.Inject, record.Inject) {
			t.Errorf("%s: record %+v", version, got)
		}
	}

	b, err := os.ReadFile(filepath.Join("testdata", "pipx", "1.21.4-suffix.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := parsePipxMetadata(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.check("/v/pycowsay-b", "pycowsay-b"); err == nil || err.Error() != "/v/pycowsay-b holds pycowsay installed with --suffix -b: pipx's --suffix is not supported" {
		t.Errorf("suffix: %v", err)
	}

	m, err = parsePipxMetadata([]byte(`{"main_package": {"package": "Black", "package_or_url": "/srv/b.whl", "package_version": "24.4.2",
		"include_dependencies": true, "apps": null, "apps_of_dependencies": ["blackd"], "suffix": "", "pip_args": ["--find-links", "/srv"]},
		"injected_packages": {"Typing_Extensions": {"package_or_url": "typing_extensions", "include_apps": true}, "six": {}},
		"venv_args": ["--system-site-packages"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.MainPackage.PipArgs, []string{"--find-links", "/srv"}) || !slices.Equal(m.VenvArgs, []string{"--system-site-packages"}) ||
		!m.InjectedPackages["Typing_Extensions"].IncludeApps {
		t.Errorf("pip and venv arguments: %+v", m)
	}
	if p, ok := m.injectedAs("typing-extensions"); !ok || p.PackageOrURL != "typing_extensions" {
		t.Errorf("injectedAs: %+v, %v", p, ok)
	}
	if err := m.check("/v/black", "black"); err != nil {
		t.Errorf("a name in another case: %v", err)
	}
	if err := m.check("/v/other", "other"); err == nil || err.Error() != "/v/other holds Black, not other" {
		t.Errorf("another package: %v", err)
	}
	if got := m.injected(); !slices.Equal(got, []string{"six", "typing-extensions"}) {
		t.Errorf("injected: %q", got)
	}
	if got := m.record(); got.Source != "/srv/b.whl" || got.Version != "24.4.2" || !got.IncludeDeps || !slices.Equal(got.Inject, []string{"six", "typing-extensions"}) {
		t.Errorf("record: %+v", got)
	}

	for _, bad := range []string{``, `{`, `[]`, `{}`, `{"main_package": {}}`, `{"main_package": {"package": 7}}`, `{"main_package": {"package": "x", "apps": "x"}}`} {
		if _, err := parsePipxMetadata([]byte(bad)); err == nil {
			t.Errorf("parsePipxMetadata(%q) took it", bad)
		}
	}
}

// pipxTestUser is the user tests run as, whom E9 can switch to without
// privileges.
func pipxTestUser(t *testing.T) string {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	return me.Username
}

// pipxTestScope is name's scope with home as their home.
func pipxTestScope(name, home string) scope {
	return scope{User: name, Owner: account{Name: name, Home: home}, Prefix: filepath.Join(home, ".local"), Bin: filepath.Join(home, ".local", "bin")}
}

// pipxTestVenv makes the environment of the application name in sc as
// pipx would: bin/python a link to python, pyvenv.cfg for built, the
// metadata given (none when empty), and a link in sc.Bin to each command
// in links.
func pipxTestVenv(t *testing.T, sc scope, name, python, built, metadata string, links ...string) string {
	t.Helper()
	venv := pipxVenv(sc, name)
	if err := os.MkdirAll(filepath.Join(venv, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sc.Bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(python, filepath.Join(venv, "bin", "python")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), []byte("home = /usr/bin\ninclude-system-site-packages = false\nversion = "+built+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if metadata != "" {
		if err := os.WriteFile(filepath.Join(venv, "pipx_metadata.json"), []byte(metadata), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, app := range links {
		cmd := filepath.Join(venv, "bin", app)
		if err := os.WriteFile(cmd, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(cmd, filepath.Join(sc.Bin, app)); err != nil {
			t.Fatal(err)
		}
	}
	return venv
}

const blackMetadata = `{"main_package": {"package": "black", "package_or_url": "black==24.4.2", "package_version": "24.4.2",
	"include_dependencies": false, "apps": ["black", "blackd"], "apps_of_dependencies": ["dep"], "suffix": ""},
	"injected_packages": {}}`

func TestPipxProblems(t *testing.T) {
	me := pipxTestUser(t)
	c := &resource.Ctx{Context: context.Background()}
	dir := t.TempDir()
	py := fakePython(t, dir, "python3.12", "3.12", "/usr/bin")
	failing := filepath.Join(dir, "failing")
	if err := os.WriteFile(failing, []byte("#!/bin/sh\necho 'Fatal Python error: init_fs_encoding' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	inspect := func(sc scope) ([]string, error) {
		t.Helper()
		e, err := inspectPipx(c, sc, "black", pipxVenv(sc, "black"))
		return e.Problems, err
	}
	fresh := func(built, metadata string) (scope, string) {
		t.Helper()
		home := t.TempDir()
		sc := pipxTestScope(me, home)
		return sc, pipxTestVenv(t, sc, "black", py, built, metadata, "black", "blackd")
	}

	// Converged: no problems, the Python read, and the interpreter it was
	// made with, which a reinstall keeps.
	sc, venv := fresh("3.12.3", blackMetadata)
	e, err := inspectPipx(c, sc, "black", venv)
	if err != nil || len(e.Problems) != 0 || e.Python != "3.12" || !e.HasMeta || e.Interpreter != py {
		t.Fatalf("converged: %+v, %v", e, err)
	}
	bin := sc.Bin
	// Through links inside the environment, relative ones too, to the first
	// one outside it.
	os.Rename(filepath.Join(venv, "bin", "python"), filepath.Join(venv, "bin", "python3.12"))
	os.Symlink("python3.12", filepath.Join(venv, "bin", "python"))
	if e, _ := inspectPipx(c, sc, "black", venv); e.Interpreter != py {
		t.Errorf("through bin/python3.12: %q", e.Interpreter)
	}

	// A command removed, another pointing elsewhere, then a file.
	os.Remove(filepath.Join(bin, "blackd"))
	if got, err := inspect(sc); err != nil || !slices.Equal(got, []string{bin + "/blackd is missing"}) {
		t.Errorf("removed: %q, %v", got, err)
	}
	os.Symlink("/bin/true", filepath.Join(bin, "blackd"))
	if got, _ := inspect(sc); !slices.Equal(got, []string{bin + "/blackd is not black's command"}) {
		t.Errorf("foreign link: %q", got)
	}
	os.Remove(filepath.Join(bin, "blackd"))
	os.WriteFile(filepath.Join(bin, "blackd"), nil, 0o755)
	if got, _ := inspect(sc); !slices.Equal(got, []string{bin + "/blackd is not black's command"}) {
		t.Errorf("a file: %q", got)
	}
	// A link reaching the command through another path is pipx's.
	os.Remove(filepath.Join(bin, "blackd"))
	other := filepath.Join(t.TempDir(), "venvs")
	os.Symlink(filepath.Dir(venv), other)
	os.Symlink(filepath.Join(other, "black", "bin", "blackd"), filepath.Join(bin, "blackd"))
	if got, _ := inspect(sc); len(got) != 0 {
		t.Errorf("through a link: %q", got)
	}
	// A link to the command when the command is gone.
	os.Remove(filepath.Join(venv, "bin", "black"))
	if got, _ := inspect(sc); len(got) != 0 {
		t.Errorf("a link pipx made, to a missing command: %q", got)
	}

	// Its dependencies' commands, only when it includes them.
	sc, venv = fresh("3.12.3", strings.Replace(blackMetadata, `"include_dependencies": false`, `"include_dependencies": true`, 1))
	if got, _ := inspect(sc); !slices.Equal(got, []string{sc.Bin + "/dep is missing"}) {
		t.Errorf("include deps: %q", got)
	}
	// A bin directory that is a file: every command missing.
	os.RemoveAll(sc.Bin)
	os.WriteFile(sc.Bin, nil, 0o644)
	if got, _ := inspect(sc); !slices.Equal(got, []string{sc.Bin + "/black is missing", sc.Bin + "/blackd is missing", sc.Bin + "/dep is missing"}) {
		t.Errorf("bin a file: %q", got)
	}

	// Its Python: gone, missing, built for another version, failing.
	sc, venv = fresh("3.12.3", blackMetadata)
	python := filepath.Join(venv, "bin", "python")
	os.Remove(python)
	os.Symlink("/nonexistent/python3.12", python)
	if got, _ := inspect(sc); !slices.Equal(got, []string{"its Python is gone: bin/python is a broken link"}) {
		t.Errorf("dangling: %q", got)
	}
	os.Remove(python)
	if got, _ := inspect(sc); !slices.Equal(got, []string{"its Python is gone: bin/python is missing"}) {
		t.Errorf("missing: %q", got)
	}
	os.Symlink(py, python)
	os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), []byte("home = /usr/bin\nversion = 3.1.0\n"), 0o644)
	if e, _ := inspectPipx(c, sc, "black", venv); !slices.Equal(e.Problems, []string{"built for Python 3.1, runs 3.12"}) || e.Python != "3.1" || e.Interpreter != "" {
		t.Errorf("another version: %+v", e)
	}
	os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), []byte("home = /usr/bin\n"), 0o644)
	if e, _ := inspectPipx(c, sc, "black", venv); !slices.Equal(e.Problems, []string{venv + "/pyvenv.cfg: no Python version"}) || e.Python != "" {
		t.Errorf("no version: %+v", e)
	}
	os.Remove(filepath.Join(venv, "pyvenv.cfg"))
	if got, _ := inspect(sc); !slices.Equal(got, []string{"its pyvenv.cfg is missing"}) {
		t.Errorf("no pyvenv.cfg: %q", got)
	}
	os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), []byte("home = /usr/bin\nversion = 3.12.3\n"), 0o644)
	os.Remove(python)
	os.Symlink(failing, python)
	if e, _ := inspectPipx(c, sc, "black", venv); !slices.Equal(e.Problems, []string{"bin/python fails: exit status 1: Fatal Python error: init_fs_encoding"}) || e.Interpreter != "" {
		t.Errorf("failing: %+v", e)
	}

	// No metadata, or metadata pipx cannot have written: one problem, and
	// no command checked.
	sc, venv = fresh("3.12.3", "")
	os.Remove(filepath.Join(sc.Bin, "blackd"))
	if e, err := inspectPipx(c, sc, "black", venv); err != nil || e.HasMeta || !slices.Equal(e.Problems, []string{venv + " has no readable pipx_metadata.json"}) {
		t.Errorf("no metadata: %+v, %v", e, err)
	}
	os.WriteFile(filepath.Join(venv, "pipx_metadata.json"), []byte("{\"main"), 0o644)
	if got, _ := inspect(sc); !slices.Equal(got, []string{venv + " has no readable pipx_metadata.json"}) {
		t.Errorf("truncated metadata: %q", got)
	}
	os.Remove(filepath.Join(venv, "pipx_metadata.json"))
	os.Mkdir(filepath.Join(venv, "pipx_metadata.json"), 0o755)
	if got, _ := inspect(sc); !slices.Equal(got, []string{venv + " has no readable pipx_metadata.json"}) {
		t.Errorf("a directory: %q", got)
	}

	// Another package, or a suffix: an error.
	sc, venv = fresh("3.12.3", strings.Replace(blackMetadata, `"package": "black"`, `"package": "blue"`, 1))
	if _, err := inspect(sc); err == nil || err.Error() != venv+" holds blue, not black" {
		t.Errorf("another package: %v", err)
	}
	sc, venv = fresh("3.12.3", strings.Replace(blackMetadata, `"suffix": ""`, `"suffix": "2"`, 1))
	if _, err := inspect(sc); err == nil || !strings.Contains(err.Error(), "pipx's --suffix is not supported") {
		t.Errorf("suffix: %v", err)
	}
}

func TestPipxFailure(t *testing.T) {
	for _, tc := range []struct{ err, want string }{
		{"/v/bin/python: exit status 1", "exit status 1"},
		{"/v/bin/python: exit status 1\nTraceback\n  ...\nImportError: x\n", "exit status 1: ImportError: x"},
		{`/v/bin/python printed "", not its version`, `/v/bin/python printed "", not its version`},
	} {
		if got := pipxFailure("/v/bin/python", errors.New(tc.err)); got != tc.want {
			t.Errorf("pipxFailure(%q) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestPipxPackageRead(t *testing.T) {
	me := pipxTestUser(t)
	c := &resource.Ctx{Context: context.Background()}
	dir := t.TempDir()
	py := fakePython(t, dir, "python3.12", "3.12", "/usr/bin")
	home := t.TempDir()
	fakeAccounts(t, map[string]string{me: home, "nohome": filepath.Join(home, "missing")})
	sc := pipxTestScope(me, home)

	read := func(s PipxPackageSpec) (pipxObserved, bool, error) {
		t.Helper()
		if err := s.Normalize(); err != nil {
			t.Fatal(err)
		}
		return pipxImpl{}.Read(c, &s)
	}
	for _, s := range []PipxPackageSpec{{Name: "black", User: me}, {Name: "black", User: "nohome"}, {Name: "black", User: "tend-nobody"}} {
		if _, ok, err := read(s); ok || err != nil {
			t.Errorf("Read(%+v) = %v, %v; want absent", s, ok, err)
		}
	}

	// A file where the environment goes.
	if err := os.MkdirAll(filepath.Join(home, ".local", "share", "pipx", "venvs"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := pipxVenv(sc, "black")
	os.WriteFile(file, nil, 0o644)
	if _, _, err := read(PipxPackageSpec{Name: "black", User: me}); err == nil || err.Error() != file+" is not a directory: remove it, so pipx can install black there" {
		t.Errorf("a file: %v", err)
	}
	os.Remove(file)

	// Version, source and Python only when the spec sets them.
	wheels := t.TempDir()
	real := filepath.Join(wheels, "real")
	os.Mkdir(real, 0o755)
	os.Symlink(real, filepath.Join(wheels, "link"))
	whl := filepath.Join(real, "black-24.4.2-py3-none-any.whl")
	pipxTestVenv(t, sc, "black", py, "3.12.3", `{"main_package": {"package": "black", "package_or_url": "`+whl+`", "package_version": "24.4.2",
		"include_dependencies": true, "apps": ["black"], "apps_of_dependencies": [], "suffix": ""},
		"injected_packages": {"Typing_Extensions": {"package_or_url": "typing_extensions"}, "six": {"package_or_url": "six"}}}`, "black")
	o, ok, err := read(PipxPackageSpec{Name: "Black", User: me})
	if err != nil || !ok || o.Version != "" || o.Source != "" || o.Python != "" || !o.IncludeDeps ||
		!slices.Equal(o.Inject, []string{"six", "typing-extensions"}) || len(o.Problems) != 0 {
		t.Errorf("unset: %+v, %v, %v", o, ok, err)
	}
	o, _, _ = read(PipxPackageSpec{Name: "black", User: me, Version: "24.1.0", Source: whl, Python: "python3.12"})
	if o.Version != "24.4.2" || o.Source != whl || o.Python != "3.12" {
		t.Errorf("set: %+v", o)
	}
	// A version is matched as == does: 24.4.2.0 is the 24.4.2 installed.
	o, _, _ = read(PipxPackageSpec{Name: "black", User: me, Version: "24.4.2.0"})
	if o.Version != "24.4.2.0" {
		t.Errorf("padded: %+v", o)
	}
	// pipx records a path with its links resolved: the spec's path through
	// them reads as written, also once the file is gone; another path as
	// pipx recorded it.
	linked := filepath.Join(wheels, "link", "black-24.4.2-py3-none-any.whl")
	o, _, _ = read(PipxPackageSpec{Name: "black", User: me, Source: linked})
	if o.Source != linked {
		t.Errorf("through a link, the file gone: %+v", o)
	}
	os.WriteFile(whl, nil, 0o644)
	o, _, _ = read(PipxPackageSpec{Name: "black", User: me, Source: linked})
	if o.Source != linked {
		t.Errorf("through a link: %+v", o)
	}
	os.Symlink(whl, filepath.Join(wheels, "file-link.whl"))
	o, _, _ = read(PipxPackageSpec{Name: "black", User: me, Source: filepath.Join(wheels, "file-link.whl")})
	if o.Source != filepath.Join(wheels, "file-link.whl") {
		t.Errorf("a link to the file: %+v", o)
	}
	o, _, _ = read(PipxPackageSpec{Name: "black", User: me, Source: filepath.Join(real, "other.whl")})
	if o.Source != whl {
		t.Errorf("another path: %+v", o)
	}

	// A package to inject that it has installed already, as a dependency,
	// counts as injected; one it has not, not.
	site := filepath.Join(pipxVenv(sc, "black"), "lib", "python3.12", "site-packages")
	os.MkdirAll(filepath.Join(site, "toml-0.10.2.dist-info"), 0o755)
	os.MkdirAll(filepath.Join(site, "PyYAML-6.0.1-py3.12.egg-info"), 0o755)
	os.MkdirAll(filepath.Join(site, "toml"), 0o755)
	o, _, _ = read(PipxPackageSpec{Name: "black", User: me, Inject: []string{"attrs", "pyyaml", "six", "toml"}})
	if !slices.Equal(o.Inject, []string{"pyyaml", "six", "toml", "typing-extensions"}) {
		t.Errorf("installed already: %q", o.Inject)
	}
	o, _, _ = read(PipxPackageSpec{Name: "black", User: me})
	if !slices.Equal(o.Inject, []string{"six", "typing-extensions"}) {
		t.Errorf("installed, not listed: %q", o.Inject)
	}

	// A source pipx recorded with credentials: shown without them.
	meta := filepath.Join(pipxVenv(sc, "black"), "pipx_metadata.json")
	b, _ := os.ReadFile(meta)
	os.WriteFile(meta, []byte(strings.Replace(string(b), `"package_or_url": "`+whl+`"`, `"package_or_url": "https://tok:s3cret@h/black.whl"`, 1)), 0o644)
	o, _, _ = read(PipxPackageSpec{Name: "black", User: me, Source: "https://h/black.whl"})
	if o.Source != "https://tok:****@h/black.whl" {
		t.Errorf("credentials: %+v", o)
	}

	// pipx 1.0's home, once it exists, is where tend looks.
	os.MkdirAll(filepath.Join(home, ".local", "pipx"), 0o755)
	if _, ok, err := read(PipxPackageSpec{Name: "black", User: me}); ok || err != nil {
		t.Errorf("pipx 1.0's home: %v, %v", ok, err)
	}
}

func TestPipxPackageDesired(t *testing.T) {
	me := pipxTestUser(t)
	c := &resource.Ctx{Context: context.Background()}
	dir := t.TempDir()
	fakePython(t, dir, "python3.99", "3.99", "/usr/bin")
	onPath(t, dir)
	s := PipxPackageSpec{Name: "black", User: me, Version: "24.4.2", Source: "/srv/b.whl", IncludeDeps: true, Inject: []string{"six"}}
	o, err := pipxImpl{}.Desired(c, &s)
	if err != nil || o.Version != "24.4.2" || o.Source != "/srv/b.whl" || o.Python != "" || !o.IncludeDeps || !slices.Equal(o.Inject, []string{"six"}) || o.Problems != nil {
		t.Errorf("Desired = %+v, %v", o, err)
	}
	for _, tc := range []struct{ python, user, want string }{
		{"python3.99", me, "3.99"},
		{"python3.98", me, "python3.98 (not installed yet)"},
		{filepath.Join(dir, "python3.97"), me, filepath.Join(dir, "python3.97") + " (not installed yet)"},
		{"python3.99", "tend-nobody", "python3.99 (user tend-nobody does not exist yet)"},
	} {
		s := PipxPackageSpec{Name: "black", User: tc.user, Python: tc.python}
		if o, err := (pipxImpl{}).Desired(c, &s); err != nil || o.Python != tc.want {
			t.Errorf("Desired(%s as %s) = %q, %v; want %q", tc.python, tc.user, o.Python, err, tc.want)
		}
	}
}

func TestPipxCommand(t *testing.T) {
	cmd := pipxCommand(everyUser, "/usr/bin/pipx", "install", "black")
	if cmd.Name != "/usr/bin/pipx" || cmd.User != "root" || cmd.Dir != "" || !slices.Equal(cmd.Args, []string{"install", "black"}) ||
		!slices.Equal(cmd.Env, []string{"PIPX_HOME=/opt/pipx", "PIPX_BIN_DIR=/usr/local/bin", "PIPX_MAN_DIR=/usr/local/share/man", "PIPX_USE_EMOJI=0", "USE_EMOJI=0"}) {
		t.Errorf("every user: %+v", cmd)
	}
	cmd = pipxCommand(pipxTestScope("dev", "/home/dev"), "/usr/local/bin/pipx", "uninstall", "black")
	if cmd.Name != "/usr/local/bin/pipx" || cmd.User != "dev" || !slices.Equal(cmd.Args, []string{"uninstall", "black"}) ||
		!slices.Equal(cmd.Env, []string{"PIPX_USE_EMOJI=0", "USE_EMOJI=0"}) {
		t.Errorf("a user: %+v", cmd)
	}
}

// pipxStepsEqual reports whether a and b are the same pipx commands.
func pipxStepsEqual(a, b []pipxStep) bool {
	return slices.EqualFunc(a, b, func(x, y pipxStep) bool {
		return slices.Equal(x.Args, y.Args) && x.Hold == y.Hold && x.Package == y.Package
	})
}

func TestPipxInstallRecord(t *testing.T) {
	// Nothing recorded: as the spec says.
	for _, tc := range []struct {
		spec PipxPackageSpec
		want []pipxStep
	}{
		{PipxPackageSpec{Name: "black"}, []pipxStep{{Args: []string{"install", "black"}}}},
		{PipxPackageSpec{Name: "black", Version: "24.4.2"}, []pipxStep{{Args: []string{"install", "black==24.4.2"}}}},
		{PipxPackageSpec{Name: "black", Version: "24.4.2", Source: "/srv/b.whl"}, []pipxStep{{Args: []string{"install", "/srv/b.whl"}}}},
		{PipxPackageSpec{Name: "black", Source: "git+https://github.com/psf/black@24.4.2"}, []pipxStep{{Args: []string{"install", "git+https://github.com/psf/black@24.4.2"}}}},
		{PipxPackageSpec{Name: "ansible", Python: "python3.12", IncludeDeps: true, Inject: []string{"six", "toml"}}, []pipxStep{
			{Args: []string{"install", "--python", "python3.12", "--include-deps", "ansible"}},
			{Args: []string{"inject", "ansible", "six"}, Package: "six"},
			{Args: []string{"inject", "ansible", "toml"}, Package: "toml"},
		}},
	} {
		s := tc.spec
		if got := pipxSteps(s.Name, s.Python, pipxInstallRecord(&s, nil)); !pipxStepsEqual(got, tc.want) {
			t.Errorf("%+v:\n%q\nwant\n%q", tc.spec, got, tc.want)
		}
	}

	// A reinstall keeps what pipx recorded of what the spec leaves unset:
	// the source and version installed, pip and venv arguments, how it
	// injected a package.
	now := &pipxMetadata{
		MainPackage: pipxPackage{Package: "black", PackageOrURL: "black[d]>=24", PackageVersion: "24.1.0", PipArgs: []string{"--index-url", "https://h/simple"}},
		InjectedPackages: map[string]pipxPackage{
			"Six":  {PackageOrURL: "six==1.16.0", PackageVersion: "1.16.0"},
			"plug": {PackageOrURL: "https://h/plug.whl", PackageVersion: "2.0", IncludeApps: true},
			"toml": {PackageOrURL: "toml", PackageVersion: "0.10.2"},
		},
		VenvArgs: []string{"--system-site-packages"},
	}
	install := func(target string) []string {
		return []string{"install", "--python", "/usr/bin/python3.11", "--pip-args=--index-url https://h/simple", "--system-site-packages", target}
	}
	for _, tc := range []struct {
		spec PipxPackageSpec
		want []pipxStep
	}{
		// Unpinned: as recorded, held to the version installed.
		{PipxPackageSpec{Name: "black"}, []pipxStep{{Args: install("black[d]>=24"), Hold: "black==24.1.0"}}},
		// The version installed, also as == matches it: the same.
		{PipxPackageSpec{Name: "black", Version: "24.1.0"}, []pipxStep{{Args: install("black[d]>=24"), Hold: "black==24.1.0"}}},
		{PipxPackageSpec{Name: "black", Version: "24.1"}, []pipxStep{{Args: install("black[d]>=24"), Hold: "black==24.1.0"}}},
		// Another version: from the index, with the recorded extras.
		{PipxPackageSpec{Name: "black", Version: "24.4.2"}, []pipxStep{{Args: install("black[d]==24.4.2")}}},
		// The spec's source.
		{PipxPackageSpec{Name: "black", Source: "/srv/b.whl", Version: "24.1.0"}, []pipxStep{{Args: install("/srv/b.whl")}}},
		// Injected as pipx recorded it, at its version; or by name, and
		// one no longer listed is not.
		{PipxPackageSpec{Name: "black", Inject: []string{"plug", "six", "typing-extensions"}}, []pipxStep{
			{Args: install("black[d]>=24"), Hold: "black==24.1.0"},
			{Args: []string{"inject", "--include-apps", "black", "https://h/plug.whl"}, Package: "plug"},
			{Args: []string{"inject", "black", "six==1.16.0"}, Package: "six"},
			{Args: []string{"inject", "black", "typing-extensions"}, Package: "typing-extensions"},
		}},
		{PipxPackageSpec{Name: "black", Inject: []string{"toml"}}, []pipxStep{
			{Args: install("black[d]>=24"), Hold: "black==24.1.0"},
			{Args: []string{"inject", "black", "toml"}, Hold: "toml==0.10.2", Package: "toml"},
		}},
	} {
		s := tc.spec
		if got := pipxSteps(s.Name, "/usr/bin/python3.11", pipxInstallRecord(&s, now)); !pipxStepsEqual(got, tc.want) {
			t.Errorf("%+v:\n%q\nwant\n%q", tc.spec, got, tc.want)
		}
	}
	// include_deps as the spec says.
	if got := pipxSteps("black", "", pipxInstallRecord(&PipxPackageSpec{Name: "black", IncludeDeps: true}, now)); !slices.Contains(got[0].Args, "--include-deps") {
		t.Errorf("include_deps: %q", got)
	}
}

func TestParseInstalledPackage(t *testing.T) {
	for _, tc := range []struct{ out, want string }{
		// pipx 1.0 to 1.22, emoji off.
		{"  installed package pycowsay 0.0.0.1, installed using Python 3.10.12\n  These apps are now globally available\n    - pycowsay\ndone! \n", "pycowsay"},
		{"creating virtual environment...\ninstalling tend-pipx-test from spec '/w/t.whl'...\ndone! \n  installed package tend-pipx-test 1.0, installed using Python 3.12.16\n", "tend-pipx-test"},
		{"  installed package pycowsay 0.0.0.2 (pycowsay2), installed using Python 3.10.12\n", "pycowsay"},
		{"'pycowsay' already seems to be installed. Not modifying existing installation\n", ""},
		{"  injected package six into venv pycowsay\n", ""},
		{"", ""},
	} {
		if got := parseInstalledPackage(tc.out); got != tc.want {
			t.Errorf("parseInstalledPackage(%q) = %q, want %q", tc.out, got, tc.want)
		}
	}
}

func TestPipxInjectOnly(t *testing.T) {
	want := pipxObserved{Version: "1.0", Inject: []string{"six", "typing-extensions"}}
	for _, tc := range []struct {
		current pipxObserved
		missing []string
		ok      bool
	}{
		{pipxObserved{Version: "1.0", Inject: []string{"six", "typing-extensions"}}, nil, true},
		{pipxObserved{Version: "1.0"}, []string{"six", "typing-extensions"}, true},
		{pipxObserved{Version: "1.0", Inject: []string{"typing-extensions"}}, []string{"six"}, true},
		{pipxObserved{Version: "1.0", Inject: []string{"six", "toml"}}, nil, false},
		{pipxObserved{Version: "0.9", Inject: []string{"six"}}, nil, false},
		{pipxObserved{Version: "1.0", Source: "/x.whl"}, nil, false},
		{pipxObserved{Version: "1.0", Python: "3.12"}, nil, false},
		{pipxObserved{Version: "1.0", IncludeDeps: true}, nil, false},
		{pipxObserved{Version: "1.0", Problems: []string{"x is missing"}}, nil, false},
	} {
		missing, ok := pipxInjectOnly(tc.current, want)
		if ok != tc.ok || !slices.Equal(missing, tc.missing) {
			t.Errorf("pipxInjectOnly(%+v) = %q, %v; want %q, %v", tc.current, missing, ok, tc.missing, tc.ok)
		}
	}
}

func TestPipxProblemsError(t *testing.T) {
	if err := pipxProblemsError([]string{"/usr/local/bin/pycowsay is not tend-pipx-meta's command"}); err.Error() != "/usr/local/bin/pycowsay is not tend-pipx-meta's command: remove what is there, or the application that provides it" {
		t.Errorf("foreign command: %v", err)
	}
	if err := pipxProblemsError([]string{"its Python is gone: bin/python is a broken link", "/b/x is missing"}); err.Error() != "its Python is gone: bin/python is a broken link; /b/x is missing" {
		t.Errorf("others: %v", err)
	}
}

func TestPipxHold(t *testing.T) {
	for _, tc := range []struct{ source, version, want string }{
		{"pycowsay", "0.0.0.1", "pycowsay==0.0.0.1"},
		{"PyCowSay", "0.0.0.1", "PyCowSay==0.0.0.1"},
		{"pycowsay==0.0.0.2", "0.0.0.1", "pycowsay==0.0.0.1"},
		{"pycowsay<0.0.0.2", "0.0.0.1", "pycowsay==0.0.0.1"},
		{"pycowsay >= 0.0.0.1, < 0.0.0.3", "0.0.0.2", "pycowsay==0.0.0.2"},
		{"pycowsay (>=0.0.0.1)", "0.0.0.2", "pycowsay==0.0.0.2"},
		// With extras or environment markers, as pipx records them.
		{"tend-pipx-test[x]", "1.0", "tend-pipx-test==1.0"},
		{"black[d, jupyter]>=24", "24.4.2", "black==24.4.2"},
		{"black; python_version >= '3.8'", "24.4.2", "black==24.4.2"},
		{"black[d] >=24 ; os_name == 'posix'", "24.4.2", "black==24.4.2"},
		// Pinned to it already, or no version: nothing to hold.
		{"pycowsay==0.0.0.1", "0.0.0.1", ""},
		{"black[d] == 24.4.2", "24.4.2", ""},
		{"pycowsay", "", ""},
		// Not a release on the index: held to nothing.
		{"black @ git+https://github.com/psf/black", "24.4.2", ""},
		{"black[d]@ https://h/black-24.4.2-py3-none-any.whl", "24.4.2", ""},
		{"https://h/pycowsay-0.0.0.1-py3-none-any.whl", "0.0.0.1", ""},
		{"git+https://github.com/o/r@v1", "1.0", ""},
		{"/srv/pycowsay", "0.0.0.1", ""},
		{"/srv/pycowsay[x]", "0.0.0.1", ""},
	} {
		if got := pipxHold(tc.source, tc.version); got != tc.want {
			t.Errorf("pipxHold(%q, %q) = %q, want %q", tc.source, tc.version, got, tc.want)
		}
	}
	for _, tc := range []struct{ source, want string }{
		{"black[d]", "[d]"},
		{"black[d, jupyter]>=24", "[d,jupyter]"},
		{"black==24.4.2", ""},
		{"black[d] @ https://h/b.whl", ""},
		{"/srv/b[d]", ""},
	} {
		if got := pipxExtras(tc.source); got != tc.want {
			t.Errorf("pipxExtras(%q) = %q, want %q", tc.source, got, tc.want)
		}
	}
}

func TestPipxPipArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{nil, nil},
		{[]string{"--index-url", "https://h/simple"}, []string{"--pip-args=--index-url https://h/simple"}},
		// Escaped, never quoted: pipx 1.7 strips quotes around the value.
		{[]string{"--find-links", "/w x/it's"}, []string{`--pip-args=--find-links /w\ x/it\'s`}},
		{[]string{"--find-links=/w", "--editable"}, []string{"--pip-args=--find-links=/w --editable"}},
		{[]string{"--config-settings", ""}, []string{"--pip-args=--config-settings ''"}},
	} {
		if got := pipxPipArgs(tc.args); !slices.Equal(got, tc.want) {
			t.Errorf("pipxPipArgs(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestPipxRestoreRecord(t *testing.T) {
	orig := pipxMetadata{
		MainPackage: pipxPackage{Package: "tool", PackageOrURL: "tool", PackageVersion: "1.0", PipArgs: []string{"--find-links", "/srv/w x"}, IncludeDependencies: true},
		InjectedPackages: map[string]pipxPackage{
			"Six":  {PackageOrURL: "six", PackageVersion: "1.16.0"},
			"plug": {PackageOrURL: "https://h/plug.whl", PackageVersion: "2.0", PipArgs: []string{"--no-deps"}, IncludeApps: true, IncludeDependencies: true},
			"toml": {PackageVersion: "0.10.2"},
		},
		VenvArgs: []string{"--system-site-packages"},
	}
	// As tend's reinstall left it: another version, six upgraded, plug
	// and toml dropped, a new package injected.
	now := &pipxMetadata{
		MainPackage: pipxPackage{Package: "tool", PackageOrURL: "tool==2.0", PackageVersion: "2.0", PipArgs: []string{"--find-links", "/srv/w x"}},
		InjectedPackages: map[string]pipxPackage{
			"six":  {PackageOrURL: "six", PackageVersion: "1.17.0"},
			"yaml": {PackageOrURL: "yaml", PackageVersion: "6.0"},
		},
		VenvArgs: []string{"--system-site-packages"},
	}
	// The packages it had injected, as pipx injected them then, and six as
	// it is injected now: its version is not tend's.
	injects := func(six string) []pipxStep {
		return []pipxStep{
			{Args: []string{"inject", "--pip-args=--no-deps", "--include-apps", "--include-deps", "tool", "https://h/plug.whl"}, Package: "plug"},
			{Args: []string{"inject", "tool", "six"}, Hold: "six==" + six, Package: "six"},
			{Args: []string{"inject", "tool", "toml"}, Hold: "toml==0.10.2", Package: "toml"},
		}
	}
	install := []string{"install", "--python", "/usr/bin/python3.11", `--pip-args=--find-links /srv/w\ x`, "--system-site-packages", "--include-deps"}
	for _, tc := range []struct {
		spec PipxPackageSpec
		now  *pipxMetadata
		want []pipxStep
	}{
		// The version the spec set goes back to the original.
		{PipxPackageSpec{Name: "tool", Version: "2.0"}, now, append([]pipxStep{{Args: append(slices.Clone(install), "tool"), Hold: "tool==1.0"}}, injects("1.17.0")...)},
		// So does one that came with the spec's source.
		{PipxPackageSpec{Name: "tool", Source: "/srv/tool-2.0.whl"}, now, append([]pipxStep{{Args: append(slices.Clone(install), "tool"), Hold: "tool==1.0"}}, injects("1.17.0")...)},
		// A source and version tend never managed stay as recorded now.
		{PipxPackageSpec{Name: "tool"}, now, append([]pipxStep{{Args: append(slices.Clone(install), "tool==2.0")}}, injects("1.17.0")...)},
		// pipx's record unreadable now: the original.
		{PipxPackageSpec{Name: "tool"}, nil, append([]pipxStep{{Args: append(slices.Clone(install), "tool"), Hold: "tool==1.0"}}, injects("1.16.0")...)},
	} {
		if got := pipxSteps("tool", "/usr/bin/python3.11", pipxRestoreRecord(orig, tc.now, &tc.spec)); !pipxStepsEqual(got, tc.want) {
			t.Errorf("spec %+v:\n%q\nwant\n%q", tc.spec, got, tc.want)
		}
	}

	// A URL or path, and nothing else recorded: as it is.
	for _, src := range []string{"https://h/tool-1.0-py3-none-any.whl", "/srv/tool"} {
		m := pipxMetadata{MainPackage: pipxPackage{Package: "tool", PackageOrURL: src, PackageVersion: "1.0"}}
		if got := pipxSteps("tool", "", pipxRestoreRecord(m, now, &PipxPackageSpec{Name: "tool", Version: "2.0"})); !pipxStepsEqual(got, []pipxStep{{Args: []string{"install", "--system-site-packages", src}}}) {
			t.Errorf("%s: %q", src, got)
		}
	}

	// Pinned by hand, then upgraded by hand (pipx records the bare name),
	// with an unpinned spec that injected six: six goes, the upgrade
	// stays, held to the version installed, from what pipx records now,
	// which allows it.
	pinned := pipxMetadata{MainPackage: pipxPackage{Package: "pycowsay", PackageOrURL: "pycowsay==0.0.0.1", PackageVersion: "0.0.0.1"}}
	upgraded := &pipxMetadata{
		MainPackage:      pipxPackage{Package: "pycowsay", PackageOrURL: "pycowsay", PackageVersion: "0.0.0.2"},
		InjectedPackages: map[string]pipxPackage{"six": {PackageOrURL: "six", PackageVersion: "1.17.0"}},
	}
	if got := pipxSteps("pycowsay", "", pipxRestoreRecord(pinned, upgraded, &PipxPackageSpec{Name: "pycowsay", Inject: []string{"six"}})); !pipxStepsEqual(got, []pipxStep{{Args: []string{"install", "pycowsay"}, Hold: "pycowsay==0.0.0.2"}}) {
		t.Errorf("upgraded by hand: %q", got)
	}
	// Extras, and the version the spec set: back to the original's.
	extras := pipxMetadata{MainPackage: pipxPackage{Package: "t", PackageOrURL: "t[x]", PackageVersion: "1.0"}}
	if got := pipxSteps("t", "", pipxRestoreRecord(extras, &pipxMetadata{MainPackage: pipxPackage{Package: "t", PackageOrURL: "t[x]==2.0", PackageVersion: "2.0"}}, &PipxPackageSpec{Name: "t", Version: "2.0"})); !pipxStepsEqual(got, []pipxStep{{Args: []string{"install", "t[x]"}, Hold: "t==1.0"}}) {
		t.Errorf("extras: %q", got)
	}
}

func TestPipxRedact(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"http://deploytoken:s3cret@127.0.0.1:8765/t-1.0-py3-none-any.whl", "http://deploytoken:****@127.0.0.1:8765/t-1.0-py3-none-any.whl"},
		{"https://tok@h/x.whl", "https://****@h/x.whl"},
		{"git+https://tok@github.com/o/r", "git+https://****@github.com/o/r"},
		{"git+ssh://git:pw@h/r", "git+ssh://git:****@h/r"},
		{"install --pip-args=--index-url https://u:p@ss@h/simple x https://v:q@h/y.whl", "install --pip-args=--index-url https://u:****@h/simple x https://v:****@h/y.whl"},
		// No secret: as it is.
		{"git+ssh://git@github.com/o/r", "git+ssh://git@github.com/o/r"},
		{"http://h/x@y.whl", "http://h/x@y.whl"},
		{"/srv/x.whl", "/srv/x.whl"},
		{"pycowsay==0.0.0.1", "pycowsay==0.0.0.1"},
		{"black @ git+https://github.com/psf/black", "black @ git+https://github.com/psf/black"},
	} {
		if got := pipxRedact(tc.in); got != tc.want {
			t.Errorf("pipxRedact(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPipxKept(t *testing.T) {
	orig := &pipxRecord{Source: "pycowsay==0.0.0.1", Version: "0.0.0.1", Inject: []string{"typing-extensions"}}
	for _, tc := range []struct {
		now  *pipxRecord
		spec PipxPackageSpec
		kept bool
	}{
		{&pipxRecord{Source: "pycowsay==0.0.0.1", Version: "0.0.0.1", Inject: []string{"typing-extensions"}}, PipxPackageSpec{Version: "0.0.0.1"}, true},
		// Version and source count only when the spec set them.
		{&pipxRecord{Source: "pycowsay", Version: "0.0.0.2", Inject: []string{"typing-extensions"}}, PipxPackageSpec{}, true},
		{&pipxRecord{Source: "pycowsay==0.0.0.2", Version: "0.0.0.2", Inject: []string{"typing-extensions"}}, PipxPackageSpec{Version: "0.0.0.2"}, false},
		{&pipxRecord{Source: "/srv/p.whl", Version: "0.0.0.1", Inject: []string{"typing-extensions"}}, PipxPackageSpec{Source: "/srv/p.whl"}, false},
		{&pipxRecord{Source: "/srv/p.whl", Version: "0.0.0.1", Inject: []string{"typing-extensions"}}, PipxPackageSpec{Version: "0.0.0.1"}, true},
		// What it includes and injects always.
		{&pipxRecord{Source: "pycowsay==0.0.0.1", Version: "0.0.0.1", IncludeDeps: true, Inject: []string{"typing-extensions"}}, PipxPackageSpec{}, false},
		{&pipxRecord{Source: "pycowsay==0.0.0.1", Version: "0.0.0.1", Inject: []string{"six"}}, PipxPackageSpec{}, false},
		{&pipxRecord{Source: "pycowsay==0.0.0.1", Version: "0.0.0.1"}, PipxPackageSpec{}, false},
		// pipx's record unreadable.
		{nil, PipxPackageSpec{}, false},
	} {
		if got := pipxKept(tc.now, orig, &tc.spec); got != tc.kept {
			t.Errorf("pipxKept(%+v, spec %+v) = %v", tc.now, tc.spec, got)
		}
	}
}

// fakePipx puts a pipx on PATH that installs as pipx does in the pipx home
// of sc, whose user is the one tests run as, with python as every
// environment's interpreter. A target's version is what follows "==", else
// 1.0; ctl/holds names the package a target that is a path or URL holds
// (else the target's name); a target listed in ctl/bad installs version
// 0.0; a constraint in PIP_CONSTRAINT's file sets the version, and is
// logged as "held <constraint>", and one that holds a pinned target or
// injected package to another version fails, as pip's resolver does; an
// injected package is recorded with its version, as the main package is;
// ctl/requires lists the distributions an
// install brings along, which inject then leaves unrecorded, as pipx 1.7
// and later; ctl/extra names another command an install links; every
// install has a dependency's command, dep, linked with --include-deps;
// ctl/noinject makes inject fail; ctl/fail makes install fail. It returns
// the log of its arguments.
func fakePipx(t *testing.T, sc scope, python string) (dir, log string) {
	t.Helper()
	dir = t.TempDir()
	venvs := filepath.Join(pipxHome(sc), "venvs")
	body := `ctl=` + dir + `
venvs=` + venvs + `
bin=` + sc.Bin + `
meta() {
	v=$1; inj=""
	for f in "$v"/.inj/*; do [ -e "$f" ] || continue; inj="$inj${inj:+, }\"$(basename "$f")\": {\"package_or_url\": \"$(cat "$f")\", \"package_version\": \"$(cat "$v/.injv/$(basename "$f")")\"}"; done
	apps="\"$(cat "$v/.pkg")\""; [ -e "$v/.extra" ] && apps="$apps, \"$(cat "$v/.extra")\""
	printf '{"main_package": {"package": "%s", "package_or_url": "%s", "package_version": "%s", "include_dependencies": %s, "apps": [%s], "apps_of_dependencies": ["dep"], "suffix": ""}, "injected_packages": {%s}}\n' \
		"$(cat "$v/.pkg")" "$(cat "$v/.target")" "$(cat "$v/.version")" "$(cat "$v/.deps")" "$apps" "$inj" > "$v/pipx_metadata.json"
}
[ -n "$PIP_CONSTRAINT" ] && echo "held $(cat "$PIP_CONSTRAINT")" >> "$ctl/pipx.args"
link() { [ -e "$bin/$2" ] || [ -L "$bin/$2" ] || ln -s "$1/bin/$2" "$bin/$2"; }
# held name requirement pinned: the version the constraint holds name to,
# else the pinned one, else 1.0; a conflict fails, as pip's resolver does.
held() {
	r=${3:-1.0}
	if [ -n "$PIP_CONSTRAINT" ]; then
		h=$(cat "$PIP_CONSTRAINT")
		if [ "${h%%==*}" = "$1" ]; then
			[ -n "$3" ] && [ "$3" != "${h#*==}" ] && { echo "ERROR: Cannot install $2 because these package versions have conflicting dependencies." >&2; exit 1; }
			r=${h#*==}
		fi
	fi
	echo "$r"
}
cmd=$1; shift
case $cmd in
install)
	deps=false
	while [ $# -gt 1 ]; do case $1 in --include-deps) deps=true ;; --python) shift ;; esac; shift; done
	target=$1
	[ -e "$ctl/fail" ] && { echo "Error installing $target." >&2; exit 1; }
	pkg=${target%%==*}; pinned=${target#*==}
	[ "$pinned" = "$target" ] && pinned=
	case $target in /*|*://*) pkg=$(cat "$ctl/holds") ;; esac
	version=$(held "$pkg" "$target" "$pinned") || exit 1
	grep -qxF "$target" "$ctl/bad" 2>/dev/null && version=0.0
	v=$venvs/$pkg
	[ -d "$v" ] && { echo "'$pkg' already seems to be installed."; exit 0; }
	site=$v/lib/python3.99/site-packages
	mkdir -p "$v/bin" "$v/.inj" "$v/.injv" "$site" "$bin"
	ln -s ` + python + ` "$v/bin/python"
	printf 'home = /usr/bin\nversion = 3.99.1\n' > "$v/pyvenv.cfg"
	echo "$pkg" > "$v/.pkg"; echo "$target" > "$v/.target"; echo "$version" > "$v/.version"; echo "$deps" > "$v/.deps"
	mkdir "$site/$pkg-$version.dist-info"
	for d in $(cat "$ctl/requires" 2>/dev/null); do mkdir -p "$site/$d-1.0.dist-info"; done
	printf '#!/bin/sh\n' > "$v/bin/$pkg"; link "$v" "$pkg"
	printf '#!/bin/sh\n' > "$v/bin/dep"; [ $deps = true ] && link "$v" dep
	if [ -e "$ctl/extra" ]; then e=$(cat "$ctl/extra"); echo "$e" > "$v/.extra"; printf '#!/bin/sh\n' > "$v/bin/$e"; link "$v" "$e"; fi
	meta "$v"
	echo "  installed package $pkg $version, installed using Python 3.99.1"
	;;
inject)
	while [ "${1#--}" != "$1" ]; do shift; done
	v=$venvs/$1; shift
	[ -d "$v" ] || exit 1
	for p; do
		[ -e "$ctl/noinject" ] && { echo "Error installing $p." >&2; exit 1; }
		n=${p%%==*}; pinned=${p#*==}
		[ "$pinned" = "$p" ] && pinned=
		if [ ! -e "$v/.inj/$n" ] && [ -d "$v/lib/python3.99/site-packages/$n-1.0.dist-info" ]; then
			echo "$n already seems to be injected in '$(basename "$v")'."; continue
		fi
		iv=$(held "$n" "$p" "$pinned") || exit 1
		echo "$p" > "$v/.inj/$n"; echo "$iv" > "$v/.injv/$n"; mkdir -p "$v/lib/python3.99/site-packages/$n-1.0.dist-info"; meta "$v"
	done
	;;
uninstall)
	v=$venvs/$1
	[ -d "$v" ] || { echo "Nothing to uninstall for $1"; exit 1; }
	for a in "$bin"/*; do case $(readlink "$a") in "$v"/bin/*) rm "$a" ;; esac; done
	rm -rf "$v"
	;;
esac
`
	log = fakeTool(t, dir, "pipx", body)
	onPath(t, dir)
	return dir, log
}

func TestPipxPackageWithFakePipx(t *testing.T) {
	me := pipxTestUser(t)
	var logs []string
	c := &resource.Ctx{Context: context.Background(), BackupDir: t.TempDir(), Log: func(msg string) { logs = append(logs, msg) }}
	home := t.TempDir()
	fakeAccounts(t, map[string]string{me: home})
	sc := pipxTestScope(me, home)
	pyDir := t.TempDir()
	py := fakePython(t, pyDir, "python3.99", "3.99", "/usr/bin")
	ctl, log := fakePipx(t, sc, py)
	// A reinstall runs on the Python the environment was made with.
	onPy := "install --python " + py + " "
	venvs := filepath.Join(home, ".local", "share", "pipx", "venvs")
	aside := filepath.Join(home, ".local", "share", "pipx", ".tend-replaced-tool")
	spec := func(s PipxPackageSpec) *PipxPackageSpec {
		t.Helper()
		s.User = me
		if err := s.Normalize(); err != nil {
			t.Fatal(err)
		}
		return &s
	}
	runs := func(want ...string) {
		t.Helper()
		got, _ := os.ReadFile(log)
		os.Remove(log)
		if lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n"); !slices.Equal(lines, want) && (len(want) > 0 || len(got) > 0) {
			t.Fatalf("pipx ran %q, want %q", lines, want)
		}
	}
	ctlFile := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(ctl, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	byHand := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(filepath.Join(ctl, "pipx"), args...).CombinedOutput(); err != nil {
			t.Fatalf("pipx %q: %v: %s", args, err, out)
		}
		os.Remove(log)
	}
	create := func(s *PipxPackageSpec) (pipxData, error) {
		t.Helper()
		o, ok, err := pipxImpl{}.Read(c, s)
		if err != nil {
			t.Fatal(err)
		}
		var existing *pipxObserved
		if ok {
			existing = &o
		}
		return pipxImpl{}.Create(c, s, existing)
	}
	update := func(s *PipxPackageSpec) error {
		t.Helper()
		o, ok, err := pipxImpl{}.Read(c, s)
		if err != nil || !ok {
			t.Fatalf("Read: %v, %v", ok, err)
		}
		return pipxImpl{}.Update(c, s, o, pipxData{})
	}
	converged := func(s *PipxPackageSpec) {
		t.Helper()
		o, ok, err := pipxImpl{}.Read(c, s)
		want, derr := pipxImpl{}.Desired(c, s)
		if err != nil || derr != nil || !ok || o.Version != want.Version || o.Source != want.Source || o.IncludeDeps != want.IncludeDeps ||
			!slices.Equal(o.Inject, want.Inject) || len(o.Problems) != 0 {
			t.Fatalf("not converged: %+v (%v, %v, %v), want %+v", o, ok, err, derr, want)
		}
	}
	gone := func(names ...string) {
		t.Helper()
		for _, n := range names {
			if _, err := os.Lstat(filepath.Join(venvs, n)); err == nil {
				t.Fatalf("%s is left", n)
			}
			if _, err := os.Lstat(filepath.Join(sc.Bin, n)); err == nil {
				t.Fatalf("%s's command is left", n)
			}
		}
	}
	unlinked := func(cmd string) {
		t.Helper()
		if _, err := os.Lstat(filepath.Join(sc.Bin, cmd)); err == nil {
			t.Fatalf("%s's link is left", cmd)
		}
	}
	inode := func() uint64 {
		t.Helper()
		var st syscall.Stat_t
		if err := syscall.Stat(filepath.Join(venvs, "tool", "pyvenv.cfg"), &st); err != nil {
			t.Fatal(err)
		}
		return st.Ino
	}
	recorded := func(d pipxData) string {
		t.Helper()
		b, err := os.ReadFile(d.Original)
		if err != nil {
			t.Fatal(err)
		}
		m, err := parsePipxMetadata(b)
		if err != nil {
			t.Fatal(err)
		}
		return m.MainPackage.PackageOrURL
	}
	original := func(m string) pipxData {
		t.Helper()
		p := filepath.Join(t.TempDir(), "pipx_metadata.json")
		if err := os.WriteFile(p, []byte(m), 0o600); err != nil {
			t.Fatal(err)
		}
		return pipxData{Original: p}
	}

	// Installed, then injected, and checked.
	ctlFile("extra", "tool-old")
	tool := spec(PipxPackageSpec{Name: "tool", Version: "1.0", Inject: []string{"six"}})
	if d, err := create(tool); err != nil || d.Original != "" {
		t.Fatalf("Create = %+v, %v", d, err)
	}
	runs("install tool==1.0", "inject tool six")
	converged(tool)

	// More to inject: injected alone, the environment kept.
	before := inode()
	tool = spec(PipxPackageSpec{Name: "tool", Version: "1.0", Inject: []string{"six", "toml"}})
	if err := update(tool); err != nil {
		t.Fatal(err)
	}
	runs("inject tool toml")
	if inode() != before {
		t.Error("injecting rebuilt the environment")
	}
	converged(tool)

	// Another version: installed in place of the old environment, with what
	// it injects; the link to a command only the old one had is removed.
	os.Remove(filepath.Join(ctl, "extra"))
	tool = spec(PipxPackageSpec{Name: "tool", Version: "2.0", Inject: []string{"six"}})
	if err := update(tool); err != nil {
		t.Fatal(err)
	}
	runs(onPy+"tool==2.0", "inject tool six", "held six==1.0")
	converged(tool)
	unlinked("tool-old")
	if _, err := os.Lstat(aside); err == nil {
		t.Fatal("the old environment is left aside")
	}

	// Without the commands of its dependencies: their links go, though the
	// new environment has those commands too.
	tool = spec(PipxPackageSpec{Name: "tool", Version: "2.0", IncludeDeps: true, Inject: []string{"six"}})
	if err := update(tool); err != nil {
		t.Fatal(err)
	}
	runs(onPy+"--include-deps tool==2.0", "inject tool six", "held six==1.0")
	converged(tool)
	tool = spec(PipxPackageSpec{Name: "tool", Version: "2.0", Inject: []string{"six"}})
	if err := update(tool); err != nil {
		t.Fatal(err)
	}
	runs(onPy+"tool==2.0", "inject tool six", "held six==1.0")
	converged(tool)
	unlinked("dep")

	// A reinstall that fails puts the old environment back as it was,
	// installing nothing again: a version other than the one asked for,
	// pipx failing (an index out of reach). A command only the failed one
	// had is unlinked.
	before = inode()
	ctlFile("bad", "tool==3.0\n")
	ctlFile("extra", "tool-new")
	bad := spec(PipxPackageSpec{Name: "tool", Version: "3.0"})
	if err := update(bad); err == nil || err.Error() != "tool==3.0 installed version 0.0, not 3.0" {
		t.Fatalf("bad version: %v", err)
	}
	runs(onPy + "tool==3.0")
	unlinked("tool-new")
	os.Remove(filepath.Join(ctl, "extra"))
	converged(tool)
	ctlFile("fail", "")
	if err := update(spec(PipxPackageSpec{Name: "tool", Version: "4.0"})); err == nil || !strings.Contains(err.Error(), "Error installing tool==4.0.") {
		t.Fatalf("pipx failing: %v", err)
	}
	runs(onPy + "tool==4.0")
	os.Remove(filepath.Join(ctl, "fail"))
	if inode() != before {
		t.Error("the environment was not put back as it was")
	}
	if _, err := os.Lstat(aside); err == nil {
		t.Fatal("the old environment is left aside")
	}
	converged(tool)

	// Injecting that fails changes nothing else.
	ctlFile("noinject", "")
	if err := update(spec(PipxPackageSpec{Name: "tool", Version: "2.0", Inject: []string{"six", "toml"}})); err == nil {
		t.Fatal("inject did not fail")
	}
	runs("inject tool toml")
	os.Remove(filepath.Join(ctl, "noinject"))
	converged(tool)

	// Removing it uninstalls it.
	if err := (pipxImpl{}).Delete(c, tool, state.Owned, pipxData{}); err != nil {
		t.Fatal(err)
	}
	runs("uninstall tool")
	gone("tool")
	// Again: nothing to do.
	if err := (pipxImpl{}).Delete(c, tool, state.Owned, pipxData{}); err != nil {
		t.Fatal(err)
	}
	runs()

	// A package to inject that it depends on counts as injected: pipx is
	// not asked to inject it (pipx 1.7 and later record nothing then), and
	// the next plan is empty.
	ctlFile("requires", "six\n")
	dep := spec(PipxPackageSpec{Name: "tool", Inject: []string{"six", "toml"}})
	if _, err := create(dep); err != nil {
		t.Fatal(err)
	}
	runs("install tool", "inject tool toml")
	converged(dep)
	if err := (pipxImpl{}).Delete(c, dep, state.Owned, pipxData{}); err != nil {
		t.Fatal(err)
	}
	runs("uninstall tool")
	os.Remove(filepath.Join(ctl, "requires"))

	// A failed create leaves nothing: a version other than the pinned
	// one, a source holding another package, a command another file
	// holds, pipx's own failure.
	if _, err := create(bad); err == nil || err.Error() != "tool==3.0 installed version 0.0, not 3.0" {
		t.Fatalf("bad version: %v", err)
	}
	runs("install tool==3.0", "uninstall tool")
	gone("tool")
	ctlFile("holds", "other\n")
	if _, err := create(spec(PipxPackageSpec{Name: "tool", Source: "/srv/other.whl", Inject: []string{"six"}})); err == nil || err.Error() != "source /srv/other.whl holds package other, not tool" {
		t.Fatalf("another package: %v", err)
	}
	runs("install /srv/other.whl", "uninstall other")
	gone("tool", "other")
	os.MkdirAll(sc.Bin, 0o755)
	os.WriteFile(filepath.Join(sc.Bin, "tool"), []byte("mine"), 0o755)
	if _, err := create(spec(PipxPackageSpec{Name: "tool"})); err == nil || err.Error() != sc.Bin+"/tool is not tool's command: remove what is there, or the application that provides it" {
		t.Fatalf("a foreign command: %v", err)
	}
	runs("install tool", "uninstall tool")
	if b, _ := os.ReadFile(filepath.Join(sc.Bin, "tool")); string(b) != "mine" {
		t.Fatal("the file at the command was changed")
	}
	os.Remove(filepath.Join(sc.Bin, "tool"))
	ctlFile("fail", "")
	if _, err := create(spec(PipxPackageSpec{Name: "tool"})); err == nil || !strings.Contains(err.Error(), "Error installing tool.") {
		t.Fatalf("pipx failing: %v", err)
	}
	runs("install tool")
	os.Remove(filepath.Join(ctl, "fail"))
	// A Python that is not installed: nothing runs.
	if _, err := create(spec(PipxPackageSpec{Name: "tool", Python: "python3.98"})); err == nil ||
		err.Error() != "python3.98 is not installed: install it first, with an apt_package or dnf_package in depends_on" {
		t.Fatalf("missing python: %v", err)
	}
	runs()

	// Adopted as pipx recorded it, with nothing to change: nothing runs,
	// and removal keeps it, and its copy of pipx's record goes.
	orig := spec(PipxPackageSpec{Name: "tool", Version: "1.0", Inject: []string{"six"}})
	if _, err := create(orig); err != nil {
		t.Fatal(err)
	}
	runs("install tool==1.0", "inject tool six")
	d, err := create(orig)
	if err != nil || !strings.HasPrefix(d.Original, c.BackupDir+"/") || recorded(d) != "tool==1.0" {
		t.Fatalf("adopt = %+v, %v", d, err)
	}
	runs()
	if err := (pipxImpl{}).Delete(c, orig, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	runs()
	if _, err := os.Stat(d.Original); err == nil {
		t.Fatal("the copy of pipx's record is left")
	}

	// An adoption that fails puts it back as it was, and keeps no copy of
	// pipx's record.
	changed := spec(PipxPackageSpec{Name: "tool", Version: "2.0"})
	ctlFile("fail", "")
	if _, err := create(changed); err == nil {
		t.Fatal("adopted with a failing install")
	}
	os.Remove(filepath.Join(ctl, "fail"))
	runs(onPy + "tool==2.0")
	converged(orig)
	if left, _ := os.ReadDir(c.BackupDir); len(left) > 0 {
		t.Fatalf("backups left: %v", left)
	}

	// Adopted and changed: removal puts back what the last spec managed.
	if d, err = create(changed); err != nil || recorded(d) != "tool==1.0" {
		t.Fatalf("adopt = %+v, %v", d, err)
	}
	runs(onPy + "tool==2.0")
	converged(changed)
	if err := (pipxImpl{}).Delete(c, changed, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	runs(onPy+"tool==1.0", "inject tool six", "held six==1.0")
	converged(orig)

	// A restore that cannot install the original leaves what tend
	// installed, and keeps the record: the next removal restores it.
	if d, err = create(changed); err != nil {
		t.Fatal(err)
	}
	runs(onPy + "tool==2.0")
	ctlFile("fail", "")
	if err := (pipxImpl{}).Delete(c, changed, state.Adopted, d); err == nil || !strings.HasPrefix(err.Error(), "cannot restore tool: ") ||
		!strings.Contains(err.Error(), "Error installing tool==1.0.") || !strings.HasSuffix(err.Error(), `; set lifecycle { on_remove = "forget" } to remove the resource without restoring it`) {
		t.Fatalf("failed restore: %v", err)
	}
	runs(onPy + "tool==1.0")
	converged(changed)
	os.Remove(filepath.Join(ctl, "fail"))
	if err := (pipxImpl{}).Delete(c, changed, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	runs(onPy+"tool==1.0", "inject tool six", "held six==1.0")
	converged(orig)
	if _, err := os.Stat(d.Original); err == nil {
		t.Fatal("the copy of pipx's record is left")
	}
	// Restored already: nothing to do.
	if err := (pipxImpl{}).Delete(c, changed, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	runs()

	// Pinned by hand, then upgraded by hand (pipx records the bare name),
	// under an unpinned spec that injected six: removal drops six and keeps
	// the upgrade, installing what pipx records now, held to the version
	// installed; the original requirement would conflict with it. With
	// what it injects as it was, nothing runs.
	byHand("uninstall", "tool")
	byHand("install", "tool")
	byHand("inject", "tool", "six")
	unpinned := spec(PipxPackageSpec{Name: "tool", Inject: []string{"six"}})
	const record = `{"main_package": {"package": "tool", "package_or_url": "tool==0.5", "package_version": "0.5", "apps": ["tool"]}, "injected_packages": {%s}}`
	if err := (pipxImpl{}).Delete(c, unpinned, state.Adopted, original(fmt.Sprintf(record, `"six": {"package_or_url": "six==0.9"}`))); err != nil {
		t.Fatal(err)
	}
	runs()
	if err := (pipxImpl{}).Delete(c, unpinned, state.Adopted, original(fmt.Sprintf(record, ``))); err != nil {
		t.Fatal(err)
	}
	runs(onPy+"tool", "held tool==1.0")
	if o, _, _ := (pipxImpl{}).Read(c, spec(PipxPackageSpec{Name: "tool", Version: "1.0"})); o.Version != "1.0" || len(o.Inject) != 0 {
		t.Fatalf("restored: %+v", o)
	}

	// A reinstall keeps what the spec leaves to pipx as pipx recorded it:
	// the version pinned by hand, a package injected at a version, the
	// Python. Removal then puts back only what tend changed.
	byHand("uninstall", "tool")
	byHand("install", "tool==0.5")
	byHand("inject", "tool", "six==0.9")
	keeps := spec(PipxPackageSpec{Name: "tool", IncludeDeps: true, Inject: []string{"six"}})
	if d, err = create(keeps); err != nil {
		t.Fatal(err)
	}
	runs(onPy+"--include-deps tool==0.5", "inject tool six==0.9")
	converged(keeps)
	if err := (pipxImpl{}).Delete(c, keeps, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	runs(onPy+"tool==0.5", "inject tool six==0.9")
	if o, _, _ := (pipxImpl{}).Read(c, spec(PipxPackageSpec{Name: "tool", Version: "0.5", Inject: []string{"six"}})); o.Version != "0.5" || o.IncludeDeps || !slices.Equal(o.Inject, []string{"six"}) {
		t.Fatalf("restored: %+v", o)
	}
	unpinned = spec(PipxPackageSpec{Name: "tool"})
	// Nothing recorded at adoption: nothing to restore.
	if err := (pipxImpl{}).Delete(c, unpinned, state.Adopted, pipxData{}); err != nil {
		t.Fatal(err)
	}
	runs()
	if err := (pipxImpl{}).Delete(c, unpinned, state.Owned, pipxData{}); err != nil {
		t.Fatal(err)
	}
	runs("uninstall tool")

	// Credentials pipx recorded in a source stay out of plans, undo data
	// and logs: the restore that needs them reads them from the backup.
	const secret = "https://tok:s3cret@h/tool-1.0.whl"
	ctlFile("holds", "tool\n")
	byHand("install", secret)
	clean := spec(PipxPackageSpec{Name: "tool", Source: "https://h/tool-1.0.whl"})
	if o, _, _ := (pipxImpl{}).Read(c, clean); o.Source != "https://tok:****@h/tool-1.0.whl" {
		t.Fatalf("observed: %+v", o)
	}
	logs = nil
	if d, err = create(clean); err != nil {
		t.Fatal(err)
	}
	runs(onPy + "https://h/tool-1.0.whl")
	if js, _ := json.Marshal(d); strings.Contains(string(js), "s3cret") || recorded(d) != secret {
		t.Fatalf("undo data %s, backup %q", js, recorded(d))
	}
	if err := (pipxImpl{}).Delete(c, clean, state.Adopted, d); err != nil {
		t.Fatal(err)
	}
	runs(onPy + secret)
	if !slices.Contains(logs, "pipx "+onPy+"https://tok:****@h/tool-1.0.whl") || slices.ContainsFunc(logs, func(l string) bool { return strings.Contains(l, "s3cret") }) {
		t.Fatalf("logs: %q", logs)
	}
	byHand("uninstall", "tool")

	// Without pipx: creating fails, removing what tend made too, removing
	// what is gone does not.
	byHand("install", "tool")
	t.Setenv("PATH", strings.Join(slices.DeleteFunc(filepath.SplitList(os.Getenv("PATH")), func(p string) bool { return p == ctl }), string(os.PathListSeparator)))
	if _, err := create(spec(PipxPackageSpec{Name: "other"})); err == nil || err.Error() != "pipx is not installed: install it first, with an apt_package or dnf_package in depends_on" {
		t.Fatalf("no pipx: %v", err)
	}
	if err := (pipxImpl{}).Delete(c, unpinned, state.Owned, pipxData{}); err == nil ||
		err.Error() != `pipx is needed to remove pipx_package "tool (user `+me+`)": remove it before pipx (depends_on), or set lifecycle { on_remove = "forget" }` {
		t.Fatalf("removal without pipx: %v", err)
	}
	if err := (pipxImpl{}).Delete(c, spec(PipxPackageSpec{Name: "other"}), state.Owned, pipxData{}); err != nil {
		t.Fatal(err)
	}
}
