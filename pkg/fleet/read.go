package fleet

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"

	"github.com/pimlicolabs/tendctl/pkg/config"
)

var fileSchema = &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{
	{Type: "host", LabelNames: []string{"name"}},
	{Type: "hosts"},
	{Type: "group", LabelNames: []string{"name"}},
	{Type: "locals"},
}}

// HostAttributes are the attributes of a host block, and GroupAttributes those of
// a group block. A hosts block has for_each besides those of a host block.
var (
	HostAttributes  = []string{"ssh", "container", "groups", "config", "vars", "ssh_options", "sudo_password"}
	GroupAttributes = []string{"config", "vars", "ssh_options"}
)

// details replaces those details of HCL's errors that quote what is written in
// the place of a value, by their summary: a password that lacks its quotes, or
// has a special character in them, can be there. Others quote the keys of an
// object, which can be read from the environment.
var details = map[string]string{
	"Argument definition required":          "A block on one line can hold only one argument, written as name = value.",
	"Call to unknown function":              "There is no function of that name. Text must be in quotes, and the characters ${ in it are written $${.",
	"Duplicate object key":                  "Two items of this for expression have the same key. To group the values of a key, write ... after the value.",
	"Inconsistent conditional result types": "The two results of a conditional must have types that go together, such as two texts, or objects with the same attributes.",
	"Invalid escape sequence":               `In a text, write \\ for the character \.`,
	"Invalid legacy index syntax":           "Text must be in quotes, and an index in brackets, such as local.x[0][1].",
	"Invalid template control keyword":      "For the characters %{ in a text, write %%{.",
}

// quoteNothing gives d its text of details, if it has one there.
func quoteNothing(d *hcl.Diagnostic) {
	if detail, ok := details[d.Summary]; ok {
		d.Detail = detail
	}
}

// reader reads one fleet file.
type reader struct {
	fleet *Fleet
	// ctx is what expressions see.
	ctx *hcl.EvalContext
	// about is the host that a hosts block is read for, or empty: its errors
	// name it, since all hosts of the block are written on the same lines.
	about string
	diags hcl.Diagnostics
}

// block is a host, a hosts or a group block and its attributes.
type block struct {
	*hcl.Block
	name  string // empty for a hosts block
	attrs hcl.Attributes
}

// declaration is a host or a group: a block with its name, or a hosts block with
// that of one of its hosts.
type declaration struct {
	block
	// each is what each stands for, or the zero value outside a hosts block.
	each cty.Value
}

// kind is what d declares: a host or a group.
func (d declaration) kind() string {
	if d.Type == "group" {
		return "group"
	}
	return "host"
}

// Load reads the fleet file at path. It connects to nothing. It always returns
// a Fleet; after an error it is of no use.
func Load(path string) (*Fleet, hcl.Diagnostics) {
	r := &reader{fleet: &Fleet{Path: path, groups: map[string]gives{all: {}}}}
	r.read()
	return r.fleet, r.fleet.hide(r.diags)
}

