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
	// TemplateManaged: cloud-init rendered /etc/hosts from its template
	// when tend created the entry, so the template holds it too.
	TemplateManaged bool `json:"template_managed,omitempty"`
}

type hostsEntryImpl struct{}

// HostsEntry manages an entry in /etc/hosts.
var HostsEntry = resource.Define[HostsEntrySpec, hostsEntryObserved, hostsEntryData](hostsEntryType,
	"An entry in /etc/hosts: an address and its names, the first being the canonical name. After an apply the names are on this one line and on no other line of the address's IP version, IPv4-mapped lines counting as IPv4: a line holding none but these names is replaced in place, other lines lose just these names, and the line is added at the end when no line held them. Other lines and names are left alone, so entries can share an address. Where cloud-init rewrites /etc/hosts from its template at every boot (manage_etc_hosts: true, as on DigitalOcean), the template is edited too. Plans show it and state keeps it: keep secrets out. Removing it deletes the line, in the template too; a file tend created goes when it is left empty.",
	false, hostsEntryImpl{})

const hostsEntryType = "hosts_entry"

func (hostsEntryImpl) ID(s *HostsEntrySpec) string { return entryID(s.Names, ipv6(s.addr)) }

// entryID is the ID of the entry for names, in any order and case, and an IP
// version.
func entryID(names []string, v6 bool) string {
	lower := make([]string, len(names))
	for i, n := range names {
		lower[i] = lowerASCII(n)
	}
	slices.Sort(lower)
	version := " (IPv4)"
	if v6 {
		version = " (IPv6)"
	}
	return strings.Join(slices.Compact(lower), ",") + version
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

// Conceal shows the lines as digests when a resource hides one of the files
// they are in, but for the entry the config itself says in clear.
func (i hostsEntryImpl) Conceal(c *resource.Ctx, _, to *HostsEntrySpec, o hostsEntryObserved) hostsEntryObserved {
	hide, _ := i.hides(c, to) // an error fails the plan before this
	if !hide {
		return o
	}
	want := to.rule().Want
	return hostsEntryObserved{Lines: concealLines(o.Lines, want), TemplateLines: concealLines(o.TemplateLines, want)}
}

// hides reports whether a resource hides one of the files the entry is in.
// Plans then show the text of neither: cloud-init renders /etc/hosts from the
// template, so a line of the one is in the other too.
func (i hostsEntryImpl) hides(c *resource.Ctx, s *HostsEntrySpec) (bool, error) {
	files, err := i.ManagedPaths(c, s)
	return slices.ContainsFunc(files, func(f string) bool { return c.Secret[f] }), err
}

// Follows: cloud-init's config says whether the entry is in the template too.
func (hostsEntryImpl) Follows() map[string][]string {
	return map[string][]string{"template_lines": {"address", "names"}}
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
func (i hostsEntryImpl) Preview(c *resource.Ctx, s *HostsEntrySpec) (resource.Preview, error) {
	hide, err := i.hides(c, s)
	if err != nil {
		return resource.Preview{}, err
	}
	r := s.rule()
	p, err := namesPreview(c, hostsPath, "lines", r, hide)
	if err != nil {
		return resource.Preview{}, err
	}
	template, managed, err := hostsTemplateManaged()
	if err != nil || !managed {
		return p, err
	}
	tp, err := namesPreview(c, template, "template_lines", r, hide)
	if err != nil {
		return resource.Preview{}, err
	}
	return resource.Preview{TextDiff: p.TextDiff + tp.TextDiff, Edits: p.Edits || tp.Edits, Sensitive: p.Sensitive || tp.Sensitive}, nil
}

// namesPreview is the Preview of converging the file at path, whose lines are
// observed as attr, to r, without its text when hide is set.
func namesPreview(c *resource.Ctx, path, attr string, r nameRule, hide bool) (resource.Preview, error) {
	if ignored(c, attr) {
		return resource.Preview{}, nil
	}
	current, exists, err := readText(path)
	if err != nil {
		return resource.Preview{}, err
	}
	return edits(textPreview(path, current, convergeNames(current, r), hide), exists), nil
}

func (hostsEntryImpl) Create(c *resource.Ctx, s *HostsEntrySpec, _ *hostsEntryObserved) (hostsEntryData, error) {
	managed, err := editHosts(c, s, hostsEntryObserved{})
	return hostsEntryData{TemplateManaged: managed}, err
}

func (hostsEntryImpl) Update(c *resource.Ctx, s *HostsEntrySpec, current hostsEntryObserved, _ hostsEntryData) error {
	_, err := editHosts(c, s, current)
	return err
}

// editHosts converges the files whose lines in current are not the entry's
// alone, and reports whether cloud-init renders /etc/hosts from its
// template. A template it renders from only since the plan is left alone when
// the lifecycle ignores its lines, which current does not tell. The template
// comes first: Read finds the entry by /etc/hosts, so a Create that fails
// halfway leaves nothing for the next one to adopt.
func editHosts(c *resource.Ctx, s *HostsEntrySpec, current hostsEntryObserved) (managed bool, err error) {
	r := s.rule()
	want := []string{r.Want}
	converge := func(old []byte) ([]byte, error) { return convergeNames(old, r), nil }
	template, managed, err := hostsTemplateManaged()
	if err != nil {
		return false, err
	}
	if managed && !ignored(c, "template_lines") && !slices.Equal(current.TemplateLines, want) {
		if _, err := editFile(template, nil, "", converge); err != nil {
			return false, err
		}
	}
	if !slices.Equal(current.Lines, want) {
		if _, err := editFile(hostsPath, &idMeta{UID: 0, GID: 0, Mode: 0o644}, "", converge); err != nil {
			return false, err
		}
	}
	return managed, nil
}

// Delete takes the entry off /etc/hosts, and off the template where tend
// edits or observes it: when cloud-init renders from it now, or did when
// tend created the entry. Otherwise the template is left alone: tend never
// wrote it, and no plan showed it, whatever it holds, such as a line for one
// of the names added by hand or by installing cloud-init.
func (hostsEntryImpl) Delete(c *resource.Ctx, s *HostsEntrySpec, d hostsEntryData) error {
	drop, err := dropEmptied(c, hostsPath)
	if err != nil {
		return err
	}
	emptied, err := deleteNames(c, hostsPath, s.rule(), drop)
	if err != nil {
		return err
	}
	if emptied {
		if err := removeFile(hostsPath); err != nil {
			return err
		}
	}
	template, managed, err := hostsTemplateManaged()
	if err != nil || template == "" || !managed && !d.TemplateManaged {
		return err
	}
	_, err = deleteNames(c, template, s.rule(), false)
	return err
}

// deleteNames takes r's names off the file at path, if it is there. With
// drop, a file this leaves empty is not written: emptied says to delete it.
func deleteNames(c *resource.Ctx, path string, r nameRule, drop bool) (emptied bool, err error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	_, err = editFile(path, nil, "", func(old []byte) ([]byte, error) {
		out := removeNames(old, r, c.Declared)
		if emptied = drop && len(out) == 0; emptied {
			return old, nil
		}
		return out, nil
	})
	return emptied, err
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

// DeleteBeforeReplace: new names usually share some with the old ones.
// Created first, the new entry would adopt the old one's line, and lose the
// shared names when that is deleted.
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

// convergeNames makes content hold r's entry. The first line that holds none
// but r's names becomes r.Want, keeping its line break, or stays as it is
// when it means r's entry already; every other line holding a name loses its
// names, and goes when none is left. When no line held only r's names, r.Want is
// added at the end, after a line break added to a last line without one.
// Converging twice equals converging once.
func convergeNames(content []byte, r nameRule) []byte {
	var out []string
	kept := false
	for _, l := range splitLines(content) {
		text := lineText(l)
		rest, held, empty := stripNames(text, r)
		if !held {
			out = append(out, l)
			continue
		}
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
	return []byte(strings.Join(out, ""))
}

// removeNames is content without r's names: a line of r's version loses
// them, and goes when none is left. A line that is another declared entry's,
// one of its version with exactly its names, stays: entries that share a
// name take it off each other, until one of them leaves the config.
func removeNames(content []byte, r nameRule, declared map[string]any) []byte {
	var out []string
	for _, l := range splitLines(content) {
		text := lineText(l)
		rest, held, empty := stripNames(text, r)
		if held {
			hl, _ := parseHostsLine(text)
			_, others := declared[hostsEntryType+" "+entryID(hl.Names, r.IPv6)]
			switch {
			case others:
			case empty:
				continue
			default:
				l = rest + lineEnding(l)
			}
		}
		out = append(out, l)
	}
	return []byte(strings.Join(out, ""))
}
