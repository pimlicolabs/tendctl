package resources

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// AuthorizedKeySpec is a public key in a user's ~/.ssh/authorized_keys.
type AuthorizedKeySpec struct {
	User    string   `hcl:"user" json:"user" doc:"User whose ~/.ssh/authorized_keys holds the key. The home directory comes from the passwd database and must exist when the key is added."`
	Key     string   `hcl:"key" json:"key" doc:"The public key as a .pub file holds it, which file() reads: type, base64 data and an optional comment. The comment is written with the key. On EL9, EL10 and Fedora, sshd refuses RSA keys under 2048 bits by default."`
	Options []string `hcl:"options,optional" json:"options,omitempty" doc:"Key options, applied by sshd in order, each written as in authorized_keys, such as \"restrict\", \"from=\\\"10.0.0.0/8\\\"\" or \"command=\\\"/usr/local/bin/backup\\\"\". Default none."`
	Absent  bool     `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure the key is in no line of the user's authorized_keys: tend deletes those lines, and again if they come back. The plan fails when that takes the last key that logs in root or the user tend connects as. Excludes options."`

	// typ, blob and comment are Key's parts, and fingerprint is its
	// SHA256 fingerprint, set by Normalize.
	typ, blob, comment, fingerprint string
}

// authorizedKeysName is the file, in the user's home, that holds the keys:
// AuthorizedKeysFile on every supported distribution.
const authorizedKeysName = ".ssh/authorized_keys"

func (s *AuthorizedKeySpec) Normalize() error {
	if err := checkAccountName("user", s.User); err != nil {
		return err
	}
	// file() keeps the final newline.
	key := strings.TrimSpace(s.Key)
	switch {
	case key == "":
		return errors.New(`key: empty; set it to a public key, such as file("alice.pub")`)
	case strings.ContainsAny(key, "\r\n"):
		return errors.New("key: one key per resource: use for_each")
	}
	typ, blob, err := parseKey(key)
	if err != nil {
		if _, rest, ok := cutKeyOptions(key); ok {
			if _, _, err := parseKey(rest); err == nil {
				return errors.New("key: put options in options")
			}
		}
		return fmt.Errorf("key: %w", err)
	}
	if strings.Contains(typ, "-cert-") {
		return errors.New(`key: authorize a certificate's CA with options = ["cert-authority"]`)
	}
	_, rest := cutKeyField(key)
	_, rest = cutKeyField(rest)
	s.typ, s.blob, s.comment = typ, blob, strings.Trim(rest, keyBlanks)
	s.Key = keyText(nil, typ, blob, s.comment)
	data, _ := base64.StdEncoding.DecodeString(blob)
	pub, err := ssh.ParsePublicKey(data)
	if err != nil {
		return fmt.Errorf("key: %w", err) // parseKey parsed it
	}
	s.fingerprint = ssh.FingerprintSHA256(pub)

	if s.Absent && len(s.Options) > 0 {
		return errors.New("absent excludes options")
	}
	if err := checkKeyOptions(s.Options); err != nil {
		return fmt.Errorf("options: %w", err)
	}
	if len(s.Options) == 0 {
		s.Options = nil
	}
	return nil
}

// keyBlanks are what sshd skips between the fields of a line.
const keyBlanks = " \t"

// cutKeyField returns the first blank-separated field of s, leading keyBlanks
// skipped, and what follows it.
func cutKeyField(s string) (field, rest string) {
	s = strings.TrimLeft(s, keyBlanks)
	if i := strings.IndexAny(s, keyBlanks); i >= 0 {
		return s[:i], s[i:]
	}
	return s, ""
}

// cutKeyOptions splits a line, leading keyBlanks skipped, after its options, as
// sshd's sshkey_advance_past_options does: they run to the first blank
// outside double quotes, with \" escaped. rest has the keyBlanks after them
// skipped. ok is false when a quote is not closed.
func cutKeyOptions(s string) (opts, rest string, ok bool) {
	s = strings.TrimLeft(s, keyBlanks)
	quoted := false
	i := 0
	for ; i < len(s) && (quoted || (s[i] != ' ' && s[i] != '\t')); i++ {
		if s[i] == '\\' && i+1 < len(s) && s[i+1] == '"' {
			i++
		} else if s[i] == '"' {
			quoted = !quoted
		}
	}
	if quoted {
		return "", "", false
	}
	return s[:i], strings.TrimLeft(s[i:], keyBlanks), true
}

// splitKeyOptions splits options, as written in a line, on the commas outside
// double quotes.
func splitKeyOptions(opts string) []string {
	out := []string{}
	quoted := false
	start := 0
	for i := 0; i < len(opts); i++ {
		switch {
		case opts[i] == '\\' && i+1 < len(opts) && opts[i+1] == '"':
			i++
		case opts[i] == '"':
			quoted = !quoted
		case opts[i] == ',' && !quoted:
			out = append(out, opts[start:i])
			start = i + 1
		}
	}
	return append(out, opts[start:])
}

