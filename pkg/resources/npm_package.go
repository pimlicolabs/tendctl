package resources

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// NpmPackageSpec is a package npm installs globally, for every user or for
// one.
type NpmPackageSpec struct {
	Name    string `hcl:"name" json:"name" plural:"names,source" doc:"Package name, such as \"typescript\" or \"@vue/cli\"."`
	User    string `hcl:"user,optional" json:"user,omitempty" doc:"Install it for this user, running npm as them: in ~/.local/lib/node_modules, with its commands in ~/.local/bin. Their home directory must exist. Omit it to install it for every user, as root: in /usr/local/lib/node_modules, with its commands in /usr/local/bin."`
	Version string `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, such as \"5.6.3\". Omit it to accept any version, so upgrades are not drift."`
	Source  string `hcl:"source,optional" json:"source,omitempty" doc:"Install from this instead of the registry: the absolute path of a tarball (.tgz, .tar.gz or .tar), such as npm pack makes or a download resource's path, or a URL npm accepts, such as \"git+https://github.com/org/tool.git#v1.2.0\". It must hold the package named name. Set version to its version, so that a new source is installed, or list what makes it in triggered_by. npm 12 and later refuse a package whose own dependencies are git repositories or URLs, unless .npmrc has allow-git=all or allow-remote=all."`

	BuildScripts bool `hcl:"build_scripts,optional" json:"build_scripts,omitempty" doc:"Run the install scripts of the package and its dependencies, as native modules and packages that download a program need. Without it, a package with such scripts fails to install with npm 12 and later, unless .npmrc allows them. npm 7 to 11 always run them. Nothing is recorded in npm's config. Only used when tend installs the package. Default false."`
}

var (
	// npmTarball is a file npm installs as a tarball; it takes other paths
	// for directories, which it links.
	npmTarball = regexp.MustCompile(`(?i)\.(tgz|tar\.gz|tar)$`)
	// npmFileName is npm-package-arg's rule, its unescaped "." included,
	// for an unscoped name that npm reads as a file's path, with or
	// without @version (npm 8 to 10).
	npmFileName = regexp.MustCompile(`(?i)[.](?:tgz|tar.gz|tar)$`)
	// npmURL is a URL npm installs from: a tarball over http(s), or git.
	npmURL = regexp.MustCompile(`^(https?|git|git\+(https?|ssh|file))://\S+$`)
	// npmHiddenName is a name npmHidden gives.
	npmHiddenName = regexp.MustCompile(`^\..+-[A-Za-z0-9]{8}$`)
)

func (s *NpmPackageSpec) Normalize() error {
	if err := checkNpmName(s.Name); err != nil {
		return fmt.Errorf("%w: put the version in version, a path or URL in source", err)
	}
	if !strings.HasPrefix(s.Name, "@") && npmFileName.MatchString(s.Name) {
		return fmt.Errorf("name %q ends like a tarball, which npm reads as the path of a file, never as a name in the registry: give a tarball's path in source, and the package it holds in name", s.Name)
	}
	if s.User != "" {
		if err := checkAccountName("user", s.User); err != nil {
			return err
		}
	}
	if s.Version != "" {
		if err := checkSemver(s.Version); err != nil {
			return err
		}
		// npm publish drops build metadata, and npm install x@1.2.3+b
		// installs 1.2.3: only a source's package.json keeps it.
		if core, _, ok := strings.Cut(s.Version, "+"); ok && s.Source == "" {
			return fmt.Errorf("version %q has build metadata, which the registry drops: write %q", s.Version, core)
		}
	}
	if s.Source != "" {
		return checkNpmSource(s.Source)
	}
	return nil
}

// checkNpmSource accepts the absolute, clean path of a tarball, or a URL
// without credentials: plans, state and logs show a source.
func checkNpmSource(s string) error {
	if strings.HasPrefix(s, "/") {
		if err := checkPath(s); err != nil {
			return fmt.Errorf("source: %w", err)
		}
		// npm 8 and 9 parse a path as a file: URL, where "#" starts a
		// fragment, "?" a query and "%" an escape, "\" is a "/", and tabs
		// and line breaks are dropped; npm 10 reads it as a path, but for
		// "\". No spelling of such a path reaches the file on every npm.
		if i := strings.IndexAny(s, "#?%\\\t\n\r"); i >= 0 {
			return fmt.Errorf("source %q holds %q, which npm does not read literally in a path: put the tarball at a path without \"#\", \"?\", \"%%\", \"\\\", tabs or line breaks", s, s[i:i+1])
		}
		if npmTarball.MatchString(s) {
			return nil
		}
	} else if u, err := url.Parse(s); err == nil && npmURL.MatchString(s) {
		if hasCredentials(u) {
			return loginError("source", "put it in .npmrc or a git credential helper, with a sensitive file")
		}
		return nil
	}
	return badURL("source", s, "must be the absolute path of a tarball (.tgz, .tar.gz or .tar) or a URL; write git@host:org/repo as git+ssh://git@host/org/repo")
}

