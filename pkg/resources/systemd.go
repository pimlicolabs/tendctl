package resources

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// SystemdServiceSpec is a systemd unit, optionally with its unit file.
type SystemdServiceSpec struct {
	Name          string `hcl:"name" json:"name" doc:"Unit name. Without a suffix, \".service\" is added."`
	UnitFile      string `hcl:"unit_file,optional" json:"unit_file,omitempty" doc:"Content of /etc/systemd/system/<unit>. Omit it to manage a unit a package installs."`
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

func (s *SystemdServiceSpec) unitPath() string {
	return filepath.Join("/etc/systemd/system", s.Name)
}

type unitObserved struct {
	// UnitSHA256 is set when the spec manages the unit file.
	UnitSHA256 string `json:"unit_sha256,omitempty"`
	Enabled    bool   `json:"enabled"`
	Running    bool   `json:"running"`
}

type unitData struct {
	// Backup holds an adopted unit file that tend replaced.
	Backup string `json:"backup,omitempty"`
	// WroteFile is set when tend created the unit file.
	WroteFile bool `json:"wrote_file,omitempty"`
	// The adopted unit's state, restored when it is removed.
	Enabled bool `json:"enabled,omitempty"`
	Running bool `json:"running,omitempty"`
}

type unitImpl struct{}

// SystemdService manages a systemd unit.
var SystemdService = resource.Define[SystemdServiceSpec, unitObserved, unitData]("systemd_service",
	"A systemd unit: its unit file, whether it starts at boot and whether it runs. Removing a unit tend created stops, disables and deletes it; removing an adopted unit restores its unit file and state.",
	false, unitImpl{})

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
	var d unitData
	if existing != nil {
		d.Enabled, d.Running = existing.Enabled, existing.Running
	}
	if s.UnitFile != "" {
		if _, err := os.Stat(s.unitPath()); err == nil {
			b, err := moveToBackup(c, s.unitPath(), s.unitPath())
			if err != nil {
				return d, err
			}
			d.Backup = b
		} else {
			d.WroteFile = true
		}
		if err := writeUnit(c, s); err != nil {
			return d, err
		}
	}
	return d, convergeUnit(c, s, false)
}

func writeUnit(c *resource.Ctx, s *SystemdServiceSpec) error {
	if err := writeFile(s.unitPath(), []byte(s.UnitFile), meta{Mode: "0644", Owner: "root", Group: "root"}, nil, ""); err != nil {
		return err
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
	changedFile := s.UnitFile != "" && cur.UnitSHA256 != sha256Hex([]byte(s.UnitFile))
	if changedFile {
		if err := writeUnit(c, s); err != nil {
			return err
		}
	}
	return convergeUnit(c, s, changedFile)
}

func (unitImpl) Trigger(c *resource.Ctx, s *SystemdServiceSpec) error {
	if !*s.Running {
		return nil
	}
	_, err := s.systemctl(c, s.TriggerAction, s.Name)
	return err
}

func (unitImpl) Delete(c *resource.Ctx, s *SystemdServiceSpec, d unitData) error {
	own := state.Owned // TODO(ownership): remove
	if own == state.Owned {
		s.systemctl(c, "disable", "--now", s.Name)
		if s.UnitFile == "" {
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
	// Adopted: put back the unit file and the state it had.
	switch {
	case d.Backup != "":
		if err := restoreBackup(d.Backup, s.unitPath()); err != nil {
			return err
		}
	case d.WroteFile:
		if err := removeFile(s.unitPath()); err != nil {
			return err
		}
	}
	if d.Backup != "" || d.WroteFile {
		if err := daemonReload(c); err != nil {
			return err
		}
	}
	orig := *s
	orig.UnitFile, orig.Enabled, orig.Running = "", &d.Enabled, &d.Running
	return convergeUnit(c, &orig, false)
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
