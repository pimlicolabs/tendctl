package main

import (
	"fmt"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

type pluginSpec struct {
	Name     string            `hcl:"name" json:"name" doc:"The plugin to install, as docker plugin install takes it, such as \"grafana/loki-docker-driver:3.6.0-amd64\". Without a tag it is \"latest\"."`
	Alias    string            `hcl:"alias,optional" json:"alias,omitempty" doc:"The name the plugin has on the host, which a container's log_driver or a volume's driver names. With one, another version is an upgrade in place. Omit it to use name."`
	Enabled  *bool             `hcl:"enabled,optional" json:"enabled,omitempty" doc:"Whether the plugin is enabled. Default true."`
	Settings map[string]string `hcl:"settings,optional" json:"settings,omitempty" doc:"Settings of the plugin, as docker plugin set takes them. Those it does not list are left alone. Plans show them and state keeps them: keep secrets out."`
}

func (s *pluginSpec) Normalize() error {
	if s.Name == "" || strings.ContainsAny(s.Name, " \t\n") || strings.HasPrefix(s.Name, "-") {
		return fmt.Errorf("name %q is not a plugin", s.Name)
	}
	s.Name = imageName(s.Name)
	if s.Alias == "" {
		s.Alias = s.Name
	} else {
		s.Alias = imageName(s.Alias)
	}
	if s.Enabled == nil {
		s.Enabled = new(true)
	}
	return nil
}

type pluginObserved struct {
	Name     string            `json:"name"`
	Enabled  bool              `json:"enabled"`
	Settings map[string]string `json:"settings,omitempty"`
}

type plugin struct{}

// Plugin is the docker_plugin type.
var Plugin = resource.Define[pluginSpec, pluginObserved, struct{}](
	"docker_plugin",
	"A plugin of the host's Docker Engine, such as a volume, network or log driver. Installing one grants it every privilege it asks for, which can be root's on the host. To change its settings or its version, tend disables it for a moment, which Docker refuses while something uses it. Removing the resource disables and deletes the plugin, once the containers and volumes of the config that used it are gone.",
	false,
	plugin{},
)

func (plugin) DeleteLast() {}

func (plugin) ID(s *pluginSpec) string { return s.Alias }

func (plugin) Read(c *resource.Ctx, s *pluginSpec) (o pluginObserved, exists bool, err error) {
	var info struct {
		Enabled         bool
		PluginReference string
		Settings        struct{ Env []string }
	}
	exists, err = find(c, "plugin", s.Alias, &info)
	o = pluginObserved{Name: imageName(info.PluginReference), Enabled: info.Enabled}
	if len(s.Settings) > 0 {
		o.Settings = map[string]string{}
		for _, kv := range info.Settings.Env {
			k, v, _ := strings.Cut(kv, "=")
			if _, managed := s.Settings[k]; managed {
				o.Settings[k] = v
			}
		}
	}
	return o, exists, err
}

func (plugin) Desired(_ *resource.Ctx, s *pluginSpec) (pluginObserved, error) {
	return pluginObserved{s.Name, *s.Enabled, s.Settings}, nil
}

func (t plugin) Create(c *resource.Ctx, s *pluginSpec, existing *pluginObserved) (struct{}, error) {
	if existing != nil {
		return struct{}{}, t.Update(c, s, *existing, struct{}{})
	}
	args := []string{"plugin", "install", "--grant-all-permissions", "--alias=" + s.Alias}
	if !*s.Enabled {
		args = append(args, "--disable")
	}
	_, err := docker(c, append(append(args, s.Name), pairs(s.Settings)...)...)
	if err != nil {
		// Docker leaves one that it installed and could not enable.
		if _, rmErr := docker(c, "plugin", "rm", "--force", s.Alias); rmErr != nil && !missing(rmErr) {
			err = fmt.Errorf("%w\nand the plugin it left cannot be removed: %w", err, rmErr)
		}
	}
	return struct{}{}, err
}

func (t plugin) Update(c *resource.Ctx, s *pluginSpec, current pluginObserved, _ struct{}) error {
	var set []string
	for _, k := range sortedKeys(s.Settings) {
		if v, ok := current.Settings[k]; !ok || v != s.Settings[k] {
			set = append(set, k+"="+s.Settings[k])
		}
	}
	live, there, err := t.Read(c, s)
	if err != nil {
		return err
	}
	if !there {
		return fmt.Errorf("the plugin %s %w", s.Alias, resource.ErrDisappeared)
	}
	// An ignored change by hand to enabled stays.
	enabled := live.Enabled
	if current.Enabled != *s.Enabled {
		enabled = *s.Enabled
	}
	change := len(set) > 0 || current.Name != s.Name
	if live.Enabled && (change || !enabled) {
		if _, err := docker(c, "plugin", "disable", s.Alias); err != nil {
			return err
		}
	}
	if current.Name != s.Name {
		_, err = docker(c, "plugin", "upgrade", "--grant-all-permissions", "--skip-remote-check", s.Alias, s.Name)
	}
	if err == nil && len(set) > 0 {
		_, err = docker(c, append([]string{"plugin", "set", s.Alias}, set...)...)
	}
	// One that failed to change is enabled again as well.
	if enabled && (change || !live.Enabled) || err != nil && live.Enabled {
		if _, enableErr := docker(c, "plugin", "enable", s.Alias); enableErr != nil {
			if err == nil {
				return enableErr
			}
			return fmt.Errorf("%w\nand it cannot be enabled again: %w", err, enableErr)
		}
	}
	return err
}

func (plugin) Delete(c *resource.Ctx, s *pluginSpec, _ struct{}) error {
	var info struct{ Enabled bool }
	if there, err := find(c, "plugin", s.Alias, &info); err != nil {
		return err
	} else if there && info.Enabled {
		if _, err := docker(c, "plugin", "disable", s.Alias); err != nil {
			return err
		}
	}
	return removeNamed(c, "plugin", s.Alias)
}

func (plugin) CheckRemovals(c *resource.Ctx, specs []*pluginSpec) ([]resource.RemovalCheck, error) {
	return checkRunning(c, len(specs))
}
