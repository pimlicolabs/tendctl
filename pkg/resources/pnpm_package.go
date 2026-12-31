package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/hostenv"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// PnpmPackageSpec is a Node.js package installed globally with pnpm for a
// user.
type PnpmPackageSpec struct {
	User         string `hcl:"user" json:"user" doc:"User whose global package it is: pnpm runs as this user, with PNPM_HOME set to pnpm's default, ~/.local/share/pnpm or on a Mac ~/Library/pnpm. Their home directory must exist."`
	Name         string `hcl:"name" json:"name" plural:"names" doc:"Package name on the registry, such as \"typescript\" or \"@biomejs/biome\"."`
	Version      string `hcl:"version,optional" json:"version,omitempty" doc:"Keep exactly this version installed, such as \"5.4.5\". Omit it to accept any version, so upgrades are not drift."`
	BuildScripts bool   `hcl:"build_scripts,optional" json:"build_scripts,omitempty" doc:"Run the install scripts of the package and its dependencies, as native modules and packages that download a binary need: pnpm 10 and later skip them unless approved. Nothing is recorded in pnpm's config. Only used when tend installs the package."`
}

// pnpmGroups matches the directory of a group of global packages.
var pnpmGroups = regexp.MustCompile(`/global/v[0-9]+/[^/]+$`)

// pnpmItself are the names of pnpm's own commands. pnpm setup puts them beside
// those of the packages, partly as scripts that lead to no package. corepack has
// commands of these names too, which pnpm add puts in their place: pnpm's there
// are no problem, but a removal of corepack leaves them.
var pnpmItself = []string{"pn", "pnpm", "pnpx", "pnx"}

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
	// Problems are the package's commands that are missing from pnpm's global
	// bin directory, or have another program at their name there, sorted.
	Problems []string `json:"problems,omitempty"`
}

type pnpmPackageImpl struct{}

// PnpmPackage manages a package pnpm installs globally for a user.
var PnpmPackage = resource.Define[PnpmPackageSpec, pnpmObserved, struct{}]("pnpm_package",
	"A Node.js package installed globally with pnpm for a user, in pnpm's default home: ~/.local/share/pnpm, or on a Mac ~/Library/pnpm. Its commands go in bin there (pnpm 10: in the home itself), which tend does not put on the user's PATH. pnpm must be installed first: the one in that home, else the one on PATH, such as Homebrew's on a Mac. With pnpm 10, that home must be a real directory, and so must those above it in the user's home, such as ~/.local/share: through a symbolic link, pnpm 10 fails every global change after the first. pnpm 11 and later work with a link. Packages for every user are npm_package's. tend manages its version when set, and that its commands are linked: the plan shows another program at the path of one as a problem, and the apply replaces it, unless ignore_changes lists \"problems\". What is at such a path before pnpm installs the package, or a version that brings the command, pnpm replaces without a word: keep your own programs elsewhere. Removing it uninstalls the package; another program at one of its commands' paths stays. A script of pnpm's that you edit in place still counts as pnpm's. What is at the names of pnpm's own commands (pnpm, pnpx, pn, pnx) is no problem: an update of a package that has them too, such as corepack, replaces it, and a removal leaves it. tend neither changes nor removes one that pnpm 11 or later installed in a group with others (pnpm add --global a,b), and fails: pnpm would remove them all.",
	false, pnpmPackageImpl{})

func (pnpmPackageImpl) Systems() []string { return linuxAndMacOS }

func (pnpmPackageImpl) ID(s *PnpmPackageSpec) string { return s.User + ": " + s.Name }

