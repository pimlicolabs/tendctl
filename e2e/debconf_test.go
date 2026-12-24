package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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

// dcRecords counts question q's records in config.dat, passwords.dat and
// templates.dat, such as "1 0 1".
func dcRecords(h *host, q string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh(`for f in config passwords templates; do printf '%s ' $(grep -c '^Name: ` + q + `$' /var/cache/debconf/$f.dat); done`))
}

// dcForget drops questions a test left, of the owners the tests use:
// removing a debconf resource leaves its answer. A question without owners
// goes, with its dummy template.
func dcForget(qs ...string) string {
	return "for o in tend-e2e-debconf tend-e2e-other tend-e2e-debconf-pkg; do for q in " + strings.Join(qs, " ") + `; do
printf "UNREGISTER $q\n" | DEBIAN_FRONTEND=noninteractive debconf-communicate $o >/dev/null 2>&1 || true; done; done`
}

// dcDigest is a password as plans show it.
func dcDigest(v string) string {
	sum := sha256.Sum256([]byte(v))
	return "sha256:" + hex.EncodeToString(sum[:])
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

// TestDebconfLifecycle: answers to questions no package registered, their
// drift, an update, and their removal, which leaves them.
func TestDebconfLifecycle(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.fixture("true", dcForget("tend-e2e-debconf/string", "tend-e2e-debconf/odd", "tend-e2e-debconf/boolean", "tend-e2e-debconf/multi"))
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
		p := h.apply(h.graph(cfg("  two  spaces  ")))
		if got := summary(p); got != "debconf.string:create debconf.odd:create debconf.boolean:create debconf.multi:create" {
			t.Fatalf("got %s", got)
		}
		want := "* tend-e2e-debconf/boolean: true\n* tend-e2e-debconf/multi: b, a\n* tend-e2e-debconf/odd: tab\there, ünïcode \\\n* tend-e2e-debconf/string:   two  spaces  \n"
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
		g := h.graph(cfg("  two  spaces  "))
		p = h.plan(g)
		if got := summary(p); got != "debconf.string:update debconf.boolean:update" {
			t.Fatalf("got %s", got)
		}
		if len(p.Drift) != 2 || !slices.Equal(dcDrift(p, "debconf.string"), []string{"value"}) || !slices.Equal(dcDrift(p, "debconf.boolean"), []string{"value"}) {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(g)
		want = "* tend-e2e-debconf/boolean: true\n* tend-e2e-debconf/multi: a, b\n* tend-e2e-debconf/odd: tab\there, ünïcode \\\n* tend-e2e-debconf/string:   two  spaces  \n"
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

		// Removal needs no decision, and leaves the answers.
		before := dcShow(h, "tend-e2e-debconf")
		h.apply(h.graph(""))
		if got := dcShow(h, "tend-e2e-debconf"); got != before {
			t.Fatalf("debconf-show after removal:\n%q\nwant\n%q", got, before)
		}
	})
}

// TestDebconfRetypeKeepsIgnoredValue: the type of a question no package
// registered, changed by hand, is drift the apply fixes; with value in
// ignore_changes, the fix keeps the answer changed by hand.
func TestDebconfRetypeKeepsIgnoredValue(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.fixture("true", dcForget("tend-e2e-debconf/kept"))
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
	})
}

// TestDebconfKeepsIgnoredType: a new answer keeps the type set by hand when
// type is in ignore_changes, a password's too, but never puts a password in
// the database every user can read.
func TestDebconfKeepsIgnoredType(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.fixture("true", dcForget("tend-e2e-debconf/typed-select", "tend-e2e-debconf/typed-password", "tend-e2e-debconf/typed-secret"))
		cfg := func(q, typ, value string) *graph.Graph {
			return h.graph(`
debconf "typed" {
  package  = "tend-e2e-debconf"
  question = "` + q + `"
  type     = "` + typ + `"
  value    = "` + value + `"
  lifecycle {
    ignore_changes = ["type"]
  }
}`)
		}
		retype := func(q, typ, value string) {
			t.Helper()
			h.sh("echo 'tend-e2e-debconf " + q + " " + typ + " " + value + "' | debconf-set-selections")
		}
		for _, typ := range []string{"select", "password"} {
			q := "tend-e2e-debconf/typed-" + typ
			h.apply(cfg(q, "string", "first"))
			retype(q, typ, "first")
			if p := h.plan(cfg(q, "string", "first")); !p.Empty() {
				t.Fatalf("%s: got %s", typ, summary(p))
			}
			p := h.apply(cfg(q, "string", "second"))
			if d := p.Changes[0].Diff; summary(p) != "debconf.typed:update" || len(d) != 1 || d[0].Attr != "value" {
				t.Fatalf("%s: got %s, diff %+v", typ, summary(p), d)
			}
			if got := dcTemplateType(h, q); got != typ {
				t.Fatalf("template type %q, want %q", got, typ)
			}
			if got := dcGet(h, q); got != "second" {
				t.Fatalf("%s: GET %q", typ, got)
			}
			h.apply(h.graph(""))
		}

		const q = "tend-e2e-debconf/typed-secret"
		h.apply(cfg(q, "password", "Se-cret1"))
		retype(q, "string", "Se-cret1")
		g := cfg(q, "password", "Se-cret2")
		if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err == nil || !strings.Contains(err.Error(), "take type out of ignore_changes") || strings.Contains(err.Error(), "Se-cret2") {
			t.Fatalf("err = %v", err)
		}
		if h.root("grep -q Se-cret2 /var/cache/debconf/config.dat").Run() == nil {
			t.Fatal("the password is in config.dat")
		}
	})
}

