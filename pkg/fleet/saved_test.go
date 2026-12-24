package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// A saved plan goes through JSON and is applied to the hosts that need it, and
// to no other. A host that has no plan in it, or one with problems, fails.
func TestSaveAndApprove(t *testing.T) {
	r, hosts := run(t, 6, Options{Parallel: 1, KeepGoing: true})
	hosts[1].factsErr = fmt.Errorf("connect to b: %w", target.ErrUnreachable)
	hosts[2].problem = true
	hosts[3].done = true
	r.results[4].Host.Values["nam"] = Value{}
	saved := Save(r.Plan(t.Context()))
	raw, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	const change = `{"address":"file.x","type":"","id":"","action":"create"}`
	if want := `{"hosts":[{"name":"a","plan":{"drift":null,"changes":[` + change + `]}},` +
		`{"name":"b","error":"connect to b: host unreachable"},` +
		`{"name":"c","plan":{"drift":null,"changes":[` + change + `],"problems":[{"address":"file.x","message":"decide"}]}},` +
		`{"name":"d","plan":{"drift":null,"changes":null}},` +
		`{"name":"e","error":"the config has errors"},` +
		`{"name":"f","plan":{"drift":null,"changes":[` + change + `]}}]}`; string(raw) != want {
		t.Errorf("got\n%s\nwant\n%s", raw, want)
	}
	var read SavedPlan
	if err := json.Unmarshal(raw, &read); err != nil || !reflect.DeepEqual(&read, saved) {
		t.Fatalf("%v: %+v, want %+v", err, read, saved)
	}

	// The next run, in which nothing is wrong with b any more, but the config
	// of f is, and which has a host more.
	r, hosts = run(t, 7, Options{Parallel: 1, KeepGoing: true})
	r.results[5].Host.Values["nam"] = Value{}
	const failed = "b: it has no saved plan, because planning it failed: connect to b: host unreachable, " +
		"c: the plan needs decisions:\n\nfile.x: decide, d: planned, " +
		"e: it has no saved plan, because planning it failed: the config has errors, " +
		"f: the config has errors, g: it is not in the saved plan"
	results := r.Approve(t.Context(), &read)
	if got := states(results); got != "a: planned, "+failed {
		t.Error(got)
	}
	if results[0].Plan != read.Hosts[0].Plan || results[2].Plan != read.Hosts[2].Plan || results[5].Plan != nil || !results[5].Diags.HasErrors() {
		t.Error("a and c must have their saved plans, and f its diagnostics")
	}
	if got := states(r.Apply(t.Context(), ignoreEvent, ignoreDone)); got != "a: applied, "+failed {
		t.Error(got)
	}
	for i, h := range hosts {
		if got := h.facts.Load(); (got == 1) != (i == 0 || i == 5) {
			t.Errorf("%s: connected to %d times", h.name, got)
		}
		if got := h.applies.Load(); (got == 1) != (i == 0) {
			t.Errorf("%s: applied %d times", h.name, got)
		}
	}
}

// An error that can quote what was read from the environment is not saved: one of
// the connection, when that says how the host is reached, and one of planning.
func TestSaveHidesErrors(t *testing.T) {
	t.Setenv("SECRET", "s3cret")
	write(t, map[string]string{"base/main.hcl": ""})
	const config = "\n config = [\"./base\"]\n}\n"
	f := loaded(t, `host "a" {
 ssh = "deploy@${env("SECRET")}"`+config+`host "b" {
 container = env("SECRET")`+config+`host "c" {
 ssh_options = ["-p", env("SECRET")]`+config+`host "d" {
 ssh = env("SECRET")
 ssh_options = ["-v"]
 sudo_password = env("TEND_TEST_UNSET")`+config+`host "e" {
 sudo_password = env("SECRET")`+config+`host "f" {`+config)
	r := Open(f.Hosts, Options{Parallel: 1})
	open := r.open
	r.open = func(h *Host) (target.Target, error) {
		if _, err := open(h); err != nil {
			return nil, err
		}
		if h.Name == "f" {
			return &host{name: h.Name, planErr: errors.New("exec.x: curl: no host s3cret")}, nil
		}
		return &host{name: h.Name, factsErr: fmt.Errorf("connect to s3cret: %w", target.ErrUnreachable)}, nil
	}
	var got []string
	for _, h := range Save(r.Plan(t.Context())).Hosts {
		got = append(got, h.Error)
	}
	const hidden = "the error is not saved, because it can show what was read from the environment; plan printed it"
	want := []string{hidden, hidden, hidden, "fleet.hcl:16: sudo_password needs the environment variable TEND_TEST_UNSET, which is not set", "connect to s3cret: host unreachable", hidden}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// That a config has errors shows nothing.
	r.results[0].Err = ErrConfig
	if got := Save(r.results[:1]).Hosts[0].Error; got != ErrConfig.Error() {
		t.Error(got)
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