func (pnpmPackageImpl) Read(c *resource.Ctx, s *PnpmPackageSpec) (pnpmObserved, bool, error) {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return pnpmObserved{}, false, err
	}
	p, ok, err := findPnpm(sc)
	if err != nil || !ok {
		c.Unseen, c.Unmet.Now = !ok, "pnpm is not installed" // the same apply may install it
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

func (pnpmPackageImpl) Create(c *resource.Ctx, s *PnpmPackageSpec, existing *pnpmObserved) (struct{}, error) {
	if existing != nil {
		if existing.Version == s.Version && len(existing.Problems) == 0 {
			return struct{}{}, nil
		}
		return struct{}{}, pnpmConverge(c, s, *existing)
	}
	p, err := needPnpm(c, s.User)
	if err != nil {
		return struct{}{}, err
	}
	if _, err = p.install(c, s, s.Version); err != nil {
		// A failed Create leaves nothing, which the next plan would adopt.
		if uerr := p.uninstall(c, s.Name); uerr != nil {
			err = fmt.Errorf("%w; undoing it failed: %v", err, uerr)
		}
	}
	return struct{}{}, err
}

func (pnpmPackageImpl) Update(c *resource.Ctx, s *PnpmPackageSpec, current pnpmObserved, _ struct{}) error {
	return pnpmConverge(c, s, current)
}

// pnpmConverge adds the pinned version when it differs from current, else
// the installed one again, which relinks missing commands and never
// upgrades. pnpm add puts a command in the place of whatever is at its name.
// current is Read's observation, with what the lifecycle ignores
// shown as desired: a version it ignores stays as it is, and so do commands
// that are missing, or have another program at their name.
func pnpmConverge(c *resource.Ctx, s *PnpmPackageSpec, current pnpmObserved) error {
	p, err := needPnpm(c, s.User)
	if err != nil {
		return err
	}
	pkgs, err := p.listAll(c)
	if err != nil {
		return err
	}
	g, ok := pkgs[s.Name]
	if !ok {
		return fmt.Errorf("pnpm list --global no longer shows %s", s.Name)
	}
	if err := pnpmGrouped(pkgs, s.Name); err != nil {
		return err
	}
	if g, err = p.commands(c, pkgs, s.Name); err != nil {
		return err
	}
	version := g.Version
	if s.Version != "" && current.Version != s.Version {
		version = s.Version
	}
	keep := ignored(c, "problems")
	if keep {
		// Not the commands of other packages, which pnpm add leaves alone while
		// they are there: with a project-aware one gone, it would replace or
		// delete the file beside it (leadsTo).
		if err := p.setAside(c, g.BinDir, g.Foreign); err != nil {
			return err
		}
	}
	now, err := p.install(c, s, version)
	if now.Path != "" && now.Path != g.Path {
		err = errors.Join(err, p.unlinkLeft(c, g, now.Bins))
	}
	if keep {
		err = errors.Join(err, p.unlinkAgain(c, now, g.Missing), p.putBack(c, g.BinDir, g.Foreign))
	}
	return err
}

func (pnpmPackageImpl) Delete(c *resource.Ctx, s *PnpmPackageSpec, _ struct{}) error {
	sc, ok, err := toolScope(c, s.User)
	if err != nil || !ok {
		return err
	}
	p, ok, err := findPnpm(sc)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("pnpm is needed to remove pnpm_package %q: remove it before pnpm (depends_on), or forget it with a removed block (on_remove = \"forget\")", pnpmPackageImpl{}.ID(s))
	}
	return p.uninstall(c, s.Name)
}

// pnpm runs a user's pnpm on their global packages.
type pnpm struct {
	sc scope
	// path is the pnpm tend runs, and home the user's PNPM_HOME.
	path, home string
}

var pnpmTool = languageTool{Name: "pnpm", Linux: anyLinuxPackage, Formula: "pnpm"}

// pnpmHome is pnpm's default home in a user's home directory on the system
// goos, which pnpm setup also writes.
func pnpmHome(goos, home string) string {
	if goos == "darwin" {
		return filepath.Join(home, "Library", "pnpm")
	}
	return filepath.Join(home, ".local", "share", "pnpm")
}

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
	home = pnpmHome(runtime.GOOS, home)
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
		return pnpm{}, pnpmTool.missing(sc.Owner.Name)
	}
	return p, nil
}

