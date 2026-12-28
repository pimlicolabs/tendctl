package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

const (
	heHosts = "/etc/hosts"
	// heCloudConfig is cloud-init's merged config of this boot.
	heCloudConfig = "/run/cloud-init/combined-cloud-config.json"
	// heUndo deletes the lines naming a .tend.test host from /etc/hosts.
	heUndo = `sed '/\.tend\.test/d' /etc/hosts > /tmp/tend-e2e-hosts && cat /tmp/tend-e2e-hosts > /etc/hosts && rm -f /tmp/tend-e2e-hosts`
)

// heEntry is a hosts_entry block.
func heEntry(name, address string, names ...string) string {
	return fmt.Sprintf(`
hosts_entry %q {
  address = %q
  names   = %s
}`, name, address, khList(names...))
}

// heAppend appends lines to /etc/hosts as a fixture; on a shared host the
// lines naming a .tend.test host are deleted afterwards.
func heAppend(h *host, lines string) {
	h.t.Helper()
	h.fixture("printf '%s' "+quote(lines)+" >> "+heHosts, heUndo)
}

// heEdit edits a file by hand with a sed script, in place: Docker
// bind-mounts /etc/hosts, and sed -i's rename onto it fails.
func heEdit(h *host, file, script string) {
	h.t.Helper()
	h.sh("sed -e " + quote(script) + " " + file + " > /tmp/tend-e2e-edit && cat /tmp/tend-e2e-edit > " + file + " && rm -f /tmp/tend-e2e-edit")
}

// heSum is the SHA-256 of a file on the host.
func heSum(h *host, file string) string {
	h.t.Helper()
	return strings.Fields(h.sh("sha256sum " + file))[0]
}

// heTail is the last n lines of a file, each without its line break.
func heTail(h *host, file string, n int) []string {
	h.t.Helper()
	return strings.Split(strings.TrimSuffix(h.sh(fmt.Sprintf("tail -n %d %s", n, file)), "\n"), "\n")
}

// heLines is the lines of a file naming a .tend.test host, sorted.
func heLines(h *host, file string) []string {
	h.t.Helper()
	out := strings.TrimSuffix(h.sh("grep -F .tend.test "+file+" || true"), "\n")
	if out == "" {
		return nil
	}
	lines := strings.Split(out, "\n")
	slices.Sort(lines)
	return lines
}

// heGetent is the fields of getent's answer for a database and a key, ""
// when it finds nothing.
func heGetent(h *host, db, key string) string {
	h.t.Helper()
	return strings.Join(strings.Fields(h.sh("getent "+db+" "+key+" || true")), " ")
}

// heAddresses are the addresses getent ahostsv4 answers for a name, or
// another of its getaddrinfo databases, without repeats.
func heAddresses(h *host, db, name string) []string {
	h.t.Helper()
	var addrs []string
	for _, l := range strings.Split(h.sh("getent "+db+" "+name+" || true"), "\n") {
		if f := strings.Fields(l); len(f) > 0 && !slices.Contains(addrs, f[0]) {
			addrs = append(addrs, f[0])
		}
	}
	return addrs
}

// heDiffAttrs are the attributes a diff names.
func heDiffAttrs(d []engine.FieldDiff) []string {
	var out []string
	for _, f := range d {
		out = append(out, f.Attr)
	}
	return out
}

