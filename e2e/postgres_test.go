package e2e

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// postgresInstall is the config that installs PostgreSQL and starts it, in a
// container too, which has no systemd. Removing that leaves the server's data,
// on Debian the packages it came with, and on the RHEL family the server that the
// command started: the undo removes them.
func postgresInstall(h *host) string {
	h.t.Helper()
	if h.family == "debian" {
		h.fixture("true", aptWait+"w apt-get purge -y -q 'postgresql*' >/dev/null && rm -rf /etc/postgresql /var/lib/postgresql")
		return `
apt_package "postgresql" { name = "postgresql" }
exec "postgresql" {
  command = "pg_ctlcluster $(pg_lsclusters -h | awk '{print $1, $2}') start"
  unless  = "test -S /run/postgresql/.s.PGSQL.5432"
  irreversible = true
  depends_on = [apt_package.postgresql]
}
`
	}
	h.fixture("true", "pkill -u postgres; rm -rf /var/lib/pgsql /run/postgresql")
	return `
dnf_package "postgresql" { name = "postgresql-server" }
exec "postgresql" {
  command = <<-EOT
    install -d -o postgres -g postgres /run/postgresql
    cd / && setpriv --reuid postgres --regid postgres --init-groups sh -c '{ test -e /var/lib/pgsql/data/PG_VERSION || initdb -D /var/lib/pgsql/data; } && pg_ctl -D /var/lib/pgsql/data -l /var/lib/pgsql/log -w start' >/dev/null
  EOT
  unless  = "test -S /run/postgresql/.s.PGSQL.5432"
  irreversible = true
  depends_on = [dnf_package.postgresql]
}
`
}

// sql runs statements as the superuser and returns what they print.
func (h *host) sql(database, statements string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("cd / && setpriv --reuid postgres --regid postgres --init-groups psql -X -q -A -t -v ON_ERROR_STOP=1 -d " + database + " -c " + quote(statements)))
}

