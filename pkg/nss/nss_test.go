package nss

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeGetent makes script, sh code, the only getent. It returns the calls
// made to it so far.
func fakeGetent(t *testing.T, script string) func() []string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	body := "#!/bin/sh\necho \"$1 $2\" >> " + log + "\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(dir, "getent"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	has, is := HasGetent, etc
	t.Cleanup(func() { HasGetent, etc = has, is; found.Clear() })
	HasGetent, etc = true, dir
	found.Clear()
	return func() []string {
		b, _ := os.ReadFile(log)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
}

const directory = `case "$1 $2" in
"passwd tend-nss" | "passwd 3999000001") echo "tend-nss:*:3999000001:3999000002:Tend N,,:/home/nss:/bin/sh" ;;
"passwd TEND-NSS") echo "tend-nss:*:3999000001:3999000002:Tend N,,:/home/nss:/bin/sh" ;;
"group tend-nss-g" | "group 3999000002") echo "tend-nss-g:*:3999000002:" ;;
"initgroups tend-nss") echo "tend-nss              3999000002 7 3999000003" ;;
"initgroups "*) echo "$2" ;;
"passwd tend-odd") echo "tend-odd:x" ;;
"passwd tend-down") echo "server down" >&2; exit 1 ;;
*) exit 2 ;;
esac`

func TestLookup(t *testing.T) {
	calls := fakeGetent(t, directory)
	want := user.User{Uid: "3999000001", Gid: "3999000002", Username: "tend-nss", Name: "Tend N", HomeDir: "/home/nss"}
	for range 3 {
		if u, err := Lookup("tend-nss"); err != nil || *u != want {
			t.Fatalf("Lookup = %+v, %v", u, err)
		}
		if u, err := LookupID(3999000001); err != nil || *u != want {
			t.Fatalf("LookupID = %+v, %v", u, err)
		}
		if g, err := LookupGroup("tend-nss-g"); err != nil || g.Gid != "3999000002" {
			t.Fatalf("LookupGroup = %+v, %v", g, err)
		}
		if g, err := LookupGroupID(3999000002); err != nil || g.Name != "tend-nss-g" {
			t.Fatalf("LookupGroupID = %+v, %v", g, err)
		}
		if u, err := Lookup("root"); err != nil || u.Uid != "0" {
			t.Fatalf("Lookup(root) = %+v, %v", u, err)
		}
	}
	// Once each, and never for root.
	if got := calls(); !slices.Equal(got, []string{"passwd tend-nss", "passwd 3999000001", "group tend-nss-g", "group 3999000002"}) {
		t.Errorf("calls: %q", got)
	}

	u, _ := Lookup("tend-nss")
	if ids, err := GroupIDs(u); err != nil || !slices.Equal(ids, []string{"3999000002", "7", "3999000003"}) {
		t.Errorf("GroupIDs = %q, %v", ids, err)
	}
	if ids, err := GroupIDs(&user.User{Username: "tend-none", Gid: "5"}); err != nil || !slices.Equal(ids, []string{"5"}) {
		t.Errorf("GroupIDs in no other group = %q, %v", ids, err)
	}
	for name, want := range map[string]string{
		"TEND-NSS":  "user TEND-NSS is called tend-nss on this host: use that name",
		"tend-odd":  "getent passwd tend-odd: unexpected entry",
		"tend-down": "getent passwd tend-down: exit status 1\nserver down",
	} {
		if _, err := Lookup(name); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("Lookup(%s): %v", name, err)
		}
	}
}

// unknown fails unless every lookup says that nobody knows the account.
func unknown(t *testing.T) {
	t.Helper()
	for _, name := range []string{"tend-new", "3999000009"} {
		if _, err := Lookup(name); !errors.Is(err, user.UnknownUserError(name)) {
			t.Errorf("Lookup(%s): %v", name, err)
		}
		if _, err := LookupGroup(name); !errors.Is(err, user.UnknownGroupError(name)) {
			t.Errorf("LookupGroup(%s): %v", name, err)
		}
	}
	if _, err := LookupID(3999000009); !errors.Is(err, user.UnknownUserIdError(3999000009)) {
		t.Errorf("LookupID: %v", err)
	}
	if _, err := LookupGroupID(3999000009); !errors.Is(err, user.UnknownGroupIdError("3999000009")) {
		t.Errorf("LookupGroupID: %v", err)
	}
}

