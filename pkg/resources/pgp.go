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
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// pgpKey is one OpenPGP public key: its primary key's version,
// fingerprint and expiry, and the key in binary form.
type pgpKey struct {
	Version     int    // 4 or 6
	Fingerprint string // uppercase hex: 40 digits for v4, 64 for v6
	// Packets is the transferable public key: its packets as the text holds
	// them, from its primary key to the next key, each with a new-format
	// header and without trust packets. A key the text holds twice has the
	// packets of both copies (mergePGPKeys).
	Packets []byte
	// Expires is when the primary key expires, by its newest self-signature;
	// zero when it never does. Renewing a key moves it, keeping the
	// fingerprint.
	Expires time.Time
}

// OpenPGP packet tags (RFC 9580, 5).
const (
	pgpTagSecretKey     = 5
	pgpTagPublicKey     = 6
	pgpTagTrust         = 12
	pgpTagUserID        = 13
	pgpTagPublicSubkey  = 14
	pgpTagUserAttribute = 17
)

const (
	pgpPublicBegin  = "-----BEGIN PGP PUBLIC KEY BLOCK-----"
	pgpPublicEnd    = "-----END PGP PUBLIC KEY BLOCK-----"
	pgpPrivateBegin = "-----BEGIN PGP PRIVATE KEY BLOCK-----"
)

var errPGPPrivate = errors.New("key holds a private key: give the public key, from gpg --export --armor <key id>")

// parsePGPKeys reads the ASCII-armored public keys in text: every
// "-----BEGIN PGP PUBLIC KEY BLOCK-----" block, each holding one or
// more keys. Text outside the blocks is ignored. Keys are in text order,
// each once: a key the text holds twice has the packets of both copies,
// as gpg and rpm 6 merge them.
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
	for i, block := range blocks {
		raw, err := decodePGPBlock(block)
		if err != nil {
			return nil, fmt.Errorf("key: block %d: %v", i+1, err)
		}
		split, err := splitPGPKeys(raw)
		if err != nil {
			return nil, fmt.Errorf("key: block %d: %v", i+1, err)
		}
		if len(split) == 0 {
			return nil, fmt.Errorf("key: block %d holds no public key", i+1)
		}
		for _, packets := range split {
			k, err := newPGPKey(packets)
			if errors.Is(err, errPGPPrivate) {
				return nil, err
			}
			if err != nil {
				return nil, fmt.Errorf("key: block %d: %v", i+1, err)
			}
			j := slices.IndexFunc(keys, func(o pgpKey) bool { return o.Fingerprint == k.Fingerprint })
			if j < 0 {
				keys = append(keys, k)
				continue
			}
			if keys[j], err = mergePGPKeys(keys[j], k); err != nil {
				return nil, fmt.Errorf("key: block %d: %v", i+1, err)
			}
		}
	}
	return keys, nil
}

// newPGPKey is the pgpKey of a public key's packets.
func newPGPKey(packets []byte) (pgpKey, error) {
	e, err := openpgp.ReadEntity(packet.NewReader(bytes.NewReader(packets)))
	if err != nil {
		return pgpKey{}, err
	}
	if e.PrivateKey != nil {
		return pgpKey{}, errPGPPrivate
	}
	return pgpKey{Version: e.PrimaryKey.Version, Fingerprint: pgpFingerprint(e), Packets: packets, Expires: pgpExpiry(e)}, nil
}

// pgpExpiry is when the primary key of e expires, as the self-signature
// that holds the key's properties says (a v4 key's primary user ID's
// newest, a v6 key's direct-key signature): zero when it never does.
func pgpExpiry(e *openpgp.Entity) time.Time {
	sig, _ := e.PrimarySelfSignature()
	if sig == nil || sig.KeyLifetimeSecs == nil || *sig.KeyLifetimeSecs == 0 {
		return time.Time{}
	}
	return e.PrimaryKey.CreationTime.Add(time.Duration(*sig.KeyLifetimeSecs) * time.Second)
}

// pgpLive reports whether k has not expired at now.
func pgpLive(k pgpKey, now time.Time) bool {
	return k.Expires.IsZero() || now.Before(k.Expires)
}

// readPGPKeys reads the public keys in the armored blocks of text, which
// the host wrote, such as rpm's keyring: unlike parsePGPKeys it skips what
// it cannot read, as keyringFingerprints does. A key in several blocks
// comes once per block.
func readPGPKeys(text string) []pgpKey {
	var keys []pgpKey
	for _, block := range pgpPublicBlocks(text) {
		raw, err := decodePGPBlock(block)
		if err != nil {
			continue
		}
		split, err := splitPGPKeys(raw)
		if err != nil {
			continue
		}
		for _, packets := range split {
			if k, err := newPGPKey(packets); err == nil {
				keys = append(keys, k)
			}
		}
	}
	return keys
}

// pgpCovers reports whether have, a copy of the key want, holds every
// packet of want: all that want says of the key, such as its renewal, its
// revocation or a new subkey, have says too.
func pgpCovers(have, want pgpKey) bool {
	hc, err := pgpComponents(have.Packets)
	if err != nil {
		return false
	}
	wc, err := pgpComponents(want.Packets)
	if err != nil {
		return false
	}
	for _, w := range wc {
		i := slices.IndexFunc(hc, func(h pgpComponent) bool { return bytes.Equal(h.head, w.head) })
		if i < 0 {
			return false
		}
		for _, sig := range w.sigs {
			if !slices.ContainsFunc(hc[i].sigs, func(s []byte) bool { return bytes.Equal(s, sig) }) {
				return false
			}
		}
	}
	return true
}

