package main

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

const modulePath = "github.com/pimlicolabs/tendctl"

// registry lists every resource type.
const registry = "pkg/resources.Registry"

// tools are the directories of programs that no host of the tests runs: the
// generator of the site's reference, the runner of the e2e tests, this one,
// and the examples of the SDK's guide, which has each in a directory of its
// own. The resource types of an example's provider are not tend's.
var tools = []string{"internal/docs", "scripts/e2e", "e2e/pick", "examples/sdk"}

// shared is how many resource types may reach a declaration before it counts
// as shared by all. The tests of so many types are most of the suite, and a
// lifecycle test of each type tells nearly as much.
const shared = 8

// engineFiles are the test files about what every type gets from the engine
// and the config language, whatever type their own configs use.
var engineFiles = []string{
	"apt_batch_test.go",
	"cancel_test.go",
	"e2e_test.go",
	"fileset_test.go",
	"fleet_test.go",
	"hidden_file_test.go",
	"ignore_changes_test.go",
	"mac_test.go",
	"nss_test.go",
	"package_replace_test.go",
	"resources_test.go",
	"shared_paths_test.go",
	"trigger_test.go",
	"user_links_test.go",
}

// extraCoreTests are the tests among those of a type that also cover the
// engine or the test harness. A test written for a change of pkg/engine
// belongs here, or in one of engineFiles.
var extraCoreTests = []string{
	// What another resource takes over, and in whose name.
	"TestFileBlockSwapMarkers",
	"TestSupervisorProgramFileHandedOver",
	"TestSystemdUnitFileFromAFile",
	// The order of removals.
	"TestArchiveRemovesALinkInsideWithIt",
	"TestCronJobRemovedOnceCronIsBack",
	"TestDirectoryRemovedWhileAdoptedFileMovesOut",
	"TestFileBlockCreatedFileGoesLast",
	"TestFlatpakRemoteLeavesWithItsDependency",
	"TestUvPythonLeavesOnceUvIsBack",
	// What a removal takes along, and what stays.
	"TestAptPackageRemovalTakesDependents",
	"TestDnfPackageRemovalTakesDependents",
	"TestGroupForgottenWithItsUser",
	"TestGroupOfTheLoginUsersSudoStays",
	// What an earlier change of the same apply does to a resource.
	"TestArchiveTakesBackItsPaths",
	"TestCronJobInALoadedCrontab",
	"TestGitBareRepoHookLeaves",
	"TestPipPackageChangedWithItsVenv",
	// What is due to something that was there before tend.
	"TestCargoPackageSomeExecutables",
	// Records, and the lifecycle in them.
	"TestCronJobForgottenWithoutCrontab",
	"TestFileLineRegexpChangeKeepsThePlace",
	"TestUserCreatedButNotReadBack",
	// Imports.
	"TestCronJobImport",
	"TestCronJobMarkerDeletedByHand",
	"TestCronJobRemovedWithoutItsMarker",
	// Objects that the config must order.
	"TestGroupUserOfItsNameComesAfter",
	// Setup that depended on how long each SSH command took.
	"TestFirewallFoundOn",
	"TestSwapFileOpenToOthers",
	"TestSystemdServiceInstallChanged",
	"TestSystemdServiceTriggers",
}

// pairs are the lifecycle tests of types that one test takes through their
// lives together, so that none has the name of one: an image is pulled with a
// login, and a container ties a network to a volume.
var pairs = map[string]string{
	"docker_image":   "TestDockerImageAndLogin",
	"docker_login":   "TestDockerImageAndLogin",
	"docker_network": "TestDockerNetworkAndVolume",
	"docker_volume":  "TestDockerNetworkAndVolume",
}

