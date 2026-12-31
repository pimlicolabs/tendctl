// Package config loads HCL configs into a graph.
//
// A config is one or more directories of *.hcl files, loaded together into
// one graph: a shared base plus per-host or per-person directories. Top-level
// blocks are `variable "name" {}`, `locals {}`, `provider "name" {}`,
// `<resource type> "name" {}`, `module "name" {}`, `output "name" {}`,
// `import {}` and `removed {}`.
// Expressions may refer to var.<name>, local.<name>, host.<fact>,
// <type>.<name>.<attribute>, module.<name>.<output> and, in a block with
// for_each, each.key and each.value. An instance of a for_each block is
// <type>.<name>["<key>"]. A plural attribute such as names = var.tools
// stands for for_each = var.tools and name = each.key.
//
// The config of a host of a fleet file also sees what that file says of all of
// them: fleet.hosts by name, fleet.groups.<group> the same for the hosts of a
// group, and fleet.host for the one that it is applied to. Each has its name,
// groups and vars. No resource depends on another because of that.
//
// A module is a config directory that another config calls: its variables are
// set by the call, and the caller sees nothing of it but its outputs. In the
// graph its resources have the address of the call in front, such as
// module.caddy.file.caddyfile or module.site["blog"].file.vhost.
//
// Loading goes in phases, each of which needs the one before without errors:
// read the files and declare what is in them (read.go, scope.go, module.go),
// give the variables their values (variable.go), link what refers to what
// (link.go, lists.go), evaluate everything in that order (eval.go, block.go),
// and make the graph of it (graph.go, ownership.go).
//
// What a config declares is in a scope, one for each call, and what that
// evaluates to in a frame, one for each copy that for_each makes of the call.
// All declarations of all scopes are nodes of one graph. A value knows which
// resources it comes from, however far it was passed, so that a resource
// depends on those and on nothing else.
//
// A value that is sensitive has a mark (sensitive.go), which follows it wherever
// it goes. A resource that is given one says so in the graph, and no error of
// this package shows it.
package config

