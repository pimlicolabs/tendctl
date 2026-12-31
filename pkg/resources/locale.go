package resources

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

const (
	// localeGen lists the locales locale-gen compiles, on the Debian family.
	localeGen = "/etc/locale.gen"
	// localeSupportedD holds the lists of locales Ubuntu's language packs
	// need, which Ubuntu's locale-gen compiles too.
	localeSupportedD = "/var/lib/locales/supported.d"
)

// localeAliases lists other names of locales, "<alias> <locale>" a line.
// locale-gen hands it to localedef, which stores a locale under its aliases
// too: de_DE also as deutsch and german. Ubuntu 26.04 no longer has it. Unit
// tests point it elsewhere.
var localeAliases = "/usr/share/locale/locale.alias"

// localeSupported are glibc's lists of the locales it can compile, as
// "<locale> <charset>" lines: the distribution's, then the administrator's.
var localeSupported = []string{"/usr/share/i18n/SUPPORTED", "/usr/local/share/i18n/SUPPORTED"}

// localeNameRe is language[_TERRITORY][.codeset][@modifier], as glibc's
// list of supported locales writes names.
var localeNameRe = regexp.MustCompile(`^[a-z]{2,3}(_[A-Z]{2})?(\.[A-Za-z0-9][A-Za-z0-9_-]*)?(@[a-z]+)?$`)

// errLocalesMissing is Create's error on the Debian family while the
// locales package, which brings locale-gen and /etc/locale.gen, is missing.
var errLocalesMissing = errors.New("locales is not installed: install it first, with an apt_package or dnf_package in depends_on")

// LocaleSpec is a compiled locale.
type LocaleSpec struct {
	Name string `hcl:"name" json:"name" plural:"names" doc:"Locale name as glibc's list of supported locales writes it: language[_TERRITORY][.codeset][@modifier], such as \"de_DE.UTF-8\", \"eo\" or \"sr_RS@latin\". Without a codeset a name has its traditional one: \"de_DE\" is ISO-8859-1."`
}

func (s *LocaleSpec) Normalize() error {
	if !localeNameRe.MatchString(s.Name) {
		return fmt.Errorf(`name %q must be a locale name, such as "de_DE.UTF-8": language[_TERRITORY][.codeset][@modifier]; C, C.UTF-8 and POSIX are built in`, s.Name)
	}
	return nil
}

type localeObserved struct {
	// Generated: locale -a lists it.
	Generated bool `json:"generated"`
	// Enabled, on the Debian family alone: an uncommented line in
	// /etc/locale.gen names it.
	Enabled *bool `json:"enabled,omitempty"`
}

type localeImpl struct{}

// Locale manages a compiled locale.
var Locale = resource.Define[LocaleSpec, localeObserved, struct{}]("locale",
	"A compiled locale programs can use, such as \"de_DE.UTF-8\". On the Debian family it is enabled in /etc/locale.gen, so locale-gen keeps it when the locales package (install it first) is upgraded, and compiled with locale-gen. On the RHEL family tend installs its language's langpack, glibc-langpack-<language>. Make it the default with system_locale. Removing it disables and deletes the locale, unless it is the host's default (LANG) or an Ubuntu language pack needs it. On the RHEL family removing it leaves the langpack, which every locale of its language shares: to remove that, manage it with a dnf_package.",
	false, localeImpl{})

// Setting: on the RHEL family there is nothing to delete, since the langpack
// is shared by its language's locales.
func (localeImpl) Setting(*resource.Ctx, *LocaleSpec) bool {
	o, err := facts.ReadOS()
	return err == nil && o.Family != "debian"
}

// ID is the name as locale -a prints it: two spellings of one locale, such
// as de_CH.UTF-8 and de_CH.utf8, are one resource.
func (localeImpl) ID(s *LocaleSpec) string { return normalizeLocale(s.Name) }

// ManagedPaths keeps /etc/locale.gen on the Debian family. On the RHEL
// family the langpack's files are the package's.
func (localeImpl) ManagedPaths(c *resource.Ctx, s *LocaleSpec) ([]string, error) {
	o, err := facts.ReadOS()
	if err != nil || o.Family != "debian" {
		return nil, err
	}
	return []string{localeGen}, nil
}

