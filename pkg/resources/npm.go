package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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
	Name        string          `json:"name"`
	Version     string          `json:"version"`
	Bin         json.RawMessage `json:"bin"`
	Directories json.RawMessage `json:"directories"`
	// BinFiles are the files in binDir and below, as paths inside the
	// package, but for hidden ones and links: whoever reads the package
	// lists them.
	BinFiles []string `json:"-"`
}

// binDir is the directory inside the package whose files are its commands,
// as directories.bin says; ok is false when it says none, or bin is set,
// which goes first. It cannot leave the package.
func (p pkgJSON) binDir() (dir string, ok bool) {
	switch string(p.Bin) {
	case "", "null", `""`:
	default:
		return "", false
	}
	var d struct {
		Bin string `json:"bin"`
	}
	if json.Unmarshal(p.Directories, &d) != nil || d.Bin == "" {
		return "", false
	}
	return path.Join(".", path.Join("/", d.Bin)[1:]), true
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
// inside the package, as npm and pnpm link them: those of bin, or else a
// command for each of BinFiles, named after it; of two files with one name,
// the later wins.
func packageBins(p pkgJSON) map[string]string {
	if len(p.BinFiles) == 0 {
		return fieldBins(p)
	}
	bins := map[string]string{}
	for _, f := range p.BinFiles {
		bins[path.Base(f)] = f
	}
	return bins
}

// fieldBins gives the commands of p's bin, as npm-normalize-package-bin
// derives them. A string bin is one command named after
// the package without its scope; an array names each command after its
// file; in an object, each key's "\" and ":" become "/" and the name is
// its last element, while "." and ".." and empty names are dropped. A
// target is made relative to the package and cannot leave it; empty and
// non-string targets are dropped; of two keys giving one name, the later
// in sorted order wins. No commands, or another bin: nil.
func fieldBins(p pkgJSON) map[string]string {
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

// removeDeadLinks removes the symlinks in bin whose target, read lexically
// from bin, lies under dir and is gone: commands npm linked for the package
// at dir, which a failed install script leaves behind and which block
// another package's command of that name. bin is opened through within,
// which holds it, and no link on the way may lead out of within: a user's
// ~/.local/bin is opened through their home, so a link they made there
// cannot send root to another directory. A missing within or bin has
// nothing to remove.
func removeDeadLinks(within, bin, dir string) error {
	b, err := openWithin(within, bin)
	if err != nil || b == nil {
		return err
	}
	defer b.Close()
	names, err := readNames(b)
	if err != nil {
		return err
	}
	for _, name := range names {
		target, ok := linkInto(b, bin, name, dir)
		if !ok {
			continue
		}
		if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err := b.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// keptPrefix starts the name under which a program that is not the
// package's waits in a directory of commands while a package manager
// deletes what is at the names of the package's.
const keptPrefix = ".tend-kept-"

// setAside gives the program name in b, whose path is bin, the name under
// which it waits (keptPrefix). One a killed run left there, which putBackKept
// could not put back, is never overwritten.
func setAside(b *os.Root, bin, name string) error {
	aside := keptPrefix + name
	if _, err := b.Lstat(aside); err == nil {
		return keptTwice(bin, name)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return b.Rename(name, aside)
}

// keptTwice is the error for a program name in bin that has to wait aside
// where one that a killed run left still waits.
func keptTwice(bin, name string) error {
	return fmt.Errorf("%s was at %s before an interrupted run, and another program is there now: move one of them elsewhere first", filepath.Join(bin, keptPrefix+name), filepath.Join(bin, name))
}

// putBackKept gives the programs that wait aside in b (keptPrefix) their
// names back, also those a killed run left there. One whose name something
// else has taken since stays aside, but an empty file, such as
// cargoPlaceholders makes, gives way.
func putBackKept(b *os.Root) error {
	names, err := readNames(b)
	if err != nil {
		return err
	}
	for _, aside := range names {
		name, ok := strings.CutPrefix(aside, keptPrefix)
		if !ok || name == "" {
			continue
		}
		switch fi, err := b.Lstat(name); {
		case err == nil && fi.Mode().IsRegular() && fi.Size() == 0:
			if err := b.Remove(name); err != nil {
				return err
			}
		case err == nil:
			continue
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
		if err := b.Rename(aside, name); err != nil {
			return err
		}
	}
	return nil
}

// readNames is the names in the opened directory b.
func readNames(b *os.Root) ([]string, error) {
	f, err := b.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}

// linkInto reads the symlink name in the opened directory b, whose path is
// bin. ok is false when it is not one, or when its target, read lexically
// from bin, does not lie under dir.
func linkInto(b *os.Root, bin, name, dir string) (target string, ok bool) {
	target, err := b.Readlink(name)
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(bin, target)
	}
	target = filepath.Clean(target)
	return target, strings.HasPrefix(target, dir+"/")
}

// openWithin opens the directory path through an os.Root at within, which
// holds it, so that no link on the way leads out of within. A missing
// within or path, or a path that is a file, gives nil, without error.
func openWithin(within, path string) (*os.Root, error) {
	rel, err := filepath.Rel(within, path)
	if err != nil || !filepath.IsLocal(rel) && rel != "." {
		return nil, fmt.Errorf("%s is not in %s", path, within)
	}
	r, err := openRoot(within)
	if err == nil {
		defer r.Close()
		// os.Root's error for a file is no ENOTDIR.
		if fi, serr := r.Stat(rel); serr == nil && !fi.IsDir() {
			return nil, nil
		}
		var p *os.Root
		if p, err = r.OpenRoot(rel); err == nil {
			return p, nil
		}
	}
	if isGone(err) {
		return nil, nil
	}
	return nil, err
}
