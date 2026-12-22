package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// PnpmPackageSpec is a Node.js package installed globally with pnpm for a
// user.
type PnpmPackageSpec struct {
	User         string `hcl:"user" json:"user" doc:"User whose global package it is: pnpm runs as this user, with PNPM_HOME set to ~/.local/share/pnpm, pnpm's default. Their home directory must exist."`
	Name         string `hcl:"name" json:"name" doc:"Package name on the registry, such as \"typescript\" or \"@biomejs/biome\"."`
	Version      string `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, such as \"5.4.5\". Omit it to accept any version, so upgrades are not drift."`
	BuildScripts bool   `hcl:"build_scripts,optional" json:"build_scripts,omitempty" doc:"Run the install scripts of the package and its dependencies, as native modules and packages that download a binary need: pnpm 10 and later skip them unless approved. Nothing is recorded in pnpm's config. Only used when tend installs the package."`
}

func (s *PnpmPackageSpec) Normalize() error {
	if s.User == "" {
		return errors.New("user must be set: pnpm keeps global packages in a user's home; packages for every user are npm_package's")
	}
	if err := checkAccountName("user", s.User); err != nil {
		return err
	}
	if err := checkNpmName(s.Name); err != nil {
		return fmt.Errorf("%w: the version goes in version; URLs, paths and aliases are not supported", err)
	}
	if s.Version != "" {
		if err := checkSemver(s.Version); err != nil {
			return err
		}
		// npm and pnpm publish a package's version without its build
		// metadata, and pnpm installs 1.0.0 for 1.0.0+build.1 and lists
		// it so: such a version would never be observed.
		if base, build, ok := strings.Cut(s.Version, "+"); ok {
			return fmt.Errorf("version %q must have no build metadata (+%s): packages are published without it; write %q", s.Version, build, base)
		}
	}
	return nil
}

// pnpmObserved holds the attributes the spec manages.
type pnpmObserved struct {
	// Version is set only when the spec pins one.
	Version string `json:"version,omitempty"`
	// Problems are the package's commands missing from pnpm's global bin
	// directory, sorted.
	Problems []string `json:"problems,omitempty"`
}

type pnpmData struct {
	// Original is the version an adopted package had.
	Original string `json:"original,omitempty"`
}

type pnpmPackageImpl struct{}

// PnpmPackage manages a package pnpm installs globally for a user.
var PnpmPackage = resource.Define[PnpmPackageSpec, pnpmObserved, pnpmData]("pnpm_package",
	"A Node.js package installed globally with pnpm for a user, in pnpm's default home ~/.local/share/pnpm. Its commands go in pnpm's global bin directory, ~/.local/share/pnpm/bin (pnpm 10: ~/.local/share/pnpm), which tend does not put on the user's PATH. pnpm must be installed first: the one in that home, else the one on PATH. Packages for every user are npm_package's. Removing it uninstalls a package tend installed; an adopted package gets back the version it had, if tend changed a version it set.",
	false, pnpmPackageImpl{})

func (pnpmPackageImpl) ID(s *PnpmPackageSpec) string { return s.User + ": " + s.Name }

func (pnpmPackageImpl) Read(c *resource.Ctx, s *PnpmPackageSpec) (pnpmObserved, bool, error) {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return pnpmObserved{}, false, err
	}
	p, ok, err := findPnpm(sc)
	if err != nil || !ok {
		return pnpmObserved{}, false, err
	}
	g, ok, err := p.read(c, s.Name)
	if err != nil || !ok {
		return pnpmObserved{}, false, err
	}
	return g.observed(s), true, nil
}

func (pnpmPackageImpl) Desired(c *resource.Ctx, s *PnpmPackageSpec) (pnpmObserved, error) {
	return pnpmObserved{Version: s.Version}, nil
}

func (pnpmPackageImpl) Create(c *resource.Ctx, s *PnpmPackageSpec, existing *pnpmObserved) (pnpmData, error) {
	p, err := needPnpm(c, s.User)
	if err != nil {
		return pnpmData{}, err
	}
	if existing == nil {
		if err := p.install(c, s, s.Version); err != nil {
			return pnpmData{}, p.rollback(c, s, nil, err)
		}
		return pnpmData{}, nil
	}
	g, ok, err := p.list(c, s.Name)
	if err != nil {
		return pnpmData{}, err
	}
	if !ok {
		return pnpmData{}, fmt.Errorf("pnpm list --global no longer shows %s", s.Name)
	}
	d := pnpmData{Original: g.Version}
	if existing.Version == s.Version && len(existing.Problems) == 0 {
		return d, nil
	}
	if err := p.converge(c, s, *existing, g); err != nil {
		return pnpmData{}, p.rollback(c, s, &g, err)
	}
	return d, nil
}

