package engine

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// kvEdit is the kv type as file_line is: its key is a file it edits, and a
// new key removes the old edit first.
type kvEdit struct{ kvImpl }

func (kvEdit) DeleteBeforeReplace() {}

func (kvEdit) ManagedPaths(c *resource.Ctx, s *kvSpec) ([]string, error) {
	return []string{s.Key}, nil
}

// kvLink is the kv type as symlink is: its value is where its key leads.
type kvLink struct{ kvImpl }

func (kvLink) Redirects() {}

// pathFixture has three types that claim their paths, dir, link and file,
// and edit, which changes text in a file.
func pathFixture(t *testing.T) *fixture {
	f := newFixture(t)
	f.engine.Registry = resource.NewRegistry(
		resource.Define[kvSpec, kvObserved, kvData]("dir", "", true, f.kv()),
		resource.Define[kvSpec, kvObserved, kvData]("link", "", true, kvLink{f.kv()}),
		resource.Define[kvSpec, kvObserved, kvData]("file", "", true, f.kv()),
		resource.Define[kvSpec, kvObserved, kvData]("edit", "", false, kvEdit{f.kv()}),
	)
	return f
}

// typed builds a resource of any kv type: address, key, dependencies.
func typed(t *testing.T, addr, key string, deps ...string) graph.Resource {
	typ, name, _ := strings.Cut(addr, ".")
	r, err := graph.New(typ, name, kvSpec{Key: key, Value: "v"})
	if err != nil {
		t.Fatal(err)
	}
	r.DependsOn = deps
	return r
}

// checkRun applies before, then after, whose plan, calls and convergence it
// checks.
func (f *fixture) checkRun(before, after []graph.Resource, plan, calls string) {
	f.t.Helper()
	f.apply(before...)
	f.calls = nil
	if got := actions(f.apply(after...)); got != plan {
		f.t.Errorf("plan\n%s, want\n%s", got, plan)
	}
	if got := strings.Join(f.calls, ", "); got != calls {
		f.t.Errorf("calls\n%s, want\n%s", got, calls)
	}
	if p := f.plan(after...); !p.Empty() || p.HasDrift() {
		f.t.Errorf("not converged: %s, drift %+v", actions(p), p.Drift)
	}
	st, err := f.engine.Store.Load()
	if err != nil {
		f.t.Fatal(err)
	}
	if len(st.Resources) != len(after) || len(st.Deposed) != 0 {
		f.t.Errorf("state: %v, deposed %v", st.Resources, st.Deposed)
	}
}

// TestDeleteOrderBeforeAPathChangesType: what was in a directory is removed
// before a link takes the directory's place. After it, the old path leads
// through the link, to the new file or to anyone's.
func TestDeleteOrderBeforeAPathChangesType(t *testing.T) {
	old := []graph.Resource{typed(t, "dir.etc", "/etc/app"), typed(t, "file.conf", "/etc/app/conf", "dir.etc")}
	for _, tc := range []struct {
		name          string
		before, after []graph.Resource
		plan, calls   string
	}{
		{
			"a file moves out", old,
			[]graph.Resource{typed(t, "dir.data", "/srv/app"), typed(t, "link.etc", "/etc/app", "dir.data"), typed(t, "file.conf", "/srv/app/conf", "dir.data")},
			"dir.data:create dir.etc:delete link.etc:create file.conf:replace",
			"create /srv/app, delete /etc/app/conf, delete /etc/app, create /etc/app, create /srv/app/conf",
		},
		{
			// Its replacement comes first, as long as it can.
			"a file has moved out", old,
			[]graph.Resource{typed(t, "file.conf", "/srv/conf"), typed(t, "link.etc", "/etc/app", "file.conf")},
			"file.conf:replace dir.etc:delete link.etc:create",
			"create /srv/conf, delete /etc/app/conf, delete /etc/app, create /etc/app",
		},
		{
			// The path inside is another's prior, of an item that comes later.
			"a path inside changes type too",
			[]graph.Resource{typed(t, "dir.etc", "/etc/app"), typed(t, "dir.sub", "/etc/app/sub")},
			[]graph.Resource{typed(t, "link.etc", "/etc/app"), typed(t, "link.sub", "/etc/app/sub", "link.etc")},
			"dir.sub:delete dir.etc:delete link.etc:create link.sub:create",
			"delete /etc/app/sub, delete /etc/app, create /etc/app, create /etc/app/sub",
		},
		{
			// An edit is removed before its item is made again, but here
			// before that: the file it is in goes first.
			"an edit moves out",
			[]graph.Resource{typed(t, "dir.etc", "/etc/app"), typed(t, "edit.line", "/etc/app/conf")},
			[]graph.Resource{typed(t, "link.etc", "/etc/app"), typed(t, "edit.line", "/srv/conf", "link.etc")},
			"dir.etc:delete link.etc:create edit.line:replace",
			"delete /etc/app/conf, delete /etc/app, create /etc/app, create /srv/conf",
		},
		{
			// What the old one depends on stays until it is gone.
			"what it depends on leaves",
			[]graph.Resource{typed(t, "file.tool", "/bin/tool"), typed(t, "dir.etc", "/etc/app", "file.tool")},
			[]graph.Resource{typed(t, "file.first", "/first"), typed(t, "link.etc", "/etc/app", "file.first"), typed(t, "file.next", "/next", "link.etc")},
			"file.first:create dir.etc:delete link.etc:create file.tool:delete file.next:create",
			"create /first, delete /etc/app, create /etc/app, delete /bin/tool, create /next",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := pathFixture(t)
			f.t = t
			f.checkRun(tc.before, tc.after, tc.plan, tc.calls)
		})
	}
}

