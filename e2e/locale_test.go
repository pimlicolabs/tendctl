package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// localeSetup prepares a host for locale tests: the locales package on the
// Debian family; on the RHEL family, the langpacks of langs that are not
// installed yet are removed after the test, since removing a locale leaves
// its langpack.
func localeSetup(h *host, langs ...string) {
	h.t.Helper()
	if h.family == "debian" {
		h.install("locales")
		return
	}
	for _, l := range langs {
		pkg := "glibc-langpack-" + l
		if h.root("rpm -q --quiet "+pkg).Run() != nil {
			h.fixture("true", "! rpm -q --quiet "+pkg+" || dnf -y -q remove "+pkg)
		}
	}
}

// localeOn reports whether locale -a lists name, as written.
func localeOn(h *host, name string) bool {
	return h.root("locale -a | grep -qxF "+quote(name)).Run() == nil
}

// localeInArchive reports whether the locale archive holds name.
func localeInArchive(h *host, name string) bool {
	return h.root("localedef --list-archive | grep -qxF "+quote(name)).Run() == nil
}

// localeSum is the SHA-256 of the file at path, links followed.
func localeSum(h *host, path string) string {
	h.t.Helper()
	return h.sh("sha256sum < " + path)
}

// localeEnabled reports whether /etc/locale.gen holds line, enabled.
func localeEnabled(h *host, line string) bool {
	return h.root("grep -qxF "+quote(line)+" /etc/locale.gen").Run() == nil
}

func localePlanErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Plan(context.Background(), g)
	if err == nil {
		h.t.Fatal("the plan succeeded")
	}
	return err
}

func localeApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	if err == nil {
		h.t.Fatal("the apply succeeded")
	}
	return err
}

func TestLocaleLifecycle(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		localeSetup(h, "eo")
		if localeOn(h, "eo") {
			t.Skip("eo is compiled already, as with glibc-all-langpacks")
		}
		before := ""
		if h.family == "debian" {
			before = localeSum(h, "/etc/locale.gen")
		}
		cfg := h.graph(`locale "eo" { name = "eo" }`)
		if got := summary(h.apply(cfg)); got != "locale.eo:create" {
			t.Fatalf("got %s", got)
		}
		if !localeOn(h, "eo") {
			t.Fatalf("eo not compiled: %s", h.sh("locale -a"))
		}

		if h.family == "debian" {
			if !localeEnabled(h, "eo UTF-8") {
				t.Fatal("eo not enabled in /etc/locale.gen")
			}
			// Commented out by hand: drift on enabled, and the apply enables
			// it again.
			h.sh(`sed -i 's/^eo UTF-8$/# eo UTF-8/' /etc/locale.gen`)
			p := h.plan(cfg)
			if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "enabled" || summary(p) != "locale.eo:update" {
				t.Fatalf("drift: %+v", p)
			}
			h.apply(cfg)
			if !localeEnabled(h, "eo UTF-8") {
				t.Fatal("eo not enabled again")
			}
			// Deleted from the archive by hand: drift on generated, and the
			// apply compiles it again.
			h.sh("localedef --delete-from-archive eo eo.utf8")
			p = h.plan(cfg)
			if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "generated" || summary(p) != "locale.eo:update" {
				t.Fatalf("drift: %+v", p)
			}
			h.apply(cfg)
		} else {
			// The langpack removed by hand: the locale is gone, and the
			// apply installs it again.
			h.sh("dnf -y -q remove glibc-langpack-eo")
			p := h.plan(cfg)
			if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "locale.eo:create" {
				t.Fatalf("drift: %+v", p)
			}
			h.apply(cfg)
		}
		if !localeOn(h, "eo") {
			t.Fatalf("eo not compiled again: %s", h.sh("locale -a"))
		}

		// Removing it disables and deletes it; on the RHEL family, where it
		// is a setting, the langpack stays.
		if got := summary(h.apply(h.graph(""))); got != "locale.eo:delete" {
			t.Fatalf("got %s", got)
		}
		if h.family == "debian" {
			if localeSum(h, "/etc/locale.gen") != before {
				t.Fatalf("eo is not disabled as the package wrote it: %s", h.sh("grep -n eo /etc/locale.gen"))
			}
			if localeInArchive(h, "eo") || localeInArchive(h, "eo.utf8") {
				t.Fatalf("eo still in the archive: %s", h.sh("localedef --list-archive"))
			}
		} else {
			h.sh("rpm -q glibc-langpack-eo")
			if !localeOn(h, "eo") {
				t.Fatal("eo gone with the langpack")
			}
		}
	})
}

