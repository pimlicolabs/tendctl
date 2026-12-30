package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// fires returns "<source>:<action>" of what triggers the resource at addr.
func fires(t *testing.T, g *graph.Graph, addr string) string {
	t.Helper()
	for _, r := range g.Resources {
		if r.Address() != addr {
			continue
		}
		var out []string
		for _, src := range r.TriggeredBy {
			out = append(out, src+":"+r.TriggerActions[src])
		}
		if len(r.TriggerActions) > len(r.TriggeredBy) {
			t.Errorf("%s has actions %v for %v", addr, r.TriggerActions, r.TriggeredBy)
		}
		return strings.Join(out, " ")
	}
	t.Fatalf("no %s", addr)
	return ""
}

// svc is a module with a service behind an output, and what makes a program.
const svc = `
file "conf" { path = "/conf" }
systemd_service "s" {
  name        = "s"
  running     = true
  reloaded_by = file.conf
}
exec "run" {
  command      = "true"
  creates      = "/x"
  irreversible = true
}
output "service" { value = systemd_service.s }
output "conf" { value = file.conf }
output "run" { value = exec.run }
output "name" { value = systemd_service.s.name }
`

const services = `
module "m" { source = "./m" }
module "many" {
  source   = "./m"
  for_each = ["a", "b"]
}
file "x" { path = "/x" }
file "y" { path = "/y" }
file "each" {
  for_each = ["a", "b"]
  path     = "/${each.key}"
}
systemd_service "each" {
  for_each = ["a", "b"]
  name     = each.key
  running  = true
}
exec "run" {
  command      = "true"
  creates      = "/x"
  irreversible = true
}
`

// What triggers a resource of a type that names its actions says which one it
// fires, from both sides.
func TestTriggerActions(t *testing.T) {
	service := func(lists string) string {
		return "systemd_service \"s\" {\n name = \"s\"\n running = true\n" + lists + "\n}\n"
	}
	from := func(triggers string) string { return "file \"f\" {\n path = \"/f\"\n triggers = " + triggers + "\n}\n" }
	for name, c := range map[string]struct {
		src  string
		want map[string]string
	}{
		"both arguments": {service("reloaded_by = [file.x]\nrestarted_by = [file.y]"),
			map[string]string{"systemd_service.s": "file.x:reload file.y:restart"}},
		"one resource in both": {service("reloaded_by = [file.x]\nrestarted_by = [file.x]"),
			map[string]string{"systemd_service.s": "file.x:restart"}},
		"a block and one of its instances": {service("reloaded_by = file.each\nrestarted_by = file.each[\"a\"]"),
			map[string]string{"systemd_service.s": `file.each:reload file.each["a"]:restart`}},
		"a module and an output of it": {service("reloaded_by = module.m\nrestarted_by = module.m.conf"),
			map[string]string{"systemd_service.s": "module.m:reload module.m.file.conf:restart"}},
		"a program": {"supervisor_program \"p\" {\n name = \"p\"\n command = \"true\"\n signaled_by = file.x\n restarted_by = file.y\n}",
			map[string]string{"supervisor_program.p": "file.x:signal file.y:restart"}},
		"triggers": {service("") + from("[systemd_service.s.reload]"),
			map[string]string{"systemd_service.s": "file.f:reload"}},
		"triggers, both actions": {service("") + from("[systemd_service.s.restart, systemd_service.s.reload]"),
			map[string]string{"systemd_service.s": "file.f:restart"}},
		"triggers and the argument": {service("restarted_by = file.f\nreloaded_by = file.x") + from("systemd_service.s.reload"),
			map[string]string{"systemd_service.s": "file.f:restart file.x:reload"}},
		"triggers an instance": {from(`[systemd_service.each["b"].restart]`),
			map[string]string{`systemd_service.each["a"]`: "", `systemd_service.each["b"]`: "file.f:restart"}},
		"triggers every instance": {from("[systemd_service.each.reload]"),
			map[string]string{`systemd_service.each["a"]`: "file.f:reload", `systemd_service.each["b"]`: "file.f:reload"}},
		"triggers an output": {from("[module.m.service.restart]"),
			map[string]string{"module.m.systemd_service.s": "file.f:restart module.m.file.conf:reload"}},
		"triggers an output of a copy": {from(`[module.many["a"].service.restart]`), map[string]string{
			`module.many["a"].systemd_service.s`: `file.f:restart module.many["a"].file.conf:reload`,
			`module.many["b"].systemd_service.s`: `module.many["b"].file.conf:reload`}},
		"triggers an output of every copy": {from("[module.many.service.restart]"), map[string]string{
			`module.many["a"].systemd_service.s`: `file.f:restart module.many["a"].file.conf:reload`,
			`module.many["b"].systemd_service.s`: `file.f:restart module.many["b"].file.conf:reload`}},
		"triggers on a call": {service("") + "module \"n\" {\n source = \"./m\"\n triggers = [systemd_service.s.reload, module.m.service.restart, exec.run]\n}", map[string]string{
			"systemd_service.s":          "module.n:reload",
			"module.m.systemd_service.s": "module.m.file.conf:reload module.n:restart",
			"exec.run":                   "module.n:"}},
		"a type with one action": {from("[exec.run, module.m.run]"),
			map[string]string{"exec.run": "file.f:", "module.m.exec.run": "file.f:"}},
	} {
		t.Run(name, func(t *testing.T) {
			g := loaded(t, map[string]string{"config/main.hcl": services + c.src, "config/m/main.hcl": svc}, Options{})
			for _, addr := range slices.Sorted(maps.Keys(c.want)) {
				if got := fires(t, g, addr); got != c.want[addr] {
					t.Errorf("%s: %q, want %q", addr, got, c.want[addr])
				}
			}
			if err := g.Validate(); err != nil {
				t.Error(err)
			}
		})
	}
}

