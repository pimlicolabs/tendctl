package resources

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

func TestHostnameNormalize(t *testing.T) {
	label63 := strings.Repeat("a", 63)
	for _, name := range []string{
		"web1",
		"Web-1",
		"a",
		"1abc",
		"web1.example.com",
		"crocodile.ansible.test.doesthiswork.net.example.com",
		label63,
		label63[:62] + ".a", // 64 in all
		"localhost1",
		"mylocalhost",
		"localhost.example.com",
	} {
		s := HostnameSpec{Name: name}
		if err := s.Normalize(); err != nil || s.Name != name {
			t.Errorf("%q: %v, name %q", name, err, s.Name)
		}
	}

	notHostname := `must be a hostname: labels of letters, digits and "-" (not first or last), separated by dots, at most 63 characters a label and 64 in all`
	for _, tc := range []struct{ name, want string }{
		{"", `name "" ` + notHostname},
		{"-web", `name "-web" ` + notHostname},
		{"web-", notHostname},
		{".web", notHostname},
		{"web.", notHostname},
		{"a..b", notHostname},
		{"foo_bar", notHostname},
		{"my host; whoami", notHostname},
		{"héllo", notHostname},
		{"a\nb", notHostname},
		{label63 + "a", notHostname},  // a 64-character label
		{label63 + ".a", notHostname}, // 65 in all
		{"1234", `name "1234" reads as an address`},
		{"10.0.0.1", `name "10.0.0.1" reads as an address`},
		{"localhost", `name "localhost" is a name for localhost`},
		{"LOCALHOST", `name "LOCALHOST" is a name for localhost`},
		{"localhost.localdomain", "is a name for localhost"},
		{"db.localhost", "is a name for localhost"},
		{"db.Localhost.localdomain", "is a name for localhost"},
	} {
		s := HostnameSpec{Name: tc.name}
		if err := s.Normalize(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: error %v, want %q", tc.name, err, tc.want)
		}
	}
}

// The line systemd's read_line and strstrip give, by version: from the
// sources of 239, 240 and 257.
func TestEtcHostnameLine(t *testing.T) {
	for _, tc := range []struct{ content, v239, v240 string }{
		{"web1\n", "web1", "web1"},
		{"web1", "web1", "web1"},
		{"", "", ""},
		{"\n\n", "", ""},
		{"#only\n", "", ""},
		{"# c\n\n  web5  \nother\n", "web5", "web5"},
		{"\tweb6\r\n", "web6", "web6"},
		{"web1.\n", "web1.", "web1."},
		{"  # indented comment\nweb7\n", "web7", "web7"},
		// A line ends at "\n" and "\0", and from 240 on at "\r" too.
		{"# set by hand\rweb1\n", "", "web1"},
		{"web1\rjunk\n", "web1\rjunk", "web1"},
		{"web1\x00junk\n", "web1", "web1"},
		{"# set by hand\x00web1\n", "web1", "web1"},
		{"\x00#c\x00\x00 web2", "web2", "web2"},
		{"\r\n\r\x00\n\rweb3\r\n", "web3", "web3"},
	} {
		for _, c := range []struct {
			v    int
			want string
		}{{239, tc.v239}, {240, tc.v240}, {257, tc.v240}} {
			if got := etcHostnameLine(tc.content, c.v); got != c.want {
				t.Errorf("%q on %d: %q, want %q", tc.content, c.v, got, c.want)
			}
		}
	}
}