func TestPostgresRole(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const provider = "provider \"postgres\" {}\n"
		install := postgresInstall(h)
		role := func(attrs string) string {
			return "\npostgres_role \"app\" {\n  depends_on = [exec.postgresql]\n" + attrs + "\n}\n"
		}
		cfg := func(attrs string) *graph.Graph { return h.graph(provider + install + role(attrs)) }
		const secret = `it's a \ "pass" :word`

		// The server and the role, in one apply.
		app := `name = "app"
  password = ` + hclString(secret)
		p := h.apply(cfg(app))
		if got := summary(p); !strings.HasSuffix(got, " postgres_role.app:create") {
			t.Fatalf("got %s", got)
		}
		login := func(password string) error {
			return h.root("cd / && PGPASSWORD=" + quote(password) + " psql -X -h 127.0.0.1 -U app -d postgres -c 'select 1'").Run()
		}
		if h.family == "rhel" { // which trusts, or asks ident, by default
			h.sh("sed -i 's/^host.*/host all all all scram-sha-256/' /var/lib/pgsql/data/pg_hba.conf")
			h.sql("postgres", "select pg_reload_conf()")
			h.sh("sleep 1")
		}
		if err := login(secret); err != nil {
			t.Fatalf("log in with the password: %v", err)
		}
		if login("other") == nil {
			t.Fatal("any password logs in")
		}

		// The password is nowhere but in PostgreSQL.
		raw, _ := json.Marshal(p)
		if strings.Contains(string(raw), "pass") && strings.Contains(string(raw), ":word") {
			t.Errorf("the plan has the password: %s", raw)
		}
		if out, err := h.root("grep -rl ':word' /var/lib/tend /root/.cache/tend /var/log/postgresql /var/lib/pgsql/log 2>/dev/null").Output(); err == nil {
			t.Errorf("these have the password: %s", out)
		}

		// A password changed by hand is drift, and put back.
		h.sql("postgres", "alter role app password 'mine' createdb")
		p = h.plan(cfg(app))
		if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "password" || summary(p) != "postgres_role.app:update" {
			t.Fatalf("after a change by hand: %+v", p)
		}
		h.apply(cfg(app))
		if err := login(secret); err != nil {
			t.Fatalf("log in with the password put back: %v", err)
		}
		if got := h.sql("postgres", "select rolcreatedb from pg_roles where rolname = 'app'"); got != "t" {
			t.Errorf("an attribute the config does not have was changed")
		}
		ignoring := app + "\n  lifecycle {\n    ignore_changes = [\"password\"]\n  }"
		h.apply(cfg(ignoring))
		h.sql("postgres", "set password_encryption = 'scram-sha-256'; alter role app password 'mine'")
		h.apply(cfg(ignoring + "\n  createdb = false"))
		if err := login("mine"); err != nil {
			t.Errorf("an ignored password was changed: %v", err)
		}

		// Memberships, one of them granted by another role.
		h.sql("postgres", `create role "read ""ers"""; create role writers; create role boss superuser; set role boss; grant writers to app`)
		h.apply(cfg(app + "\n  member_of = [\"read \\\"ers\\\"\"]\n  login = false"))
		if got := h.sql("postgres", "select g.rolname from pg_auth_members m join pg_roles g on g.oid = m.roleid join pg_roles u on u.oid = m.member where u.rolname = 'app'"); got != `read "ers"` {
			t.Errorf("member of %q", got)
		}
		h.apply(cfg(app + "\n  member_of = []"))
		if err := login(secret); err != nil {
			t.Errorf("log in again: %v", err)
		}

		// One that was there is adopted, and needs a decision.
		boss := "postgres_role \"boss\" {\n  name = \"boss\"\n  login = false\n  superuser = true\n}\n"
		if got := summary(h.apply(h.graph(provider + install + role(app) + boss))); got != "postgres_role.boss:create(adopt)" {
			t.Errorf("got %s", got)
		}
		h.undecided(h.graph(provider+install+role(app)), "postgres_role.boss")
		h.apply(h.graph(provider + install + role(app) + removed("postgres_role.boss", "forget")))
		if got := h.sql("postgres", "select count(*) from pg_roles where rolname = 'boss'"); got != "1" {
			t.Errorf("a forgotten role was dropped")
		}

		// A role that owns something stays, and the plan says what that is.
		h.sql("postgres", "create database appdb owner app")
		h.sql("appdb", "create table users (id int); alter table users owner to app; create table audit (id int); grant select on audit to app")
		p = h.undecided(h.graph(install), "postgres_role.app")
		for _, want := range []string{"database appdb", "table public.users in the database appdb", "privileges on table public.audit in the database appdb", "REASSIGN OWNED BY \"app\""} {
			if !strings.Contains(p.Problems[0].Message, want) {
				t.Errorf("the problem does not say %q: %s", want, p.Problems[0].Message)
			}
		}
		h.sql("postgres", "drop database appdb")

		// The statements that it shows have a sensitive name in SQL's quotes.
		h.apply(h.graph(provider + install + role(app) + `
postgres_role "odd" {
  name       = sensitive("odd \"hunter2\"")
  depends_on = [exec.postgresql]
}
`))
		h.sql("postgres", `create database odddb owner "odd ""hunter2"""`)
		out, err := h.tend(h.config(provider+install+role(app)), "plan", "--provider", "postgres="+providers["postgres"].Dir)
		if err == nil || !strings.Contains(out, `REASSIGN OWNED BY "(sensitive)"`) || strings.Contains(out, "hunter2") {
			t.Errorf("a role with a sensitive name: %v: %s", err, out)
		}
		h.sql("postgres", "drop database odddb")
		if got := summary(h.apply(cfg(app))); got != "postgres_role.odd:delete" {
			t.Errorf("got %s", got)
		}

		// Another name is another role.
		if got := summary(h.apply(cfg(strings.Replace(app, `"app"`, `"app2"`, 1)))); got != "postgres_role.app:replace" {
			t.Errorf("got %s", got)
		}
		if got := h.sql("postgres", "select string_agg(rolname, ' ') from pg_roles where rolname like 'app%'"); got != "app2" {
			t.Errorf("roles after the replace: %s", got)
		}

		// The role goes together with its provider's block, and then so does
		// the binary that the host kept for that.
		if got := h.sh("ls /var/lib/tend/providers | wc -l"); strings.TrimSpace(got) != "1" {
			t.Errorf("%s providers are kept", got)
		}
		if got := summary(h.apply(h.graph(install))); got != "postgres_role.app:delete" {
			t.Errorf("got %s", got)
		}
		if got := h.sql("postgres", "select count(*) from pg_roles where rolname like 'app%'"); got != "0" {
			t.Errorf("the role is still there")
		}
		if got := h.sh("ls /var/lib/tend/providers"); got != "" {
			t.Errorf("providers left: %s", got)
		}
	})
}