func (pnpmPackageImpl) Update(c *resource.Ctx, s *PnpmPackageSpec, current pnpmObserved, d pnpmData) error {
	p, err := needPnpm(c, s.User)
	if err != nil {
		return err
	}
	g, ok, err := p.list(c, s.Name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("pnpm list --global no longer shows %s", s.Name)
	}
	return p.converge(c, s, current, g)
}

func (pnpmPackageImpl) Delete(c *resource.Ctx, s *PnpmPackageSpec, d pnpmData) error {
	own := state.Owned // TODO(ownership): remove
	remove, restore := pnpmUndo(s, own, d)
	if !remove && restore == "" {
		return nil
	}
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	p, ok, err := findPnpm(sc)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("pnpm is needed to remove pnpm_package %q: remove it before pnpm (depends_on), or set lifecycle { on_remove = \"forget\" }", pnpmPackageImpl{}.ID(s))
	}
	g, ok, err := p.list(c, s.Name)
	if err != nil || !ok {
		return err
	}
	if remove {
		return p.remove(c, s.Name)
	}
	if g.Version == restore {
		return nil
	}
	if err := p.add(c, s, restore); err != nil {
		return fmt.Errorf("cannot restore %s %s: %w; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", s.Name, restore, err)
	}
	return nil
}

// pnpmUndo is what removing the resource does to the package, if pnpm still
// lists it: one tend installed is uninstalled (remove); an adopted one gets
// back the version it had (restore), but only when the last applied spec
// pinned another, so that an upgrade made since by hand stays.
func pnpmUndo(s *PnpmPackageSpec, own state.Ownership, d pnpmData) (remove bool, restore string) {
	if own != state.Adopted {
		return true, ""
	}
	if s.Version != "" && d.Original != "" && s.Version != d.Original {
		return false, d.Original
	}
	return false, ""
}

// pnpm runs a user's pnpm on their global packages.
type pnpm struct {
	sc scope
	// path is the pnpm tend runs, and home the user's PNPM_HOME.
	path, home string
}

// pnpmHome is pnpm's default home in a user's home directory, which
// pnpm setup also writes.
func pnpmHome(home string) string { return filepath.Join(home, ".local", "share", "pnpm") }

// findPnpm finds the pnpm a user's shell runs once pnpm setup has set up
// PNPM_HOME: the one in their PNPM_HOME's bin directory (pnpm 11 and
// later, where pnpm setup puts it) or in PNPM_HOME itself (pnpm 10), else
// the one on the agent's PATH. PNPM_HOME is under the home's real path:
// in a home reached through a link (/home/dev on /srv/dev, or /home on
// /var/home), pnpm 10 given the linked path fails every global change
// after the first with ERR_PNPM_UNEXPECTED_VIRTUAL_STORE.
func findPnpm(sc scope) (p pnpm, ok bool, err error) {
	home, err := filepath.EvalSymlinks(sc.Owner.Home)
	if err != nil {
		return pnpm{}, false, err
	}
	home = pnpmHome(home)
	path, ok := sc.lookTool("pnpm", filepath.Join(home, "bin", "pnpm"), filepath.Join(home, "pnpm"))
	return pnpm{sc: sc, path: path, home: home}, ok, nil
}

// needPnpm is findPnpm for Create and Update: a missing user, home or
// pnpm is an error.
func needPnpm(c *resource.Ctx, user string) (pnpm, error) {
	sc, err := needScope(c, user)
	if err != nil {
		return pnpm{}, err
	}
	p, ok, err := findPnpm(sc)
	if err != nil {
		return pnpm{}, err
	}
	if !ok {
		return pnpm{}, errors.New("pnpm is not installed: install it first, with an apt_package or dnf_package in depends_on")
	}
	return p, nil
}

// command runs pnpm with args as the user, with pnpmEnv's environment.
func (p pnpm) command(buildScripts bool, args ...string) resource.Command {
	return p.sc.command(p.path, args, pnpmEnv(p.home, os.Getenv("PATH"), buildScripts)...)
}

// pnpmEnv is what pnpm needs beyond the clean environment of a user's
// command: PNPM_HOME, without which pnpm 10 finds no global bin directory,
// and PATH with the global bin directory first (PNPM_HOME/bin on pnpm 11
// and later, PNPM_HOME on 10), as pnpm 10 to 12 refuse global changes
// otherwise; path is the agent's PATH. buildScripts allows every install
// script for this command alone: pnpm 10 reads npm_config_ variables, 11
// and later only pnpm_config_ ones. --allow-build would record the
// approval in the configuration every global package shares.
func pnpmEnv(home, path string, buildScripts bool) []string {
	env := []string{"PNPM_HOME=" + home, "PATH=" + filepath.Join(home, "bin") + ":" + home + ":" + path}
	if buildScripts {
		env = append(env, "npm_config_dangerously_allow_all_builds=true", "pnpm_config_dangerously_allow_all_builds=true")
	}
	return env
}

