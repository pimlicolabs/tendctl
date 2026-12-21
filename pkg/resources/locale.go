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
	"github.com/pimlicolabs/tendctl/pkg/state"
)

const (
	// localeGen lists the locales locale-gen compiles, on the Debian family.
	localeGen = "/etc/locale.gen"
	// localeSupportedD holds the lists of locales Ubuntu's language packs
	// need, which Ubuntu's locale-gen compiles too.
	localeSupportedD = "/var/lib/locales/supported.d"
)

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
	Name string `hcl:"name" json:"name" doc:"Locale name as glibc's list of supported locales writes it: language[_TERRITORY][.codeset][@modifier], such as \"de_DE.UTF-8\", \"eo\" or \"sr_RS@latin\". Without a codeset a name has its traditional one: \"de_DE\" is ISO-8859-1."`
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

// localeData is what the Debian family had before tend managed the locale,
// which removal puts back; it is empty on the RHEL family. Empty, as tend
// own leaves it, it records nothing to put back: removal disables the
// locale and deletes it, as one tend created.
type localeData struct {
	// Generated: it was compiled.
	Generated bool `json:"generated,omitempty"`
	// Enabled: a line of /etc/locale.gen enabled it.
	Enabled bool `json:"enabled,omitempty"`
	// Line is the commented line of /etc/locale.gen that named it, as it
	// was, when none enabled it.
	Line string `json:"line,omitempty"`
	// Unlisted: no line of /etc/locale.gen named it, and tend added one.
	Unlisted bool `json:"unlisted,omitempty"`
}

type localeImpl struct{}

