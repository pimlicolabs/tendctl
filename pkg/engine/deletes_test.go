package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// kvDeleter is kvSetting whose removal deletes the value when tend made it: when
// the host has "made <key>".
type kvDeleter struct{ kvSetting }

func (k kvDeleter) Deletes(_ *resource.Ctx, s *kvSpec, _ kvData) (bool, error) {
	made := k.host["made "+s.Key]
	if made == "unreadable" {
		return false, errors.New("cannot read")
	}
	return made != "", nil
}

func (k kvDeleter) Delete(c *resource.Ctx, s *kvSpec, d kvData) error {
	if deletes, err := k.Deletes(c, s, d); err != nil || !deletes {
		return err
	}
	return k.kvSetting.Delete(c, s, d)
}

// TestSettingThatTendMade: the removal of a setting that deletes what tend made
// is one like any other: the plan does not call it a setting's, and
// prevent_destroy refuses it.
func TestSettingThatTendMade(t *testing.T) {
	const removed, replaced = "kv.a:delete", "kv.a:replace"
	for _, tc := range []struct {
		name     string
		made     string
		onRemove string
		prevent  bool
		after    string // the key the resource has afterwards, "" when it left the config
		want     string // the plan, or a part of its error
		setting  bool   // it says that the value stays
		left     bool
	}{
		{name: "made", made: "yes", want: removed},
		{name: "made, with prevent_destroy", made: "yes", prevent: true, want: "kv.a: removed from config, but it has prevent_destroy", left: true},
		{name: "made, replaced", made: "yes", after: "set2", want: replaced},
		{name: "made, replaced, with prevent_destroy", made: "yes", prevent: true, after: "set2", want: "kv.a: replacing set needs deleting it, and it has prevent_destroy", left: true},
		{name: "made, forgotten", made: "yes", onRemove: graph.OnRemoveForget, prevent: true, want: "kv.a:forget", setting: true, left: true},
		{name: "found", prevent: true, want: removed, setting: true, left: true},
		{name: "found, replaced", prevent: true, after: "set2", want: replaced, setting: true, left: true},
		{name: "not known", made: "unreadable", want: "kv.a: what removing it deletes: cannot read", left: true},
		{name: "not known, forgotten", made: "unreadable", onRemove: graph.OnRemoveForget, want: "kv.a:forget", setting: true, left: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.use(false, kvDeleter{kvSetting{f.kv()}})
			a := func(key string) graph.Resource {
				r := res(t, "a", key, "v")
				r.Lifecycle.OnRemove, r.Lifecycle.PreventDestroy = tc.onRemove, tc.prevent
				return r
			}
			f.apply(a("set"))
			if tc.made != "" {
				f.host["made set"] = tc.made
			}
			var after []graph.Resource
			if tc.after != "" {
				after = append(after, a(tc.after))
			}
			p, err := f.engine.Apply(context.Background(), graphOf(after...), nil)
			if err != nil {
				if !strings.Contains(err.Error(), tc.want) {
					t.Errorf("error %v, want %q", err, tc.want)
				}
			} else if got := actions(p); got != tc.want {
				t.Errorf("plan %s, want %s", got, tc.want)
			} else {
				ch := p.Changes[0]
				if ch.Action == Replace {
					if ch.OldSetting != tc.setting {
						t.Errorf("change %+v", ch)
					}
				} else if ch.Setting != tc.setting || ch.Action == Delete && (ch.Ownership == state.Owned) == tc.setting {
					t.Errorf("change %+v", ch)
				}
			}
			if _, left := f.host["set"]; left != tc.left {
				t.Errorf("host %v", f.host)
			}
		})
	}
}

// madeImpl is diskImpl whose file goes with the setting when tend made it, as a
// unit file does whose unit_file left the config: unless another resource has it.
type madeImpl struct {
	diskImpl
	made map[string]bool
}

func (m madeImpl) Create(c *resource.Ctx, s *kvSpec, existing *kvObserved) (placedData, error) {
	m.made[s.Key] = existing == nil
	return m.diskImpl.Create(c, s, existing)
}

func (m madeImpl) Deletes(c *resource.Ctx, s *kvSpec, _ placedData) (bool, error) {
	return s.Value != "" || m.made[s.Key] && !c.Managed[m.files(s.Key)[0]], nil
}

func (m madeImpl) ManagedPaths(_ *resource.Ctx, s *kvSpec) ([]string, error) {
	return m.files(s.Key), nil
}

func (madeImpl) HidesFile(_ *resource.Ctx, s *kvSpec) (bool, error) { return s.Value == "over", nil }