func (r *reader) read() {
	src, err := os.ReadFile(r.fleet.Path)
	if err == nil {
		// Links are followed first: a .. after one, in the path of the file or
		// in it, goes up from where the link leads. filepath.Dir takes both out.
		dir, _ := filepath.Split(r.fleet.Path)
		r.fleet.dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		r.fail(&hcl.Diagnostic{Severity: hcl.DiagError, Summary: fmt.Sprintf("the fleet file: %v", err)})
		return
	}
	file, diags := hclsyntax.ParseConfig(src, r.fleet.Path, hcl.InitialPos)
	if r.fail(diags...); diags.HasErrors() {
		return
	}
	content, diags := file.Body.Content(fileSchema)
	r.fail(diags...)
	var hosts, groups []block // each in the file's order
	for _, b := range content.Blocks {
		var name string
		var attributes []string
		switch b.Type {
		case "host":
			name, attributes = b.Labels[0], HostAttributes
		case "hosts":
			attributes = append([]string{forEach}, HostAttributes...)
		case "group":
			name, attributes = b.Labels[0], GroupAttributes
		default:
			continue
		}
		schema := &hcl.BodySchema{}
		for _, name := range attributes {
			schema.Attributes = append(schema.Attributes, hcl.AttributeSchema{Name: name})
		}
		body, diags := b.Body.Content(schema)
		r.fail(diags...)
		if b.Type == "group" {
			groups = append(groups, block{b, name, body.Attributes})
		} else {
			hosts = append(hosts, block{b, name, body.Attributes})
		}
	}
	for _, d := range config.NumberTexts(file) {
		// Its own text quotes the number, which can be a password.
		d.Summary = "a number is written otherwise than it reads, as 0644 reads as 644: write it in quotes for text, or as it reads for the number"
		r.fail(d)
	}
	locals := content.Blocks.OfType("locals")
	for _, b := range locals {
		attrs, _ := b.Body.JustAttributes() // config.Locals reports what is wrong
		for _, name := range slices.Sorted(maps.Keys(attrs)) {
			r.checkReferences(attrs[name].Expr, false)
		}
	}
	if r.diags.HasErrors() {
		return
	}

	fns := functions(r.fleet.dir)
	values, diags := config.Locals(file, locals, fns)
	if r.fail(diags...); diags.HasErrors() {
		return
	}
	r.ctx = &hcl.EvalContext{Variables: map[string]cty.Value{"local": cty.ObjectVal(values)}, Functions: fns}
	var declarations []declaration
	for _, b := range slices.Concat(groups, hosts) {
		if b.Type == "hosts" {
			declarations = append(declarations, r.elements(b)...)
		} else {
			declarations = append(declarations, declaration{block: b})
		}
	}
	declared := map[string]declaration{}
	for _, d := range declarations {
		if prev, ok := declared[d.name]; ok {
			switch {
			case prev.Block == d.Block:
				r.errorf(d.attrs[forEach].Expr.Range(), "for_each has the host %q twice", d.name)
			case prev.kind() == d.kind():
				r.errorf(d.DefRange, "%s %q is already declared at %s", d.kind(), d.name, line(prev.DefRange))
			default:
				r.errorf(d.DefRange, "host %q has the name of the group declared at %s: --on could mean either", d.name, line(prev.DefRange))
			}
			continue
		}
		declared[d.name] = d
		if d.Type == "group" {
			r.group(d.block)
		} else {
			r.fleet.Hosts = append(r.fleet.Hosts, r.declared(d))
		}
	}
	if r.diags.HasErrors() {
		return // the directories of a group with an error are not known
	}
	for _, h := range r.fleet.Hosts {
		if len(h.Dirs) == 0 {
			r.errorf(declared[h.Name].DefRange, "host %q gets no config directory from a group or itself", h.Name)
		}
	}
}

func (r *reader) fail(diags ...*hcl.Diagnostic) {
	for _, d := range diags {
		if r.about != "" {
			quoteNothing(d) // which goes by the summary
			d.Summary = r.about + ": " + d.Summary
		}
		r.diags = append(r.diags, d)
	}
}

func (r *reader) errorf(rng hcl.Range, format string, args ...any) {
	r.fail(&hcl.Diagnostic{Severity: hcl.DiagError, Summary: fmt.Sprintf(format, args...), Subject: &rng})
}

func line(rng hcl.Range) string { return fmt.Sprintf("%s:%d", rng.Filename, rng.Start.Line) }

// checkReferences reports a reference to anything but a local, or with each,
// for an expression that is evaluated for each host of a hosts block, to
// each.key and each.value. It does not say to what: a password without quotes
// is one. Once the locals are evaluated it reports an undeclared one too, as
// config.Locals does within them.
func (r *reader) checkReferences(expr hcl.Expression, each bool) bool {
	for _, ref := range expr.Variables() {
		if ref.RootName() == "each" {
			if !each {
				r.errorf(ref.SourceRange(), "each.key and each.value are known only in a hosts block, and not in its for_each")
				return false
			}
			if len(ref) > 1 {
				if name, ok := ref[1].(hcl.TraverseAttr); !ok || name.Name == "key" || name.Name == "value" {
					continue
				}
			}
			r.errorf(ref.SourceRange(), "each has only each.key, the name of the host, and each.value")
			return false
		}
		if ref.RootName() != "local" || len(ref) < 2 {
			r.errorf(ref.SourceRange(), "a fleet file can refer only to local.<name>, and text must be written in quotes")
			return false
		}
		name, ok := ref[1].(hcl.TraverseAttr)
		if ok && r.ctx != nil && !r.ctx.Variables["local"].Type().HasAttribute(name.Name) {
			r.errorf(ref.SourceRange(), "reference to undeclared local %q", name.Name)
			return false
		}
	}
	return true
}

