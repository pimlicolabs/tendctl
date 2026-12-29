package e2e

import (
	"context"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// moduleRoot is the directory that the modules of these tests write in. Its
// file log holds what their commands saw on the host as they ran.
const moduleRoot = "/opt/tend-e2e/modules"

// moduleHost makes moduleRoot, with the files that a test finds there.
func moduleHost(h *host, files string) {
	h.t.Helper()
	h.fixture("mkdir -p "+path.Dir(moduleRoot)+" && mkdir "+moduleRoot+" && cd "+moduleRoot+" && touch log"+files, "rm -rf "+moduleRoot)
}

// moduleLog is what the commands logged since the last call.
func moduleLog(h *host) string {
	h.t.Helper()
	return h.sh("cd " + moduleRoot + " && cat log && : > log")
}

// moved applies g, which only renames resources: from maps each new address
// to the one before.
func moved(h *host, g *graph.Graph, from map[string]string) {
	h.t.Helper()
	p := h.apply(g)
	for _, c := range p.Changes {
		if c.Action != engine.Move || from[c.Address] != c.MovedFrom {
			h.t.Errorf("%s: %s from %q, want a move from %q", c.Address, c.Action, c.MovedFrom, from[c.Address])
		}
	}
	if len(p.Changes) != len(from) || p.HasDrift() {
		h.t.Fatalf("got %s, drift %+v; want %d moves", summary(p), p.Drift, len(from))
	}
}

// tend runs the tend command on the config in dir and this host, and returns
// its output.
func (h *host) tend(dir string, args ...string) (string, error) {
	h.t.Helper()
	r := h.route()
	cmd := exec.Command(agentBinary, slices.Concat(args, []string{"-c", dir}, r.flags)...)
	cmd.Env = append(os.Environ(), r.env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// serverModule is a server that has one file per site, which its callers write:
// a package, unless the caller does without, the sites' directory, which keeps
// nothing that no resource manages, a file of its own and the command that
// reloads it.
const serverModule = `
variable "greeting" {
  type = string
}

variable "package" {
  type    = bool
  default = false
}

apt_package "tree" {
  when = var.package && host.os.family == "debian"
  name = "tree"
}

dnf_package "tree" {
  when = var.package && host.os.family == "rhel"
  name = "tree"
}

directory "sites" {
  path            = "/opt/tend-e2e/modules/sites"
  purge_unmanaged = true
  depends_on      = [apt_package.tree, dnf_package.tree]
}

file "conf" {
  path    = "/opt/tend-e2e/modules/server.conf"
  content = templatefile("templates/server.tmpl", {
    greeting = var.greeting
    sites    = directory.sites.path
  })
}

exec "reload" {
  command      = "cd /opt/tend-e2e/modules && echo $(cat server.conf) $(ls sites) $(command -v tree > /dev/null && echo with tree) >> log && touch reloaded"
  creates      = "/opt/tend-e2e/modules/reloaded"
  undo         = "rm -f /opt/tend-e2e/modules/reloaded"
  triggered_by = [file.conf]
}

output "sites_dir" {
  description = "Put one file here for each site."
  value       = directory.sites.path
}

output "reload" {
  value = exec.reload
}
`

const serverTemplate = "${greeting} from ${sites}:"

// TestModuleWiredToItsCaller: a caller's file goes between two resources of one
// module, the directory it is in and the command it triggers.
func TestModuleWiredToItsCaller(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		moduleHost(h, "")
		cfg := func(greeting, status string) *graph.Graph {
			// The file comes first: only what its values name orders it.
			return h.graph(`
file "status" {
  path     = "${module.server.sites_dir}/status"
  content  = "`+status+`"
  triggers = [module.server.reload]
}

module "server" {
  source   = "./modules/server"
  greeting = "`+greeting+`"
  package  = host.os.family != "macos"
}`, "modules/server/main.hcl", serverModule, "modules/server/templates/server.tmpl", serverTemplate)
		}
		// A Mac has neither type of package.
		pkg := map[string]string{"debian": "apt_package", "rhel": "dnf_package"}[h.family]
		withTree := ""
		if !h.mac {
			withTree = " with tree"
			h.absent("tree")
		}

		got := strings.Fields(summary(h.apply(cfg("one", "a"))))
		want := []string{"module.server.directory.sites:create", "file.status:create", "module.server.file.conf:create", "module.server.exec.reload:create"}
		if !h.mac {
			want = append(want, "module.server."+pkg+".tree:create")
		}
		if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
			t.Fatalf("got %s", got)
		}
		at := func(addr string) int {
			return slices.IndexFunc(got, func(c string) bool { return strings.HasPrefix(c, addr+":") })
		}
		for _, order := range [][2]string{
			{"module.server." + pkg + ".tree", "module.server.directory.sites"},
			{"module.server.directory.sites", "file.status"},
			{"module.server.directory.sites", "module.server.file.conf"},
			{"file.status", "module.server.exec.reload"},
			{"module.server.file.conf", "module.server.exec.reload"},
		} {
			if at(order[0]) > at(order[1]) {
				t.Errorf("%s comes after %s: %s", order[0], order[1], got)
			}
		}

		// The command runs once for each apply that changes anything it reacts
		// to, after all of that is on the host.
		logged := func(greeting string) {
			t.Helper()
			if got, want := moduleLog(h), greeting+" from "+moduleRoot+"/sites: status"+withTree+"\n"; got != want {
				t.Fatalf("logged %q, want %q", got, want)
			}
		}
		logged("one")
		for _, step := range []struct{ greeting, status, want string }{
			{"one", "b", "file.status:update module.server.exec.reload:trigger"},
			{"two", "b", "module.server.file.conf:update module.server.exec.reload:trigger"},
			{"three", "c", "file.status:update module.server.file.conf:update module.server.exec.reload:trigger"},
		} {
			if got := summary(h.apply(cfg(step.greeting, step.status))); got != step.want {
				t.Fatalf("got %s, want %s", got, step.want)
			}
			logged(step.greeting)
			if got := summary(h.apply(cfg(step.greeting, step.status))); got != "" {
				t.Fatalf("again: %s", got)
			}
			if got := moduleLog(h); got != "" {
				t.Fatalf("again: logged %q", got)
			}
		}

		// A file of the module that was changed by hand is put back, which
		// triggers what a change of it does.
		h.sh("echo edited > " + moduleRoot + "/server.conf")
		p := h.plan(cfg("three", "c"))
		if len(p.Drift) != 1 || p.Drift[0].Address != "module.server.file.conf" || p.Drift[0].Diff[0].Attr != "sha256" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		if got := summary(h.apply(cfg("three", "c"))); got != "module.server.file.conf:update module.server.exec.reload:trigger" {
			t.Fatalf("got %s", got)
		}
		logged("three")

		h.apply(h.graph(""))
		if got := h.sh("ls " + moduleRoot); got != "log\n" {
			t.Fatalf("left %q", got)
		}
		if !h.mac && h.root("command -v tree").Run() == nil {
			t.Fatal("the package was not removed")
		}
	})
}