// On the Debian family a locale that is there is adopted: pt_BR, compiled by
// hand with its line commented, and de_CH.UTF-8, enabled and compiled by
// hand. Removing one needs a decision: forget leaves it, delete disables
// and deletes it, pt_BR's alias too, and leaves /etc/locale.gen as the
// package wrote it.
func TestLocaleAdopted(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		localeSetup(h)
		names := []string{"pt_BR", "pt_BR.iso88591", "de_CH.utf8"}
		for _, n := range names {
			if localeOn(h, n) {
				t.Skipf("%s is compiled already", n)
			}
		}
		if localeEnabled(h, "pt_BR ISO-8859-1") || localeEnabled(h, "de_CH.UTF-8 UTF-8") {
			t.Skip("pt_BR or de_CH.UTF-8 is enabled already")
		}
		before := localeSum(h, "/etc/locale.gen")
		h.fixture("cp -p /etc/locale.gen /var/tmp/tend-locale.gen.orig",
			"cp -p /var/tmp/tend-locale.gen.orig /etc/locale.gen && rm -f /var/tmp/tend-locale.gen.orig")
		h.fixture("localedef -i pt_BR -f ISO-8859-1 pt_BR", "localedef --delete-from-archive pt_BR pt_BR.iso88591")
		h.fixture("sed -i 's/^# de_CH.UTF-8 UTF-8$/de_CH.UTF-8 UTF-8/' /etc/locale.gen && locale-gen --keep-existing",
			"localedef --delete-from-archive de_CH.utf8")
		cfg := h.graph(`
locale "pt" { name = "pt_BR" }
locale "de" { name = "de_CH.UTF-8" }`)
		adopt := func() {
			t.Helper()
			p := h.apply(cfg)
			if got := summary(p); got != "locale.de:create(adopt) locale.pt:create(adopt)" && got != "locale.pt:create(adopt) locale.de:create(adopt)" {
				t.Fatalf("got %s", got)
			}
			if !localeEnabled(h, "pt_BR ISO-8859-1") || !localeEnabled(h, "de_CH.UTF-8 UTF-8") {
				t.Fatal("not enabled")
			}
		}
		adopt()
		h.undecided(h.graph(removed("locale.de", "delete")), "locale.pt")

		h.apply(h.graph(removed("locale.de", "forget") + removed("locale.pt", "forget")))
		if !localeEnabled(h, "pt_BR ISO-8859-1") || !localeEnabled(h, "de_CH.UTF-8 UTF-8") || !localeOn(h, "pt_BR") || !localeOn(h, "de_CH.utf8") {
			t.Fatalf("a forgotten locale is gone: %s", h.sh("locale -a"))
		}

		adopt()
		h.apply(h.graph(removed("locale.de", "delete") + removed("locale.pt", "delete")))
		if localeSum(h, "/etc/locale.gen") != before {
			t.Errorf("/etc/locale.gen not as the package wrote it: %s", h.sh("grep -n '^#* *pt_BR \\|^#* *de_CH.UTF-8 ' /etc/locale.gen"))
		}
		for _, n := range names {
			if localeInArchive(h, n) {
				t.Errorf("%s still in the archive: %s", n, h.sh("localedef --list-archive"))
			}
		}
	})
}

// locale-gen stores a locale under its names in locale.alias too, where the
// host has that file: de_DE also as deutsch and german. Removal deletes them
// all, and the archive is as before.
func TestLocaleAliases(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		localeSetup(h)
		if localeOn(h, "de_DE") || localeOn(h, "deutsch") {
			t.Skip("de_DE is compiled already")
		}
		archive := func() string { return h.sh("localedef --list-archive 2>/dev/null || true") }
		before := archive()
		if got := summary(h.apply(h.graph(`locale "de" { name = "de_DE" }`))); got != "locale.de:create" {
			t.Fatalf("got %s", got)
		}
		t.Logf("in the archive: %q", archive())
		h.apply(h.graph(""))
		if got := archive(); got != before {
			t.Fatalf("the archive holds %q, before %q", got, before)
		}
	})
}

// A locale compiled outside the archive is not tend's to find and delete:
// the removal says so, and can forget it.
func TestLocaleOutsideTheArchive(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		localeSetup(h)
		if localeOn(h, "eo") || localeOn(h, "eo.utf8") {
			t.Skip("eo is compiled already")
		}
		h.fixture("localedef --no-archive -i eo -f UTF-8 eo", "rm -rf /usr/lib/locale/eo /usr/lib/locale/eo.utf8")
		if got := summary(h.apply(h.graph(`locale "eo" { name = "eo" }`))); got != "locale.eo:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		err := localeApplyErr(h, h.graph(removed("locale.eo", "delete")))
		if !strings.Contains(err.Error(), "eo is compiled outside the locale archive") {
			t.Fatalf("err %v", err)
		}
		h.apply(h.graph(removed("locale.eo", "forget")))
	})
}