// What systemd's read_etc_hostname makes of a line, by version: from the
// sources of 239, 249, 257, 258, 259 and 262.
func TestCleanHostname(t *testing.T) {
	long := "web_1." + strings.Repeat("x", 70)
	for _, tc := range []struct {
		line                   string
		v239, v249, v258, v262 string
	}{
		{"web1", "web1", "web1", "web1", "web1"},
		{"WEB1", "WEB1", "WEB1", "WEB1", "WEB1"},
		{"web1.", "web1", "web1", "web1", "web1"},
		// A form every version cleans up: the name the host boots with.
		{"web1..", "web1", "web1", "web1", "web1"},
		{".web1", "web1", "web1", "web1", "web1"},
		{"a..b", "a.b", "a.b", "a.b", "a.b"},
		{"My Host!", "MyHost", "MyHost", "MyHost", "MyHost"},
		{"héllo", "hllo", "hllo", "hllo", "hllo"},
		// 239 keeps "_" and every "-"; 240 and later drop them where a
		// label cannot have them.
		{"web_1", "web_1", "web1", "web1", "web1"},
		{"-web1", "-web1", "web1", "web1", "web1"},
		{"web1-", "web1-", "web1", "web1", "web1"},
		{"web-.example", "web-.example", "web-example", "web-example", "web-example"},
		{"web.-example", "web.-example", "web.example", "web.example", "web.example"},
		// One trailing "-" goes before 262, and a name still ending in "-"
		// is no name.
		{"web1--", "web1--", "", "", "web1"},
		// Templates: "?" from 258, "$" from 262.
		{"web-??", "web-", "web", "web-??", "web-??"},
		{"web$1", "web1", "web1", "web1", "web$1"},
		// Nothing left: no name.
		{"...", "", "", "", ""},
		{"___", "___", "", "", ""},
		// 239 cuts the line to 64 characters first, 240 and later stop at
		// 64 characters of name.
		{long, long[:64], "web1." + strings.Repeat("x", 59), "web1." + strings.Repeat("x", 59), "web1." + strings.Repeat("x", 59)},
	} {
		for _, c := range []struct {
			v    int
			want string
		}{{239, tc.v239}, {249, tc.v249}, {257, tc.v249}, {258, tc.v258}, {259, tc.v258}, {262, tc.v262}} {
			if got := cleanHostname(tc.line, c.v); got != c.want {
				t.Errorf("%q on %d: %q, want %q", tc.line, c.v, got, c.want)
			}
		}
	}
}

