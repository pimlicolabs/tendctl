package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// absentHost runs the real file, directory and symlink types through the
// engine, beside a "package" that makes files (pkgImpl).
type absentHost struct {
	t      *testing.T
	dir    string // the host's files are in here
	engine *engine.Engine
	pkg    *pkgImpl
	logs   []string
}

// pkgImpl is a type that brings files along: applying a package makes
// entries (mkTree) in dir. It counts the times a trigger fired. While stuck, it
// cannot be removed.
type pkgImpl struct {
	t         *testing.T
	dir       string
	brings    []string
	installed map[string]string
	fired     int
	stuck     bool
}

type pkgSpec struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type pkgObserved struct {
	Version string `json:"version"`
}

func (p *pkgImpl) Systems() []string { return linuxAndMacOS }

func (p *pkgImpl) ID(s *pkgSpec) string { return s.Name }

func (p *pkgImpl) Read(_ *resource.Ctx, s *pkgSpec) (pkgObserved, bool, error) {
	v, ok := p.installed[s.Name]
	return pkgObserved{v}, ok, nil
}

func (p *pkgImpl) Desired(_ *resource.Ctx, s *pkgSpec) (pkgObserved, error) {
	return pkgObserved{s.Version}, nil
}

func (p *pkgImpl) Create(_ *resource.Ctx, s *pkgSpec, _ *pkgObserved) (struct{}, error) {
	if !strings.HasPrefix(s.Name, "service") {
		mkTree(p.t, p.dir, p.brings...)
	}
	p.installed[s.Name] = s.Version
	return struct{}{}, nil
}

func (p *pkgImpl) Update(c *resource.Ctx, s *pkgSpec, _ pkgObserved, _ struct{}) error {
	_, err := p.Create(c, s, nil)
	return err
}

func (p *pkgImpl) Delete(_ *resource.Ctx, s *pkgSpec, _ struct{}) error {
	if p.stuck {
		return errors.New("stuck")
	}
	delete(p.installed, s.Name)
	return nil
}

func (p *pkgImpl) Trigger(*resource.Ctx, *pkgSpec) error { p.fired++; return nil }

func newAbsentHost(t *testing.T) *absentHost {
	h := &absentHost{t: t, dir: filepath.Join(t.TempDir(), "host")}
	must(t, os.Mkdir(h.dir, 0o755))
	h.pkg = &pkgImpl{t: t, dir: h.dir, installed: map[string]string{}}
	h.engine = &engine.Engine{
		Registry: resource.NewRegistry(File, Directory, Symlink, FileLine,
			resource.Define[pkgSpec, pkgObserved, struct{}]("package", "", false, h.pkg)),
		Store: state.Store{Dir: filepath.Join(h.dir, "lib/tend")},
		OnEvent: func(ev engine.Event) {
			if ev.Kind == "log" {
				h.logs = append(h.logs, ev.Address+": "+ev.Message)
			}
		},
	}
	return h
}

// res is the resource typ.name of a spec in JSON, where $ stands for the
// host's directory.
func (h *absentHost) res(typ, name, spec string, with ...func(*graph.Resource)) graph.Resource {
	r := graph.Resource{Type: typ, Name: name, Spec: json.RawMessage(strings.ReplaceAll(spec, "$", h.dir))}
	for _, w := range with {
		w(&r)
	}
	return r
}

// file is a file with the content x that this user may make.
func (h *absentHost) file(name, path string, with ...func(*graph.Resource)) graph.Resource {
	m := myMeta(h.t, "0644")
	return h.res("file", name, fmt.Sprintf(`{"path":"$/%s","content":"x","owner":%q,"group":%q}`, path, m.Owner, m.Group), with...)
}

// directory is a directory that this user may make, with extra attributes.
func (h *absentHost) directory(name, path, extra string, with ...func(*graph.Resource)) graph.Resource {
	m := myMeta(h.t, "0755")
	return h.res("directory", name, fmt.Sprintf(`{"path":"$/%s","owner":%q,"group":%q%s}`, path, m.Owner, m.Group, extra), with...)
}

