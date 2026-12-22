package resources

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func decodeHostsEntry(raw string) (*HostsEntrySpec, error) {
	spec, err := HostsEntry.Decode(json.RawMessage(raw))
	if err != nil {
		return nil, err
	}
	return spec.(*HostsEntrySpec), nil
}

// hrule is the nameRule of an entry for address and names.
func hrule(t *testing.T, address string, names ...string) nameRule {
	t.Helper()
	s := &HostsEntrySpec{Address: address, Names: names}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	return s.rule()
}

func TestHostsEntryNormalize(t *testing.T) {
	label63 := strings.Repeat("a", 63)
	name253 := strings.Repeat(label63+".", 3) + strings.Repeat("b", 61)
	for _, tc := range []struct {
		address  string
		names    []string
		wantAddr string
		want     []string
		err      string
	}{
		{address: "10.0.0.10", names: []string{"db.internal", "db"}, wantAddr: "10.0.0.10", want: []string{"db.internal", "db"}},
		{address: "0:0:0:0:0:0:0:1", names: []string{"localhost"}, wantAddr: "::1", want: []string{"localhost"}},
		{address: "FD00::1", names: []string{"db"}, wantAddr: "fd00::1", want: []string{"db"}},
		{address: "fd00:0000::0010", names: []string{"db"}, wantAddr: "fd00::10", want: []string{"db"}},
		// IPv4-compatible, not mapped: glibc reads it as IPv6 alone.
		{address: "::10.0.0.1", names: []string{"db"}, wantAddr: "::a00:1", want: []string{"db"}},
		{address: "0.0.0.0", names: []string{"ads.example"}, wantAddr: "0.0.0.0", want: []string{"ads.example"}},
		// Case is kept; later duplicates, in any case, are dropped.
		{address: "127.0.1.1", names: []string{"web1", "WEB1", "Web1.Example.com", "web1"}, wantAddr: "127.0.1.1", want: []string{"web1", "Web1.Example.com"}},
		{address: "10.0.0.10", names: []string{"_srv.tend-test", "a-", "-b"}, wantAddr: "10.0.0.10", want: []string{"_srv.tend-test", "a-", "-b"}},
		// Numbers inet_aton refuses, with a letter: glibc looks them up.
		{address: "10.0.0.10", names: []string{"1e3", "0x", "0xg", "0xdead.beef", "1.2.3.4.5a", "a.1", "host.123", "08x"}, wantAddr: "10.0.0.10", want: []string{"1e3", "0x", "0xg", "0xdead.beef", "1.2.3.4.5a", "a.1", "host.123", "08x"}},
		{address: "10.0.0.10", names: []string{label63, name253}, wantAddr: "10.0.0.10", want: []string{label63, name253}},

		{address: "", names: []string{"db"}, err: `address "" must be an IPv4 or IPv6 address`},
		{address: "10.1", names: []string{"db"}, err: `address "10.1" must be an IPv4 or IPv6 address, such as "10.0.0.10" or "fd00::10"`},
		{address: "010.000.000.012", names: []string{"db"}, err: "must be an IPv4 or IPv6 address"},
		{address: "10.0.0.300", names: []string{"db"}, err: "must be an IPv4 or IPv6 address"},
		{address: "10.0.0.10/24", names: []string{"db"}, err: "must be an IPv4 or IPv6 address"},
		{address: "db.internal", names: []string{"db"}, err: "must be an IPv4 or IPv6 address"},
		{address: "fe80::1%eth0", names: []string{"db"}, err: `address "fe80::1%eth0" has a zone, and glibc skips the lines of such addresses: write "fe80::1"`},
		{address: "::ffff:10.0.0.1", names: []string{"db"}, err: `address "::ffff:10.0.0.1" is an IPv4-mapped IPv6 address, which glibc answers IPv4 lookups with: write "10.0.0.1"`},
		{address: "::FFFF:a00:1", names: []string{"db"}, err: `address "::FFFF:a00:1" is an IPv4-mapped IPv6 address, which glibc answers IPv4 lookups with: write "10.0.0.1"`},
		{address: "10.0.0.10", err: "names must list at least one host name"},
		{address: "10.0.0.10", names: []string{}, err: "names must list at least one host name"},
		{address: "10.0.0.10", names: []string{""}, err: `names: "" must be a host name: letters, digits, "-" and "_" in labels of 1 to 63 characters, joined by single dots`},
		{address: "10.0.0.10", names: []string{"db internal"}, err: `names: "db internal" must be a host name`},
		{address: "10.0.0.10", names: []string{"db\tx"}, err: "must be a host name"},
		{address: "10.0.0.10", names: []string{"db#x"}, err: "must be a host name"},
		{address: "10.0.0.10", names: []string{"{{fqdn}}"}, err: "must be a host name"},
		{address: "10.0.0.10", names: []string{".db"}, err: "must be a host name"},
		{address: "10.0.0.10", names: []string{"db."}, err: "must be a host name"},
		{address: "10.0.0.10", names: []string{"db..internal"}, err: "must be a host name"},
		{address: "10.0.0.10", names: []string{"bücher.example"}, err: "must be a host name"},
		{address: "10.0.0.10", names: []string{label63 + "a"}, err: "must be a host name"},
		{address: "10.0.0.10", names: []string{name253 + "b"}, err: "is longer than 253 characters"},
		{address: "10.0.0.10", names: []string{"db", "10.0.0.11"}, err: `names: "10.0.0.11" is an IP address, not a host name`},
		// inet_aton's other forms: getaddrinfo answers them itself.
		{address: "10.0.0.10", names: []string{"10.1"}, err: `names: "10.1" is an IP address, not a host name`},
		{address: "10.0.0.10", names: []string{"123"}, err: `names: "123" is an IP address, not a host name`},
		{address: "10.0.0.10", names: []string{"10.0.1"}, err: `names: "10.0.1" is an IP address, not a host name`},
		{address: "10.0.0.10", names: []string{"0x1"}, err: `names: "0x1" is an IP address, not a host name`},
		{address: "10.0.0.10", names: []string{"0X0a.1"}, err: `names: "0X0a.1" is an IP address, not a host name`},
		{address: "10.0.0.10", names: []string{"0777"}, err: `names: "0777" is an IP address, not a host name`},
		{address: "10.0.0.10", names: []string{"010.000.000.012"}, err: `names: "010.000.000.012" is an IP address, not a host name`},
		{address: "10.0.0.10", names: []string{"4294967295"}, err: `names: "4294967295" is an IP address, not a host name`},
		{address: "10.0.0.10", names: []string{"0"}, err: `names: "0" is an IP address, not a host name`},
		// Digits and dots inet_aton refuses: gethostbyname answers nothing.
		{address: "10.0.0.10", names: []string{"1.2.3.4.5"}, err: `names: "1.2.3.4.5" is only digits and dots, which gethostbyname takes for an IPv4 address and never looks up in /etc/hosts`},
		{address: "10.0.0.10", names: []string{"4294967296"}, err: "is only digits and dots"},
		{address: "10.0.0.10", names: []string{"10.0.0.300"}, err: "is only digits and dots"},
		{address: "10.0.0.10", names: []string{"999.1"}, err: "is only digits and dots"},
		{address: "10.0.0.10", names: []string{"08"}, err: "is only digits and dots"},
		{address: "10.0.0.10", names: []string{"::1"}, err: "must be a host name"},
	} {
		raw, _ := json.Marshal(map[string]any{"address": tc.address, "names": tc.names})
		s, err := decodeHostsEntry(string(raw))
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s %q: err = %v, want %q", tc.address, tc.names, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s %q: %v", tc.address, tc.names, err)
			continue
		}
		if s.Address != tc.wantAddr || !slices.Equal(s.Names, tc.want) {
			t.Errorf("%s %q: got %s %q, want %s %q", tc.address, tc.names, s.Address, s.Names, tc.wantAddr, tc.want)
		}
	}
}

