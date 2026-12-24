package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"golang.org/x/text/unicode/norm"
)

// fileset, dirset and symlinkset list a directory of the config, so a tree
// can be mirrored onto file, directory and symlink resources, one per path.
// They share one walk, which follows no symbolic link.

const (
	filesetDoc    = "Returns the set of regular files under a directory, relative to the config file's directory, whose paths relative to it match pattern: * and ? within a name, ** across directories, [abc], {a,b}; hidden files match. Paths use /. Symbolic links are neither followed nor returned: symlinkset lists them. Fails if the directory does not exist or cannot be read."
	dirsetDoc     = "Returns the set of directories under a directory, relative to the config file's directory, whose paths relative to it match pattern, as fileset does; never the directory itself. With fileset and symlinkset, it mirrors a tree onto directory, file and symlink resources."
	symlinksetDoc = "Returns the symbolic links under a directory, relative to the config file's directory, whose paths relative to it match pattern, as fileset does: a map from each link's relative path to its target, as written in the link."
)

// entry is one path a walk matched.
type entry struct {
	rel    string      // relative to the walked directory, with /
	full   string      // the path on this machine
	kind   fs.FileMode // 0 (a regular file), fs.ModeDir or fs.ModeSymlink
	target string      // a link's target
}

// lister builds a listing function's result from a walk's entries.
type lister struct {
	typ  cty.Type
	list func(entries []entry) (cty.Value, error)
}

var (
	listFiles = lister{cty.Set(cty.String), func(es []entry) (cty.Value, error) { return pathSet(es, 0), nil }}
	listDirs  = lister{cty.Set(cty.String), func(es []entry) (cty.Value, error) { return pathSet(es, fs.ModeDir), nil }}
	listLinks = lister{cty.Map(cty.String), linkMap}
)

func listFunc(dir files, doc string, l lister) function.Function {
	return function.New(&function.Spec{
		Description: doc,
		Params: []function.Parameter{
			{Name: "path", Type: cty.String},
			{Name: "pattern", Type: cty.String},
		},
		Type: function.StaticReturnType(l.typ),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			root, err := dir.resolve(args[0].AsString())
			if err != nil {
				return cty.NilVal, err
			}
			entries, err := walk(dir, root, args[1].AsString())
			if err != nil {
				return cty.NilVal, err
			}
			return l.list(entries)
		},
	})
}

func pathSet(entries []entry, kind fs.FileMode) cty.Value {
	var vals []cty.Value
	for _, e := range entries {
		if e.kind == kind {
			vals = append(vals, cty.StringVal(e.rel))
		}
	}
	if len(vals) == 0 {
		return cty.SetValEmpty(cty.String)
	}
	return cty.SetVal(vals)
}

func linkMap(entries []entry) (cty.Value, error) {
	m := map[string]cty.Value{}
	for _, e := range entries {
		if e.kind != fs.ModeSymlink {
			continue
		}
		// A string holds NFC: another target would reach the host changed.
		if !nfc(e.target) {
			return cty.NilVal, fmt.Errorf("%s: change its target %q: link targets must be UTF-8 in NFC", e.full, e.target)
		}
		m[e.rel] = cty.StringVal(e.target)
	}
	if len(m) == 0 {
		return cty.MapValEmpty(cty.String), nil
	}
	return cty.MapVal(m), nil
}

func nfc(s string) bool { return utf8.ValidString(s) && norm.NFC.IsNormalString(s) }

// checkPattern rejects patterns that could reach outside the directory or
// that match nothing by construction. doublestar globs each {a,b}
// alternative as a pattern of its own, so each is checked.
func checkPattern(pattern string) error {
	switch {
	case pattern == "":
		return errors.New("pattern must not be empty: use \"**\" for everything")
	case !doublestar.ValidatePattern(pattern):
		return fmt.Errorf("pattern %q is not valid", pattern)
	}
	for _, p := range alternatives(pattern) {
		switch {
		case p == "":
			return fmt.Errorf("pattern %q can match the directory itself: remove the empty alternative", pattern)
		case strings.HasPrefix(p, "/"):
			return fmt.Errorf("pattern %q must be relative to the directory", pattern)
		}
		for _, seg := range strings.Split(p, "/") {
			switch seg {
			case ".", "..":
				return fmt.Errorf("pattern %q must not have . or .. segments", pattern)
			case "":
				return fmt.Errorf("pattern %q has an empty segment: remove the extra /", pattern)
			}
		}
	}
	return nil
}