// databaseConfig is a config with PostgreSQL, the role app, and the databases.
func databaseConfig(install, databases string) string {
	return "provider \"postgres\" {}\n" + install + `
postgres_role "app" {
  name       = "app"
  depends_on = [exec.postgresql]
}
` + databases
}

func databaseBlock(label, attrs string) string {
	return "\npostgres_database " + hclString(label) + " {\n  depends_on = [exec.postgresql]\n" + attrs + "\n}\n"
}

func TestPostgresDatabase(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		install := postgresInstall(h)
		cfg := func(attrs string, more ...string) *graph.Graph {
			return h.graph(databaseConfig(install, databaseBlock("app", attrs)+strings.Join(more, "")))
		}
		about := func(name string) string {
			return h.sql("postgres", "select pg_get_userbyid(datdba), pg_encoding_to_char(encoding), datcollate, datctype from pg_database where datname = "+quote(name))
		}
		const own = `
  name     = "tend app"
  owner    = postgres_role.app.name`
		const full = own + `
  encoding = "UTF8"
  locale   = "C.UTF-8"`

		// The server, the role and its database, in one apply.
		if got := summary(h.apply(cfg(full))); !strings.HasSuffix(got, " postgres_role.app:create postgres_database.app:create") {
			t.Fatalf("got %s", got)
		}
		want(t, "the database", about("tend app"), "app|UTF8|C.UTF-8|C.UTF-8")
		want(t, "other names of the same", summary(h.apply(cfg(own+`
  encoding = "utf-8"
  locale   = "C.utf8"`))), "")

		// What PostgreSQL cannot change fails the plan.
		h.refused(cfg(strings.Replace(full, "UTF8", "SQL_ASCII", 1)), "the database tend app has the encoding UTF8, not SQL_ASCII")
		h.refused(cfg(strings.Replace(full, "C.UTF-8", "C", 1)), "the database tend app has the locale C.UTF-8, not C, ")

		// Another owner: in the config, by hand, and by hand where the config
		// does not say.
		other := "postgres_role \"other\" {\n  name = \"other\"\n  depends_on = [exec.postgresql]\n}\n"
		p := h.apply(cfg(strings.Replace(full, "postgres_role.app", "postgres_role.other", 1), other))
		want(t, "another owner", summary(p), "postgres_role.other:create postgres_database.app:update")
		want(t, "the database", about("tend app"), "other|UTF8|C.UTF-8|C.UTF-8")
		h.apply(cfg(full, other))
		h.sql("postgres", `alter database "tend app" owner to other`)
		p = h.apply(cfg(full, other))
		if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "owner" || summary(p) != "postgres_database.app:update" {
			t.Errorf("after a change by hand: %+v", p)
		}
		want(t, "the owner put back", about("tend app"), "app|UTF8|C.UTF-8|C.UTF-8")
		h.apply(cfg(`name = "tend app"`, other))
		h.sql("postgres", `alter database "tend app" owner to other`)
		if p := h.apply(cfg(`name = "tend app"`, other)); !p.Empty() || p.HasDrift() {
			t.Errorf("an owner the config leaves alone: %+v", p)
		}

		// A create that fails leaves nothing that the next plan would adopt.
		second := func(attrs string) *graph.Graph {
			return cfg(`name = "tend app"`, other, databaseBlock("second", "name = \"tend2\"\n"+attrs))
		}
		h.fails(second(`owner = "nobody"`), `role "nobody" does not exist`)
		h.fails(second(`encoding = "nothing"`), "nothing is not a valid encoding name")
		// psql quotes the statement, and cuts it where it likes.
		err := akApplyErr(h, second(`encoding = "no'thing"`))
		if err == nil || !strings.Contains(err.Error(), "no'thing is not a valid encoding name") || strings.Contains(err.Error(), "LINE ") {
			t.Errorf("a wrong encoding: %v", err)
		}
		want(t, "after failed creates", about("tend2"), "")
		want(t, "a database without attributes", summary(h.apply(second(""))), "postgres_database.second:create")
		want(t, "its owner", h.sql("postgres", "select pg_get_userbyid(datdba) from pg_database where datname = 'tend2'"), "postgres")

		// One that was there is taken over as it is, and needs a decision.
		h.sql("postgres", "create database legacy template template0 encoding 'LATIN1' lc_collate 'C' lc_ctype 'C'")
		legacy := func(attrs string) string {
			return databaseConfig(install, databaseBlock("legacy", "name = \"legacy\"\n"+attrs))
		}
		none := h.graph(databaseConfig(install, ""))
		h.refused(h.graph(legacy(`encoding = "UTF8"`)), "the database legacy has the encoding LATIN1, not UTF8")
		p = h.apply(h.graph(legacy("owner = postgres_role.app.name\n  encoding = \"latin1\"\n  locale = \"C\"") + removed("postgres_database.app", "delete")))
		if got := summary(p); !strings.Contains(got, "postgres_database.legacy:create(adopt)") {
			t.Errorf("got %s", got)
		}
		want(t, "the adopted one", about("legacy"), "app|LATIN1|C|C")
		h.undecided(none, "postgres_database.legacy")
		h.apply(h.graph(legacy("")))
		h.sql("postgres", "alter database legacy owner to postgres")
		h.apply(h.graph(databaseConfig(install, "") + removed("postgres_database.legacy", "forget")))
		want(t, "a forgotten one", about("legacy"), "postgres|LATIN1|C|C")
		h.apply(h.graph(legacy("")))
		want(t, "one to delete", summary(h.apply(h.graph(databaseConfig(install, "")+removed("postgres_database.legacy", "delete")))), "postgres_database.legacy:delete")
		h.sql("postgres", "create database legacy template template0 encoding 'LATIN1' lc_collate 'C' lc_ctype 'C'")

		// An import makes it tend's own.
		provider := "postgres=" + providers["postgres"].Dir
		if out, err := h.tend(h.config(legacy("")), "import", "postgres_database.legacy", "--provider", provider); err != nil || out != "postgres_database.legacy: the next apply takes it over\n" {
			t.Fatalf("import: %v: %s", err, out)
		}
		want(t, "an imported one", summary(h.apply(h.graph(legacy("")))), "postgres_database.legacy:create(import)")
		want(t, "its removal", summary(h.apply(none)), "postgres_database.legacy:delete")
		want(t, "databases left", h.sql("postgres", "select string_agg(datname, ' ') from pg_database where datname like 'tend%' or datname = 'legacy'"), "")
	})
}