func TestHostnameIdentity(t *testing.T) {
	spec, err := Hostname.Decode([]byte(`{"name":"web1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if id := Hostname.ID(spec); id != "hostname" {
		t.Errorf("ID %q", id)
	}
	if paths, err := Hostname.ManagedPaths(nil, spec); err != nil || !reflect.DeepEqual(paths, []string{"/etc/hostname"}) {
		t.Errorf("ManagedPaths %q, %v", paths, err)
	}
	if Hostname.Triggerable() {
		t.Error("triggerable")
	}
}

// hostnameAt points the hostname files at a temporary directory, with the
// running name kernel and /etc/hostname holding etc ("-": missing). It
// returns the directory, where fake tools go.
func hostnameAt(t *testing.T, kernel, etc string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	oldEtc, oldKernel := etcHostname, kernelHostname
	etcHostname, kernelHostname = filepath.Join(dir, "etc-hostname"), filepath.Join(dir, "kernel-hostname")
	t.Cleanup(func() { etcHostname, kernelHostname = oldEtc, oldKernel })
	writeTestFile(t, kernelHostname, kernel+"\n")
	if etc != "-" {
		writeTestFile(t, etcHostname, etc)
	}
	return dir
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// systemctlOf is a fake systemctl of systemd version v: --version prints
// it, other commands succeed.
func systemctlOf(v int) string {
	return fmt.Sprintf("[ \"$1\" = --version ] && echo 'systemd %d (%d.1-1)'\nexit 0\n", v, v)
}

func TestReadHostname(t *testing.T) {
	for _, tc := range []struct {
		name, kernel, etc string
		v                 int
		want              hostnameObserved
	}{
		{"both", "web1", "web1\n", 257, hostnameObserved{Name: "web1", Static: "web1"}},
		{"no /etc/hostname", "localhost", "-", 257, hostnameObserved{Name: "localhost"}},
		{"an empty /etc/hostname", "localhost", "", 257, hostnameObserved{Name: "localhost"}},
		{"comments", "web1", "# set by hand\nweb2.\n", 257, hostnameObserved{Name: "web1", Static: "web2"}},
		{"a form systemd cleans up", "web0", "web1..\n", 257, hostnameObserved{Name: "web0", Static: "web1"}},
		{"web_1 on 239", "web0", "web_1\n", 239, hostnameObserved{Name: "web0", Static: "web_1"}},
		{"web_1 on 257", "web0", "web_1\n", 257, hostnameObserved{Name: "web0", Static: "web1"}},
		{"no valid name", "web0", "web1--\n", 257, hostnameObserved{Name: "web0"}},
		// systemd ends a line at "\n" and "\0", and from 240 on at "\r".
		{"a comment ending in \\r on 257", "web0", "# set by hand\rweb1\n", 257, hostnameObserved{Name: "web0", Static: "web1"}},
		{"a comment ending in \\r on 239", "web0", "# set by hand\rweb1\n", 239, hostnameObserved{Name: "web0"}},
		{"\\r in the name on 257", "web0", "web1\rjunk\n", 257, hostnameObserved{Name: "web0", Static: "web1"}},
		{"\\r in the name on 239", "web0", "web1\rjunk\n", 239, hostnameObserved{Name: "web0", Static: "web1junk"}},
		{"\\0 ends the name", "web0", "web1\x00junk\n", 239, hostnameObserved{Name: "web0", Static: "web1"}},
		{"\\0 ends a comment", "web0", "# set by hand\x00web1\n", 239, hostnameObserved{Name: "web0", Static: "web1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := hostnameAt(t, tc.kernel, tc.etc)
			onPath(t, dir)
			fakeTool(t, dir, "systemctl", systemctlOf(tc.v))
			o, exists, err := Hostname.Read(hostnameCtx(), &HostnameSpec{Name: "web1"})
			want := map[string]any{"name": tc.want.Name, "static": tc.want.Static}
			if err != nil || !exists || !reflect.DeepEqual(o, want) {
				t.Errorf("%v, %v, %v; want %v", o, exists, err, want)
			}
		})
	}
	t.Run("without systemctl: as the newest systemd reads it", func(t *testing.T) {
		dir := hostnameAt(t, "web0", "web$1--\n")
		t.Setenv("PATH", dir)
		o, _, err := Hostname.Read(hostnameCtx(), &HostnameSpec{Name: "web1"})
		if want := map[string]any{"name": "web0", "static": "web$1"}; err != nil || !reflect.DeepEqual(o, want) {
			t.Errorf("%v, %v; want %v", o, err, want)
		}
	})
	t.Run("an unreadable /etc/hostname fails", func(t *testing.T) {
		dir := hostnameAt(t, "web1", "-")
		etcHostname = dir
		if _, _, err := Hostname.Read(hostnameCtx(), &HostnameSpec{Name: "web1"}); err == nil {
			t.Error("no error")
		}
	})
	t.Run("a systemctl without a version fails", func(t *testing.T) {
		dir := hostnameAt(t, "web1", "web1\n")
		onPath(t, dir)
		fakeTool(t, dir, "systemctl", "echo 'not systemd'\n")
		_, _, err := Hostname.Read(hostnameCtx(), &HostnameSpec{Name: "web1"})
		if err == nil || err.Error() != `systemctl --version printed no version: "not systemd"` {
			t.Errorf("err = %v", err)
		}
	})
}

func hostnameCtx() *resource.Ctx { return &resource.Ctx{Context: context.Background()} }

// fakeHostnamed puts fake systemctl (systemd 257) and hostnamectl first on
// PATH, in dir, on a host booted with systemd. hostnamectl runs body. It
// returns the files their arguments are logged to.
func fakeHostnamed(t *testing.T, dir, body string) (systemctlArgs, hostnamectlArgs string) {
	t.Helper()
	return fakeHostnamedOf(t, dir, 257, body)
}

// fakeHostnamedOf is fakeHostnamed with a systemctl of systemd version v.
func fakeHostnamedOf(t *testing.T, dir string, v int, body string) (systemctlArgs, hostnamectlArgs string) {
	t.Helper()
	onPath(t, dir)
	bootedAt(t, dir)
	return fakeTool(t, dir, "systemctl", systemctlOf(v)), fakeTool(t, dir, "hostnamectl", body)
}

// hostnamed is hostnamedOf(257).
func hostnamed() string { return hostnamedOf(257) }

// hostnamedOf is a hostnamectl that does what hostnamed of systemd version
// v does: --static sets /etc/hostname (removes it when empty) and the
// running name. --transient sets the running name: the static one when
// there is one, except that before 248 a static name for localhost gives
// way. From 240 on it refuses a name with "_", though it would not use it.
// From 258 on the running name has each "?" of a template filled in, with
// "a" here.
func hostnamedOf(v int) string {
	return `for name; do :; done
fill() { if [ ` + fmt.Sprint(v) + ` -ge 258 ]; then tr '?' a; else cat; fi; }
case "$2" in
--static)
	if [ -n "$name" ]; then
		printf '%s\n' "$name" > ` + etcHostname + `
		printf '%s\n' "$name" | fill > ` + kernelHostname + `
	else
		rm -f ` + etcHostname + `
	fi ;;
--transient)
	case "$name" in *_*)
		if [ ` + fmt.Sprint(v) + ` -ge 240 ]; then
			echo "Could not set transient hostname: Invalid hostname '$name'" >&2
			exit 1
		fi ;;
	esac
	running=$(head -n 1 ` + etcHostname + ` 2>/dev/null)
	case "$running" in
	"") running=$name ;;
	localhost | localhost.localdomain | *.localhost | *.localhost.localdomain)
		[ ` + fmt.Sprint(v) + ` -lt 248 ] && running=$name ;;
	esac
	printf '%s\n' "$running" | fill > ` + kernelHostname + ` ;;
