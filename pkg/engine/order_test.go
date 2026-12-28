package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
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

// checkRun applies rs and checks the plan, the calls and that it converged.
func (f *fixture) checkRun(rs []graph.Resource, plan, calls string) {
	f.t.Helper()
	f.calls = nil
	if got := actions(f.apply(rs...)); got != plan {
		f.t.Errorf("plan\n%s, want\n%s", got, plan)
	}
	if got := strings.Join(f.calls, ", "); got != calls {
		f.t.Errorf("calls\n%s, want\n%s", got, calls)
	}
	if p := f.plan(rs...); !p.Empty() || p.HasDrift() {
		f.t.Errorf("not converged: %s, drift %+v", actions(p), p.Drift)
	}
	st, err := f.engine.Store.Load()
	if err != nil {
		f.t.Fatal(err)
	}
	if len(st.Resources) != len(rs) || len(st.Deposed) != 0 {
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
			f.apply(tc.before...)
			f.checkRun(tc.after, tc.plan, tc.calls)
		})
	}
}

// recorded rewrites the dependencies that addr's record holds.
func (f *fixture) recorded(addr string, deps ...string) {
	f.t.Helper()
	st, err := f.engine.Store.Load()
	if err != nil {
		f.t.Fatal(err)
	}
	st.Resources[addr].DependsOn = deps
	if err := f.engine.Store.Save(st); err != nil {
		f.t.Fatal(err)
	}
}

// TestBlockDependencies: a dependency on a for_each block is kept as the
// block's address and stands for every instance, in the order of creation
// and of removal. The instances' own addresses, in a record or the config,
// order the same.
func TestBlockDependencies(t *testing.T) {
	x, y, z := typed(t, `kv.b["x"]`, "x"), typed(t, `kv.b["y"]`, "y"), typed(t, `kv.b["z"]`, "z")
	top := typed(t, "kv.top", "top", "kv.b")
	for _, expanded := range []bool{false, true} {
		t.Run(fmt.Sprintf("instances in the record %v", expanded), func(t *testing.T) {
			f := newFixture(t)
			// Created before y and z, so only the dependency orders it last.
			f.apply(typed(t, "kv.top", "top"))
			f.checkRun([]graph.Resource{top, x, y, z}, `kv.b["x"]:create kv.b["y"]:create kv.b["z"]:create`, "create x, create y, create z")
			st, err := f.engine.Store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(st.Resources["kv.top"].DependsOn, " "); got != "kv.b" {
				t.Fatalf("recorded %s", got)
			}
			if expanded {
				f.recorded("kv.top", `kv.b["x"]`, `kv.b["y"]`, `kv.b["z"]`)
			}
			// An instance leaves: nothing else changes, not even a record.
			if p := f.plan(top, x, z); actions(p) != `kv.b["y"]:delete` || expanded != (len(p.Unrecorded) == 1) {
				t.Fatalf("plan %s, unrecorded %v", actions(p), p.Unrecorded)
			}
			f.checkRun([]graph.Resource{x}, `kv.top:delete kv.b["z"]:delete kv.b["y"]:delete`, "delete top, delete z, delete y")
		})
	}

	// A new block is made before what depends on it.
	f := newFixture(t)
	f.checkRun([]graph.Resource{top, x, y}, `kv.b["x"]:create kv.b["y"]:create kv.top:create`, "create x, create y, create top")
}

