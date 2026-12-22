package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// dcShow is debconf-show's lines for an owner's questions, sorted: "*"
// marks a question seen.
func dcShow(h *host, owner string) string {
	h.t.Helper()
	return h.sh("debconf-show " + owner + " | sort")
}

// dcLine is debconf-show's line for question q of owner, without its
// newline; "" when owner has no such question.
func dcLine(h *host, owner, q string) string {
	h.t.Helper()
	for line := range strings.Lines(h.sh("debconf-show " + owner)) {
		if strings.HasPrefix(line[1:], " "+q+":") {
			return strings.TrimSuffix(line, "\n")
		}
	}
	return ""
}

// dcGet is debconf's answer to question q, read with debconf-communicate,
// which shows passwords.
func dcGet(h *host, q string) string {
	h.t.Helper()
	out := h.sh("printf 'GET %s\\n' " + q + " | DEBIAN_FRONTEND=noninteractive debconf-communicate")
	value, ok := strings.CutPrefix(strings.TrimSuffix(out, "\n"), "0 ")
	if !ok && out != "0\n" {
		h.t.Fatalf("GET %s: %q", q, out)
	}
	return value
}

// dcTemplateType is the Type of question q's template in templates.dat.
func dcTemplateType(h *host, q string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("awk -v q=" + quote(q) + ` '$0 == "Name: " q { t = 1; next } t && /^Type: / { print $2; exit } /^$/ { t = 0 }' /var/cache/debconf/templates.dat`))
}

// dcEntry is question q's record in config.dat, as debconf wrote it.
func dcEntry(h *host, q string) string {
	h.t.Helper()
	return h.sh(`awk -v q=` + quote(q) + ` '$0 == "Name: " q { p = 1 } p && /^$/ { exit } p' /var/cache/debconf/config.dat`)
}

// dcRecords counts question q's records in config.dat, passwords.dat and
// templates.dat, such as "1 0 1".
func dcRecords(h *host, q string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh(`for f in config passwords templates; do printf '%s ' $(grep -c '^Name: ` + q + `$' /var/cache/debconf/$f.dat); done`))
}

// dcForget is a fixture's undo that drops question q, of owner
// tend-e2e-debconf, if a failed test left it.
func dcForget(q string) string {
	return `printf 'UNREGISTER ` + q + `\n' | DEBIAN_FRONTEND=noninteractive debconf-communicate tend-e2e-debconf >/dev/null 2>&1 || true`
}

// dcDigest is a password as plans show it.
func dcDigest(v string) string {
	sum := sha256.Sum256([]byte(v))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// dcBackup is the backup of an adopted question's password.
func dcBackup(q string) string {
	sum := sha256.Sum256([]byte("debconf " + q))
	return "/var/lib/tend/backups/" + hex.EncodeToString(sum[:])[:16] + "-passwords.dat"
}

// dcState is tend's state on the host: the last snapshot and its journal.
func dcState(h *host) string {
	h.t.Helper()
	return h.sh("cat /var/lib/tend/state.json /var/lib/tend/state.journal 2>/dev/null || true")
}

// dcDrift is the attributes of address's drift in p, or nil.
func dcDrift(p *engine.Plan, address string) []string {
	for _, d := range p.Drift {
		if d.Address == address {
			var attrs []string
			for _, f := range d.Diff {
				attrs = append(attrs, f.Attr)
			}
			if d.Gone {
				attrs = append(attrs, "(gone)")
			}
			return attrs
		}
	}
	return nil
}

// TestDebconfAnswer: answers tend creates, their drift, an update, and
// their removal, which deletes the questions with their dummy templates.
func TestDebconfAnswer(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		cfg := func(str string) string {
			return `
debconf "string" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/string"
  type     = "string"
  value    = "` + str + `"
}
debconf "odd" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/odd"
  type     = "string"
  value    = "tab\there, \u00fcn\u00efcode \\"
}
debconf "boolean" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/boolean"
  type     = "boolean"
  value    = true
}
debconf "multi" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/multi"
  type     = "multiselect"
  value    = "b, a"
}`
		}
		p := h.apply(h.graph(cfg("  two  spaces")))
		if got := summary(p); got != "debconf.string:create debconf.odd:create debconf.boolean:create debconf.multi:create" {
			t.Fatalf("got %s", got)
		}
		want := "* tend-e2e-debconf/boolean: true\n* tend-e2e-debconf/multi: b, a\n* tend-e2e-debconf/odd: tab\there, ünïcode \\\n* tend-e2e-debconf/string:   two  spaces\n"
		if got := dcShow(h, "tend-e2e-debconf"); got != want {
			t.Fatalf("debconf-show:\n%q\nwant\n%q", got, want)
		}
		for q, typ := range map[string]string{"string": "string", "boolean": "boolean", "multi": "multiselect"} {
			if got := dcTemplateType(h, "tend-e2e-debconf/"+q); got != typ {
				t.Fatalf("%s's template is a %q", q, got)
			}
		}

		// By hand: the string and the boolean change; the multiselect's
		// choices only change order, which is no change.
		h.sh(`printf 'tend-e2e-debconf tend-e2e-debconf/string string by hand
tend-e2e-debconf tend-e2e-debconf/boolean boolean false
tend-e2e-debconf tend-e2e-debconf/multi multiselect a, b
' | debconf-set-selections`)
		g := h.graph(cfg("  two  spaces"))
		p = h.plan(g)
		if got := summary(p); got != "debconf.string:update debconf.boolean:update" {
			t.Fatalf("got %s", got)
		}
		if len(p.Drift) != 2 || !slices.Equal(dcDrift(p, "debconf.string"), []string{"value"}) || !slices.Equal(dcDrift(p, "debconf.boolean"), []string{"value"}) {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(g)
		want = "* tend-e2e-debconf/boolean: true\n* tend-e2e-debconf/multi: a, b\n* tend-e2e-debconf/odd: tab\there, ünïcode \\\n* tend-e2e-debconf/string:   two  spaces\n"
		if got := dcShow(h, "tend-e2e-debconf"); got != want {
			t.Fatalf("debconf-show after the fix:\n%q\nwant\n%q", got, want)
		}

		// A changed answer is an update.
		if got := summary(h.apply(h.graph(cfg("changed")))); got != "debconf.string:update" {
			t.Fatalf("got %s", got)
		}
		if got := dcLine(h, "tend-e2e-debconf", "tend-e2e-debconf/string"); got != "* tend-e2e-debconf/string: changed" {
			t.Fatalf("debconf-show: %q", got)
		}

		// Two answers to one question fail the plan.
		planFails(t, h, cfg("changed")+`
debconf "again" {
  package  = "tend-e2e-other"
  question = "tend-e2e-debconf/string"
  type     = "string"
  value    = "other"
}`, []string{`both manage debconf "tend-e2e-debconf/string": keep one`})

		// Removal deletes the questions tend created, and their dummy
		// templates.
		h.apply(h.graph(""))
		if got := dcShow(h, "tend-e2e-debconf"); got != "" {
			t.Fatalf("debconf-show after removal: %q", got)
		}
		if got := h.sh("grep -c '^Name: tend-e2e-debconf/' /var/cache/debconf/templates.dat || true"); got != "0\n" {
			t.Fatalf("%s dummy templates are left", strings.TrimSpace(got))
		}
	})
}

