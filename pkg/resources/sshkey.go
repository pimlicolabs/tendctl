package resources

import (
	"encoding/base64"
	"fmt"
	"strings"

	"golang.org/x/crypto/ssh"
)

// parseKey parses a public key as a .pub file writes it, "<type> <base64>
// [comment]", blank-separated, with x/crypto's ssh.ParsePublicKey: what it
// parses is accepted, certificates included (refusing them is each type's
// choice), and the key data's own type must be the written one. blob is
// the key data in canonical base64, the text written to files and
// compared with their lines. The comment is dropped: callers that keep it
// take the text after the data.
func parseKey(text string) (typ, blob string, err error) {
	f := strings.FieldsFunc(text, func(r rune) bool { return r == ' ' || r == '\t' })
	if len(f) < 2 {
		return "", "", fmt.Errorf(`a public key is written "<type> <base64> [comment]"`)
	}
	typ = f[0]
	if typ == ssh.InsecureKeyAlgoDSA {
		return "", "", fmt.Errorf("ssh-dss (DSA) keys are not supported: OpenSSH disables DSA by default, and OpenSSH 10 removed it")
	}
	data, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil {
		return "", "", fmt.Errorf("the key data is not base64: %w", err)
	}
	key, err := ssh.ParsePublicKey(data)
	if err != nil {
		return "", "", fmt.Errorf("invalid %s key: %w", typ, err)
	}
	if key.Type() != typ {
		return "", "", fmt.Errorf("the key data is a %s key, not %s", key.Type(), typ)
	}
	return typ, base64.StdEncoding.EncodeToString(data), nil
}
