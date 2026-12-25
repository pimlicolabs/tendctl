// Package fleet reads a fleet file, an inventory of hosts and groups, and plans
// and applies the config of each host side by side.
//
// The top-level blocks of a fleet file are `host "name" {}`, `hosts {}`,
// `group "name" {}` and `locals {}`. Its expressions may refer to local.<name>
// and call the functions that configs have. A hosts block makes a host for each
// element of its for_each, as a host block with the same arguments would, and
// its other expressions may refer to each.key and each.value too. A host says
// how it is reached and which groups it is in. A host and a group say which
// config directories they give, the values of their variables, and options for
// ssh. Every host is in the group all.
//
// Hosts share nothing and have no order: each has its own connection, facts,
// graph and plan, and what goes wrong with one leaves the others going. What a
// config sees of the other hosts is what the file declares: their names, groups
// and values. It has an error when it reads the values of a host that are wrong.
//
// The file can hold passwords, and values can come from the environment. So no
// diagnostic of this package shows a line of the file, but has the file and the
// line in its text instead, and none lists the variables of an expression with
// their values. What is wrong with the file, or with giving a variable its
// value, is said without a value that was read from the environment; the name of
// the variable is said. A config works with the values that it got: an error of
// its own can quote one, such as the path of a file that is missing, as it can
// without a fleet file.
package fleet

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
)

// Fleet is what a fleet file says.
type Fleet struct {
	// Path is the file's, as it was given.
	Path string
	// Hosts are in the file's order.
	Hosts []*Host

	// dir is where the paths in the file start, and those in the options of
	// ssh. Links in it are followed. It is empty for the working directory.
	dir string
	// groups are what each group gives its hosts, by name, all included.
	groups map[string]gives
}

// all is the group that every host is in.
const all = "all"

// gives is what a group or a host block gives: config directories, values for
// variables by name, and ssh options.
type gives struct {
	dirs       []Dir
	values     map[string]Value
	sshOptions sshOptions
}

// sshOptions are the arguments for ssh that one block gives, or the line for
// Host.lacks when they need an environment variable that is not set.
type sshOptions struct {
	args []string
	lack string
	// hidden is set when one is sensitive or from the environment.
	hidden bool
}

// Host is a host of a fleet file.
type Host struct {
	Name string
	// SSH is what ssh takes to reach it, and Container a running Docker
	// container. One is set, unless its environment variable is unset or empty.
	SSH, Container string
	// Groups are the groups it is in, all first, then as the file names them.
	Groups []string
	// Dirs are its config directories, which are loaded as one config: those
	// of its groups in their order, then its own, each once.
	Dirs []Dir
	// Values sets variables of its config, by name. Its own win over those of
	// its groups, and these over those of all. A variable that its groups
	// disagree on is not in it.
	Values map[string]Value

	fleet *Fleet
	// reached is what ssh or container says.
	reached Value
	// secrets are the texts about how it is reached that are not printed: what
	// is sensitive or was read from the environment. ssh quotes what it is
	// given.
	secrets []string
	// sshOptions are its own, then those of its groups. A container has none.
	// optionsHidden is set when any is hidden.
	sshOptions    []string
	optionsHidden bool
	sudoPassword  *string // nil without one
	// lacks says what keeps Target from reaching it, such as that ssh needs an
	// environment variable that is not set, with its line of the fleet file.
	lacks []string
	// conflicts says which variables its groups disagree on, and how.
	conflicts []string
}

// Dir is a config directory of a host.
type Dir struct {
	// Path is joined with the fleet file's directory, such as "infra/base".
	// Links in the path of that are followed.
	Path string
	// From is the name of the group or the host that gives it.
	From string

	info os.FileInfo // which directory it is, whatever path leads there
}

// Value is a value that the fleet file gives a variable.
type Value struct {
	// Value has no marks. It is not wholly known when it needs an environment
	// variable that is not set.
	cty.Value
	// Range is where it is written.
	Range hcl.Range
	// From is the name of the group or the host that sets it.
	From string
	// Env is set when some part of it was read, or is missing, from the
	// environment. The name of its variable is not a part of it.
	Env bool
	// Sensitive is set when some part of it must not be printed.
	Sensitive bool

	// marked is Value with the marks of what is sensitive, for configs.
	marked cty.Value
	// unset names the environment variables it needs that are not set.
	unset []string
}

// Select returns the hosts that on names, by their own name or that of a group,
// or all without any, always in the file's order. Selecting no host is an
// error.
func (f *Fleet) Select(on []string) ([]*Host, error) {
	if len(f.Hosts) == 0 {
		return nil, fmt.Errorf("%s has no hosts", f.Path)
	}
	if len(on) == 0 {
		return f.Hosts, nil
	}
	known := map[string]bool{}
	for name := range f.groups {
		known[name] = true
	}
	var hosts []*Host
	for _, h := range f.Hosts {
		known[h.Name] = true
		if slices.ContainsFunc(on, func(name string) bool { return name == h.Name || slices.Contains(h.Groups, name) }) {
			hosts = append(hosts, h)
		}
	}
	var errs []error
	for _, name := range on {
		if !known[name] {
			errs = append(errs, fmt.Errorf("%s has no host or group %q", f.Path, name))
			known[name] = true // reported
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("no host is in %s", strings.Join(on, ", "))
	}
	return hosts, nil
}