// TestDebconfRetypeKeepsIgnoredValue: the type of a question no package
// registered, changed by hand, is drift the apply fixes; with value in
// ignore_changes, the fix keeps the answer changed by hand.
func TestDebconfRetypeKeepsIgnoredValue(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		g := h.graph(`
debconf "kept" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/kept"
  type     = "string"
  value    = "first"
  lifecycle {
    ignore_changes = ["value"]
  }
}`)
		h.apply(g)
		h.sh(`printf 'tend-e2e-debconf tend-e2e-debconf/kept select by hand\n' | debconf-set-selections`)
		p := h.plan(g)
		if got := summary(p); got != "debconf.kept:update" || !slices.Equal(dcDrift(p, "debconf.kept"), []string{"type"}) {
			t.Fatalf("got %s, drift %+v", got, p.Drift)
		}
		if d := p.Changes[0].Diff; len(d) != 1 || d[0].Attr != "type" {
			t.Fatalf("diff %+v", d)
		}
		h.apply(g)
		if got := dcTemplateType(h, "tend-e2e-debconf/kept"); got != "string" {
			t.Fatalf("template type %q", got)
		}
		if got := dcLine(h, "tend-e2e-debconf", "tend-e2e-debconf/kept"); got != "* tend-e2e-debconf/kept: by hand" {
			t.Fatalf("debconf-show: %q", got)
		}
		h.apply(h.graph(""))
		if got := dcShow(h, "tend-e2e-debconf"); got != "" {
			t.Fatalf("debconf-show after removal: %q", got)
		}
	})
}

// TestDebconfRetypedByHand: a question's dummy template retyped by hand,
// with the answer's choices in another order, converges in one apply: the
// answer is compared as the config's type compares it, a string's exactly,
// a multiselect's choices in any order.
func TestDebconfRetypedByHand(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		for _, tc := range []struct {
			typ, value, byHand string
			drift              []string
			want               string
		}{
			{"string", "a, b", "multiselect b, a", []string{"type", "value"}, "a, b"},
			// Only the type changes: the answer stays as the host has it.
			{"multiselect", "b, a", "string a, b", []string{"type"}, "a, b"},
		} {
			q := "tend-e2e-debconf/retyped-" + tc.typ
			g := h.graph(`
debconf "retyped" {
  package  = "tend-e2e-debconf"
  question = "` + q + `"
  type     = "` + tc.typ + `"
  value    = "` + tc.value + `"
}`)
			h.apply(g)
			h.sh(`printf 'tend-e2e-debconf ` + q + ` ` + tc.byHand + `\n' | debconf-set-selections`)
			p := h.plan(g)
			if got := summary(p); got != "debconf.retyped:update" || !slices.Equal(dcDrift(p, "debconf.retyped"), tc.drift) {
				t.Fatalf("%s: got %s, drift %+v", tc.typ, got, p.Drift)
			}
			h.apply(g)
			if got := dcTemplateType(h, q); got != tc.typ {
				t.Fatalf("%s: template type %q", tc.typ, got)
			}
			if got := dcGet(h, q); got != tc.want {
				t.Fatalf("%s: GET %q", tc.typ, got)
			}
			h.apply(h.graph(""))
		}
		if got := dcShow(h, "tend-e2e-debconf"); got != "" {
			t.Fatalf("debconf-show after removal: %q", got)
		}
	})
}

// TestDebconfBackslashN: debconf's files read a backslash followed by "n"
// as a line break, so a value holding one is refused; an original answer
// holding a line break is restored as it was.
func TestDebconfBackslashN(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		for _, typ := range []string{"string", "password"} {
			err := fileBlockLoadErr(h, `
debconf "bs" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/bs"
  type     = "`+typ+`"
  value    = "C:\\new\\table"
}`)
			if !strings.Contains(err.Error(), `debconf.bs: value must not hold a backslash followed by "n": debconf reads it back as a line break`) || strings.Contains(err.Error(), "table") {
				t.Fatalf("%s: err = %v", typ, err)
			}
		}
		if got := dcShow(h, "tend-e2e-debconf"); got != "" {
			t.Fatalf("debconf-show: %q", got)
		}

		// printf writes "a\nb", which debconf reads back as a, a line
		// break, b.
		h.fixture(`printf 'tend-e2e-debconf tend-e2e-debconf/nl string a\\nb\n' | debconf-set-selections`,
			`printf 'RESET tend-e2e-debconf/nl\nUNREGISTER tend-e2e-debconf/nl\n' | DEBIAN_FRONTEND=noninteractive debconf-communicate tend-e2e-debconf >/dev/null || true`)
		stored := func() string {
			t.Helper()
			return h.sh(`grep -A2 '^Name: tend-e2e-debconf/nl$' /var/cache/debconf/config.dat | grep '^Value: '`)
		}
		orig := stored()
		if orig != "Value: a\\nb\n" {
			t.Fatalf("fixture: %q", orig)
		}
		p := h.apply(h.graph(`
debconf "nl" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/nl"
  type     = "string"
  value    = "c"
}`))
		if d := p.Changes[0].Diff; summary(p) != "debconf.nl:create(adopt)" || len(d) != 1 || d[0].Old != "a\nb" {
			t.Fatalf("got %s %+v", summary(p), d)
		}
		h.apply(h.graph(""))
		if got := stored(); got != orig {
			t.Fatalf("restored %q, want %q", got, orig)
		}
	})
}

