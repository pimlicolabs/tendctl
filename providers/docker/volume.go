package main

import (
	"fmt"
	"maps"
	"os"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

type volumeSpec struct {
	Name    string            `hcl:"name" json:"name" doc:"The volume's name. Another name is another volume: tend creates that one, empty, and removes this one."`
	Driver  string            `hcl:"driver,optional" json:"driver,omitempty" doc:"The volume driver. Default \"local\"."`
	Options map[string]string `hcl:"options,optional" json:"options,omitempty" doc:"Options of the driver, such as type, device and o for a \"local\" volume on NFS. Plans show them and state keeps them: keep secrets out."`
	Labels  map[string]string `hcl:"labels,optional" json:"labels" doc:"The volume's labels. Omit it to leave those of an existing volume alone."`
}

func (s *volumeSpec) Normalize() error {
	if s.Driver == "" {
		s.Driver = "local"
	}
	return checkName("name", s.Name)
}

type volumeObserved struct {
	Driver  string            `json:"driver"`
	Options map[string]string `json:"options,omitempty"`
	Labels  map[string]string `json:"labels,omitzero"`
}

type volume struct{}

// Volume is the docker_volume type.
var Volume = resource.Define[volumeSpec, volumeObserved, struct{}](
	"docker_volume",
	"A named volume of the host's Docker Engine. Docker cannot change a volume, so the plan fails when one that is there has another driver, other options or other labels. Removing a volume that holds data needs an on_remove, which says whether to delete it.",
	false,
	volume{},
)

func (volume) DeleteLast() {}

func (volume) ID(s *volumeSpec) string { return s.Name }

func (volume) Read(c *resource.Ctx, s *volumeSpec) (volumeObserved, bool, error) {
	var info struct {
		Driver          string
		Options, Labels map[string]string
	}
	exists, err := find(c, "volume", s.Name, &info)
	o := volumeObserved{Driver: info.Driver, Options: info.Options}
	if s.Labels != nil {
		if o.Labels = info.Labels; o.Labels == nil {
			o.Labels = map[string]string{}
		}
	}
	return o, exists, err
}

func (t volume) Desired(c *resource.Ctx, s *volumeSpec) (volumeObserved, error) {
	want := volumeObserved{s.Driver, s.Options, s.Labels}
	live, exists, err := t.Read(c, s)
	if err == nil && exists && !(live.Driver == want.Driver && maps.Equal(live.Options, want.Options) && maps.Equal(live.Labels, want.Labels)) {
		err = unchangeable(c, s.Name, live)
	}
	return want, err
}

// unchangeable is the error for a volume that is there with other settings.
func unchangeable(c *resource.Ctx, name string, live volumeObserved) error {
	return fmt.Errorf("the volume %s has the driver %s, options %v and labels %v, and Docker cannot change a volume: set driver, options and labels to those, or use another name", name, live.Driver, c.Shown(fmt.Sprint(pairs(live.Options))), c.Shown(fmt.Sprint(pairs(live.Labels))))
}

func (t volume) Create(c *resource.Ctx, s *volumeSpec, existing *volumeObserved) (struct{}, error) {
	if existing != nil {
		_, err := t.Desired(c, s)
		return struct{}{}, err
	}
	args := []string{"volume", "create", "--driver=" + s.Driver}
	args = flags(args, "--opt", pairs(s.Options)...)
	args = flags(args, "--label", pairs(s.Labels)...)
	_, err := docker(c, append(args, s.Name)...)
	return struct{}{}, err
}

// Update has nothing to do: Desired refuses what differs.
func (t volume) Update(c *resource.Ctx, s *volumeSpec, _ volumeObserved, _ struct{}) error {
	_, err := t.Desired(c, s)
	return err
}

func (volume) Delete(c *resource.Ctx, s *volumeSpec, _ struct{}) error {
	return remove(c, "volume", "rm", s.Name)
}

func (volume) CheckRemovals(c *resource.Ctx, specs []*volumeSpec) ([]resource.RemovalCheck, error) {
	out, err := checkRunning(c, len(specs))
	if err != nil {
		return nil, err
	}
	for i, s := range specs {
		if out[i].Problem != "" {
			continue
		}
		var info struct {
			Driver, Mountpoint string
			Options            map[string]string
		}
		there, err := find(c, "volume", s.Name, &info)
		if err != nil {
			return nil, err
		}
		if !there {
			continue
		}
		// What another driver, or a mount with options, holds is not to be
		// seen here.
		if info.Driver == "local" && len(info.Options) == 0 {
			if entries, err := os.ReadDir(info.Mountpoint); err == nil && len(entries) == 0 {
				continue
			}
			out[i].Loses = fmt.Sprintf("The volume %s holds data", s.Name)
		} else {
			out[i].Loses = fmt.Sprintf("The volume %s can hold data", s.Name)
		}
	}
	return out, nil
}
