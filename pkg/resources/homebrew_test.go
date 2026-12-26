package resources

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// pkg is an installed formula or cask of a fake Homebrew.
type pkg struct {
	tap          string   // Homebrew's own by default
	dep          bool     // installed only as a dependency
	needs, casks []string // the formulae and, for a cask, the casks it needs
	pinned       bool
}

// brewPrefix are the files of a Homebrew with these formulae, casks and taps.
func brewPrefix(formulae, casks map[string]pkg, taps ...string) map[string]string {
	deps := func(names []string) []map[string]string {
		out := []map[string]string{}
		for _, n := range names {
			out = append(out, map[string]string{"full_name": n})
		}
		return out
	}
	receipt := func(p pkg, core string, needs any) string {
		raw, _ := json.Marshal(map[string]any{"installed_on_request": !p.dep, "runtime_dependencies": needs,
			"source": map[string]string{"tap": cmp.Or(p.tap, core), "version": "1.0"}})
		return string(raw)
	}
	files := map[string]string{}
	for name, p := range formulae {
		files["Cellar/"+name+"/1.0/"+brewReceiptName] = receipt(p, brewCore, deps(p.needs))
		if p.pinned {
			files["var/homebrew/pinned/"+name] = "-> ../../../Cellar/" + name + "/1.0"
		}
	}
	for name, p := range casks {
		files["Caskroom/"+name+"/.metadata/"+brewReceiptName] = receipt(p, brewCask, map[string]any{"formula": deps(p.needs), "cask": deps(p.casks)})
	}
	for _, tap := range taps {
		user, repo, _ := strings.Cut(tap, "/")
		files["Library/Taps/"+user+"/homebrew-"+repo+"/README.md"] = ""
	}
	return files
}

// declaring is a run whose config has these resources.
func declaring(t *testing.T, specs ...any) *resource.Ctx {
	return &resource.Ctx{Context: t.Context(), Declared: byID(specs...)}
}

func byID(specs ...any) map[string]any {
	m := map[string]any{}
	for _, spec := range specs {
		switch s := spec.(type) {
		case *BrewPackageSpec:
			m["brew_package "+s.Name] = s
		case *BrewCaskSpec:
			m["brew_cask "+s.Name] = s
		case *BrewTapSpec:
			m["brew_tap "+s.Name] = s
		}
	}
	return m
}

func formulaOf(name string) *BrewPackageSpec { return &BrewPackageSpec{Name: name} }

func TestHomebrewNormalize(t *testing.T) {
	for _, tc := range []struct {
		exclude []string
		want    string
	}{
		{nil, ""},
		{[]string{"jq", "python@*", "user/repo", "user/repo/*", "{a,b}"}, ""},
		{[]string{""}, "purge_exclude has an empty pattern"},
		{[]string{"[a"}, `purge_exclude pattern "[a" is not valid`},
	} {
		for _, purge := range []bool{false, true} {
			err := (&HomebrewSpec{PurgeUnmanaged: purge, PurgeExclude: tc.exclude}).Normalize()
			if got := fmt.Sprint(err); err != nil && got != tc.want || err == nil && tc.want != "" {
				t.Errorf("%q: %v, want %q", tc.exclude, err, tc.want)
			}
		}
	}
}

