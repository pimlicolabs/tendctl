// Package config loads HCL configs into a graph.
//
// A config is one or more directories of *.hcl files, loaded together into
// one graph: a shared base plus per-host or per-person directories. Top-level
// blocks are `variable "name" {}`, `locals {}`, `provider "name" {}`,
// `<resource type> "name" {}`, `import {}` and `removed {}`.
// Expressions may refer to var.<name>, local.<name>, host.<fact>,
// <type>.<name>.<attribute> and, in a block with for_each, each.key and
// each.value. An instance of a for_each block is <type>.<name>["<key>"].
//
// Loading goes in phases, each of which needs the one before without errors:
// read the files and declare what is in them (read.go, scope.go), give the
// variables their values (variable.go), link what refers to what (link.go),
// evaluate everything in that order (eval.go, block.go), and make the graph of
// it (graph.go, ownership.go).
package config

import (
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/zclconf/go-cty/cty"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// Options says what to load and with which inputs.
type Options struct {
	Dirs []string
	// Vars sets variables; each must be declared by the config.
	Vars map[string]string
	// EnvVars sets variables from the environment (the CLI reads
	// TEND_VAR_<name>). Vars take precedence, and values for variables the
	// config does not declare are ignored.
	EnvVars  map[string]string
	Registry resource.Registry
	// Providers gives the types of a provider that the config declares. Nil
	// means there are none to declare.
	Providers func(name string) (resource.Registry, error)
	// Facts are the target host's facts. Nil means they are unknown: the
	// config is only checked, missing variables and environment variables
	// are allowed, and the returned graph is not complete.
	Facts *facts.Facts
}

// Result is a loaded config.
type Result struct {
	Graph *graph.Graph
	// Files holds the parsed sources, for printing diagnostics with context.
	Files map[string]*hcl.File
}

// loader loads one config.
type loader struct {
	Options
	// partial is set when the config is only checked: Facts is nil.
	partial bool
	parser  *hclparse.Parser
	// providerOf is the provider of each type that is not tend's own.
	providerOf map[string]string
	root       *scope
	// order holds every node after those it needs.
	order []node
	host  cty.Value
	diags hcl.Diagnostics
}

// Load parses and evaluates the config.
func Load(opts Options) (*Result, hcl.Diagnostics) {
	l := &loader{Options: opts, partial: opts.Facts == nil, parser: hclparse.NewParser()}
	g := l.load()
	return &Result{Graph: g, Files: l.parser.Files()}, l.diags
}

// load runs the phases and returns the graph, or nil after an error in any
// but the last.
func (l *loader) load() *graph.Graph {
	for _, phase := range []func(){l.declare, l.giveVariables, l.link, l.evaluate} {
		phase()
		if l.diags.HasErrors() {
			return nil
		}
	}
	return l.graph()
}

// fail reports errors, or warnings.
func (l *loader) fail(diags ...*hcl.Diagnostic) { l.diags = append(l.diags, diags...) }

func errDiag(msg string, rng *hcl.Range) *hcl.Diagnostic {
	return &hcl.Diagnostic{Severity: hcl.DiagError, Summary: msg, Subject: rng}
}