func (r *reader) group(b block) {
	if !hclsyntax.ValidIdentifier(b.name) {
		r.errorf(b.LabelRanges[0], "%q is not a valid group name: use letters, digits, _ and -, and start with a letter or _", b.name)
	}
	r.fleet.groups[b.name] = r.gives(b)
}

func (r *reader) gives(b block) gives { return gives{r.dirs(b), r.values(b), r.sshOptions(b)} }

// forEach is the argument of a hosts block that says which hosts there are.
const forEach = "for_each"

// elements returns the hosts that a hosts block makes. What is wrong whatever
// for_each holds is reported once, and there are none then.
func (r *reader) elements(b block) []declaration {
	a := b.attrs[forEach]
	if a == nil {
		r.errorf(b.DefRange, "a hosts block needs for_each: a map with a key for the name of each host, or a list of names")
		return nil
	}
	ok := r.checkReferences(a.Expr, false)
	for _, name := range HostAttributes {
		if a := b.attrs[name]; a != nil {
			ok = r.checkReferences(a.Expr, true) && ok
		}
	}
	if !ok {
		return nil
	}
	v, diags := config.Evaluate(a.Expr, r.ctx)
	if r.fail(diags...); diags.HasErrors() {
		return nil
	}
	if !v.IsWhollyKnown() {
		r.errorf(a.Expr.Range(), "for_each %s", newValue(v, a.Expr.Range()).needs())
		return nil
	}
	keys, vals, err := config.ForEachItems(v)
	if err != nil {
		r.errorf(a.Expr.Range(), "for_each: %v", err)
		return nil
	}
	var out []declaration
	for i, key := range keys {
		name := newValue(key, a.Expr.Range())
		b.name = name.AsString()
		if !validHostName(b.name) { // which is no name yet, so it can be a secret
			r.errorf(name.Range, invalidHostName, name.quoted(b.name))
			continue
		}
		out = append(out, declaration{b, cty.ObjectVal(map[string]cty.Value{"key": key, "value": vals[i]})})
	}
	// An object that is written with a key twice has only the last.
	written := map[string]hcl.Range{}
	for _, p := range r.pairs(a.Expr) {
		if prev, ok := written[p.name]; ok && validHostName(p.name) {
			r.errorf(p.key, "host %q is already declared at %s", p.name, line(prev))
		}
		written[p.name] = p.key
	}
	return out
}

const invalidHostName = "%s is not a valid host name: it cannot be empty, start with - or have a comma or white space in it"

func validHostName(name string) bool {
	return name != "" && !strings.HasPrefix(name, "-") && !strings.ContainsFunc(name, func(c rune) bool { return c == ',' || unicode.IsSpace(c) })
}

// declared reads the host that d declares.
func (r *reader) declared(d declaration) *Host {
	if d.each == cty.NilVal {
		return r.host(d.block, d.LabelRanges[0])
	}
	outside := r.ctx
	r.ctx = &hcl.EvalContext{Variables: map[string]cty.Value{"local": outside.Variables["local"], "each": d.each}, Functions: outside.Functions}
	r.about = d.name
	defer func() { r.ctx, r.about = outside, "" }()
	return r.host(d.block, d.attrs[forEach].Expr.Range())
}

