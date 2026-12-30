package main

import (
	"bytes"
	"fmt"
	"go/doc/comment"
	"html"
	"io/fs"
	"maps"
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
	"github.com/pimlicolabs/tendctl/pkg/fleet"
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
	for _, dir := range generatedDirs {
		files, err := os.ReadDir(filepath.Join(content, dir))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if _, ok := pages[dir+"/"+f.Name()]; !ok {
				t.Errorf("%s/%s is of nothing that tend has; run go generate ./internal/docs", dir, f.Name())
			}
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
	goPkgs, err := readGoPackages()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range slices.Concat(goPkgs.First, goPkgs.Others) {
		check("package "+p.Name, p.Summary)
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
	page, err = os.ReadFile(filepath.Join(content, "reference/fleet-file.mdx"))
	if err != nil {
		t.Fatal(err)
	}
	for blockType, attributes := range map[string][]string{"host": fleet.HostAttributes, "hosts": {"for_each"}, "group": fleet.GroupAttributes} {
		_, section, _ := strings.Cut(string(page), "\n### `"+blockType+"`\n")
		section, _, _ = strings.Cut(section, "\n##")
		for _, name := range attributes {
			if !strings.Contains(section, "\n| `"+name+"` |") {
				t.Errorf("reference/fleet-file.mdx does not describe %s of a %s block", name, blockType)
			}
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
			g := load(t, "main.hcl", src, nil)
			if !slices.ContainsFunc(g.Resources, func(r graph.Resource) bool { return r.Type == typ.Name }) {
				t.Errorf("the example has no %s resource", typ.Name)
			}
		})
	}
}

// TestNotes loads the configs in the notes, each of which is for a type.
func TestNotes(t *testing.T) {
	types, err := docTypes()
	if err != nil {
		t.Fatal(err)
	}
	notes, err := sources.ReadDir("notes")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range notes {
		typ := strings.TrimSuffix(n.Name(), ".mdx")
		if !slices.ContainsFunc(types, func(d docType) bool { return d.Name == typ }) {
			t.Errorf("notes/%s has no resource type", n.Name())
		}
		for _, m := range fence.FindAllStringSubmatch(note(typ), -1) {
			if m[2] == "hcl" {
				load(t, "main.hcl", m[4], nil)
			}
		}
	}
}

// fence matches a fenced block, which may be indented in a list: its language,
// the file that its title names and its text.
var fence = regexp.MustCompile("(?ms)^( *)```(\\w+)(?: title=\"([^\"]*)\")?[^\n]*\n(.*?)^ *```$")

// block is a fenced block in a page.
type block struct{ page, lang, file, text string }

// fleetFile is the title of a fleet file in a page.
const fleetFile = "fleet.hcl"

// TestConfigsInPages loads every config in the handwritten pages, next to the
// modules that they show. On a page with a fleet file, those with a title are
// the configs of its hosts. It can show several versions of the fleet file. What
// is from a file of the repository is not loaded.
func TestConfigsInPages(t *testing.T) {
	blocks := slices.DeleteFunc(pageBlocks(t), block.quotes)
	modules := map[string]string{}
	fleets := map[string]bool{} // the pages with a fleet file
	for _, b := range blocks {
		fleets[b.page] = fleets[b.page] || b.file == fleetFile
		if !strings.HasPrefix(b.file, "modules/") {
			continue
		}
		if _, ok := modules[b.file]; ok {
			t.Errorf("%s shows %s again", b.page, b.file)
		}
		modules[b.file] = b.text
	}
	loaded := 0
	used := map[string]bool{} // the files that a fleet file of their page needs
	for _, b := range blocks {
		if b.lang != "hcl" {
			continue
		}
		loaded++
		if fleets[b.page] && b.file != "" {
			if b.file == fleetFile {
				t.Run(b.page, func(t *testing.T) { loadFleet(t, b, blocks, used) })
			}
			continue
		}
		file := "main.hcl"
		if modules[b.file] != "" {
			file = b.file // a module is a config of its own too
		}
		t.Run(b.page, func(t *testing.T) { load(t, file, b.text, modules) })
	}
	if loaded == 0 {
		t.Fatal("found no configs")
	}
	for _, b := range blocks {
		if fleets[b.page] && b.file != "" && b.file != fleetFile && !used[filepath.Join(b.page, b.file)] {
			t.Errorf("%s: no host gets %s", b.page, b.file)
		}
	}
}

// quotes reports whether the block is some lines of a file of the repository.
// All Go code in the guide of the SDK is, and what else has a title that is a
// path in examples/.
func (b block) quotes() bool {
	return strings.HasPrefix(b.page, "sdk/") && (b.lang == "go" || strings.HasPrefix(b.file, "examples/"))
}

// TestQuotesInPages looks for the blocks of the SDK's guide in the files that
// their titles name, which compile and run. A block is some lines in a row of
// its file. Only how they are indented can differ.
func TestQuotesInPages(t *testing.T) {
	const repo = "../.."
	found := 0
	for _, b := range pageBlocks(t) {
		if !b.quotes() {
			continue
		}
		found++
		if b.file == "" {
			t.Errorf("%s: a block of Go has no title that names its file:\n%s", b.page, b.text)
			continue
		}
		if !filepath.IsLocal(b.file) {
			t.Errorf("%s: %s is not a path in the repository", b.page, b.file)
			continue
		}
		src, err := os.ReadFile(filepath.Join(repo, b.file))
		if err != nil {
			t.Errorf("%s: %v", b.page, err)
			continue
		}
		if !hasLines(string(src), b.text) {
			t.Errorf("%s: %s does not have these lines in a row:\n%s", b.page, b.file, b.text)
		}
	}
	if found == 0 {
		t.Fatal("found no blocks of a file")
	}
}

// hasLines reports whether part is some lines of src in a row, however they are
// indented.
func hasLines(src, part string) bool {
	lines := func(s string) []string {
		out := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
		for i := range out {
			out[i] = strings.TrimLeft(out[i], " \t")
		}
		return out
	}
	all, want := lines(src), lines(part)
	for i := range len(all) - len(want) + 1 {
		if slices.Equal(all[i:i+len(want)], want) {
			return strings.TrimSpace(part) != ""
		}
	}
	return false
}

// TestExampleConfigs loads the configs that the examples of the SDK's guide
// come with, as tend validate does: the pages quote them, and TestConfigsInPages
// leaves out what is from a file. The provider's example loads its own.
func TestExampleConfigs(t *testing.T) {
	const examples = "../../examples/sdk/"
	_, diags := config.Load(config.Options{Dirs: []string{examples + "load/config"}, Registry: resources.Registry()})
	if diags.HasErrors() {
		t.Errorf("load/config: %v", diags)
	}
	file, diags := fleet.Load(examples + "fleet/fleet.hcl")
	if diags.HasErrors() {
		t.Fatalf("fleet/fleet.hcl: %v", diags)
	}
	if len(file.Hosts) == 0 {
		t.Error("fleet/fleet.hcl has no hosts")
	}
	for _, h := range file.Hosts {
		if _, diags := h.Config(nil, nil); diags.HasErrors() {
			t.Errorf("fleet/fleet.hcl, host %s: %v", h.Name, diags)
		}
	}
}

// landingExample is the program that the Go code of the landing page is from.
const landingExample = "examples/sdk/caddy/main.go"

var htmlTag = regexp.MustCompile(`<[^>]*>`)

// TestLandingSnippet looks for the Go code of the landing page's section about
// the SDK in the example that it is from, as TestQuotesInPages does for the
// guide.
func TestLandingSnippet(t *testing.T) {
	const repo = "../.."
	page, err := os.ReadFile(filepath.Join(repo, "site/index.html"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(page), `<section id="sdk"`)
	section, _, _ = strings.Cut(section, "</section>")
	_, code, hasCode := strings.Cut(section, "<pre")
	_, code, _ = strings.Cut(code, ">")
	code, _, _ = strings.Cut(code, "</pre>")
	if !found || !hasCode {
		t.Fatal("site/index.html has no section with the id sdk and a pre in it")
	}
	code = html.UnescapeString(htmlTag.ReplaceAllString(code, ""))
	src, err := os.ReadFile(filepath.Join(repo, landingExample))
	if err != nil {
		t.Fatal(err)
	}
	if !hasLines(string(src), code) {
		t.Errorf("%s does not have the lines of the landing page in a row:\n%s", landingExample, code)
	}
}

func TestHasLines(t *testing.T) {
	const src = "func main() {\n\tif ok {\n\t\trun()\n\t}\n\n\tstop()\n}\n"
	for part, want := range map[string]bool{
		src:                               true,
		"if ok {\n  run()\n}\n\nstop()\n": true,
		"stop()\n}\n":                     true,
		"if ok {\n\trun()\n}\nstop()\n":   false, // without the empty line
		"run()\nstop()\n":                 false,
		"run\n":                           false, // a part of a line
		src + "\n\n":                      false,
		"":                                false,
		"\n":                              false,
	} {
		if got := hasLines(src, part); got != want {
			t.Errorf("%q: %v, want %v", part, got, want)
		}
	}
}

// TestGoDocs formats a doc comment with everything that the pages have to
// escape, mark as code or link.
func TestGoDocs(t *testing.T) {
	engine := &goPackage{Name: "engine", anchors: map[string]string{"Plan": "plan", "Plan.Err": "planerr"}}
	target := &goPackage{Name: "target", anchors: map[string]string{"SelfBinary": "selfbinary", "Local": "local"}, parser: &comment.Parser{}}
	f := goFormatter{target, map[string]*goPackage{"engine": engine, "target": target}}
	got := f.doc(`SelfBinary takes a {map} of a<b, a *S and "text". See engine.Plan.Err,
engine.Plan.Other and (Local), not (Remote) or GitHub; var.<name> is code, and so
is `+"`tend\nplan <dir>`"+`:

  - one
  - context.Cause(ctx)

It goes on:

	if a < b {}
`, []string{"SelfBinary"})
	want := "`SelfBinary` takes a &#123;map&#125; of a&lt;b, a \\*S and `\"text\"`. " +
		"See [`engine.Plan.Err`](/docs/reference/go/engine/#planerr), [`engine.Plan.Other`](/docs/reference/go/engine/#plan) " +
		"and ([`Local`](/docs/reference/go/target/#local)), not (Remote) or GitHub; `var.<name>` is code, and so is `tend plan <dir>`:\n\n" +
		"- one\n- `context.Cause(ctx)`\n\nIt goes on:\n\n```\nif a < b {}\n```"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// pageBlocks returns the fenced blocks of the handwritten pages. Their files are
// relative to the directory of the config.
func pageBlocks(t *testing.T) []block {
	t.Helper()
	generated, err := generate()
	if err != nil {
		t.Fatal(err)
	}
	var out []block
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
		for _, m := range fence.FindAllSubmatch(page, -1) {
			lines := strings.Split(string(m[4]), "\n")
			for i := range lines {
				lines[i] = strings.TrimPrefix(lines[i], string(m[1]))
			}
			out = append(out, block{rel, string(m[2]), strings.TrimPrefix(string(m[3]), "config/"), strings.Join(lines, "\n")})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// load loads a config as a reader would copy it, on its own, next to the
// files the documentation's configs read and the modules they call. It is in
// file, and the directory of that is loaded.
func load(t *testing.T, file, src string, modules map[string]string) *graph.Graph {
	t.Helper()
	src = strings.TrimSpace(src) + "\n"
	checkFormat(t, src)
	key, err := os.ReadFile("../../e2e/testdata/github-cli.asc")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := map[string]string{
		"Caddyfile":         "example.com {\n}\n",
		"Caddyfile.tmpl":    "${domain} {\n}\n",
		"ada.pub":           "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ada\n",
		"docker.asc":        string(key),
		"flathub.asc":       string(key),
		"github-cli.asc":    string(key),
		"compose.yaml":      "services: {}\n",
		"nginx.conf":        "server {\n}\n",
		"setup.sh":          "#!/bin/bash\n",
		"zshrc":             "export EDITOR=vim\n",
		"files/app/run.sh":  "#!/bin/sh\n",
		"files/app/a/b.txt": "b\n",
		"secrets/api.key":   "secret\n",

		"modules/caddy/caddy.asc":      string(key),
		"modules/docker/main.hcl":      "apt_package \"docker\" {\n  name = \"docker.io\"\n}\n",
		"modules/ci_runner/runner.hcl": "variable \"token\" {}\n",
	}
	maps.Copy(files, modules)
	files[file] = src
	writeFiles(t, dir, files)
	t.Setenv("DATABASE_URL", "postgres://localhost/app")
	t.Setenv("APP_DB_PASSWORD", "secret")
	t.Setenv("GHCR_TOKEN", "secret")
	t.Setenv("RUNNER_TOKEN", "secret")
	byProvider, err := providers()
	if err != nil {
		t.Fatal(err)
	}
	res, diags := config.Load(config.Options{
		Dirs:     []string{filepath.Dir(filepath.Join(dir, file))},
		EnvVars:  map[string]string{"domain": "example.com", "email": "ops@example.com", "upstream": "localhost:3000", "sites_dir": "/etc/caddy/sites", "db_password": "secret"},
		Registry: resources.Registry(),
		Facts:    &facts.Facts{OS: facts.OS{ID: "ubuntu", VersionID: "24.04", Codename: "noble", Family: "debian"}, Arch: "amd64", User: "dev", Home: "/home/dev", SELinux: "enforcing"},
		Providers: func(p graph.Provider) (resource.Registry, error) {
			// We supply the schema below, so a missing release pin would
			// pass here but fail when a reader runs tend validate.
			if p.Dir == "" && !strings.HasPrefix(file, "modules/") && (p.Version == "" || p.SHA256 == "") {
				return nil, fmt.Errorf("pin the release with version and sha256")
			}
			if reg, ok := byProvider[p.Name]; ok {
				return reg, nil
			}
			return nil, fmt.Errorf("tend has no provider %s", p.Name)
		},
	})
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	if err := res.Graph.Validate(); err != nil {
		t.Fatal(err)
	}
	return res.Graph
}

// loadFleet loads a fleet file of a page and the config of each host in it, as
// a reader would copy them: next to the page's other files. The directories of
// configs that a page does not show are here. It adds to used which of the
// files these need.
func loadFleet(t *testing.T, shownFleet block, blocks []block, used map[string]bool) {
	t.Helper()
	checkFormat(t, shownFleet.text)
	files := map[string]string{fleetFile: shownFleet.text}
	for _, b := range blocks {
		if b.page != shownFleet.page || b.file == "" || b.file == fleetFile {
			continue
		}
		if _, ok := files[b.file]; ok {
			t.Errorf("the page shows %s again", b.file)
		}
		files[b.file] = b.text
		if b.lang == "hcl" {
			checkFormat(t, b.text)
		}
	}
	shown := slices.Collect(maps.Keys(files))
	for name, src := range map[string]string{
		"web/main.hcl": "variable \"domain\" {}\n\nvariable \"version\" {}\n",
	} {
		if !slices.ContainsFunc(shown, func(file string) bool { return filepath.Dir(file) == filepath.Dir(name) }) {
			files[name] = src
		}
	}
	// The fleet gives its configs' directories by where links lead: a Mac's
	// temporary directory is reached through one.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, files)
	f, diags := fleet.Load(filepath.Join(dir, fleetFile))
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	use := func(file string) { used[filepath.Join(shownFleet.page, file)] = true }
	for _, file := range shown {
		if strings.Contains(shownFleet.text, `file("`+file+`")`) {
			use(file)
		}
	}
	for _, h := range f.Hosts {
		if _, diags := h.Config(nil, nil); diags.HasErrors() {
			t.Errorf("%s: %v", h.Name, diags)
		}
		for _, d := range h.Dirs {
			rel, err := filepath.Rel(dir, d.Path)
			if err != nil {
				t.Fatal(err)
			}
			for _, file := range shown {
				if filepath.Dir(file) == rel {
					use(file)
				}
			}
		}
	}
}

func checkFormat(t *testing.T, src string) {
	t.Helper()
	if formatted := string(hclwrite.Format([]byte(src))); src != formatted {
		t.Errorf("not formatted as tend fmt does:\n%s", formatted)
	}
}

// writeFiles writes files, by their path in dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
