package resources

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// fileBlockMarker is the marker a file_block gets by default.
const fileBlockMarker = "# {mark} TEND MANAGED BLOCK"

// FileBlockSpec is a block of lines between two marker lines in a text file.
type FileBlockSpec struct {
	Path         string `hcl:"path" json:"path" doc:"Absolute path of the file. A symlink is followed. The file must exist when the block is added, unless create is set."`
	Content      string `hcl:"content" json:"content" doc:"The lines between the markers. A final newline is added when missing; an empty content leaves only the markers."`
	Marker       string `hcl:"marker,optional" json:"marker,omitempty" doc:"The marker line: {mark} becomes BEGIN on the first and END on the last. Each block in a file needs its own marker. Default \"# {mark} TEND MANAGED BLOCK\"."`
	InsertAfter  string `hcl:"insert_after,optional" json:"insert_after,omitempty" doc:"Regular expression (Go RE2 syntax), matched against each line without its line break: a block that is not in the file yet goes after the last line that matches, or at the end of the file if none does. A match inside another block, from a line with BEGIN through the next line that reads the same with END in its place, puts it after that block: blocks never nest. A block already in the file stays where it is."`
	InsertBefore string `hcl:"insert_before,optional" json:"insert_before,omitempty" doc:"Regular expression (Go RE2 syntax), matched against each line without its line break: a block that is not in the file yet goes before the first line that matches (\"^\" is the beginning of the file), or at the end if none does. A match inside another block, from a line with BEGIN through the next line that reads the same with END in its place, puts it before that block: blocks never nest. A block already in the file stays where it is. Cannot be combined with insert_after."`
	// Create, Validate and Sensitive are not observed: they guard writes
	// and hide plans, and change nothing on the host.
	Create    bool   `hcl:"create,optional" json:"create,omitempty" doc:"Create the file when it is missing, with mode 0644 and its directory's owner and group; the directory must exist. tend marks a file it creates with the extended attribute user.tend.created, and removing a block deletes such a file when nothing else is left in it and no other resource in the config manages it (a filesystem without user extended attributes keeps it, empty)."`
	Validate  string `hcl:"validate,optional" json:"validate,omitempty" doc:"Shell command that must accept the new content before it replaces the file, also on removal; %s in it is the path of the new content, as in \"sshd -t -f %s\"."`
	Sensitive bool   `hcl:"sensitive,optional" json:"sensitive,omitempty" doc:"Hide the file's content in plans: a change to the file, by this or another resource, shows as sensitive, without a diff, also in the plan that turns sensitive off; plans show only the block's SHA-256. Set it on blocks that hold secrets, and pass strong secrets through a variable or env(): a weak one can be guessed from its SHA-256."`

	// after and before are InsertAfter and InsertBefore, compiled.
	after, before *regexp.Regexp
}

func (s *FileBlockSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.Marker == "" {
		s.Marker = fileBlockMarker
	}
	if !strings.Contains(s.Marker, "{mark}") {
		return errors.New("marker must contain {mark}, which becomes BEGIN and END")
	}
	if strings.ContainsAny(s.Marker, "\r\n") {
		return errors.New("marker must be one line")
	}
	if s.Content != "" && !strings.HasSuffix(s.Content, "\n") {
		s.Content += "\n"
	}
	for _, l := range splitLines([]byte(s.Content)) {
		if t := lineText(l); t == s.begin() || t == s.end() {
			return fmt.Errorf("content must not contain the marker line %q", t)
		}
	}
	var err error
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
	if s.after != nil && s.before != nil {
		return errors.New("set insert_after or insert_before, not both")
	}
	if s.Validate != "" && !strings.Contains(s.Validate, "%s") {
		return errors.New("validate must contain %s, the path of the content to check")
	}
	return nil
}

// begin and end are the marker lines, without line breaks.
func (s *FileBlockSpec) begin() string { return strings.ReplaceAll(s.Marker, "{mark}", "BEGIN") }
func (s *FileBlockSpec) end() string   { return strings.ReplaceAll(s.Marker, "{mark}", "END") }

type fileBlockObserved struct {
	// SHA256 is sha256Hex of the bytes strictly between the begin and end
	// marker lines.
	SHA256 string `json:"sha256"`
}

type fileBlockData struct {
	// Original is the content between the markers when Create found the
	// block in the file; nil when Create inserted it.
	Original *string `json:"original,omitempty"`
}

type fileBlockImpl struct{}

// FileBlock manages a block of lines in a text file.
var FileBlock = resource.Define[FileBlockSpec, fileBlockObserved, fileBlockData]("file_block",
	"A block of lines in a text file, between a begin and an end marker line; the rest of the file is left alone, so packages and people can edit it too. Removing it deletes the block and its markers, or, when the block was already in the file when tend first applied it, puts back the content it had and keeps the markers.",
	false, fileBlockImpl{})

func (fileBlockImpl) ID(s *FileBlockSpec) string { return s.Path + ": " + s.Marker }