esac
`
}

// ran lists the commands a fake ran, but for systemctl --version, which
// only reads.
func ran(t *testing.T, argsLog string) []string {
	t.Helper()
	if _, err := os.Stat(argsLog); os.IsNotExist(err) {
		return nil
	}
	var cmds []string
	for _, line := range readLines(t, argsLog) {
		if line != "--version" {
			cmds = append(cmds, line)
		}
	}
	return cmds
}

func TestHostnameCreate(t *testing.T) {
	c := hostnameCtx()

	t.Run("the names it has: adopted, nothing runs", func(t *testing.T) {
		dir := hostnameAt(t, "web1", "web1\n")
		sc, hc := fakeHostnamed(t, dir, "exit 1\n")
		d, own, err := Hostname.Create(c, &HostnameSpec{Name: "web1"})
		if err != nil || own != state.Adopted || string(d) != `{"name":"web1","static":"web1"}` {
			t.Fatalf("%s, %s, %v", d, own, err)
		}
		if ran(t, sc) != nil || ran(t, hc) != nil {
			t.Fatalf("ran systemctl %q, hostnamectl %q", ran(t, sc), ran(t, hc))
		}
	})

	// hostnamed is not restarted: restarts before every change hit its
	// start limit when names change in a row.
	t.Run("other names: adopted, both set, hostnamed not restarted", func(t *testing.T) {
		dir := hostnameAt(t, "localhost", "-")
		sc, hc := fakeHostnamed(t, dir, hostnamed())
		d, own, err := Hostname.Create(c, &HostnameSpec{Name: "web1"})
		if err != nil || own != state.Adopted || string(d) != `{"name":"localhost"}` {
			t.Fatalf("%s, %s, %v", d, own, err)
		}
		if got := ran(t, sc); got != nil {
			t.Errorf("systemctl %q", got)
		}
		if got := ran(t, hc); !reflect.DeepEqual(got, []string{"set-hostname --static --transient -- web1"}) {
			t.Errorf("hostnamectl %q", got)
		}
		if o, _ := readHostname(c); o != (hostnameObserved{Name: "web1", Static: "web1"}) {
			t.Errorf("names %+v", o)
		}
	})

	// /etc/hostname holds the name in a form systemd cleans up: hostnamed
	// reads it as the name and keeps the file, and sets the running name
	// from it. That converges, and D holds the name systemd read, which
	// hostnamectl takes back at removal.
	t.Run("a file systemd reads as the name", func(t *testing.T) {
		dir := hostnameAt(t, "web0", "web1..\n")
		_, hc := fakeHostnamed(t, dir, "printf 'web1\\n' > "+kernelHostname+"\n")
		d, _, err := Hostname.Create(c, &HostnameSpec{Name: "web1"})
		if err != nil || string(d) != `{"name":"web0","static":"web1"}` {
			t.Fatalf("%s, %v", d, err)
		}
		if got := ran(t, hc); len(got) != 1 {
			t.Errorf("hostnamectl %q", got)
		}
	})

	t.Run("adopting a file systemd cleans up records the name it read", func(t *testing.T) {
		dir := hostnameAt(t, "web0", ".web0..\n")
		fakeHostnamed(t, dir, hostnamed())
		d, _, err := Hostname.Create(c, &HostnameSpec{Name: "web1"})
		if err != nil || string(d) != `{"name":"web0","static":"web0"}` {
			t.Fatalf("%s, %v", d, err)
		}
	})

	// systemd 239's hostnamed ignores a request for the names it
	// remembers, though the files changed since.
	t.Run("a hostnamed that ignores the request is restarted, then asked again", func(t *testing.T) {
		dir := hostnameAt(t, "web0", "web1\n")
		sc, hc := fakeHostnamed(t, dir, `[ "$n" -eq 1 ] && exit 0