// TestDebconfRetypedByHand: a question's dummy template retyped by hand,
// with the answer's choices in another order, converges in one apply: the
// answer is compared as the config's type compares it, a string's exactly,
// a multiselect's choices in any order.
func TestDebconfRetypedByHand(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.fixture("true", dcForget("tend-e2e-debconf/retyped-string", "tend-e2e-debconf/retyped-multiselect"))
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
	})
}

// TestDebconfBackslashN: debconf's files read a backslash followed by "n"
// as a line break, so a value holding one is refused; an answer the host
// holds with a line break, kept by ignore_changes, stays as it is when tend
// fixes the question's type.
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

		h.fixture("true", dcForget("tend-e2e-debconf/nl"))
		g := h.graph(`
debconf "nl" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/nl"
  type     = "string"
  value    = "c"
  lifecycle {
    ignore_changes = ["value"]
  }
}`)
		h.apply(g)
		stored := func() string {
			t.Helper()
			return h.sh(`grep -A2 '^Name: tend-e2e-debconf/nl$' /var/cache/debconf/config.dat | grep '^Value: '`)
		}
		// printf writes "a\nb", which debconf reads back as a, a line
		// break, b.
		h.sh(`printf 'tend-e2e-debconf tend-e2e-debconf/nl select a\\nb\n' | debconf-set-selections`)
		byHand := stored()
		if byHand != "Value: a\\nb\n" {
			t.Fatalf("by hand: %q", byHand)
		}
		h.apply(g)
		if typ, got := dcTemplateType(h, "tend-e2e-debconf/nl"), stored(); typ != "string" || got != byHand {
			t.Fatalf("a %s, %q; want a string, %q", typ, got, byHand)
		}
	})
}

// TestDebconfPasswordStaysPrivate: a password written to a question that
// was another type, answered by tend or before it, moves to the root-only
// passwords.dat with the question's owners, flags and variables, and never
// lands in a file another user can read, config.dat or its backup; a move
// that cannot save the passwords database changes nothing.
func TestDebconfPasswordStaysPrivate(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const secret = "tend-secret-a1b2c3d4"
		h.fixture("true", dcForget("tend-e2e-debconf/retype", "tend-e2e-debconf/existing", "tend-e2e-debconf/unsaved"))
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
		private("the resource removed")
		h.sh(dcForget("tend-e2e-debconf/retype"))

		// A string that was there, with two owners, unseen, and a variable:
		// all move along.
		h.fixture(`printf 'tend-e2e-debconf tend-e2e-debconf/existing string plain\ntend-e2e-other tend-e2e-debconf/existing string plain\n' | debconf-set-selections -u
printf 'SUBST tend-e2e-debconf/existing tendvar kept\n' | DEBIAN_FRONTEND=noninteractive debconf-communicate tend-e2e-debconf >/dev/null`, "")
		if got := summary(h.apply(h.graph(cfg("existing", "password", secret)))); got != "debconf.retype:create" {
			t.Fatalf("got %s", got)
		}
		private("a string answered as a password")
		if got := h.sh(`awk '$0 == "Name: tend-e2e-debconf/existing" { p = 1 } p && /^$/ { exit } p' /var/cache/debconf/passwords.dat | grep -v '^Value: '`); got != "Name: tend-e2e-debconf/existing\nTemplate: tend-e2e-debconf/existing\nOwners: tend-e2e-debconf, tend-e2e-other\nFlags: seen\nVariables:\n tendvar = kept\n" {
			t.Fatalf("passwords.dat: %q", got)
		}
		h.apply(h.graph(""))
		h.sh(dcForget("tend-e2e-debconf/existing"))

		// The passwords database cannot be saved: the move stops before
		// config.dat drops the question.
		h.fixture(`printf 'tend-e2e-debconf tend-e2e-debconf/unsaved string plain\n' | debconf-set-selections`, "")
		h.fixture("mkdir /var/cache/debconf/passwords.dat-new", "rmdir /var/cache/debconf/passwords.dat-new 2>/dev/null; true")
		g := h.graph(cfg("unsaved", "password", secret))
		p = h.plan(g)
		if got := summary(p); got != "debconf.retype:create" {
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
		private("written after a failed move")
	})
}