func (localeImpl) Read(c *resource.Ctx, s *LocaleSpec) (localeObserved, bool, error) {
	var o localeObserved
	host, err := facts.ReadOS()
	if err != nil {
		return o, false, err
	}
	id := normalizeLocale(s.Name)
	if host.Family == "debian" {
		// The locales package may be missing: one apply can install it
		// first. Its removal leaves /etc/locale.gen, and installing it again
		// compiles what is enabled there, so that is there before tend.
		content, gone, err := readLocaleGen()
		if err != nil {
			return o, false, err
		}
		if gone {
			c.Unseen, c.Unmet.Now = true, "locales is not installed"
		}
		_, enabled := genLine(content, id, true)
		o.Enabled = &enabled
		if _, listed := genLine(content, id, false); !listed {
			// SUPPORTED goes with the package.
			installed, err := localesInstalled()
			if err != nil {
				return o, false, err
			}
			if installed {
				if _, err := supportedLine(s.Name, id); err != nil {
					return o, false, err
				}
			}
		}
	}
	if o.Generated, err = localeGenerated(c, id); err != nil {
		return o, false, err
	}
	return o, o.Generated || o.Enabled != nil && *o.Enabled, nil
}

func (localeImpl) Desired(c *resource.Ctx, s *LocaleSpec) (localeObserved, error) {
	o, err := facts.ReadOS()
	if err != nil {
		return localeObserved{}, err
	}
	if o.Family != "debian" {
		return localeObserved{Generated: true}, nil
	}
	return localeObserved{Generated: true, Enabled: new(true)}, nil
}

func (localeImpl) Create(c *resource.Ctx, s *LocaleSpec, existing *localeObserved) (struct{}, error) {
	var current localeObserved
	if existing != nil {
		current = *existing
	}
	return struct{}{}, makeLocale(c, s, current)
}

func (localeImpl) Update(c *resource.Ctx, s *LocaleSpec, current localeObserved, _ struct{}) error {
	return makeLocale(c, s, current)
}

// makeLocale enables the locale and compiles it, or installs its langpack.
func makeLocale(c *resource.Ctx, s *LocaleSpec, current localeObserved) error {
	o, err := facts.ReadOS()
	if err != nil {
		return err
	}
	id := normalizeLocale(s.Name)
	if o.Family != "debian" {
		return installLangpack(c, s, id, current.Generated)
	}
	enabled, err := enableLocaleGen(s, id)
	if err != nil || current.Generated {
		return err
	}
	if err := localeGenerate(c, s, id); err != nil {
		// Left enabled, the next plan would adopt tend's own line.
		if enabled {
			err = errors.Join(err, disableLocaleGen(id))
		}
		return err
	}
	return nil
}

// Delete disables the locale in /etc/locale.gen and deletes it from the
// locale archive. The host's default locale stays as it is: a system_locale
// removed with it leaves LANG, which would name a locale that is gone. One
// that another list still names stays compiled: locale-gen would compile it
// again.
func (localeImpl) Delete(c *resource.Ctx, s *LocaleSpec, _ struct{}) error {
	o, err := facts.ReadOS()
	if err != nil || o.Family != "debian" {
		return err
	}
	id := normalizeLocale(s.Name)
	lang, err := hostLang(c)
	if err != nil {
		return err
	}
	if normalizeLocale(lang) == id {
		c.Logf("%s stays: it is the host's default locale", s.Name)
		return nil
	}
	if err := disableLocaleGen(id); err != nil {
		return err
	}
	list, err := localeListedIn(id)
	if err != nil {
		return err
	}
	if list != "" {
		c.Logf("%s stays: %s lists it", s.Name, list)
		return nil
	}
	names, err := localeArchiveNames(c, id)
	if err != nil || len(names) == 0 {
		return err
	}
	c.Logf("localedef --delete-from-archive %s", strings.Join(names, " "))
	// A name not in the archive is a notice, not an error.
	if _, err := c.Exec("localedef", append([]string{"--delete-from-archive"}, names...)...); err != nil {
		return err
	}
	if left, err := localeGenerated(c, id); err != nil || !left {
		return err
	}
	return fmt.Errorf("%s is compiled outside the locale archive, as with localedef --no-archive: delete its directory in /usr/lib/locale, or forget it (on_remove = \"forget\")", s.Name)
}

