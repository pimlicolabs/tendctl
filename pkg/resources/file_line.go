package resources

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// FileLineSpec is one line in a text file.
type FileLineSpec struct {
	Path         string `hcl:"path" json:"path" doc:"Absolute path of the file. A symlink is followed if only root can change it, and is an error otherwise. The file must exist when the line is applied, unless create is set. tend writes a new file in place of the old one, so another hard link to it keeps the old content: use a symbolic link, or a bind mount of its directory, instead."`
	Line         string `hcl:"line,optional" json:"line,omitempty" doc:"The whole line, without a line break. Required unless absent is set."`
	Regexp       string `hcl:"regexp,optional" json:"regexp,omitempty" doc:"Regular expression (Go RE2 syntax) that finds the line, matched against each line without its line break; it must match line. Omit it to find the line by exact match."`
	InsertAfter  string `hcl:"insert_after,optional" json:"insert_after,omitempty" doc:"Where an added line goes: after the last line that matches this regular expression, or at the end of the file if none does. Not used once the line exists."`
	InsertBefore string `hcl:"insert_before,optional" json:"insert_before,omitempty" doc:"Where an added line goes: before the first line that matches this regular expression (\"^\" is the beginning of the file), or at the end if none does. Not used once the line exists."`
	// Only the matching lines are observed: insert_after, insert_before,
	// create, sensitive and validate say how to place, make, show and check
	// them.
	Absent    bool   `hcl:"absent,optional" json:"absent,omitempty" doc:"Delete every line that matches regexp, instead of keeping line. Removing the resource leaves the file as it is."`
	Create    bool   `hcl:"create,optional" json:"create,omitempty" doc:"Create the file when it is missing, with mode 0644 and its directory's owner and group; the directory must exist. Removing the resource deletes a file tend created, by this or another resource, when nothing is left in it and no other resource in the config manages it."`
	Sensitive bool   `hcl:"sensitive,optional" json:"sensitive,omitempty" doc:"Hide the lines in plans: plans show only each line's SHA-256, and a change to the file, by this or another resource, shows as sensitive, without a diff; other lines that another file_line finds in the file show as their SHA-256 too. Set it for a secret, in the line or elsewhere in the file, that has no mark. A value marked as sensitive, such as a variable with sensitive = true, hides the file by itself. Mark a weak secret: it can be guessed from its SHA-256, but not from the digest that a mark shows instead."`
	Validate  string `hcl:"validate,optional" json:"validate,omitempty" doc:"Shell command that must accept the new content before it replaces the file; %s in it is the path of the new content, as in \"visudo -cf %s\". Where not only root can write the directory, %s is a copy that has no files beside it: the guide on files, Files in users' homes, has the rules."`

	// re, after and before are Regexp, InsertAfter and InsertBefore,
	// compiled by Normalize.
	re, after, before *regexp.Regexp
}

func (s *FileLineSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.Absent {
		if s.Regexp == "" {
			return errors.New("absent needs regexp, which finds the lines to delete")
		}
		var set []string
		for _, a := range []struct {
			name string
			set  bool
		}{{"line", s.Line != ""}, {"insert_after", s.InsertAfter != ""}, {"insert_before", s.InsertBefore != ""}, {"create", s.Create}} {
			if a.set {
				set = append(set, a.name)
			}
		}
		if len(set) > 0 {
			return fmt.Errorf("absent excludes %s", strings.Join(set, ", "))
		}
	} else {
		if s.Line == "" {
			return errors.New("line is required unless absent is set")
		}
		if strings.ContainsAny(s.Line, "\n\r") {
			return errors.New("line must be one line: use file_block for several lines")
		}
	}
	var err error
	if s.Regexp != "" {
		if s.re, err = regexp.Compile(s.Regexp); err != nil {
			return fmt.Errorf("regexp: %w", err)
		}
		if !s.Absent && !s.re.MatchString(s.Line) {
			return errors.New("regexp must match line, or tend would not find the line it wrote")
		}
	}
	if s.InsertAfter != "" && s.InsertBefore != "" {
		return errors.New("set insert_after or insert_before, not both")
	}
	if s.InsertAfter != "" {
		if s.after, err = regexp.Compile(s.InsertAfter); err != nil {
			return fmt.Errorf("insert_after: %w", err)
		}
	}
	if s.InsertBefore != "" {
		if s.before, err = regexp.Compile(s.InsertBefore); err != nil {
			return fmt.Errorf("insert_before: %w", err)
		}
	}
	if s.Sensitive && s.Regexp == "" {
		return errors.New("sensitive needs regexp: without it, the line is the ID, which plans show")
	}
	if s.Validate != "" && !strings.Contains(s.Validate, "%s") {
		return errors.New("validate must contain %s, the path of the content to check")
	}
	return nil
}

// rule is the lineRule of the spec: the lines regexp matches, or that
// equal line, and line to keep unless absent.
func (s *FileLineSpec) rule() lineRule {
	line := s.Line
	r := lineRule{Match: func(text string) bool { return text == line }, After: s.after, Before: s.before}
	if s.re != nil {
		r.Match = s.re.MatchString
	}
	if !s.Absent {
		r.Want = &line
	}
	return r
}