`+hostnamed())
		if _, _, err := Hostname.Create(c, &HostnameSpec{Name: "web1"}); err != nil {
			t.Fatal(err)
		}
		if got := ran(t, sc); !reflect.DeepEqual(got, []string{"try-restart systemd-hostnamed.service"}) {
			t.Errorf("systemctl %q", got)
		}
		if got := ran(t, hc); len(got) != 2 {
			t.Errorf("hostnamectl %q", got)
		}
	})

	// A failed create leaves nothing: hostnamed set the running name, never
	// the file, so the running name is put back.
	t.Run("a hostnamed that keeps the file fails, and the running name is put back", func(t *testing.T) {
		dir := hostnameAt(t, "web0", "web0\n")
		_, hc := fakeHostnamed(t, dir, `case "$*" in
*--static\ --transient*) printf 'web1\n' > `+kernelHostname+` ;;
*) `+strings.ReplaceAll(hostnamed(), "\n", "\n\t")+` ;;
esac
`)
		_, _, err := Hostname.Create(c, &HostnameSpec{Name: "web1"})
		if err == nil || err.Error() != `hostnamectl did not set "web1": /etc/hostname gives "web0", the running name is "web1"` {
			t.Fatalf("err = %v", err)
		}
		if o, _ := readHostname(c); o != (hostnameObserved{Name: "web0", Static: "web0"}) {
			t.Errorf("names %+v", o)
		}
		if got := ran(t, hc); !reflect.DeepEqual(got[2:], []string{"set-hostname --static -- web0", "set-hostname --transient -- web0"}) {
			t.Errorf("hostnamectl %q", got)
		}
	})

	t.Run("a masked hostnamed fails, and nothing else runs", func(t *testing.T) {
		dir := hostnameAt(t, "web0", "web0\n")
		sc, hc := fakeHostnamed(t, dir, "echo 'Could not set static hostname: Unit dbus-org.freedesktop.hostname1.service is masked.' >&2; exit 1\n")
		_, _, err := Hostname.Create(c, &HostnameSpec{Name: "web1"})
		if err == nil || !strings.HasPrefix(err.Error(), "hostnamectl: exit status 1\n") || !strings.Contains(err.Error(), "is masked") {
			t.Fatalf("err = %v", err)
		}
		if ran(t, sc) != nil || len(ran(t, hc)) != 1 {
			t.Errorf("ran systemctl %q, hostnamectl %q", ran(t, sc), ran(t, hc))
		}
	})

	t.Run("without systemd nothing runs", func(t *testing.T) {
		dir := hostnameAt(t, "web0", "web0\n")
		sc, hc := fakeHostnamed(t, dir, hostnamed())
		bootedAt(t, filepath.Join(dir, "missing"))
		_, _, err := Hostname.Create(c, &HostnameSpec{Name: "web1"})
		if err == nil || err.Error() != "systemd does not run this host: hostname sets the names through systemd-hostnamed" {
			t.Fatalf("err = %v", err)
		}
		if ran(t, sc) != nil || ran(t, hc) != nil {
			t.Errorf("ran systemctl %q, hostnamectl %q", ran(t, sc), ran(t, hc))
		}
	})
}

func TestHostnameUpdate(t *testing.T) {
	t.Run("only the running name drifted: both are set again, once", func(t *testing.T) {
		dir := hostnameAt(t, "x", "web1\n")
		sc, hc := fakeHostnamed(t, dir, hostnamed())
		if err := Hostname.Update(hostnameCtx(), &HostnameSpec{Name: "web1"}, []byte(`{"name":"web0","static":"web0"}`), nil); err != nil {
			t.Fatal(err)
		}
		if got := ran(t, sc); got != nil {
			t.Errorf("systemctl %q", got)
		}
		if got := ran(t, hc); !reflect.DeepEqual(got, []string{"set-hostname --static --transient -- web1"}) {
			t.Errorf("hostnamectl %q", got)
		}
	})

	// systemd 239's hostnamed sets the running name, then fails to write
	// /etc/hostname: the names the update found are put back, not those
	// adopted.
	t.Run("a failed update puts back the names it found", func(t *testing.T) {
		dir := hostnameAt(t, "web1", "web1\n")
		_, hc := fakeHostnamed(t, dir, `case "$*" in