// On the RHEL family a locale is a setting: one that is there is not
// adopted, and removing it needs no decision and leaves the langpack.
func TestLocaleLangpackThere(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		if h.root("rpm -q --quiet glibc-langpack-pt").Run() != nil {
			h.fixture("dnf -y -q install glibc-langpack-pt", "dnf -y -q remove glibc-langpack-pt")
		}
		p := h.apply(h.graph(`locale "pt" { name = "pt_BR" }`))
		if got := summary(p); got != "locale.pt:create" || len(p.Changes[0].Diff) != 0 {
			t.Fatalf("got %s %+v", got, p.Changes)
		}
		if got := summary(h.apply(h.graph(""))); got != "locale.pt:delete" {
			t.Fatalf("got %s", got)
		}
		h.sh("rpm -q glibc-langpack-pt")
		if !localeOn(h, "pt_BR") {
			t.Fatal("pt_BR gone")
		}
	})
}

func TestLocaleInputs(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		// Ansible's and pyinfra's test inputs, with and without codesets.
		names := []string{"pt_BR", "eo", "ar_BH.UTF-8", "tr_CY.UTF-8", "de_CH.UTF-8", "fr_FR.UTF-8", "sr_RS@latin", "en_IN"}
		listed := []string{"pt_BR", "eo", "ar_BH.utf8", "tr_CY.utf8", "de_CH.utf8", "fr_FR.utf8", "sr_RS@latin", "en_IN"}
		localeSetup(h, "pt", "eo", "ar", "tr", "de", "fr", "sr", "en")

		// Two spellings of one locale are one resource.
		err := localePlanErr(h, h.graph(`
locale "a" { name = "de_CH.UTF-8" }
locale "b" { name = "de_CH.utf8" }`))
		if !strings.Contains(err.Error(), `locale.a and locale.b both manage locale "de_CH.utf8": keep one`) {
			t.Fatalf("err %v", err)
		}

		// A locale nobody supports fails: on the Debian family the plan,
		// on the RHEL family the apply, with nothing left.
		if h.family == "debian" {
			err := localePlanErr(h, h.graph(`locale "x" { name = "xx_YY.UTF-8" }`))
			if !strings.Contains(err.Error(), `locale "xx_YY.UTF-8" is not in /usr/share/i18n/SUPPORTED or /usr/local/share/i18n/SUPPORTED`) {
				t.Fatalf("err %v", err)
			}
		} else {
			err := localeApplyErr(h, h.graph(`locale "x" { name = "xx_YY.UTF-8" }`))
			if !strings.Contains(err.Error(), "glibc-langpack-xx") {
				t.Fatalf("err %v", err)
			}
			// A language whose langpack lacks the territory: the langpack
			// tend installed for it is removed again.
			de := h.root("rpm -q glibc-langpack-de").Run() == nil
			err = localeApplyErr(h, h.graph(`locale "x" { name = "de_XX.UTF-8" }`))
			if !strings.Contains(err.Error(), `glibc-langpack-de does not provide "de_XX.UTF-8"`) {
				t.Fatalf("err %v", err)
			}
			if now := h.root("rpm -q glibc-langpack-de").Run() == nil; now != de {
				t.Fatalf("glibc-langpack-de installed %v, before %v", now, de)
			}
		}
		if p := h.plan(h.graph("")); !p.Empty() {
			t.Fatalf("a failed create left a record: %+v", p)
		}

		var had []bool
		for _, n := range listed {
			had = append(had, localeOn(h, n))
		}
		gen := ""
		if h.family == "debian" {
			gen = localeSum(h, "/etc/locale.gen")
		}
		cfg := h.graph(`
locale "l" {
  for_each = toset(["` + strings.Join(names, `", "`) + `"])
  name     = each.key
}`)
		p := h.apply(cfg)
		if len(p.Changes) != len(names) {
			t.Fatalf("got %s", summary(p))
		}
		for _, n := range listed {
			if !localeOn(h, n) {
				t.Fatalf("%s not compiled: %s", n, h.sh("locale -a"))
			}
		}
		if got := summary(h.apply(h.graph(""))); strings.Count(got, ":delete") != len(names) {
			t.Fatalf("got %s", got)
		}
		if h.family == "debian" {
			if localeSum(h, "/etc/locale.gen") != gen {
				t.Fatal("/etc/locale.gen is not as the package wrote it")
			}
			for i, n := range listed {
				if localeOn(h, n) != had[i] {
					t.Errorf("%s compiled %v, before %v", n, !had[i], had[i])
				}
			}
		}
	})
}