// suite is what the source says about the e2e tests and what they cover.
// Declarations are named by their directory and name, such as
// "pkg/resources.fileImpl.Read".
type suite struct {
	// registered are the names of the resource types, and defines the
	// declarations that define them.
	registered []string
	defines    map[string]string
	// decls holds every declaration outside e2e.
	decls map[string]bool
	// types are the resource types that reach a declaration.
	types map[string]map[string]bool
	// engine holds the declarations tend reaches other than through a type.
	engine map[string]bool
	// harness holds the declarations of the e2e package that every test
	// needs: TestMain, and what it uses.
	harness map[string]bool
	// tests are the e2e tests by name.
	tests map[string]*test
}

type test struct {
	file string
	// decls are the declarations of the e2e package the test reaches, itself
	// included, and strings their string literals.
	decls   map[string]bool
	strings []string
	// types are the resource types in the test's configs.
	types map[string]bool
}

// source is a graph of declarations.
type source struct {
	// uses are the declarations each declaration mentions.
	uses map[string]map[string]bool
	// strings are the string literals of each declaration.
	strings map[string][]string
	// defines maps the declaration of a resource type to the type's name.
	defines map[string]string
	// files are the files of the declarations, without their directory.
	files map[string]string
}

// mode reads the module's own packages from source, and what they import from
// the build cache.
const mode = packages.NeedName | packages.NeedModule | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedSyntax |
	packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports

// load reads the module at root as goos builds it.
func load(root, goos string) (*suite, error) {
	tend, err := read(root, goos, false, "./...")
	if err != nil {
		return nil, err
	}
	e2e, err := read(root, goos, true, "./e2e")
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(tend.defines, func(decl, _ string) bool { return ofTool(decl) })

	s := &suite{defines: tend.defines, decls: map[string]bool{}, types: map[string]map[string]bool{}, tests: map[string]*test{}}
	isType := func(decl string) bool { return tend.defines[decl] != "" }
	names := map[string]bool{}
	for decl, name := range tend.defines {
		names[name] = true
		for d := range tend.reach(isType, decl) {
			if s.types[d] == nil {
				s.types[d] = map[string]bool{}
			}
			s.types[d][name] = true
		}
	}
	s.registered = sorted(names)
	var entries []string
	for decl := range tend.uses {
		s.decls[decl] = true
		if (strings.HasSuffix(decl, ".main") || strings.HasSuffix(decl, ".init")) && !ofTool(decl) {
			entries = append(entries, decl)
		}
	}
	// The tests drive the engine themselves too.
	for _, uses := range e2e.uses {
		for d := range uses {
			if !strings.HasPrefix(d, "e2e.") {
				entries = append(entries, d)
			}
		}
	}
	s.engine = tend.reach(isType, entries...)

	outside := func(d string) bool { return !strings.HasPrefix(d, "e2e.") }
	s.harness = e2e.reach(outside, "e2e.TestMain")
	for decl, file := range e2e.files {
		name, ok := strings.CutPrefix(decl, "e2e.Test")
		if !ok || name == "Main" || !strings.HasSuffix(file, "_test.go") {
			continue
		}
		t := &test{file: file, decls: e2e.reach(outside, decl)}
		for d := range t.decls {
			t.strings = append(t.strings, e2e.strings[d]...)
		}
		t.types = typesIn(t.strings, names)
		s.tests["Test"+name] = t
	}
	if len(names) == 0 || len(s.tests) == 0 {
		return nil, fmt.Errorf("%s has %d resource types and %d e2e tests", root, len(names), len(s.tests))
	}
	return s, nil
}

// onMac are the declarations by which a test says that it runs on the Mac.
var onMac = []string{"e2e.macHosts", "e2e.hosts.andMac"}

// onlyMac leaves out the tests that do not run on the Mac.
func (s *suite) onlyMac() {
	maps.DeleteFunc(s.tests, func(_ string, t *test) bool {
		return !slices.ContainsFunc(onMac, func(d string) bool { return t.decls[d] })
	})
}

// ofTool reports whether a declaration belongs to one of tools.
func ofTool(decl string) bool {
	return slices.ContainsFunc(tools, func(dir string) bool {
		return strings.HasPrefix(decl, dir+".") || strings.HasPrefix(decl, dir+"/")
	})
}