func TestHostsEntryID(t *testing.T) {
	for _, tc := range []struct {
		address string
		names   []string
		want    string
	}{
		{"10.0.0.10", []string{"db.internal", "db"}, "db,db.internal (IPv4)"},
		{"10.0.0.20", []string{"DB", "DB.Internal"}, "db,db.internal (IPv4)"},
		{"fd00::10", []string{"db.internal", "db"}, "db,db.internal (IPv6)"},
		{"::10.0.0.1", []string{"db"}, "db (IPv6)"},
		{"127.0.1.1", []string{"web1", "web1"}, "web1 (IPv4)"},
	} {
		s := &HostsEntrySpec{Address: tc.address, Names: tc.names}
		if err := s.Normalize(); err != nil {
			t.Fatal(err)
		}
		if got := HostsEntry.ID(s); got != tc.want {
			t.Errorf("%s %q: %q, want %q", tc.address, tc.names, got, tc.want)
		}
	}
}

func TestParseHostsLine(t *testing.T) {
	for _, tc := range []struct {
		text  string
		want  string // the canonical form; "" for a foreign line
		names []string
	}{
		// pyinfra's EtcHosts fact fixture.
		{text: "# This is /etc/hosts"},
		{text: ""},
		{text: "127.0.0.1\tlocalhost localhost.localdomain", want: "127.0.0.1 localhost localhost.localdomain"},
		{text: "::1\t\tlocalhost # IPv6 loopback", want: "::1 localhost"},
		{text: "192.168.1.10  db.internal", want: "192.168.1.10 db.internal"},
		{text: "192.168.1.10  db   # duplicate IP, extra alias", want: "192.168.1.10 db"},
		{text: "nohostname"},
		{text: "   "},
		// Addresses inet_pton refuses, and zones.
		{text: "10.1 db"},
		{text: "010.000.000.012 db"},
		{text: "10.0.0.300 db"},
		{text: "fe80::1%eth0 db"},
		// An address alone.
		{text: "10.0.0.10"},
		{text: "10.0.0.10 # db"},
		{text: "0:0:0:0:0:0:0:1 localhost", want: "::1 localhost"},
		{text: "FD00::10 DB", want: "fd00::10 DB"},
		{text: "  10.0.0.10\tdb\v x\f y ", want: "10.0.0.10 db x y"},
		{text: "10.0.0.10 a#b", want: "10.0.0.10 a"},
		{text: "10.0.0.10 #a b"},
		// A CRLF line, as lineText leaves it, and one with another \r.
		{text: lineText("10.0.0.10 db\r\n"), want: "10.0.0.10 db"},
		{text: "10.0.0.10 db\r", want: "10.0.0.10 db"},
		// cloud-init's templates.
		{text: "## template:jinja"},
		{text: "{#"},
		{text: "   manage_etc_hosts: True"},
		{text: "-#}"},
		{text: "{# The value '{{hostname}}' will be replaced with the local-hostname -#}"},
		{text: "127.0.1.1 {{fqdn}} {{hostname}}", want: "127.0.1.1 {{fqdn}} {{hostname}}"},
	} {
		l, ok := parseHostsLine(tc.text)
		switch {
		case tc.want == "" && ok:
			t.Errorf("%q: parsed as %q, want foreign", tc.text, l.canonical())
		case tc.want != "" && !ok:
			t.Errorf("%q: foreign, want %q", tc.text, tc.want)
		case ok && l.canonical() != tc.want:
			t.Errorf("%q: %q, want %q", tc.text, l.canonical(), tc.want)
		}
	}
}