// TestBlockTriggers: a trigger that names a for_each block fires when an
// instance changes, is made or leaves the config, before its resource.
func TestBlockTriggers(t *testing.T) {
	site := func(key, value string) graph.Resource { return res(t, fmt.Sprintf("site[%q]", key), key, value) }
	svc := typed(t, "kv.svc", "svc")
	svc.TriggeredBy = []string{"kv.site"}
	f := newFixture(t)
	f.apply(site("a", "v"), site("b", "v"), svc)
	unlisted := typed(t, "kv.svc", "svc")
	for i, tc := range []struct {
		rs         []graph.Resource
		plan, from string
	}{
		{[]graph.Resource{site("a", "v2"), site("b", "v"), svc}, `kv.site["a"]:update kv.svc:trigger`, `kv.site["a"]`},
		{[]graph.Resource{site("a", "v2"), site("b", "v"), site("c", "v"), svc}, `kv.site["c"]:create kv.svc:trigger`, `kv.site["c"]`},
		{[]graph.Resource{site("a", "v3"), site("c", "v"), svc}, `kv.site["b"]:delete kv.site["a"]:update kv.svc:trigger`, `kv.site["a"] kv.site["b"]`},
		// The last ones leave, with the block and the trigger on it.
		{[]graph.Resource{unlisted}, `kv.site["c"]:delete kv.site["a"]:delete kv.svc:trigger`, `kv.site["a"] kv.site["c"]`},
	} {
		p := f.apply(tc.rs...)
		if got := actions(p); got != tc.plan {
			t.Fatalf("%d: plan %s", i, got)
		}
		if got := strings.Join(p.Changes[len(p.Changes)-1].TriggeredBy, " "); got != tc.from || len(f.triggers) != i+1 {
			t.Fatalf("%d: triggered by %s, triggers %v", i, got, f.triggers)
		}
		if p := f.plan(tc.rs...); !p.Done() {
			t.Fatalf("%d: not converged: %s, unrecorded %v", i, actions(p), p.Unrecorded)
		}
	}
}

// TestTriggerTheConfigDrops: a resource that stops listing another in the
// apply that changes that one is triggered all the same, wherever the two are.
func TestTriggerTheConfigDrops(t *testing.T) {
	listed, svc := typed(t, "kv.svc", "svc"), typed(t, "kv.svc", "svc")
	listed.TriggeredBy = []string{"kv.conf"}
	conf := func(value string, deps ...string) graph.Resource {
		r := res(t, "conf", "conf", value)
		r.DependsOn = deps
		return r
	}
	for _, tc := range []struct {
		name  string
		after []graph.Resource
	}{
		{"before it in the config", []graph.Resource{conf("v2"), svc}},
		{"after it in the config", []graph.Resource{svc, conf("v2")}},
		{"depends on it now", []graph.Resource{svc, conf("v2", "kv.svc")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.t = t
			f.apply(conf("v"), listed)
			f.checkRun(tc.after, "kv.conf:update kv.svc:trigger", "update conf")
			if got := strings.Join(f.triggers, " "); got != "svc" {
				t.Errorf("triggers %q", got)
			}
		})
	}
}

// TestPathChangingTypeTriggers: a resource that leaves its path to one of
// another type is removed like any other, and triggers what listed it until
// now, once the path has its new resource, wherever the config has that.
func TestPathChangingTypeTriggers(t *testing.T) {
	listed, svc := typed(t, "edit.svc", "svc"), typed(t, "edit.svc", "svc")
	listed.TriggeredBy = []string{"file.conf"}
	conf := typed(t, "dir.conf", "/etc/conf")
	for _, tc := range []struct {
		name  string
		after []graph.Resource
	}{
		{"before it in the config", []graph.Resource{conf, svc}},
		{"after it in the config", []graph.Resource{svc, conf}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := pathFixture(t)
			f.t = t
			f.apply(typed(t, "file.conf", "/etc/conf"), listed)
			f.checkRun(tc.after, "file.conf:delete dir.conf:create edit.svc:trigger", "delete /etc/conf, create /etc/conf")
			if got := strings.Join(f.triggers, " "); got != "svc" {
				t.Errorf("triggers %q", got)
			}
		})
	}
}

// kvTooled is the kv type whose removal needs its tool, the host's key
// "tool" as it was made, as uv_python needs uv.
type kvTooled struct{ kvImpl }

func (k kvTooled) Delete(c *resource.Ctx, s *kvSpec, d kvData) error {
	if k.host["tool"] != "v" {
		return errors.New("tool is needed to remove it")
	}
	return k.kvImpl.Delete(c, s, d)
}

// kvRefill is the kv type as archive is: it puts its own back under its key.
type kvRefill struct{ kvImpl }

func (kvRefill) Refills() {}