var (
	block   = regexp.MustCompile(`(?m)^\s*([a-z][a-z0-9_]*) +(?:"[^"\n]*(?:" *\{|"?\z)|%\S+ *\{)`)
	address = regexp.MustCompile(`\b([a-z][a-z0-9_]*)\.[\w-]+(?:\[[^\]]*\])?:[a-z]`)
)

// typesIn finds the resource types that a test's strings name: in a block of
// a config, in the address of a planned change, or alone, as an argument.
func typesIn(strs []string, names map[string]bool) map[string]bool {
	found := map[string]bool{}
	add := func(s string) {
		if names[s] {
			found[s] = true
		}
	}
	for _, s := range strs {
		add(s)
		for _, m := range slices.Concat(block.FindAllStringSubmatch(s, -1), address.FindAllStringSubmatch(s, -1)) {
			add(m[1])
		}
	}
	return found
}

// reach is what the declarations in from lead to, themselves included,
// without going on to those that stop.
func (s *source) reach(stop func(decl string) bool, from ...string) map[string]bool {
	seen := map[string]bool{}
	for _, d := range from {
		seen[d] = true
	}
	for queue := from; len(queue) > 0; {
		d := queue[0]
		queue = queue[1:]
		for u := range s.uses[d] {
			if !seen[u] && !stop(u) {
				seen[u] = true
				queue = append(queue, u)
			}
		}
	}
	return seen
}

// read loads the packages that pattern matches, for goos, and those with
// their tests when tests is set.
func read(root, goos string, tests bool, pattern string) (*source, error) {
	pkgs, err := packages.Load(&packages.Config{
		Dir: root, Mode: mode, Tests: tests,
		Env: append(os.Environ(), "GOOS="+goos, "GOARCH=amd64", "CGO_ENABLED=0"),
	}, pattern)
	if err != nil {
		return nil, err
	}
	if len(pkgs) == 0 {
		// Load does not say why it finds nothing, such as a broken go.sum.
		cmd := exec.Command("go", "list", pattern)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		return nil, fmt.Errorf("go list %s: %v: %s", pattern, err, bytes.TrimSpace(out))
	}
	var errs []error
	// The errors package calls these through interfaces inside its functions,
	// which the loop below does not see.
	methods := map[string]bool{"Error": true, "Unwrap": true, "Is": true, "As": true}
	seen := map[*types.Package]bool{}
	for _, p := range pkgs {
		for _, e := range p.Errors {
			errs = append(errs, e)
		}
		interfaceMethods(methods, seen, p.Types)
		// Interfaces without a name too, such as in a type assertion.
		for _, tv := range p.TypesInfo.Types {
			if i, ok := tv.Type.(*types.Interface); ok && tv.IsType() {
				addMethods(methods, i)
			}
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	s := &source{uses: map[string]map[string]bool{}, strings: map[string][]string{}, defines: map[string]string{}, files: map[string]string{}}
	for _, p := range pkgs {
		if p.Module == nil {
			continue // the test binary's main
		}
		for _, f := range p.Syntax {
			for _, d := range f.Decls {
				s.add(p, d, methods)
			}
		}
	}
	return s, nil
}

// interfaceMethods adds the names of the methods in the interfaces of p and
// of what it imports: a type has them called without anything naming the
// type's own method.
func interfaceMethods(names map[string]bool, seen map[*types.Package]bool, p *types.Package) {
	if seen[p] {
		return
	}
	seen[p] = true
	for _, n := range p.Scope().Names() {
		if o, ok := p.Scope().Lookup(n).(*types.TypeName); ok {
			if i, ok := o.Type().Underlying().(*types.Interface); ok {
				addMethods(names, i)
			}
		}
	}
	for _, imported := range p.Imports() {
		interfaceMethods(names, seen, imported)
	}
}

func addMethods(names map[string]bool, i *types.Interface) {
	for m := range i.Methods() {
		names[m.Id()] = true
	}
}

// add adds a declaration of p.
func (s *source) add(p *packages.Package, d ast.Decl, methods map[string]bool) {
	switch d := d.(type) {
	case *ast.FuncDecl:
		o := p.TypesInfo.Defs[d.Name].(*types.Func)
		decl := declName(o)
		s.body(p, decl, d)
		if o.Signature().Recv() != nil && methods[o.Id()] {
			t := decl[:strings.LastIndex(decl, ".")]
			if s.uses[t] == nil {
				s.uses[t] = map[string]bool{}
			}
			s.uses[t][decl] = true
		}
	case *ast.GenDecl:
		for _, spec := range d.Specs {
			switch spec := spec.(type) {
			case *ast.TypeSpec:
				s.body(p, declName(p.TypesInfo.Defs[spec.Name]), spec.Type)
			case *ast.ValueSpec:
				for i, n := range spec.Names {
					decl := declName(p.TypesInfo.Defs[n])
					s.body(p, decl, n) // a constant can have neither type nor value
					if spec.Type != nil {
						s.body(p, decl, spec.Type)
					}
					if len(spec.Values) == len(spec.Names) {
						s.body(p, decl, spec.Values[i])
						if name := defined(p, spec.Values[i]); name != "" {
							s.defines[decl] = name
						}
					} else {
						for _, v := range spec.Values {
							s.body(p, decl, v)
						}
					}
				}
			}
		}
	}
}

// body adds what a part of a declaration mentions.
func (s *source) body(p *packages.Package, decl string, n ast.Node) {
	if _, ok := s.uses[decl]; !ok {
		s.uses[decl] = map[string]bool{}
	}
	s.files[decl] = filepath.Base(p.Fset.Position(n.Pos()).Filename)
	command := map[ast.Expr]bool{} // the words of commands, such as docker's exec, are no config
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
				if f, ok := p.TypesInfo.Uses[sel.Sel].(*types.Func); ok && f.FullName() == "os/exec.Command" {
					for _, a := range n.Args {
						command[a] = true
					}
				}
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING && !command[n] {
				lit, _ := strconv.Unquote(n.Value)
				s.strings[decl] = append(s.strings[decl], lit)
			}
		case *ast.Ident:
			o := p.TypesInfo.Uses[n]
			if o == nil || o.Pkg() == nil || !strings.HasPrefix(o.Pkg().Path(), modulePath+"/") {
				return true
			}
			_, isFunc := o.(*types.Func)
			if isFunc || o.Parent() == o.Pkg().Scope() {
				s.uses[decl][declName(o)] = true
			}
		}
		return true
	})
}

