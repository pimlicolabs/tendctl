package resources

import (
	"fmt"
	"os"
	"path/filepath"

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
var Symlink = resource.Define[SymlinkSpec, linkObserved, struct{}]("symlink",
	"A symbolic link. Removing it deletes the link.",
	true, linkImpl{})

func (linkImpl) ID(s *SymlinkSpec) string { return s.Path }

func (linkImpl) OwnedFiles(_ *resource.Ctx, s *SymlinkSpec) ([]string, error) {
	return []string{s.Path}, nil
}

func (linkImpl) Read(c *resource.Ctx, s *SymlinkSpec) (linkObserved, bool, error) {
	fi, err := lstat(s.Path)
	if err != nil || fi == nil {
		return linkObserved{}, false, err
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return linkObserved{}, false, fmt.Errorf("%s exists but is not a symbolic link", s.Path)
	}
	target, err := os.Readlink(s.Path)
	return linkObserved{Target: target}, true, err
}

func (linkImpl) Desired(c *resource.Ctx, s *SymlinkSpec) (linkObserved, error) {
	return linkObserved{Target: s.Target}, nil
}

func (linkImpl) Create(c *resource.Ctx, s *SymlinkSpec, _ *linkObserved) (struct{}, error) {
	var none struct{}
	if err := checkParent(s.Path); err != nil {
		return none, err
	}
	return none, link(s.Path, s.Target)
}

func (linkImpl) Update(c *resource.Ctx, s *SymlinkSpec, _ linkObserved, _ struct{}) error {
	return link(s.Path, s.Target)
}

// link points path at target, replacing what is there atomically. The
// new link keeps the SELinux label of the link or file it replaces.
func link(path, target string) error {
	if err := refuseLockedEntry(path); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tend-link")
	os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := copyLinkLabel(path, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (linkImpl) Delete(c *resource.Ctx, s *SymlinkSpec, _ struct{}) error {
	if leftToAnother(c, s.Path) {
		return nil
	}
	there, err := isStill(c, s.Path, "symbolic link", func(m os.FileMode) bool { return m&os.ModeSymlink != 0 })
	if err != nil || !there {
		return err
	}
	return removeFile(s.Path)
}
