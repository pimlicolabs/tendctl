package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each copy keeps its own expression, including a file that does not
// exist when the config is read. Neither references nor the graph carry it.
func TestEphemeralInputs(t *testing.T) {
	dir := write(t, map[string]string{"main.hcl": `
exec "user" {
  for_each = toset(["alice", "bob"])
  command = "add"
  unless = "check"
  undo = "disable"
  stdin = ephemeral(sensitive("${each.key}\n"))
  env = {
    ACCOUNT = each.key
    OC_PASS = ephemeral(trimspace(file("${each.key}.key")))
  }
}
file "public" {
  path = "/test"
  content = jsonencode(exec.user["bob"].env)
}`})
	g, msg := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
	if msg != "" {
		t.Fatal(msg)
	}
	if got := spec(t, g, "file.public")["content"]; got != `{"ACCOUNT":"bob"}` {
		t.Fatal(got)
	}
	for _, name := range []string{"bob", "alice"} {
		r := resourceOf(t, g, `exec.user["`+name+`"]`)
		if r.Ephemeral == nil {
			t.Fatal("no inputs")
		}
		if _, err := r.Ephemeral(); err == nil || !strings.Contains(err.Error(), "env.OC_PASS") {
			t.Fatalf("missing file: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".key"), []byte(hunter+name+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		values, err := r.Ephemeral()
		if err != nil || values["stdin"] != name+"\n" || values["env.OC_PASS"] != hunter+name {
			t.Fatalf("wrong inputs for %s: %v", name, err)
		}
	}
	raw, err := json.Marshal(g)
	if err != nil || strings.Contains(string(raw), hunter) || strings.Contains(string(raw), ".key") {
		t.Fatalf("graph: %s %v", raw, err)
	}
}

func TestEphemeralRestricted(t *testing.T) {
	for _, src := range []string{
		`locals { secret = ephemeral("hunter2-Secret") }`,
		`file "a" { path = ephemeral("hunter2-Secret") }`,
		`exec "a" { command = "echo ${ephemeral("hunter2-Secret")}" }`,
		`exec "a" { undo = ephemeral("hunter2-Secret") }`,
		`exec "a" { unless = try(ephemeral("hunter2-Secret"), true) }`,
		`exec "a" { stdin = trimspace(ephemeral("hunter2-Secret")) }`,
		`exec "a" { stdin = ephemeral(ephemeral("hunter2-Secret")) }`,
		`exec "a" { env = { A = false ? ephemeral("hunter2-Secret") : "" } }`,
		`exec "a" { env = ephemeral({ K = "hunter2-Secret" }) }`,
		`exec "a" { env = { (each.key) = ephemeral("hunter2-Secret") } }`,
		`exec "a" { env = { A = ephemeral("hunter2-Secret"), A = "other" } }`,
		`exec "a" { stdin = ephemeral() }`,
		`exec "a" { stdin = ephemeral(["hunter2-Secret"]...) }`,
	} {
		dir := write(t, map[string]string{"main.hcl": src})
		if msg := printed(t, Options{Dirs: []string{dir}, Facts: testFacts}); !strings.Contains(msg, "ephemeral") || strings.Contains(msg, hunter) {
			t.Errorf("%s: %s", src, msg)
		}
	}
}

func TestEphemeralReference(t *testing.T) {
	for _, attr := range []string{"stdin", "env.PASSWORD"} {
		dir := write(t, map[string]string{"main.hcl": `
exec "x" {
  command = "run"
  unless = "done"
  irreversible = true
  stdin = ephemeral("hunter2-Secret")
  env = { PASSWORD = ephemeral("hunter2-Secret") }
}
file "copy" {
  path = "/test"
  content = exec.x.` + attr + `
}`})
		if msg := printed(t, Options{Dirs: []string{dir}, Facts: testFacts}); msg == "" || strings.Contains(msg, hunter) {
			t.Errorf("%s: %s", attr, msg)
		}
	}
}

func TestEphemeralBadInput(t *testing.T) {
	for _, expr := range []string{`null`, `["hunter2-Secret"]`, `file("hunter2-Secret")`, `regex("hunter2-Secret", "does not match")`} {
		dir := write(t, map[string]string{"main.hcl": fmt.Sprintf(`exec "x" {
  command = "cat"
  stdin = ephemeral(%s)
  creates = "/result"
  irreversible = true
}`, expr)})
		g, msg := load(t, Options{Dirs: []string{dir}, Facts: testFacts})
		if msg != "" {
			t.Fatal(msg)
		}
		_, err := g.Resources[0].Ephemeral()
		if err == nil || !strings.Contains(err.Error(), "stdin") || strings.Contains(err.Error(), hunter) {
			t.Errorf("%s: %v", expr, err)
		}
	}
}
