package e2e

import (
	"context"
	"encoding/json"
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
    cd / && setpriv --reuid postgres --regid postgres --init-groups sh -c 'initdb -D /var/lib/pgsql/data && pg_ctl -D /var/lib/pgsql/data -l /var/lib/pgsql/log -w start' >/dev/null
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
		for _, want := range []string{"database appdb", "table users in the database appdb", "privileges on table audit in the database appdb", "REASSIGN OWNED BY \"app\""} {
			if !strings.Contains(p.Problems[0].Message, want) {
				t.Errorf("the problem does not say %q: %s", want, p.Problems[0].Message)
			}
		}
		h.sql("postgres", "drop database appdb")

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

// TestPostgresStopped plans and removes a role while its server is down.
func TestPostgresStopped(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		h.absent("postgresql*")
		install := postgresInstall(h)
		cfg := func(role string) *graph.Graph {
			return h.graph("provider \"postgres\" {}\n" + role)
		}
		const role = "postgres_role \"app\" {\n  name = \"app\"\n}\n"
		_, err := h.target.Apply(context.Background(), cfg(role), nil, nil)
		if err == nil || !strings.Contains(err.Error(), "no PostgreSQL server answers") {
			t.Fatalf("a role without PostgreSQL: %v", err)
		}
		h.apply(h.graph(install))
		both := h.graph("provider \"postgres\" {}\n" + install + role)
		h.apply(both)
		h.sh("pg_ctlcluster $(pg_lsclusters -h | awk '{print $1, $2}') stop")
		p := h.undecided(h.graph(install), "postgres_role.app")
		if !strings.Contains(p.Problems[0].Message, "PostgreSQL has to run") {
			t.Errorf("got %s", p.Problems[0].Message)
		}
	})
}

func hclString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}