// heManagedTemplate returns the family's cloud-init template for
// /etc/hosts on a droplet, and fails unless cloud-init renders /etc/hosts
// from it at every boot, as DigitalOcean's vendor data sets.
func heManagedTemplate(h *host) string {
	h.t.Helper()
	where, _ := h.root("grep -rsI --exclude-dir=templates manage_etc_hosts /etc/cloud /var/lib/cloud/instance").Output()
	h.t.Logf("manage_etc_hosts is set in:\n%s", where)
	raw, err := h.root("cat " + heCloudConfig).Output()
	if err != nil {
		h.t.Fatalf("read %s: %v", heCloudConfig, err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		h.t.Fatalf("%s: %v", heCloudConfig, err)
	}
	v := strings.ToLower(strings.TrimSpace(fmt.Sprint(cfg["manage_etc_hosts"])))
	if !slices.Contains([]string{"true", "1", "on", "yes", "template"}, v) {
		h.t.Fatalf("cloud-init does not render /etc/hosts here: manage_etc_hosts is %v", cfg["manage_etc_hosts"])
	}
	return heTemplate(h)
}

// heTemplate is the family's cloud-init template for /etc/hosts.
func heTemplate(h *host) string {
	if h.family == "rhel" {
		return "/etc/cloud/templates/hosts.redhat.tmpl"
	}
	return "/etc/cloud/templates/hosts.debian.tmpl"
}

// heInstallTemplate writes the family's template from testdata, as
// installing cloud-init does, and returns its path. Containers only: a
// droplet's template is real.
func heInstallTemplate(h *host) string {
	h.t.Helper()
	tmpl := heTemplate(h)
	content, err := os.ReadFile("testdata/" + path.Base(tmpl))
	if err != nil {
		h.t.Fatal(err)
	}
	h.fixture("mkdir -p /etc/cloud/templates && printf '%s' "+quote(string(content))+" > "+tmpl, "")
	return tmpl
}

func TestHostsEntry(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		before := heSum(h, heHosts)
		lines := strings.Count(h.sh("cat "+heHosts), "\n")
		cfg := func(address string, names ...string) *graph.Graph {
			return h.graph(heEntry("db", address, names...))
		}
		last := func(want string) {
			t.Helper()
			if got := heTail(h, heHosts, 1)[0]; got != want {
				t.Fatalf("last line %q, want %q", got, want)
			}
		}

		// The plan prints the line that a new entry adds.
		out, err := h.tend(h.config(heEntry("db", "10.0.0.10", "db.tend.test", "tend-db")), "plan")
		if err != nil || !strings.Contains(out, "\n        +10.0.0.10 db.tend.test tend-db\n") {
			t.Fatalf("tend plan: %v\n%s", err, out)
		}
		if got := summary(h.apply(cfg("10.0.0.10", "db.tend.test", "tend-db"))); got != "hosts_entry.db:create" {
			t.Fatalf("got %s", got)
		}
		last("10.0.0.10 db.tend.test tend-db")
		if got := heGetent(h, "hosts", "tend-db"); got != "10.0.0.10 db.tend.test tend-db" {
			t.Fatalf("getent hosts tend-db: %q", got)
		}

		// A new address: the line is updated in place.
		p := h.apply(cfg("10.0.0.20", "db.tend.test", "tend-db"))
		if got := summary(p); got != "hosts_entry.db:update" || p.Changes[0].Diff[0].Attr != "lines" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		last("10.0.0.20 db.tend.test tend-db")
		if n := strings.Count(h.sh("cat "+heHosts), "\n"); n != lines+1 {
			t.Fatalf("%d lines, want %d", n, lines+1)
		}

		// Written otherwise by hand, with the same meaning: no drift.
		heEdit(h, heHosts, `s/^10\.0\.0\.20 db\.tend\.test tend-db$/10.0.0.20\tdb.tend.test   tend-db # by hand/`)
		if p := h.plan(cfg("10.0.0.20", "db.tend.test", "tend-db")); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}

		// The address changed by hand is drift, and the apply puts it back.
		heEdit(h, heHosts, `s/^10\.0\.0\.20\t/10.0.0.99\t/`)
		p = h.plan(cfg("10.0.0.20", "db.tend.test", "tend-db"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "lines" || summary(p) != "hosts_entry.db:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg("10.0.0.20", "db.tend.test", "tend-db"))
		last("10.0.0.20 db.tend.test tend-db")

		// A name added by hand to another line is drift, and taken off it.
		heAppend(h, "10.0.0.98 other.tend.test tend-db\n")
		p = h.plan(cfg("10.0.0.20", "db.tend.test", "tend-db"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "lines" || summary(p) != "hosts_entry.db:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg("10.0.0.20", "db.tend.test", "tend-db"))
		if got := heTail(h, heHosts, 2); !slices.Equal(got, []string{"10.0.0.20 db.tend.test tend-db", "10.0.0.98 other.tend.test"}) {
			t.Fatalf("last lines %q", got)
		}
		heEdit(h, heHosts, `/other\.tend\.test/d`)

		// The line deleted by hand: the entry is gone, and added again.
		heEdit(h, heHosts, `/tend-db/d`)
		p = h.plan(cfg("10.0.0.20", "db.tend.test", "tend-db"))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "hosts_entry.db:create" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg("10.0.0.20", "db.tend.test", "tend-db"))
		last("10.0.0.20 db.tend.test tend-db")

		// Fewer names: another entry, which replaces this one, the old one
		// removed first. The plan, made while the old line is there, adopts
		// it; the new entry finds it gone.
		g := cfg("10.0.0.20", "db.tend.test")
		p = h.plan(g)
		if got := summary(p); got != "hosts_entry.db:replace(adopt)" || p.Changes[0].OldID != "db.tend.test,tend-db (IPv4)" {
			t.Fatalf("got %s %+v", got, p.Changes)
		}
		var events []string
		if _, err := h.target.Apply(context.Background(), g, p, func(e engine.Event) {
			if e.Kind == "start" {
				events = append(events, e.Address+":"+string(e.Action))
			}
		}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(events, " "); got != "hosts_entry.db:delete hosts_entry.db:replace" {
			t.Fatalf("events: %s", got)
		}
		if again := h.plan(g); !again.Empty() || again.HasDrift() {
			t.Fatalf("not converged: %+v", again)
		}
		last("10.0.0.20 db.tend.test")
		if got := heGetent(h, "hosts", "tend-db"); got != "" {
			t.Fatalf("getent hosts tend-db: %q", got)
		}

		// Removing it deletes the line: the file is as it was.
		if got := summary(h.apply(h.graph(""))); got != "hosts_entry.db:delete" {
			t.Fatalf("got %s", got)
		}
		if got := heSum(h, heHosts); got != before {
			t.Fatalf("not as before:\n%s", h.sh("cat "+heHosts))
		}
	})
}

func TestHostsEntryAdopted(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		heAppend(h, "10.0.0.10\tDB.tend.test # legacy\n10.0.0.11 db.tend.test\n10.0.0.12 x.tend.test db.tend.test\nfd00::10 db.tend.test\n")
		label := ""
		if h.selinux() {
			label = h.sh("stat -c %C " + heHosts)
		}

		g := h.graph(heEntry("db", "10.0.0.20", "db.tend.test"))
		if got := summary(h.apply(g)); got != "hosts_entry.db:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		// The first line is replaced in place, the second deleted, the third
		// loses the name; the IPv6 line is another entry's.
		adopted := []string{"10.0.0.20 db.tend.test", "10.0.0.12 x.tend.test", "fd00::10 db.tend.test"}
		if got := heTail(h, heHosts, 3); !slices.Equal(got, adopted) {
			t.Fatalf("last lines %q", got)
		}
		if got := heAddresses(h, "ahostsv4", "db.tend.test"); !slices.Equal(got, []string{"10.0.0.20"}) {
			t.Fatalf("getent ahostsv4 db.tend.test: %q", got)
		}
		if label != "" {
			if got := h.sh("stat -c %C " + heHosts); got != label || !strings.Contains(got, ":net_conf_t:") {
				t.Fatalf("label %q, was %q", got, label)
			}
		}

		// Removal needs a decision: forget leaves the line, delete deletes it
		// and no other.
		h.undecided(h.graph(""), "hosts_entry.db")
		h.apply(h.graph(removed("hosts_entry.db", "forget")))
		if got := heTail(h, heHosts, 3); !slices.Equal(got, adopted) {
			t.Fatalf("forgotten: last lines %q", got)
		}
		if got := summary(h.apply(g)); got != "hosts_entry.db:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(removed("hosts_entry.db", "delete")))); got != "hosts_entry.db:delete" {
			t.Fatalf("got %s", got)
		}
		if got := heLines(h, heHosts); !slices.Equal(got, []string{"10.0.0.12 x.tend.test", "fd00::10 db.tend.test"}) {
			t.Fatalf("deleted: lines %q", got)
		}
	})
}