// An account nobody knows is asked for again, as the run may make it.
func TestLookupUnknown(t *testing.T) {
	known := filepath.Join(t.TempDir(), "known")
	fakeGetent(t, `[ -e `+known+` ] || exit 2
echo "tend-new:*:3999000009:3999000009::/:/bin/sh"`)
	unknown(t)
	if err := os.WriteFile(known, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if u, err := Lookup("tend-new"); err != nil || u.Uid != "3999000009" {
		t.Errorf("Lookup = %+v, %v", u, err)
	}
	// getent takes a name of digits for a uid: it is still no name.
	if _, err := Lookup("3999000009"); !errors.Is(err, user.UnknownUserError("3999000009")) {
		t.Errorf("Lookup of a uid: %v", err)
	}
}

// TestNotTheSystemsGetent: on a system without getent, one that somebody put on
// PATH is not run, which tend would do as root.
func TestNotTheSystemsGetent(t *testing.T) {
	calls := fakeGetent(t, directory)
	HasGetent = false
	unknown(t)
	if _, err := Lookup("tend-nss"); !errors.Is(err, user.UnknownUserError("tend-nss")) {
		t.Errorf("Lookup: %v", err)
	}
	if _, err := GroupIDs(&user.User{Username: "root", Uid: "0", Gid: "0"}); err != nil {
		t.Errorf("GroupIDs: %v", err)
	}
	if got := calls(); got[0] != "" {
		t.Errorf("getent ran: %q", got)
	}
}

// Without getent there are the files.
func TestLookupWithoutGetent(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	unknown(t)
	u, err := Lookup("root")
	if err != nil {
		t.Fatal(err)
	}
	if ids, err := GroupIDs(u); err != nil || !slices.Contains(ids, u.Gid) {
		t.Errorf("GroupIDs(root) = %q, %v", ids, err)
	}
}

func TestOthersIn(t *testing.T) {
	// The host's own group 0, as getent lists it, and its users.
	const users = "root:x:0:0:root:/root:/bin/sh\\ntoor:x:0:0::/root:/bin/sh\\ndaemon:x:1:1::/:/bin/sh\\n"
	for name, tc := range map[string]struct {
		gid           int
		group, passwd string
		want          bool
	}{
		"nobody":                     {0, "root:x:0:\\n", users, false},
		"root":                       {0, "root:x:0:root\\n", users, false},
		"a member":                   {0, "root:x:0:root,tend-nss\\n", users, true},
		"of another name of the gid": {0, "root:x:0:\\nwheel:x:0:tend-nss\\n", users, true},
		"by the primary group":       {0, "root:x:0:\\n", users + "operator:x:11:0::/:/bin/sh\\n", true},
		"of another group":           {0, "root:x:0:\\nadm:x:4:tend-nss\\n", users, false},
		"of a directory server":      {3999000002, "root:x:0:\\n", users, true},
		"of no group":                {3999000009, "root:x:0:\\n", users, false},
		"of no group, by its gid":    {3999000009, "root:x:0:\\n", users + "tend-new:*:3999000008:3999000009::/:/bin/sh\\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			fakeGetent(t, `case "$1 $2" in
"group ") printf '`+tc.group+`'; exit ;;
"passwd ") printf '`+tc.passwd+`'; exit ;;
esac
`+directory)
			if got, err := OthersIn(tc.gid); err != nil || got != tc.want {
				t.Errorf("OthersIn(%d) = %v, %v", tc.gid, got, err)
			}
		})
	}

	// What cannot be told counts.
	calls := fakeGetent(t, "exit 2")
	HasGetent = false
	if got, err := OthersIn(0); err != nil || !got {
		t.Errorf("on macOS: %v, %v", got, err)
	}
	if got := calls(); got[0] != "" {
		t.Errorf("getent ran: %q", got)
	}
	HasGetent = true
	t.Setenv("PATH", t.TempDir())
	if got, err := OthersIn(0); err != nil || !got {
		t.Errorf("without getent: %v, %v", got, err)
	}
	fakeGetent(t, `echo "server down" >&2; exit 1`)
	if _, err := OthersIn(0); err == nil || !strings.HasPrefix(err.Error(), "getent group: exit status 1\nserver down") {
		t.Errorf("err = %v", err)
	}
}

// Users of a server can be in a group of the host's files, and are not listed.
func TestOthersInOfServers(t *testing.T) {
	const files = "passwd: files systemd\ngroup: files [SUCCESS=merge] systemd\n"
	const el9 = "passwd:     sss files systemd\ngroup:      sss files systemd\nnetgroup:   sss files\n"
	for name, tc := range map[string]struct {
		nsswitch string
		sssd     string // a file in etc
		want     bool
	}{
		"no switch":               {"", "", false},
		"files":                   {files, "", false},
		"files, with sssd's conf": {files, "sssd/sssd.conf", false},
		"of other databases":      {files + "hosts: files dns myhostname\nsudoers: files ldap\n", "", false},
		"in a comment":            {files + "#passwd: files ldap\ngroup: files # ldap\n", "", false},
		"sssd's, not configured":  {el9, "sssd/conf.d/README", false},
		"sssd's":                  {el9, "sssd/sssd.conf", true},
		"sssd's, in a part":       {el9, "sssd/conf.d/corp.conf", true},
		"of users alone":          {"passwd: files ldap\ngroup: files\n", "", true},
		"of groups alone":         {"passwd: files\ngroup: files [NOTFOUND=continue] winbind\n", "", true},
		"of who is in the groups": {files + " initgroups : files ldap\n", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			fakeGetent(t, `case "$1 $2" in
"group ") echo "root:x:0:" ;;
"passwd ") echo "root:x:0:0::/root:/bin/sh" ;;
esac`)
			for path, content := range map[string]string{"nsswitch.conf": tc.nsswitch, tc.sssd: "x"} {
				if path == "" || content == "" {
					continue
				}
				path = filepath.Join(etc, path)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := OthersIn(0); err != nil || got != tc.want {
				t.Errorf("OthersIn(0) = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}