// TestModuleMoves: moving resources into a module, renaming its call, giving
// it copies and moving them between modules leaves the host alone.
func TestModuleMoves(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		moduleHost(h, "")
		const files = `
directory "app" {
  path = "/opt/tend-e2e/modules/app"
}

file "conf" {
  for_each = ["a", "b"]
  path     = "${directory.app.path}/${each.key}"
  content  = each.key
}
`
		const job = `
exec "job" {
  command = "echo ran >> /opt/tend-e2e/modules/log && touch /opt/tend-e2e/modules/done"
  creates = "/opt/tend-e2e/modules/done"
  undo    = "echo undone >> /opt/tend-e2e/modules/log && rm -f /opt/tend-e2e/modules/done"
`
		const app = files + job + "  triggered_by = [file.conf]\n}\n"
		modules := []string{
			"modules/app/main.hcl", app,
			"modules/outer/main.hcl", `module "inner" { source = "../app" }`,
			"modules/files/main.hcl", files,
			"modules/jobs/main.hcl", job + "}\noutput \"job\" { value = exec.job }\n",
		}
		addrs := []string{"directory.app", `file.conf["a"]`, `file.conf["b"]`, "exec.job"}

		h.apply(h.graph(app))
		if got := moduleLog(h); got != "ran\n" {
			t.Fatalf("logged %q", got)
		}
		stat := func() string {
			return h.sh("cd " + moduleRoot + " && stat -c '%n %i %a %Y %Z' app app/a app/b done")
		}
		before := stat()

		was := addrs
		for _, step := range []struct {
			name, src string
			// in is the module of each of addrs.
			in []string
		}{
			{"into a module", `module "app" { source = "./modules/app" }`, []string{"module.app."}},
			{"a renamed call", `module "web" { source = "./modules/app" }`, []string{"module.web."}},
			{"a copy", "module \"web\" {\n  source   = \"./modules/app\"\n  for_each = [\"x\"]\n}", []string{`module.web["x"].`}},
			{"into a nested module", `module "outer" { source = "./modules/outer" }`, []string{"module.outer.module.inner."}},
			{"to two modules", "module \"files\" {\n  source   = \"./modules/files\"\n  triggers = [module.jobs.job]\n}\nmodule \"jobs\" { source = \"./modules/jobs\" }",
				[]string{"module.files.", "module.files.", "module.files.", "module.jobs."}},
			{"back out", app, []string{""}},
		} {
			from, now := map[string]string{}, slices.Clone(addrs)
			for i := range now {
				now[i] = step.in[min(i, len(step.in)-1)] + addrs[i]
				from[now[i]] = was[i]
			}
			if step.name == "into a module" {
				out, err := h.tend(h.config(step.src, modules...), "plan")
				for addr, old := range from {
					known := " (" // what it is on the host, which an exec has not
					if strings.Contains(addr, "exec.") {
						known = ","
					}
					if !strings.Contains(out, "  > "+addr+known) || !strings.Contains(out, ", moved from "+old+"\n") {
						t.Errorf("tend plan does not say that %s moved from %s", addr, old)
					}
				}
				if err != nil || !strings.Contains(out, "Plan: 4 to move.") {
					t.Errorf("tend plan: %v\n%s", err, out)
				}
			}
			moved(h, h.graph(step.src, modules...), from)
			if got := stat(); got != before {
				t.Fatalf("%s: the host has\n%s, had\n%s", step.name, got, before)
			}
			if got := moduleLog(h); got != "" {
				t.Fatalf("%s: logged %q", step.name, got)
			}
			was = now
		}
		h.apply(h.graph(""))
		if got := h.sh("ls "+moduleRoot) + moduleLog(h); got != "log\nundone\n" {
			t.Fatalf("left %q", got)
		}
	})
}