// TestSettingsOwnFileIsNotAdopted: a setting that writes its file again, which
// tend made and would delete with it, is tend's own. One that was there before
// is adopted, and so is one that hides another.
func TestSettingsOwnFileIsNotAdopted(t *testing.T) {
	for _, tc := range []struct {
		name, again string
		there       bool
		plan        string
	}{
		{name: "the same text", again: "v"},
		{name: "another text", again: "w", plan: "unit.a:update"},
		{name: "there before", again: "w", there: true, plan: "unit.a:update(adopt)"},
		{name: "it hides another", again: "over", plan: "unit.a:update(adopt)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			dir := t.TempDir()
			impl := madeImpl{diskImpl{f.kv(), func(key string) []string { return []string{filepath.Join(dir, key)} }, false}, map[string]bool{}}
			f.engine.Registry["unit"] = resource.Define[kvSpec, kvObserved, placedData]("unit", "", false, impl)
			if tc.there {
				if err := os.WriteFile(filepath.Join(dir, "a"), []byte("by hand"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			f.apply(resOfType(t, "unit", "a", "a", "v"))
			f.apply(resOfType(t, "unit", "a", "a", ""))
			if got := actions(f.apply(resOfType(t, "unit", "a", "a", tc.again))); got != tc.plan {
				t.Errorf("plan %q, want %q", got, tc.plan)
			}
			if adopted := f.ownership("unit.a") == state.Adopted; adopted != strings.Contains(tc.plan, "adopt") {
				t.Errorf("it is %s", f.ownership("unit.a"))
			}
		})
	}
}

// pathKeeper is the kv type whose removal leaves its path when the value says so.
type pathKeeper struct{ kvImpl }

func (pathKeeper) Deletes(_ *resource.Ctx, s *kvSpec, _ kvData) (bool, error) {
	return s.Value != "found", nil
}

// TestPathThatARemovalLeaves: the path of a record whose removal leaves it is
// managed no more, only leaving, so that a purge can delete it. It is while a
// new resource still has to take its place, and while something that has to be
// removed before it may have to wait.
func TestPathThatARemovalLeaves(t *testing.T) {
	const path = "/srv/app"
	for _, tc := range []struct {
		name             string
		value            string
		after            string // the path of the resource afterwards, "" when it left the config
		deposed          bool   // an earlier apply replaced it, and did not come to its removal
		users            string // the types of a chain of resources that depends on it and leaves with it
		forgets          bool   // the last of them says on_remove = "forget"
		moves            bool   // the last of them gets another path instead
		stays            bool   // or stays as it is, without the dependency
		handed           bool   // or its path goes to a resource of another type
		leaving, managed bool
	}{
		{name: "it goes", value: "made", leaving: true, managed: true},
		{name: "it stays", value: "found", leaving: true},
		{name: "replaced, and it stays", value: "found", after: "/srv/new", leaving: true, managed: true},
		{name: "replaced earlier, and it stays", value: "found", deposed: true, leaving: true, managed: true},
		{name: "it is still managed", value: "found", after: path, managed: true},
		{name: "with a file", value: "found", users: "file", leaving: true},
		{name: "with a file for another", value: "found", users: "file file", leaving: true},
		{name: "with an edit in it", value: "found", users: "edit", leaving: true, managed: true},
		{name: "a file that used it stays", value: "found", users: "file", stays: true, leaving: true},
		{name: "a tool that used it stays", value: "found", users: "tool", stays: true, leaving: true},
		{name: "with what needs a tool", value: "found", users: "tool", leaving: true, managed: true},
		{name: "with a file that waits for one", value: "found", users: "file tool", leaving: true, managed: true},
		{name: "with what goes last", value: "found", users: "last", leaving: true, managed: true},
		{name: "with what is forgotten", value: "found", users: "tool", forgets: true, leaving: true},
		{name: "with what goes last and is forgotten", value: "found", users: "last", forgets: true, leaving: true, managed: true},
		{name: "with a file that is replaced", value: "found", users: "file", moves: true, leaving: true, managed: true},
		{name: "with a file whose path another type takes", value: "found", users: "file", handed: true, leaving: true, managed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			impl := pathKeeper{f.kv()}
			use := func() {
				f.engine.Registry = resource.NewRegistry(
					resource.Define[kvSpec, kvObserved, kvData]("kv", "", true, impl),
					resource.Define[kvSpec, kvObserved, kvData]("file", "", true, f.kv()),
					resource.Define[kvSpec, kvObserved, kvData]("edit", "", false, kvEdit{f.kv()}),
					resource.Define[kvSpec, kvObserved, kvData]("tool", "", false, f.kv()),
					resource.Define[kvSpec, kvObserved, kvData]("last", "", true, kvLast{f.kv()}))
			}
			use()
			rs := []graph.Resource{res(t, "purge", "/purge", "v")}
			before := append(slices.Clone(rs), res(t, "a", path, tc.value))
			for i, typ := range strings.Fields(tc.users) {
				at := fmt.Sprintf("/etc/%d", i)
				last := before[len(before)-1].Address()
				if typ == "edit" { // its path alone says that it goes first
					at, last = path+"/file", "kv.purge"
				}
				before = append(before, typed(t, fmt.Sprintf("%s.u%d", typ, i), at, last))
			}
			if tc.forgets {
				before[len(before)-1].Lifecycle.OnRemove = graph.OnRemoveForget
			}
			f.apply(before...)
			if tc.deposed {
				st, err := f.engine.Store.Load()
				if err != nil {
					t.Fatal(err)
				}
				st.Deposed = append(st.Deposed, st.Resources["kv.a"])
				delete(st.Resources, "kv.a")
				if err := f.engine.Store.Save(st); err != nil {
					t.Fatal(err)
				}
			}
			var ctx *resource.Ctx
			impl.onRead = func(c *resource.Ctx, s *kvSpec) {
				if s.Key == "/purge" {
					ctx = c
				}
			}
			use()
			if tc.after != "" {
				rs = append(rs, res(t, "a", tc.after, tc.value))
			}
			if user := before[len(before)-1]; tc.moves {
				rs = append(rs, typed(t, user.Address(), "/new"))
			} else if tc.stays {
				rs = append(rs, typed(t, user.Address(), "/etc/0"))
			} else if tc.handed {
				rs = append(rs, typed(t, "kv.next", "/etc/0"))
			}
			f.plan(rs...)
			if ctx.Leaving[path] != tc.leaving || ctx.Managed[path] != tc.managed {
				t.Errorf("leaving %v, managed %v", ctx.Leaving[path], ctx.Managed[path])
			}
		})
	}
}
