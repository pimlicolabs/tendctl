package resources

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

func preventDestroy(r *graph.Resource) { r.Lifecycle.PreventDestroy = true }

// TestFileLineRemovalPlan: the plan says whether a removal deletes the line, as
// it does with one that tend added, and prevent_destroy refuses that alone.
func TestFileLineRemovalPlan(t *testing.T) {
	const (
		exact = `{"path":"$/f","line":"b=1","create":true}`
		keyed = `{"path":"$/f","line":"b=1","regexp":"^b="}`
		moved = `{"path":"$/g","line":"b=1","create":true}`
	)
	for _, tc := range []struct {
		name   string
		before string // what the file holds before tend, "" for no file
		spec   string // of file_line.l
		byHand string // what the file holds after the apply, when a person changes it
		// after is what the config has instead: name and spec, or nothing.
		after   [2]string
		deletes bool
		left    string // what the file holds in the end, "" for no file
	}{
		{name: "a line it added", before: "a=1\n", spec: exact, deletes: true, left: "a=1\n"},
		{name: "a line in a file it made", spec: exact, deletes: true},
		{name: "a line it found", before: "a=1\nb=1\n", spec: exact, left: "a=1\nb=1\n"},
		{name: "a line it changed", before: "a=1\nb=0\n", spec: keyed, left: "a=1\nb=1\n"},
		{name: "a line changed by hand", before: "a=1\n", spec: keyed, byHand: "a=1\nb=2\n", left: "a=1\nb=2\n"},
		{name: "a line deleted by hand", before: "a=1\n", spec: exact, byHand: "a=1\n", left: "a=1\n"},
		{name: "a line another keeps", before: "a=1\n", spec: exact, after: [2]string{"other", keyed}, left: "a=1\nb=1\n"},
		{name: "a line its replacement keeps", before: "a=1\n", spec: exact, after: [2]string{"l", keyed}, left: "a=1\nb=1\n"},
		{name: "replaced by a line elsewhere", before: "a=1\n", spec: exact, after: [2]string{"l", moved}, deletes: true, left: "a=1\n"},
		{name: "a line it found, replaced", before: "a=1\nb=1\n", spec: exact, after: [2]string{"l", moved}, left: "a=1\nb=1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAbsentHost(t)
			path := filepath.Join(h.dir, "f")
			if tc.before != "" {
				write(t, path, tc.before, 0o644)
			}
			h.apply("file_line.l:create", h.res("file_line", "l", tc.spec, preventDestroy))
			if tc.byHand != "" {
				write(t, path, tc.byHand, 0o644)
			}
			var after []graph.Resource
			if tc.after[0] != "" {
				after = append(after, h.res("file_line", tc.after[0], tc.after[1]))
			}
			if tc.deletes {
				h.fails("prevent_destroy", after...)
				h.apply("", h.res("file_line", "l", tc.spec))
			}
			p, err := h.engine.Apply(t.Context(), &graph.Graph{Resources: after}, nil)
			if err != nil {
				t.Fatal(err)
			}
			said := false
			for _, c := range p.Changes {
				if c.Address != "file_line.l" {
					continue
				}
				said = true
				if stays := c.Setting && c.Action == engine.Delete || c.OldSetting; stays == tc.deletes {
					t.Errorf("the plan says that the line stays: %v", stays)
				}
			}
			if got, _ := os.ReadFile(path); !said || string(got) != tc.left {
				t.Errorf("plan %q, left %q, want %q", planned(p), got, tc.left)
			}
		})
	}
}

// TestArchivesDirectoryStaysOrIsPurged: an archive in a directory that a
// package made leaves that when it is removed. A directory above it that purges
// then deletes it, in the same apply, but not before a new archive is there.
func TestArchivesDirectoryStaysOrIsPurged(t *testing.T) {
	src := filepath.Join(t.TempDir(), "app.tar")
	content := buildTar(t, []tarEntry{{name: "index.html", mode: 0o644, body: "app's page"}})
	write(t, src, string(content), 0o644)
	m := myMeta(t, "0755")
	// host has a package, which brings entries, the directory webapps, which
	// purges, and an archive in it.
	host := func(t *testing.T, brings ...string) (h *absentHost, archive func(path, sum string) graph.Resource, others []graph.Resource) {
		h = newAbsentHost(t)
		h.engine.Registry["archive"] = Archive
		h.pkg.brings = brings
		archive = func(path, sum string) graph.Resource {
			return h.res("archive", "app", fmt.Sprintf(`{"path":"$/webapps/%s","source":%q,"sha256":%q,"owner":%q,"group":%q}`,
				path, src, sum, m.Owner, m.Group), after("directory.d"))
		}
		others = []graph.Resource{
			h.res("package", "p", `{"name":"tomcat","version":"1"}`),
			h.directory("d", "webapps", `,"purge_unmanaged":true`, after("package.p")),
		}
		all := append(slices.Clone(others), archive("ROOT", sha256Hex(content)))
		h.apply("package.p:create directory.d:create archive.app:create", all...)
		h.converged(all...)
		return h, archive, others
	}

	t.Run("the package's", func(t *testing.T) {
		h, _, others := host(t, "webapps/ROOT/index.html", "webapps/ROOT/logo")
		if p := h.apply("archive.app:delete directory.d:update", others...); p.HasDrift() {
			t.Errorf("drift: %+v", p.Drift)
		}
		h.converged(others...)
		h.has("webapps/")
	})
	t.Run("the archive's own", func(t *testing.T) {
		h, _, others := host(t)
		h.apply("archive.app:delete", others...)
		h.converged(others...)
		h.has("webapps/")
	})
	t.Run("the package's, replaced", func(t *testing.T) {
		h, archive, others := host(t, "webapps/ROOT/logo")
		// The new one fails: the old one is still there.
		bad := append(slices.Clone(others), archive("new", strings.Repeat("0", 64)))
		if _, err := h.engine.Apply(t.Context(), &graph.Graph{Resources: bad}, nil); err == nil {
			t.Fatal("no error for the wrong archive")
		}
		h.has("webapps/ webapps/ROOT/ webapps/ROOT/index.html webapps/ROOT/logo")
	})
}

