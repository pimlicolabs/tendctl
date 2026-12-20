package resources

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	udiff "github.com/aymanbagabas/go-udiff"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// FileReplaceSpec is every match of a regular expression in a text file,
// replaced.
type FileReplaceSpec struct {
	Path        string `hcl:"path" json:"path" doc:"Absolute path of the file. A symlink is followed, and removal puts the text back in the file it led to when the replacement was first applied. The file must exist then: tend never creates it."`
	Regexp      string `hcl:"regexp" json:"regexp" doc:"Regular expression (Go RE2 syntax), matched against the whole file, not each line: ^ and $ match at the start and end of every line, and . does not match a line break unless (?s) is set. Every match is replaced. The replaced text must not change when replaced again, or the plan fails."`
	Replacement string `hcl:"replacement" json:"replacement" doc:"Text that replaces each match: $1 or ${1} is a group's text, ${name} a named group's, $0 the whole match, $$ a $. In HCL, write ${1} as $${1}. An empty string deletes the matches."`
	// Validate and sensitive are not observed: they guard and hide writes.
	Validate  string `hcl:"validate,optional" json:"validate,omitempty" doc:"Shell command that must accept the new content before it replaces the file; %s in it is the path of the new content, as in \"sshd -t -f %s\"."`
	Sensitive bool   `hcl:"sensitive,optional" json:"sensitive,omitempty" doc:"Hide the change in plans: a change to the file, by this or another resource, shows as sensitive, without a diff, also in the plan that turns sensitive off, and the ID shows only the replacement's SHA-256. Set it when the replacement or the lines around it hold secrets, and pass strong secrets through a variable or env(): a weak one can be guessed from its SHA-256."`

	// re is Regexp compiled by Normalize, multi-line.
	re *regexp.Regexp
}

func (s *FileReplaceSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.Regexp == "" {
		return errors.New("regexp must not be empty")
	}
	// Compiled alone first, so an error shows the regexp as written.
	if _, err := regexp.Compile(s.Regexp); err != nil {
		return fmt.Errorf("regexp: %w", err)
	}
	re := regexp.MustCompile("(?m)" + s.Regexp)
	if err := checkReplacement(re, s.Replacement); err != nil {
		if s.Sensitive {
			// The reference's text is part of the secret, often from env().
			return errors.New(`replacement: a $ in it is not $$ or a reference to a group regexp has (not shown: it is sensitive); write $$ for a literal $, as replace(value, "$", "$$") does for a variable or env()`)
		}
		return fmt.Errorf("replacement: %w", err)
	}
	if s.Validate != "" && !strings.Contains(s.Validate, "%s") {
		return errors.New("validate must contain %s, the path of the content to check")
	}
	s.re = re
	return nil
}

// checkReplacement requires every $ in repl to start $$, or a reference
// $name or ${name} to a group re has. regexp.Expand turns a reference to a
// missing group into nothing, and a malformed one into a literal $, without
// a word.
func checkReplacement(re *regexp.Regexp, repl string) error {
	for i := 0; ; {
		j := strings.IndexByte(repl[i:], '$')
		if j < 0 {
			return nil
		}
		at := i + j
		i = at + 1
		if strings.HasPrefix(repl[i:], "$") {
			i++
			continue
		}
		name, n, ok := groupRef(repl[i:])
		if !ok {
			return fmt.Errorf("%q is not a group reference: write $1, ${1} or ${name} for a group, or $$ for a literal $", malformedRef(repl[at:]))
		}
		i += n
		if hasGroup(re, name) {
			continue
		}
		ref := repl[at:i]
		// $1_old: Go reads the longest name, so a number followed by word
		// characters is a name, not a group number and text.
		if d := leadingGroup(re, name); d != "" {
			fix := "${" + d + "}" + name[len(d):]
			return fmt.Errorf("%s refers to group %q, which regexp does not have; write %s (in HCL $%s), or $$ for a literal $", ref, name, fix, fix)
		}
		return fmt.Errorf("%s refers to group %q, which regexp does not have; write $$ for a literal $", ref, name)
	}
}