// keyFlags are sshd's key options without a value, and keyNegatable those
// of them that also take a "no-" form.
var (
	keyFlags     = []string{"restrict", "cert-authority"}
	keyNegatable = []string{"agent-forwarding", "port-forwarding", "x11-forwarding", "pty", "user-rc", "touch-required", "verify-required"}
	// keyValued are the options written name="value"; keyOnce those sshd
	// refuses twice on one line.
	keyValued = []string{"command", "environment", "expiry-time", "from", "permitlisten", "permitopen", "principals", "tunnel"}
	keyOnce   = []string{"command", "from", "principals"}
)

// checkKeyOptions checks a key's options as sshd reads them: each with
// checkKeyOption, then principals, which sshd's auth_authorise_keyopts
// takes only beside cert-authority: on any other line it denies every
// login ("principals on non-CA key").
func checkKeyOptions(options []string) error {
	once := map[string]bool{}
	ca := false
	for _, o := range options {
		if err := checkKeyOption(o, once); err != nil {
			return err
		}
		ca = ca || strings.EqualFold(o, "cert-authority")
	}
	if once["principals"] && !ca {
		return errors.New("principals needs cert-authority: sshd refuses principals on a key that is not a CA")
	}
	return nil
}

// checkKeyOption checks one key option as sshd parses it: a name, case
// insensitive, alone or with a value in double quotes that holds " only as
// \" and that nothing follows. once holds the lowercased names already
// seen among keyOnce.
func checkKeyOption(o string, once map[string]bool) error {
	switch {
	case o == "":
		return errors.New("an option is empty")
	case strings.ContainsAny(o, "\n\r\x00"):
		return fmt.Errorf("%q must be one line, without NUL", o)
	}
	if opts, rest, ok := cutKeyOptions(o); ok && rest == "" && len(splitKeyOptions(opts)) > 1 {
		return fmt.Errorf("%q holds several options: write one per element", o)
	}
	name, value, valued := strings.Cut(o, "=")
	lower := strings.ToLower(name)
	flag := slices.Contains(keyFlags, lower) || slices.Contains(keyNegatable, strings.TrimPrefix(lower, "no-"))
	switch {
	case flag && valued:
		return fmt.Errorf("%s takes no value", name)
	case flag:
		return nil
	case !slices.Contains(keyValued, lower):
		return fmt.Errorf("unknown option %q", o)
	case !valued:
		return fmt.Errorf(`%s needs a value: %s="..."`, name, name)
	case !strings.HasPrefix(value, `"`):
		return fmt.Errorf(`the value of %s must be in double quotes: %s="..."`, name, name)
	}
	end := -1
	for i := 1; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) && value[i+1] == '"' {
			i++
		} else if value[i] == '"' {
			end = i
			break
		}
	}
	switch {
	case end < 0:
		return fmt.Errorf("%q has no closing quote", o)
	case end != len(value)-1:
		return fmt.Errorf(`%q: text after the closing quote; write a " inside the value as \"`, o)
	}
	if err := checkKeyOptionValue(lower, strings.ReplaceAll(value[1:end], `\"`, `"`)); err != nil {
		return fmt.Errorf("%q: %w", o, err)
	}
	if slices.Contains(keyOnce, lower) {
		if once[lower] {
			return fmt.Errorf("%s is set twice: sshd refuses the key", lower)
		}
		once[lower] = true
	}
	return nil
}

// envOption is the start of environment's value that sshd takes: a name of
// letters, digits and _, then =.
var envOption = regexp.MustCompile(`^[A-Za-z0-9_]+=`)

// checkKeyOptionValue checks the value of the valued option name, without
// its quotes, as sshd does. sshauthopt_parse refuses the whole line for a
// bad environment, expiry-time, permitlisten, permitopen or tunnel, and a
// bad from fails every login with the key ("invalid from criteria"), so
// either way the key logs nobody in. command and principals take any text.
func checkKeyOptionValue(name, v string) error {
	switch name {
	case "environment":
		if !envOption.MatchString(v) {
			return errors.New("the value must be NAME=value, the name made of letters, digits and _")
		}
	case "expiry-time":
		return checkExpiryTime(v)
	case "from":
		return checkFrom(v)
	case "permitlisten":
		if !strings.Contains(v, ":") {
			v = "*:" + v // a port alone listens on every address
		}
		if !permitValid(v) {
			return errors.New(`the value must be a port or host:port, the port a number from 1 to 65535 or *, an IPv6 address in brackets, such as "[::1]:8080"`)
		}
	case "permitopen":
		if !permitValid(v) {
			return errors.New(`the value must be host:port, the port a number from 1 to 65535 or *, an IPv6 address in brackets, such as "[::1]:5432"`)
		}
	case "tunnel":
		// sshd's a2tun: "any" or a tun device number up to SSH_TUNID_MAX.
		if n, err := strconv.ParseUint(v, 10, 32); !strings.EqualFold(v, "any") && (err != nil || n > 0x7ffffffd) {
			return errors.New(`the value must be a tun device number from 0 to 2147483645, or "any"`)
		}
	}
	return nil
}