func TestHomebrewByHand(t *testing.T) {
	// app (of a tap) needs mid, which came for it, and mid needs lib, which a
	// person asked for as well.
	chain := map[string]pkg{
		"app": {tap: "a/b", needs: []string{"mid", "lib"}},
		"mid": {dep: true, needs: []string{"lib"}},
		"lib": {},
	}
	for _, tc := range []struct {
		name     string
		files    map[string]string
		c        func(c *resource.Ctx)
		declared []any
		exclude  []string
		purge    homebrewObserved
		stays    []string
	}{
		{name: "nothing installed"},
		{
			name: "all of it by hand",
			files: brewPrefix(map[string]pkg{"jq": {}, "tool": {tap: "a/b"}, "oniguruma": {dep: true}},
				map[string]pkg{"firefox": {}, "font": {dep: true}, "thing": {tap: "c/d"}}, "a/b", "c/d", "e/f"),
			purge: homebrewObserved{Formulae: []string{"jq", "a/b/tool"}, Casks: []string{"firefox", "c/d/thing"}, Taps: []string{"a/b", "c/d", "e/f"}},
		},
		{
			name: "all of it declared",
			files: brewPrefix(map[string]pkg{"jq": {}, "tool": {tap: "a/b"}},
				map[string]pkg{"firefox": {}, "thing": {tap: "c/d"}}, "a/b", "c/d"),
			declared: []any{formulaOf("jq"), formulaOf("a/b/tool"), &BrewCaskSpec{Name: "firefox"}, &BrewCaskSpec{Name: "c/d/thing"}, &BrewTapSpec{Name: "a/b"}, &BrewTapSpec{Name: "c/d"}},
		},
		{
			name:     "what the config keeps absent is that resource's",
			files:    brewPrefix(map[string]pkg{"jq": {}}, map[string]pkg{"firefox": {}}),
			declared: []any{&BrewPackageSpec{Name: "jq", Absent: true}, &BrewCaskSpec{Name: "firefox", Absent: true}},
		},
		{
			name:     "another tap's formula of the name",
			files:    brewPrefix(map[string]pkg{"jq": {tap: "a/b"}}, nil),
			declared: []any{formulaOf("jq")},
			purge:    homebrewObserved{Formulae: []string{"a/b/jq"}},
		},
		{
			name:     "a formula and a cask of one name",
			files:    brewPrefix(map[string]pkg{"docker": {}}, map[string]pkg{"docker": {}}),
			declared: []any{formulaOf("docker")},
			purge:    homebrewObserved{Casks: []string{"docker"}},
		},
		{
			name:  "they need each other alone",
			files: brewPrefix(map[string]pkg{"app": {needs: []string{"lib"}}, "lib": {}}, map[string]pkg{"viewer": {needs: []string{"lib"}, casks: []string{"base"}}, "base": {}}),
			purge: homebrewObserved{Formulae: []string{"app", "lib"}, Casks: []string{"base", "viewer"}},
		},
		{
			name:     "a declared one needs it",
			files:    brewPrefix(chain, nil, "a/b"),
			declared: []any{formulaOf("a/b/app")},
			stays:    []string{"lib (a/b/app needs it)", "the tap a/b (a/b/app is from it)"},
		},
		{
			name:  "a dependency of nothing that stays needs it",
			files: brewPrefix(chain, nil, "a/b"),
			purge: homebrewObserved{Formulae: []string{"a/b/app"}, Taps: []string{"a/b"}},
			stays: []string{"lib (mid needs it)"},
		},
		{
			name:    "an excluded one needs it",
			files:   brewPrefix(chain, nil, "a/b"),
			exclude: []string{"a/*/*"},
			stays:   []string{"lib (a/b/app needs it)", "the tap a/b (a/b/app is from it)"},
		},
		{
			name: "pinned, and what it needs",
			files: brewPrefix(map[string]pkg{"node": {pinned: true, needs: []string{"icu"}}, "icu": {}, "jq": {}, "held": {tap: "a/b", pinned: true}, "olddep": {dep: true, pinned: true}},
				nil, "a/b"),
			purge: homebrewObserved{Formulae: []string{"jq"}},
			stays: []string{"a/b/held (pinned)", "icu (node needs it)", "node (pinned)", "the tap a/b (a/b/held is from it)"},
		},
		{
			name: "a cask that stays needs it",
			files: brewPrefix(map[string]pkg{"lib": {}},
				map[string]pkg{"viewer": {needs: []string{"lib"}, casks: []string{"base"}}, "base": {}, "other": {}}),
			declared: []any{&BrewCaskSpec{Name: "viewer"}},
			purge:    homebrewObserved{Casks: []string{"other"}},
			stays:    []string{"lib (the cask viewer needs it)", "the cask base (the cask viewer needs it)"},
		},
		{
			name:     "one after the other",
			files:    brewPrefix(map[string]pkg{"a": {needs: []string{"b"}}, "b": {needs: []string{"c"}}, "c": {}}, nil),
			declared: []any{formulaOf("a")},
			stays:    []string{"b (a needs it)", "c (b needs it)"},
		},
		{
			name:     "the tap of a package that is still to be installed",
			files:    brewPrefix(nil, nil, "a/b", "c/d", "e/f"),
			declared: []any{formulaOf("a/b/tool"), &BrewCaskSpec{Name: "c/d/thing"}, &BrewPackageSpec{Name: "e/f/gone", Absent: true}},
			purge:    homebrewObserved{Taps: []string{"e/f"}},
			stays:    []string{"the tap a/b (a/b/tool is declared)", "the tap c/d (c/d/thing is declared)"},
		},
		{
			name:    "excluded",
			files:   brewPrefix(map[string]pkg{"jq": {}, "python@3.15": {}, "tool": {tap: "a/b"}}, map[string]pkg{"firefox": {}}, "a/b", "c/d"),
			exclude: []string{"python@*", "fire*", "c/d", "a/b/tool"},
			purge:   homebrewObserved{Formulae: []string{"jq"}},
			stays:   []string{"the tap a/b (a/b/tool is from it)"},
		},
		{
			name:    "a star is Homebrew's own alone",
			files:   brewPrefix(map[string]pkg{"jq": {}, "tool": {tap: "a/b"}}, map[string]pkg{"firefox": {}}, "a/b"),
			exclude: []string{"*"},
			purge:   homebrewObserved{Formulae: []string{"a/b/tool"}, Taps: []string{"a/b"}},
		},
		{
			name:  "Homebrew's own taps",
			files: brewPrefix(nil, nil, "homebrew/core", "homebrew/cask", "homebrew/other"),
			purge: homebrewObserved{Taps: []string{"homebrew/other"}},
		},
		{
			name:  "a tap on Intel",
			files: map[string]string{"Homebrew/Library/Taps/a/homebrew-b/x": "", "Homebrew/Library/Taps/.DS_Store": ""},
			purge: homebrewObserved{Taps: []string{"a/b"}},
		},
		{
			// The receipt of app has the names that lib and its tap had once.
			name: "renamed since",
			files: map[string]string{
				"Cellar/app/1.0/" + brewReceiptName:          `{"installed_on_request":true,"runtime_dependencies":[{"full_name":"a/b/old"}],"source":{"tap":"homebrew/core"}}`,
				"Cellar/lib/1.0/" + brewReceiptName:          `{"installed_on_request":true,"runtime_dependencies":[],"source":{"tap":"homebrew/core"}}`,
				"Cellar/old":                                 "-> lib",
				"Caskroom/new/.metadata/" + brewReceiptName:  `{"installed_on_request":true,"source":{"tap":"homebrew/cask"}}`,
				"Caskroom/was":                               "-> new",
				"Cellar/declared/1.0/" + brewReceiptName:     `{"installed_on_request":true,"source":{"tap":"homebrew/core"}}`,
				"Cellar/declared-old":                        "-> declared",
				"Caskroom/bare/.metadata/1.0/2024/x/bare.rb": "",
			},
			declared: []any{formulaOf("app"), formulaOf("declared-old"), &BrewCaskSpec{Name: "was"}, &BrewCaskSpec{Name: "a/b/bare"}},
			stays:    []string{"lib (app needs it)"},
		},
		{
			name:  "what leaves the config is left to its removal, and keeps what it needs",
			files: brewPrefix(map[string]pkg{"app": {tap: "a/b", needs: []string{"lib"}}, "lib": {}, "jq": {}}, map[string]pkg{"firefox": {}}, "a/b", "c/d"),
			c: func(c *resource.Ctx) {
				c.Removing = byID(formulaOf("a/b/app"), &BrewCaskSpec{Name: "firefox"}, &BrewTapSpec{Name: "c/d"})
			},
			purge: homebrewObserved{Formulae: []string{"jq"}},
			stays: []string{"lib (a/b/app needs it)", "the tap a/b (a/b/app is from it)"},
		},
		{
			name:     "what is forgotten is nobody's",
			files:    brewPrefix(map[string]pkg{"jq": {}, "tool": {}}, nil),
			declared: []any{formulaOf("jq"), formulaOf("tool")},
			c:        func(c *resource.Ctx) { c.Forgotten = map[string]bool{"brew_package jq": true} },
			purge:    homebrewObserved{Formulae: []string{"jq"}},
		},
		{
			name: "casks are ignored, and keep what they need",
			files: brewPrefix(map[string]pkg{"lib": {}, "jq": {}},
				map[string]pkg{"viewer": {tap: "a/b", needs: []string{"lib"}, casks: []string{"base"}}, "base": {}}, "a/b", "c/d"),
			c:     func(c *resource.Ctx) { c.Ignored = map[string]any{"casks": nil} },
			purge: homebrewObserved{Formulae: []string{"jq"}, Taps: []string{"c/d"}},
			stays: []string{"lib (the cask a/b/viewer needs it)", "the cask base (ignore_changes has casks)", "the cask a/b/viewer (ignore_changes has casks)", "the tap a/b (the cask a/b/viewer is from it)"},
		},
		{
			name:  "formulae and taps are ignored",
			files: brewPrefix(map[string]pkg{"jq": {}}, map[string]pkg{"firefox": {}}, "a/b"),
			c:     func(c *resource.Ctx) { c.Ignored = map[string]any{"formulae": nil, "taps": nil} },
			purge: homebrewObserved{Casks: []string{"firefox"}},
			stays: []string{"jq (ignore_changes has formulae)", "the tap a/b (ignore_changes has taps)"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := declaring(t, tc.declared...)
			if tc.c != nil {
				tc.c(c)
			}
			h, err := fakeBrew(t, tc.files).byHand(c, tc.exclude)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(h.purge.Formulae)
			slices.Sort(tc.purge.Formulae)
			if !reflect.DeepEqual(h.purge, tc.purge) || !slices.Equal(h.stays, tc.stays) {
				t.Errorf("purge %+v, stays %q\nwant  %+v, stays %q", h.purge, h.stays, tc.purge, tc.stays)
			}
		})
	}
}

