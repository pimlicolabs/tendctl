package resources

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestCheckAccountName(t *testing.T) {
	for _, name := range []string{
		"docker", "Docker", "my.group", "1abc", "a-b", "_x", "x$", ".x", "a..b", "x.$",
		strings.Repeat("a", 32), strings.Repeat("a", 31) + "$",
		// Ubuntu's groupadd and useradd take these, unlike the numbers
		// below.
		"0X1F", "0O7", "0b1", "0b", "0xg", "0x1g", "0o8", "0x47$", "0o7$", "00x1", "0x-1", "0x_1", "1e5", "0.5",
	} {
		if err := checkAccountName("group", name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, name := range []string{
		"", "123", "0", "01",
		// What Ubuntu's groupadd and useradd take for a number.
		"0x47", "0x", "0x0", "0xff", "0xFF", "0x1F", "0xA", "0xffffffffffffffffff", "0o", "0o7", "0o17", "0o777",
		"-lead", "+plus", "~t", "my group", "my group; whoami", "a,b", "a:b",
		"a/b", "é", ".", "..", "a\nb", "a\n", "a$b", "$", "a\tb", "a@b", "a*b",
		strings.Repeat("a", 33), strings.Repeat("a", 32) + "$",
	} {
		for _, attr := range []string{"user", "group"} {
			err := checkAccountName(attr, name)
			if err == nil {
				t.Errorf("%s %q accepted", attr, name)
				continue
			}
			want := fmt.Sprintf("%s %q", attr, name) + ` must be a user or group name: letters, digits, ".", "_" and "-", not starting with "-", not a number such as 123, 0x1f or 0o17, at most 32 characters`
			if err.Error() != want {
				t.Errorf("%s %q: error %q, want %q", attr, name, err, want)
			}
		}
	}
}

func TestParseEntry(t *testing.T) {
	for _, tc := range []struct {
		db, key, out string
		fields       int
		want         []string
	}{
		{"group", "docker", "docker:x:999:alice,bob\n", 4, []string{"docker", "x", "999", "alice,bob"}},
		{"group", "g", "g::1000:\n", 4, []string{"g", "", "1000", ""}},
		{"group", "g", "g:x:1000:", 4, []string{"g", "x", "1000", ""}},
		{"passwd", "tester", "tester:x:1001:1001:Full Name, Room 1:/home/tester:/bin/bash\n", 7,
			[]string{"tester", "x", "1001", "1001", "Full Name, Room 1", "/home/tester", "/bin/bash"}},
		{"shadow", "tester", "tester:!:20000:0:99999:7:::\n", 9, []string{"tester", "!", "20000", "0", "99999", "7", "", "", ""}},
	} {
		got, err := parseEntry(tc.db, tc.key, tc.out, tc.fields)
		if err != nil {
			t.Errorf("%q: %v", tc.out, err)
			continue
		}
		if strings.Join(got, "|") != strings.Join(tc.want, "|") || len(got) != len(tc.want) {
			t.Errorf("%q: %q, want %q", tc.out, got, tc.want)
		}
	}
	for _, tc := range []struct {
		db, key, out string
		fields       int
	}{
		{"group", "docker", "docker:x:999\n", 4},
		{"group", "docker", "docker:x:999:a:b\n", 4},
		{"group", "docker", "dockerx:x:999:\n", 4},
		{"group", "docker", "docker:x:999:\ndocker:x:998:\n", 4},
		{"group", "docker", "", 4},
		{"passwd", "1000", "tester:x:1000:1000::/home/tester:/bin/sh\n", 7},
	} {
		_, err := parseEntry(tc.db, tc.key, tc.out, tc.fields)
		want := "unexpected " + tc.db + " entry for " + tc.key + ": "
		if err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q: error %v, want %q...", tc.out, err, want)
		}
	}
}

func TestParseID(t *testing.T) {
	for s, want := range map[string]int{"0": 0, "999": 999, "4294967295": 4294967295} {
		if got, err := parseID(s); err != nil || got != want {
			t.Errorf("%q: %d, %v", s, got, err)
		}
	}
	for _, s := range []string{"-1", "x", "4294967296", "", " 1", "1.0", "+1"} {
		_, err := parseID(s)
		if err == nil || err.Error() != fmt.Sprintf("uid or gid %q", s)+" is not a number from 0 to 4294967295" {
			t.Errorf("%q: error %v", s, err)
		}
	}
}

// TestAccountNameAttributes: every attribute that names an account takes
// shadow's rule, with checkAccountName's error.
func TestAccountNameAttributes(t *testing.T) {
	specs := map[string]func(user string) interface{ Normalize() error }{
		"user name": func(u string) interface{ Normalize() error } { return &UserSpec{Name: u} },
		"git_config user": func(u string) interface{ Normalize() error } {
			return &GitConfigSpec{User: u, Key: "user.name", Value: "x"}
		},
		"git_repo user": func(u string) interface{ Normalize() error } {
			return &GitRepoSpec{URL: "https://example.com/x.git", Path: "/srv/x", User: u}
		},
		"exec user": func(u string) interface{ Normalize() error } {
			return &ExecSpec{Command: "true", Creates: "/x", Irreversible: true, User: u}
		},
		"systemd_service user": func(u string) interface{ Normalize() error } {
			return &SystemdServiceSpec{Name: "x", User: u, Running: new(true)}
		},
	}
	for name, spec := range specs {
		if err := spec("tester").Normalize(); err != nil {
			t.Errorf("%s tester: %v", name, err)
		}
		err := spec("my user").Normalize()
		if want := `user "my user" must be a user or group name`; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s \"my user\": error %v, want %q", name, err, want)
		}
	}
	if err := (&GitConfigSpec{Key: "user.name", Value: "x"}).Normalize(); err == nil || !strings.Contains(err.Error(), `user "" must be a user or group name`) {
		t.Errorf("git_config without user: %v", err)
	}
	if err := (&UserSpec{}).Normalize(); err == nil || !strings.Contains(err.Error(), `user "" must be`) {
		t.Errorf("user without name: %v", err)
	}
	e := &ExecSpec{Command: "true", Creates: "/x", Irreversible: true}
	if err := e.Normalize(); err != nil || e.User != "root" {
		t.Errorf("exec without user: %q, %v", e.User, err)
	}
	g := &GitRepoSpec{URL: "https://example.com/x.git", Path: "/srv/x"}
	if err := g.Normalize(); err != nil || g.User != "root" {
		t.Errorf("git_repo without user: %q, %v", g.User, err)
	}
	if err := (&SystemdServiceSpec{Name: "x", Running: new(true)}).Normalize(); err != nil {
		t.Errorf("systemd_service without user: %v", err)
	}
}

