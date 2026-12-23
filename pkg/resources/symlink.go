package resources

import (
	"fmt"
	"os"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// SymlinkSpec is a symbolic link.
type SymlinkSpec struct {
	Path   string `hcl:"path" json:"path" doc:"Absolute path of the link. Its parent directory must exist. Anything but a symbolic link at the path is an error."`
	Target string `hcl:"target" json:"target" doc:"What the link points to, written into the link as is."`
}

func (s *SymlinkSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	if s.Target == "" {
		return fmt.Errorf("target must not be empty")
	}
	return nil
}

type linkObserved struct {
	Target string `json:"target"`
}

type linkImpl struct{}

// Symlink manages a symbolic link.
var Symlink = resource.Define[SymlinkSpec, linkObserved, placed]("symlink",
	"A symbolic link. Removing it deletes the link.",
	true, linkImpl{})

func (linkImpl) ID(s *SymlinkSpec) string { return s.Path }

func (linkImpl) OwnedFiles(_ *resource.Ctx, s *SymlinkSpec) ([]string, error) {
	return []string{s.Path}, nil
}

func (linkImpl) Redirects() {}

func (linkImpl) Read(c *resource.Ctx, s *SymlinkSpec) (linkObserved, bool, error) {
	e, err := walkTo(s.Path)
	if isGone(err) {
		return linkObserved{}, false, nil
	}
	if err != nil {
		return linkObserved{}, false, err
	}
	defer e.Close()
	fi, err := e.lstat()
	if err != nil || fi == nil {
		return linkObserved{}, false, err
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return linkObserved{}, false, fmt.Errorf("%s exists but is not a symbolic link", s.Path)
	}
	target, err := os.Readlink(e.at())
	return linkObserved{Target: target}, true, named(err, s.Path)
}

func (linkImpl) Desired(c *resource.Ctx, s *SymlinkSpec) (linkObserved, error) {
	return linkObserved{Target: s.Target}, nil
}

func (linkImpl) Create(c *resource.Ctx, s *SymlinkSpec, _ *linkObserved) (placed, error) {
	if err := checkParent(s.Path); err != nil {
		return placed{}, err
	}
	e, err := walkTo(s.Path)
	if err != nil {
		return placed{}, err
	}
	defer e.Close()
	return e.placed(), e.link(s.Path, s.Target)
}

func (linkImpl) Update(c *resource.Ctx, s *SymlinkSpec, _ linkObserved, _ placed) error {
	return link(s.Path, s.Target)
}

// link points path at target, replacing what is there atomically. The
// new link keeps the SELinux label of the link or file it replaces.
func link(path, target string) error {
	e, err := walkTo(path)
	if err != nil {
		return err
	}
	defer e.Close()
	return e.link(path, target)
}

// link is link for the entry, which the config names path.
func (e *entry) link(path, target string) error {
	if err := e.refuseLocked(); err != nil {
		return err
	}
	tmp := e.beside("." + e.name + ".tend-link").at()
	os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return named(err, path)
	}
	if err := copyLinkLabel(e.at(), tmp); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := e.rename(tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (linkImpl) Delete(c *resource.Ctx, s *SymlinkSpec, d placed) error {
	if leftToAnother(c, d.name(s.Path)) {
		return nil
	}
	e, err := d.reach(c, s.Path, "symbolic link", func(m os.FileMode) bool { return m&os.ModeSymlink != 0 })
	if err != nil || e == nil {
		return err
	}
	defer e.Close()
	return e.remove()
}