func (h *absentHost) absent(typ, name, path string, with ...func(*graph.Resource)) graph.Resource {
	return h.res(typ, name, fmt.Sprintf(`{"path":"$/%s","absent":true}`, path), with...)
}

func after(addrs ...string) func(*graph.Resource) {
	return func(r *graph.Resource) { r.DependsOn = addrs }
}

func triggeredBy(addrs ...string) func(*graph.Resource) {
	return func(r *graph.Resource) { r.TriggeredBy = addrs }
}

func (h *absentHost) plan(rs ...graph.Resource) (*engine.Plan, error) {
	return h.engine.Plan(context.Background(), &graph.Graph{Resources: rs})
}

// apply applies rs, whose plan must be want: "address:action" for each change.
func (h *absentHost) apply(want string, rs ...graph.Resource) *engine.Plan {
	h.t.Helper()
	h.logs = nil
	p, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: rs}, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if got := planned(p); got != want {
		h.t.Fatalf("plan %q, want %q", got, want)
	}
	return p
}

// converged fails the test unless the plan for rs is empty.
func (h *absentHost) converged(rs ...graph.Resource) {
	h.t.Helper()
	if p, err := h.plan(rs...); err != nil || !p.Done() || p.HasDrift() {
		h.t.Fatalf("not converged: %+v, %v", p, err)
	}
}

// fails fails the test unless the plan for rs fails with an error that has
// want in it.
func (h *absentHost) fails(want string, rs ...graph.Resource) {
	h.t.Helper()
	want = strings.ReplaceAll(want, "$", h.dir)
	if _, err := h.plan(rs...); err == nil || !strings.Contains(err.Error(), want) {
		h.t.Fatalf("err = %v, want %q", err, want)
	}
}

// has fails the test unless want lists the host, without tend's own state.
func (h *absentHost) has(want string) {
	h.t.Helper()
	got := slices.DeleteFunc(strings.Fields(listTree(h.t, h.dir)), func(p string) bool { return strings.HasPrefix(p, "lib/") })
	if got := strings.Join(got, " "); got != want {
		h.t.Fatalf("host has %q, want %q", got, want)
	}
}

func planned(p *engine.Plan) string {
	var out []string
	for _, c := range p.Changes {
		out = append(out, c.Address+":"+string(c.Action))
	}
	return strings.Join(out, " ")
}

func TestAbsentSpecs(t *testing.T) {
	for _, tc := range []struct {
		typ       *resource.Type
		spec, err string
	}{
		{File, `{"path":"/a","absent":true}`, ""},
		{File, `{"path":"/a","absent":true,"mode":"0644"}`, "absent excludes mode"},
		{File, `{"path":"/a","absent":true,"content":"x","content_base64":"eA==","owner":"root","group":"root","validate":"%s","sensitive":true,"attributes":[]}`,
			"absent excludes attributes, content, content_base64, group, owner, sensitive, validate"},
		{Directory, `{"path":"/a","absent":true}`, ""},
		{Directory, `{"path":"/","absent":true}`, "tend does not delete /"},
		{Directory, `{"path":"/a","absent":true,"mode":"0755","owner":"root","group":"root","attributes":[],"purge_unmanaged":true,"purge_exclude":["x"]}`,
			"absent excludes attributes, group, mode, owner, purge_exclude, purge_unmanaged"},
		{Symlink, `{"path":"/a","absent":true}`, ""},
		{Symlink, `{"path":"/a","absent":true,"target":"/b"}`, "absent excludes target"},
		{Symlink, `{"path":"/a"}`, "target is required unless absent is set"},
	} {
		_, err := tc.typ.Decode(json.RawMessage(tc.spec))
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || err.Error() != tc.err) {
			t.Errorf("%s %s: err = %v, want %q", tc.typ.Name, tc.spec, err, tc.err)
		}
	}
}

