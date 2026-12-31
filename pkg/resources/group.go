package resources

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// GroupSpec is a group.
type GroupSpec struct {
	Name   string `hcl:"name" json:"name" plural:"names,gid" doc:"Group name."`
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

type groupImpl struct{}

// Group manages a group.
var Group = resource.Define[GroupSpec, groupObserved, struct{}]("group",
	"A group. Users join it through the user type's groups; a user of its name takes it as its primary group, must refer to it (name = group.<name>.name) or list it in depends_on, and leaves it in place when removed. Removing it deletes the group (files keep its gid); it fails while the group is some user's primary group, or is sudo, wheel or admin and the user tend connects as is in it.",
	false, groupImpl{})

// DeleteUnused: groupdel refuses a user's primary group.
func (groupImpl) DeleteUnused() {}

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

func (groupImpl) Create(c *resource.Ctx, s *GroupSpec, existing *groupObserved) (struct{}, error) {
	// What a removal of the user of the group's name left undone: groupadd
	// alone would give the group another gid than its files have.
	made, err := putGroupBack(c, s.Name, s.GID)
	if err != nil || made {
		return struct{}{}, err
	}
	if existing != nil {
		return struct{}{}, groupImpl{}.Update(c, s, *existing, struct{}{})
	}
	// A failed groupadd creates nothing.
	_, err = c.Exec("groupadd", groupaddArgs(s)...)
	return struct{}{}, err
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

// Update renumbers the group: gid is the only attribute that can differ.
// Members stay, and so does the primary gid of its users, which groupmod
// moves along; files keep the old number.
func (groupImpl) Update(c *resource.Ctx, s *GroupSpec, current groupObserved, _ struct{}) error {
	if s.GID == nil || current.GID != nil && *current.GID == *s.GID {
		return nil
	}
	_, err := c.Exec("groupmod", "--gid", strconv.Itoa(*s.GID), s.Name)
	return err
}

func (groupImpl) Delete(c *resource.Ctx, s *GroupSpec, _ struct{}) error {
	f, ok, err := getentEntry(c, "group", s.Name, 4)
	if err != nil || !ok {
		return err // already gone, by hand or with a user of its name
	}
	if err := refuseAdminGroup(s.Name, strings.Split(f[3], ","), loginUser()); err != nil {
		return err
	}
	// groupdel fails (exit 8) while the group is a user's primary group,
	// naming the user; there is no force, which would leave the user with
	// a gid that has no group.
	_, err = c.Exec("groupdel", s.Name)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 6 {
		return nil // gone from /etc/group, though a cache still had it
	}
	return err
}

// refuseAdminGroup fails when the group is one through which login, the user
// tend connects as, can become root by the supported distributions' sudoers
// (admin is Ubuntu's): without it, tend could not run on the host again.
func refuseAdminGroup(name string, members []string, login string) error {
	if slices.Contains([]string{"sudo", "wheel", "admin"}, name) && login != "root" && slices.Contains(members, login) {
		return fmt.Errorf("deleting the group %s could leave %s, the user tend connects as, without sudo: take %s out of it first, or forget the group (on_remove = \"forget\")", name, login, login)
	}
	return nil
}
