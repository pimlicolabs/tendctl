package resources

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// SymlinkSpec is a symbolic link.
type SymlinkSpec struct {
	Path   string `hcl:"path" json:"path" doc:"Absolute path of the link. Its parent directory must exist."`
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
	// Target is empty when something other than a symlink is at the path.
	Target string `json:"target"`
}

type linkData struct {
	// Backup holds what was at the path when it was not a symlink.
	Backup string `json:"backup,omitempty"`
	// Target is the original target when an existing symlink was adopted.
	Target string `json:"target,omitempty"`
}

type linkImpl struct{}

// Symlink manages a symbolic link.
var Symlink = resource.Define[SymlinkSpec, linkObserved, linkData]("symlink",
	"A symbolic link. Removing it deletes the link, or restores what was at the path before tend managed it.",
	true, linkImpl{})

func (linkImpl) ID(s *SymlinkSpec) string { return s.Path }

func (linkImpl) Read(c *resource.Ctx, s *SymlinkSpec) (linkObserved, bool, error) {
	fi, err := lstat(s.Path)
	if err != nil || fi == nil {
		return linkObserved{}, false, err
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return linkObserved{}, true, nil
	}
	target, err := os.Readlink(s.Path)
	return linkObserved{Target: target}, true, err
}

func (linkImpl) Desired(c *resource.Ctx, s *SymlinkSpec) (linkObserved, error) {
	return linkObserved{Target: s.Target}, nil
}

func (linkImpl) Create(c *resource.Ctx, s *SymlinkSpec, existing *linkObserved) (linkData, error) {
	var d linkData
	if err := checkParent(s.Path); err != nil {
		return d, err
	}
	if existing != nil {
		if existing.Target != "" {
			d.Target = existing.Target
		} else {
			b, err := moveToBackup(c, s.Path, s.Path)
			if err != nil {
				return d, err
			}
			d.Backup = b
		}
	}
	return d, link(s.Path, s.Target)
}

func (linkImpl) Update(c *resource.Ctx, s *SymlinkSpec, _ linkObserved, _ linkData) error {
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

func (linkImpl) Delete(c *resource.Ctx, s *SymlinkSpec, d linkData) error {
	own := state.Owned // TODO(ownership): remove
	switch {
	case own == state.Adopted && d.Backup != "":
		return restoreBackup(d.Backup, s.Path)
	case own == state.Adopted && d.Target != "":
		return link(s.Path, d.Target)
	}
	return removeFile(s.Path)
}
