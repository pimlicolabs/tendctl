package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

type roleSpec struct {
	Name     string           `hcl:"name" json:"name" doc:"The role's name. Another name is another role: tend creates that one and removes this one."`
	Password *provider.Secret `hcl:"password,optional" json:"password,omitempty" doc:"The password, or one in the form PostgreSQL stores (SCRAM-SHA-256$... or md5...). The server gets only a SCRAM-SHA-256 verifier of it, so it cannot reach the server's log, and plans show a digest. A password changed by hand is found and put back. Omit it to leave the role's password alone; a new role then has none."`
	Login    *bool            `hcl:"login,optional" json:"login,omitempty" doc:"Whether one can log in as the role, true by default. Set it to false for a role that only groups others."`

	Superuser   *bool `hcl:"superuser,optional" json:"superuser,omitempty" doc:"Whether the role passes every permission check. Omit it to leave it as it is; a new role is none."`
	CreateDB    *bool `hcl:"createdb,optional" json:"createdb,omitempty" doc:"Whether the role can create databases. Omit it to leave it as it is; a new role cannot."`
	CreateRole  *bool `hcl:"createrole,optional" json:"createrole,omitempty" doc:"Whether the role can create, change and drop other roles. Omit it to leave it as it is; a new role cannot."`
	Replication *bool `hcl:"replication,optional" json:"replication,omitempty" doc:"Whether the role can start streaming replication and take base backups. Omit it to leave it as it is; a new role cannot."`

	// MemberOf has no omitempty: null (not managed) and [] (none) differ.
	MemberOf []string `hcl:"member_of,optional" json:"member_of" doc:"All the roles this one is a member of: it joins these and leaves the others. Omit it to leave an existing role's memberships alone; [] leaves them all. Each must exist: refer to its postgres_role, as postgres_role.readers.name, so it is created first."`
	Port     *int     `hcl:"port,optional" json:"port,omitempty" doc:"The port of the server, which is found through its local socket. 5432 by default."`
}

func (s *roleSpec) Normalize() error {
	if err := checkName("name", s.Name); err != nil {
		return err
	}
	if s.Password != nil && (*s.Password == "" || strings.ContainsRune(string(*s.Password), 0)) {
		return errors.New("password cannot be empty or hold a NUL character: omit it for a role without one")
	}
	if s.Login == nil {
		s.Login = new(true)
	}
	if err := checkPort(&s.Port); err != nil {
		return err
	}
	for _, r := range s.MemberOf {
		if err := checkName("member_of", r); err != nil {
			return err
		}
	}
	if slices.Contains(s.MemberOf, s.Name) {
		return errors.New("member_of: a role cannot be a member of itself")
	}
	slices.Sort(s.MemberOf)
	s.MemberOf = slices.Compact(s.MemberOf)
	return nil
}

// roleObserved holds the attributes the spec manages: the others are nil.
type roleObserved struct {
	// Password is a digest: of the spec's password when that is the role's,
	// and otherwise of what the server stores.
	Password    string `json:"password,omitempty"`
	Login       bool   `json:"login"`
	Superuser   *bool  `json:"superuser,omitempty"`
	CreateDB    *bool  `json:"createdb,omitempty"`
	CreateRole  *bool  `json:"createrole,omitempty"`
	Replication *bool  `json:"replication,omitempty"`
	// MemberOf is nil when it is not managed, and [] when there is none.
	MemberOf []string `json:"member_of,omitzero"`
}

type role struct{}

// Role is the postgres_role type.
var Role = resource.Define[roleSpec, roleObserved, struct{}](
	"postgres_role",
	"A role, that is a user or a group, of a PostgreSQL server on the host. tend reaches the server as the user postgres through its local socket. While none runs there, the role counts as absent, so one apply can install the server and create the role: list its service in depends_on. A role that still owns something, or has privileges on it, is not removed: the plan fails and names what that is. What it has in a postgres_database that leaves with it goes along.",
	false,
	role{},
)

// DeleteLast: a role is not dropped while it owns a database, which can leave
// in the same apply or get another owner in it.
func (role) DeleteLast() {}

func (role) ID(s *roleSpec) string { return serverID(s.Name, *s.Port) }