// checkExpiryTime checks expiry-time's value: what sshd's
// parse_absolute_time takes on every supported OpenSSH, a date and time
// that exist, from 1970 on, in the host's time zone. OpenSSH 8.9 and
// older refuse a Z or UTC suffix, which later versions take for UTC.
func checkExpiryTime(v string) error {
	if l := strings.ToLower(v); strings.HasSuffix(l, "z") || strings.HasSuffix(l, "utc") {
		return errors.New("OpenSSH 8.9 and older (Ubuntu 22.04, EL8) refuse a Z or UTC suffix: write the time in the host's time zone")
	}
	layout, ok := map[int]string{8: "20060102", 12: "200601021504", 14: "20060102150405"}[len(v)]
	if ok && strings.Trim(v, "0123456789") == "" {
		if t, err := time.Parse(layout, v); err == nil && t.Year() >= 1970 {
			return nil
		}
	}
	return errors.New("the value must be a date and time from 1970 on, in the host's time zone, written YYYYMMDD, YYYYMMDDHHMM or YYYYMMDDHHMMSS")
}

// checkFrom checks from's comma-separated patterns, each optionally
// negated with !, as sshd's addr_match_list does: an empty pattern fails
// every login, and so does an address (numericHost) with a mask that is
// not a number of bits it has, or that leaves host bits set. Other
// patterns are host names or wildcards, which sshd matches as text; so
// are patterns of 64 bytes or more, which addr_pton_cidr does not read.
// A mask that is not plain digits is refused: depending on the version,
// sshd reads "/+8" as /8 or matches it as text, and "/8x" never matches.
func checkFrom(v string) error {
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimPrefix(p, "!")
		if p == "" {
			return errors.New("a pattern is empty")
		}
		a, bits, hasMask := strings.Cut(p, "/")
		addr, ok := numericHost(a)
		if !ok || !hasMask || len(p) >= 64 {
			continue
		}
		n, err := strconv.Atoi(bits)
		switch {
		case err != nil || strings.Trim(bits, "0123456789") != "":
			return fmt.Errorf("%s: the mask must be a number of bits", p)
		case n > addr.BitLen():
			return fmt.Errorf("%s: the mask is longer than %d bits", p, addr.BitLen())
		}
		// A netip.Prefix holds no zone.
		if network := netip.PrefixFrom(addr, n).Masked().Addr().WithZone(addr.Zone()); network != addr {
			return fmt.Errorf("%s has host bits set: write %s/%d", p, network, n)
		}
	}
	return nil
}

// numericHost reads an address as sshd's addr_pton does, through glibc's
// getaddrinfo with AI_NUMERICHOST: IPv4 in any form inet_aton takes
// (inetAton), else IPv6, with a zone or without. A zone glibc cannot
// resolve makes the pattern text for sshd, but Normalize cannot know the
// host's interfaces, so every zone is taken as resolved.
func numericHost(s string) (netip.Addr, bool) {
	if a, ok := inetAton(s); ok {
		return a, true
	}
	a, err := netip.ParseAddr(s)
	return a, err == nil
}

// inetAton reads s whole as glibc's inet_aton does: one to four parts
// separated by dots, each a C number (cNumber), the last filling the bytes
// left. So 127.1 is 127.0.0.1, 10.1 is 10.0.0.1, 010.0.0.1 is 8.0.0.1 and
// 0x7f.0.0.1 is 127.0.0.1.
func inetAton(s string) (netip.Addr, bool) {
	parts := strings.Split(s, ".")
	if len(parts) > 4 {
		return netip.Addr{}, false
	}
	var v uint64
	for i, p := range parts {
		n, ok := cNumber(p)
		last := i == len(parts)-1
		switch {
		case !ok || !last && n > 0xff || last && n > 1<<(8*(4-i))-1:
			return netip.Addr{}, false
		case last:
			v |= n
		default:
			v |= n << (8 * (3 - i))
		}
	}
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}), true
}

// cNumber reads s whole as C's strtoul does with base 0, as inet_aton
// calls it, starting with a digit: 0x or 0X then hex digits, 0 then octal
// digits, else decimal; at most 2^32-1.
func cNumber(s string) (uint64, bool) {
	base := 10
	switch {
	case len(s) > 2 && (s[:2] == "0x" || s[:2] == "0X"):
		base, s = 16, s[2:]
	case len(s) > 1 && s[0] == '0':
		base, s = 8, s[1:]
	}
	// ParseUint takes no sign, blank or _ with an explicit base.
	n, err := strconv.ParseUint(s, base, 32)
	return n, err == nil
}

