package resources

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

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
