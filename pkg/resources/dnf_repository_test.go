package resources

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func dnfRepoSpec(t *testing.T, edit func(s *DnfRepositorySpec)) *DnfRepositorySpec {
	t.Helper()
	s := &DnfRepositorySpec{Name: "gh-cli", URL: "https://cli.github.com/packages/rpm", Key: pgpTestdata(t, "github-cli.asc")}
	if edit != nil {
		edit(s)
	}
	return s
}

func TestDnfRepositoryNormalize(t *testing.T) {
	s := dnfRepoSpec(t, nil)
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	if s.Enabled == nil || !*s.Enabled || s.RepoGPGCheck || s.ModuleHotfixes {
		t.Fatalf("defaults: %+v", s)
	}
	if got := s.fingerprints(); !reflect.DeepEqual(got, []string{ghKey2022, ghKey2026}) {
		t.Fatalf("keys %q", got)
	}
	f := false
	s = dnfRepoSpec(t, func(s *DnfRepositorySpec) { s.Enabled = &f })
	if err := s.Normalize(); err != nil || *s.Enabled {
		t.Fatalf("enabled false: %v, %v", err, *s.Enabled)
	}

	for _, u := range []string{
		"https://cli.github.com/packages/rpm",
		"http://download.example.com/el/$releasever/$basearch/",
		"https://${mirror}.example.com/el",
		"ftp://ftp.example.com/repo",
		"file:///srv/repo",
		"https://h.example.com/x?a=b@c",
		"https://h.example.com/a@b",
		"https://h.example.com:8443/x",
	} {
		if err := dnfRepoSpec(t, func(s *DnfRepositorySpec) { s.URL = u }).Normalize(); err != nil {
			t.Errorf("url %q: %v", u, err)
		}
	}
	for _, n := range []string{"docker-ce-stable", "gh_cli", "Pgdg16", "0ad", "Main", "main-x"} {
		if err := dnfRepoSpec(t, func(s *DnfRepositorySpec) { s.Name = n }).Normalize(); err != nil {
			t.Errorf("name %q: %v", n, err)
		}
	}

	gh := pgpTestdata(t, "github-cli.asc")
	binary := pgpBinary(t, gh)
	entity, err := openpgp.NewEntity("tend test", "", "tend-test@example.com", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		edit func(s *DnfRepositorySpec)
		want string
	}{
		"empty name":        {func(s *DnfRepositorySpec) { s.Name = "" }, `name "" must be letters, digits, "-" and "_"`},
		"dot":               {func(s *DnfRepositorySpec) { s.Name = "gh.cli" }, `name "gh.cli" must be`},
		"slash":             {func(s *DnfRepositorySpec) { s.Name = "gh/cli" }, "must be letters"},
		"space":             {func(s *DnfRepositorySpec) { s.Name = "gh cli" }, "must be letters"},
		"bracket":           {func(s *DnfRepositorySpec) { s.Name = "gh]\n[x" }, "must be letters"},
		"colon":             {func(s *DnfRepositorySpec) { s.Name = "gh:cli" }, "must be letters"},
		"leading dash":      {func(s *DnfRepositorySpec) { s.Name = "-gh" }, "must be letters"},
		"main":              {func(s *DnfRepositorySpec) { s.Name = "main" }, `name "main" is dnf's section for its own options, never a repository: choose another name`},
		"no scheme":         {func(s *DnfRepositorySpec) { s.URL = "cli.github.com/packages/rpm" }, `url "cli.github.com/packages/rpm" must be an http, https, ftp or file URL`},
		"other scheme":      {func(s *DnfRepositorySpec) { s.URL = "s3://bucket/repo" }, "must be an http, https, ftp or file URL"},
		"uppercase scheme":  {func(s *DnfRepositorySpec) { s.URL = "HTTPS://h/x" }, "must be an http, https, ftp or file URL"},
		"metalink":          {func(s *DnfRepositorySpec) { s.URL = "metalink=https://h/x" }, "must be an http"},
		"newline":           {func(s *DnfRepositorySpec) { s.URL = "https://h/x\ngpgcheck=0" }, "must not contain whitespace or control characters"},
		"space in url":      {func(s *DnfRepositorySpec) { s.URL = "https://h/x y" }, "must not contain whitespace"},
		"control":           {func(s *DnfRepositorySpec) { s.URL = "https://h/x\x00" }, "control characters"},
		"user and password": {func(s *DnfRepositorySpec) { s.URL = "https://user:token@h.example.com/x" }, "must not hold credentials: plans show it"},
		"token as user":     {func(s *DnfRepositorySpec) { s.URL = "https://token@h.example.com/x" }, "must not hold credentials"},
		"user, no path":     {func(s *DnfRepositorySpec) { s.URL = "ftp://user@h.example.com" }, "must not hold credentials"},
		"empty key":         {func(s *DnfRepositorySpec) { s.Key = "" }, "key must be an ASCII-armored public key: export it with gpg --export --armor <key id>"},
		"binary key":        {func(s *DnfRepositorySpec) { s.Key = string(binary) }, "gpg --export --armor <key id>"},
		"armored file": {func(s *DnfRepositorySpec) {
			s.Key = pgpArmor(t, "PGP ARMORED FILE", func(w io.Writer) error { _, err := w.Write(binary); return err })
		}, "gpg --export --armor <key id>"},
		"private key": {func(s *DnfRepositorySpec) {
			s.Key = pgpArmor(t, openpgp.PrivateKeyType, func(w io.Writer) error { return entity.SerializePrivate(w, nil) })
		}, "key holds a private key"},
		"truncated key":      {func(s *DnfRepositorySpec) { s.Key = gh[:len(gh)/2] }, "key: block 1: "},
		"armor header alone": {func(s *DnfRepositorySpec) { s.Key = "-----BEGIN PGP PUBLIC KEY BLOCK-----\n" }, "key: block 1: not valid ASCII armor"},
	} {
		err := dnfRepoSpec(t, tc.edit).Normalize()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

func TestDnfRepositoryFiles(t *testing.T) {
	s := dnfRepoSpec(t, nil)
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	want := `[gh-cli]
name=gh-cli
baseurl=https://cli.github.com/packages/rpm
enabled=1
gpgcheck=1
repo_gpgcheck=0
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-gh-cli
`
	if got := s.repoFile(s.keyPath()); got != want {
		t.Fatalf("got\n%s", got)
	}
	f := false
	s.Enabled, s.RepoGPGCheck, s.ModuleHotfixes = &f, true, true
	want = `[gh-cli]
name=gh-cli
baseurl=https://cli.github.com/packages/rpm
enabled=0
gpgcheck=1
repo_gpgcheck=1
gpgkey=file:///tmp/x/key
module_hotfixes=1
`
	if got := s.repoFile("/tmp/x/key"); got != want {
		t.Fatalf("got\n%s", got)
	}
	files := s.files()
	if files[0][0] != "/etc/pki/rpm-gpg/RPM-GPG-KEY-gh-cli" || files[0][1] != s.Key || files[1][0] != "/etc/yum.repos.d/gh-cli.repo" {
		t.Fatalf("files %q", files)
	}
	paths, err := DnfRepository.ManagedPaths(nil, s)
	if err != nil || !reflect.DeepEqual(paths, []string{"/etc/yum.repos.d/gh-cli.repo", "/etc/pki/rpm-gpg/RPM-GPG-KEY-gh-cli"}) {
		t.Fatalf("managed paths %q, %v", paths, err)
	}
	// The 2022 key expired on 2026-09-05: the keyring is not to trust it.
	if ok, err := (dnfRepoImpl{}).Desired(nil, s); err != nil || !reflect.DeepEqual(ok.Trusted, []string{ghKey2026}) ||
		ok.KeySHA256 != sha256Hex([]byte(s.Key)) || ok.RepoSHA256 != sha256Hex([]byte(s.repoFile(s.keyPath()))) {
		t.Fatalf("desired %+v, %v", ok, err)
	}
}

func TestParseKeyIDs(t *testing.T) {
	for name, tc := range map[string]struct {
		out  string
		want []string
	}{
		"rpm 6": {`2c6106201985b60e6c7ac87323f3d4ea75716059 GitHub CLI <opensource+cli@github.com> public key
4f50a6114cd5c6976a7f1179655a4b02f577861e Fedora (45) <fedora-45-primary@fedoraproject.org> public key
451a6dbe3b0f51eafbef3585d53f027762a6c0dea0a84ee57db387b016514bbc Ansible Example public key
`, []string{"2c6106201985b60e6c7ac87323f3d4ea75716059", "4f50a6114cd5c6976a7f1179655a4b02f577861e", "451a6dbe3b0f51eafbef3585d53f027762a6c0dea0a84ee57db387b016514bbc"}},
		"rpm 4.19": {`c2a1e572-668fe8ef: AlmaLinux OS 10 <packager@almalinux.org> public key
75716059-63172e8a: GitHub CLI <opensource+cli@github.com> public key
3b0f51ea-69669c87: Ansible Example public key
`, []string{"c2a1e572", "75716059", "3b0f51ea"}},
		"rpm -q gpg-pubkey": {"350d275d\n75716059\n62313325\n", []string{"350d275d", "75716059", "62313325"}},
		"uppercase":         {"62313325-69D4E1F8: x\n", []string{"62313325"}},
		"warnings skipped": {`warning: Certificate 23F3D4EA75716059:
  The certificate is expired
62313325-69d4e1f8: GitHub CLI public key
error: something
`, []string{"62313325"}},
		"empty": {"", nil},
	} {
		if got := parseKeyIDs(tc.out); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestKeyIDMatches(t *testing.T) {
	for _, tc := range []struct {
		id, fp string
		want   bool
	}{
		{"7f38bbb59d064dbcb3d84d725612b36462313325", ghKey2026, true}, // rpm 6
		{"62313325", ghKey2026, true},                                 // rpm 4: v4 key id's end
		{"75716059", ghKey2022, true},
		{"62313325", ghKey2022, false},
		{"3b0f51ea", v6Key, true}, // v6: the key id is the fingerprint's start
		{"16514bbc", v6Key, false},
		{"451a6dbe3b0f51eafbef3585d53f027762a6c0dea0a84ee57db387b016514bbc", v6Key, true},
		{"62313326", ghKey2026, false},
		{"5612b36462313325", ghKey2026, false}, // a 16-digit id is not how rpm lists keys
		{"7f38bbb59d064dbcb3d84d725612b36462313324", ghKey2026, false},
		{"", ghKey2026, false},
	} {
		if got := keyIDMatches(tc.id, tc.fp); got != tc.want {
			t.Errorf("%q, %s: %v", tc.id, tc.fp, got)
		}
	}
}

func TestKeysToRemove(t *testing.T) {
	spec := []string{ghKey2022, ghKey2026}
	for name, tc := range map[string]struct {
		ids, before []string
		held        []string
		want        []string
	}{
		"both added by tend":              {[]string{"c2a1e572", "75716059", "62313325"}, []string{"c2a1e572"}, nil, []string{"62313325", "75716059"}},
		"one there before":                {[]string{"75716059", "62313325"}, []string{"75716059"}, nil, []string{"62313325"}},
		"one held by another repository":  {[]string{"75716059", "62313325"}, nil, []string{ghKey2026}, []string{"75716059"}},
		"already removed":                 {[]string{"c2a1e572"}, nil, nil, nil},
		"rpm 6 fingerprints":              {[]string{strings.ToLower(ghKey2022), strings.ToLower(ghKey2026)}, nil, nil, []string{strings.ToLower(ghKey2022), strings.ToLower(ghKey2026)}},
		"before in rpm 4 form, now rpm 6": {[]string{strings.ToLower(ghKey2022), strings.ToLower(ghKey2026)}, []string{"75716059"}, nil, []string{strings.ToLower(ghKey2026)}},
		"both there before, both held":    {[]string{"75716059", "62313325"}, []string{"75716059"}, []string{ghKey2026}, nil},
	} {
		held := map[string]bool{}
		for _, fp := range tc.held {
			held[fp] = true
		}
		if got := keysToRemove(spec, tc.ids, tc.before, held); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
	ours := []string{ghKey2026, "4F50A6114CD5C6976A7F1179655A4B02F577861E"}
	if got := keysBefore([]string{"c2a1e572", "62313325", "75716059", "4f50a6114cd5c6976a7f1179655a4b02f577861e"}, ours); !reflect.DeepEqual(got, []string{"75716059", "c2a1e572"}) {
		t.Fatalf("keysBefore %q", got)
	}
	if got := keysBefore([]string{"c2a1e572"}, nil); !reflect.DeepEqual(got, []string{"c2a1e572"}) {
		t.Fatalf("keysBefore without tend's keys %q", got)
	}
}

func TestParseRepoFile(t *testing.T) {
	got := parseRepoFile("/etc/yum.repos.d/x.repo", `# a comment
[baseos]
name=Rocky Linux $releasever - BaseOS
#gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-commented
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-Rocky-9,
  file:///etc/pki/rpm-gpg/RPM-GPG-KEY-two
	https://example.com/key.asc
enabled=1

[ appstream ]
gpgkey = file:///a file:///b,file:///c
baseurl=https://example.com
  https://example.com/also-a-baseurl
; another comment
[empty]
[commented] # the vendor repository
gpgkey=file:///d
[semicolon];x
[tab]	# x
  [indented]
gpgkey=file:///e
  [after-a-key]
[no bracket
[twice]]
`)
	want := []repoSection{
		{File: "/etc/yum.repos.d/x.repo", ID: "baseos", GPGKeys: []string{"file:///etc/pki/rpm-gpg/RPM-GPG-KEY-Rocky-9", "file:///etc/pki/rpm-gpg/RPM-GPG-KEY-two", "https://example.com/key.asc"}},
		// dnf 4 and dnf5 take " appstream " as the id, and refuse it.
		{File: "/etc/yum.repos.d/x.repo", ID: " appstream ", GPGKeys: []string{"file:///a", "file:///b", "file:///c"}},
		{File: "/etc/yum.repos.d/x.repo", ID: "empty"},
		{File: "/etc/yum.repos.d/x.repo", ID: "commented", GPGKeys: []string{"file:///d"}},
		{File: "/etc/yum.repos.d/x.repo", ID: "semicolon"},
		{File: "/etc/yum.repos.d/x.repo", ID: "tab"},
		// A section, not a continuation of the key before it, as dnf reads it.
		{File: "/etc/yum.repos.d/x.repo", ID: "indented", GPGKeys: []string{"file:///e"}},
		{File: "/etc/yum.repos.d/x.repo", ID: "after-a-key"},
		{File: "/etc/yum.repos.d/x.repo", ID: "twice"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if got := parseRepoFile("f", "gpgkey=file:///before-any-section\n  file:///x\n"); got != nil {
		t.Fatalf("no section: %+v", got)
	}
}

// TestHeldKeys reads the keys of every other repository's file:// key
// files, with dnf's variables matching any text, and skips its own file,
// URLs and files it cannot read.
func TestHeldKeys(t *testing.T) {
	dir := t.TempDir()
	etc, share, keys := filepath.Join(dir, "yum.repos.d"), filepath.Join(dir, "dnf5"), filepath.Join(dir, "keys")
	for _, d := range []string{etc, share, keys} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(etc, link); err != nil {
		t.Fatal(err)
	}
	old := repoDirs
	repoDirs = []string{etc, link, share, filepath.Join(dir, "missing")}
	t.Cleanup(func() { repoDirs = old })

	two := pgpTestdata(t, "github-cli-2blocks.asc")
	blocks := pgpPublicBlocks(two)
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(keys, "key-2022-x86_64"), blocks[0])
	write(filepath.Join(keys, "key-2026"), blocks[1])
	write(filepath.Join(keys, "v6"), pgpTestdata(t, "v6.asc"))
	write(filepath.Join(keys, "garbage"), "not a key\n")
	write(filepath.Join(etc, "gh-cli.repo"), "[gh-cli]\ngpgkey=file://"+keys+"/v6\n")
	write(filepath.Join(etc, "other.repo"), "[other]\ngpgkey=file://"+keys+"/key-$releasever-${basearch} https://example.com/v6\n")
	write(filepath.Join(share, "vendor.repo"), "[vendor]\ngpgkey=file://"+keys+"/garbage,file://"+keys+"/missing\n")
	write(filepath.Join(etc, "notes.txt"), "[notes]\ngpgkey=file://"+keys+"/key-2026\n")

	// A repository that takes its key from gh-cli's own key file holds no
	// key: tend replaces and removes that file (namesKeyFile).
	write(filepath.Join(etc, "borrower.repo"), "[borrower]\ngpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-gh-cli\n")

	spec := func(name string) *DnfRepositorySpec { return &DnfRepositorySpec{Name: name} }
	held, err := heldKeys(spec("gh-cli"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(held, map[string]bool{ghKey2022: true}) {
		t.Fatalf("held %v", held)
	}
	own, others, err := scanRepos("gh-cli")
	if err != nil {
		t.Fatal(err)
	}
	ids := func(secs []repoSection) []string {
		var ids []string
		for _, s := range secs {
			ids = append(ids, s.ID)
		}
		return ids
	}
	if !reflect.DeepEqual(ids(own), []string{"gh-cli"}) || !reflect.DeepEqual(ids(others), []string{"borrower", "other", "vendor"}) {
		t.Fatalf("sections: own %q, others %q", ids(own), ids(others))
	}
	// Another name reads gh-cli.repo as another repository's.
	if held, err := heldKeys(spec("gh-mirror")); err != nil || !held[v6Key] || !held[ghKey2022] || held[ghKey2026] {
		t.Fatalf("held for gh-mirror: %v, %v", held, err)
	}
	// The key file other.repo names with variables is key-2026's.
	write(filepath.Join(keys, "key-2026-x"), blocks[1])
	if held, err := heldKeys(spec("gh-cli")); err != nil || !held[ghKey2026] {
		t.Fatalf("held with key-2026-x: %v, %v", held, err)
	}
}

func TestRestoreOrRemove(t *testing.T) {
	dir := t.TempDir()
	path, backup := filepath.Join(dir, "gh-cli.repo"), filepath.Join(dir, "backup")
	write := func(p, content string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	write(path, "tend's\n")
	write(backup, "original\n")
	for range 2 { // the second run finds the backup restored, and leaves it
		if err := restoreOrRemove(path, backup); err != nil {
			t.Fatal(err)
		}
		if got := read(path); got != "original\n" {
			t.Fatalf("restored %q", got)
		}
		if _, err := os.Lstat(backup); !os.IsNotExist(err) {
			t.Fatalf("backup left: %v", err)
		}
	}
	for range 2 { // without a backup the file goes; nothing there is nothing to do
		if err := restoreOrRemove(path, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("not removed: %v", err)
		}
	}
}

// TestRPMKeyring lists the keyring with rpmkeys where it knows --list,
// else with rpm -q, and removes keys with the matching tool.
func TestRPMKeyring(t *testing.T) {
	t.Run("rpmkeys", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		args := fakeTool(t, dir, "rpmkeys", `case "$1" in --list) echo '75716059-63172e8a: GitHub CLI <opensource+cli@github.com> public key';; esac`)
		key := filepath.Join(dir, "key.asc")
		if err := os.WriteFile(key, []byte(pgpTestdata(t, "github-cli-2blocks.asc")), 0o644); err != nil {
			t.Fatal(err)
		}
		rpm := fakeTool(t, dir, "rpm", `case "$4" in %{DESCRIPTION}*) cat `+key+`;; *) exit 1;; esac`)
		var logs []string
		c := busyCtx(context.Background(), &logs)
		kr, err := readKeyring(c)
		if err != nil || !kr.rpmkeys || !reflect.DeepEqual(kr.ids, []string{"75716059"}) || !reflect.DeepEqual(pgpFingerprints(kr.keys), []string{ghKey2022, ghKey2026}) {
			t.Fatalf("%+v, %v", kr, err)
		}
		if err := kr.remove(c, kr.ids); err != nil {
			t.Fatal(err)
		}
		if got := readLines(t, args); !reflect.DeepEqual(got, []string{"--list", "--delete 75716059"}) {
			t.Fatalf("rpmkeys %q", got)
		}
		if got := strings.Join(readLines(t, rpm), "\n"); got != "-q gpg-pubkey --qf %{DESCRIPTION}\n" {
			t.Fatalf("rpm %q", got)
		}
		if !reflect.DeepEqual(logs, []string{"remove key 75716059 from the rpm keyring"}) {
			t.Fatalf("logs %q", logs)
		}
	})
	t.Run("rpm -q before rpm 4.19", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		fakeTool(t, dir, "rpmkeys", "echo 'rpmkeys: --list: unknown option'; exit 1")
		args := fakeTool(t, dir, "rpm", `case "$4" in %{VERSION}*) printf '350d275d\n62313325\n';; %{DESCRIPTION}*) echo 'not a key';; esac`)
		var logs []string
		c := busyCtx(context.Background(), &logs)
		kr, err := readKeyring(c)
		if err != nil || kr.rpmkeys || !reflect.DeepEqual(kr.ids, []string{"350d275d", "62313325"}) || kr.keys != nil {
			t.Fatalf("%+v, %v", kr, err)
		}
		if err := kr.remove(c, []string{"62313325"}); err != nil {
			t.Fatal(err)
		}
		want := []string{"-q gpg-pubkey --qf %{VERSION}\n", "-q gpg-pubkey --qf %{DESCRIPTION}\n", "-e --allmatches gpg-pubkey-62313325"}
		if got := strings.Join(readLines(t, args), "\n"); got != strings.Join(want, "\n") {
			t.Fatalf("rpm %q", got)
		}
	})
	t.Run("no key at all", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		fakeTool(t, dir, "rpmkeys", "echo 'rpmkeys: --list: unknown option' >&2; exit 1")
		fakeTool(t, dir, "rpm", "echo 'package gpg-pubkey is not installed'; exit 1")
		kr, err := readKeyring(busyCtx(context.Background(), new([]string)))
		if err != nil || kr.ids != nil || kr.keys != nil {
			t.Fatalf("%+v, %v", kr, err)
		}
		// rpm 4.19 and later list no key with rpmkeys either.
		fakeTool(t, dir, "rpmkeys", "true")
		kr, err = readKeyring(busyCtx(context.Background(), new([]string)))
		if err != nil || kr.ids != nil || kr.keys != nil || !kr.rpmkeys {
			t.Fatalf("rpmkeys: %+v, %v", kr, err)
		}
	})
	t.Run("other failures", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		fakeTool(t, dir, "rpmkeys", "echo 'error: cannot open Packages database'; exit 1")
		if _, err := readKeyring(busyCtx(context.Background(), new([]string))); err == nil || !strings.Contains(err.Error(), "cannot open Packages database") {
			t.Fatalf("rpmkeys: %v", err)
		}
		fakeTool(t, dir, "rpm", "echo 'error: rpmdb: damaged'; exit 1")
		fakeTool(t, dir, "rpmkeys", "true")
		if _, err := readKeyring(busyCtx(context.Background(), new([]string))); err == nil || !strings.Contains(err.Error(), "rpmdb: damaged") {
			t.Fatalf("rpm after rpmkeys: %v", err)
		}
		fakeTool(t, dir, "rpmkeys", "echo 'rpmkeys: --list: unknown option'; exit 1")
		if _, err := readKeyring(busyCtx(context.Background(), new([]string))); err == nil || !strings.Contains(err.Error(), "rpmdb: damaged") {
			t.Fatalf("rpm: %v", err)
		}
		fakeTool(t, dir, "rpm", "echo 'error: package gpg-pubkey-62313325 is not installed'; exit 1")
		kr := rpmKeyring{}
		if err := kr.remove(busyCtx(context.Background(), new([]string)), []string{"62313325", "75716059"}); err == nil || !strings.Contains(err.Error(), "is not installed") {
			t.Fatalf("remove: %v", err)
		}
	})
}

// TestTrustedKeys: the keyring trusts a spec key when it holds a copy that
// expires no earlier than the spec's; an expired spec key is never to be
// trusted.
func TestTrustedKeys(t *testing.T) {
	parse := func(file string) []pgpKey {
		t.Helper()
		keys, err := parsePGPKeys(pgpTestdata(t, file))
		if err != nil {
			t.Fatal(err)
		}
		return keys
	}
	gh, expired, renewed := parse("github-cli.asc"), parse("tend-2020.asc")[0], parse("tend-renewed.asc")[0]
	merged, err := mergePGPKeys(expired, renewed)
	if err != nil {
		t.Fatal(err)
	}
	live, subkey, revoked := pgpCopies(t)
	fp := live.Fingerprint
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		spec, keyring []pgpKey
		want          []string
	}{
		"both copies there, one expired":    {gh, gh, []string{ghKey2026}},
		"none there":                        {gh, nil, []string{}},
		"the renewed copy there":            {[]pgpKey{renewed}, []pgpKey{renewed}, []string{tendKey}},
		"the expired copy there":            {[]pgpKey{renewed}, []pgpKey{expired}, []string{}},
		"both merged there":                 {[]pgpKey{renewed}, []pgpKey{merged}, []string{tendKey}},
		"both copies there (rpm 4.16)":      {[]pgpKey{renewed}, []pgpKey{expired, renewed}, []string{tendKey}},
		"the spec's copy expired":           {[]pgpKey{expired}, []pgpKey{renewed}, []string{}},
		"the spec's copy revoked":           {[]pgpKey{revoked}, []pgpKey{subkey}, []string{}},
		"the keyring's copy revoked":        {[]pgpKey{subkey}, []pgpKey{revoked}, []string{fp}},
		"the spec's copy with a new subkey": {[]pgpKey{subkey}, []pgpKey{live}, []string{}},
		"the keyring's copy with one more":  {[]pgpKey{live}, []pgpKey{subkey}, []string{fp}},
		"another key":                       {[]pgpKey{renewed}, gh, []string{}},
	} {
		s := &DnfRepositorySpec{keys: tc.spec}
		if got := trustedKeys(s, tc.keyring, now); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestCheckRepoConflicts(t *testing.T) {
	s := &DnfRepositorySpec{Name: "tend-x"}
	sec := func(file, id string, keys ...string) repoSection {
		return repoSection{File: file, ID: id, GPGKeys: keys}
	}
	own := "/etc/yum.repos.d/tend-x.repo"
	for name, tc := range map[string]struct {
		own, others []repoSection
		want        string
	}{
		"nothing":                {nil, nil, ""},
		"its own section":        {[]repoSection{sec(own, "tend-x", "https://example.com/key")}, nil, ""},
		"others elsewhere":       {nil, []repoSection{sec("/etc/yum.repos.d/a.repo", "a", "file:///etc/pki/rpm-gpg/RPM-GPG-KEY-a", "https://example.com/RPM-GPG-KEY-tend-x")}, ""},
		"a longer key file name": {nil, []repoSection{sec("/etc/yum.repos.d/a.repo", "a", "file:///etc/pki/rpm-gpg/RPM-GPG-KEY-tend-x-2")}, ""},
		"another key directory":  {nil, []repoSection{sec("/etc/yum.repos.d/a.repo", "a", "file:///usr/share/pki/rpm-gpg/RPM-GPG-KEY-tend-x")}, ""},
		"another section in its file": {[]repoSection{sec(own, "tend-x"), sec(own, "tend-x-source")}, nil,
			"repository tend-x-source is defined in /etc/yum.repos.d/tend-x.repo, which this resource would replace: name this resource differently"},
		"its file holding others alone": {[]repoSection{sec(own, "appstream")}, nil, "repository appstream is defined in"},
		"its id in another file": {nil, []repoSection{sec("/etc/yum.repos.d/a.repo", "tend-x")},
			"repository tend-x is already defined in /etc/yum.repos.d/a.repo: name this resource differently, or remove that file"},
		"its key file another's key": {nil, []repoSection{sec("/etc/yum.repos.d/rocky.repo", "baseos", "file:///etc/pki/rpm-gpg/RPM-GPG-KEY-tend-x")},
			"repository baseos in /etc/yum.repos.d/rocky.repo takes its key from file:///etc/pki/rpm-gpg/RPM-GPG-KEY-tend-x, this resource's key file: name this resource differently"},
		"through a variable": {nil, []repoSection{sec("/etc/yum.repos.d/epel.repo", "epel", "file:///etc/pki/rpm-gpg/RPM-GPG-KEY-tend-$releasever")},
			"repository epel in /etc/yum.repos.d/epel.repo takes its key from file:///etc/pki/rpm-gpg/RPM-GPG-KEY-tend-$releasever"},
		"an unclean path": {nil, []repoSection{sec("/etc/yum.repos.d/a.repo", "a", "file:///etc/pki//rpm-gpg/./RPM-GPG-KEY-tend-x")}, "takes its key from"},
	} {
		err := checkRepoConflicts(s, tc.own, tc.others)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

func TestRepoCredentials(t *testing.T) {
	for text, want := range map[string]bool{
		"[x]\nname=x\nbaseurl=https://cli.github.com/packages/rpm\ngpgkey=https://example.com/key\n": false,
		"[x]\nbaseurl=https://h/x?a=b@c\n":                  false,
		"[x]\nusername=tend\n":                              true,
		"[x]\npassword = hunter2\n":                         true,
		"[x]\nproxy_username=tend\n":                        true,
		"[x]\nproxy_password=hunter2\n":                     true,
		"[x]\n# password=hunter2\n":                         true,
		"[x]\n;Password=hunter2\n":                          true,
		"[x]\nbaseurl=https://user:token@h.example.com/x\n": true,
		"[x]\nbaseurl=https://h/x\n  https://token@h2/x\n":  true,
		"[x]\nproxy=http://user:secret@proxy:3128\n":        true,
		"[x]\nmirrorlist=https://h/x,https://t@h/y\n":       true,
		"[x]\nname=see https://docs.example.com/@team\n":    false,
		"[x]\nemail=someone@example.com\n":                  false,
	} {
		if got := repoCredentials([]byte(text)); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

// TestTrustRecord keeps the fingerprints in the data directory, root's
// alone, and reads a missing record as none.
func TestTrustRecord(t *testing.T) {
	c := &resource.Ctx{DataDir: filepath.Join(t.TempDir(), "data")}
	if got, err := readTrustRecord(c, "gh-cli"); err != nil || got != nil {
		t.Fatalf("no record: %q, %v", got, err)
	}
	if got, err := tendKeys(c); err != nil || got != nil {
		t.Fatalf("no data dir: %q, %v", got, err)
	}
	if err := saveTrustRecord(c, "gh-cli", []string{ghKey2022, ghKey2026}); err != nil {
		t.Fatal(err)
	}
	if got, err := readTrustRecord(c, "gh-cli"); err != nil || !reflect.DeepEqual(got, []string{ghKey2022, ghKey2026}) {
		t.Fatalf("record %q, %v", got, err)
	}
	fi, err := os.Stat(trustRecordPath(c, "gh-cli"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("record %v, %v", fi.Mode(), err)
	}
	if di, err := os.Stat(c.DataDir); err != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("data dir %v, %v", di.Mode(), err)
	}

	// tend's keys are those of every repository's record, and of no other
	// file in the data directory.
	if err := saveTrustRecord(c, "gh-mirror", []string{ghKey2026, tendKey}); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"archive-0123456789abcdef.json": v6Key, "dnf_repository-x.keys.tmp": v6Key, "other.keys": v6Key} {
		if err := os.WriteFile(filepath.Join(c.DataDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(c.DataDir, "dnf_repository-dir.keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := tendKeys(c); err != nil || !reflect.DeepEqual(got, []string{ghKey2022, ghKey2026, tendKey}) {
		t.Fatalf("tend's keys %q, %v", got, err)
	}

	// Saving no key removes the record, again too.
	for range 2 {
		if err := saveTrustRecord(c, "gh-cli", nil); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := readTrustRecord(c, "gh-cli"); err != nil || got != nil {
		t.Fatalf("removed: %q, %v", got, err)
	}
	if got := union(nil, []string{}); got == nil || len(got) != 0 {
		t.Fatalf("union of none %#v: the observed trusted is never null", got)
	}
	if got := union([]string{"b", "a"}, []string{"c", "a"}); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Fatalf("union %q", got)
	}
}

func TestLeftKeys(t *testing.T) {
	s := &DnfRepositorySpec{keys: []pgpKey{{Fingerprint: ghKey2026}}}
	calls := 0
	held := func(fps ...string) func() map[string]bool {
		return func() map[string]bool {
			calls++
			m := map[string]bool{}
			for _, fp := range fps {
				m[fp] = true
			}
			return m
		}
	}
	for name, tc := range map[string]struct {
		record, ids []string
		held        func() map[string]bool
		want        []string
	}{
		"the spec's alone":         {[]string{ghKey2026}, []string{"62313325"}, nil, nil},
		"a dropped key, listed":    {[]string{ghKey2022, ghKey2026}, []string{"62313325", "75716059"}, held(), []string{ghKey2022}},
		"a dropped key, rpm 6 ids": {[]string{ghKey2022}, []string{strings.ToLower(ghKey2022)}, held(), []string{ghKey2022}},
		"a dropped key, gone":      {[]string{ghKey2022, ghKey2026}, []string{"62313325"}, nil, nil},
		"a dropped key, held":      {[]string{ghKey2022}, []string{"75716059"}, held(ghKey2022), []string{}},
		"no record":                {nil, []string{"75716059"}, nil, nil},
	} {
		if got := leftKeys(s, tc.record, tc.ids, tc.held); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
	if calls != 3 {
		t.Errorf("held read %d times, want 3: only when a dropped key is listed", calls)
	}
	s = &DnfRepositorySpec{keys: []pgpKey{{Fingerprint: ghKey2022}, {Fingerprint: ghKey2026}, {Fingerprint: v6Key}}}
	if got := s.ownKeys([]string{"75716059", "3b0f51ea", "c2a1e572"}); !reflect.DeepEqual(got, []string{ghKey2026}) {
		t.Fatalf("ownKeys %q", got)
	}
	if got := s.ownKeys(nil); !reflect.DeepEqual(got, []string{ghKey2022, v6Key, ghKey2026}) {
		t.Fatalf("ownKeys without keys before %q", got)
	}
}