// groupRef reads the reference after a $ in a replacement, as
// regexp.Expand does: a name of letters, digits and _, in braces or as long
// as possible. n is the length read; ok is false for anything else.
func groupRef(s string) (name string, n int, ok bool) {
	brace := strings.HasPrefix(s, "{")
	start := 0
	if brace {
		start = 1
	}
	end := start
	for end < len(s) {
		r, size := utf8.DecodeRuneInString(s[end:])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			break
		}
		end += size
	}
	if end == start {
		return "", 0, false
	}
	name = s[start:end]
	if brace {
		if end >= len(s) || s[end] != '}' {
			return "", 0, false
		}
		end++
	}
	return name, end, true
}

// malformedRef is the text of a malformed reference starting at s[0], a $:
// up to a closing brace, or the $ and the character after it.
func malformedRef(s string) string {
	if strings.HasPrefix(s, "${") {
		if i := strings.IndexByte(s, '}'); i >= 0 {
			return s[:i+1]
		}
		return s
	}
	_, size := utf8.DecodeRuneInString(s[1:])
	return s[:1+size]
}

// groupNumber is name as regexp.Expand reads a group number: decimal
// digits without a leading zero, below 1e8; -1 when it is a name.
func groupNumber(name string) int {
	if len(name) > 1 && name[0] == '0' {
		return -1
	}
	n := 0
	for i := 0; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' || n >= 1e8 {
			return -1
		}
		n = n*10 + int(name[i]-'0')
	}
	return n
}

// hasGroup reports whether regexp.Expand finds the group name refers to.
func hasGroup(re *regexp.Regexp, name string) bool {
	if n := groupNumber(name); n >= 0 {
		return n <= re.NumSubexp()
	}
	return slices.Contains(re.SubexpNames()[1:], name)
}

// leadingGroup is the longest run of digits that starts name and is a
// group re has, when name has more after it; "" otherwise.
func leadingGroup(re *regexp.Regexp, name string) string {
	d := 0
	for d < len(name) && name[d] >= '0' && name[d] <= '9' {
		d++
	}
	for ; d > 0; d-- {
		if d < len(name) && hasGroup(re, name[:d]) {
			return name[:d]
		}
	}
	return ""
}

func (s *FileReplaceSpec) id() string {
	repl := strconv.Quote(s.Replacement)
	if s.Sensitive {
		repl = "sha256:" + sha256Hex([]byte(s.Replacement))
	}
	return s.Path + ": /" + s.Regexp + "/ -> " + repl
}

// replace is replaceAll on the spec, its error naming the file.
func (s *FileReplaceSpec) replace(content []byte) ([]byte, int, error) {
	out, pending, err := replaceAll(s.re, s.Replacement, content, s.Sensitive)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %w", s.Path, err)
	}
	return out, pending, nil
}

// replaceAll replaces every match of re in content with repl expanded.
// pending counts the matches whose expansion differs from the text they
// match. A result that would change when replaced again is an error: a
// regexp that matches what it writes never converges. sensitive keeps the
// text out of that error.
func replaceAll(re *regexp.Regexp, repl string, content []byte, sensitive bool) (out []byte, pending int, err error) {
	out, pending, _, _ = expandMatches(re, repl, content)
	if pending == 0 {
		return out, 0, nil
	}
	if _, again, from, to := expandMatches(re, repl, out); again > 0 {
		if sensitive {
			return nil, 0, errors.New("replacing again would change the text it writes: make regexp stop matching the text it writes")
		}
		return nil, 0, fmt.Errorf("replacing again would turn %q into %q: make regexp stop matching the text it writes", from, to)
	}
	return out, pending, nil
}

// expandMatches replaces every match of re in content with repl expanded, as
// re.ReplaceAll does. changed counts the matches whose expansion differs
// from the text they match; from and to are the first of them.
func expandMatches(re *regexp.Regexp, repl string, content []byte) (out []byte, changed int, from, to []byte) {
	out = make([]byte, 0, len(content))
	last := 0
	for _, m := range re.FindAllSubmatchIndex(content, -1) {
		out = append(out, content[last:m[0]]...)
		start := len(out)
		out = re.Expand(out, []byte(repl), content, m)
		if got := out[start:]; !bytes.Equal(got, content[m[0]:m[1]]) {
			if changed == 0 {
				from, to = content[m[0]:m[1]], slices.Clone(got)
			}
			changed++
		}
		last = m[1]
	}
	return append(out, content[last:]...), changed, from, to
}

