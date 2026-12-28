package main

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

type databaseSpec struct {
	Name     string  `hcl:"name" json:"name" doc:"The database's name. Another name is another database: tend creates that one, empty, and removes this one."`
	Owner    *string `hcl:"owner,optional" json:"owner,omitempty" doc:"The role that owns the database. It must exist: refer to its postgres_role, as postgres_role.app.name, so it is created first. A new owner gets only the database: the tables in it keep theirs. Omit it to leave the owner of an existing database alone; a new one is then owned by postgres."`
	Encoding *string `hcl:"encoding,optional" json:"encoding,omitempty" doc:"The character encoding, such as \"UTF8\". It has to fit the locale. Omit it to take a database as it is; a new one then gets the server's default. With encoding or locale set, a new database is copied from template0: it lacks what someone added to template1."`
	Locale   *string `hcl:"locale,optional" json:"locale,omitempty" doc:"The operating system's locale by which text is sorted and letters are told apart (LC_COLLATE and LC_CTYPE), such as \"en_US.UTF-8\". The host needs it before the server starts: a locale resource makes it. Omit it to take a database as it is; a new one then gets the server's default."`
	Port     *int    `hcl:"port,optional" json:"port,omitempty" doc:"The port of the server, which is found through its local socket. 5432 by default."`
}

func (s *databaseSpec) Normalize() error {
	if err := checkName("name", s.Name); err != nil {
		return err
	}
	switch s.Name {
	case "postgres", "template0", "template1":
		return fmt.Errorf("name %q: this database comes with the server, which needs it", s.Name)
	}
	for _, a := range []struct {
		name  string
		value *string
	}{{"owner", s.Owner}, {"encoding", s.Encoding}, {"locale", s.Locale}} {
		if a.value != nil {
			if err := checkName(a.name, *a.value); err != nil {
				return err
			}
		}
	}
	return checkPort(&s.Port)
}

// databaseObserved holds the attributes the spec manages: the others are
// empty. An encoding or locale that the spec writes in another way is as the
// spec has it.
type databaseObserved struct {
	Owner    string `json:"owner,omitempty"`
	Encoding string `json:"encoding,omitempty"`
	Locale   string `json:"locale,omitempty"`
}

type database struct{}

// Database is the postgres_database type.
var Database = resource.Define[databaseSpec, databaseObserved, struct{}](
	"postgres_database",
	"A database of a PostgreSQL server on the host. tend reaches the server as the user postgres through its local socket. While none runs there, the database counts as absent, so one apply can install the server and create the database: list its service in depends_on. PostgreSQL cannot change a database's encoding or locale, so the plan fails when one that is there has others. Removing it drops the database. When that holds tables or large objects, the plan fails until an on_remove says \"delete\" or \"forget\", also when tend created it. tend closes no connections: while some are open, the removal fails and says whose they are, so stop what uses the database first.",
	false,
	database{},
)

// DeleteLast: what used the database lets go of it first, such as a service that
// the same apply moves to another one.
func (database) DeleteLast() {}

func (database) ID(s *databaseSpec) string { return serverID(s.Name, *s.Port) }

func (database) Read(c *resource.Ctx, s *databaseSpec) (o databaseObserved, exists bool, err error) {
	var live struct {
		Owner, Encoding string

		SameEncoding bool `json:"same_encoding"`
		liveLocale
	}
	encoding := ""
	if s.Encoding != nil {
		encoding = *s.Encoding
	}
	// The columns of the locale differ between versions: to_jsonb has those
	// that are there.
	exists, err = query(c, *s.Port, "postgres", fmt.Sprintf(`
select json_build_object(
  'owner', pg_get_userbyid(datdba), 'encoding', pg_encoding_to_char(encoding),
  'same_encoding', encoding = pg_char_to_encoding(%s),
  'collate', datcollate, 'ctype', datctype, 'provider', to_jsonb(d)->>'datlocprovider',
  'locale', coalesce(to_jsonb(d)->>'datlocale', to_jsonb(d)->>'daticulocale'))
from pg_database d where datname = %s;`, literal(encoding), literal(s.Name)), &live)
	if errors.Is(err, errNoServer) {
		c.Unseen, c.Unmet.Now = true, errNoServer.Error() // the same apply can start it
		return o, false, nil
	}
	if err != nil || !exists {
		return o, false, err
	}
	if s.Owner != nil {
		o.Owner = live.Owner
	}
	if s.Encoding != nil {
		if o.Encoding = live.Encoding; live.SameEncoding {
			o.Encoding = *s.Encoding
		}
	}
	if s.Locale != nil {
		if o.Locale = live.name(); sameLocale(o.Locale, *s.Locale) {
			o.Locale = *s.Locale
		}
	}
	return o, true, nil
}