// siteModule is one site of serverModule: its file there, and a page.
const siteModule = `
variable "name" {}

variable "text" {}

variable "sites_dir" {}

file "vhost" {
  path    = "${var.sites_dir}/${var.name}"
  content = var.text
}

directory "www" {
  path = "/opt/tend-e2e/modules/www-${var.name}"
}

file "page" {
  path    = "${directory.www.path}/index.html"
  content = var.text
}
`

// TestModuleCopies: a key more makes one copy, a key less removes one, and
// either triggers what the call lists, once.
func TestModuleCopies(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		moduleHost(h, "")
		cfg := func(sites string) *graph.Graph {
			return h.graph(`
module "server" {
  source   = "./modules/server"
  greeting = "hi"
}

module "site" {
  source    = "./modules/site"
  for_each  = {`+sites+`}
  name      = each.key
  text      = each.value
  sites_dir = module.server.sites_dir
  triggers  = [module.server.reload]
}`, "modules/server/main.hcl", serverModule, "modules/server/templates/server.tmpl", serverTemplate, "modules/site/main.hcl", siteModule)
		}
		copyOf := func(key, action string) []string {
			site := "module.site[" + strconv.Quote(key) + "]."
			return []string{site + "file.vhost:" + action, site + "directory.www:" + action, site + "file.page:" + action}
		}
		// changes checks that the plan has exactly these, and then the trigger.
		changes := func(p *engine.Plan, want ...string) {
			t.Helper()
			got := strings.Fields(summary(p))
			if n := len(got) - 1; n < 0 || got[n] != "module.server.exec.reload:trigger" || !slices.Equal(slices.Sorted(slices.Values(got[:n])), slices.Sorted(slices.Values(want))) {
				t.Fatalf("got %s, want %s and the trigger", got, want)
			}
		}
		host := func(sites, dirs string) {
			t.Helper()
			if got, want := h.sh("cd "+moduleRoot+" && ls -d www-* 2>/dev/null; cat log && : > log"), dirs+"hi from "+moduleRoot+"/sites:"+sites+"\n"; got != want {
				t.Fatalf("the host has %q, want %q", got, want)
			}
		}
		stat := func(names string) string {
			return h.sh("cd " + moduleRoot + " && stat -c '%n %i %Y %Z' " + names)
		}

		h.apply(cfg(`a = "1", b = "2"`))
		moduleLog(h)
		const a, b, c = " sites/a www-a www-a/index.html", " sites/b www-b www-b/index.html", " sites/c www-c www-c/index.html"
		before := stat(a + b)

		changes(h.apply(cfg(`a = "1", b = "2", c = "3"`)), copyOf("c", "create")...)
		host(" a b c", "www-a\nwww-b\nwww-c\n")
		if got := stat(a + b); got != before {
			t.Fatalf("a new copy changed the others:\n%s, had\n%s", got, before)
		}

		before = stat(a + c)
		changes(h.apply(cfg(`a = "1", c = "3"`)), copyOf("b", "delete")...)
		host(" a c", "www-a\nwww-c\n")
		if got := stat(a + c); got != before {
			t.Fatalf("removing a copy changed the others:\n%s, had\n%s", got, before)
		}

		// One input of one copy.
		changes(h.apply(cfg(`a = "1", c = "4"`)), `module.site["c"].file.vhost:update`, `module.site["c"].file.page:update`)
		host(" a c", "www-a\nwww-c\n")

		changes(h.apply(cfg("")), append(copyOf("a", "delete"), copyOf("c", "delete")...)...)
		host("", "")
	})
}