// permitValid reports whether sshd's handle_permit takes v, a permitopen
// value or a permitlisten one with its host: hpdelim2 splits it at the
// first : or / (after the brackets of an IPv6 address), and the port is a
// number from 1 to 65535 or *. Port names from /etc/services are refused:
// OpenSSH 8.9 and older do not look them up, and minimal hosts lack the
// file.
func permitValid(v string) bool {
	i := strings.IndexAny(v, ":/")
	if strings.HasPrefix(v, "[") {
		if i = strings.Index(v, "]") + 1; i == 0 || i == len(v) || (v[i] != ':' && v[i] != '/') {
			return false
		}
	}
	if i < 0 || i >= 1025 { // NI_MAXHOST
		return false
	}
	port := v[i+1:]
	n, err := strconv.ParseUint(port, 10, 16)
	return port == "*" || err == nil && n > 0
}

// keyText is an authorized_keys line: options comma-joined, type, data
// and comment.
func keyText(options []string, typ, blob, comment string) string {
	line := typ + " " + blob
	if len(options) > 0 {
		line = strings.Join(options, ",") + " " + line
	}
	if comment != "" {
		line += " " + comment
	}
	return line
}

// keyLine is a line of authorized_keys that holds a key, as sshd reads it.
type keyLine struct {
	// options as written, never nil; comment the text after the data,
	// without the keyBlanks around it.
	options []string
	comment string
}

// keyTypeAliases are the other names sshd reads before a key's data, by
// the key's own type: sshkey_read takes the name of any of its
// implementations of that type (sshkey.c's keyimpls), which include
// signature algorithms. Short names (ED25519) are not among them.
var keyTypeAliases = map[string][]string{
	ssh.KeyAlgoRSA:        {ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512},
	ssh.KeyAlgoSKECDSA256: {"webauthn-sk-ecdsa-sha2-nistp256@openssh.com"},
}

// parseKeyLine reads text, a line without its line break and one \r, as
// sshd does for a client offering the key whose type is typ and whose data
// is blob, and reports whether the line holds that key. Empty and comment
// lines hold none. sshd first reads the line as type and data; when that
// is not the key, it skips options, which run to the first blank outside
// double quotes, and reads type and data again. The type is typ or one of
// its keyTypeAliases. A line whose quotes are not closed holds no key, and
// a line whose blob is in its options, or follows options without a type,
// holds none either.
func parseKeyLine(text, typ, blob string) (keyLine, bool) {
	s := strings.TrimLeft(text, keyBlanks)
	if s == "" || s[0] == '#' {
		return keyLine{}, false
	}
	isKey := func(fields string) (comment string, ok bool) {
		t, rest := cutKeyField(fields)
		data, rest := cutKeyField(rest)
		ok = data == blob && (t == typ || slices.Contains(keyTypeAliases[typ], t))
		return strings.Trim(rest, keyBlanks), ok
	}
	if comment, ok := isKey(s); ok {
		return keyLine{options: []string{}, comment: comment}, true
	}
	opts, rest, ok := cutKeyOptions(s)
	if !ok {
		return keyLine{}, false
	}
	if comment, ok := isKey(rest); ok {
		return keyLine{options: splitKeyOptions(opts), comment: comment}, true
	}
	return keyLine{}, false
}

// holds is the lineRule's Match for the spec's key.
func (s *AuthorizedKeySpec) holds(text string) bool {
	_, ok := parseKeyLine(text, s.typ, s.blob)
	return ok
}

// converge is content with the key on one line, at the end when no line
// held it, or on none when absent. current is what an update starts from,
// or nil: what it has as the spec wants it stays as content has it, which
// can differ (resource.Impl's Update).
func (s *AuthorizedKeySpec) converge(content []byte, current *authorizedKeyObserved) []byte {
	r := lineRule{Match: s.holds}
	if !s.Absent {
		want := s.want(content, current)
		r.Want = &want
		if current != nil && current.Lines == 1 {
			// Only the first line is the resource's; there may be others.
			first := true
			r.Match = func(text string) bool {
				ok := first && s.holds(text)
				first = first && !ok
				return ok
			}
		}
	}
	out, _ := convergeLines(content, r)
	return out
}

// remove is content without the lines holding the key.
func (s *AuthorizedKeySpec) remove(content []byte) []byte {
	out, _ := convergeLines(content, lineRule{Match: s.holds})
	return out
}