func TestEntryLines(t *testing.T) {
	const fixture = "# This is /etc/hosts\n\n127.0.0.1\tlocalhost localhost.localdomain\n::1\t\tlocalhost # IPv6 loopback\n192.168.1.10  db.internal\n192.168.1.10  db   # duplicate IP, extra alias\nnohostname\n   \n10.0.0.12 x DB\n::ffff:10.0.0.13 db y\n"
	for _, tc := range []struct {
		r    nameRule
		want []string
	}{
		// An IPv4-mapped line answers IPv4 lookups: it is IPv4's.
		{hrule(t, "192.168.1.10", "db.internal", "db"), []string{"192.168.1.10 db.internal", "192.168.1.10 db", "10.0.0.12 x DB", "::ffff:10.0.0.13 db y"}},
		{hrule(t, "127.0.0.1", "localhost"), []string{"127.0.0.1 localhost localhost.localdomain"}},
		{hrule(t, "::1", "localhost"), []string{"::1 localhost"}},
		{hrule(t, "10.0.0.1", "nohostname"), []string{}},
		{hrule(t, "fd00::1", "db"), []string{}},
		{hrule(t, "fd00::1", "y"), []string{}},
	} {
		if got := entryLines([]byte(fixture), tc.r); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: %q, want %q", tc.r.Want, got, tc.want)
		}
	}
	if got := entryLines(nil, hrule(t, "10.0.0.1", "db")); got == nil || len(got) != 0 {
		t.Errorf("nil content: %#v", got)
	}
}

func TestStripNames(t *testing.T) {
	db := hrule(t, "10.0.0.20", "db.tend.test", "db")
	for _, tc := range []struct {
		text   string
		r      nameRule
		rest   string
		held   bool
		empty  bool
		reason string
	}{
		{"10.0.0.12 db x y", db, "10.0.0.12 x y", true, false, "first"},
		{"10.0.0.12 x db y", db, "10.0.0.12 x y", true, false, "middle"},
		{"10.0.0.12 x y db", db, "10.0.0.12 x y", true, false, "last"},
		{"10.0.0.12\tx\t\tdb\ty", db, "10.0.0.12\tx\ty", true, false, "tabs: each name goes with the blanks before it"},
		{"  10.0.0.12  x db   # shared, db too", db, "  10.0.0.12  x   # shared, db too", true, false, "comment and blanks kept"},
		{"10.0.0.12 x DB.Tend.Test", db, "10.0.0.12 x", true, false, "case"},
		{"10.0.0.12 db db.tend.test", db, "10.0.0.12", true, true, "every name"},
		{"10.0.0.12 db # only", db, "10.0.0.12 # only", true, true, "every name, comment"},
		{"fd00::12 x db", db, "fd00::12 x db", false, false, "the other version"},
		{"10.0.0.12 x dbx", db, "10.0.0.12 x dbx", false, false, "a longer name"},
		{"10.0.0.12 x # db", db, "10.0.0.12 x # db", false, false, "in a comment"},
		{"db 10.0.0.12", db, "db 10.0.0.12", false, false, "foreign"},
		{"fd00::12 x db", hrule(t, "::1", "db"), "fd00::12 x", true, false, "IPv6"},
		{"10.0.0.12 x db", hrule(t, "::1", "db"), "10.0.0.12 x db", false, false, "IPv4 for an IPv6 entry"},
		{"::ffff:10.0.0.12 x db", db, "::ffff:10.0.0.12 x", true, false, "IPv4-mapped: IPv4's"},
		{"::ffff:10.0.0.12 db", db, "::ffff:10.0.0.12", true, true, "IPv4-mapped, every name"},
		{"::ffff:10.0.0.12 x db", hrule(t, "::1", "db"), "::ffff:10.0.0.12 x db", false, false, "IPv4-mapped for an IPv6 entry"},
	} {
		rest, held, empty := stripNames(tc.text, tc.r)
		if rest != tc.rest || held != tc.held || empty != tc.empty {
			t.Errorf("%s: %q: got %q %v %v, want %q %v %v", tc.reason, tc.text, rest, held, empty, tc.rest, tc.held, tc.empty)
		}
	}
}