// undoLeft is text revert did not put back: tend wrote Mine where Orig was,
// and Mine was changed since. Both are whole lines, each ending in a line
// break, also the file's last line when it has none.
type undoLeft struct{ Orig, Mine string }

// revert puts back in cur what tend changed when it turned orig into mine,
// and keeps every change made to the file since: a three-way merge, with
// mine as the base, of others' edits (mine to cur) and tend's undo (mine to
// orig), line by line. An undo edit whose lines were changed since is left
// out and returned; one whose lines are back already is dropped, so
// reverting twice equals reverting once. It takes time about linear in the
// file's size.
//
// The lines are merged with a line break added to a last line that lacks
// one, so an editor adding the final line break changes no line. Whether
// the result ends in a line break is merged apart: as cur has it when
// others changed it, else as orig has it.
func revert(orig, mine, cur []byte) (out []byte, left []undoLeft, err error) {
	o, m, c := terminated(orig), terminated(mine), terminated(cur)
	others := diffLines(m, c)
	written := make([]*lineIndex, len(others)) // built when first needed
	var kept []udiff.Edit
	// Both lists are sorted and do not overlap, so the edits of others that
	// overlap or touch an undo edit, others[lo:hi], move forward with it.
	lo := 0
	for _, e := range lineEdits(m, diffLines(m, o)) {
		for lo < len(others) && others[lo].End < e.Start {
			lo++
		}
		hi := lo
		for hi < len(others) && others[hi].Start <= e.End {
			hi++
		}
		if alreadyBack(others[lo:hi], written[lo:hi], e) {
			continue
		}
		// A conflict comes from the edits that overlap or touch: merged
		// with those alone, e merges with all others as it does here.
		if mergesWith(others[lo:hi], e) {
			kept = append(kept, e)
		} else {
			left = append(left, undoLeft{Orig: e.New, Mine: m[e.Start:e.End]})
		}
	}
	merged, ok := udiff.Merge(others, kept)
	if !ok {
		return nil, nil, errors.New("merge the removal with the file's other changes: the edits conflict")
	}
	res, err := udiff.Apply(m, merged)
	if err != nil {
		return nil, nil, fmt.Errorf("merge the removal with the file's other changes: %w", err)
	}
	open := unterminated(orig)
	if unterminated(cur) != unterminated(mine) {
		open = unterminated(cur)
	}
	if open {
		res = strings.TrimSuffix(res, "\n")
	}
	return []byte(res), left, nil
}

// mergesWith reports whether the undo edit e merges with the edits of
// others that overlap or touch it. Besides udiff.Merge's conflicts, an
// insertion strictly inside the lines the other side changed is one: Merge
// splits the change around it without a word, which would put a line tend
// deleted back where neither of its neighbours is any more (into the
// section before a section deleted since), or move a line someone inserted
// among tend's lines out of them. An insertion next to a changed line, with
// a neighbour on its other side, still merges.
func mergesWith(others []udiff.Edit, e udiff.Edit) bool {
	for _, x := range others {
		if insertsInside(x, e) || insertsInside(e, x) {
			return false
		}
	}
	_, ok := udiff.Merge(others, []udiff.Edit{e})
	return ok
}

// insertsInside reports whether ins only inserts, at a point strictly
// inside the text e replaces.
func insertsInside(ins, e udiff.Edit) bool {
	return ins.Start == ins.End && e.Start < ins.Start && ins.Start < e.End
}

// unterminated reports whether content's last line lacks a line break.
func unterminated(content []byte) bool {
	return len(content) > 0 && content[len(content)-1] != '\n'
}

// terminated is content with a line break added to a last line that lacks
// one.
func terminated(content []byte) string {
	if unterminated(content) {
		return string(content) + "\n"
	}
	return string(content)
}

// alreadyBack reports whether others already write e's lines where e would:
// an edit of others that overlaps e, or that touches the point where e only
// inserts, writes them, one after another, among its own. Lines put back
// by hand, or by an earlier revert, are not put back twice. written holds
// the index of each edit's lines, built here when first needed, so an edit
// that rewrote a large region is read once, not once per undo edit.
func alreadyBack(others []udiff.Edit, written []*lineIndex, e udiff.Edit) bool {
	if e.New == "" {
		return false
	}
	want := splitLines([]byte(e.New))
	for k, x := range others {
		overlaps := x.Start < e.End && e.Start < x.End
		touches := e.Start == e.End && x.Start <= e.Start && e.Start <= x.End
		if !overlaps && !touches {
			continue
		}
		if written[k] == nil {
			written[k] = newLineIndex(x.New)
		}
		if written[k].has(want) {
			return true
		}
	}
	return false
}