// TestRemovalWaitsForItsTool: a resource that leaves the config, and depends
// on one deleted or changed by hand, is removed as soon as the apply has put
// that one back: before the items that come next, and before what else it
// depends on leaves.
func TestRemovalWaitsForItsTool(t *testing.T) {
	tool := typed(t, "kv.tool", "tool")
	forget := func(r graph.Resource) graph.Resource {
		r.Lifecycle.OnRemove = graph.OnRemoveForget
		return r
	}
	triggered := func(r graph.Resource, by ...string) graph.Resource {
		r.TriggeredBy = by
		return r
	}
	for _, tc := range []struct {
		name          string
		before, after []graph.Resource
		gone          string // by hand
		plan, calls   string
	}{
		{
			"the tool",
			[]graph.Resource{tool, typed(t, "pkg.a", "a", "kv.tool")},
			[]graph.Resource{tool, typed(t, "kv.next", "next", "kv.tool")},
			"tool", "kv.tool:create pkg.a:delete kv.next:create", "create tool, delete a, create next",
		},
		{
			"the tool is there",
			[]graph.Resource{tool, typed(t, "pkg.a", "a", "kv.tool")},
			[]graph.Resource{tool, typed(t, "kv.next", "next", "kv.tool")},
			"", "pkg.a:delete kv.next:create", "delete a, create next",
		},
		{
			"another leaves with it",
			[]graph.Resource{tool, typed(t, "kv.user", "user"), typed(t, "pkg.a", "a", "kv.tool", "kv.user"), typed(t, "kv.other", "other")},
			[]graph.Resource{tool},
			"tool", "kv.other:delete kv.tool:create pkg.a:delete kv.user:delete", "delete other, create tool, delete a, delete user",
		},
		{
			// Through what leaves too, and what stays as it is.
			"the tool's own source",
			[]graph.Resource{typed(t, "kv.source", "source"), typed(t, "kv.link", "link", "kv.source"), typed(t, "file.path", "/path", "kv.link"), typed(t, "pkg.a", "a", "file.path"), tool},
			[]graph.Resource{typed(t, "kv.source", "source"), typed(t, "kv.link", "link", "kv.source"), tool},
			"source", "kv.source:create pkg.a:delete file.path:delete", "create source, delete a, delete /path",
		},
		{
			"the tool is of a block",
			[]graph.Resource{typed(t, `kv.t["x"]`, "x"), typed(t, `kv.t["tool"]`, "tool"), typed(t, "pkg.a", "a", "kv.t")},
			[]graph.Resource{typed(t, `kv.t["x"]`, "x"), typed(t, `kv.t["tool"]`, "tool")},
			"tool", `kv.t["tool"]:create pkg.a:delete`, "create tool, delete a",
		},
		{
			"the tool has another address",
			[]graph.Resource{tool, typed(t, "pkg.a", "a", "kv.tool")},
			[]graph.Resource{typed(t, "kv.renamed", "tool")},
			"tool", "kv.renamed:create pkg.a:delete", "create tool, delete a",
		},
		{
			// A path needs no tool, and what is forgotten nothing at all.
			"no need of a tool",
			[]graph.Resource{tool, typed(t, "file.f", "/f", "kv.tool"), forget(typed(t, "pkg.a", "a", "kv.tool"))},
			[]graph.Resource{tool},
			"tool", "pkg.a:forget file.f:delete kv.tool:create", "delete /f, create tool",
		},
		{
			// Its replacement comes first; what it depends on goes after it.
			"replaced, its user leaves",
			[]graph.Resource{tool, typed(t, "kv.user", "user"), typed(t, "pkg.a", "a", "kv.tool", "kv.user")},
			[]graph.Resource{tool, typed(t, "pkg.a", "b", "kv.tool")},
			"tool", "kv.tool:create kv.user:delete pkg.a:replace", "create tool, delete a, delete user, create b",
		},
		{
			// The trigger still sees it go.
			"a trigger lists it",
			[]graph.Resource{tool, typed(t, "pkg.a", "a", "kv.tool"), triggered(typed(t, "kv.svc", "svc"), "pkg.a")},
			[]graph.Resource{tool, typed(t, "kv.svc", "svc", "kv.tool")},
			"tool", "kv.tool:create pkg.a:delete kv.svc:trigger", "create tool, delete a",
		},
		{
			// Nothing else orders its resource after the tool.
			"a trigger that comes first lists it",
			[]graph.Resource{tool, typed(t, "pkg.a", "a", "kv.tool"), triggered(typed(t, "kv.svc", "svc"), "pkg.a"), typed(t, "kv.app", "app", "kv.svc")},
			[]graph.Resource{typed(t, "kv.svc", "svc"), typed(t, "kv.app", "app", "kv.svc"), tool},
			"tool", "kv.tool:create pkg.a:delete kv.svc:trigger", "create tool, delete a",
		},
		{
			"a path it depends on is forgotten",
			[]graph.Resource{tool, forget(typed(t, "file.d", "/d")), typed(t, "pkg.a", "a", "kv.tool", "file.d")},
			[]graph.Resource{tool},
			"tool", "kv.tool:create pkg.a:delete file.d:forget", "create tool, delete a",
		},
		{
			"a path it depends on is put back by another",
			[]graph.Resource{tool, typed(t, "file.x", "/arc/x"), typed(t, "pkg.a", "a", "kv.tool", "file.x")},
			[]graph.Resource{typed(t, "arc.r", "/arc"), tool},
			"tool", "kv.tool:create pkg.a:delete file.x:delete arc.r:create", "create tool, delete a, delete /arc/x, create /arc",
		},
		{
			// It is still the old one that the removal finds.
			"the config changes the tool",
			[]graph.Resource{tool, typed(t, "pkg.a", "a", "kv.tool")},
			[]graph.Resource{res(t, "tool", "tool", "v2")},
			"", "pkg.a:delete kv.tool:update", "delete a, update tool",
		},
		{
			"a DeleteLast record",
			[]graph.Resource{tool, typed(t, "last.remote", "remote", "kv.tool")},
			[]graph.Resource{tool, typed(t, "kv.next", "next")},
			"tool", "kv.tool:create kv.next:create last.remote:delete", "create tool, create next, delete remote",
		},
		{
			"it depends on a replaced one that a trigger lists",
			[]graph.Resource{tool, typed(t, "kv.conf", "c1"), typed(t, "pkg.a", "a", "kv.tool", "kv.conf"), triggered(typed(t, "kv.svc", "svc"), "kv.conf")},
			[]graph.Resource{typed(t, "kv.conf", "c2"), triggered(typed(t, "kv.svc", "svc"), "kv.conf"), tool},
			"tool", "kv.conf:replace kv.tool:create pkg.a:delete kv.svc:trigger", "create c2, create tool, delete a, delete c1",
		},
		{
			// The tool needs what the trigger is for: the old one waits.
			"it depends on a replaced one that a trigger before the tool lists",
			[]graph.Resource{tool, typed(t, "kv.conf", "c1"), typed(t, "pkg.a", "a", "kv.tool", "kv.conf"), triggered(typed(t, "kv.svc", "svc"), "kv.conf")},
			[]graph.Resource{typed(t, "kv.conf", "c2"), triggered(typed(t, "kv.svc", "svc"), "kv.conf"), typed(t, "kv.tool", "tool", "kv.svc")},
			"tool", "kv.conf:replace kv.svc:trigger kv.tool:create pkg.a:delete", "create c2, create tool, delete a, delete c1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := toolFixture(t)
			f.apply(tc.before...)
			delete(f.host, tc.gone)
			f.checkRun(tc.after, tc.plan, tc.calls)
		})
		if tc.gone == "" {
			continue
		}
		t.Run(tc.name+", changed", func(t *testing.T) {
			f := toolFixture(t)
			f.apply(tc.before...)
			f.host[tc.gone] = "broken"
			f.checkRun(tc.after, strings.Replace(tc.plan, ":create", ":update", 1),
				strings.Replace(tc.calls, "create "+tc.gone, "update "+tc.gone, 1))
		})
	}

	// The tool comes after the resource whose trigger must see the removal:
	// nothing can give the removal its tool.
	f := toolFixture(t)
	f.apply(tool, typed(t, "pkg.a", "a", "kv.tool"), triggered(typed(t, "kv.svc", "svc"), "pkg.a"))
	delete(f.host, "tool")
	_, err := f.engine.Apply(context.Background(), graphOf(typed(t, "kv.svc", "svc"), typed(t, "kv.tool", "tool", "kv.svc")), nil)
	if err == nil || !strings.Contains(err.Error(), "tool is needed to remove it") {
		t.Fatalf("err = %v", err)
	}
}

