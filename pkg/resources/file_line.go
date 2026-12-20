package resources

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// FileLineSpec is one line in a text file.
type FileLineSpec struct {
	Path         string `hcl:"path" json:"path" doc:"Absolute path of the file. A symlink is followed. The file must exist when the line is applied, unless create is set."`
	Line         string `hcl:"line,optional" json:"line,omitempty" doc:"The whole line, without a line break. Required unless absent is set."`
	Regexp       string `hcl:"regexp,optional" json:"regexp,omitempty" doc:"Regular expression (Go RE2 syntax) that finds the line, matched against each line without its line break; it must match line. Omit it to find the line by exact match."`
	InsertAfter  string `hcl:"insert_after,optional" json:"insert_after,omitempty" doc:"Where an added line goes: after the last line that matches this regular expression, or at the end of the file if none does. Not used once the line exists."`
	InsertBefore string `hcl:"insert_before,optional" json:"insert_before,omitempty" doc:"Where an added line goes: before the first line that matches this regular expression (\"^\" is the beginning of the file), or at the end if none does. Not used once the line exists."`
	// Only the matching lines are observed: insert_after, insert_before,
	// create, sensitive and validate say how to place, make, show and check
	// them.
	Absent    bool   `hcl:"absent,optional" json:"absent,omitempty" doc:"Delete every line that matches regexp, instead of keeping line. Removing the resource puts them back."`
	Create    bool   `hcl:"create,optional" json:"create,omitempty" doc:"Create the file when it is missing, with mode 0644 and its directory's owner and group; the directory must exist. Removing the resource deletes a file tend created when nothing else is left in it and no other resource in the config manages it."`
	Sensitive bool   `hcl:"sensitive,optional" json:"sensitive,omitempty" doc:"Hide the lines in plans: plans show only each line's SHA-256, and a change to the file, by this or another resource, shows as sensitive, without a diff. Set it on lines that hold secrets, and pass strong secrets through a variable or env(): a weak one can be guessed from its SHA-256."`
	Validate  string `hcl:"validate,optional" json:"validate,omitempty" doc:"Shell command that must accept the new content before it replaces the file; %s in it is the path of the new content, as in \"visudo -cf %s\"."`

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
		return "sha256:" + sha256Hex([]byte(text))
	}
	return text
}

type fileLineObserved struct {
	// Lines are the file's lines that match, in order, without line breaks;
	// when sensitive, each is "sha256:" + sha256Hex(text) instead. Never null.
	Lines []string `json:"lines"`
}

type fileLineData struct {
	// Original holds the lines tend replaced or deleted when it took the
	// resource on, in file order; empty when it added the line or found
	// nothing to delete.
	Original []origLine `json:"original,omitempty"`
	// CreatedFile: tend created the file (create = true), when it first
	// took the resource on or when it made it exist again.
	CreatedFile bool `json:"created_file,omitempty"`
}

type fileLineImpl struct{}

// FileLine manages one line in a text file.
var FileLine = resource.Define[FileLineSpec, fileLineObserved, fileLineData]("file_line",
	"A line in a text file, such as a setting in a config file a package installs: after an apply it is the only line that matches regexp, or that equals line when regexp is unset. The first matching line is replaced and the others are deleted; when none matches, the line is added. With absent = true, every matching line is deleted instead. The file keeps its owner, permissions, ACLs and SELinux label. Removing the resource puts back the lines it replaced or deleted, where they were, and deletes a line it added.",
	false, fileLineImpl{})

func (fileLineImpl) ID(s *FileLineSpec) string {
	if s.Regexp != "" {
		return s.Path + ": /" + s.Regexp + "/"
	}
	return s.Path + ": " + strconv.Quote(s.Line)
}

