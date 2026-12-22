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
	"github.com/pimlicolabs/tendctl/pkg/state"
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
	}{
		{"commented", "# de_CH ISO-8859-1\n# de_CH.UTF-8 UTF-8\n# eo UTF-8\n", "de_CH.utf8", none,
			"# de_CH ISO-8859-1\nde_CH.UTF-8 UTF-8\n# eo UTF-8\n"},
		{"no space after #", "#de_CH.UTF-8 UTF-8\n", "de_CH.utf8", none,
			"de_CH.UTF-8 UTF-8\n"},
		{"blanks after #", "#  de_CH.UTF-8   UTF-8\r\n", "de_CH.utf8", none,
			"de_CH.UTF-8 UTF-8\r\n"},
		{"the first of two", "# eo UTF-8\n# eo UTF-8\n", "eo", none,
			"eo UTF-8\n# eo UTF-8\n"},
		{"another spelling", "# de_CH.utf8 UTF-8\n", "de_CH.utf8", none,
			"de_CH.utf8 UTF-8\n"},
		{"traditional codeset", "# pt_BR ISO-8859-1\n# pt_BR.UTF-8 UTF-8\n", "pt_BR", none,
			"pt_BR ISO-8859-1\n# pt_BR.UTF-8 UTF-8\n"},
		{"missing: appended", "# de_CH.UTF-8 UTF-8\n", "en_US@iso", supported("en_US@iso", "UTF-8"),
			"# de_CH.UTF-8 UTF-8\nen_US@iso UTF-8\n"},
		{"missing, no final newline", "# de_CH.UTF-8 UTF-8", "eo", supported("eo", "UTF-8"),
			"# de_CH.UTF-8 UTF-8\neo UTF-8\n"},
		{"missing, empty file", "", "eo", supported("eo", "UTF-8"),
			"eo UTF-8\n"},
		{"already enabled", "# eo UTF-8\n  eo UTF-8\n", "eo", none,
			"# eo UTF-8\n  eo UTF-8\n"},
	} {
		got, err := enableLocale([]byte(c.content), c.id, c.supported)
		if err != nil || string(got) != c.want {
			t.Errorf("%s: %q %v\nwant %q", c.name, got, err, c.want)
		}
	}

	// A locale in no list fails with the lookup's error.
	if _, err := enableLocale([]byte("# eo UTF-8\n"), "xx_YY.utf8", func() (genEntry, error) {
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
		got, err := enableLocale(real, id, none)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if _, ok := genLine(got, id, true); !ok {
			t.Errorf("%s: not enabled", id)
		}
		if n := len(parseLocaleGen(got)); n != len(parseLocaleGen(real)) {
			t.Errorf("%s: %d entries", id, n)
		}
		if back := disableLocale(got, id); string(back) != string(real) {
			t.Errorf("%s: not disabled as the package's line", id)
		}
	}
}

