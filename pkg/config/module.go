package config

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// moduleCall is a module block: it makes a module, or one copy of it for each key of
// its for_each.
type moduleCall struct {
	decl
	label string
	// meta holds its meta-arguments.
	meta hcl.Attributes
	// inputs are the attributes that set variables, by name.
	inputs hcl.Attributes
	// body is what the module declares.
	body  *scope
	lists lists
}

// output is an output block: a value that the caller of the module can read.
type output struct {
	decl
	label string
	value hcl.Expression
	// dependsOn are the resources that what reads it comes after, next to
	// those that the value comes from.
	dependsOn *hcl.Attribute
	lists     lists
}

var outputSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "description"},
		{Name: "value", Required: true},
		{Name: "depends_on"},
	},
}

// step is the call's part of an address.
func (c *moduleCall) step() graph.Step { return graph.Module(c.label) }

func (c *moduleCall) forEach() *hcl.Attribute { return c.meta["for_each"] }

func (l *loader) declareOutput(name string, d decl, def *hcl.Block) *output {
	d.name = name
	if d.scope.call == nil {
		d.name = "output." + name
	}
	o := &output{decl: d, label: name}
	body, diags := def.Body.Content(outputSchema)
	l.fail(diags...)
	if a, ok := body.Attributes["value"]; ok { // the error above ends the load
		o.value = a.Expr
	}
	o.dependsOn = body.Attributes["depends_on"]
	return o
}

// declareCall reads a call, and declares what is in its module.
func (l *loader) declareCall(c *moduleCall, def *hcl.Block) {
	name := c.path()
	fail := func(rng hcl.Range, format string, args ...any) {
		l.failIn(c.scope.path, errDiag(fmt.Sprintf(format, args...), &rng))
	}
	content, body, diags := def.Body.PartialContent(&hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{{Name: "source"}, {Name: "triggered_by"}, {Name: "for_each"}, {Name: "when"}, {Name: "depends_on"}, {Name: "triggers"}},
	})
	l.fail(diags...)
	c.meta = content.Attributes
	c.inputs, _ = body.JustAttributes() // its error is about blocks
	if a, ok := c.meta["triggered_by"]; ok {
		fail(a.Range, "%s", c.notTriggered(a.Name))
	}
	for _, b := range def.Body.(*hclsyntax.Body).Blocks {
		if b.Type == "lifecycle" {
			fail(b.DefRange(), "%s cannot take lifecycle: set it in the resources of the module", name)
		} else {
			fail(b.TypeRange, "Unexpected %q block: the call of a module takes none", b.Type)
		}
	}

	m := l.openModule(c)
	if m == nil {
		return
	}
	c.body = l.declareScope(m, c)
}

// checkInputs checks that c sets the variables of its module. What they are is
// known once the module is read without errors.
func (l *loader) checkInputs(c *moduleCall) {
	fail := func(rng hcl.Range, format string, args ...any) {
		l.failIn(c.scope.path, errDiag(fmt.Sprintf(format, args...), &rng))
	}
	for _, a := range inOrder(c.inputs) {
		if c.body.vars[a.Name] != nil {
			continue
		}
		if c.scope.module.triggerArgument(a.Name) {
			fail(a.NameRange, "%s", c.notTriggered(a.Name))
		} else {
			fail(a.NameRange, "%s has no variable %q: %s", c.path(), a.Name, listed("its variables are", "it has none", c.body.vars))
		}
	}
	for _, v := range slices.Sorted(maps.Keys(c.body.vars)) {
		if c.inputs[v] == nil && c.body.vars[v].byDefault == nil {
			fail(c.rng, "%s must set the variable %q, which has no default", c.path(), v)
		}
	}
}

// notTriggered says what to write instead of an argument that lists what
// triggers c.
func (c *moduleCall) notTriggered(argument string) string {
	return fmt.Sprintf("%s cannot take %s: a module has no trigger action. In what should trigger it, set triggers to an output of the module that is a resource, such as triggers = [%s.service]. For a type that names its trigger actions, the one to run comes after it: %s.service.reload", c.path(), argument, c.name, c.name)
}

// triggerArgument reports whether name is the argument of a trigger action of
// one of the types.
func (m *module) triggerArgument(name string) bool {
	for _, t := range m.types {
		if slices.ContainsFunc(t.TriggerActions(), func(a resource.TriggerAction) bool { return a.Argument == name }) {
			return true
		}
	}
	return false
}

// listed says which names there are.
func listed[T any](are, none string, names map[string]T) string {
	if len(names) == 0 {
		return none
	}
	return are + " " + strings.Join(slices.Sorted(maps.Keys(names)), ", ")
}