func TestGroupShadowCommands(t *testing.T) {
	now := []string{"app", "!", "", ""}
	for _, tc := range []struct {
		password string
		admins   []string
		want     string
	}{
		{"!", nil, ""},
		{"!", []string{"root"}, "gpasswd -A root app"},
		{hashH1, []string{"root", "dev"}, "chgpasswd -e; gpasswd -A root,dev app"},
		{"", nil, "chgpasswd -e"},
	} {
		var got []string
		for _, c := range groupShadowCommands("app", tc.password, tc.admins, now) {
			got = append(got, c.Name+" "+strings.Join(c.Args, " "))
			if c.Name == "chgpasswd" && c.Stdin != "app:"+tc.password+"\n" {
				t.Errorf("stdin %q", c.Stdin)
			}
		}
		if strings.Join(got, "; ") != tc.want {
			t.Errorf("%q %q: %q, want %q", tc.password, tc.admins, got, tc.want)
		}
	}
}

// fakeShadowTools puts getent, userdel, groupadd and chgpasswd first on PATH,
// which work on the files passwd, group and gshadow of the directory it
// returns as the real ones do on /etc. userdel deletes the group of the
// user's name too, and each command fails once per line of <command>.fail.
func fakeShadowTools(t *testing.T) (*resource.Ctx, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fail := func(cmd string) string {
		return "cd " + dir + "\nif [ -s " + cmd + ".fail ]; then sed 1d " + cmd + ".fail > left; mv left " + cmd + ".fail; echo busy; exit 10; fi\n"
	}
	fakeTool(t, bin, "getent", "grep \"^$2:\" "+dir+"/$1 || exit 2\n")
	fakeTool(t, bin, "userdel", fail("userdel")+`grep -q "^$1:" passwd || exit 6
for f in passwd group gshadow; do sed "/^$1:/d" $f > left; mv left $f; done
`)
	fakeTool(t, bin, "groupadd", fail("groupadd")+`echo "$3:x:$2:" >> group
echo "$3:!::" >> gshadow
`)
	fakeTool(t, bin, "chgpasswd", fail("chgpasswd")+`IFS=: read -r name pw
sed "s/^$name:[^:]*:/$name:$pw:/" gshadow > left; mv left gshadow
`)
	onPath(t, bin)
	return &resource.Ctx{Context: context.Background(), DataDir: filepath.Join(dir, "data")}, dir
}

