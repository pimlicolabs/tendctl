package resources

import (
	"io"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// TestAptRepositoryNormalize: apt_repository's key goes through
// parsePGPKeys, so a binary key, gpg --enarmor's armored file and a private
// key fail with its messages before anything is written.
func TestAptRepositoryNormalize(t *testing.T) {
	gh := pgpTestdata(t, "github-cli.asc")
	entity, err := openpgp.NewEntity("tend test", "", "tend-test@example.com", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
	if err != nil {
		t.Fatal(err)
	}
	binary := pgpBinary(t, gh)
	spec := func(key string) *AptRepositorySpec {
		return &AptRepositorySpec{Name: "github-cli", URL: "https://cli.github.com/packages", Suite: "stable", Key: key}
	}
	if err := spec(gh).Normalize(); err != nil {
		t.Fatalf("github-cli.asc: %v", err)
	}
	for name, tc := range map[string]struct{ key, want string }{
		"binary":        {string(binary), "export it with gpg --export --armor <key id>"},
		"armored file":  {pgpArmor(t, "PGP ARMORED FILE", func(w io.Writer) error { _, err := w.Write(binary); return err }), "export it with gpg --export --armor <key id>"},
		"private":       {pgpArmor(t, openpgp.PrivateKeyType, func(w io.Writer) error { return entity.SerializePrivate(w, nil) }), "key holds a private key"},
		"truncated":     {gh[:len(gh)/2], "key: block 1: "},
		"only a header": {"-----BEGIN PGP PUBLIC KEY BLOCK-----", "key: block 1: not valid ASCII armor"},
	} {
		if err := spec(tc.key).Normalize(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}