// command runs pnpm with args as the user, with pnpmEnv's environment.
func (p pnpm) command(buildScripts bool, args ...string) resource.Command {
	return p.sc.command(p.path, args, pnpmEnv(p.home, hostenv.PathOf(p.sc.Owner.UID), buildScripts)...)
}

// pnpmEnv is what pnpm needs beyond the clean environment of a user's
// command: PNPM_HOME, without which pnpm 10 finds no global bin directory,
// and PATH with the global bin directory first (PNPM_HOME/bin on pnpm 11
// and later, PNPM_HOME on 10), as pnpm 10 to 12 refuse global changes
// otherwise; path is that of the user's commands. buildScripts allows every install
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

// uninstall removes the package name, if pnpm lists it, unless it is
// grouped with others (pnpmGrouped). pnpm deletes whatever is at the names of
// the package's commands: what is not the package's, such as a program the user
// put there, waits aside meanwhile.
func (p pnpm) uninstall(c *resource.Ctx, name string) (err error) {
	pkgs, err := p.listAll(c)
	if err != nil || pkgs == nil {
		return err
	}
	if _, ok := pkgs[name]; !ok {
		// A run that was killed after pnpm remove left them aside.
		dir, err := p.binDir(c)
		if err != nil {
			return err
		}
		return p.putBack(c, dir, nil)
	}
	if err := pnpmGrouped(pkgs, name); err != nil {
		return fmt.Errorf("%w, or forget it (on_remove = \"forget\")", err)
	}
	// While its package.json is there to say what they are. Where tend cannot
	// read that, pnpm deletes none of them; but it does where only the
	// programs at their names cannot be looked at.
	g, cerr := p.commands(c, pkgs, name)
	if cerr != nil {
		if len(g.Bins) > 0 || resource.Interrupted(cerr) {
			return cerr
		}
		c.Logf("commands of %s that pnpm leaves stay: %v", name, cerr)
	}
	for _, cmd := range g.Others {
		c.Logf("keeping %s: it is not %s's command", filepath.Join(g.BinDir, cmd), name)
	}
	if err := p.setAside(c, g.BinDir, g.Others); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, p.putBack(c, g.BinDir, g.Others)) }()
	c.Logf("pnpm remove --global %s (user %s)", name, p.sc.User)
	if _, err := c.Run(p.command(false, "remove", "--global", name)); err != nil {
		return err
	}
	return p.unlinkLeft(c, g, nil)
}

// install adds name at version, or the latest when it is empty, and checks
// what pnpm then lists, which it returns.
func (p pnpm) install(c *resource.Ctx, s *PnpmPackageSpec, version string) (pnpmGlobal, error) {
	if err := p.add(c, s, version); err != nil {
		return pnpmGlobal{}, err
	}
	return p.verify(c, s.Name, version)
}

// verify checks that pnpm add installed name, at version unless it is
// empty, with its commands, and returns what is installed.
func (p pnpm) verify(c *resource.Ctx, name, version string) (pnpmGlobal, error) {
	g, ok, err := p.read(c, name)
	switch {
	case err != nil:
		return pnpmGlobal{}, err
	case !ok:
		return g, fmt.Errorf("pnpm list --global does not show %s after pnpm add", name)
	case version != "" && g.Version != version:
		return g, fmt.Errorf("pnpm list --global shows %s %s after pnpm add, not %s", name, g.Version, version)
	case len(g.Missing)+len(g.Foreign) > 0:
		return g, fmt.Errorf("pnpm did not link %s into %s", strings.Join(slices.Sorted(slices.Values(slices.Concat(g.Missing, g.Foreign))), ", "), g.BinDir)
	}
	return g, nil
}

