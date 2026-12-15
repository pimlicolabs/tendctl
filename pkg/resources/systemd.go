package resources

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pimlicolabs/tend/pkg/resource"
	"github.com/pimlicolabs/tend/pkg/state"
)

// SystemdServiceSpec is a systemd unit, optionally with its unit file.
type SystemdServiceSpec struct {
	Name          string `hcl:"name" json:"name" doc:"Unit name. Without a suffix, \".service\" is added."`
	UnitFile      string `hcl:"unit_file,optional" json:"unit_file,omitempty" doc:"Content of /etc/systemd/system/<unit>. Omit it to manage a unit a package installs."`
	Enabled       *bool  `hcl:"enabled,optional" json:"enabled,omitempty" doc:"Start at boot. Default true."`
	Running       *bool  `hcl:"running,optional" json:"running,omitempty" doc:"Keep it running. Default true."`
	TriggerAction string `hcl:"trigger_action,optional" json:"trigger_action,omitempty" doc:"What a change to a resource in triggers does while it runs: \"restart\" (default) or \"reload\"."`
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

func (unitImpl) ID(s *SystemdServiceSpec) string { return s.Name }

// show reads unit properties.
func show(c *resource.Ctx, unit string) (map[string]string, error) {
	out, err := c.Exec("systemctl", "show", unit, "-p", "LoadState,UnitFileState,ActiveState")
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
	props, err := show(c, s.Name)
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

func (unitImpl) Desired(c *resource.Ctx, s *SystemdServiceSpec) unitObserved {
	o := unitObserved{Enabled: *s.Enabled, Running: *s.Running}
	if s.UnitFile != "" {
		o.UnitSHA256 = sha256Hex([]byte(s.UnitFile))
	}
	return o
}

func (unitImpl) Create(c *resource.Ctx, s *SystemdServiceSpec, existing *unitObserved) (unitData, error) {
	var d unitData
	if existing != nil {
		d.Enabled, d.Running = existing.Enabled, existing.Running
	}
	if s.UnitFile != "" {
		if _, err := os.Stat(s.unitPath()); err == nil {
			b, err := moveToBackup(c, s.unitPath())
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
	if err := writeFile(s.unitPath(), []byte(s.UnitFile), meta{Mode: "0644", Owner: "root", Group: "root"}); err != nil {
		return err
	}
	_, err := c.Exec("systemctl", "daemon-reload")
	return err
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
		if _, err := c.Exec("systemctl", verb, s.Name); err != nil {
			return err
		}
	}
	switch {
	case *s.Running && !cur.Running:
		_, err = c.Exec("systemctl", "start", s.Name)
	case *s.Running && restart:
		_, err = c.Exec("systemctl", "restart", s.Name)
	case !*s.Running && cur.Running:
		_, err = c.Exec("systemctl", "stop", s.Name)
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
	_, err := c.Exec("systemctl", s.TriggerAction, s.Name)
	return err
}

func (unitImpl) Delete(c *resource.Ctx, s *SystemdServiceSpec, own state.Ownership, d unitData) error {
	if own == state.Owned {
		c.Exec("systemctl", "disable", "--now", s.Name)
		if s.UnitFile != "" {
			if err := os.Remove(s.unitPath()); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		if _, err := c.Exec("systemctl", "daemon-reload"); err != nil {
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
		if err := os.Remove(s.unitPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if _, err := c.Exec("systemctl", "daemon-reload"); err != nil {
		return err
	}
	orig := *s
	orig.UnitFile, orig.Enabled, orig.Running = "", &d.Enabled, &d.Running
	return convergeUnit(c, &orig, false)
}
