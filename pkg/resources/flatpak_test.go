package resources

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The keys of testdata/flatpak, two public keys from an earlier build of
// the e2e tests' repository; appended.trustedkeys.gpg holds both, as
// flatpak 1.14 wrote them.
const (
	fpKeyFP   = "721F10D15639A2AE595B6FC309A7461D20B675FC"
	fpOtherFP = "CB92C8EB3A94F917035EE74CC222855720CF7A12"
)

func fpTestdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "flatpak", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFlatpakRemoteNormalize(t *testing.T) {
	key := fpTestdata(t, "key.asc")
	remote := func(name, url, user string) string {
		b, _ := json.Marshal(map[string]string{"name": name, "url": url, "key": key, "user": user})
		return string(b)
	}
	for _, tc := range []struct{ raw, id string }{
		{remote("flathub", "https://dl.flathub.org/repo/", ""), "flathub"},
		{remote("a.b_c-d", "http://repo.tend.test:8080/repo", ""), "a.b_c-d"},
		{remote("_x", "file:///var/tmp/repo", "alice"), "_x (user alice)"},
		{remote("9", "https://repo.tend.test/", "tend-fp.alice"), "9 (user tend-fp.alice)"},
	} {
		spec, err := FlatpakRemote.Decode(json.RawMessage(tc.raw))
		if err != nil {
			t.Fatalf("%s: %v", tc.raw, err)
		}
		if id := FlatpakRemote.ID(spec); id != tc.id {
			t.Errorf("%s: id %q, want %q", tc.raw, id, tc.id)
		}
		if got := spec.(*FlatpakRemoteSpec).fingerprints(); !reflect.DeepEqual(got, []string{fpKeyFP}) {
			t.Errorf("%s: keys %v", tc.raw, got)
		}
	}

	bad := func(field, value string) string {
		m := map[string]string{"name": "flathub", "url": "https://dl.flathub.org/repo/", "key": key}
		m[field] = value
		b, _ := json.Marshal(m)
		return string(b)
	}
	for _, tc := range []struct{ raw, want string }{
		{bad("name", "bad name"), `name "bad name" must be a remote name: letters, digits and "._-", such as "flathub"`},
		{bad("name", "a/b"), `name "a/b" must be a remote name`},
		{bad("name", "-x"), `name "-x" must be a remote name`},
		{bad("name", ".x"), `name ".x" must be a remote name`},
		{bad("name", ""), `name "" must be a remote name`},
		{bad("name", "https://dl.flathub.org/repo/"), `must be a remote name`},
		{bad("name", "x; reboot"), `must be a remote name`},
		{bad("url", "ftp://repo.tend.test/repo/"), `url "ftp://repo.tend.test/repo/" must be an http, https or file URL, such as "https://dl.flathub.org/repo/"`},
		{bad("url", "dl.flathub.org/repo/"), `must be an http, https or file URL`},
		{bad("url", "https://dl.flathub.org/repo/ x"), `must be an http, https or file URL`},
		{bad("url", "https://dl.flathub.org/repo/\n"), `must be an http, https or file URL`},
		{bad("url", "HTTPS://dl.flathub.org/repo/"), `must be an http, https or file URL`},
		{bad("url", "oci+https://registry.tend.test"), "OCI remotes are not supported"},
		{bad("url", "https://user:pw@repo.tend.test/repo/"), `url "https://user:pw@repo.tend.test/repo/" must not hold credentials: plans show it`},
		{bad("url", "https://token@repo.tend.test/repo/"), "must not hold credentials"},
		{bad("url", "https://repo.tend.test:x/"), `url "https://repo.tend.test:x/": `},
		{bad("key", "-----BEGIN PGP ARMORED FILE-----\n\nmQ==\n-----END PGP ARMORED FILE-----\n"), "key must be an ASCII-armored public key"},
		{bad("key", "-----BEGIN PGP PRIVATE KEY BLOCK-----\n\nlQ==\n-----END PGP PRIVATE KEY BLOCK-----\n"), "key holds a private key"},
		{bad("key", ""), "key must be an ASCII-armored public key"},
		{bad("user", "a b"), `user "a b" must be a user or group name`},
		{bad("user", "123"), `user "123" must be a user or group name`},
	} {
		_, err := FlatpakRemote.Decode(json.RawMessage(tc.raw))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.raw, err, tc.want)
		}
	}
}