// TestForgottenPathStillTriggers: a replaced path that is forgotten only
// after its replacement was made, as something had to leave the new path
// first, fires the triggers that list the resource, as the plan says.
func TestForgottenPathStillTriggers(t *testing.T) {
	f := pathFixture(t)
	svc := typed(t, "edit.svc", "svc")
	svc.Triggers = []string{"dir.conf"}
	f.apply(typed(t, "dir.conf", "/old"), typed(t, "file.x", "/new", "dir.conf"), svc)
	conf := typed(t, "dir.conf", "/new")
	conf.Lifecycle.OnRemove = graph.OnRemoveForget
	f.triggers = nil
	if got := actions(f.apply(conf, svc)); got != "file.x:delete dir.conf:replace edit.svc:trigger" {
		t.Errorf("plan: %s", got)
	}
	if got := strings.Join(f.triggers, " "); got != "svc" {
		t.Errorf("triggers that ran: %q", got)
	}
}

// TestDeleteOrderBeforeALinkLeadsElsewhere: a path under a link is removed
// before the config makes the link lead elsewhere, and after a link that was
// changed by hand leads back.
func TestDeleteOrderBeforeALinkLeadsElsewhere(t *testing.T) {
	link := func(target string) graph.Resource {
		r, err := graph.New("link", "cur", kvSpec{Key: "/cur", Value: target})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, tc := range []struct {
		name          string
		before, after []graph.Resource
		byHand        func(host map[string]string)
		want          string // the calls
	}{
		{
			"another target",
			[]graph.Resource{link("/rev-1"), typed(t, "file.conf", "/cur/conf", "link.cur")},
			[]graph.Resource{link("/rev-2"), typed(t, "file.conf", "/rev-2/conf", "link.cur")},
			nil, "delete /cur/conf, update /cur, create /rev-2/conf",
		},
		{
			"deleted by hand, another target",
			[]graph.Resource{link("/rev-1"), typed(t, "file.conf", "/cur/conf", "link.cur")},
			[]graph.Resource{link("/rev-2"), typed(t, "file.conf", "/rev-2/conf", "link.cur")},
			func(host map[string]string) { delete(host, "/cur") }, "delete /cur/conf, create /cur, create /rev-2/conf",
		},
		{
			"an edit through it",
			[]graph.Resource{link("/rev-1"), typed(t, "edit.line", "/cur/conf", "link.cur")},
			[]graph.Resource{link("/rev-2"), typed(t, "edit.line", "/rev-2/conf", "link.cur")},
			nil, "delete /cur/conf, update /cur, create /rev-2/conf",
		},
		{
			"a new link",
			[]graph.Resource{typed(t, "file.conf", "/cur/conf")},
			[]graph.Resource{link("/rev-1"), typed(t, "file.conf", "/rev-1/conf", "link.cur")},
			nil, "delete /cur/conf, create /cur, create /rev-1/conf",
		},
		{
			"the same target",
			[]graph.Resource{link("/rev-1"), typed(t, "file.conf", "/cur/conf", "link.cur")},
			[]graph.Resource{link("/rev-1"), typed(t, "file.conf", "/cur/new", "link.cur")},
			nil, "create /cur/new, delete /cur/conf",
		},
		{
			"changed by hand",
			[]graph.Resource{link("/rev-1"), typed(t, "file.conf", "/cur/conf", "link.cur")},
			[]graph.Resource{link("/rev-1"), typed(t, "file.conf", "/cur/new", "link.cur")},
			func(host map[string]string) { host["/cur"] = "/theirs" }, "update /cur, create /cur/new, delete /cur/conf",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := pathFixture(t)
			f.t = t
			f.apply(tc.before...)
			if tc.byHand != nil {
				tc.byHand(f.host)
			}
			f.calls = nil
			f.apply(tc.after...)
			if got := strings.Join(f.calls, ", "); got != tc.want {
				t.Errorf("calls\n%s, want\n%s", got, tc.want)
			}
			if p := f.plan(tc.after...); !p.Empty() || p.HasDrift() {
				t.Errorf("not converged: %s, drift %+v", actions(p), p.Drift)
			}
		})
	}
}

