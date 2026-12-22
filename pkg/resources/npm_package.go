package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// NpmPackageSpec is a package npm installs globally, for every user or for
// one.
type NpmPackageSpec struct {
	Name    string `hcl:"name" json:"name" doc:"Package name, such as \"typescript\" or \"@vue/cli\"."`
	User    string `hcl:"user,optional" json:"user,omitempty" doc:"Install it for this user, running npm as them: in ~/.local/lib/node_modules, with its commands in ~/.local/bin. Their home directory must exist. Omit it to install it for every user, as root: in /usr/local/lib/node_modules, with its commands in /usr/local/bin."`
	Version string `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, such as \"5.6.3\". Omit it to accept any version, so upgrades are not drift."`
	Source  string `hcl:"source,optional" json:"source,omitempty" doc:"Install from this instead of the registry: the absolute path of a tarball (.tgz, .tar.gz or .tar), such as npm pack makes or a download resource's path, or a URL npm accepts, such as \"git+https://github.com/org/tool.git#v1.2.0\". It must hold the package named name. Set version to its version, so that a new source is installed, or list what makes it in triggers."`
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
			return fmt.Errorf("source %q holds credentials, which plans, state and logs would show: put them in .npmrc or a git credential helper, with a sensitive file", s)
		}
		return nil
	}
	return fmt.Errorf("source %q must be the absolute path of a tarball (.tgz, .tar.gz or .tar) or a URL; write git@host:org/repo as git+ssh://git@host/org/repo", s)
}

