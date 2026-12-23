package config

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
)

var providerBlock = hcl.BlockHeaderSchema{Type: "provider", LabelNames: []string{"name"}}

// source is a parsed config file.
type source struct {
	*hcl.File
	path string
}

// parseDirs parses the config files of dirs. It returns nil when a directory
// cannot be read, and leaves out files that are not HCL.
func parseDirs(parser *hclparse.Parser, dirs []string) ([]source, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	files := []source{}
	for _, dir := range dirs {
		paths, err := filepath.Glob(filepath.Join(dir, "*.hcl"))
		if err != nil {
			return nil, append(diags, errDiag(fmt.Sprintf("list %s: %v", dir, err), nil))
		}
		if len(paths) == 0 {
			if _, err := os.Stat(dir); err != nil {
				return nil, append(diags, errDiag(fmt.Sprintf("config directory %s: %v", dir, err), nil))
			}
		}
		for _, path := range paths {
			f, d := parser.ParseHCLFile(path)
			diags = append(diags, d...)
			if f != nil {
				files = append(files, source{f, path})
			}
		}
	}
	return files, diags
}

// loadProviders adds the types of the providers that files declare to
// opts.Registry, and returns the provider of each. Config directories that are
// layered can each declare the provider they need.
func loadProviders(opts *Options, files []source) (map[string]string, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	of := map[string]string{}
	seen := map[string]bool{}
	reg := maps.Clone(opts.Registry)
	for _, f := range files {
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
			if opts.Providers == nil {
				diags = append(diags, errDiag("providers cannot be used here", &def.DefRange))
				continue
			}
			types, err := opts.Providers(name)
			if err != nil {
				diags = append(diags, errDiag(fmt.Sprintf("provider %s: %v", name, err), &def.DefRange))
				continue
			}
			for _, t := range slices.Sorted(maps.Keys(types)) {
				if opts.Registry[t] != nil {
					diags = append(diags, errDiag(fmt.Sprintf("provider %s: tend itself has a type %s", name, t), &def.DefRange))
					continue
				}
				if other := of[t]; other != "" {
					diags = append(diags, errDiag(fmt.Sprintf("provider %s: provider %s has a type %s too", name, other, t), &def.DefRange))
					continue
				}
				reg[t], of[t] = types[t], name
			}
		}
	}
	opts.Registry = reg
	return of, diags
}
