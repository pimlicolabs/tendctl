package resources

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// fakeAccounts puts a getent on PATH that knows the passwd entries given,
// name → home, exits 2 (no such entry) for any other name, and puts nobody in
// a group besides their own.
func fakeAccounts(t *testing.T, homes map[string]string) {
	t.Helper()
	dir := t.TempDir()
	body := "[ \"$1\" = initgroups ] && echo \"$2\" && exit\n[ \"$1\" = passwd ] || exit 1\ncase \"$2\" in\n"
	uid := 2000
	me, err := user.Current()
	must(t, err)
	for name, home := range homes {
		id, gid := uid, uid+1
		if name == me.Username { // tend runs its commands as itself
			id, gid = os.Getuid(), os.Getgid()
		}
		body += name + ") echo '" + name + ":x:" + strconv.Itoa(id) + ":" + strconv.Itoa(gid) + "::" + home + ":/bin/sh' ;;\n"
		uid += 10
	}
	body += "*) exit 2 ;;\nesac\n"
	fakeTool(t, dir, "getent", body)
	onPath(t, dir)
}

func TestToolScope(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	home := t.TempDir()
	file := filepath.Join(home, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	fakeAccounts(t, map[string]string{
		"dev":      home,
		"unclean":  home + "/",
		"linked":   link,
		"nohome":   filepath.Join(home, "missing"),
		"filehome": file,
		"under":    filepath.Join(file, "x"),
		"relative": "home/rel",
		"empty":    "",
	})

	// Every user: root in /usr/local, without a lookup.
	sc, ok, err := toolScope(c, "")
	want := scope{Owner: account{Name: "root", Home: rootHome(runtime.GOOS)}, Prefix: "/usr/local", Bin: "/usr/local/bin"}
	if err != nil || !ok || sc != want {
		t.Errorf("toolScope(\"\") = %+v, %v, %v", sc, ok, err)
	}
	if sc, err := needScope(c, ""); err != nil || sc != want {
		t.Errorf("needScope(\"\") = %+v, %v", sc, err)
	}

	for name, prefix := range map[string]string{"dev": home + "/.local", "unclean": home + "/.local", "linked": link + "/.local"} {
		sc, ok, err := toolScope(c, name)
		if err != nil || !ok || sc.User != name || sc.Owner.Name != name || sc.Owner.UID == 0 || sc.Prefix != prefix || sc.Bin != prefix+"/bin" {
			t.Errorf("toolScope(%s) = %+v, %v, %v", name, sc, ok, err)
		}
		if got, err := needScope(c, name); err != nil || got != sc {
			t.Errorf("needScope(%s) = %+v, %v; want %+v", name, got, err, sc)
		}
	}

	// A missing user, or a home that is not a directory: not ok, and
	// needScope's messages.
	for name, msg := range map[string]string{
		"nobody-here": "user nobody-here does not exist",
		"nohome":      "home directory " + filepath.Join(home, "missing") + " of nohome does not exist: create it first, with a directory resource in depends_on",
		"filehome":    "home directory " + file + " of filehome does not exist: create it first, with a directory resource in depends_on",
		"under":       "home directory " + filepath.Join(file, "x") + " of under does not exist: create it first, with a directory resource in depends_on",
		"relative":    "home directory home/rel of relative does not exist: create it first, with a directory resource in depends_on",
		"empty":       "home directory  of empty does not exist: create it first, with a directory resource in depends_on",
	} {
		if sc, ok, err := toolScope(c, name); err != nil || ok {
			t.Errorf("toolScope(%s) = %+v, %v, %v; want not ok", name, sc, ok, err)
		}
		if _, err := needScope(c, name); err == nil || err.Error() != msg {
			t.Errorf("needScope(%s) = %v, want %s", name, err, msg)
		}
	}

	// getent failing otherwise is an error.
	dir := t.TempDir()
	fakeTool(t, dir, "getent", "echo broken >&2; exit 1\n")
	onPath(t, dir)
	if _, ok, err := toolScope(c, "dev"); err == nil || ok {
		t.Errorf("getent failing: %v, %v", ok, err)
	}
	if _, err := needScope(c, "dev"); err == nil {
		t.Error("needScope with getent failing: no error")
	}
}

func TestScopeCommand(t *testing.T) {
	every := scope{Owner: account{Name: "root", Home: "/root"}, Prefix: "/usr/local", Bin: "/usr/local/bin"}
	got := every.command("npm", []string{"install", "--global"}, "A=1", "B=2")
	if got.Name != "npm" || !slices.Equal(got.Args, []string{"install", "--global"}) || !slices.Equal(got.Env, []string{"A=1", "B=2"}) ||
		got.User != "root" || got.Dir != "" || got.Stdin != "" {
		t.Errorf("every user's command = %+v", got)
	}
	dev := scope{User: "dev", Owner: account{Name: "dev", Home: "/home/dev", UID: 1000, GID: 1000}, Prefix: "/home/dev/.local", Bin: "/home/dev/.local/bin"}
	got = dev.command("cargo", []string{"install"})
	if got.Name != "cargo" || got.User != "dev" || got.Env != nil || got.Dir != "" {
		t.Errorf("a user's command = %+v", got)
	}
}

func TestLookTool(t *testing.T) {
	var sc scope
	first, path := t.TempDir(), t.TempDir()
	exe := func(dir, name string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cargo := exe(first, "cargo", 0o755)
	plain := exe(first, "plain", 0o644)
	if err := os.Mkdir(filepath.Join(first, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	pathCargo := exe(path, "cargo", 0o755)
	t.Setenv("PATH", path)

	for _, tc := range []struct {
		name  string
		first []string
		want  string
	}{
		{"cargo", []string{cargo}, cargo},
		{"cargo", []string{filepath.Join(first, "missing"), plain, filepath.Join(first, "dir"), "cargo", "rel/cargo", cargo}, cargo},
		{"cargo", []string{filepath.Join(first, "missing"), plain}, pathCargo},
		{"cargo", nil, pathCargo},
		{"pnpm", []string{plain}, ""},
		{"pnpm", nil, ""},
	} {
		got, ok := sc.lookTool(tc.name, tc.first...)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("lookTool(%s, %q) = %q, %v; want %q", tc.name, tc.first, got, ok, tc.want)
		}
	}

	// A relative directory on PATH gives no tool.
	t.Chdir(path)
	t.Setenv("PATH", ".")
	if got, ok := sc.lookTool("cargo"); ok {
		t.Errorf("lookTool through a relative PATH = %q", got)
	}
}

func TestScopeReadFile(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	sc := scope{User: me.Username, Owner: account{Name: me.Username, Home: t.TempDir()}}
	c := &resource.Ctx{Context: context.Background()}
	dir, other := t.TempDir(), t.TempDir()
	read := func(path string) (string, bool, error) {
		content, exists, err := sc.readFile(c, path)
		return string(content), exists, err
	}

	mustWrite(t, filepath.Join(dir, "package.json"), `{"name":"semver"}`, 0o644)
	if got, ok, err := read(filepath.Join(dir, "package.json")); got != `{"name":"semver"}` || !ok || err != nil {
		t.Errorf("a file: %q, %v, %v", got, ok, err)
	}
	// A link anywhere the user can read is followed: a home or pnpm's
	// directory on another volume.
	mustWrite(t, filepath.Join(other, "elsewhere.json"), "{}", 0o644)
	mustLink(t, filepath.Join(other, "elsewhere.json"), filepath.Join(dir, "linked", "package.json"))
	if got, ok, err := read(filepath.Join(dir, "linked", "package.json")); got != "{}" || !ok || err != nil {
		t.Errorf("through an absolute link: %q, %v, %v", got, ok, err)
	}
	mustWrite(t, filepath.Join(dir, "empty"), "", 0o644)
	if got, ok, err := read(filepath.Join(dir, "empty")); got != "" || !ok || err != nil {
		t.Errorf("an empty file: %q, %v, %v", got, ok, err)
	}
	mustLink(t, filepath.Join(other, "missing"), filepath.Join(dir, "dangling"))
	for _, p := range []string{filepath.Join(dir, "missing"), filepath.Join(dir, "missing", "package.json"), filepath.Join(dir, "dangling")} {
		if got, ok, err := read(p); got != "" || ok || err != nil {
			t.Errorf("%s: %q, %v, %v", p, got, ok, err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{dir, filepath.Join(dir, "fifo")} {
		if _, ok, err := read(p); ok || err == nil || err.Error() != p+" is not a regular file" {
			t.Errorf("%s: %v, %v", p, ok, err)
		}
	}
	mustWrite(t, filepath.Join(dir, "full"), strings.Repeat("a", 16<<20), 0o644)
	if got, ok, err := read(filepath.Join(dir, "full")); len(got) != 16<<20 || !ok || err != nil {
		t.Errorf("16 MiB: %d bytes, %v, %v", len(got), ok, err)
	}
	mustWrite(t, filepath.Join(dir, "big"), strings.Repeat("a", 16<<20+1), 0o644)
	if _, ok, err := read(filepath.Join(dir, "big")); ok || err == nil || !strings.Contains(err.Error(), "larger than 16 MiB") {
		t.Errorf("over 16 MiB: %v, %v", ok, err)
	}

	// What the user cannot read, root could: as root, these are read.
	if os.Geteuid() == 0 {
		return
	}
	mustWrite(t, filepath.Join(other, "closed", "secret"), "root-only", 0o600)
	mustWrite(t, filepath.Join(other, "secret"), "root-only", 0o000)
	if err := os.Chmod(filepath.Join(other, "closed"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(other, "closed"), 0o755) })
	if got, ok, err := read(filepath.Join(other, "closed", "secret")); got != "" || ok || err != nil {
		t.Errorf("behind a directory the user cannot search: %q, %v, %v", got, ok, err)
	}
	if got, ok, err := read(filepath.Join(other, "secret")); got != "" || ok || err == nil ||
		!strings.HasPrefix(err.Error(), "cannot read "+filepath.Join(other, "secret")+" as "+me.Username+": ") || strings.Contains(err.Error(), "root-only") {
		t.Errorf("a file the user cannot read: %q, %v, %v", got, ok, err)
	}
}