func TestPostgresDatabaseRemoval(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		install := postgresInstall(h)
		cfg := func(name, more string) *graph.Graph {
			return h.graph(databaseConfig(install, databaseBlock("app", "name = "+hclString(name)+"\n  owner = postgres_role.app.name\n"+more)))
		}
		there := func() string {
			return h.sql("postgres", "select coalesce(string_agg(datname, ' ' order by datname), '') from pg_database where datname like 'tend%'")
		}
		roleOnly := databaseConfig(install, "")
		create := func(name string) { h.apply(cfg(name, "")) }
		fill := func(name string) {
			h.sql(name, "create schema s; create table s.users (id int); alter table s.users owner to app")
		}

		// An empty one is dropped, together with the role that owns it.
		create("tend1")
		want(t, "an empty database and its role", summary(h.apply(h.graph(install))), "postgres_database.app:delete postgres_role.app:delete")
		want(t, "what is left", there(), "")

		// One with a table needs a decision, with its role and without.
		create("tend1")
		fill("tend1")
		for _, g := range []*graph.Graph{h.graph(roleOnly), h.graph(install)} {
			p := h.undecided(g, "postgres_database.app")
			if got := p.Problems[0].Message; !strings.Contains(got, "The database tend1 holds 1 table (s.users), which deleting it loses for good") {
				t.Errorf("got %s", got)
			}
		}
		// A database that stays keeps its owner.
		forget := h.undecided(h.graph("provider \"postgres\" {}\n"+install+removed("postgres_database.app", "forget")), "postgres_role.app")
		if got := forget.Problems[0].Message; !strings.Contains(got, "table s.users in the database tend1") {
			t.Errorf("got %s", got)
		}
		h.apply(h.graph("provider \"postgres\" {}\n" + install + removed("postgres_database.app", "delete")))
		want(t, "what is left", there()+h.sql("postgres", "select rolname from pg_roles where rolname = 'app'"), "")

		// Another name is another database, and the old one needs the decision.
		create("tend1")
		fill("tend1")
		h.undecided(cfg("tend2", ""), "postgres_database.app")
		want(t, "another name", summary(h.apply(cfg("tend2", "lifecycle {\n    on_remove = \"forget\"\n  }"))), "postgres_database.app:replace")
		want(t, "both", there(), "tend1 tend2")
		fill("tend2")
		h.apply(cfg("tend3", "lifecycle {\n    on_remove = \"delete\"\n  }"))
		want(t, "the old one dropped", there(), "tend1 tend3")
		h.sql("postgres", "drop database tend1")
		fill("tend3") // which that on_remove decides about too, once it leaves

		// A connection stays open, and the removal says whose it is. The cd is inside
		// the parentheses: before them, bash, which is sh in the RHEL family, would
		// keep a shell in the background that holds sh's output, and ssh would not
		// return before the connection is gone.
		h.sh("(cd / && PGAPPNAME=puma setpriv --reuid postgres --regid postgres --init-groups psql -X -d tend3 -c 'select pg_sleep(600)') </dev/null >/dev/null 2>&1 &")
		h.sh("for i in $(seq 100); do cd / && setpriv --reuid postgres --regid postgres --init-groups psql -XAtc \"select 'up' from pg_stat_activity where datname = 'tend3'\" | grep -q up && exit; sleep 0.1; done; exit 1")
		h.fails(h.graph(roleOnly), "tend closes no connections, and the database tend3 has these:", "postgres on this host (puma): 1")
		want(t, "the connection and its database", h.sql("postgres", "select application_name from pg_stat_activity where datname = 'tend3'"), "puma")
		h.sql("postgres", "select pg_terminate_backend(pid) from pg_stat_activity where datname = 'tend3'")
		want(t, "without the connection", summary(h.apply(h.graph(roleOnly))), "postgres_database.app:delete")
		want(t, "what is left", there(), "")

		// One that an app moves away from goes after the app has moved.
		create("a=b")
		h.sh("(cd / && setpriv --reuid postgres --regid postgres --init-groups env PGDATABASE=a=b psql -X -c 'select pg_sleep(600)') </dev/null >/dev/null 2>&1 &")
		h.sh("for i in $(seq 100); do cd / && setpriv --reuid postgres --regid postgres --init-groups psql -XAtc \"select 'up' from pg_stat_activity where datname = 'a=b'\" | grep -q up && exit; sleep 0.1; done; exit 1")
		moved := h.graph(databaseConfig(install, databaseBlock("next", `name = "tend4"`)+`
exec "move" {
  command      = "psql -Xc \"select pg_terminate_backend(pid) from pg_stat_activity where datname = 'a=b'\""
  unless       = "! psql -XAtc \"select 1 from pg_stat_activity where datname = 'a=b'\" | grep -q 1"
  user         = "postgres"
  irreversible = true
  depends_on   = [postgres_database.next]
}
`))
		want(t, "an app that moves", summary(h.apply(moved)), "postgres_database.next:create exec.move:create postgres_database.app:delete")
		want(t, "its databases", h.sql("postgres", "select string_agg(datname, ' ') from pg_database where datname in ('a=b', 'tend4')"), "tend4")
		h.apply(h.graph(roleOnly))

		// Roles made after a database that has something of theirs leave with it,
		// though nothing orders them, and functions with the names of
		// PostgreSQL's own in a database are not run.
		bare := databaseBlock("app", "name = \"tend1\"\n  lifecycle {\n    on_remove = \"delete\"\n  }")
		reader := "postgres_role \"reader\" {\n  name = \"tendreader\"\n  depends_on = [exec.postgresql]\n}\n"
		h.apply(h.graph(databaseConfig(install, bare)))
		h.apply(h.graph(databaseConfig(install, bare+reader)))
		fill("tend1")
		h.sql("tend1", `grant usage on schema s to tendreader; alter database tend1 owner to tendreader;
create function public.format(text, name, name) returns text language plpgsql as $$ begin raise 'not the one of PostgreSQL'; end $$;
alter database tend1 set search_path = public, pg_catalog`)
		p := h.plan(h.graph(install))
		if len(p.Problems) != 0 || !strings.Contains(fmt.Sprint(p.Changes), "1 table (s.users)") {
			t.Errorf("the plan does not say what goes: %+v", p)
		}
		h.apply(h.graph(install))
		want(t, "what is left", there()+h.sql("postgres", "select count(*) from pg_roles where rolname in ('app', 'tendreader')"), "0")

		// A role gets another name, and its database that role.
		create("tend1")
		renamed := h.graph(strings.Replace(databaseConfig(install, databaseBlock("app", "name = \"tend1\"\n  owner = postgres_role.app.name")), `"app"
  depends_on`, `"app2"
  depends_on`, 1))
		want(t, "a role renamed", summary(h.apply(renamed)), "postgres_role.app:replace postgres_database.app:update")
		want(t, "its database", h.sql("postgres", "select pg_get_userbyid(datdba) from pg_database where datname = 'tend1'"), "app2")
		h.apply(h.graph(install))

		// One that someone dropped is gone already.
		create("tend1")
		h.sql("postgres", "drop database tend1")
		h.apply(h.graph(roleOnly))
	})
}

