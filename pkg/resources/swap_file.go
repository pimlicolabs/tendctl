package resources

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// SwapFileSpec is a swap file, turned on and listed in /etc/fstab.
type SwapFileSpec struct {
	Path   string `hcl:"path" json:"path" doc:"Absolute path of the swap file, such as \"/swapfile\". Its directory must exist, on ext4, XFS or Btrfs (where tend makes the file no-copy-on-write)."`
	Size   string `hcl:"size,optional" json:"size,omitempty" doc:"Size in mebibytes or gibibytes: \"512M\", \"2G\". Required unless absent is set."`
	Absent bool   `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure no swap file is at path: one tend did not make is turned off, taken out of /etc/fstab and deleted. Removing the resource makes it again as it was."`
}

var swapSizeRe = regexp.MustCompile(`^([1-9][0-9]*)([MG])$`)

func (s *SwapFileSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.Path == "/" {
		return errors.New(`path "/" is the root directory, not a swap file`)
	}
	if strings.ContainsFunc(s.Path, func(r rune) bool { return r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("path %q holds whitespace, a backslash or a control character, which /etc/fstab and /proc/swaps would show escaped", s.Path)
	}
	switch {
	case s.Absent && s.Size != "":
		return errors.New("absent excludes size")
	case s.Absent:
		return nil
	case s.Size == "":
		return errors.New("size is required unless absent is set")
	}
	m := swapSizeRe.FindStringSubmatch(s.Size)
	if m == nil {
		return fmt.Errorf("size %q must be mebibytes or gibibytes, such as \"512M\" or \"2G\"", s.Size)
	}
	if _, err := sizeBytes(s.Size); err != nil {
		return fmt.Errorf("size %q is too large", s.Size)
	}
	if n, _ := strconv.ParseInt(m[1], 10, 64); m[2] == "M" && n%1024 == 0 {
		s.Size = strconv.FormatInt(n/1024, 10) + "G"
	}
	return nil
}

// line is the swap file's fstab line.
func (s *SwapFileSpec) line() string { return s.Path + " none swap sw 0 0" }

// rule finds the entries for the swap file, and keeps its line unless
// absent.
func (s *SwapFileSpec) rule() lineRule {
	if s.Absent {
		return fstabRule(fstabSwapKey, s.Path, nil)
	}
	line := s.line()
	return fstabRule(fstabSwapKey, s.Path, &line)
}

// want is the swap file the spec asks for: nil when absent.
func (s *SwapFileSpec) want() *swapState {
	if s.Absent {
		return nil
	}
	return &swapState{Size: s.Size, Mode: "0600", Owner: "root", Active: true}
}

type swapObserved struct {
	Size   string `json:"size,omitempty"` // "" when there is no file
	Mode   string `json:"mode,omitempty"`
	Owner  string `json:"owner,omitempty"`
	Active bool   `json:"active"`
	// Fstab holds the entries for the file, as fstabEntry shows them.
	// Never null.
	Fstab []string `json:"fstab"`
}

// state is the file o shows, nil when there is none.
func (o swapObserved) state() *swapState {
	if o.Size == "" {
		return nil
	}
	return &swapState{Size: o.Size, Mode: o.Mode, Owner: o.Owner, Active: o.Active}
}

// swapState is a swap file as removal puts it back.
type swapState struct {
	Size   string `json:"size"`
	Mode   string `json:"mode"`
	Owner  string `json:"owner"`
	Active bool   `json:"active"`
}

type swapData struct {
	// Original is the file tend found, adopted or deleted; nil when there
	// was none.
	Original *swapState `json:"original,omitempty"`
	// Lines are the entries for the file tend replaced or deleted.
	Lines []origLine `json:"lines,omitempty"`
}

type swapFileImpl struct{}

// SwapFile manages a swap file.
var SwapFile = resource.Define[SwapFileSpec, swapObserved, swapData]("swap_file",
	"A swap file: made fully allocated with mode 0600, formatted with mkswap, turned on, and listed in /etc/fstab. An existing swap file is never formatted again; a new size turns it off, makes it again and turns it back on. Removing one tend made turns it off and deletes it with its fstab line; removing an adopted one, or one made absent, puts it back as it was.",
	true, swapFileImpl{})

func (swapFileImpl) ID(s *SwapFileSpec) string { return s.Path }

func (swapFileImpl) Read(c *resource.Ctx, s *SwapFileSpec) (swapObserved, bool, error) {
	o, err := readSwap(s.Path)
	if err != nil {
		return swapObserved{}, false, err
	}
	content, _, err := readText(fstabPath)
	if err != nil {
		return swapObserved{}, false, err
	}
	o.Fstab = fstabEntries(content, fstabSwapKey, s.Path)
	// A swap file that must be absent always exists: tend adopts what it
	// deletes.
	return o, s.Absent || o.Size != "", nil
}

func (swapFileImpl) Desired(c *resource.Ctx, s *SwapFileSpec) (swapObserved, error) {
	if s.Absent {
		return swapObserved{Fstab: []string{}}, nil
	}
	w := s.want()
	return swapObserved{Size: w.Size, Mode: w.Mode, Owner: w.Owner, Active: w.Active, Fstab: []string{s.line()}}, nil
}

func (swapFileImpl) Preview(c *resource.Ctx, s *SwapFileSpec) (resource.Preview, error) {
	return fstabPreview(c, s.rule())
}

func (swapFileImpl) Create(c *resource.Ctx, s *SwapFileSpec, existing *swapObserved) (swapData, error) {
	var cur swapObserved
	if existing != nil {
		cur = *existing
	}
	d := swapData{Original: cur.state()}
	if !s.Absent && cur.Size == "" {
		if err := checkParent(s.Path); err != nil {
			return swapData{}, err
		}
	}
	err := convergeSwapFile(c, s, cur, d.Original, func(content []byte) []byte {
		out, orig := convergeLines(content, s.rule())
		d.Lines = orig
		return out
	})
	if err != nil {
		return swapData{}, err
	}
	return d, nil
}

// Update converges again; the undo data stays as Create recorded it.
func (swapFileImpl) Update(c *resource.Ctx, s *SwapFileSpec, cur swapObserved, _ swapData) error {
	return convergeSwapFile(c, s, cur, cur.state(), func(content []byte) []byte {
		out, _ := convergeLines(content, s.rule())
		return out
	})
}

// convergeSwapFile makes the file and /etc/fstab what the spec asks, from
// cur. A failure puts back /etc/fstab and the file as before, nil for no
// file (conventions 3.11).
func convergeSwapFile(c *resource.Ctx, s *SwapFileSpec, cur swapObserved, before *swapState, edit func([]byte) []byte) error {
	old, existed, err := readText(fstabPath)
	if err != nil {
		return err
	}
	err = convergeSwap(c, s.Path, cur, s.want(), edit, false)
	if err == nil {
		return nil
	}
	now, rerr := readSwap(s.Path)
	if rerr == nil {
		rerr = convergeSwap(c, s.Path, now, before, nil, false)
	}
	return errors.Join(err, rerr, putFstab(c, old, existed))
}

// Delete puts back what Create found, from the undo data alone: the file
// as it was, or none, and the fstab entries it replaced. Absent with no
// file found leaves the file alone: nothing is to be put back.
func (swapFileImpl) Delete(c *resource.Ctx, s *SwapFileSpec, _ state.Ownership, d swapData) error {
	cur, err := readSwap(s.Path)
	if err != nil {
		return err
	}
	want := d.Original
	if s.Absent && want == nil {
		want = cur.state()
	}
	return convergeSwap(c, s.Path, cur, want, func(content []byte) []byte {
		return restoreLines(content, s.rule(), d.Lines)
	}, true)
}

// Steps of convergeSwap.
const (
	swapStepOff    = "swapoff"
	swapStepRemove = "remove"
	swapStepMake   = "make"
	swapStepMeta   = "chown, chmod"
	swapStepFstab  = "fstab"
	swapStepOn     = "swapon"
)

// swapSteps lists what turns the swap file cur into want, nil for no
// file, in order. swapoff comes first, so one that fails for want of
// memory changes nothing. A new size makes the file again, 0600 and
// root's. /etc/fstab is edited before swapon, so systemd's swap unit
// matches it.
func swapSteps(cur swapObserved, want *swapState) []string {
	var steps []string
	off := cur.Active && (want == nil || want.Size != cur.Size || !want.Active)
	if off {
		steps = append(steps, swapStepOff)
	}
	mode, owner := cur.Mode, cur.Owner
	switch {
	case want == nil:
		if cur.Size != "" {
			steps = append(steps, swapStepRemove)
		}
	case want.Size != cur.Size:
		steps = append(steps, swapStepMake)
		mode, owner = "0600", "root"
	}
	if want != nil && (want.Mode != mode || want.Owner != owner) {
		steps = append(steps, swapStepMeta)
	}
	steps = append(steps, swapStepFstab)
	if want != nil && want.Active && (!cur.Active || off) {
		steps = append(steps, swapStepOn)
	}
	return steps
}

// convergeSwap runs swapSteps on the file at path, editing /etc/fstab with
// edit (nil: left alone; removal: as editFstab takes it).
func convergeSwap(c *resource.Ctx, path string, cur swapObserved, want *swapState, edit func([]byte) []byte, removal bool) error {
	for _, step := range swapSteps(cur, want) {
		var err error
		switch step {
		case swapStepOff:
			err = swapoff(c, path)
		case swapStepRemove:
			err = removeFile(path)
		case swapStepMake:
			err = makeSwap(c, path, want.Size)
		case swapStepMeta:
			err = chownChmod(path, want.Owner, want.Mode)
		case swapStepFstab:
			if edit != nil {
				err = editFstab(c, edit, removal)
			}
		case swapStepOn:
			_, err = c.Exec("swapon", path)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// swapoff turns the swap file at path off.
func swapoff(c *resource.Ctx, path string) error {
	_, err := c.Exec("swapoff", path)
	if err != nil && strings.Contains(err.Error(), "Cannot allocate memory") {
		return fmt.Errorf("swapoff %s: not enough free memory to take back what is swapped out", path)
	}
	return err
}

// chownChmod gives the file at path owner, its group left alone, then
// mode.
func chownChmod(path, owner, mode string) error {
	// The group is not managed: root always resolves.
	uid, _, err := lookupIDs(owner, "root")
	if err != nil {
		return err
	}
	if err := os.Chown(path, uid, -1); err != nil {
		return err
	}
	return os.Chmod(path, fileMode(mode))
}

// makeSwap makes a swap file of size at path, replacing what is there: a
// temporary file beside it, 0600 and root's, no-copy-on-write on Btrfs,
// fully allocated (swapon refuses holes), formatted by mkswap, then renamed
// onto path. A failure removes the temporary file and leaves path alone.
func makeSwap(c *resource.Ctx, path, size string) error {
	n, err := sizeBytes(size)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tend-*")
	if err != nil {
		return err
	}
	tmp, done := f.Name(), false
	defer func() {
		f.Close()
		if !done {
			os.Remove(tmp)
		}
	}()
	btrfs, err := isBtrfs(dir)
	if err != nil {
		return err
	}
	if btrfs {
		// Btrfs applies no-copy-on-write only to empty files; ext4 and XFS
		// refuse the flag and need none.
		if err := setFlags(f, FS_NOCOW_FL, 0); err != nil {
			return err
		}
	}
	if err := allocate(f, n); err != nil {
		return fmt.Errorf("allocate %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if _, err := c.Exec("mkswap", tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	done = true
	return nil
}

// writeZeros writes n zero bytes to f, for filesystems without fallocate.
func writeZeros(f *os.File, n int64) error {
	_, err := io.CopyN(f, zeroReader{}, n)
	return err
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// swapsPath lists the active swap areas. Unit tests point it elsewhere.
var swapsPath = "/proc/swaps"

// swapSignature is what mkswap writes at the end of the first page.
const swapSignature = "SWAPSPACE2"

// readSwap observes the swap file at path, without its fstab entries:
// nothing at path is no file. Anything but a regular file holding mkswap's
// signature is an error: tend does not format or delete it.
func readSwap(path string) (swapObserved, error) {
	fi, err := lstat(path)
	if err != nil || fi == nil {
		return swapObserved{}, err
	}
	refuse := func(what string) error {
		return fmt.Errorf("%s is not a swap file (%s): tend does not format or delete it", path, what)
	}
	if !fi.Mode().IsRegular() {
		return swapObserved{}, refuse("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return swapObserved{}, err
	}
	defer f.Close()
	if !hasSwapSignature(f, os.Getpagesize()) {
		return swapObserved{}, refuse("no mkswap signature")
	}
	swaps, err := os.ReadFile(swapsPath)
	if err != nil {
		return swapObserved{}, err
	}
	m := statMeta(fi)
	return swapObserved{Size: sizeString(fi.Size()), Mode: m.Mode, Owner: m.Owner, Active: swapActive(swaps, kernelPath(path))}, nil
}

// hasSwapSignature reports whether r holds mkswap's signature in the last
// bytes of its first page.
func hasSwapSignature(r io.ReaderAt, pageSize int) bool {
	buf := make([]byte, len(swapSignature))
	_, err := r.ReadAt(buf, int64(pageSize-len(swapSignature)))
	return err == nil && string(buf) == swapSignature
}

// swapActive reports whether /proc/swaps lists the file at path, as the
// kernel names it (kernelPath: /proc/swaps shows where symlinks lead), its
// blanks and backslashes escaped. A file deleted while active shows as
// "<path>\040(deleted)", which is not it.
func swapActive(swaps []byte, path string) bool {
	for _, l := range splitLines(swaps) {
		if f := blankFields(l); len(f) > 0 && fstabUnescape(f[0]) == path {
			return true
		}
	}
	return false
}

// sizeString shows n bytes as size does: gibibytes, mebibytes, or bytes
// with a B.
func sizeString(n int64) string {
	switch {
	case n > 0 && n%(1<<30) == 0:
		return strconv.FormatInt(n>>30, 10) + "G"
	case n > 0 && n%(1<<20) == 0:
		return strconv.FormatInt(n>>20, 10) + "M"
	}
	return strconv.FormatInt(n, 10) + "B"
}

// sizeBytes reads what sizeString shows.
func sizeBytes(size string) (int64, error) {
	shifts := map[string]uint{"G": 30, "M": 20, "B": 0}
	for unit, shift := range shifts {
		digits, ok := strings.CutSuffix(size, unit)
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(digits, 10, 64)
		if err != nil || n < 0 || n > math.MaxInt64>>shift {
			break
		}
		return n << shift, nil
	}
	return 0, fmt.Errorf("size %q is not a size", size)
}
