package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/pimlicolabs/tendctl/internal/cli"
	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/resources"
)

func TestPagesAreUpToDate(t *testing.T) {
	pages, err := generate()
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range pages {
		if got, err := os.ReadFile(filepath.Join(content, path)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s is out of date; run go generate ./internal/docs", path)
		}
	}
	files, err := os.ReadDir(filepath.Join(content, typesDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if _, ok := pages[typesDir+"/"+f.Name()]; !ok {
			t.Errorf("%s/%s has no resource type; run go generate ./internal/docs", typesDir, f.Name())
		}
	}
}

func TestEverythingIsDescribed(t *testing.T) {
	check := func(name, doc string) {
		if doc == "" {
			t.Errorf("%s has no description", name)
		}
	}
	types, err := docTypes()
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range types {
		check(typ.Name, typ.Doc)
		for _, a := range typ.Attributes {
			check(typ.Name+"."+a.Name, a.Doc)
		}
	}
	fns, err := functionEntries()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range append(fns, factEntries("host", reflect.TypeFor[facts.Facts]())...) {
		check(e.Name, e.Doc)
	}
	for _, c := range commandEntries(cli.Root("")) {
		check(c.Name, strings.TrimSuffix(c.Doc, "."))
		for _, f := range c.Flags {
			check(c.Name+" "+f.Name, f.Doc)
		}
	}
	page, err := os.ReadFile(filepath.Join(content, "reference/meta-arguments.mdx"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range resource.MetaArguments {
		if !strings.Contains(string(page), "\n## `"+name+"`\n") {
			t.Errorf("reference/meta-arguments.mdx does not describe %s", name)
		}
	}
	for _, typ := range types {
		if typ.Triggerable && !strings.Contains(string(page), "\n- [`"+typ.Name+"`]") && !strings.Contains(string(page), "\n  [`"+typ.Name+"`]") {
			t.Errorf("reference/meta-arguments.mdx does not say what triggering %s does", typ.Name)
		}
	}
}

// TestExamples loads each resource type's example.
func TestExamples(t *testing.T) {
	types, err := docTypes()
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range types {
		t.Run(typ.Name, func(t *testing.T) {
			src, err := example(typ.Name)
			if err != nil {
				t.Fatal(err)
			}
			g := load(t, src)
			if !slices.ContainsFunc(g.Resources, func(r graph.Resource) bool { return r.Type == typ.Name }) {
				t.Errorf("the example has no %s resource", typ.Name)
			}
		})
	}
}

// hclBlock matches a fenced HCL block, which may be indented in a list.
var hclBlock = regexp.MustCompile("(?ms)^( *)```hcl[^\n]*\n(.*?)^ *```$")

// TestConfigsInPages loads every config in the handwritten pages.
func TestConfigsInPages(t *testing.T) {
	generated, err := generate()
	if err != nil {
		t.Fatal(err)
	}
	loaded := 0
	err = filepath.WalkDir(content, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(content, path)
		if err != nil {
			return err
		}
		if _, ok := generated[rel]; ok {
			return nil
		}
		page, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range hclBlock.FindAllSubmatch(page, -1) {
			lines := strings.Split(string(m[2]), "\n")
			for i := range lines {
				lines[i] = strings.TrimPrefix(lines[i], string(m[1]))
			}
			loaded++
			t.Run(rel, func(t *testing.T) { load(t, strings.Join(lines, "\n")) })
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if loaded == 0 {
		t.Fatal("found no configs")
	}
}

// load loads a config as a reader would copy it, on its own, next to the
// files the documentation's configs read.
func load(t *testing.T, src string) *graph.Graph {
	t.Helper()
	src = strings.TrimSpace(src) + "\n"
	if formatted := string(hclwrite.Format([]byte(src))); src != formatted {
		t.Errorf("not formatted as tend fmt does:\n%s", formatted)
	}
	key, err := os.ReadFile("../../e2e/testdata/github-cli.asc")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, content := range map[string]string{
		"main.hcl":          src,
		"Caddyfile":         "example.com {\n}\n",
		"Caddyfile.tmpl":    "${domain} {\n}\n",
		"ada.pub":           "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ada\n",
		"docker.asc":        string(key),
		"flathub.asc":       string(key),
		"github-cli.asc":    string(key),
		"compose.yaml":      "services: {}\n",
		"nginx.conf":        "server {\n}\n",
		"setup.sh":          "#!/bin/bash\n",
		"files/app/run.sh":  "#!/bin/sh\n",
		"files/app/a/b.txt": "b\n",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DATABASE_URL", "postgres://localhost/app")
	t.Setenv("APP_DB_PASSWORD", "secret")
	t.Setenv("GHCR_TOKEN", "secret")
	byProvider, err := providers()
	if err != nil {
		t.Fatal(err)
	}
	res, diags := config.Load(config.Options{
		Dirs:     []string{dir},
		EnvVars:  map[string]string{"domain": "example.com"},
		Registry: resources.Registry(),
		Facts:    &facts.Facts{OS: facts.OS{ID: "ubuntu", VersionID: "24.04", Codename: "noble", Family: "debian"}, Arch: "amd64", User: "dev", Home: "/home/dev", SELinux: "enforcing"},
		Providers: func(name string) (resource.Registry, error) {
			if reg, ok := byProvider[name]; ok {
				return reg, nil
			}
			return nil, fmt.Errorf("tend has no provider %s", name)
		},
	})
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	return res.Graph
}