// TestDebconfExistingAnswer: tend sets an answer that is there without
// adopting it: removing it needs no decision and leaves tend's. A password
// shows only digests in plans, and the one the host held is not kept.
func TestDebconfExistingAnswer(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		// debconf/priority is on every host, owned by debconf.
		seen, orig, ok := strings.Cut(dcLine(h, "debconf", "debconf/priority"), " debconf/priority: ")
		if !ok {
			t.Fatal("no debconf/priority")
		}
		h.fixture("true", fmt.Sprintf(`printf 'SET debconf/priority %s\nFSET debconf/priority seen %t\n' | DEBIAN_FRONTEND=noninteractive debconf-communicate debconf >/dev/null`, orig, seen == "*"))
		value := "critical"
		if orig == value {
			value = "medium"
		}
		p := h.apply(h.graph(`
debconf "priority" {
  package  = "debconf"
  question = "debconf/priority"
  type     = "select"
  value    = "` + value + `"
}`))
		if got := summary(p); got != "debconf.priority:create" {
			t.Fatalf("got %s", got)
		}
		if d := p.Changes[0].Diff; len(d) != 1 || d[0].Attr != "value" || d[0].New != value || d[0].Old != orig {
			t.Fatalf("diff %+v", d)
		}
		h.apply(h.graph(""))
		if got := dcLine(h, "debconf", "debconf/priority"); got != "* debconf/priority: "+value {
			t.Fatalf("debconf-show after removal: %q", got)
		}

		const pwOrig, pwNew = "tend-orig-pw-7f3a", "tend-new-pw-91c2"
		h.fixture(`printf 'tend-e2e-debconf tend-e2e-debconf/pw password `+pwOrig+`\n' | debconf-set-selections`, dcForget("tend-e2e-debconf/pw"))
		pw := func(v string) string {
			return `
debconf "pw" {
  package  = "tend-e2e-debconf"
  question = "tend-e2e-debconf/pw"
  type     = "password"
  value    = "` + v + `"
}`
		}
		p = h.apply(h.graph(pw(pwNew)))
		if got := summary(p); got != "debconf.pw:create" {
			t.Fatalf("got %s", got)
		}
		raw, _ := json.Marshal(p)
		if strings.Contains(string(raw), pwOrig) || strings.Contains(string(raw), pwNew) || !strings.Contains(string(raw), dcDigest(pwOrig)) || !strings.Contains(string(raw), dcDigest(pwNew)) {
			t.Fatalf("plan: %s", raw)
		}
		if got := dcGet(h, "tend-e2e-debconf/pw"); got != pwNew {
			t.Fatalf("GET: %q", got)
		}
		if st := dcState(h); strings.Contains(st, pwOrig) {
			t.Fatal("state holds the password that was there")
		}
		// An empty password is an answer.
		p = h.apply(h.graph(pw("")))
		if got := summary(p); got != "debconf.pw:update" || p.Changes[0].Diff[0].New != dcDigest("") {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		h.apply(h.graph(""))
		if got := dcGet(h, "tend-e2e-debconf/pw"); got != "" {
			t.Fatalf("GET after removal: %q", got)
		}
	})
}

