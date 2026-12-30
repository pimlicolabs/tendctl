package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

// tendTest returns a function that runs tend test on the image of h, and returns
// the name of the container that it started, or "" for none. The container is
// deleted at the end of the test.
func tendTest(t *testing.T, h *host) func(args ...string) (container, out string, code int) {
	t.Helper()
	// This docker notes what it is told to do, which names the container.
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	ran := filepath.Join(bin, "ran")
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"$*\" >> "+ran+"\nexec "+docker+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
	started := regexp.MustCompile(`tend-test-[0-9a-f]+`)
	return func(args ...string) (container, out string, code int) {
		t.Helper()
		os.Remove(ran)
		out, stderr, code := tend(t, env, append([]string{"test", "--image", h.image()}, args...)...)
		log, _ := os.ReadFile(ran)
		if container = started.FindString(string(log)); container != "" {
			t.Cleanup(func() { exec.Command("docker", "rm", "-f", "-v", container).Run() })
		}
		return container, out + stderr, code
	}
}

// A container of tend test does not run systemd: tend test says so before it
// makes one, or once its facts bring in what needs systemd.
func TestTestWithoutSystemd(t *testing.T) {
	onFleet(t, 1, func(t *testing.T, h []*host) {
		test := tendTest(t, h[0])
		const service = "systemd_service \"app\" {\n  name = \"app\"\n  running = true\n  "
		const says = "Error: tend test cannot apply systemd_service.app: a container of tend test does not run systemd\n" +
			"Check this config on a real host: tend apply, then tend plan --detailed-exitcode\n"
		plain := "file \"a\" {\n  path = \"/srv/a\"\n  content = \"x\"\n}\n"

		if container, out, code := test("-c", h[0].config(plain+service+"}")); code != 1 || container != "" || out != says {
			t.Fatalf("exit %d, container %q: %s", code, container, out)
		}

		container, out, code := test("-c", h[0].config(plain+service+"when = host.os.family != \"none\"\n}"))
		if code != 1 || container == "" || out != says {
			t.Fatalf("exit %d, container %q: %s", code, container, out)
		}
		if err := exec.Command("docker", "inspect", container).Run(); err == nil {
			t.Fatalf("it left %s", container)
		}

		for _, more := range []string{"", service + "when = host.os.family == \"none\"\n}"} {
			container, out, code := test("-c", h[0].config(plain+more))
			has(t, out, "file.a", "\nPass: applied, and a second plan is empty.\n")
			if code != 0 || container == "" {
				t.Fatalf("exit %d, container %q: %s", code, container, out)
			}
		}
	})
}

// A second config that is to have a state of its own must not be applied to the
// host's: that would delete what the first one made.
func TestStateDirOfAnotherHost(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		const dir = "/srv/tend-state-dir"
		config := func(name string) string {
			return h.config(`
file "` + name + `" {
  path    = "` + dir + `/` + name + `"
  content = "x"
}`)
		}
		one, two := config("one"), config("two")
		for name, r := range h.routes() {
			t.Run(name, func(t *testing.T) {
				h.sh("rm -rf " + dir + " && mkdir " + dir)
				defer h.sh("rm -rf " + dir)
				run := func(want int, args ...string) string {
					t.Helper()
					out, stderr, code := tend(t, r.env, slices.Concat(args, r.flags)...)
					if code != want {
						t.Fatalf("%q: exit %d: %s%s", args, code, out, stderr)
					}
					return stderr
				}
				run(0, "apply", "-y", "-c", one)
				for _, args := range [][]string{{"plan"}, {"apply", "-y"}, {"import", "file.two"}} {
					has(t, run(1, append(args, "-c", two, "--state-dir", dir+"/state")...), "Error: --state-dir cannot be used with "+r.flags[0]+": ", "in /var/lib/tend\n")
				}
				if got := h.sh("ls -A " + dir); got != "one\n" {
					t.Fatalf("on the host: %q", got)
				}
				run(0, "plan", "--detailed-exitcode", "-c", one)
				run(0, "apply", "-y", "-c", h.config(""))
			})
		}
	})
}

// Independent configs can use the same resource address. An import and a
// removal in the application state leave the administrator's file alone.
func TestNamedStates(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("named-states")
		config := func(name string) string {
			return h.config(`
file "same" {
  path    = "` + dir + `/` + name + `"
  content = "x"
}`)
		}
		base, app := config("base"), config("app")
		r := h.route()
		run := func(args ...string) string {
			t.Helper()
			out, stderr, code := tend(t, r.env, slices.Concat(args, r.flags)...)
			if code != 0 {
				t.Fatalf("%q: exit %d: %s%s", args, code, out, stderr)
			}
			return out
		}
		run("apply", "-y", "-c", base)
		h.fixture("touch "+dir+"/app", "rm -f "+dir+"/app")
		run("import", "--state", "apps", "-c", app, "file.same")
		run("apply", "-y", "--state", "apps", "-c", app)
		run("plan", "--detailed-exitcode", "--state", "default", "-c", base)
		has(t, run("plan", "--json", "--detailed-exitcode", "--state", "apps", "-c", app), `"state": "apps"`)
		if !h.exists(h.stateDir()+"/states/apps/state.json") || h.sh("cat "+dir+"/base "+dir+"/app") != "xx" {
			t.Fatal("expected two files and a separate application state")
		}
		run("apply", "-y", "--state", "apps", "-c", h.config(""))
		if h.exists(dir+"/app") || !h.exists(dir+"/base") {
			t.Fatal("only the imported file should be gone")
		}
		run("plan", "--detailed-exitcode", "-c", base)
	})
}

// A directory without a config, such as the wrong one, must not be applied as an
// empty config: that would delete what the right one made. One with an empty file
// is an empty config.
func TestConfigDirectoryWithoutFiles(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("no-config")
		configs := writeTree(t, map[string]string{
			"app/main.hcl":        "file \"app\" {\n  path    = \"" + dir + "/app\"\n  content = \"x\"\n}\n",
			"backup/main.hcl.bak": "",
			"empty/main.hcl":      "",
		})
		r := h.route()
		run := func(want int, command, config string, more ...string) string {
			t.Helper()
			out, stderr, code := tend(t, r.env, slices.Concat([]string{command, "-c", filepath.Join(configs, config)}, more, r.flags)...)
			if code != want {
				t.Fatalf("%s of %s: exit %d: %s%s", command, config, code, out, stderr)
			}
			return out + stderr
		}
		run(0, "apply", "app", "-y")
		for _, more := range [][]string{{"-y"}, {"-y", "-c", filepath.Join(configs, "app")}} {
			has(t, run(1, "apply", "backup", more...), "Error: config directory "+configs+"/backup: it has no *.hcl files: if it is meant to be empty, put an empty main.hcl in it\n")
		}
		has(t, run(0, "plan", "app", "--detailed-exitcode"), "No changes")
		has(t, run(0, "apply", "empty", "-y"), "- file.app ("+dir+"/app)")
		if h.exists(dir + "/app") {
			t.Fatal("not deleted")
		}
	})
}