// TestDebconfPasswordStaysPrivate: a password written to a question that
// was another type, tend's own or adopted, moves to the root-only
// passwords.dat with the question's owners, flags and variables, and never
// lands in a file another user can read, config.dat or its backup; a move
// that cannot save the passwords database changes nothing.
func TestDebconfPasswordStaysPrivate(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const secret = "tend-secret-a1b2c3d4"
		private := func(what string) {
			t.Helper()
			if got := h.sh("su -s /bin/sh nobody -c 'cat /var/cache/debconf/*' 2>/dev/null | grep -c " + secret + " || true"); got != "0\n" {
				t.Fatalf("%s: user nobody reads the password in debconf's files", what)
			}
			if got := h.sh("grep -c " + secret + " /var/cache/debconf/passwords.dat || true"); got != "1\n" {
				t.Fatalf("%s: passwords.dat holds the password %s times", what, strings.TrimSpace(got))
			}
		}
		cfg := func(q, typ, v string) string {
			return `
debconf "retype" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/` + q + `"
  type     = "` + typ + `"
  value    = "` + v + `"
}`
		}

		// The config corrects the type of an answer tend created.
		h.apply(h.graph(cfg("retype", "string", "not-secret")))
		p := h.apply(h.graph(cfg("retype", "password", secret)))
		if got := summary(p); got != "debconf.retype:update" {
			t.Fatalf("got %s", got)
		}
		if raw, _ := json.Marshal(p); strings.Contains(string(raw), secret) {
			t.Fatalf("plan: %s", raw)
		}
		private("a type changed to password")
		if got := dcLine(h, "tend-e2e-debconf", "tend-e2e-debconf/retype"); got != "* tend-e2e-debconf/retype: (password omitted)" {
			t.Fatalf("debconf-show: %q", got)
		}
		if got := dcGet(h, "tend-e2e-debconf/retype"); got != secret {
			t.Fatalf("GET %q", got)
		}
		h.apply(h.graph(""))
		if got := h.sh("debconf-show tend-e2e-debconf; grep -c '^Name: tend-e2e-debconf/' /var/cache/debconf/passwords.dat /var/cache/debconf/config.dat /var/cache/debconf/templates.dat || true"); got != "/var/cache/debconf/passwords.dat:0\n/var/cache/debconf/config.dat:0\n/var/cache/debconf/templates.dat:0\n" {
			t.Fatalf("after removal: %q", got)
		}

		// An adopted string with two owners, unseen, and a variable: all
		// move along, and removal restores the string.
		undo := func(q string) string {
			return `for o in tend-e2e-debconf tend-e2e-other; do printf 'RESET ` + q + `\nUNREGISTER ` + q + `\n' | DEBIAN_FRONTEND=noninteractive debconf-communicate $o >/dev/null || true; done`
		}
		h.fixture(`printf 'tend-e2e-debconf tend-e2e-debconf/adopted string plain\ntend-e2e-other tend-e2e-debconf/adopted string plain\n' | debconf-set-selections -u
printf 'SUBST tend-e2e-debconf/adopted tendvar kept\n' | DEBIAN_FRONTEND=noninteractive debconf-communicate tend-e2e-debconf >/dev/null`, undo("tend-e2e-debconf/adopted"))
		if got := summary(h.apply(h.graph(cfg("adopted", "password", secret)))); got != "debconf.retype:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		private("an adopted string answered as a password")
		if got := h.sh(`awk '$0 == "Name: tend-e2e-debconf/adopted" { p = 1 } p && /^$/ { exit } p' /var/cache/debconf/passwords.dat | grep -v '^Value: '`); got != "Name: tend-e2e-debconf/adopted\nTemplate: tend-e2e-debconf/adopted\nOwners: tend-e2e-debconf, tend-e2e-other\nFlags: seen\nVariables:\n tendvar = kept\n" {
			t.Fatalf("passwords.dat: %q", got)
		}
		h.apply(h.graph(""))
		for _, owner := range []string{"tend-e2e-debconf", "tend-e2e-other"} {
			if got := dcLine(h, owner, "tend-e2e-debconf/adopted"); got != "  tend-e2e-debconf/adopted: plain" {
				t.Fatalf("%s: restored %q", owner, got)
			}
		}

		// The passwords database cannot be saved: the move stops before
		// config.dat drops the question, and the adoption leaves nothing.
		h.fixture(`printf 'tend-e2e-debconf tend-e2e-debconf/unsaved string plain\n' | debconf-set-selections`, undo("tend-e2e-debconf/unsaved"))
		h.fixture("mkdir /var/cache/debconf/passwords.dat-new", "rmdir /var/cache/debconf/passwords.dat-new 2>/dev/null; true")
		g := h.graph(cfg("unsaved", "password", secret))
		p = h.plan(g)
		if got := summary(p); got != "debconf.retype:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), `move debconf question tend-e2e-debconf/unsaved to the passwords database: `) || !strings.Contains(err.Error(), `debconf: DbDriver "passwords": could not write /var/cache/debconf/passwords.dat-new`) {
			t.Fatalf("err = %v", err)
		}
		if got := dcLine(h, "tend-e2e-debconf", "tend-e2e-debconf/unsaved"); got != "* tend-e2e-debconf/unsaved: plain" {
			t.Fatalf("debconf-show: %q", got)
		}
		if got := h.sh("grep -c '^Name: tend-e2e-debconf/unsaved$' /var/cache/debconf/config.dat || true"); got != "1\n" {
			t.Fatalf("config.dat holds the question %s times", strings.TrimSpace(got))
		}
		h.sh("rmdir /var/cache/debconf/passwords.dat-new")
		h.apply(g)
		private("an adoption after a failed move")
		h.apply(h.graph(""))
		if got := dcGet(h, "tend-e2e-debconf/unsaved"); got != "plain" {
			t.Fatalf("restored %q", got)
		}
	})
}