// TestHostsEntryReplacedAdopted: an adopted entry that loses a name is
// another entry, whose old line is deleted first, or left with the names the
// new entry does not take.
func TestHostsEntryReplacedAdopted(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const line = "10.0.0.30 r.tend.test r-alias.tend.test"
		heAppend(h, line+"\n10.0.0.31 other.tend.test\n")
		entry := func(onRemove string, names ...string) string {
			e := heEntry("r", "10.0.0.30", names...)
			if onRemove == "" {
				return e
			}
			return strings.TrimSuffix(strings.TrimSpace(e), "}") + "  lifecycle {\n    on_remove = \"" + onRemove + "\"\n  }\n}\n"
		}
		for _, tc := range []struct {
			onRemove string
			lines    []string
			adopted  bool
		}{
			// What the forgotten line held of the new name is taken over.
			{"forget", []string{"10.0.0.30 r-alias.tend.test", "10.0.0.30 r.tend.test", "10.0.0.31 other.tend.test"}, true},
			{"delete", []string{"10.0.0.30 r.tend.test", "10.0.0.31 other.tend.test"}, false},
		} {
			if got := summary(h.apply(h.graph(entry("", "r.tend.test", "r-alias.tend.test")))); got != "hosts_entry.r:create(adopt)" {
				t.Fatalf("got %s", got)
			}
			h.undecided(h.graph(entry("", "r.tend.test")), "hosts_entry.r")
			h.apply(h.graph(entry(tc.onRemove, "r.tend.test")))
			if got := heLines(h, heHosts); !slices.Equal(got, tc.lines) {
				t.Fatalf("%s: lines %q", tc.onRemove, got)
			}
			// Without the on_remove, whose entry it is shows.
			h.apply(h.graph(entry("", "r.tend.test")))
			if tc.adopted {
				h.undecided(h.graph(""), "hosts_entry.r")
				h.apply(h.graph(removed("hosts_entry.r", "delete")))
			} else {
				h.apply(h.graph(""))
			}
			left := slices.DeleteFunc(tc.lines, func(l string) bool { return l == "10.0.0.30 r.tend.test" })
			if got := heLines(h, heHosts); !slices.Equal(got, left) {
				t.Fatalf("%s, removed: lines %q", tc.onRemove, got)
			}
			heEdit(h, heHosts, `/r-alias\.tend\.test/d`)
			heEdit(h, heHosts, `s/^10\.0\.0\.31 other\.tend\.test$/`+line+`\n&/`)
		}
	})
}

func TestHostsEntryOwnName(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		// As cloud-init writes the host's own name, without a domain.
		heAppend(h, "127.0.1.1 self.tend.test self.tend.test\n")

		g := h.graph(heEntry("self", "127.0.1.1", "fqdn.self.tend.test", "self.tend.test"))
		if got := summary(h.apply(g)); got != "hosts_entry.self:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := heTail(h, heHosts, 1); got[0] != "127.0.1.1 fqdn.self.tend.test self.tend.test" {
			t.Fatalf("last line %q", got)
		}
		if got := heGetent(h, "hosts", "self.tend.test"); got != "127.0.1.1 fqdn.self.tend.test self.tend.test" {
			t.Fatalf("getent hosts self.tend.test: %q", got)
		}

		h.apply(h.graph(removed("hosts_entry.self", "delete")))
		if got := heLines(h, heHosts); got != nil {
			t.Fatalf("lines %q", got)
		}
	})
}