func (fileLineImpl) Read(c *resource.Ctx, s *FileLineSpec) (fileLineObserved, bool, error) {
	content, _, err := readText(s.Path)
	if err != nil {
		return fileLineObserved{}, false, err
	}
	o := fileLineObserved{Lines: matchingLines(content, s)}
	// Lines that must be absent always exist: tend adopts what it deletes.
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
// a sensitive spec shows them: drift since sensitive was turned on shows no
// line's text.
func (fileLineImpl) Conceal(from, to *FileLineSpec, o fileLineObserved) fileLineObserved {
	if from.Sensitive || !to.Sensitive {
		return o
	}
	lines := make([]string, len(o.Lines))
	for i, l := range o.Lines {
		lines[i] = to.shown(l)
	}
	return fileLineObserved{Lines: lines}
}

func (fileLineImpl) Desired(c *resource.Ctx, s *FileLineSpec) (fileLineObserved, error) {
	if s.Absent {
		return fileLineObserved{Lines: []string{}}, nil
	}
	return fileLineObserved{Lines: []string{s.shown(s.Line)}}, nil
}

func (fileLineImpl) Preview(c *resource.Ctx, s *FileLineSpec) (resource.Preview, error) {
	current, _, err := readText(s.Path)
	if err != nil {
		return resource.Preview{}, err
	}
	converged, _ := convergeLines(current, s.rule())
	return textPreview(s.Path, current, converged, s.Sensitive || hidden(c, s.Path)), nil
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
	created, err := editFile(s.Path, newMeta, s.Validate, func(old []byte) ([]byte, error) {
		out, orig := convergeLines(old, s.rule())
		d.Original = orig
		return out, nil
	})
	if err != nil {
		return fileLineData{}, err
	}
	d.CreatedFile = created
	return d, nil
}

// Recreated keeps the originals the first Create recorded, the lines that
// were there before tend; a file that the new Create made is tend's, as
// when absent on a missing file is switched to a line with create.
func (fileLineImpl) Recreated(kept, created fileLineData) fileLineData {
	kept.CreatedFile = kept.CreatedFile || created.CreatedFile
	return kept
}

// Update converges the file again. The undo data stays as Create recorded
// it: lines deleted now, such as duplicates added by hand, are drift.
func (fileLineImpl) Update(c *resource.Ctx, s *FileLineSpec, _ fileLineObserved, _ fileLineData) error {
	_, err := editFile(s.Path, nil, s.Validate, func(old []byte) ([]byte, error) {
		out, _ := convergeLines(old, s.rule())
		return out, nil
	})
	return err
}

// Delete puts back what Create replaced or deleted, from the undo data
// alone: the line is part of a file others own, and after a delete-first
// replace the ownership can be wrong.
func (fileLineImpl) Delete(c *resource.Ctx, s *FileLineSpec, _ state.Ownership, d fileLineData) error {
	if _, err := os.Stat(s.Path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var out []byte
	_, err := editFile(s.Path, nil, s.Validate, func(old []byte) ([]byte, error) {
		out = restoreLines(old, s.rule(), d.Original)
		return out, nil
	})
	var rejected *exec.ExitError
	if errors.As(err, &rejected) {
		return fmt.Errorf("%w\nnothing was written: fix %s so that validate accepts what the removal writes, or set lifecycle { on_remove = \"forget\" }", err, s.Path)
	}
	if err != nil {
		return err
	}
	// A file tend created goes once it is empty, unless a resource in the
	// config manages it, such as this one's replacement after a new
	// regexp: the file then keeps the owner, mode, ACLs and label it got
	// since.
	if d.CreatedFile && len(out) == 0 && !c.Managed[s.Path] {
		// Only the file tend created, not what a link that replaced it
		// points to.
		if fi, err := os.Lstat(s.Path); err == nil && fi.Mode().IsRegular() {
			return removeFile(s.Path)
		}
	}
	return nil
}

// ManagedPaths keeps the file from a directory that purges.
func (fileLineImpl) ManagedPaths(c *resource.Ctx, s *FileLineSpec) ([]string, error) {
	return []string{s.Path}, nil
}

// DeleteBeforeReplace: a new regexp usually matches the old resource's
// line, which the new resource must not take as an original.
func (fileLineImpl) DeleteBeforeReplace() {}
