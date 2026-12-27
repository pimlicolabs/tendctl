package resources

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// SwapFileSpec is a swap file, turned on and listed in /etc/fstab.
type SwapFileSpec struct {
	Path   string `hcl:"path" json:"path" doc:"Absolute path of the swap file, such as \"/swapfile\". Its directory must exist, be one that no other user than root can change, and be on ext4, XFS or Btrfs (where tend makes the file no-copy-on-write)."`
	Size   string `hcl:"size,optional" json:"size,omitempty" doc:"Size in mebibytes or gibibytes: \"512M\", \"2G\". Required unless absent is set."`
	Absent bool   `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure no swap file is at path: one tend did not make is turned off, taken out of /etc/fstab and deleted. Removing the resource then changes nothing."`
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

// want is the swap file the spec asks for, without its fstab entry: the
// zero value, no file, when absent.
func (s *SwapFileSpec) want() swapObserved {
	if s.Absent {
		return swapObserved{}
	}
	return swapObserved{Size: s.Size, Mode: "0600", Owner: "root", Active: true}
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

type swapFileImpl struct{}

// SwapFile manages a swap file.
var SwapFile = resource.Define[SwapFileSpec, swapObserved, struct{}]("swap_file",
	"A swap file: made fully allocated with mode 0600, formatted with mkswap, turned on, and listed in /etc/fstab. An existing swap file is not formatted again, but for a new size, or when it is another user's than root or its mode lets others in, who may still have it open and could read what is swapped out: tend then turns it off, makes it anew and turns it back on. When there is not enough free memory to turn it off, the apply fails, but the mode is 0600 from then on. Removing it turns it off and deletes it with its fstab line.",
	true, swapFileImpl{})

func (swapFileImpl) Absent(s *SwapFileSpec) bool { return s.Absent }

func (swapFileImpl) ID(s *SwapFileSpec) string { return s.Path }

func (swapFileImpl) OwnedFiles(_ *resource.Ctx, s *SwapFileSpec) ([]string, error) {
	return []string{s.Path}, nil
}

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
	// No file is a value too, the one absent wants.
	return o, s.Absent || o.Size != "", nil
}

// Conceal shows the entries as digests when a resource hides /etc/fstab, but
// for the one the config itself says in clear.
func (swapFileImpl) Conceal(c *resource.Ctx, _, to *SwapFileSpec, o swapObserved) swapObserved {
	if hidden(c, fstabPath) {
		o.Fstab = concealLines(o.Fstab, to.line())
	}
	return o
}

func (swapFileImpl) Desired(c *resource.Ctx, s *SwapFileSpec) (swapObserved, error) {
	o := s.want()
	o.Fstab = []string{}
	if !s.Absent {
		o.Fstab = append(o.Fstab, s.line())
	}
	return o, nil
}

func (swapFileImpl) Preview(c *resource.Ctx, s *SwapFileSpec) (resource.Preview, error) {
	return fstabPreview(c, s.rule())
}

func (swapFileImpl) Create(c *resource.Ctx, s *SwapFileSpec, existing *swapObserved) (struct{}, error) {
	var none struct{}
	if existing != nil {
		return none, convergeSwapFile(c, s, *existing)
	}
	if err := checkParent(s.Path); err != nil {
		return none, err
	}
	return none, convergeSwapFile(c, s, swapObserved{})
}

func (swapFileImpl) Update(c *resource.Ctx, s *SwapFileSpec, cur swapObserved, _ struct{}) error {
	return convergeSwapFile(c, s, cur)
}

// convergeSwapFile makes the file and /etc/fstab what the spec asks, where
// cur differs from it. A failure puts back /etc/fstab, and the file as it
// was: nothing half-made stays for the next plan to adopt. Only a mode that
// let others in does not come back. A file that a stopped run did not get to
// make anew keeps even that: the next plan finds it.
func convergeSwapFile(c *resource.Ctx, s *SwapFileSpec, cur swapObserved) error {
	if !s.Absent {
		if err := refuseMovableSwap(s.Path); err != nil {
			return err
		}
	}
	old, existed, err := readText(fstabPath)
	if err != nil {
		return err
	}
	live, err := readSwap(s.Path)
	if err != nil {
		return err
	}
	fstab := func() error { return editFstab(c, s.rule()) }
	if ignored(c, "fstab") {
		fstab = nil
	}
	want := keepSwap(s.want(), cur, live)
	err = convergeSwap(c, s.Path, live, want, fstab)
	if err == nil {
		return nil
	}
	errs := []error{err, putFstab(c, old, existed)}
	now, err := readSwap(s.Path)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	if shutsOut(now, want) && !resource.Interrupted(errs[0]) { // the old file
		errs = append(errs, shutSwap(s.Path, now.Owner, want.Mode))
		now.Mode = want.Mode
	}
	if shutsOut(live, want) && !shutsOut(now, want) {
		live.Mode = want.Mode
	}
	return errors.Join(append(errs, convergeSwap(c, s.Path, now, live, nil))...)
}

// shutsOut reports whether the mode of cur lets the group or others open the
// swap file, and that of want does not.
func shutsOut(cur, want swapObserved) bool {
	open := func(o swapObserved) bool { return fileMode(o.Mode).Perm()&0o077 != 0 }
	return want.Size != "" && open(cur) && !open(want)
}

// shutSwap gives the swap file at path, which owner has and which could not
// be made anew, the mode that lets no one else in. The error it returns says
// what that leaves.
func shutSwap(path, owner, mode string) error {
	if err := chownChmod(path, owner, mode); err != nil {
		return err
	}
	return fmt.Errorf("%s has mode %s now, but could not be made anew: a process that had it open can still read what is swapped out, for as long as it runs", path, mode)
}

// refuseMovableSwap refuses a swap file at path where someone besides root
// could put another file in its place: mkswap, swapon and, at boot, systemd
// take a path, and what is swapped out is the memory of every process.
func refuseMovableSwap(path string) error {
	e, err := walkTo(path)
	if err != nil {
		return err
	}
	defer e.Close()
	who, err := e.swappedBy()
	if err == nil && who != "" {
		err = fmt.Errorf("%s could be swapped for another file (%s), and the memory of every process goes to it: choose a directory only root can change", path, who)
	}
	return err
}

// keepSwap is want with the live value of each attribute that cur, what an
// update starts from, shows as wanted already: the lifecycle ignores its
// change by hand, and the file made again for a new size keeps it too.
func keepSwap(want, cur, live swapObserved) swapObserved {
	if live.Size == "" || want.Size == "" && cur.Size != "" {
		return want // no file, or none is to stay
	}
	if cur.Size == want.Size {
		if want.Size == "" { // absent, but the file stays
			want.Mode, want.Owner = live.Mode, live.Owner
		}
		want.Size = live.Size
	}
	if cur.Mode == want.Mode {
		want.Mode = live.Mode
	}
	if cur.Owner == want.Owner {
		want.Owner = live.Owner
	}
	if cur.Active == want.Active {
		want.Active = live.Active
	}
	return want
}

// Delete turns the swap file off and deletes it with its fstab entries.
// Absent leaves nothing to delete.
func (swapFileImpl) Delete(c *resource.Ctx, s *SwapFileSpec, _ struct{}) error {
	if s.Absent {
		return nil
	}
	cur, err := readSwap(s.Path)
	if err != nil {
		return err
	}
	return convergeSwap(c, s.Path, cur, swapObserved{}, func() error {
		return editFstab(c, fstabRule(fstabSwapKey, s.Path, nil))
	})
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

// swapSteps lists what turns the swap file cur into want, in order; a zero
// Size is no file. swapoff comes first, so one that fails for want of
// memory changes nothing. A new size makes the file again, 0600 and
// root's, and so does taking it from another user, or closing a mode that
// let the group or others in: a process of theirs that has it open goes on
// reading it, whatever its owner and mode are by then.
// /etc/fstab is edited before swapon, so systemd's swap unit matches it.
func swapSteps(cur, want swapObserved) []string {
	var steps []string
	anew := want.Size != cur.Size || cur.Owner != "root" && want.Owner == "root" || shutsOut(cur, want)
	off := cur.Active && (anew || !want.Active)
	if off {
		steps = append(steps, swapStepOff)
	}
	mode, owner := cur.Mode, cur.Owner
	if anew {
		if want.Size == "" {
			steps = append(steps, swapStepRemove)
		} else {
			steps = append(steps, swapStepMake)
			mode, owner = "0600", "root"
		}
	}
	if want.Size != "" && (want.Mode != mode || want.Owner != owner) {
		steps = append(steps, swapStepMeta)
	}
	steps = append(steps, swapStepFstab)
	if want.Active && (!cur.Active || off) {
		steps = append(steps, swapStepOn)
	}
	return steps
}

// convergeSwap runs swapSteps on the file at path, with fstab as the step
// that edits /etc/fstab (nil: left alone).
func convergeSwap(c *resource.Ctx, path string, cur, want swapObserved, fstab func() error) error {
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
			if fstab != nil {
				err = fstab()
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
	if err != nil && strings.Contains(resource.Printed(err), "Cannot allocate memory") {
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
	f, _, err := openRegular(path)
	if err != nil {
		return err
	}
	if f == nil {
		return fmt.Errorf("%s does not exist", path)
	}
	defer f.Close()
	if err := f.Chown(uid, -1); err != nil {
		return err
	}
	return f.Chmod(fileMode(mode))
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
	e, err := walkTo(path)
	if err != nil {
		return err
	}
	defer e.Close()
	f, tmp, err := e.temp()
	if err != nil {
		return err
	}
	defer f.Close()
	defer tmp.unlink() // gone once renamed
	btrfs, err := isBtrfs(e.dir)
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
		return fmt.Errorf("allocate %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// By its own path: only root can put another file there.
	if _, err := c.Exec("mkswap", tmp.path); err != nil {
		return err
	}
	return e.rename(tmp)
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
	f, fi, err := openRegular(path)
	if err != nil || f == nil {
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