// TestUserdelPutsGroupBackLater: a removal that stops after userdel deleted
// the group is finished by the next one, or by a Create of the user.
func TestUserdelPutsGroupBackLater(t *testing.T) {
	const group, gshadow = "app:x:1500:\n", "app:secret::\n"
	for _, tc := range []struct {
		name string
		// fails is the command that fails once; between runs a shell command
		// before the second removal.
		fails, between string
		noKeep         bool
		// err is the first removal's error, group and gshadow what the second
		// one leaves.
		err, group, gshadow string
	}{
		{name: "groupadd fails", fails: "groupadd",
			err: "userdel deleted the group app (gid 1500) with the user, and putting it back failed: groupadd: exit status 10", group: group, gshadow: gshadow},
		{name: "chgpasswd fails", fails: "chgpasswd", err: "chgpasswd: exit status 10", group: group, gshadow: gshadow},
		{name: "put back by hand", fails: "groupadd", between: "echo app:x:1700: >> group; echo 'app:!::' >> gshadow",
			err: "putting it back failed", group: "app:x:1700:\n", gshadow: "app:!::\n"},
		// A removal before userdel did anything: the next one keeps the
		// group as it is by then.
		{name: "userdel fails", fails: "userdel", between: "sed s/1500/1600/ group > left; mv left group",
			err: "userdel: exit status 10", group: "app:x:1600:\n", gshadow: gshadow},
		{name: "not kept", fails: "userdel", noKeep: true, err: "userdel: exit status 10"},
		{name: "nothing fails", group: group, gshadow: gshadow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, dir := fakeShadowTools(t)
			for name, content := range map[string]string{
				"passwd": "app:x:1500:1500::/home/app:/bin/sh\n", "group": group, "gshadow": gshadow,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.fails != "" {
				if err := os.WriteFile(filepath.Join(dir, tc.fails+".fail"), []byte("1\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			err := userdel(c, "app", !tc.noKeep)
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("first removal: %v, want %q", err, tc.err)
			}
			if tc.between != "" {
				if _, err := c.Run(resource.Command{Name: "sh", Args: []string{"-c", tc.between}, Dir: dir}); err != nil {
					t.Fatal(err)
				}
			}
			if err := userdel(c, "app", !tc.noKeep); err != nil {
				t.Fatalf("second removal: %v", err)
			}
			for name, want := range map[string]string{"passwd": "", "group": tc.group, "gshadow": tc.gshadow} {
				if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
					t.Errorf("%s: %q, %v, want %q", name, got, err, want)
				}
			}
			if left, _ := os.ReadDir(c.DataDir); len(left) > 0 {
				t.Errorf("records left: %v", left)
			}
		})
	}
}

// TestGroupCreatePutsGroupBack: a group resource that makes a group userdel
// deleted, and that nothing put back, makes it as it was, but with the gid
// the config sets.
func TestGroupCreatePutsGroupBack(t *testing.T) {
	const kept = `{"gid":1500,"shadow":["app","secret","",""]}`
	for _, tc := range []struct {
		name, group string
		gid         *int
		// fails is the command that fails once, in a first Create.
		fails   string
		want    string
		gshadow string
	}{
		{name: "no gid set", want: "app:x:1500:\n", gshadow: "app:secret::\n"},
		{name: "gid set", gid: groupTestGID(1600), want: "app:x:1600:\n", gshadow: "app:secret::\n"},
		{name: "groupadd fails", fails: "groupadd", want: "app:x:1500:\n", gshadow: "app:secret::\n"},
		{name: "chgpasswd fails", fails: "chgpasswd", want: "app:x:1500:\n", gshadow: "app:secret::\n"},
		{name: "chgpasswd fails, gid set", gid: groupTestGID(1600), fails: "chgpasswd", want: "app:x:1600:\n", gshadow: "app:secret::\n"},
		{name: "made by hand since", group: "app:x:1700:\n", want: "app:x:1700:\n", gshadow: "app:!::\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, dir := fakeShadowTools(t)
			gshadow := ""
			if tc.group != "" {
				gshadow = "app:!::\n"
			}
			files := map[string]string{"passwd": "", "group": tc.group, "gshadow": gshadow, "data/user-app-group.json": kept}
			if tc.fails != "" {
				files[tc.fails+".fail"] = "1\n"
			}
			if err := os.Mkdir(c.DataDir, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			spec := &GroupSpec{Name: "app", GID: tc.gid}
			if tc.fails != "" {
				if _, _, err := Group.Create(c, spec); err == nil {
					t.Fatal("the first Create succeeded")
				}
			}
			if _, _, err := Group.Create(c, spec); err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]string{"group": tc.want, "gshadow": tc.gshadow} {
				if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
					t.Errorf("%s: %q, %v, want %q", name, got, err, want)
				}
			}
			if left, _ := os.ReadDir(c.DataDir); len(left) > 0 {
				t.Errorf("records left: %v", left)
			}
		})
	}
}