// TestDebconfPackageChanged: removing an answer whose package the config
// changed drops every owner tend's writes added: a question tend created
// is deleted, an adopted one keeps exactly its original owners.
func TestDebconfPackageChanged(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		cfg := func(pkg, q, v string) string {
			return `
debconf "pc" {
  package  = "` + pkg + `"
  question = "` + q + `"
  type     = "string"
  value    = "` + v + `"
}`
		}
		h.apply(h.graph(cfg("tend-e2e-debconf", "tend-e2e-debconf/pc", "one")))
		if got := summary(h.apply(h.graph(cfg("tend-e2e-other", "tend-e2e-debconf/pc", "two")))); got != "debconf.pc:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if got := h.sh("debconf-show tend-e2e-debconf tend-e2e-other; grep -c '^Name: tend-e2e-debconf/pc$' /var/cache/debconf/config.dat /var/cache/debconf/templates.dat || true"); got != "/var/cache/debconf/config.dat:0\n/var/cache/debconf/templates.dat:0\n" {
			t.Fatalf("removing a created answer left its question: %q", got)
		}

		// Adopted while no package registered it: owners tend added under
		// either package go.
		h.fixture(`printf 'tend-e2e-debconf tend-e2e-debconf/pc-adopted string orig\n' | debconf-set-selections`,
			`for o in tend-e2e-debconf tend-e2e-other tend-e2e-third; do printf 'RESET tend-e2e-debconf/pc-adopted\nUNREGISTER tend-e2e-debconf/pc-adopted\n' | DEBIAN_FRONTEND=noninteractive debconf-communicate $o >/dev/null || true; done`)
		h.apply(h.graph(cfg("tend-e2e-other", "tend-e2e-debconf/pc-adopted", "one")))
		if got := summary(h.apply(h.graph(cfg("tend-e2e-third", "tend-e2e-debconf/pc-adopted", "two")))); got != "debconf.pc:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if got := dcShow(h, "tend-e2e-debconf") + dcShow(h, "tend-e2e-other") + dcShow(h, "tend-e2e-third"); got != "* tend-e2e-debconf/pc-adopted: orig\n" {
			t.Fatalf("debconf-show after removal: %q", got)
		}

		// Adopted from its package, debconf, by another one, then the
		// config names debconf: debconf keeps its question. The owner the
		// first config named stays registered (a package's question is told
		// apart from its owners only by the spec's package).
		orig := dcLine(h, "debconf", "debconf/priority")
		var values []string
		for _, v := range []string{"critical", "high", "medium", "low"} {
			if !strings.HasSuffix(orig, ": "+v) {
				values = append(values, v)
			}
		}
		priority := func(pkg, v string) *graph.Graph {
			return h.graph(strings.ReplaceAll(cfg(pkg, "debconf/priority", v), `type     = "string"`, `type     = "select"`))
		}
		h.fixture("true", `printf 'UNREGISTER debconf/priority\n' | DEBIAN_FRONTEND=noninteractive debconf-communicate tend-e2e-other >/dev/null || true`)
		if got := summary(h.apply(priority("tend-e2e-other", values[0]))); got != "debconf.pc:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(priority("debconf", values[1]))); got != "debconf.pc:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if got := dcLine(h, "debconf", "debconf/priority"); got != orig {
			t.Fatalf("restored %q, want %q", got, orig)
		}
	})
}