func TestConvergeAndRestoreNames(t *testing.T) {
	db := hrule(t, "10.0.0.10", "db.internal", "db")
	for _, tc := range []struct {
		name     string
		in       string
		nilInput bool
		r        nameRule
		want     string
		orig     []origLine
		// restored is what restoreNames gives back; the input when empty.
		restored string
	}{
		{name: "append", in: "127.0.0.1 localhost\n", r: db, want: "127.0.0.1 localhost\n10.0.0.10 db.internal db\n"},
		{name: "append, no final newline", in: "127.0.0.1 localhost", r: db, want: "127.0.0.1 localhost\n10.0.0.10 db.internal db\n", restored: "127.0.0.1 localhost\n"},
		{name: "nil", nilInput: true, r: db, want: "10.0.0.10 db.internal db\n"},
		{name: "empty", in: "", r: db, want: "10.0.0.10 db.internal db\n"},
		{name: "in place", in: "127.0.0.1 localhost\n192.168.1.10 db.internal\n::1 localhost\n", r: db,
			want: "127.0.0.1 localhost\n10.0.0.10 db.internal db\n::1 localhost\n",
			orig: []origLine{ol(1, "192.168.1.10 db.internal\n", "127.0.0.1 localhost")}},
		{name: "already right", in: "127.0.0.1 localhost\n10.0.0.10 db.internal db\n", r: db,
			want: "127.0.0.1 localhost\n10.0.0.10 db.internal db\n",
			orig: []origLine{ol(1, "10.0.0.10 db.internal db\n", "127.0.0.1 localhost")}},
		{name: "already right, written otherwise", in: "a\n  10.0.0.10\tdb.internal   db # main\n", r: db,
			want: "a\n  10.0.0.10\tdb.internal   db # main\n",
			orig: []origLine{ol(1, "  10.0.0.10\tdb.internal   db # main\n", "a")}},
		{name: "IPv6 written otherwise", in: "FD00:0::10 db\n", r: hrule(t, "fd00::10", "db"), want: "FD00:0::10 db\n",
			orig: []origLine{ol(0, "FD00:0::10 db\n", "")}},
		{name: "duplicates", in: "192.168.1.10  db.internal\n192.168.1.10  db   # duplicate IP, extra alias\nnohostname\n", r: db,
			want: "10.0.0.10 db.internal db\nnohostname\n",
			orig: []origLine{ol(0, "192.168.1.10  db.internal\n", ""), ol(1, "192.168.1.10  db   # duplicate IP, extra alias\n", "192.168.1.10  db.internal")}},
		{name: "a shared line loses the names, its comment kept", in: "10.0.0.12 x db # shared\nb\n", r: db,
			want: "10.0.0.12 x # shared\nb\n10.0.0.10 db.internal db\n",
			orig: []origLine{ol(0, "10.0.0.12 x db # shared\n", "")}},
		{name: "a shared line before the entry's", in: "10.0.0.12 x db\n10.0.0.11 db\n", r: db,
			want: "10.0.0.12 x\n10.0.0.10 db.internal db\n",
			orig: []origLine{ol(0, "10.0.0.12 x db\n", ""), ol(1, "10.0.0.11 db\n", "10.0.0.12 x db")}},
		{name: "the other version untouched", in: "fd00::10 db\n", r: db, want: "fd00::10 db\n10.0.0.10 db.internal db\n"},
		{name: "IPv4-mapped lines are IPv4's", in: "::ffff:10.0.0.99 db\n::ffff:10.0.0.98 x db.internal\n", r: db,
			want: "10.0.0.10 db.internal db\n::ffff:10.0.0.98 x\n",
			orig: []origLine{ol(0, "::ffff:10.0.0.99 db\n", ""), ol(1, "::ffff:10.0.0.98 x db.internal\n", "::ffff:10.0.0.99 db")}},
		{name: "an IPv6 entry leaves IPv4-mapped lines", in: "::ffff:10.0.0.99 db\n", r: hrule(t, "fd00::10", "db"), want: "::ffff:10.0.0.99 db\nfd00::10 db\n"},
		{name: "case", in: "10.0.0.10 DB.Internal\n", r: hrule(t, "10.0.0.10", "db.internal"), want: "10.0.0.10 db.internal\n",
			orig: []origLine{ol(0, "10.0.0.10 DB.Internal\n", "")}},
		{name: "crlf", in: "a\r\n10.0.0.11 db\r\n10.0.0.12 x db\r\n", r: db, want: "a\r\n10.0.0.10 db.internal db\r\n10.0.0.12 x\r\n",
			orig: []origLine{ol(1, "10.0.0.11 db\r\n", "a"), ol(2, "10.0.0.12 x db\r\n", "10.0.0.11 db")}},
		{name: "last line without newline replaced", in: "a\n10.0.0.11 db", r: db, want: "a\n10.0.0.10 db.internal db",
			orig: []origLine{ol(1, "10.0.0.11 db", "a")}},
		{name: "the card's adoption", in: "a\n10.0.0.10\tDB.tend.test # legacy\n10.0.0.11 db.tend.test\n10.0.0.12 x.tend.test db.tend.test\nfd00::10 db.tend.test\n",
			r:    hrule(t, "10.0.0.20", "db.tend.test"),
			want: "a\n10.0.0.20 db.tend.test\n10.0.0.12 x.tend.test\nfd00::10 db.tend.test\n",
			orig: []origLine{
				ol(1, "10.0.0.10\tDB.tend.test # legacy\n", "a"),
				ol(2, "10.0.0.11 db.tend.test\n", "10.0.0.10\tDB.tend.test # legacy"),
				ol(3, "10.0.0.12 x.tend.test db.tend.test\n", "10.0.0.11 db.tend.test"),
			}},
		{name: "localhost on RHEL", in: "127.0.0.1   localhost localhost.localdomain localhost4 localhost4.localdomain4\n::1         localhost localhost.localdomain localhost6 localhost6.localdomain6\n",
			r:    hrule(t, "127.0.0.1", "localhost"),
			want: "127.0.0.1 localhost.localdomain localhost4 localhost4.localdomain4\n::1         localhost localhost.localdomain localhost6 localhost6.localdomain6\n127.0.0.1 localhost\n",
			orig: []origLine{ol(0, "127.0.0.1   localhost localhost.localdomain localhost4 localhost4.localdomain4\n", "")}},
		{name: "the host's own name", in: "127.0.1.1 web1 web1\n127.0.0.1 localhost\n", r: hrule(t, "127.0.1.1", "web1.example.com", "web1"),
			want: "127.0.1.1 web1.example.com web1\n127.0.0.1 localhost\n",
			orig: []origLine{ol(0, "127.0.1.1 web1 web1\n", "")}},
		{name: "a template's Jinja", in: "## template:jinja\n{#\nmanage_etc_hosts: True\n-#}\n127.0.1.1 {{fqdn}} {{hostname}}\n127.0.0.1 localhost\n\n",
			r: db, want: "## template:jinja\n{#\nmanage_etc_hosts: True\n-#}\n127.0.1.1 {{fqdn}} {{hostname}}\n127.0.0.1 localhost\n\n10.0.0.10 db.internal db\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var in []byte
			if !tc.nilInput {
				in = []byte(tc.in)
			}
			out, orig := convergeNames(in, tc.r)
			if string(out) != tc.want {
				t.Fatalf("converge: %q, want %q", out, tc.want)
			}
			if len(orig) != len(tc.orig) || !equalOrig(orig, tc.orig) {
				t.Fatalf("orig: %s, want %s", origText(orig), origText(tc.orig))
			}
			if again, more := convergeNames(out, tc.r); string(again) != string(out) {
				t.Fatalf("converging twice: %q", again)
			} else if len(more) != 1 {
				t.Fatalf("converged file holds the names on %d lines", len(more))
			}
			restored := restoreNames(out, tc.r, orig)
			want := tc.in
			if tc.restored != "" {
				want = tc.restored
			}
			if string(restored) != want {
				t.Fatalf("restore: %q, want %q", restored, want)
			}
			if again := restoreNames(restored, tc.r, orig); string(again) != string(restored) {
				t.Fatalf("restoring twice: %q", again)
			}
		})
	}
}

