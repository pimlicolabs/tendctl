package config

import (
	"fmt"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// use is a reference in an expression to a node.
type use struct {
	in hcl.Expression
	to node
	// call is the one whose output or whole module is read, or nil.
	call *moduleCall
	// key says which instance of a for_each block, or which copy of a call, is
	// read. Nil is every one.
	key hcl.Expression
	// whole is set for an output that is read with all others.
	whole bool
}

// link finds what every node refers to, and the order that gives.
func (l *loader) link() {
	for _, s := range l.scopes {
		for _, n := range s.nodes {
			l.linkNode(s, n)
		}
	}
	if !l.diags.HasErrors() {
		l.sort()
	}
}

func (l *loader) linkNode(s *scope, n node) {
	if s.call != nil {
		// The call makes the frames that everything in its module is in.
		need(n.declaration(), s.call)
	}
	switch n := n.(type) {
	case *variable:
		if a := n.input(); a != nil {
			n.source = s.call.source
			l.uses(s.call.scope, n, a.Expr)
			n.readsEach = slices.ContainsFunc(references(a.Expr), func(r *reference) bool { return r.RootName() == "each" })
		}
	case *local:
		l.uses(s, n, n.expr)
	case *output:
		l.uses(s, n, n.value)
		if n.dependsOn != nil {
			var diags hcl.Diagnostics
			n.lists.dependsOn, diags = s.targets(n.dependsOn.Expr, false)
			l.failIn(s.path, diags...)
		}
	case *moduleCall:
		for _, name := range []string{"when", "for_each"} {
			if a, ok := n.meta[name]; ok {
				l.uses(s, n, a.Expr)
			}
		}
		var diags hcl.Diagnostics
		n.lists, diags = s.lists(n.path(), nil, n.meta)
		l.failIn(s.path, diags...)
	case *block:
		for _, expr := range n.expressions() {
			l.uses(s, n, expr)
		}
		n.lists, n.listErrs = s.lists(n.path(), n.typ, n.meta.Attributes)
		n.listErrs = append(n.listErrs, n.wrongArguments()...)
	}
}

func need(d *decl, n node) {
	if !slices.Contains(d.needs, n) {
		d.needs = append(d.needs, n)
	}
}

// uses adds what expr, an expression of n that sees the names in s, refers to. It
// reports a name that nothing declares: evaluation does not when the name is in what
// try, can or a conditional passes over.
func (l *loader) uses(s *scope, n node, expr hcl.Expression) {
	d := n.declaration()
	add := func(u use) {
		u.in = expr
		d.uses = append(d.uses, u)
		need(d, u.to)
	}
	l.failIn(s.path, checkFunctions(expr, d.source.functions, n)...)
	_, isLocal := n.(*local)
	for _, ref := range references(expr) {
		root, name := ref.RootName(), ""
		if len(ref.steps) > 0 {
			name = ref.steps[0].name
		}
		rng := ref.SourceRange()
		switch {
		case root == "var" && name == "":
			for _, other := range s.nodes {
				if v, ok := other.(*variable); ok {
					add(use{to: v})
				}
			}
		case root == "var":
			if v := s.vars[name]; v != nil {
				add(use{to: v})
			} else {
				l.failIn(s.path, errDiag(fmt.Sprintf("reference to undeclared variable %q", name), &rng))
			}
		case root == "local" && name == "":
			for _, other := range s.nodes {
				if o, ok := other.(*local); ok && other != n {
					add(use{to: o})
				}
			}
		case root == "local":
			if o := s.locals[name]; o != nil {
				add(use{to: o})
			} else {
				l.failIn(s.path, errDiag(fmt.Sprintf("reference to undeclared local %q", name), &rng))
			}
		case root == graph.ModuleType && isLocal:
			l.failIn(s.path, errDiag("locals cannot refer to the outputs of modules", &ref.rng))
		case root == graph.ModuleType:
			uses, diag := s.moduleUses(ref)
			if diag != nil {
				l.failIn(s.path, diag)
			}
			for _, u := range uses {
				add(u)
			}
		case root == "fleet":
			l.usesFleet(s, ref)
		case root == "host" || root == "each":
		case s.module.types[root] == nil:
			l.failIn(s.path, &hcl.Diagnostic{Severity: hcl.DiagError, Summary: "Unknown variable", Detail: fmt.Sprintf("There is no variable named %q.", root), Subject: ref.Traversal[0].SourceRange().Ptr()})
		case isLocal:
			l.failIn(s.path, errDiag("locals cannot refer to resources", &rng))
		case len(ref.steps) == 0 || ref.steps[0].index != nil || ref.steps[0].splat:
			// It names no resource: evaluation reports it.
		default:
			b := s.blocks[root+"."+name]
			switch {
			case b == nil:
				l.failIn(s.path, errDiag(fmt.Sprintf("reference to undeclared resource %s.%s", root, name), &rng))
			case node(b) == n:
				l.failIn(s.path, errDiag(fmt.Sprintf("%s refers to itself", d.path()), &rng))
			case len(ref.steps) > 1:
				add(use{to: b, key: ref.steps[1].index})
			default:
				add(use{to: b})
			}
		}
	}
}

// UnknownFunctions reports the calls in expr of what is not in fns, as evaluation
// does.
func UnknownFunctions(expr hcl.Expression, fns map[string]function.Function) hcl.Diagnostics {
	return checkFunctions(expr, fns, nil)
}

func checkFunctions(expr hcl.Expression, fns map[string]function.Function, owner node) hcl.Diagnostics {
	var diags hcl.Diagnostics
	hclsyntax.VisitAll(expr.(hclsyntax.Node), func(n hclsyntax.Node) hcl.Diagnostics {
		if call, ok := n.(*hclsyntax.FunctionCallExpr); ok {
			if call.Name == "ephemeral" {
				b, ok := owner.(*block)
				if !ok || !b.acceptsEphemeral(expr, call) {
					diags = append(diags, errDiag("ephemeral(expression) must be the entire stdin of an exec or the value of a statically named entry in its env map", call.Range().Ptr()))
				} else if call.ExpandFinal || len(call.Args) != 1 {
					diags = append(diags, errDiag("ephemeral takes one expression", call.Range().Ptr()))
				}
			} else if _, ok := fns[call.Name]; !ok {
				_, unknown := call.Value(&hcl.EvalContext{Functions: fns}) // looks no further than the name
				diags = append(diags, unknown...)
			}
		}
		return nil
	})
	return diags
}

// usesFleet reports a reference to fleet where there is none, and what is wrong
// with the hosts whose values it reads. What it reads comes from no node, so it
// adds no use.
func (l *loader) usesFleet(s *scope, ref *reference) {
	switch {
	case s.call != nil:
		l.failIn(s.path, errDiag("fleet cannot be used in a module: pass what it needs in from the call, such as peers = fleet.hosts", &ref.rng))
	case l.Fleet != nil:
		l.fail(l.Fleet.errorsOf(ref.steps)...)
	case !l.partial:
		l.fail(errDiag("fleet is known only in a run with a fleet file, given with -f", &ref.rng))
	}
}

// errorsOf returns what is wrong with the hosts that fleet and steps after it
// can read. Nothing is wrong with fleet.host, or there would be no config to
// load with its values.
func (f *Fleet) errorsOf(steps []step) hcl.Diagnostics {
	switch {
	case len(steps) > 0 && steps[0].name == "host":
		return nil
	case len(steps) > 1 && steps[0].name == "groups" && steps[1].name != "":
		return f.Errors[steps[1].name]
	}
	return f.Errors["all"]
}

// moduleUses returns what a reference to module reads: one output, found also
// where a copy is named before it, or all of them.
func (s *scope) moduleUses(ref *reference) ([]use, *hcl.Diagnostic) {
	fail := func(format string, args ...any) ([]use, *hcl.Diagnostic) {
		return nil, errDiag(fmt.Sprintf(format, args...), &ref.rng)
	}
	if len(ref.steps) == 0 || ref.steps[0].index != nil || ref.steps[0].splat {
		return fail("module is not a value: name a call and an output of it, such as module.caddy.service")
	}
	c := s.calls[ref.steps[0].name]
	if c == nil {
		return fail("reference to undeclared module %q", ref.steps[0].name)
	}
	all := use{to: c, call: c}
	steps := ref.steps[1:]
	if c.forEach() != nil && len(steps) > 0 {
		switch {
		case steps[0].splat:
			if _, ok := ref.splat.Source.(allCopies); !ok {
				ref.splat.Source = allCopies{ref.splat.Source}
			}
		case steps[0].index != nil:
			all.key = steps[0].index
		default:
			return fail(`%s has for_each: name a copy before the output, as in %s["key"].%s`, c.path(), c.name, steps[0].name)
		}
		steps = steps[1:]
	} else if len(steps) > 0 && steps[0].splat {
		steps = steps[1:]
	}
	uses := []use{all}
	if len(steps) > 0 && steps[0].name != "" {
		o := c.body.outputs[steps[0].name]
		if o == nil {
			msg := c.noOutput(steps[0].name)
			if c.forEach() == nil && steps[0].index != nil {
				msg += ". It has no for_each, so no key names a copy of it"
			}
			return nil, errDiag(msg, &ref.rng)
		}
		return append(uses, use{to: o, call: c, key: all.key}), nil
	}
	for _, n := range c.body.nodes {
		if o, ok := n.(*output); ok {
			uses = append(uses, use{to: o, call: c, key: all.key, whole: true})
		}
	}
	return uses, nil
}

// noOutput is the error of a reference to an output that c does not have.
func (c *moduleCall) noOutput(name string) string {
	msg := fmt.Sprintf("%s has no output %q: %s", c.path(), name, listed("its outputs are", "it has none", c.body.outputs))
	if name == "var" || name == "local" || name == graph.ModuleType || c.body.module.types[name] != nil {
		msg += ". A caller sees only the outputs of a module, not what is in it"
	}
	return msg
}

// sort fills l.order. Nodes that need each other are an error.
func (l *loader) sort() {
	const visiting, done = 1, 2
	mark := map[node]int{}
	var path []node
	var visit func(n node) bool
	visit = func(n node) bool {
		switch mark[n] {
		case done:
			return true
		case visiting:
			l.fail(cycle(append(path[slices.Index(path, n):], n)))
			return false
		}
		mark[n] = visiting
		path = append(path, n)
		for _, other := range n.declaration().needs {
			if !visit(other) {
				return false
			}
		}
		path = path[:len(path)-1]
		mark[n] = done
		l.order = append(l.order, n)
		return true
	}
	for _, s := range l.scopes {
		for _, n := range s.nodes {
			if !visit(n) {
				return
			}
		}
	}
}

// cycle is the error of nodes that each need the next one.
func cycle(path []node) *hcl.Diagnostic {
	what, names := "local reference cycle", []string{}
	for _, n := range path {
		if _, ok := n.(*local); !ok {
			what = "reference cycle"
		}
		names = append(names, n.declaration().path())
	}
	return errDiag(fmt.Sprintf("%s: %v", what, names), path[0].declaration().rng.Ptr())
}
