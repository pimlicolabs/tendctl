package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// SELinuxBooleanSpec is an SELinux boolean's value.
type SELinuxBooleanSpec struct {
	Name  string `hcl:"name" json:"name" doc:"The boolean, as semanage boolean -l lists it, such as \"httpd_can_network_connect\". An old name the policy renamed, such as \"allow_httpd_anon_write\", is rejected with the new one."`
	Value bool   `hcl:"value" json:"value" doc:"On (true) or off (false), now and at boot."`
}

// booleanName is what policies, semanage and setsebool take as a boolean's
// name: letters, digits and _, with . (a CIL block's boolean) and - after
// the first character. It keeps out what setsebool would read otherwise: a
// leading - (an option), = (an assignment) and blanks.
var booleanName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func (s *SELinuxBooleanSpec) Normalize() error {
	if !booleanName.MatchString(s.Name) {
		return fmt.Errorf("name %q must be an SELinux boolean name, such as \"httpd_can_network_connect\"", s.Name)
	}
	return nil
}

// selinuxBooleanObserved is a boolean's two values.
type selinuxBooleanObserved struct {
	// Value is the kernel's live value.
	Value bool `json:"value"`
	// Persistent is the policy store's value, which the boolean gets at boot.
	Persistent bool `json:"persistent"`
}

type selinuxBooleanData struct {
	// Original is the boolean's live and persistent values before tend set
	// it; nil once tend own has cleared it, when removal leaves the values
	// as they are.
	Original *selinuxBooleanObserved `json:"original,omitempty"`
}

type selinuxBooleanImpl struct{}

// selinuxPolicies is where each SELinux policy keeps its files, such as
// libselinux's list of renamed booleans. Unit tests point it at a
// temporary directory.
var selinuxPolicies = "/etc/selinux"

// SELinuxBoolean sets an SELinux boolean, now and at boot.
var SELinuxBoolean = resource.Define[SELinuxBooleanSpec, selinuxBooleanObserved, selinuxBooleanData]("selinux_boolean",
	"An SELinux boolean, on or off now and at boot (setsebool -P). Needs SELinux enabled, and semanage (policycoreutils-python-utils) installed first; a boolean that a package's policy module defines needs that package in depends_on. Removing it sets the boolean back to the values it had before, now and at boot.",
	false, selinuxBooleanImpl{})

func (selinuxBooleanImpl) ID(s *SELinuxBooleanSpec) string { return s.Name }