// unlinkLeft deletes the commands that pnpm left behind of g, a package that
// it removed or replaced by one with the commands now. pnpm 10.33 on Node.js 22
// leaves those of directories.bin. One is g's while it leads where it did: what
// has come to its name since stays, as the command of another package with that
// name, which pnpm 10 links then.
func (p pnpm) unlinkLeft(c *resource.Ctx, g pnpmGlobal, now map[string]string) error {
	args := []string{"-c", unlinkScript, "sh", g.BinDir}
	for _, cmd := range slices.Sorted(maps.Keys(g.Own)) {
		if _, ok := now[cmd]; !ok {
			args = append(args, cmd, g.Own[cmd])
		}
	}
	if len(args) == 4 {
		return nil
	}
	// As the user, in whose directory they are.
	_, err := c.Run(p.sc.command("sh", args))
	return err
}

// leadsTo is a shell function that prints where the command $1 of pnpm's leads:
// the target of a link, or the file that a script of pnpm's runs, both from the
// command's directory; and nothing for any other file. $1 has a slash.
//
// The scripts give the file after their own directory, in the last line that runs
// it: as "$basedir/<path>" up to pnpm 11.28, as "$basedir_abs/<path>" in some of
// pnpm 12, and as "$basedir_abs"/'<path>' since. From pnpm 11 on they end with a
// comment that has the whole path, which stands in for a line that is written
// another way.
//
// The command of a package that pnpm's setting globalShims names, by default node,
// deno, bun and the package managers, runs the version that the project around it
// pins. From pnpm 12.3 on it is no script but pnpm's own program, a link or a copy
// that may be older than the pnpm there is, and the file beside it has the path.
// That file stays when the user puts a program of their own at the name, so the
// program has to be pnpm's too: it holds the name of that file.
const leadsTo = `leads_to() {
	if [ -L "$1" ]; then
		readlink "$1"
	elif [ -f "$1" ] && [ -f "${1%/*}/.pnpm-shim-v1-${1##*/}-target" ] &&
		[ "$(head -c 2 "$1")" != '#!' ] && LC_ALL=C grep -qF .pnpm-shim-v1 "$1"; then
		head -n 1 "${1%/*}/.pnpm-shim-v1-${1##*/}-target"
	elif [ -f "$1" ]; then
		head -c 65536 "$1" | sed -n -e 's|^.*"\$basedir\(_abs\)\{0,1\}/\([^"]*\)" *"\$@"$|\2|p' \
			-e 's|^.*"\$basedir_abs"/'\''\([^'\'']*\)'\'' *"\$@"$|\1|p' -e 's|^# cmd-shim-target=||p' | head -n 1
	fi
}
`

// unlinkScript deletes commands in the directory $1: after it come each
// one's name and where it leads.
const unlinkScript = leadsTo + `cd "$1" 2>/dev/null || exit 0
shift
while [ $# -gt 0 ]; do
	if [ "$(leads_to "./$1")" = "$2" ]; then rm -f "./$1" || exit; fi
	shift 2
done`

// pnpmLead says where a path leads.
type pnpmLead struct {
	// To is what leadsTo prints for it.
	To string
	// At is the path of To, or else of what is there, with the links on the way
	// resolved: pnpm 11 and later reach a package through links. It is empty when
	// nothing is there.
	At string
}

// in reports whether l leads into the directory that dir leads to.
func (l pnpmLead) in(dir pnpmLead) bool {
	return dir.At != "" && strings.HasPrefix(l.At, dir.At+"/")
}

// leads looks where the absolute paths lead, as the user, who may have put
// anything there.
func (p pnpm) leads(c *resource.Ctx, paths []string) ([]pnpmLead, error) {
	out, err := c.Output(p.sc.command("sh", append([]string{"-c", leadsScript, "sh"}, paths...)))
	if err != nil {
		return nil, err
	}
	fields := strings.Split(out, "\x00")
	if len(fields) != 2*len(paths)+1 {
		return nil, fmt.Errorf("looking at %s printed %q", strings.Join(paths, ", "), c.Shown(out))
	}
	leads := make([]pnpmLead, len(paths))
	for i := range leads {
		leads[i] = pnpmLead{To: fields[2*i], At: fields[2*i+1]}
	}
	return leads, nil
}