// declName names a function, method, type, variable or constant of the
// module as compare does: by its directory and name, a method's after its
// type's.
func declName(o types.Object) string {
	name := o.Name()
	if f, ok := o.(*types.Func); ok {
		if recv := f.Origin().Signature().Recv(); recv != nil {
			t := recv.Type()
			if p, ok := t.(*types.Pointer); ok {
				t = p.Elem()
			}
			if named, ok := t.(*types.Named); ok {
				name = named.Obj().Name() + "." + name
			}
		}
	}
	return strings.TrimPrefix(o.Pkg().Path(), modulePath+"/") + "." + name
}

// defined is the name of the resource type that a call of resource.Define
// in e defines.
func defined(p *packages.Package, e ast.Expr) (name string) {
	ast.Inspect(e, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		fun := call.Fun
		if x, ok := fun.(*ast.IndexListExpr); ok {
			fun = x.X
		}
		if sel, ok := fun.(*ast.SelectorExpr); ok {
			fun = sel.Sel
		}
		id, ok := fun.(*ast.Ident)
		if !ok {
			return true
		}
		if o, ok := p.TypesInfo.Uses[id].(*types.Func); ok && declName(o) == "pkg/resource.Define" {
			if v := p.TypesInfo.Types[call.Args[0]].Value; v != nil && v.Kind() == constant.String {
				name = constant.StringVal(v)
			}
		}
		return true
	})
	return name
}

// sorted lists a set in order.
func sorted(set map[string]bool) []string { return slices.Sorted(maps.Keys(set)) }