func TestLocaleCustomSource(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		localeSetup(h)
		const dir = "/usr/local/share/i18n"
		// A locale of the administrator's own, as in Ansible's test: its
		// source, which copies en_US, and its line in
		// /usr/local/share/i18n/SUPPORTED; and one whose source copies a
		// locale that does not exist, which localedef rejects. The
		// directories the fixture makes go with it.
		var src strings.Builder
		for _, c := range []string{"LC_IDENTIFICATION", "LC_CTYPE", "LC_COLLATE", "LC_TIME", "LC_NUMERIC", "LC_MONETARY", "LC_MESSAGES", "LC_PAPER", "LC_NAME", "LC_ADDRESS", "LC_TELEPHONE", "LC_MEASUREMENT"} {
			src.WriteString(c + "\ncopy \"en_US\"\nEND " + c + "\n\n")
		}
		made := ""
		for _, d := range []string{dir + "/locales", dir} {
			if !h.exists(d) {
				made += " " + d
			}
		}
		undo := "sed -i '/@tend/d' /etc/locale.gen && rm -f " + dir + "/locales/en_US@tend " + dir + "/locales/en_US@tendbad && sed -i '/@tend/d' " + dir + "/SUPPORTED" +
			" && { [ -s " + dir + "/SUPPORTED ] || rm -f " + dir + "/SUPPORTED; }"
		if made != "" {
			undo += " && rmdir" + made
		}
		h.fixture("mkdir -p "+dir+"/locales && printf '%s' "+quote(src.String())+" > "+dir+"/locales/en_US@tend"+
			" && printf 'LC_CTYPE\\ncopy \"tend_missing\"\\nEND LC_CTYPE\\n' > "+dir+"/locales/en_US@tendbad"+
			" && printf 'en_US@tend UTF-8\\nen_US@tendbad UTF-8\\n' >> "+dir+"/SUPPORTED", undo)

		// Appended from SUPPORTED, and compiled from the source.
		if got := summary(h.apply(h.graph(`locale "custom" { name = "en_US@tend" }`))); got != "locale.custom:create" {
			t.Fatalf("got %s", got)
		}
		if !localeEnabled(h, "en_US@tend UTF-8") || !localeOn(h, "en_US@tend") {
			t.Fatalf("not enabled and compiled: %s", h.sh("tail -3 /etc/locale.gen; locale -a"))
		}
		if got := summary(h.apply(h.graph(""))); got != "locale.custom:delete" {
			t.Fatalf("got %s", got)
		}
		if localeEnabled(h, "en_US@tend UTF-8") {
			t.Fatal("still enabled")
		}
		if localeInArchive(h, "en_US@tend") || localeInArchive(h, "en_US.utf8@tend") {
			t.Fatalf("still compiled: %s", h.sh("localedef --list-archive"))
		}

		// A source localedef rejects: the apply fails, and does not
		// leave it enabled.
		err := localeApplyErr(h, h.graph(`locale "bad" { name = "en_US@tendbad" }`))
		if !strings.Contains(err.Error(), "locale-gen did not compile en_US@tendbad") {
			t.Fatalf("err %v", err)
		}
		if localeEnabled(h, "en_US@tendbad UTF-8") {
			t.Fatal("en_US@tendbad left enabled")
		}
	})
}

func TestLocaleLanguagePack(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		if h.os.ID != "ubuntu" {
			t.Skip("language packs are Ubuntu's")
		}
		localeSetup(h)
		const list = "/var/lib/locales/supported.d/tend-test"
		// A language pack's list names de_LU, which is compiled. The
		// directories the fixture makes go with it.
		made := ""
		for _, d := range []string{"/var/lib/locales/supported.d", "/var/lib/locales"} {
			if !h.exists(d) {
				made += " " + d
			}
		}
		undo := "rm -f " + list + " && localedef --delete-from-archive de_LU.utf8 de_LI.utf8"
		if made != "" {
			undo += " && rmdir" + made
		}
		h.fixture("mkdir -p /var/lib/locales/supported.d && printf 'de_LU.UTF-8 UTF-8\\n' > "+list+" && locale-gen --keep-existing", undo)
		before := localeSum(h, "/etc/locale.gen")

		// Adopted: compiled, so only enabled.
		p := h.apply(h.graph(`locale "lu" { name = "de_LU.UTF-8" }`))
		if got := summary(p); got != "locale.lu:create(adopt)" || len(p.Changes[0].Diff) != 1 || p.Changes[0].Diff[0].Attr != "enabled" {
			t.Fatalf("got %s %+v", got, p.Changes)
		}
		if got := summary(h.apply(h.graph(`
locale "lu" { name = "de_LU.UTF-8" }
locale "li" { name = "de_LI.UTF-8" }`))); got != "locale.li:create" {
			t.Fatalf("got %s", got)
		}
		// The language pack comes to need de_LI too: removal disables both and
		// keeps them.
		h.sh("printf 'de_LI.UTF-8 UTF-8\\n' >> " + list)
		h.apply(h.graph(removed("locale.lu", "delete")))
		if localeSum(h, "/etc/locale.gen") != before {
			t.Fatal("/etc/locale.gen is not as the package wrote it")
		}
		if !localeOn(h, "de_LU.utf8") || !localeOn(h, "de_LI.utf8") {
			t.Fatalf("a locale the language pack needs was deleted: %s", h.sh("locale -a"))
		}
	})
}

