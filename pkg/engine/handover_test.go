package engine

import (
	"context"
	"errors"
	"io/fs"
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

// diskImpl is a type that writes its value to each of its files on the real
// file system. With an empty value it is a setting that has no file, as a
// systemd_service without unit_file is, unless always makes it a setting that
// writes one, as hostname is.
type diskImpl struct {
	kvImpl
	files  func(key string) []string
	always bool
}

func (d diskImpl) Setting(_ *resource.Ctx, s *kvSpec) bool { return d.always || s.Value == "" }

func (d diskImpl) OwnedFiles(_ *resource.Ctx, s *kvSpec) ([]string, error) {
	if s.Value == "" {
		return nil, nil
	}
	return d.files(s.Key), nil
}

func (d diskImpl) Read(_ *resource.Ctx, s *kvSpec) (o kvObserved, exists bool, err error) {
	for _, path := range d.files(s.Key) {
		fi, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !fi.Mode().IsRegular() {
			return o, false, errors.Join(err, errors.New(path+" is not a file"))
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return o, false, err
		}
		exists = true
		if s.Value != "" {
			o.Value += string(b)
		}
	}
	return o, exists, nil
}

func (d diskImpl) Desired(_ *resource.Ctx, s *kvSpec) (kvObserved, error) {
	return kvObserved{Value: strings.Repeat(s.Value, len(d.files(s.Key)))}, nil
}

func (d diskImpl) Create(c *resource.Ctx, s *kvSpec, _ *kvObserved) (placedData, error) {
	files := d.files(s.Key)
	return placedData{At: resource.RealEntry(files[0])}, d.Update(c, s, kvObserved{}, placedData{})
}

func (d diskImpl) Update(_ *resource.Ctx, s *kvSpec, _ kvObserved, _ placedData) error {
	if s.Value == "" {
		return nil
	}
	for _, path := range d.files(s.Key) {
		if err := os.WriteFile(path, []byte(s.Value), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// Delete leaves a setting's file, one that another resource has by now, and
// what someone put in the place of one.
func (d diskImpl) Delete(c *resource.Ctx, s *kvSpec, data placedData) error {
	if d.Setting(c, s) {
		return nil
	}
	for i, path := range d.files(s.Key) {
		if c.Managed[path] && !c.Leaving[path] {
			continue
		}
		if i == 0 {
			path = data.At
		}
		if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

// TestFileTendMadeIsNotAdopted: a resource that takes over a file which tend
// made through another resource is tend's own, and removing it needs no
// decision. Anything else that is there is adopted.
func TestFileTendMadeIsNotAdopted(t *testing.T) {
	const byHand = "by hand"
	r := func(typ, key, value string) func(root string) graph.Resource {
		return func(root string) graph.Resource {
			return resOfType(t, typ, strings.NewReplacer("/", "_", ".", "_").Replace(strings.Trim(key, "/")), strings.ReplaceAll(key, "ROOT", root), value)
		}
	}
	type rs = []func(string) graph.Resource
	file := func(path string) func(string) graph.Resource {
		return func(root string) graph.Resource { return resOfType(t, "file", "f", root+path, "v") }
	}
	onRemove := func(on string, make func(string) graph.Resource) func(string) graph.Resource {
		return func(root string) graph.Resource {
			r := make(root)
			r.Lifecycle.OnRemove = on
			return r
		}
	}
	link := func(target string) func(string) graph.Resource {
		return func(root string) graph.Resource { return resOfType(t, "link", "current", root+"/current", target) }
	}
	theirs := func(t *testing.T, root string) {
		if err := errors.Join(os.Remove(root+"/etc/a"), os.WriteFile(root+"/etc/a", []byte(byHand), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	stop := func(t *testing.T, root string) {
		if err := os.Remove(root + "/up"); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name          string
		host          map[string]string // files made by hand first
		before        rs
		meanwhile     func(t *testing.T, root string) // done by hand after before
		after         rs
		plan, adopted string // the plan, and the address of the one adopted
	}{
		{name: "from a file", before: rs{file("/etc/a")}, after: rs{r("unit", "a", "v")},
			plan: "file.f:delete unit.a:create"},
		{name: "from a file, with other text", before: rs{file("/etc/a")}, after: rs{r("unit", "a", "w")},
			plan: "file.f:delete unit.a:create"},
		{name: "a setting until now", before: rs{file("/etc/a"), r("unit", "a", "")}, after: rs{r("unit", "a", "v")},
			plan: "file.f:delete"},
		{name: "a setting until now, with other text", before: rs{file("/etc/a"), r("unit", "a", "")}, after: rs{r("unit", "a", "w")},
			plan: "file.f:delete unit.a:update"},
		{name: "a file, from what has another name now", before: rs{r("unit", "a", "v")},
			after: rs{func(string) graph.Resource { return resOfType(t, "unit", "a", "b", "v") }, file("/etc/a")},
			plan:  "unit.a:replace file.f:create"},
		{name: "a file, from what stays without it", before: rs{r("unit", "a", "v")}, after: rs{r("unit", "a", ""), file("/etc/a")},
			plan: "file.f:create"},
		{name: "from a file that moves", before: rs{file("/etc/a")}, after: rs{file("/etc/b"), r("unit", "a", "v")},
			plan: "file.f:replace unit.a:create"},
		{name: "by another path", before: rs{file("/link/a")}, after: rs{r("unit", "a", "v")},
			plan: "file.f:delete unit.a:create"},
		{name: "all of its files", before: rs{r("unit", "a", "v"), r("unit", "a.key", "v")}, after: rs{r("repo", "a", "v")},
			plan: "unit.a_key:delete unit.a:delete repo.a:create"},
		{name: "one of its files, and no other is there", before: rs{r("unit", "a.key", "v")}, after: rs{r("repo", "a", "v")},
			plan: "unit.a_key:delete repo.a:create"},
		{name: "from a service that someone stopped", before: rs{r("svc", "a", "v")}, meanwhile: stop,
			after: rs{file("/etc/a")}, plan: "svc.a:delete file.f:create"},
		{name: "from a service that someone stopped, which stays without it", before: rs{r("svc", "a", "v")}, meanwhile: stop,
			after: rs{r("svc", "a", ""), file("/etc/a")}, plan: "svc.a:update file.f:create"},

		{name: "a file adopted before", host: map[string]string{"/etc/a": byHand}, before: rs{file("/etc/a")},
			after: rs{onRemove("delete", file("/etc/b")), r("unit", "a", "v")}, plan: "file.f:replace unit.a:create(adopt)", adopted: "unit.a"},
		{name: "one of its files was there", host: map[string]string{"/etc/a": byHand}, before: rs{r("unit", "a.key", "v")},
			after: rs{r("repo", "a", "v")}, plan: "unit.a_key:delete repo.a:create(adopt)", adopted: "repo.a"},
		{name: "its file hides another", before: rs{file("/etc/a")}, after: rs{r("over", "a", "v")},
			plan: "file.f:delete over.a:create(adopt)", adopted: "over.a"},
		{name: "a file beside tend's", host: map[string]string{"/etc/b": byHand}, before: rs{file("/etc/a")},
			after: rs{r("unit", "b", "v")}, plan: "file.f:delete unit.b:create(adopt)", adopted: "unit.b"},
		{name: "a file that a setting writes", host: map[string]string{"/etc/a": byHand}, before: rs{r("name", "a", "v")},
			after: rs{file("/etc/a")}, plan: "name.a:delete file.f:create(adopt)", adopted: "file.f"},
		{name: "a file that is forgotten", before: rs{onRemove("forget", file("/etc/a"))}, after: rs{r("unit", "a", "v")},
			plan: "file.f:forget unit.a:create(adopt)", adopted: "unit.a"},
		{name: "a file someone put in the place of what has another name now", before: rs{r("unit", "a", "v")}, meanwhile: theirs,
			after: rs{func(string) graph.Resource { return resOfType(t, "unit", "a", "b", "v") }, file("/etc/a")},
			plan:  "unit.a:replace file.f:create(adopt)", adopted: "file.f"},
		{name: "a file someone put in the place of what leaves it", before: rs{r("prog", "a", "v")}, meanwhile: theirs,
			after: rs{file("/etc/a")}, plan: "prog.a:delete file.f:create(adopt)", adopted: "file.f"},
		{name: "a file someone put in the place of a service's", before: rs{r("svc", "a", "v")}, meanwhile: theirs,
			after: rs{r("svc", "a", ""), file("/etc/a")}, plan: "file.f:create(adopt)", adopted: "file.f"},
		{name: "a link to the same text in the place of a service's file", before: rs{r("svc", "a", "v")},
			meanwhile: func(t *testing.T, root string) {
				if err := errors.Join(os.Rename(root+"/etc/a", root+"/theirs"), os.Symlink("../theirs", root+"/etc/a")); err != nil {
					t.Fatal(err)
				}
			},
			after: rs{r("svc", "a", ""), r("lax", "a", "v")}, plan: "lax.a:create(adopt)", adopted: "lax.a"},
		{name: "a setting until now, with a file someone put there", before: rs{file("/etc/a"), r("unit", "a", "")}, meanwhile: theirs,
			after: rs{r("unit", "a", "v")}, plan: "file.f:delete unit.a:update(adopt)", adopted: "unit.a"},
		{name: "a link someone put in its place", before: rs{file("/etc/a")},
			meanwhile: func(t *testing.T, root string) {
				if err := errors.Join(os.WriteFile(root+"/theirs", []byte(byHand), 0o644), os.Remove(root+"/etc/a"), os.Symlink("../theirs", root+"/etc/a")); err != nil {
					t.Fatal(err)
				}
			},
			after: rs{r("lax", "a", "v")}, plan: "file.f:delete lax.a:create(adopt)", adopted: "lax.a"},
		{name: "where a link led elsewhere since", host: map[string]string{"/r2/a": byHand}, before: rs{file("/current/a")},
			meanwhile: func(t *testing.T, root string) { relink(t, root+"/current", "r2") },
			after:     rs{r("app", "a", "v")}, plan: "file.f:delete app.a:create(adopt)", adopted: "app.a"},
		{name: "where this apply points a link", host: map[string]string{"/r2/a": byHand}, before: rs{onRemove("delete", link("r1")), file("/r1/a")},
			after: rs{onRemove("delete", link("r2")), func(root string) graph.Resource {
				r := resOfType(t, "app", "a", "a", "v")
				r.DependsOn = []string{"link.current"}
				return r
			}}, plan: "file.f:delete link.current:update app.a:create(adopt)", adopted: "app.a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.t = t
			root := withLinks(t, f)
			if err := errors.Join(os.Symlink("etc", root+"/link"), os.Symlink("r1", root+"/current")); err != nil {
				t.Fatal(err)
			}
			disk := func(always bool, files ...string) diskImpl {
				return diskImpl{f.kv(), func(key string) (out []string) {
					for _, file := range files {
						out = append(out, strings.ReplaceAll(file, "KEY", key))
					}
					return out
				}, always}
			}
			for name, impl := range map[string]resource.Impl[kvSpec, kvObserved, placedData]{
				"file": disk(false, "KEY"),
				"unit": disk(false, root+"/etc/KEY"),
				"repo": disk(false, root+"/etc/KEY", root+"/etc/KEY.key"),
				"app":  disk(false, root+"/current/KEY"),
				"name": disk(true, root+"/etc/KEY"),
				"lax":  laxImpl{disk(false, root+"/etc/KEY")},
				"prog": progImpl{disk(false, root+"/etc/KEY")},
				"over": overImpl{disk(false, root+"/etc/KEY")},
				"svc":  daemonImpl{laxImpl{disk(false, root+"/etc/KEY")}, root + "/up"},
			} {
				f.engine.Registry[name] = resource.Define[kvSpec, kvObserved, placedData](name, "", name == "file", impl)
			}
			resources := func(rs rs) (out []graph.Resource) {
				for _, r := range rs {
					out = append(out, r(root))
				}
				return out
			}
			for path, content := range tc.host {
				if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			f.apply(resources(tc.before)...)
			if tc.meanwhile != nil {
				tc.meanwhile(t, root)
			}
			after := resources(tc.after)
			if got := actions(f.apply(after...)); got != tc.plan {
				t.Errorf("plan\n%s, want\n%s", got, tc.plan)
			}
			if p := f.plan(after...); !p.Done() || p.HasDrift() {
				t.Errorf("not converged: %s, drift %+v", actions(p), p.Drift)
			}
			for _, r := range after {
				if r.Type == "link" {
					continue // it was there
				}
				want := state.Owned
				if r.Address() == tc.adopted {
					want = state.Adopted
				}
				if got := f.ownership(r.Address()); got != want {
					t.Errorf("%s is %s", r.Address(), got)
				}
			}
			// Removing it all needs a decision for what was adopted alone.
			p, err := f.engine.Plan(context.Background(), graphOf())
			if err != nil {
				t.Fatal(err)
			}
			var undecided string
			for _, problem := range p.Problems {
				undecided += problem.Address
			}
			if undecided != tc.adopted {
				t.Errorf("undecided %q, want %q", undecided, tc.adopted)
			}
		})
	}
}

// TestHandedOverByAFailedApply: the text of a file resource goes into one that
// was a setting until now, and the apply fails before that has its turn. tend
// still knows that it made the file: the next apply makes the other its own, the
// old config goes on as it was, and an empty one deletes the file.
func TestHandedOverByAFailedApply(t *testing.T) {
	const file = "file \"f\" {\n path = \"DIR/a.unit\"\n content = \"v\"\n OWN}\n"
	unit := func(value string) string {
		return "unit \"a\" {\n key = \"a\"\n value = \"" + value + "\"\n depends_on = fake_note.n\n}\n"
	}
	note := func(text, fail string) string {
		return "fake_note \"n\" {\n name = \"DIR/n\"\n text = \"" + text + "\"\n fail = " + fail + "\n}\n"
	}
	for _, tc := range []struct {
		name          string
		first         string // applied before the file is in the config
		before, value string // what is in the config with the file, and the text that takes its place
		plan          string
		handed        bool // the file stays for the unit, which was in the config
	}{
		{"a setting until now", "", unit(""), "v", "file.f:delete fake_note.n:update", true},
		{"a setting until now, with other text", "", unit(""), "w", "file.f:delete fake_note.n:update unit.a:update", true},
		{"a setting that once made it", unit("v"), unit(""), "v", "file.f:delete fake_note.n:update", true},
		{"a setting that once made it, with other text", unit("v"), unit(""), "w", "file.f:delete fake_note.n:update unit.a:update", true},
		{"new", "", "", "v", "file.f:delete fake_note.n:update unit.a:create", false},
		{"new, with other text", "", "", "w", "file.f:delete fake_note.n:update unit.a:create", false},
	} {
		// failed is an engine whose apply of the text's move failed twice.
		failed := func(t *testing.T) *watched {
			w := watch(t)
			w.e.Registry["unit"] = resource.Define[kvSpec, kvObserved, placedData]("unit", "", false,
				madeImpl{diskImpl{files: func(key string) []string { return []string{w.dir + "/" + key + ".unit"} }}, map[string]bool{}})
			if tc.first != "" {
				w.apply("first", note("1", "false")+tc.first)
			}
			w.apply("the file", file+note("1", "false")+tc.before)
			after := note("2", "true") + unit(tc.value)
			for i := range 2 {
				want := tc.plan
				if i > 0 && !tc.handed {
					want = strings.TrimPrefix(want, "file.f:delete ") // it is gone
				}
				if got := actions(w.plan("the move", after)); got != want {
					t.Errorf("plan %d: %s, want %s", i+1, got, want)
				}
				if _, err := w.e.Apply(context.Background(), w.graph(after), nil); err == nil || !strings.HasPrefix(err.Error(), "fake_note.n: ") {
					t.Fatalf("got %v, want a failure of fake_note.n", err)
				}
			}
			return w
		}
		there := func(w *watched) bool {
			_, err := os.Lstat(w.dir + "/a.unit")
			return err == nil
		}
		t.Run(tc.name, func(t *testing.T) {
			w := failed(t)
			if there(w) != tc.handed {
				t.Errorf("the file is there: %v", there(w))
			}
			w.apply("repaired", note("2", "false")+unit(tc.value))
			if p := w.plan("repaired", note("2", "false")+unit(tc.value)); !p.Done() || p.HasDrift() {
				t.Errorf("not converged: %s, drift %+v", actions(p), p.Drift)
			}
			st, err := w.e.Store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if len(allRecords(st)) != 2 || st.Resources["unit.a"].Ownership != state.Owned {
				t.Errorf("records %+v", allRecords(st))
			}
			// apply fails when something needs a decision.
			w.apply("removed", note("2", "false"))
			if there(w) {
				t.Error("the file is left")
			}
		})
		t.Run(tc.name+", then the old config", func(t *testing.T) {
			w := failed(t)
			old := file + note("1", "false") + tc.before
			if got := actions(w.plan("the old config", old)); tc.handed && got != "" || strings.Contains(got, "adopt") {
				t.Errorf("plan: %s", got)
			}
			w.apply("the old config", old)
			w.apply("removed", "")
			if there(w) {
				t.Error("the file is left")
			}
		})
		t.Run(tc.name+", then neither", func(t *testing.T) {
			w := failed(t)
			w.apply("removed", "")
			if there(w) {
				t.Error("the file is left")
			}
		})
	}
}

// TestLeftByAFailedApply: the record of a file that leaves the config stays after
// a failed apply only for a resource that has yet to make the file its own. One
// that edits the file or has it already leaves nothing pending, which would
// delete the file later.
func TestLeftByAFailedApply(t *testing.T) {
	const (
		file = "file \"f\" {\n path = \"DIR/a.unit\"\n content = \"v\"\n OWN}\n"
		line = "file_line \"l\" {\n path = \"DIR/a.unit\"\n line = \"v\"\n}\n"
	)
	disk := func(typ, name, key, value, after string) string {
		return typ + " \"" + name + "\" {\n key = \"" + key + "\"\n value = \"" + value + "\"\n depends_on = [" + after + "]\n}\n"
	}
	unit := func(value, after string) string { return disk("unit", "a", "a", value, after) }
	other := func(value, after string) string { return disk("unit", "b", "a.b", value, after) }
	note := func(fail, after string) string {
		return "fake_note \"n\" {\n name = \"DIR/n\"\n fail = " + fail + "\n depends_on = [" + after + "]\n}\n"
	}
	const n = "fake_note.n"
	for _, tc := range []struct {
		name          string
		before, after string // but for the note, which fails after the resource afterwards
		noteAfter     string
		kept          bool   // the record of what leaves
		next          string // the config after that, whose apply leaves the file there
	}{
		{"to a line in it", file + line, line, "", false, ""},
		{"to one that had its turn", file + unit("", ""), unit("v", ""), "unit.a", false, unit("", "")},
		{"to one that had its turn, with other text", file + unit("", ""), unit("w", ""), "unit.a", false, unit("", "")},
		{"to a line in it, and to a new one", file + line, line + unit("v", n), "", true, line + unit("v", "")},
		{"to two, of which one had its turn", disk("pair", "p", "a", "v", "") + unit("", "") + other("", ""), unit("v", "") + other("v", n), "unit.a", true, unit("v", "") + other("v", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := watch(t)
			for typ, ends := range map[string][]string{"unit": {".unit"}, "pair": {".unit", ".b.unit"}} {
				w.e.Registry[typ] = resource.Define[kvSpec, kvObserved, placedData](typ, "", false, diskImpl{files: func(key string) (files []string) {
					for _, end := range ends {
						files = append(files, w.dir+"/"+key+end)
					}
					return files
				}})
			}
			if strings.HasPrefix(tc.before, file) {
				w.apply("the file", file) // the others find it there
			}
			w.apply("before", tc.before)
			if _, err := w.e.Apply(context.Background(), w.graph(tc.after+note("true", tc.noteAfter)), nil); err == nil || !strings.HasPrefix(err.Error(), n+": ") {
				t.Fatalf("got %v, want a failure of %s", err, n)
			}
			records := func() *state.State {
				st, err := w.e.Store.Load()
				if err != nil {
					t.Fatal(err)
				}
				return st
			}
			if st := records(); (st.Resources["file.f"] != nil || st.Resources["pair.p"] != nil) != tc.kept {
				t.Errorf("records %v", slices.Sorted(maps.Keys(st.Resources)))
			}
			w.apply("next", tc.next)
			if _, err := os.Lstat(w.dir + "/a.unit"); err != nil {
				t.Error(err)
			}
			for addr, rec := range records().Resources {
				if rec.Type == "unit" && rec.Ownership != state.Owned {
					t.Errorf("%s is %s", addr, rec.Ownership)
				}
			}
		})
	}
}

// fileDaemon is dueDaemon with a file, as a systemd_service with unit_file has one. Its
// removal leaves that to any resource in the config that has it.
type fileDaemon struct {
	dueDaemon
	dir string
}

func (k fileDaemon) OwnedFiles(_ *resource.Ctx, s *kvSpec) ([]string, error) {
	return []string{filepath.Join(k.dir, s.Key)}, nil
}

// FilesUnchanged: that the daemon is gone says nothing about its file.
func (k fileDaemon) FilesUnchanged(_ *resource.Ctx, s *kvSpec, _ kvObserved) (bool, error) {
	b, err := os.ReadFile(filepath.Join(k.dir, s.Key))
	return string(b) == "v", err
}

func (k fileDaemon) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (kvData, error) {
	data, err := k.dueDaemon.Create(c, s, existing)
	if err == nil {
		err = os.WriteFile(filepath.Join(k.dir, s.Key), []byte("v"), 0o644)
	}
	return data, err
}

func (k fileDaemon) Delete(c *resource.Ctx, s *kvSpec, data kvData) error {
	if path := filepath.Join(k.dir, s.Key); !c.Managed[path] {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return k.dueDaemon.Delete(c, s, data)
}

// TestHandedOverWithWhatItListed: one edit gives a daemon another name, no longer lists
// a source of it, and makes its old file a resource of its own, and two applies fail
// where the new daemon is made. The record of the old one stays for the file alone, and
// goes when that has its turn. What the old one listed is in the state without it, so
// the restart is not lost.
func TestHandedOverWithWhatItListed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		order []string // of what follows the edit
		stays bool     // the record of the old daemon, after a failure
	}{
		{"the file has its turn before the failure", []string{"file.f", "svc.d", "kv.conf"}, false},
		{"the file has yet to have its turn", []string{"svc.d", "file.f", "kv.conf"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLateHost(t)
			dir := t.TempDir()
			h.engine.Registry["svc"] = resource.Define[kvSpec, kvObserved, kvData]("svc", "", false, fileDaemon{dueDaemon{dueSource{h.kv(), h, "svc"}}, dir})
			h.engine.Registry["file"] = resource.Define[kvSpec, kvObserved, placedData]("file", "", true, diskImpl{files: func(key string) []string { return []string{key} }})
			// mid leaves the config, so the old daemon goes before all else.
			h.apply(conf(t, "1"), res(t, "mid", "mid", "1"), daemon(t, "d", "d", "kv.conf restart", "kv.mid restart"))
			byAddr := map[string]graph.Resource{}
			for _, r := range []graph.Resource{resOfType(t, "file", "f", filepath.Join(dir, "d"), "v"), daemon(t, "d", "d2"), conf(t, "2")} {
				byAddr[r.Address()] = r
			}
			var after []graph.Resource
			for _, addr := range tc.order {
				after = append(after, byAddr[addr])
			}
			for range 2 {
				h.fail["create d2"] = "before"
				h.fails(after...)
				st := h.state()
				if stays := slices.ContainsFunc(allRecords(st), func(rec *state.Record) bool { return rec.Type == "svc" }); stays != tc.stays {
					t.Errorf("the record of the old daemon is there: %v", stays)
				}
				if by := st.Listed["svc.d"].By; !slices.Contains(by, "kv.conf") {
					t.Errorf("the state has %v as what the daemon listed", by)
				}
			}
			h.runs("restart d2", after...)
			if h.read["d2"] != h.sources() {
				t.Errorf("read %q", h.read["d2"])
			}
			if got := h.ownership("file.f"); got != state.Owned {
				t.Errorf("file.f is %s", got)
			}
			h.settled(after...)
		})
	}
}

// failingDisk is diskImpl whose update can fail (dueHost.fail).
type failingDisk struct {
	diskImpl
	h *dueHost
}

func (k failingDisk) Update(c *resource.Ctx, s *kvSpec, live kvObserved, data placedData) (err error) {
	return errors.Join(k.h.do("unit", "update "+s.Key, func() { err = k.diskImpl.Update(c, s, live, data) }), err)
}

// TestHandedOverAroundTheTurn: the record of a file that is deleted right before the
// one that takes it stays when that one fails. A file that is deleted after the one that
// took it had its turn, as when its resource got another path, leaves no record, also
// when an action at the end of the apply fails: a later apply would delete the file.
func TestHandedOverAroundTheTurn(t *testing.T) {
	dir := t.TempDir()
	file := func(name string) graph.Resource { return resOfType(t, "file", "f", dir+"/"+name, "v") }
	unit := func(value string) graph.Resource { return resOfType(t, "unit", "a", "a", value) }
	for _, tc := range []struct {
		name          string
		before, after []graph.Resource
		failing       string
		files         []string // that a record of the type file has after the failure
		next          []graph.Resource
	}{
		{"it fails itself", []graph.Resource{file("a"), unit("")}, []graph.Resource{unit("w")},
			"update a", []string{dir + "/a"}, []graph.Resource{unit("w")}},
		{"a late action fails", []graph.Resource{file("a"), unit(""), conf(t, "1"), daemon(t, "d", "d", "kv.conf restart")},
			[]graph.Resource{unit("v"), file("b"), daemon(t, "d", "d"), conf(t, "2")},
			"trigger d", []string{dir + "/b"}, []graph.Resource{unit(""), file("b"), daemon(t, "d", "d"), conf(t, "2")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Remove(dir + "/a") // of the case before
			h := newLateHost(t)
			disk := func(files func(string) []string) diskImpl { return diskImpl{files: files} }
			h.engine.Registry["file"] = resource.Define[kvSpec, kvObserved, placedData]("file", "", true, disk(func(key string) []string { return []string{key} }))
			h.engine.Registry["unit"] = resource.Define[kvSpec, kvObserved, placedData]("unit", "", false, failingDisk{disk(func(key string) []string { return []string{dir + "/" + key} }), h})
			h.apply(tc.before...)
			h.fail[tc.failing] = "before"
			if _, err := h.tryApply(tc.after...); err == nil || !strings.Contains(err.Error(), "failed to "+tc.failing) {
				t.Fatalf("got %v, want a failure to %s", err, tc.failing)
			}
			clear(h.fail)
			var files []string
			for _, rec := range allRecords(h.state()) {
				if rec.Type == "file" {
					files = append(files, rec.ID)
				}
			}
			if !slices.Equal(files, tc.files) {
				t.Errorf("records of %v, want %v", files, tc.files)
			}
			h.apply(tc.next...)
			h.settled(tc.next...)
			if _, err := os.Lstat(dir + "/a"); err != nil || h.ownership("unit.a") != state.Owned {
				t.Errorf("the file: %v, unit.a is %s", err, h.ownership("unit.a"))
			}
		})
	}
}

// laxImpl is diskImpl that takes a link for a file, as supervisor_program
// does.
type laxImpl struct{ diskImpl }

func (l laxImpl) Read(_ *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	b, err := os.ReadFile(l.files(s.Key)[0])
	if errors.Is(err, fs.ErrNotExist) {
		return kvObserved{}, false, nil
	}
	return kvObserved{Value: string(b)}, err == nil, err
}

// progImpl is diskImpl whose removal leaves a file that is not its own, as
// go_package does.
type progImpl struct{ diskImpl }

func (p progImpl) Delete(c *resource.Ctx, s *kvSpec, data placedData) error {
	if live, _, err := p.Read(c, s); err != nil || live.Value != s.Value {
		return err
	}
	return p.diskImpl.Delete(c, s, data)
}

// overImpl is diskImpl whose file hides another, which is there without it.
type overImpl struct{ diskImpl }

func (overImpl) HidesFile(*resource.Ctx, *kvSpec) (bool, error) { return true, nil }

func (o overImpl) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	live, _, err := o.diskImpl.Read(c, s)
	return live, err == nil, err
}

// daemonImpl is laxImpl whose file is that of a service, which runs while there is a
// file up. Its value is the file's text, and attributes says whether it runs.
type daemonImpl struct {
	laxImpl
	up string
}

func (d daemonImpl) Read(c *resource.Ctx, s *kvSpec) (kvObserved, bool, error) {
	o, exists, err := d.laxImpl.Read(c, s)
	if s.Value == "" {
		o.Value = ""
	}
	if _, err := os.Stat(d.up); err == nil {
		o.Attributes = []string{"up"}
	}
	return o, exists, err
}

func (d daemonImpl) Desired(_ *resource.Ctx, s *kvSpec) (kvObserved, error) {
	return kvObserved{Value: s.Value, Attributes: []string{"up"}}, nil
}

func (d daemonImpl) Create(c *resource.Ctx, s *kvSpec, _ *kvObserved) (placedData, error) {
	return placedData{}, d.Update(c, s, kvObserved{}, placedData{})
}

func (d daemonImpl) Update(c *resource.Ctx, s *kvSpec, _ kvObserved, data placedData) error {
	return errors.Join(os.WriteFile(d.up, nil, 0o644), d.laxImpl.Update(c, s, kvObserved{}, data))
}

func (d daemonImpl) FilesUnchanged(_ *resource.Ctx, s *kvSpec, was kvObserved) (bool, error) {
	path := d.files(s.Key)[0]
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
		return false, err
	}
	b, err := os.ReadFile(path)
	return string(b) == was.Value, err
}

// relink points the link at path to target.
func relink(t *testing.T, path, target string) {
	t.Helper()
	if err := errors.Join(os.Remove(path), os.Symlink(target, path)); err != nil {
		t.Fatal(err)
	}
}