func TestHostsEntrySharedAddress(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		before := heSum(h, heHosts)
		cfg := func(blocked ...string) *graph.Graph {
			return h.graph(`
hosts_entry "blocked" {
  for_each = toset(` + khList(blocked...) + `)
  address  = "0.0.0.0"
  names    = ["${each.key}.tend.test"]
}` + heEntry("dual4", "10.0.0.30", "dual.tend.test") + heEntry("dual6", "fd00::30", "dual.tend.test"))
		}

		p := h.apply(cfg("a", "b", "c"))
		if p.Count("create") != 5 || len(p.Changes) != 5 {
			t.Fatalf("got %s", summary(p))
		}
		if got := heLines(h, heHosts); !slices.Equal(got, []string{"0.0.0.0 a.tend.test", "0.0.0.0 b.tend.test", "0.0.0.0 c.tend.test", "10.0.0.30 dual.tend.test", "fd00::30 dual.tend.test"}) {
			t.Fatalf("lines %q", got)
		}
		if got := heAddresses(h, "ahostsv4", "dual.tend.test"); !slices.Equal(got, []string{"10.0.0.30"}) {
			t.Fatalf("getent ahostsv4 dual.tend.test: %q", got)
		}
		// getent hosts asks for IPv6 first; ahostsv6 answers only where the
		// host has an IPv6 address.
		if got := heGetent(h, "hosts", "dual.tend.test"); got != "fd00::30 dual.tend.test" {
			t.Fatalf("getent hosts dual.tend.test: %q", got)
		}

		// One entry of the address goes: only its line.
		if got := summary(h.apply(cfg("a", "c"))); got != `hosts_entry.blocked["b"]:delete` {
			t.Fatalf("got %s", got)
		}
		if got := heLines(h, heHosts); !slices.Equal(got, []string{"0.0.0.0 a.tend.test", "0.0.0.0 c.tend.test", "10.0.0.30 dual.tend.test", "fd00::30 dual.tend.test"}) {
			t.Fatalf("lines %q", got)
		}
		// Applying again writes nothing.
		stat := h.sh("stat -c '%i %y' " + heHosts)
		h.apply(cfg("a", "c"))
		if got := h.sh("stat -c '%i %y' " + heHosts); got != stat {
			t.Fatalf("written again: %s, was %s", got, stat)
		}

		h.apply(h.graph(""))
		if got := heSum(h, heHosts); got != before {
			t.Fatalf("not as before:\n%s", h.sh("cat "+heHosts))
		}
	})
}

// Two entries split one line: a takes its name off it, then b takes what is
// left in place. a removed while b stays takes its own line alone: b's name
// keeps b's address, and b stays converged (h.apply checks that).
func TestHostsEntrySplitLine(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		heAppend(h, "10.0.0.5 sa.tend.test sb.tend.test\n")
		a := heEntry("a", "10.0.0.1", "sa.tend.test")
		b := heEntry("b", "10.0.0.2", "sb.tend.test")
		h.apply(h.graph(a))
		h.apply(h.graph(a + b))
		if got := heTail(h, heHosts, 2); !slices.Equal(got, []string{"10.0.0.2 sb.tend.test", "10.0.0.1 sa.tend.test"}) {
			t.Fatalf("last lines %q", got)
		}
		if got := summary(h.apply(h.graph(b + removed("hosts_entry.a", "delete")))); got != "hosts_entry.a:delete" {
			t.Fatalf("got %s", got)
		}
		if got := heLines(h, heHosts); !slices.Equal(got, []string{"10.0.0.2 sb.tend.test"}) {
			t.Fatalf("lines %q", got)
		}
		h.apply(h.graph(removed("hosts_entry.b", "delete")))
		if got := heLines(h, heHosts); got != nil {
			t.Fatalf("lines %q", got)
		}
	})
}

// An IPv4-mapped line answers IPv4 lookups: an IPv4 entry takes its names
// off it, and an entry's address cannot be one.
func TestHostsEntryMappedLine(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		heAppend(h, "::ffff:10.0.0.99 mapped.tend.test\n::ffff:10.0.0.98 x.tend.test mapped.tend.test\n")
		if got := heAddresses(h, "ahostsv4", "mapped.tend.test"); !slices.Contains(got, "10.0.0.99") || !slices.Contains(got, "10.0.0.98") {
			t.Fatalf("glibc: getent ahostsv4 mapped.tend.test: %q", got)
		}

		g := h.graph(heEntry("m", "10.0.0.20", "mapped.tend.test"))
		if got := summary(h.apply(g)); got != "hosts_entry.m:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := heTail(h, heHosts, 2); !slices.Equal(got, []string{"10.0.0.20 mapped.tend.test", "::ffff:10.0.0.98 x.tend.test"}) {
			t.Fatalf("last lines %q", got)
		}
		if got := heAddresses(h, "ahostsv4", "mapped.tend.test"); !slices.Equal(got, []string{"10.0.0.20"}) {
			t.Fatalf("getent ahostsv4 mapped.tend.test: %q", got)
		}
		h.apply(h.graph(removed("hosts_entry.m", "delete")))
		if got := heLines(h, heHosts); !slices.Equal(got, []string{"::ffff:10.0.0.98 x.tend.test"}) {
			t.Fatalf("lines %q", got)
		}

		err := fileBlockLoadErr(h, heEntry("m", "::ffff:10.0.0.20", "mapped.tend.test"))
		if !strings.Contains(err.Error(), `address "::ffff:10.0.0.20" is an IPv4-mapped IPv6 address, which glibc answers IPv4 lookups with: write "10.0.0.20"`) {
			t.Fatalf("err = %v", err)
		}
	})
}