func TestLocaleWithLocalesInOneApply(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		if h.exists("/usr/sbin/locale-gen") {
			t.Skip("the locales package is installed")
		}
		cfg := h.graph(`
apt_package "locales" { name = "locales" }
locale "eo" {
  name       = "eo"
  depends_on = [apt_package.locales]
}`)
		if got := summary(h.plan(cfg)); got != "apt_package.locales:create locale.eo:create" {
			t.Fatalf("plan %s", got)
		}
		h.apply(cfg)
		if !localeOn(h, "eo") || !localeEnabled(h, "eo UTF-8") {
			t.Fatalf("eo not compiled: %s", h.sh("locale -a"))
		}

		// The package writes /etc/locale.gen again when it is configured, as
		// an upgrade does, and keeps the locale.
		h.sh("DEBIAN_FRONTEND=noninteractive dpkg-reconfigure locales >/dev/null 2>&1")
		if p := h.plan(cfg); !p.Empty() || p.HasDrift() {
			t.Fatalf("after dpkg-reconfigure: %s, drift %+v", summary(p), p.Drift)
		}
		if got := summary(h.apply(h.graph(""))); got != "locale.eo:delete apt_package.locales:delete" {
			t.Fatalf("got %s", got)
		}
		if localeInArchive(h, "eo") || h.root("dpkg-query -W -f '${db:Status-Status}' locales | grep -qx installed").Run() == nil {
			t.Fatalf("not removed: %s", h.sh("localedef --list-archive; dpkg -l locales || true"))
		}
	})
}

// The locales package removed but not purged, as
// TestLocaleWithLocalesInOneApply's removal leaves a host: /etc/locale.gen
// stays, locale-gen and SUPPORTED go. The locale reads absent, also without
// its line in /etc/locale.gen; the apply fails with the missing-tool
// message and writes nothing; one apply with the package in the config
// creates it.
func TestLocaleLocalesRemoved(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("removes the locales package: containers only")
		}
		h.install("locales")
		h.sh(aptWait + "w apt-get remove -y -q locales >/dev/null")
		if !h.exists("/etc/locale.gen") || h.exists("/usr/sbin/locale-gen") || h.exists("/usr/share/i18n/SUPPORTED") {
			t.Fatalf("want /etc/locale.gen left, locale-gen and SUPPORTED gone: %s",
				h.sh("ls -l /etc/locale.gen /usr/sbin/locale-gen /usr/share/i18n/SUPPORTED 2>&1 || true"))
		}
		before := localeSum(h, "/etc/locale.gen")
		cfg := h.graph(`locale "eo" { name = "eo" }`)
		if got := summary(h.plan(cfg)); got != "locale.eo:create" {
			t.Fatalf("plan %s", got)
		}
		err := localeApplyErr(h, cfg)
		if !strings.Contains(err.Error(), "locales is not installed: install it first, with an apt_package or dnf_package in depends_on") {
			t.Fatalf("err %v", err)
		}
		if localeSum(h, "/etc/locale.gen") != before {
			t.Fatalf("/etc/locale.gen changed: %s", h.sh("grep -n eo /etc/locale.gen || true"))
		}

		// Without a line to enable, the plan would look in SUPPORTED, which
		// went with the package: absent all the same.
		h.sh(`sed -i '/^# *eo UTF-8$/d' /etc/locale.gen`)
		if got := summary(h.plan(cfg)); got != "locale.eo:create" {
			t.Fatalf("plan without a line: %s", got)
		}

		h.apply(h.graph(`
apt_package "locales" { name = "locales" }
locale "eo" {
  name       = "eo"
  depends_on = [apt_package.locales]
}`))
		if !localeOn(h, "eo") || !localeEnabled(h, "eo UTF-8") {
			t.Fatalf("eo not created: %s", h.sh("locale -a; grep -n eo /etc/locale.gen || true"))
		}
		h.apply(h.graph(""))
	})
}

