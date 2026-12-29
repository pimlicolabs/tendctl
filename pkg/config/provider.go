package config

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/hashicorp/hcl/v2"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// declaredProvider is a provider that the config that is run declares.
type declaredProvider struct {
	graph.Provider
	types resource.Registry
	// rng is its first block, and at has the attributes that some block sets.
	rng hcl.Range
	at  map[string]hcl.Range
}

var (
	providerBlock  = hcl.BlockHeaderSchema{Type: "provider", LabelNames: []string{"name"}}
	providerSchema = &hcl.BodySchema{Attributes: []hcl.AttributeSchema{{Name: "source"}, {Name: "version"}, {Name: "sha256"}}}
)

const providerExample = `source = "github.com/acme/tend-%s"`

// readProviders reads the provider blocks of m and gives it its types: tend's
// own, and those of the providers that it declares. It reports whether all of
// them were found.
//
// The config that is run is read first. It says which release of a provider is
// used, for its modules too, in one block or in several that agree: those of
// directories that are layered. A module says from where a provider is that it
// uses, so that it never gets another of the same name.
func (l *loader) readProviders(m *module) bool {
	var diags hcl.Diagnostics
	fail := func(rng hcl.Range, format string, args ...any) {
		diags = append(diags, errDiag(fmt.Sprintf(format, args...), &rng))
	}
	root := l.providers == nil
	if root {
		l.providers = map[string]*declaredProvider{}
	}
	m.types = maps.Clone(l.Registry)
	used := map[string]bool{}
	for _, f := range m.files {
		// What else is in the file is read later.
		content, _, _ := f.Body.PartialContent(&hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{providerBlock}})
		for _, def := range content.Blocks {
			name := def.Labels[0]
			b, d := readProvider(f, def)
			diags = append(diags, d...)
			if d.HasErrors() {
				continue
			}
			p := l.providers[name]
			switch {
			case p == nil && root:
				l.providers[name] = b
				used[name] = true
				continue
			case p == nil:
				fail(def.DefRange, "provider %s: the config that calls this module must declare it too, as that says which release is used: add there\nprovider %q {\n  source  = %q\n  version = \"...\"\n  sha256  = \"...\"\n}", name, name, b.Source)
				continue
			}
			used[name] = true
			if b.Source != p.Source && b.Dir == "" || b.Dir != p.Dir {
				fail(b.at["source"], "provider %s: the source is %s here and %s at %s: all blocks of a provider must have the same", name, b.Source, p.Source, p.at["source"])
			}
			for _, a := range []struct {
				name string
				b, p *string
			}{{"version", &b.Version, &p.Version}, {"sha256", &b.SHA256, &p.SHA256}} {
				switch {
				case *a.b == "" || *a.b == *a.p:
				case *a.p == "" && root:
					*a.p, p.at[a.name] = *a.b, b.at[a.name]
				case *a.p == "":
					fail(b.at[a.name], "provider %s: the %s is set here and not in the config that calls the module, at %s: set it there", name, a.name, p.rng)
				default:
					fail(b.at[a.name], "provider %s: the %s is %s here and %s at %s: all blocks of a provider must have the same", name, a.name, *a.b, *a.p, p.at[a.name])
				}
			}
		}
	}
	if root && !diags.HasErrors() {
		diags = l.openProviders()
	}
	for name := range used {
		maps.Copy(m.types, l.providers[name].types)
	}
	l.fail(diags...)
	return !diags.HasErrors()
}

// readProvider reads one provider block.
func readProvider(f *source, def *hcl.Block) (*declaredProvider, hcl.Diagnostics) {
	name := def.Labels[0]
	p := &declaredProvider{Provider: graph.Provider{Name: name}, rng: def.DefRange, at: map[string]hcl.Range{}}
	body, diags := def.Body.Content(providerSchema)
	if diags.HasErrors() {
		return nil, diags
	}
	for _, a := range inOrder(body.Attributes) {
		text, ok := literalText(a.Expr)
		if !ok || text == "" {
			return nil, hcl.Diagnostics{errDiag(fmt.Sprintf("the %s of a provider must be a text in quotes without expressions: it is read before everything else", a.Name), a.Expr.Range().Ptr())}
		}
		p.at[a.Name] = a.Expr.Range()
		*map[string]*string{"source": &p.Source, "version": &p.Version, "sha256": &p.SHA256}[a.Name] = text
	}
	if p.Source == "" {
		return nil, hcl.Diagnostics{errDiag(fmt.Sprintf("provider %s needs a source, which says where its releases are, such as "+providerExample, name, name), &p.rng)}
	}
	if provider.IsDir(p.Source) {
		dir, err := realPath(filepath.Join(f.dir.path, p.Source))
		if err != nil {
			return nil, hcl.Diagnostics{errDiag(fmt.Sprintf("the source of provider %s: %v", name, err), p.at["source"].Ptr())}
		}
		p.Dir = dir
	}
	return p, nil
}

// openProviders gets the types of the providers that the config declares.
func (l *loader) openProviders() hcl.Diagnostics {
	var diags hcl.Diagnostics
	fail := func(p *declaredProvider, format string, args ...any) {
		diags = append(diags, errDiag("provider "+p.Name+": "+fmt.Sprintf(format, args...), &p.rng))
	}
	for _, name := range slices.Sorted(maps.Keys(l.providers)) {
		p := l.providers[name]
		if l.Providers == nil {
			fail(p, "providers cannot be used here")
			continue
		}
		types, err := l.Providers(p.Provider)
		if err != nil {
			fail(p, "%v", err)
			continue
		}
		for _, t := range slices.Sorted(maps.Keys(types)) {
			if l.Registry[t] != nil {
				fail(p, "tend itself has a type %s", t)
			} else if other := l.providerOf[t]; other != "" {
				fail(p, "provider %s has a type %s too", other, t)
			}
			l.providerOf[t] = name
		}
		p.types = types
	}
	return diags
}