// Read observes the boolean through semanage, the one tool that gives the
// value it gets at boot without a local customization. It is absent while
// semanage is missing, as the same apply may install it, and while no
// loaded module defines it, as the same apply may install one.
func (selinuxBooleanImpl) Read(c *resource.Ctx, s *SELinuxBooleanSpec) (selinuxBooleanObserved, bool, error) {
	if err := selinuxEnabled("selinux_boolean"); err != nil {
		return selinuxBooleanObserved{}, false, err
	}
	out, err := semanage(c, "boolean", "--list", "--noheading")
	if err != nil && !errors.Is(err, errSemanageMissing) {
		return selinuxBooleanObserved{}, false, err
	}
	if o, ok := parseSemanageBooleans(out)[s.Name]; ok {
		return o, true, nil
	}
	// Not listed, or semanage is missing: an old name fails the plan either
	// way, as libselinux's list of renamed booleans is a file.
	b, err := os.ReadFile(filepath.Join(selinuxPolicies, selinuxType(), "booleans.subs_dist"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return selinuxBooleanObserved{}, false, err
	}
	if newName, ok := renamedBoolean(string(b), s.Name); ok {
		return selinuxBooleanObserved{}, false, fmt.Errorf("%s is the old name of %s: use %q", s.Name, newName, newName)
	}
	return selinuxBooleanObserved{}, false, nil
}

func (selinuxBooleanImpl) Desired(c *resource.Ctx, s *SELinuxBooleanSpec) (selinuxBooleanObserved, error) {
	return s.desired(), nil
}

func (selinuxBooleanImpl) Create(c *resource.Ctx, s *SELinuxBooleanSpec, existing *selinuxBooleanObserved) (selinuxBooleanData, error) {
	if existing == nil {
		if _, err := exec.LookPath("semanage"); err != nil {
			return selinuxBooleanData{}, errSemanageMissing
		}
		return selinuxBooleanData{}, fmt.Errorf("SELinux boolean %q is not defined: install the package or policy module that defines it first, and list it in depends_on", s.Name)
	}
	// At most one command changes the host, so a failure leaves nothing.
	return selinuxBooleanData{Original: existing}, setBoolean(c, s.Name, *existing, s.desired())
}

// Update converges the boolean. setsebool -P sets the live value too, so
// when only the stored value differs, the kernel's live value is set back
// afterwards: cur shows the desired live value also where ignore_changes
// lists value and a hand change made the kernel's differ, which stays.
func (selinuxBooleanImpl) Update(c *resource.Ctx, s *SELinuxBooleanSpec, cur selinuxBooleanObserved, _ selinuxBooleanData) error {
	want := s.desired()
	if cur.Value == want.Value && cur.Persistent != want.Persistent {
		live, ok, err := liveBoolean(s.Name)
		if err != nil {
			return err
		}
		if ok {
			want.Value = live
		}
	}
	return setBoolean(c, s.Name, cur, want)
}

// Delete sets the boolean back to its original values, whether tend
// adopted it or a module in the same apply defined it. After tend own
// there are none, and the boolean keeps its values. A boolean no module
// defines any more has nothing to restore: libsemanage dropped its
// customization with the module.
//
// setsebool alone restores it. semanage's list only spares a policy
// rebuild when the stored value is already right: without semanage,
// setsebool -P sets the stored value whatever it is. With SELinux
// disabled there is no live value: the stored one is set, offline, and the
// boolean gets it when SELinux runs again.
func (selinuxBooleanImpl) Delete(c *resource.Ctx, s *SELinuxBooleanSpec, _ state.Ownership, d selinuxBooleanData) error {
	if d.Original == nil {
		return nil
	}
	running, err := selinuxRunning()
	if err != nil {
		return err
	}
	want := *d.Original
	var cur selinuxBooleanObserved
	out, err := semanage(c, "boolean", "--list", "--noheading")
	switch {
	case err == nil:
		var ok bool
		if cur, ok = parseSemanageBooleans(out)[s.Name]; !ok {
			return nil
		}
	case errors.Is(err, errSemanageMissing):
		// The kernel tells whether a module still defines it. The stored
		// value is unknown: taken as differing, so setsebool -P sets it.
		if running {
			if _, ok, err := liveBoolean(s.Name); err != nil || !ok {
				return err
			}
		}
		cur.Persistent = !want.Persistent
	default:
		return err
	}
	if !running {
		// No live value to set: the stored one is what the boolean gets.
		cur.Value, want.Value = cur.Persistent, want.Persistent
	}
	return setBoolean(c, s.Name, cur, want)
}

// desired is the boolean set to value, now and at boot.
func (s *SELinuxBooleanSpec) desired() selinuxBooleanObserved {
	return selinuxBooleanObserved{Value: s.Value, Persistent: s.Value}
}

// setBoolean gives a boolean the values in want, from cur. setsebool -P
// sets both, and rebuilds the policy (20 s on EL8), so it runs only when
// the persistent value differs; a live value alone takes setsebool.
func setBoolean(c *resource.Ctx, name string, cur, want selinuxBooleanObserved) error {
	for _, args := range booleanCommands(name, cur, want) {
		c.Logf("setsebool %s", strings.Join(args, " "))
		if _, err := c.Exec("setsebool", args...); err != nil {
			return err
		}
	}
	return nil
}

// booleanCommands are the setsebool arguments that take a boolean from cur
// to want: -P when the persistent value differs, which sets the live value
// too, then the live value alone if it still differs.
func booleanCommands(name string, cur, want selinuxBooleanObserved) [][]string {
	var cmds [][]string
	if cur.Persistent != want.Persistent {
		cmds = append(cmds, []string{"-P", name, onOff(want.Persistent)})
		cur.Value = want.Persistent
	}
	if cur.Value != want.Value {
		cmds = append(cmds, []string{name, onOff(want.Value)})
	}
	return cmds
}

func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

// semanageBoolean is a line of semanage boolean --list: the name, then
// (live, at boot) as seobject prints them, "%-30s (%-5s,%5s)  %s". Names of
// 30 characters or more push the parenthesis right, so it is read by
// fields.
var semanageBoolean = regexp.MustCompile(`^(\S+)\s+\((on|off)\s*,\s*(on|off)\)`)

// parseSemanageBooleans reads semanage boolean --list --noheading. Other
// lines, such as Python's warnings, are skipped.
func parseSemanageBooleans(out string) map[string]selinuxBooleanObserved {
	m := map[string]selinuxBooleanObserved{}
	for _, line := range strings.Split(out, "\n") {
		if f := semanageBoolean.FindStringSubmatch(line); f != nil {
			m[f[1]] = selinuxBooleanObserved{Value: f[2] == "on", Persistent: f[3] == "on"}
		}
	}
	return m
}

// renamedBoolean finds name in booleans.subs_dist, whose lines map an old
// name to the policy's new one, "old new", as libselinux reads it: blanks
// around the names, # comments, and lines without a new name skipped; the
// first match wins.
func renamedBoolean(subs, name string) (string, bool) {
	for _, line := range strings.Split(subs, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == name && !strings.HasPrefix(f[0], "#") {
			return f[1], true
		}
	}
	return "", false
}

// liveBoolean is a boolean's value in the running kernel, as getsebool
// reads it: <selinuxFS>/booleans/<name> holds the active value, then the
// pending one. ok is false when the loaded policy does not define it.
func liveBoolean(name string) (value, ok bool, err error) {
	path := filepath.Join(selinuxFS, "booleans", name)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	switch f := strings.Fields(string(b)); {
	case len(f) == 2 && f[0] == "1":
		return true, true, nil
	case len(f) == 2 && f[0] == "0":
		return false, true, nil
	}
	return false, false, fmt.Errorf("unexpected %q in %s", b, path)
}
