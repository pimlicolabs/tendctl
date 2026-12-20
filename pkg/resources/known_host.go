package resources

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

const (
	// systemKnownHosts is the known_hosts file every user's ssh reads.
	systemKnownHosts = "/etc/ssh/ssh_known_hosts"
	// userKnownHosts is a user's known_hosts file, in their home.
	userKnownHosts = ".ssh/known_hosts"
)

// KnownHostSpec is the keys of some hosts pinned in a known_hosts file.
type KnownHostSpec struct {
	Hosts  []string `hcl:"hosts" json:"hosts" doc:"Names the keys are for, as ssh looks them up: host names, IP addresses, or patterns such as \"*.example.com\"; a \"!\" pattern such as \"!bastion.example.com\" excludes hosts from the others. Without a port: set port. ASCII letters are lowercased, as ssh compares names. Several names share one line; ssh applies \"!\" patterns only to the names on their line, so the names are kept only on lines with exactly these \"!\" patterns."`
	Keys   []string `hcl:"keys" json:"keys" doc:"The public keys, each \"<type> <base64>\" as in a .pub file; a trailing comment is dropped. The file holds exactly these for each name: other keys for the names are removed, and [] removes them all."`
	User   string   `hcl:"user,optional" json:"user,omitempty" doc:"Pin the keys for this user only, in ~/.ssh/known_hosts; ~/.ssh is created when missing. Their home directory must exist. Omit it to pin them for every user, in /etc/ssh/ssh_known_hosts."`
	Port   string   `hcl:"port,optional" json:"port" doc:"The SSH port the names are for, such as 2222: they are written \"[name]:port\" when it is not 22. Default 22."`
	Hash   *bool    `hcl:"hash,optional" json:"hash,omitempty" doc:"Write the names hashed, as ssh's HashKnownHosts does, so the file does not reveal them; false writes them in clear. Omit it to accept either form (new entries are written in clear). Not for patterns or a marker."`
	Marker string   `hcl:"marker,optional" json:"marker,omitempty" doc:"\"cert-authority\": the keys are certificate authorities trusted to sign the hosts' keys. \"revoked\": the keys are never accepted for these hosts. Omit it for the hosts' own keys. Each marker's keys are managed apart."`
}

func (s *KnownHostSpec) Normalize() error {
	if len(s.Hosts) == 0 {
		return errors.New("hosts must list at least one name")
	}
	exclusions := 0
	for i, h := range s.Hosts {
		h = lowerASCII(h)
		if err := checkKnownHostName(h); err != nil {
			return err
		}
		if slices.Contains(s.Hosts[:i], h) {
			return fmt.Errorf("hosts: %q is listed twice", h)
		}
		if negated(h) {
			exclusions++
		}
		s.Hosts[i] = h
	}
	if exclusions == len(s.Hosts) {
		return errors.New(`hosts: every name is a "!" pattern, which excludes hosts but matches none`)
	}
	for _, n := range s.Hosts {
		for _, x := range s.Hosts {
			if !negated(n) && negated(x) && excludes(x[1:], n) {
				return fmt.Errorf("hosts: %q excludes %q: ssh never trusts the keys for a name its own line excludes", x, n)
			}
		}
	}

	switch {
	case s.Port == "":
		s.Port = "22"
	case !digits(s.Port):
		return fmt.Errorf("port %q must be one port from 1 to 65535, such as \"2222\"", s.Port)
	default:
		n, err := strconv.ParseUint(s.Port, 10, 16)
		if err != nil || n == 0 {
			return fmt.Errorf("port %q must be one port from 1 to 65535, such as \"2222\"", s.Port)
		}
		s.Port = strconv.FormatUint(n, 10)
	}

	switch s.Marker {
	case "", "cert-authority", "revoked":
	case "@cert-authority", "@revoked":
		return fmt.Errorf("marker is written without \"@\": %q", s.Marker[1:])
	default:
		return errors.New(`marker must be "cert-authority" or "revoked", or omitted for the hosts' own keys`)
	}

	if s.Keys == nil {
		s.Keys = []string{}
	}
	for i, k := range s.Keys {
		k, err := checkKnownHostKey(k, s.Marker)
		if err != nil {
			return err
		}
		if slices.Contains(s.Keys[:i], k) {
			typ, _, _ := strings.Cut(k, " ")
			return fmt.Errorf("keys: %s key listed twice", typ)
		}
		s.Keys[i] = k
	}

	if s.Hash != nil && *s.Hash {
		if s.Marker != "" {
			return errors.New("hash cannot be true with a marker: ssh-keygen -H leaves marker lines in clear")
		}
		for _, h := range s.Hosts {
			if strings.ContainsAny(h, "*?!") {
				return fmt.Errorf("hash cannot be true with a pattern such as %q: ssh compares a hashed name with a host's name, never as a pattern", h)
			}
		}
	}

	if s.User != "" {
		if err := checkAccountName("user", s.User); err != nil {
			return err
		}
	}
	return nil
}