// openModule reads the directory that a call names, or returns nil. Every call
// of one directory gets the same module.
func (l *loader) openModule(c *moduleCall) *module {
	const example = `a literal path that starts with ./ or ../, such as "./modules/caddy"`
	a, ok := c.meta["source"]
	if !ok {
		l.failIn(c.scope.path, errDiag(fmt.Sprintf("%s needs a source: %s", c.path(), example), &c.rng))
		return nil
	}
	fail := func(format string, args ...any) *module {
		l.failIn(c.scope.path, errDiag(fmt.Sprintf(format, args...), a.Expr.Range().Ptr()))
		return nil
	}
	path, ok := literalText(a.Expr)
	if !ok || !strings.HasPrefix(path, "./") && !strings.HasPrefix(path, "../") {
		return fail("the source of a module must be %s", example)
	}
	// Where a link leads is where the module's own paths start.
	path, err := filepath.EvalSymlinks(filepath.Join(c.source.dir.path, path))
	if err != nil {
		return fail("the source of %s: %v", c.path(), err)
	}
	dir, err := openDirectory(path)
	if err != nil {
		return fail("the source of %s: %v", c.path(), err)
	}
	if len(dir.files) == 0 {
		return fail("the source of %s: %s has no *.hcl files", c.path(), path)
	}
	if way := c.wayBack(dir); way != nil {
		return fail("%s calls itself: %s", c.path(), strings.Join(way, " calls "))
	}
	m, ok := l.modules[dir.real]
	if !ok {
		if err := dir.closed(); err != nil {
			fail("the source of %s: %v", c.path(), err)
		} else {
			m = l.readModule([]*directory{dir}, moduleFunctions)
		}
		l.modules[dir.real] = m
	}
	return m
}

// literalText returns the text of a string without expressions in it.
func literalText(e hcl.Expression) (string, bool) {
	t, ok := e.(*hclsyntax.TemplateExpr)
	if !ok || !t.IsStringLiteral() {
		return "", false
	}
	v, _ := t.Value(nil)
	return v.AsString(), true
}

// wayBack returns the directories that lead from dir to itself when c calls
// it, or nil when they do not.
func (c *moduleCall) wayBack(dir *directory) []string {
	way := []string{dir.path}
	for ; c != nil; c = c.scope.call {
		way = append(way, c.source.dir.path)
		if c.source.dir.real == dir.real {
			slices.Reverse(way)
			return way
		}
	}
	return nil
}

// checkModule reports what a file of a module cannot have though a config can,
// and returns the schema to read the rest with.
func (l *loader) checkModule(m *module, f *source) *hcl.BodySchema {
	body := f.Body.(*hclsyntax.Body)
	l.fail(envCalls(body)...)
	schema := *m.schema
	for _, b := range body.Blocks {
		switch {
		case b.Type == "import" || b.Type == "removed":
			l.fail(errDiag(fmt.Sprintf("%s cannot be in a module: it is about the records of one host, so it belongs in the config that calls the module", b.Type), b.DefRange().Ptr()))
		case b.Type == "variable" && len(b.Labels) == 1 && reserved(b.Labels[0]):
			l.fail(errDiag(fmt.Sprintf("a module cannot have the variable %q: in a call this name means something else", b.Labels[0]), b.DefRange().Ptr()))
		case slices.ContainsFunc(schema.Blocks, func(s hcl.BlockHeaderSchema) bool { return s.Type == b.Type }):
		default:
			if p := l.undeclaredProvider(b.Type); p != "" {
				l.fail(errDiag(fmt.Sprintf("%s is a type of the provider %s, which this module must declare to use it: add provider %q {}", b.Type, p, p), b.DefRange().Ptr()))
				schema.Blocks = append(slices.Clone(schema.Blocks), hcl.BlockHeaderSchema{Type: b.Type, LabelNames: []string{"name"}})
			}
		}
	}
	return &schema
}

// reserved reports whether a call reads an attribute of that name itself.
func reserved(name string) bool {
	return name == "source" || name == "provider" || slices.Contains(resource.MetaArguments, name)
}

// envCalls reports the calls of env in n, a file or a template of a module.
func envCalls(n hclsyntax.Node) hcl.Diagnostics {
	return hclsyntax.VisitAll(n, func(n hclsyntax.Node) hcl.Diagnostics {
		if call, ok := n.(*hclsyntax.FunctionCallExpr); ok && call.Name == "env" {
			return hcl.Diagnostics{errDiag(noEnv, call.Range().Ptr())}
		}
		return nil
	})
}