// Each type deletes what is at its path, and again when it comes back;
// nothing there, or no directory above it, is converged, and removing the
// resource changes nothing.
func TestAbsentLifecycle(t *testing.T) {
	for _, tc := range []struct{ typ, make, left string }{
		{"file", "d/x", "d/ d/other/"},
		{"directory", "d/x/sub/f", "d/ d/other/"},
		{"symlink", "d/x>other", "d/ d/other/"},
		{"symlink", "d/x>missing", "d/ d/other/"},
	} {
		t.Run(tc.typ+" "+tc.make, func(t *testing.T) {
			h := newAbsentHost(t)
			rs := []graph.Resource{h.absent(tc.typ, "x", "d/x"), h.absent(tc.typ, "nowhere", "no/such/x")}
			mkTree(t, h.dir, tc.make, "d/other/")
			addr := tc.typ + ".x"
			p := h.apply(addr+":create "+tc.typ+".nowhere:create", rs...)
			if c := p.Changes[0]; !c.Absent || !c.Setting || len(c.Diff) == 0 || c.Diff[0].New != nil {
				t.Fatalf("change %+v", c)
			}
			if c := p.Changes[1]; !c.Absent || len(c.Diff) != 0 {
				t.Fatalf("change %+v", c)
			}
			h.has(tc.left)
			h.converged(rs...)

			mkTree(t, h.dir, tc.make)
			if p, err := h.plan(rs...); err != nil || len(p.Drift) != 1 || p.Drift[0].Address != addr || p.Drift[0].Gone {
				t.Fatalf("drift %+v, %v", p, err)
			}
			h.apply(addr+":update", rs...)
			h.has(tc.left)
			h.converged(rs...)

			mkTree(t, h.dir, tc.make)
			h.apply(tc.typ + ".nowhere:delete " + addr + ":delete")
			if _, err := os.Lstat(filepath.Join(h.dir, "d/x")); err != nil {
				t.Fatalf("removing the resource deleted it: %v", err)
			}
			h.converged()
		})
	}
}

// Something of another type is an error that names the one to use, and stays,
// as does what a link leads to.
func TestAbsentDeletesItsOwnKind(t *testing.T) {
	h := newAbsentHost(t)
	mkTree(t, h.dir, "f", "d/x", "l>d", "lf>f")
	must(t, syscall.Mkfifo(filepath.Join(h.dir, "p"), 0o600))
	left := listTree(t, h.dir)
	for _, tc := range []struct{ typ, path, err string }{
		{"file", "d", "$/d is a directory: to delete it, use a directory resource with absent = true instead of a file"},
		{"file", "lf", "$/lf is a symbolic link: to delete it, use a symlink resource with absent = true instead of a file"},
		{"directory", "f", "$/f is a regular file: to delete it, use a file resource"},
		{"directory", "l", "$/l is a symbolic link: to delete it, use a symlink resource"},
		{"symlink", "f", "$/f is a regular file: to delete it, use a file resource"},
		{"symlink", "d", "$/d is a directory: to delete it, use a directory resource"},
		{"file", "p", "$/p is a FIFO: tend deletes only files, directories and symbolic links, so delete it by hand"},
	} {
		h.fails(tc.err, h.absent(tc.typ, "x", tc.path))
	}
	if got := strings.ReplaceAll(listTree(t, h.dir), "lib/ lib/tend/ lib/tend/lock ", ""); got != left {
		t.Fatalf("host has %q, want %q", got, left)
	}
	// A file is in the way of the directory: nothing is at the path.
	h.apply("file.x:create", h.absent("file", "x", "f/x"))
}