// keyLogin is a way to log in that a line of authorized_keys gives: with the
// key whose data is blob, or, on a line with cert-authority, only with a
// certificate that this key signed.
type keyLogin struct {
	blob string
	ca   bool
}

// logins returns the ways to log in that the lines of content give, whichever
// keys they hold: each that gives a shell, without a forced command, such as
// cloud images put on root's keys to turn root logins away.
func logins(content []byte) []keyLogin {
	var out []keyLogin
	for _, l := range splitLines(content) {
		text := strings.TrimLeft(lineText(l), keyBlanks)
		if strings.HasPrefix(text, "#") {
			continue
		}
		if blob, ok := readsAsKey(text); ok {
			out = append(out, keyLogin{blob: blob})
			continue
		}
		opts, rest, ok := cutKeyOptions(text)
		if !ok {
			continue
		}
		options := splitKeyOptions(opts)
		if blob, ok := readsAsKey(rest); ok && !forcesCommand(options) {
			ca := slices.ContainsFunc(options, func(o string) bool { return strings.EqualFold(o, "cert-authority") })
			out = append(out, keyLogin{blob, ca})
		}
	}
	return out
}

// forcesCommand reports whether options have sshd run a command in place of the
// shell.
func forcesCommand(options []string) bool {
	return slices.ContainsFunc(options, func(o string) bool {
		return strings.HasPrefix(strings.ToLower(o), "command=")
	})
}

// readsAsKey reports whether fields starts with a key's type, or another
// name sshd takes for it (keyTypeAliases), and its data, which it returns.
func readsAsKey(fields string) (data string, ok bool) {
	typ, rest := cutKeyField(fields)
	data, _ = cutKeyField(rest)
	for own, aliases := range keyTypeAliases {
		if slices.Contains(aliases, typ) {
			typ = own
		}
	}
	_, _, err := parseKey(typ + " " + data)
	return data, err == nil
}

// want is the line the spec keeps in content: the first line holding the
// key as it is, spacing and type name included, when its options and
// comment are the wanted ones; else the line written anew. The wanted ones
// are the spec's, but those current already has equal stay the line's.
func (s *AuthorizedKeySpec) want(content []byte, current *authorizedKeyObserved) string {
	options, comment := s.options(), s.comment
	for _, l := range splitLines(content) {
		text := lineText(l)
		if k, ok := parseKeyLine(text, s.typ, s.blob); ok {
			if current != nil && slices.Equal(current.Options, options) {
				options = k.options
			}
			if current != nil && current.Comment == comment {
				comment = k.comment
			}
			if k.comment == comment && slices.Equal(k.options, options) {
				return text
			}
			break
		}
	}
	return keyText(options, s.typ, s.blob, comment)
}

// options are the spec's options, never nil, as they are observed.
func (s *AuthorizedKeySpec) options() []string {
	if s.Options == nil {
		return []string{}
	}
	return s.Options
}

type authorizedKeyObserved struct {
	// Options and Comment are those of the first line holding the key, as
	// written; [] and "" when no line holds it.
	Options []string `json:"options"`
	Comment string   `json:"comment"`
	// Lines is how many lines hold the key.
	Lines int `json:"lines"`
}

type authorizedKeyImpl struct{}

// Setting: absent keeps the key off the host, so there is nothing to delete.
func (authorizedKeyImpl) Setting(_ *resource.Ctx, s *AuthorizedKeySpec) bool { return s.Absent }

// AuthorizedKey manages a public key in a user's authorized_keys.
var AuthorizedKey = resource.Define[AuthorizedKeySpec, authorizedKeyObserved, struct{}]("authorized_key",
	"A public key in a user's ~/.ssh/authorized_keys: one line with the key, its options and its comment. Other lines with the same key are deleted; the rest of the file is left alone. The user's home directory must exist; ~/.ssh (0700) and the file (0600) are created for the user when missing, and symbolic links are followed only inside the home. With absent = true, every line with the key is deleted instead. Removing it deletes the lines with the key, and the file and ~/.ssh if tend created them and they are left empty. With absent = true, removing it changes no line. The plan fails rather than take the last key that logs in root or the user tend connects as, whether that key leaves the config, is to be absent, gets a command in its options, or gets or loses cert-authority, with which only certificates that it signed log in. A new key beside it does not count until it is on the host, so swapping that last key for another resource's takes two applies: one that adds the new key, one that takes the old one. A changed key in the same resource takes one: tend adds the new key, then deletes the old one, and does not know whether you can log in with the new one. To leave no key at all, replace the user's keys in the config with a file that has absent = true and the path of authorized_keys. The keys then stay until it is that file's turn, after what it depends on, and a ~/.ssh that tend created stays.",
	false, authorizedKeyImpl{})

// DeleteUnused: Delete refuses the last key that logs in, and a later resource
// can add another.
func (authorizedKeyImpl) DeleteUnused() {}

