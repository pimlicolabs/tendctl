package fleet

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
)

// A saved plan goes through JSON and is applied to the hosts that need it, and
// to no other. A host that has no plan in it, or one with problems, fails.
func TestSaveAndApprove(t *testing.T) {
	r, hosts := run(t, 7, Options{Parallel: 1, KeepGoing: true})
	hosts[1].planErr = errors.New("exec.x: no answer")
	hosts[2].problem = true
	hosts[3].done = true
	hosts[6].forgot = true
	r.results[4].Host.Values["nam"] = Value{}
	saved := Save(r.Plan(t.Context()))
	raw, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	const change = `{"address":"file.x","type":"","id":"","action":"create"}`
	if want := `{"hosts":[{"name":"a","plan":{"drift":null,"changes":[` + change + `]}},` +
		`{"name":"b","error":"exec.x: no answer"},` +
		`{"name":"c","plan":{"drift":null,"changes":[` + change + `],"problems":[{"address":"file.x","message":"decide"}]}},` +
		`{"name":"d","plan":{"drift":null,"changes":null}},` +
		`{"name":"e","error":"the config has errors"},` +
		`{"name":"f","plan":{"drift":null,"changes":[` + change + `]}},` +
		`{"name":"g","plan":{"drift":null,"changes":null,"forgotten":["file.old"]}}]}`; string(raw) != want {
		t.Errorf("got\n%s\nwant\n%s", raw, want)
	}
	var read SavedPlan
	if err := json.Unmarshal(raw, &read); err != nil || !reflect.DeepEqual(&read, saved) {
		t.Fatalf("%v: %+v, want %+v", err, read, saved)
	}

	// The next run, in which nothing is wrong with b any more, but the config
	// of f is, and which has a host more.
	r, hosts = run(t, 8, Options{Parallel: 1, KeepGoing: true})
	r.results[5].Host.Values["nam"] = Value{}
	hosts[6].forgot = true
	const failed = "b: it has no saved plan, because planning it failed: exec.x: no answer, " +
		"c: the plan has problems:\n\nfile.x: decide, d: planned, " +
		"e: it has no saved plan, because planning it failed: the config has errors, " +
		"f: the config has errors, "
	const missing = "h: it is not in the saved plan"
	results := r.Approve(t.Context(), &read)
	if got := states(results); got != "a: planned, "+failed+"g: planned, "+missing {
		t.Error(got)
	}
	if results[0].Plan != read.Hosts[0].Plan || results[2].Plan != read.Hosts[2].Plan || results[5].Plan != nil || !results[5].Diags.HasErrors() {
		t.Error("a and c must have their saved plans, and f its diagnostics")
	}
	if got := states(r.Apply(t.Context(), ignoreEvent, ignoreDone)); got != "a: applied, "+failed+"g: applied, "+missing {
		t.Error(got)
	}
	for i, h := range hosts {
		if got := h.facts.Load(); (got == 1) != (i == 0 || i == 5 || i == 6) {
			t.Errorf("%s: connected to %d times", h.name, got)
		}
		if got := h.applies.Load(); (got == 1) != (i == 0 || i == 6) {
			t.Errorf("%s: applied %d times", h.name, got)
		}
	}
}

func TestApproveAnotherState(t *testing.T) {
	r, hosts := run(t, 2, Options{State: "apps"})
	saved := &SavedPlan{Hosts: []SavedHost{
		{Name: "a", Plan: &engine.Plan{}},
		{Name: "b", Plan: &engine.Plan{State: "apps"}},
	}}
	results := r.Approve(t.Context(), saved)
	if !errors.Is(results[0].Err, engine.ErrPlanChanged) || results[1].Err != nil {
		t.Fatalf("default: %v, apps: %v", results[0].Err, results[1].Err)
	}
	if hosts[0].facts.Load() != 0 {
		t.Fatal("connected to a host with a plan for another state")
	}
}

func TestSelectSaved(t *testing.T) {
	r, _ := run(t, 3, Options{})
	f := r.results[0].Host.fleet
	saved := func(names ...string) *SavedPlan {
		s := &SavedPlan{}
		for _, name := range names {
			s.Hosts = append(s.Hosts, SavedHost{Name: name, Plan: &engine.Plan{}})
		}
		return s
	}
	hosts, err := f.SelectSaved(saved("c", "a"))
	if err != nil || len(hosts) != 2 || hosts[0] != f.Hosts[0] || hosts[1] != f.Hosts[2] {
		t.Errorf("%v, %v", hosts, err)
	}
	if _, err := f.SelectSaved(saved("a", "x", "all")); err == nil || err.Error() != "fleet.hcl has no host \"x\", which the saved plan has\nfleet.hcl has no host \"all\", which the saved plan has" {
		t.Error(err)
	}
}