// TestModuleRemoved: what tend created for a call goes with it, what depends on
// something else first. What it adopted needs a decision, which one removed
// block for the call takes, but for what the module says to forget.
func TestModuleRemoved(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		moduleHost(h, " && echo mine > theirs")
		modules := []string{"modules/base/main.hcl", `
file "base" {
  path    = "/opt/tend-e2e/modules/base"
  content = "base"
}

exec "base" {
  command    = "touch /opt/tend-e2e/modules/base-on"
  creates    = "/opt/tend-e2e/modules/base-on"
  undo       = "cd /opt/tend-e2e/modules && echo base: $(ls) >> log && rm base-on"
  depends_on = [file.base]
}`, "modules/legacy/main.hcl", `
directory "app" {
  path = "/opt/tend-e2e/modules/app"
}

file "conf" {
  path    = "${directory.app.path}/conf"
  content = "conf"
}

file "theirs" {
  path    = "/opt/tend-e2e/modules/theirs"
  content = "tend's"
}

directory "data" {
  path = "/opt/tend-e2e/modules/data"
  lifecycle {
    on_remove = "forget"
  }
}

exec "register" {
  command    = "touch /opt/tend-e2e/modules/legacy-on"
  creates    = "/opt/tend-e2e/modules/legacy-on"
  undo       = "cd /opt/tend-e2e/modules && echo legacy: $(ls . app) >> log && rm legacy-on"
  depends_on = [file.conf, file.theirs]
}`}
		calls := func(when string) *graph.Graph {
			return h.graph(`
module "legacy" {
  source     = "./modules/legacy"
  when       = `+when+`
  depends_on = [module.base]
}

module "base" {
  source = "./modules/base"
  when   = `+when+`
}`, modules...)
		}
		tree := func() string { return h.sh("cd " + moduleRoot + " && ls . app data && cat theirs data/precious") }
		h.apply(calls("true"))
		h.sh("echo precious > " + moduleRoot + "/data/precious")
		on := tree()

		// Without the call, and with one that is not for this host.
		const theirs = "module.legacy.file.theirs"
		p := h.undecided(h.graph(""), theirs)
		if !strings.Contains(p.Problems[0].Message, "from      = "+theirs+"\n") {
			t.Errorf("the problem does not show the removed block: %s", p.Problems[0].Message)
		}
		h.undecided(calls("false"), theirs)
		if got := tree() + moduleLog(h); got != on {
			t.Fatalf("a refused apply left %q, had %q", got, on)
		}

		p = h.apply(h.graph(removed("module.legacy", "delete")))
		actions := map[string]engine.Action{}
		for _, c := range p.Changes {
			actions[c.Address] = c.Action
		}
		for addr, want := range map[string]engine.Action{
			"module.legacy.exec.register":  engine.Delete,
			"module.legacy.file.conf":      engine.Delete,
			"module.legacy.file.theirs":    engine.Delete,
			"module.legacy.directory.data": engine.Forget,
			"module.legacy.directory.app":  engine.Delete,
			"module.base.exec.base":        engine.Delete,
			"module.base.file.base":        engine.Delete,
		} {
			if actions[addr] != want {
				t.Errorf("%s: %q, want %s", addr, actions[addr], want)
			}
		}
		if len(p.Changes) != 7 {
			t.Errorf("got %s", summary(p))
		}
		// Each undo found what its command needed, and the other module's came
		// last.
		if got := moduleLog(h); got != "legacy: .: app base base-on data legacy-on log theirs app: conf\nbase: base base-on data log\n" {
			t.Errorf("logged %q", got)
		}
		if got := h.sh("cd " + moduleRoot + " && ls && cat data/precious"); got != "data\nlog\nprecious\n" {
			t.Fatalf("left %q", got)
		}

		// Forgetting the call leaves everything, and runs no undo.
		h.sh("echo mine > " + moduleRoot + "/theirs")
		h.apply(calls("true"))
		if got := tree(); got != on {
			t.Fatalf("made again: %q, had %q", got, on)
		}
		p = h.apply(h.graph(removed("module.legacy", "forget") + removed("module.base", "forget")))
		if p.Count(engine.Forget) != 7 || len(p.Changes) != 7 {
			t.Fatalf("got %s", summary(p))
		}
		if got := tree() + moduleLog(h); got != on {
			t.Fatalf("forgotten: %q, had %q", got, on)
		}

		// A removed block that names the data itself goes before the module's
		// lifecycle. Everything is adopted now, and the call still declared.
		h.apply(calls("true"))
		decided := h.graph(`
module "legacy" {
  source = "./modules/legacy"
  when   = false
}`+removed("module.legacy", "delete")+removed("module.legacy.directory.data", "delete")+removed("module.base", "delete"), modules...)
		if p := h.apply(decided); p.Count(engine.Delete) != 7 || len(p.Changes) != 7 {
			t.Fatalf("got %s", summary(p))
		}
		if got := h.sh("ls " + moduleRoot); got != "log\n" {
			t.Fatalf("left %q", got)
		}
	})
}