func TestDisableLine(t *testing.T) {
	for _, c := range []struct{ name, content, id, want string }{
		{"enabled", "a\neo UTF-8\nb\n", "eo", "a\n# eo UTF-8\nb\n"},
		{"every line that enables it", "  eo  UTF-8\r\n#eo UTF-8\neo UTF-8", "eo", "#   eo  UTF-8\r\n#eo UTF-8\n# eo UTF-8"},
		{"another spelling", "de_CH.utf8 UTF-8\nde_CH.UTF-8 UTF-8\n", "de_CH.utf8", "# de_CH.utf8 UTF-8\n# de_CH.UTF-8 UTF-8\n"},
		{"another codeset stays", "de_CH ISO-8859-1\n", "de_CH.utf8", "de_CH ISO-8859-1\n"},
		{"disabled already", "# eo UTF-8\n", "eo", "# eo UTF-8\n"},
	} {
		if got := disableLocale([]byte(c.content), c.id); string(got) != c.want {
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
// charmap, so removal needs no line of it. A locale locale -a does not list
// has nothing to delete. locale.alias's names for the locale go too, as
// written there; those of others, and without the file, none.
func TestLocaleArchiveNames(t *testing.T) {
	old := localeAliases
	t.Cleanup(func() { localeAliases = old })
	localeAliases = filepath.Join(t.TempDir(), "locale.alias")
	writeTestFile(t, localeAliases, "# comment\n\nportuguese\tpt_PT.ISO-8859-1\nbrazilian   pt_BR.ISO-8859-1\npt_XX.ISO-8859-1 pt_BR.ISO-8859-1\n#x pt_BR.ISO-8859-1\n")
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
		{"pt_BR", []string{"pt_BR", "pt_BR.iso88591", "brazilian", "pt_XX.ISO-8859-1"}, []string{"-a", "charmap"}},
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
	os.Remove(localeAliases)
	if got, err := localeArchiveNames(c, "pt_BR"); err != nil || !slices.Equal(got, []string{"pt_BR", "pt_BR.iso88591"}) {
		t.Errorf("without locale.alias: %q %v", got, err)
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

// Writing LANG tells PID 1 and stops a running systemd-localed, so the next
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
	c := &resource.Ctx{Context: context.Background()}
	path := filepath.Join(t.TempDir(), "locale.conf")
	if err := os.WriteFile(path, []byte("LC_TIME=C\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	write := func(lang string) {
		t.Helper()
		if err := writeLang(c, path, lang); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(path); string(b) != "LC_TIME=C\nLANG="+lang+"\n" {
			t.Fatalf("file %q", b)
		}
	}
	isActive := "is-active --quiet systemd-localed.service"
	stop := "stop systemd-localed.service"

	booted := t.TempDir()
	bootedAt(t, booted)
	write("C.UTF-8")
	if got, want := runs(), []string{"set-environment LANG=C.UTF-8", isActive}; !slices.Equal(got, want) {
		t.Fatalf("localed not running: systemctl %q, want %q", got, want)
	}
	if err := os.WriteFile(active, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	write("C")
	if got, want := runs(), []string{"set-environment LANG=C", isActive, stop}; !slices.Equal(got, want) {
		t.Fatalf("localed running: systemctl %q, want %q", got, want)
	}

	bootedAt(t, filepath.Join(booted, "missing"))
	write("POSIX")
	if got := runs(); got != nil {
		t.Fatalf("without systemd: systemctl %q", got)
	}
}

// A localed that does not stop fails nothing: the file is written, and
// localed exits by itself.
func TestSystemLocaleLocaledRefusesToStop(t *testing.T) {
	bin := t.TempDir()
	onPath(t, bin)
	fakeTool(t, bin, "systemctl", `case "$1" in stop) exit 1;; esac
`)
	bootedAt(t, bin)
	path := filepath.Join(t.TempDir(), "locale.conf")
	writeTestFile(t, path, "LANG=POSIX\n")
	var logs []string
	c := &resource.Ctx{Context: context.Background(), Log: func(msg string) { logs = append(logs, msg) }}
	if err := writeLang(c, path, "C"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "LANG=C\n" {
		t.Errorf("file %q", b)
	}
	if len(logs) != 1 || !strings.HasPrefix(logs[0], "localectl shows the old LANG until systemd-localed exits") {
		t.Errorf("logs %q", logs)
	}
}

// PID 1 is told before the file is written: when that fails, the file still
// differs, so the next apply tries again.
func TestSystemLocalePID1Fails(t *testing.T) {
	bin := t.TempDir()
	onPath(t, bin)
	fakeTool(t, bin, "systemctl", "exit 1\n")
	bootedAt(t, bin)
	path := filepath.Join(t.TempDir(), "locale.conf")
	if err := writeLang(&resource.Ctx{Context: context.Background()}, path, "C"); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("the file was written: %v", err)
	}
}

// A setting: removal leaves LANG.
func TestSystemLocaleDelete(t *testing.T) {
	bin := t.TempDir()
	onPath(t, bin)
	args := fakeTool(t, bin, "systemctl", "")
	bootedAt(t, bin)
	c := &resource.Ctx{Context: context.Background()}
	if !SystemLocale.IsSetting(c, &SystemLocaleSpec{Lang: "C"}) {
		t.Error("not a setting")
	}
	if err := SystemLocale.Delete(c, &state.Record{Spec: []byte(`{"lang":"C"}`), Data: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(args); !os.IsNotExist(err) {
		t.Errorf("systemctl ran: %q", readLines(t, args))
	}
}