// glibc never looks up in /etc/hosts a name it reads as an IPv4 address:
// getaddrinfo answers itself for what inet_aton takes, gethostbyname for
// every name of digits and dots. Such names are refused.
func TestHostsEntryNumericNames(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		names := []string{"10.1", "123", "0x1", "0777", "1.2.3.4.5"}
		heAppend(h, "10.0.0.70 num.tend.test "+strings.Join(names, " ")+"\n")
		for _, n := range names {
			byAddrinfo, byName := heAddresses(h, "ahostsv4", n), heGetent(h, "hosts", n)
			if slices.Contains(byAddrinfo, "10.0.0.70") && strings.HasPrefix(byName, "10.0.0.70 ") {
				t.Errorf("glibc looks %s up in /etc/hosts: getaddrinfo %q, gethostbyname %q", n, byAddrinfo, byName)
			}
			err := fileBlockLoadErr(h, heEntry("num", "10.0.0.70", "num.tend.test", n))
			if !strings.Contains(err.Error(), fmt.Sprintf("names: %q is ", n)) {
				t.Errorf("%s: err = %v", n, err)
			}
		}
	})
}

func TestHostsEntryCloudInitTemplate(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("makes cloud-init's config a fixture: a droplet's is real")
		}
		// A container, never a shared host: nothing to undo.
		tmpl := heInstallTemplate(h)
		h.fixture("mkdir -p /run/cloud-init && printf '%s' "+quote(`{"manage_etc_hosts": true}`)+" > "+heCloudConfig, "")
		hostsSum, tmplSum := heSum(h, heHosts), heSum(h, tmpl)
		g := h.graph(heEntry("tpl", "10.0.0.50", "tpl.tend.test"))

		p := h.plan(g)
		if got := summary(p); got != "hosts_entry.tpl:create" {
			t.Fatalf("got %s", got)
		}
		if got := heDiffAttrs(p.Changes[0].Diff); !slices.Equal(got, []string{"lines", "template_lines"}) {
			t.Fatalf("diff %q", got)
		}
		if d := p.Changes[0].TextDiff; !strings.Contains(d, "+++ "+heHosts+"\n") || !strings.Contains(d, "+++ "+tmpl+"\n") || strings.Count(d, "+10.0.0.50 tpl.tend.test\n") != 2 {
			t.Fatalf("text diff:\n%s", d)
		}
		h.apply(g)
		for _, f := range []string{heHosts, tmpl} {
			if got := heTail(h, f, 1)[0]; got != "10.0.0.50 tpl.tend.test" {
				t.Fatalf("%s: last line %q", f, got)
			}
		}

		// The template edited by hand is drift, and the apply puts it back.
		heEdit(h, tmpl, `s/^10\.0\.0\.50 /10.0.0.51 /`)
		p = h.plan(g)
		if len(p.Drift) != 1 || !slices.Equal(heDiffAttrs(p.Drift[0].Diff), []string{"template_lines"}) || summary(p) != "hosts_entry.tpl:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(g)
		if got := heTail(h, tmpl, 1)[0]; got != "10.0.0.50 tpl.tend.test" {
			t.Fatalf("template: last line %q", got)
		}

		// Removing it takes the line off both files.
		h.apply(h.graph(""))
		if heSum(h, heHosts) != hostsSum || heSum(h, tmpl) != tmplSum {
			t.Fatalf("not as before:\n%s\n%s", h.sh("cat "+heHosts), h.sh("cat "+tmpl))
		}

		// "localhost" edits /etc/hosts in place: the template is no business
		// of the entry's.
		h.sh("printf '%s' " + quote(`{"manage_etc_hosts": "localhost"}`) + " > " + heCloudConfig)
		p = h.apply(g)
		if got := heDiffAttrs(p.Changes[0].Diff); !slices.Equal(got, []string{"lines"}) {
			t.Fatalf("diff %q", got)
		}
		if heSum(h, tmpl) != tmplSum {
			t.Fatalf("template edited:\n%s", h.sh("cat "+tmpl))
		}
		h.apply(h.graph(""))
		if heSum(h, heHosts) != hostsSum || heSum(h, tmpl) != tmplSum {
			t.Fatalf("not as before:\n%s\n%s", h.sh("cat "+heHosts), h.sh("cat "+tmpl))
		}
	})
}

// Of /etc/hosts and the template, both changed by hand, a plan shows and an
// apply writes only the one that is not ignored.
func TestHostsEntryIgnoresOneFile(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("makes cloud-init's config a fixture: a droplet's is real")
		}
		tmpl := heInstallTemplate(h)
		h.fixture("mkdir -p /run/cloud-init && printf '%s' "+quote(`{"manage_etc_hosts": true}`)+" > "+heCloudConfig, "")
		const want, byHand = "10.0.0.50 ign.tend.test", "10.0.0.51 ign.tend.test"
		for _, tc := range []struct{ ignored, planned, written, kept string }{
			{"lines", "template_lines", tmpl, heHosts},
			{"template_lines", "lines", heHosts, tmpl},
		} {
			g := h.graph(strings.TrimSuffix(heEntry("ign", "10.0.0.50", "ign.tend.test"), "}") + `
  lifecycle {
    ignore_changes = ["` + tc.ignored + `"]
  }
}`)
			h.apply(g)
			heEdit(h, heHosts, `s/^10\.0\.0\.50 /10.0.0.51 /`)
			heEdit(h, tmpl, `s/^10\.0\.0\.50 /10.0.0.51 /`)
			p := h.apply(g)
			if got := heDiffAttrs(p.Changes[0].Diff); !slices.Equal(got, []string{tc.planned}) {
				t.Errorf("%s ignored: diff %q", tc.ignored, got)
			}
			if d := p.Changes[0].TextDiff; !strings.Contains(d, "+++ "+tc.written+"\n") || strings.Contains(d, "+++ "+tc.kept+"\n") || strings.Count(d, "\n+"+want) != 1 {
				t.Errorf("%s ignored: text diff:\n%s", tc.ignored, d)
			}
			if w, k := heTail(h, tc.written, 1)[0], heTail(h, tc.kept, 1)[0]; w != want || k != byHand {
				t.Errorf("%s ignored: %s has %q, %s has %q", tc.ignored, tc.written, w, tc.kept, k)
			}
			h.apply(h.graph(""))
		}
	})
}