func (role) Read(c *resource.Ctx, s *roleSpec) (o roleObserved, exists bool, err error) {
	var live struct {
		Login, Superuser, CreateDB, CreateRole, Replication bool

		Password string
		MemberOf []string `json:"member_of"`
	}
	exists, err = query(c, *s.Port, "postgres", fmt.Sprintf(`
select json_build_object(
  'login', rolcanlogin, 'superuser', rolsuper, 'createdb', rolcreatedb,
  'createrole', rolcreaterole, 'replication', rolreplication,
  'password', coalesce(rolpassword, ''),
  'member_of', (select coalesce(json_agg(distinct g.rolname::text), '[]')
    from pg_auth_members m join pg_roles g on g.oid = m.roleid where m.member = a.oid))
from pg_authid a where rolname = %s;`, literal(s.Name)), &live)
	if errors.Is(err, errNoServer) {
		c.Unseen, c.Unmet.Now = true, errNoServer.Error() // the same apply can start it
		return o, false, nil
	}
	if err != nil || !exists {
		return o, false, err
	}
	o.Login = live.Login
	managed := func(want *bool, is bool) *bool {
		if want == nil {
			return nil
		}
		return &is
	}
	o.Superuser = managed(s.Superuser, live.Superuser)
	o.CreateDB = managed(s.CreateDB, live.CreateDB)
	o.CreateRole = managed(s.CreateRole, live.CreateRole)
	o.Replication = managed(s.Replication, live.Replication)
	if s.MemberOf != nil {
		slices.Sort(live.MemberOf)
		o.MemberOf = live.MemberOf
	}
	switch {
	case s.Password == nil || live.Password == "":
	case s.Password.Kept():
		o.Password = string(*s.Password)
	case matches(live.Password, s.Name, string(*s.Password)):
		o.Password, err = provider.Digest(c, string(*s.Password))
	default:
		o.Password, err = provider.Digest(c, live.Password)
	}
	return o, true, err
}

func (role) Desired(c *resource.Ctx, s *roleSpec) (o roleObserved, err error) {
	o = roleObserved{
		Login: *s.Login, Superuser: s.Superuser, CreateDB: s.CreateDB,
		CreateRole: s.CreateRole, Replication: s.Replication, MemberOf: s.MemberOf,
	}
	if s.Password != nil {
		o.Password, err = provider.Digest(c, string(*s.Password))
	}
	return o, err
}

func (t role) Create(c *resource.Ctx, s *roleSpec, existing *roleObserved) (struct{}, error) {
	if existing != nil {
		return struct{}{}, t.Update(c, s, *existing, struct{}{})
	}
	return struct{}{}, t.converge(c, s, "create", roleObserved{})
}

func (t role) Update(c *resource.Ctx, s *roleSpec, current roleObserved, _ struct{}) error {
	return t.converge(c, s, "alter", current)
}

// converge creates or alters the role, in one transaction, so that it is as s
// wants it where that differs from current.
func (t role) converge(c *resource.Ctx, s *roleSpec, verb string, current roleObserved) error {
	want, err := t.Desired(c, s)
	if err != nil {
		return err
	}
	var options []string
	option := func(name string, is, want *bool) {
		switch {
		case want == nil || is != nil && *is == *want:
		case *want:
			options = append(options, name)
		default:
			options = append(options, "no"+name)
		}
	}
	option("login", &current.Login, &want.Login)
	option("superuser", current.Superuser, want.Superuser)
	option("createdb", current.CreateDB, want.CreateDB)
	option("createrole", current.CreateRole, want.CreateRole)
	option("replication", current.Replication, want.Replication)
	if want.Password != current.Password && s.Password != nil {
		verifier, err := newVerifier(string(*s.Password))
		if err != nil {
			return err
		}
		options = append(options, "password "+literal(verifier))
	}
	script := []string{"begin;"}
	if verb == "create" || len(options) > 0 {
		script = append(script, fmt.Sprintf("%s role %s %s;", verb, ident(s.Name), strings.Join(options, " ")))
	}
	if want.MemberOf != nil {
		var leave []string
		for _, g := range current.MemberOf {
			if !slices.Contains(want.MemberOf, g) {
				leave = append(leave, g)
			}
		}
		revokes, err := t.revokes(c, s, leave)
		if err != nil {
			return err
		}
		script = append(script, revokes...)
		for _, g := range want.MemberOf {
			if !slices.Contains(current.MemberOf, g) {
				script = append(script, fmt.Sprintf("grant %s to %s;", ident(g), ident(s.Name)))
			}
		}
	}
	_, err = psql(c, *s.Port, "postgres", strings.Join(append(script, "commit;"), "\n"))
	return err
}

// revokes returns the statements that end the role's memberships of groups.
// Since PostgreSQL 16 a membership is there once for each role that granted
// it, and a revoke ends only the one of the grantor it names.
func (role) revokes(c *resource.Ctx, s *roleSpec, groups []string) ([]string, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	list := make([]string, len(groups))
	for i, g := range groups {
		list[i] = literal(g)
	}
	var out []string
	_, err := query(c, *s.Port, "postgres", fmt.Sprintf(`
select coalesce(json_agg(format('revoke %%I from %%I', g.rolname, u.rolname) ||
  case when current_setting('server_version_num')::int >= 160000
    then format(' granted by %%I', by.rolname) else '' end || ' cascade;'), '[]')
from pg_auth_members m
  join pg_roles g on g.oid = m.roleid
  join pg_roles u on u.oid = m.member
  left join pg_roles by on by.oid = m.grantor
where u.rolname = %s and g.rolname in (%s);`, literal(s.Name), strings.Join(list, ", ")), &out)
	return out, err
}

