package engine

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// kvReal is the kv type on a host whose keys are paths, which symlinks lead
// to, and whose Delete leaves what another resource has by any name.
type kvReal struct{ kvImpl }

func (kvReal) at(s *kvSpec) *kvSpec {
	r := *s
	r.Key = resource.RealFile(s.Key)
	return &r
}

func (k kvReal) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	return k.kvImpl.Read(c, k.at(s))
}

func (k kvReal) Create(c *resource.Ctx, s *kvSpec, o *kvObserved) (kvData, error) {
	return k.kvImpl.Create(c, k.at(s), o)
}

func (k kvReal) Update(c *resource.Ctx, s *kvSpec, o kvObserved, d kvData) error {
	return k.kvImpl.Update(c, k.at(s), o, d)
}

func (k kvReal) Delete(c *resource.Ctx, s *kvSpec, d kvData) error {
	if c.Managed[s.Key] && !c.Leaving[s.Key] {
		return nil
	}
	return k.kvImpl.Delete(c, k.at(s), d)
}

// kvEditor is kvReal as a type that edits the file at its key.
type kvEditor struct{ kvReal }

func (kvEditor) ID(s *kvSpec) string { return s.Key + ": mark" }

func (kvEditor) EditedFile(s *kvSpec) string { return s.Key }

// linkedDirs makes usr/bin and the link bin to it, and etc/on, a link to
// etc/x, under a directory it returns, and registers kvReal as file and tree,
// and kvEditor as edit.
func linkedDirs(t *testing.T, f *fixture) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"usr/bin", "etc"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"bin": "usr/bin", "etc/on": "x"} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	f.engine.Registry = resource.NewRegistry(
		resource.Define[kvSpec, kvObserved, kvData]("file", "", true, kvReal{f.kv()}),
		resource.Define[kvSpec, kvObserved, kvData]("tree", "", true, kvReal{f.kv()}),
		resource.Define[kvSpec, kvObserved, kvData]("edit", "", false, kvEditor{kvReal{f.kv()}}))
	return root
}

