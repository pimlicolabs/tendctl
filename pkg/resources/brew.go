package resources

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/nss"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// This file is what the Homebrew types share. brew runs as the user who owns
// it, never as root. What is installed is read from the files that brew keeps
// about it, not from brew: they need no network, and they name everything,
// also a package of a tap that is gone or not trusted, which brew info
// --installed leaves out without a word.

// brewPrefixes are the directories Homebrew installs itself in: on Apple
// silicon and on Intel.
var brewPrefixes = []string{"/opt/homebrew", "/usr/local"}

// errBrewMissing is the error of what needs Homebrew on a host without it.
var errBrewMissing = errors.New("Homebrew is not installed: install it first, as https://brew.sh says, such as with an exec in depends_on")

// homebrew is the Homebrew of a host.
type homebrew struct {
	bin string // the brew command
	uid int    // whose it is
	// root is its prefix, which its owner can change: what is read in it is
	// resolved inside it.
	root *os.Root
}

// openBrew opens the host's Homebrew, which the caller closes. ok is false
// when there is none.
func openBrew() (b *homebrew, ok bool, err error) {
	for _, prefix := range brewPrefixes {
		bin := filepath.Join(prefix, "bin/brew")
		if _, err := os.Stat(bin); isGone(err) {
			continue
		} else if err != nil {
			return nil, false, err
		}
		root, err := os.OpenRoot(prefix)
		if err != nil {
			return nil, false, err
		}
		uid, err := brewOwner(root)
		if err != nil {
			root.Close()
			return nil, false, err
		}
		return &homebrew{bin: bin, uid: uid, root: root}, true, nil
	}
	return nil, false, nil
}