func (role) Delete(c *resource.Ctx, s *roleSpec, _ struct{}) error {
	// Nothing orders a role that has something in a database without being its
	// owner in the config. The plan deletes that too: it goes first.
	for _, db := range *leaving(c) {
		if *db.Port != *s.Port {
			continue
		}
		var has bool
		if _, err := query(c, *s.Port, "postgres", fmt.Sprintf(`
select to_json(true) from pg_shdepend d
  join pg_database b on b.oid = d.dbid or d.classid = 'pg_database'::regclass and b.oid = d.objid
where d.refclassid = 'pg_authid'::regclass and b.datname = %s
  and d.refobjid = (select oid from pg_authid where rolname = %s) limit 1;`, literal(db.Name), literal(s.Name)), &has); err != nil && !errors.Is(err, errNoServer) {
			return err
		}
		if has {
			if err := (database{}).Delete(c, db, struct{}{}); err != nil {
				return err
			}
		}
	}
	return drop(c, *s.Port, "role", s.Name)
}

// held is what keeps PostgreSQL from dropping a role, in one database or, with
// Database "", in the whole server.
type held struct {
	Database string
	Open     bool // one can connect to it
	Count    int
}

// CheckRemovals finds what the roles own or have privileges on: PostgreSQL
// does not drop such a role, and tend does not decide what becomes of that.
func (t role) CheckRemovals(c *resource.Ctx, specs []*roleSpec) ([]resource.RemovalCheck, error) {
	out := make([]resource.RemovalCheck, len(specs))
	for i, s := range specs {
		names, err := t.holds(c, s)
		if len(names) > 0 {
			out[i] = resource.RemovalCheck{OrForget: true, Problem: fmt.Sprintf(
				"PostgreSQL does not drop the role %s while there is\n  %s\nIn each of these databases, give what it owns to another role with\n  REASSIGN OWNED BY %s TO <role>;\nand then take its privileges away with\n  DROP OWNED BY %[3]s;",
				s.Name, strings.Join(names, "\n  "), ident(s.Name))}
		}
		if out[i], err = checkServer(out[i], err, "role "+s.Name, *s.Port); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// holds lists what keeps the role from being dropped.
func (role) holds(c *resource.Ctx, s *roleSpec) ([]string, error) {
	// Rows of the role's own memberships go with it, and so does what it has
	// in, or on, a database that the same plan deletes. One that the plan
	// gives to another role is not the role's by then.
	var gone []string
	for _, db := range *leaving(c) {
		if *db.Port == *s.Port {
			gone = append(gone, literal(db.Name))
		}
	}
	var owned []string
	if _, err := query(c, *s.Port, "postgres", fmt.Sprintf(`
select coalesce(json_agg(datname::text), '[]') from pg_database
where datdba = (select oid from pg_authid where rolname = %s);`, literal(s.Name)), &owned); err != nil {
		return nil, err
	}
	var given []string
	for _, name := range owned {
		if owner := *resource.RunValue[string](c, ownerKey(&databaseSpec{Name: name, Port: s.Port})); owner != "" && owner != s.Name {
			given = append(given, literal(name))
		}
	}
	where := fmt.Sprintf(`d.refclassid = 'pg_authid'::regclass
  and d.refobjid = (select oid from pg_authid where rolname = %s)
  and not exists (select from pg_database gone where gone.datname::text = any(array[%s]::text[])
    and (d.dbid = gone.oid or d.classid = 'pg_database'::regclass and d.objid = gone.oid))
  and not exists (select from pg_database given where given.datname::text = any(array[%s]::text[])
    and d.deptype = 'o' and d.classid = 'pg_database'::regclass and d.objid = given.oid)`,
		literal(s.Name), strings.Join(gone, ", "), strings.Join(given, ", "))
	var held []held
	if _, err := query(c, *s.Port, "postgres", `
select coalesce(json_agg(h order by h.database), '[]') from (
  select coalesce(b.datname::text, '') as database, coalesce(b.datallowconn, true) as open, count(*) as count
  from pg_shdepend d left join pg_database b on b.oid = d.dbid
  where `+where+` group by 1, 2) h;`, &held); err != nil {
		return nil, err
	}
	const most = 5
	var out []string
	for _, h := range held {
		database, in, dbid := h.Database, " in the database "+h.Database, "(select oid from pg_database where datname = current_database())"
		if h.Database == "" {
			database, in, dbid = "postgres", "", "0"
		}
		var names []string
		if h.Open {
			if _, err := query(c, *s.Port, database, fmt.Sprintf(`
select coalesce(json_agg(what), '[]') from (
  select case d.deptype when 'o' then '' else 'privileges on ' end ||
    pg_describe_object(d.classid, d.objid, d.objsubid) as what
  from pg_shdepend d where %s and d.dbid = %s order by d.deptype desc, 1 limit %d) x;`, where, dbid, most), &names); err != nil {
				return nil, err
			}
		}
		for _, n := range names {
			out = append(out, n+in)
		}
		if more := h.Count - len(names); more > 0 {
			out = append(out, fmt.Sprintf("%d more%s", more, in))
		}
	}
	return out, nil
}