// host reads what b says of the host that b.name names. That is written at
// name. What only reaching the host needs, such as an unset variable in its
// password, is left to Host.Target, and what only its config needs to
// Host.Config: neither concerns the other hosts.
func (r *reader) host(b block, name hcl.Range) *Host {
	h := &Host{Name: b.name, fleet: r.fleet}
	if h.Name == all {
		r.errorf(name, "a host cannot be named all: that is the group every host is in")
	}
	if !validHostName(h.Name) {
		r.errorf(name, invalidHostName, strconv.Quote(h.Name))
	}

	ssh, bySSH := r.attribute(b, "ssh")
	container, byContainer := r.attribute(b, "container")
	switch {
	case bySSH && byContainer:
		r.errorf(b.DefRange, "both ssh and container are set: a host is reached one way")
	case byContainer:
		h.Container = r.destination(h, "container", container)
	case bySSH:
		h.SSH = r.destination(h, "ssh", ssh)
	default:
		h.SSH = h.Name
	}
	if v, ok := r.attribute(b, "sudo_password"); ok {
		switch {
		case !v.IsKnown() && byContainer: // which is reached without it
		case !v.IsKnown():
			h.lacks = append(h.lacks, v.lack("sudo_password"))
		case v.Type() != cty.String:
			r.errorf(v.Range, "sudo_password must be a string in quotes")
		default:
			password := v.AsString()
			h.sudoPassword = &password
			h.secrets = append(h.secrets, v.secrets()...)
		}
	}

	h.Groups = r.groups(b)
	own := r.gives(b)
	h.take(own)
	if !byContainer {
		h.takeSSHOptions(own)
	}
	return h
}

// groups returns the groups that a host is in, all first.
func (r *reader) groups(b block) []string {
	out := []string{all}
	v, ok := r.attribute(b, "groups")
	if !ok {
		return out
	}
	if !v.IsWhollyKnown() {
		r.errorf(v.Range, "groups %s", v.needs())
		return out
	}
	if r.printed("groups", v) {
		return out
	}
	names, ok := stringList(v.Value)
	if !ok {
		r.errorf(v.Range, `groups must be a list of names of groups, such as ["web"]`)
		return out
	}
	for i, name := range names {
		rng := elementRange(b.attrs["groups"].Expr, i)
		_, declared := r.fleet.groups[name]
		switch {
		case name == all:
			r.errorf(rng, "every host is in the group all: leave it out of groups")
		case !declared:
			r.errorf(rng, "there is no group %s: declare it in a block, which can be empty", v.quoted(name))
		case slices.Contains(out, name):
			r.errorf(rng, "groups names %s twice", v.quoted(name))
		default:
			out = append(out, name)
		}
	}
	return out
}

// attribute evaluates an attribute. It reports false for one that is absent,
// null or an error.
func (r *reader) attribute(b block, name string) (Value, bool) {
	v, ok := r.evaluate(b, name)
	if !ok {
		return Value{}, false
	}
	return newValue(v, b.attrs[name].Expr.Range()), true
}

// evaluate is attribute, with the marks of the value.
func (r *reader) evaluate(b block, name string) (cty.Value, bool) {
	a := b.attrs[name]
	if a == nil || !r.checkReferences(a.Expr, r.about != "") {
		return cty.NilVal, false
	}
	v, diags := config.Evaluate(a.Expr, r.ctx)
	r.fail(diags...)
	return v, !diags.HasErrors() && !v.IsNull()
}

// destination returns what the attribute called name says of how h is reached,
// or "" when only Host.Target can say that it is an error.
func (r *reader) destination(h *Host, name string, v Value) string {
	h.reached = v
	h.secrets = append(h.secrets, destinationTexts(v)...)
	if !v.IsKnown() {
		h.lacks = append(h.lacks, v.lack(name))
		return ""
	}
	text, err := convert.Convert(v.Value, cty.String)
	if err != nil {
		r.errorf(v.Range, "%s must be a string", name)
		return ""
	}
	switch {
	case text.AsString() != "":
	case v.Env || v.Sensitive:
		h.lacks = append(h.lacks, line(v.Range)+": "+name+" is empty")
	default:
		r.errorf(v.Range, "%s is empty", name)
	}
	return text.AsString()
}