// TestCheckoutsDirectoryStaysOrIsPurged: the same for a checkout that was cloned
// into an empty directory, and that a file in it leaves with. One that git_repo
// made goes with it.
func TestCheckoutsDirectoryStaysOrIsPurged(t *testing.T) {
	r := newGitRemote(t)
	for _, tc := range []struct {
		name, there, removal string
	}{
		{"cloned into an empty directory", "apps/site/", "file.env:delete git_repo.r:delete directory.d:update"},
		{"git_repo's own", "apps/", "file.env:delete git_repo.r:delete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAbsentHost(t)
			h.engine.Registry["git_repo"] = GitRepo
			mkTree(t, h.dir, tc.there)
			d := h.directory("d", "apps", `,"purge_unmanaged":true`)
			repo := h.res("git_repo", "r", fmt.Sprintf(`{"url":%q,"path":"$/apps/site","user":%q}`, "file://"+r.dir, myMeta(t, "").Owner), after("directory.d"))
			env := h.file("env", "apps/site/.env", after("git_repo.r"))
			h.apply("directory.d:create git_repo.r:create file.env:create", d, repo, env)
			h.converged(d, repo, env)
			if p := h.apply(tc.removal, d); p.HasDrift() {
				t.Errorf("drift: %+v", p.Drift)
			}
			h.converged(d)
			h.has("apps/")
		})
	}
}

// TestCheckoutsDirectoryStaysWhileNeeded: the directory of a checkout is not
// purged before what depends on the checkout, and leaves with it, is removed.
// That can be after the directory above it has its turn: once this apply has put
// back what the removal needs. What is forgotten needs nothing.
func TestCheckoutsDirectoryStaysWhileNeeded(t *testing.T) {
	r := newGitRemote(t)
	for _, tc := range []struct {
		name, changed, removal string // changed is a file that someone changes by hand
		forgets                bool   // the exec says on_remove = "forget"
	}{
		{name: "nothing changed by hand", removal: "exec.x:delete git_repo.r:delete"},
		{name: "its tool did", changed: "tool", removal: "file.tool:update exec.x:delete git_repo.r:delete"},
		{name: "the directory above did", changed: "apps/stray", removal: "directory.d:update exec.x:delete git_repo.r:delete"},
		{name: "forgotten", changed: "tool", forgets: true, removal: "exec.x:forget git_repo.r:delete directory.d:update file.tool:update"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAbsentHost(t)
			h.engine.Registry["git_repo"], h.engine.Registry["exec"] = GitRepo, Exec
			mkTree(t, h.dir, "apps/site/")
			user := myMeta(t, "").Owner
			d := h.directory("d", "apps", `,"purge_unmanaged":true`)
			tool := h.file("tool", "tool", after("directory.d"))
			repo := h.res("git_repo", "r", fmt.Sprintf(`{"url":%q,"path":"$/apps/site","user":%q}`, "file://"+r.dir, user), after("directory.d"))
			x := h.res("exec", "x", fmt.Sprintf(`{"command":"touch $/apps/site/done","creates":"$/apps/site/done","undo":"cd $/apps/site && rm done","user":%q}`, user),
				after("git_repo.r", "file.tool"))
			if tc.forgets {
				x.Lifecycle.OnRemove = graph.OnRemoveForget
			}
			h.apply("directory.d:create file.tool:create git_repo.r:create exec.x:create", d, tool, repo, x)
			h.converged(d, tool, repo, x)
			if tc.changed != "" {
				write(t, filepath.Join(h.dir, tc.changed), "by hand", 0o644)
			}
			h.apply(tc.removal, d, tool)
			if !tc.forgets {
				h.has("apps/ apps/site/ tool")
				h.apply("directory.d:update", d, tool)
			}
			h.converged(d, tool)
			h.has("apps/ tool")
		})
	}
}

// TestArchiveInAnArchiveLeaves: the archive that has another one in one of its
// directories puts back an entry that the other one's removal deletes, also when
// nothing but that tells it: they have the same.
func TestArchiveInAnArchiveLeaves(t *testing.T) {
	h := newAbsentHost(t)
	h.engine.Registry["archive"] = Archive
	m := myMeta(t, "0755")
	archive := func(name, path, entry string, with ...func(*graph.Resource)) graph.Resource {
		src := filepath.Join(t.TempDir(), name)
		content := buildTar(t, []tarEntry{{name: entry, mode: 0o644, body: "page"}})
		write(t, src, string(content), 0o644)
		return h.res("archive", name, fmt.Sprintf(`{"path":"$/%s","source":%q,"sha256":%q,"owner":%q,"group":%q}`,
			path, src, sha256Hex(content), m.Owner, m.Group), with...)
	}
	outer := archive("outer", "server", "webapps/ROOT/index.html")
	inner := archive("inner", "server/webapps/ROOT", "index.html", after("archive.outer"))
	h.apply("archive.outer:create archive.inner:create", outer, inner)
	h.apply("archive.inner:delete archive.outer:update", outer)
	h.converged(outer)
	h.has("server/ server/webapps/ server/webapps/ROOT/ server/webapps/ROOT/index.html")
}