// checkKnownHostName checks one name of hosts, lowercased: one name or
// pattern, as a known_hosts line holds it, without its port.
func checkKnownHostName(h string) error {
	n := strings.TrimPrefix(h, "!")
	switch {
	case n == "":
		return errors.New("hosts: a name is empty")
	case strings.ContainsFunc(h, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }):
		return fmt.Errorf("hosts: %q holds a blank or a control character", h)
	case strings.ContainsAny(h, ",[]"):
		return fmt.Errorf("hosts: %q: write one name per element, without \"[\" or \"]\"; set port for a port other than 22", h)
	case strings.ContainsAny(h[:1], "#@|"):
		return fmt.Errorf("hosts: %q cannot start with %q, which starts a comment, a marker or a hashed name in known_hosts", h, h[:1])
	}
	if name, port, ok := strings.Cut(n, ":"); ok && !strings.Contains(port, ":") && port != "" && digits(port) && name != "" {
		return fmt.Errorf("hosts: %q: set port = %s instead of writing the port in the name", h, port)
	}
	return nil
}

// checkKnownHostKey checks one element of keys and returns it as
// "<type> <base64>", the comment dropped.
func checkKnownHostKey(text, marker string) (string, error) {
	text = strings.TrimSpace(text)
	if strings.ContainsAny(text, "\n\r") {
		return "", errors.New("keys: a key is one line")
	}
	typ, blob, err := parseKey(text)
	if err != nil {
		// A known_hosts line: names, maybe after a marker, then a key.
		f := strings.FieldsFunc(text, func(r rune) bool { return r == ' ' || r == '\t' })
		skip := 1
		if strings.HasPrefix(text, "@") {
			skip = 2
		}
		if len(f) > skip {
			if _, _, kerr := parseKey(strings.Join(f[skip:], " ")); kerr == nil {
				return "", errors.New("keys: this is a known_hosts line: put its names in hosts and its key in keys")
			}
		}
		return "", fmt.Errorf("keys: %w", err)
	}
	if strings.Contains(typ, "-cert-") && marker != "revoked" {
		return "", errors.New(`keys: a certificate can only be revoked (marker = "revoked"); pin the key of the CA that signs it with marker = "cert-authority"`)
	}
	return typ + " " + blob, nil
}

// names are the hosts as the file writes them: "[name]:port" when port is
// not 22, the "!" of a negated pattern in front.
func (s *KnownHostSpec) names() []string {
	out := make([]string, len(s.Hosts))
	for i, h := range s.Hosts {
		out[i] = knownHostName(h, s.Port)
	}
	return out
}

// excludes reports whether the ssh pattern p, a "!" pattern without its
// "!", matches every host the name n matches, so that ssh, which skips a
// line for a host one of its "!" patterns matches, never trusts the line's
// keys for n. For a name without "*" or "?" it is ssh's match_pattern: "*"
// matches any run of characters, "?" one. For a pattern it is true only
// where that is certain: p's "*" must take n's "*", and p's "?" or "*" n's
// "?".
func excludes(p, n string) bool {
	// m[j]: p[i:] covers n[j:], for i from the end of p.
	m := make([]bool, len(n)+1)
	m[len(n)] = true
	for i := len(p) - 1; i >= 0; i-- {
		next := m
		m = make([]bool, len(n)+1)
		for j := len(n); j >= 0; j-- {
			switch {
			case p[i] == '*':
				m[j] = next[j] || j < len(n) && m[j+1]
			case j == len(n):
			case p[i] == '?':
				m[j] = n[j] != '*' && next[j+1]
			default:
				m[j] = p[i] == n[j] && next[j+1]
			}
		}
	}
	return m[0]
}

// knownHostName is host as a known_hosts file writes it for port.
func knownHostName(host, port string) string {
	if port == "22" {
		return host
	}
	if n, ok := strings.CutPrefix(host, "!"); ok {
		return "![" + n + "]:" + port
	}
	return "[" + host + "]:" + port
}

// rule is what the spec manages in the file.
func (s *KnownHostSpec) rule() knownHostRule {
	r := knownHostRule{Names: s.names(), Marker: s.Marker, Hash: s.Hash}
	for _, k := range s.Keys {
		typ, b64, _ := strings.Cut(k, " ")
		blob, _ := base64.StdEncoding.DecodeString(b64)
		r.Keys = append(r.Keys, knownHostKey{Type: typ, Blob: blob})
	}
	return r
}