// lineIndex finds runs of whole lines in a text.
type lineIndex struct {
	lines []string
	at    map[string][]int // every line number of each line
}

func newLineIndex(text string) *lineIndex {
	x := &lineIndex{lines: splitLines([]byte(text)), at: map[string][]int{}}
	for i, l := range x.lines {
		x.at[l] = append(x.at[l], i)
	}
	return x
}

// has reports whether the text holds lines, one after another.
func (x *lineIndex) has(lines []string) bool {
	for _, i := range x.at[lines[0]] {
		if i+len(lines) <= len(x.lines) && slices.Equal(x.lines[i:i+len(lines)], lines) {
			return true
		}
	}
	return false
}

// lineEdits splits each edit of src that replaces as many lines as it
// writes into one edit per line that differs, so that a line changed by
// someone else keeps only itself from being put back.
func lineEdits(src string, edits []udiff.Edit) []udiff.Edit {
	var out []udiff.Edit
	for _, e := range edits {
		olds, news := splitLines([]byte(src[e.Start:e.End])), splitLines([]byte(e.New))
		if len(olds) != len(news) {
			out = append(out, e)
			continue
		}
		at := e.Start
		for i, l := range olds {
			if l != news[i] {
				out = append(out, udiff.Edit{Start: at, End: at + len(l), New: news[i]})
			}
			at += len(l)
		}
	}
	return out
}

type fileReplaceObserved struct {
	// Pending is how many matches would change the file.
	Pending int `json:"pending"`
}

type fileReplaceData struct {
	// Backup is the file's content just before Create first changed it, at
	// backupPath(c, "file_replace "+ID, path); empty when Create changed
	// nothing.
	Backup string `json:"backup,omitempty"`
	// File is the file Create changed: path with its symlinks resolved.
	// Removal puts the text back there, wherever path leads by then: a link
	// pointed at another file since must not get this file's original.
	File string `json:"file,omitempty"`
}

type fileReplaceImpl struct{}

// FileReplace replaces every match of a regular expression in a text file.
var FileReplace = resource.Define[FileReplaceSpec, fileReplaceObserved, fileReplaceData]("file_replace",
	"Every match of a regular expression in a text file, replaced; the rest of the file is left alone, so packages and people can edit it too. Changing path, regexp or replacement puts the old text back first. Removing it puts back the text it replaced when first applied, except text changed since, and keeps every other change to the file. One that rewrites text another file_replace wrote lists that one in depends_on, so removing both undoes the later edit first and puts the original back.",
	false, fileReplaceImpl{})

func (fileReplaceImpl) ID(s *FileReplaceSpec) string { return s.id() }

func (fileReplaceImpl) Read(c *resource.Ctx, s *FileReplaceSpec) (fileReplaceObserved, bool, error) {
	content, exists, err := readText(s.Path)
	if err != nil || !exists {
		return fileReplaceObserved{}, false, err
	}
	_, pending, err := s.replace(content)
	if err != nil {
		return fileReplaceObserved{}, false, err
	}
	return fileReplaceObserved{Pending: pending}, true, nil
}

func (fileReplaceImpl) Desired(c *resource.Ctx, s *FileReplaceSpec) (fileReplaceObserved, error) {
	return fileReplaceObserved{}, nil
}

// Preview diffs the file as it is now; a replace first puts the old
// resource's text back.
func (fileReplaceImpl) Preview(c *resource.Ctx, s *FileReplaceSpec) (resource.Preview, error) {
	current, _, err := readText(s.Path)
	if err != nil {
		return resource.Preview{}, err
	}
	out, _, err := s.replace(current)
	if err != nil {
		return resource.Preview{}, err
	}
	return textPreview(s.Path, current, out, s.Sensitive || hidden(c, s.Path)), nil
}

// SecretPaths: a sensitive replacement hides the file from every plan,
// since another resource's diff of the file would show it as context.
func (fileReplaceImpl) SecretPaths(c *resource.Ctx, s *FileReplaceSpec) []string {
	if !s.Sensitive {
		return nil
	}
	return followLinks(s.Path)
}