// Locale manages a compiled locale.
var Locale = resource.Define[LocaleSpec, localeObserved, localeData]("locale",
	"A compiled locale programs can use, such as \"de_DE.UTF-8\". On the Debian family it is enabled in /etc/locale.gen, so locale-gen keeps it when the locales package (install it first) is upgraded, and compiled with locale-gen. On the RHEL family tend installs its language's langpack, glibc-langpack-<language>. Removing it disables and deletes a locale tend compiled, and leaves an adopted one as it was. On the RHEL family removing it leaves the langpack installed, since every locale of its language shares it: to remove the langpack, manage it with a dnf_package. Make it the default with system_locale.",
	false, localeImpl{})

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
		// Without the locales package: absent, so that one apply can
		// install it first.
		installed, err := localesInstalled()
		if err != nil || !installed {
			return o, false, err
		}
		content, exists, err := readText(localeGen)
		if err != nil || !exists {
			return o, false, err
		}
		_, enabled := genLine(content, id, true)
		o.Enabled = &enabled
		if _, listed := genLine(content, id, false); !listed {
			if _, err := supportedLine(s.Name, id); err != nil {
				return o, false, err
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

func (localeImpl) Create(c *resource.Ctx, s *LocaleSpec, existing *localeObserved) (localeData, error) {
	o, err := facts.ReadOS()
	if err != nil {
		return localeData{}, err
	}
	id := normalizeLocale(s.Name)
	generated := existing != nil && existing.Generated
	if o.Family != "debian" {
		return localeData{}, installLangpack(c, s, id, generated)
	}
	d, err := enableLocaleGen(s, id)
	if err != nil {
		return localeData{}, err
	}
	d.Generated = generated
	if !generated {
		if err := localeGenerate(c, s, id); err != nil {
			// A failed Create leaves nothing: the line goes back.
			if uerr := disableLocaleGen(id, d); uerr != nil {
				err = fmt.Errorf("%w\nputting /etc/locale.gen back failed: %v", err, uerr)
			}
			return localeData{}, err
		}
	}
	return d, nil
}

func (localeImpl) Update(c *resource.Ctx, s *LocaleSpec, current localeObserved, _ localeData) error {
	o, err := facts.ReadOS()
	if err != nil {
		return err
	}
	id := normalizeLocale(s.Name)
	if o.Family != "debian" {
		return installLangpack(c, s, id, current.Generated)
	}
	if _, err := enableLocaleGen(s, id); err != nil {
		return err
	}
	if current.Generated {
		return nil
	}
	return localeGenerate(c, s, id)
}

// Delete works from d, whatever the ownership: /etc/locale.gen is the
// package's, and tend puts back what d recorded of it. An empty d, as tend
// own leaves it, disables and deletes the locale, as for one tend created.
// A locale compiled before tend stays, and so does one another list still
// names: locale-gen would compile it again.
func (localeImpl) Delete(c *resource.Ctx, s *LocaleSpec, _ state.Ownership, d localeData) error {
	o, err := facts.ReadOS()
	if err != nil || o.Family != "debian" {
		// The RHEL family: the langpack stays, for the other locales of its
		// language.
		return err
	}
	id := normalizeLocale(s.Name)
	if err := disableLocaleGen(id, d); err != nil {
		return err
	}
	if d.Generated {
		return nil
	}
	kept, err := localeKept(id)
	if err != nil || kept {
		return err
	}
	names, err := localeArchiveNames(c, id)
	if err != nil || len(names) == 0 {
		return err
	}
	c.Logf("localedef --delete-from-archive %s", strings.Join(names, " "))
	// A name not in the archive is a notice, not an error.
	_, err = c.Exec("localedef", append([]string{"--delete-from-archive"}, names...)...)
	return err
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

// enableLocaleGen enables the locale id in /etc/locale.gen and returns what
// the file had for it before. A symlink there is debconf's "All locales",
// which enables every locale of the package's own list: tend reads through
// it but never writes through it.
func enableLocaleGen(s *LocaleSpec, id string) (localeData, error) {
	installed, err := localesInstalled()
	if err != nil {
		return localeData{}, err
	}
	if !installed {
		return localeData{}, errLocalesMissing
	}
	fi, err := os.Lstat(localeGen)
	if err != nil {
		return localeData{}, err
	}
	var d localeData
	_, err = editFile(localeGen, nil, "", func(old []byte) ([]byte, error) {
		out, changes, err := enableLocale(old, id, func() (genEntry, error) { return supportedLine(s.Name, id) })
		if err != nil {
			return nil, err
		}
		if fi.Mode()&os.ModeSymlink != 0 && !bytes.Equal(out, old) {
			target, _ := os.Readlink(localeGen)
			return nil, fmt.Errorf("%s links to %s (debconf's \"All locales\"): tend does not write through it", localeGen, target)
		}
		d = changes
		return out, nil
	})
	return d, err
}

// disableLocaleGen puts back what d recorded of a regular /etc/locale.gen
// (disableLocale). A missing one has nothing to undo, nor has a symlink:
// the file tend edited was replaced by the package's own list.
func disableLocaleGen(id string, d localeData) error {
	fi, err := os.Lstat(localeGen)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !fi.Mode().IsRegular() {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = editFile(localeGen, nil, "", func(old []byte) ([]byte, error) { return disableLocale(old, id, d), nil })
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
	return fmt.Errorf("locale-gen did not compile %s:\n%s", s.Name, strings.TrimSpace(out))
}

// localeKept reports whether a list locale-gen compiles still names the
// locale id: /etc/locale.gen, enabled, or a list of an Ubuntu language
// pack.
func localeKept(id string) (bool, error) {
	content, _, err := readText(localeGen)
	if err != nil {
		return false, err
	}
	if _, ok := genLine(content, id, true); ok {
		return true, nil
	}
	entries, err := os.ReadDir(localeSupportedD)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		content, _, err := readText(filepath.Join(localeSupportedD, e.Name()))
		if err != nil {
			return false, err
		}
		if _, ok := genLine(content, id, true); ok {
			return true, nil
		}
	}
	return false, nil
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
// while locale -a lists it (archiveNames). The charset is the compiled
// locale's own, glibc's charmap, which localedef named the alias after:
// neither /etc/locale.gen, which may have lost the line, nor undo data,
// which tend own clears, is needed.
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
	return archiveNames(id, charset), nil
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
// locale id enabled, and what content had for it: the first line that
// names it, commented out, becomes "<locale> <charset>", the form the
// locales package writes; without one, supported's line is appended.
// Content that enables it already comes back as it is.
func enableLocale(content []byte, id string, supported func() (genEntry, error)) ([]byte, localeData, error) {
	if _, ok := genLine(content, id, true); ok {
		return content, localeData{Enabled: true}, nil
	}
	lines := splitLines(content)
	if e, ok := genLine(content, id, false); ok {
		d := localeData{Line: lineText(lines[e.Index])}
		lines[e.Index] = e.Locale + " " + e.Charset + lineEnding(lines[e.Index])
		return []byte(strings.Join(lines, "")), d, nil
	}
	e, err := supported()
	if err != nil {
		return nil, localeData{}, err
	}
	if n := len(lines); n > 0 && lineEnding(lines[n-1]) == "" {
		lines[n-1] += "\n"
	}
	lines = append(lines, e.Locale+" "+e.Charset+"\n")
	return []byte(strings.Join(lines, "")), localeData{Unlisted: true}, nil
}

// disableLocale puts back what d recorded content had for the locale id,
// in place of the first line that enables it: that line goes when no line
// named the locale, or becomes the commented line that did. When d records
// nothing, as after tend own, the line is commented out as the locales
// package does it, "# " in front. Content that had it enabled, or that
// enables it no more, comes back as it is.
func disableLocale(content []byte, id string, d localeData) []byte {
	if d.Enabled {
		return content
	}
	e, ok := genLine(content, id, true)
	if !ok {
		return content
	}
	lines := splitLines(content)
	switch {
	case d.Unlisted:
		lines = slices.Delete(lines, e.Index, e.Index+1)
	case d.Line != "":
		lines[e.Index] = d.Line + lineEnding(lines[e.Index])
	default:
		lines[e.Index] = "# " + lines[e.Index]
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

type systemLocaleData struct {
	// Line is the file's LANG line before tend, as it was, such as
	// LANG="C.UTF-8"; "" when LANG was unset.
	Line string `json:"line,omitempty"`
}

type systemLocaleImpl struct{}

// SystemLocale manages the host's default locale.
var SystemLocale = resource.Define[SystemLocaleSpec, systemLocaleObserved, systemLocaleData]("system_locale",
	"The host's default locale: LANG in /etc/locale.conf (/etc/default/locale on the Debian family), which logins and services get. tend writes the file, then, where systemd runs, gives the new LANG to services started next and stops systemd-localed if it is running, so that it reads the file when next asked. One per host. Other variables there, such as LC_TIME, are left alone. The locale must exist: create it with a locale resource first. Removing it restores the LANG the host had before.",
	false, systemLocaleImpl{})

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

// Create records the LANG line the file has at apply time, so that removal
// puts it back as it was.
func (systemLocaleImpl) Create(c *resource.Ctx, s *SystemLocaleSpec, _ *systemLocaleObserved) (systemLocaleData, error) {
	path, err := langPath()
	if err != nil {
		return systemLocaleData{}, err
	}
	content, _, err := readText(path)
	if err != nil {
		return systemLocaleData{}, err
	}
	d := systemLocaleData{Line: langLine(content)}
	if langOf(content) == s.Lang {
		return d, nil
	}
	if err := checkLang(c, s.Lang); err != nil {
		return systemLocaleData{}, err
	}
	if err := writeLangLine(path, "LANG="+s.Lang); err != nil {
		return systemLocaleData{}, err
	}
	if err := announceLang(c, path, s.Lang); err != nil {
		// A failed Create leaves nothing: the host keeps its LANG.
		if uerr := restoreLang(c, path, d); uerr != nil {
			err = fmt.Errorf("%w\nputting %s back failed: %v", err, path, uerr)
		}
		return systemLocaleData{}, err
	}
	return d, nil
}

func (systemLocaleImpl) Update(c *resource.Ctx, s *SystemLocaleSpec, _ systemLocaleObserved, _ systemLocaleData) error {
	path, err := langPath()
	if err != nil {
		return err
	}
	if err := checkLang(c, s.Lang); err != nil {
		return err
	}
	if err := writeLangLine(path, "LANG="+s.Lang); err != nil {
		return err
	}
	return announceLang(c, path, s.Lang)
}

// Delete restores the LANG line Create found, from d, whatever the
// ownership, without checking that its locale still exists.
func (systemLocaleImpl) Delete(c *resource.Ctx, s *SystemLocaleSpec, _ state.Ownership, d systemLocaleData) error {
	path, err := langPath()
	if err != nil {
		return err
	}
	return restoreLang(c, path, d)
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

// writeLangLine makes line the file's last LANG line, creating the file,
// 0644 root:root, when it is missing. A symlink is followed.
func writeLangLine(path, line string) error {
	_, err := editFile(path, &idMeta{UID: 0, GID: 0, Mode: 0o644}, "", func(old []byte) ([]byte, error) {
		return setLangLine(old, line), nil
	})
	return err
}

// announceLang tells systemd, where it runs, that LANG is now lang: PID 1
// passes it to the services it starts next, and systemd-localed, which
// caches the file, is stopped. It then checks that the file says lang.
func announceLang(c *resource.Ctx, path, lang string) error {
	if systemdBooted() {
		if _, err := c.Exec("systemctl", "set-environment", "LANG="+lang); err != nil {
			return err
		}
		if err := stopLocaled(c); err != nil {
			return err
		}
	}
	content, _, err := readText(path)
	if err != nil {
		return err
	}
	if got := langOf(content); got != lang {
		return fmt.Errorf("%s sets LANG=%q after tend wrote %q", path, got, lang)
	}
	return nil
}

// restoreLang puts back the LANG line d recorded, or, when LANG was unset,
// deletes every LANG line, and the file too when tend created it and
// nothing else is left in it. Running it again changes nothing.
func restoreLang(c *resource.Ctx, path string, d systemLocaleData) error {
	if d.Line != "" {
		if err := writeLangLine(path, d.Line); err != nil {
			return err
		}
		return announceLang(c, path, langOf([]byte(d.Line)))
	}
	if _, err := os.Stat(path); err == nil {
		drop, err := dropEmptied(c, path)
		if err != nil {
			return err
		}
		emptied := false
		_, err = editFile(path, nil, "", func(old []byte) ([]byte, error) {
			out := dropLangLines(old)
			if drop && len(out) == 0 {
				emptied = true
				return old, nil
			}
			return out, nil
		})
		if err != nil {
			return err
		}
		if emptied {
			if err := removeFile(path); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if !systemdBooted() {
		return nil
	}
	if _, err := c.Exec("systemctl", "unset-environment", "LANG"); err != nil {
		return err
	}
	return stopLocaled(c)
}

// stopLocaled stops a running systemd-localed, which caches the LANG file:
// the next localectl or D-Bus call starts it again, and it reads the file.
// A stop, not a restart: restarts count against systemd's start limit (5
// in 10 s), which a few changes in a row reach, and a restarted localed
// runs on for its idle timeout, so the next change restarts it again; and
// before systemd 255 try-restart fails on a masked unit, while stop works
// on one. Where localed is not running, nothing is done.
func stopLocaled(c *resource.Ctx) error {
	if _, err := c.Exec("systemctl", "is-active", "--quiet", "systemd-localed.service"); err != nil {
		return nil
	}
	_, err := c.Exec("systemctl", "stop", "systemd-localed.service")
	return err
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

// dropLangLines is content without the lines that set LANG.
func dropLangLines(content []byte) []byte {
	lines := slices.DeleteFunc(splitLines(content), isLangLine)
	return []byte(strings.Join(lines, ""))
}