// One address needs no brackets, in every list: it means the same.
func TestOneAddressWithoutBrackets(t *testing.T) {
	const service = "systemd_service \"t\" {\n name = \"t\"\n running = true\n %s\n}"
	const file = "file \"t\" {\n path = \"/t\"\n %s\n}"
	const call = "module \"t\" {\n source = \"./m\"\n %s\n}"
	const run = "exec \"t\" {\n command = \"true\"\n creates = \"/t\"\n irreversible = true\n %s\n}"
	const program = "supervisor_program \"t\" {\n name = \"t\"\n command = \"true\"\n %s\n}"
	const output = "file \"t\" {\n path = \"/t\"\n content = module.o.x\n}\nmodule \"o\" { source = \"./o\" }"
	sources := []string{"file.x", `file.each["a"]`, "file.each", "module.m", "module.m.conf", `module.many["a"].conf`}
	actions := []string{"systemd_service.each.reload", `systemd_service.each["a"].restart`, "module.m.service.reload", `module.many["b"].service.restart`, "exec.run", "module.m.run"}
	for _, c := range []struct {
		argument, in string
		addresses    []string
	}{
		{"depends_on", file, sources},
		{"depends_on", call, sources},
		{"triggered_by", run, sources},
		{"reloaded_by", service, sources},
		{"restarted_by", service, sources},
		{"signaled_by", program, sources},
		{"restarted_by", program, sources},
		{"triggers", file, actions},
		{"triggers", call, actions},
	} {
		load := func(value string) *graph.Graph {
			return loaded(t, map[string]string{
				"config/main.hcl":   services + fmt.Sprintf(c.in, c.argument+" = "+value),
				"config/m/main.hcl": svc,
			}, Options{})
		}
		for _, addr := range c.addresses {
			bare, list := load(addr), load("["+addr+"]")
			same(t, c.argument+" = "+addr, edges(bare), edges(list))
			for _, r := range list.Resources {
				if got, want := fires(t, bare, r.Address()), fires(t, list, r.Address()); got != want {
					t.Errorf("%s = %s: %s is triggered by %q, want %q", c.argument, addr, r.Address(), got, want)
				}
			}
			if slices.Equal(edges(bare), edges(load("[]"))) {
				t.Errorf("%s = %s adds nothing", c.argument, addr)
			}
		}
		for _, value := range []string{`"file.x"`, "1", "null", "concat([file.x], [])", "true ? file.x : file.y", "file", "[[file.x]]"} {
			got := failed(t, map[string]string{
				"config/main.hcl":   services + fmt.Sprintf(c.in, c.argument+" = "+value),
				"config/m/main.hcl": svc,
			}, Options{Facts: testFacts})
			if !strings.Contains(got, notReference) || strings.Contains(got, notList) == strings.HasPrefix(value, "[") {
				t.Errorf("%s = %s: %q", c.argument, value, got)
			}
		}
	}
	// The depends_on of an output is one too.
	for _, list := range []string{"file.y", "[file.y]"} {
		g := loaded(t, map[string]string{
			"config/main.hcl":   output,
			"config/o/main.hcl": "file \"y\" { path = \"/y\" }\noutput \"x\" {\n value = \"x\"\n depends_on = " + list + "\n}",
		}, Options{})
		same(t, list, edges(g), []string{"file.t: module.o.file.y |"})
	}
}

