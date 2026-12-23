package resources

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// fstabPath is the file mount and swap_file edit. Unit tests point it
// elsewhere.
var fstabPath = "/etc/fstab"

// Fields of an fstab entry that name what it is for: the mount point of a
// mount, the file of a swap entry.
const (
	fstabSwapKey  = 0
	fstabMountKey = 1
)

// fstabEscape writes s as one fstab field, the way libmount and the kernel
// write them: space, tab, newline and backslash as octal escapes.
func fstabEscape(s string) string {
	var b strings.Builder
	for i := range len(s) {
		switch c := s[i]; c {
		case ' ', '\t', '\n', '\\':
			fmt.Fprintf(&b, `\%03o`, c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// fstabUnescape reads an fstab or mountinfo field: each backslash followed
// by three octal digits is the byte they name. Other backslashes stay.
func fstabUnescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && isOctal(s[i+1:i+4]) {
			v, _ := strconv.ParseUint(s[i+1:i+4], 8, 8)
			b.WriteByte(byte(v))
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// isOctal reports whether s is three octal digits that name a byte.
func isOctal(s string) bool {
	return s[0] >= '0' && s[0] <= '3' && strings.Trim(s[1:], "01234567") == ""
}

// blankFields splits a line of /etc/fstab, mountinfo or /proc/swaps into
// its fields: at ASCII whitespace, as libmount and the kernel split them
// and the only whitespace they escape. Another Unicode space, such as a
// no-break space, belongs to its field.
func blankFields(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\v', '\f', '\r':
			return true
		}
		return false
	})
}

// fstabFields splits an fstab line into its fields as written, escaped. A
// field that starts with # ends the line, as a comment (Ansible #595). A
// blank or comment line, or one with fewer than four fields, gives nil:
// it is no entry.
func fstabFields(text string) []string {
	f := blankFields(text)
	for i, x := range f {
		if strings.HasPrefix(x, "#") {
			f = f[:i]
			break
		}
	}
	if len(f) < 4 {
		return nil
	}
	return f
}

// fstabKey is field key of an entry's fields, unescaped and cleaned as a
// path: "/data/" is "/data".
func fstabKey(f []string, key int) string {
	return filepath.Clean(fstabUnescape(f[key]))
}

// fstabSecret finds the password an option holds, in group 1: the value of
// password=, pass= and password2= (CIFS), and what follows % in user= and
// username= (mount.cifs(8)), the options Normalize refuses. A value ends
// at a comma or a blank; a doubled comma, which mount.cifs reads as a
// comma, and double quotes belong to it.
var fstabSecret = regexp.MustCompile(`(?i)(?:^|[\s,])(?:(?:pass|password2?)=|user(?:name)?=[^\s,%"]*%)((?:"[^"]*"|,,|[^\s,"])+)`)

// fstabRedact is text, a line of /etc/fstab or its options, with each
// password an option holds shown as its SHA-256 (conventions 3.8): an
// entry written by hand that tend adopts or shows beside its own appears
// in plans and in state.
func fstabRedact(text string) string {
	m := fstabSecret.FindAllStringSubmatchIndex(text, -1)
	if m == nil {
		return text
	}
	var b strings.Builder
	last := 0
	for _, i := range m {
		b.WriteString(text[last:i[2]])
		b.WriteString("sha256:" + sha256Hex([]byte(text[i[2]:i[3]])))
		last = i[3]
	}
	b.WriteString(text[last:])
	return b.String()
}

// fstabRedactAll is fstabRedact of every line of content.
func fstabRedactAll(content []byte) []byte {
	if !fstabSecret.Match(content) {
		return content
	}
	var b bytes.Buffer
	for _, l := range splitLines(content) {
		b.WriteString(fstabRedact(l))
	}
	return b.Bytes()
}

// fstabEntry is an entry as plans show it: the first four fields escaped
// alike, field key cleaned as a path, then dump and passno, "0" when
// missing, one space apart; a password in the options shows as its
// SHA-256. Whitespace and missing fields are not drift.
func fstabEntry(f []string, key int) string {
	out := make([]string, 6)
	for i := range 4 {
		out[i] = fstabEscape(fstabUnescape(f[i]))
	}
	out[key] = fstabEscape(fstabKey(f, key))
	out[3] = fstabRedact(out[3])
	out[4], out[5] = "0", "0"
	if len(f) > 4 {
		out[4] = f[4]
	}
	if len(f) > 5 {
		out[5] = f[5]
	}
	return strings.Join(out, " ")
}

// fstabRule is the lineRule of the entries for path in field key: want is
// the line to keep, nil when none may stay. A missing line goes at the end.
func fstabRule(key int, path string, want *string) lineRule {
	return lineRule{
		Match: func(text string) bool {
			f := fstabFields(text)
			return f != nil && fstabKey(f, key) == path
		},
		Want: want,
	}
}

// fstabEntries lists the entries of content for path in field key, as
// fstabEntry shows them, in file order; never nil.
func fstabEntries(content []byte, key int, path string) []string {
	entries := []string{}
	for _, l := range splitLines(content) {
		if f := fstabFields(lineText(l)); f != nil && fstabKey(f, key) == path {
			entries = append(entries, fstabEntry(f, key))
		}
	}
	return entries
}

// fstabMount is the source and the options, split at commas, of the entry
// for the mount point path in content; "" and nil when there is no entry.
func fstabMount(content []byte, path string) (source string, options []string) {
	for _, l := range splitLines(content) {
		if f := fstabFields(lineText(l)); f != nil && fstabKey(f, fstabMountKey) == path {
			return fstabUnescape(f[0]), strings.Split(fstabUnescape(f[3]), ",")
		}
	}
	return "", nil
}

// editFstab makes /etc/fstab hold what r wants, and makes systemd read it
// again when it changed: systemd generates mount and swap units from it. A
// missing file is created, mode 0644 and root's, when r wants a line. A file
// tend created that r empties is deleted (dropEmptied).
func editFstab(c *resource.Ctx, r lineRule) error {
	_, exists, err := readText(fstabPath)
	if err != nil {
		return err
	}
	var newMeta *idMeta
	if !exists {
		if r.Want == nil {
			return nil
		}
		newMeta = &idMeta{UID: 0, GID: 0, Mode: 0o644}
	}
	drop, err := dropEmptied(c, fstabPath)
	if err != nil {
		return err
	}
	changed, emptied := false, false
	if _, err := editFile(fstabPath, newMeta, "", func(old []byte) ([]byte, error) {
		out, _ := convergeLines(old, r)
		changed = old == nil || string(out) != string(old)
		if drop && len(out) == 0 {
			emptied = true
			return old, nil
		}
		return out, nil
	}); err != nil {
		return err
	}
	if emptied {
		if err := removeFile(fstabPath); err != nil {
			return err
		}
	}
	if !changed {
		return nil
	}
	return daemonReload(c)
}

// putFstab puts /etc/fstab back as it was before a change that failed:
// old's bytes, or no file when there was none, and makes systemd read it
// again.
func putFstab(c *resource.Ctx, old []byte, existed bool) error {
	var err error
	if existed {
		_, err = editFile(fstabPath, nil, "", func([]byte) ([]byte, error) { return old, nil })
	} else {
		err = removeFile(fstabPath)
	}
	return errors.Join(err, daemonReload(c))
}

// fstabPreview is the change to /etc/fstab that converging r makes, with
// the passwords options hold shown as their SHA-256: the lines it removes
// and those around them may be entries written by hand. An ignored entry
// stays as it is.
func fstabPreview(c *resource.Ctx, r lineRule) (resource.Preview, error) {
	if ignored(c, "fstab") {
		return resource.Preview{}, nil
	}
	current, _, err := readText(fstabPath)
	if err != nil {
		return resource.Preview{}, err
	}
	converged, _ := convergeLines(current, r)
	return textPreview(fstabPath, fstabRedactAll(current), fstabRedactAll(converged), hidden(c, fstabPath)), nil
}
