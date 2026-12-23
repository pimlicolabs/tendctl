package resources

import (
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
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

func TestConvergeNames(t *testing.T) {
	db := hrule(t, "10.0.0.10", "db.internal", "db")
	for _, tc := range []struct {
		name     string
		in       string
		nilInput bool
		r        nameRule
		want     string
	}{
		{name: "append", in: "127.0.0.1 localhost\n", r: db, want: "127.0.0.1 localhost\n10.0.0.10 db.internal db\n"},
		{name: "append, no final newline", in: "127.0.0.1 localhost", r: db, want: "127.0.0.1 localhost\n10.0.0.10 db.internal db\n"},
		{name: "nil", nilInput: true, r: db, want: "10.0.0.10 db.internal db\n"},
		{name: "empty", in: "", r: db, want: "10.0.0.10 db.internal db\n"},
		{name: "in place", in: "127.0.0.1 localhost\n192.168.1.10 db.internal\n::1 localhost\n", r: db,
			want: "127.0.0.1 localhost\n10.0.0.10 db.internal db\n::1 localhost\n"},
		{name: "already right", in: "127.0.0.1 localhost\n10.0.0.10 db.internal db\n", r: db,
			want: "127.0.0.1 localhost\n10.0.0.10 db.internal db\n"},
		{name: "already right, written otherwise", in: "a\n  10.0.0.10\tdb.internal   db # main\n", r: db,
			want: "a\n  10.0.0.10\tdb.internal   db # main\n"},
		{name: "IPv6 written otherwise", in: "FD00:0::10 db\n", r: hrule(t, "fd00::10", "db"), want: "FD00:0::10 db\n"},
		{name: "duplicates", in: "192.168.1.10  db.internal\n192.168.1.10  db   # duplicate IP, extra alias\nnohostname\n", r: db,
			want: "10.0.0.10 db.internal db\nnohostname\n"},
		{name: "a shared line loses the names, its comment kept", in: "10.0.0.12 x db # shared\nb\n", r: db,
			want: "10.0.0.12 x # shared\nb\n10.0.0.10 db.internal db\n"},
		{name: "a shared line before the entry's", in: "10.0.0.12 x db\n10.0.0.11 db\n", r: db,
			want: "10.0.0.12 x\n10.0.0.10 db.internal db\n"},
		{name: "the other version untouched", in: "fd00::10 db\n", r: db, want: "fd00::10 db\n10.0.0.10 db.internal db\n"},
		{name: "IPv4-mapped lines are IPv4's", in: "::ffff:10.0.0.99 db\n::ffff:10.0.0.98 x db.internal\n", r: db,
			want: "10.0.0.10 db.internal db\n::ffff:10.0.0.98 x\n"},
		{name: "an IPv6 entry leaves IPv4-mapped lines", in: "::ffff:10.0.0.99 db\n", r: hrule(t, "fd00::10", "db"), want: "::ffff:10.0.0.99 db\nfd00::10 db\n"},
		{name: "case", in: "10.0.0.10 DB.Internal\n", r: hrule(t, "10.0.0.10", "db.internal"), want: "10.0.0.10 db.internal\n"},
		{name: "crlf", in: "a\r\n10.0.0.11 db\r\n10.0.0.12 x db\r\n", r: db, want: "a\r\n10.0.0.10 db.internal db\r\n10.0.0.12 x\r\n"},
		{name: "last line without newline replaced", in: "a\n10.0.0.11 db", r: db, want: "a\n10.0.0.10 db.internal db"},
		{name: "several lines name it", in: "a\n10.0.0.10\tDB.tend.test # legacy\n10.0.0.11 db.tend.test\n10.0.0.12 x.tend.test db.tend.test\nfd00::10 db.tend.test\n",
			r:    hrule(t, "10.0.0.20", "db.tend.test"),
			want: "a\n10.0.0.20 db.tend.test\n10.0.0.12 x.tend.test\nfd00::10 db.tend.test\n"},
		{name: "localhost on RHEL", in: "127.0.0.1   localhost localhost.localdomain localhost4 localhost4.localdomain4\n::1         localhost localhost.localdomain localhost6 localhost6.localdomain6\n",
			r:    hrule(t, "127.0.0.1", "localhost"),
			want: "127.0.0.1 localhost.localdomain localhost4 localhost4.localdomain4\n::1         localhost localhost.localdomain localhost6 localhost6.localdomain6\n127.0.0.1 localhost\n"},
		{name: "the host's own name", in: "127.0.1.1 web1 web1\n127.0.0.1 localhost\n", r: hrule(t, "127.0.1.1", "web1.example.com", "web1"),
			want: "127.0.1.1 web1.example.com web1\n127.0.0.1 localhost\n"},
		{name: "a template's Jinja", in: "## template:jinja\n{#\nmanage_etc_hosts: True\n-#}\n127.0.1.1 {{fqdn}} {{hostname}}\n127.0.0.1 localhost\n\n",
			r: db, want: "## template:jinja\n{#\nmanage_etc_hosts: True\n-#}\n127.0.1.1 {{fqdn}} {{hostname}}\n127.0.0.1 localhost\n\n10.0.0.10 db.internal db\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var in []byte
			if !tc.nilInput {
				in = []byte(tc.in)
			}
			out := convergeNames(in, tc.r)
			if string(out) != tc.want {
				t.Fatalf("converge: %q, want %q", out, tc.want)
			}
			if again := convergeNames(out, tc.r); string(again) != string(out) {
				t.Fatalf("converging twice: %q", again)
			}
			if n := len(entryLines(out, tc.r)); n != 1 {
				t.Fatalf("converged file holds the names on %d lines", n)
			}
		})
	}
}

