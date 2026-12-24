package resources

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// TestForgottenStaysInWhatGoes: a removal that deletes what is around it leaves
// what the same apply forgets, whatever says so and whichever path leads there.
// A purge does not: what is forgotten is not managed in it any more.
func TestForgottenStaysInWhatGoes(t *testing.T) {
	forget := func(r *graph.Resource) { r.Lifecycle.OnRemove = graph.OnRemoveForget }
	block := []graph.Removed{{From: "directory.data", OnRemove: graph.OnRemoveForget}}
	for _, tc := range []struct {
		name string
		// data is where the config says the directory is.
		data    string
		with    []func(*graph.Resource)
		removed []graph.Removed
		// after is the config that forgets it.
		after func(h *absentHost) []graph.Resource
		want  string
	}{
		{name: "its lifecycle", data: "app/data", with: []func(*graph.Resource){forget}, want: "app/ app/data/ app/data/precious link"},
		{name: "a removed block", data: "app/data", removed: block, want: "app/ app/data/ app/data/precious link"},
		{name: "through a link", data: "link/data", removed: block, want: "app/ app/data/ app/data/precious link"},
		{name: "below what nothing manages", data: "app/a/b", removed: block, want: "app/ app/a/ app/a/b/ app/a/b/precious link"},
		{name: "the directory moves", data: "app/data", removed: block, want: "app/ app/data/ app/data/precious link new/",
			after: func(h *absentHost) []graph.Resource { return []graph.Resource{h.directory("app", "new", "")} }},
		{name: "the directory purges", data: "app/data", removed: block, want: "app/ link",
			after: func(h *absentHost) []graph.Resource {
				return []graph.Resource{h.directory("app", "app", `,"purge_unmanaged":true`)}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAbsentHost(t)
			mkTree(t, h.dir, "link>app")
			rs := []graph.Resource{h.directory("app", "app", ""), h.file("conf", "app/conf", after("directory.app")),
				h.directory("data", tc.data, "", append(tc.with, after("directory.app"))...)}
			g := &graph.Graph{Resources: rs}
			if _, err := h.engine.Apply(context.Background(), g, nil); err != nil {
				t.Fatal(err)
			}
			mkTree(t, h.dir, tc.data+"/precious", "app/stray")
			g = &graph.Graph{Removed: tc.removed}
			if tc.after != nil {
				g.Resources = tc.after(h)
			}
			if _, err := h.engine.Apply(context.Background(), g, nil); err != nil {
				t.Fatal(err)
			}
			h.has(tc.want)
			h.converged(g.Resources...)
		})
	}

	// A directory around it that purges takes it along in the same apply, whose
	// plan says so, whatever else changes.
	for _, tc := range []struct{ extra, data string }{
		{"", "app/data"}, {`,"mode":"0700"`, "app/data"}, {"", "link/data"},
	} {
		h := newAbsentHost(t)
		mkTree(t, h.dir, "link>top/app")
		purging := func(extra string) graph.Resource {
			return h.directory("top", "top", `,"purge_unmanaged":true`+extra)
		}
		if _, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{purging(""), h.directory("app", "top/app", "", after("directory.top")),
			h.directory("data", strings.Replace(tc.data, "app/", "top/app/", 1), "", after("directory.app"))}}, nil); err != nil {
			t.Fatal(err)
		}
		mkTree(t, h.dir, "top/app/data/precious")
		p, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{purging(tc.extra)}, Removed: block}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := planned(p), "directory.data:forget directory.app:delete directory.top:update"; got != want {
			t.Fatalf("%+v: plan %q, want %q", tc, got, want)
		}
		if !slices.ContainsFunc(p.Changes[2].Diff, func(d engine.FieldDiff) bool {
			return d.Attr == "unmanaged" && reflect.DeepEqual(d.Old, []any{"app"})
		}) || p.HasDrift() {
			t.Errorf("%+v: diff %+v, drift %+v", tc, p.Changes[2].Diff, p.Drift)
		}
		h.has("link top/")
		h.converged(purging(tc.extra))
	}

	// The directory cannot make way for a link or a file: the plan says so,
	// before anything is deleted.
	for _, typ := range []string{"symlink", "file"} {
		h := newAbsentHost(t)
		h.apply("directory.app:create directory.data:create file.conf:create", h.directory("app", "app", ""),
			h.directory("data", "app/data", "", after("directory.app")), h.file("conf", "app/conf", after("directory.app")))
		instead := h.file("app", "app")
		if typ == "symlink" {
			instead = h.res("symlink", "app", `{"path":"$/app","target":"elsewhere"}`)
		}
		_, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{instead}, Removed: block}, nil)
		if err == nil || !strings.HasPrefix(err.Error(), typ+".app: read: ") || !strings.HasSuffix(err.Error(), ": directory.app leaves the config, but what is forgotten in "+h.dir+"/app keeps it") {
			t.Fatalf("%s: err = %v", typ, err)
		}
		h.has("app/ app/conf app/data/")
	}
	// The other way around, what is forgotten was never in the link.
	h := newAbsentHost(t)
	mkTree(t, h.dir, "real/")
	link := h.res("symlink", "app", `{"path":"$/app","target":"real"}`)
	h.apply("symlink.app:create directory.data:create", link, h.directory("data", "app/data", "", after("symlink.app")))
	if _, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{h.directory("app", "app", "")}, Removed: block}, nil); err != nil {
		t.Fatal(err)
	}
	h.has("app/ real/ real/data/")
	h.converged(h.directory("app", "app", ""))

	// It is gone already: nothing keeps the directory.
	h = newAbsentHost(t)
	h.apply("directory.app:create directory.data:create", h.directory("app", "app", ""), h.directory("data", "app/data", "", forget, after("directory.app")))
	must(t, os.Remove(filepath.Join(h.dir, "app/data")))
	h.apply("directory.data:forget directory.app:delete")
	h.has("")
}