// TestPostgresPort manages a second server, on another port.
func TestPostgresPort(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		install := postgresInstall(h)
		h.apply(h.graph(install))
		const as = "cd / && PATH=$PATH:$(echo /usr/lib/postgresql/*/bin) && setpriv --reuid postgres --regid postgres --init-groups "
		h.fixture("install -d -o postgres /var/lib/tendpg && "+as+"initdb -D /var/lib/tendpg/data >/dev/null && "+
			as+"pg_ctl -D /var/lib/tendpg/data -l /var/lib/tendpg/log -o '-p 5433' -w start >/dev/null",
			as+"pg_ctl -D /var/lib/tendpg/data -m immediate stop; rm -rf /var/lib/tendpg")
		p := h.apply(h.graph("provider \"postgres\" {}\n" + install + `
postgres_role "app" {
  name = "app"
  port = 5433
}
postgres_database "app" {
  name  = "tendapp"
  owner = postgres_role.app.name
  port  = 5433
}
`))
		want(t, "the plan", summary(p), "postgres_role.app:create postgres_database.app:create")
		want(t, "the ID", p.Changes[1].ID, "tendapp on port 5433")
		count := func(port string) string {
			return strings.TrimSpace(h.sh(as + "psql -XAt -p " + port + " -c \"select count(*) from pg_database where datname = 'tendapp'\""))
		}
		want(t, "databases in the two servers", count("5432")+" "+count("5433"), "0 1")
		h.apply(h.graph(install))
		want(t, "databases after the removal", count("5433"), "0")
	})
}

