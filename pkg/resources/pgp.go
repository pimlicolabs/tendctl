package resources

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// pgpKey is one OpenPGP public key: its primary key's version and
// fingerprint, and the key in binary form.
type pgpKey struct {
	Version     int    // 4 or 6
	Fingerprint string // uppercase hex: 40 digits for v4, 64 for v6
	Packets     []byte // the transferable public key, as Entity.Serialize writes it
}

const (
	pgpPublicBegin  = "-----BEGIN PGP PUBLIC KEY BLOCK-----"
	pgpPublicEnd    = "-----END PGP PUBLIC KEY BLOCK-----"
	pgpPrivateBegin = "-----BEGIN PGP PRIVATE KEY BLOCK-----"
)

var errPGPPrivate = errors.New("key holds a private key: give the public key, from gpg --export --armor <key id>")

// parsePGPKeys reads the ASCII-armored public keys in text: every
// "-----BEGIN PGP PUBLIC KEY BLOCK-----" block, each holding one or
// more keys. Text outside the blocks is ignored. Keys are deduplicated by
// fingerprint, the first kept, in text order.
//
// It is strict: a key it cannot read fails, naming its block, rather than
// being skipped as openpgp.ReadKeyRing would skip it. Every key a type
// hands to rpm, apt or flatpak must be one it tracks by fingerprint, or
// removing the resource would leave it trusted. The errors name the
// attribute key, every caller's name for it.
func parsePGPKeys(text string) ([]pgpKey, error) {
	if strings.Contains(text, pgpPrivateBegin) {
		return nil, errPGPPrivate
	}
	blocks := pgpPublicBlocks(text)
	if len(blocks) == 0 {
		// A binary key, or gpg --enarmor's "PGP ARMORED FILE", which rpm and
		// apt cannot use.
		return nil, errors.New("key must be an ASCII-armored public key: export it with gpg --export --armor <key id>")
	}
	var keys []pgpKey
	seen := map[string]bool{}
	for i, block := range blocks {
		entities, err := readPGPBlock(block)
		if err != nil {
			return nil, fmt.Errorf("key: block %d: %v", i+1, err)
		}
		if len(entities) == 0 {
			return nil, fmt.Errorf("key: block %d holds no public key", i+1)
		}
		for _, e := range entities {
			if e.PrivateKey != nil {
				return nil, errPGPPrivate
			}
			fp := pgpFingerprint(e)
			if seen[fp] {
				continue
			}
			seen[fp] = true
			var packets bytes.Buffer
			if err := e.Serialize(&packets); err != nil {
				return nil, fmt.Errorf("key: block %d: %v", i+1, err)
			}
			keys = append(keys, pgpKey{Version: e.PrimaryKey.Version, Fingerprint: fp, Packets: packets.Bytes()})
		}
	}
	return keys, nil
}

// pgpPublicBlocks splits out of text each public key block, from its BEGIN
// line through its END line, or through the end of text when it has none.
func pgpPublicBlocks(text string) []string {
	var blocks []string
	for {
		i := strings.Index(text, pgpPublicBegin)
		if i < 0 {
			return blocks
		}
		text = text[i:]
		end := strings.Index(text, pgpPublicEnd)
		if end < 0 {
			return append(blocks, text)
		}
		end += len(pgpPublicEnd)
		blocks = append(blocks, text[:end]+"\n")
		text = text[end:]
	}
}

// readPGPBlock decodes one armored block and reads every key in it.
func readPGPBlock(block string) ([]*openpgp.Entity, error) {
	b, err := armor.Decode(strings.NewReader(block))
	if err == io.EOF {
		return nil, errors.New("not valid ASCII armor")
	}
	if err != nil {
		return nil, err
	}
	packets := packet.NewReader(b.Body)
	var entities []*openpgp.Entity
	for {
		e, err := openpgp.ReadEntity(packets)
		if err == io.EOF {
			return entities, nil
		}
		if err != nil {
			return nil, err
		}
		entities = append(entities, e)
	}
}

// pgpFingerprint is the primary key's fingerprint in uppercase hex.
func pgpFingerprint(e *openpgp.Entity) string {
	return strings.ToUpper(hex.EncodeToString(e.PrimaryKey.Fingerprint))
}

// keyringFingerprints returns the primary-key fingerprints of the public
// keys in the file at path, armored (any number of blocks) or binary (a
// keyring, as gpg --export and flatpak write, trust packets included),
// uppercase hex, sorted.
//
// Unlike parsePGPKeys it reads what it can, as openpgp.ReadKeyRing does:
// the file is the host's, and a key it cannot read among others it can
// should not hide those. An unreadable file, or one without a public key it
// can read, is an error.
func keyringFingerprints(path string) ([]string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fps []string
	var failed error
	read := func(r io.Reader) {
		entities, err := openpgp.ReadKeyRing(r)
		if err != nil {
			failed = err
		}
		for _, e := range entities {
			fps = append(fps, pgpFingerprint(e))
		}
	}
	if bytes.Contains(content, []byte(pgpPublicBegin)) {
		for _, block := range pgpPublicBlocks(string(content)) {
			b, err := armor.Decode(strings.NewReader(block))
			if err != nil {
				failed = err
				continue
			}
			read(b.Body)
		}
	} else {
		read(bytes.NewReader(content))
	}
	if len(fps) == 0 {
		if failed != nil {
			return nil, fmt.Errorf("%s: %w", path, failed)
		}
		return nil, fmt.Errorf("%s holds no OpenPGP public key", path)
	}
	slices.Sort(fps)
	return slices.Compact(fps), nil
}