// leadsScript prints a pnpmLead for each argument, a NUL after each field. Of a
// path that is gone in part, it resolves what is there.
const leadsScript = leadsTo + `for path; do
	if [ ! -e "$path" ] && [ ! -L "$path" ]; then
		printf '\0\0'
		continue
	fi
	to=$(leads_to "$path")
	at=${to:-$path}
	case $at in
	/*) ;;
	*) at=${path%/*}/$at ;;
	esac
	rest=
	until real=$(cd -P "$at/" 2>/dev/null && pwd -P); do
		rest=/${at##*/}$rest
		at=${at%/*}
	done
	printf '%s\0%s\0' "$to" "${real%/}$rest"
done`

// setAside gives the programs cmds in the directory bin the names under which
// they wait (keptPrefix) while pnpm deletes or replaces what is at the names of a
// package's commands. putBack ends it, also when this run is killed: then the
// next removal does.
func (p pnpm) setAside(c *resource.Ctx, bin string, cmds []string) error {
	if len(cmds) == 0 {
		return nil
	}
	var asides []string
	for _, cmd := range cmds {
		asides = append(asides, filepath.Join(bin, keptPrefix+cmd))
	}
	leads, err := p.leads(c, asides)
	if err != nil {
		return err
	}
	for i, l := range leads {
		if l.At != "" {
			return keptTwice(bin, cmds[i])
		}
	}
	if _, err = c.Run(p.sc.command("sh", append([]string{"-c", setAsideScript, "sh", bin}, cmds...))); err != nil {
		return errors.Join(err, p.putBack(c, bin, cmds))
	}
	return nil
}

// pnpmCopy is the name of a copy of pnpm that is being made. It gets the name
// under which it waits once it is whole: a run that is stopped meanwhile leaves
// nothing that putBack, or the next run, takes for the program.
const pnpmCopy = ".tend-copy-pnpm"

// setAsideScript has the directory in $1, and the names after it. The pnpm there
// is the one that tend runs meanwhile, so it stays, and a copy waits.
const setAsideScript = `cd "$1" || exit
shift
for cmd; do
	from=./$cmd
	if [ "$cmd" = pnpm ]; then
		from=` + pnpmCopy + `
		rm -rf "$from" && cp -pRP ./pnpm "$from" || exit
	fi
	mv -f "$from" "` + keptPrefix + `$cmd" || exit
done`

// putBack gives what waits aside in the directory bin its name back: the
// programs cmds, which this run set aside, whatever pnpm has put there since, and
// those that a killed run left when nothing is there. It deletes a copy that was
// not finished.
func (p pnpm) putBack(c *resource.Ctx, bin string, cmds []string) error {
	if bin == "" {
		return nil
	}
	_, err := c.Run(p.sc.command("sh", append([]string{"-c", putBackScript, "sh", bin}, cmds...)))
	return err
}

// putBackScript has the directory in $1, and the names after it.
const putBackScript = `cd "$1" 2>/dev/null || exit 0
shift
there() { [ -e "$1" ] || [ -L "$1" ]; }
failed=0
rm -rf ` + pnpmCopy + ` || failed=1
for cmd; do
	if there "` + keptPrefix + `$cmd"; then rm -f "./$cmd" || failed=1; fi
done
for kept in ` + keptPrefix + `*; do
	cmd=${kept#` + keptPrefix + `}
	if there "$kept" && ! there "./$cmd"; then mv -f "$kept" "./$cmd" || failed=1; fi
done
exit $failed`

// unlinkAgain deletes the commands cmds, which were missing before pnpm add
// installed g, and which it linked.
func (p pnpm) unlinkAgain(c *resource.Ctx, g pnpmGlobal, cmds []string) error {
	args := []string{"-f", "--"}
	for _, cmd := range cmds {
		if _, ok := g.Bins[cmd]; ok {
			args = append(args, filepath.Join(g.BinDir, cmd))
		}
	}
	if len(args) == 2 {
		return nil
	}
	_, err := c.Run(p.sc.command("rm", args))
	return err
}