// TestModuleRemovedKeepsDataInside: what the module says to forget stays also
// when it is in a directory that goes with the call.
func TestModuleRemovedKeepsDataInside(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.findutils()
		moduleHost(h, "")
		h.apply(h.graph(`module "app" { source = "./modules/app" }`, "modules/app/main.hcl", `
directory "app" {
  path = "/opt/tend-e2e/modules/app"
}

file "conf" {
  path    = "${directory.app.path}/conf"
  content = "conf"
}

directory "data" {
  path = "${directory.app.path}/data"
  lifecycle {
    on_remove = "forget"
  }
}`))
		h.sh("echo precious > " + moduleRoot + "/app/data/precious")
		if got := h.apply(h.graph(removed("module.app", "delete"))); got.Count(engine.Forget) != 1 || got.Count(engine.Delete) != 2 {
			t.Fatalf("got %s", summary(got))
		}
		if got := h.sh("cd " + moduleRoot + " && find . -type f | sort"); got != "./app/data/precious\n./log\n" {
			t.Fatalf("left %q", got)
		}
	})
}

// TestModuleImport: an import block and tend import make what a module finds on
// the host tend's own, in one copy or in every one.
func TestModuleImport(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.findutils()
		moduleHost(h, ` && for s in blog my.shop new; do mkdir $s && echo mine > $s/x && echo mine > $s/y; done`)
		cfg := func(sites string) []string {
			return []string{`
module "site" {
  source   = "./modules/site"
  for_each = {` + sites + `}
  dir      = each.value
}
`, "modules/site/main.hcl", `
variable "dir" {}

file "page" {
  for_each = ["x", "y"]
  path     = "/opt/tend-e2e/modules/${var.dir}/${each.key}"
  content  = "tend's"
}`}
		}
		const blog, shop, fresh = `"blog" = "blog"`, `"my \"shop\"" = "my.shop"`, `"new" = "new"`
		page := func(site, name string) string {
			return "module.site[" + strconv.Quote(site) + "].file.page[" + strconv.Quote(name) + "]"
		}

		two := cfg(blog + ", " + shop)
		if got, want := summary(h.apply(h.graph(two[0]+imported(`module.site["blog"].file.page["x"]`), two[1:]...))),
			page("blog", "x")+":create(import) "+page("blog", "y")+":create(adopt) "+page(`my "shop"`, "x")+":create(adopt) "+page(`my "shop"`, "y")+":create(adopt)"; got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
		h.undecided(h.graph(""), page(`my "shop"`, "y"), page(`my "shop"`, "x"), page("blog", "y"))

		// One instance in one copy, which tend adopted: at once.
		tendImport := func(files []string, addr, want string) {
			t.Helper()
			if out, err := h.tend(h.config(files[0], files[1:]...), "import", addr); err != nil || out != want {
				t.Fatalf("tend import %s: %v\n%swant\n%s", addr, err, out, want)
			}
		}
		tendImport(two, page(`my "shop"`, "x"), page(`my "shop"`, "x")+": tend's own now\n")
		h.undecided(h.graph(""), page(`my "shop"`, "y"), page("blog", "y"))

		// One instance in every copy, of which tend does not manage one yet.
		three := cfg(blog + ", " + shop + ", " + fresh)
		tendImport(three, `module.site.file.page["y"]`, page("blog", "y")+": tend's own now\n"+
			page(`my "shop"`, "y")+": tend's own now\n"+page("new", "y")+": the next apply takes it over\n")
		for addr, want := range map[string]string{
			"module.site":                `module.site is a module: import its resources one by one, such as module.site["blog"].file.page["x"]`,
			`module.site["gone"].file.x`: `module.site["gone"].file.x is not in the config`,
		} {
			if out, err := h.tend(h.config(three[0], three[1:]...), "import", addr); err == nil || !strings.Contains(out, want) {
				t.Errorf("tend import %s: %v\n%s", addr, err, out)
			}
		}
		if got := h.sh("cat " + moduleRoot + "/new/y"); got != "mine\n" {
			t.Fatalf("tend import changed the file: %q", got)
		}
		if got := summary(h.apply(h.graph(three[0], three[1:]...))); got != page("new", "x")+":create(adopt) "+page("new", "y")+":create(import)" {
			t.Fatalf("got %s", got)
		}

		// What was imported goes without a decision.
		h.undecided(h.graph(""), page("new", "x"))
		h.apply(h.graph(removed(page("new", "x"), "forget")))
		if got := h.sh("cd " + moduleRoot + " && find . -type f | sort"); got != "./log\n./new/x\n" {
			t.Fatalf("left %q", got)
		}
	})
}