func (authorizedKeyImpl) ID(s *AuthorizedKeySpec) string { return s.User + ": " + s.fingerprint }

// openKeysHome opens the home of user, through which every path in it is
// resolved without leaving it; the caller closes r. ok is false when the
// user or their home directory does not exist.
func openKeysHome(c *resource.Ctx, user string) (r *os.Root, ok bool, err error) {
	a, ok, err := lookupAccount(c, user)
	if err != nil || !ok {
		return nil, false, err
	}
	return openHome(a)
}

// readKeys reads user's authorized_keys, at path; content is nil when the
// user, their home or the file does not exist.
func readKeys(c *resource.Ctx, user string) (path string, content []byte, err error) {
	r, ok, err := openKeysHome(c, user)
	if err != nil || !ok {
		return "", nil, err
	}
	defer r.Close()
	content, _, err = readFileIn(r, authorizedKeysName)
	return filepath.Join(r.Name(), authorizedKeysName), content, err
}

// observeKey is what content says of the key: the first line holding it,
// and how many do.
func observeKey(content []byte, s *AuthorizedKeySpec) authorizedKeyObserved {
	o := authorizedKeyObserved{Options: []string{}}
	for _, l := range splitLines(content) {
		if k, ok := parseKeyLine(lineText(l), s.typ, s.blob); ok {
			if o.Lines == 0 {
				o.Options, o.Comment = k.options, k.comment
			}
			o.Lines++
		}
	}
	return o
}

func (authorizedKeyImpl) Read(c *resource.Ctx, s *AuthorizedKeySpec) (authorizedKeyObserved, bool, error) {
	_, content, err := readKeys(c, s.User)
	if err != nil {
		return authorizedKeyObserved{}, false, err
	}
	o := observeKey(content, s)
	// The key's absence always exists: a Setting.
	if s.Absent {
		return authorizedKeyObserved{Options: []string{}, Lines: o.Lines}, true, nil
	}
	return o, o.Lines > 0, nil
}

// Conceal shows the options and the comment as digests when a resource hides
// the file, but for those the config itself says in clear.
func (i authorizedKeyImpl) Conceal(c *resource.Ctx, _, to *AuthorizedKeySpec, o authorizedKeyObserved) authorizedKeyObserved {
	files, _ := i.ManagedPaths(c, to) // an error fails the plan before this
	if !slices.ContainsFunc(files, func(f string) bool { return hidden(c, f) }) {
		return o
	}
	o.Options = concealLines(o.Options, to.Options...)
	o.Comment = concealLines([]string{o.Comment}, to.comment, "")[0]
	return o
}

func (authorizedKeyImpl) Desired(c *resource.Ctx, s *AuthorizedKeySpec) (authorizedKeyObserved, error) {
	if s.Absent {
		return authorizedKeyObserved{Options: []string{}}, nil
	}
	return authorizedKeyObserved{Options: s.options(), Comment: s.comment, Lines: 1}, nil
}

func (authorizedKeyImpl) Create(c *resource.Ctx, s *AuthorizedKeySpec, _ *authorizedKeyObserved) (struct{}, error) {
	return struct{}{}, convergeKey(c, s, nil)
}

func (authorizedKeyImpl) Update(c *resource.Ctx, s *AuthorizedKeySpec, current authorizedKeyObserved, _ struct{}) error {
	return convergeKey(c, s, &current)
}

// convergeKey makes the user's authorized_keys hold the key on one line,
// or on none when absent. For a key to add, the user and home must exist,
// and ~/.ssh and the file are created when missing; a failure leaves
// nothing it created. Under absent, a missing user, home, ~/.ssh or file
// has no line to delete. Neither root nor the user tend connects as loses the
// last key that logs them in. The plan checked that too (Preview); the file can
// have changed since. current is what an update starts from, or nil.
func convergeKey(c *resource.Ctx, s *AuthorizedKeySpec, current *authorizedKeyObserved) error {
	a, ok, err := lookupAccount(c, s.User)
	switch {
	case err != nil:
		return err
	case !ok && s.Absent:
		return nil
	case !ok:
		return fmt.Errorf("user %s does not exist", s.User)
	}
	r, ok, err := openHome(a)
	switch {
	case err != nil:
		return err
	case !ok && s.Absent:
		return nil
	case !ok:
		return fmt.Errorf("home directory %s of %s does not exist: create it first, with a directory resource in depends_on", a.Home, s.User)
	}
	defer r.Close()
	return convergeKeyIn(r, a, s, current)
}

