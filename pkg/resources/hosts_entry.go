package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// hostsPath is the file glibc and systemd-resolved look host names up in.
const hostsPath = "/etc/hosts"

// HostsEntrySpec is an entry in /etc/hosts.
type HostsEntrySpec struct {
	Address string   `hcl:"address" json:"address" doc:"The IPv4 or IPv6 address the names resolve to, such as \"10.0.0.10\" or \"fd00::10\", without a zone. An IPv4 address is written as one, not IPv4-mapped (::ffff:10.0.0.10)."`
	Names   []string `hcl:"names" json:"names" doc:"Host names for the address: the first is its canonical name, the others aliases. Letters, digits, \"-\" and \"_\" in dot-separated labels; not only digits and dots, nor a number glibc reads as an address, such as \"0x1\". With the IP version of address they identify the entry: changing them replaces it."`

	// addr is Address, parsed by Normalize.
	addr netip.Addr
}

// hostName is a host name as an entry takes it: labels of 1 to 63
// letters, digits, "-" and "_", joined by single dots.
var hostName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,63}(\.[A-Za-z0-9_-]{1,63})*$`)

func (s *HostsEntrySpec) Normalize() error {
	addr, err := netip.ParseAddr(s.Address)
	if err != nil {
		return fmt.Errorf("address %q must be an IPv4 or IPv6 address, such as \"10.0.0.10\" or \"fd00::10\"", s.Address)
	}
	if addr.Zone() != "" {
		return fmt.Errorf("address %q has a zone, and glibc skips the lines of such addresses: write %q", s.Address, addr.WithZone("").String())
	}
	// Its line would answer IPv4 lookups, while its ID said IPv6.
	if addr.Is4In6() {
		return fmt.Errorf("address %q is an IPv4-mapped IPv6 address, which glibc answers IPv4 lookups with: write %q", s.Address, addr.Unmap().String())
	}
	s.addr, s.Address = addr, addr.String()
	if len(s.Names) == 0 {
		return errors.New("names must list at least one host name")
	}
	var names []string
	for _, n := range s.Names {
		_, numeric := inetAton(n)
		switch {
		case len(n) > 253:
			return fmt.Errorf("names: %q is longer than 253 characters", n)
		case !hostName.MatchString(n):
			return fmt.Errorf("names: %q must be a host name: letters, digits, \"-\" and \"_\" in labels of 1 to 63 characters, joined by single dots", n)
		// glibc answers these names itself and never looks them up in
		// /etc/hosts: getaddrinfo those inet_aton takes ("10.1" is
		// 10.0.0.1, "0x1" 0.0.0.1), gethostbyname every name of digits and
		// dots.
		case numeric:
			return fmt.Errorf("names: %q is an IP address, not a host name", n)
		case strings.Trim(n, "0123456789.") == "":
			return fmt.Errorf("names: %q is only digits and dots, which gethostbyname takes for an IPv4 address and never looks up in /etc/hosts", n)
		}
		// Facts give a name twice on a host without a domain, as cloud-init
		// writes "127.0.1.1 web1 web1".
		if !slices.ContainsFunc(names, func(m string) bool { return sameName(m, n) }) {
			names = append(names, n)
		}
	}
	s.Names = names
	return nil
}

// ipv6 reports which lookups a hosts line of address a answers: IPv6, or
// IPv4. An IPv4-mapped address (::ffff:10.0.0.1) answers IPv4 lookups.
func ipv6(a netip.Addr) bool { return !a.Unmap().Is4() }

// rule is the entry the spec keeps in a hosts file.
func (s *HostsEntrySpec) rule() nameRule {
	return nameRule{IPv6: ipv6(s.addr), Names: s.Names, Want: s.Address + " " + strings.Join(s.Names, " ")}
}

type hostsEntryObserved struct {
	// Lines: the lines of /etc/hosts holding any of the names, for an
	// address of this IP version, in file order, each "<address> <names>"
	// (canonical address, names as written, single spaces, no comment).
	// Never null.
	Lines []string `json:"lines"`
	// TemplateLines: the same in cloud-init's template, when cloud-init
	// renders /etc/hosts from it; omitted otherwise.
	TemplateLines []string `json:"template_lines,omitempty"`
}

type hostsEntryData struct {
	// Original: every line of /etc/hosts that held a name when tend took the
	// entry on, with its index before tend's edit and the text of the line
	// before it. Empty when tend added the line.
	Original []origLine `json:"original,omitempty"`
	// TemplateOriginal: the same for cloud-init's template, recorded
	// whenever the template exists, rendered from or not: removal restores
	// it after an update that edited it once cloud-init began rendering.
	TemplateOriginal []origLine `json:"template_original,omitempty"`
	// TemplateManaged: cloud-init rendered /etc/hosts from the template
	// when tend took the entry on, so Create edited the template too.
	TemplateManaged bool `json:"template_managed,omitempty"`
	// CreatedFile: tend created /etc/hosts.
	CreatedFile bool `json:"created_file,omitempty"`
}

type hostsEntryImpl struct{}

// HostsEntry manages an entry in /etc/hosts.
var HostsEntry = resource.Define[HostsEntrySpec, hostsEntryObserved, hostsEntryData](hostsEntryType,
	"An entry in /etc/hosts: an address and its names, the first being the canonical name. After an apply the names are on this one line and on no other line of the address's IP version, IPv4-mapped lines counting as IPv4: a line holding none but these names is replaced in place, other lines lose just these names, and the line is added at the end when no line held them. Other lines and names are left alone, so entries can share an address. Where cloud-init rewrites /etc/hosts from its template at every boot (manage_etc_hosts: true, as on DigitalOcean), the template is edited too. Plans show it and state keeps it: keep secrets out. Removing it deletes the line and puts back what it replaced, less the names other entries keep.",
	false, hostsEntryImpl{})

const hostsEntryType = "hosts_entry"

func (hostsEntryImpl) ID(s *HostsEntrySpec) string {
	names := make([]string, len(s.Names))
	for i, n := range s.Names {
		names[i] = lowerASCII(n)
	}
	slices.Sort(names)
	return strings.Join(names, ",") + versionSuffix(ipv6(s.addr))
}

// versionSuffix ends the ID of an entry of an IP version.
func versionSuffix(v6 bool) string {
	if v6 {
		return " (IPv6)"
	}
	return " (IPv4)"
}

func (hostsEntryImpl) Read(c *resource.Ctx, s *HostsEntrySpec) (hostsEntryObserved, bool, error) {
	r := s.rule()
	content, _, err := readText(hostsPath)
	if err != nil {
		return hostsEntryObserved{}, false, err
	}
	o := hostsEntryObserved{Lines: entryLines(content, r)}
	template, managed, err := hostsTemplateManaged()
	if err != nil {
		return hostsEntryObserved{}, false, err
	}
	if managed {
		content, _, err := readText(template)
		if err != nil {
			return hostsEntryObserved{}, false, err
		}
		o.TemplateLines = entryLines(content, r)
	}
	return o, len(o.Lines) > 0, nil
}

func (hostsEntryImpl) Desired(c *resource.Ctx, s *HostsEntrySpec) (hostsEntryObserved, error) {
	want := []string{s.rule().Want}
	o := hostsEntryObserved{Lines: want}
	_, managed, err := hostsTemplateManaged()
	if err != nil {
		return hostsEntryObserved{}, err
	}
	if managed {
		o.TemplateLines = want
	}
	return o, nil
}

// Preview shows the edit of /etc/hosts, then that of the template when
// cloud-init renders from it.
func (hostsEntryImpl) Preview(c *resource.Ctx, s *HostsEntrySpec) (resource.Preview, error) {
	r := s.rule()
	p, err := namesPreview(c, hostsPath, r)
	if err != nil {
		return resource.Preview{}, err
	}
	template, managed, err := hostsTemplateManaged()
	if err != nil || !managed {
		return p, err
	}
	tp, err := namesPreview(c, template, r)
	if err != nil {
		return resource.Preview{}, err
	}
	if p.Sensitive || tp.Sensitive {
		return resource.Preview{Sensitive: true}, nil
	}
	return resource.Preview{TextDiff: p.TextDiff + tp.TextDiff}, nil
}

// namesPreview is the Preview of converging the file at path to r.
func namesPreview(c *resource.Ctx, path string, r nameRule) (resource.Preview, error) {
	current, _, err := readText(path)
	if err != nil {
		return resource.Preview{}, err
	}
	converged, _ := convergeNames(current, r)
	return textPreview(path, current, converged, hidden(c, path)), nil
}

// Create edits /etc/hosts, then the template when cloud-init renders from
// it. Whenever the template exists, what an edit of it would replace is
// recorded, so that removal can restore it after an update edits it.
func (hostsEntryImpl) Create(c *resource.Ctx, s *HostsEntrySpec, _ *hostsEntryObserved) (hostsEntryData, error) {
	var d hostsEntryData
	r := s.rule()
	template, managed, err := hostsTemplateManaged()
	if err != nil {
		return d, err
	}
	created, err := editFile(hostsPath, &idMeta{UID: 0, GID: 0, Mode: 0o644}, "", func(old []byte) ([]byte, error) {
		out, orig := convergeNames(old, r)
		d.Original = orig
		return out, nil
	})
	if err != nil {
		return hostsEntryData{}, err
	}
	d.CreatedFile, d.TemplateManaged = created, managed
	if managed {
		_, err = editFile(template, nil, "", func(old []byte) ([]byte, error) {
			out, orig := convergeNames(old, r)
			d.TemplateOriginal = orig
			return out, nil
		})
	} else if template != "" {
		var content []byte
		if content, _, err = readText(template); err == nil {
			_, d.TemplateOriginal = convergeNames(content, r)
		}
	}
	if err != nil {
		// A failed Create leaves nothing.
		if uerr := restoreHosts(r, d.Original, created, nil); uerr != nil {
			err = errors.Join(err, fmt.Errorf("put %s back: %w", hostsPath, uerr))
		}
		return hostsEntryData{}, err
	}
	return d, nil
}

// Update converges the files whose lines differ. The undo data stays as
// Create recorded it: names found on other lines now, added by hand, are
// drift, taken off and not put back.
func (hostsEntryImpl) Update(c *resource.Ctx, s *HostsEntrySpec, current hostsEntryObserved, _ hostsEntryData) error {
	r := s.rule()
	want := []string{r.Want}
	converge := func(old []byte) ([]byte, error) {
		out, _ := convergeNames(old, r)
		return out, nil
	}
	if !slices.Equal(current.Lines, want) {
		if _, err := editFile(hostsPath, nil, "", converge); err != nil {
			return err
		}
	}
	template, managed, err := hostsTemplateManaged()
	if err != nil || !managed || slices.Equal(current.TemplateLines, want) {
		return err
	}
	_, err = editFile(template, nil, "", converge)
	return err
}

// Delete puts back what Create replaced, from the undo data alone: the
// entry is part of files others own, and after a delete-first replace the
// ownership can be wrong. The names that entries staying in the config
// keep on their own lines are not put back (keepOff). The template is the
// entry's only where tend edits or observes it: it is restored when Create
// edited it, or when cloud-init renders from it now, as an update may have
// edited it since cloud-init began. Otherwise it is left alone: tend never
// wrote it, and no plan showed it, whatever it holds, such as a line for
// one of the names added by hand or by installing cloud-init.
func (hostsEntryImpl) Delete(c *resource.Ctx, s *HostsEntrySpec, _ state.Ownership, d hostsEntryData) error {
	r := s.rule()
	others := declaredEntries(c, r.IPv6)
	// /etc/hosts goes when tend created it and nothing is left in it,
	// unless a resource that stays keeps it, such as the one replacing
	// this one.
	drop := false
	if !slices.ContainsFunc(followLinks(hostsPath), func(p string) bool { return staying(c, p) }) {
		var err error
		if drop, err = madeByTend(hostsPath, d.CreatedFile); err != nil {
			return err
		}
	}
	if err := restoreHosts(r, d.Original, drop, others); err != nil {
		return err
	}
	template, managed, err := hostsTemplateManaged()
	if err != nil || template == "" || !managed && !d.TemplateManaged {
		return err
	}
	if _, err := os.Stat(template); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	_, err = editFile(template, nil, "", func(old []byte) ([]byte, error) {
		return restoreNames(old, r, keepOff(old, d.TemplateOriginal, r.IPv6, others)), nil
	})
	return err
}

// restoreHosts puts back the lines of /etc/hosts that original holds, less
// the names the entries in others keep (keepOff), and removes the file
// instead when drop is set and nothing is left in it. Nothing at the path:
// nothing to do.
func restoreHosts(r nameRule, original []origLine, drop bool, others [][]string) error {
	if _, err := os.Stat(hostsPath); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	emptied := false
	if _, err := editFile(hostsPath, nil, "", func(old []byte) ([]byte, error) {
		out := restoreNames(old, r, keepOff(old, original, r.IPv6, others))
		// Deleted rather than written.
		if drop && len(out) == 0 {
			emptied = true
			return old, nil
		}
		return out, nil
	}); err != nil {
		return err
	}
	if emptied {
		return removeFile(hostsPath)
	}
	return nil
}

// declaredEntries are the names of every hosts_entry in the config of an
// IP version, as its ID holds them: lowercased and sorted.
func declaredEntries(c *resource.Ctx, v6 bool) [][]string {
	var entries [][]string
	for key := range c.Declared {
		if id, ok := strings.CutPrefix(key, hostsEntryType+" "); ok {
			if names, ok := strings.CutSuffix(id, versionSuffix(v6)); ok {
				entries = append(entries, strings.Split(names, ","))
			}
		}
	}
	return entries
}

// keepOff takes off the originals the names that entries staying in the
// config keep in content: those whose own line is there, an address line
// of the version holding exactly their names, ASCII case ignored. An entry
// keeps its names on that line alone, so a removal puts them back on no
// other, where they would answer first; an original left without a name
// stays away. An entry whose line is not there yet, created after the
// removal in the same apply, takes on what the removal puts back instead.
func keepOff(content []byte, original []origLine, v6 bool, entries [][]string) []origLine {
	kept := nameRule{IPv6: v6}
	for _, l := range splitLines(content) {
		hl, ok := parseHostsLine(lineText(l))
		if !ok || ipv6(hl.Addr) != v6 {
			continue
		}
		names := make([]string, len(hl.Names))
		for i, n := range hl.Names {
			names[i] = lowerASCII(n)
		}
		slices.Sort(names)
		for _, e := range entries {
			if slices.Equal(names, e) {
				kept.Names = append(kept.Names, e...)
			}
		}
	}
	if len(kept.Names) == 0 {
		return original
	}
	var out []origLine
	for _, o := range original {
		text := string(o.Text)
		rest, held, empty := stripNames(lineText(text), kept)
		switch {
		case !held:
			out = append(out, o)
		case !empty:
			o.Text = []byte(rest + lineEnding(text))
			out = append(out, o)
		}
	}
	return out
}

// ManagedPaths keeps /etc/hosts and the family's cloud-init template from
// a directory that purges, under every name a symlink gives them, whether
// cloud-init is installed or not.
func (hostsEntryImpl) ManagedPaths(c *resource.Ctx, s *HostsEntrySpec) ([]string, error) {
	o, err := facts.ReadOS()
	if err != nil {
		return nil, err
	}
	return hostsFiles(o.Family), nil
}

// hostsFiles are the files an entry edits on a host of family, with the
// links that lead to them.
func hostsFiles(family string) []string {
	paths := followLinks(hostsPath)
	if t := hostsTemplate(family); t != "" {
		paths = append(paths, followLinks(t)...)
	}
	return paths
}

// DeleteBeforeReplace: new names usually share some with the old ones,
// whose line the new entry must not take as an original.
func (hostsEntryImpl) DeleteBeforeReplace() {}

// hostsTemplateManaged returns the template cloud-init renders /etc/hosts
// from on this host's family, "" for another family, and whether it renders
// it at every boot.
func hostsTemplateManaged() (template string, managed bool, err error) {
	o, err := facts.ReadOS()
	if err != nil {
		return "", false, err
	}
	template = hostsTemplate(o.Family)
	managed, err = templateManaged(cloudConfigPath, template)
	return template, managed, err
}

// templateManaged reports whether cloud-init renders /etc/hosts from
// template at every boot: it ran this boot and wrote its merged config to
// configPath, the config's manage_etc_hosts says to render, and the
// template exists.
func templateManaged(configPath, template string) (bool, error) {
	if template == "" {
		return false, nil
	}
	cfg, ok, err := readCloudConfig(configPath)
	if err != nil || !ok || !rendersHosts(cfg["manage_etc_hosts"]) {
		return false, err
	}
	_, err = os.Stat(template)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// rendersHosts reports whether cloud-init's cc_update_etc_hosts renders
// /etc/hosts from its template for the manage_etc_hosts value v: v is true
// as translate_bool reads it with the addon "template". "localhost" edits
// /etc/hosts in place, keeping other lines, and is no template.
func rendersHosts(v any) bool {
	if s, ok := v.(string); ok && strings.ToLower(strings.TrimSpace(s)) == "template" {
		return true
	}
	return cloudTrue(v)
}

// nameRule is the entry a hosts_entry keeps in a hosts file.
type nameRule struct {
	IPv6  bool     // the entry's IP version: lines of the other are never touched
	Names []string // its names; a line holds one when one of its names is sameName
	Want  string   // its line, "<address> <names>", without line break
}

// owns reports whether name is one of r's.
func (r nameRule) owns(name string) bool {
	return slices.ContainsFunc(r.Names, func(n string) bool { return sameName(n, name) })
}

// sameName reports whether glibc takes a and b for one name: it compares
// them ignoring ASCII case (strcasecmp).
func sameName(a, b string) bool {
	return len(a) == len(b) && lowerASCII(a) == lowerASCII(b)
}

// hostsLine is an address line of a hosts file.
type hostsLine struct {
	Addr  netip.Addr
	Names []string
	// fields are the byte ranges of the address, then of each name, in the
	// line's text.
	fields [][2]int
}

// parseHostsLine reads text, a line without its line break, as glibc
// reads /etc/hosts: the part before the first "#", split on blanks (C's
// isspace), is an address, which inet_pton must accept and which has no
// zone, and at least one name. ok is false for any other line: blank, a
// comment, a name alone, a template's Jinja and prose.
func parseHostsLine(text string) (l hostsLine, ok bool) {
	if i := strings.IndexByte(text, '#'); i >= 0 {
		text = text[:i]
	}
	start := -1
	for i := 0; i <= len(text); i++ {
		if i == len(text) || strings.IndexByte(" \t\v\f\r", text[i]) >= 0 {
			if start >= 0 {
				l.fields = append(l.fields, [2]int{start, i})
				start = -1
			}
		} else if start < 0 {
			start = i
		}
	}
	if len(l.fields) < 2 {
		return hostsLine{}, false
	}
	addr, err := netip.ParseAddr(text[l.fields[0][0]:l.fields[0][1]])
	if err != nil || addr.Zone() != "" {
		return hostsLine{}, false
	}
	l.Addr = addr
	for _, f := range l.fields[1:] {
		l.Names = append(l.Names, text[f[0]:f[1]])
	}
	return l, true
}

// canonical is the line as plans show it: the canonical address and the
// names as written, separated by single spaces, without comment.
func (l hostsLine) canonical() string {
	return l.Addr.String() + " " + strings.Join(l.Names, " ")
}

// entryLines lists the lines of content that hold one of r's names for an
// address of r's version, in their canonical form; never nil.
func entryLines(content []byte, r nameRule) []string {
	lines := []string{}
	for _, l := range splitLines(content) {
		if hl, ok := parseHostsLine(lineText(l)); ok && ipv6(hl.Addr) == r.IPv6 && slices.ContainsFunc(hl.Names, r.owns) {
			lines = append(lines, hl.canonical())
		}
	}
	return lines
}

// means reports whether text, a line without its line break, is r's line
// in another form: an address line of r's version whose canonical form is
// r.Want.
func means(text string, r nameRule) bool {
	l, ok := parseHostsLine(text)
	return ok && ipv6(l.Addr) == r.IPv6 && l.canonical() == r.Want
}

// stripNames takes r's names off one line, text without its line break.
// held: the line is an address line of r's IP version holding one of the
// names. rest: the line without them, each with the blanks before it; the
// address, the other names and the comment stay byte for byte. empty: no
// name is left, so the line goes.
func stripNames(text string, r nameRule) (rest string, held, empty bool) {
	l, ok := parseHostsLine(text)
	if !ok || ipv6(l.Addr) != r.IPv6 {
		return text, false, false
	}
	var b strings.Builder
	end := l.fields[0][1]
	b.WriteString(text[:end])
	left := 0
	for i, n := range l.Names {
		f := l.fields[i+1]
		if r.owns(n) {
			held = true
		} else {
			b.WriteString(text[end:f[1]])
			left++
		}
		end = f[1]
	}
	if !held {
		return text, false, false
	}
	b.WriteString(text[end:])
	return b.String(), true, left == 0
}

// convergeNames makes content hold r's entry, and returns every line that
// held one of its names, as it was, with the text of the line before it. The first line that holds none but r's
// names becomes r.Want, keeping its line break, or stays as it is when it
// means r's entry already; every other line holding a name loses its names,
// and goes when none is left. When no line held only r's names, r.Want is
// added at the end, after a line break added to a last line without one.
// Converging twice equals converging once.
func convergeNames(content []byte, r nameRule) ([]byte, []origLine) {
	var out []string
	var orig []origLine
	kept := false
	lines := splitLines(content)
	for i, l := range lines {
		text := lineText(l)
		rest, held, empty := stripNames(text, r)
		if !held {
			out = append(out, l)
			continue
		}
		o := origLine{Index: i, Text: []byte(l)}
		if i > 0 {
			o.Prev = []byte(lineText(lines[i-1]))
		}
		orig = append(orig, o)
		switch {
		case empty && !kept:
			kept = true
			if !means(text, r) {
				l = r.Want + lineEnding(l)
			}
			out = append(out, l)
		case !empty:
			out = append(out, rest+lineEnding(l))
		}
	}
	if !kept {
		if n := len(out); n > 0 && lineEnding(out[n-1]) == "" {
			out[n-1] += "\n"
		}
		out = append(out, r.Want+"\n")
	}
	return []byte(strings.Join(out, "")), orig
}

// restoreNames puts back the lines convergeNames returned. Every line of
// r's version loses r's names first, and goes when none is left: tend's
// line, and the names others added since. Then each original, in order,
// comes back. One with other names too replaces the line that holds its
// other names alone, the one nearest where it is expected. Any other, or
// one whose line is gone, is inserted after the line with its Prev text
// nearest where that is expected, or at its index when no line has that
// text, clamped to the file. Where it is expected is its index, moved by as
// much as the last original placed moved: lines others added or deleted
// above shift them all. An original without a line break that lands before
// another line gets one, and so does a last line before a line is inserted
// after it. Every other byte stays.
//
// With the rest of the file unchanged, restoring after converging gives
// the content back, a line break added after a last line aside, wherever
// tend's line went: deleted by hand and added again at the end, it is no
// anchor. Restoring twice equals restoring once: both start from the same
// stripped lines.
func restoreNames(content []byte, r nameRule, original []origLine) []byte {
	var lines []string
	for _, l := range splitLines(content) {
		rest, held, empty := stripNames(lineText(l), r)
		switch {
		case !held:
			lines = append(lines, l)
		case !empty:
			lines = append(lines, rest+lineEnding(l))
		}
	}
	shift := 0
	for _, o := range original {
		text := string(o.Text)
		at := o.Index + shift
		if rest, _, empty := stripNames(lineText(text), r); !empty {
			if i := nearestLine(lines, rest, at); i >= 0 {
				if i < len(lines)-1 && lineEnding(text) == "" {
					text += "\n"
				}
				lines[i] = text
				shift = i - o.Index
				continue
			}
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