func toolFixture(t *testing.T) *fixture {
	f := newFixture(t)
	f.engine.Registry = resource.NewRegistry(
		resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, f.kv()),
		resource.Define[kvSpec, kvObserved, kvData]("file", "", true, f.kv()),
		resource.Define[kvSpec, kvObserved, kvData]("arc", "", true, kvRefill{f.kv()}),
		resource.Define[kvSpec, kvObserved, kvData]("pkg", "", false, kvTooled{f.kv()}),
		resource.Define[kvSpec, kvObserved, kvData]("last", "", false, kvLast{f.kv()}),
	)
	return f
}

// kvPart is the kv type as authorized_key is: it has a part of the file at its key.
type kvPart struct{ kvImpl }

func (kvPart) ManagedPaths(c *resource.Ctx, s *kvSpec) ([]string, error) {
	return []string{s.Key}, nil
}

// kvUnit is the kv type as timezone is: it writes the file at its key, and keeps it
// from a directory that purges.
type kvUnit struct{ kvPart }

func (kvUnit) OwnedFiles(c *resource.Ctx, s *kvSpec) ([]string, error) {
	return []string{s.Key}, nil
}

// goneFile is goneImpl as file is.
type goneFile struct{ goneImpl }

func (goneFile) OwnedFiles(c *resource.Ctx, s *lineSpec) ([]string, error) {
	return []string{s.Key}, nil
}