// brewOwner is whose the Homebrew in root is: the owner of its prefix, or on
// Intel, where that is root's /usr/local, of its repository in it. Whose
// bin/brew is says nothing: Homebrew's owner can make it a link to a file of
// another user, as whom tend would then run what they put there.
func brewOwner(root *os.Root) (int, error) {
	fi, err := root.Stat(".")
	if err != nil {
		return 0, err
	}
	if uid := int(statOf(fi).Uid); uid != 0 {
		return uid, nil
	}
	fi, err = root.Lstat("Homebrew")
	if isGone(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return int(statOf(fi).Uid), nil
}

// needBrew is openBrew for Create and Update.
func needBrew() (*homebrew, error) {
	b, ok, err := openBrew()
	if err == nil && !ok {
		err = errBrewMissing
	}
	return b, err
}

func (b *homebrew) Close() { b.root.Close() }

// brewEnv keeps brew to what it is asked for. By itself it upgrades Homebrew
// before an install, and after an install or an uninstall removes old versions
// and dependencies that nothing needs any more.
var brewEnv = []string{
	"HOMEBREW_NO_AUTO_UPDATE=1",
	"HOMEBREW_NO_INSTALL_UPGRADE=1",
	"HOMEBREW_NO_INSTALL_CLEANUP=1",
	"HOMEBREW_NO_AUTOREMOVE=1",
	"HOMEBREW_NO_ANALYTICS=1",
	"HOMEBREW_NO_ENV_HINTS=1",
	"HOMEBREW_NO_COLOR=1",
	"HOMEBREW_NO_EMOJI=1",
	"NONINTERACTIVE=1",
}

// command is a brew command, run as Homebrew's owner. It runs in /, so that
// brew takes no name for a file in the owner's home.
func (b *homebrew) command(args []string, env ...string) (resource.Command, error) {
	if b.uid == 0 {
		return resource.Command{}, fmt.Errorf("the Homebrew in %s belongs to root, and Homebrew does not run as root: give it to the user who is to run it", b.root.Name())
	}
	u, err := nss.LookupID(b.uid)
	if err != nil {
		return resource.Command{}, fmt.Errorf("owner of %s: %w", b.root.Name(), err)
	}
	return resource.Command{Name: b.bin, Args: args, User: u.Username, Dir: "/", Env: slices.Concat(brewEnv, env)}, nil
}

// ask runs a brew command that changes nothing, and returns what it prints on
// its standard output: warnings are on the other one.
func (b *homebrew) ask(c *resource.Ctx, env []string, args ...string) (string, error) {
	cmd, err := b.command(args, env...)
	if err != nil {
		return "", err
	}
	out, err := c.Output(cmd)
	return out, brewFailed(c, err)
}

// brewError is the error of a brew that failed, without the credentials in the
// URLs that brew printed, such as the one a tap had.
type brewError struct{ err error }

var brewUserinfo = regexp.MustCompile(`(://)[^\s/]*@`)

func (e brewError) Error() string { return brewUserinfo.ReplaceAllString(e.err.Error(), "${1}****@") }
func (e brewError) Unwrap() error { return e.err }

// brewFailed makes the error of brew, or nil, a brewError, unless the person
// running tend asked to see what is hidden.
func brewFailed(c *resource.Ctx, err error) error {
	if err == nil || c.ShowOutput {
		return err
	}
	return brewError{err}
}

// brewLockWait is how long a command waits for another brew to be done with
// the same package.
const brewLockWait = 10 * time.Minute

// run logs and runs a brew command that changes the host. Of a failure that
// the config can do something about, the error says what (brewHint).
//
// brew can fail with exit code 0, as when it is to uninstall a pinned formula,
// and leave a package it says it could not install. So the callers look
// at the host after it.
func (b *homebrew) run(c *resource.Ctx, args ...string) (string, error) {
	cmd, err := b.command(args)
	if err != nil {
		return "", err
	}
	return b.runCommand(c, cmd)
}

func (b *homebrew) runCommand(c *resource.Ctx, cmd resource.Command) (string, error) {
	c.Logf("brew %s", strings.Join(cmd.Args, " "))
	out, err := retryBusy(c, brewLockWait, func(time.Duration) (string, error) { return c.Run(cmd) }, brewLocked)
	err = brewFailed(c, err)
	if hint := brewHint(c, out, cmd.User); err != nil && hint != "" {
		err = fmt.Errorf("%w\n%s", err, hint)
	}
	return out, err
}

// install runs brew install for the formula or the cask name. brew first downloads its index of formulae and
// casks when its copy is older than some minutes, as apt-get update does
// before an apt_package's install. The rest of brew update does not run: it
// upgrades Homebrew itself, and moves every tap.
//
// A build and a post-install step run on a terminal that brew makes for them,
// and brew waits for them also when it is interrupted: CtrlC reaches them.
//
// The dependencies that brew installs first stay when it fails after them, and
// the error names them: another brew can have come to need them since.
func (b *homebrew) install(c *resource.Ctx, name string, options ...string) (string, error) {
	cmd, err := b.command(slices.Concat([]string{"install"}, options, []string{name}), "HOMEBREW_FORCE_API_AUTO_UPDATE=1")
	if err != nil {
		return "", err
	}
	cmd.CtrlC = true
	before, err := b.names()
	if err != nil {
		return "", err
	}
	out, err := b.runCommand(c, cmd)
	if err == nil {
		return out, nil
	}
	after, rerr := b.names()
	if rerr != nil {
		return out, errors.Join(err, rerr)
	}
	brought := slices.DeleteFunc(without(after, before), func(n string) bool { return path.Base(n) == path.Base(name) })
	if len(brought) > 0 {
		err = fmt.Errorf("%w\nWhat brew installed before that for %s stays: %s. brew autoremove removes the formulae that nothing needs", err, name, strings.Join(brought, ", "))
	}
	return out, err
}

// names are the names of all that is installed, a cask's after caskNeeds.
func (b *homebrew) names() ([]string, error) {
	formulae, err := b.formulae()
	if err != nil {
		return nil, err
	}
	casks, err := b.casks()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, f := range formulae {
		names = append(names, f.Name)
	}
	for _, k := range casks {
		names = append(names, caskNeeds+k.Name)
	}
	return names, nil
}

// brewLocked returns the line of out that says another brew is at work on the
// same package, or "".
func brewLocked(out string) string {
	for line := range strings.Lines(out) {
		if strings.Contains(line, " process has already locked ") {
			return strings.TrimPrefix(strings.TrimSpace(line), "Error: ")
		}
	}
	return ""
}

// untrustedTap is brew's refusal to load a package of a tap it does not trust.
var untrustedTap = regexp.MustCompile(`Refusing to load (?:formula|cask) \S+ from untrusted tap (\S+)\.`)

// unknownInTap is brew's answer to the name of a formula or a cask that the
// copy of its tap does not have.
var unknownInTap = regexp.MustCompile(`No available formula with the name "[^"]+/|Cask '[^']+' is unavailable: '[^']+/Library/Taps/`)

// brewHint says what helps against a failure of brew, whose output is out and
// which user ran, or is "".
func brewHint(c *resource.Ctx, out, user string) string {
	if m := untrustedTap.FindStringSubmatch(out); m != nil {
		return fmt.Sprintf("To let Homebrew load everything in %s, set trust = true on its brew_tap", c.Shown(m[1]))
	}
	switch {
	case strings.Contains(out, "sudo: a password is required"), strings.Contains(out, "requires sudo, but sudo is unavailable"):
		return fmt.Sprintf("It needs root, for which Homebrew runs sudo as %s, and tend has no password to give it. Run the brew command as %s in a terminal and apply again, or let %s use sudo without a password", user, user, user)
	case unknownInTap.MatchString(out):
		return "tend does not update a tap that is on the host: when this is new in it, run brew update"
	}
	return ""
}

// brewName is a formula or a cask as Homebrew writes it: its name alone when
// it is Homebrew's own, else after its tap's.
var brewName = regexp.MustCompile(`^(?:[a-z0-9][a-z0-9_.-]*/[a-z0-9][a-z0-9_.-]*/)?[a-z0-9][a-z0-9+@_.-]*$`)

// checkBrewName checks the name of a formula or a cask, what; core is the tap
// of Homebrew's own ones.
func checkBrewName(name, what, core, example string) error {
	if !brewName.MatchString(name) {
		return fmt.Errorf(`name %q must be a %s as Homebrew writes it, such as %q, or "user/repo/name" for one from a tap: lowercase letters, digits and "+-._@"`, name, what, example)
	}
	if own, ok := strings.CutPrefix(name, core+"/"); ok {
		return fmt.Errorf("name %q must be %q: %s is Homebrew's own", name, own, core)
	}
	if tap := tapOf(name); tap != "" {
		return checkTapRepo("name", tap)
	}
	return nil
}

// tapOf is the tap in the name of a formula or a cask, or "" for Homebrew's
// own.
func tapOf(name string) string {
	if dir := path.Dir(name); dir != "." {
		return dir
	}
	return ""
}

// checkTapRepo refuses a tap named after its GitHub repository.
func checkTapRepo(attr, tap string) error {
	user, repo, _ := strings.Cut(tap, "/")
	if short, ok := strings.CutPrefix(repo, "homebrew-"); ok {
		return fmt.Errorf("%s: write the tap %s as Homebrew does, %s/%s", attr, tap, user, short)
	}
	return nil
}

// brewReceipt is what brew writes about a package it installed, in
// INSTALL_RECEIPT.json.
type brewReceipt struct {
	OnRequest bool `json:"installed_on_request"`
	Source    struct {
		Tap     string `json:"tap"`
		Version string `json:"version"`
	} `json:"source"`
	// Dependencies are a list for a formula, a list for each kind for a cask.
	Dependencies json.RawMessage `json:"runtime_dependencies"`
	// Artifacts are, for a cask, what uninstalling it removes.
	Artifacts []map[string]json.RawMessage `json:"uninstall_artifacts"`
}

// brewDep is a dependency in a receipt.
type brewDep struct {
	Name string `json:"full_name"`
}

const brewReceiptName = "INSTALL_RECEIPT.json"

// readReceipt reads the receipt in dir, relative to the prefix.
func (b *homebrew) readReceipt(dir string) (r brewReceipt, ok bool, err error) {
	name := dir + "/" + brewReceiptName
	content, ok, err := readFileIn(b.root, name)
	if err != nil || !ok {
		return r, false, err
	}
	if err := json.Unmarshal(content, &r); err != nil {
		return r, false, fmt.Errorf("%s: %w", filepath.Join(b.root.Name(), name), err)
	}
	return r, true, nil
}

// readDir lists the names in dir, relative to the prefix, sorted; none when it
// is not there.
func (b *homebrew) readDir(dir string) ([]string, error) {
	d, err := b.root.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if isGone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	slices.Sort(names)
	return names, err
}

// formula is an installed formula.
type formula struct {
	// Rack is its directory in the Cellar: its name without the tap.
	Rack string
	// Name is its name as Homebrew writes it, and as the config has it.
	Name string
	// OnRequest is false for one that was only installed as a dependency.
	OnRequest bool
	// Deps are the racks of all it needs, directly or not.
	Deps []string
	// Pinned reports whether brew pin keeps its version.
	Pinned bool
	// Unlinked reports whether brew did not link its commands and other files
	// into the prefix, although the formula is not one that it leaves out of
	// there (keg-only).
	Unlinked bool
}

// fullName is a package's name as Homebrew writes it. One without a tap was
// installed from a file, and has its name alone too.
func fullName(tap, core, name string) string {
	if tap == "" || tap == core {
		return name
	}
	return tap + "/" + name
}

// The taps of Homebrew's own formulae and casks.
const (
	brewCore = "homebrew/core"
	brewCask = "homebrew/cask"
)

// formula reads the installed formula name; ok is false when it is not
// installed, also when another tap's of the same name is. A formula that was
// renamed is found by its old name too: brew leaves a link.
func (b *homebrew) formula(name string) (f formula, ok bool, err error) {
	rack, err := b.renamed("Cellar", path.Base(name))
	if err != nil {
		return formula{}, false, err
	}
	f, ok, err = b.readRack(rack)
	if err != nil || !ok || tapOf(f.Name) != tapOf(name) {
		return formula{}, false, err
	}
	return f, true, nil
}

// renamed is the name that the entry name of dir, relative to the prefix, has
// now: where the link leads that brew leaves in place of a package it renamed.
func (b *homebrew) renamed(dir, name string) (string, error) {
	target, err := b.root.Readlink(dir + "/" + name)
	switch {
	case isGone(err), errors.Is(err, syscall.EINVAL): // nothing, or no link
		return name, nil
	case err != nil:
		return "", err
	}
	return path.Base(target), nil
}

// readRack reads the formula whose directory in the Cellar is rack. Of several
// versions, the one in use counts.
func (b *homebrew) readRack(rack string) (formula, bool, error) {
	versions, err := b.readDir("Cellar/" + rack)
	if err != nil {
		return formula{}, false, err
	}
	if inUse, err := b.root.Readlink("opt/" + rack); err == nil {
		versions = append(versions, path.Base(inUse))
	}
	for _, v := range slices.Backward(versions) {
		r, ok, err := b.readReceipt("Cellar/" + rack + "/" + v)
		if err != nil {
			return formula{}, false, err
		}
		if !ok {
			continue
		}
		f := formula{Rack: rack, Name: fullName(r.Source.Tap, brewCore, rack), OnRequest: r.OnRequest}
		deps, err := formulaDeps(r.Dependencies)
		if err != nil {
			return formula{}, false, fmt.Errorf("receipt of %s: %w", rack, err)
		}
		if f.Deps, err = b.places("Cellar", deps); err != nil {
			return formula{}, false, err
		}
		_, err = b.root.Lstat("var/homebrew/pinned/" + rack)
		if err != nil && !isGone(err) {
			return formula{}, false, err
		}
		f.Pinned = err == nil
		f.Unlinked, err = b.unlinked(rack, v)
		return f, err == nil, err
	}
	return formula{}, false, nil
}

// kegOnly is how the source of a formula says that brew does not link it.
var kegOnly = regexp.MustCompile(`(?m)^\s*keg_only\b`)

// unlinked is formula.Unlinked for the version of rack. brew keeps the source of
// what it installed beside it.
func (b *homebrew) unlinked(rack, version string) (bool, error) {
	if _, err := b.root.Lstat("var/homebrew/linked/" + rack); err == nil || !isGone(err) {
		return false, err
	}
	dir := "Cellar/" + rack + "/" + version + "/.brew"
	names, err := b.readDir(dir)
	if err != nil {
		return false, err
	}
	for _, name := range names { // one, by the name it had when it was installed
		source, ok, err := readFileIn(b.root, dir+"/"+name)
		if err != nil {
			return false, err
		}
		if ok && strings.HasSuffix(name, ".rb") {
			return !kegOnly.Match(source), nil
		}
	}
	return false, nil
}

// places are the directories in dir, Cellar or Caskroom, of the packages that a
// receipt names. It keeps the names that they had when it was written: brew can
// have renamed them since, or moved them to another tap.
func (b *homebrew) places(dir string, names []string) ([]string, error) {
	places := make([]string, len(names))
	for i, name := range names {
		now, err := b.renamed(dir, path.Base(name))
		if err != nil {
			return nil, err
		}
		places[i] = now
	}
	return places, nil
}

// formulaDeps reads the dependencies in a formula's receipt.
func formulaDeps(raw json.RawMessage) ([]string, error) {
	var deps []brewDep
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &deps); err != nil {
			return nil, err
		}
	}
	return depNames(deps), nil
}

