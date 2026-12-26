package resources

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// The receipts and outputs below are Homebrew 7.0.22's, without the fields
// that nothing here reads.

const (
	receiptApp = `{"homebrew_version":"7.0.22","installed_as_dependency":false,"installed_on_request":true,
"runtime_dependencies":[{"full_name":"tend/e2e/tend-lib","version":"1.0","revision":0,"pkg_version":"1.0","declared_directly":true}],
"source":{"spec":"stable","versions":{"stable":"1.0","head":null},"path":"/opt/homebrew/Library/Taps/tend/homebrew-e2e/Formula/tend-app.rb","tap":"tend/e2e"}}`
	receiptLib    = `{"installed_on_request":false,"runtime_dependencies":[],"source":{"tap":"tend/e2e"}}`
	receiptTop    = `{"installed_on_request":true,"runtime_dependencies":[{"full_name":"tend/e2e/tend-app"},{"full_name":"tend/e2e/tend-lib","declared_directly":false}],"source":{"tap":"tend/e2e"}}`
	receiptSqlite = `{"installed_on_request":false,"runtime_dependencies":[{"full_name":"readline","version":"8.3.6","revision":0,"bottle_rebuild":0,"pkg_version":"8.3.6","declared_directly":true,"compatibility_version":1}],
"source":{"spec":"stable","versions":{"stable":"3.55.0","head":null,"version_scheme":0},"tap":"homebrew/core"}}`
	// It needs one formula that was renamed since, by its old name and its new one.
	receiptUser = `{"installed_on_request":true,"runtime_dependencies":[{"full_name":"a/b/old"},{"full_name":"new"}],"source":{"tap":"homebrew/core"}}`
	receiptCask = `{"homebrew_version":"7.0.22","loaded_from_api":false,"installed_on_request":true,"runtime_dependencies":{},
"source":{"tap":"tend/e2e","version":"1.0"},"uninstall_artifacts":[{"app":["TendTest.app"]}]}`
)