// TestDeleteOrderWithAnAbsentFile: a part of a file leaves with the file, when it
// is the turn of the resource that keeps that off the host. Until then it stays,
// as what that resource depends on can fail.
func TestDeleteOrderWithAnAbsentFile(t *testing.T) {
	goneAt := func(name, path string, deps ...string) graph.Resource {
		r, err := graph.New("gone", name, lineSpec{Key: path, Absent: true})
		if err != nil {
			t.Fatal(err)
		}
		r.DependsOn = deps
		return r
	}
	gone := func(deps ...string) graph.Resource { return goneAt("f", "/f", deps...) }
	listed, listsUser, listsPart := typed(t, "kv.svc", "svc"), typed(t, "kv.svc", "svc"), typed(t, "kv.svc", "svc")
	listed.TriggeredBy, listsUser.TriggeredBy, listsPart.TriggeredBy = []string{"part.p"}, []string{"kv.user"}, []string{"part.q"}
	first, svc, part := typed(t, "kv.first", "first"), typed(t, "kv.svc", "svc"), typed(t, "part.p", "/f")
	for _, tc := range []struct {
		name                  string
		before, after         []graph.Resource
		plan, calls, triggers string
	}{
		{
			"after what the file depends on",
			[]graph.Resource{part}, []graph.Resource{first, gone("kv.first"), typed(t, "kv.next", "next")},
			"kv.first:create part.p:delete gone.f:create kv.next:create", "create first, delete /f, create /f, create next", "",
		},
		{
			"a trigger lists it",
			[]graph.Resource{part, listed}, []graph.Resource{first, gone("kv.first"), svc},
			"kv.first:create part.p:delete gone.f:create kv.svc:trigger", "create first, delete /f, create /f", "svc",
		},
		{
			"a trigger that comes first lists it",
			[]graph.Resource{part, listed}, []graph.Resource{svc, first, gone("kv.first")},
			"kv.first:create part.p:delete gone.f:create kv.svc:trigger", "create first, delete /f, create /f", "svc",
		},
		{
			"a trigger lists its block, still",
			[]graph.Resource{typed(t, `part.p["x"]`, "/f"), typed(t, `part.p["y"]`, "/y"), listed}, []graph.Resource{typed(t, `part.p["y"]`, "/y"), listed, first, gone("kv.first")},
			`kv.first:create part.p["x"]:delete gone.f:create kv.svc:trigger`, "create first, delete /f, create /f", "svc",
		},
		{
			// That one has had its turn by then, so its action runs at the end.
			"the file waits for what lists it",
			[]graph.Resource{part, listed}, []graph.Resource{svc, gone("kv.svc")},
			"part.p:delete gone.f:create kv.svc:trigger", "delete /f, create /f", "svc",
		},
		{
			// Nothing says that the file waits for that, but the trigger is no reason
			// for it to go sooner.
			"a trigger that comes before what comes before the file lists it",
			[]graph.Resource{part, listed}, []graph.Resource{svc, first, gone()},
			"kv.first:create part.p:delete gone.f:create kv.svc:trigger", "create first, delete /f, create /f", "svc",
		},
		{
			"what it depends on leaves",
			[]graph.Resource{typed(t, "kv.user", "user"), typed(t, "part.p", "/f", "kv.user")}, []graph.Resource{first, gone("kv.first")},
			"kv.first:create part.p:delete kv.user:delete gone.f:create", "create first, delete /f, delete user, create /f", "",
		},
		{
			"what it depends on leaves, and a trigger lists that",
			[]graph.Resource{typed(t, "kv.user", "user"), typed(t, "part.p", "/f", "kv.user"), listsUser}, []graph.Resource{svc, first, gone("kv.first")},
			"kv.first:create part.p:delete kv.user:delete gone.f:create kv.svc:trigger", "create first, delete /f, delete user, create /f", "svc",
		},
		{
			"what it depends on leaves, and what the file waits for lists that",
			[]graph.Resource{typed(t, "kv.user", "user"), typed(t, "part.p", "/f", "kv.user"), listsUser}, []graph.Resource{svc, gone("kv.svc")},
			"part.p:delete kv.user:delete gone.f:create kv.svc:trigger", "delete /f, delete user, create /f", "svc",
		},
		{
			// The other file takes the other part along at its turn.
			"it depends on a part of another file, which goes sooner",
			[]graph.Resource{typed(t, "part.q", "/q"), typed(t, "part.p", "/f", "part.q"), listsPart}, []graph.Resource{svc, goneAt("q", "/q"), typed(t, "kv.first", "first", "gone.q"), gone("kv.first")},
			"gone.q:create kv.first:create part.p:delete part.q:delete gone.f:create", "create /q, create first, delete /f, delete /q, create /f", "",
		},
		{
			"replaced, and what it depends on leaves",
			[]graph.Resource{typed(t, "kv.user", "user"), typed(t, "part.p", "/f", "kv.user")}, []graph.Resource{typed(t, "part.p", "/g"), gone("part.p")},
			"part.p:replace kv.user:delete gone.f:create", "create /g, delete /f, delete user, create /f", "",
		},
		{
			// What takes the place of a whole file finds the host clear.
			"a whole file",
			[]graph.Resource{typed(t, "unit.u", "/f")}, []graph.Resource{first, gone("kv.first")},
			"unit.u:delete kv.first:create gone.f:create", "delete /f, create first, create /f", "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.engine.Registry = resource.NewRegistry(
				resource.Define[kvSpec, kvObserved, kvData]("kv", "", false, f.kv()),
				resource.Define[kvSpec, kvObserved, kvData]("part", "", false, kvPart{f.kv()}),
				resource.Define[kvSpec, kvObserved, kvData]("unit", "", false, kvUnit{kvPart{f.kv()}}),
				resource.Define[lineSpec, lineObserved, struct{}]("gone", "", true, goneFile{goneImpl{lineImpl{host: f.host, calls: &f.calls}}}),
			)
			f.apply(tc.before...)
			f.checkRun(tc.after, tc.plan, tc.calls)
			if got := f.ran(); got != tc.triggers {
				t.Errorf("triggers %q, want %q", got, tc.triggers)
			}
		})
	}
}

