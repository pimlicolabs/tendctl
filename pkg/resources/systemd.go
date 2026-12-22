package resources

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// SystemdServiceSpec is a systemd unit, optionally with its unit file.
type SystemdServiceSpec struct {
	Name          string `hcl:"name" json:"name" doc:"Unit name. Without a suffix, \".service\" is added."`
	UnitFile      string `hcl:"unit_file,optional" json:"unit_file,omitempty" doc:"Content of /etc/systemd/system/<unit>. Omit it to manage only the state of a unit that something else provides, such as a package. Taken out of the config, it leaves the file in place until the resource is removed."`
	Enabled       *bool  `hcl:"enabled,optional" json:"enabled,omitempty" doc:"Start at boot. Default true."`
	Running       *bool  `hcl:"running,optional" json:"running,omitempty" doc:"Keep it running. Default true."`
	TriggerAction string `hcl:"trigger_action,optional" json:"trigger_action,omitempty" doc:"What a change to a resource in triggers does while it runs: \"restart\" (default) or \"reload\"."`
	User          string `hcl:"user,optional" json:"user,omitempty" doc:"Manage the unit in this user's service manager (systemctl --user) instead of the system's. The user needs lingering enabled. Cannot be combined with unit_file."`
}

func (s *SystemdServiceSpec) Normalize() error {
	if s.Name == "" || strings.ContainsAny(s.Name, "/ ") {
		return fmt.Errorf("name %q must be a unit name, such as \"caddy\"", s.Name)
	}
	if !strings.Contains(s.Name, ".") {
		s.Name += ".service"
	}
	t := true
	if s.Enabled == nil {
		s.Enabled = &t
	}
	if s.Running == nil {
		s.Running = &t
	}
	if s.User != "" {
		if err := checkAccountName("user", s.User); err != nil {
			return err
		}
	}
	if s.User != "" && s.UnitFile != "" {
		return errors.New("unit_file cannot be combined with user: install user units with the tool that ships them, or a file resource")
	}
	switch s.TriggerAction {
	case "":
		s.TriggerAction = "restart"
	case "restart", "reload":
	default:
		return fmt.Errorf("trigger_action must be \"restart\" or \"reload\"")
	}
	return nil
}

// unitDir holds the unit files tend writes. Unit tests point it elsewhere.
var unitDir = "/etc/systemd/system"

func (s *SystemdServiceSpec) unitPath() string { return filepath.Join(unitDir, s.Name) }

type unitObserved struct {
	// UnitSHA256 is set when the spec manages the unit file.
	UnitSHA256 string `json:"unit_sha256,omitempty"`
	Enabled    bool   `json:"enabled"`
	Running    bool   `json:"running"`
}

type unitData struct {
	// HadFile is set when something was at the unit file's path before tend
	// managed the unit. Otherwise a file there with tend's mark is one tend
	// wrote for this resource, also when unit_file left the spec since.
	HadFile bool `json:"had_file,omitempty"`
}

type unitImpl struct{}

// SystemdService manages a systemd unit.
var SystemdService = resource.Define[SystemdServiceSpec, unitObserved, unitData]("systemd_service",
	"A systemd unit: its unit file, whether it starts at boot and whether it runs. Removing it stops, disables and deletes a unit with unit_file, and leaves one without it as it is.",
	false, unitImpl{})

// Setting: without a unit file only the unit's state is managed. Whoever
// provides the unit, such as a package, decides whether it is there.
func (unitImpl) Setting(c *resource.Ctx, s *SystemdServiceSpec) bool { return s.UnitFile == "" }

func (unitImpl) ID(s *SystemdServiceSpec) string {
	if s.User != "" {
		return s.Name + " (user " + s.User + ")"
	}
	return s.Name
}

// systemctl runs systemctl against the unit's service manager: the system's,
// or the user's, as the user, through their runtime directory. (systemctl
// --machine=<user>@.host would need systemd 248; EL8 has 239.)
func (s *SystemdServiceSpec) systemctl(c *resource.Ctx, args ...string) (string, error) {
	if s.User == "" {
		return c.Exec("systemctl", args...)
	}
	u, err := user.Lookup(s.User)
	if err != nil {
		return "", err
	}
	return c.Run(resource.Command{
		Name: "systemctl",
		Args: append([]string{"--user"}, args...),
		Env:  []string{"XDG_RUNTIME_DIR=/run/user/" + u.Uid},
		User: s.User,
	})
}

