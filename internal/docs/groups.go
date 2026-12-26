package main

import (
	"encoding/json"
	"fmt"
)

// groups orders the resource types for readers. Every type is in one, and the
// types of a provider are in groups of their own.
var groups = []struct {
	label string
	types []string
}{
	{"Files", []string{"file", "file_line", "file_block", "file_replace", "directory", "symlink", "download", "archive"}},
	{"Packages", []string{"apt_package", "apt_repository", "debconf", "dnf_package", "dnf_repository", "snap_package", "flatpak_package", "flatpak_remote"}},
	{"Homebrew", []string{"brew_package", "brew_cask", "brew_tap", "homebrew"}},
	{"Language packages", []string{"python_venv", "pip_package", "pipx_package", "uv_tool", "uv_python", "npm_package", "pnpm_package", "gem_package", "cargo_package", "go_package"}},
	{"Users and access", []string{"user", "group", "authorized_key", "known_host"}},
	{"Git", []string{"git_config", "git_repo", "git_bare_repo"}},
	{"Services and commands", []string{"systemd_service", "launchd_service", "supervisor_program", "cron_job", "cron_env", "exec"}},
	{"System", []string{"hostname", "hosts_entry", "timezone", "locale", "system_locale", "sysctl", "kernel_module", "mount", "swap_file"}},
	{"Firewall and SELinux", []string{"firewall", "firewall_port", "selinux_boolean", "selinux_file_context", "selinux_port"}},
	{"macOS", []string{"macos_default"}},
	{"Docker", []string{"docker_compose", "docker_container", "docker_image", "docker_network", "docker_volume", "docker_login", "docker_plugin"}},
	{"PostgreSQL", []string{"postgres_role", "postgres_database"}},
}

// typeGroup is a group with its types' documentation.
type typeGroup struct {
	Label string
	// Provider is the provider that has the types, or empty for tend itself.
	Provider string
	Types    []docType
}

func typeGroups(types []docType) ([]typeGroup, error) {
	var out []typeGroup
	ungrouped := map[string]docType{}
	for _, t := range types {
		ungrouped[t.Name] = t
	}
	for _, g := range groups {
		tg := typeGroup{Label: g.label}
		for _, name := range g.types {
			t, ok := ungrouped[name]
			if !ok {
				return nil, fmt.Errorf("group %q: %s is not a resource type, or is in two groups", g.label, name)
			}
			delete(ungrouped, name)
			tg.Types = append(tg.Types, t)
		}
		tg.Provider = tg.Types[0].Provider
		out = append(out, tg)
	}
	for name := range ungrouped {
		return nil, fmt.Errorf("resource type %s is in no group: add it in groups.go", name)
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