*--static\ --transient*) printf 'web2\n' > `+kernelHostname+`; echo 'Could not set property: Access denied' >&2; exit 1 ;;
*) `+strings.ReplaceAll(hostnamed(), "\n", "\n\t")+` ;;
esac
`)
		err := Hostname.Update(hostnameCtx(), &HostnameSpec{Name: "web2"}, []byte(`{"name":"web0","static":"web0"}`), nil)
		if err == nil || err.Error() != "hostnamectl: exit status 1\nCould not set property: Access denied" {
			t.Fatalf("err = %v", err)
		}
		if o, _ := readHostname(hostnameCtx()); o != (hostnameObserved{Name: "web1", Static: "web1"}) {
			t.Errorf("names %+v", o)
		}
		if got := ran(t, hc); !reflect.DeepEqual(got, []string{"set-hostname --static --transient -- web2", "set-hostname --static -- web1", "set-hostname --transient -- web1"}) {
			t.Errorf("hostnamectl %q", got)
		}
	})
}

func TestHostnameDelete(t *testing.T) {
	record := func(own state.Ownership, data string) *state.Record {
		return &state.Record{Type: "hostname", Spec: []byte(`{"name":"web1"}`), Ownership: own, Data: []byte(data)}
	}
	for _, tc := range []struct {
		name, kernel, etc, data string
		v                       int
		own                     state.Ownership
		hostnamectl             []string
		want                    hostnameObserved
	}{
		{"both names restored", "web1", "web1\n", `{"name":"web0","static":"web0"}`, 0, state.Adopted,
			[]string{"set-hostname --static -- web0", "set-hostname --transient -- web0"}, hostnameObserved{Name: "web0", Static: "web0"}},
		{"an owned record restores too", "web1", "web1\n", `{"name":"web0","static":"web0"}`, 0, state.Owned,
			[]string{"set-hostname --static -- web0", "set-hostname --transient -- web0"}, hostnameObserved{Name: "web0", Static: "web0"}},
		{"no static name: the file goes, the running name comes back", "web1", "web1\n", `{"name":"localhost"}`, 0, state.Adopted,
			[]string{"set-hostname --static -- ", "set-hostname --transient -- localhost"}, hostnameObserved{Name: "localhost"}},
		// hostnamed runs the static name: the running name adopted with
		// another one cannot come back, and is not asked for.
		{"names that differed: the static one runs", "web1", "web1\n", `{"name":"web9","static":"web0"}`, 0, state.Adopted,
			[]string{"set-hostname --static -- web0", "set-hostname --transient -- web0"}, hostnameObserved{Name: "web0", Static: "web0"}},
		// 249 and later refuse "_" in a running name, which only a change
		// by hand makes.
		{"a running name hostnamed refuses, with a static name", "web1", "web1\n", `{"name":"web_9","static":"web0"}`, 0, state.Adopted,
			[]string{"set-hostname --static -- web0", "set-hostname --transient -- web0"}, hostnameObserved{Name: "web0", Static: "web0"}},
		{"the names hostnamed runs with D's static name: nothing runs", "web0", "web0\n", `{"name":"web_9","static":"web0"}`, 0, state.Adopted, nil,
			hostnameObserved{Name: "web0", Static: "web0"}},
		// Before 248, the transient name runs over a static localhost.
		{"a static localhost on 239: the running name comes back", "web1", "web1\n", `{"name":"web9","static":"localhost.localdomain"}`, 239, state.Adopted,
			[]string{"set-hostname --static -- localhost.localdomain", "set-hostname --transient -- web9"}, hostnameObserved{Name: "web9", Static: "localhost.localdomain"}},
		{"a static localhost on 257: it runs", "web1", "web1\n", `{"name":"web9","static":"localhost"}`, 0, state.Adopted,
			[]string{"set-hostname --static -- localhost", "set-hostname --transient -- localhost"}, hostnameObserved{Name: "localhost", Static: "localhost"}},
		// The running name as adopted, which hostnamed filled in from the
		// template, passes.
		{"a template on 259: it runs filled in, as adopted", "web1", "web1\n", `{"name":"web-aa","static":"web-??"}`, 259, state.Adopted,
			[]string{"set-hostname --static -- web-??", "set-hostname --transient -- web-??"}, hostnameObserved{Name: "web-aa", Static: "web-??"}},
		{"names as they were: nothing runs", "web0", "web0\n", `{"name":"web0","static":"web0"}`, 0, state.Adopted, nil,
			hostnameObserved{Name: "web0", Static: "web0"}},
		{"a file systemd reads as they were: nothing runs", "web0", "web0..\n", `{"name":"web0","static":"web0"}`, 0, state.Adopted, nil,
			hostnameObserved{Name: "web0", Static: "web0"}},
		{"no static name as before: nothing runs", "localhost", "-", `{"name":"localhost"}`, 0, state.Adopted, nil,
			hostnameObserved{Name: "localhost"}},
		{"no undo data, as tend own leaves: the names stay", "web1", "web1\n", ``, 0, state.Owned, nil,
			hostnameObserved{Name: "web1", Static: "web1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := cmp.Or(tc.v, 257)
			dir := hostnameAt(t, tc.kernel, tc.etc)
			sc, hc := fakeHostnamedOf(t, dir, v, hostnamedOf(v))
			if err := Hostname.Delete(hostnameCtx(), record(tc.own, tc.data)); err != nil {
				t.Fatal(err)
			}
			if got := ran(t, hc); !reflect.DeepEqual(got, tc.hostnamectl) {
				t.Errorf("hostnamectl %q, want %q", got, tc.hostnamectl)
			}
			if got := ran(t, sc); got != nil {
				t.Errorf("systemctl %q", got)
			}
			if o, err := readHostname(hostnameCtx()); err != nil || o != tc.want {
				t.Errorf("names %+v, %v; want %+v", o, err, tc.want)
			}
		})
	}

	t.Run("a hostnamed that ignores the request is restarted, then asked again", func(t *testing.T) {
		dir := hostnameAt(t, "web1", "web1\n")
		sc, hc := fakeHostnamed(t, dir, `[ "$n" -le 2 ] && exit 0
`+hostnamed())
		if err := Hostname.Delete(hostnameCtx(), record(state.Adopted, `{"name":"web0","static":"web0"}`)); err != nil {
			t.Fatal(err)
		}
		if got := ran(t, sc); !reflect.DeepEqual(got, []string{"try-restart systemd-hostnamed.service"}) {
			t.Errorf("systemctl %q", got)
		}
		if got := ran(t, hc); len(got) != 4 {
			t.Errorf("hostnamectl %q", got)
		}
	})

	t.Run("a hostnamed that never takes it fails", func(t *testing.T) {
		dir := hostnameAt(t, "web1", "web1\n")
		fakeHostnamed(t, dir, "")
		err := Hostname.Delete(hostnameCtx(), record(state.Adopted, `{"name":"web0","static":"web0"}`))
		if err == nil || err.Error() != `hostnamectl did not restore the running name "web0" and the static name "web0": /etc/hostname gives "web1", the running name is "web1"` {
			t.Fatalf("err = %v", err)
		}
	})
}