// The locales package removed but not purged leaves what is enabled in
// /etc/locale.gen, and installing it again compiles that. So de_CH.UTF-8,
// which someone enabled, is adopted by the apply that installs the package, and
// the plan says so. de_LI.UTF-8, whose line is commented, is tend's own. Each
// stays what it was when the package is removed under tend.
func TestLocaleAdoptedWithoutLocales(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("removes the locales package: containers only")
		}
		remove := func() {
			t.Helper()
			h.sh(aptWait + "w apt-get remove -y -q locales >/dev/null")
			if !localeEnabled(h, "de_CH.UTF-8 UTF-8") || localeOn(h, "de_CH.utf8") || h.exists("/usr/sbin/locale-gen") {
				t.Fatalf("want de_CH.UTF-8 enabled and not compiled, locale-gen gone: %s", h.sh("locale -a; ls /usr/sbin/locale-gen 2>&1 || true"))
			}
		}
		h.install("locales")
		h.sh(`sed -i 's/^# de_CH.UTF-8 UTF-8$/de_CH.UTF-8 UTF-8/' /etc/locale.gen && locale-gen --keep-existing && localedef --no-archive -i eo -f UTF-8 eo`)
		remove()

		// Compiled outside the archive, which alone goes with the package: a
		// locale that is there and not enabled.
		p := h.plan(h.graph(`locale "eo" { name = "eo" }`))
		if got := summary(p); got != "locale.eo:create(adopt)" || len(p.Changes[0].Diff) != 1 || p.Changes[0].Diff[0].Attr != "enabled" {
			t.Errorf("a compiled locale: got %s %+v", got, p.Changes)
		}

		own := `
apt_package "locales" { name = "locales" }
locale "own" {
  name       = "de_LI.UTF-8"
  depends_on = [apt_package.locales]
}`
		cfg := h.graph(own + `
locale "enabled" {
  name       = "de_CH.UTF-8"
  depends_on = [apt_package.locales]
}`)
		p = h.apply(cfg)
		if got := summary(p); got != "apt_package.locales:create locale.own:create locale.enabled:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if d := p.Changes[2].Diff; len(d) != 1 || d[0].Attr != "generated" {
			t.Errorf("de_CH.UTF-8 is enabled and not compiled, the plan says %+v", d)
		}
		if !localeOn(h, "de_CH.utf8") || !localeOn(h, "de_LI.utf8") {
			t.Fatalf("not compiled: %s", h.sh("locale -a"))
		}

		// The package removed by hand: both are still enabled.
		remove()
		p = h.plan(cfg)
		if got := summary(p); got != "apt_package.locales:create locale.own:update locale.enabled:update" || len(p.Drift) != 3 {
			t.Fatalf("without the package: %s, drift %+v", got, p.Drift)
		}
		h.apply(cfg)

		h.undecided(h.graph(own), "locale.enabled")
		h.apply(h.graph(own + removed("locale.enabled", "forget")))
		if !localeEnabled(h, "de_CH.UTF-8 UTF-8") || !localeOn(h, "de_CH.utf8") {
			t.Fatalf("a forgotten locale is gone: %s", h.sh("locale -a"))
		}
		if got := summary(h.apply(h.graph(""))); got != "locale.own:delete apt_package.locales:delete" {
			t.Fatalf("got %s", got)
		}
		if localeEnabled(h, "de_LI.UTF-8 UTF-8") || !localeEnabled(h, "de_CH.UTF-8 UTF-8") {
			t.Fatalf("want de_LI.UTF-8 alone disabled: %s", h.sh("grep '^[^#]' /etc/locale.gen || true"))
		}
	})
}

// debconf's "All locales" makes /etc/locale.gen a link to the package's own
// list, and removing the package takes the list and leaves the link. What the
// list enables comes back with the package, so the apply that installs that
// adopts the locale, which its plan cannot see. The whole list takes many
// minutes to compile: dpkg leaves it out here, and the config writes a short one.
func TestLocaleAllLocalesWithoutLocales(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("removes the locales package: containers only")
		}
		remove := func() {
			t.Helper()
			h.sh(aptWait + "w apt-get remove -y -q locales >/dev/null; rm -f /usr/share/i18n/SUPPORTED; mkdir -p /usr/share/i18n")
			if h.root("test -L /etc/locale.gen").Run() != nil || h.exists("/etc/locale.gen") || h.exists("/usr/sbin/locale-gen") || localeOn(h, "de_CH.utf8") {
				t.Fatalf("want /etc/locale.gen a dangling link, locale-gen and de_CH.UTF-8 gone: %s",
					h.sh("ls -l /etc/locale.gen /usr/sbin/locale-gen 2>&1 || true; locale -a"))
			}
		}
		h.install("locales")
		h.sh("echo path-exclude=/usr/share/i18n/SUPPORTED > /etc/dpkg/dpkg.cfg.d/tend-locales && ln -sf /usr/share/i18n/SUPPORTED /etc/locale.gen && rm /usr/share/i18n/SUPPORTED")
		if err := localePlanErr(h, h.graph(`locale "all" { name = "de_CH.UTF-8" }`)); !strings.Contains(err.Error(), "/etc/locale.gen is a symlink to a missing file") {
			t.Fatalf("with the package: %v", err)
		}
		remove()

		packages := `
file "list" {
  path    = "/usr/share/i18n/SUPPORTED"
  content = "de_CH.UTF-8 UTF-8\n"
}
apt_package "locales" {
  name       = "locales"
  depends_on = [file.list]
}`
		cfg := h.graph(packages + `
locale "all" {
  name       = "de_CH.UTF-8"
  depends_on = [apt_package.locales]
}`)
		const creates = "file.list:create apt_package.locales:create locale.all:create"
		if got := summary(h.apply(cfg)); got != creates {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("readlink /etc/locale.gen"); got != "/usr/share/i18n/SUPPORTED\n" || !localeOn(h, "de_CH.utf8") {
			t.Fatalf("/etc/locale.gen links to %q: %s", got, h.sh("locale -a"))
		}
		h.undecided(h.graph(packages), "locale.all")

		// The package removed by hand: the plan makes all of it again, and
		// deleting the locale finds nothing that is compiled.
		remove()
		if got := summary(h.plan(cfg)); got != creates {
			t.Fatalf("without the package: %s", got)
		}
		h.unread(cfg, "locales is not installed", "locale.all")
		if got := summary(h.apply(h.graph(removed("locale.all", "delete")))); got != "locale.all:delete apt_package.locales:delete file.list:delete" {
			t.Fatalf("got %s", got)
		}
	})
}