// partSource is a source that is a part of the file at its key.
type partSource struct{ dueSource }

func (partSource) ManagedPaths(c *resource.Ctx, s *kvSpec) ([]string, error) {
	return []string{s.Key}, nil
}

// TestOldPartGoesBeforeTheAbsentFile: the old one of a replaced part of a file goes
// before what keeps the file off the host too, also when an earlier apply made the
// new one. So the action that the plan says it fires finds something to react to.
func TestOldPartGoesBeforeTheAbsentFile(t *testing.T) {
	gone, err := graph.New("gone", "f", lineSpec{Key: "/f", Absent: true})
	if err != nil {
		t.Fatal(err)
	}
	gone.DependsOn = []string{"kv.first"}
	first, d := res(t, "first", "first", "1"), daemon(t, "d", "d", "part.p reload")
	part := func(key string) graph.Resource { return resOfType(t, "part", "p", key, "1") }
	for _, tc := range []struct {
		name          string
		before, after []graph.Resource
		fails         bool // to delete the old one
		want          string
	}{
		{"replaced", []graph.Resource{part("/f"), d}, []graph.Resource{part("/g"), first, gone, d}, false,
			"part.p:replace kv.first:create part.p:delete gone.f:create svc.d:trigger"},
		{"replaced after the file", []graph.Resource{part("/f"), d}, []graph.Resource{first, gone, part("/g"), d}, false,
			"kv.first:create part.p:delete gone.f:create part.p:replace svc.d:trigger"},
		{"replaced by an apply that failed", []graph.Resource{part("/f"), daemon(t, "d", "d")}, []graph.Resource{part("/g"), first, gone, d}, true,
			"kv.first:create part.p:delete gone.f:create svc.d:trigger"},
		{"replaced by an apply that failed, and the trigger comes first", []graph.Resource{part("/f"), daemon(t, "d", "d")}, []graph.Resource{part("/g"), d, first, gone}, true,
			"kv.first:create part.p:delete gone.f:create svc.d:trigger"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDueHost(t)
			h.engine.Registry["part"] = resource.Define[kvSpec, kvObserved, kvData]("part", "", false, partSource{dueSource{h.kv(), h, "part"}})
			h.engine.Registry["gone"] = resource.Define[lineSpec, lineObserved, struct{}]("gone", "", true, goneFile{goneImpl{lineImpl{host: h.host, calls: &h.calls}}})
			h.apply(tc.before...)
			if tc.fails {
				h.fail["delete /f"] = "before"
				if _, err := h.tryApply(part("/g"), tc.before[1]); err == nil {
					t.Fatal("the apply did not fail")
				}
				clear(h.fail)
			}
			if got := fires(h.plan(tc.after...)); got != "svc.d reload by part.p" {
				t.Errorf("planned %q", got)
			}
			if got, err := h.order(tc.after...); got != tc.want || err != nil {
				t.Errorf("got  %s, %v\nwant %s", got, err, tc.want)
			}
			if ran := h.ran(); ran != "reload d" {
				t.Errorf("ran %q", ran)
			}
			h.settled(tc.after...)
		})
	}
}