// pnpmAddArgs installs name globally, at version unless it is empty: pnpm
// then takes the latest.
func pnpmAddArgs(name, version string) []string {
	if version != "" {
		name += "@" + version
	}
	return []string{"add", "--global", name}
}

func (p pnpm) add(c *resource.Ctx, s *PnpmPackageSpec, version string) error {
	args := pnpmAddArgs(s.Name, version)
	c.Logf("pnpm %s (user %s)", strings.Join(args, " "), p.sc.User)
	_, err := c.Run(p.command(s.BuildScripts, args...))
	return err
}

func (p pnpm) remove(c *resource.Ctx, name string) error {
	c.Logf("pnpm remove --global %s (user %s)", name, p.sc.User)
	_, err := c.Run(p.command(false, "remove", "--global", name))
	return err
}

// converge adds the pinned version when it differs from current, else the
// installed one again, which relinks missing commands and never upgrades.
// current is Read's observation, with what the lifecycle ignores shown as
// desired: a version it ignores stays as it is.
func (p pnpm) converge(c *resource.Ctx, s *PnpmPackageSpec, current pnpmObserved, g pnpmGlobal) error {
	version := g.Version
	if s.Version != "" && current.Version != s.Version {
		version = s.Version
	}
	return p.install(c, s, version)
}

// install adds name at version, or the latest when it is empty, and checks
// what pnpm then lists.
func (p pnpm) install(c *resource.Ctx, s *PnpmPackageSpec, version string) error {
	if err := p.add(c, s, version); err != nil {
		return err
	}
	return p.verify(c, s.Name, version)
}

// rollback undoes a failed Create, whose error is cause (conventions
// 3.11): the engine records nothing for it, so what pnpm add changed
// would stay unrecorded. A package Create installed (before nil) is
// removed, so the next plan does not adopt it; an adopted one gets back
// the version it had, which pnpm add may have replaced before the check
// that failed.
func (p pnpm) rollback(c *resource.Ctx, s *PnpmPackageSpec, before *pnpmGlobal, cause error) error {
	g, ok, err := p.list(c, s.Name)
	if err == nil {
		switch remove, version := pnpmRollback(before, g, ok); {
		case remove:
			err = p.remove(c, s.Name)
		case version != "":
			err = p.add(c, s, version)
		}
	}
	if err != nil {
		return fmt.Errorf("%w; undoing it failed: %v", cause, err)
	}
	return cause
}

// pnpmRollback is what rollback does once a Create failed, given the
// package as Create found it (before, nil when absent) and as pnpm lists
// it now (now, if listed): remove it, add a version, or nothing.
func pnpmRollback(before *pnpmGlobal, now pnpmGlobal, listed bool) (remove bool, version string) {
	switch {
	case before == nil:
		return listed, ""
	case !listed || now.Version != before.Version:
		return false, before.Version
	}
	return false, ""
}

// verify checks that pnpm add installed name, at version unless it is
// empty, with its commands.
func (p pnpm) verify(c *resource.Ctx, name, version string) error {
	g, ok, err := p.read(c, name)
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("pnpm list --global does not show %s after pnpm add", name)
	case version != "" && g.Version != version:
		return fmt.Errorf("pnpm list --global shows %s %s after pnpm add, not %s", name, g.Version, version)
	case len(g.Missing) > 0:
		return fmt.Errorf("pnpm did not link %s into %s", strings.Join(g.Missing, ", "), g.BinDir)
	}
	return nil
}

// pnpmGlobal is a package installed globally, as pnpm list shows it.
type pnpmGlobal struct {
	Version string `json:"version"`
	// Path is the package's directory.
	Path string `json:"path"`
	// BinDir is pnpm's global bin directory and Missing the package's
	// commands that are not there, sorted; both are empty when the package
	// has no commands.
	BinDir  string   `json:"-"`
	Missing []string `json:"-"`
}

// observed is g as Read shows it under s: the version only when s pins one.
func (g pnpmGlobal) observed(s *PnpmPackageSpec) pnpmObserved {
	o := pnpmObserved{Problems: pnpmProblems(g.BinDir, g.Missing)}
	if s.Version != "" {
		o.Version = g.Version
	}
	return o
}

// pnpmProblems are the sentences for commands missing from binDir.
func pnpmProblems(binDir string, missing []string) []string {
	var out []string
	for _, m := range missing {
		out = append(out, filepath.Join(binDir, m)+" is missing")
	}
	return out
}