// mergePGPKeys returns the copy of the key a and b are copies of that
// holds the packets of both, as gpg and rpm 6 merge copies of a key: a's,
// then those only b holds. A signature never leaves a key, so the merged
// copy says what the newer of the two says of each part.
func mergePGPKeys(a, b pgpKey) (pgpKey, error) {
	ac, err := pgpComponents(a.Packets)
	if err != nil {
		return pgpKey{}, err
	}
	bc, err := pgpComponents(b.Packets)
	if err != nil {
		return pgpKey{}, err
	}
	for _, c := range bc {
		i := slices.IndexFunc(ac, func(o pgpComponent) bool { return bytes.Equal(o.head, c.head) })
		if i < 0 {
			ac = append(ac, c)
			continue
		}
		for _, sig := range c.sigs {
			if !slices.ContainsFunc(ac[i].sigs, func(s []byte) bool { return bytes.Equal(s, sig) }) {
				ac[i].sigs = append(ac[i].sigs, sig)
			}
		}
	}
	// The primary key first, then user IDs, user attributes and subkeys,
	// as RFC 9580 orders a key's parts.
	rank := map[uint8]int{pgpTagUserID: 1, pgpTagUserAttribute: 2, pgpTagPublicSubkey: 3}
	slices.SortStableFunc(ac[1:], func(x, y pgpComponent) int { return rank[x.tag] - rank[y.tag] })
	var out bytes.Buffer
	for _, c := range ac {
		out.Write(c.head)
		for _, sig := range c.sigs {
			out.Write(sig)
		}
	}
	return newPGPKey(out.Bytes())
}

// pgpComponent is a part of a key, the packet that starts it (the primary
// key, a user ID, a user attribute or a subkey), with the packets that
// follow it: its signatures. Each packet is serialized, header included.
type pgpComponent struct {
	tag  uint8
	head []byte
	sigs [][]byte
}

// pgpComponents splits a key's packets into its parts, in order.
func pgpComponents(packets []byte) ([]pgpComponent, error) {
	r := packet.NewOpaqueReader(bytes.NewReader(packets))
	var parts []pgpComponent
	for {
		p, err := r.Next()
		if err == io.EOF {
			return parts, nil
		}
		if err != nil {
			return nil, err
		}
		var b bytes.Buffer
		if err := p.Serialize(&b); err != nil {
			return nil, err
		}
		switch p.Tag {
		case pgpTagPublicKey, pgpTagUserID, pgpTagPublicSubkey, pgpTagUserAttribute:
			parts = append(parts, pgpComponent{tag: p.Tag, head: b.Bytes()})
		default:
			if len(parts) == 0 {
				return nil, errors.New("openpgp: the first packet is no key")
			}
			parts[len(parts)-1].sigs = append(parts[len(parts)-1].sigs, b.Bytes())
		}
	}
}

// splitPGPKeys splits binary OpenPGP data into its keys' packets: each
// from its primary key's packet up to the next one. Every packet is written
// again with a new-format header; trust packets, which only keyrings hold,
// are dropped.
func splitPGPKeys(raw []byte) ([][]byte, error) {
	r := packet.NewOpaqueReader(bytes.NewReader(raw))
	var keys [][]byte
	for {
		p, err := r.Next()
		if err == io.EOF {
			return keys, nil
		}
		if err != nil {
			return nil, err
		}
		if p.Tag == pgpTagTrust {
			continue
		}
		if p.Tag == pgpTagPublicKey || p.Tag == pgpTagSecretKey || len(keys) == 0 {
			keys = append(keys, nil)
		}
		var b bytes.Buffer
		if err := p.Serialize(&b); err != nil {
			return nil, err
		}
		keys[len(keys)-1] = append(keys[len(keys)-1], b.Bytes()...)
	}
}

// armorPGPKeys writes each key in an ASCII-armored public key block of
// its own, as rpm --import reads them: rpm numbers the keys of its errors
// by block.
func armorPGPKeys(keys []pgpKey) ([]byte, error) {
	var out bytes.Buffer
	for _, k := range keys {
		w, err := armor.Encode(&out, openpgp.PublicKeyType, nil)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(k.Packets); err != nil {
			return nil, err
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		out.WriteString("\n")
	}
	return out.Bytes(), nil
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

// decodePGPBlock decodes one armored block into its binary content.
func decodePGPBlock(block string) ([]byte, error) {
	b, err := armor.Decode(strings.NewReader(block))
	if err == io.EOF {
		return nil, errors.New("not valid ASCII armor")
	}
	if err != nil {
		return nil, err
	}
	return io.ReadAll(b.Body)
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
	return keyringContentFingerprints(path, content)
}

// keyringContentFingerprints is keyringFingerprints for content already
// read, such as a file read through a home's os.Root; path names it in
// errors.
func keyringContentFingerprints(path string, content []byte) ([]string, error) {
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
