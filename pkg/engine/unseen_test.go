package engine

import (
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// kvServed is the kv type whose keys under "db/" a server has, which runs while
// the host's key "server" is "up": without it, nothing can look for them.
type kvServed struct{ kvImpl }

func (k kvServed) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	if k.host["server"] != "up" && strings.HasPrefix(s.Key, "db/") {
		c.Unseen, c.Unmet.Now = true, "the server is down"
		return kvObserved{}, false, nil
	}
	return k.kvImpl.Read(c, s)
}

// TestOwnershipOfWhatThePlanDidNotSee: what a server has that only the apply
// starts is adopted when it was there, and tend's own when it was not. A
// resource that tend knows stays what it was. What an earlier resource brings,
// where the plan looked and saw nothing, is tend's own.
func TestOwnershipOfWhatThePlanDidNotSee(t *testing.T) {
	for _, tc := range []struct {
		name  string
		role  string          // on the host before
		known state.Ownership // it was applied before, and is that
		seen  bool            // the server runs; creating it anew brings the role
		imp   bool
		want  state.Ownership
	}{
		{name: "it was there", role: "v", want: state.Adopted},
		{name: "it was there, and differs", role: "old", want: state.Adopted},
		{name: "it was not there", want: state.Owned},
		{name: "adopted before", role: "v", known: state.Adopted, want: state.Adopted},
		{name: "made by tend before", role: "v", known: state.Owned, want: state.Owned},
		{name: "a resource before it brings it", seen: true, want: state.Owned},
		{name: "imported", role: "v", imp: true, want: state.Owned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.use(false, kvServed{f.kv()})
			server := res(t, "server", "server", "up")
			role := res(t, "role", "db/role", "v")
			role.DependsOn = []string{"kv.server"}
			g := &graph.Graph{Resources: []graph.Resource{server, role}}
			if tc.known != "" {
				f.host["server"] = "up"
				if tc.known == state.Adopted {
					f.host["db/role"] = tc.role
				}
				f.applyGraph(g)
				if got := f.ownership("kv.role"); got != tc.known {
					t.Fatalf("at first %s", got)
				}
			}
			if tc.role != "" {
				f.host["db/role"] = tc.role
			}
			delete(f.host, "server")
			if tc.seen {
				// The key that brings the role is another than the server.
				f.host["server"] = "up"
				bring := res(t, "bring", "bring", "x")
				f.sideEffects["bring"] = "db/role"
				role.DependsOn = []string{"kv.bring"}
				g.Resources = []graph.Resource{server, bring, role}
			}
			if tc.imp {
				g.Imports = []graph.Import{{To: "kv.role"}}
			}
			f.applyGraph(g)
			if got := f.ownership("kv.role"); got != tc.want {
				t.Fatalf("%s, want %s", got, tc.want)
			}
			// It leaves the config.
			p := f.plan(server)
			if tc.want == state.Adopted {
				if len(p.Problems) != 1 || p.Problems[0].Address != "kv.role" {
					t.Errorf("the removal needs no decision: %s", actions(p))
				}
			} else if len(p.Problems) != 0 {
				t.Errorf("problems %+v", p.Problems)
			}
		})
	}
}

// TestUnseenIsNotGone: the plan says of what it cannot look for that it could not
// be read, and why, and not that it was deleted. It still plans to create it, since
// the apply can start the server, and goes on with what is there then.
func TestUnseenIsNotGone(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvServed{f.kv()})
	server := res(t, "server", "server", "up")
	role := func(value string) graph.Resource {
		r := res(t, "role", "db/role", value)
		r.DependsOn = []string{"kv.server"}
		return r
	}
	f.apply(server, role("v"))
	gone := Drift{Address: "kv.server", ID: "server", Gone: true}
	unread := Drift{Address: "kv.role", ID: "db/role", Reason: "could not be read: the server is down"}
	for _, value := range []string{"v", "new"} { // the second is read as the last apply had it, too
		delete(f.host, "server")
		p := f.plan(server, role(value))
		if want := []Drift{gone, unread}; !reflect.DeepEqual(p.Drift, want) {
			t.Errorf("%s: drift %+v, want %+v", value, p.Drift, want)
		}
		if got := actions(p); got != "kv.server:create kv.role:create" {
			t.Errorf("%s: planned %s", value, got)
		}
		f.apply(server, role(value))
		if p := f.plan(server, role(value)); !p.Done() || p.HasDrift() || f.host["db/role"] != value {
			t.Errorf("%s: not converged: %s, drift %+v, host %v", value, actions(p), p.Drift, f.host)
		}
	}
	// With the server up, what is not there was deleted.
	delete(f.host, "db/role")
	if p := f.plan(server, role("new")); !reflect.DeepEqual(p.Drift, []Drift{{Address: "kv.role", ID: "db/role", Gone: true}}) {
		t.Errorf("deleted by hand: drift %+v", p.Drift)
	}
}

// TestUnseenAfterApply: neither does an apply say that what it made does not exist,
// when the server went down with that.
func TestUnseenAfterApply(t *testing.T) {
	f := newFixture(t)
	f.use(false, kvServed{f.kv()})
	server, role := res(t, "server", "server", "up"), res(t, "role", "db/role", "v")
	role.DependsOn = []string{"kv.server"}
	f.sideEffects["db/role"] = "server"
	if _, err := f.tryApply(server, role); err == nil || !strings.HasSuffix(err.Error(), "kv.role: could not be read: the server is down") {
		t.Errorf("err = %v", err)
	}
}
