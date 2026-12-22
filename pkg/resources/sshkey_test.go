package resources

import (
	"crypto/rsa"
	"encoding/base64"
	"math/big"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// Public keys made with ssh-keygen (OpenSSH 9.6), and the sk keys of
// x/crypto's test data; the fingerprints are ssh-keygen -lf's.
const (
	testEd25519   = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIIcBZLkUtWYH/wAfDxSV4KVs6zaBcYhCyhoZR8isnTnq"
	testECDSA256  = "ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBD4GxnD5FsUhip6c2c4NPd+nz272WUh4SPyUiRXs4dIxWNY3BKnJUvwP5elba2e6pLQTIE0gpFFa9xa9LApDCXM="
	testECDSA384  = "ecdsa-sha2-nistp384 AAAAE2VjZHNhLXNoYTItbmlzdHAzODQAAAAIbmlzdHAzODQAAABhBEy4kb9dQFl07xn9lvOTE1NgpZ0yxawf+Y6aBgu2SuaDXXjlMCoRF9sZDaPmnrFN8Z/+/e+b+eO8cG812GuaeagtRMyAibjLxCDN9geUnUvwirkGwSG570kMrVuV42MAjA=="
	testECDSA521  = "ecdsa-sha2-nistp521 AAAAE2VjZHNhLXNoYTItbmlzdHA1MjEAAAAIbmlzdHA1MjEAAACFBACG+Gu1wZyrQHIOZS4rIjmVJNmAdD0o0BF8WD/DLwv7c3Tupg3I4soY8z9vlYGHLFzdVGGj8whUHD2u4HPsDntVhAC+/GXjO6tYwQJQq04irV+zz/WLN+TchSd+uDnxg9MW1R8WZOQ9Pmj8Yk4UrMZQDAloTN5uacTIRUn36vPf2El5Tg=="
	testRSA       = "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQCpqZ3rSAnPobCbSis1Ezou4A0Gjsfm7I9VLC3fbWUtZ/coEM/f1z7OoHUvrPOhr7xTs8x995QEFS1fvkW6zam/0isQDQghVB7vBzatzg7uU5VInS+22KWvAewzs0WBOj5kJcCkT01GmEvv/XRLZQlHRbTT3KsLE9g2Mvw7/LJbqU2ngS+nAStsB68tuU7ClklvemMp25qY23y8O5Hn4KUBEwR4HOzaWKHp/4dSXXN6SWHJc1XLm42webaiQ9Y5NuVpPy1ezHxIBTjmWzbljKoSbGwSiLrgbgozccerU7ZXzBxqi6RToA5hOPNaMQP8nun5swd3gWDfUxA4sIfsjqQx"
	testSKECDSA   = "sk-ecdsa-sha2-nistp256@openssh.com AAAAInNrLWVjZHNhLXNoYTItbmlzdHAyNTZAb3BlbnNzaC5jb20AAAAIbmlzdHAyNTYAAABBBGRNqlFgED/pf4zXz8IzqA6CALNwYcwgd4MQDmIS1GOtn1SySFObiuyJaOlpqkV5FeEifhxfIC2ejKKtNyO4CysAAAAEc3NoOg=="
	testSKEd25519 = "sk-ssh-ed25519@openssh.com AAAAGnNrLXNzaC1lZDI1NTE5QG9wZW5zc2guY29tAAAAIJjzc2a20RjCvN/0ibH6UpGuN9F9hDvD7x182bOesNhHAAAABHNzaDo="
	// testEd25519 signed by another ed25519 key, for user tester.
	testEd25519Cert = "ssh-ed25519-cert-v01@openssh.com AAAAIHNzaC1lZDI1NTE5LWNlcnQtdjAxQG9wZW5zc2guY29tAAAAICgxujbIhCx1KE57TVoDs7pGGBTHDexdY3JfpLeGiwuVAAAAIIcBZLkUtWYH/wAfDxSV4KVs6zaBcYhCyhoZR8isnTnqAAAAAAAAAAAAAAABAAAACXVzZXItY2VydAAAAAoAAAAGdGVzdGVyAAAAAAAAAAD//////////wAAAAAAAACCAAAAFXBlcm1pdC1YMTEtZm9yd2FyZGluZwAAAAAAAAAXcGVybWl0LWFnZW50LWZvcndhcmRpbmcAAAAAAAAAFnBlcm1pdC1wb3J0LWZvcndhcmRpbmcAAAAAAAAACnBlcm1pdC1wdHkAAAAAAAAADnBlcm1pdC11c2VyLXJjAAAAAAAAAAAAAAAzAAAAC3NzaC1lZDI1NTE5AAAAIPQIHEATDebY4gsDT4LcbcILmnOPEm3/mRcBRJWD8apsAAAAUwAAAAtzc2gtZWQyNTUxOQAAAEC9XjQG/Cy0B9eATlgyvGm+6pXY9leu6nlV48eYhDAkDOtjLWLe7B2nXCPFGDMaHCYB8o1xBsqgMPcbov27toYF"
)

// testRSAKey is an ssh-rsa public key whose modulus has the given bits:
// 2^(bits-1)+1, no real key, but one that parsers read like any other.
func testRSAKey(bits int) string {
	n := new(big.Int).Lsh(big.NewInt(1), uint(bits-1))
	pub, err := ssh.NewPublicKey(&rsa.PublicKey{N: n.Or(n, big.NewInt(1)), E: 65537})
	if err != nil {
		panic(err)
	}
	return pub.Type() + " " + base64.StdEncoding.EncodeToString(pub.Marshal())
}

var (
	testRSA768  = testRSAKey(768)
	testRSA1024 = testRSAKey(1024)
)

func TestParseKey(t *testing.T) {
	fields := func(key string) (string, string) {
		typ, blob, _ := strings.Cut(key, " ")
		return typ, blob
	}
	for _, tc := range []struct {
		text, typ, blob, fingerprint string
	}{
		{testEd25519 + " alice@example", "", "", "SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis"},
		{testEd25519, "", "", "SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis"},
		{"  " + strings.Replace(testEd25519, " ", "\t", 1) + " \t two  words \t", "", "", "SHA256:rvImtSndnVNL49HhqE6rvz4RcQgahHH/uWeZuo7rWis"},
		{testECDSA256 + " e256", "", "", "SHA256:mWiWzfAkSUKYPbSZfcgnHQgDx5WOrFEjQU4Q152MKP0"},
		{testECDSA384, "", "", "SHA256:tO8kP0VAFbh06eEWdIYHmfwKjdlca97pulk0fgSwyOQ"},
		{testECDSA521, "", "", "SHA256:vRmDJRMpwGPMX6BmXozl7jJF0vvJW97g8ECCijpdM8w"},
		{testRSA + " rsa key", "", "", "SHA256:HG029ORyZxHci97Mx4FIKm4kB54IlWzBfJiBSG60gJM"},
		{testSKECDSA + " user@host", "", "", "SHA256:zlbSN9Lz00OgX5vaw8pJEJZ2g0fmNvZCEuDUU7jMkTY"},
		{testSKEd25519 + " user@host", "", "", "SHA256:DHjX6VrEP/o3SrJoKklwB2G3WlCxTaPABrpKBH6ZmQw"},
		// The smallest and largest RSA keys OpenSSH reads.
		{testRSA1024, "", "", "SHA256:TmSdNd3srqMNoW9o0wUlDDpp95ZqXdroNK3QuD6eWjI"},
		{testRSAKey(16384), "", "", "SHA256:R79tKCrT82fagTFW5iOxVjaGA3yjEpHnc4enARbBJns"},
		{rsaCert(t, testRSA, testEd25519), "", "", ""},
		{testEd25519Cert + " alice@example", "", "", ""},
		// Set padding bits decode to the same data: blob is the canonical
		// text.
		{strings.TrimSuffix(testECDSA256, "CXM=") + "CXN=", "ecdsa-sha2-nistp256", strings.TrimPrefix(testECDSA256, "ecdsa-sha2-nistp256 "), ""},
	} {
		wantTyp, wantBlob := tc.typ, tc.blob
		if wantTyp == "" {
			wantTyp, wantBlob = fields(strings.Join(strings.Fields(tc.text)[:2], " "))
		}
		typ, blob, err := parseKey(tc.text)
		if err != nil || typ != wantTyp || blob != wantBlob {
			t.Errorf("%q: %q %q, %v", tc.text, typ, blob, err)
			continue
		}
		if tc.fingerprint == "" {
			continue
		}
		data, _ := base64.StdEncoding.DecodeString(blob)
		key, err := ssh.ParsePublicKey(data)
		if err != nil || ssh.FingerprintSHA256(key) != tc.fingerprint {
			t.Errorf("%q: fingerprint %v, want %s", tc.text, err, tc.fingerprint)
		}
	}

	_, edBlob := fields(testEd25519)
	_, rsaBlob := fields(testRSA)
	edData, _ := base64.StdEncoding.DecodeString(edBlob)
	unknown := base64.StdEncoding.EncodeToString(ssh.Marshal(struct{ Name, Key string }{"ssh-foo", "x"}))
	for text, want := range map[string]string{
		"":            `a public key is written "<type> <base64> [comment]"`,
		"   ":         `a public key is written "<type> <base64> [comment]"`,
		"ssh-ed25519": `a public key is written "<type> <base64> [comment]"`,
		"ssh-dss AAAAB3NzaC1kc3MAAAACAAEAAAACAAEAAAACAAEAAAACAAE= old": "ssh-dss (DSA) keys are not supported: OpenSSH disables DSA by default, and OpenSSH 10 removed it",
		"ssh-ed25519 not*base64":     "the key data is not base64: ",
		"ssh-ed25519 " + edBlob[:52]: "invalid ssh-ed25519 key: ssh: short read",
		"ssh-ed25519 " + base64.StdEncoding.EncodeToString(append(edData, 0)) + " junk": "invalid ssh-ed25519 key: ssh: trailing junk in public key",
		"ssh-foo " + unknown:                         "invalid ssh-foo key: ssh: unknown key algorithm",
		"rsa-sha2-512 " + rsaBlob:                    "the key data is a ssh-rsa key, not rsa-sha2-512",
		"ssh-rsa " + edBlob + " x":                   "the key data is a ssh-ed25519 key, not ssh-rsa",
		"no-pty " + testEd25519:                      "the key data is not base64: ",
		`from="10.0.0.1" ` + testRSA:                 "the key data is not base64: ",
		"ssh-ed25519-cert-v01@openssh.com " + edBlob: "the key data is a ssh-ed25519 key, not ssh-ed25519-cert-v01@openssh.com",
		// RSA moduli OpenSSH does not read: ssh-keygen -l calls each "not a
		// public key file" on OpenSSH 8.0 to 10.6.
		testRSA768 + " small":               "invalid ssh-rsa key: its modulus has 768 bits: OpenSSH reads RSA keys of 1024 bits or more",
		testRSAKey(1023):                    "invalid ssh-rsa key: its modulus has 1023 bits",
		testRSAKey(16385):                   "invalid ssh-rsa key: ssh: rsa modulus too large", // x/crypto's own bound
		rsaCert(t, testRSA768, testEd25519): "invalid ssh-rsa-cert-v01@openssh.com key: its modulus has 768 bits",
		rsaCert(t, testEd25519, testRSA768): "invalid ssh-ed25519-cert-v01@openssh.com key: its modulus has 768 bits",
	} {
		typ, blob, err := parseKey(text)
		if err == nil || !strings.HasPrefix(err.Error(), want) || typ != "" || blob != "" {
			t.Errorf("%q: %q %q, error %v, want %q", text, typ, blob, err, want)
		}
	}
}

// rsaCert is a user certificate on key, as a .pub file writes it, signed
// by ca with a blank signature, which parsers do not check.
func rsaCert(t *testing.T, key, ca string) string {
	t.Helper()
	parse := func(text string) ssh.PublicKey {
		_, b64, _ := strings.Cut(text, " ")
		data, _ := base64.StdEncoding.DecodeString(b64)
		k, err := ssh.ParsePublicKey(data)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	c := &ssh.Certificate{
		Key: parse(key), CertType: ssh.UserCert, ValidBefore: ssh.CertTimeInfinity,
		SignatureKey: parse(ca), Signature: &ssh.Signature{Format: "x", Blob: make([]byte, 64)},
	}
	return c.Type() + " " + base64.StdEncoding.EncodeToString(c.Marshal())
}