// Turning absent on and off changes the resource in place, whether tend made
// it or found it.
func TestAbsentOnAndOff(t *testing.T) {
	for _, adopted := range []bool{false, true} {
		h := newAbsentHost(t)
		target := h.res("symlink", "l", `{"path":"$/l","target":"f"}`)
		present := []graph.Resource{h.file("f", "f"), h.directory("d", "d", ""), target}
		absent := []graph.Resource{h.absent("file", "f", "f"), h.absent("directory", "d", "d"), h.absent("symlink", "l", "l")}
		if adopted {
			mkTree(t, h.dir, "f", "d/", "l>elsewhere")
		}
		h.apply("file.f:create directory.d:create symlink.l:create", present...)
		mkTree(t, h.dir, "d/by-hand")
		for range 2 {
			h.apply("file.f:update directory.d:update symlink.l:update", absent...)
			h.has("")
			h.converged(absent...)
			p := h.apply("file.f:update directory.d:update symlink.l:update", present...)
			if p.HasDrift() || p.Changes[0].Adopt {
				t.Fatalf("adopted %v: %+v", adopted, p)
			}
			h.has("d/ f l")
			h.converged(present...)
		}
		// tend made what is there by now, so its removal needs no decision.
		h.apply("symlink.l:delete directory.d:delete file.f:delete")
		h.has("")
	}

	// What came back by hand before absent was turned off is adopted.
	h := newAbsentHost(t)
	h.apply("file.f:create", h.absent("file", "f", "f"))
	mkTree(t, h.dir, "f")
	if p := h.apply("file.f:update", h.file("f", "f")); !p.Changes[0].Adopt {
		t.Fatalf("not adopted: %+v", p.Changes[0])
	}
}

// What a package brings back in the apply that installs or upgrades it is
// deleted in that apply, though the plan had nothing to do, and that fires
// triggers.
func TestAbsentBroughtBackInTheSameApply(t *testing.T) {
	h := newAbsentHost(t)
	h.pkg.brings = []string{"enabled/default>available", "old/a/b", "stray"}
	pkg := func(version string) graph.Resource {
		return h.res("package", "nginx", `{"name":"nginx","version":"`+version+`"}`)
	}
	rest := []graph.Resource{
		h.absent("symlink", "default", "enabled/default", after("package.nginx")),
		h.absent("directory", "old", "old", after("symlink.default")), // not directly
		h.absent("file", "stray", "stray"),                            // no depends_on
		h.res("package", "service", `{"name":"service","version":"1"}`, triggeredBy("symlink.default")),
		h.res("package", "chained", `{"name":"service2","version":"1"}`, triggeredBy("package.service")),
	}
	with := func(version string) []graph.Resource { return append([]graph.Resource{pkg(version)}, rest...) }

	// The first apply, where the plan sees nothing there.
	h.pkg.installed["service"], h.pkg.installed["service2"] = "1", "1"
	h.apply("package.nginx:create symlink.default:create directory.old:create file.stray:create package.service:create package.chained:create", with("1")...)
	// No plan has shown what is in the directory: the next one does.
	h.has("enabled/ old/ old/a/ old/a/b")
	left := "directory.old: " + h.dir + "/old came during this apply, so it is left there: the next plan lists what is in it, and its apply deletes it"
	if !slices.Contains(h.logs, left) {
		t.Fatalf("logs %q", h.logs)
	}
	deletesOld := func(version, others string) {
		t.Helper()
		if p := h.apply("directory.old:update"+others, with(version)...); !slices.Equal(p.Changes[0].Takes, []string{"a/"}) {
			t.Fatalf("takes %q", p.Changes[0].Takes)
		}
		h.has("enabled/")
		h.converged(with(version)...)
	}
	deletesOld("1", "")

	// An upgrade: the plan has nothing to do for them.
	fired := h.pkg.fired
	h.apply("package.nginx:update", with("2")...)
	h.has("enabled/ old/ old/a/ old/a/b stray")
	if h.pkg.fired != fired+2 {
		t.Fatalf("%d triggers fired, want 2", h.pkg.fired-fired)
	}
	// Nothing orders the file after the package: the next plan sees it.
	deletesOld("2", " file.stray:update")

	// Nothing came back: nothing fires.
	h.pkg.brings, fired = nil, h.pkg.fired
	h.apply("package.nginx:update", with("3")...)
	if h.pkg.fired != fired {
		t.Fatal("a trigger fired")
	}
}

