package resources

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// GroupSpec is a group.
type GroupSpec struct {
	Name   string `hcl:"name" json:"name" doc:"Group name."`
	GID    *int   `hcl:"gid,optional" json:"gid,omitempty" doc:"Group ID. Omit it to let the system pick a free one for a new group, and to leave an existing group's alone. Changing it renumbers the group and the users whose primary group it is, but not files: they keep the old number."`
	System bool   `hcl:"system,optional" json:"system,omitempty" doc:"Create a system group, numbered from the system range. Only used when tend creates the group and gid is unset."`
}

// maxGID is the highest gid groupadd takes: 4294967295 is (gid_t)-1.
const maxGID = 4294967294

func (s *GroupSpec) Normalize() error {
	if err := checkAccountName("group", s.Name); err != nil {
		return err
	}
	if s.GID != nil && (*s.GID < 0 || int64(*s.GID) > maxGID) {
		return fmt.Errorf("gid %d must be from 0 to %d", *s.GID, maxGID)
	}
	return nil
}

// groupObserved holds the attributes the spec manages: only the group's
// existence when gid is unset. Members are the user type's groups.
type groupObserved struct {
	// GID is set when the spec manages it.
	GID *int `json:"gid,omitempty"`
}

type groupData struct {
	// GID is an adopted group's gid when tend took it on, recorded whether
	// or not the spec managed gid then. Unset for a group tend created.
	GID *int `json:"gid,omitempty"`
}

type groupImpl struct{}

// Group manages a group.
var Group = resource.Define[GroupSpec, groupObserved, groupData]("group",
	"A group. Users join it through the user type's groups; a user of its name takes it as its primary group, must refer to it (name = group.<name>.name) or list it in depends_on, and leaves it in place when removed. Removing a group tend created deletes it (files keep its gid), and fails while it is some user's primary group; removing an adopted group restores its gid.",
	false, groupImpl{})

func (groupImpl) ID(s *GroupSpec) string { return s.Name }

func (groupImpl) Read(c *resource.Ctx, s *GroupSpec) (groupObserved, bool, error) {
	gid, ok, err := groupGID(c, s.Name)
	if err != nil || !ok {
		return groupObserved{}, ok, err
	}
	return managedGroup(s, gid), true, nil
}

// groupGID reads a group's gid through NSS, as user reads accounts, so
// both see one database.
func groupGID(c *resource.Ctx, name string) (gid int, exists bool, err error) {
	f, ok, err := getentEntry(c, "group", name, 4)
	if err != nil || !ok {
		return 0, false, err
	}
	if gid, err = parseID(f[2]); err != nil {
		return 0, false, fmt.Errorf("group entry of %s: %w", name, err)
	}
	return gid, true, nil
}

// managedGroup keeps the attributes the spec sets.
func managedGroup(s *GroupSpec, gid int) groupObserved {
	if s.GID == nil {
		return groupObserved{}
	}
	return groupObserved{GID: &gid}
}

func (groupImpl) Desired(c *resource.Ctx, s *GroupSpec) (groupObserved, error) {
	return groupObserved{GID: s.GID}, nil
}

func (groupImpl) Create(c *resource.Ctx, s *GroupSpec, existing *groupObserved) (groupData, error) {
	if existing == nil {
		// A failed groupadd creates nothing.
		_, err := c.Exec("groupadd", groupaddArgs(s)...)
		return groupData{}, err
	}
	// existing holds the gid only when the spec manages it; the original
	// is recorded either way, so a gid the spec manages from a later apply
	// on is restored too.
	gid, ok, err := groupGID(c, s.Name)
	if err != nil {
		return groupData{}, err
	}
	if !ok {
		return groupData{}, fmt.Errorf("group %s disappeared during apply", s.Name)
	}
	if s.GID != nil && *s.GID != gid {
		if err := groupmod(c, s.Name, *s.GID); err != nil {
			return groupData{}, err
		}
	}
	return groupData{GID: &gid}, nil
}

// groupaddArgs are groupadd's arguments for a new group. Commands run
// without a shell, and Normalize keeps a name from being taken for an
// option.
func groupaddArgs(s *GroupSpec) []string {
	var args []string
	if s.System {
		args = append(args, "--system")
	}
	if s.GID != nil {
		args = append(args, "--gid", strconv.Itoa(*s.GID))
	}
	return append(args, s.Name)
}

// groupmod renumbers a group. Members stay, and so does the primary gid of
// its users, which groupmod moves along; files keep the old number.
func groupmod(c *resource.Ctx, name string, gid int) error {
	_, err := c.Exec("groupmod", "--gid", strconv.Itoa(gid), name)
	return err
}

func (groupImpl) Update(c *resource.Ctx, s *GroupSpec, _ groupObserved, _ groupData) error {
	if s.GID == nil {
		return nil // gid is the only attribute that can differ
	}
	return groupmod(c, s.Name, *s.GID)
}

func (groupImpl) Delete(c *resource.Ctx, s *GroupSpec, d groupData) error {
	own := state.Owned // TODO(ownership): remove
	if own == state.Adopted {
		return restoreGroup(c, s, d)
	}
	// groupdel fails (exit 8) while the group is a user's primary group,
	// naming the user; there is no force, which would leave the user with
	// a gid that has no group.
	_, err := c.Exec("groupdel", s.Name)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 6 {
		return nil // already gone, by hand or with a user of its name
	}
	return err
}

// restoreGroup puts back an adopted group's gid, when the last applied spec
// managed gid and it differs now. A group gone meanwhile stays gone: D
// holds only its gid.
func restoreGroup(c *resource.Ctx, s *GroupSpec, d groupData) error {
	if s.GID == nil || d.GID == nil {
		return nil // a gid tend never managed is never reset
	}
	gid, ok, err := groupGID(c, s.Name)
	if err != nil || !ok || gid == *d.GID {
		return err
	}
	out, err := c.Exec("groupmod", "--gid", strconv.Itoa(*d.GID), s.Name)
	if err != nil {
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("cannot restore gid %d of group %s: %s; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", *d.GID, s.Name, msg)
	}
	return nil
}