func TestRestoreNamesAfterOthersEdited(t *testing.T) {
	db := hrule(t, "10.0.0.20", "db")
	const in = "a\n10.0.0.10 db\nb\n10.0.0.12 x db\nc\n"
	converged, orig := convergeNames([]byte(in), db)
	if string(converged) != "a\n10.0.0.20 db\nb\n10.0.0.12 x\nc\n" {
		t.Fatalf("converge: %q", converged)
	}
	for _, tc := range []struct {
		name    string
		content string
		orig    []origLine
		want    string
		twice   string // what a second restore gives, when not want
	}{
		{name: "nothing changed", content: string(converged), orig: orig, want: in},
		{name: "lines added above", content: "n1\nn2\n" + string(converged), orig: orig, want: "n1\nn2\n" + in},
		{name: "lines added between", content: "a\n10.0.0.20 db\nn1\nb\nn2\n10.0.0.12 x\nc\n", orig: orig,
			want: "a\n10.0.0.10 db\nn1\nb\nn2\n10.0.0.12 x db\nc\n"},
		{name: "the line before deleted: at its index", content: "10.0.0.20 db\nb\n10.0.0.12 x\nc\n", orig: orig, want: "b\n10.0.0.10 db\n10.0.0.12 x db\nc\n"},
		{name: "a remnant edited by hand goes back at its index", content: "a\n10.0.0.20 db\nb\n10.0.0.12 y\nc\n", orig: orig,
			want: "a\n10.0.0.10 db\nb\n10.0.0.12 x db\n10.0.0.12 y\nc\n"},
		{name: "tend's line edited by hand", content: "a\n10.0.0.99 db\nb\n10.0.0.12 x\nc\n", orig: orig, want: in},
		{name: "tend's line deleted by hand", content: "a\nb\n10.0.0.12 x\nc\n", orig: orig, want: in},
		{name: "tend's line moved to the end", content: "a\nb\n10.0.0.12 x\nc\n10.0.0.20 db\n", orig: orig, want: in},
		{name: "the name added by hand to another line", content: "a\n10.0.0.20 db\nb\n10.0.0.12 x\nc\n10.0.0.30 z db\n", orig: orig,
			want: in + "10.0.0.30 z\n"},
		{name: "the name added by hand alone", content: "a\n10.0.0.20 db\nb\n10.0.0.12 x\nc\n10.0.0.30 db\n", orig: orig, want: in},
		{name: "the other version kept", content: "a\n10.0.0.20 db\nb\n10.0.0.12 x\nc\nfd00::1 db\n", orig: orig, want: in + "fd00::1 db\n"},
		{name: "added: tend's line goes", content: "a\n10.0.0.20 db\nb\n", want: "a\nb\n"},
		{name: "added, written otherwise by hand", content: "a\n10.0.0.20\tdb # mine\nb\n", want: "a\nb\n"},
		{name: "an original at 0", content: "x\n", orig: []origLine{{Index: 0, Text: []byte("10.0.0.10 db\n")}}, want: "10.0.0.10 db\nx\n"},
		{name: "an original past the end", content: "a\n", orig: []origLine{{Index: 3, Text: []byte("10.0.0.10 db\n")}}, want: "a\n10.0.0.10 db\n"},
		{name: "an original past the end of a file without a final newline", content: "a", orig: []origLine{{Index: 3, Text: []byte("10.0.0.10 db\n")}}, want: "a\n10.0.0.10 db\n"},
		{name: "an original without a newline lands before a line", content: "a\nb\n", orig: []origLine{{Index: 1, Text: []byte("10.0.0.10 db")}}, want: "a\n10.0.0.10 db\nb\n"},
		// Nothing left to place the originals by: at their indexes, clamped,
		// and a second restore places them by each other.
		{name: "emptied by hand", content: "", orig: orig, want: "10.0.0.10 db\n10.0.0.12 x db\n", twice: "10.0.0.12 x db\n10.0.0.10 db\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := restoreNames([]byte(tc.content), db, tc.orig)
			if string(got) != tc.want {
				t.Fatalf("restore: %q, want %q", got, tc.want)
			}
			twice := tc.twice
			if twice == "" {
				twice = tc.want
			}
			if again := restoreNames(got, db, tc.orig); string(again) != twice {
				t.Fatalf("restoring twice: %q", again)
			}
		})
	}

	// Lines deleted above, the line before the entry's kept.
	const in2 = "p1\np2\na\n10.0.0.10 db\nb\n10.0.0.12 x db\nc\n"
	converged, orig = convergeNames([]byte(in2), db)
	edited := strings.Replace(string(converged), "p1\np2\n", "", 1)
	if got := restoreNames([]byte(edited), db, orig); string(got) != strings.TrimPrefix(in2, "p1\np2\n") {
		t.Fatalf("lines deleted above: %q", got)
	}
}