// archive is an archive with a file bin, extracted at path.
func (h *absentHost) archive(name, path string, with ...func(*graph.Resource)) graph.Resource {
	h.t.Helper()
	h.engine.Registry["archive"] = Archive
	tarball := buildTar(h.t, []tarEntry{{name: "bin", mode: 0o755, body: "x"}})
	source := filepath.Join(filepath.Dir(h.dir), "bin.tar")
	must(h.t, os.WriteFile(source, tarball, 0o644))
	m := myMeta(h.t, "0755")
	return h.res("archive", name, fmt.Sprintf(`{"path":"$/%s","source":%q,"sha256":%q,"owner":%q,"group":%q}`, path, source, sha256Hex(tarball), m.Owner, m.Group), with...)
}

// TestForgottenAtAPathThatGoes: what is forgotten at the very path of something
// that leaves the config keeps that path too, and the plan knows it.
func TestForgottenAtAPathThatGoes(t *testing.T) {
	for _, typ := range []string{"archive", "file_line"} {
		for _, extra := range []string{"", `,"mode":"0700"`} {
			h := newAbsentHost(t)
			top := h.directory("top", "top", `,"purge_unmanaged":true`)
			goes, forgotten := h.directory("app", "top/app", "", after("directory.top")), h.archive("app", "top/app", after("directory.app"))
			if typ == "file_line" {
				goes, forgotten = h.file("app", "top/app", after("directory.top")), h.res(typ, "app", `{"path":"$/top/app","line":"x"}`, after("file.app"))
			}
			block := []graph.Removed{{From: typ + ".app", OnRemove: graph.OnRemoveForget}}
			if _, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{top, goes, forgotten}}, nil); err != nil {
				t.Fatal(err)
			}

			// A link cannot take the path, which the plan says before anything is
			// deleted.
			link := h.res("symlink", "app", `{"path":"$/top/app","target":"elsewhere"}`, after("directory.top"))
			_, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{top, link}, Removed: block}, nil)
			if err == nil || !strings.HasPrefix(err.Error(), "symlink.app: read: ") {
				t.Fatalf("%s: err = %v", typ, err)
			}

			top = h.directory("top", "top", `,"purge_unmanaged":true`+extra)
			p, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{top}, Removed: block}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := planned(p), typ+".app:forget "+goes.Address()+":delete directory.top:update"; got != want {
				t.Fatalf("plan %q, want %q", got, want)
			}
			if !slices.ContainsFunc(p.Changes[2].Diff, func(d engine.FieldDiff) bool {
				return d.Attr == "unmanaged" && reflect.DeepEqual(d.Old, []any{"app"})
			}) {
				t.Errorf("%s: diff %+v", typ, p.Changes[2].Diff)
			}
			h.has("top/")
			h.converged(top)
		}
	}
}

// TestForgottenStaysAfterAFailure: an apply that stops between the forgetting
// and the removal around it leaves the next one to know what stays.
func TestForgottenStaysAfterAFailure(t *testing.T) {
	h := newAbsentHost(t)
	rs := []graph.Resource{h.directory("app", "app", ""), h.res("package", "stuck", `{"name":"stuck"}`, after("directory.app")),
		h.directory("data", "app/data", "", after("directory.app"))}
	h.apply("directory.app:create package.stuck:create directory.data:create", rs...)
	mkTree(t, h.dir, "app/data/precious")
	const want = "directory.data:forget package.stuck:delete directory.app:delete"
	g := &graph.Graph{Removed: []graph.Removed{{From: "directory.data", OnRemove: graph.OnRemoveForget}}}
	h.pkg.stuck = true
	if p, err := h.engine.Apply(context.Background(), g, nil); err == nil || !strings.HasSuffix(err.Error(), "stuck") || planned(p) != want {
		t.Fatalf("plan %q, err = %v", planned(p), err)
	}
	h.pkg.stuck = false
	// Also without the removed block: it is forgotten.
	h.apply("package.stuck:delete directory.app:delete")
	h.has("app/ app/data/ app/data/precious")
	h.converged()
}

