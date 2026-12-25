// tend-postgres is tend's provider for PostgreSQL. Its types manage what is in
// a server that runs on the host; installing and configuring the server is for
// tend's own types.
package main

import (
	"github.com/pimlicolabs/tendctl/pkg/provider"
)

func main() { provider.Main("postgres", Role, Database) }