// TestForgottenPathStillTriggers: a replaced path that is forgotten only
// after its replacement was made, as something had to leave the new path
// first, fires the triggers that list the resource, as the plan says.
func TestForgottenPathStillTriggers(t *testing.T) {
	f := pathFixture(t)
	svc := typed(t, "edit.svc", "svc")
	svc.TriggeredBy = []string{"dir.conf"}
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
				leave[r] = removal{at: rnd.IntN(2) * last, from: k + 1, by: last - rnd.IntN(3)}
			case 5:
				if cleared[k] {
					leave[r] = removal{at: 0, by: last}
					break
				}
				cleared[k] = true
				leave[r] = removal{at: k, by: k, ready: k + 1, clears: true}
			}
			if rm := leave[r]; !rm.clears {
				rm.ready = []int{0, 0, rnd.IntN(last) + 1, last + 1}[rnd.IntN(4)]
				for i := range last {
					if rnd.IntN(8) == 0 {
						rm.triggers = append(rm.triggers, i)
					}
				}
				leave[r] = rm
			}
		}
		cyclic := seed%4 == 0
		if cyclic {
			recs[0].DependsOn = []string{fmt.Sprint("r", n-1)}
		}
		// goes is the step at which each goes without any trigger.
		goes, untriggered := map[*state.Record]int{}, maps.Clone(leave)
		for r, rm := range untriggered {
			rm.triggers = nil
			untriggered[r] = rm
		}
		steps, _ := deleteOrder(nil, untriggered, last, reg)
		for i, s := range steps {
			for _, r := range s {
				goes[r] = i
			}
		}
		steps, early := deleteOrder(nil, leave, last, reg)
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
		for _, e := range early {
			if e[1] < e[0] || e[1] >= last {
				t.Errorf("seed %d: item %d is to come after %d", seed, e[0], e[1])
			}
		}
		if cyclic {
			continue
		}
		// own is the first step to which a trigger can bring r forward, for r
		// alone, and the item that must come before the trigger for that.
		own := func(r *state.Record) (step, item int) {
			if n := goes[r]; n < last && n < leave[r].ready {
				return n, n
			}
			return leave[r].ready, leave[r].ready - 1
		}
		// chain is r and all that go before it.
		var chain func(r *state.Record) []*state.Record
		chain = func(r *state.Record) []*state.Record {
			out := []*state.Record{r}
			for _, o := range recs {
				if slices.Contains(o.DependsOn, r.Address) {
					out = append(out, chain(o)...)
				}
			}
			return out
		}
		// ready is that step for r and all that go before it.
		ready := func(r *state.Record) int {
			n := 0
			for _, o := range chain(r) {
				step, _ := own(o)
				n = max(n, step)
			}
			return n
		}
		// trigger is the first item that r goes before, or last.
		trigger := func(r *state.Record) int {
			for _, i := range leave[r].triggers {
				if i >= ready(r) {
					return i
				}
			}
			return last
		}
		// asked reports whether r, or one that waits for it, had to go before
		// step, by what when says of each.
		var asked func(r *state.Record, step int, when func(r *state.Record) int) bool
		asked = func(r *state.Record, step int, when func(r *state.Record) int) bool {
			return when(r) < step || slices.ContainsFunc(r.DependsOn, func(d string) bool {
				i := slices.IndexFunc(recs, func(o *state.Record) bool { return o.Address == d })
				return asked(recs[i], step, when)
			})
		}
		by := func(r *state.Record) int { return min(leave[r].by, trigger(r)) }
		unasked := func(r *state.Record) int { return min(leave[r].at, leave[r].by) }
		// Each item that comes too soon for a record is to come after all that
		// this and those before it wait for.
		want := map[[2]int]bool{}
		for _, r := range recs {
			for _, i := range leave[r].triggers {
				if i >= ready(r) || ready(r) > last {
					continue
				}
				for _, o := range chain(r) {
					if step, item := own(o); step > i {
						want[[2]int{i, item}] = true
					}
				}
			}
		}
		said := map[[2]int]bool{}
		for _, e := range early {
			said[e] = true
		}
		if !maps.Equal(said, want) {
			t.Errorf("seed %d: too early: %v, want %v", seed, said, want)
		}
		for _, r := range recs {
			for _, d := range r.DependsOn {
				if place[r.Address] > place[d] {
					t.Errorf("seed %d: %s goes after %s, which it depends on", seed, r.Address, d)
				}
			}
			if l := leave[r]; step[r.Address] > l.by {
				t.Errorf("seed %d: %s goes at %d, later than %d", seed, r.Address, step[r.Address], l.by)
			} else if step[r.Address] < l.from && !asked(r, l.from, by) {
				t.Errorf("seed %d: %s goes at %d, sooner than %d", seed, r.Address, step[r.Address], l.from)
			} else if step[r.Address] > trigger(r) {
				t.Errorf("seed %d: %s goes at %d, after what it triggers at %d", seed, r.Address, step[r.Address], trigger(r))
			} else if step[r.Address] < l.ready && !asked(r, l.ready, unasked) {
				t.Errorf("seed %d: a trigger brings %s to %d, before it is ready at %d", seed, r.Address, step[r.Address], l.ready)
			}
		}
	}
}