// destinationTexts returns the texts of a destination that errors must not show:
// ssh names the host in it alone.
func destinationTexts(v Value) []string {
	out := v.secrets()
	for _, text := range out {
		host := text[strings.LastIndex(text, "@")+1:]
		if u, err := url.Parse(text); err == nil && u.Scheme == "ssh" {
			host = u.Hostname()
		}
		if host != "" && host != text {
			out = append(out, host)
		}
		if host != "" && strings.ToLower(host) != host {
			out = append(out, strings.ToLower(host)) // as ssh names it
		}
	}
	return out
}

// printed reports that tend has to print an attribute, whose value is v, when v
// is sensitive.
func (r *reader) printed(name string, v Value) bool {
	if v.Sensitive {
		r.errorf(v.Range, "%s is sensitive, and tend prints it: give it a value that is not", name)
	}
	return v.Sensitive
}

// stringList returns the strings of a list that is known.
func stringList(v cty.Value) ([]string, bool) {
	list, err := convert.Convert(v, cty.List(cty.String))
	if err != nil {
		return nil, false
	}
	var out []string
	for it := list.ElementIterator(); it.Next(); {
		_, e := it.Element()
		if e.IsNull() {
			return nil, false
		}
		out = append(out, e.AsString())
	}
	return out, true
}

// sshOptions returns the ssh options that b gives.
func (r *reader) sshOptions(b block) sshOptions {
	const name = "ssh_options"
	v, ok := r.attribute(b, name)
	if !ok {
		return sshOptions{}
	}
	if !v.IsWhollyKnown() {
		return sshOptions{lack: v.lack(name)}
	}
	args, ok := stringList(v.Value)
	if !ok {
		r.errorf(v.Range, `ssh_options must be a list of strings, such as ["-p", "2222"]`)
	}
	return sshOptions{args: args, secrets: optionTexts(v)}
}

// optionTexts returns the texts of ssh options that errors must not show: ssh
// quotes the value of an option without its name, and an element of a list alone.
func optionTexts(v Value) []string {
	out := v.secrets()
	for _, text := range out {
		value := text
		if i := strings.IndexAny(text, "= "); i >= 0 {
			value = strings.TrimSpace(text[i+1:])
		}
		out = append(append(out, value), strings.Split(value, ",")...)
	}
	return out
}

// dirs returns the config directories that b names.
func (r *reader) dirs(b block) []Dir {
	v, ok := r.attribute(b, "config")
	if !ok {
		return nil
	}
	if !v.IsWhollyKnown() {
		r.errorf(v.Range, "config %s", v.needs())
		return nil
	}
	if r.printed("config", v) {
		return nil
	}
	paths, ok := stringList(v.Value)
	if !ok {
		r.errorf(v.Range, `config must be a list of directories, such as ["./base"]`)
		return nil
	}
	var out []Dir
	for i, path := range paths {
		rng := elementRange(b.attrs["config"].Expr, i)
		if !strings.HasPrefix(path, "./") && !strings.HasPrefix(path, "../") {
			r.errorf(rng, `a config directory must be a path that starts with ./ or ../, such as "./base"`)
			continue
		}
		dir := filepath.Join(r.fleet.dir, path)
		info, err := r.openDir(dir)
		if err != nil {
			if v.Env {
				path = fromEnvironment
				if in, ok := errors.AsType[*os.PathError](err); ok {
					err = in.Err // without the path
				}
			}
			r.errorf(rng, "config directory %s: %v", path, err)
			continue
		}
		out = append(out, Dir{Path: dir, From: b.name, info: info})
	}
	return out
}

// elementRange returns where the element of a list is written, or where the
// list is when it is not written as one.
func elementRange(expr hcl.Expression, i int) hcl.Range {
	if elements, diags := hcl.ExprList(expr); !diags.HasErrors() && i < len(elements) {
		return elements[i].Range()
	}
	return expr.Range()
}

// openDir checks a config directory, and returns what tells it from others,
// whatever path leads there.
func (r *reader) openDir(path string) (os.FileInfo, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".hcl") && r.fleet.is(filepath.Join(path, e.Name())) {
			return nil, fmt.Errorf("the fleet file %s is in it, and would be read as a config: give the config a directory of its own", r.fleet.Path)
		}
	}
	return os.Stat(path)
}