// TestDebconfFailedWrite: debconf exits 0 when it cannot save a database,
// as on a full disk; tend fails the write, and the next apply makes it.
func TestDebconfFailedWrite(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const pwOrig = "tend-orig-pw-c4d1"
		h.fixture(`printf 'tend-e2e-debconf tend-e2e-debconf/failed password `+pwOrig+`\n' | debconf-set-selections`,
			dcForget("tend-e2e-debconf/failed"))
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
		if got := summary(p); got != "debconf.failed:create" {
			t.Fatalf("got %s", got)
		}
		if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), `debconf-set-selections: debconf: DbDriver "passwords" warning: could not write /var/cache/debconf/passwords.dat-new`) {
			t.Fatalf("err = %v", err)
		}
		if got := dcGet(h, "tend-e2e-debconf/failed"); got != pwOrig {
			t.Fatalf("GET: %q", got)
		}

		h.sh("rmdir /var/cache/debconf/passwords.dat-new")
		if got := summary(h.apply(g)); got != "debconf.failed:create" {
			t.Fatalf("got %s", got)
		}
		if got := dcGet(h, "tend-e2e-debconf/failed"); got != "tend-new-pw-e5f6" {
			t.Fatalf("GET: %q", got)
		}
	})
}

// TestDebconfDriftHidesPassword: once the config makes an answer a
// password, the plan shows only digests, also in the drift since the last
// apply, which is read under that apply's spec, a string.
func TestDebconfDriftHidesPassword(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		const secret = "tend-drift-secret-3c9d"
		h.fixture("true", dcForget("tend-e2e-debconf/drift"))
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
	})
}

// TestDebconfFailedCreateIsFinished: a create debconf cannot finish saving,
// as on a full disk, leaves a question without its template (templates.dat
// not saved after config.dat or passwords.dat) or a dummy template without
// its question (passwords.dat not saved); the next apply creates it still.
func TestDebconfFailedCreateIsFinished(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		for _, tc := range []struct{ db, typ, left string }{
			{"templates", "string", "1 0 0"}, {"templates", "password", "0 1 0"}, {"passwords", "password", "0 0 1"},
		} {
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
			if got := dcRecords(h, q); got != tc.left {
				t.Fatalf("%s: the failed create left records %q, want %q", q, got, tc.left)
			}
			if got := summary(h.apply(g)); got != "debconf.fc:create" {
				t.Fatalf("%s: got %s", q, got)
			}
			if got := dcGet(h, q); got != "tend-answer-1234" {
				t.Fatalf("%s: GET %q", q, got)
			}
			h.apply(h.graph(""))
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
// fixes the type; removal leaves the answers.
func TestDebconfPreseedsAPackage(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.fixture(dcDeb, "DEBIAN_FRONTEND=noninteractive dpkg --purge tend-e2e-debconf-pkg >/dev/null 2>&1; rm -f /tmp/tend-e2e-debconf.deb; "+dcForget("tend-e2e-debconf-pkg/answer", "tend-e2e-debconf-pkg/secret"))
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

		// Removal removes the package, which keeps its questions, and leaves
		// their answers.
		h.apply(h.graph(""))
		if installed(h, "tend-e2e-debconf-pkg") {
			t.Fatal("the package is still installed")
		}
		if got := dcShow(h, "tend-e2e-debconf-pkg"); got != "* tend-e2e-debconf-pkg/answer: preseeded\n* tend-e2e-debconf-pkg/secret: (password omitted)\n" {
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
			"pkill -f 'perl -[M]Fcntl=:flock'; rm -f "+held+" /tmp/tend-e2e-debconf-hold.log; "+dcForget("tend-e2e-debconf/locked"))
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
	})
}

// TestDebconfTypeOfAPackageInTheSameApply: an answer that comes after the
// package that asks for it, in the apply that installs it, is not written
// when its type is not the template's, which it would change.
func TestDebconfTypeOfAPackageInTheSameApply(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.fixture(dcDeb, "DEBIAN_FRONTEND=noninteractive dpkg --purge tend-e2e-debconf-pkg >/dev/null 2>&1; rm -f /tmp/tend-e2e-debconf.deb; "+dcForget("tend-e2e-debconf-pkg/answer", "tend-e2e-debconf-pkg/secret"))
		g := h.graph(`
apt_package "pkg" {
  name = "tend-e2e-debconf-pkg"
  deb  = "/tmp/tend-e2e-debconf.deb"
}
debconf "answer" {
  package    = "tend-e2e-debconf-pkg"
  question   = "tend-e2e-debconf-pkg/answer"
  type       = "boolean"
  value      = true
  depends_on = [apt_package.pkg]
}`)
		_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
		if err == nil || !strings.Contains(err.Error(), "question tend-e2e-debconf-pkg/answer is a string in its package's template, not a boolean") {
			t.Fatalf("err = %v", err)
		}
		if got := dcTemplateType(h, "tend-e2e-debconf-pkg/answer"); got != "string" {
			t.Fatalf("template type %q", got)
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
