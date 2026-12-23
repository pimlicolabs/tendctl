package config

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// module is a parsed config: the files of its directories, and the resource
// types they can use.
type module struct {
	files []source
	types resource.Registry
}

// source is a parsed config file.
type source struct {
	*hcl.File
	// functions are those the file can call: some read from its directory.
	functions map[string]function.Function
}

// read parses the config files of dirs. It leaves out files that are not HCL,
// and returns nil when a directory cannot be read or a provider is missing.
func (l *loader) read(dirs []string) *module {
	m := &module{}
	for _, dir := range dirs {
		paths, err := hclFiles(dir)
		if err != nil {
			l.fail(errDiag(fmt.Sprintf("config directory %s: %v", dir, err), nil))
			return nil
		}
		fns := functions(dir, l.partial)
		for _, path := range paths {
			f, diags := l.parser.ParseHCLFile(path)
			l.fail(diags...)
			if f != nil {
				m.files = append(m.files, source{f, fns})
			}
		}
	}
	if !l.loadProviders(m) {
		return nil
	}
	for _, f := range m.files {
		l.fail(numberTexts(f.File)...)
	}
	return m
}

// hclFiles lists the *.hcl files directly in dir, by name.
func hclFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".hcl") {
			paths = append(paths, filepath.Join(dir, e.Name()))
		}
	}
	return paths, nil
}

var providerBlock = hcl.BlockHeaderSchema{Type: "provider", LabelNames: []string{"name"}}

// loadProviders gives m its types: tend's own, and those of the providers its
// files declare. Config directories that are layered can each declare the
// provider they need. It reports whether all of them were found.
func (l *loader) loadProviders(m *module) bool {
	var diags hcl.Diagnostics
	m.types = maps.Clone(l.Registry)
	seen := map[string]bool{}
	for _, f := range m.files {
		// What else is in the file is read later.
		content, _, _ := f.Body.PartialContent(&hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{providerBlock}})
		for _, def := range content.Blocks {
			_, d := def.Body.Content(&hcl.BodySchema{})
			diags = append(diags, d...)
			name := def.Labels[0]
			if seen[name] {
				continue
			}
			seen[name] = true
			if l.Providers == nil {
				diags = append(diags, errDiag("providers cannot be used here", &def.DefRange))
				continue
			}
			types, err := l.Providers(name)
			if err != nil {
				diags = append(diags, errDiag(fmt.Sprintf("provider %s: %v", name, err), &def.DefRange))
				continue
			}
			for _, t := range slices.Sorted(maps.Keys(types)) {
				if l.Registry[t] != nil {
					diags = append(diags, errDiag(fmt.Sprintf("provider %s: tend itself has a type %s", name, t), &def.DefRange))
					continue
				}
				if other := l.providerOf[t]; other != "" && other != name {
					diags = append(diags, errDiag(fmt.Sprintf("provider %s: provider %s has a type %s too", name, other, t), &def.DefRange))
					continue
				}
				m.types[t], l.providerOf[t] = types[t], name
			}
		}
	}
	l.fail(diags...)
	return !diags.HasErrors()
}
