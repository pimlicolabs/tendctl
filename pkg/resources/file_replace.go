package resources

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// FileReplaceSpec is every match of a regular expression in a text file,
// replaced.
type FileReplaceSpec struct {
	Path        string `hcl:"path" json:"path" doc:"Absolute path of the file. A symlink is followed if only root can change it, and is an error otherwise. The file must exist when the replacement is applied: tend never creates it. tend writes a new file in place of the old one, so another hard link to it keeps the old content: use a symbolic link, or a bind mount of its directory, instead."`
	Regexp      string `hcl:"regexp" json:"regexp" doc:"Regular expression (Go RE2 syntax), matched against the whole file, not each line: ^ and $ match at the start and end of every line, and . does not match a line break unless (?s) is set. Every match is replaced. The replaced text must not change when replaced again, or the plan fails."`
	Replacement string `hcl:"replacement" json:"replacement" doc:"Text that replaces each match: $1 or ${1} is a group's text, ${name} a named group's, $0 the whole match, $$ a $. In HCL, write ${1} as $${1}. An empty string deletes the matches."`
	// Validate and sensitive are not observed: they guard and hide writes.
	Validate  string `hcl:"validate,optional" json:"validate,omitempty" doc:"Shell command that must accept the new content before it replaces the file; %s in it is the path of the new content, as in \"sshd -t -f %s\". Where not only root can write the directory, %s is a copy that has no files beside it: the guide on files, Files in users' homes, has the rules."`
	Sensitive bool   `hcl:"sensitive,optional" json:"sensitive,omitempty" doc:"Hide the change in plans: a change to the file, by this or another resource, shows as sensitive, without a diff, also in the plan that turns sensitive off, and the ID shows only the replacement's SHA-256. Set it for a secret, in the replacement or the lines around it, that has no mark. A value marked as sensitive, such as a variable with sensitive = true, hides the file by itself. Mark a weak secret: it can be guessed from its SHA-256, but not from the digest that a mark shows instead."`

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

// id shows the replacement as its digest when conceal is set.
func (s *FileReplaceSpec) id(conceal bool) string {
	repl := strconv.Quote(s.Replacement)
	if conceal {
		repl = textDigest(s.Replacement)
	}
	return s.Path + ": /" + s.Regexp + "/ -> " + repl
}

// replace is replaceAll on the spec, its error naming the file, and quoting
// none of its text when that is hidden.
func (s *FileReplaceSpec) replace(c *resource.Ctx, content []byte) ([]byte, int, error) {
	out, pending, err := replaceAll(s.re, s.Replacement, content, s.Sensitive || hidden(c, s.Path))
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

type fileReplaceObserved struct {
	// Pending is how many matches would change the file.
	Pending int `json:"pending"`
}

type fileReplaceImpl struct{}

// FileReplace replaces every match of a regular expression in a text file.
var FileReplace = resource.Define[FileReplaceSpec, fileReplaceObserved, struct{}]("file_replace",
	"Every match of a regular expression in a text file, replaced; the rest of the file is left alone, so packages and people can edit it too. A changed regexp or replacement works on the file as it is: text replaced before stays, unless the new regexp matches it. Removing it leaves the text as it is.",
	false, fileReplaceImpl{})

func (fileReplaceImpl) Systems() []string { return linuxAndMacOS }

func (fileReplaceImpl) ID(s *FileReplaceSpec) string { return s.id(s.Sensitive) }

// ConcealID: the replacement is in the ID.
func (fileReplaceImpl) ConcealID(c *resource.Ctx, s *FileReplaceSpec) string {
	return s.id(s.Sensitive || hidden(c, s.Path))
}

func (fileReplaceImpl) EditedFile(s *FileReplaceSpec) string { return s.Path }

func (fileReplaceImpl) Read(c *resource.Ctx, s *FileReplaceSpec) (fileReplaceObserved, bool, error) {
	content, exists, err := readText(s.Path)
	if err != nil || !exists {
		return fileReplaceObserved{}, false, err
	}
	_, pending, err := s.replace(c, content)
	if err != nil {
		return fileReplaceObserved{}, false, err
	}
	return fileReplaceObserved{Pending: pending}, true, nil
}

func (fileReplaceImpl) Desired(c *resource.Ctx, s *FileReplaceSpec) (fileReplaceObserved, error) {
	return fileReplaceObserved{}, nil
}

func (fileReplaceImpl) Preview(c *resource.Ctx, s *FileReplaceSpec) (resource.Preview, error) {
	current, exists, err := readText(s.Path)
	if err != nil {
		return resource.Preview{}, err
	}
	out, _, err := s.replace(c, current)
	if err != nil {
		return resource.Preview{}, err
	}
	return edits(textPreview(s.Path, current, out, hides(c, s.Sensitive, s.Path)), exists), nil
}

// SecretPaths: a sensitive replacement hides the file from every plan,
// since another resource's diff of the file would show it as context.
func (fileReplaceImpl) SecretPaths(c *resource.Ctx, s *FileReplaceSpec) []string {
	if !s.Sensitive {
		return nil
	}
	return followLinks(s.Path)
}

// Setting: a regexp finds text by a pattern, and what it replaced is not
// kept, so there is nothing to adopt or to delete.
func (fileReplaceImpl) Setting(c *resource.Ctx, s *FileReplaceSpec) bool { return true }

func (fileReplaceImpl) Create(c *resource.Ctx, s *FileReplaceSpec, existing *fileReplaceObserved) (struct{}, error) {
	var none struct{}
	if existing == nil {
		return none, fmt.Errorf("%s does not exist: make the resource that provides it run first (depends_on)", s.Path)
	}
	return none, s.apply(c)
}

func (fileReplaceImpl) Update(c *resource.Ctx, s *FileReplaceSpec, _ fileReplaceObserved, _ struct{}) error {
	return s.apply(c)
}

// apply replaces the matches in the file as it is.
func (s *FileReplaceSpec) apply(c *resource.Ctx) error {
	_, err := editFile(s.Path, nil, s.Validate, func(old []byte) ([]byte, error) {
		out, _, err := s.replace(c, old)
		return out, err
	})
	return concealOutput(c, s.Path, err)
}

// Delete leaves the replaced text.
func (fileReplaceImpl) Delete(c *resource.Ctx, s *FileReplaceSpec, _ struct{}) error { return nil }

// ManagedPaths keeps the file from a directory that purges: the path, and
// when it is a symlink or passes through one, the links on the way and the
// file they lead to, which is the file it edits.
func (fileReplaceImpl) ManagedPaths(c *resource.Ctx, s *FileReplaceSpec) ([]string, error) {
	return followLinks(s.Path), nil
}