// convergeKeyIn is convergeKey in a's home, r.
func convergeKeyIn(r *os.Root, a account, s *AuthorizedKeySpec, current *authorizedKeyObserved) error {
	edit := func(old []byte) ([]byte, error) {
		out := s.converge(old, current)
		if guarded(s.User, loginUser()) && lastLogin(logins(old), logins(out)) {
			return nil, s.refuseLastKey(filepath.Join(r.Name(), authorizedKeysName), old, out)
		}
		return out, nil
	}
	if s.Absent {
		if _, exists, err := readFileIn(r, authorizedKeysName); err != nil || !exists {
			return err
		}
		_, err := editFileIn(r, authorizedKeysName, nil, edit)
		return err
	}
	createdDir, err := ensureSSHDir(r, a)
	if err != nil {
		return err
	}
	if _, err := editFileIn(r, authorizedKeysName, &idMeta{UID: a.UID, GID: a.GID, Mode: 0o600}, edit); err != nil {
		if createdDir {
			if rerr := r.Remove(".ssh"); rerr != nil {
				return errors.Join(err, rerr)
			}
		}
		return err
	}
	return nil
}

// plannedKeys is what a plan knows of an authorized_keys, at path.
type plannedKeys struct {
	path string
	// content has the lines it holds after the part of the plan that was looked
	// at, and logins those ways to log in of now that they still give.
	content []byte
	logins  []keyLogin
}

// planKeys returns the plannedKeys of user, which this run keeps.
func planKeys(c *resource.Ctx, user string) (*plannedKeys, error) {
	files := resource.RunValue[map[string]*plannedKeys](c, "authorized_key planned")
	if f := (*files)[user]; f != nil {
		return f, nil
	}
	f := &plannedKeys{}
	var err error
	if f.path, f.content, err = readKeys(c, user); err != nil {
		return nil, err
	}
	f.logins = logins(f.content)
	if *files == nil {
		*files = map[string]*plannedKeys{}
	}
	(*files)[user] = f
	return f, nil
}

// change makes content what the file holds, and reports whether that takes the
// last of its logins.
func (f *plannedKeys) change(content []byte) (last bool) {
	after := logins(content)
	last = lastLogin(f.logins, after)
	f.content, f.logins = content, keptLogins(f.logins, after)
	return last
}

// Preview has nothing to show beyond the attributes. It refuses a change that
// takes the last key that logs in root or the user tend connects as, by absent
// or an option. Only the keys that log in now count, without those that the
// changes before it take: a new key can come after this change, or not at all.
// CheckRemovals goes on from there.
func (authorizedKeyImpl) Preview(c *resource.Ctx, s *AuthorizedKeySpec) (resource.Preview, error) {
	if !guarded(s.User, loginUser()) {
		return resource.Preview{}, nil
	}
	f, err := planKeys(c, s.User)
	if err != nil {
		return resource.Preview{}, err
	}
	var current *authorizedKeyObserved
	if ignored(c, "options") { // they stay as the line has them
		o := observeKey(f.content, s)
		o.Options = s.options()
		current = &o
	}
	old := f.content
	if out := s.converge(old, current); f.change(out) {
		return resource.Preview{}, s.refuseLastKey(f.path, old, out)
	}
	return resource.Preview{}, nil
}

// CheckRemovals goes through the removals in order, on the lines that the
// changes leave (Preview): the one Delete would refuse (lastLogin) is a problem.
// Those of keys that left the config run before its new keys are added, however
// the config swaps them, so these do not count; that of a replaced key runs
// after. A config that keeps the whole file off the host asks for no key at
// all, so none is refused then: Delete leaves them to the file's resource.
func (authorizedKeyImpl) CheckRemovals(c *resource.Ctx, specs []*AuthorizedKeySpec) ([]resource.RemovalCheck, error) {
	checks := make([]resource.RemovalCheck, len(specs))
	login := loginUser()
	for i, s := range specs {
		if s.Absent || !guarded(s.User, login) {
			continue
		}
		f, err := planKeys(c, s.User)
		if err != nil {
			return nil, err
		}
		if c.Absent[f.path] {
			continue
		}
		replaced := c.RemovedLast["authorized_key "+authorizedKeyImpl{}.ID(s)]
		if replaced {
			f.logins = logins(f.content)
		}
		if !f.change(s.remove(f.content)) {
			continue
		}
		checks[i].Problem = lastKeyRefusal("deleting", f.path, s.User) + ". "
		if replaced {
			checks[i].Problem += "Add another key first, in an apply of its own, or forget this one (on_remove = \"forget\")."
		} else {
			checks[i].Problem += `Keys that leave the config are deleted before new ones are added, so take two applies: put this key back in the config beside the new one and apply, log in with the new one, then remove this one and apply again. Or forget this one (on_remove = "forget"), which leaves it in the file.`
		}
	}
	return checks, nil
}

// guarded reports whether user is one that must keep a key to log in with:
// root, or login, the user tend connects as.
func guarded(user, login string) bool { return user == "root" || user == login }