// pnpmGlobal is a package installed globally, as pnpm list shows it.
type pnpmGlobal struct {
	Version string `json:"version"`
	// Path is the package's directory.
	Path string `json:"path"`
	// BinDir is pnpm's global bin directory and Bins are the package's
	// commands, as packageBins gives them. All that follows is empty when the
	// package has none.
	BinDir string            `json:"-"`
	Bins   map[string]string `json:"-"`
	// Each command is Missing from BinDir, or it is the package's Own, with
	// where it leads (pnpmLead.To), or something else is at its name, one of
	// Others. Of these, pnpm itself (pnpmItself) is no problem, nor the command of
	// another global package: of two that have one, pnpm links that of the package
	// it finds the name belongs to. The rest are Foreign. Lists are sorted.
	Missing []string          `json:"-"`
	Own     map[string]string `json:"-"`
	Others  []string          `json:"-"`
	Foreign []string          `json:"-"`
}

// observed is g as Read shows it under s: the version only when s pins one.
func (g pnpmGlobal) observed(s *PnpmPackageSpec) pnpmObserved {
	o := pnpmObserved{Problems: g.problems(s.Name)}
	if s.Version != "" {
		o.Version = g.Version
	}
	return o
}

// problems lists what keeps the commands of g, the package name, from working,
// sorted.
func (g pnpmGlobal) problems(name string) []string {
	var out []string
	for _, cmd := range g.Missing {
		out = append(out, filepath.Join(g.BinDir, cmd)+" is missing")
	}
	for _, cmd := range g.Foreign {
		out = append(out, filepath.Join(g.BinDir, cmd)+" is not "+name+"'s command")
	}
	slices.Sort(out)
	return out
}

// read looks name up among the user's global packages, with its commands.
func (p pnpm) read(c *resource.Ctx, name string) (g pnpmGlobal, ok bool, err error) {
	pkgs, err := p.listAll(c)
	if err != nil {
		return pnpmGlobal{}, false, err
	}
	if g, ok = pkgs[name]; !ok {
		return g, false, nil
	}
	g, err = p.commands(c, pkgs, name)
	return g, err == nil, err
}

// binDir is pnpm's global bin directory.
func (p pnpm) binDir(c *resource.Ctx) (string, error) {
	out, err := c.Output(p.command(false, "bin", "--global"))
	if err != nil {
		return "", err
	}
	dir := strings.TrimSpace(out)
	if !filepath.IsAbs(dir) || strings.Contains(dir, "\n") {
		return "", fmt.Errorf("pnpm bin --global printed %q, not a directory", c.Shown(out))
	}
	return dir, nil
}

// commands is the package name of pkgs, as pnpm lists it, with its commands and
// what is at their names in pnpm's global bin directory.
func (p pnpm) commands(c *resource.Ctx, pkgs map[string]pnpmGlobal, name string) (pnpmGlobal, error) {
	g := pkgs[name]
	if !filepath.IsAbs(g.Path) {
		return g, nil
	}
	pj, ok, err := p.manifest(c, g.Path)
	if err != nil || !ok {
		return g, err // pnpm 12's runtimes (node, deno, bun) have no package.json
	}
	if g.Bins = packageBins(pj); len(g.Bins) == 0 {
		return g, nil
	}
	if g.BinDir, err = p.binDir(c); err != nil {
		return g, err
	}
	cmds, paths := slices.Sorted(maps.Keys(g.Bins)), []string{g.Path}
	for _, cmd := range cmds {
		paths = append(paths, filepath.Join(g.BinDir, cmd))
	}
	leads, err := p.leads(c, paths)
	if err != nil {
		return g, err
	}
	g.Own = map[string]string{}
	others := map[string]pnpmLead{}
	for i, cmd := range cmds {
		switch l := leads[i+1]; {
		case l.At == "":
			g.Missing = append(g.Missing, cmd)
		case l.in(leads[0]):
			g.Own[cmd] = l.To
		default:
			g.Others, others[cmd] = append(g.Others, cmd), l
		}
	}
	if len(g.Others) == 0 {
		return g, nil
	}
	paths = nil
	for _, other := range pkgs {
		if filepath.IsAbs(other.Path) {
			paths = append(paths, other.Path)
		}
	}
	if leads, err = p.leads(c, paths); err != nil {
		return g, err
	}
	for _, cmd := range g.Others {
		if !slices.Contains(pnpmItself, cmd) && !slices.ContainsFunc(leads, others[cmd].in) {
			g.Foreign = append(g.Foreign, cmd)
		}
	}
	return g, nil
}

