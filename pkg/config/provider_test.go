package config

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// TestProviderRelease: the config that is run says which release of a provider is
// used, and a module that uses it from where it is.
func TestProviderRelease(t *testing.T) {
	const (
		source = `source = "github.com/acme/tend-acme"` + "\n"
		other  = `source = "github.com/other/tend-acme"` + "\n"
		sha    = `sha256 = "aa"` + "\n"
		full   = source + `version = "1.2.0"` + "\n" + sha
		module = "module \"m\" { source = \"./m\" }\n"
		at     = "config/m/main.hcl:"
	)
	block := func(attrs string) string { return "provider \"acme\" {\n" + attrs + "}\n" }
	complete := graph.Provider{Name: "acme", Source: "github.com/acme/tend-acme", Version: "1.2.0", SHA256: "aa"}
	for name, c := range map[string]struct {
		root, module string
		want         graph.Provider
		err          string
	}{
		"in one block":                   {root: block(full), want: complete},
		"in two that agree":              {root: block(source+sha) + block(full), want: complete},
		"spread":                         {root: block(source) + block(full), want: complete},
		"module names the source":        {root: block(full) + module, module: block(source), want: complete},
		"module says all of it":          {root: block(full) + module, module: block(full), want: complete},
		"two sources":                    {root: block(full) + block(other), err: "config/main.hcl:7,10-38: provider acme: the source is github.com/other/tend-acme here and github.com/acme/tend-acme at config/main.hcl:2,10-37: all blocks of a provider must have the same"},
		"two versions":                   {root: block(full) + block(source+`version = "1.3.0"`+"\n"), err: `the version is 1.3.0 here and 1.2.0 at config/main.hcl:3,11-18`},
		"module of another source":       {root: block(full) + module, module: block(other), err: at + "2,10-38: provider acme: the source is github.com/other/tend-acme here and github.com/acme/tend-acme at config/main.hcl:2,10-37"},
		"module of another version":      {root: block(full) + module, module: block(source + `version = "1.3.0"` + "\n"), err: at + "3,11-18: provider acme: the version is 1.3.0 here and 1.2.0 at"},
		"module alone says the version":  {root: block(source) + module, module: block(full), err: at + "3,11-18: provider acme: the version is set here and not in the config that calls the module, at config/main.hcl:1,1-16: set it there"},
		"module alone declares it":       {root: module, module: block(full), err: at + "1,1-16: provider acme: the config that calls this module must declare it too"},
		"no source":                      {root: block(""), err: `config/main.hcl:1,1-16: provider acme needs a source, which says where its releases are, such as source = "github.com/acme/tend-acme"`},
		"empty source":                   {root: block("source = \"\"\n"), err: "the source of a provider must be a text in quotes without expressions"},
		"expression":                     {root: "variable \"v\" { default = \"1.2.0\" }\n" + block(source+"version = var.v\n"), err: "the version of a provider must be a text in quotes without expressions"},
		"number":                         {root: block(source + "version = 1.2\n"), err: "the version of a provider must be a text in quotes without expressions"},
		"unknown argument":               {root: block(source + "url = \"x\"\n"), err: `An argument named "url" is not expected here`},
		"caller has none of its types":   {root: module + "acme_thing \"x\" { name = \"x\" }\n", module: block(source), err: `config/main.hcl:2,1-11: Unsupported block type`},
		"config without it for a module": {root: block(full) + module, module: "acme_thing \"x\" { name = \"x\" }\n", err: "acme_thing is a type of the provider acme, which this module must declare to use it: add\nprovider \"acme\" {\n  source = \"github.com/acme/tend-acme\"\n}"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{"config/main.hcl": c.root, "config/m/main.hcl": c.module}
			if c.err != "" {
				if got := failed(t, files, Options{Facts: testFacts, Providers: testProviders(t)}); !strings.Contains(got, c.err) {
					t.Errorf("got %q, want %q", got, c.err)
				}
				return
			}
			if g := loaded(t, files, Options{Providers: testProviders(t)}); !slices.Equal(g.Providers, []graph.Provider{c.want}) {
				t.Errorf("got %+v, want %+v", g.Providers, c.want)
			}
		})
	}
}

// TestProviderDirectory: a source that is a directory starts at the file that has
// it, and two that lead to the same one agree.
func TestProviderDirectory(t *testing.T) {
	dir := write(t, map[string]string{
		"config/main.hcl":            "provider \"acme\" { source = \"../dist\" }\nmodule \"m\" { source = \"./m\" }\n",
		"config/m/main.hcl":          "provider \"acme\" { source = \"../../dist\" }\n",
		"dist/tend-acme-schema.json": "",
	})
	g, errs := load(t, Options{Dirs: []string{filepath.Join(dir, "config")}, Facts: testFacts, Providers: testProviders(t)})
	if errs != "" {
		t.Fatal(errs)
	}
	if want := []graph.Provider{{Name: "acme", Source: "../dist", Dir: filepath.Join(dir, "dist")}}; !slices.Equal(g.Providers, want) {
		t.Errorf("got %+v, want %+v", g.Providers, want)
	}
}

// TestProviderNotFound: the error of what finds providers is at the block, once.
func TestProviderNotFound(t *testing.T) {
	const block = "provider \"acme\" { source = \"github.com/acme/tend-acme\" }\n"
	files := map[string]string{"config/main.hcl": block + block}
	for want, providers := range map[string]func(graph.Provider) (resource.Registry, error){
		"config/main.hcl:1,1-16: provider acme: it is gone":                    func(graph.Provider) (resource.Registry, error) { return nil, errors.New("it is gone") },
		"config/main.hcl:1,1-16: provider acme: providers cannot be used here": nil,
	} {
		if got := failed(t, files, Options{Facts: testFacts, Providers: providers}); !strings.HasPrefix(got, want) || strings.Count(got, "provider acme") != 1 {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