// show reads unit properties.
func show(c *resource.Ctx, s *SystemdServiceSpec) (map[string]string, error) {
	out, err := s.systemctl(c, "show", s.Name, "-p", "LoadState,UnitFileState,ActiveState")
	if err != nil {
		return nil, err
	}
	props := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			props[k] = v
		}
	}
	return props, nil
}

// ManagedPaths keeps the unit file a purging directory would otherwise
// delete.
func (unitImpl) ManagedPaths(c *resource.Ctx, s *SystemdServiceSpec) ([]string, error) {
	if s.UnitFile == "" {
		return nil, nil
	}
	return []string{s.unitPath()}, nil
}

func (unitImpl) Read(c *resource.Ctx, s *SystemdServiceSpec) (unitObserved, bool, error) {
	var o unitObserved
	fileExists := false
	if s.UnitFile != "" {
		sum, err := sha256File(s.unitPath())
		switch {
		case err == nil:
			o.UnitSHA256, fileExists = sum, true
		case !errors.Is(err, os.ErrNotExist):
			return o, false, err
		}
	}
	// A user's unit cannot exist before the user does. Once the user
	// exists, reading it needs their service manager running: lingering.
	if s.User != "" {
		if _, err := user.Lookup(s.User); resource.UserMissing(err) {
			return o, false, nil
		} else if err != nil {
			return o, false, err
		}
	}
	props, err := show(c, s)
	if err != nil {
		return o, false, err
	}
	if props["LoadState"] == "not-found" && !fileExists {
		return o, false, nil
	}
	o.Enabled = props["UnitFileState"] == "enabled"
	o.Running = props["ActiveState"] == "active" || props["ActiveState"] == "reloading"
	return o, true, nil
}

func (unitImpl) Desired(c *resource.Ctx, s *SystemdServiceSpec) (unitObserved, error) {
	o := unitObserved{Enabled: *s.Enabled, Running: *s.Running}
	if s.UnitFile != "" {
		o.UnitSHA256 = sha256Hex([]byte(s.UnitFile))
	}
	return o, nil
}

func (unitImpl) Create(c *resource.Ctx, s *SystemdServiceSpec, existing *unitObserved) (unitData, error) {
	fi, err := lstat(s.unitPath())
	if err != nil {
		return unitData{}, err
	}
	var cur unitObserved
	if existing != nil {
		cur = *existing
	}
	if err := applyUnit(c, s, cur); err != nil {
		// A new unit that does not start goes again: left behind, the next
		// apply would adopt it as someone else's.
		if s.UnitFile != "" && existing == nil {
			err = errors.Join(err, deleteUnit(c, s, false))
		}
		return unitData{}, err
	}
	return unitData{HadFile: fi != nil}, nil
}

// applyUnit writes the unit file when it differs from cur, and sets the
// unit's state. A running unit whose file changed is restarted.
func applyUnit(c *resource.Ctx, s *SystemdServiceSpec, cur unitObserved) error {
	changed := s.UnitFile != "" && cur.UnitSHA256 != sha256Hex([]byte(s.UnitFile))
	if changed {
		if err := writeUnit(c, s); err != nil {
			return err
		}
	}
	return convergeUnit(c, s, changed)
}

// writeUnit writes the unit file, marked as tend's when it is new, and makes
// systemd read it.
func writeUnit(c *resource.Ctx, s *SystemdServiceSpec) error {
	fi, err := lstat(s.unitPath())
	if err != nil {
		return err
	}
	if err := writeFile(s.unitPath(), []byte(s.UnitFile), meta{Mode: "0644", Owner: "root", Group: "root"}, nil, ""); err != nil {
		return err
	}
	if fi == nil {
		f, err := os.Open(s.unitPath())
		if err != nil {
			return err
		}
		defer f.Close()
		if err := markCreated(f); err != nil {
			return err
		}
	}
	return daemonReload(c)
}