// DeleteBeforeReplace: a new path or marker can still name the old block,
// through a symlink to the same file, or after a failed apply took the
// config back. Created first, the new resource would take tend's block for
// the file's original, and the old record's Delete would then remove it.
func (fileBlockImpl) DeleteBeforeReplace() {}

// ManagedPaths keeps the file from a purging directory, whoever created it:
// the path, and when it is a symlink or passes through one, the links on
// the way and the file they lead to, which is the file the block is in.
func (fileBlockImpl) ManagedPaths(c *resource.Ctx, s *FileBlockSpec) ([]string, error) {
	return followLinks(s.Path), nil
}

// SecretPaths: a sensitive block hides the whole file, since another
// resource's diff of the file would show its lines as context.
func (fileBlockImpl) SecretPaths(c *resource.Ctx, s *FileBlockSpec) []string {
	if !s.Sensitive {
		return nil
	}
	return followLinks(s.Path)
}

func (fileBlockImpl) Read(c *resource.Ctx, s *FileBlockSpec) (fileBlockObserved, bool, error) {
	content, exists, err := readText(s.Path)
	if err != nil || !exists {
		return fileBlockObserved{}, false, err
	}
	_, inner, end, found, err := findBlock(content, s)
	if err != nil || !found {
		return fileBlockObserved{}, false, err
	}
	return fileBlockObserved{SHA256: sha256Hex(content[inner:end])}, true, nil
}

func (fileBlockImpl) Desired(c *resource.Ctx, s *FileBlockSpec) (fileBlockObserved, error) {
	return fileBlockObserved{SHA256: sha256Hex([]byte(s.Content))}, nil
}

func (fileBlockImpl) Preview(c *resource.Ctx, s *FileBlockSpec) (resource.Preview, error) {
	current, _, err := readText(s.Path)
	if err != nil {
		return resource.Preview{}, err
	}
	rendered, err := renderBlock(current, s)
	if err != nil {
		return resource.Preview{}, err
	}
	// Its own lines alone, and none when a resource hides the file, now or
	// in the last apply: the rest of the file, or the lines this change
	// removes, may be a secret.
	return editPreview(s.Path, current, rendered, s.Sensitive || hidden(c, s.Path)), nil
}