// Two entries split one line: a takes sa off it, then b takes what is
// left in place. Removed in the reverse order, they give the line back.
// Removing a while b stays puts sa back but not sb, which b keeps on its
// own line, where a line put back before it would answer first.
func TestRestoreNamesKeepsOthersNamesOff(t *testing.T) {
	a, b := hrule(t, "10.0.0.1", "sa"), hrule(t, "10.0.0.2", "sb")
	const in = "x\n10.0.0.5 sa sb\ny\n"
	withA, origA := convergeNames([]byte(in), a)
	if string(withA) != "x\n10.0.0.5 sb\ny\n10.0.0.1 sa\n" {
		t.Fatalf("a: %q", withA)
	}
	withB, origB := convergeNames(withA, b)
	if string(withB) != "x\n10.0.0.2 sb\ny\n10.0.0.1 sa\n" {
		t.Fatalf("b: %q", withB)
	}
	restore := func(content []byte, r nameRule, orig []origLine, staying ...[]string) []byte {
		t.Helper()
		out := restoreNames(content, r, keepOff(content, orig, r.IPv6, staying))
		if again := restoreNames(out, r, keepOff(out, orig, r.IPv6, staying)); string(again) != string(out) {
			t.Fatalf("restoring twice: %q, then %q", out, again)
		}
		return out
	}

	// b removed while a stays, then a: the input.
	if got := restore(withB, b, origB, []string{"sa"}); string(got) != string(withA) {
		t.Fatalf("b removed: %q", got)
	} else if got := restore(got, a, origA); string(got) != in {
		t.Fatalf("then a: %q", got)
	}

	// a removed while b stays: sa back on a line of its own, b converged.
	aGone := restore(withB, a, origA, []string{"sb"})
	if string(aGone) != "x\n10.0.0.5 sa\n10.0.0.2 sb\ny\n" {
		t.Fatalf("a removed: %q", aGone)
	}
	if got := entryLines(aGone, b); !slices.Equal(got, []string{"10.0.0.2 sb"}) {
		t.Fatalf("b's lines: %q", got)
	}
	if got, _ := convergeNames(aGone, b); string(got) != string(aGone) {
		t.Fatalf("b converges again: %q", got)
	}
	// Then b: its undo data holds the line as a left it, so the two names
	// come back on two lines of the address.
	if got := restore(aGone, b, origB); string(got) != "x\n10.0.0.5 sb\n10.0.0.5 sa\ny\n" {
		t.Fatalf("then b: %q", got)
	}

	// a replaced by a2, with a name more, while b stays: a2's line is not
	// there yet, so its names go back for it to take on.
	a2 := hrule(t, "10.0.0.1", "sa", "sa2")
	replaced := restore(withB, a, origA, []string{"sb"}, []string{"sa", "sa2"})
	if string(replaced) != string(aGone) {
		t.Fatalf("a replaced: %q", replaced)
	}
	withA2, origA2 := convergeNames(replaced, a2)
	if string(withA2) != "x\n10.0.0.1 sa sa2\n10.0.0.2 sb\ny\n" || !equalOrig(origA2, []origLine{ol(1, "10.0.0.5 sa\n", "x")}) {
		t.Fatalf("a2: %q, %s", withA2, origText(origA2))
	}

	// A line that holds exactly an entry's names is taken for its own, the
	// entry created after the removal in the same apply too: it takes the
	// line on in place.
	if got := restore(withA, a, origA, []string{"sb"}); string(got) != "x\n10.0.0.5 sa\n10.0.0.5 sb\ny\n" {
		t.Fatalf("b's names on a's remnant: %q", got)
	}

	// Lines of the other version, or with names besides the entry's, are
	// not its own; case does not matter.
	for _, content := range []string{
		"x\nfd00::2 sb\ny\n10.0.0.1 sa\n",
		"x\n10.0.0.2 sb z\ny\n10.0.0.1 sa\n",
	} {
		if got := keepOff([]byte(content), origA, false, [][]string{{"sb"}}); !equalOrig(got, origA) {
			t.Errorf("%q: %s", content, origText(got))
		}
	}
	if got := keepOff([]byte("x\n10.0.0.2 SB\n"), origA, false, [][]string{{"sb"}}); !equalOrig(got, []origLine{ol(1, "10.0.0.5 sa\n", "x")}) {
		t.Errorf("case: %s", origText(got))
	}
	// An original left without a name stays away; line breaks are kept.
	orig := []origLine{ol(0, "10.0.0.5 sb\r\n", ""), ol(1, "10.0.0.6 sa sb # c\r\n", "10.0.0.5 sb")}
	if got := keepOff([]byte("10.0.0.2 sb\n"), orig, false, [][]string{{"sb"}}); !equalOrig(got, []origLine{ol(1, "10.0.0.6 sa # c\r\n", "10.0.0.5 sb")}) {
		t.Errorf("emptied: %s", origText(got))
	}
}

