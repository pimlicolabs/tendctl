package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

const defaultPort = 5432

// superuser is the user that PostgreSQL's packages make, who is let in through
// the local socket without a password.
const superuser = "postgres"

// errNoServer says that no PostgreSQL answers on the host: it is not installed,
// not running, or on another port.
var errNoServer = errors.New("no PostgreSQL server answers on the local socket")

// psql runs statements in a database of the server on port and returns what
// they print. A failure of one ends the script.
func psql(c *resource.Ctx, port int, database, script string) (string, error) {
	out, err := c.Output(resource.Command{
		Name: "psql",
		Args: []string{"--no-psqlrc", "--quiet", "--tuples-only", "--no-align", "--set=ON_ERROR_STOP=1",
			"--port=" + strconv.Itoa(port)},
		// As an argument, a name with "=" would be read as connection options.
		Env: []string{"PGDATABASE=" + database},
		// Not an argument: other users can read those, and a script can hold
		// a password's verifier. The search path keeps out functions that
		// someone made in the database under the names of PostgreSQL's own:
		// they would run as the superuser.
		Stdin: "set search_path = pg_catalog, pg_temp;\n" + script,
		User:  superuser,
	})
	if err == nil {
		return out, nil
	}
	if !c.ShowOutput {
		err = psqlError{err}
	}
	if notInstalled(err) {
		return "", fmt.Errorf("%w (port %d): PostgreSQL is not installed: %w", errNoServer, port, err)
	}
	// 2: psql could not connect, or lost the connection.
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == 2 &&
		(strings.Contains(resource.Printed(err), "No such file or directory") || strings.Contains(resource.Printed(err), "Connection refused")) {
		return "", fmt.Errorf("%w (port %d): %w", errNoServer, port, err)
	}
	return "", err
}

// psqlError is a failed psql's error without the part of the statement that psql
// shows, and the line that points into it. The statement is tend's and not the
// user's, and psql cuts it anywhere: also in a sensitive value, whose start tend
// then does not know for one.
type psqlError struct{ err error }

var statementPart = regexp.MustCompile(`(?m)^LINE \d+: .*\n(?: *\^\n?)?`)

func (e psqlError) Error() string {
	return strings.TrimRight(statementPart.ReplaceAllString(e.err.Error()+"\n", ""), "\n")
}
func (e psqlError) Unwrap() error { return e.err }

// notInstalled reports whether err says that the host has no PostgreSQL.
func notInstalled(err error) bool {
	return resource.CommandMissing(err) || resource.UserMissing(err)
}

// drop drops a role or a database, if it is there.
func drop(c *resource.Ctx, port int, kind, name string) error {
	_, err := psql(c, port, "postgres", fmt.Sprintf("drop %s if exists %s;", kind, ident(name)))
	if err != nil && notInstalled(err) {
		c.Logf("PostgreSQL is not installed any more: there is no %s to drop", kind)
		return nil
	}
	return err
}

// checkServer returns check, the answer about the removal of thing, unless err
// says that no server gave it: one that is stopped has to run for the removal,
// and without PostgreSQL drop has nothing to do.
func checkServer(check resource.RemovalCheck, err error, thing string, port int) (resource.RemovalCheck, error) {
	switch {
	case !errors.Is(err, errNoServer):
		return check, err
	case notInstalled(err):
		return resource.RemovalCheck{}, nil
	}
	return resource.RemovalCheck{OrForget: true, Problem: fmt.Sprintf(
		"PostgreSQL has to run to drop the %s, and none answers on port %d: start it.", thing, port)}, nil
}

// query runs a query that gives one JSON value, or no row, and decodes it
// into out. It reports whether there was a row.
func query(c *resource.Ctx, port int, database, sql string, out any) (bool, error) {
	text, err := psql(c, port, database, sql)
	if err != nil || strings.TrimSpace(text) == "" {
		return false, err
	}
	if err := json.Unmarshal([]byte(text), out); err != nil {
		return false, fmt.Errorf("read what psql printed: %w", err)
	}
	return true, nil
}

// ident quotes a name, and literal a string, for SQL. The callers have refused
// NUL, which PostgreSQL has in neither.
func ident(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// literal is an escape string: it reads the same whatever
// standard_conforming_strings is.
func literal(s string) string {
	return "E'" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(s) + "'"
}

// checkName refuses what cannot be the name of something in PostgreSQL. It
// would cut a longer one short, and tend would never find it again.
func checkName(attr, name string) error {
	switch {
	case name == "":
		return fmt.Errorf("%s cannot be empty", attr)
	case strings.ContainsRune(name, 0):
		return fmt.Errorf("%s %q: a name cannot hold a NUL character", attr, name)
	case len(name) > 63:
		return fmt.Errorf("%s %q: PostgreSQL's names have at most 63 bytes, and this has %d", attr, name, len(name))
	}
	return nil
}

// checkPort sets the default port and refuses what is none.
func checkPort(port **int) error {
	if *port == nil {
		*port = new(defaultPort)
	}
	if p := **port; p < 1 || p > 65535 {
		return fmt.Errorf("port %d: use 1 to 65535", p)
	}
	return nil
}

// serverID is the ID of something in the server on port.
func serverID(name string, port int) string {
	if port != defaultPort {
		return fmt.Sprintf("%s on port %d", name, port)
	}
	return name
}
