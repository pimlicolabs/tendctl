// Package fleet reads a fleet file, an inventory of hosts, and plans and
// applies the config of each of them side by side.
//
// The top-level blocks of a fleet file are `host "name" {}` and `locals {}`.
// Its expressions may refer to local.<name> and call the functions that
// configs have. A host says how it is reached, which config directories it
// gets, and the values of their variables.
//
// Hosts share nothing and have no order: each has its own connection, facts,
// graph and plan, and what goes wrong with one leaves the others going.
//
// The file can hold passwords, and values can come from the environment. So no
// diagnostic of this package shows a line of the file, or the values that an
// expression refers to: it has the file and the line in its text instead.
package fleet

import (
	"errors"
	"fmt"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
)

// Fleet is what a fleet file says.
type Fleet struct {
	// Path is the file's, as it was given.
	Path string
	// Hosts are in the file's order.
	Hosts []*Host
}

// Host is a host of a fleet file.
type Host struct {
	Name string
	// SSH is what ssh takes to reach it, and Container a running Docker
	// container. One is set, unless its environment variable is not.
	SSH, Container string
	// Dirs are its config directories, which are loaded as one config.
	Dirs []Dir
	// Values sets variables of its config, by name.
	Values map[string]Value

	fleet *Fleet
	// hidden is set when how it is reached was read from the environment.
	hidden       bool
	sshOptions   []string
	sudoPassword *string // nil without one
	// lacks says what keeps Target from reaching it, such as that ssh needs an
	// environment variable that is not set.
	lacks []string
}

// Dir is a config directory of a host.
type Dir struct {
	// Path is relative to where the fleet file's path is, such as "infra/base".
	Path string
	// From is the name of the host that names it.
	From string
}

// Value is a value that the fleet file gives a variable.
type Value struct {
	// Value has no marks. It is not wholly known when it needs an environment
	// variable that is not set.
	cty.Value
	// Range is where it is written.
	Range hcl.Range
	// From is the name of the host that sets it.
	From string
	// Env is set when some part of it was read from the environment.
	Env bool

	// unset names the environment variables it needs that are not set.
	unset []string
}

// Select returns the hosts that on names, or all without any, always in the
// file's order. Selecting no host is an error.
func (f *Fleet) Select(on []string) ([]*Host, error) {
	if len(f.Hosts) == 0 {
		return nil, fmt.Errorf("%s has no hosts", f.Path)
	}
	if len(on) == 0 {
		return f.Hosts, nil
	}
	named := map[string]bool{}
	for _, name := range on {
		named[name] = true
	}
	var hosts []*Host
	for _, h := range f.Hosts {
		if named[h.Name] {
			hosts = append(hosts, h)
			delete(named, h.Name)
		}
	}
	var errs []error
	for _, name := range on {
		if named[name] {
			errs = append(errs, fmt.Errorf("%s has no host %q", f.Path, name))
			delete(named, name)
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return hosts, nil
}
