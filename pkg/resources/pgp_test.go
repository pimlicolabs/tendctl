package resources

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// The GitHub CLI's keys: the one that expired in 2026, and its successor.
const (
	ghKey2022 = "2C6106201985B60E6C7AC87323F3D4EA75716059"
	ghKey2026 = "7F38BBB59D064DBCB3D84D725612B36462313325"
	// v6Key is the v6 key in Ansible's rpm_key tests (TEST-V6-NON-PQC-KEY).
	v6Key = "451A6DBE3B0F51EAFBEF3585D53F027762A6C0DEA0A84EE57DB387B016514BBC"
)

func pgpTestdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "pgp", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// pgpBinary returns the binary content of the first armored block of text.
func pgpBinary(t *testing.T, text string) []byte {
	t.Helper()
	b, err := armor.Decode(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(b.Body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// pgpArmor armors raw as a block of type typ.
func pgpArmor(t *testing.T, typ string, write func(w io.Writer) error) string {
	t.Helper()
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, typ, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := write(w); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String() + "\n"
}

func pgpFingerprints(keys []pgpKey) []string {
	var fps []string
	for _, k := range keys {
		fps = append(fps, k.Fingerprint)
	}
	return fps
}

func TestParsePGPKeys(t *testing.T) {
	gh := pgpTestdata(t, "github-cli.asc")
	for _, tc := range []struct {
		name, text string
		want       []string
		version    int
	}{
		{"both keys in one block", gh, []string{ghKey2022, ghKey2026}, 4},
		{"one key in each of two blocks", pgpTestdata(t, "github-cli-2blocks.asc"), []string{ghKey2022, ghKey2026}, 4},
		{"a block repeated", gh + "\n" + gh, []string{ghKey2022, ghKey2026}, 4},
		{"text around the block", "GitHub CLI's keys:\n\n" + gh + "\nfrom https://cli.github.com/packages/githubcli-archive-keyring.gpg\n", []string{ghKey2022, ghKey2026}, 4},
		{"no trailing newline", strings.TrimRight(gh, "\n"), []string{ghKey2022, ghKey2026}, 4},
		{"a v6 key", pgpTestdata(t, "v6.asc"), []string{v6Key}, 6},
	} {
		keys, err := parsePGPKeys(tc.text)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if got := pgpFingerprints(keys); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: fingerprints %q, want %q", tc.name, got, tc.want)
		}
		for _, k := range keys {
			if k.Version != tc.version {
				t.Errorf("%s: %s is version %d", tc.name, k.Fingerprint, k.Version)
			}
			// Packets is the key alone, in binary form.
			entities, err := openpgp.ReadKeyRing(bytes.NewReader(k.Packets))
			if err != nil || len(entities) != 1 || pgpFingerprint(entities[0]) != k.Fingerprint {
				t.Errorf("%s: Packets of %s read back as %d keys, %v", tc.name, k.Fingerprint, len(entities), err)
			}
		}
	}

	entity, err := openpgp.NewEntity("tend test", "", "tend-test@example.com", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
	if err != nil {
		t.Fatal(err)
	}
	private := pgpArmor(t, openpgp.PrivateKeyType, func(w io.Writer) error { return entity.SerializePrivate(w, nil) })
	privateAsPublic := pgpArmor(t, openpgp.PublicKeyType, func(w io.Writer) error { return entity.SerializePrivate(w, nil) })
	binary := pgpBinary(t, gh)
	armoredFile := pgpArmor(t, "PGP ARMORED FILE", func(w io.Writer) error { _, err := w.Write(binary); return err })
	empty := pgpArmor(t, openpgp.PublicKeyType, func(io.Writer) error { return nil })
	notAKey := pgpArmor(t, openpgp.PublicKeyType, func(w io.Writer) error {
		return (&packet.UserId{Id: "x"}).Serialize(w)
	})
	const (
		privateErr = "key holds a private key: give the public key, from gpg --export --armor <key id>"
		armorErr   = "key must be an ASCII-armored public key: export it with gpg --export --armor <key id>"
	)
	for _, tc := range []struct{ name, text, want string }{
		{"a private key", private, privateErr},
		{"a public key, then a private one", gh + private, privateErr},
		{"private key packets in a public key block", privateAsPublic, privateErr},
		{"a binary key", string(binary), armorErr},
		{"gpg --enarmor's armored file", armoredFile, armorErr},
		{"nothing", "", armorErr},
		{"a truncated block", gh[:len(gh)/2], "key: block 1: "},
		{"a truncated second block", gh + gh[:len(gh)/2], "key: block 2: "},
		{"an empty block", empty, "key: block 1 holds no public key"},
		{"only the BEGIN line", pgpPublicBegin, "key: block 1: not valid ASCII armor"},
		{"a block without a key", notAKey, "key: block 1: "},
	} {
		_, err := parsePGPKeys(tc.text)
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%s: err %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestKeyringFingerprints(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, content []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	gh := pgpTestdata(t, "github-cli.asc")
	both := []string{ghKey2022, ghKey2026}
	for _, tc := range []struct {
		name, path string
		want       []string
	}{
		{"one block", filepath.Join("testdata", "pgp", "github-cli.asc"), both},
		{"two blocks", filepath.Join("testdata", "pgp", "github-cli-2blocks.asc"), both},
		{"binary, as gpg --export writes it", write("binary.gpg", pgpBinary(t, gh)), both},
		// A keyring as gpg keeps it, with trust packets, as ostree stores a
		// flatpak remote's keys.
		{"a gpg keyring", filepath.Join("testdata", "pgp", "github-cli.trustedkeys.gpg"), both},
		{"a v6 key", filepath.Join("testdata", "pgp", "v6.asc"), []string{v6Key}},
		{"the same key twice", write("twice.asc", []byte(gh+gh)), both},
		// A readable key beside one that is not is still found.
		{"a broken block beside a good one", write("broken.asc", []byte(gh+"\n"+gh[:len(gh)/2])), both},
	} {
		got, err := keyringFingerprints(tc.path)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %q, %v", tc.name, got, err)
		}
	}
	for name, path := range map[string]string{
		"garbage":  write("garbage.gpg", []byte("not a keyring\x00\x01\x02")),
		"empty":    write("empty.gpg", nil),
		"missing":  filepath.Join(dir, "missing.gpg"),
		"broken":   write("truncated.asc", []byte(gh[:len(gh)/2])),
		"no armor": write("text.asc", []byte("-----BEGIN PGP MESSAGE-----\n")),
	} {
		if got, err := keyringFingerprints(path); err == nil {
			t.Errorf("%s: %q without error", name, got)
		}
	}
}

// tendKey is the test key of tend-2020.asc, which expired on 2020-12-31,
// and of tend-renewed.asc, the same key renewed to never expire.
const tendKey = "F049723C100B02398C702BF2554882DBD0AACFBE"

// TestPGPExpiry reads when a key expires from its newest self-signature.
func TestPGPExpiry(t *testing.T) {
	for _, tc := range []struct {
		file    string
		fps     []string
		expires []string // RFC 3339, "" for never
	}{
		{"github-cli.asc", []string{ghKey2022, ghKey2026}, []string{"2026-09-05T12:43:48Z", ""}},
		{"tend-2020.asc", []string{tendKey}, []string{"2020-12-31T12:00:00Z"}},
		{"tend-renewed.asc", []string{tendKey}, []string{""}},
		{"v6.asc", []string{v6Key}, []string{"2029-01-13T12:53:24Z"}},
	} {
		keys, err := parsePGPKeys(pgpTestdata(t, tc.file))
		if err != nil {
			t.Fatal(err)
		}
		var fps, expires []string
		for _, k := range keys {
			fps = append(fps, k.Fingerprint)
			e := ""
			if !k.Expires.IsZero() {
				e = k.Expires.UTC().Format(time.RFC3339)
			}
			expires = append(expires, e)
		}
		if !reflect.DeepEqual(fps, tc.fps) || !reflect.DeepEqual(expires, tc.expires) {
			t.Errorf("%s: %q expire %q", tc.file, fps, expires)
		}
	}
	keys, err := parsePGPKeys(pgpTestdata(t, "github-cli.asc"))
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, tc := range []struct {
		key  pgpKey
		now  string
		live bool
	}{
		{keys[0], "2026-09-05T12:43:47Z", true},
		{keys[0], "2026-09-05T12:43:48Z", false},
		{keys[1], "2100-01-01T00:00:00Z", true},
	} {
		if got := pgpLive(tc.key, at(tc.now)); got != tc.live {
			t.Errorf("%s at %s: live %v", tc.key.Fingerprint, tc.now, got)
		}
	}
}

// TestReadPGPKeys reads the keys of a host's text, skipping what it cannot
// read, and armors keys back for rpm --import.
func TestReadPGPKeys(t *testing.T) {
	gh := pgpTestdata(t, "github-cli.asc")
	renewed := pgpTestdata(t, "tend-renewed.asc")
	text := "warning: something\n" + gh + "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\nnot base64\n-----END PGP PUBLIC KEY BLOCK-----\n" + renewed + gh[:len(gh)/2]
	keys := readPGPKeys(text)
	if got := pgpFingerprints(keys); !reflect.DeepEqual(got, []string{ghKey2022, ghKey2026, tendKey}) {
		t.Fatalf("keys %q", got)
	}
	if readPGPKeys("") != nil || readPGPKeys("package gpg-pubkey is not installed\n") != nil {
		t.Fatal("keys out of no key")
	}
	armored, err := armorPGPKeys(keys[1:])
	if err != nil {
		t.Fatal(err)
	}
	back, err := parsePGPKeys(string(armored))
	if err != nil || !reflect.DeepEqual(back, keys[1:]) {
		t.Fatalf("armored keys read back as %+v, %v", back, err)
	}
}

// pgpCopies returns the public key of a new key, then the same key with a
// signing subkey added, then that one revoked: three copies of one key, as
// a vendor publishes it over time.
func pgpCopies(t *testing.T) (live, subkey, revoked pgpKey) {
	t.Helper()
	e, err := openpgp.NewEntity("tend test", "", "tend-test@example.com", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
	if err != nil {
		t.Fatal(err)
	}
	public := func() pgpKey {
		t.Helper()
		keys, err := parsePGPKeys(pgpArmor(t, openpgp.PublicKeyType, e.Serialize))
		if err != nil || len(keys) != 1 {
			t.Fatalf("%d keys, %v", len(keys), err)
		}
		return keys[0]
	}
	// The key generated has a subkey: the live copy is the key without it.
	e.Subkeys = nil
	live = public()
	if err := e.AddSigningSubkey(nil); err != nil {
		t.Fatal(err)
	}
	subkey = public()
	if err := e.RevokeKey(packet.KeyCompromised, "test", nil); err != nil {
		t.Fatal(err)
	}
	return live, subkey, public()
}

// TestPGPCoversAndMerge: a copy of a key covers another when it holds all
// of it; merging two copies gives one that covers both and says what the
// newer says: a renewal, a revocation, a new subkey.
func TestPGPCoversAndMerge(t *testing.T) {
	parse := func(text string) pgpKey {
		t.Helper()
		keys, err := parsePGPKeys(text)
		if err != nil || len(keys) != 1 {
			t.Fatalf("%d keys, %v", len(keys), err)
		}
		return keys[0]
	}
	expired, renewed := parse(pgpTestdata(t, "tend-2020.asc")), parse(pgpTestdata(t, "tend-renewed.asc"))
	live, subkey, revoked := pgpCopies(t)
	merge := func(a, b pgpKey) pgpKey {
		t.Helper()
		m, err := mergePGPKeys(a, b)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	entity := func(k pgpKey) *openpgp.Entity {
		t.Helper()
		e, err := openpgp.ReadEntity(packet.NewReader(bytes.NewReader(k.Packets)))
		if err != nil || pgpFingerprint(e) != k.Fingerprint {
			t.Fatalf("Packets of %s read back as %v", k.Fingerprint, err)
		}
		return e
	}

	for _, tc := range []struct {
		name       string
		have, want pgpKey
		covers     bool
	}{
		{"itself", renewed, renewed, true},
		{"the expired copy, the renewed one", expired, renewed, false},
		{"the renewed copy, the expired one", renewed, expired, false},
		{"both merged, the renewed one", merge(expired, renewed), renewed, true},
		{"both merged, the expired one", merge(expired, renewed), expired, true},
		{"without the subkey, with it", live, subkey, false},
		{"with the subkey, without it", subkey, live, true},
		{"unrevoked, revoked", subkey, revoked, false},
		{"revoked, unrevoked", revoked, subkey, true},
		{"without the subkey, revoked", live, revoked, false},
	} {
		if got := pgpCovers(tc.have, tc.want); got != tc.covers {
			t.Errorf("%s: covers %v", tc.name, got)
		}
	}

	// The renewal reaches the merged copy: its newest self-signature
	// never expires.
	m := merge(expired, renewed)
	if !m.Expires.IsZero() || m.Fingerprint != tendKey || m.Version != 4 {
		t.Fatalf("expired and renewed merged: %+v", m)
	}
	if again := merge(m, renewed); !bytes.Equal(again.Packets, m.Packets) {
		t.Fatal("merging a copy already held changed the key")
	}
	entity(m)
	// The revocation and the subkey reach it from the newer copy, in a
	// key rpm and go-crypto read.
	m = merge(live, revoked)
	e := entity(m)
	if !e.Revoked(time.Now()) || len(e.Subkeys) != 1 || !pgpCovers(m, live) || !pgpCovers(m, revoked) {
		t.Fatalf("live and revoked merged: revoked %v, %d subkeys", e.Revoked(time.Now()), len(e.Subkeys))
	}
	// A key the text gives twice is the two copies merged.
	if k := parse(pgpTestdata(t, "tend-2020.asc") + pgpTestdata(t, "tend-renewed.asc")); !bytes.Equal(k.Packets, merge(expired, renewed).Packets) {
		t.Fatal("two copies of a key in the text are not merged")
	}
}
