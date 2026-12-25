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

// ssh quotes its options in spellings of its own, so nothing that it writes is
// shown when one is hidden: before the agent runs, and when that is cut off.
func TestHideClient(t *testing.T) {
	const wrote = "no such identity: /root/.ssh/hunter2: No such file"
	for what, c := range map[string]struct{ id, agent, want string }{
		"connecting": {"echo '" + wrote + "' >&2; exit 255", "", "exit status 255: " + clientHidden},
		"the agent":  {"echo 0", "echo '" + wrote + "' >&2; exit 2", "exit status 2: " + clientHidden},
		"no words":   {"exit 255", "", "exit status 255"},
	} {
		for _, hide := range []bool{true, false} {
			r, s := fakeRemote(t, c.agent)
			s.command(t, "id", c.id)
			r.HideClient = hide
			_, err := r.Plan(context.Background(), &graph.Graph{})
			if err == nil {
				t.Fatalf("%s: no error", what)
			}
			if hide && (!strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "hunter2")) {
				t.Errorf("%s: err = %v\nwant %s", what, err, c.want)
			}
			if !hide && what != "no words" && !strings.Contains(err.Error(), wrote) {
				t.Errorf("%s, shown: err = %v", what, err)
			}
		}
	}
}

// A LocalCommand among the options writes where the host's answer comes.
func TestHideClientStdout(t *testing.T) {
	r, s := fakeRemote(t, "")
	s.command(t, "id", "echo HUNTER2 is here")
	r.HideClient = true
	_, err := r.Plan(context.Background(), &graph.Graph{})
	if err == nil || !strings.HasSuffix(err.Error(), "unexpected answer from uname: "+clientHidden) || strings.Contains(err.Error(), "HUNTER2") {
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