// Something of another type that came in the apply fails it.
func TestAbsentBroughtBackAsAnotherType(t *testing.T) {
	h := newAbsentHost(t)
	h.pkg.brings = []string{"conf/"}
	absent := h.absent("file", "conf", "conf", after("package.p"))
	h.apply("file.conf:create", h.absent("file", "conf", "conf"))
	_, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{h.res("package", "p", `{"name":"p","version":"1"}`), absent}}, nil)
	if err == nil || !strings.Contains(err.Error(), "file.conf: read: "+h.dir+"/conf is a directory") {
		t.Fatalf("err = %v", err)
	}
	h.has("conf/")
}

func TestAbsentContradictions(t *testing.T) {
	h := newAbsentHost(t)
	mkTree(t, h.dir, "d/keep/f", "real/", "link>real")
	gone := h.absent("directory", "gone", "d")
	h.fails("directory.gone keeps $/d absent, but file.f manages $/d/keep/f: drop one", gone, h.file("f", "d/keep/f"))
	h.fails("directory.gone keeps $/d absent, but directory.k manages $/d/keep: drop one", h.directory("k", "d/keep", ""), gone)
	h.fails("file_line.l manages $/d/keep/f", gone, h.res("file_line", "l", `{"path":"$/d/keep/f","line":"x"}`))
	h.fails("file.gone keeps $/f absent, but file_line.l manages $/f", h.absent("file", "gone", "f"), h.res("file_line", "l", `{"path":"$/f","line":"x"}`))
	// By another path, and through a link that is to go.
	h.fails("directory.gone keeps $/real absent, but file.f manages $/link/f", h.absent("directory", "gone", "real"), h.file("f", "link/f"))
	h.fails("symlink.gone keeps $/link absent, but file.f manages $/link/f", h.absent("symlink", "gone", "link"), h.file("f", "link/f"))
	h.fails("file.a and symlink.b both manage $/x: keep one", h.absent("file", "a", "x"), h.absent("symlink", "b", "x"))
	h.has("d/ d/keep/ d/keep/f link real/")

	prevent := func(r *graph.Resource) { r.Lifecycle.PreventDestroy = true }
	h.fails("directory.d has absent, which deletes what is at $/d, and prevent_destroy", h.absent("directory", "d", "d", prevent))
	h.apply("directory.d:create", h.directory("d", "d", "", prevent))
	h.fails("directory.d: absent deletes $/d, and it has prevent_destroy: apply the config without prevent_destroy first", h.absent("directory", "d", "d"))
	h.apply("", h.directory("d", "d", ""))

	// What is forgotten stays on the host.
	h.apply("file.data:create", h.directory("d", "d", ""), h.file("data", "d/keep/data"))
	rs := []graph.Resource{h.absent("directory", "d", "d")}
	if _, err := h.engine.Plan(context.Background(), &graph.Graph{Resources: rs, Removed: []graph.Removed{{From: "file.data", OnRemove: graph.OnRemoveForget}}}); err == nil ||
		!strings.Contains(err.Error(), "directory.d keeps "+h.dir+"/d absent, but file.data leaves "+h.dir+"/d/keep/data on the host") {
		t.Fatalf("err = %v", err)
	}
	h.apply("file.data:delete", h.directory("d", "d", ""))

	// What is absent itself, and a name that only starts like it, agree.
	h.apply("directory.d:update file.f:create symlink.l:create file.other:create",
		h.absent("directory", "d", "d"), h.absent("file", "f", "d/keep/f"), h.absent("symlink", "l", "d/link"), h.file("other", "data"))
	h.has("data link real/")
}