// lastLogin reports whether going from before to after loses the last way to
// log in. One that is new in after does not count: nobody has used it yet.
func lastLogin(before, after []keyLogin) bool {
	return len(before) > 0 && len(keptLogins(before, after)) == 0
}

// keptLogins returns those of before that after has too.
func keptLogins(before, after []keyLogin) []keyLogin {
	return slices.DeleteFunc(slices.Clone(before), func(l keyLogin) bool { return !slices.Contains(after, l) })
}

// lastKeyRefusal says why what is done to the last key at path is refused.
func lastKeyRefusal(done, path, user string) string {
	return fmt.Sprintf("%s the last key that logs in from %s could lock %s out of the host", done, path, user)
}

// refuseLastKey is the error of a change from old to out that would take the last
// key at path, and says how to go on. When the key's first line keeps its options,
// only other lines of the key go.
func (s *AuthorizedKeySpec) refuseLastKey(path string, old, out []byte) error {
	const first = ": add another key first, in an apply of its own, and log in with it"
	switch {
	case s.Absent:
		return errors.New(lastKeyRefusal("deleting", path, s.User) + first + ". To leave no key at all, replace this resource with a file that has absent = true and this path")
	case slices.Equal(observeKey(old, s).Options, observeKey(out, s).Options):
		return errors.New(lastKeyRefusal("deleting a line of", path, s.User) + first)
	case forcesCommand(s.Options):
		return errors.New(lastKeyRefusal("setting command on", path, s.User) + first)
	}
	return errors.New(lastKeyRefusal("changing cert-authority on", path, s.User) + first)
}

// Delete deletes the key's lines, and leaves those that came back since
// under absent. The file, then ~/.ssh, go when tend created them, they are
// empty and no resource staying in the config keeps them. A file that a
// resource keeps off the host is left to that one as it is: its turn comes
// after what it depends on, such as another way to log in.
func (authorizedKeyImpl) Delete(c *resource.Ctx, s *AuthorizedKeySpec, _ struct{}) error {
	r, ok, err := openKeysHome(c, s.User)
	if err != nil || !ok {
		return err
	}
	defer r.Close()
	return deleteKeyIn(c, r, s, loginUser())
}

// deleteKeyIn is Delete in the user's home, r. login is the user tend
// connects as: neither they nor root lose the last key that logs them in. The
// plan checked that too (CheckRemovals); the file can have changed since.
func deleteKeyIn(c *resource.Ctx, r *os.Root, s *AuthorizedKeySpec, login string) error {
	_, exists, err := readFileIn(r, authorizedKeysName)
	if err != nil {
		return err
	}
	if exists {
		path := filepath.Join(r.Name(), authorizedKeysName)
		if c.Absent[path] {
			c.Left = true
			return nil
		}
		if !s.Absent {
			if _, err := editFileIn(r, authorizedKeysName, nil, func(old []byte) ([]byte, error) {
				out := s.remove(old)
				if guarded(s.User, login) && lastLogin(logins(old), logins(out)) {
					return nil, errors.New(lastKeyRefusal("deleting", path, s.User) + ": add another key first, in an apply of its own, or forget it (on_remove = \"forget\")")
				}
				return out, nil
			}); err != nil {
				return err
			}
		}
		if err := removeEmptiedIn(c, r, authorizedKeysName); err != nil {
			return err
		}
	}
	return removeEmptiedIn(c, r, ".ssh")
}

// removeEmptiedIn removes name, in the home r, when it is an empty regular
// file or directory, not a link, that tend created (markCreated) and that
// no resource staying in the config keeps.
func removeEmptiedIn(c *resource.Ctx, r *os.Root, name string) error {
	path := filepath.Join(r.Name(), name)
	if staying(c, path) || stayingUnder(c, path) {
		return nil
	}
	fi, err := r.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return nil
	case err != nil:
		return err
	case !fi.IsDir() && !(fi.Mode().IsRegular() && fi.Size() == 0):
		return nil
	}
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return err
	}
	mine, err := fdCreatedByTend(f)
	f.Close()
	if err != nil || !mine {
		return err
	}
	err = r.Remove(name)
	if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, fs.ErrNotExist) {
		return nil // what others keep in it stays
	}
	return err
}

// ManagedPaths keeps ~/.ssh and the file from a directory that purges,
// present or not. Links are not followed: a ~/.ssh that is a link keeps
// the link. A user who does not exist yet has none.
func (authorizedKeyImpl) ManagedPaths(c *resource.Ctx, s *AuthorizedKeySpec) ([]string, error) {
	a, ok, err := lookupAccount(c, s.User)
	if err != nil || !ok || !filepath.IsAbs(a.Home) {
		return nil, err
	}
	dir := filepath.Join(a.Home, ".ssh")
	return []string{dir, filepath.Join(dir, "authorized_keys")}, nil
}