// A line that a resource hides in one of the two files is shown from neither:
// cloud-init renders /etc/hosts from the template, so both hold it. Also when
// the hidden file is the one that the lifecycle ignores, or did not change.
func TestHostsEntryHiddenInOneFile(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("makes cloud-init's config a fixture: a droplet's is real")
		}
		tmpl := heInstallTemplate(h)
		h.fixture("mkdir -p /run/cloud-init && printf '%s' "+quote(`{"manage_etc_hosts": true}`)+" > "+heCloudConfig, "")
		const secret = "10.0.0.99 secret.tend.test"
		for _, tc := range []struct{ hidden, attr, other string }{
			{heHosts, "lines", tmpl},
			{tmpl, "template_lines", heHosts},
		} {
			g := h.graph(`
file_line "secret" {
  path      = "` + tc.hidden + `"
  line      = "` + secret + `"
  regexp    = "^10[.]0[.]0[.]99 "
  sensitive = true
}
` + strings.TrimSuffix(heEntry("ign", "10.0.0.50", "ign.tend.test"), "}") + `
  depends_on = [file_line.secret]
  lifecycle {
    ignore_changes = ["` + tc.attr + `"]
  }
}`)
			h.sh("echo '" + secret + "' >> " + tc.other)
			h.apply(g)
			for _, edited := range [][]string{{tc.other}, {tc.other, tc.hidden}} {
				for _, file := range edited {
					heEdit(h, file, `s/^10\.0\.0\.50 /10.0.0.51 /`)
				}
				p := h.apply(g)
				if c := p.Changes[0]; summary(p) != "hosts_entry.ign:update" || c.TextDiff != "" || !c.Sensitive {
					t.Errorf("%s hidden, %q edited: %s, sensitive %v, text diff:\n%s", tc.hidden, edited, summary(p), c.Sensitive, c.TextDiff)
				}
			}
			h.apply(h.graph(""))
			heEdit(h, tc.other, `/^10\.0\.0\.99 /d`)
		}
	})
}

// The template's line for the entry's name, ignored, stays when cloud-init
// comes to render /etc/hosts from it during the apply, and until the config gives
// the name another address.
func TestHostsEntryIgnoredTemplateRenderedSince(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("makes cloud-init's config: a droplet's is real")
		}
		tmpl := heInstallTemplate(h)
		h.sh("echo '10.0.0.77 ign.tend.test' >> " + tmpl)
		cfg := func(address, before, after string) *graph.Graph {
			return h.graph(before + strings.TrimSuffix(heEntry("ign", address, "ign.tend.test"), "}") + `
  depends_on = [` + after + `]
  lifecycle {
    ignore_changes = ["template_lines"]
  }
}`)
		}
		check := func(hosts, template string) {
			t.Helper()
			if got := heTail(h, heHosts, 1)[0]; got != hosts+" ign.tend.test" {
				t.Errorf("%s has %q", heHosts, got)
			}
			if got := heTail(h, tmpl, 1)[0]; got != template+" ign.tend.test" {
				t.Errorf("the template has %q", got)
			}
		}
		h.apply(cfg("10.0.0.50", "", ""))
		heEdit(h, heHosts, `s/^10\.0\.0\.50 /10.0.0.51 /`)
		h.apply(cfg("10.0.0.50", lateExec("mkdir -p /run/cloud-init && echo '{\"manage_etc_hosts\": true}' > "+heCloudConfig, heCloudConfig), "exec.late"))
		check("10.0.0.50", "10.0.0.77")
		h.apply(cfg("10.0.0.60", "", ""))
		check("10.0.0.60", "10.0.0.60")
	})
}

// cloud-init installed after the entry was created, not rendering
// /etc/hosts: its template holds one of the entry's names (localhost), but
// tend never wrote it and no plan showed it, so removing the entry leaves
// it as the package installed it.
func TestHostsEntryTemplateInstalledLaterIsUntouched(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("installs a cloud-init template: a droplet's is real")
		}
		g := h.graph(heEntry("lh", "127.0.0.1", "localhost", "lh.tend.test"))
		h.apply(g)

		tmpl := heInstallTemplate(h)
		tmplSum := heSum(h, tmpl)
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan after installing the template: %s %+v", summary(p), p.Drift)
		}
		if got := summary(h.apply(h.graph(removed("hosts_entry.lh", "delete")))); got != "hosts_entry.lh:delete" {
			t.Fatalf("got %s", got)
		}
		if got := heLines(h, heHosts); got != nil {
			t.Errorf("lines %q", got)
		}
		if heSum(h, tmpl) != tmplSum {
			t.Fatalf("removing the entry edited %s:\n%s", tmpl, h.sh("cat "+tmpl))
		}
	})
}