// pnpmGroup is the other packages of pkgs in the group name was installed
// in, sorted. pnpm 11 and later install each group in a directory of its
// own, global/v11/<group>/node_modules; pnpm 10 has no groups.
func pnpmGroup(pkgs map[string]pnpmGlobal, name string) []string {
	dir, ok := strings.CutSuffix(pkgs[name].Path, "/node_modules/"+name)
	if !ok || !pnpmGroups.MatchString(dir) {
		return nil
	}
	var with []string
	for _, n := range slices.Sorted(maps.Keys(pkgs)) {
		if n != name && pkgs[n].Path == dir+"/node_modules/"+n {
			with = append(with, n)
		}
	}
	return with
}

// pnpmGrouped is the error for a package pnpm installed in a group with
// others: pnpm 11 and later remove the whole group when they remove one of
// it, or add one of it again.
func pnpmGrouped(pkgs map[string]pnpmGlobal, name string) error {
	with := pnpmGroup(pkgs, name)
	if len(with) == 0 {
		return nil
	}
	return fmt.Errorf("pnpm installed %s in one group with %s, and would remove them all: install those again on their own first (pnpm add --global)", name, strings.Join(with, ", "))
}

// listAll lists the user's global packages by name. A plan must create
// nothing, and would fail where the user cannot, such as
// in a home the same apply gives them; but to list global packages pnpm
// makes its global bin directory: 10 PNPM_HOME, 11 PNPM_HOME/bin (12
// nothing). So there are none, without running pnpm, while PNPM_HOME is not a
// directory: with pnpm's default directories no global package is
// installed then. Once it is, pnpm lists with it as the global bin
// directory: 10's own, and one 11 need not make. What pnpm 10 to 12 list
// does not depend on it.
func (p pnpm) listAll(c *resource.Ctx) (map[string]pnpmGlobal, error) {
	fi, err := os.Stat(p.home)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || err == nil && !fi.IsDir() {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out, err := c.Output(p.command(false, "list", "--global", "--depth=0", "--json", "--config.global-bin-dir="+p.home))
	if err != nil {
		return nil, err
	}
	pkgs, err := parsePnpmList(out)
	return pkgs, c.Misread("pnpm", err)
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
	if pj, err = decodePackageJSON(path, content); err != nil {
		return pkgJSON{}, false, err
	}
	if bin, ok := pj.binDir(); ok {
		out, err := c.Output(p.sc.command("sh", []string{"-c", binFilesScript, "sh", filepath.Join(dir, bin)}))
		if err != nil {
			return pkgJSON{}, false, err
		}
		for f := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
			if f != "" {
				pj.BinFiles = append(pj.BinFiles, strings.TrimPrefix(f, dir+"/"))
			}
		}
	}
	return pj, true, nil
}

// binFilesScript prints the files in the directory $1 and below, each with a
// NUL after it, but for hidden ones and links, which pnpm does not link as
// commands.
const binFilesScript = `list() {
	for f in "$1"/*; do
		if [ -L "$f" ]; then continue; fi
		if [ -d "$f" ]; then list "$f"; elif [ -f "$f" ]; then printf '%s\0' "$f"; fi
	done
}
list "$1"`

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