type knownHostObserved struct {
	// Entries: for each name but the "!" patterns, every key the file
	// holds for it under the marker, "<name>[,<!pattern>...][ (hashed)]
	// <type> SHA256:<fingerprint>", with the "!" patterns of its line,
	// which ssh applies to it; sorted, a pair held twice listed twice.
	// " (hashed)" only when hash is set. Never null.
	Entries []string `json:"entries"`
}

type knownHostData struct {
	// Original: every line that held an entry for the names under the
	// marker when tend took the resource on, with its index before tend's
	// edit and the text of the line before it.
	Original []origLine `json:"original,omitempty"`
	// CreatedFile and CreatedDir: tend created the file and ~/.ssh, now or
	// before (they carried its mark, markCreated). Kept here as well, since
	// ssh-keygen -R, or a sed -i, writes a new file without the mark; a
	// removal that leaves them marks them again for the next resource.
	CreatedFile bool `json:"created_file,omitempty"`
	CreatedDir  bool `json:"created_dir,omitempty"`
}

type knownHostImpl struct{}

// KnownHost pins host keys in a known_hosts file.
var KnownHost = resource.Define[KnownHostSpec, knownHostObserved, knownHostData]("known_host",
	"Host keys pinned in a known_hosts file: /etc/ssh/ssh_known_hosts, which every user's ssh reads, or a user's ~/.ssh/known_hosts. After an apply the file holds exactly these keys for each of these names, under the marker: other keys for them are removed, a name is taken off a line it shares with other names, and the rest of the file is left alone. Removing it deletes what tend added, and the file and ~/.ssh if tend created them and they are left empty, and puts back the lines it changed.",
	false, knownHostImpl{})

func (knownHostImpl) ID(s *KnownHostSpec) string {
	id := strings.Join(slices.Sorted(slices.Values(s.names())), ",")
	if s.Marker != "" {
		id = "@" + s.Marker + " " + id
	}
	if s.User != "" {
		id += " (user " + s.User + ")"
	}
	return id
}

func (knownHostImpl) Read(c *resource.Ctx, s *KnownHostSpec) (knownHostObserved, bool, error) {
	content, err := s.read(c)
	if err != nil {
		return knownHostObserved{}, false, err
	}
	o := knownHostObserved{Entries: knownHostEntries(content, s.rule())}
	// keys = [] is the names' keys' absence: it always exists.
	return o, len(o.Entries) > 0 || len(s.Keys) == 0, nil
}

// read reads the file. Missing, or for a user or home that does not exist
// yet: no content.
func (s *KnownHostSpec) read(c *resource.Ctx) ([]byte, error) {
	if s.User == "" {
		content, _, err := readText(systemKnownHosts)
		return content, err
	}
	a, ok, err := lookupAccount(c, s.User)
	if err != nil || !ok {
		return nil, err
	}
	r, ok, err := openHome(a)
	if err != nil || !ok {
		return nil, err
	}
	defer r.Close()
	content, _, err := readFileIn(r, userKnownHosts)
	return content, err
}

func (knownHostImpl) Desired(c *resource.Ctx, s *KnownHostSpec) (knownHostObserved, error) {
	r := s.rule()
	hashed := r.Hash != nil && *r.Hash
	negations := r.negations()
	entries := []string{}
	for _, n := range r.Names {
		if negated(n) {
			continue
		}
		for _, k := range r.Keys {
			entries = append(entries, knownHostEntry(n, negations, hashed, k.Type, k.Blob))
		}
	}
	slices.Sort(entries)
	return knownHostObserved{Entries: entries}, nil
}

func (knownHostImpl) Create(c *resource.Ctx, s *KnownHostSpec, _ *knownHostObserved) (knownHostData, error) {
	return s.converge(c)
}

// Update converges the file again. The undo data stays as Create recorded
// it: entries dropped now, such as keys ssh learned, are drift.
func (knownHostImpl) Update(c *resource.Ctx, s *KnownHostSpec, _ knownHostObserved, _ knownHostData) error {
	_, err := s.converge(c)
	return err
}

// sshClientMissing is the error for a host without /etc/ssh.
var sshClientMissing = fmt.Errorf("%s is not installed: install it first, with apt_package %q (Debian family) or dnf_package %q (RHEL family) in depends_on", "the ssh client", "openssh-client", "openssh-clients")

