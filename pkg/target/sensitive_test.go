package target

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// An agent that dies can print anything: what the config marks is taken out.
func TestAgentErrorShowsNothingSensitive(t *testing.T) {
	r, _ := fakeRemote(t, `echo "panic: hunter2 in x" >&2; exit 2`)
	g := &graph.Graph{Resources: []graph.Resource{{Type: "exec", Name: "x", Spec: json.RawMessage(`{"command":"echo hunter2"}`), Sensitive: []string{"command"}, Secrets: []string{"hunter2"}}}}
	if _, err := r.Plan(context.Background(), g); err == nil || !strings.HasSuffix(err.Error(), "panic: (sensitive) in x") {
		t.Errorf("err = %v", err)
	}
}

// The clear plan comes beside the plan, and is not in the JSON of that.
func TestReveal(t *testing.T) {
	r, _ := fakeRemote(t, `echo '{"plan":{"drift":[],"changes":[]},"clear":{"drift":[],"changes":[{"id":"hunter2"}]}}'`)
	r.Reveal = true
	p, err := r.Plan(context.Background(), &graph.Graph{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Clear == nil || len(p.Clear.Changes) != 1 || p.Clear.Changes[0].ID != "hunter2" {
		t.Errorf("clear: %+v", p.Clear)
	}
	if raw, _ := json.Marshal(p); strings.Contains(string(raw), "hunter2") {
		t.Errorf("%s", raw)
	}
}