// A template cloud-init does not render from, given a line for the
// entry's name by hand after the entry was created: no plan shows it, and
// removing the entry keeps it.
func TestHostsEntryUnrenderedTemplateEditedByHand(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("installs a cloud-init template: a droplet's is real")
		}
		tmpl := heInstallTemplate(h)
		g := h.graph(heEntry("hand", "10.0.0.150", "hand.tend.test"))
		h.apply(g)
		h.sh("printf '10.0.0.151 hand.tend.test # kept by hand\\n' >> " + tmpl)
		tmplSum := heSum(h, tmpl)
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan after the hand edit: %s %+v", summary(p), p.Drift)
		}
		h.apply(h.graph(""))
		if heSum(h, tmpl) != tmplSum {
			t.Fatalf("removing the entry edited the template:\n%s", h.sh("cat "+tmpl))
		}
	})
}

// An entry created while cloud-init rendered /etc/hosts from the template
// is taken off the template at removal, also once cloud-init no longer
// runs: tend wrote it.
func TestHostsEntryTemplateNoLongerRendered(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared {
			t.Skip("makes cloud-init's config a fixture: a droplet's is real")
		}
		tmpl := heInstallTemplate(h)
		h.fixture("mkdir -p /run/cloud-init && printf '%s' "+quote(`{"manage_etc_hosts": true}`)+" > "+heCloudConfig, "")
		hostsSum, tmplSum := heSum(h, heHosts), heSum(h, tmpl)
		h.apply(h.graph(heEntry("stop", "10.0.0.52", "stop.tend.test")))
		if got := heTail(h, tmpl, 1)[0]; got != "10.0.0.52 stop.tend.test" {
			t.Fatalf("template: last line %q", got)
		}

		// A boot without cloud-init leaves no merged config.
		h.sh("rm " + heCloudConfig)
		h.apply(h.graph(""))
		if heSum(h, heHosts) != hostsSum || heSum(h, tmpl) != tmplSum {
			t.Fatalf("not as before:\n%s\n%s", h.sh("cat "+heHosts), h.sh("cat "+tmpl))
		}
	})
}

// /etc/hosts locked by hand (chattr +i, the usual way to keep cloud-init
// from rewriting it) already holds the entry's line, and so does the
// template: adopting the entry and forgetting it write nothing, so the lock
// refuses neither. Deleting it does, and changes nothing until the lock is
// lifted.
func TestHostsEntryAdoptedOnLockedHosts(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		tmpl := heManagedTemplate(h)
		if h.root("command -v chattr").Run() != nil {
			h.install("e2fsprogs")
		}
		h.fixture("cp -a "+tmpl+" /var/tmp/tend-he-lock.tmpl", "cat /var/tmp/tend-he-lock.tmpl > "+tmpl+" && rm -f /var/tmp/tend-he-lock.tmpl")
		heAppend(h, "10.0.0.180 lock.tend.test\n")
		h.sh("printf '10.0.0.180 lock.tend.test\\n' >> " + tmpl)
		hostsSum, tmplSum := heSum(h, heHosts), heSum(h, tmpl)
		h.fixture("chattr +i "+heHosts, "chattr -i "+heHosts)
		g := h.graph(heEntry("lock", "10.0.0.180", "lock.tend.test"))

		p := h.plan(g)
		if got := summary(p); got != "hosts_entry.lock:create(adopt)" || len(p.Changes[0].Diff) != 0 || p.Changes[0].TextDiff != "" {
			t.Fatalf("plan: %s, diff %+v, text diff %q", got, p.Changes[0].Diff, p.Changes[0].TextDiff)
		}
		h.apply(g)
		if heSum(h, heHosts) != hostsSum || heSum(h, tmpl) != tmplSum {
			t.Fatalf("changed:\n%s\n%s", h.sh("cat "+heHosts), h.sh("cat "+tmpl))
		}
		if got := summary(h.apply(h.graph(removed("hosts_entry.lock", "forget")))); got != "hosts_entry.lock:forget" {
			t.Fatalf("got %s", got)
		}
		h.apply(g)
		gone := h.graph(removed("hosts_entry.lock", "delete"))
		if _, err := h.target.Apply(context.Background(), gone, h.plan(gone), nil); err == nil || !strings.Contains(err.Error(), heHosts+" is immutable (chattr +i)") {
			t.Fatalf("err = %v", err)
		}
		if heSum(h, heHosts) != hostsSum || heSum(h, tmpl) != tmplSum {
			t.Fatalf("changed by the removal:\n%s\n%s", h.sh("cat "+heHosts), h.sh("cat "+tmpl))
		}
		h.sh("chattr -i " + heHosts)
		h.apply(gone)
		for _, f := range []string{heHosts, tmpl} {
			if got := heLines(h, f); got != nil {
				t.Fatalf("%s: %q", f, got)
			}
		}
	})
}