// convergeUnit sets whether the unit starts at boot and runs. restart restarts
// a running unit, for a changed unit file.
func convergeUnit(c *resource.Ctx, s *SystemdServiceSpec, restart bool) error {
	cur, _, err := unitImpl{}.Read(c, s)
	if err != nil {
		return err
	}
	if *s.Enabled != cur.Enabled {
		verb := map[bool]string{true: "enable", false: "disable"}[*s.Enabled]
		if _, err := s.systemctl(c, verb, s.Name); err != nil {
			return err
		}
	}
	switch {
	case *s.Running && !cur.Running:
		_, err = s.systemctl(c, "start", s.Name)
	case *s.Running && restart:
		_, err = s.systemctl(c, "restart", s.Name)
	case !*s.Running && cur.Running:
		_, err = s.systemctl(c, "stop", s.Name)
	}
	return err
}

func (unitImpl) Update(c *resource.Ctx, s *SystemdServiceSpec, cur unitObserved, _ unitData) error {
	return applyUnit(c, s, cur)
}

func (unitImpl) Trigger(c *resource.Ctx, s *SystemdServiceSpec) error {
	if !*s.Running {
		return nil
	}
	_, err := s.systemctl(c, s.TriggerAction, s.Name)
	return err
}

// Delete stops, disables and deletes the unit. Without unit_file it leaves
// the unit as it is, unless tend wrote its file while unit_file was set: that
// file goes, and a unit the file hid, such as a package's, takes over the
// state.
func (unitImpl) Delete(c *resource.Ctx, s *SystemdServiceSpec, d unitData) error {
	if s.UnitFile != "" {
		return deleteUnit(c, s, staying(c, s.unitPath()))
	}
	if wrote, err := s.wroteUnit(c, d); err != nil || !wrote {
		return err
	}
	if err := deleteUnit(c, s, false); err != nil {
		return err
	}
	if _, exists, err := (unitImpl{}).Read(c, s); err != nil || !exists {
		return err
	}
	return convergeUnit(c, s, false)
}

// wroteUnit reports whether the unit's file is one tend wrote for this
// resource and no other resource, such as a file, has taken over.
func (s *SystemdServiceSpec) wroteUnit(c *resource.Ctx, d unitData) (bool, error) {
	if s.User != "" || d.HadFile || c.Managed[s.unitPath()] {
		return false, nil
	}
	if fi, err := lstat(s.unitPath()); err != nil || fi == nil {
		return false, err
	}
	return createdByTend(s.unitPath())
}

// deleteUnit stops and disables the unit and deletes its file, unless
// keepFile is set: another resource in the config manages that file.
func deleteUnit(c *resource.Ctx, s *SystemdServiceSpec, keepFile bool) error {
	s.systemctl(c, "disable", "--now", s.Name)
	if keepFile {
		return nil
	}
	if err := removeFile(s.unitPath()); err != nil {
		return err
	}
	if err := daemonReload(c); err != nil {
		return err
	}
	c.Exec("systemctl", "reset-failed", s.Name)
	return nil
}

// systemdRunDir is the directory systemd makes when it boots the host,
// which sd_booted(3) checks. Unit tests point it elsewhere.
var systemdRunDir = "/run/systemd/system"

// systemdBooted reports whether systemd runs this host, as sd_booted(3)
// decides: /run/systemd/system is a directory. Containers without
// systemd have none, so types that tell a daemon about the files they
// wrote skip it there.
func systemdBooted() bool {
	fi, err := os.Stat(systemdRunDir)
	return err == nil && fi.IsDir()
}

// daemonReload makes systemd read unit files and /etc/fstab again, so the
// units it generates match them. Without systemd (containers) it does
// nothing: the next systemctl call that needs systemd fails with its own
// message.
func daemonReload(c *resource.Ctx) error {
	if !systemdBooted() {
		return nil
	}
	_, err := c.Exec("systemctl", "daemon-reload")
	return err
}

// stopRunning stops unit when it runs, and does nothing otherwise. It makes
// a daemon that caches a file tend wrote read it again: the next request,
// a command or a D-Bus call, starts it, and it reads the file then. A
// stop, not a restart: restarts count against systemd's start limit (5 in
// 10 s), which a few changes in a row reach, and a restarted daemon runs
// on for its idle timeout, so the next change restarts it again; and
// before systemd 255 try-restart fails on a masked unit, while stop works
// on one. Callers check systemdBooted first.
func stopRunning(c *resource.Ctx, unit string) error {
	if _, err := c.Exec("systemctl", "is-active", "--quiet", unit); err != nil {
		return nil
	}
	_, err := c.Exec("systemctl", "stop", unit)
	return err
}