// TestDebconfAdoptedAnswerIsRestored: removing an adopted answer puts back
// the original, with its seen flag, and drops the owner tend added; a
// password's original is kept in a root-only backup, never in a plan or
// in state.
func TestDebconfAdoptedAnswerIsRestored(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		// debconf/priority is on every host, owned by debconf.
		orig := dcLine(h, "debconf", "debconf/priority")
		if orig == "" {
			t.Fatal("no debconf/priority")
		}
		value := "critical"
		if strings.HasSuffix(orig, ": critical") {
			value = "medium"
		}
		for _, pkg := range []string{"debconf", "tend-e2e-other"} {
			p := h.apply(h.graph(`
debconf "priority" {
  package  = "` + pkg + `"
  question = "debconf/priority"
  type     = "select"
  value    = "` + value + `"
}`))
			if got := summary(p); got != "debconf.priority:create(adopt)" {
				t.Fatalf("%s: got %s", pkg, got)
			}
			if d := p.Changes[0].Diff; len(d) != 1 || d[0].Attr != "value" || d[0].New != value || d[0].Old != orig[strings.Index(orig, ": ")+2:] {
				t.Fatalf("%s: diff %+v", pkg, d)
			}
			if got := dcLine(h, pkg, "debconf/priority"); got != "* debconf/priority: "+value {
				t.Fatalf("%s: debconf-show: %q", pkg, got)
			}
			h.apply(h.graph(""))
			if got := dcLine(h, "debconf", "debconf/priority"); got != orig {
				t.Fatalf("%s: restored %q, want %q", pkg, got, orig)
			}
			if got := dcShow(h, "tend-e2e-other"); got != "" {
				t.Fatalf("%s: tend-e2e-other still owns %q", pkg, got)
			}
		}

		// A password: the original goes to a backup, plans and state show
		// digests only.
		const pwOrig, pwNew = "tend-orig-pw-7f3a", "tend-new-pw-91c2"
		h.fixture(`printf 'tend-e2e-debconf tend-e2e-debconf/pw password `+pwOrig+`\n' | debconf-set-selections`,
			`printf 'RESET tend-e2e-debconf/pw\nUNREGISTER tend-e2e-debconf/pw\n' | DEBIAN_FRONTEND=noninteractive debconf-communicate tend-e2e-debconf >/dev/null || true`)
		pw := func(v string) string {
			return `
debconf "pw" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/pw"
  type     = "password"
  value    = "` + v + `"
}`
		}
		p := h.apply(h.graph(pw(pwNew)))
		if got := summary(p); got != "debconf.pw:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		raw, _ := json.Marshal(p)
		if strings.Contains(string(raw), pwOrig) || strings.Contains(string(raw), pwNew) || !strings.Contains(string(raw), dcDigest(pwOrig)) || !strings.Contains(string(raw), dcDigest(pwNew)) {
			t.Fatalf("plan: %s", raw)
		}
		if got := dcGet(h, "tend-e2e-debconf/pw"); got != pwNew {
			t.Fatalf("GET: %q", got)
		}
		backup := dcBackup("tend-e2e-debconf/pw")
		if got := h.sh("stat -c '%a %U' " + backup + "; cat " + backup); got != "600 root\n"+pwOrig {
			t.Fatalf("backup: %q", got)
		}
		// An empty password is an answer.
		p = h.apply(h.graph(pw("")))
		if got := summary(p); got != "debconf.pw:update" || p.Changes[0].Diff[0].New != dcDigest("") {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		if got := dcGet(h, "tend-e2e-debconf/pw"); got != "" {
			t.Fatalf("GET: %q", got)
		}
		if st := dcState(h); strings.Contains(st, pwOrig) {
			t.Fatal("state holds the original password")
		}

		h.apply(h.graph(""))
		if got := dcGet(h, "tend-e2e-debconf/pw"); got != pwOrig {
			t.Fatalf("restored %q", got)
		}
		if got := dcLine(h, "tend-e2e-debconf", "tend-e2e-debconf/pw"); got != "* tend-e2e-debconf/pw: (password omitted)" {
			t.Fatalf("debconf-show: %q", got)
		}
		if h.exists(backup) {
			t.Fatal("the backup is left")
		}
		if st := dcState(h); strings.Contains(st, pwOrig) {
			t.Fatal("state holds the original password")
		}
	})
}

// TestDebconfFailedAdoptionLeavesNothing: debconf exits 0 when it cannot
// save a database, as on a full disk; tend fails the write, and the
// adoption leaves no backup and the answer as it was.
func TestDebconfFailedAdoptionLeavesNothing(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const pwOrig = "tend-orig-pw-c4d1"
		h.fixture(`printf 'tend-e2e-debconf tend-e2e-debconf/failed password `+pwOrig+`\n' | debconf-set-selections`,
			`printf 'RESET tend-e2e-debconf/failed\nUNREGISTER tend-e2e-debconf/failed\n' | DEBIAN_FRONTEND=noninteractive debconf-communicate tend-e2e-debconf >/dev/null || true`)
		// debconf writes passwords.dat-new, then renames it over
		// passwords.dat: a directory there makes the save fail.
		h.fixture("mkdir /var/cache/debconf/passwords.dat-new", "rmdir /var/cache/debconf/passwords.dat-new 2>/dev/null; true")
		g := h.graph(`
debconf "failed" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/failed"
  type     = "password"
  value    = "tend-new-pw-e5f6"
}`)
		p := h.plan(g)
		if got := summary(p); got != "debconf.failed:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), `debconf-set-selections: debconf: DbDriver "passwords" warning: could not write /var/cache/debconf/passwords.dat-new`) {
			t.Fatalf("err = %v", err)
		}
		if got := dcGet(h, "tend-e2e-debconf/failed"); got != pwOrig {
			t.Fatalf("GET: %q", got)
		}
		if h.exists(dcBackup("tend-e2e-debconf/failed")) {
			t.Fatal("the failed adoption left its backup")
		}

		// Once debconf can save, the next apply adopts it as it was.
		h.sh("rmdir /var/cache/debconf/passwords.dat-new")
		if got := summary(h.apply(g)); got != "debconf.failed:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if got := dcGet(h, "tend-e2e-debconf/failed"); got != pwOrig {
			t.Fatalf("restored %q", got)
		}
	})
}

// TestDebconfDriftHidesPassword: once the config makes an answer a
// password, the plan shows only digests, also in the drift since the last
// apply, which is read under that apply's spec, a string.
func TestDebconfDriftHidesPassword(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const secret = "tend-drift-secret-3c9d"
		cfg := func(typ, v string) string {
			return `
debconf "drift" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/drift"
  type     = "` + typ + `"
  value    = "` + v + `"
}`
		}
		h.apply(h.graph(cfg("string", "init")))
		// A person puts the password in by hand; the config then says it is
		// a password.
		h.sh(`printf 'tend-e2e-debconf tend-e2e-debconf/drift string ` + secret + `\n' | debconf-set-selections`)
		g := h.graph(cfg("password", secret))
		p := h.plan(g)
		raw, _ := json.Marshal(p)
		if strings.Contains(string(raw), secret) {
			t.Fatalf("the plan shows the password: %s", raw)
		}
		if got := summary(p); got != "debconf.drift:update" || len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 {
			t.Fatalf("got %s, drift %+v", got, p.Drift)
		}
		if d := p.Drift[0].Diff[0]; d.Attr != "value" || d.Old != dcDigest("init") || d.New != dcDigest(secret) {
			t.Fatalf("drift %+v", d)
		}
		h.apply(g)
		if got := dcGet(h, "tend-e2e-debconf/drift"); got != secret {
			t.Fatalf("GET %q", got)
		}
		h.apply(h.graph(""))
		if got := dcShow(h, "tend-e2e-debconf"); got != "" {
			t.Fatalf("debconf-show after removal: %q", got)
		}
	})
}