// converge makes the file hold the spec's keys, and returns the lines it
// changed and whether tend created the file and ~/.ssh. keys = [] makes
// nothing: without a user, a home, /etc/ssh or the file, there is nothing
// to remove.
func (s *KnownHostSpec) converge(c *resource.Ctx) (knownHostData, error) {
	var d knownHostData
	rule := s.rule()
	edit := func(old []byte) ([]byte, error) {
		out, orig := convergeKnownHosts(old, rule)
		d.Original = orig
		return out, nil
	}
	if s.User == "" {
		var create *idMeta
		if len(s.Keys) == 0 {
			_, exists, err := readText(systemKnownHosts)
			if err != nil || !exists {
				return knownHostData{}, err
			}
		} else {
			fi, err := os.Stat(filepath.Dir(systemKnownHosts))
			if errors.Is(err, fs.ErrNotExist) || err == nil && !fi.IsDir() {
				return knownHostData{}, sshClientMissing
			}
			if err != nil {
				return knownHostData{}, err
			}
			create = &idMeta{UID: 0, GID: 0, Mode: 0o644}
		}
		created, err := editFile(systemKnownHosts, create, "", edit)
		if err != nil {
			return knownHostData{}, err
		}
		d.CreatedFile, err = madeByTend(systemKnownHosts, created)
		return d, err
	}

	a, ok, err := lookupAccount(c, s.User)
	if err != nil {
		return knownHostData{}, err
	}
	if !ok {
		if len(s.Keys) == 0 {
			return d, nil
		}
		return knownHostData{}, fmt.Errorf("user %s does not exist", s.User)
	}
	r, ok, err := openHome(a)
	if err != nil {
		return knownHostData{}, err
	}
	if !ok {
		if len(s.Keys) == 0 {
			return d, nil
		}
		return knownHostData{}, fmt.Errorf("home directory %s of %s does not exist: create it first, with a directory resource in depends_on", a.Home, s.User)
	}
	defer r.Close()
	if len(s.Keys) == 0 {
		_, exists, err := readFileIn(r, userKnownHosts)
		if err != nil || !exists {
			return knownHostData{}, err
		}
		if _, err := editFileIn(r, userKnownHosts, nil, edit); err != nil {
			return knownHostData{}, err
		}
		return d, nil
	}
	createdDir, err := ensureSSHDir(r, a)
	if err != nil {
		return knownHostData{}, err
	}
	created, err := editFileIn(r, userKnownHosts, &idMeta{UID: a.UID, GID: a.GID, Mode: 0o644}, edit)
	if err != nil {
		// A failed Create leaves nothing: editFileIn leaves no file.
		if createdDir {
			if rerr := r.Remove(".ssh"); rerr != nil {
				err = errors.Join(err, rerr)
			}
		}
		return knownHostData{}, err
	}
	if d.CreatedDir, err = madeIn(r, ".ssh", createdDir); err != nil {
		return knownHostData{}, err
	}
	d.CreatedFile, err = madeIn(r, userKnownHosts, created)
	return d, err
}

// Delete puts back the lines Create changed, and removes the entries for
// the names, from the undo data alone: the entries are part of a file
// others own, and after a delete-first replace the ownership can be
// wrong. The file and ~/.ssh go when they are left empty and tend created
// them, as the undo data or their mark says, unless a resource that stays
// in the config keeps them (staying), such as the one replacing this one.
func (knownHostImpl) Delete(c *resource.Ctx, s *KnownHostSpec, _ state.Ownership, d knownHostData) error {
	rule := s.rule()
	emptied := false
	restore := func(drop bool) func(old []byte) ([]byte, error) {
		return func(old []byte) ([]byte, error) {
			out := restoreKnownHosts(old, rule, d.Original)
			// Deleted rather than written.
			if drop && len(out) == 0 {
				emptied = true
				return old, nil
			}
			return out, nil
		}
	}
	if s.User == "" {
		if _, err := os.Stat(systemKnownHosts); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		drop := false
		if !slices.ContainsFunc(followLinks(systemKnownHosts), func(p string) bool { return staying(c, p) }) {
			var err error
			if drop, err = madeByTend(systemKnownHosts, d.CreatedFile); err != nil {
				return err
			}
		}
		if _, err := editFile(systemKnownHosts, nil, "", restore(drop)); err != nil {
			return err
		}
		if emptied {
			return removeFile(systemKnownHosts)
		}
		if d.CreatedFile {
			return remark(os.OpenFile(systemKnownHosts, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0))
		}
		return nil
	}

	a, ok, err := lookupAccount(c, s.User)
	if err != nil || !ok {
		return err
	}
	r, ok, err := openHome(a)
	if err != nil || !ok {
		return err
	}
	defer r.Close()
	_, exists, err := readFileIn(r, userKnownHosts)
	if err != nil {
		return err
	}
	if exists {
		drop := false
		if !staying(c, filepath.Join(r.Name(), userKnownHosts)) {
			if drop, err = madeIn(r, userKnownHosts, d.CreatedFile); err != nil {
				return err
			}
		}
		if _, err := editFileIn(r, userKnownHosts, nil, restore(drop)); err != nil {
			return err
		}
		switch {
		case emptied:
			if err := r.Remove(userKnownHosts); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		case d.CreatedFile:
			if err := remark(openNoFollowIn(r, userKnownHosts)); err != nil {
				return err
			}
		}
	}
	// ~/.ssh goes when empty: another resource's file, or the user's own,
	// keeps it, as does a resource that stays and manages a path in it.
	drop := false
	if dir := filepath.Join(r.Name(), ".ssh"); !staying(c, dir) && !stayingUnder(c, dir) {
		if drop, err = madeIn(r, ".ssh", d.CreatedDir); err != nil {
			return err
		}
	}
	if drop {
		err := r.Remove(".ssh")
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if !errors.Is(err, syscall.ENOTEMPTY) {
			return err
		}
	}
	if d.CreatedDir {
		return remark(openNoFollowIn(r, ".ssh"))
	}
	return nil
}