// TestPostgresStopped plans and removes a role and a database while their server
// is down, and removes them once it is gone.
func TestPostgresStopped(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.absent("postgresql*")
		install := postgresInstall(h)
		cfg := func(role string) *graph.Graph {
			return h.graph("provider \"postgres\" {}\n" + role)
		}
		const role = "postgres_role \"app\" {\n  name = \"app\"\n}\n"
		const database = "postgres_database \"app\" {\n  name = \"tendapp\"\n}\n"
		h.fails(cfg(role), "no PostgreSQL server answers")
		h.fails(cfg(database), "no PostgreSQL server answers")
		h.apply(h.graph(install))
		both := h.graph("provider \"postgres\" {}\n" + install + role + database)
		h.apply(both)
		h.sh("pg_ctlcluster $(pg_lsclusters -h | awk '{print $1, $2}') stop")
		p := h.undecided(h.graph(install), "postgres_database.app", "postgres_role.app")
		for i, thing := range []string{"database tendapp", "role app"} {
			if got := p.Problems[i].Message; !strings.Contains(got, "PostgreSQL has to run to drop the "+thing) {
				t.Errorf("got %s", got)
			}
		}
		h.absent("postgresql*")
		if got := summary(h.apply(h.graph(""))); !strings.Contains(got, "postgres_database.app:delete") || !strings.Contains(got, "postgres_role.app:delete") {
			t.Errorf("without PostgreSQL: got %s", got)
		}
	})
}

