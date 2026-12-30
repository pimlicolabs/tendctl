package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecEphemeral(t *testing.T) {
	x := newExecs(t)
	const clean = `test -z "$PASS" && test "$PUBLIC" = yes && ! read line`
	src := fmt.Sprintf(`exec "login" {
  user = %q
  command = "cat > DIR/in && echo \"$PASS-$PUBLIC\" > DIR/out"
  stdin = ephemeral(file("DIR/key"))
  env = { PUBLIC = "yes", PASS = ephemeral(env("TEND_TEST_PASS")) }
  unless = %q
  undo = %q
}`, x.user, clean+" && test -e DIR/out", clean+" && echo undo >> DIR/log")
	key := filepath.Join(x.dir, "key")
	saved := x.plan("without the key", src)
	raw, err := json.Marshal(saved)
	if err != nil || strings.Contains(string(raw), "hmac:") || !strings.Contains(string(raw), "env.PASS") || !strings.Contains(string(raw), "stdin") {
		t.Fatalf("saved: %s %v", raw, err)
	}
	var approved Plan
	if err := json.Unmarshal(raw, &approved); err != nil {
		t.Fatal(err)
	}
	g := x.graph(src)
	t.Setenv("TEND_TEST_PASS", hunter)
	if _, err := x.e.Apply(t.Context(), g, &approved); err == nil || !strings.Contains(err.Error(), "stdin") {
		t.Fatalf("missing key: %v", err)
	}
	if err := os.WriteFile(key, []byte(hunter3), 0600); err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{
		strings.Replace(src, "cat >", "cat - > ", 1),
		strings.Replace(src, "PASS = ephemeral", "OTHER = ephemeral", 1),
	} {
		if _, err := x.e.Apply(t.Context(), x.graph(other), &approved); !errors.Is(err, ErrPlanChanged) {
			t.Fatalf("edited command or destination: %v", err)
		}
	}
	if _, err := x.e.Apply(t.Context(), g, &approved); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"in": hunter3, "out": hunter + "-yes\n"} {
		if got, err := os.ReadFile(filepath.Join(x.dir, file)); err != nil || string(got) != want {
			t.Errorf("wrong %s: %v", file, err)
		}
	}
	t.Setenv("TEND_TEST_PASS", hunter3)
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	x.step("rotated and removed", src, "", "")
	state, err := x.e.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	x.search(string(raw))
	x.step("undo", "", "exec.login:delete", "undo")
}

// A password that used to be sensitive can be dropped from the current
// record, even when we no longer have it. A new password never resets it.
func TestExecToEphemeral(t *testing.T) {
	x := newExecs(t)
	src := x.exec("user", "added", "creates = \"DIR/added\"\n env = { ACCOUNT = \"a\", OC_PASS = var.s }")
	x.step("initial", src, "exec.user:create", "run added")
	src = strings.Replace(src, "OC_PASS = var.s", `OC_PASS = ephemeral(file("absent"))`, 1)
	x.step("switch", src, "exec.user:update", "")
	st, err := x.e.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	x.search(string(raw))
	x.step("new source", strings.Replace(src, "absent", "other", 1), "", "")
}

func TestEphemeralTriggerAndFailure(t *testing.T) {
	x := newExecs(t)
	src := fmt.Sprintf(`file "f" {
  path = "DIR/f"
  content = "one"
  OWN
}
exec "x" {
  user = %q
  unless = "true"
  command = "cat && echo $PASS && echo details && exit 1"
  env = { PASS = ephemeral(var.s) }
  stdin = ephemeral("another input")
  triggered_by = file.f
  irreversible = true
}`, x.user)
	p, err := x.e.Apply(t.Context(), x.graph(src), nil)
	x.said(p, err)
	if err == nil || !strings.Contains(err.Error(), "(output hidden)") || strings.Contains(err.Error(), "details") || strings.Contains(err.Error(), "another input") {
		t.Fatalf("trigger: %v", err)
	}
	x.vars["s"] = hunter3
	src = strings.Replace(src, "cat && echo $PASS && echo details && exit 1", "echo run >> DIR/log", 1)
	x.step("retry", src, "exec.x:update", "run")
}