// liveLocale is what pg_database says about a database's locale.
type liveLocale struct {
	Collate, Ctype string
	// Provider is "c" for the operating system's locales, which are all there
	// is before PostgreSQL 15. Another one goes by Locale instead.
	Provider, Locale string
}

// name returns the locale as the attribute has it, or what no value of the
// attribute gives.
func (l liveLocale) name() string {
	switch {
	case l.Provider == "i":
		return l.Locale + " (of ICU)"
	case l.Provider == "b":
		return l.Locale + " (built into PostgreSQL)"
	case l.Collate != l.Ctype:
		return fmt.Sprintf("%s for LC_COLLATE, %s for LC_CTYPE", l.Collate, l.Ctype)
	}
	return l.Collate
}

// sameLocale reports whether a and b name one locale, as the C library sees
// it: en_US.UTF-8 is en_US.utf8, and POSIX is C.
func sameLocale(a, b string) bool {
	normal := func(s string) string {
		if s == "POSIX" {
			s = "C"
		}
		name, rest, _ := strings.Cut(s, ".")
		codeset, modifier, _ := strings.Cut(rest, "@")
		return name + "." + strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return unicode.ToLower(r)
			}
			return -1
		}, codeset) + "@" + modifier
	}
	return normal(a) == normal(b)
}

func (t database) Desired(c *resource.Ctx, s *databaseSpec) (o databaseObserved, err error) {
	for _, a := range []struct {
		to   *string
		from *string
	}{{&o.Owner, s.Owner}, {&o.Encoding, s.Encoding}, {&o.Locale, s.Locale}} {
		if a.from != nil {
			*a.to = *a.from
		}
	}
	if s.Owner != nil {
		*resource.RunValue[string](c, ownerKey(s)) = *s.Owner
	}
	if s.Encoding == nil && s.Locale == nil {
		return o, nil
	}
	live, exists, err := t.Read(c, s)
	if err == nil && exists {
		err = unchangeable(s, live, o)
	}
	return o, err
}

// ownerKey is where a run keeps the owner that the config gives the database.
func ownerKey(s *databaseSpec) string { return "postgres_database owner " + database{}.ID(s) }

// unchangeable returns why the database cannot become as wanted, or nil.
func unchangeable(s *databaseSpec, live, want databaseObserved) error {
	for _, a := range []struct{ name, live, want string }{
		{"encoding", live.Encoding, want.Encoding},
		{"locale", live.Locale, want.Locale},
	} {
		if a.live != a.want {
			return fmt.Errorf("the database %s has the %s %s, not %s, and PostgreSQL cannot change that: omit %[2]s to take the database as it is, or use another name for a new one", s.Name, a.name, a.live, a.want)
		}
	}
	return nil
}

func (t database) Create(c *resource.Ctx, s *databaseSpec, existing *databaseObserved) (struct{}, error) {
	if existing != nil {
		return struct{}{}, t.Update(c, s, *existing, struct{}{})
	}
	var version int
	if _, err := query(c, *s.Port, "postgres", "select current_setting('server_version_num');", &version); err != nil {
		return struct{}{}, err
	}
	_, err := psql(c, *s.Port, "postgres", createDatabase(s, version))
	return struct{}{}, err
}

// createDatabase returns the statement that creates the database on a server
// of version, such as 160004.
func createDatabase(s *databaseSpec, version int) string {
	sql := "create database " + ident(s.Name)
	if s.Owner != nil {
		sql += " owner " + ident(*s.Owner)
	}
	if s.Encoding != nil || s.Locale != nil {
		// PostgreSQL copies no other template to another encoding or locale:
		// what is in that could be stored or sorted by its own.
		sql += " template template0"
	}
	if s.Encoding != nil {
		sql += " encoding " + literal(*s.Encoding)
	}
	if s.Locale != nil {
		if version >= 150000 {
			sql += " locale_provider libc" // the server's own can be another
		}
		sql += fmt.Sprintf(" lc_collate %s lc_ctype %[1]s", literal(*s.Locale))
	}
	return sql + ";"
}