// npmObserved holds the installed version only when the spec pins one, and
// what keeps the package's commands from working.
type npmObserved struct {
	Version  string   `json:"version,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

type npmImpl struct{}

// NpmPackage manages a package npm installs globally.
var NpmPackage = resource.Define[NpmPackageSpec, npmObserved, struct{}]("npm_package",
	"An npm package installed with npm install --global: for every user, as root, in /usr/local/lib/node_modules with its commands in /usr/local/bin; or for one user, as that user, in ~/.local/lib/node_modules with its commands in ~/.local/bin. Needs npm 7 or later. EL8 has npm 6 by default: enable the nodejs:22 module stream first, and install nodejs and npm. On a Mac, set user: root does not run what Homebrew installs, and no shell has ~/.local/bin on PATH by itself. tend manages its version when set, and that its commands are linked: the plan shows another program at the path of one as a problem, and the apply replaces it, unless ignore_changes lists \"problems\". When npm first installs the package, or a version that brings the command, another program at its path makes the apply fail. A change in triggered_by reinstalls it. Removing it uninstalls the package; another program at one of its commands' paths stays.",
	false, npmImpl{})

func (npmImpl) Systems() []string { return linuxAndMacOS }

func (npmImpl) ID(s *NpmPackageSpec) string {
	if s.User != "" {
		return s.Name + " (user " + s.User + ")"
	}
	return s.Name
}

// npmDir is where npm installs the package name in sc.
func npmDir(sc scope, name string) string {
	return filepath.Join(sc.Prefix, "lib", "node_modules", name)
}

// npmPlace is where tend, as root, finds a package of a scope: dir, the
// package's directory, and bin, the scope's commands, with the links on
// their way resolved, inside within, which tend does not leave: the
// user's home, resolved, or / for every user. hidden is what npm, while it
// replaces the package, names the old one beside it. A user's ~/.local may be a
// link to another directory in their home, as npm, run as them, follows
// it; every step tend takes there then goes through within (os.Root),
// which refuses a link that leads out.
type npmPlace struct {
	sc                       scope
	within, bin, dir, hidden string
}

// npmLocate finds the package name of sc.
func npmLocate(sc scope, name string) (npmPlace, error) {
	within, err := sc.within()
	if err != nil {
		return npmPlace{}, err
	}
	pl := npmPlace{sc: sc, within: within}
	dir := npmDir(sc, name)
	modules, err := sc.resolve(within, filepath.Dir(dir))
	if err != nil {
		return npmPlace{}, err
	}
	if pl.bin, err = sc.resolve(within, sc.Bin); err != nil {
		return npmPlace{}, err
	}
	pl.dir = filepath.Join(modules, filepath.Base(dir))
	// npm resolves the links to its prefix's lib, but none below it.
	lib, err := sc.resolve(within, filepath.Join(sc.Prefix, "lib"))
	if err != nil {
		return npmPlace{}, err
	}
	pl.hidden = npmHidden(filepath.Join(lib, "node_modules", name))
	return pl, nil
}

// npmHidden is the name npm 7 and later (@npmcli/arborist's retirePath)
// give the package at path while they replace it: ".<name>-" and the first
// 8 letters and digits of the path's SHA-1 in base64.
func npmHidden(path string) string {
	sum := sha1.Sum([]byte(path))
	hash := strings.NewReplacer("+", "", "/", "", "=", "").Replace(base64.StdEncoding.EncodeToString(sum[:]))
	return "." + filepath.Base(path) + "-" + hash[:8]
}

// cleanUp clears what an npm that was killed left: the old version of the
// package it was replacing, hidden beside it, onto which the next npm would
// fail to move the package (ENOTEMPTY), and the links to its commands,
// hidden likewise; the new one, when npm had not come to its package.json;
// and programs npmUninstall had moved aside. No npm that tend runs needs
// them any more.
func (pl npmPlace) cleanUp() error {
	if d, err := openWithin(pl.within, filepath.Dir(pl.dir)); err != nil {
		return err
	} else if d != nil {
		defer d.Close()
		if err := pl.removeHidden(d); err != nil {
			return err
		}
	}
	b, err := openWithin(pl.within, pl.bin)
	if err != nil || b == nil {
		return err
	}
	defer b.Close()
	names, err := readNames(b)
	if err != nil {
		return err
	}
	for _, name := range names {
		if _, ok := linkInto(b, pl.bin, name, pl.dir); ok && npmHiddenName.MatchString(name) {
			if err := b.Remove(name); err != nil {
				return err
			}
		}
	}
	return putBackKept(b)
}

// removeHidden removes the hidden old version from d, the directory of
// packages, if it is there. A directory without a package.json at the
// package's name is then what npm had begun to unpack, and goes first: only
// beside the old version is it known to be npm's.
func (pl npmPlace) removeHidden(d *os.Root) error {
	if _, err := d.Lstat(pl.hidden); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	name := filepath.Base(pl.dir)
	if fi, err := d.Lstat(name); err == nil && fi.IsDir() {
		if _, err := d.Lstat(filepath.Join(name, "package.json")); errors.Is(err, fs.ErrNotExist) {
			if err := d.RemoveAll(name); err != nil {
				return err
			}
		}
	}
	return d.RemoveAll(pl.hidden)
}

// installed reads the package.json of what npm installed at the
// package's directory. ok is false when nothing is there, or a directory
// without a package.json. A link, which npm link makes, and anything else
// that is not a directory are errors: tend never takes them for the
// package.
func (pl npmPlace) installed() (p pkgJSON, ok bool, err error) {
	dir := pl.dir
	fi, err := lstatPlain(dir)
	switch {
	case err != nil:
		return pkgJSON{}, false, err
	case fi == nil:
		return pkgJSON{}, false, nil
	case fi.Mode()&os.ModeSymlink != 0:
		return pkgJSON{}, false, fmt.Errorf("%s is a link made by npm link: tend manages installed packages only", dir)
	case !fi.IsDir():
		return pkgJSON{}, false, fmt.Errorf("%s is not a directory: tend manages installed packages only", dir)
	}
	p, err = pl.readPackage(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return pkgJSON{}, false, nil
	}
	return p, err == nil, err
}

// readPackage reads dir's package.json. In a user's home, which the user
// controls, root reads it as readFileIn does: through links inside the
// home only, and at most 16 MiB.
func (pl npmPlace) readPackage(dir string) (pkgJSON, error) {
	p, err := pl.readManifest(dir)
	if err != nil {
		return pkgJSON{}, err
	}
	p.BinFiles, err = pl.binFiles(dir, p)
	return p, err
}

// binFiles lists p's BinFiles, p being the package in dir, in the order in
// which npm takes them.
func (pl npmPlace) binFiles(dir string, p pkgJSON) ([]string, error) {
	bin, ok := p.binDir()
	if !ok {
		return nil, nil
	}
	r, err := openWithin(pl.within, filepath.Join(dir, bin))
	if err != nil || r == nil {
		return nil, err
	}
	defer r.Close()
	var files []string
	err = fs.WalkDir(r.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case name != "." && strings.HasPrefix(d.Name(), "."):
			if d.IsDir() {
				return fs.SkipDir
			}
		case d.Type().IsRegular():
			files = append(files, filepath.Join(bin, name))
		}
		return nil
	})
	return files, err
}

// readManifest is readPackage without BinFiles.
func (pl npmPlace) readManifest(dir string) (pkgJSON, error) {
	if pl.sc.User == "" {
		return readPackageJSON(dir)
	}
	path := filepath.Join(dir, "package.json")
	rel, err := filepath.Rel(pl.within, path)
	if err != nil {
		return pkgJSON{}, err
	}
	r, err := openRoot(pl.within)
	if err != nil {
		return pkgJSON{}, err
	}
	defer r.Close()
	content, exists, err := readFileIn(r, rel)
	if err != nil {
		return pkgJSON{}, err
	}
	if !exists {
		return pkgJSON{}, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
	}
	return decodePackageJSON(path, content)
}

// version is the version of the package name at its directory; ok is
// false when it is not installed there.
func (pl npmPlace) version(name string) (version string, ok bool, err error) {
	p, ok, err := pl.installed()
	if err != nil || !ok || p.Name != name {
		return "", false, err
	}
	return p.Version, true, nil
}

// npmBroken gives the commands of the package p installed at dir that do not
// work: those missing from bin, and those that are not the package's file
// there.
func npmBroken(bin, dir string, p pkgJSON) (missing, foreign []string) {
	for cmd, target := range packageBins(p) {
		link := filepath.Join(bin, cmd)
		if fi, err := lstatPlain(link); err == nil && fi == nil {
			missing = append(missing, cmd)
		} else if err != nil || !sameFile(link, filepath.Join(dir, target)) {
			foreign = append(foreign, cmd)
		}
	}
	return missing, foreign
}

// npmProblems lists what keeps the commands of the package installed at dir
// from working (npmBroken), sorted.
func npmProblems(bin, dir, name string, p pkgJSON) []string {
	var problems []string
	missing, foreign := npmBroken(bin, dir, p)
	for _, cmd := range missing {
		problems = append(problems, filepath.Join(bin, cmd)+" is missing")
	}
	for _, cmd := range foreign {
		problems = append(problems, filepath.Join(bin, cmd)+" is not "+name+"'s command")
	}
	slices.Sort(problems)
	return problems
}

// sameFile reports whether a and b lead to one file.
func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

func (npmImpl) Read(c *resource.Ctx, s *NpmPackageSpec) (npmObserved, bool, error) {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return npmObserved{}, false, err
	}
	pl, err := npmLocate(sc, s.Name)
	if err != nil {
		return npmObserved{}, false, err
	}
	p, ok, err := pl.installed()
	// Another name is an alias (x@npm:y): not this package, and installing
	// replaces it.
	if err != nil || !ok || p.Name != s.Name {
		return npmObserved{}, false, err
	}
	o := npmObserved{Problems: npmProblems(pl.bin, pl.dir, s.Name, p)}
	if s.Version != "" {
		o.Version = p.Version
	}
	return o, true, nil
}

func (npmImpl) Desired(c *resource.Ctx, s *NpmPackageSpec) (npmObserved, error) {
	return npmObserved{Version: s.Version}, nil
}

// npmTarget is what npm install installs: name@source, which npm installs
// under name whatever it holds; else name@version; else, to repair what is
// there, name@installed, since a bare name would upgrade it to the latest;
// else name.
func npmTarget(s *NpmPackageSpec, installed string) string {
	switch {
	case s.Source != "":
		return s.Name + "@" + s.Source
	case s.Version != "":
		return s.Name + "@" + s.Version
	case installed != "":
		return s.Name + "@" + installed
	}
	return s.Name
}

// npmFlags keep npm from asking the registry for funding, audit and update
// notices: nothing tend reads.
var npmFlags = []string{"--no-fund", "--no-audit", "--no-update-notifier"}

// npmCommand is npm with a subcommand and args in sc's prefix, as sc's owner.
func npmCommand(sc scope, npm, sub string, args ...string) resource.Command {
	return sc.command(npm, slices.Concat([]string{sub, "--global", "--prefix", sc.Prefix}, npmFlags, args))
}

// npmRun runs an npmCommand.
func npmRun(c *resource.Ctx, sc scope, npm, sub string, args ...string) error {
	_, err := c.Run(npmCommand(sc, npm, sub, args...))
	if npmRefusedScripts(err) {
		return fmt.Errorf("%w\n%s", err, npmScriptsHint)
	}
	return err
}

const npmScriptsHint = "npm 12 and later run only the install scripts that are allowed: set build_scripts = true to run those of the package and its dependencies"

// npmStrict is the flag with which npm 12 and later fail for a package whose
// install scripts are not allowed. Without it they leave the scripts out and
// succeed.
const npmStrict = "--strict-allow-scripts"

// npmRefusedScripts reports whether npm failed with err because of npmStrict,
// which it does before it changes anything.
func npmRefusedScripts(err error) bool {
	return strings.Contains(resource.Printed(err), "ESTRICTALLOWSCRIPTS")
}

// npmAllow are the flags with which npm, at version, does what s asks for and
// npm 12 and later do only when they are told: run install scripts, and fetch
// from git or a URL. Up to npm 11 there are none, for it does all that: the last
// ones know the flags, and would refuse what they do without them.
func npmAllow(c *resource.Ctx, sc scope, npm, version string, s *NpmPackageSpec) ([]string, error) {
	if !versionAtLeast(version, "12") {
		return nil, nil
	}
	flags := []string{npmStrict}
	if s.BuildScripts {
		flags = []string{"--dangerously-allow-all-scripts"}
	}
	if !npmURL.MatchString(s.Source) {
		return flags, nil
	}
	// "root" is the source alone, not what it depends on. A flag goes before
	// .npmrc, which may allow the dependencies too: that stays.
	out, err := c.Output(npmCommand(sc, npm, "config", "get", "allow-git", "allow-remote"))
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(out) {
		if key, ok := strings.CutSuffix(strings.TrimSpace(line), "=none"); ok {
			flags = append(flags, "--"+key+"=root")
		}
	}
	return flags, nil
}

var npmTool = languageTool{Name: "npm", Linux: linuxPackages("npm", "nodejs") + `, and dnf_package "npm" where that does not bring it,`, Formula: "node"}

// findNpm finds npm on the PATH of sc's owner.
func findNpm(sc scope) (string, error) {
	npm, ok := sc.lookTool("npm")
	if !ok {
		return "", npmTool.missing(sc.Owner.Name)
	}
	return npm, nil
}

// checkNpm finds npm and its version, and checks that it is 7 or later: npm
// 6 runs install scripts as nobody under root. It asks npm each time, since
// the same run may have installed another, also with npm_package.
func checkNpm(c *resource.Ctx, sc scope) (npm, version string, err error) {
	if npm, err = findNpm(sc); err != nil {
		return "", "", err
	}
	out, err := c.Output(sc.command(npm, []string{"--version", "--no-update-notifier"}))
	if err != nil {
		return "", "", err
	}
	version = lastLine(out)
	return npm, version, requireVersion("npm", version, "7", "npm_package")
}

// lastLine is the last line of out that is not blank, trimmed.
func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// npmInstall installs target in pl, then checks what it installed: the
// package s names, at version unless it is empty, with its commands linked. npm
// replaces what is at the package's directory, with its commands, and
// itself puts that back when its install fails. npm 6 to 10 leave the links
// to a failed version's commands: npmInstall removes those that dangle.
func npmInstall(c *resource.Ctx, pl npmPlace, npm npmProgram, s *NpmPackageSpec, target, version string) error {
	c.Logf("npm install %s", target)
	if err := npmRun(c, pl.sc, npm.path, "install", slices.Concat(npm.allow, []string{target})...); err != nil {
		if lerr := removeDeadLinks(pl.within, pl.bin, pl.dir); lerr != nil {
			err = fmt.Errorf("%w\nremoving the links it left: %v", err, lerr)
		}
		return err
	}
	p, ok, err := pl.installed()
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("npm install %s left no package at %s", target, pl.dir)
	case p.Name != s.Name:
		err := fmt.Errorf("npm install %s installed package %s, not %s", target, p.Name, s.Name)
		if s.Source != "" {
			err = fmt.Errorf("source %s holds package %s, not %s", s.Source, p.Name, s.Name)
		}
		// It reads as absent: no removal would find it.
		return npmUndo(c, pl, npm.path, s.Name, err)
	case version != "" && p.Version != version:
		return fmt.Errorf("%s installed version %s, not %s", target, p.Version, version)
	}
	// npm itself has no such scripts, and npm.path may now be one that cannot be
	// asked: a failure would remove it.
	if npm.strict() && s.Name != "npm" {
		err := npmLeftOut(c, pl, npm, s.Name, target)
		if resource.Interrupted(err) {
			// No answer, for a package that may well work. After an interrupt,
			// commands run to their end.
			err = npmLeftOut(c, pl, npm, s.Name, target)
		}
		if err != nil {
			// It reads as installed: the next plan would be empty.
			return npmUndo(c, pl, npm.path, s.Name, err)
		}
	}
	if len(p.BinFiles) > 0 && len(npmProblems(pl.bin, pl.dir, s.Name, p)) > 0 {
		// npm 10 and later do not link a tarball's directories.bin when they
		// install it, only when they build it again. Its scripts ran.
		return npmRebuild(c, pl, npm.path, s.Name, "--ignore-scripts")
	}
	return npmLinked(pl, s.Name, p, "npm install "+target)
}

// npmLeftOut is the error for install scripts that npm, with npmStrict, left out
// when it installed the package name as target, and succeeded. It changes
// nothing.
func npmLeftOut(c *resource.Ctx, pl npmPlace, npm npmProgram, name, target string) error {
	// A binding.gyp makes "node-gyp rebuild" an install script. When only the
	// file says so, not what npm read about the package before it unpacked it,
	// npm leaves that script out: asked again, it finds the file.
	check := slices.Concat(npm.allow, []string{"--dry-run", "--prefer-offline", target})
	if err := npmRun(c, pl.sc, npm.path, "install", check...); err != nil {
		return err
	}
	return npmBundledScripts(c, pl, npm, name, false)
}

// npmBundledScripts is the error for packages with install scripts among those
// that the package name, which is installed, and its dependencies bring along
// (bundleDependencies). npm 12 and later do not run these scripts, whichever
// packages .npmrc allows, unless all scripts may run, and npmStrict does not
// tell. For a rebuild only what the package itself bundles counts: npm never
// builds the rest again.
func npmBundledScripts(c *resource.Ctx, pl npmPlace, npm npmProgram, name string, rebuild bool) error {
	out, err := c.Output(npmCommand(pl.sc, npm.path, "query", `[name="`+name+`"] .bundled`))
	if err != nil {
		return err
	}
	var bundled []struct {
		ID       string `json:"pkgid"`
		Location string `json:"location"` // from the directory above node_modules
		Scripts  any    `json:"scripts"`
		GypFile  any    `json:"gypfile"`
	}
	if err := json.Unmarshal([]byte(out), &bundled); err != nil {
		return c.Misread("npm", fmt.Errorf("npm query: %w", err))
	}
	d, err := openWithin(pl.within, pl.dir)
	if err != nil || d == nil {
		return err
	}
	defer d.Close()
	at := map[string]bool{}
	for _, b := range bundled {
		at[b.Location] = true
	}
	var left []string
	for _, b := range bundled {
		// Another package can depend on one of this name.
		dir, ok := strings.CutPrefix(b.Location, "node_modules/"+name+"/")
		if !ok {
			continue
		}
		// The package bundles all that is in a package it bundles.
		top, _, _ := strings.Cut(dir, "/node_modules/")
		if rebuild && !at["node_modules/"+name+"/"+top] {
			continue
		}
		var has []string
		scripts, _ := b.Scripts.(map[string]any)
		for _, event := range []string{"preinstall", "install", "postinstall"} {
			if script, _ := scripts[event].(string); script != "" {
				has = append(has, event+": "+script)
			}
		}
		if _, err := d.Stat(filepath.Join(dir, "binding.gyp")); err == nil && len(has) == 0 && b.GypFile != false {
			has = append(has, "install: node-gyp rebuild")
		}
		if len(has) > 0 {
			left = append(left, fmt.Sprintf("  %s (%s)", b.ID, strings.Join(has, "; ")))
		}
	}
	if len(left) == 0 {
		return nil
	}
	// .npmrc may have npm run all scripts, or none.
	out, err = c.Output(npmCommand(pl.sc, npm.path, "config", "get", "dangerously-allow-all-scripts", "ignore-scripts"))
	if err != nil || strings.Contains(out, "=true") {
		return err
	}
	slices.Sort(left)
	return fmt.Errorf("npm leaves out the install scripts of packages that %s bundles:\n%s\n%s", name, c.Shown(strings.Join(left, "\n")), npmScriptsHint)
}

// npmRebuild has npm build the package name that is there again, which runs
// its install scripts and links its commands, and changes no file of it.
func npmRebuild(c *resource.Ctx, pl npmPlace, npm, name string, flags ...string) error {
	c.Logf("npm rebuild %s", name)
	if err := npmRun(c, pl.sc, npm, "rebuild", append(flags, name)...); err != nil {
		return err
	}
	p, _, err := pl.installed()
	if err != nil {
		return err
	}
	return npmLinked(pl, name, p, "npm rebuild "+name)
}

// npmLinked is the error for commands of the package p that did does not
// leave working.
func npmLinked(pl npmPlace, name string, p pkgJSON, did string) error {
	if problems := npmProblems(pl.bin, pl.dir, name, p); len(problems) > 0 {
		return fmt.Errorf("%s left its commands broken: %s", did, strings.Join(problems, "; "))
	}
	return nil
}

// npmRemove uninstalls the package name from pl, if it is there, and
// removes the links to its commands that remain, as when it was deleted by
// hand.
func npmRemove(c *resource.Ctx, pl npmPlace, npm, name string) error {
	if err := pl.cleanUp(); err != nil {
		return err
	}
	fi, err := lstatPlain(pl.dir)
	if err != nil {
		return err
	}
	if fi != nil {
		if err := npmUninstall(c, pl, npm, name); err != nil {
			return err
		}
	}
	return removeDeadLinks(pl.within, pl.bin, pl.dir)
}

// npmUndo is npmRemove after an install of name that failed with err, which
// it returns.
func npmUndo(c *resource.Ctx, pl npmPlace, npm, name string, err error) error {
	if uerr := npmRemove(c, pl, npm, name); uerr != nil {
		return fmt.Errorf("%w\nremoving what it left: %v", err, uerr)
	}
	return err
}

// npmUninstall runs npm uninstall for name. npm deletes whatever is at the
// names of the package's commands: what does not lead into the package, such
// as a program a person put there, waits aside meanwhile.
func npmUninstall(c *resource.Ctx, pl npmPlace, npm, name string) (err error) {
	p, _, err := pl.installed()
	if err != nil {
		return err
	}
	b, err := openWithin(pl.within, pl.bin)
	if err != nil {
		return err
	}
	if b != nil {
		defer b.Close()
		defer func() { err = errors.Join(err, putBackKept(b)) }()
		for cmd, target := range packageBins(p) {
			if _, ok := linkInto(b, pl.bin, cmd, pl.dir); ok || sameFile(filepath.Join(pl.bin, cmd), filepath.Join(pl.dir, target)) {
				continue
			}
			if err := setAside(b, pl.bin, cmd); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	c.Logf("npm uninstall %s", name)
	return npmRun(c, pl.sc, npm, "uninstall", name)
}

func (npmImpl) Create(c *resource.Ctx, s *NpmPackageSpec, existing *npmObserved) (struct{}, error) {
	if existing != nil {
		if existing.Version == s.Version && len(existing.Problems) == 0 {
			return struct{}{}, nil
		}
		return struct{}{}, npmReinstall(c, s, *existing)
	}
	pl, npm, err := npmReady(c, s)
	if err != nil {
		return struct{}{}, err
	}
	// An alias, or a directory without a package.json, reads as absent: npm
	// replaces it, or leaves it when it fails.
	before, err := lstatPlain(pl.dir)
	if err != nil {
		return struct{}{}, err
	}
	err = npmInstall(c, pl, npm, s, npmTarget(s, ""), s.Version)
	if err != nil {
		// A failed Create leaves none of its own, which the next plan would
		// adopt: Read found no package of this name.
		if _, installed, _ := pl.version(s.Name); installed || before == nil {
			err = npmUndo(c, pl, npm.path, s.Name, err)
		}
	}
	return struct{}{}, err
}

func (npmImpl) Update(c *resource.Ctx, s *NpmPackageSpec, current npmObserved, _ struct{}) error {
	return npmReinstall(c, s, current)
}

// Trigger installs the package again: npm replaces a global package on
// every explicit install, so a tarball rebuilt under one version is
// installed, and native addons are built again after Node changes. What
// ignore_changes keeps stays.
func (npmImpl) Trigger(c *resource.Ctx, s *NpmPackageSpec) error {
	return npmReinstall(c, s, npmObserved{Version: s.Version})
}

// npmProgram is npm as it installs a package: its path, and the flags npmAllow
// gives.
type npmProgram struct {
	path  string
	allow []string
}

// strict reports whether npm fails for install scripts that are not allowed.
func (n npmProgram) strict() bool { return slices.Contains(n.allow, npmStrict) }

// npmReady finds what an install of s needs: the package's place, cleaned
// up, and npm.
func npmReady(c *resource.Ctx, s *NpmPackageSpec) (npmPlace, npmProgram, error) {
	sc, err := needScope(c, s.User)
	if err != nil {
		return npmPlace{}, npmProgram{}, err
	}
	pl, err := npmLocate(sc, s.Name)
	if err != nil {
		return npmPlace{}, npmProgram{}, err
	}
	npm, version, err := checkNpm(c, sc)
	if err != nil {
		return npmPlace{}, npmProgram{}, err
	}
	allow, err := npmAllow(c, sc, npm, version, s)
	if err != nil {
		return npmPlace{}, npmProgram{}, err
	}
	// npm makes it too, but fails without it when it looks for install scripts
	// before that (npmStrict).
	if _, err := c.Run(sc.command("mkdir", []string{"-p", "--", filepath.Join(sc.Prefix, "lib")})); err != nil {
		return npmPlace{}, npmProgram{}, err
	}
	return pl, npmProgram{npm, allow}, pl.cleanUp()
}

// npmReinstall installs the package the spec names over what is there: the
// installed version when the spec sets none, or when current, Read's
// observation with what the lifecycle ignores shown as desired, shows the
// spec's version and another is there. It is what a trigger does too.
func npmReinstall(c *resource.Ctx, s *NpmPackageSpec, current npmObserved) (err error) {
	pl, npm, err := npmReady(c, s)
	if err != nil {
		return err
	}
	p, ok, err := pl.installed()
	if err != nil {
		return err
	}
	c.Started = true
	if !ok || p.Name != s.Name {
		return npmInstall(c, pl, npm, s, npmTarget(s, ""), s.Version)
	}
	if len(current.Problems) == 0 {
		var back func() error
		if back, err = npmKeepBroken(pl, p); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, back()) }()
	}
	switch {
	case s.Version == "" || current.Version != s.Version || p.Version == s.Version:
		return npmInstall(c, pl, npm, s, npmTarget(s, p.Version), s.Version)
	case s.Source != "":
		// The source holds another version than the one there, and the
		// registry may hold another package of this name.
		if npm.strict() {
			if err := npmBundledScripts(c, pl, npm, s.Name, true); err != nil {
				return err
			}
		}
		err := npmRebuild(c, pl, npm.path, s.Name, npm.allow...)
		if npmRefusedScripts(err) && !strings.Contains(resource.Printed(err), " "+s.Name+"@") {
			// npm looks at every package in node_modules, and refused the
			// scripts of others, which it does not build.
			return npmRebuild(c, pl, npm.path, s.Name)
		}
		return err
	}
	return npmInstall(c, pl, npm, s, s.Name+"@"+p.Version, p.Version)
}

// npmKeepBroken keeps the commands of the package p that do not work as they
// are while npm, which would link them, installs it: the lifecycle ignores
// them. What is at their names waits aside until back.
func npmKeepBroken(pl npmPlace, p pkgJSON) (back func() error, err error) {
	missing, foreign := npmBroken(pl.bin, pl.dir, p)
	if len(missing)+len(foreign) == 0 {
		return func() error { return nil }, nil
	}
	b, err := openWithin(pl.within, pl.bin)
	if err != nil {
		return nil, err
	}
	if b != nil {
		defer b.Close()
		for _, cmd := range foreign {
			if err := setAside(b, pl.bin, cmd); err != nil {
				return nil, errors.Join(err, putBackKept(b))
			}
		}
	}
	return func() error {
		b, err := openWithin(pl.within, pl.bin)
		if err != nil || b == nil {
			return err
		}
		defer b.Close()
		for _, cmd := range slices.Concat(missing, foreign) {
			if _, ok := linkInto(b, pl.bin, cmd, pl.dir); ok {
				if err := b.Remove(cmd); err != nil {
					return err
				}
			}
		}
		return putBackKept(b)
	}, nil
}

// Delete uninstalls the package. What is at its directory and is not the
// package, such as a link npm link made or an alias, stays.
func (npmImpl) Delete(c *resource.Ctx, s *NpmPackageSpec, _ struct{}) error {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	pl, err := npmLocate(sc, s.Name)
	if err != nil {
		return err
	}
	// First, since what a killed npm left may not read as the package.
	if err := pl.cleanUp(); err != nil {
		return err
	}
	fi, err := lstatPlain(pl.dir)
	if err != nil {
		return err
	}
	npm := ""
	if fi != nil {
		if !fi.IsDir() {
			return nil
		}
		if _, ok, err := pl.version(s.Name); err != nil || !ok {
			return err
		}
		if npm, ok = sc.lookTool("npm"); !ok {
			return fmt.Errorf("npm is needed to remove npm_package %q: remove it before npm (depends_on), or forget it with a removed block (on_remove = \"forget\")", npmImpl{}.ID(s))
		}
	}
	return npmRemove(c, pl, npm, s.Name)
}