// Create replaces the matches in the file as it is, keeping what it found
// as the backup Delete merges from. A failed write removes the backup.
func (fileReplaceImpl) Create(c *resource.Ctx, s *FileReplaceSpec, _ *fileReplaceObserved) (fileReplaceData, error) {
	var d fileReplaceData
	if _, exists, err := readText(s.Path); err != nil {
		return d, err
	} else if !exists {
		return d, fmt.Errorf("%s does not exist: make the resource that provides it run first (depends_on)", s.Path)
	}
	file, err := filepath.EvalSymlinks(s.Path)
	if err != nil {
		return d, err
	}
	_, err = editFile(file, nil, s.Validate, func(old []byte) ([]byte, error) {
		out, pending, err := s.replace(old)
		if err != nil || pending == 0 {
			return old, err
		}
		if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
			return nil, err
		}
		backup := backupPath(c, "file_replace "+s.id(), s.Path)
		if err := os.WriteFile(backup, old, 0o600); err != nil {
			return nil, fmt.Errorf("back up %s: %w", s.Path, err)
		}
		d.Backup, d.File = backup, file
		return out, nil
	})
	if err != nil {
		if d.Backup != "" {
			os.Remove(d.Backup)
		}
		return fileReplaceData{}, err
	}
	return d, nil
}

// Update replaces matching text that came back. The undo data stays as
// Create recorded it, so these replacements stay when the resource is
// removed.
func (fileReplaceImpl) Update(c *resource.Ctx, s *FileReplaceSpec, _ fileReplaceObserved, _ fileReplaceData) error {
	_, err := editFile(s.Path, nil, s.Validate, func(old []byte) ([]byte, error) {
		out, _, err := s.replace(old)
		return out, err
	})
	return err
}

// Delete puts back the text Create replaced in the file it changed, from
// the undo data alone, keeping every other change made to the file since.
// s is the spec that wrote the file: a change of path, regexp or
// replacement replaces the resource.
func (fileReplaceImpl) Delete(c *resource.Ctx, s *FileReplaceSpec, _ state.Ownership, d fileReplaceData) error {
	if d.Backup == "" {
		return nil
	}
	orig, err := os.ReadFile(d.Backup)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // put back by an earlier run
	}
	if err != nil {
		return fmt.Errorf("read backup: %w", err)
	}
	if _, err := os.Stat(d.File); errors.Is(err, fs.ErrNotExist) {
		c.Logf("%s is gone: nothing to put back", d.File)
		return removeFile(d.Backup)
	}
	mine, _, err := s.replace(orig)
	if err != nil {
		return err
	}
	var left []undoLeft
	_, err = editFile(d.File, nil, s.Validate, func(cur []byte) (out []byte, err error) {
		out, left, err = revert(orig, mine, cur)
		return out, err
	})
	if err != nil {
		return removalRejected(d.File, err)
	}
	// The lines are quoted without their last line break, which the file's
	// last line may not have.
	for _, l := range left {
		was, wrote := strings.TrimSuffix(l.Orig, "\n"), strings.TrimSuffix(l.Mine, "\n")
		switch {
		case s.Sensitive && l.Mine == "":
			c.Logf("%s: did not put back text tend deleted: the lines around it were changed since", d.File)
		case s.Sensitive:
			c.Logf("%s: did not put back text tend replaced: what tend wrote there was changed since", d.File)
		case l.Orig == "":
			c.Logf("%s: left %q as it is: changed since tend wrote it", d.File, wrote)
		case l.Mine == "":
			c.Logf("%s: did not put back %q, which tend deleted: the lines around it were changed since", d.File, was)
		default:
			c.Logf("%s: did not put back %q: %q, which tend wrote there, was changed since", d.File, was, wrote)
		}
	}
	return removeFile(d.Backup)
}

// ManagedPaths keeps the file from a directory that purges: the path, and
// when it is a symlink or passes through one, the links on the way and the
// file they lead to, which is the file it edits.
func (fileReplaceImpl) ManagedPaths(c *resource.Ctx, s *FileReplaceSpec) ([]string, error) {
	return followLinks(s.Path), nil
}

// DeleteBeforeReplace: the new resource must not back up the old one's
// replacements as the original, or the old one's removal would revert text
// the new one keeps.
func (fileReplaceImpl) DeleteBeforeReplace() {}