func depNames(deps []brewDep) []string {
	names := make([]string, len(deps))
	for i, d := range deps {
		names[i] = d.Name
	}
	return names
}

// formulae lists the installed formulae.
func (b *homebrew) formulae() ([]formula, error) {
	racks, err := b.readDir("Cellar")
	if err != nil {
		return nil, err
	}
	var all []formula
	for _, rack := range racks {
		if to, err := b.renamed("Cellar", rack); err != nil {
			return nil, err
		} else if to != rack {
			continue
		}
		f, ok, err := b.readRack(rack)
		if err != nil {
			return nil, err
		}
		if ok {
			all = append(all, f)
		}
	}
	return all, nil
}

// cask is an installed cask.
type cask struct {
	// Name is its name as Homebrew writes it.
	Name string
	// OnRequest is false for one that was only installed as a dependency.
	OnRequest bool
	// Formulae and Casks are all it needs, directly or not: their racks, and
	// their directories in the Caskroom.
	Formulae, Casks []string
	// Apps are the paths that brew put its apps at.
	Apps []string
	// Missing are those of its apps and of the links to its commands that are
	// not there.
	Missing []string
	// Bare says that brew wrote no receipt for it, so that only its token is
	// known: brew is the last to write it, and did not before Homebrew 4.4.
	Bare bool
}