// brewScript is a brew that removes what it is told to, and says what it was
// asked in the file log.
const brewScript = `#!/bin/sh
cd "$(dirname "$0")/.." || exit 1
case $1 in
tap-info) printf '[{"installed":true,"trusted":false,"remote":"x"}]'; exit ;;
esac
echo "$*" >>log
verb=$1; shift
case "$verb $1" in
"uninstall --formula") shift 2; for f; do rm -r "Cellar/$f" || exit 1; done ;;
"uninstall --cask") rm -r "Caskroom/${2##*/}" ;;
"untap "*) rm -r "Library/Taps/${1%/*}/homebrew-${1#*/}" ;;
*) exit 1 ;;
esac
`

// brewOnHost makes a Homebrew with these files the host's, and returns a
// function that gives what its brew was asked since the last call.
func brewOnHost(t *testing.T, files map[string]string) func() string {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("Homebrew does not run as root")
	}
	files["bin/brew"] = brewScript
	b := fakeBrew(t, files)
	if err := os.Chmod(b.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	was := brewPrefixes
	brewPrefixes = []string{b.root.Name()}
	t.Cleanup(func() { brewPrefixes = was })
	log := filepath.Join(b.root.Name(), "log")
	return func() string {
		out, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		os.Remove(log)
		return string(out)
	}
}