// Two resources that reach one file by two paths fail the plan, which names
// both: of one type or two, that claim the path or edit the file. A link and
// the file it leads to are two things.
func TestOneFileByTwoPaths(t *testing.T) {
	f := newFixture(t)
	root := linkedDirs(t, f)
	for _, tc := range []struct{ a, pathA, b, pathB, both string }{
		{"file", "/usr/bin/x", "file", "/bin/x", "/usr/bin/x"},
		{"file", "/bin/x", "tree", "/usr/bin/x", "/usr/bin/x"},
		{"file", "/bin/new/x", "file", "/usr/bin/new/x", "/usr/bin/new/x"},
		{"edit", "/etc/x", "edit", "/etc/on", "/etc/x"},
		{"file", "/etc/x", "edit", "/etc/on", "/etc/x"},
		{"file", "/etc/on", "edit", "/etc/on", ""},
		{"file", "/etc/on", "edit", "/etc/x", ""},
		{"file", "/etc/on", "file", "/etc/x", ""},
		{"file", "/bin/x", "edit", "/bin/x", ""},
	} {
		_, err := f.engine.Plan(context.Background(), graphOf(resOfType(t, tc.a, "a", root+tc.pathA, "v"), resOfType(t, tc.b, "b", root+tc.pathB, "v")))
		want := tc.a + ".a and " + tc.b + ".b both manage " + root + tc.both + ", as " + root + tc.pathA + " and " + root + tc.pathB + ": use one path"
		if tc.both == "" && err != nil || tc.both != "" && (err == nil || err.Error() != want) {
			t.Errorf("%s %s, %s %s: err %v", tc.a, tc.pathA, tc.b, tc.pathB, err)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls %v", f.calls)
	}
}

// A resource given another path of the same file goes on with its record:
// nothing is made or deleted on the host.
func TestAnotherPathOfTheSameFile(t *testing.T) {
	for typ, paths := range map[string][2]string{"file": {"/bin/x", "/usr/bin/x"}, "edit": {"/etc/on", "/etc/x"}} {
		f := newFixture(t)
		root := linkedDirs(t, f)
		f.apply(resOfType(t, typ, "a", root+paths[0], "v"))
		f.calls = nil
		now := resOfType(t, typ, "a", root+paths[1], "v")
		if p := f.apply(now); !p.Empty() || !slices.Equal(p.Unrecorded, []string{typ + ".a"}) || p.HasDrift() {
			t.Fatalf("%s: %+v", typ, p)
		}
		if p := f.plan(now); !p.Done() {
			t.Fatalf("%s: not recorded: %+v", typ, p)
		}
		// Under another name as well.
		if got := actions(f.apply(resOfType(t, typ, "b", root+paths[0], "v"))); got != typ+".b:move" {
			t.Fatalf("%s: got %s", typ, got)
		}
		if len(f.calls) != 0 || len(f.host) != 1 {
			t.Fatalf("%s: calls %v, host %v", typ, f.calls, f.host)
		}
		f.apply()
		if len(f.host) != 0 {
			t.Fatalf("%s: host %v", typ, f.host)
		}
	}
}

// Two records of one file, whose paths a link made one since, leave one when
// the config drops the other. The other's removal deletes nothing: of the
// same type it is forgotten, of another type it is told who has the path.
func TestTwoRecordsOfOneFile(t *testing.T) {
	for _, tc := range []struct{ a, b, want string }{
		{"file", "file", "file.b:forget"},
		{"edit", "edit", "edit.b:forget"},
		{"file", "tree", "tree.b:delete"},
	} {
		f := newFixture(t)
		root := linkedDirs(t, f)
		if err := os.Mkdir(root+"/old", 0o755); err != nil {
			t.Fatal(err)
		}
		a, b := resOfType(t, tc.a, "a", root+"/old/x", "v"), resOfType(t, tc.b, "b", root+"/usr/bin/x", "v")
		f.apply(a, b)
		if err := os.Remove(root + "/old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("usr/bin", root+"/old"); err != nil {
			t.Fatal(err)
		}
		delete(f.host, root+"/old/x")
		if _, err := f.engine.Plan(context.Background(), graphOf(a, b)); err == nil || !strings.Contains(err.Error(), "use one path") {
			t.Fatalf("%s, %s: err = %v", tc.a, tc.b, err)
		}
		if got := actions(f.apply(a)); got != tc.want || f.host[root+"/usr/bin/x"] != "v" {
			t.Fatalf("%s, %s: got %s, host %v", tc.a, tc.b, got, f.host)
		}
	}
}

// Ctx.Managed and Ctx.Leaving hold a path that leads through a link by every
// name: as written, as resolved, and in a directory managed by the link.
func TestManagedPathsByEveryName(t *testing.T) {
	f := newFixture(t)
	root := linkedDirs(t, f)
	k := f.kv()
	var managed, leaving []string
	k.onRead = func(c *resource.Ctx, _ *kvSpec) {
		if c.Declared["kv "+root+"/usr/bin/sub"] == nil || c.Declared["kv "+root+"/bin/sub"] == nil {
			t.Errorf("declared %v", c.Declared)
		}
		sorted := func(m map[string]bool) (out []string) {
			for p := range m {
				out = append(out, strings.TrimPrefix(p, root))
			}
			slices.Sort(out)
			return out
		}
		// The first Read of a plan: a later one can be for drift, as the
		// last apply had them.
		if managed == nil {
			managed, leaving = sorted(c.Managed), sorted(c.Leaving)
		}
	}
	plan := func(g *graph.Graph) {
		t.Helper()
		managed = nil
		if _, err := f.engine.Plan(context.Background(), g); err != nil {
			t.Fatal(err)
		}
	}
	f.use(true, k)
	if err := os.Mkdir(root+"/usr/bin/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	dir, file := res(t, "dir", root+"/bin/sub", "v"), res(t, "file", root+"/usr/bin/sub/x", "v")
	f.apply(dir, file)
	plan(graphOf(dir, file))
	want := []string{"/bin/sub", "/bin/sub/x", "/usr/bin/sub", "/usr/bin/sub/x"}
	if !slices.Equal(managed, want) || len(leaving) != 0 {
		t.Fatalf("managed %v, leaving %v", managed, leaving)
	}
	plan(graphOf(dir))
	if !slices.Equal(managed, want) || !slices.Equal(leaving, []string{"/bin/sub/x", "/usr/bin/sub/x"}) {
		t.Fatalf("managed %v, leaving %v", managed, leaving)
	}
	// Forgotten, it is not managed by any name.
	g := graphOf(dir)
	g.Removed = []graph.Removed{{From: "kv.file", OnRemove: graph.OnRemoveForget}}
	plan(g)
	if !slices.Equal(managed, []string{"/bin/sub", "/usr/bin/sub"}) || len(leaving) != 0 {
		t.Fatalf("managed %v, leaving %v", managed, leaving)
	}
}

// A path that changes its type and its name at once is cleared first, as one
// that changes its type alone is.
func TestPathChangesTypeAndName(t *testing.T) {
	f := newFixture(t)
	root := linkedDirs(t, f)
	x := root + "/usr/bin/x"
	f.apply(resOfType(t, "file", "a", root+"/bin/x", "v"))
	f.calls = nil
	if got := actions(f.apply(resOfType(t, "tree", "b", x, "w"))); got != "file.a:delete tree.b:create" {
		t.Fatalf("got %s", got)
	}
	if got := strings.Join(f.calls, ", "); got != "delete "+x+", create "+x {
		t.Fatalf("calls %s", got)
	}
}

// linkImpl is a type whose resources are symlinks on the real file system,
// at their key.
type linkImpl struct{ kvImpl }

func (linkImpl) Read(_ *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	target, err := os.Readlink(s.Key)
	if os.IsNotExist(err) {
		return kvObserved{}, false, nil
	}
	return kvObserved{Value: target}, err == nil, err
}

func (linkImpl) Create(_ *resource.Ctx, s *kvSpec, _ *kvObserved) (kvData, error) {
	if err := os.Remove(s.Key); err != nil && !os.IsNotExist(err) {
		return kvData{}, err
	}
	return kvData{}, os.Symlink(s.Value, s.Key)
}

func (l linkImpl) Update(c *resource.Ctx, s *kvSpec, _ kvObserved, _ kvData) error {
	_, err := l.Create(c, s, nil)
	return err
}

func (linkImpl) Delete(_ *resource.Ctx, s *kvSpec, _ kvData) error { return os.Remove(s.Key) }

// withLinks is linkedDirs with linkImpl registered as link, and the
// directories r1 and r2.
func withLinks(t *testing.T, f *fixture) string {
	t.Helper()
	root := linkedDirs(t, f)
	f.engine.Registry["link"] = resource.Define[kvSpec, kvObserved, kvData]("link", "", true, linkImpl{f.kv()})
	for _, dir := range []string{"r1", "r2"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// A new path through a link that the apply points elsewhere is another
// file's, though it leads to the old one when the plan is made.
func TestNewPathThroughAChangedLink(t *testing.T) {
	for _, typ := range []string{"file", "edit"} {
		f := newFixture(t)
		root := withLinks(t, f)
		current := func(target string) graph.Resource { return resOfType(t, "link", "current", root+"/current", target) }
		a := func(path string) graph.Resource { return resOfType(t, typ, "a", root+path, "v") }
		f.apply(current("r1"), a("/r1/x"))
		f.apply(current("r2"), a("/current/x"))
		if len(f.host) != 1 || f.host[root+"/r2/x"] != "v" {
			t.Fatalf("%s: host %v", typ, f.host)
		}
		if p := f.plan(current("r2"), a("/current/x")); !p.Done() || p.HasDrift() {
			t.Fatalf("%s: %+v", typ, p)
		}

		// Only the old path leads through the link that changes: the new
		// one is where the file is, and it goes on.
		f.calls = nil
		if got := actions(f.apply(current("r1"), a("/r2/x"))); got != "link.current:update" || len(f.calls) != 0 {
			t.Fatalf("%s: got %s, calls %v", typ, got, f.calls)
		}

		// The link is written anew, but leads to where it did: what is
		// there stays tend's.
		f.calls = nil
		f.apply(current(root+"/r2"), a("/current/x"))
		if slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "delete") }) {
			t.Fatalf("%s: calls %v", typ, f.calls)
		}
		if len(f.host) != 1 || f.host[root+"/r2/x"] != "v" || f.ownership(typ+".a") != state.Owned {
			t.Fatalf("%s: host %v, %s", typ, f.host, f.ownership(typ+".a"))
		}

		// A link that leaves the config.
		if got := actions(f.plan(a("/current/x"))); typ == "file" && got != "link.current:delete" {
			t.Fatalf("%s: got %s", typ, got)
		}
		f.apply()
		if len(f.host) != 0 {
			t.Fatalf("%s: host %v", typ, f.host)
		}
	}
}

// Two paths of one file, one through a link that the apply points elsewhere,
// will be two files.
func TestTwoPathsThatPart(t *testing.T) {
	f := newFixture(t)
	root := withLinks(t, f)
	current := func(target string) graph.Resource { return resOfType(t, "link", "current", root+"/current", target) }
	a, b := resOfType(t, "file", "a", root+"/r1/x", "a"), resOfType(t, "file", "b", root+"/current/x", "b")
	f.apply(current("r1"), a)
	if _, err := f.engine.Plan(context.Background(), graphOf(current("r1"), a, b)); err == nil || !strings.Contains(err.Error(), "use one path") {
		t.Fatalf("err = %v", err)
	}
	f.apply(current("r2"), a, b)
	if f.host[root+"/r1/x"] != "a" || f.host[root+"/r2/x"] != "b" {
		t.Fatalf("host %v", f.host)
	}
}

// Deleting an old path that a link made in the same apply leads elsewhere
// leaves what is there: a resource's, or what tend does not manage.
func TestOldPathThroughANewLink(t *testing.T) {
	for _, typ := range []string{"file", "edit"} {
		f := newFixture(t)
		root := withLinks(t, f)
		f.apply(resOfType(t, typ, "a", root+"/old/x", "v"), resOfType(t, typ, "b", root+"/old/y", "v"))
		// The directory went with its content.
		delete(f.host, root+"/old/x")
		delete(f.host, root+"/old/y")
		f.host[root+"/r1/y"] = "by hand"
		f.apply(resOfType(t, "link", "old", root+"/old", "r1"), resOfType(t, typ, "a", root+"/r1/x", "v"), resOfType(t, typ, "b", root+"/r2/y", "v"))
		if len(f.host) != 3 || f.host[root+"/r1/x"] != "v" || f.host[root+"/r1/y"] != "by hand" {
			t.Fatalf("%s: host %v", typ, f.host)
		}
	}
}

// An old path to which a link leads another resource by the time it is
// deleted is that one's.
func TestNewPathLeadsToAnOldOne(t *testing.T) {
	for _, other := range []string{"file", "tree"} {
		f := newFixture(t)
		root := withLinks(t, f)
		current := func(target string) graph.Resource { return resOfType(t, "link", "current", root+"/current", target) }
		f.apply(current("r1"), resOfType(t, "file", "a", root+"/r2/x", "v"))
		f.apply(current("r2"), resOfType(t, "file", "a", root+"/r1/y", "v"), resOfType(t, other, "b", root+"/current/x", "w"))
		if len(f.host) != 2 || f.host[root+"/r2/x"] != "w" {
			t.Fatalf("%s: host %v", other, f.host)
		}
	}
}

// placedData records where a placedKV made its key, as a file's data does.
type placedData struct {
	At string `json:"at"`
}

func (d placedData) MadeAt() string { return d.At }

// placedKV is kvReal as a type whose Delete acts where the key was made.
type placedKV struct{ kvReal }

func (k placedKV) Create(c *resource.Ctx, s *kvSpec, o *kvObserved) (placedData, error) {
	_, err := k.kvReal.Create(c, s, o)
	return placedData{At: k.at(s).Key}, err
}

func (k placedKV) Update(c *resource.Ctx, s *kvSpec, o kvObserved, _ placedData) error {
	return k.kvReal.Update(c, s, o, kvData{})
}

func (k placedKV) Delete(c *resource.Ctx, _ *kvSpec, d placedData) error {
	if resource.RealFile(d.At) != d.At {
		return nil // a link took its place
	}
	return k.kvReal.Delete(c, &kvSpec{Key: d.At}, kvData{})
}

// placedEditor is placedKV as a type that edits the file at its key.
type placedEditor struct{ placedKV }

func (placedEditor) ID(s *kvSpec) string { return s.Key + ": mark" }

func (placedEditor) EditedFile(s *kvSpec) string { return s.Key }

// placedTypes registers placedKV as file and placedEditor as edit.
func placedTypes(f *fixture) {
	f.engine.Registry["file"] = resource.Define[kvSpec, kvObserved, placedData]("file", "", true, placedKV{kvReal{f.kv()}})
	f.engine.Registry["edit"] = resource.Define[kvSpec, kvObserved, placedData]("edit", "", false, placedEditor{placedKV{kvReal{f.kv()}}})
}

// A record is of what tend made, where it made it, when the link its path
// leads through was moved since by hand: it is no other resource's that the
// link leads to now, and its removal goes ahead.
func TestRecordAfterItsLinkMoved(t *testing.T) {
	const byHand = "by hand"
	for name, tc := range map[string]struct {
		// first is applied while current leads to r1, then with it at r2;
		// host is there by then, too.
		first, then [][3]string // type ("" for the one tested), name, path; its value is its name
		host        map[string]string
		actions     string
		want        map[string]string
		adopted     string // the name of the only one adopted
	}{
		"left the config": {
			first: [][3]string{{"", "a", "/current/x"}}, host: map[string]string{"/r2/x": byHand},
			actions: "T.a:delete", want: map[string]string{"/r2/x": byHand},
		},
		"another is made where the link leads": {
			first: [][3]string{{"", "a", "/current/x"}}, then: [][3]string{{"", "b", "/r2/x"}},
			actions: "T.a:delete T.b:create", want: map[string]string{"/r2/x": "b"},
		},
		"another was where the link leads": {
			first: [][3]string{{"", "a", "/current/x"}, {"", "b", "/r2/x"}}, then: [][3]string{{"", "b", "/r2/x"}},
			actions: "T.a:delete", want: map[string]string{"/r2/x": "b"},
		},
		"its path is now where the link leads": {
			first: [][3]string{{"", "a", "/current/x"}}, then: [][3]string{{"", "a", "/r2/x"}}, host: map[string]string{"/r2/x": byHand},
			actions: "T.a:replace(adopt)", want: map[string]string{"/r2/x": "a"}, adopted: "a",
		},
		"another path leads to where it was made": {
			first: [][3]string{{"", "a", "/current/x"}}, then: [][3]string{{"", "a", "/r1/x"}},
			want: map[string]string{"/r1/x": "a"},
		},
		"another type where the link leads": {
			first: [][3]string{{"", "a", "/current/x"}}, then: [][3]string{{"tree", "b", "/r2/x"}}, host: map[string]string{"/r2/x": byHand},
			actions: "T.a:delete tree.b:create(adopt)", want: map[string]string{"/r2/x": "b"}, adopted: "b",
		},
		"another type where it was made": {
			first: [][3]string{{"", "a", "/current/x"}}, then: [][3]string{{"tree", "b", "/r1/x"}},
			actions: "T.a:delete tree.b:create", want: map[string]string{"/r1/x": "b"},
		},
	} {
		for _, typ := range []string{"file", "edit"} {
			if typ == "edit" && slices.ContainsFunc(tc.then, func(r [3]string) bool { return r[0] == "tree" }) {
				continue // an edit does not claim its path
			}
			f := newFixture(t)
			root := withLinks(t, f)
			placedTypes(f)
			resources := func(rs [][3]string) (out []graph.Resource) {
				for _, r := range rs {
					out = append(out, resOfType(t, cmp.Or(r[0], typ), r[1], root+r[2], r[1]))
				}
				return out
			}
			current := filepath.Join(root, "current")
			if err := os.Symlink("r1", current); err != nil {
				t.Fatal(err)
			}
			f.apply(resources(tc.first)...)
			if err := errors.Join(os.Remove(current), os.Symlink("r2", current)); err != nil {
				t.Fatal(err)
			}
			for path, v := range tc.host {
				f.host[root+path] = v
			}
			want := map[string]string{}
			for path, v := range tc.want {
				want[root+path] = v
			}
			if got := actions(f.apply(resources(tc.then)...)); got != strings.ReplaceAll(tc.actions, "T.", typ+".") {
				t.Errorf("%s, %s: got %s", name, typ, got)
			}
			if !maps.Equal(f.host, want) {
				t.Errorf("%s, %s: host %v, want %v", name, typ, f.host, want)
			}
			st, err := f.engine.Store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if len(st.Resources) != len(tc.then) || len(st.Deposed) != 0 {
				t.Errorf("%s, %s: records %v, deposed %v", name, typ, st.Resources, st.Deposed)
			}
			for _, rec := range st.Resources {
				if adopted := strings.HasSuffix(rec.Address, "."+tc.adopted); (rec.Ownership == state.Adopted) != adopted {
					t.Errorf("%s, %s: %s is %s", name, typ, rec.Address, rec.Ownership)
				}
			}
		}
	}
}

// A link took the place of the directory something was made in, and leads to
// another resource's: a second record of that is forgotten. A resource given
// the path it leads to by now has nothing there that is known to be tend's.
func TestRecordAfterALinkTookItsPlace(t *testing.T) {
	for _, typ := range []string{"file", "edit"} {
		f := newFixture(t)
		root := withLinks(t, f)
		placedTypes(f)
		a, b := resOfType(t, typ, "a", root+"/r1/x", "a"), resOfType(t, typ, "b", root+"/r2/x", "b")
		linked := func() {
			t.Helper()
			delete(f.host, root+"/r1/x")
			if err := errors.Join(os.Remove(root+"/r1"), os.Symlink("r2", root+"/r1")); err != nil {
				t.Fatal(err)
			}
		}
		f.apply(a, b)
		linked()
		if got := actions(f.apply(b)); got != typ+".a:forget" || f.host[root+"/r2/x"] != "b" {
			t.Errorf("%s: got %s, host %v", typ, got, f.host)
		}

		f = newFixture(t)
		root = withLinks(t, f)
		placedTypes(f)
		f.apply(resOfType(t, typ, "a", root+"/r1/x", "v"))
		linked()
		f.host[root+"/r2/x"] = "v"
		if got := actions(f.apply(resOfType(t, typ, "a", root+"/r2/x", "v"))); got != typ+".a:replace(adopt)" || f.host[root+"/r2/x"] != "v" {
			t.Errorf("%s: got %s, host %v", typ, got, f.host)
		}
		if own := f.ownership(typ + ".a"); own != state.Adopted {
			t.Errorf("%s: %s", typ, own)
		}
	}
}

// The old path of a resource led through a link that the apply points
// elsewhere first: what was made there goes all the same.
func TestOldPathThroughAChangedLink(t *testing.T) {
	f := newFixture(t)
	root := withLinks(t, f)
	placedTypes(f)
	current := func(target string) graph.Resource { return resOfType(t, "link", "current", root+"/current", target) }
	f.apply(current("r1"), resOfType(t, "file", "a", root+"/current/x", "v"))
	f.host[root+"/r2/x"] = "by hand"
	f.apply(current("r2"), resOfType(t, "file", "a", root+"/r2/y", "v"))
	if want := map[string]string{root + "/r2/x": "by hand", root + "/r2/y": "v"}; !maps.Equal(f.host, want) {
		t.Fatalf("host %v", f.host)
	}
}

// Why an edit is not taken out of a file names the files alone: what the ID
// goes on with is text of the file, which the config may hide.
func TestReasonNamesNoText(t *testing.T) {
	f := newFixture(t)
	root := withLinks(t, f)
	f.engine.Registry["edit"] = resource.Define[kvSpec, kvObserved, kvData]("edit", "", false, kvEditor{kvReal{f.kv()}})
	var logs []string
	f.engine.OnEvent = func(e Event) {
		if e.Kind == "log" {
			logs = append(logs, e.Message)
		}
	}
	current := func(target string) graph.Resource { return resOfType(t, "link", "current", root+"/current", target) }
	f.apply(current("r1"), resOfType(t, "edit", "a", root+"/current/x", "v"))
	f.apply(current("r2"), resOfType(t, "edit", "a", root+"/r2/y", "v"))
	want := ": it led to " + root + "/r1/x and now leads to " + root + "/r2/x"
	if len(logs) != 1 || !strings.HasSuffix(logs[0], want) {
		t.Fatalf("logs %q, want one ending in %q", logs, want)
	}
}
