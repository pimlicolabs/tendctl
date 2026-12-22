package resources

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestLocaleNormalize(t *testing.T) {
	// Every name of Debian 13's list of supported locales but C.UTF-8,
	// which is built in.
	supported, err := os.ReadFile("testdata/locale/SUPPORTED")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range parseLocaleGen(supported) {
		s := LocaleSpec{Name: e.Locale}
		err := s.Normalize()
		if e.Locale == "C.UTF-8" {
			if err == nil {
				t.Errorf("C.UTF-8 accepted")
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", e.Locale, err)
		}
		n++
	}
	if n != 508 {
		t.Errorf("checked %d names, want 508", n)
	}
	for _, name := range []string{"en_US@iso", "tok", "ca_ES.UTF-8@valencia", "de_DE.ISO-8859-15@euro", "de_CH.utf8"} {
		s := LocaleSpec{Name: name}
		if err := s.Normalize(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"", "C", "C.UTF-8", "C.utf8", "POSIX", "de_de", "DE_DE", "de DE", "de_DE.UTF-8 ", "../x", "de_DE/x", `de"DE`, "de_DE.", "de_DE.UTF-8@", "de_DE@Euro", "deutsch_DE", "d_DE", "de_DEU", "de_DE.-8"} {
		s := LocaleSpec{Name: name}
		err := s.Normalize()
		if err == nil || !strings.Contains(err.Error(), `must be a locale name, such as "de_DE.UTF-8": language[_TERRITORY][.codeset][@modifier]; C, C.UTF-8 and POSIX are built in`) {
			t.Errorf("%q: %v", name, err)
		}
	}

	// system_locale takes the same names, and the built-in ones.
	for _, lang := range []string{"C", "C.UTF-8", "C.utf8", "POSIX", "en_US.UTF-8", "eo", "sr_RS@latin"} {
		s := SystemLocaleSpec{Lang: lang}
		if err := s.Normalize(); err != nil {
			t.Errorf("%s: %v", lang, err)
		}
	}
	for _, lang := range []string{"", "c", "C.UTF8", "posix", "de_de", "de DE", "en_US.UTF-8\"", "$(id)", "en_US.UTF-8;x"} {
		s := SystemLocaleSpec{Lang: lang}
		err := s.Normalize()
		if err == nil || !strings.Contains(err.Error(), `lang `) || !strings.Contains(err.Error(), "or C, C.UTF-8 or POSIX") {
			t.Errorf("%q: %v", lang, err)
		}
	}
}

func TestNormalizeLocaleName(t *testing.T) {
	for in, want := range map[string]string{
		"de_CH.UTF-8":            "de_CH.utf8",
		"de_CH.utf8":             "de_CH.utf8",
		"de_DE.ISO-8859-15":      "de_DE.iso885915",
		"de_DE.ISO-8859-15@euro": "de_DE.iso885915@euro",
		"ka_GE.GEORGIAN-PS":      "ka_GE.georgianps",
		"de_DE.8859-1":           "de_DE.iso88591",
		"zh_CN.GB18030":          "zh_CN.gb18030",
		"eo":                     "eo",
		"en_IN":                  "en_IN",
		"sr_RS@latin":            "sr_RS@latin",
		"en_US@iso":              "en_US@iso",
		"C.UTF-8":                "C.utf8",
		"C":                      "C",
		"POSIX":                  "POSIX",
		"de_DE.":                 "de_DE.",
	} {
		if got := normalizeLocale(in); got != want {
			t.Errorf("normalizeLocale(%q) = %q, want %q", in, got, want)
		}
	}
	// The ID is the normalized name, so two spellings are one resource.
	if a, b := (localeImpl{}).ID(&LocaleSpec{Name: "de_CH.UTF-8"}), (localeImpl{}).ID(&LocaleSpec{Name: "de_CH.utf8"}); a != "de_CH.utf8" || a != b {
		t.Errorf("IDs %q and %q", a, b)
	}
}

func TestLangpack(t *testing.T) {
	for in, want := range map[string]string{
		"sr_RS@latin":    "sr",
		"tok":            "tok",
		"ca_ES@valencia": "ca",
		"de_CH.UTF-8":    "de",
		"eo.UTF-8":       "eo",
		"yue_HK":         "yue",
	} {
		if got := localeLanguage(in); got != want {
			t.Errorf("localeLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseLocaleGen(t *testing.T) {
	content := "# This file lists locales that you wish to have built.\n" +
		"\n" +
		"# de_CH ISO-8859-1\n" +
		"#  de_CH.UTF-8 UTF-8\n" +
		"##eo UTF-8\n" +
		"  en_US.UTF-8 UTF-8\n" +
		"\tfr_FR.UTF-8\tUTF-8\r\n" +
		"de_DE\n" +
		"pt_BR ISO-8859-1 extra\n" +
		"# Esperanto, in a comment\n" +
		"sr_RS@latin UTF-8"
	want := []genEntry{
		{Index: 2, Locale: "de_CH", Charset: "ISO-8859-1"},
		{Index: 3, Locale: "de_CH.UTF-8", Charset: "UTF-8"},
		{Index: 4, Locale: "eo", Charset: "UTF-8"},
		{Index: 5, Locale: "en_US.UTF-8", Charset: "UTF-8", Enabled: true},
		{Index: 6, Locale: "fr_FR.UTF-8", Charset: "UTF-8", Enabled: true},
		{Index: 10, Locale: "sr_RS@latin", Charset: "UTF-8", Enabled: true},
	}
	if got := parseLocaleGen([]byte(content)); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if parseLocaleGen(nil) != nil {
		t.Error("nil content has entries")
	}

	// genLine compares normalized names.
	for _, c := range []struct {
		id              string
		enabled, listed bool
	}{
		{"de_CH.utf8", false, true},
		{"de_CH", false, true},
		{"eo", false, true},
		{"en_US.utf8", true, true},
		{"fr_FR.utf8", true, true},
		{"sr_RS@latin", true, true},
		{"de_DE", false, false},
		{"pt_BR", false, false},
		{"en_US", false, false},
	} {
		_, enabled := genLine([]byte(content), c.id, true)
		_, listed := genLine([]byte(content), c.id, false)
		if enabled != c.enabled || listed != c.listed {
			t.Errorf("%s: enabled %v listed %v, want %v %v", c.id, enabled, listed, c.enabled, c.listed)
		}
	}
}

func TestEnableLine(t *testing.T) {
	none := func() (genEntry, error) {
		t.Helper()
		t.Fatal("SUPPORTED read")
		return genEntry{}, nil
	}
	supported := func(locale, charset string) func() (genEntry, error) {
		return func() (genEntry, error) { return genEntry{Locale: locale, Charset: charset, Enabled: true}, nil }
	}
	for _, c := range []struct {
		name, content, id string
		supported         func() (genEntry, error)
		want              string
		d                 localeData
	}{
		{"commented", "# de_CH ISO-8859-1\n# de_CH.UTF-8 UTF-8\n# eo UTF-8\n", "de_CH.utf8", none,
			"# de_CH ISO-8859-1\nde_CH.UTF-8 UTF-8\n# eo UTF-8\n", localeData{Line: "# de_CH.UTF-8 UTF-8"}},
		{"no space after #", "#de_CH.UTF-8 UTF-8\n", "de_CH.utf8", none,
			"de_CH.UTF-8 UTF-8\n", localeData{Line: "#de_CH.UTF-8 UTF-8"}},
		{"blanks after #", "#  de_CH.UTF-8   UTF-8\r\n", "de_CH.utf8", none,
			"de_CH.UTF-8 UTF-8\r\n", localeData{Line: "#  de_CH.UTF-8   UTF-8"}},
		{"the first of two", "# eo UTF-8\n# eo UTF-8\n", "eo", none,
			"eo UTF-8\n# eo UTF-8\n", localeData{Line: "# eo UTF-8"}},
		{"another spelling", "# de_CH.utf8 UTF-8\n", "de_CH.utf8", none,
			"de_CH.utf8 UTF-8\n", localeData{Line: "# de_CH.utf8 UTF-8"}},
		{"traditional codeset", "# pt_BR ISO-8859-1\n# pt_BR.UTF-8 UTF-8\n", "pt_BR", none,
			"pt_BR ISO-8859-1\n# pt_BR.UTF-8 UTF-8\n", localeData{Line: "# pt_BR ISO-8859-1"}},
		{"missing: appended", "# de_CH.UTF-8 UTF-8\n", "en_US@iso", supported("en_US@iso", "UTF-8"),
			"# de_CH.UTF-8 UTF-8\nen_US@iso UTF-8\n", localeData{Unlisted: true}},
		{"missing, no final newline", "# de_CH.UTF-8 UTF-8", "eo", supported("eo", "UTF-8"),
			"# de_CH.UTF-8 UTF-8\neo UTF-8\n", localeData{Unlisted: true}},
		{"missing, empty file", "", "eo", supported("eo", "UTF-8"),
			"eo UTF-8\n", localeData{Unlisted: true}},
		{"already enabled", "# eo UTF-8\n  eo UTF-8\n", "eo", none,
			"# eo UTF-8\n  eo UTF-8\n", localeData{Enabled: true}},
	} {
		got, d, err := enableLocale([]byte(c.content), c.id, c.supported)
		if err != nil || string(got) != c.want || d != c.d {
			t.Errorf("%s: %q %+v %v\nwant %q %+v", c.name, got, d, err, c.want, c.d)
			continue
		}
		// Disabling puts the bytes back, but for the newline added before
		// an appended line.
		back := c.content
		if c.name == "missing, no final newline" {
			back += "\n"
		}
		if got := disableLocale(got, c.id, d); string(got) != back {
			t.Errorf("%s: disabled %q, want %q", c.name, got, back)
		}
	}

	// A locale in no list fails with the lookup's error.
	if _, _, err := enableLocale([]byte("# eo UTF-8\n"), "xx_YY.utf8", func() (genEntry, error) {
		return genEntry{}, os.ErrNotExist
	}); err != os.ErrNotExist {
		t.Errorf("err %v", err)
	}

	// The real file: enabling and disabling each test locale gives its
	// bytes back.
	real, err := os.ReadFile("testdata/locale/locale.gen")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pt_BR", "eo", "ar_BH.utf8", "tr_CY.utf8", "de_CH.utf8", "fr_FR.utf8", "sr_RS@latin", "en_IN"} {
		got, d, err := enableLocale(real, id, none)
		if err != nil || d.Line == "" || d.Unlisted || d.Enabled {
			t.Fatalf("%s: %+v %v", id, d, err)
		}
		if _, ok := genLine(got, id, true); !ok {
			t.Errorf("%s: not enabled", id)
		}
		if n := len(parseLocaleGen(got)); n != len(parseLocaleGen(real)) {
			t.Errorf("%s: %d entries", id, n)
		}
		if back := disableLocale(got, id, d); string(back) != string(real) {
			t.Errorf("%s: not restored", id)
		}
		// Without undo data, as after tend own, disabling comments tend's
		// line out as the package wrote it.
		if back := disableLocale(got, id, localeData{}); string(back) != string(real) {
			t.Errorf("%s: not disabled as the package's line", id)
		}
	}
}

func TestDisableLine(t *testing.T) {
	for _, c := range []struct {
		name, content, id string
		d                 localeData
		want              string
	}{
		{"adopted enabled", "eo UTF-8\n", "eo", localeData{Enabled: true, Generated: true}, "eo UTF-8\n"},
		{"commented by hand since", "# eo UTF-8\n", "eo", localeData{Line: "# eo UTF-8"}, "# eo UTF-8\n"},
		{"appended, others edited since", "a\neo UTF-8\nb\n", "eo", localeData{Unlisted: true}, "a\nb\n"},
		{"nothing recorded (tend own): commented out", "a\neo UTF-8\nb\n", "eo", localeData{}, "a\n# eo UTF-8\nb\n"},
		{"nothing recorded, only the first", "  eo  UTF-8\r\neo UTF-8\n", "eo", localeData{}, "#   eo  UTF-8\r\neo UTF-8\n"},
		{"nothing recorded, generated before", "eo UTF-8\n", "eo", localeData{Generated: true}, "# eo UTF-8\n"},
		{"nothing recorded, disabled already", "# eo UTF-8\n", "eo", localeData{}, "# eo UTF-8\n"},
		{"the first enabled one", "#eo UTF-8\neo UTF-8\neo UTF-8\n", "eo", localeData{Line: "##eo UTF-8"}, "#eo UTF-8\n##eo UTF-8\neo UTF-8\n"},
		{"another spelling", "de_CH.utf8 UTF-8\n", "de_CH.utf8", localeData{Line: "# de_CH.UTF-8 UTF-8"}, "# de_CH.UTF-8 UTF-8\n"},
		{"CRLF kept", "eo UTF-8\r\n", "eo", localeData{Line: "# eo UTF-8"}, "# eo UTF-8\r\n"},
	} {
		if got := disableLocale([]byte(c.content), c.id, c.d); string(got) != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestArchiveNames(t *testing.T) {
	for _, c := range []struct {
		id, charset string
		want        []string
	}{
		{"de_CH.utf8", "UTF-8", []string{"de_CH.utf8"}},
		{"eo", "UTF-8", []string{"eo", "eo.utf8"}},
		{"en_IN", "UTF-8", []string{"en_IN", "en_IN.utf8"}},
		{"pt_BR", "ISO-8859-1", []string{"pt_BR", "pt_BR.iso88591"}},
		{"sr_RS@latin", "UTF-8", []string{"sr_RS@latin", "sr_RS.utf8@latin"}},
		{"de_DE.iso885915@euro", "ISO-8859-15", []string{"de_DE.iso885915@euro"}},
		{"eo", "", []string{"eo"}},
	} {
		if got := archiveNames(c.id, c.charset); !reflect.DeepEqual(got, c.want) {
			t.Errorf("archiveNames(%q, %q) = %q, want %q", c.id, c.charset, got, c.want)
		}
	}
}

// The alias of a name without a codeset comes from the compiled locale's
// charmap, so removal needs neither its line nor undo data, which tend own
// clears. A locale locale -a does not list has nothing to delete.
func TestLocaleArchiveNames(t *testing.T) {
	bin := t.TempDir()
	onPath(t, bin)
	args := fakeTool(t, bin, "locale", `case "$1" in
-a) printf 'C\nC.utf8\nPOSIX\neo\neo.utf8\npt_BR\npt_BR.iso88591\nde_CH.utf8\nde_DE@euro\n';;
charmap) case "$LC_ALL" in pt_BR) echo ISO-8859-1;; de_DE@euro) echo ISO-8859-15;; *) echo UTF-8;; esac;;
esac
`)
	c := &resource.Ctx{Context: context.Background()}
	for _, tc := range []struct {
		id    string
		want  []string
		calls []string
	}{
		{"pt_BR", []string{"pt_BR", "pt_BR.iso88591"}, []string{"-a", "charmap"}},
		{"eo", []string{"eo", "eo.utf8"}, []string{"-a", "charmap"}},
		{"de_DE@euro", []string{"de_DE@euro", "de_DE.iso885915@euro"}, []string{"-a", "charmap"}},
		{"de_CH.utf8", []string{"de_CH.utf8"}, []string{"-a"}},
		{"sr_RS@latin", nil, []string{"-a"}},
	} {
		got, err := localeArchiveNames(c, tc.id)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q %v, want %q", tc.id, got, err, tc.want)
		}
		if calls := readLines(t, args); !slices.Equal(calls, tc.calls) {
			t.Errorf("%s: locale %q, want %q", tc.id, calls, tc.calls)
		}
		os.Remove(args)
	}
}

func TestLocaleListed(t *testing.T) {
	out := "C\nC.utf8\nPOSIX\neo\neo.utf8\npt_BR\npt_BR.utf8\nsr_RS@latin\n"
	for id, want := range map[string]bool{
		"C":           true,
		"C.utf8":      true,
		"POSIX":       true,
		"eo":          true,
		"pt_BR.utf8":  true,
		"sr_RS@latin": true,
		"de_CH.utf8":  false,
		"pt":          false,
		"sr_RS":       false,
	} {
		if got := localeListed(out, id); got != want {
			t.Errorf("%s: %v", id, got)
		}
	}
	// Lines are normalized: an older glibc's spelling still counts.
	if !localeListed("de_CH.UTF-8\n", "de_CH.utf8") {
		t.Error("de_CH.UTF-8 not normalized")
	}
}

func TestLangOf(t *testing.T) {
	for content, want := range map[string]string{
		"LANG=C.UTF-8\n":                       "C.UTF-8",
		`LANG="C.UTF-8"` + "\n":                "C.UTF-8",
		"LANG='de_CH.UTF-8'":                   "de_CH.UTF-8",
		`LANG="C.utf8`:                         `"C.utf8`,
		"LANG=a\nLC_TIME=C\nLANG=b\n":          "b",
		"  LANG=en_US.UTF-8  \n":               "en_US.UTF-8",
		"# LANG=x\n":                           "",
		"#  File generated by update-locale\n": "",
		"LANGUAGE=de:en\n":                     "",
		"LC_ALL=C\n":                           "",
		"LANG=\n":                              "",
		"":                                     "",
	} {
		if got := langOf([]byte(content)); got != want {
			t.Errorf("langOf(%q) = %q, want %q", content, got, want)
		}
	}
	if got := langLine([]byte("LANG=a\n LANG=\"b\"\r\nLC_TIME=C\n")); got != ` LANG="b"` {
		t.Errorf("langLine: %q", got)
	}
}

func TestSetLangLine(t *testing.T) {
	for _, c := range []struct {
		name, content, want string
	}{
		{"replaced", "LANG=C.UTF-8\n", "LANG=de_CH.UTF-8\n"},
		{"quoted replaced", `LANG="C.UTF-8"` + "\n", "LANG=de_CH.UTF-8\n"},
		{"the last of two", "LANG=a\nLC_TIME=C\nLANG=b\n", "LANG=a\nLC_TIME=C\nLANG=de_CH.UTF-8\n"},
		{"line break kept", "LANG=a\r\nX=1", "LANG=de_CH.UTF-8\r\nX=1"},
		{"no final newline", "LANG=a", "LANG=de_CH.UTF-8"},
		{"appended", "#  File generated by update-locale\nLC_TIME=C.UTF-8\n", "#  File generated by update-locale\nLC_TIME=C.UTF-8\nLANG=de_CH.UTF-8\n"},
		{"appended after a line without newline", "LC_TIME=C.UTF-8", "LC_TIME=C.UTF-8\nLANG=de_CH.UTF-8\n"},
		{"empty", "", "LANG=de_CH.UTF-8\n"},
		{"comment kept", "# LANG=x\n", "# LANG=x\nLANG=de_CH.UTF-8\n"},
		{"LANGUAGE kept", "LANGUAGE=de:en\n", "LANGUAGE=de:en\nLANG=de_CH.UTF-8\n"},
	} {
		if got := setLangLine([]byte(c.content), "LANG=de_CH.UTF-8"); string(got) != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if got := setLangLine(nil, "LANG=C"); string(got) != "LANG=C\n" {
		t.Errorf("nil: %q", got)
	}
	// Restoring a recorded line gives the bytes back.
	orig := "LC_TIME=C\n" + `LANG="C.UTF-8"` + "\n"
	set := setLangLine([]byte(orig), "LANG=de_CH.UTF-8")
	if got := setLangLine(set, langLine([]byte(orig))); string(got) != orig {
		t.Errorf("restored %q", got)
	}
}

func TestDropLangLines(t *testing.T) {
	for content, want := range map[string]string{
		"LANG=a\n":                      "",
		"LANG=a\nLC_TIME=C\n  LANG=b\n": "LC_TIME=C\n",
		"# LANG=a\nLANGUAGE=de\n":       "# LANG=a\nLANGUAGE=de\n",
		"X=1\nLANG=a":                   "X=1\n",
		"":                              "",
	} {
		if got := dropLangLines([]byte(content)); string(got) != want {
			t.Errorf("dropLangLines(%q) = %q, want %q", content, got, want)
		}
	}
}

func TestLangFile(t *testing.T) {
	for family, want := range map[string]string{
		"debian": "/etc/default/locale",
		"rhel":   "/etc/locale.conf",
		"":       "/etc/locale.conf",
	} {
		if got := langFile(family); got != want {
			t.Errorf("langFile(%q) = %q", family, got)
		}
	}
}

// Telling systemd about LANG stops a running systemd-localed, so the next
// query starts it with the new value, and never restarts it: restarts count
// against systemd's start limit, and try-restart fails on a masked unit
// before systemd 255. Without systemd, nothing is run.
func TestSystemLocaleStopsLocaled(t *testing.T) {
	bin := t.TempDir()
	onPath(t, bin)
	active := filepath.Join(bin, "active")
	args := fakeTool(t, bin, "systemctl", `case "$1" in is-active) test -e `+active+`;; esac
`)
	runs := func() []string {
		t.Helper()
		b, err := os.ReadFile(args)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		os.Remove(args)
		return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	path := filepath.Join(t.TempDir(), "locale.conf")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := &resource.Ctx{Context: context.Background()}
	isActive := "is-active --quiet systemd-localed.service"
	stop := "stop systemd-localed.service"

	booted := t.TempDir()
	for _, tc := range []struct {
		name    string
		running bool
		run     func() error
		want    []string
	}{
		{"running", true, func() error { write("LANG=C.UTF-8\n"); return announceLang(c, path, "C.UTF-8") },
			[]string{"set-environment LANG=C.UTF-8", isActive, stop}},
		{"not running", false, func() error { write("LANG=C.UTF-8\n"); return announceLang(c, path, "C.UTF-8") },
			[]string{"set-environment LANG=C.UTF-8", isActive}},
		{"restored", true, func() error { return restoreLang(c, path, systemLocaleData{Line: `LANG="C.utf8"`}) },
			[]string{"set-environment LANG=C.utf8", isActive, stop}},
		{"restored unset", true, func() error { return restoreLang(c, path, systemLocaleData{}) },
			[]string{"unset-environment LANG", isActive, stop}},
		{"restored unset, not running", false, func() error { write("LANG=C\n"); return restoreLang(c, path, systemLocaleData{}) },
			[]string{"unset-environment LANG", isActive}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bootedAt(t, booted)
			os.Remove(active)
			if tc.running {
				if err := os.WriteFile(active, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := tc.run(); err != nil {
				t.Fatal(err)
			}
			if got := runs(); !slices.Equal(got, tc.want) {
				t.Fatalf("systemctl %q, want %q", got, tc.want)
			}
		})
	}

	bootedAt(t, filepath.Join(booted, "missing"))
	write("LANG=C.UTF-8\n")
	if err := announceLang(c, path, "C.UTF-8"); err != nil {
		t.Fatal(err)
	}
	if err := restoreLang(c, path, systemLocaleData{}); err != nil {
		t.Fatal(err)
	}
	if got := runs(); got != nil {
		t.Fatalf("without systemd: systemctl %q", got)
	}
}