// localeLangFile is the file a host's default locale is in.
func localeLangFile(h *host) string {
	if h.family == "debian" {
		return "/etc/default/locale"
	}
	return "/etc/locale.conf"
}

// localeLang is LANG as a login shell gets it from f.
func localeLang(h *host, f string) string {
	h.t.Helper()
	return h.sh("unset LANG; . " + f + "; printf %s \"$LANG\"")
}

// localeKeepLang puts the host's LANG back after the test, with PID 1's:
// removing a system_locale leaves it.
func localeKeepLang(h *host) {
	h.t.Helper()
	if !h.shared {
		return
	}
	f, saved := localeLangFile(h), "/var/tmp/tend-e2e-lang"
	env := "unset-environment LANG"
	for line := range strings.Lines(h.sh("systemctl show-environment")) {
		if strings.HasPrefix(line, "LANG=") {
			env = "set-environment " + quote(strings.TrimSpace(line))
		}
	}
	h.fixture("cp -p "+f+" "+saved, "cat "+saved+" > "+f+" && rm -f "+saved+" && systemctl "+env+" && systemctl stop systemd-localed.service")
}

func TestSystemLocale(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		// One per host.
		err := localePlanErr(h, h.graph(`
system_locale "a" { lang = "C.UTF-8" }
system_locale "b" { lang = "C.UTF-8" }`))
		if !strings.Contains(err.Error(), `system_locale.a and system_locale.b both manage system_locale "system_locale": keep one`) {
			t.Fatalf("err %v", err)
		}

		localeSetup(h, "de")
		had := localeOn(h, "de_CH.utf8")
		f := localeLangFile(h)
		booted := h.root("test -d /run/systemd/system").Run() == nil
		localeKeepLang(h)
		// Another variable in the file, which tend leaves alone.
		h.fixture("printf 'LC_TIME=C.UTF-8\\n' >> "+f, "sed -i --follow-symlinks '/^LC_TIME=C.UTF-8$/d' "+f)
		link := h.root("test -L "+f).Run() == nil
		h.user("tend-locale")

		cfg := func(lang string) *graph.Graph {
			return h.graph(`
locale "l" { name = "de_CH.UTF-8" }
system_locale "l" {
  lang       = "` + lang + `"
  depends_on = [locale.l]
}`)
		}
		if got := summary(h.apply(cfg("de_CH.UTF-8"))); !strings.Contains(got, "system_locale.l:create") {
			t.Fatalf("got %s", got)
		}
		check := func(want string) {
			t.Helper()
			if got := localeLang(h, f); got != want {
				t.Fatalf("LANG %q, want %q: %s", got, want, h.sh("cat "+f))
			}
			if got := h.as("tend-locale", `printf %s "$LANG"`); got != want {
				t.Fatalf("a login gets LANG %q, want %q: %s", got, want, h.sh("cat "+f))
			}
			if h.root("grep -qx LC_TIME=C.UTF-8 "+f).Run() != nil {
				t.Fatalf("LC_TIME lost: %s", h.sh("cat "+f))
			}
			if now := h.root("test -L "+f).Run() == nil; now != link {
				t.Fatalf("%s a symlink: %v, before %v", f, now, link)
			}
		}
		check("de_CH.UTF-8")
		if booted {
			if !strings.Contains(h.sh("systemctl show-environment"), "LANG=de_CH.UTF-8\n") {
				t.Fatalf("PID 1: %s", h.sh("systemctl show-environment"))
			}
			if !strings.Contains(h.sh("localectl status"), "LANG=de_CH.UTF-8") {
				t.Fatalf("localed: %s", h.sh("localectl status"))
			}
		}

		// Changed by hand: drift on lang, and the apply writes it again.
		h.sh(`sed -i --follow-symlinks 's/^LANG=.*/LANG=C.UTF-8/' ` + f)
		p := h.plan(cfg("de_CH.UTF-8"))
		if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "lang" || summary(p) != "system_locale.l:update" {
			t.Fatalf("drift: %+v", p)
		}
		h.apply(cfg("de_CH.UTF-8"))
		check("de_CH.UTF-8")

		// A locale the host lacks: the apply fails, and the file stays.
		if !localeOn(h, "eo") {
			written := localeSum(h, f)
			err := localeApplyErr(h, cfg("eo"))
			if !strings.Contains(err.Error(), `locale "eo" is not available: add a locale resource for it and depends_on`) {
				t.Fatalf("err %v", err)
			}
			if localeSum(h, f) != written {
				t.Fatalf("%s changed: %s", f, h.sh("cat "+f))
			}
		}

		// Removal leaves LANG, and needs no decision.
		h.apply(h.graph(`locale "l" { name = "de_CH.UTF-8" }`))
		check("de_CH.UTF-8")
		if had || h.family != "debian" {
			return
		}

		// LANG names the locale, so removing that leaves it as it is.
		h.apply(h.graph(""))
		check("de_CH.UTF-8")
		if !localeOn(h, "de_CH.utf8") || !localeEnabled(h, "de_CH.UTF-8 UTF-8") {
			t.Fatal("the removal deleted the host's default locale")
		}
		// Removed as the config moves LANG to another, it goes.
		if got := summary(h.apply(cfg("de_CH.UTF-8"))); !strings.Contains(got, "locale.l:create(adopt)") {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(`system_locale "l" { lang = "C.UTF-8" }` + removed("locale.l", "delete")))
		check("C.UTF-8")
		if localeInArchive(h, "de_CH.utf8") || localeEnabled(h, "de_CH.UTF-8 UTF-8") {
			t.Fatal("de_CH.UTF-8 is left")
		}
	})
}