// cask reads the installed cask name; ok is false when it is not installed,
// also when another tap's of the same name is. One that was renamed is found by
// its old name too, as a formula is.
func (b *homebrew) cask(name string) (k cask, ok bool, err error) {
	token, err := b.renamed("Caskroom", path.Base(name))
	if err != nil {
		return cask{}, false, err
	}
	k, ok, err = b.readCask(token)
	if err != nil || !ok || !k.Bare && tapOf(k.Name) != tapOf(name) {
		return cask{}, false, err
	}
	return k, true, nil
}

// readCask reads the cask whose directory in the Caskroom is token.
func (b *homebrew) readCask(token string) (cask, bool, error) {
	metadata := "Caskroom/" + token + "/.metadata"
	r, ok, err := b.readReceipt(metadata)
	if err != nil {
		return cask{}, false, err
	}
	if !ok {
		// A directory for its version is there all the same.
		names, err := b.readDir(metadata)
		if names = without(names, []string{"config.json"}); err != nil || len(names) == 0 {
			return cask{}, false, err
		}
		k := cask{Name: token, OnRequest: true, Bare: true}
		for _, version := range names {
			files, err := b.readDir(path.Join("Caskroom", token, version))
			if err != nil {
				return cask{}, false, err
			}
			b.findApps(&k, token, version, slices.DeleteFunc(files, func(f string) bool { return path.Ext(f) != ".app" }))
		}
		return k, true, nil
	}
	k := cask{Name: fullName(r.Source.Tap, brewCask, token), OnRequest: r.OnRequest}
	formulae, casks, err := caskDeps(r.Dependencies)
	if err != nil {
		return cask{}, false, fmt.Errorf("receipt of %s: %w", token, err)
	}
	if k.Formulae, err = b.places("Cellar", formulae); err != nil {
		return cask{}, false, err
	}
	if k.Casks, err = b.places("Caskroom", casks); err != nil {
		return cask{}, false, err
	}
	var apps []string
	for _, a := range artifactsOf(r.Artifacts, "app") {
		apps = append(apps, a.source)
	}
	b.findApps(&k, token, r.Source.Version, apps)
	for _, a := range artifactsOf(r.Artifacts, "binary") {
		at := cmp.Or(a.target, path.Base(a.source))
		if strings.ContainsAny(at, "~$") {
			continue // a path that only brew can tell
		}
		if !filepath.IsAbs(at) {
			at = filepath.Join(b.root.Name(), "bin", at)
		}
		if !isThere(at) {
			k.Missing = append(k.Missing, at)
		}
	}
	return k, true, nil
}