import (
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/zclconf/go-cty/cty"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// Options says what to load and with which inputs.
type Options struct {
	// Dirs are the directories of the config. One without *.hcl files is an
	// error (ErrNoFiles).
	Dirs []string
	// Vars sets variables; each must be declared by the config.
	Vars map[string]string
	// EnvVars sets variables from the environment (the CLI reads
	// TEND_VAR_<name>). Vars take precedence, and values for variables the
	// config does not declare are ignored.
	EnvVars map[string]string
	// Fleet is what a fleet file gives the config. Vars and EnvVars are not
	// used with it.
	Fleet *Fleet
	// Registry has the resource types that the config can use, and must be
	// set: resources.Registry() is all of tend's own. A block of a type that
	// it does not have is an error.
	Registry resource.Registry
	// Providers gives the types of a provider that the config declares:
	// provider.Releases.Types finds and downloads it. Nil means there are none to
	// declare.
	Providers func(graph.Provider) (resource.Registry, error)
	// Facts are the target host's facts. Nil means they are unknown: the
	// config is only checked, missing variables and environment variables
	// are allowed, and the returned graph is not complete.
	Facts *facts.Facts
}

// Fleet is what a fleet file gives the config of one of its hosts.
type Fleet struct {
	// Host is the host's name, for errors about Values.
	Host string
	// Values sets variables; each must be declared by the config.
	Values map[string]Input
	// Object is what expressions see as fleet, with no marks but that of what is
	// sensitive. It is an object with hosts, groups and host, and host has name,
	// groups and vars.
	Object cty.Value
	// Errors are what is wrong with the values of the hosts of each group, all
	// included. The parts of Object that they are about are not to be used: a
	// config that reads them has these errors.
	Errors map[string]hcl.Diagnostics
}

// Input is a variable's value, with no marks but that of what is sensitive, and
// where it is written.
type Input struct {
	cty.Value
	Range hcl.Range
	// Env is set when some of the value was read from the environment: that it
	// is of the wrong type is then said without any of it. The config can use
	// it as every other value, and errors about that can quote it.
	Env bool
}

// Result is a loaded config.
type Result struct {
	Graph *graph.Graph
	// Unsure has the addresses of the resources in Graph that a host can turn
	// out not to have: the config is only checked, and a when is not known.
	Unsure map[string]bool
	// Files holds the parsed sources, for printing diagnostics with context.
	// What is sensitive in their text is masked.
	Files map[string]*hcl.File
	// Variables are those of the config that is run, by name. It is nil when
	// not every one got a value, and set when only a later phase failed.
	Variables []Variable
}

// Variable is a variable and the value it got.
type Variable struct {
	Name string
	// Value has the mark of what is sensitive (IsSensitive).
	Value cty.Value
	// Range is where the value is written: that of an Input, or of the default.
	// It is empty for one that no file gives.
	Range hcl.Range
}

// loader loads one config.
type loader struct {
	Options
	// partial is set when the config is only checked: Facts is nil.
	partial bool
	parser  *hclparse.Parser
	// modules are the directories that calls name, by where they really are,
	// so that each is read once.
	modules map[string]*module
	// providers are those that the config that is run declares, by name: nil
	// until it is read. providerOf is the provider of each of their types.
	providers  map[string]*declaredProvider
	providerOf map[string]string
	root       *scope
	// scopes are the root and those of all calls, a caller before what it
	// calls.
	scopes []*scope
	// order holds every node after those it needs.
	order []node
	// variables are Result.Variables.
	variables []Variable
	// host and fleet are what expressions see under these names. Without a
	// fleet file fleet is the zero value, or unknown when only checking.
	host, fleet cty.Value
	diags       hcl.Diagnostics
	// seen has the text of each of diags, as failIn compares them.
	seen map[string]bool
	// unsure becomes Result.Unsure.
	unsure map[string]bool
}

// newLoader is the one place that makes a loader.
func newLoader(opts Options) *loader {
	return &loader{
		Options: opts, partial: opts.Facts == nil, parser: hclparse.NewParser(),
		modules: map[string]*module{}, providerOf: map[string]string{}, seen: map[string]bool{}, unsure: map[string]bool{},
	}
}

// Load parses and evaluates the config. The result is never nil. Its Graph is
// nil after an error in any phase but the last, the making of the graph, so
// look at the diagnostics before the graph. Its Files are for printing the
// diagnostics with the lines that they are about, with hcl.NewDiagnosticTextWriter.
// A diagnostic that is about no place in a file, such as a value for a variable
// that no config declares, has no Subject.
func Load(opts Options) (*Result, hcl.Diagnostics) {
	l := newLoader(opts)
	g := l.load()
	files := l.shownFiles()
	hideSource(l.diags, l.parser.Files(), files)
	return &Result{Graph: g, Unsure: l.unsure, Files: files, Variables: l.variables}, l.diags
}

// load runs the phases and returns the graph, or nil after an error in any
// but the last.
func (l *loader) load() *graph.Graph {
	for _, phase := range []func(){l.declare, l.giveVariables, l.listVariables, l.link, l.evaluate} {
		phase()
		if l.diags.HasErrors() {
			return nil
		}
	}
	return l.graph()
}

// fail reports errors, or warnings, but not what was reported before: an
// expression is evaluated for every instance, and a module declared for every
// call.
func (l *loader) fail(diags ...*hcl.Diagnostic) { l.failIn("", diags...) }

// failIn is fail for what is wrong in the module at an address, or in the config
// that is run when that is empty. A mistake in the files of a module is in every
// copy of it: what differs only in the address is reported for the first.
func (l *loader) failIn(module string, diags ...*hcl.Diagnostic) {
	for _, d := range diags {
		if d == reported {
			continue
		}
		text := d.Error()
		if same, ok := d.Extra.(sameMistake); ok {
			text = d.Subject.String() + string(same)
		}
		if module != "" {
			for _, name := range graph.Names(module) {
				text = strings.ReplaceAll(text, name, graph.ModuleType)
			}
		}
		if !l.seen[text] {
			l.seen[text] = true
			l.diags = append(l.diags, d)
		}
	}
}

// sameMistake is the Extra of an error that names the instance of something
// else, of which every instance of what has the error can name another one. It
// is what such errors have in common.
type sameMistake string

// reported stands for an error that was reported where it is: what uses
// something with an error has one too, but nothing of its own to say.
var reported = &hcl.Diagnostic{Severity: hcl.DiagError}

func errDiag(msg string, rng *hcl.Range) *hcl.Diagnostic {
	return &hcl.Diagnostic{Severity: hcl.DiagError, Summary: msg, Subject: rng}
}