// hostLang is the host's default locale once this run is over: the one a
// system_locale in the config sets, else LANG as it is.
func hostLang(c *resource.Ctx) (string, error) {
	if s, ok := c.Declared["system_locale system_locale"].(*SystemLocaleSpec); ok {
		return s.Lang, nil
	}
	path, err := langPath()
	if err != nil {
		return "", err
	}
	content, _, err := readText(path)
	return langOf(content), err
}

// localesInstalled reports whether the locales package is installed:
// locale-gen is on the agent's PATH, and /etc/locale.gen is there.
// /etc/locale.gen alone is not enough: removing the package without
// purging it leaves the file, and takes locale-gen and SUPPORTED.
func localesInstalled() (bool, error) {
	if _, err := exec.LookPath("locale-gen"); err != nil {
		if resource.CommandMissing(err) {
			return false, nil
		}
		return false, err
	}
	if _, err := os.Lstat(localeGen); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// readLocaleGen reads /etc/locale.gen. gone is set while it links to a list
// that is not there because the locales package is not: debconf's "All locales"
// makes it a link to the package's own list, and removing the package leaves
// the link. What it enables comes back with the package.
func readLocaleGen() (content []byte, gone bool, err error) {
	installed, err := localesInstalled()
	if err != nil {
		return nil, false, err
	}
	if _, err := os.Readlink(localeGen); err == nil && !installed {
		if _, err := os.Stat(localeGen); errors.Is(err, fs.ErrNotExist) {
			return nil, true, nil
		}
	}
	content, _, err = readText(localeGen)
	return content, false, err
}

// enableLocaleGen enables the locale id in /etc/locale.gen; changed is
// false when it was. A symlink there is debconf's "All locales", which
// enables every locale of the package's own list: tend reads through it but
// never writes through it.
func enableLocaleGen(s *LocaleSpec, id string) (changed bool, err error) {
	installed, err := localesInstalled()
	if err != nil {
		return false, err
	}
	if !installed {
		return false, errLocalesMissing
	}
	fi, err := os.Lstat(localeGen)
	if err != nil {
		return false, err
	}
	_, err = editFile(localeGen, nil, "", func(old []byte) ([]byte, error) {
		out, err := enableLocale(old, id, func() (genEntry, error) { return supportedLine(s.Name, id) })
		if err != nil {
			return nil, err
		}
		changed = !bytes.Equal(out, old)
		if changed && fi.Mode()&os.ModeSymlink != 0 {
			target, _ := os.Readlink(localeGen)
			return nil, fmt.Errorf("%s links to %s (debconf's \"All locales\"): tend does not write through it", localeGen, target)
		}
		return out, nil
	})
	return changed && err == nil, err
}

// disableLocaleGen disables the locale id in a regular /etc/locale.gen. A
// symlink there is the package's own list, which tend never writes.
func disableLocaleGen(id string) error {
	fi, err := os.Lstat(localeGen)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !fi.Mode().IsRegular() {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = editFile(localeGen, nil, "", func(old []byte) ([]byte, error) { return disableLocale(old, id), nil })
	return err
}

// localeGenerate compiles what /etc/locale.gen enables and does not load
// yet, keeping the archive: plain locale-gen deletes it first and compiles
// everything again, with no locale loadable meanwhile. locale-gen ignores
// localedef's failures, so the locale is looked for afterwards.
func localeGenerate(c *resource.Ctx, s *LocaleSpec, id string) error {
	c.Logf("locale-gen --keep-existing")
	out, err := c.Exec("locale-gen", "--keep-existing")
	if err != nil {
		return err
	}
	ok, err := localeGenerated(c, id)
	if err != nil || ok {
		return err
	}
	return fmt.Errorf("locale-gen did not compile %s:\n%s", s.Name, c.Shown(strings.TrimSpace(out)))
}

// localeListedIn is the list that has locale-gen compile the locale id, or
// "": /etc/locale.gen, or a list of an Ubuntu language pack.
func localeListedIn(id string) (string, error) {
	content, _, err := readLocaleGen()
	if err != nil {
		return "", err
	}
	if _, ok := genLine(content, id, true); ok {
		return localeGen, nil
	}
	entries, err := os.ReadDir(localeSupportedD)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		list := filepath.Join(localeSupportedD, e.Name())
		content, _, err := readText(list)
		if err != nil {
			return "", err
		}
		if _, ok := genLine(content, id, true); ok {
			return list, nil
		}
	}
	return "", nil
}

// installLangpack installs the langpack of the locale's language unless
// the locale is generated. A langpack that turns out not to provide the
// locale, such as glibc-langpack-de for de_XX.UTF-8, is removed again when
// tend installed it.
func installLangpack(c *resource.Ctx, s *LocaleSpec, id string, generated bool) error {
	if generated {
		return nil
	}
	pkg := "glibc-langpack-" + localeLanguage(s.Name)
	_, had, err := rpmInstalled(c, pkg)
	if err != nil {
		return err
	}
	if err := dnfMakecache(c, false); err != nil {
		return err
	}
	c.Logf("dnf install %s", pkg)
	if _, err := dnf(c, "install", pkg); err != nil {
		return err
	}
	ok, err := localeGenerated(c, id)
	if err != nil || ok {
		return err
	}
	err = fmt.Errorf("%s does not provide %q", pkg, s.Name)
	if !had {
		c.Logf("dnf remove %s", pkg)
		if _, rerr := dnf(c, "remove", pkg); rerr != nil {
			err = fmt.Errorf("%w; removing %s again failed: %v", err, pkg, rerr)
		}
	}
	return err
}

// localeGenerated reports whether locale -a lists the locale id.
func localeGenerated(c *resource.Ctx, id string) (bool, error) {
	out, err := c.Exec("locale", "-a")
	if err != nil {
		return false, err
	}
	return localeListed(out, id), nil
}

// localeListed reports whether a line of locale -a's output names the
// locale id.
func localeListed(out, id string) bool {
	for line := range strings.Lines(out) {
		if normalizeLocale(strings.TrimSpace(line)) == id {
			return true
		}
	}
	return false
}

// normalizeLocale is name with its codeset normalized as glibc does, the
// form locale -a prints: de_CH.UTF-8 is de_CH.utf8. A name without a
// codeset is returned as it is.
func normalizeLocale(name string) string {
	base, modifier, hasModifier := strings.Cut(name, "@")
	lang, codeset, hasCodeset := strings.Cut(base, ".")
	if !hasCodeset || codeset == "" {
		return name
	}
	out := lang + "." + normalizeCodeset(codeset)
	if hasModifier {
		out += "@" + modifier
	}
	return out
}

// normalizeCodeset is glibc's _nl_normalize_codeset: the letters,
// lowercased, and digits of a codeset, with "iso" in front of one that is
// digits only. UTF-8 is utf8, 8859-1 is iso88591.
func normalizeCodeset(codeset string) string {
	var b strings.Builder
	letters := false
	for _, r := range codeset {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
			letters = true
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r - 'A' + 'a')
			letters = true
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	if !letters {
		return "iso" + b.String()
	}
	return b.String()
}

// localeLanguage is a locale name's language: the name up to the first _,
// . or @.
func localeLanguage(name string) string {
	if i := strings.IndexAny(name, "_.@"); i >= 0 {
		return name[:i]
	}
	return name
}

// localeArchiveNames are the names localedef stored the locale id under,
// while locale -a lists it (archiveNames), and their aliases. The charset is the compiled
// locale's own, glibc's charmap, which localedef named the alias after:
// /etc/locale.gen may have lost the line.
func localeArchiveNames(c *resource.Ctx, id string) ([]string, error) {
	listed, err := localeGenerated(c, id)
	if err != nil || !listed {
		return nil, err
	}
	charset := ""
	if base, _, _ := strings.Cut(id, "@"); !strings.Contains(base, ".") {
		out, err := c.Run(resource.Command{Name: "locale", Args: []string{"charmap"}, Env: []string{"LC_ALL=" + id}})
		if err != nil {
			return nil, err
		}
		charset = strings.TrimSpace(out)
	}
	names := archiveNames(id, charset)
	content, _, err := readText(localeAliases)
	if err != nil {
		return nil, err
	}
	return append(names, aliasesOf(content, names)...), nil
}

// aliasesOf are the aliases that content, in locale.alias's format, gives
// the locales names, as written there: localedef does not normalize them.
func aliasesOf(content []byte, names []string) []string {
	var aliases []string
	for line := range strings.Lines(string(content)) {
		f := strings.Fields(line)
		if len(f) == 2 && !strings.HasPrefix(f[0], "#") && slices.Contains(names, normalizeLocale(f[1])) {
			aliases = append(aliases, f[0])
		}
	}
	return aliases
}

// archiveNames are the names localedef stored the locale id under: the id,
// and for a name without a codeset also the name with the codeset of its
// charset, which localedef adds: eo and eo.utf8, sr_RS@latin and
// sr_RS.utf8@latin.
func archiveNames(id, charset string) []string {
	base, modifier, hasModifier := strings.Cut(id, "@")
	if strings.Contains(base, ".") || charset == "" {
		return []string{id}
	}
	alias := base + "." + normalizeCodeset(charset)
	if hasModifier {
		alias += "@" + modifier
	}
	return []string{id, alias}
}

// genEntry is a line of /etc/locale.gen, or of another list in its format,
// that names a locale: "<locale> <charset>", enabled, or commented out with
// leading #s.
type genEntry struct {
	// Index is the line's index among splitLines of the content.
	Index           int
	Locale, Charset string
	Enabled         bool
}

// parseLocaleGen reads content as locale-gen reads /etc/locale.gen: a line
// whose first character after leading blanks is not # is enabled, and
// holds the locale and its charset. A commented line names a locale when,
// less its leading #s and blanks, it is two fields too.
func parseLocaleGen(content []byte) []genEntry {
	var entries []genEntry
	for i, l := range splitLines(content) {
		text := strings.TrimLeft(lineText(l), " \t")
		f := strings.Fields(strings.TrimLeft(text, "# \t"))
		if len(f) != 2 {
			continue
		}
		entries = append(entries, genEntry{Index: i, Locale: f[0], Charset: f[1], Enabled: !strings.HasPrefix(text, "#")})
	}
	return entries
}

// genLine returns the first line of content, in /etc/locale.gen's format,
// that names the locale id: an enabled one when enabled is set, else one
// enabled or commented out.
func genLine(content []byte, id string, enabled bool) (genEntry, bool) {
	for _, e := range parseLocaleGen(content) {
		if (e.Enabled || !enabled) && normalizeLocale(e.Locale) == id {
			return e, true
		}
	}
	return genEntry{}, false
}

// supportedLine is the line glibc's lists of supported locales have for the
// locale id, which name spells.
func supportedLine(name, id string) (genEntry, error) {
	for _, path := range localeSupported {
		content, _, err := readText(path)
		if err != nil {
			return genEntry{}, err
		}
		if e, ok := genLine(content, id, true); ok {
			return e, nil
		}
	}
	return genEntry{}, fmt.Errorf("locale %q is not in %s or %s", name, localeSupported[0], localeSupported[1])
}

// enableLocale returns content, in /etc/locale.gen's format, with the
// locale id enabled: the first line that names it, commented out, becomes
// "<locale> <charset>", the form the locales package writes; without one,
// supported's line is appended. Content that enables it already comes back
// as it is.
func enableLocale(content []byte, id string, supported func() (genEntry, error)) ([]byte, error) {
	if _, ok := genLine(content, id, true); ok {
		return content, nil
	}
	lines := splitLines(content)
	if e, ok := genLine(content, id, false); ok {
		lines[e.Index] = e.Locale + " " + e.Charset + lineEnding(lines[e.Index])
		return []byte(strings.Join(lines, "")), nil
	}
	e, err := supported()
	if err != nil {
		return nil, err
	}
	if n := len(lines); n > 0 && lineEnding(lines[n-1]) == "" {
		lines[n-1] += "\n"
	}
	lines = append(lines, e.Locale+" "+e.Charset+"\n")
	return []byte(strings.Join(lines, "")), nil
}

// disableLocale returns content with every line that enables the locale id
// commented out as the locales package does it, "# " in front.
func disableLocale(content []byte, id string) []byte {
	lines := splitLines(content)
	for _, e := range parseLocaleGen(content) {
		if e.Enabled && normalizeLocale(e.Locale) == id {
			lines[e.Index] = "# " + lines[e.Index]
		}
	}
	return []byte(strings.Join(lines, ""))
}

// SystemLocaleSpec is the host's default locale.
type SystemLocaleSpec struct {
	Lang string `hcl:"lang" json:"lang" doc:"The locale, such as \"en_US.UTF-8\" or \"C.UTF-8\"."`
}

func (s *SystemLocaleSpec) Normalize() error {
	switch s.Lang {
	case "C", "C.UTF-8", "C.utf8", "POSIX":
		return nil
	}
	if !localeNameRe.MatchString(s.Lang) {
		return fmt.Errorf(`lang %q must be a locale name, such as "en_US.UTF-8": language[_TERRITORY][.codeset][@modifier], or C, C.UTF-8 or POSIX`, s.Lang)
	}
	return nil
}

type systemLocaleObserved struct {
	// Lang is LANG in the file; "" when unset.
	Lang string `json:"lang"`
}

type systemLocaleImpl struct{}

// SystemLocale manages the host's default locale.
var SystemLocale = resource.Define[SystemLocaleSpec, systemLocaleObserved, struct{}]("system_locale",
	"The host's default locale: LANG in /etc/locale.conf (/etc/default/locale on the Debian family), which logins and services get. Where systemd runs, tend also gives the new LANG to services started next, and stops systemd-localed if it is running, so that it reads the file when next asked. One per host. Other variables there, such as LC_TIME, are left alone. The locale must exist: create it with a locale resource first. Removing it leaves LANG as it is.",
	false, systemLocaleImpl{})

// Setting: every host has a default locale, C when LANG is unset.
func (systemLocaleImpl) Setting(*resource.Ctx, *SystemLocaleSpec) bool { return true }

// ID is the type's name: a host has one default locale.
func (systemLocaleImpl) ID(s *SystemLocaleSpec) string { return "system_locale" }

// ManagedPaths keeps the LANG file, and where it is a symlink, as on Debian
// 13 and Ubuntu 24.04, the file it names, which is the one tend edits.
func (systemLocaleImpl) ManagedPaths(c *resource.Ctx, s *SystemLocaleSpec) ([]string, error) {
	path, err := langPath()
	if err != nil {
		return nil, err
	}
	return followLinks(path), nil
}

// Read: every host has a default locale, also one without the file, whose
// LANG is unset.
func (systemLocaleImpl) Read(c *resource.Ctx, s *SystemLocaleSpec) (systemLocaleObserved, bool, error) {
	path, err := langPath()
	if err != nil {
		return systemLocaleObserved{}, false, err
	}
	content, _, err := readText(path)
	if err != nil {
		return systemLocaleObserved{}, false, err
	}
	return systemLocaleObserved{Lang: langOf(content)}, true, nil
}

func (systemLocaleImpl) Desired(c *resource.Ctx, s *SystemLocaleSpec) (systemLocaleObserved, error) {
	return systemLocaleObserved{Lang: s.Lang}, nil
}

func (systemLocaleImpl) Create(c *resource.Ctx, s *SystemLocaleSpec, existing *systemLocaleObserved) (struct{}, error) {
	if existing.Lang == s.Lang {
		return struct{}{}, nil
	}
	return struct{}{}, setLang(c, s.Lang)
}

func (systemLocaleImpl) Update(c *resource.Ctx, s *SystemLocaleSpec, _ systemLocaleObserved, _ struct{}) error {
	return setLang(c, s.Lang)
}

// Delete leaves LANG: a host always has a default locale.
func (systemLocaleImpl) Delete(*resource.Ctx, *SystemLocaleSpec, struct{}) error { return nil }

// setLang makes lang, which must exist, the host's default locale.
func setLang(c *resource.Ctx, lang string) error {
	path, err := langPath()
	if err != nil {
		return err
	}
	if err := checkLang(c, lang); err != nil {
		return err
	}
	return writeLang(c, path, lang)
}

// langPath is the file the host's default locale is in.
func langPath() (string, error) {
	o, err := facts.ReadOS()
	if err != nil {
		return "", err
	}
	return langFile(o.Family), nil
}

// langFile is the file the default locale is in on a family: pam_env reads
// /etc/default/locale on the Debian family, which links it to
// /etc/locale.conf, systemd's, since Debian 13 and Ubuntu 24.04.
func langFile(family string) string {
	if family == "debian" {
		return "/etc/default/locale"
	}
	return "/etc/locale.conf"
}

// checkLang fails unless locale -a lists lang.
func checkLang(c *resource.Ctx, lang string) error {
	out, err := c.Exec("locale", "-a")
	if err != nil {
		return err
	}
	if !localeListed(out, normalizeLocale(lang)) {
		return fmt.Errorf("locale %q is not available: add a locale resource for it and depends_on", lang)
	}
	return nil
}

// writeLang sets LANG in the file, creating it, 0644 root:root, when it is
// missing. A symlink is followed. Where systemd runs, it also tells PID 1,
// which passes LANG to the services it starts next, and stops
// systemd-localed, which caches the file. PID 1 comes first: should that
// fail, the file still differs, so the next apply tries again. A localed
// that does not stop is logged, as in stopTimedated: the file is written.
func writeLang(c *resource.Ctx, path, lang string) error {
	booted := systemdBooted()
	if booted {
		if _, err := c.Exec("systemctl", "set-environment", "LANG="+lang); err != nil {
			return err
		}
	}
	if _, err := editFile(path, &idMeta{UID: 0, GID: 0, Mode: 0o644}, "", func(old []byte) ([]byte, error) {
		return setLangLine(old, "LANG="+lang), nil
	}); err != nil {
		return err
	}
	if booted {
		if err := stopRunning(c, "systemd-localed.service"); err != nil {
			c.Logf("localectl shows the old LANG until systemd-localed exits, 30 s after its last request: %v", err)
		}
	}
	return nil
}

// isLangLine reports whether a line, less its leading blanks, sets LANG.
func isLangLine(line string) bool {
	return strings.HasPrefix(strings.TrimLeft(line, " \t"), "LANG=")
}

// langLine is the last line of content that sets LANG, without its line
// break, or "".
func langLine(content []byte) string {
	line := ""
	for _, l := range splitLines(content) {
		if isLangLine(l) {
			line = lineText(l)
		}
	}
	return line
}

// langOf is the value of the last LANG line of content, trimmed, with one
// pair of surrounding quotes stripped: LANG="C.UTF-8" is C.UTF-8. "" when
// no line sets LANG.
func langOf(content []byte) string {
	_, v, _ := strings.Cut(langLine(content), "=")
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		v = v[1 : len(v)-1]
	}
	return v
}

// setLangLine is content with its last LANG line replaced by line, keeping
// its line break, or with line appended when no line sets LANG. Every other
// line stays, earlier LANG lines too.
func setLangLine(content []byte, line string) []byte {
	lines := splitLines(content)
	for i, l := range slices.Backward(lines) {
		if isLangLine(l) {
			lines[i] = line + lineEnding(l)
			return []byte(strings.Join(lines, ""))
		}
	}
	if n := len(lines); n > 0 && lineEnding(lines[n-1]) == "" {
		lines[n-1] += "\n"
	}
	return []byte(strings.Join(append(lines, line+"\n"), ""))
}