func TestFlatpakRemoteDesired(t *testing.T) {
	key, other := fpTestdata(t, "key.asc"), fpTestdata(t, "other.asc")
	raw, _ := json.Marshal(map[string]string{"name": "tend", "url": "https://repo.tend.test/", "key": other + "\n" + key + key})
	spec, err := FlatpakRemote.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := FlatpakRemote.Desired(nil, spec)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"url": "https://repo.tend.test/", "enabled": true, "gpg_verify": true, "keys": []any{fpKeyFP, fpOtherFP}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("desired %v, want %v", got, want)
	}
	// flatpak gets the keys' binary packets: they read back as the same
	// keys, once each.
	s := spec.(*FlatpakRemoteSpec)
	fps, err := keyringContentFingerprints("keyring", joinBytes(s.keys))
	if err != nil || !reflect.DeepEqual(fps, []string{fpKeyFP, fpOtherFP}) {
		t.Fatalf("packets: %v, %v", fps, err)
	}
}

func TestFlatpakKeyring(t *testing.T) {
	// A keyring flatpak 1.14 wrote: remote-add --gpg-import=key.asc, then
	// remote-modify --gpg-import=other.asc. gpg's format, trust packets
	// included.
	fps, err := keyringFingerprints(filepath.Join("testdata", "flatpak", "appended.trustedkeys.gpg"))
	if err != nil || !reflect.DeepEqual(fps, []string{fpKeyFP, fpOtherFP}) {
		t.Fatalf("fingerprints: %v, %v", fps, err)
	}
	for _, content := range []string{"", "garbage\n"} {
		if fps, err := keyringContentFingerprints("keyring", []byte(content)); err == nil {
			t.Errorf("%q: %v", content, fps)
		}
	}
}

func TestFlatpakPackageNormalize(t *testing.T) {
	pkg := func(name, remote, branch, user string) string {
		b, _ := json.Marshal(map[string]string{"name": name, "remote": remote, "branch": branch, "user": user})
		return string(b)
	}
	for _, tc := range []struct{ raw, id, branch string }{
		{pkg("org.videolan.VLC", "flathub", "", ""), "org.videolan.VLC//stable", "stable"},
		{pkg("org.tend.Dash-App", "flathub", "", ""), "org.tend.Dash-App//stable", "stable"},
		{pkg("org.tend.-x", "flathub", "", ""), "org.tend.-x//stable", "stable"},
		{pkg("org.freedesktop.Platform.GL.default", "flathub", "24.08", ""), "org.freedesktop.Platform.GL.default//24.08", "24.08"},
		{pkg("_a.b2.c_", "a.b_c-d", "beta", "alice"), "_a.b2.c_//beta (user alice)", "beta"},
		{pkg("org.tend."+strings.Repeat("x", 246), "flathub", "", ""), "org.tend." + strings.Repeat("x", 246) + "//stable", "stable"},
	} {
		spec, err := FlatpakPackage.Decode(json.RawMessage(tc.raw))
		if err != nil {
			t.Fatalf("%s: %v", tc.raw, err)
		}
		if id := FlatpakPackage.ID(spec); id != tc.id {
			t.Errorf("%s: id %q, want %q", tc.raw, id, tc.id)
		}
		if b := spec.(*FlatpakPackageSpec).Branch; b != tc.branch {
			t.Errorf("%s: branch %q", tc.raw, b)
		}
	}

	const idRule = `must be an ID such as "org.videolan.VLC": three or more parts`
	for _, tc := range []struct{ raw, want string }{
		{pkg("org.tend", "flathub", "", ""), `name "org.tend" ` + idRule},
		{pkg("org.1x.App", "flathub", "", ""), idRule},
		{pkg("org.my-x.App", "flathub", "", ""), idRule},
		{pkg("org..App", "flathub", "", ""), idRule},
		{pkg(".org.x.App", "flathub", "", ""), idRule},
		{pkg("org.x.App.", "flathub", "", ""), idRule},
		{pkg("org.x.Äpp", "flathub", "", ""), idRule},
		{pkg("x; reboot", "flathub", "", ""), idRule},
		{pkg("", "flathub", "", ""), idRule},
		{pkg("org.tend."+strings.Repeat("x", 247), "flathub", "", ""), idRule},
		{pkg("org.x.App//stable", "flathub", "", ""), `name "org.x.App//stable" must be an ID such as "org.videolan.VLC"; set branch, not name//branch`},
		{pkg("app/org.x.App/x86_64/stable", "flathub", "", ""), "set branch, not name//branch"},
		{pkg("https://dl.flathub.org/repo/appstream/org.x.App.flatpakref", "flathub", "", ""), "flatpakref files are not supported: add the remote with flatpak_remote"},
		{pkg("org.x.App.flatpakref", "flathub", "", ""), "flatpakref files are not supported"},
		{pkg("org.x.App", "bad name", "", ""), `remote "bad name" must be a remote name: letters, digits and "._-", such as "flathub"`},
		{pkg("org.x.App", "", "", ""), `remote "" must be a remote name`},
		{pkg("org.x.App", "flathub", ".x", ""), `branch ".x" must be a branch: letters, digits and "._-", not starting with "." or "-", such as "stable" or "24.08"`},
		{pkg("org.x.App", "flathub", "-x", ""), `branch "-x" must be a branch`},
		{pkg("org.x.App", "flathub", "a/b", ""), `branch "a/b" must be a branch`},
		{pkg("org.x.App", "flathub", "", "a b"), `user "a b" must be a user or group name`},
	} {
		_, err := FlatpakPackage.Decode(json.RawMessage(tc.raw))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.raw, err, tc.want)
		}
	}
}