func TestRemoveNames(t *testing.T) {
	db := hrule(t, "10.0.0.20", "db.tend.test", "db")
	for _, tc := range []struct {
		name, in, want string
	}{
		{"the entry's line", "a\n10.0.0.20 db.tend.test db\nb\n", "a\nb\n"},
		{"written otherwise by hand", "a\n  10.0.0.99\tDB db.tend.test # mine\nb\n", "a\nb\n"},
		{"the last line", "a\n10.0.0.20 db.tend.test db", "a\n"},
		{"nothing else", "10.0.0.20 db.tend.test db\n", ""},
		{"gone already", "a\nb", "a\nb"},
		{"empty", "", ""},
		{"a name others put on it stays", "10.0.0.20 db.tend.test db x # c\r\n", "10.0.0.20 x # c\r\n"},
		{"a name added to another line", "10.0.0.20 db.tend.test db\n10.0.0.30 z db\n10.0.0.31 db\n", "10.0.0.30 z\n"},
		{"the other version", "10.0.0.20 db.tend.test db\nfd00::1 db\n", "fd00::1 db\n"},
		{"foreign lines", "10.1 db\n# 10.0.0.20 db\n127.0.1.1 {{fqdn}} db\n", "10.1 db\n# 10.0.0.20 db\n127.0.1.1 {{fqdn}}\n"},
	} {
		got := removeNames([]byte(tc.in), db, nil)
		if string(got) != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		if again := removeNames(got, db, nil); string(again) != string(got) {
			t.Errorf("%s: removed twice: %q", tc.name, again)
		}
	}

	// A line that is another entry's in the config stays, and only that.
	declared := map[string]any{}
	for _, s := range []*HostsEntrySpec{{Address: "10.0.0.3", Names: []string{"x", "DB"}}, {Address: "fd00::3", Names: []string{"db"}}} {
		if err := s.Normalize(); err != nil {
			t.Fatal(err)
		}
		declared[hostsEntryType+" "+HostsEntry.ID(s)] = s
	}
	const in = "10.0.0.3 db X\n10.0.0.20 db\n10.0.0.4 x db y\n"
	if got, want := string(removeNames([]byte(in), db, declared)), "10.0.0.3 db X\n10.0.0.4 x y\n"; got != want {
		t.Errorf("beside another entry: %q, want %q", got, want)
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

// Random files of lines that hold the names in every way: converging twice
// equals once, and removing the names gives the same file before and after,
// with none of them left.
func TestConvergeAndRemoveNamesRandom(t *testing.T) {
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
		out := convergeNames([]byte(in), r)
		if again := convergeNames(out, r); string(again) != string(out) {
			t.Fatalf("%q in %q: converging twice: %q, then %q", r.Want, in, out, again)
		}
		removed := removeNames(out, r, nil)
		if want := removeNames([]byte(in), r, nil); string(removed) != string(want) || len(entryLines(removed, r)) != 0 {
			t.Fatalf("%q in %q: converged %q, removed %q, want %q", r.Want, in, out, removed, want)
		}
	}
}
