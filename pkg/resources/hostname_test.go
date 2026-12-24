package resources

import (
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
		{"web1\n", notHostname}, // as file() reads it
		{"a.-b", notHostname},
		{"a-.b", notHostname},
		{"web١", notHostname},         // a digit, but not an ASCII one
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
	onPath(t, dir)
	bootedAt(t, dir)
	return fakeTool(t, dir, "systemctl", systemctlOf(257)), fakeTool(t, dir, "hostnamectl", body)
}

// hostnamed is a hostnamectl that sets both names to its last argument.
func hostnamed() string {
	return `for name; do :; done
printf '%s\n' "$name" > ` + etcHostname + `
printf '%s\n' "$name" > ` + kernelHostname + `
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

	t.Run("the names it has: nothing runs", func(t *testing.T) {
		dir := hostnameAt(t, "web1", "web1\n")
		sc, hc := fakeHostnamed(t, dir, "exit 1\n")
		d, _, err := Hostname.Create(c, &HostnameSpec{Name: "web1"})
		if err != nil || string(d) != "{}" {
			t.Fatalf("%s, %v", d, err)
		}
		if ran(t, sc) != nil || ran(t, hc) != nil {
			t.Fatalf("ran systemctl %q, hostnamectl %q", ran(t, sc), ran(t, hc))
		}
	})

	// hostnamed is not restarted: restarts before every change hit its
	// start limit when names change in a row.
	t.Run("other names: both set, hostnamed not restarted", func(t *testing.T) {
		dir := hostnameAt(t, "localhost", "-")
		sc, hc := fakeHostnamed(t, dir, hostnamed())
		if _, _, err := Hostname.Create(c, &HostnameSpec{Name: "web1"}); err != nil {
			t.Fatal(err)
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
	// from it. That converges.
	t.Run("a file systemd reads as the name", func(t *testing.T) {
		dir := hostnameAt(t, "web0", "web1..\n")
		_, hc := fakeHostnamed(t, dir, "printf 'web1\\n' > "+kernelHostname+"\n")
		if _, _, err := Hostname.Create(c, &HostnameSpec{Name: "web1"}); err != nil {
			t.Fatal(err)
		}
		if got := ran(t, hc); len(got) != 1 {
			t.Errorf("hostnamectl %q", got)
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

	t.Run("a hostnamed that keeps the file fails", func(t *testing.T) {
		dir := hostnameAt(t, "web0", "web0\n")
		sc, hc := fakeHostnamed(t, dir, "printf 'web1\\n' > "+kernelHostname+"\n")
		_, _, err := Hostname.Create(c, &HostnameSpec{Name: "web1"})
		if err == nil || err.Error() != `hostnamectl did not set "web1": /etc/hostname gives "web0", the running name is "web1"` {
			t.Fatalf("err = %v", err)
		}
		if got := ran(t, sc); !reflect.DeepEqual(got, []string{"try-restart systemd-hostnamed.service"}) {
			t.Errorf("systemctl %q", got)
		}
		if got := ran(t, hc); len(got) != 2 {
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
	// Only the running name drifted: both are set again, once.
	dir := hostnameAt(t, "x", "web1\n")
	sc, hc := fakeHostnamed(t, dir, hostnamed())
	if err := Hostname.Update(hostnameCtx(), &HostnameSpec{Name: "web1"}, []byte("{}"), nil); err != nil {
		t.Fatal(err)
	}
	if got := ran(t, sc); got != nil {
		t.Errorf("systemctl %q", got)
	}
	if got := ran(t, hc); !reflect.DeepEqual(got, []string{"set-hostname --static --transient -- web1"}) {
		t.Errorf("hostnamectl %q", got)
	}
}

// One name that ignore_changes keeps stays as it is: the other is written to
// its file, as hostnamed and NetworkManager would run the host under the
// static name.
func TestHostnameUpdateOneName(t *testing.T) {
	old := etcHostnameMeta
	etcHostnameMeta = myMeta(t, "0644")
	t.Cleanup(func() { etcHostnameMeta = old })
	for _, tc := range []struct {
		name, kernel, etc string // before
		kept              string
		want              hostnameObserved
	}{
		{"static kept", "x", "hand\n", "static", hostnameObserved{Name: "web1", Static: "hand"}},
		{"no static name, kept", "x", "-", "static", hostnameObserved{Name: "web1"}},
		{"running name kept", "hand", "x\n", "name", hostnameObserved{Name: "hand", Static: "web1"}},
		{"running name kept, no static name", "hand", "-", "name", hostnameObserved{Name: "hand", Static: "web1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := hostnameAt(t, tc.kernel, tc.etc)
			sc, hc := fakeHostnamed(t, dir, hostnamed())
			if err := Hostname.Update(hostnameCtx(), &HostnameSpec{Name: "web1"}, []byte("{}"), map[string]any{tc.kept: "web1"}); err != nil {
				t.Fatal(err)
			}
			if o, err := readHostname(hostnameCtx()); o != tc.want || err != nil {
				t.Errorf("names %+v, %v; want %+v", o, err, tc.want)
			}
			if ran(t, hc) != nil || ran(t, sc) != nil {
				t.Errorf("ran hostnamectl %q, systemctl %q", ran(t, hc), ran(t, sc))
			}
		})
	}
}

// A setting: removal leaves both names, and runs nothing.
func TestHostnameDelete(t *testing.T) {
	c := hostnameCtx()
	dir := hostnameAt(t, "web1", "web1\n")
	sc, hc := fakeHostnamed(t, dir, hostnamed())
	if !Hostname.IsSetting(c, &HostnameSpec{Name: "web1"}) {
		t.Error("not a setting")
	}
	if err := Hostname.Delete(c, &state.Record{Spec: []byte(`{"name":"web1"}`), Data: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	if ran(t, sc) != nil || ran(t, hc) != nil {
		t.Errorf("ran systemctl %q, hostnamectl %q", ran(t, sc), ran(t, hc))
	}
	if o, err := readHostname(c); err != nil || o != (hostnameObserved{Name: "web1", Static: "web1"}) {
		t.Errorf("names %+v, %v", o, err)
	}
}