// TestModulesShareAResource: two modules that declare one package, or one file,
// are refused by name before anything changes. Declared once in the config that
// calls them, it is there for both.
func TestModulesShareAResource(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		moduleHost(h, "")
		typ := map[string]string{"debian": "apt_package", "rhel": "dnf_package"}[h.family]
		tool, needs := "tree", "apt_package.tree, dnf_package.tree"
		if h.mac {
			tool, needs = "sh", "" // no type of package
		} else {
			h.absent("tree")
		}
		const pkg = `
apt_package "tree" {
  when = host.os.family == "debian"
  name = "tree"
}

dnf_package "tree" {
  when = host.os.family == "rhel"
  name = "tree"
}
`
		own := `
variable "name" {}

file "first" {
  path    = "/opt/tend-e2e/modules/${var.name}"
  content = "x"
}

exec "tree" {
  command    = "command -v ` + tool + ` > /opt/tend-e2e/modules/${var.name}.tree"
  creates    = "/opt/tend-e2e/modules/${var.name}.tree"
  undo       = "rm /opt/tend-e2e/modules/${var.name}.tree"
  depends_on = [file.first]
}
`
		const shared = `
file "shared" {
  path    = "/opt/tend-e2e/modules/shared"
  content = "x"
}
`
		calls := func(dependsOn string) string {
			return `
module "caddy" {
  source     = "./modules/m"
  name       = "caddy"
  depends_on = [` + dependsOn + `]
}

module "docker" {
  source     = "./modules/m"
  name       = "docker"
  depends_on = [` + dependsOn + `]
}
`
		}
		untouched := func(g *graph.Graph) {
			t.Helper()
			if _, err := h.target.Apply(context.Background(), g, nil, nil); err == nil || !strings.Contains(err.Error(), "both manage") {
				t.Fatalf("apply: %v", err)
			}
			if got := h.sh("ls " + moduleRoot); got != "log\n" || !h.mac && h.root("command -v tree").Run() == nil {
				t.Fatalf("a refused apply made %q", got)
			}
		}
		if !h.mac {
			both := h.graph(calls(""), "modules/m/main.hcl", own+pkg)
			h.refused(both, "module.caddy."+typ+".tree and module.docker."+typ+".tree both manage "+typ+` "tree": keep one`)
			untouched(both)
		}
		both := h.graph(calls(""), "modules/m/main.hcl", own+shared)
		h.refused(both, `module.caddy.file.shared and module.docker.file.shared both manage file "/opt/tend-e2e/modules/shared": keep one`)
		untouched(both)

		h.apply(h.graph(calls(needs)+pkg+shared, "modules/m/main.hcl", own))
		if got := h.sh("cd " + moduleRoot + " && ls && test -s caddy.tree && test -s docker.tree"); got != "caddy\ncaddy.tree\ndocker\ndocker.tree\nlog\nshared\n" {
			t.Fatalf("made %q", got)
		}
		h.apply(h.graph(""))
		if got := h.sh("ls " + moduleRoot); got != "log\n" || !h.mac && h.root("command -v tree").Run() == nil {
			t.Fatalf("left %q", got)
		}
	})
}