// TestHomebrewPurge removes much at once, which no test on a Mac may do.
func TestHomebrewPurge(t *testing.T) {
	formulae, casks := map[string]pkg{
		"tailscale": {}, "go": {},
		"node": {pinned: true, needs: []string{"icu"}}, "icu": {},
		"app": {tap: "a/b", needs: []string{"mid", "lib"}}, "mid": {tap: "a/b", needs: []string{"lib"}}, "lib": {needs: []string{"zlib"}},
		"zlib": {dep: true},
	}, map[string]pkg{
		"base": {}, "viewer": {casks: []string{"base"}}, "wide": {needs: []string{"lib"}, casks: []string{"viewer", "base"}}, "kept": {},
	}
	var many []string
	for i := range 60 {
		name := fmt.Sprintf("tool%02d", i)
		formulae[name], many = pkg{}, append(many, name)
	}
	asked := brewOnHost(t, brewPrefix(formulae, casks, "a/b", "c/d"))
	c := declaring(t, formulaOf("tailscale"), formulaOf("go"), &BrewCaskSpec{Name: "kept"})
	var logged []string
	c.Log = func(msg string) { logged = append(logged, msg) }

	// Without purge_unmanaged: noted, and nothing is observed or done.
	list := &HomebrewSpec{}
	o, ok, err := homebrewImpl{}.Read(c, list)
	if err != nil || !ok || !reflect.DeepEqual(o, homebrewObserved{}) {
		t.Fatalf("list: %+v, %t, %v", o, ok, err)
	}
	notes, err := homebrewImpl{}.Survey(c, list)
	want := []string{
		"no resource declares a/b/app, lib, a/b/mid, " + strings.Join(many, ", ") + ", the cask base, the cask viewer, the cask wide, the tap a/b, the tap c/d; purge_unmanaged = true would remove what is listed here",
		"no resource declares these, but a purge leaves them: icu (node needs it), node (pinned)",
	}
	if err != nil || !slices.Equal(notes, want) {
		t.Fatalf("notes %q, %v\nwant  %q", notes, err, want)
	}
	if _, err := (homebrewImpl{}).Create(c, list, &o); err != nil {
		t.Fatal(err)
	}
	if got := asked(); got != "" {
		t.Fatalf("without purge_unmanaged: %s", got)
	}

	purge := &HomebrewSpec{PurgeUnmanaged: true}
	if o, _, err = (homebrewImpl{}).Read(c, purge); err != nil {
		t.Fatal(err)
	}
	if notes, err = (homebrewImpl{}).Survey(c, purge); err != nil || !slices.Equal(notes, want[1:]) {
		t.Fatalf("notes %q, %v", notes, err)
	}
	// No plan, no purge.
	if err := (homebrewImpl{}).Update(c, purge, o, struct{}{}); err != nil || asked() != "" {
		t.Fatalf("purged what no plan listed: %v", err)
	}
	if _, err := (homebrewImpl{}).Preview(c, purge); err != nil {
		t.Fatal(err)
	}
	// Two that came after the plan.
	late, _, err := homebrewImpl{}.Read(c, purge)
	if err != nil {
		t.Fatal(err)
	}
	late.Formulae, late.Taps = append(late.Formulae, "late"), append(late.Taps, "l/ate")
	logged = nil
	if _, err := (homebrewImpl{}).Create(c, purge, &late); err != nil {
		t.Fatal(err)
	}
	if got, want := asked(), "uninstall --cask wide\nuninstall --cask viewer\nuninstall --cask base\n"+
		"uninstall --formula --force app lib mid "+strings.Join(many, " ")+"\nuntap a/b\nuntap c/d\n"; got != want {
		t.Fatalf("asked brew\n%swant\n%s", got, want)
	}
	for _, want := range []string{"leaving late: the plan did not list it, the next one does", "leaving l/ate: the plan did not list it, the next one does"} {
		if !slices.Contains(logged, want) {
			t.Errorf("log %q, want %q in it", logged, want)
		}
	}

	if o, _, err = (homebrewImpl{}).Read(c, purge); err != nil || !reflect.DeepEqual(o, homebrewObserved{}) {
		t.Fatalf("after the purge: %+v, %v", o, err)
	}
	left, err := os.ReadDir(filepath.Join(brewPrefixes[0], "Cellar"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range left {
		names = append(names, e.Name())
	}
	if want := []string{"go", "icu", "node", "tailscale", "zlib"}; !slices.Equal(names, want) {
		t.Fatalf("left %q, want %q", names, want)
	}
}

// TestHomebrewPurgeFails: a brew that leaves what it was to remove ends the
// purge there.
func TestHomebrewPurgeFails(t *testing.T) {
	asked := brewOnHost(t, brewPrefix(map[string]pkg{"jq": {}}, map[string]pkg{"firefox": {}}, "a/b"))
	bin := filepath.Join(brewPrefixes[0], "bin/brew")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$*\" >>\"$(dirname \"$0\")/../log\"\necho it is pinned\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c, purge := declaring(t), &HomebrewSpec{PurgeUnmanaged: true}
	if _, err := (homebrewImpl{}).Preview(c, purge); err != nil {
		t.Fatal(err)
	}
	o, _, err := homebrewImpl{}.Read(c, purge)
	if err != nil {
		t.Fatal(err)
	}
	err = homebrewImpl{}.Update(c, purge, o, struct{}{})
	if err == nil || !strings.Contains(err.Error(), "brew uninstall left firefox:\nit is pinned") {
		t.Fatalf("err = %v", err)
	}
	if got := asked(); got != "uninstall --cask firefox\n" {
		t.Fatalf("asked brew %s", got)
	}
}

// Without Homebrew there is nothing to declare.
func TestHomebrewMissing(t *testing.T) {
	was := brewPrefixes
	brewPrefixes = []string{t.TempDir()}
	t.Cleanup(func() { brewPrefixes = was })
	c, purge := declaring(t), &HomebrewSpec{PurgeUnmanaged: true}
	o, ok, err := homebrewImpl{}.Read(c, purge)
	if err != nil || !ok || !reflect.DeepEqual(o, homebrewObserved{}) {
		t.Errorf("read %+v, %t, %v", o, ok, err)
	}
	if notes, err := (homebrewImpl{}).Survey(c, purge); err != nil || notes != nil {
		t.Errorf("notes %q, %v", notes, err)
	}
}

// A tap that leaves the config goes when homebrew purges what is from it.
func TestBrewTapAfterPurge(t *testing.T) {
	brewOnHost(t, brewPrefix(map[string]pkg{"tool": {tap: "a/b"}}, map[string]pkg{"thing": {tap: "a/b"}}, "a/b"))
	c, tap := declaring(t), []*BrewTapSpec{{Name: "a/b"}}
	c.Removing = byID(tap[0])
	checks, err := brewTapImpl{}.CheckRemovals(c, tap)
	if err != nil || !strings.Contains(checks[0].Problem, "a/b/tool, a/b/thing are installed from it") {
		t.Fatalf("without a purge: %+v, %v", checks, err)
	}
	if _, err := (homebrewImpl{}).Preview(c, &HomebrewSpec{PurgeUnmanaged: true}); err != nil {
		t.Fatal(err)
	}
	if checks, err = (brewTapImpl{}).CheckRemovals(c, tap); err != nil || checks[0].Problem != "" || checks[0].Takes != nil {
		t.Fatalf("with a purge: %+v, %v", checks, err)
	}
}
