package main

import (
	"encoding/json"
	"fmt"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// groups orders the resource types for readers. Every type is in one.
var groups = []struct {
	label string
	types []string
}{
	{"Files", []string{"file", "file_line", "file_block", "file_replace", "directory", "symlink", "download", "archive"}},
	{"Packages", []string{"apt_package", "apt_repository", "debconf", "dnf_package", "dnf_repository", "snap_package", "flatpak_package", "flatpak_remote"}},
	{"Language packages", []string{"python_venv", "pip_package", "pipx_package", "uv_tool", "uv_python", "npm_package", "pnpm_package", "gem_package", "cargo_package", "go_package"}},
	{"Users and access", []string{"user", "group", "authorized_key", "known_host"}},
	{"Git", []string{"git_config", "git_repo", "git_bare_repo"}},
	{"Services and commands", []string{"systemd_service", "supervisor_program", "cron_job", "cron_env", "exec"}},
	{"System", []string{"hostname", "hosts_entry", "timezone", "locale", "system_locale", "sysctl", "kernel_module", "mount", "swap_file"}},
	{"Firewall and SELinux", []string{"firewall", "firewall_port", "selinux_boolean", "selinux_file_context", "selinux_port"}},
}

// typeGroup is a group with its types' documentation.
type typeGroup struct {
	Label string
	Types []resource.TypeSchema
}

func typeGroups(reg resource.Registry) ([]typeGroup, error) {
	var out []typeGroup
	grouped := map[string]bool{}
	for _, g := range groups {
		tg := typeGroup{Label: g.label}
		for _, name := range g.types {
			t, ok := reg[name]
			if !ok || grouped[name] {
				return nil, fmt.Errorf("group %q: %s is not a resource type, or is in two groups", g.label, name)
			}
			grouped[name] = true
			tg.Types = append(tg.Types, t.Schema())
		}
		out = append(out, tg)
	}
	for name := range reg {
		if !grouped[name] {
			return nil, fmt.Errorf("resource type %s is in no group: add it in groups.go", name)
		}
	}
	return out, nil
}

// sidebarItems returns the groups as Starlight sidebar items.
func sidebarItems(groups []typeGroup) ([]byte, error) {
	type item struct {
		Label     string   `json:"label"`
		Collapsed bool     `json:"collapsed"`
		Items     []string `json:"items"`
	}
	var out []item
	for _, g := range groups {
		it := item{Label: g.Label, Collapsed: true}
		for _, t := range g.Types {
			it.Items = append(it.Items, typesDir+"/"+t.Name)
		}
		out = append(out, it)
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	return append(raw, '\n'), err
}
