package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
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
			"--port=" + strconv.Itoa(port), "--dbname=" + database},
		// Not an argument: other users can read those, and a script can hold
		// a password's verifier.
		Stdin: script,
		User:  superuser,
	})
	if err == nil {
		return out, nil
	}
	if resource.CommandMissing(err) || resource.UserMissing(err) {
		return "", fmt.Errorf("%w (port %d): PostgreSQL is not installed: %w", errNoServer, port, err)
	}
	// 2: psql could not connect, or lost the connection.
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == 2 &&
		(strings.Contains(err.Error(), "No such file or directory") || strings.Contains(err.Error(), "Connection refused")) {
		return "", fmt.Errorf("%w (port %d): %w", errNoServer, port, err)
	}
	return "", err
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
