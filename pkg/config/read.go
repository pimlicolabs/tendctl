package config

import (
	"errors"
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

// module is a parsed config: the files of the directories it is read from, and
// the resource types that they can use. A call has one directory; the config
// that is run can have many.
type module struct {
	files []*source
	types resource.Registry
	// schema has the top-level blocks.
	schema *hcl.BodySchema
}

// source is a parsed config file.
type source struct {
	*hcl.File
	dir *directory
	// functions are those the file can call: some read from its directory.
	functions map[string]function.Function
}

// directory is one with config files.
type directory struct {
	// path is how errors name it, and real where it really is.
	path, real string
	// files are the paths of the *.hcl files directly in it, by name.
	files []string
}

// ErrNoFiles is why a directory is refused that has no *.hcl files. Read as an
// empty config, a wrong directory would delete what tend created on the host.
var ErrNoFiles = errors.New("it has no *.hcl files: if it is meant to be empty, put an empty main.hcl in it")

// Files returns the paths of the *.hcl files directly in a directory, by name,
// or ErrNoFiles.
func Files(dir string) ([]string, error) {
	dir = filepath.Clean(dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".hcl") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	if len(files) == 0 {
		return nil, ErrNoFiles
	}
	return files, nil
}

func openDirectory(path string) (*directory, error) {
	// The paths in it are made from its name and resolved by itself, so a ..
	// after a link must mean the same in both.
	path = filepath.Clean(path)
	real, err := realPath(path)
	if err != nil {
		return nil, err
	}
	files, err := Files(path)
	if err != nil {
		return nil, err
	}
	return &directory{path: path, real: real, files: files}, nil
}

// closed fails when a config file of d is a link to one that is not in d. In a
// module that reads what is on the machine that runs tend, as its functions
// cannot (files.resolve), and an error in it would show the text.
func (d *directory) closed() error {
	for _, f := range d.files {
		real, err := realPath(f)
		if err != nil {
			return err
		}
		if !isIn(d.real, real) {
			return fmt.Errorf("%s is a link that leads out of the module's directory, and a module reads only its own files", f)
		}
	}
	return nil
}

// readModule parses the config files in dirs, which can call what newFunctions
// returns for their directory. It leaves out files that are not HCL, and
// returns nil when a provider is missing.
func (l *loader) readModule(dirs []*directory, newFunctions func(*directory) map[string]function.Function) *module {
	m := &module{}
	for _, dir := range dirs {
		fns := newFunctions(dir)
		for _, path := range dir.files {
			f, diags := l.parser.ParseHCLFile(path)
			l.fail(diags...)
			if f != nil {
				m.files = append(m.files, &source{f, dir, fns})
			}
		}
	}
	if !l.loadProviders(m) {
		return nil
	}
	for _, f := range m.files {
		l.fail(NumberTexts(f.File)...)
		l.fail(RepeatedKeys(f.File)...)
	}
	m.schema = topLevel(m.types)
	return m
}

var providerBlock = hcl.BlockHeaderSchema{Type: "provider", LabelNames: []string{"name"}}

// topLevel returns the blocks of a config file that can use types.
func topLevel(types resource.Registry) *hcl.BodySchema {
	s := &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{
		{Type: "variable", LabelNames: []string{"name"}},
		{Type: "locals"},
		{Type: "module", LabelNames: []string{"name"}},
		{Type: "output", LabelNames: []string{"name"}},
		{Type: "import"},
		{Type: "removed"},
		providerBlock,
	}}
	for _, t := range slices.Sorted(maps.Keys(types)) {
		s.Blocks = append(s.Blocks, hcl.BlockHeaderSchema{Type: t, LabelNames: []string{"name"}})
	}
	return s
}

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

// undeclaredProvider returns the provider that a type of a block comes from
// though the module does not declare it, or "".
func (l *loader) undeclaredProvider(typ string) string {
	if l.Providers == nil {
		return ""
	}
	for i, c := range typ {
		if c != '_' {
			continue
		}
		// The types of a provider are called <provider>_<name>.
		if types, err := l.Providers(typ[:i]); err == nil && types[typ] != nil {
			return typ[:i]
		}
	}
	return ""
}