func (t database) Update(c *resource.Ctx, s *databaseSpec, current databaseObserved, _ struct{}) error {
	want, err := t.Desired(c, s)
	if err != nil || current.Owner == want.Owner {
		return err
	}
	_, err = psql(c, *s.Port, "postgres", fmt.Sprintf("alter database %s owner to %s;", ident(s.Name), ident(want.Owner)))
	return err
}

func (database) Delete(c *resource.Ctx, s *databaseSpec, _ struct{}) error {
	err := drop(c, *s.Port, "database", s.Name)
	if err == nil || resource.Interrupted(err) {
		return err
	}
	open, openErr := connections(c, s)
	if openErr != nil || len(open) == 0 {
		return err
	}
	return fmt.Errorf("%w\ntend closes no connections, and the database %s has these:\n  %s\nStop what holds them, and apply again", err, s.Name, strings.Join(open, "\n  "))
}

// connections says whose the open connections to the database are.
func connections(c *resource.Ctx, s *databaseSpec) ([]string, error) {
	var out []string
	// PostgreSQL itself stops an autovacuum that is in the way.
	_, err := query(c, *s.Port, "postgres", fmt.Sprintf(`
select coalesce(json_agg(format('%%s: %%s', whose, count) order by whose), '[]') from (
  select coalesce(usename::text, backend_type) || coalesce(' from ' || host(client_addr), ' on this host') ||
    coalesce(' (' || nullif(application_name, '') || ')', '') as whose, count(*) as count
  from pg_stat_activity
  where datname = %s and backend_type <> 'autovacuum worker' group by 1) x;`, literal(s.Name)), &out)
	return out, err
}

// leaving holds the databases that the plan deletes: what a role has in one of
// them goes with it. The engine checks the types in the order of their names,
// this one before postgres_role.
func leaving(c *resource.Ctx) *[]*databaseSpec {
	return resource.RunValue[[]*databaseSpec](c, "postgres_database leaving")
}

func (database) CheckRemovals(c *resource.Ctx, specs []*databaseSpec) ([]resource.RemovalCheck, error) {
	out := make([]resource.RemovalCheck, len(specs))
	for i, s := range specs {
		held, open, err := holdings(c, s)
		switch {
		case !open:
			out[i].Loses = fmt.Sprintf("The database %s can hold tables, but takes no connections to look for them", s.Name)
		case len(held) > 0:
			out[i].Loses = fmt.Sprintf("The database %s holds %s", s.Name, strings.Join(held, " and "))
			out[i].Takes = held
		}
		if out[i], err = checkServer(out[i], err, "database "+s.Name, *s.Port); err != nil {
			return nil, err
		}
	}
	*leaving(c) = specs
	return out, nil
}

// contents is what a database holds that is lost with it.
type contents struct {
	Tables int
	// Names are those of the first tables.
	Names        []string
	LargeObjects int `json:"large_objects"`
}

// holdings says what the database holds that is lost with it, such as "1 table
// (public.users)". It cannot when the database is not open to connections.
func holdings(c *resource.Ctx, s *databaseSpec) (held []string, open bool, err error) {
	// The limit of -2 marks one whose removal was cut short.
	exists, err := query(c, *s.Port, "postgres", "select to_json(datallowconn and datconnlimit <> -2) from pg_database where datname = "+literal(s.Name)+";", &open)
	if err != nil || !exists {
		return nil, true, err
	}
	if !open {
		return nil, false, nil
	}
	var in contents
	_, err = query(c, *s.Port, s.Name, `
with t as (
  select format('%I.%I', n.nspname, c.relname) as name
  from pg_class c join pg_namespace n on n.oid = c.relnamespace
  where c.relkind in ('r', 'p') and not c.relispartition
    and n.nspname !~ '^pg_' and n.nspname <> 'information_schema')
select json_build_object('tables', (select count(*) from t),
  'names', (select json_agg(name) from (select name from t order by name limit 5) first),
  'large_objects', (select count(*) from pg_largeobject_metadata));`, &in)
	return in.list(), true, err
}

func (in contents) list() []string {
	count := func(n int, what string) string {
		if n == 1 {
			return "1 " + what
		}
		return fmt.Sprintf("%d %ss", n, what)
	}
	var parts []string
	if in.Tables > 0 {
		names := strings.Join(in.Names, ", ")
		if more := in.Tables - len(in.Names); more > 0 {
			names += fmt.Sprintf(" and %d more", more)
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", count(in.Tables, "table"), names))
	}
	if in.LargeObjects > 0 {
		parts = append(parts, count(in.LargeObjects, "large object"))
	}
	return parts
}