// TestPostgresUnread: while the server is stopped, the plan does not say that the
// role and the database are gone. An apply that starts it finds both.
func TestPostgresUnread(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		g := h.graph(databaseConfig(postgresInstall(h), databaseBlock("app", `name = "tendapp"
  owner = postgres_role.app.name`)))
		h.apply(g)
		h.sql("tendapp", "create table kept as select 'its data' as what")
		if h.family == "debian" {
			h.sh("pg_ctlcluster $(pg_lsclusters -h | awk '{print $1, $2}') stop")
		} else {
			h.sh("cd / && setpriv --reuid postgres --regid postgres --init-groups pg_ctl -D /var/lib/pgsql/data -w stop")
		}
		h.unread(g, "no PostgreSQL server answers on the local socket", "postgres_role.app", "postgres_database.app")
		h.apply(g)
		want(t, "the table", h.sql("tendapp", "select what from kept"), "its data")
		h.sql("tendapp", "drop table kept") // or its removal needs a decision
	})
}

// TestPostgresFoundOnceItRuns: the server is down during the plan, and the same
// apply starts it. A role that was there is adopted, so it stays until the
// config decides about it, also when that happens again; one that was not there
// is tend's, and goes.
func TestPostgresFoundOnceItRuns(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.absent("postgresql*")
		install := postgresInstall(h)
		h.apply(h.graph(install))
		h.sql("postgres", "create role theirs login")
		roles := func() string {
			return h.sql("postgres", "select string_agg(rolname, ' ' order by rolname) from pg_roles where rolname in ('ours', 'theirs')")
		}
		g := h.graph("provider \"postgres\" {}\n" + install + `
postgres_role "theirs" {
  name       = "theirs"
  depends_on = [exec.postgresql]
}
postgres_role "ours" {
  name       = "ours"
  depends_on = [exec.postgresql]
}
`)
		for i, adopted := range []string{"postgres_role.theirs: theirs was there already, which the plan could not see: adopted", ""} {
			h.sh("pg_ctlcluster $(pg_lsclusters -h | awk '{print $1, $2}') stop")
			p, logs, err := h.tryApply(g)
			if err != nil {
				t.Fatal(err)
			}
			if got := summary(p); !strings.Contains(got, "postgres_role.theirs:create") || strings.Contains(got, "(adopt)") {
				t.Fatalf("%d: got %s", i, got)
			}
			var got string
			for _, l := range logs {
				if strings.Contains(l, "was there already") {
					got += l
				}
			}
			want(t, "the log", got, adopted)
			if p := h.plan(g); !p.Done() || p.HasDrift() {
				t.Fatalf("%d: not converged: %+v", i, p)
			}
			h.undecided(h.graph(install), "postgres_role.theirs")
			want(t, "the roles", roles(), "ours theirs")
		}
		h.apply(h.graph("provider \"postgres\" {}\n" + install + removed("postgres_role.theirs", "forget")))
		want(t, "the roles after the removal", roles(), "theirs")
	})
}

func hclString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}
