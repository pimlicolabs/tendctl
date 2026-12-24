package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

func TestImportAndRemoved(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `
import {
  to = file.site
}

import {
  to = file.off
}

import {
  to = cron_job.backup
  id = "/usr/local/bin/backup-etc"
}

removed {
  from      = apt_package.nginx
  on_remove = "forget"
}

removed {
  from      = file.site["old"]
  on_remove = "delete"
}

file "site" {
  for_each = ["a", "b"]
  path     = "/srv/${each.key}"
}

file "off" {
  when = false
  path = "/srv/off"
  lifecycle {
    on_remove = "delete"
  }
}

file "each" {
  for_each = []
  path     = each.key
  lifecycle {
    on_remove = "forget"
  }
}

file "on" {
  path = "/srv/on"
  lifecycle {
    on_remove = "forget"
  }
}

cron_job "backup" {
  name     = "backup"
  user     = "root"
  schedule = "@daily"
  command  = "/usr/local/bin/backup-etc"
}
`})
	g, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
	if errs != "" {
		t.Fatal(errs)
	}
	if err := g.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(g.Imports)
	if got := string(raw); got != `[{"to":"file.site[\"a\"]"},{"to":"file.site[\"b\"]"},{"to":"cron_job.backup","id":"/usr/local/bin/backup-etc"}]` {
		t.Errorf("imports: %s", got)
	}
	for addr, want := range map[string]string{
		"apt_package.nginx": graph.OnRemoveForget,
		`file.site["old"]`:  graph.OnRemoveDelete,
		`file.site["c"]`:    "",
		// The lifecycle of a block without this instance still counts.
		"file.off":        graph.OnRemoveDelete,
		`file.each["x"]`:  graph.OnRemoveForget,
		"apt_package.foo": "",
	} {
		if got := g.RemovalRules().OnRemove(addr, ""); got != want {
			t.Errorf("%s: %q, want %q", addr, got, want)
		}
	}
	// Without facts too.
	if _, errs := load(t, Options{Dirs: []string{dir}}); errs != "" {
		t.Error(errs)
	}
}

func TestImportAndRemovedErrors(t *testing.T) {
	const site = `
file "site" {
  for_each = ["a"]
  path     = "/srv/${each.key}"
}
file "one" { path = "/srv/one" }
cron_job "job" {
  for_each = ["a", "b"]
  name     = each.key
  user     = "root"
  schedule = "@daily"
  command  = "x"
}
`
	for src, want := range map[string]string{
		`import { to = file.nope }`:                                       "import of undeclared resource file.nope",
		`import { to = file.site["z"] }`:                                  `import of file.site["z"], which does not exist`,
		`import { to = "file.one" }`:                                      "expected the address of a resource",
		`import { id = "x" }`:                                             "Missing required argument",
		"import {\n to = file.one\n id = \"/srv/one\"\n}":                 "its import takes no id",
		"import {\n to = cron_job.job\n id = \"x\"\n}":                    "import each instance by its own address",
		"import { to = file.site }\nimport { to = file.site[\"a\"] }":     "imported twice",
		"removed {\n from = file.one\n on_remove = \"delete\"\n}":         "file.one is still in the config",
		"removed {\n from = file.site\n on_remove = \"delete\"\n}":        "file.site is still in the config",
		"removed {\n from = file.site[\"a\"]\n on_remove = \"delete\"\n}": "is still in the config",
		"removed {\n from = file.old\n on_remove = \"keep\"\n}":           "on_remove must be",
		"removed { from = file.old }":                                     "Missing required argument",
		"removed {\n from = nope.old\n on_remove = \"delete\"\n}":         "unknown resource type",
		"removed {\n from = file.x\n on_remove = \"delete\"\n}\nremoved {\n from = file.x\n on_remove = \"forget\"\n}": "two removed blocks",
	} {
		dir := write(t, map[string]string{"main.hcl": site + src})
		if _, errs := load(t, Options{Dirs: []string{dir}, Facts: testFacts}); !strings.Contains(errs, want) {
			t.Errorf("%s: %q, want %q", src, errs, want)
		}
	}
}