// TestModuleNestedWithAnyKey: copies of modules in modules, whose keys hold
// what an address is made of, are told apart in plans, in state and in lists.
func TestModuleNestedWithAnyKey(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		moduleHost(h, "")
		// Each is also part of a name on the host.
		const dots, quotes, words = `a.b["c"].file.x`, `"]. '\é`, "two  words\t☃"
		cfg := func(outer []string, rest string) *graph.Graph {
			var keys []string
			for _, k := range outer {
				keys = append(keys, strconv.Quote(k))
			}
			return h.graph(`
module "outer" {
  source   = "./modules/outer"
  for_each = [`+strings.Join(keys, ", ")+`]
  dir      = "/opt/tend-e2e/modules/${each.key}"
}

exec "log" {
  command      = "cd /opt/tend-e2e/modules && ls -d */*/* | wc -l | tr -d ' ' >> log && touch logged"
  creates      = "/opt/tend-e2e/modules/logged"
  undo         = "rm -f /opt/tend-e2e/modules/logged"
  triggered_by = [module.outer]
}
`+rest, "modules/outer/main.hcl", `
variable "dir" {}

directory "dir" {
  path = var.dir
}

module "inner" {
  source   = "../inner"
  for_each = [`+strconv.Quote(dots)+`, `+strconv.Quote(words)+`]
  dir      = "${directory.dir.path}/${each.key}"
}`, "modules/inner/main.hcl", `
variable "dir" {}

directory "dir" {
  path = var.dir
}

file "x" {
  for_each = [`+strconv.Quote(quotes)+`]
  path     = "${directory.dir.path}/${each.key}"
  content  = var.dir
}`)
		}
		file := func(outer, inner string) string {
			return "module.outer[" + strconv.Quote(outer) + "].module.inner[" + strconv.Quote(inner) + "].file.x[" + strconv.Quote(quotes) + "]"
		}
		read := func(outer, inner string) string {
			return h.sh("cat " + quote(moduleRoot+"/"+outer+"/"+inner+"/"+quotes))
		}
		all := []string{dots, quotes, words}
		p := h.apply(cfg(all, ""))
		if len(p.Changes) != 3*(1+2*2)+1 {
			t.Fatalf("got %s", summary(p))
		}
		for _, outer := range all {
			for _, inner := range []string{dots, words} {
				if !slices.ContainsFunc(p.Changes, func(c engine.Change) bool { return c.Address == file(outer, inner) }) {
					t.Errorf("no %s in %s", file(outer, inner), summary(p))
				}
				if got := read(outer, inner); got != moduleRoot+"/"+outer+"/"+inner {
					t.Errorf("%s has %q", file(outer, inner), got)
				}
			}
		}
		if got := moduleLog(h); got != "6\n" {
			t.Fatalf("logged %q", got)
		}

		// A change by hand is found at its address, and repaired.
		h.sh("echo edited >> " + quote(moduleRoot+"/"+quotes+"/"+dots+"/"+quotes))
		p = h.apply(cfg(all, ""))
		if len(p.Drift) != 1 || p.Drift[0].Address != file(quotes, dots) || len(p.Changes) != 2 || p.Changes[0].Address != file(quotes, dots) ||
			p.Changes[1].Action != engine.Trigger || !slices.Equal(p.Changes[1].TriggeredBy, []string{file(quotes, dots)}) {
			t.Fatalf("got %+v, drift %+v", p.Changes, p.Drift)
		}
		if got := read(quotes, dots); got != moduleRoot+"/"+quotes+"/"+dots {
			t.Fatalf("repaired: %q", got)
		}
		if got := moduleLog(h); got != "6\n" {
			t.Fatalf("logged %q", got)
		}

		// Two copies leave, one of them forgotten by its key.
		from := "module.outer[" + strconv.Quote(dots) + "]"
		p = h.apply(cfg([]string{quotes}, removed(from, "forget")))
		if p.Count(engine.Forget) != 5 || p.Count(engine.Delete) != 5 || p.Count(engine.Trigger) != 1 || len(p.Changes) != 11 {
			t.Fatalf("got %s", summary(p))
		}
		for _, c := range p.Changes {
			if (c.Action == engine.Forget) != strings.HasPrefix(c.Address, from+".") {
				t.Errorf("%s: %s", c.Address, c.Action)
			}
		}
		if got := moduleLog(h); got != "4\n" || h.root("test -e "+quote(moduleRoot+"/"+words)).Run() == nil {
			t.Fatalf("logged %q", got)
		}
		read(dots, words)

		h.apply(cfg(nil, ""))
		if got := moduleLog(h); got != "2\n" {
			t.Fatalf("logged %q", got)
		}
	})
}