// localeOtherLangs are two built-in locales other than orig, for changes
// back and forth.
func localeOtherLangs(orig string) [2]string {
	langs := [2]string{"POSIX", "C.UTF-8"}
	for i, l := range langs {
		if l == orig {
			langs[i] = "C"
		}
	}
	return langs
}

// systemd-localed masked, as some hardening does: an apply works whether
// localed was stopped when it was masked or still runs. (try-restart of a
// masked unit fails before systemd 255.)
func TestSystemLocaleMaskedLocaled(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		f := localeLangFile(h)
		orig := ""
		if h.exists(f) {
			orig = localeLang(h, f)
		}
		localeKeepLang(h)
		h.fixture("true", "systemctl unmask systemd-localed.service")
		for i, running := range []bool{false, true} {
			lang := localeOtherLangs(orig)[i]
			if running {
				// localed answers a query, then is masked: it runs on.
				h.sh("systemctl unmask systemd-localed.service && localectl status >/dev/null && systemctl mask systemd-localed.service && systemctl is-active --quiet systemd-localed.service")
			} else {
				h.sh("systemctl stop systemd-localed.service && systemctl mask systemd-localed.service")
			}
			h.apply(h.graph(`system_locale "s" { lang = "` + lang + `" }`))
			if got := localeLang(h, f); got != lang {
				t.Fatalf("running %v: LANG %q, want %q", running, got, lang)
			}
			if !strings.Contains(h.sh("systemctl show-environment"), "LANG="+lang+"\n") {
				t.Fatalf("running %v: PID 1: %s", running, h.sh("systemctl show-environment"))
			}
		}
	})
}

// Changes in a row while systemd-localed runs, as a script or a test suite
// makes them: none fails, and localed reports the last one. A restart per
// change counts against systemd's start limit (5 in 10 s) and keeps localed
// running for its idle timeout, so the next change restarts it again.
func TestSystemLocaleChangesInARow(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		f := localeLangFile(h)
		orig := ""
		if h.exists(f) {
			orig = localeLang(h, f)
		}
		localeKeepLang(h)
		langs := localeOtherLangs(orig)
		h.fixture("true", "systemctl reset-failed systemd-localed.service || true")
		h.sh("localectl status >/dev/null")
		lang := ""
		for i := range 10 {
			lang = langs[i%2]
			g := h.graph(`system_locale "s" { lang = "` + lang + `" }`)
			if _, err := h.target.Apply(t.Context(), g, h.plan(g), nil); err != nil {
				t.Fatalf("change %d, to %s: %v", i+1, lang, err)
			}
		}
		if st := h.sh("localectl status"); !strings.Contains(st, "LANG="+lang+"\n") {
			t.Fatalf("localed after the changes, want LANG=%s: %s", lang, st)
		}
	})
}