// Every error of a trigger says what to write.
func TestTriggerActionErrors(t *testing.T) {
	service := func(body string) string {
		return "systemd_service \"s\" {\n name = \"s\"\n running = true\n " + body + "\n}\n"
	}
	file := func(body string) string { return "file \"f\" {\n path = \"/f\"\n " + body + "\n}\n" }
	const program = "supervisor_program \"p\" {\n name = \"p\"\n command = \"true\"\n signal = \"HUP\"\n}\n"
	for name, c := range map[string]struct{ src, want string }{
		"triggered_by on a service": {service("triggered_by = [file.x]"),
			"main.hcl:4,2-14: systemd_service resources name their trigger actions, and triggered_by does not say which one to run: list each resource in reloaded_by to reload, or in restarted_by to restart"},
		"triggered_by on a program": {"supervisor_program \"p\" {\n name = \"p\"\n command = \"true\"\n triggered_by = file.x\n}\n",
			"list each resource in signaled_by to signal, or in restarted_by to restart"},
		"trigger_action": {service("trigger_action = \"reload\""),
			"main.hcl:4,2-16: systemd_service no longer takes trigger_action: list what reloads the unit in reloaded_by, and what restarts it in restarted_by"},
		"trigger_signal": {"supervisor_program \"p\" {\n name = \"p\"\n command = \"true\"\n trigger_signal = \"HUP\"\n}\n",
			"main.hcl:4,2-16: supervisor_program no longer takes trigger_signal: name the signal in signal, and list what sends it in signaled_by"},
		"no action": {file("triggers = [systemd_service.each]"),
			"main.hcl:3,14-34: systemd_service resources name their trigger actions: say which one file.f fires, with systemd_service.each.reload or systemd_service.each.restart"},
		"no action, an instance": {file(`triggers = systemd_service.each["a"]`),
			`with systemd_service.each["a"].reload or systemd_service.each["a"].restart`},
		"no action, but a key": {file(`triggers = systemd_service.s["reload"]`) + service(""),
			"say which one file.f fires, with systemd_service.s.reload or systemd_service.s.restart"},
		"what triggers a module": {"module \"n\" {\n source = \"./m\"\n restarted_by = file.x\n}\n",
			"main.hcl:3,2-14: module.n cannot take restarted_by: a module has no trigger action. In what should trigger it, set triggers"},
		"no action, an output": {file("triggers = [module.m.service]"),
			"say which one file.f fires, with module.m.service.reload or module.m.service.restart"},
		"no action, on a call": {"module \"n\" {\n source = \"./m\"\n triggers = [module.m.service]\n}\n",
			"say which one module.n fires, with module.m.service.reload or module.m.service.restart"},
		"another action": {file("triggers = [systemd_service.each.stop]"),
			`systemd_service resources have no trigger action "stop": write systemd_service.each.reload or systemd_service.each.restart`},
		"the action of another type": {program + file("triggers = supervisor_program.p.reload"),
			`supervisor_program resources have no trigger action "reload": write supervisor_program.p.signal or supervisor_program.p.restart`},
		"an action of a type with one": {file("triggers = [exec.run.restart]"),
			"exec resources have one trigger action, which has no name: write exec.run, without .restart"},
		"the same, an output": {file("triggers = [module.m.run.restart]"),
			"write module.m.run, without .restart"},
		"the same, on a call": {"module \"n\" {\n source = \"./m\"\n triggers = exec.run.restart\n}\n",
			"write exec.run, without .restart"},
		"an action of a type with none": {file("triggers = [file.x.restart]"),
			"file resources have no trigger action, so file.f cannot trigger file.x"},
		"a type with none, from a service": {service("triggers = [file.x]"),
			"so systemd_service.s cannot trigger file.x; to react to its changes, list it in reloaded_by or restarted_by"},
		"after an action": {file("triggers = [systemd_service.each.reload.now]"),
			"systemd_service.each is the resource: remove what follows it"},
		"an output that is an attribute": {file("triggers = [module.m.name.reload]"),
			"module.m.name is a value, not a resource: name an output that is a resource (conf, run, service)"},
		"an action in depends_on": {file("depends_on = [systemd_service.each.reload]"),
			"systemd_service.each is the resource: remove .reload, which only an entry of triggers takes"},
		"an action in restarted_by": {service("restarted_by = systemd_service.each.restart"),
			"systemd_service.each is the resource: remove .restart, which only an entry of triggers takes"},
		"an attribute in reloaded_by": {service("reloaded_by = [file.x.path]"),
			"file.x is the resource: remove what follows it"},
		"an argument of another type": {"exec \"e\" {\n command = \"true\"\n creates = \"/e\"\n irreversible = true\n restarted_by = [file.x]\n}\n",
			`An argument named "restarted_by" is not expected here`},
	} {
		got := failed(t, map[string]string{"config/main.hcl": c.src + services, "config/m/main.hcl": svc}, Options{Facts: testFacts})
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