// findApps gives k the paths of its apps, which are named as in what the cask
// downloads: brew moves an app out of the Caskroom and leaves a link to it.
func (b *homebrew) findApps(k *cask, token, version string, apps []string) {
	for _, app := range apps {
		at, err := b.root.Readlink(path.Join("Caskroom", token, version, app))
		if err != nil || !filepath.IsAbs(at) {
			continue
		}
		k.Apps = append(k.Apps, at)
		if !isThere(at) {
			k.Missing = append(k.Missing, at)
		}
	}
}

// caskDeps reads the dependencies in a cask's receipt.
func caskDeps(raw json.RawMessage) (formulae, casks []string, err error) {
	var deps struct {
		Formula []brewDep `json:"formula"`
		Cask    []brewDep `json:"cask"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &deps); err != nil {
			return nil, nil, err
		}
	}
	return depNames(deps.Formula), depNames(deps.Cask), nil
}

// artifact is a part of a cask that brew puts in its place: its path in what
// the cask downloads, and the name or path it gets there, or "" for its own name.
type artifact struct{ source, target string }

// artifactsOf returns the artifacts of a kind among a cask's: {"app":
// ["X.app"]}, or ["X.app", {"target": "Y.app"}].
func artifactsOf(artifacts []map[string]json.RawMessage, kind string) []artifact {
	var of []artifact
	for _, a := range artifacts {
		var args []json.RawMessage
		var found artifact
		if json.Unmarshal(a[kind], &args) != nil || len(args) == 0 || json.Unmarshal(args[0], &found.source) != nil {
			continue
		}
		if len(args) > 1 {
			var options struct {
				Target string `json:"target"`
			}
			if json.Unmarshal(args[1], &options) != nil {
				continue
			}
			found.target = options.Target
		}
		of = append(of, found)
	}
	return of
}

// casks lists the installed casks.
func (b *homebrew) casks() ([]cask, error) {
	tokens, err := b.readDir("Caskroom")
	if err != nil {
		return nil, err
	}
	var all []cask
	for _, token := range tokens {
		if to, err := b.renamed("Caskroom", token); err != nil {
			return nil, err
		} else if to != token {
			continue
		}
		k, ok, err := b.readCask(token)
		if err != nil {
			return nil, err
		}
		if ok {
			all = append(all, k)
		}
	}
	return all, nil
}

// needTap is an error when the tap of the package name is not on the host.
// brew install would add it, for no resource to remove.
func (b *homebrew) needTap(c *resource.Ctx, name string) error {
	tap := tapOf(name)
	if tap == "" {
		return nil
	}
	out, err := b.ask(c, nil, "tap")
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Fields(out), tap) {
		return fmt.Errorf("tap %s is not on the host: add it first, with a brew_tap in depends_on", tap)
	}
	return nil
}

// refused reports whether err is of a command that ran and failed, and not
// because the run was stopped.
func refused(err error) bool {
	_, ok := errors.AsType[*exec.ExitError](err)
	return ok
}

// isThere reports whether anything is at path, a link that leads nowhere
// included.
func isThere(path string) bool {
	_, err := os.Lstat(path)
	return err == nil || !errors.Is(err, fs.ErrNotExist)
}