// alternatives writes out the {a,b} alternatives of a valid pattern, nested
// ones included: a{b,c{d,e}} gives ab, acd and ace. Escaped characters and
// character classes are skipped, as doublestar skips them.
func alternatives(pattern string) []string {
	depth, open := 0, 0
	var commas []int
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case '[':
			i = classEnd(pattern, i)
		case '{':
			if depth == 0 {
				open = i
			}
			depth++
		case ',':
			if depth == 1 {
				commas = append(commas, i)
			}
		case '}':
			if depth--; depth == 0 {
				var out []string
				start := open + 1
				for _, end := range append(commas, i) {
					out = append(out, alternatives(pattern[:open]+pattern[start:end]+pattern[i+1:])...)
					start = end + 1
				}
				return out
			}
		}
	}
	return []string{pattern}
}

// classEnd returns the index of the ] that closes the character class
// opening at i: a ] first in the class, or escaped, is part of it.
func classEnd(pattern string, i int) int {
	i++
	if i < len(pattern) && (pattern[i] == '^' || pattern[i] == '!') {
		i++
	}
	if i < len(pattern) && pattern[i] == ']' {
		i++
	}
	for ; i < len(pattern) && pattern[i] != ']'; i++ {
		if pattern[i] == '\\' {
			i++
		}
	}
	return i
}

// walk lists the regular files, directories and symbolic links under root
// whose paths relative to it match pattern. It follows no link but root
// itself, and skips root, FIFOs, sockets and devices. It reads no directory that
// dir refuses.
func walk(dir files, root, pattern string) ([]entry, error) {
	if err := checkPattern(pattern); err != nil {
		return nil, err
	}
	fi, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", root)
	}
	var out []entry
	real := map[string]bool{".": true} // directories known not to be links
	err = doublestar.GlobWalk(linkFS{os.DirFS(root), dir, root}, pattern, func(rel string, _ fs.DirEntry) error {
		if rel == "." {
			return nil
		}
		full := filepath.Join(root, filepath.FromSlash(rel))
		// A string holds NFC: another name would reach the host changed.
		if !nfc(rel) {
			return fmt.Errorf("%q: rename it: tend paths must be UTF-8 in NFC", full)
		}
		// doublestar follows a link the pattern names literally (link/*).
		if err := checkReal(root, path.Dir(rel), real); err != nil {
			return err
		}
		fi, err := os.Lstat(full)
		if err != nil {
			return err
		}
		e := entry{rel: rel, full: full, kind: fi.Mode().Type()}
		switch e.kind {
		case 0, fs.ModeDir:
		case fs.ModeSymlink:
			if e.target, err = os.Readlink(full); err != nil {
				return err
			}
		default:
			return nil
		}
		out = append(out, e)
		return nil
	}, doublestar.WithNoFollow(), doublestar.WithFailOnIOErrors())
	return out, err
}

// checkReal requires dir, relative to root, and its parents to be
// directories, not links to them.
func checkReal(root, dir string, real map[string]bool) error {
	if real[dir] {
		return nil
	}
	if err := checkReal(root, path.Dir(dir), real); err != nil {
		return err
	}
	full := filepath.Join(root, filepath.FromSlash(dir))
	fi, err := os.Lstat(full)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symbolic link: point path at its target instead", full)
	}
	real[dir] = true
	return nil
}

// linkFS is os.DirFS(root) whose Stat reports a link it cannot follow
// (dangling, or a loop) as the link itself, so a pattern naming the link
// finds it, as a wildcard does. It fails for what is in a directory that files
// refuses: a pattern can name a link that leads out of a module.
type linkFS struct {
	fs.FS
	files files
	root  string
}

func (f linkFS) Open(name string) (fs.File, error) {
	if _, err := f.files.resolve(f.path(name)); err != nil {
		return nil, err
	}
	return f.FS.Open(name)
}

func (f linkFS) path(name string) string { return filepath.Join(f.root, filepath.FromSlash(name)) }

func (f linkFS) Stat(name string) (fs.FileInfo, error) {
	if name != "." {
		// A link itself can be listed wherever it leads.
		if _, err := f.files.resolve(filepath.Dir(f.path(name))); err != nil {
			return nil, err
		}
	}
	fi, err := fs.Stat(f.FS, name)
	if err != nil && fs.ValidPath(name) {
		if li, lerr := os.Lstat(f.path(name)); lerr == nil && li.Mode()&fs.ModeSymlink != 0 {
			return li, nil
		}
	}
	return fi, err
}