func TestHostsEntrySurvivesReboot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		tmpl := heManagedTemplate(h)
		tmplSum := heSum(h, tmpl)
		tmplLabel := ""
		if h.selinux() {
			tmplLabel = h.sh("stat -c %C " + tmpl)
		}
		g := h.graph(heEntry("boot", "10.0.0.40", "boot.tend.test"))

		if got := summary(h.apply(g)); got != "hosts_entry.boot:create" {
			t.Fatalf("got %s", got)
		}
		for _, f := range []string{heHosts, tmpl} {
			if got := heLines(h, f); !slices.Equal(got, []string{"10.0.0.40 boot.tend.test"}) {
				t.Fatalf("%s: %q", f, got)
			}
		}

		// cloud-init renders /etc/hosts from the template at boot.
		h.reboot()
		if got := heLines(h, heHosts); !slices.Equal(got, []string{"10.0.0.40 boot.tend.test"}) {
			t.Fatalf("after the reboot: %q\n%s", got, h.sh("cat "+heHosts))
		}
		if got := heAddresses(h, "ahostsv4", "boot.tend.test"); !slices.Equal(got, []string{"10.0.0.40"}) {
			t.Fatalf("getent ahostsv4 boot.tend.test: %q", got)
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan after the reboot: %+v", p)
		}

		// Removed, the entry is gone from both files, and cloud-init renders
		// /etc/hosts without it.
		if got := summary(h.apply(h.graph(""))); got != "hosts_entry.boot:delete" {
			t.Fatalf("got %s", got)
		}
		for _, f := range []string{heHosts, tmpl} {
			if got := heLines(h, f); got != nil {
				t.Fatalf("%s: %q", f, got)
			}
		}
		h.sh("cloud-init single --name update_etc_hosts --frequency always")
		if got := heLines(h, heHosts); got != nil {
			t.Fatalf("rendered again: %q", got)
		}
		if got := heSum(h, tmpl); got != tmplSum {
			t.Fatalf("template not as before:\n%s", h.sh("cat "+tmpl))
		}
		if tmplLabel != "" {
			if got := h.sh("stat -c %C " + tmpl); got != tmplLabel {
				t.Fatalf("template label %q, was %q", got, tmplLabel)
			}
		}
		// The package's own check: the template's digest is its own.
		verify := "rpm -V cloud-init || true"
		if h.family == "debian" {
			verify = "dpkg --verify cloud-init || true"
		}
		for _, l := range strings.Split(h.sh(verify), "\n") {
			if f := strings.Fields(l); len(f) > 0 && strings.HasSuffix(l, " "+tmpl) && strings.Contains(f[0], "5") {
				t.Fatalf("%s: %s", verify, l)
			}
		}
		if h.selinux() {
			if got := h.sh("stat -c %C " + heHosts); !strings.Contains(got, ":net_conf_t:") {
				t.Fatalf("/etc/hosts label %q", got)
			}
		}
	})
}

// Without /etc/hosts, an entry makes it; more names, which replace the
// entry, keep it, and the last entry's removal deletes it.
func TestHostsEntryMissingFile(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		h.fixture("mv /etc/hosts /etc/hosts.tend-saved", "mv -f /etc/hosts.tend-saved /etc/hosts")
		for _, step := range []struct {
			names []string
			plan  string
		}{
			{[]string{"mf1.tend.test"}, "hosts_entry.mf:create"},
			{[]string{"mf1.tend.test", "mf2.tend.test"}, "hosts_entry.mf:replace(adopt)"},
		} {
			if got := summary(h.apply(h.graph(heEntry("mf", "10.0.0.170", step.names...)))); got != step.plan {
				t.Fatalf("got %s, want %s", got, step.plan)
			}
			want := "644 root root\n10.0.0.170 " + strings.Join(step.names, " ") + "\n"
			if got := h.sh("stat -c '%a %U %G' /etc/hosts; cat /etc/hosts"); got != want {
				t.Fatalf("/etc/hosts: %q, want %q", got, want)
			}
		}
		h.apply(h.graph(""))
		if h.exists(heHosts) {
			t.Fatalf("/etc/hosts left: %q", h.sh("cat /etc/hosts"))
		}
	})
}

// A create that fails, the template or /etc/hosts locked, is a create again
// at the next plan: it adopts nothing of its own.
func TestHostsEntryFailedCreate(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		tmpl := heManagedTemplate(h)
		if h.root("command -v chattr").Run() != nil {
			h.install("e2fsprogs")
		}
		hostsSum, tmplSum := heSum(h, heHosts), heSum(h, tmpl)
		h.fixture("chattr +i "+tmpl, "chattr -i "+tmpl)
		g := h.graph(heEntry("locked", "10.0.0.41", "locked.tend.test"))

		_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
		if err == nil || !strings.Contains(err.Error(), tmpl+" is immutable (chattr +i)") {
			t.Fatalf("err = %v", err)
		}
		if heSum(h, heHosts) != hostsSum || heSum(h, tmpl) != tmplSum {
			t.Fatalf("changed:\n%s", h.sh("cat "+heHosts))
		}
		if got := summary(h.plan(g)); got != "hosts_entry.locked:create" {
			t.Fatalf("got %s", got)
		}

		h.sh("chattr -i " + tmpl)
		h.fixture("chattr +i "+heHosts, "chattr -i "+heHosts)
		_, err = h.target.Apply(context.Background(), g, h.plan(g), nil)
		if err == nil || !strings.Contains(err.Error(), heHosts+" is immutable (chattr +i)") {
			t.Fatalf("err = %v", err)
		}
		h.sh("chattr -i " + heHosts)
		if got := summary(h.apply(g)); got != "hosts_entry.locked:create" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		if heSum(h, heHosts) != hostsSum || heSum(h, tmpl) != tmplSum {
			t.Fatalf("left:\n%s\n%s", h.sh("cat "+heHosts), h.sh("cat "+tmpl))
		}
	})
}
