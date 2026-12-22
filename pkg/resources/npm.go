package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

// What the JavaScript types share: package names and versions as npm and
// pnpm take them, and an installed package's package.json and commands.

var (
	npmName = regexp.MustCompile(`^(@[A-Za-z0-9][A-Za-z0-9._~-]*/)?[A-Za-z0-9][A-Za-z0-9._~-]*$`)
	semver  = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-((?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
)

// checkNpmName checks an npm package name: validate-npm-package-name's
// URL-safe characters, without the deprecated !'()* or a leading ".", "_"
// or "-" (so no flag, path or ".."), an optional @scope/, at most 214
// bytes, and not a name npm reserves. Callers add their hint.
func checkNpmName(name string) error {
	if len(name) > 214 || !npmName.MatchString(name) || name == "node_modules" || name == "favicon.ico" {
		return fmt.Errorf("name %q must be an npm package name, such as \"typescript\" or \"@vue/cli\"", name)
	}
	return nil
}

// checkSemver checks one exact SemVer 2.0 version. A version that is one
// but for a leading "v" or "=" gets the hint to drop it.
func checkSemver(v string) error {
	if semver.MatchString(v) {
		return nil
	}
	for _, prefix := range []string{"v", "="} {
		if rest, ok := strings.CutPrefix(v, prefix); ok && semver.MatchString(rest) {
			return fmt.Errorf("version %q must be one exact version: write it without the %q", v, prefix)
		}
	}
	return fmt.Errorf("version %q must be one exact version, such as \"1.2.3\": not a range or a tag, such as \"^1.2.0\", \"1.2\" or \"latest\"", v)
}

// pkgJSON is the part of a package.json tend reads.
type pkgJSON struct {
	Name    string          `json:"name"`
	Version string          `json:"version"`
	Bin     json.RawMessage `json:"bin"`
}

// readPackageJSON reads <dir>/package.json. A missing file gives an error
// for which errors.Is(err, fs.ErrNotExist) holds; a dangling link or a
// file that is not regular is another error, and one that does not parse
// is "<path>: <error>".
func readPackageJSON(dir string) (pkgJSON, error) {
	p := filepath.Join(dir, "package.json")
	content, exists, err := readText(p)
	if err != nil {
		return pkgJSON{}, err
	}
	if !exists {
		return pkgJSON{}, &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
	}
	return decodePackageJSON(p, content)
}

// decodePackageJSON parses the package.json at path, which errors name.
func decodePackageJSON(path string, content []byte) (pkgJSON, error) {
	var pkg pkgJSON
	if err := json.Unmarshal(content, &pkg); err != nil {
		return pkgJSON{}, fmt.Errorf("%s: %w", path, err)
	}
	return pkg, nil
}

// packageBins gives a package's commands: command name → target path
// inside the package, as npm-normalize-package-bin derives them, from
// which npm and pnpm link them. A string bin is one command named after
// the package without its scope; an array names each command after its
// file; in an object, each key's "\" and ":" become "/" and the name is
// its last element, while "." and ".." and empty names are dropped. A
// target is made relative to the package and cannot leave it; empty and
// non-string targets are dropped; of two keys giving one name, the later
// in sorted order wins. No commands, or another bin: nil. directories.bin
// is not expanded.
func packageBins(p pkgJSON) map[string]string {
	var bins map[string]any
	var one string
	var list []any
	switch {
	case json.Unmarshal(p.Bin, &one) == nil:
		if one == "" || p.Name == "" {
			return nil
		}
		bins = map[string]any{p.Name: one}
	case json.Unmarshal(p.Bin, &list) == nil:
		bins = map[string]any{}
		for _, v := range list {
			if s, ok := v.(string); ok {
				bins[path.Base(s)] = s
			}
		}
	case json.Unmarshal(p.Bin, &bins) == nil:
	default:
		return nil
	}
	// Two keys can give one name; JSON objects lose their order here, so
	// the last key in sorted order wins, whatever the map's order.
	var out map[string]string
	for _, key := range slices.Sorted(maps.Keys(bins)) {
		target, ok := bins[key].(string)
		name := path.Join("/", path.Base(strings.NewReplacer(`\`, "/", ":", "/").Replace(key)))[1:]
		if !ok || name == "" {
			continue
		}
		target = path.Join("/", strings.ReplaceAll(target, `\`, "/"))[1:]
		if target == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[name] = target
	}
	return out
}

// removeLinksInto removes the symlinks in bin whose target, read lexically
// from bin, lies under dir: the commands npm linked for the package at dir,
// which a failed install script leaves behind. bin is opened through
// within, which holds it, and no link on the way may lead out of within: a
// user's ~/.local/bin is opened through their home, so a link they made
// there cannot send root to another directory. A missing within or bin has
// nothing to remove.
func removeLinksInto(within, bin, dir string) error {
	b, err := openWithin(within, bin)
	if err != nil || b == nil {
		return err
	}
	defer b.Close()
	_, err = takeLinksInto(b, bin, dir)
	return err
}

// openWithin opens the directory path through an os.Root at within, which
// holds it, so that no link on the way leads out of within. A missing
// within or path gives nil, without error.
func openWithin(within, path string) (*os.Root, error) {
	rel, err := filepath.Rel(within, path)
	if err != nil || !filepath.IsLocal(rel) && rel != "." {
		return nil, fmt.Errorf("%s is not in %s", path, within)
	}
	r, err := os.OpenRoot(within)
	if err == nil {
		defer r.Close()
		var p *os.Root
		if p, err = r.OpenRoot(rel); err == nil {
			return p, nil
		}
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	return nil, err
}

// npmLink is a command taken out of a bin directory: a link, with its
// target and owner, or another file, moved to Hidden there.
type npmLink struct {
	Name, Target string
	UID, GID     int
	Hidden       string
}

// takeLinksInto removes the symlinks in the opened directory b, whose path
// is bin, whose target, read lexically from bin, lies under dir, and
// returns them, in name order.
func takeLinksInto(b *os.Root, bin, dir string) ([]npmLink, error) {
	f, err := b.Open(".")
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var taken []npmLink
	for _, name := range names {
		target, err := b.Readlink(name)
		if err != nil {
			continue // not a link
		}
		abs := target
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(bin, abs)
		}
		if !strings.HasPrefix(filepath.Clean(abs), dir+"/") {
			continue
		}
		fi, err := b.Lstat(name)
		if err == nil {
			err = b.Remove(name)
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return taken, err
		}
		st := fi.Sys().(*syscall.Stat_t)
		taken = append(taken, npmLink{Name: name, Target: target, UID: int(st.Uid), GID: int(st.Gid)})
	}
	return taken, nil
}

// takeCommands takes out of the opened directory b what is at names, but
// for the names in taken: a link is removed, another file moved to a
// hidden name; a directory stays. It returns them, in names' order.
func takeCommands(b *os.Root, names []string, taken []npmLink) ([]npmLink, error) {
	var out []npmLink
	for _, name := range names {
		if slices.ContainsFunc(taken, func(l npmLink) bool { return l.Name == name }) {
			continue
		}
		fi, err := b.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) || err == nil && fi.IsDir() {
			continue
		}
		if err != nil {
			return out, err
		}
		st := fi.Sys().(*syscall.Stat_t)
		l := npmLink{Name: name, UID: int(st.Uid), GID: int(st.Gid)}
		if fi.Mode()&fs.ModeSymlink != 0 {
			if l.Target, err = b.Readlink(name); err == nil {
				err = b.Remove(name)
			}
		} else {
			l.Hidden = fmt.Sprintf(".%s-tend-%08x", name, rand.Uint32())
			err = b.Rename(name, l.Hidden)
		}
		if err != nil {
			return out, err
		}
		out = append(out, l)
	}
	return out, nil
}

// npmAside is what a package's directory held when an install began, the
// package or what reads as none (an alias, a directory without
// package.json): moved to a hidden name beside it, which npm ignores (npm
// 8 to 10, in node_modules and in a scope's directory, as its own retired
// directories), with its commands in bin taken out: the links into it,
// and whatever is at the names its package.json gives its commands, which
// npm, installing over it, replaces, a file too (npm 8 to 10). The install
// then starts from nothing, as npm's over it does but for those names, and
// a failed one can put it back as it was: npm rolls back only its own
// failures, not what tend's check finds after it, and it leaves a failed
// install script's links either way. Paths are opened through within, as
// removeLinksInto opens them.
type npmAside struct {
	within, bin, dir string
	aside            string // the hidden name, in dir's parent
	links            []npmLink
}

// setAside sets aside what is at dir, with what is in bin at names, the
// commands its package.json gives. Nothing there gives nil.
func setAside(within, bin, dir string, names []string) (*npmAside, error) {
	parent, err := openWithin(within, filepath.Dir(dir))
	if err != nil || parent == nil {
		return nil, err
	}
	a := &npmAside{within: within, bin: bin, dir: dir, aside: fmt.Sprintf(".%s-tend-%08x", filepath.Base(dir), rand.Uint32())}
	err = parent.Rename(filepath.Base(dir), a.aside)
	parent.Close()
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b, err := openWithin(within, bin)
	if err == nil && b != nil {
		a.links, err = takeLinksInto(b, bin, dir)
		if err == nil {
			var more []npmLink
			more, err = takeCommands(b, names, a.links)
			a.links = append(a.links, more...)
		}
		b.Close()
	}
	if err != nil {
		return nil, errors.Join(err, a.putBack())
	}
	return a, nil
}

// path is where what was at dir is now.
func (a *npmAside) path() string { return filepath.Join(filepath.Dir(a.dir), a.aside) }

// putBack moves it back to dir, and puts its commands back where their
// names are still free.
func (a *npmAside) putBack() error {
	parent, err := openWithin(a.within, filepath.Dir(a.dir))
	if err == nil && parent == nil {
		err = fs.ErrNotExist
	}
	if err == nil {
		err = parent.Rename(a.aside, filepath.Base(a.dir))
		parent.Close()
	}
	if err != nil {
		return fmt.Errorf("putting back what was at %s: %w; it is at %s", a.dir, err, a.path())
	}
	b, err := openWithin(a.within, a.bin)
	if err != nil || b == nil {
		return err
	}
	defer b.Close()
	var errs []error
	for _, l := range a.links {
		if l.Hidden != "" {
			if _, err := b.Lstat(l.Name); !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, fmt.Errorf("putting back %s: the name is taken; it is at %s", filepath.Join(a.bin, l.Name), filepath.Join(a.bin, l.Hidden)))
			} else {
				errs = append(errs, b.Rename(l.Hidden, l.Name))
			}
			continue
		}
		err := b.Symlink(l.Target, l.Name)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err == nil {
			err = b.Lchown(l.Name, l.UID, l.GID)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// drop removes it, once the install has replaced it, with the files moved
// out of its commands' way, which npm would have replaced.
func (a *npmAside) drop() error {
	return errors.Join(removeWithin(a.within, a.path()), a.dropHidden())
}

// dropHidden removes the files moved out of its commands' way.
func (a *npmAside) dropHidden() error {
	var errs []error
	for _, l := range a.links {
		if l.Hidden != "" {
			errs = append(errs, removeWithin(a.within, filepath.Join(a.bin, l.Hidden)))
		}
	}
	return errors.Join(errs...)
}

// keep renames it to name, beside dir, to put back later, unless
// something is there already (kept false; the caller drops it then).
func (a *npmAside) keep(name string) (kept bool, err error) {
	parent, err := openWithin(a.within, filepath.Dir(a.dir))
	if err == nil && parent == nil {
		err = fs.ErrNotExist
	}
	if err != nil {
		return false, err
	}
	defer parent.Close()
	_, err = parent.Lstat(name)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err := parent.Rename(a.aside, name); err != nil {
		return false, err
	}
	a.aside = name
	return true, nil
}

// removeWithin removes path and what it holds, through within, which holds
// it: a link is removed, not followed. Nothing there is no error.
func removeWithin(within, path string) error {
	parent, err := openWithin(within, filepath.Dir(path))
	if err != nil || parent == nil {
		return err
	}
	defer parent.Close()
	return parent.RemoveAll(filepath.Base(path))
}