// is reports whether path is the fleet file, under any name.
func (f *Fleet) is(path string) bool {
	if path == f.Path {
		return true
	}
	a, err := os.Stat(f.Path)
	if err != nil {
		return false
	}
	b, err := os.Stat(path)
	return err == nil && os.SameFile(a, b)
}

// values returns the values that b gives variables, by name.
func (r *reader) values(b block) map[string]Value {
	out := map[string]Value{}
	v, ok := r.evaluate(b, "vars")
	if !ok {
		return out
	}
	expr := b.attrs["vars"].Expr
	for _, p := range r.pairs(expr) {
		if p.sensitive {
			r.errorf(p.key, "the name of a variable is sensitive, and tend prints it: write it as it is")
			return out
		}
	}
	v, marks := v.Unmark() // a mark on the whole counts for each value
	if !v.IsKnown() {
		r.errorf(expr.Range(), "vars %s", newValue(v.WithMarks(marks), expr.Range()).needs())
		return out
	}
	if !v.Type().IsObjectType() && !v.Type().IsMapType() {
		r.errorf(expr.Range(), `vars must be an object, such as { domain = "example.com" }`)
		return out
	}
	ranges := r.valueRanges(expr)
	for name, v := range v.AsValueMap() {
		rng, ok := ranges[name]
		if !ok {
			rng = expr.Range()
		}
		value := newValue(v.WithMarks(marks), rng)
		value.From = b.name
		if !finite(value.Value) {
			r.errorf(rng, "vars.%s has a number that is not finite", name)
			continue
		}
		out[name] = value
	}
	return out
}

// finite reports whether v, which has no marks, holds no infinite number, such
// as 1/0. Nothing can write one as JSON.
func finite(v cty.Value) bool {
	ok := true
	cty.Walk(v, func(_ cty.Path, v cty.Value) (bool, error) {
		if v.IsKnown() && !v.IsNull() && v.Type() == cty.Number && v.AsBigFloat().IsInf() {
			ok = false
		}
		return ok, nil
	})
	return ok
}

// valueRanges returns where the values of an object are written, by name, or
// nothing when it is not written as one, such as local.common.
func (r *reader) valueRanges(expr hcl.Expression) map[string]hcl.Range {
	out := map[string]hcl.Range{}
	for _, p := range r.pairs(expr) {
		out[p.name] = p.value
	}
	return out
}

// pair is an item of an object as it is written.
type pair struct {
	name       string
	sensitive  bool // the name
	key, value hcl.Range
}

// pairs returns the items of an object that is evaluated without an error, or
// nothing when it is not written as one.
func (r *reader) pairs(expr hcl.Expression) (out []pair) {
	written, diags := hcl.ExprMap(expr)
	if diags.HasErrors() {
		return nil
	}
	for _, p := range written {
		key, _ := p.Key.Value(r.ctx)
		key, marks := key.Unmark()
		sensitive := config.IsSensitive(cty.EmptyObjectVal.WithMarks(marks))
		if key, err := convert.Convert(key, cty.String); err == nil && key.IsKnown() && !key.IsNull() {
			out = append(out, pair{key.AsString(), sensitive, p.Key.Range(), p.Value.Range()})
		}
	}
	return out
}

// hide keeps the lines of the fleet file out of diags, and the values of
// variables that are printed below a text. A printed diagnostic shows the lines
// that its Subject is in, which can hold a password, and the values of the
// variables in its Expression. The text of an error of a config stays as it is.
// What a function of the fleet file was given is hidden by the functions
// themselves (discreet).
func (f *Fleet) hide(diags hcl.Diagnostics) hcl.Diagnostics {
	for _, d := range diags {
		if d.Subject != nil && f.is(d.Subject.Filename) {
			quoteNothing(d)
			d.Summary = line(*d.Subject) + ": " + d.Summary
			d.Subject, d.Context = nil, nil
		}
		d.Expression, d.EvalContext = nil, nil
	}
	return diags
}