// TestDebconfFailedRemovalIsFinished: a removal debconf cannot save, as on
// a full disk, fails and keeps its record; the next apply finishes it,
// also when config.dat was saved and templates.dat was not, which left the
// question's dummy template, and the answer can be created again then.
func TestDebconfFailedRemovalIsFinished(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		for _, tc := range []struct{ db, typ string }{{"config", "string"}, {"templates", "string"}, {"passwords", "password"}} {
			q := "tend-e2e-debconf/unsaved-" + tc.db
			cfg := h.graph(`
debconf "rm" {
  package  = "tend-e2e-debconf"
  question = "` + q + `"
  type     = "` + tc.typ + `"
  value    = "tend-answer-9b1e"
}`)
			h.apply(cfg)
			unsavable := "/var/cache/debconf/" + tc.db + ".dat-new"
			h.fixture("mkdir "+unsavable, "rmdir "+unsavable+" 2>/dev/null; "+dcForget(q))
			g := h.graph("")
			p := h.plan(g)
			if got := summary(p); got != "debconf.rm:delete" {
				t.Fatalf("%s: got %s", tc.db, got)
			}
			if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), "could not write "+unsavable) {
				t.Fatalf("%s: err = %v", tc.db, err)
			}
			// The record stays, so the next apply removes the answer again.
			if got := summary(h.plan(g)); got != "debconf.rm:delete" {
				t.Fatalf("%s: the next plan is %q", tc.db, got)
			}
			h.sh("rmdir " + unsavable)
			if tc.db == "templates" {
				// The question is gone, its dummy template is left: the
				// answer can be given again.
				if got := dcRecords(h, q); got != "0 0 1" {
					t.Fatalf("records %q", got)
				}
				if got := summary(h.apply(cfg)); got != "debconf.rm:create" {
					t.Fatalf("got %s", got)
				}
				if got := dcGet(h, q); got != "tend-answer-9b1e" {
					t.Fatalf("GET %q", got)
				}
			}
			h.apply(g)
			if got := dcRecords(h, q); got != "0 0 0" {
				t.Fatalf("%s: records after removal %q", tc.db, got)
			}
		}
	})
}

// TestDebconfFailedCreateLeavesNothing: a create debconf cannot finish
// saving, as on a full disk, leaves nothing: no question without its
// template (templates.dat not saved after config.dat or passwords.dat),
// no dummy template without its question (passwords.dat not saved), no
// adopted answer changed; the next apply creates or adopts it.
func TestDebconfFailedCreateLeavesNothing(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		for _, tc := range []struct{ db, typ string }{{"templates", "string"}, {"templates", "password"}, {"passwords", "password"}} {
			q := "tend-e2e-debconf/failed-" + tc.db + "-" + tc.typ
			unsavable := "/var/cache/debconf/" + tc.db + ".dat-new"
			h.fixture("mkdir "+unsavable, "rmdir "+unsavable+" 2>/dev/null; "+dcForget(q))
			g := h.graph(`
debconf "fc" {
  package  = "tend-e2e-debconf"
  question = "` + q + `"
  type     = "` + tc.typ + `"
  value    = "tend-answer-1234"
}`)
			p := h.plan(g)
			if got := summary(p); got != "debconf.fc:create" {
				t.Fatalf("%s: got %s", q, got)
			}
			if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), "could not write "+unsavable) {
				t.Fatalf("%s: err = %v", q, err)
			}
			h.sh("rmdir " + unsavable)
			if got := dcRecords(h, q); got != "0 0 0" {
				t.Fatalf("%s: the failed create left records %q", q, got)
			}
			if got := summary(h.apply(g)); got != "debconf.fc:create" {
				t.Fatalf("%s: got %s", q, got)
			}
			if got := dcGet(h, q); got != "tend-answer-1234" {
				t.Fatalf("%s: GET %q", q, got)
			}
			h.apply(h.graph(""))
			if got := dcRecords(h, q); got != "0 0 0" {
				t.Fatalf("%s: records after removal %q", q, got)
			}
		}

		// An adoption: config.dat gets the answer, templates.dat is not
		// saved. The original answer is written back, unseen as it was.
		const q = "tend-e2e-debconf/failed-adopt"
		h.fixture(`printf 'tend-e2e-other `+q+` string orig\n' | debconf-set-selections -u`,
			`printf 'UNREGISTER `+q+`\n' | DEBIAN_FRONTEND=noninteractive debconf-communicate tend-e2e-other >/dev/null 2>&1 || true; `+dcForget(q))
		h.fixture("mkdir /var/cache/debconf/templates.dat-new", "rmdir /var/cache/debconf/templates.dat-new 2>/dev/null; true")
		g := h.graph(`
debconf "fa" {
  package  = "tend-e2e-debconf"
  question = "` + q + `"
  type     = "string"
  value    = "new"
}`)
		p := h.plan(g)
		if got := summary(p); got != "debconf.fa:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), "could not write /var/cache/debconf/templates.dat-new") {
			t.Fatalf("err = %v", err)
		}
		h.sh("rmdir /var/cache/debconf/templates.dat-new")
		if got := dcLine(h, "tend-e2e-other", q); got != "  "+q+": orig" {
			t.Fatalf("debconf-show after the failed adoption: %q", got)
		}
		p = h.apply(g)
		if d := p.Changes[0].Diff; summary(p) != "debconf.fa:create(adopt)" || len(d) != 1 || d[0].Old != "orig" {
			t.Fatalf("got %s %+v", summary(p), d)
		}
		h.apply(h.graph(""))
		if got := dcLine(h, "tend-e2e-other", q); got != "  "+q+": orig" {
			t.Fatalf("restored %q", got)
		}
	})
}