// TestForgottenByAFailedApply: what an apply forgot before it failed is no
// longer tend's, whatever the config says next.
func TestForgottenByAFailedApply(t *testing.T) {
	forget := func(r *graph.Resource) { r.Lifecycle.OnRemove = graph.OnRemoveForget }
	remove := func(r *graph.Resource) { r.Lifecycle.OnRemove = graph.OnRemoveDelete }
	// failed applies directory.data, then rs, of which file.typo fails.
	failed := func(t *testing.T, want string, removed []graph.Removed, rs func(h *absentHost) []graph.Resource) *absentHost {
		h := newAbsentHost(t)
		h.apply("directory.data:create", h.directory("data", "data", ""))
		mkTree(t, h.dir, "data/precious")
		h.stops(want, &graph.Graph{Removed: removed, Resources: rs(h)})
		return h
	}
	replaced := func(t *testing.T) *absentHost {
		return failed(t, "directory.data:replace file.typo:create", nil, func(h *absentHost) []graph.Resource {
			return []graph.Resource{h.directory("data", "new", "", forget), h.file("typo", "nowhere/x", after("directory.data"))}
		})
	}
	removed := func(t *testing.T) *absentHost {
		return failed(t, "directory.data:forget file.typo:create", []graph.Removed{{From: "directory.data", OnRemove: graph.OnRemoveForget}},
			func(h *absentHost) []graph.Resource { return []graph.Resource{h.file("typo", "nowhere/x")} })
	}

	t.Run("replaced, then without on_remove", func(t *testing.T) {
		h := replaced(t)
		h.apply("", h.directory("data", "new", ""))
		h.has("data/ data/precious new/")
		h.converged(h.directory("data", "new", ""))
	})
	t.Run("removed, then elsewhere", func(t *testing.T) {
		h := removed(t)
		h.apply("directory.data:create", h.directory("data", "new", ""))
		h.has("data/ data/precious new/")
		h.converged(h.directory("data", "new", ""))
	})
	t.Run("removed, then by another address", func(t *testing.T) {
		h := removed(t)
		p := h.apply("directory.other:create", h.directory("other", "data", ""))
		if !p.Changes[0].Adopt {
			t.Fatalf("not adopted: %+v", p.Changes[0])
		}
		if p, err := h.plan(); err != nil || planned(p) != "directory.other:undecided" {
			t.Fatalf("plan %q, %v", planned(p), err)
		}
	})
	t.Run("removed, then nothing", func(t *testing.T) {
		h := removed(t)
		if p, err := h.plan(); err != nil || !p.Empty() || p.Done() || !slices.Equal(p.Forgotten, []string{"directory.data"}) || p.Unrecorded != nil {
			t.Fatalf("plan %+v, %v", p, err)
		}
		h.apply("")
		h.converged()
		h.has("data/ data/precious")
	})
	t.Run("managed again, then deleted", func(t *testing.T) {
		h := removed(t)
		h.stops("directory.other:create file.typo:create", &graph.Graph{Resources: []graph.Resource{
			h.directory("other", "data", "", remove), h.file("typo", "nowhere/x", after("directory.other"))}})
		h.apply("directory.other:delete")
		h.has("")
	})
	t.Run("managed again by another path, then deleted", func(t *testing.T) {
		h := newAbsentHost(t)
		mkTree(t, h.dir, "real/", "link>real")
		h.apply("directory.data:create", h.directory("data", "link/data", ""))
		h.stops("directory.data:forget file.typo:create", &graph.Graph{Removed: []graph.Removed{{From: "directory.data", OnRemove: graph.OnRemoveForget}},
			Resources: []graph.Resource{h.file("typo", "nowhere/x")}})
		h.stops("directory.other:create file.typo:create", &graph.Graph{Resources: []graph.Resource{
			h.directory("other", "real/data", "", remove), h.file("typo", "nowhere/x", after("directory.other"))}})
		h.apply("directory.other:delete")
		h.has("link real/")
	})
	t.Run("managed again as another type, then deleted", func(t *testing.T) {
		h := removed(t)
		must(t, os.RemoveAll(filepath.Join(h.dir, "data")))
		h.stops("file.data:create file.typo:create", &graph.Graph{Resources: []graph.Resource{
			h.file("data", "data"), h.file("typo", "nowhere/x", after("file.data"))}})
		h.apply("file.data:delete")
		h.has("")
	})
	t.Run("removed, then absent above it", func(t *testing.T) {
		h := newAbsentHost(t)
		app := h.directory("app", "app", "")
		h.apply("directory.app:create directory.data:create", app, h.directory("data", "app/data", "", after("directory.app")))
		block := graph.Removed{From: "directory.data", OnRemove: graph.OnRemoveForget}
		h.stops("directory.data:forget file.typo:create", &graph.Graph{Removed: []graph.Removed{block}, Resources: []graph.Resource{app, h.file("typo", "nowhere/x")}})
		g := &graph.Graph{Removed: []graph.Removed{block}, Resources: []graph.Resource{h.absent("directory", "app", "app")}}
		want := fmt.Sprintf("directory.app keeps %s/app absent, but directory.data leaves %[1]s/app/data on the host", h.dir)
		if _, err := h.engine.Plan(context.Background(), g); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("err = %v, want %q", err, want)
		}
		// What the error says to do.
		g.Removed[0].OnRemove = graph.OnRemoveDelete
		if _, err := h.engine.Apply(context.Background(), g, nil); err != nil {
			t.Fatal(err)
		}
		h.has("")
	})
	// The switch to a release: the old one goes last, when the link leads to the
	// new one.
	t.Run("through a link that leads elsewhere since", func(t *testing.T) {
		for _, again := range []bool{false, true} { // whether the next config has it again
			h := newAbsentHost(t)
			release := func(n string) []graph.Resource {
				return []graph.Resource{h.directory("release", "releases/"+n, ""),
					h.res("symlink", "current", `{"path":"$/current","target":"releases/`+n+`"}`, after("directory.release"))}
			}
			data := h.directory("data", "current/data", "", after("symlink.current"))
			line := h.res("file_line", "conf", `{"path":"$/current/conf","line":"x"}`, after("symlink.current"))
			mkTree(t, h.dir, "releases/")
			if _, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: append(release("1"), data)}, nil); err != nil {
				t.Fatal(err)
			}
			mkTree(t, h.dir, "releases/1/data/precious", "releases/1/conf")
			h.apply("file_line.conf:create", append(release("1"), data, line)...)

			forget := []graph.Removed{{From: "directory.data", OnRemove: graph.OnRemoveForget}, {From: "file_line.conf", OnRemove: graph.OnRemoveForget}}
			h.stops("file_line.conf:forget directory.data:forget directory.release:replace symlink.current:update file.typo:create",
				&graph.Graph{Removed: forget, Resources: append(release("2"), h.file("typo", "nowhere/x", after("symlink.current")))})
			want := "current releases/ releases/1/ releases/1/conf releases/1/data/ releases/1/data/precious releases/2/"
			g := &graph.Graph{Removed: forget, Resources: release("2")}
			if again {
				g, want = &graph.Graph{Resources: append(g.Resources, data)}, want+" releases/2/data/"
			}
			if _, err := h.engine.Apply(context.Background(), g, nil); err != nil {
				t.Fatal(err)
			}
			h.has(want)
			h.converged(g.Resources...)
		}
	})
	t.Run("at the path of an older record, then that goes", func(t *testing.T) {
		h := newAbsentHost(t)
		h.apply("directory.app:create archive.app:create", h.directory("app", "app", ""), h.archive("app", "app", after("directory.app")))
		h.stops("archive.app:forget file.typo:create", &graph.Graph{Removed: []graph.Removed{{From: "archive.app", OnRemove: graph.OnRemoveForget}},
			Resources: []graph.Resource{h.directory("app", "app", ""), h.file("typo", "nowhere/x")}})
		h.apply("directory.app:delete")
		h.has("app/ app/bin")
	})
	t.Run("a second record of it", func(t *testing.T) {
		h := newAbsentHost(t)
		h.apply("directory.data:create", h.directory("data", "data", ""))
		st, err := h.engine.Store.Load()
		must(t, err)
		old := *st.Resources["directory.data"]
		old.Address = "directory.old"
		st.Deposed = append(st.Deposed, &old)
		must(t, h.engine.Store.Save(st))
		h.stops("directory.old:forget file.typo:create", &graph.Graph{Resources: []graph.Resource{h.directory("data", "data", ""), h.file("typo", "nowhere/x")}})
		h.apply("directory.data:delete")
		h.has("")
	})
}

// stops applies g, whose plan must be want, and fails the test unless
// file.typo stops the apply.
func (h *absentHost) stops(want string, g *graph.Graph) {
	h.t.Helper()
	p, err := h.engine.Apply(context.Background(), g, nil)
	if err == nil || !strings.HasPrefix(err.Error(), "file.typo: ") || planned(p) != want {
		h.t.Fatalf("plan %q, want %q; err = %v", planned(p), want, err)
	}
}
