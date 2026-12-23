package resources

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

	// It is gone already: nothing keeps the directory.
	h := newAbsentHost(t)
	h.apply("directory.app:create directory.data:create", h.directory("app", "app", ""), h.directory("data", "app/data", "", forget, after("directory.app")))
	must(t, os.Remove(filepath.Join(h.dir, "app/data")))
	h.apply("directory.data:forget directory.app:delete")
	h.has("")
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
	// Also without the removed block, whose word the record has.
	h.apply(want)
	h.has("app/ app/data/ app/data/precious")
	h.converged()
}