// read is list, with the package's commands that are missing from pnpm's
// global bin directory.
func (p pnpm) read(c *resource.Ctx, name string) (g pnpmGlobal, ok bool, err error) {
	if g, ok, err = p.list(c, name); err != nil || !ok {
		return g, ok, err
	}
	if !filepath.IsAbs(g.Path) {
		return g, true, nil
	}
	pj, ok, err := p.manifest(c, g.Path)
	if err != nil {
		return g, false, err
	}
	if !ok {
		// pnpm 12's runtimes (node, deno, bun) have none.
		return g, true, nil
	}
	bins := packageBins(pj)
	if len(bins) == 0 {
		return g, true, nil
	}
	out, err := c.Output(p.command(false, "bin", "--global"))
	if err != nil {
		return g, false, err
	}
	g.BinDir = strings.TrimSpace(out)
	if !filepath.IsAbs(g.BinDir) || strings.Contains(g.BinDir, "\n") {
		return g, false, fmt.Errorf("pnpm bin --global printed %q, not a directory", out)
	}
	for _, cmd := range slices.Sorted(maps.Keys(bins)) {
		if _, err := os.Stat(filepath.Join(g.BinDir, cmd)); err != nil {
			g.Missing = append(g.Missing, cmd)
		}
	}
	return g, true, nil
}

// list looks name up among the user's global packages. A plan must create
// nothing (conventions 3.2), and would fail where the user cannot, such as
// in a home the same apply gives them; but to list global packages pnpm
// makes its global bin directory: 10 PNPM_HOME, 11 PNPM_HOME/bin (12
// nothing). So ok is false, without running pnpm, while PNPM_HOME is not a
// directory: with pnpm's default directories no global package is
// installed then. Once it is, pnpm lists with it as the global bin
// directory: 10's own, and one 11 need not make. What pnpm 10 to 12 list
// does not depend on it.
func (p pnpm) list(c *resource.Ctx, name string) (g pnpmGlobal, ok bool, err error) {
	fi, err := os.Stat(p.home)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || err == nil && !fi.IsDir() {
		return g, false, nil
	}
	if err != nil {
		return g, false, err
	}
	out, err := c.Output(p.command(false, "list", "--global", "--depth=0", "--json", "--config.global-bin-dir="+p.home))
	if err != nil {
		return g, false, err
	}
	pkgs, err := parsePnpmList(out)
	if err != nil {
		return g, false, err
	}
	g, ok = pkgs[name]
	return g, ok, nil
}

// manifest reads the package.json of the package in dir, as pnpm printed
// it: with links resolved, and wherever the user's pnpm keeps its global
// directory and store, which may be on another volume. The user controls
// both the directory and what their pnpm prints, so it is read with their
// rights (scope.readFile), never as root. ok is false when there is none.
func (p pnpm) manifest(c *resource.Ctx, dir string) (pj pkgJSON, ok bool, err error) {
	path := filepath.Join(dir, "package.json")
	content, ok, err := p.sc.readFile(c, path)
	if err != nil || !ok {
		return pkgJSON{}, false, err
	}
	pj, err = decodePackageJSON(path, content)
	return pj, err == nil, err
}

// parsePnpmList reads the output of pnpm list --global --depth=0 --json:
// a JSON array of projects, each with the packages it depends on by name.
// pnpm 12 may print a line such as "[WARN] Using --global skips the
// package manager check" before it, so the array starts at the first line
// that is "[" or "[]" or starts with "[{", and what follows it is ignored.
// pnpm 10 leaves dependencies out when there are none.
func parsePnpmList(out string) (map[string]pnpmGlobal, error) {
	start := -1
	for i := 0; i < len(out); {
		line, _, _ := strings.Cut(out[i:], "\n")
		if l := strings.TrimSpace(line); l == "[" || l == "[]" || strings.HasPrefix(l, "[{") {
			start = i
			break
		}
		i += len(line) + 1
	}
	if start < 0 {
		return nil, fmt.Errorf("pnpm list --global printed no list of packages: %q", out)
	}
	var projects []struct {
		Dependencies map[string]pnpmGlobal `json:"dependencies"`
	}
	if err := json.NewDecoder(strings.NewReader(out[start:])).Decode(&projects); err != nil {
		return nil, fmt.Errorf("pnpm list --global printed %q: %w", out, err)
	}
	pkgs := map[string]pnpmGlobal{}
	for _, p := range projects {
		for name, g := range p.Dependencies {
			if _, ok := pkgs[name]; !ok {
				pkgs[name] = g
			}
		}
	}
	return pkgs, nil
}