// fakeBrew is a Homebrew whose prefix holds files. A value that starts with
// "-> " is a link.
func fakeBrew(t *testing.T, files map[string]string) *homebrew {
	t.Helper()
	prefix := t.TempDir()
	for name, content := range files {
		path := filepath.Join(prefix, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		if to, ok := strings.CutPrefix(content, "-> "); ok {
			err = os.Symlink(to, path)
		} else {
			err = os.WriteFile(path, []byte(content), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return &homebrew{bin: filepath.Join(prefix, "bin/brew"), uid: 501, root: root}
}

func TestBrewFormula(t *testing.T) {
	b := fakeBrew(t, map[string]string{
		"Cellar/tend-app/1.0/INSTALL_RECEIPT.json": receiptApp,
		"opt/tend-app":                              "-> ../Cellar/tend-app/1.0",
		"var/homebrew/pinned/tend-app":              "-> ../../../Cellar/tend-app/1.0",
		"Cellar/sqlite/3.55.0/INSTALL_RECEIPT.json": receiptSqlite,
		"opt/sqlite":                                "-> ../Cellar/sqlite/3.55.0",
		"opt/sqlite3":                               "-> ../Cellar/sqlite/3.55.0",
		// Two versions: the one in use counts, also when it is the older one.
		"Cellar/two/1.0/INSTALL_RECEIPT.json": receiptLib,
		"Cellar/two/2.0/INSTALL_RECEIPT.json": receiptApp,
		"opt/two":                             "-> ../Cellar/two/1.0",
		// Renamed by brew migrate.
		"Cellar/new/1.0/INSTALL_RECEIPT.json": `{"installed_on_request":true,"runtime_dependencies":null,"source":{"tap":"homebrew/core"}}`,
		"Cellar/old":                          "-> new",
		// What an interrupted install can leave.
		"Cellar/half/1.0/bin/half": "",
		// After brew unlink; one that brew does not link by itself; one of
		// which brew links nothing yet, since it has only its receipt.
		"Cellar/loose/1.0/INSTALL_RECEIPT.json":  receiptUser,
		"Cellar/loose/1.0/.brew/loose.rb":        "class Loose < Formula\n  desc \"Not keg_only\"\nend\n",
		"Cellar/keg/1.0/INSTALL_RECEIPT.json":    receiptUser,
		"Cellar/keg/1.0/.brew/keg.rb":            "class Keg < Formula\n  keg_only :provided_by_macos\nend\n",
		"Cellar/linked/1.0/INSTALL_RECEIPT.json": receiptUser,
		"Cellar/linked/1.0/.brew/linked.rb":      "class Linked < Formula\nend\n",
		"var/homebrew/linked/linked":             "-> ../../../Cellar/linked/1.0",
	})
	app := formula{Rack: "tend-app", Name: "tend/e2e/tend-app", OnRequest: true, Deps: []string{"tend-lib"}, Pinned: true}
	user := func(name string, unlinked bool) *formula {
		return &formula{Rack: name, Name: name, OnRequest: true, Deps: []string{"new", "new"}, Unlinked: unlinked}
	}
	sqlite := formula{Rack: "sqlite", Name: "sqlite", Deps: []string{"readline"}}
	renamed := formula{Rack: "new", Name: "new", OnRequest: true, Deps: []string{}}
	for name, want := range map[string]*formula{
		"tend/e2e/tend-app": &app,
		"tend-app":          nil, // another tap's
		"other/x/tend-app":  nil,
		"sqlite":            &sqlite,
		"sqlite3":           nil, // an alias
		"tend/e2e/two":      {Rack: "two", Name: "tend/e2e/two", Deps: []string{}},
		"new":               &renamed,
		"old":               &renamed,
		"half":              nil,
		"loose":             user("loose", true),
		"keg":               user("keg", false),
		"linked":            user("linked", false),
		"none":              nil,
	} {
		f, ok, err := b.formula(name)
		if err != nil || ok != (want != nil) || ok && !reflect.DeepEqual(f, *want) {
			t.Errorf("%s: %+v, %v, %v, want %+v", name, f, ok, err, want)
		}
	}
	all, err := b.formulae()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range all {
		names = append(names, f.Name)
	}
	if want := []string{"keg", "linked", "loose", "new", "sqlite", "tend/e2e/tend-app", "tend/e2e/two"}; !slices.Equal(names, want) {
		t.Errorf("formulae: %q, want %q", names, want)
	}

	b = fakeBrew(t, map[string]string{"Cellar/x/1.0/INSTALL_RECEIPT.json": "{"})
	if _, _, err := b.formula("x"); err == nil || !strings.Contains(err.Error(), "Cellar/x/1.0/INSTALL_RECEIPT.json") {
		t.Errorf("a broken receipt: %v", err)
	}
	// A Homebrew that never installed anything has no Cellar.
	if all, err := fakeBrew(t, nil).formulae(); err != nil || len(all) > 0 {
		t.Errorf("empty: %v, %v", all, err)
	}
}

func TestBrewCask(t *testing.T) {
	apps := t.TempDir()
	there, gone := filepath.Join(apps, "TendTest.app"), filepath.Join(apps, "TendAuto.app")
	if err := os.Mkdir(there, 0o755); err != nil {
		t.Fatal(err)
	}
	b := fakeBrew(t, map[string]string{
		"Caskroom/tend-test/.metadata/INSTALL_RECEIPT.json": receiptCask,
		"Caskroom/tend-test/1.0/TendTest.app":               "-> " + there,
		"Caskroom/tend-auto/.metadata/INSTALL_RECEIPT.json": `{"installed_on_request":true,"source":{"tap":"homebrew/cask","version":"1.0"},
"runtime_dependencies":{"formula":[{"full_name":"sqlite"}],"cask":[{"full_name":"tend/e2e/tend-test"}]},
"uninstall_artifacts":[{"uninstall":[{"quit":"x"}]},{"app":["TendTest.app",{"target":"TendAuto.app"}]}]}`,
		"Caskroom/tend-auto/1.0/TendTest.app": "-> " + gone,
		"Caskroom/tend-old":                   "-> tend-auto", // renamed by brew migrate
		// Without a receipt: installed by an old Homebrew, and a failed install.
		"Caskroom/bare/.metadata/1.0/20240101000000.000/Casks/bare.rb": "",
		"Caskroom/failed/.metadata/config.json":                        "{}",
		"Caskroom/bare/1.0/TendTest.app":                               "-> " + there,
		"Caskroom/bare/1.0/Other.app":                                  "-> " + gone,
		"Caskroom/bare/1.0/README":                                     "",
		// Commands that brew links: one is gone, of one tend cannot tell the place.
		"Caskroom/tool/.metadata/INSTALL_RECEIPT.json": `{"installed_on_request":true,"source":{"tap":"homebrew/cask","version":"1.0"},"runtime_dependencies":{"cask":[{"full_name":"tend-old"}]},
"uninstall_artifacts":[{"binary":["$APPDIR/Tool.app/Contents/tool"]},{"binary":["x/other",{"target":"gone"}]},{"binary":["y",{"target":"~/bin/y"}]},{"binary":["z",{"target":"` + there + `"}]}]}`,
		"bin/tool": "-> ../Caskroom/tool/1.0/nowhere",
	})
	test := cask{Name: "tend/e2e/tend-test", OnRequest: true, Formulae: []string{}, Casks: []string{}, Apps: []string{there}}
	auto := cask{Name: "tend-auto", OnRequest: true, Formulae: []string{"sqlite"}, Casks: []string{"tend-test"}, Apps: []string{gone}, Missing: []string{gone}}
	bare := cask{Name: "bare", OnRequest: true, Bare: true, Apps: []string{gone, there}, Missing: []string{gone}}
	tool := cask{Name: "tool", OnRequest: true, Formulae: []string{}, Casks: []string{"tend-auto"}, Missing: []string{filepath.Join(b.root.Name(), "bin/gone")}}
	for name, want := range map[string]*cask{
		"tend/e2e/tend-test": &test,
		"tend-test":          nil,
		"tend-auto":          &auto,
		"tend-old":           &auto,
		"bare":               &bare,
		"user/repo/bare":     &bare,
		"tool":               &tool,
		"failed":             nil,
		"none":               nil,
	} {
		k, ok, err := b.cask(name)
		if err != nil || ok != (want != nil) || ok && !reflect.DeepEqual(k, *want) {
			t.Errorf("%s: %+v, %v, %v, want %+v", name, k, ok, err, want)
		}
	}
	all, err := b.casks()
	if err != nil || !reflect.DeepEqual(all, []cask{bare, auto, test, tool}) {
		t.Errorf("casks: %+v, %v", all, err)
	}
	if by := needCask(all, "tend/e2e/tend-test"); !slices.Equal(by, []string{"tend-auto"}) {
		t.Errorf("needCask: %q", by)
	}
	// Its receipt has the name that tend-auto had.
	if by := needCask(all, "tend-auto"); !slices.Equal(by, []string{"tool"}) {
		t.Errorf("needCask: %q", by)
	}
	for path, want := range map[string]string{there: "bare", gone: "bare", "/Applications/None.app": ""} {
		if got := appOwner(all, path); got != want {
			t.Errorf("owner of %s: %q, want %q", path, got, want)
		}
	}
}

func TestBrewCommand(t *testing.T) {
	b := fakeBrew(t, nil)
	b.uid = 0
	if _, err := b.command([]string{"list"}); err == nil || !strings.Contains(err.Error(), "belongs to root, and Homebrew does not run as root") {
		t.Errorf("root's: %v", err)
	}
}

// TestBrewOwner: brew runs as the owner of the prefix, wherever its owner has
// bin/brew lead.
func TestBrewOwner(t *testing.T) {
	brewOnHost(t, map[string]string{})
	bin := filepath.Join(brewPrefixes[0], "bin/brew")
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", bin); err != nil { // root's
		t.Fatal(err)
	}
	b, ok, err := openBrew()
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer b.Close()
	if b.uid != os.Getuid() {
		t.Errorf("runs as %d, want %d", b.uid, os.Getuid())
	}
	// Root's prefix without a repository of someone else in it.
	root, err := os.OpenRoot("/usr")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if uid, err := brewOwner(root); err != nil || uid != 0 {
		t.Errorf("root's: %d, %v", uid, err)
	}
}

func TestBrewError(t *testing.T) {
	_, exit := (&resource.Ctx{Context: t.Context()}).Run(resource.Command{Name: "false"})
	c := &resource.Ctx{Context: t.Context()}
	failed := fmt.Errorf("%w\na/b: changed remote from https://bot:s3cret@e.com/x to https://e.com/python@3", exit)
	err := brewFailed(c, failed)
	if got := err.Error(); strings.Contains(got, "s3cret") || !strings.Contains(got, "from https://****@e.com/x to https://e.com/python@3") {
		t.Errorf("shown: %s", got)
	}
	if !refused(err) || brewFailed(c, nil) != nil {
		t.Errorf("no failure of brew: %v", err)
	}
	c.ShowOutput = true
	if got := brewFailed(c, failed).Error(); !strings.Contains(got, "s3cret") {
		t.Errorf("asked to show it: %s", got)
	}
}

func TestBrewLocked(t *testing.T) {
	out := `Error: hello: A ` + "`brew install --formula hello`" + ` process has already locked /opt/homebrew/Cellar/hello.
Please wait for it to finish or terminate it to continue.`
	if got, want := brewLocked(out), "hello: A `brew install --formula hello` process has already locked /opt/homebrew/Cellar/hello."; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := brewLocked("Error: No such keg: /opt/homebrew/Cellar/hello"); got != "" {
		t.Errorf("no lock: %q", got)
	}
}

func TestBrewHint(t *testing.T) {
	const root = "It needs root, for which Homebrew runs sudo as ann"
	for _, tc := range []struct{ out, want string }{
		{"==> Trusted formula tend/e2e/tend-app\nError: Refusing to load formula tend/e2e/tend-lib from untrusted tap tend/e2e.\nRun `brew trust --formula tend/e2e/tend-lib` or `brew trust tend/e2e` to trust it.",
			"To let Homebrew load everything in tend/e2e, set trust = true on its brew_tap"},
		{"sudo: a terminal is required to read the password; either use the -S option to read from standard input or configure an askpass helper\nsudo: a password is required", root},
		{"sudo: no password was provided\nsudo: a password is required", root},
		{"Error: tend/e2e/tend-pkg: The pkg artifact requires sudo, but sudo is unavailable or HOMEBREW_NO_SUDO is set.", root},
		{`Warning: No available formula with the name "tend/e2e/tend-none". Did you mean tend/e2e/tend-top?`, "tend does not update a tap"},
		{"Warning: Cask 'none' is unavailable: '/opt/homebrew/Library/Taps/tend/homebrew-e2e/Casks/none.rb' does not exist.", "tend does not update a tap"},
		// tend does refresh Homebrew's own index.
		{"Warning: No available formula with the name \"tend-no-such-formula\".\nError: No formulae found for tend-no-such-formula.", ""},
		{"Warning: Cask 'tend-no-such-cask' is unavailable: No Cask with this name exists.\nError: No casks found for tend-no-such-cask.", ""},
		{"Error: hello was installed from the tend/e2e tap", ""},
	} {
		if got := brewHint(&resource.Ctx{}, tc.out, "ann"); !strings.HasPrefix(got, tc.want) || tc.want == "" && got != "" {
			t.Errorf("%s:\ngot %q, want %q", tc.out, got, tc.want)
		}
	}
}

func TestCheckBrewName(t *testing.T) {
	for _, name := range []string{"ripgrep", "node@24", "gtk+3", "openssl@4", "x264", "hashicorp/tap/terraform", "a_b.c-d"} {
		if err := checkBrewName(name, "formula", brewCore, "ripgrep"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, want := range map[string]string{
		"":                     "must be a formula as Homebrew writes it",
		"Ripgrep":              "must be a formula as Homebrew writes it",
		"-x":                   "must be a formula as Homebrew writes it",
		"a b":                  "must be a formula as Homebrew writes it",
		"tap/x":                "must be a formula as Homebrew writes it",
		"a/b/c/d":              "must be a formula as Homebrew writes it",
		"../x":                 "must be a formula as Homebrew writes it",
		"/tmp/x.rb":            "must be a formula as Homebrew writes it",
		"https://e.com/x.rb":   "must be a formula as Homebrew writes it",
		"homebrew/core/jq":     `name "homebrew/core/jq" must be "jq": homebrew/core is Homebrew's own`,
		"user/homebrew-repo/x": "name: write the tap user/homebrew-repo as Homebrew does, user/repo",
	} {
		if err := checkBrewName(name, "formula", brewCore, "ripgrep"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", name, err, want)
		}
	}
}

// removalsOf is what a removal finds on the fake host with the config's
// resources.
func removalsOf(t *testing.T, b *homebrew, declared ...*BrewPackageSpec) brewRemovals {
	t.Helper()
	c := &resource.Ctx{Declared: map[string]any{}}
	for _, s := range declared {
		c.Declared["brew_package."+s.Name] = s
	}
	r, err := b.removals(c)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