// TestDebconfKeepsTheDefault: a package's question that held no answer of
// its own, only its template's default, holds none again once tend's
// answer is removed, adopted or created, as if the package had been
// installed without it: its next version's default applies.
func TestDebconfKeepsTheDefault(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.fixture(dcDeb+"\nDEBIAN_FRONTEND=noninteractive dpkg -i /tmp/tend-e2e-debconf.deb >/dev/null",
			"DEBIAN_FRONTEND=noninteractive dpkg --purge tend-e2e-debconf-pkg >/dev/null 2>&1; rm -f /tmp/tend-e2e-debconf.deb /tmp/tend-e2e-debconf-2.deb")
		const q = "tend-e2e-debconf-pkg/answer"
		before := dcEntry(h, q)
		if before == "" || strings.Contains(before, "\nValue:") {
			t.Fatalf("installed without an answer: %q", before)
		}
		cfg := `
debconf "answer" {
  package  = "tend-e2e-debconf-pkg"
  question = "` + q + `"
  type     = "string"
  value    = "tend-answer"
}`
		p := h.apply(h.graph(cfg))
		if d := p.Changes[0].Diff; summary(p) != "debconf.answer:create(adopt)" || len(d) != 1 || d[0].Old != "default-answer" {
			t.Fatalf("got %s %+v", summary(p), d)
		}
		h.apply(h.graph(""))
		if got := dcEntry(h, q); got != before {
			t.Fatalf("adopted, then removed:\n%s\nbefore tend:\n%s", got, before)
		}

		// Created before the package registers its question.
		h.sh("DEBIAN_FRONTEND=noninteractive dpkg --purge tend-e2e-debconf-pkg >/dev/null")
		if got := summary(h.apply(h.graph(cfg))); got != "debconf.answer:create" {
			t.Fatalf("got %s", got)
		}
		h.sh("DEBIAN_FRONTEND=noninteractive dpkg -i /tmp/tend-e2e-debconf.deb >/dev/null")
		if got := h.sh("cat /var/lib/tend-e2e-debconf-pkg.answer"); got != "tend-answer" {
			t.Fatalf("the package read %q", got)
		}
		h.apply(h.graph(""))
		if got := dcEntry(h, q); got != before {
			t.Fatalf("created, then removed:\n%s\nwithout tend:\n%s", got, before)
		}

		// The package's next version changes the default.
		h.sh(strings.NewReplacer("Version: 1.0", "Version: 2.0", "Default: default-answer", "Default: new-default", "/tmp/tend-e2e-debconf.deb", "/tmp/tend-e2e-debconf-2.deb").Replace(dcDeb) +
			"\nDEBIAN_FRONTEND=noninteractive dpkg -i /tmp/tend-e2e-debconf-2.deb >/dev/null")
		if got := dcGet(h, q); got != "new-default" {
			t.Fatalf("after an upgrade to a new default, GET %q", got)
		}
	})
}

// dcDeb builds /tmp/tend-e2e-debconf.deb, a package with a string and a
// password question, whose postinst writes the answer and the password's
// SHA-256 to files, then clears the password as mysql-server does, and
// whose purge runs db_purge.
const dcDeb = `set -e
d=$(mktemp -d)
mkdir -p $d/DEBIAN
cat > $d/DEBIAN/control <<'EOF'
Package: tend-e2e-debconf-pkg
Version: 1.0
Architecture: all
Maintainer: tend e2e <root@localhost>
Depends: debconf
Description: tend e2e fixture for debconf answers
EOF
cat > $d/DEBIAN/templates <<'EOF'
Template: tend-e2e-debconf-pkg/answer
Type: string
Default: default-answer
Description: An answer the postinst writes to a file

Template: tend-e2e-debconf-pkg/secret
Type: password
Description: A secret the postinst uses, then clears
EOF
cat > $d/DEBIAN/postinst <<'EOF'
#!/bin/sh
set -e
. /usr/share/debconf/confmodule
db_get tend-e2e-debconf-pkg/answer
printf '%s' "$RET" > /var/lib/tend-e2e-debconf-pkg.answer
db_get tend-e2e-debconf-pkg/secret
printf '%s' "$RET" | sha256sum | cut -d' ' -f1 > /var/lib/tend-e2e-debconf-pkg.secret
db_set tend-e2e-debconf-pkg/secret ""
EOF
cat > $d/DEBIAN/postrm <<'EOF'
#!/bin/sh
set -e
rm -f /var/lib/tend-e2e-debconf-pkg.answer /var/lib/tend-e2e-debconf-pkg.secret
if [ "$1" = purge ] && [ -e /usr/share/debconf/confmodule ]; then
  . /usr/share/debconf/confmodule
  db_purge
fi
EOF
chmod 755 $d/DEBIAN/postinst $d/DEBIAN/postrm
dpkg-deb --root-owner-group -b $d /tmp/tend-e2e-debconf.deb >/dev/null
rm -rf $d`