// shown is a line as plans show it: its SHA-256 when sensitive.
func (s *FileLineSpec) shown(text string) string {
	if s.Sensitive {
		return textDigest(text)
	}
	return text
}

type fileLineObserved struct {
	// Lines are the file's lines that match, in order, without line breaks;
	// when sensitive, each is "sha256:" + sha256Hex(text) instead. Never null.
	Lines []string `json:"lines"`
}

type fileLineData struct {
	// The file Create found path to lead to, which Added is about.
	placed
	// Added is set when no line matched and Create added one, rather than
	// changed one that was there, or when Create took over one that another
	// file_line had added and left to it (keptLines). Update never adds the
	// line: while none matches, the resource reads as absent, and Create makes
	// it again.
	Added bool `json:"added,omitempty"`
}

type fileLineImpl struct{}

// FileLine manages one line in a text file.
var FileLine = resource.Define[FileLineSpec, fileLineObserved, fileLineData]("file_line",
	"A line in a text file, such as a setting in a config file a package installs: after an apply it is the only line that matches regexp, or that equals line when regexp is unset. The first matching line is replaced and the others are deleted; when none matches, the line is added. With absent = true, every matching line is deleted instead. The file keeps its owner, permissions, ACLs and SELinux label. Removing it deletes a line it added, unless that line was changed since or another file_line keeps or changes it, and leaves every other line as it is. It looks for the line in the file it was added to: when a symlink on the path was moved to another file since, the line that file has stays.",
	false, fileLineImpl{})

func (fileLineImpl) Systems() []string { return linuxAndMacOS }

func (fileLineImpl) ID(s *FileLineSpec) string {
	if s.Regexp != "" {
		return s.Path + ": /" + s.Regexp + "/"
	}
	return s.Path + ": " + strconv.Quote(s.Line)
}

// ConcealID: a line found by its text is in the ID.
func (i fileLineImpl) ConcealID(c *resource.Ctx, s *FileLineSpec) string {
	if s.Regexp == "" && hidden(c, s.Path) {
		return s.Path + ": " + textDigest(s.Line)
	}
	return i.ID(s)
}

func (fileLineImpl) EditedFile(s *FileLineSpec) string { return s.Path }

func (fileLineImpl) Read(c *resource.Ctx, s *FileLineSpec) (fileLineObserved, bool, error) {
	content, _, err := readText(s.Path)
	if err != nil {
		return fileLineObserved{}, false, err
	}
	o := fileLineObserved{Lines: matchingLines(content, s)}
	// No matching line is a value too, the one absent wants.
	return o, s.Absent || len(o.Lines) > 0, nil
}

// matchingLines lists the lines of content the spec matches, as plans show
// them; never nil.
func matchingLines(content []byte, s *FileLineSpec) []string {
	r := s.rule()
	lines := []string{}
	for _, l := range splitLines(content) {
		if text := lineText(l); r.Match(text) {
			lines = append(lines, s.shown(text))
		}
	}
	return lines
}

// Conceal shows lines observed in clear, under a spec without sensitive, as
// digests when to is sensitive or another resource hides the file: regexp can
// match that one's line too. The line the config itself says in clear stays.
func (fileLineImpl) Conceal(c *resource.Ctx, from, to *FileLineSpec, o fileLineObserved) fileLineObserved {
	switch {
	case from.Sensitive:
		return o
	case to.Sensitive:
		return fileLineObserved{Lines: concealLines(o.Lines)}
	case hidden(c, to.Path):
		return fileLineObserved{Lines: concealLines(o.Lines, to.Line)}
	}
	return o
}

func (fileLineImpl) Desired(c *resource.Ctx, s *FileLineSpec) (fileLineObserved, error) {
	if s.Absent {
		return fileLineObserved{Lines: []string{}}, nil
	}
	return fileLineObserved{Lines: []string{s.shown(s.Line)}}, nil
}

func (fileLineImpl) Preview(c *resource.Ctx, s *FileLineSpec) (resource.Preview, error) {
	current, exists, err := readText(s.Path)
	if err != nil {
		return resource.Preview{}, err
	}
	converged, _ := convergeLines(current, s.rule())
	return edits(textPreview(s.Path, current, converged, hides(c, s.Sensitive, s.Path)), exists), nil
}

// SecretPaths: sensitive lines hide the file from every plan, since
// another resource's diff of the file would show them as its context.
func (fileLineImpl) SecretPaths(c *resource.Ctx, s *FileLineSpec) []string {
	if !s.Sensitive {
		return nil
	}
	return followLinks(s.Path)
}