// Create works on the file as it is at apply time: a block found there,
// whether the plan saw it or an earlier resource wrote it in this apply, is
// recorded so that removal puts its content back.
func (fileBlockImpl) Create(c *resource.Ctx, s *FileBlockSpec, _ *fileBlockObserved) (fileBlockData, error) {
	var d fileBlockData
	_, exists, err := readText(s.Path)
	if err != nil {
		return d, err
	}
	var newMeta *idMeta
	if !exists {
		if !s.Create {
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
	_, err = editFile(s.Path, newMeta, s.Validate, func(old []byte) ([]byte, error) {
		_, inner, end, found, err := findBlock(old, s)
		if err != nil {
			return nil, err
		}
		if found {
			o := string(old[inner:end])
			d.Original = &o
		}
		return renderBlock(old, s)
	})
	if err != nil {
		return fileBlockData{}, err
	}
	return d, nil
}

func (fileBlockImpl) Update(c *resource.Ctx, s *FileBlockSpec, _ fileBlockObserved, _ fileBlockData) error {
	_, err := editFile(s.Path, nil, s.Validate, func(old []byte) ([]byte, error) { return renderBlock(old, s) })
	return err
}

// Delete works from d alone, whatever the ownership: the file is someone
// else's, and tend undoes only its own edit. A block Create found gets its
// content back, markers kept; a block Create inserted goes, markers too.
func (fileBlockImpl) Delete(c *resource.Ctx, s *FileBlockSpec, _ state.Ownership, d fileBlockData) error {
	// Nothing at path, or a link to nothing: there is nothing to undo.
	if _, err := os.Stat(s.Path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	drop, err := dropEmptied(c, s.Path)
	if err != nil {
		return err
	}
	emptied := false
	_, err = editFile(s.Path, nil, s.Validate, func(old []byte) ([]byte, error) {
		var out []byte
		var err error
		if d.Original != nil {
			out, err = setBlock(old, s, *d.Original)
		} else {
			out, err = removeBlock(old, s)
		}
		// Deleted rather than written: no content is left to validate.
		if err == nil && drop && len(out) == 0 {
			emptied = true
			return old, nil
		}
		return out, err
	})
	// The command ran and rejected what removal writes, which nobody has
	// checked: it merges tend's undo with everyone else's edits.
	var rejected *exec.ExitError
	if errors.As(err, &rejected) {
		return fmt.Errorf("%w\nvalidate rejects the file as removal would leave it: fix the file, or set lifecycle { on_remove = \"forget\" }", err)
	}
	if err != nil || !emptied {
		return err
	}
	return removeFile(s.Path)
}

// dropEmptied reports whether a file that removal empties is deleted: one
// tend created (createdByTend), whichever resource did, unless a resource
// in the config keeps it under any of its names, such as the block
// replacing this one; emptied instead, it keeps the owner, mode and label
// it has. Only a regular file at path goes: what it was replaced by since,
// such as a link, stays.
func dropEmptied(c *resource.Ctx, path string) (bool, error) {
	if slices.ContainsFunc(followLinks(path), func(p string) bool { return c.Managed[p] }) {
		return false, nil
	}
	fi, err := lstat(path)
	if err != nil || fi == nil || !fi.Mode().IsRegular() {
		return false, err
	}
	return createdByTend(path)
}

// findBlock locates s's block in content: start is the offset of the begin
// line, inner the first byte after it, and end the offset of the end line.
// Markers are compared literally, ignoring one trailing \r. Neither marker
// is no block; anything but one of each, begin first, is an error: tend
// never guesses where a block ends.
func findBlock(content []byte, s *FileBlockSpec) (start, inner, end int, found bool, err error) {
	begin, last := s.begin(), s.end()
	nb, ne, off := 0, 0, 0
	for _, l := range splitLines(content) {
		switch lineText(l) {
		case begin:
			if nb++; nb == 1 {
				start, inner = off, off+len(l)
			}
		case last:
			if ne++; ne == 1 {
				end = off
			}
		}
		off += len(l)
	}
	switch {
	case nb == 0 && ne == 0:
		return 0, 0, 0, false, nil
	case nb == 1 && ne == 1 && start < end:
		return start, inner, end, true, nil
	}
	times := func(n int) string {
		if n == 1 {
			return "once"
		}
		return fmt.Sprintf("%d times", n)
	}
	return 0, 0, 0, false, fmt.Errorf("%s: found the line %q %s and %q %s; a block needs one of each, begin first: fix the file",
		s.Path, begin, times(nb), last, times(ne))
}

// renderBlock is content holding s's block. A block already there gets
// s.Content between its markers; every other byte stays, the markers' line
// breaks too. A missing block is inserted at insertIndex, after a newline
// added to the line before it if that one lacks one.
func renderBlock(content []byte, s *FileBlockSpec) ([]byte, error) {
	_, inner, end, found, err := findBlock(content, s)
	if err != nil {
		return nil, err
	}
	if found {
		return bytes.Join([][]byte{content[:inner], []byte(s.Content), content[end:]}, nil), nil
	}
	lines := splitLines(content)
	texts := make([]string, len(lines))
	for i, l := range lines {
		texts[i] = lineText(l)
	}
	i := outsideBlocks(texts, insertIndex(texts, s.after, s.before), s.after != nil)
	if i > 0 && lineEnding(lines[i-1]) == "" {
		lines[i-1] += "\n"
	}
	lines = slices.Insert(lines, i, s.begin()+"\n"+s.Content+s.end()+"\n")
	return []byte(strings.Join(lines, "")), nil
}

// outsideBlocks moves i, where a new block goes among lines (their texts),
// out of every block in them: after it when after is set, else before it.
// A block put inside another would be part of the other's content: the
// other would read it as changed and erase it, and the two would fight on
// every apply. A block is any marker pair, whoever wrote it: a line with
// BEGIN, through the first later line that equals it with END in place of
// one BEGIN, or of every one.
func outsideBlocks(lines []string, i int, after bool) int {
	at := map[string][]int{}
	for j, l := range lines {
		at[l] = append(at[l], j)
	}
	var blocks [][2]int
	for j, l := range lines {
		ends := []string{strings.ReplaceAll(l, "BEGIN", "END")}
		for k := 0; ; k++ {
			n := strings.Index(l[k:], "BEGIN")
			if n < 0 {
				break
			}
			k += n
			ends = append(ends, l[:k]+"END"+l[k+len("BEGIN"):])
		}
		if ends[0] == l {
			continue // no BEGIN
		}
		for _, end := range ends {
			if n, ok := slices.BinarySearch(at[end], j+1); ok || n < len(at[end]) {
				blocks = append(blocks, [2]int{j, at[end][n]})
			}
		}
	}
	for moved := true; moved; {
		moved = false
		for _, b := range blocks {
			if b[0] < i && i <= b[1] {
				if after {
					i = b[1] + 1
				} else {
					i = b[0]
				}
				moved = true
			}
		}
	}
	return i
}

// removeBlock is content without s's block: the begin line, the content
// and the end line, with its line break if it has one. Every other byte
// stays. Content without the block is returned as it is.
func removeBlock(content []byte, s *FileBlockSpec) ([]byte, error) {
	start, _, end, found, err := findBlock(content, s)
	if err != nil || !found {
		return content, err
	}
	stop := len(content)
	if nl := bytes.IndexByte(content[end:], '\n'); nl >= 0 {
		stop = end + nl + 1
	}
	return bytes.Join([][]byte{content[:start], content[stop:]}, nil), nil
}

// setBlock is content with inner between s's markers, which stay. Content
// without the block is returned as it is.
func setBlock(content []byte, s *FileBlockSpec, inner string) ([]byte, error) {
	_, in, end, found, err := findBlock(content, s)
	if err != nil || !found {
		return content, err
	}
	return bytes.Join([][]byte{content[:in], []byte(inner), content[end:]}, nil), nil
}