// tend's own state is in lib/tend of the host.
func TestAbsentKeepsTheState(t *testing.T) {
	h := newAbsentHost(t)
	mkTree(t, h.dir, "lib/tend/data/archives/", "lib/tend/backups/x", "moved/tend/data/", "via>moved")
	for _, path := range []string{"lib", "lib/tend", "lib/tend/data", "lib/tend/data/archives"} {
		h.fails("tend does not delete $/"+path+": its own state is in $/lib/tend", h.absent("directory", "d", path))
	}
	// Only the state itself: this is left of an older version.
	h.apply("directory.d:create", h.absent("directory", "d", "lib/tend/backups"))

	// By the path that a link leads to.
	h.engine.Store.Dir = filepath.Join(h.dir, "via/tend")
	h.fails("tend does not delete $/moved: its own state is in $/via/tend", h.absent("directory", "d", "moved"))

	c := &resource.Ctx{DataDir: "/var/lib/tend/data"}
	for path, refused := range map[string]bool{"/": true, "/var": true, "/var/lib/tend": true, "/var/lib/tend/data/x": true, "/var/lib/tend/backups": false, "/var/lib/ten": false, "/opt": false} {
		if err := refuseTree(c, resource.RealFile(path)); (err != nil) != refused {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// The plan lists what is deleted along with a directory.
func TestAbsentDirectoryPlan(t *testing.T) {
	h := newAbsentHost(t)
	mkTree(t, h.dir, "d/sub/deep", "d/a", "d/l>a", "e/", "many/")
	for i := range maxTaken + 3 {
		mkTree(t, h.dir, fmt.Sprintf("many/%02d", i))
	}
	p, err := h.plan(h.absent("directory", "d", "d"), h.absent("directory", "e", "e"), h.absent("directory", "many", "many"))
	must(t, err)
	if got := p.Changes[0].Takes; !slices.Equal(got, []string{"a", "l", "sub/"}) {
		t.Fatalf("takes %q", got)
	}
	if got := p.Changes[1].Takes; got != nil {
		t.Fatalf("takes %q", got)
	}
	if got := p.Changes[2].Takes; len(got) != maxTaken+1 || got[maxTaken] != "and 3 more" {
		t.Fatalf("takes %q", got)
	}
	// What came in since the plan was approved was not approved.
	mkTree(t, h.dir, "d/new")
	_, err = h.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{h.absent("directory", "d", "d"), h.absent("directory", "e", "e"), h.absent("directory", "many", "many")}}, p)
	if !errors.Is(err, engine.ErrPlanChanged) {
		t.Fatalf("err = %v", err)
	}
	h.apply("directory.d:create", h.absent("directory", "d", "d"))
}

// Absent paths in a directory that tend purges, or deletes.
func TestAbsentInADirectory(t *testing.T) {
	h := newAbsentHost(t)
	mkTree(t, h.dir, "d/x", "d/sub/x", "d/stray", "d/kept")
	purging := h.directory("d", "d", `,"purge_unmanaged":true`)
	rs := []graph.Resource{purging, h.file("kept", "d/kept"), h.absent("file", "x", "d/x"), h.absent("file", "subx", "d/sub/x")}
	p := h.apply("directory.d:create file.kept:create file.x:create file.subx:create", rs...)
	// x is its own resource's to delete, but keeps no directory.
	if got := fmt.Sprint(p.Changes[0].Diff); !strings.Contains(got, "[stray sub]") {
		t.Fatalf("diff %s", got)
	}
	h.has("d/ d/kept")
	h.converged(rs...)

	// A file that becomes absent leaves its directory unmanaged: that is no
	// change outside tend.
	was := []graph.Resource{purging, h.file("kept", "d/kept"), h.file("subx", "d/sub/x", after("package.p"))}
	h.pkg.brings = []string{"d/sub/"}
	was = append(was, h.res("package", "p", `{"name":"p","version":"1"}`))
	_, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: was}, nil)
	must(t, err)
	h.has("d/ d/kept d/sub/ d/sub/x")
	was[2] = h.absent("file", "subx", "d/sub/x", after("package.p"))
	if p, err := h.plan(was...); err != nil || p.HasDrift() || planned(p) != "directory.d:update file.subx:update" {
		t.Fatalf("plan %+v, %v", p, err)
	}
	h.apply("directory.d:update file.subx:update", was...)
	h.has("d/ d/kept")
	h.converged(was...)

	// A record that kept a path clear leaves it to the purge.
	mkTree(t, h.dir, "d/x")
	h.apply("file.subx:delete package.p:delete directory.d:update", purging, h.file("kept", "d/kept"))
	h.has("d/ d/kept")

	// The directory's own removal takes what is at an absent path along.
	h = newAbsentHost(t)
	h.apply("directory.d:create", h.directory("d", "d", ""))
	mkTree(t, h.dir, "d/x")
	h.apply("directory.d:delete file.x:create", h.absent("file", "x", "d/x"))
	h.has("")
}