// npmObserved holds the installed version only when the spec pins one, and
// what keeps the package's commands from working.
type npmObserved struct {
	Version  string   `json:"version,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

// npmData is the undo data: empty for a package tend installed.
type npmData struct {
	// Version is an adopted package's version when tend took it on.
	Version string `json:"version,omitempty"`
}

type npmImpl struct{}

// NpmPackage manages a package npm installs globally.
var NpmPackage = resource.Define[NpmPackageSpec, npmObserved, npmData]("npm_package",
	"An npm package installed with npm install --global: for every user, as root, in /usr/local/lib/node_modules with its commands in /usr/local/bin; or for one user, as that user, in ~/.local/lib/node_modules with its commands in ~/.local/bin. Needs npm 7 or later. tend manages its version when set, and that its commands are linked. Removing a package tend installed uninstalls it. When tend installs another version over an adopted package, it keeps the one it found, hidden beside it as .<name>-tend-adopted, and puts it back when the resource is removed while version is set. A change in triggers reinstalls it.",
	false, npmImpl{})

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

// npmOriginal is where tend keeps an adopted package that it replaced
// with another version, the package's directory being dir: beside it,
// hidden, so that npm ignores it.
func npmOriginal(dir string) string {
	return filepath.Join(filepath.Dir(dir), "."+filepath.Base(dir)+"-tend-adopted")
}

// npmPlace is where tend, as root, finds a package of a scope: dir, the
// package's directory, and bin, the scope's commands, with the links on
// their way resolved, inside within, which tend does not leave: the
// user's home, resolved, or / for every user. A user's ~/.local may be a
// link to another directory in their home, as npm, run as them, follows
// it; every step tend takes there then goes through within (os.Root),
// which refuses a link that leads out.
type npmPlace struct {
	sc               scope
	within, bin, dir string
}

// npmLocate finds the package name of sc.
func npmLocate(sc scope, name string) (npmPlace, error) {
	pl := npmPlace{sc: sc, within: "/"}
	if sc.User != "" {
		home, err := filepath.EvalSymlinks(sc.Owner.Home)
		if err != nil {
			return npmPlace{}, err
		}
		pl.within = home
	}
	dir := npmDir(sc, name)
	modules, err := pl.resolve(filepath.Dir(dir))
	if err != nil {
		return npmPlace{}, err
	}
	if pl.bin, err = pl.resolve(sc.Bin); err != nil {
		return npmPlace{}, err
	}
	pl.dir = filepath.Join(modules, filepath.Base(dir))
	return pl, nil
}

// resolve is p with the links on the part of it that exists resolved, and
// the rest as written. It must stay inside within.
func (pl npmPlace) resolve(p string) (string, error) {
	got, rest := p, ""
	for {
		r, err := filepath.EvalSymlinks(got)
		if err == nil {
			got = filepath.Join(r, rest)
			break
		}
		parent := filepath.Dir(got)
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) || parent == got {
			return "", err
		}
		rest = filepath.Join(filepath.Base(got), rest)
		got = parent
	}
	if rel, err := filepath.Rel(pl.within, got); err != nil || !filepath.IsLocal(rel) && rel != "." {
		return "", fmt.Errorf("%s leads outside %s: tend follows only links that stay inside the home", p, pl.sc.Owner.Home)
	}
	return got, nil
}

// installed reads the package.json of what npm installed at dir, the
// package's directory or its kept original. ok is false when nothing is
// there, or a directory without a package.json. A link, which npm link
// makes, and anything else that is not a directory are errors: tend never
// takes them for the package.
func (pl npmPlace) installed(dir string) (p pkgJSON, ok bool, err error) {
	fi, err := lstat(dir)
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
	if pl.sc.User == "" {
		return readPackageJSON(dir)
	}
	path := filepath.Join(dir, "package.json")
	rel, err := filepath.Rel(pl.within, path)
	if err != nil {
		return pkgJSON{}, err
	}
	r, err := os.OpenRoot(pl.within)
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
	p, ok, err := pl.installed(pl.dir)
	if err != nil || !ok || p.Name != name {
		return "", false, err
	}
	return p.Version, true, nil
}

// original reads the original tend kept of the adopted package name, ok
// false when there is none.
func (pl npmPlace) original(name string) (p pkgJSON, ok bool, err error) {
	path := npmOriginal(pl.dir)
	fi, err := lstat(path)
	if err != nil || fi == nil || !fi.IsDir() {
		return pkgJSON{}, false, err
	}
	p, ok, err = pl.installed(path)
	return p, ok && p.Name == name, err
}

// npmProblems lists what keeps the commands of the package installed at dir
// from working, sorted: a command missing from bin, or one that is not the
// package's file.
func npmProblems(bin, dir, name string, p pkgJSON) []string {
	var problems []string
	for cmd, target := range packageBins(p) {
		link := filepath.Join(bin, cmd)
		fi, err := lstat(link)
		if err == nil && fi == nil {
			problems = append(problems, link+" is missing")
			continue
		}
		have, errHave := os.Stat(link)
		want, errWant := os.Stat(filepath.Join(dir, target))
		if err != nil || errHave != nil || errWant != nil || !os.SameFile(have, want) {
			problems = append(problems, link+" is not "+name+"'s command")
		}
	}
	slices.Sort(problems)
	return problems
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
	p, ok, err := pl.installed(pl.dir)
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

// npmRun runs npm with a subcommand and args in sc's prefix, as sc's owner.
func npmRun(c *resource.Ctx, sc scope, npm, sub string, args ...string) error {
	_, err := c.Run(sc.command(npm, slices.Concat([]string{sub, "--global", "--prefix", sc.Prefix}, npmFlags, args)))
	return err
}

// findNpm finds npm on the agent's PATH (E8).
func findNpm(sc scope) (string, error) {
	npm, ok := sc.lookTool("npm")
	if !ok {
		return "", errors.New(`npm is not installed: install it first, with apt_package "npm" (Debian family) or dnf_package "nodejs" (RHEL family) in depends_on`)
	}
	return npm, nil
}

// checkNpm finds npm and checks, once per run, that it is 7 or later: npm
// 6 runs install scripts as nobody under root.
func checkNpm(c *resource.Ctx, sc scope) (string, error) {
	npm, err := findNpm(sc)
	if err != nil {
		return "", err
	}
	return npm, checkNpmVersion(c, npm)
}

// checkNpmVersion runs npm --version as root once per run and requires 7
// or later.
func checkNpmVersion(c *resource.Ctx, npm string) error {
	return c.Once("npm_package npm version", func() error {
		out, err := c.Output(everyUser.command(npm, []string{"--version", "--no-update-notifier"}))
		if err != nil {
			return err
		}
		return requireVersion(c, "npm", lastLine(out), "7", "npm_package")
	})
}

// lastLine is the last line of out that is not blank, trimmed.
func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// npmInstall installs target in pl, then checks what it installed: the
// package s names, at s's version when set, with its commands linked. It
// returns its package.json.
func npmInstall(c *resource.Ctx, pl npmPlace, npm string, s *NpmPackageSpec, target string) (pkgJSON, error) {
	c.Logf("npm install %s", target)
	if err := npmRun(c, pl.sc, npm, "install", target); err != nil {
		return pkgJSON{}, err
	}
	p, ok, err := pl.installed(pl.dir)
	switch {
	case err != nil:
		return pkgJSON{}, err
	case !ok:
		return pkgJSON{}, fmt.Errorf("npm install %s left no package at %s", target, pl.dir)
	case p.Name != s.Name && s.Source != "":
		return pkgJSON{}, fmt.Errorf("source %s holds package %s, not %s", s.Source, p.Name, s.Name)
	case p.Name != s.Name:
		return pkgJSON{}, fmt.Errorf("npm install %s installed package %s, not %s", target, p.Name, s.Name)
	case s.Version != "" && p.Version != s.Version:
		return pkgJSON{}, fmt.Errorf("%s installed version %s, not %s", target, p.Version, s.Version)
	}
	if problems := npmProblems(pl.bin, pl.dir, s.Name, p); len(problems) > 0 {
		return pkgJSON{}, fmt.Errorf("npm install %s left its commands broken: %s", target, strings.Join(problems, "; "))
	}
	return p, nil
}

// keepOriginal reports whether tend keeps the package it replaced, at
// version was, by one at version now, for removal to put back: when it
// replaces an adopted package (adopted is the version it had then; "" for
// a package tend installed) with another version than adopted, for the
// first time (the caller checks that no original is kept yet).
func keepOriginal(was, now, adopted string) bool {
	return adopted != "" && was != now && now != adopted
}

// npmReplace installs the package s names over what is at its directory,
// so that a failure leaves the host as it was (conventions 3.11): it sets
// that aside with its commands (setAside), so that npm installs into an
// empty place; a failure removes what npm left, a failed install script's
// command links included, and puts it back; a success drops it, or keeps
// it as the original of an adopted package (keepOriginal). was is the
// version installed before, "" for none, and adopted the undo data's
// version.
func npmReplace(c *resource.Ctx, pl npmPlace, npm string, s *NpmPackageSpec, was, adopted string) error {
	var names []string
	old, ok, err := pl.installed(pl.dir)
	if err != nil {
		return err
	}
	if ok {
		names = slices.Sorted(maps.Keys(packageBins(old)))
	}
	aside, err := setAside(pl.within, pl.bin, pl.dir, names)
	if err != nil {
		return err
	}
	p, err := npmInstall(c, pl, npm, s, npmTarget(s, was))
	kept := false
	if err == nil && aside != nil && keepOriginal(was, p.Version, adopted) {
		kept, err = aside.keep(filepath.Base(npmOriginal(pl.dir)))
	}
	if err != nil {
		if uerr := npmUndoInstall(c, pl, npm, s.Name); uerr != nil {
			err = fmt.Errorf("%w\nremoving what it left: %v", err, uerr)
		}
		if aside != nil {
			if perr := aside.putBack(); perr != nil {
				err = fmt.Errorf("%w\n%v", err, perr)
			}
		}
		return err
	}
	switch {
	case kept:
		c.Logf("keeping %s %s at %s: removing the resource puts it back", s.Name, was, aside.path())
		if err := aside.dropHidden(); err != nil {
			c.Logf("removing what was in the way of %s's commands: %v", s.Name, err)
		}
	case aside != nil:
		if err := aside.drop(); err != nil {
			c.Logf("removing what was at %s, now at %s: %v", pl.dir, aside.path(), err)
		}
	}
	return nil
}

// npmUndoInstall removes what a failed install of name left in pl: the
// package npm put in place, then the links into its directory that remain
// in bin, which a failed install script leaves (npm 6 to 10) and which
// block another package's command of that name.
func npmUndoInstall(c *resource.Ctx, pl npmPlace, npm, name string) error {
	fi, err := lstat(pl.dir)
	if err != nil {
		return err
	}
	if fi != nil {
		if err := npmRun(c, pl.sc, npm, "uninstall", name); err != nil {
			return err
		}
	}
	return removeLinksInto(pl.within, pl.bin, pl.dir)
}

func (npmImpl) Create(c *resource.Ctx, s *NpmPackageSpec, existing *npmObserved) (npmData, error) {
	sc, err := needScope(c, s.User)
	if err != nil {
		return npmData{}, err
	}
	pl, err := npmLocate(sc, s.Name)
	if err != nil {
		return npmData{}, err
	}
	if existing != nil {
		return npmAdopt(c, pl, s, existing)
	}
	npm, err := checkNpm(c, sc)
	if err != nil {
		return npmData{}, err
	}
	// An alias, or a directory without a package.json, reads absent: it is
	// set aside, and put back if the install fails. A kept original stays:
	// a package deleted by hand is created again under its adopted record.
	return npmData{}, npmReplace(c, pl, npm, s, "", "")
}

// npmAdopt takes on the package installed already: it records its version,
// then installs what the spec says when that differs, and keeps the
// package it found when the version changes.
func npmAdopt(c *resource.Ctx, pl npmPlace, s *NpmPackageSpec, existing *npmObserved) (npmData, error) {
	version, _, err := pl.version(s.Name)
	if err != nil {
		return npmData{}, err
	}
	// An original kept for a record that is gone (on_remove = "forget") is
	// not this one's.
	if err := removeWithin(pl.within, npmOriginal(pl.dir)); err != nil {
		return npmData{}, err
	}
	d := npmData{Version: version}
	if existing.Version == s.Version && len(existing.Problems) == 0 {
		return d, nil
	}
	npm, err := checkNpm(c, pl.sc)
	if err != nil {
		return npmData{}, err
	}
	if err := npmReplace(c, pl, npm, s, version, version); err != nil {
		return npmData{}, err
	}
	return d, nil
}

func (npmImpl) Update(c *resource.Ctx, s *NpmPackageSpec, _ npmObserved, d npmData) error {
	return npmReinstall(c, s, d.Version)
}

// Trigger installs the package again: npm replaces a global package on
// every explicit install, so a tarball rebuilt under one version is
// installed, and native addons are built again after Node changes. A
// trigger fires after the update, on a package at the version the spec
// sets, so it keeps no original.
func (npmImpl) Trigger(c *resource.Ctx, s *NpmPackageSpec) error {
	return npmReinstall(c, s, "")
}

// npmReinstall installs the package the spec names over what is there:
// the installed version when the spec sets none. adopted is the undo
// data's version.
func npmReinstall(c *resource.Ctx, s *NpmPackageSpec, adopted string) error {
	sc, err := needScope(c, s.User)
	if err != nil {
		return err
	}
	pl, err := npmLocate(sc, s.Name)
	if err != nil {
		return err
	}
	npm, err := checkNpm(c, sc)
	if err != nil {
		return err
	}
	version, _, err := pl.version(s.Name)
	if err != nil {
		return err
	}
	return npmReplace(c, pl, npm, s, version, adopted)
}

// npmRestores reports whether removing the package puts back the original
// tend kept (orig, nil for none): for an adopted package whose last
// applied spec sets a version, when the package is not installed now
// (installed false), or at another version than the original's.
func npmRestores(own state.Ownership, s *NpmPackageSpec, installed bool, version string, orig *pkgJSON) bool {
	return own == state.Adopted && s.Version != "" && orig != nil && (!installed || version != orig.Version)
}

func (npmImpl) Delete(c *resource.Ctx, s *NpmPackageSpec, d npmData) error {
	own := state.Owned // TODO(ownership): remove
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	pl, err := npmLocate(sc, s.Name)
	if err != nil {
		return err
	}
	original := npmOriginal(pl.dir)
	// What is there now and is not the package, such as a link npm link
	// made or an alias, is not tend's to remove or replace.
	fi, err := lstat(pl.dir)
	if err != nil {
		return err
	}
	var p pkgJSON
	installed := false
	if fi != nil {
		if fi.IsDir() {
			if p, installed, err = pl.installed(pl.dir); err != nil {
				return err
			}
		}
		if !installed || p.Name != s.Name {
			return removeWithin(pl.within, original)
		}
	}
	orig, kept, err := pl.original(s.Name)
	if err != nil {
		return err
	}
	if kept && npmRestores(own, s, installed, p.Version, &orig) {
		return npmRestore(c, pl, s, installed, orig)
	}
	if own == state.Owned && installed {
		npm, err := npmForRemoval(sc, s)
		if err != nil {
			return err
		}
		c.Logf("npm uninstall %s", s.Name)
		if err := npmRun(c, sc, npm, "uninstall", s.Name); err != nil {
			return err
		}
	}
	return removeWithin(pl.within, original)
}

// npmForRemoval finds npm for a removal, or fails with the conventions'
// message.
func npmForRemoval(sc scope, s *NpmPackageSpec) (string, error) {
	npm, ok := sc.lookTool("npm")
	if !ok {
		return "", fmt.Errorf("npm is needed to remove npm_package %q: remove it before npm (depends_on), or set lifecycle { on_remove = \"forget\" }", npmImpl{}.ID(s))
	}
	return npm, nil
}

// npmRestore puts back the original tend kept of an adopted package: it
// uninstalls what is installed, then moves the original back to the
// package's directory and links its commands where their names are free,
// as npm links them, owned by the scope's owner.
func npmRestore(c *resource.Ctx, pl npmPlace, s *NpmPackageSpec, installed bool, orig pkgJSON) error {
	cannot := func(err error) error {
		return fmt.Errorf("cannot restore %s %s: %w; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", s.Name, orig.Version, err)
	}
	if installed {
		npm, err := npmForRemoval(pl.sc, s)
		if err != nil {
			return err
		}
		c.Logf("npm uninstall %s", s.Name)
		if err := npmRun(c, pl.sc, npm, "uninstall", s.Name); err != nil {
			return cannot(err)
		}
	}
	c.Logf("putting back %s %s", s.Name, orig.Version)
	a := &npmAside{within: pl.within, bin: pl.bin, dir: pl.dir, aside: filepath.Base(npmOriginal(pl.dir))}
	bins := packageBins(orig)
	for _, cmd := range slices.Sorted(maps.Keys(bins)) {
		target, err := filepath.Rel(pl.bin, filepath.Join(pl.dir, bins[cmd]))
		if err != nil {
			return cannot(err)
		}
		a.links = append(a.links, npmLink{Name: cmd, Target: target, UID: pl.sc.Owner.UID, GID: pl.sc.Owner.GID})
	}
	if err := a.putBack(); err != nil {
		return cannot(err)
	}
	return nil
}