func TestDeclaredEntries(t *testing.T) {
	c := &resource.Ctx{Declared: map[string]any{
		"hosts_entry sb (IPv4)":             &HostsEntrySpec{Address: "10.0.0.2", Names: []string{"sb"}},
		"hosts_entry db,db.internal (IPv4)": &HostsEntrySpec{Address: "10.0.0.3", Names: []string{"db", "db.internal"}},
		"hosts_entry v6 (IPv6)":             &HostsEntrySpec{Address: "fd00::1", Names: []string{"v6"}},
		"file /etc/hosts":                   &FileSpec{Path: "/etc/hosts"},
		"known_host db (IPv4)":              &KnownHostSpec{Hosts: []string{"db"}},
	}}
	for v6, want := range map[bool][][]string{
		false: {{"db", "db.internal"}, {"sb"}},
		true:  {{"v6"}},
	} {
		got := declaredEntries(c, v6)
		slices.SortFunc(got, func(x, y []string) int { return strings.Compare(x[0], y[0]) })
		if !reflect.DeepEqual(got, want) {
			t.Errorf("IPv6 %v: %q, want %q", v6, got, want)
		}
	}
	// The names of an entry's ID, as it builds them.
	s := &HostsEntrySpec{Address: "10.0.0.2", Names: []string{"DB.Internal", "db"}}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	c.Declared = map[string]any{hostsEntryType + " " + HostsEntry.ID(s): s}
	if got := declaredEntries(c, false); !reflect.DeepEqual(got, [][]string{{"db", "db.internal"}}) {
		t.Errorf("from the ID: %q", got)
	}
}

// An untouched file, such as a template cloud-init does not render from,
// is its own restore: Create records its originals all the same.
func TestRestoreNamesOfAnUntouchedFile(t *testing.T) {
	const redhat = "## template:jinja\n{#\n  manage_etc_hosts: True\n-#}\n# The following lines are desirable for IPv4 capable hosts\n127.0.0.1 {{fqdn}} {{hostname}}\n127.0.0.1 localhost.localdomain localhost\n127.0.0.1 localhost4.localdomain4 localhost4\n\n::1 {{fqdn}} {{hostname}}\n::1 localhost.localdomain localhost\n::1 localhost6.localdomain6 localhost6\n\n"
	for _, r := range []nameRule{
		hrule(t, "127.0.0.1", "localhost"),
		hrule(t, "127.0.0.1", "localhost.localdomain", "localhost"),
		hrule(t, "10.0.0.1", "localhost4"),
		hrule(t, "::1", "localhost6", "localhost"),
		hrule(t, "10.0.0.1", "db"),
	} {
		_, orig := convergeNames([]byte(redhat), r)
		if got := restoreNames([]byte(redhat), r, orig); string(got) != redhat {
			t.Errorf("%q: %q", r.Want, got)
		}
	}
}