func TestParseRemoteList(t *testing.T) {
	// flatpak 1.12 to 1.18 without a terminal: no header, trailing empty
	// columns left out. A warning on stderr is mixed in.
	out := "flathub\thttps://dl.flathub.org/repo/\n" +
		"tend\tfile:///var/tmp/tend-flatpak/repo\tdisabled,no-gpg-verify\n" +
		"Warning: Could not update extra metadata for 'x': Couldn't resolve host name\n" +
		"other\thttps://repo.tend.test/\tno-gpg-verify\n" +
		"Name\tURL\tOptions\n\n"
	want := map[string]remoteLine{
		"flathub": {URL: "https://dl.flathub.org/repo/", Options: []string{}},
		"tend":    {URL: "file:///var/tmp/tend-flatpak/repo", Options: []string{"disabled", "no-gpg-verify"}},
		"other":   {URL: "https://repo.tend.test/", Options: []string{"no-gpg-verify"}},
	}
	if got := parseRemoteList(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := parseRemoteList(""); len(got) != 0 {
		t.Fatalf("empty: %v", got)
	}
	if got := enabledRemotes("flathub\ntend\nWarning: x\n\n"); !reflect.DeepEqual(got, []string{"flathub", "tend"}) {
		t.Fatalf("enabled: %v", got)
	}
}

func TestParseInstalled(t *testing.T) {
	out := "Application ID\tArch\tBranch\tOrigin\tOptions\n" +
		"org.tend.Hello\tx86_64\tstable\ttend\tcurrent\n" +
		"org.tend.Hello\tx86_64\tbeta\ttend\n" +
		"org.tend.Dash-App\tx86_64\tstable\tsecond\tcurrent\n" +
		"org.tend.Platform\tx86_64\t1\ttend\truntime\n" +
		"org.tend.Platform\taarch64\t1\ttend\truntime\n" +
		"org.tend.Platform.Locale\tx86_64\t1\ttend\truntime,partial\n" +
		"bwrap: Creating new namespace failed: Operation not permitted\n"
	want := []flatpakRef{
		{App: "org.tend.Hello", Arch: "x86_64", Branch: "stable", Origin: "tend"},
		{App: "org.tend.Hello", Arch: "x86_64", Branch: "beta", Origin: "tend"},
		{App: "org.tend.Dash-App", Arch: "x86_64", Branch: "stable", Origin: "second"},
		{App: "org.tend.Platform", Arch: "x86_64", Branch: "1", Origin: "tend", Runtime: true},
		{App: "org.tend.Platform", Arch: "aarch64", Branch: "1", Origin: "tend", Runtime: true},
		{App: "org.tend.Platform.Locale", Arch: "x86_64", Branch: "1", Origin: "tend", Runtime: true},
	}
	got := parseInstalled(out)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if r := got[3].String(); r != "runtime/org.tend.Platform/x86_64/1" {
		t.Errorf("ref %q", r)
	}
	if r := got[2].String(); r != "app/org.tend.Dash-App/x86_64/stable" {
		t.Errorf("ref %q", r)
	}
}

func TestParsePins(t *testing.T) {
	if got := parsePins("  runtime/org.tend.Platform/x86_64/1\n  runtime/org.gnome.*\n"); !reflect.DeepEqual(got, []string{"runtime/org.tend.Platform/x86_64/1", "runtime/org.gnome.*"}) {
		t.Fatalf("pins: %v", got)
	}
	if got := parsePins(""); got != nil {
		t.Fatalf("none: %v", got)
	}
	if !noPin("error: No current pinned pattern matching runtime/org.tend.Foo/x86_64/1\n") || noPin("error: something else") {
		t.Fatal("noPin")
	}
}

func TestNeededFor(t *testing.T) {
	for _, tc := range []struct {
		out, apps string
		ok        bool
	}{
		// flatpak 1.12 to 1.18.
		{"Uninstalling runtime/org.tend.Platform/x86_64/1\nError: Failed to uninstall org.tend.Platform: Can't remove org.tend.Platform/x86_64/1, it is needed for: org.tend.Hello, org.tend.Other\n", "org.tend.Hello, org.tend.Other", true},
		{"Info: applications using the runtime org.tend.Platform branch 1:\n   org.tend.Other\nUninstalling runtime/org.tend.Platform/x86_64/1\nError: Failed to uninstall org.tend.Platform: Can't remove org.tend.Platform/x86_64/1, it is needed for: org.tend.Other", "org.tend.Other", true},
		{"error: No installed refs found for ‘org.tend.Dash-App’", "", false},
	} {
		apps, ok := neededFor(tc.out)
		if apps != tc.apps || ok != tc.ok {
			t.Errorf("%q: %q, %v", tc.out, apps, ok)
		}
	}
}

func TestFlatpakInfo(t *testing.T) {
	// flatpak 1.18.6 (Fedora 45) and 1.12.9 (Rocky Linux 9), an
	// application with an extension, then its runtime with two.
	app118 := "            ID: org.x.A\n           Ref: app/org.x.A/x86_64/stable\n        Origin: xq\n  Installation: system\nInstalled Size: 1.0 kB\n       Runtime: org.x.R/x86_64/1\n           Sdk: org.x.R/x86_64/1\n\n        Commit: 984ec95\n\n     Extension: runtime/org.x.A.Locale/x86_64/stable\n            ID: org.x.A.Locale\n        Origin: xp\n        Commit: 410cf46\n  Installation: system\nInstalled Size: 1.0 kB\n"
	runtime112 := "          ID: org.x.R\n         Ref: runtime/org.x.R/x86_64/1\n      Origin: xp\nInstallation: system\n   Installed: 1.0\u00a0kB\n\n      Commit: f6f944a\n\n   Extension: runtime/org.x.R.Locale/x86_64/1\n          ID: org.x.R.Locale\n      Origin: xp\n   Installed: 1.0\u00a0kB\n\n   Extension: runtime/org.x.R.Ext/x86_64/1\n          ID: org.x.R.Ext\n      Origin: xp\n"
	for out, want := range map[string][]string{
		app118:       {"runtime/org.x.A.Locale/x86_64/stable"},
		runtime112:   {"runtime/org.x.R.Locale/x86_64/1", "runtime/org.x.R.Ext/x86_64/1"},
		"":           nil,
		"error: x\n": nil,
	} {
		if got := infoExtensions(out); !reflect.DeepEqual(got, want) {
			t.Errorf("extensions of %q: %q, want %q", out, got, want)
		}
	}
	for out, want := range map[string]string{
		"org.tend.Platform/x86_64/1\n":                   "org.tend.Platform/x86_64/1",
		"Warning: x y\norg.tend.Platform/x86_64/1\n":     "org.tend.Platform/x86_64/1",
		"error: app/org.x/x86_64/stable not installed\n": "",
		"": "",
	} {
		if got, ok := infoRuntime(out); got != want || ok != (want != "") {
			t.Errorf("runtime of %q: %q, %v", out, got, ok)
		}
	}
}

func TestFlatpakArch(t *testing.T) {
	for goarch, want := range map[string]string{"amd64": "x86_64", "arm64": "aarch64", "386": "i386", "arm": "arm", "riscv64": "riscv64"} {
		if got := flatpakArch(goarch); got != want {
			t.Errorf("%s: %s, want %s", goarch, got, want)
		}
	}
}

func TestRemoteInConfig(t *testing.T) {
	config := []byte("[core]\nrepo_version=1\nmode=bare-user-only\n\n[remote \"flathub\"]\ngpg-verify=true\nurl=https://dl.flathub.org/repo/\n\n[remote \"tend-test\"]\nurl=file:///var/tmp/repo\n")
	for name, want := range map[string]bool{"flathub": true, "tend-test": true, "tend": false, "core": false, "": false} {
		if got := remoteInConfig(config, name); got != want {
			t.Errorf("%q: %v", name, got)
		}
	}
}

func TestWithoutRemoteKey(t *testing.T) {
	// As flatpak 1.12 to 1.18 write it: url-is-set after remote-modify --url.
	config := "[core]\nrepo_version=1\nurl-is-set=true\n\n[remote \"flathub\"]\nurl=https://dl.flathub.org/repo/\nurl-is-set=true\n\n[remote \"tend-test\"]\ngpg-verify=true\nurl=file:///var/tmp/repo\nurl-is-set = true\nxa.url-is-set-x=1\n"
	for _, tc := range []struct {
		name, want string
		found      bool
	}{
		{"tend-test", strings.Replace(config, "url-is-set = true\n", "", 1), true},
		{"flathub", strings.Replace(config, "repo/\nurl-is-set=true\n", "repo/\n", 1), true},
		{"tend", config, false},
		{"core", config, false},
	} {
		got, found := withoutRemoteKey([]byte(config), tc.name, "url-is-set")
		if string(got) != tc.want || found != tc.found {
			t.Errorf("%q: %v\n%s", tc.name, found, got)
		}
	}
	// No newline at the end.
	if got, found := withoutRemoteKey([]byte("[remote \"x\"]\nurl=a\nurl-is-set=true"), "x", "url-is-set"); string(got) != "[remote \"x\"]\nurl=a\n" || !found {
		t.Errorf("%v %q", found, got)
	}
}

func TestRemoteModifyArgs(t *testing.T) {
	want := flatpakRemoteObserved{URL: "https://a/", Enabled: true, GPGVerify: true}
	for _, tc := range []struct {
		current flatpakRemoteObserved
		args    []string
	}{
		{want, nil},
		{flatpakRemoteObserved{URL: "https://b/", Enabled: false, GPGVerify: false}, []string{"--url=https://a/", "--enable", "--gpg-verify"}},
		{flatpakRemoteObserved{URL: "https://a/", Enabled: false, GPGVerify: true}, []string{"--enable"}},
	} {
		if got := remoteModifyArgs(tc.current, want); !reflect.DeepEqual(got, tc.args) {
			t.Errorf("%+v: %v, want %v", tc.current, got, tc.args)
		}
	}
	// Restoring an adopted remote that was disabled and unverified.
	orig := flatpakRemoteObserved{URL: "file:///elsewhere", Enabled: false, GPGVerify: false}
	if got := remoteModifyArgs(want, orig); !reflect.DeepEqual(got, []string{"--url=file:///elsewhere", "--disable", "--no-gpg-verify"}) {
		t.Errorf("restore: %v", got)
	}
}