// remark gives f, a regular file or directory the undo data says tend
// created, tend's mark again (markCreated): ssh-keygen -R and sed -i put a
// new file, without it, in place of the one tend made. The resource that
// takes it on next, such as the one replacing this one, then knows that
// tend made it. f is opened without following a link at its last
// component (O_NOFOLLOW, or openNoFollowIn in a home), as tend never
// creates one: nothing there, or a link, is left alone, and so is what a
// link leads to.
func remark(f *os.File, err error) error {
	if unreached(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() && !fi.IsDir() {
		return nil
	}
	return markCreated(f)
}

// unreached reports whether err, from opening a path without following a
// link at its last component, says that nothing tend could have made is
// there: nothing, a link (ELOOP), no directory on the way (ENOTDIR), a
// socket (ENXIO), or, in a home, a link on the way that leads out of it.
func unreached(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENXIO) || escapes(err)
}

// madeByTend reports whether path is a regular file or a directory, not a
// link, that tend created: made says so, as undo data or a write just
// now, or else the mark does (createdByTend).
func madeByTend(path string, made bool) (bool, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() && !fi.IsDir() {
		return false, nil
	}
	if made {
		return true, nil
	}
	return createdByTend(path)
}

// madeIn is madeByTend for name in the home r. The directories on the way
// are resolved inside the home as editFileIn resolves them, so the file
// tend wrote behind a linked ~/.ssh (dotfiles) is the one it made; a link
// at name itself is not followed (openNoFollowIn): a link at ~/.ssh or
// ~/.ssh/known_hosts is never tend's, nor is what it leads to. The mark is
// read from the descriptor.
func madeIn(r *os.Root, name string, made bool) (bool, error) {
	f, err := openNoFollowIn(r, name)
	if unreached(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() && !fi.IsDir() {
		return false, nil
	}
	if made {
		return true, nil
	}
	return fdCreatedByTend(f)
}

// ManagedPaths keeps the file from a directory that purges: the system
// file under every name a symlink gives it, or ~/.ssh and the user's file.
// A user who does not exist yet, or whose home is no absolute path, has
// none yet.
func (knownHostImpl) ManagedPaths(c *resource.Ctx, s *KnownHostSpec) ([]string, error) {
	if s.User == "" {
		return followLinks(systemKnownHosts), nil
	}
	a, ok, err := lookupAccount(c, s.User)
	if err != nil || !ok || !filepath.IsAbs(a.Home) {
		return nil, err
	}
	return []string{filepath.Join(a.Home, ".ssh"), filepath.Join(a.Home, userKnownHosts)}, nil
}

// DeleteBeforeReplace: a new set of names usually shares names with the
// old one, whose entries the new resource must not take as originals.
func (knownHostImpl) DeleteBeforeReplace() {}

// knownHostKey is a public key: its type and its data.
type knownHostKey struct {
	Type string
	Blob []byte
}

// knownHostRule is what a known_host manages in a file: the entries for
// Names, as written, on lines with Marker, and the keys they must have.
type knownHostRule struct {
	// Names are the names as written, in the spec's order, "!" patterns
	// included. Those have no entries: they belong on the lines of the
	// others, where ssh applies them.
	Names  []string
	Marker string
	Keys   []knownHostKey
	// Hash: nil accepts both forms and adds entries in clear; true wants
	// them hashed, false in clear.
	Hash *bool
}

// negated reports whether e, a name or an element of a hosts field, is a
// "!" pattern.
func negated(e string) bool { return strings.HasPrefix(e, "!") }

// negations are r's "!" patterns, sorted.
func (r knownHostRule) negations() []string {
	var out []string
	for _, n := range r.Names {
		if negated(n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// lowerASCII is s with its ASCII letters lowercased, as ssh lowercases
// names: other letters stay, so U+212A (KELVIN SIGN) is no "k".
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// knownHostKeyType is the key type OpenSSH reads a known_hosts line's
// type field as: a signature algorithm's name stands for its key's type,
// any other name for itself (checked on OpenSSH 8.0 and 10.0; short names
// such as "RSA" are refused).
func knownHostKeyType(name string) string {
	switch name {
	case "rsa-sha2-256", "rsa-sha2-512":
		return "ssh-rsa"
	case "rsa-sha2-256-cert-v01@openssh.com", "rsa-sha2-512-cert-v01@openssh.com":
		return "ssh-rsa-cert-v01@openssh.com"
	case "webauthn-sk-ecdsa-sha2-nistp256@openssh.com":
		return "sk-ecdsa-sha2-nistp256@openssh.com"
	}
	return name
}

// knownHostLine is a known_hosts line as OpenSSH reads it.
type knownHostLine struct {
	marker     string // "", "cert-authority" or "revoked"
	hosts      string // the hosts field
	start, end int    // the hosts field's place in the line
	typ        string // the key's type, from its data
	blob       []byte
}

// parseKnownHostLine reads line, with or without its line break, as
// OpenSSH's hostfile.c does. ok is false for a line that holds no key:
// blank, a comment, an unknown or repeated marker, a line that ends before
// its key, a key whose data is not base64 or whose type is not the one the
// type field names (knownHostKeyType). A marker ends at the line's first
// space, or at its first tab when it has no space, as check_markers ends
// it: "@cert-authority<TAB>names key" is no marker. The key is checked
// only that far, as sshkey_read starts: a stale key of a type tend
// refuses, such as ssh-dss, still counts.
func parseKnownHostLine(line string) (l knownHostLine, ok bool) {
	text := lineText(line)
	i := 0
	blanks := func() {
		for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
			i++
		}
	}
	field := func() string {
		j := i
		for i < len(text) && text[i] != ' ' && text[i] != '\t' {
			i++
		}
		return text[j:i]
	}
	blanks()
	if i == len(text) || text[i] == '#' {
		return l, false
	}
	if text[i] == '@' {
		end := strings.IndexByte(text[i:], ' ')
		if end < 0 {
			end = strings.IndexByte(text[i:], '\t')
		}
		if end < 0 {
			return l, false
		}
		switch text[i : i+end] {
		case "@cert-authority":
			l.marker = "cert-authority"
		case "@revoked":
			l.marker = "revoked"
		default:
			return l, false
		}
		i += end
		blanks()
		if i == len(text) || text[i] == '@' {
			return l, false
		}
	}
	l.start = i
	l.hosts = field()
	l.end = i
	blanks()
	if i == len(text) || text[i] == '#' {
		return l, false
	}
	typ := field()
	blanks()
	if i == len(text) {
		return l, false
	}
	blob, err := base64.StdEncoding.DecodeString(field())
	if err != nil || len(blob) < 4 {
		return l, false
	}
	n := binary.BigEndian.Uint32(blob)
	if uint64(n) > uint64(len(blob)-4) {
		return l, false
	}
	l.typ = knownHostKeyType(string(blob[4 : 4+n]))
	if knownHostKeyType(typ) != l.typ {
		return l, false
	}
	l.blob = blob
	return l, true
}

// elements are the entries of the hosts field: one hashed name, or the
// names and patterns between its commas.
func (l knownHostLine) elements() []string {
	if strings.HasPrefix(l.hosts, "|") {
		return []string{l.hosts}
	}
	return strings.Split(l.hosts, ",")
}

// negations are the "!" patterns of l's hosts field, lowercased as ssh
// compares them, sorted, each once. A hashed name has none.
func (l knownHostLine) negations() []string {
	var out []string
	for _, e := range l.elements() {
		if negated(e) {
			out = append(out, lowerASCII(e))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// withHosts is line with its hosts field replaced by elems.
func (l knownHostLine) withHosts(line string, elems []string) string {
	return line[:l.start] + strings.Join(elems, ",") + line[l.end:]
}

// matchesHosts reports whether elems hold a name that can match a host:
// one that is neither a "!" pattern nor empty. A line without one is dead
// to ssh, and goes.
func matchesHosts(elems []string) bool {
	return slices.ContainsFunc(elems, func(e string) bool { return e != "" && !negated(e) })
}

// match returns the index in r.Names of the name element e is an entry
// for, or -1: a hashed name whose HMAC-SHA1 with its salt is the name's,
// or a name equal to it but for the case of ASCII letters, as ssh compares
// them. "!" patterns are never matched: they have no entries.
func (r knownHostRule) match(e string) int {
	if strings.HasPrefix(e, "|") {
		salt, sum, ok := parseHashedName(e)
		if !ok {
			return -1
		}
		for i, n := range r.Names {
			if !negated(n) && hmac.Equal(hashName(salt, n), sum) {
				return i
			}
		}
		return -1
	}
	e = lowerASCII(e)
	for i, n := range r.Names {
		if !negated(n) && e == n {
			return i
		}
	}
	return -1
}

// fits reports whether the "!" patterns of l are exactly r's: ssh applies
// a line's "!" patterns to every name on it, so r's names count only on
// such a line.
func (r knownHostRule) fits(l knownHostLine) bool {
	return slices.Equal(l.negations(), r.negations())
}

// parseHashedName reads a hashed name, "|1|<salt>|<hash>" with 20 bytes
// each in base64, as ssh-keygen -H writes it. Anything else, such as a
// hashed name followed by others after a comma, which ssh never matches,
// is not one.
func parseHashedName(e string) (salt, sum []byte, ok bool) {
	rest, ok := strings.CutPrefix(e, "|1|")
	if !ok {
		return nil, nil, false
	}
	s, h, ok := strings.Cut(rest, "|")
	if !ok {
		return nil, nil, false
	}
	salt, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(salt) != sha1.Size {
		return nil, nil, false
	}
	sum, err = base64.StdEncoding.DecodeString(h)
	if err != nil || len(sum) != sha1.Size {
		return nil, nil, false
	}
	return salt, sum, true
}

// hashName is the HMAC-SHA1 of name with salt as the key, as ssh hashes
// names.
func hashName(salt []byte, name string) []byte {
	m := hmac.New(sha1.New, salt)
	m.Write([]byte(name))
	return m.Sum(nil)
}

// hashedName is name hashed with a new random salt.
func hashedName(name string) string {
	salt := make([]byte, sha1.Size)
	rand.Read(salt)
	return "|1|" + base64.StdEncoding.EncodeToString(salt) + "|" + base64.StdEncoding.EncodeToString(hashName(salt, name))
}

// knownHostEntry is an entry as Entries shows it: the name, with the "!"
// patterns of its line.
func knownHostEntry(name string, negations []string, hashed bool, typ string, blob []byte) string {
	for _, n := range negations {
		name += "," + n
	}
	if hashed {
		name += " (hashed)"
	}
	sum := sha256.Sum256(blob)
	return name + " " + typ + " SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// knownHostEntries lists the entries content holds for r's names under its
// marker, sorted; never nil.
func knownHostEntries(content []byte, r knownHostRule) []string {
	entries := []string{}
	for _, line := range splitLines(content) {
		l, ok := parseKnownHostLine(line)
		if !ok || l.marker != r.Marker {
			continue
		}
		for _, e := range l.elements() {
			if n := r.match(e); n >= 0 {
				entries = append(entries, knownHostEntry(r.Names[n], l.negations(), r.Hash != nil && strings.HasPrefix(e, "|"), l.typ, l.blob))
			}
		}
	}
	slices.Sort(entries)
	return entries
}

// wants reports whether r keeps the entry e, for one of its names, on a
// line with the key data blob: the key is one of r's, and e's form fits
// Hash.
func (r knownHostRule) wants(e string, blob []byte) bool {
	if !slices.ContainsFunc(r.Keys, func(k knownHostKey) bool { return string(k.Blob) == string(blob) }) {
		return false
	}
	return r.Hash == nil || *r.Hash == strings.HasPrefix(e, "|")
}

// convergeKnownHosts makes content hold exactly r's keys for r's names
// under r's marker, and returns every line that held an entry for the
// names before, as it was. On those lines, an entry for a name stays when
// its key is one of r's, its form fits, the line's "!" patterns are
// exactly r's (fits) and the pair has not stayed on an earlier line; the
// others are dropped. A line left without a name that can match a host
// goes; a line keeping others changes only its hosts field, and keeps its
// "!" patterns, which apply to them too. The missing pairs are appended,
// in clear one line per key with its missing names and all of r's "!"
// patterns, hashed one line per key and name. Converging twice equals
// converging once.
func convergeKnownHosts(content []byte, r knownHostRule) ([]byte, []origLine) {
	type pair struct {
		name int
		blob string
	}
	stayed := map[pair]bool{}
	lines := splitLines(content)
	var out []string
	var orig []origLine
	for i, line := range lines {
		l, ok := parseKnownHostLine(line)
		if !ok || l.marker != r.Marker {
			out = append(out, line)
			continue
		}
		fits := r.fits(l)
		var kept []string
		matched, dropped := false, false
		for _, e := range l.elements() {
			n := r.match(e)
			if n < 0 {
				kept = append(kept, e)
				continue
			}
			matched = true
			p := pair{n, string(l.blob)}
			if fits && r.wants(e, l.blob) && !stayed[p] {
				stayed[p] = true
				kept = append(kept, e)
				continue
			}
			dropped = true
		}
		if !matched {
			out = append(out, line)
			continue
		}
		o := origLine{Index: i, Text: []byte(line)}
		if i > 0 {
			o.Prev = []byte(lineText(lines[i-1]))
		}
		orig = append(orig, o)
		switch {
		case !matchesHosts(kept):
		case dropped:
			out = append(out, l.withHosts(line, kept))
		default:
			out = append(out, line)
		}
	}

	var add []string
	marker := ""
	if r.Marker != "" {
		marker = "@" + r.Marker + " "
	}
	for _, k := range r.Keys {
		key := k.Type + " " + base64.StdEncoding.EncodeToString(k.Blob) + "\n"
		var names, missing []string
		for n, name := range r.Names {
			switch {
			case negated(name):
				names = append(names, name)
			case !stayed[pair{n, string(k.Blob)}]:
				names = append(names, name)
				missing = append(missing, name)
			}
		}
		switch {
		case len(missing) == 0:
		case r.Hash != nil && *r.Hash:
			// hash = true takes no pattern, so no "!" pattern either.
			for _, name := range missing {
				add = append(add, hashedName(name)+" "+key)
			}
		default:
			add = append(add, marker+strings.Join(names, ",")+" "+key)
		}
	}
	if len(add) > 0 && len(out) > 0 && lineEnding(out[len(out)-1]) == "" {
		out[len(out)-1] += "\n"
	}
	out = append(out, add...)
	return []byte(strings.Join(out, "")), orig
}

// keepOnLine is line, one of r's marker's, with only the elements of its
// hosts field that keep reports true for: "" when none of them can match
// a host. ok is false, and line is returned as is, when line holds no
// entry for r's names.
func (r knownHostRule) keepOnLine(line string, keep func(e string) bool) (string, bool) {
	l, ok := parseKnownHostLine(line)
	if !ok || l.marker != r.Marker || !slices.ContainsFunc(l.elements(), func(e string) bool { return r.match(e) >= 0 }) {
		return line, false
	}
	var kept []string
	for _, e := range l.elements() {
		if keep(e) {
			kept = append(kept, e)
		}
	}
	if !matchesHosts(kept) {
		return "", true
	}
	return l.withHosts(line, kept), true
}

// stripKnownHost is line without its entries for r's names under r's
// marker: "" when no name that can match a host is left. ok is false when
// line holds none.
func stripKnownHost(line string, r knownHostRule) (stripped string, ok bool) {
	return r.keepOnLine(line, func(e string) bool { return r.match(e) < 0 })
}

// ownKnownHost is line with only its entries for r's names and its "!"
// patterns, which apply to them.
func ownKnownHost(line string, r knownHostRule) string {
	own, _ := r.keepOnLine(line, func(e string) bool { return r.match(e) >= 0 || negated(e) })
	return own
}

// restoreKnownHosts undoes convergeKnownHosts with the lines it returned.
// Every entry for r's names under r's marker goes first: tend's, and those
// others added since. Then each original, in order, comes back. One that
// shares its line with other names replaces that line, stripped as above,
// the one nearest where it is expected; when that line is gone, because
// another resource or a person took the other names off it or deleted it,
// only the original's own entries come back, so names others manage keep
// what they hold now. One alone on its line, or whose stripped line is
// gone, goes back after the line with its Prev text nearest where that is
// expected, or at its index when no line has that text. Where it is
// expected is its index, moved by as much as the last original placed
// moved: lines others added or deleted above shift them all. An original
// without a line break that lands before another line gets one, and so
// does a last line before a line is inserted after it. Every other byte
// stays. Restoring twice equals restoring once.
func restoreKnownHosts(content []byte, r knownHostRule, original []origLine) []byte {
	var lines []string
	for _, line := range splitLines(content) {
		if s, ok := stripKnownHost(line, r); !ok {
			lines = append(lines, line)
		} else if s != "" {
			lines = append(lines, s)
		}
	}
	shift := 0
	for _, o := range original {
		text := string(o.Text)
		at := o.Index + shift
		if s, _ := stripKnownHost(text, r); s != "" {
			if i := nearestLine(lines, lineText(s), at); i >= 0 {
				if i < len(lines)-1 && lineEnding(text) == "" {
					text += "\n"
				}
				lines[i] = text
				shift = i - o.Index
				continue
			}
			text = ownKnownHost(text, r)
		}
		i := min(max(at, 0), len(lines))
		if o.Index > 0 {
			if p := nearestLine(lines, string(o.Prev), at-1); p >= 0 {
				i = p + 1
			}
		}
		if i < len(lines) && lineEnding(text) == "" {
			text += "\n"
		}
		if i == len(lines) && i > 0 && lineEnding(lines[i-1]) == "" {
			lines[i-1] += "\n"
		}
		lines = slices.Insert(lines, i, text)
		shift = i - o.Index
	}
	return []byte(strings.Join(lines, ""))
}

// nearestLine is the index of the line whose text is text nearest to at,
// the earlier of two as near, or -1.
func nearestLine(lines []string, text string, at int) int {
	best := -1
	for i, l := range lines {
		if lineText(l) == text && (best < 0 || abs(i-at) < abs(best-at)) {
			best = i
		}
	}
	return best
}