func (fileLineImpl) Create(c *resource.Ctx, s *FileLineSpec, existing *fileLineObserved) (fileLineData, error) {
	var d fileLineData
	_, exists, err := readText(s.Path)
	if err != nil {
		return d, err
	}
	var newMeta *idMeta
	if !exists {
		switch {
		case s.Absent:
			return d, nil
		case !s.Create:
			return d, fmt.Errorf("%s does not exist: set create = true, or make the resource that provides it run first", s.Path)
		}
		if err := checkParent(s.Path); err != nil {
			return d, err
		}
		m, err := dirMeta(s.Path)
		if err != nil {
			return d, err
		}
		newMeta = &m
	}
	d.placed, _, err = editFileAt(s.Path, newMeta, s.Validate, func(old []byte) ([]byte, error) {
		out, matched := convergeLines(old, s.rule())
		d.Added = !s.Absent && (!matched || slices.Contains(*keptLines(c), s.place()))
		return out, nil
	})
	return d, concealOutput(c, s.Path, err)
}

// Setting: a regexp finds lines by a pattern, so a line that matches is not
// known to be the same thing as this one; tend sets its value.
func (fileLineImpl) Setting(c *resource.Ctx, s *FileLineSpec) bool { return true }

func (fileLineImpl) Update(c *resource.Ctx, s *FileLineSpec, _ fileLineObserved, _ fileLineData) error {
	_, err := editFile(s.Path, nil, s.Validate, func(old []byte) ([]byte, error) {
		out, _ := convergeLines(old, s.rule())
		return out, nil
	})
	return concealOutput(c, s.Path, err)
}

// filePlace is a line in a file, whichever name of the file led there.
type filePlace struct{ file, line string }

func (s *FileLineSpec) place() filePlace {
	// Where the path leads nowhere, it stands for itself.
	at, _ := placeOfFile(s.Path)
	return filePlace{at.path(s.Path), s.Line}
}

// keptLines holds the lines of the file_lines for which Delete left, in this
// run, a line tend had added: one that is created after that, such as the
// replacement, has tend's own line.
func keptLines(c *resource.Ctx) *[]filePlace {
	return resource.RunValue[[]filePlace](c, "file_line kept")
}

// successors are the lines of the file_lines in the config, the replacement
// included, that make s's line in file their own: it is the first line in the
// file's content they match, which they change where it is, as the plan's diff
// shows. Once changed by hand, s's line is the first that s itself matches, as
// for Update.
func (s *FileLineSpec) successors(c *resource.Ctx, file string, content []byte) []filePlace {
	var out []filePlace
	lines := splitLines(content)
	first := func(match func(text string) bool) int {
		return slices.IndexFunc(lines, func(l string) bool { return match(lineText(l)) })
	}
	own := first(func(text string) bool { return text == s.Line })
	if own < 0 {
		own = first(s.rule().Match)
	}
	if own < 0 {
		return nil
	}
	add := func(spec any) {
		o, ok := spec.(*FileLineSpec)
		if !ok || o.Absent || o.place().file != file {
			return
		}
		if first(o.rule().Match) == own {
			out = append(out, o.place())
		}
	}
	add(c.Replacement)
	for _, spec := range c.Declared {
		add(spec)
	}
	return out
}

// Delete deletes the line if Create added it, and the file if tend created
// it and nothing is left in it. It looks for the line as tend wrote it, not
// for regexp: another line that matches by now is someone else's. So is one
// in a file that a link on the way to path leads to since. A line that
// another file_line goes on with (successors) stays where it is: added again,
// it could land where it means something else, such as in a section below.
func (fileLineImpl) Delete(c *resource.Ctx, s *FileLineSpec, d fileLineData) error {
	added := d.Added && !s.Absent
	return removeText(c, s.Path, d.placed, s.Validate, func(old []byte) ([]byte, error) {
		if !added {
			return old, nil
		}
		if next := s.successors(c, d.path(s.Path), old); len(next) > 0 {
			kept := keptLines(c)
			*kept = append(*kept, next...)
			c.Left = true
			return old, nil
		}
		out, _ := convergeLines(old, lineRule{Match: func(text string) bool { return text == s.Line }})
		return out, nil
	})
}

// Deletes: a line that tend added goes, as Delete says, and one that it found
// and changed stays.
func (fileLineImpl) Deletes(c *resource.Ctx, s *FileLineSpec, d fileLineData) (bool, error) {
	if !d.Added || s.Absent {
		return false, nil
	}
	old, err := d.text(s.Path)
	if err != nil || !slices.ContainsFunc(splitLines(old), func(l string) bool { return lineText(l) == s.Line }) {
		return false, err
	}
	return len(s.successors(c, d.path(s.Path), old)) == 0, nil
}

// ManagedPaths keeps the file from a directory that purges, under every
// name a symlink gives it: the line is in the file the link leads to.
func (fileLineImpl) ManagedPaths(c *resource.Ctx, s *FileLineSpec) ([]string, error) {
	return followLinks(s.Path), nil
}

// DeleteBeforeReplace: a new regexp usually matches the line the old
// resource added. Created first, the new resource would take it for one that
// was there, and the old one's removal would then delete it.
func (fileLineImpl) DeleteBeforeReplace() {}