// What moves out of a directory that is to be absent is removed there before
// that is deleted, and a type that changes its mind about a path too.
func TestAbsentReplaces(t *testing.T) {
	h := newAbsentHost(t)
	mkTree(t, h.dir, "old/", "new/")
	h.apply("file.f:create", h.file("f", "old/f"))
	rs := []graph.Resource{h.absent("directory", "old", "old"), h.file("f", "new/f")}
	h.apply("directory.old:create file.f:replace", rs...)
	h.has("new/ new/f")
	h.converged(rs...)

	// A new path: the old file goes, and nothing may be at the new one.
	mkTree(t, h.dir, "g")
	p := h.apply("file.f:replace", h.absent("directory", "old", "old"), h.absent("file", "f", "g"))
	if c := p.Changes[0]; c.OldAction != engine.Delete || c.OldSetting || !c.Setting {
		t.Fatalf("change %+v", c)
	}
	h.has("new/")
	// And back: there is nothing to delete at the old path.
	p = h.apply("file.f:replace", h.absent("directory", "old", "old"), h.file("f", "f"))
	if c := p.Changes[0]; !c.OldSetting || c.Setting {
		t.Fatalf("change %+v", c)
	}
	// Another type at the path.
	h.apply("file.f:delete symlink.f:create", h.absent("directory", "old", "old"), h.absent("symlink", "f", "f"))
	h.has("new/")
	mkTree(t, h.dir, "f")
	if p := h.apply("symlink.f:delete file.f:create", h.absent("directory", "old", "old"), h.file("f", "f")); !p.Changes[1].Adopt {
		t.Fatalf("not adopted: %+v", p.Changes[1])
	}
}

// A file system mounted in the directory: nothing is deleted.
func TestAbsentDirectoryWithAMount(t *testing.T) {
	h := newAbsentHost(t)
	mkTree(t, h.dir, "d/a", "d/disk/")
	was := mountinfoPath
	t.Cleanup(func() { mountinfoPath = was })
	mountinfoPath = filepath.Join(h.dir, "lib/mountinfo")
	mkTree(t, h.dir, "lib/")
	must(t, os.WriteFile(mountinfoPath, []byte("36 35 98:0 / "+h.dir+"/d/disk rw - tmpfs tmpfs rw\n"), 0o644))
	_, err := h.engine.Apply(context.Background(), &graph.Graph{Resources: []graph.Resource{h.absent("directory", "d", "d")}}, nil)
	if err == nil || !strings.Contains(err.Error(), "tmpfs is mounted at "+h.dir+"/d/disk: unmount it first") {
		t.Fatalf("err = %v", err)
	}
	h.has("d/ d/a d/disk/")
}

// ignore_changes = ["all"] leaves what came back.
func TestAbsentIgnored(t *testing.T) {
	h := newAbsentHost(t)
	ignoring := func(r *graph.Resource) { r.Lifecycle.IgnoreChanges = []string{"all"} }
	mkTree(t, h.dir, "f")
	h.apply("file.f:create", h.absent("file", "f", "f", ignoring))
	h.has("")
	mkTree(t, h.dir, "f")
	h.apply("", h.absent("file", "f", "f", ignoring))
	h.has("f")
}