func TestTemplateManaged(t *testing.T) {
	dir := t.TempDir()
	template := filepath.Join(dir, "hosts.debian.tmpl")
	if err := os.WriteFile(template, []byte("127.0.0.1 localhost\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "combined-cloud-config.json")
	for _, tc := range []struct {
		config   string // "" for no config
		template string
		want     bool
		err      string
	}{
		{config: `{"manage_etc_hosts": true}`, template: template, want: true},
		{config: `{"manage_etc_hosts": "True"}`, template: template, want: true},
		{config: `{"manage_etc_hosts": "yes"}`, template: template, want: true},
		{config: `{"manage_etc_hosts": "template"}`, template: template, want: true},
		{config: `{"manage_etc_hosts": " Template "}`, template: template, want: true},
		{config: `{"manage_etc_hosts": 1}`, template: template, want: true},
		{config: `{"manage_etc_hosts": "localhost"}`, template: template},
		{config: `{"manage_etc_hosts": false}`, template: template},
		{config: `{"manage_etc_hosts": null}`, template: template},
		{config: `{"manage_etc_hosts": 1.0}`, template: template},
		{config: `{}`, template: template},
		{template: template},
		{config: `{"manage_etc_hosts": true}`, template: filepath.Join(dir, "hosts.redhat.tmpl")},
		{config: `{"manage_etc_hosts": true}`, template: ""},
		{config: `{"manage_etc_hosts": true`, template: template, err: cfg + ": unexpected EOF"},
	} {
		os.Remove(cfg)
		if tc.config != "" {
			if err := os.WriteFile(cfg, []byte(tc.config), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		got, err := templateManaged(cfg, tc.template)
		switch {
		case tc.err != "":
			if err == nil || err.Error() != tc.err {
				t.Errorf("%s: err = %v, want %q", tc.config, err, tc.err)
			}
		case err != nil:
			t.Errorf("%s %s: %v", tc.config, tc.template, err)
		case got != tc.want:
			t.Errorf("%s %s: %v, want %v", tc.config, tc.template, got, tc.want)
		}
	}
}

func TestHostsFiles(t *testing.T) {
	for family, template := range map[string]string{
		"debian": "/etc/cloud/templates/hosts.debian.tmpl",
		"rhel":   "/etc/cloud/templates/hosts.redhat.tmpl",
		"":       "",
	} {
		got := hostsFiles(family)
		if got[0] != "/etc/hosts" {
			t.Errorf("%q: %q", family, got)
		}
		if template != "" && !slices.Contains(got, template) {
			t.Errorf("%q: %q lacks %s", family, got, template)
		}
		if template == "" && slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, "cloud") }) {
			t.Errorf("%q: %q", family, got)
		}
	}
}

func TestHostsEntryDesiredLine(t *testing.T) {
	r := hrule(t, "0:0:0:0:0:0:0:1", "Localhost", "ip6-localhost", "localhost")
	if r.Want != "::1 Localhost ip6-localhost" || !r.IPv6 {
		t.Fatalf("%+v", r)
	}
	if !means("::1\tLocalhost   ip6-localhost # comment", r) || means("::1 localhost ip6-localhost", r) || means("::1 ip6-localhost Localhost", r) {
		t.Fatal("means")
	}
}

// origText shows originals in test failures.
func origText(orig []origLine) string {
	var b strings.Builder
	for _, o := range orig {
		fmt.Fprintf(&b, "%d:%q after %q; ", o.Index, o.Text, o.Prev)
	}
	return b.String()
}

// Random files of lines that hold the names in every way: converging twice
// equals once, restoring after converging gives the file back, and
// restoring twice equals once.
func TestConvergeAndRestoreNamesRandom(t *testing.T) {
	pool := []string{
		"a", "# c", "", "  ", "10.0.0.1 db", "10.0.0.2 x db", "10.0.0.3 db x # c",
		"10.0.0.4 DB", "fd00::1 db", "10.0.0.9 db.tend.test db", "10.0.0.9\tdb.tend.test", "\t10.0.0.6\tx\tdb",
		"10.0.0.7 y", "10.0.0.2 x", "10.0.0.9 db db.tend.test", "nodb", "10.1 db",
		"::ffff:10.0.0.8 db", "::ffff:10.0.0.8 x db",
	}
	rules := []nameRule{
		hrule(t, "10.0.0.9", "db.tend.test", "db"),
		hrule(t, "10.0.0.9", "db"),
		hrule(t, "10.0.0.1", "db"),
		hrule(t, "fd00::1", "db"),
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		var b strings.Builder
		for range rng.IntN(8) {
			b.WriteString(pool[rng.IntN(len(pool))])
			if rng.IntN(10) == 0 {
				b.WriteString("\r")
			}
			b.WriteString("\n")
		}
		in := b.String()
		r := rules[rng.IntN(len(rules))]
		out, orig := convergeNames([]byte(in), r)
		if again, _ := convergeNames(out, r); string(again) != string(out) {
			t.Fatalf("%q in %q: converging twice: %q, then %q", r.Want, in, out, again)
		}
		restored := restoreNames(out, r, orig)
		if string(restored) != in {
			t.Fatalf("%q in %q: converged %q, restored %q", r.Want, in, out, restored)
		}
		if again := restoreNames(restored, r, orig); string(again) != string(restored) {
			t.Fatalf("%q in %q: restoring twice: %q", r.Want, in, again)
		}
	}
}