// TestModuleWithAProvider: a module names the provider of its types, as the config
// that calls it does, and what it manages with that moves in and out of the module.
func TestModuleWithAProvider(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		install := postgresInstall(h)
		provider := provided("postgres")
		role := func(name string) string {
			return "postgres_role \"app\" {\n  name     = " + name + "\n  createdb = true\n}\n"
		}
		roles := func() string {
			return h.sql("postgres", "select string_agg(rolname || ' ' || rolcreatedb, ', ') from pg_roles where rolname like 'tend%'")
		}
		call := h.graph(provider+install+`
module "db" {
  source     = "./modules/db"
  name       = "tend_app"
  depends_on = [exec.postgresql]
}`, "modules/db/main.hcl", provider+"variable \"name\" {}\n"+role("var.name"))
		if got := summary(h.apply(call)); !strings.HasSuffix(got, " module.db.postgres_role.app:create") {
			t.Fatalf("got %s", got)
		}
		if got := roles(); got != "tend_app true" {
			t.Fatalf("roles: %q", got)
		}
		h.sql("postgres", "alter role tend_app nocreatedb")
		if p := h.apply(call); summary(p) != "module.db.postgres_role.app:update" || len(p.Drift) != 1 {
			t.Fatalf("got %s, drift %+v", summary(p), p.Drift)
		}
		moved(h, h.graph(provider+install+role(`"tend_app"`)), map[string]string{"postgres_role.app": "module.db.postgres_role.app"})
		moved(h, call, map[string]string{"module.db.postgres_role.app": "postgres_role.app"})
		if got := summary(h.apply(h.graph(install))); got != "module.db.postgres_role.app:delete" {
			t.Fatalf("got %s", got)
		}
		if got := roles() + h.sh("ls /var/lib/tend/providers"); got != "" {
			t.Fatalf("left %q", got)
		}
	})
}

// TestModuleService (droplets): a service in a module reloads when a file that
// the caller put in the module's directory changes, and runs on when the call
// is renamed.
func TestModuleService(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		moduleHost(h, "")
		cfg := func(call, sites string) *graph.Graph {
			return h.graph(`
module "`+call+`" {
  source = "./modules/web"
}

module "site" {
  source    = "./modules/site"
  for_each  = {`+sites+`}
  name      = each.key
  text      = each.value
  sites_dir = module.`+call+`.sites_dir
  triggers  = module.`+call+`.service.reload
}`, "modules/site/main.hcl", siteModule, "modules/web/main.hcl", `
directory "sites" {
  path = "/opt/tend-e2e/modules/sites"
}

systemd_service "web" {
  name      = "tend-modules-web"
  unit_file = file("web.service")
}

output "sites_dir" { value = directory.sites.path }

output "service" { value = systemd_service.web }
`, "modules/web/web.service", `[Service]
ExecStart=/usr/bin/sleep infinity
ExecReload=/bin/sh -c 'cd /opt/tend-e2e/modules && echo reload $(cat sites/*) >> log'
[Install]
WantedBy=multi-user.target
`)
		}
		pid := func() string {
			t.Helper()
			return h.sh("systemctl is-enabled tend-modules-web && systemctl is-active tend-modules-web && systemctl show -p MainPID --value tend-modules-web")
		}
		got := summary(h.apply(cfg("web", `a = "one"`)))
		if !strings.HasSuffix(got, " module.web.systemd_service.web:create") || strings.Count(got, ":create") != 5 {
			t.Fatalf("got %s", got)
		}
		before := pid()
		if got := moduleLog(h); !strings.HasPrefix(before, "enabled\nactive\n") || got != "" {
			t.Fatalf("started: %q, logged %q", before, got)
		}

		for _, step := range []struct{ sites, logged string }{
			{`a = "two"`, "reload two\n"},
			{`a = "two", b = "three"`, "reload twothree\n"},
			{`b = "three"`, "reload three\n"},
		} {
			p := h.apply(cfg("web", step.sites))
			if last := p.Changes[len(p.Changes)-1]; last.Address != "module.web.systemd_service.web" || last.Action != engine.Trigger || p.Count(engine.Trigger) != 1 {
				t.Fatalf("%s: got %s", step.sites, summary(p))
			}
			if got := moduleLog(h); got != step.logged {
				t.Fatalf("%s: logged %q, want %q", step.sites, got, step.logged)
			}
		}

		moved(h, cfg("www", `b = "three"`), map[string]string{
			"module.www.directory.sites":     "module.web.directory.sites",
			"module.www.systemd_service.web": "module.web.systemd_service.web",
		})
		if got := pid() + moduleLog(h); got != before {
			t.Fatalf("the service is %q, was %q", got, before)
		}

		h.apply(h.graph(""))
		if got := h.sh("ls " + moduleRoot + "; systemctl show -p LoadState --value tend-modules-web"); got != "log\nnot-found\n" {
			t.Fatalf("left %q", got)
		}
	})
}