// TestDebconfPreseedsAPackage: answers listed in an apt_package's
// depends_on are in place when the package installs; a password the
// package clears stays cleared with ignore_changes; a package's template
// fixes the type; removal resets the questions the package registered.
func TestDebconfPreseedsAPackage(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.fixture(dcDeb, "DEBIAN_FRONTEND=noninteractive dpkg --purge tend-e2e-debconf-pkg >/dev/null 2>&1; rm -f /tmp/tend-e2e-debconf.deb")
		const secret = "s3cret-tend-e2e"
		cfg := func(answerType, answer, lifecycle string) string {
			return `
debconf "answer" {
  package  = "tend-e2e-debconf-pkg"
  question = "tend-e2e-debconf-pkg/answer"
  type     = "` + answerType + `"
  value    = "` + answer + `"
}
debconf "secret" {
  package  = "tend-e2e-debconf-pkg"
  question = "tend-e2e-debconf-pkg/secret"
  type     = "password"
  value    = "` + secret + `"
` + lifecycle + `
}
apt_package "pkg" {
  name       = "tend-e2e-debconf-pkg"
  deb        = "/tmp/tend-e2e-debconf.deb"
  depends_on = [debconf.answer, debconf.secret]
}`
		}
		ignore := `  lifecycle {
    ignore_changes = ["value"]
  }`
		readByPackage := func() {
			t.Helper()
			if got := h.sh("cat /var/lib/tend-e2e-debconf-pkg.answer; echo; cat /var/lib/tend-e2e-debconf-pkg.secret"); got != "preseeded\n"+dcDigest(secret)[len("sha256:"):]+"\n" {
				t.Fatalf("the package read %q", got)
			}
			if got := dcGet(h, "tend-e2e-debconf-pkg/secret"); got != "" {
				t.Fatal("the package did not clear its secret")
			}
		}
		// The second plan is empty, though the package cleared the secret.
		p := h.apply(h.graph(cfg("string", "preseeded", ignore)))
		if got := summary(p); got != "debconf.answer:create debconf.secret:create apt_package.pkg:create" {
			t.Fatalf("got %s", got)
		}
		if raw, _ := json.Marshal(p); strings.Contains(string(raw), "s3cret") {
			t.Fatalf("plan: %s", raw)
		}
		readByPackage()

		// Without ignore_changes, the cleared secret is drift.
		p = h.plan(h.graph(cfg("string", "preseeded", "")))
		if got := summary(p); got != "debconf.secret:update" || !slices.Equal(dcDrift(p, "debconf.secret"), []string{"value"}) {
			t.Fatalf("got %s, drift %+v", got, p.Drift)
		}

		// The package's template is a string: another type fails the plan,
		// and changes nothing.
		planFails(t, h, cfg("boolean", "true", ignore), []string{`question tend-e2e-debconf-pkg/answer is a string in its package's template, not a boolean: set type = "string"`})
		if got := dcTemplateType(h, "tend-e2e-debconf-pkg/answer"); got != "string" {
			t.Fatalf("template type %q", got)
		}
		if got := dcLine(h, "tend-e2e-debconf-pkg", "tend-e2e-debconf-pkg/answer"); got != "* tend-e2e-debconf-pkg/answer: preseeded" {
			t.Fatalf("debconf-show: %q", got)
		}

		// A purge deletes the package's questions: they are gone, and the
		// next apply answers them again before it reinstalls the package.
		h.sh("DEBIAN_FRONTEND=noninteractive dpkg --purge tend-e2e-debconf-pkg >/dev/null 2>&1")
		g := h.graph(cfg("string", "preseeded", ignore))
		p = h.plan(g)
		if got := summary(p); got != "debconf.answer:create debconf.secret:create apt_package.pkg:create" {
			t.Fatalf("got %s", got)
		}
		if !slices.Equal(dcDrift(p, "debconf.answer"), []string{"(gone)"}) || !slices.Equal(dcDrift(p, "debconf.secret"), []string{"(gone)"}) {
			t.Fatalf("drift %+v", p.Drift)
		}
		h.apply(g)
		readByPackage()

		// Removal removes the package, which keeps its questions, and resets
		// them: the package's default, unseen.
		h.apply(h.graph(""))
		if installed(h, "tend-e2e-debconf-pkg") {
			t.Fatal("the package is still installed")
		}
		if got := dcShow(h, "tend-e2e-debconf-pkg"); got != "  tend-e2e-debconf-pkg/answer: default-answer\n  tend-e2e-debconf-pkg/secret: (password omitted)\n" {
			t.Fatalf("debconf-show: %q", got)
		}
	})
}

// TestDebconfWaitsForLock: a write waits while another debconf process,
// such as unattended-upgrades, holds the database's lock; the plan, which
// only reads, does not. The lock is held until the apply logs its wait, so
// a slow host cannot let the write miss it.
func TestDebconfWaitsForLock(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const held = "/tmp/tend-e2e-debconf-locked"
		h.fixture(`rm -f `+held+`; nohup perl -MFcntl=:flock -e '
open(my $f, "+<", "/var/cache/debconf/config.dat") or die; flock($f, LOCK_EX) or die;
open(my $m, ">", "`+held+`"); close($m);
for (1..600) { last unless -e "`+held+`"; select(undef, undef, undef, 0.2) }' >/tmp/tend-e2e-debconf-hold.log 2>&1 &
for i in $(seq 50); do test -e `+held+` && exit; sleep 0.1; done; cat /tmp/tend-e2e-debconf-hold.log; exit 1`,
			"pkill -f 'perl -[M]Fcntl=:flock'; rm -f "+held+" /tmp/tend-e2e-debconf-hold.log")
		g := h.graph(`
debconf "locked" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/locked"
  type     = "string"
  value    = "waited"
}`)
		p := h.plan(g)
		if got := summary(p); got != "debconf.locked:create" {
			t.Fatalf("got %s", got)
		}
		var waits []string
		if _, err := h.target.Apply(context.Background(), g, p, func(e engine.Event) {
			if e.Kind == "log" && strings.HasPrefix(e.Message, "waiting: ") {
				waits = append(waits, e.Message)
				h.sh("rm -f " + held)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if len(waits) != 1 || !strings.HasPrefix(waits[0], `waiting: debconf: DbDriver "config": /var/cache/debconf/config.dat is locked by another process`) {
			t.Fatalf("waits: %q", waits)
		}
		if again := h.plan(g); !again.Empty() || again.HasDrift() {
			t.Fatalf("not converged after apply: %+v", again)
		}
		if got := dcLine(h, "tend-e2e-debconf", "tend-e2e-debconf/locked"); got != "* tend-e2e-debconf/locked: waited" {
			t.Fatalf("debconf-show: %q", got)
		}
		h.apply(h.graph(""))
		if got := dcShow(h, "tend-e2e-debconf"); got != "" {
			t.Fatalf("debconf-show after removal: %q", got)
		}
	})
}

func TestDebconfNeedsDebian(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		planFails(t, h, `
debconf "priority" {
  package  = "debconf"
  question = "debconf/priority"
  type     = "select"
  value    = "critical"
}`, []string{"debconf works only on the debian family, and this host is ", `guard it with when = host.os.family == "debian"`})
	})
}