// TestDeleteOrderUnderALinkByAnotherName: a path that leads through a link is
// removed before the link leads elsewhere, also when it names the link by
// another path.
func TestDeleteOrderUnderALinkByAnotherName(t *testing.T) {
	dir := resource.RealFile(t.TempDir())
	if err := os.MkdirAll(dir+"/app/rev-1", 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"srv": "app", "app/cur": "rev-1"} {
		if err := os.Symlink(target, dir+"/"+link); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target string) graph.Resource {
		r, err := graph.New("link", "cur", kvSpec{Key: dir + "/app/cur", Value: target})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	f := pathFixture(t)
	f.apply(link("rev-1"), typed(t, "file.conf", dir+"/srv/cur/conf", "link.cur"))
	f.calls = nil
	f.apply(link("rev-2"), typed(t, "file.conf", dir+"/app/rev-2/conf", "link.cur"))
	want := strings.ReplaceAll("delete D/srv/cur/conf, update D/app/cur, create D/app/rev-2/conf", "D", dir)
	if got := strings.Join(f.calls, ", "); got != want {
		t.Errorf("calls\n%s, want\n%s", got, want)
	}
}

// TestDeleteOrderKeepsEveryRule removes random records, whose dependencies
// have no cycle, and with one that does, in random steps.
func TestDeleteOrderKeepsEveryRule(t *testing.T) {
	const last = 6
	reg := resource.NewRegistry()
	for seed := range uint64(3000) {
		rnd := rand.New(rand.NewPCG(seed, 0))
		n := 2 + rnd.IntN(9)
		recs := make([]*state.Record, n)
		leave := map[*state.Record]removal{}
		cleared := map[int]bool{}
		for i := range recs {
			r := &state.Record{Address: fmt.Sprint("r", i), ID: "x", Serial: rnd.IntN(4)}
			for j := range i {
				if rnd.IntN(3) == 0 {
					r.DependsOn = append(r.DependsOn, fmt.Sprint("r", j))
				}
			}
			recs[i] = r
			switch k := rnd.IntN(last); rnd.IntN(6) {
			case 0:
				leave[r] = removal{at: 0, by: 0}
			case 1, 2:
				leave[r] = removal{at: last, by: last}
			case 3:
				leave[r] = removal{at: 0, by: last}
			case 4:
				leave[r] = removal{at: 0, from: k + 1, by: last}
			case 5:
				if cleared[k] {
					leave[r] = removal{at: 0, by: last}
					break
				}
				cleared[k] = true
				leave[r] = removal{at: k, by: k, clears: true}
			}
		}
		cyclic := seed%4 == 0
		if cyclic {
			recs[0].DependsOn = []string{fmt.Sprint("r", n-1)}
		}
		steps := deleteOrder(nil, leave, last, reg)
		place, step := map[string]int{}, map[string]int{}
		for i, s := range steps {
			for _, r := range s {
				if _, twice := place[r.Address]; twice {
					t.Fatalf("seed %d: %s goes twice", seed, r.Address)
				}
				place[r.Address], step[r.Address] = len(place), i
			}
		}
		if len(place) != n {
			t.Fatalf("seed %d: %d of %d go", seed, len(place), n)
		}
		if cyclic {
			continue
		}
		// forced reports whether r, or one that waits for it, had to go
		// before step.
		var forced func(r *state.Record, step int) bool
		forced = func(r *state.Record, step int) bool {
			return leave[r].by < step || slices.ContainsFunc(r.DependsOn, func(d string) bool {
				i := slices.IndexFunc(recs, func(o *state.Record) bool { return o.Address == d })
				return forced(recs[i], step)
			})
		}
		for _, r := range recs {
			for _, d := range r.DependsOn {
				if place[r.Address] > place[d] {
					t.Errorf("seed %d: %s goes after %s, which it depends on", seed, r.Address, d)
				}
			}
			if l := leave[r]; step[r.Address] > l.by {
				t.Errorf("seed %d: %s goes at %d, later than %d", seed, r.Address, step[r.Address], l.by)
			} else if step[r.Address] < l.from && !forced(r, l.from) {
				t.Errorf("seed %d: %s goes at %d, sooner than %d", seed, r.Address, step[r.Address], l.from)
			}
		}
	}
}
