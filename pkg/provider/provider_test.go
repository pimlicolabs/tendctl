package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// The test binary is a provider too, whose type keeps a thing in a file.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "serve" {
		Main("fake", thing, reader, daemon)
		return
	}
	os.Exit(m.Run())
}

type thingSpec struct {
	Path   string   `hcl:"path" json:"path" doc:"The file."`
	Secret *Secret  `hcl:"secret,optional" json:"secret,omitempty" doc:"A secret."`
	List   []string `hcl:"list,optional" json:"list" doc:"A list."`
	Size   int      `hcl:"size,optional" json:"size,omitempty" doc:"A number."`
	// Do makes Create sleep, or the provider die.
	Do string `hcl:"do,optional" json:"do,omitempty" doc:"What goes wrong."`
}

func (s *thingSpec) Normalize() error {
	if s.Size < 0 {
		return errors.New("size cannot be negative")
	}
	return nil
}

type thingObserved struct {
	Secret string `json:"secret,omitempty"`
}

type thingImpl struct{}

var thing = resource.Define[thingSpec, thingObserved, struct{}]("fake_thing", "A thing.", false, thingImpl{})

func (thingImpl) ID(s *thingSpec) string { return s.Path }

func (thingImpl) Read(c *resource.Ctx, s *thingSpec) (o thingObserved, exists bool, err error) {
	raw, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return o, false, nil
	}
	return thingObserved{Secret: string(raw)}, err == nil, err
}

func (thingImpl) Desired(c *resource.Ctx, s *thingSpec) (o thingObserved, err error) {
	if s.Secret != nil {
		o.Secret, err = Digest(c, string(*s.Secret))
	}
	return o, err
}

func (t thingImpl) Create(c *resource.Ctx, s *thingSpec, _ *thingObserved) (struct{}, error) {
	switch s.Do {
	case "sleep":
		c.Logf("sleeping")
		_, err := c.Exec("sleep", "30")
		return struct{}{}, err
	case "die":
		fmt.Println("printed, not the protocol")
		panic("oh no")
	}
	o, err := t.Desired(c, s)
	if err != nil {
		return struct{}{}, err
	}
	return struct{}{}, os.WriteFile(s.Path, []byte(o.Secret), 0o600)
}

func (thingImpl) Update(*resource.Ctx, *thingSpec, thingObserved, struct{}) error { return nil }

func (thingImpl) Delete(_ *resource.Ctx, s *thingSpec, _ struct{}) error { return os.Remove(s.Path) }

func startThing(t *testing.T) (*resource.Type, *resource.Ctx) {
	t.Helper()
	dir := t.TempDir()
	p, err := start(os.Args[0], "abc", dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	typ := p.Types()["fake_thing"]
	if typ == nil || typ.Provider != "abc" {
		t.Fatalf("the provider has %v", p.Types())
	}
	return typ, &resource.Ctx{Context: context.Background(), DataDir: dir}
}

func decode(t *testing.T, typ *resource.Type, spec map[string]any) any {
	t.Helper()
	raw, _ := json.Marshal(spec)
	s, err := typ.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLifecycle(t *testing.T) {
	typ, c := startThing(t)
	path := filepath.Join(t.TempDir(), "thing")
	spec := map[string]any{"path": path, "secret": "hunter2"}
	s := decode(t, typ, spec)
	if typ.ID(s) != path || typ.IsSetting(c, s) || typ.Triggerable() {
		t.Error("the type is not as the provider defines it")
	}
	if _, there, err := typ.Read(c, s); there || err != nil {
		t.Fatalf("read before create: %v, %v", there, err)
	}
	if err := typ.Update(c, s, nil, nil); !errors.Is(err, resource.ErrDisappeared) {
		t.Errorf("update of what is not there: %v", err)
	}
	data, before, err := typ.Create(c, s)
	if before != nil || err != nil || !c.Started {
		t.Fatalf("create: %v, %v, started %v", before, err, c.Started)
	}
	want, err := typ.Desired(c, s)
	if err != nil {
		t.Fatal(err)
	}
	got, there, err := typ.Read(c, s)
	if !there || err != nil || got["secret"] != want["secret"] || !Secret(got["secret"].(string)).Kept() {
		t.Errorf("read %v, %v, %v, want %v", got, there, err, want)
	}

	// The state has the same digest that the provider makes.
	raw, _ := json.Marshal(spec)
	stored, err := typ.Stored(c, raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), "hunter2") || !strings.Contains(string(stored), want["secret"].(string)) {
		t.Errorf("stored as %s, and desired %v", stored, want)
	}
	rec := &state.Record{Type: "fake_thing", Spec: stored, Data: data}
	if checks, err := typ.CheckRemovals(c, []*state.Record{rec, rec}); len(checks) != 2 || err != nil {
		t.Errorf("checks %v, %v", checks, err)
	}
	if err := typ.Delete(c, rec); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("it is still there")
	}

	other, err := Digest(&resource.Ctx{Context: context.Background(), DataDir: t.TempDir()}, "hunter2")
	if err != nil || other == want["secret"] {
		t.Errorf("another host has the same digest: %v", err)
	}
	if _, err := typ.Stored(c, []byte(`{"secret":"hmac:00"}`)); err == nil {
		t.Error("a value that looks like a digest was taken")
	}
	if _, err := typ.Decode([]byte(`{"path":"/x","size":-1}`)); err == nil || err.Error() != "size cannot be negative" {
		t.Errorf("a wrong spec: %v", err)
	}
}

// TestStop ends the context of a call, which interrupts it, and only it.
func TestStop(t *testing.T) {
	typ, c := startThing(t)
	s := decode(t, typ, map[string]any{"path": "/x", "do": "sleep"})
	ctx, cancel := context.WithCancel(context.Background())
	c.Context = ctx
	c.Log = func(msg string) {
		if msg == "sleeping" {
			cancel()
		}
	}
	began := time.Now()
	if _, _, err := typ.Create(c, s); err == nil || !strings.Contains(err.Error(), "sleep") {
		t.Errorf("a stopped create: %v", err)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("it took %s", took)
	}
	if _, _, err := typ.Read(c, s); !errors.Is(err, context.Canceled) {
		t.Errorf("a call after the end of the context: %v", err)
	}
	c.Context = context.WithoutCancel(ctx)
	if _, _, err := typ.Read(c, s); err != nil {
		t.Errorf("the provider answers no more: %v", err)
	}
}

func TestProviderDies(t *testing.T) {
	typ, c := startThing(t)
	s := decode(t, typ, map[string]any{"path": "/x", "do": "die"})
	for range 2 {
		if _, _, err := typ.Create(c, s); err == nil || !strings.Contains(err.Error(), "ended without an answer") || !strings.Contains(err.Error(), "oh no") {
			t.Fatalf("got %v", err)
		}
	}
}

func TestInstall(t *testing.T) {
	src := filepath.Join(t.TempDir(), "bin")
	if err := os.WriteFile(src, []byte("binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := Host{Dir: filepath.Join(t.TempDir(), "providers")}
	if err := h.Prune(nil); err != nil {
		t.Errorf("prune without a directory: %v", err)
	}
	if err := h.Install(Binary{SHA256: Sum([]byte("another")), Path: src}); err == nil {
		t.Error("installed a binary with another hash")
	}
	sum := Sum([]byte("binary"))
	if err := h.Install(Binary{SHA256: sum, Path: src}); err != nil {
		t.Fatal(err)
	}
	for _, needed := range []bool{true, false} {
		if err := h.Prune(map[string]bool{sum: needed}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(h.path(sum)); (err == nil) != needed {
			t.Errorf("needed %v, and there: %v", needed, err)
		}
	}
}

type readerSpec struct {
	File    HostFile          `hcl:"file" json:"file" doc:"A file."`
	Secrets map[string]Secret `hcl:"secrets,optional" json:"secrets,omitempty" doc:"Secrets."`
}

type readerImpl struct{}

// reader observes the content of a file, and is removed late.
var reader = resource.Define[readerSpec, readerObserved, struct{}]("fake_reader", "A reader.", false, readerImpl{})

type readerObserved struct {
	Content string `json:"content"`
}

func (readerImpl) DeleteLast()             {}
func (readerImpl) ID(s *readerSpec) string { return "reader" }
func (readerImpl) Read(c *resource.Ctx, s *readerSpec) (readerObserved, bool, error) {
	c.Unseen, c.Unmet.Now = true, "its server is down"
	return readerObserved{}, false, nil
}
func (readerImpl) Desired(c *resource.Ctx, s *readerSpec) (readerObserved, error) {
	content, err := s.File.Content(c)
	return readerObserved{string(content)}, err
}
func (readerImpl) Create(*resource.Ctx, *readerSpec, *readerObserved) (struct{}, error) {
	return struct{}{}, nil
}
func (readerImpl) Update(*resource.Ctx, *readerSpec, readerObserved, struct{}) error { return nil }
func (readerImpl) Delete(*resource.Ctx, *readerSpec, struct{}) error                 { return nil }

type daemonSpec struct {
	Log   string `hcl:"log" json:"log" doc:"The file that each action adds a line to."`
	Start bool   `hcl:"start,optional" json:"start,omitempty" doc:"Create and Update start it."`
}

func (*daemonSpec) Retired() map[string]string {
	return map[string]string{"on_change": "use reloaded_by"}
}

type daemonImpl struct{}

// daemon has two trigger actions, and lost an attribute.
var daemon = resource.Define[daemonSpec, struct{}, struct{}]("fake_daemon", "A daemon.", false, daemonImpl{})

func (daemonImpl) TriggerActions() []resource.TriggerAction {
	return []resource.TriggerAction{
		{Name: "reload", Argument: "reloaded_by", Doc: "Reloads it."},
		{Name: "restart", Argument: "restarted_by", Doc: "Restarts it."},
	}
}

func (daemonImpl) Trigger(c *resource.Ctx, s *daemonSpec, action string) error {
	f, err := os.OpenFile(s.Log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "%s, ignored %v\n", action, c.Ignored)
	return err
}

func (daemonImpl) ID(s *daemonSpec) string { return s.Log }
func (daemonImpl) Read(*resource.Ctx, *daemonSpec) (o struct{}, exists bool, err error) {
	return o, true, nil
}
func (daemonImpl) Desired(*resource.Ctx, *daemonSpec) (o struct{}, err error) { return o, nil }
func (daemonImpl) Create(c *resource.Ctx, s *daemonSpec, _ *struct{}) (d struct{}, err error) {
	c.Started = s.Start
	return d, nil
}
func (daemonImpl) Update(c *resource.Ctx, s *daemonSpec, _ struct{}, _ struct{}) error {
	c.Started = s.Start
	return nil
}
func (daemonImpl) Delete(*resource.Ctx, *daemonSpec, struct{}) error { return nil }

// TestTriggerActions: a provider's type declares its trigger actions in the
// schema, and is told which one to run.
func TestTriggerActions(t *testing.T) {
	_, c := startThing(t)
	p, err := start(os.Args[0], "abc", c.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	typ := p.Types()["fake_daemon"]
	if got, want := typ.Traits(), daemon.Traits(); !reflect.DeepEqual(got, want) || len(got.TriggerActions) != 2 || len(got.Retired) != 1 {
		t.Fatalf("the type has the traits %+v, want %+v", got, want)
	}
	if got := typ.StrongestAction("restart", "reload"); got != "restart" {
		t.Errorf("the strongest is %q", got)
	}
	log := filepath.Join(t.TempDir(), "log")
	// As a state has it that was written before the attribute went.
	s := decode(t, typ, map[string]any{"log": log, "on_change": "reload"})
	for _, action := range []string{"reload", "restart"} {
		c.Ignored = map[string]any{"a": action}
		if err := typ.Trigger(c, s, action); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := os.ReadFile(log); err != nil || string(got) != "reload, ignored map[a:reload]\nrestart, ignored map[a:restart]\n" {
		t.Errorf("logged %q, %v", got, err)
	}

	// What it found, though it observes nothing, and whether it started it.
	for _, start := range []bool{true, false} {
		s := decode(t, typ, map[string]any{"log": log, "start": start})
		if _, before, err := typ.Create(c, s); before == nil || len(before) > 0 || err != nil || c.Started != start {
			t.Errorf("create found %v, %v, started %v, want %v", before, err, c.Started, start)
		}
		if err := typ.Update(c, s, nil, nil); err != nil || c.Started != start {
			t.Errorf("update: %v, started %v, want %v", err, c.Started, start)
		}
	}

	schema, err := describe("fake", []*resource.Type{daemon})
	if err != nil {
		t.Fatal(err)
	}
	for name, actions := range map[string][]resource.TriggerAction{
		"two trigger":   {{Name: "reload", Argument: "reloaded_by"}, {Name: "reload", Argument: "restarted_by"}},
		"the name log":  {{Name: "reload", Argument: "reloaded_by"}, {Name: "restart", Argument: "log"}},
		"triggered_by":  {{Name: "reload", Argument: "reloaded_by"}, {Name: "restart", Argument: "triggered_by"}},
		"must be names": {{Name: "reload", Argument: "reloaded_by"}, {Name: "re start", Argument: "restarted_by"}},
	} {
		schema.Types[0].TriggerActions = actions
		if err := schema.check(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%v: %v, want %q", actions, err, name)
		}
	}
}

// TestHostFile gives a type the content of a file before it is written.
func TestHostFile(t *testing.T) {
	_, c := startThing(t)
	p, err := start(os.Args[0], "abc", c.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	typ := p.Types()["fake_reader"]
	if !typ.DeletesLast() || typ.DeletesBeforeReplace() || typ.Triggerable() {
		t.Errorf("the type has the traits %+v", typ.Traits())
	}
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := decode(t, typ, map[string]any{"file": path})
	if needs := typ.Needs(s); len(needs) != 1 || needs[0].Type != "file" || needs[0].ID != path {
		t.Errorf("it needs %v", needs)
	}
	for _, tc := range []struct {
		files map[string][]byte
		want  string
	}{{nil, "host"}, {map[string][]byte{path: []byte("config"), "/other": nil}, "config"}, {map[string][]byte{path: {}}, ""}, {nil, "host"}} {
		c.Files = tc.files
		if got, err := typ.Desired(c, s); err != nil || got["content"] != tc.want {
			t.Errorf("with %q it reads %v, %v", tc.files, got, err)
		}
	}
	stored, err := typ.Stored(c, []byte(`{"file":"/x","secrets":{"A":"hunter2","B":"hunter2"}}`))
	if err != nil || strings.Contains(string(stored), "hunter2") || strings.Count(string(stored), digestPrefix) != 2 {
		t.Errorf("stored as %s, %v", stored, err)
	}
	if _, err := typ.Stored(c, []byte(`{"file":"/x","secrets":{"A":"hmac:00"}}`)); err == nil || !strings.Contains(err.Error(), "secrets.A") {
		t.Errorf("a value that looks like a digest: %v", err)
	}
}

type previewer struct{ thingImpl }

func (previewer) Preview(*resource.Ctx, *thingSpec) (resource.Preview, error) {
	return resource.Preview{}, nil
}

func TestRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		typ  *resource.Type
		want string
	}{
		{"other", thing, "must have a name that starts with other_"},
		{"fake", resource.Define[thingSpec, thingObserved, struct{}]("fake_preview", "", false, previewer{}), "Previewer"},
		{"fake", resource.Define[thingSpec, thingObserved, struct{}]("fake_path", "", true, thingImpl{}), "a claimed path"},
	} {
		if _, err := describe(tc.name, []*resource.Type{tc.typ}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", tc.typ.Name, err, tc.want)
		}
	}
}

func TestOpenRelease(t *testing.T) {
	schema, err := describe("fake", []*resource.Type{thing})
	if err != nil {
		t.Fatal(err)
	}
	write := func(s Schema) string {
		dir := t.TempDir()
		raw, _ := json.Marshal(s)
		if err := os.WriteFile(filepath.Join(dir, "tend-fake-schema.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	dir := write(schema)
	r, err := OpenRelease("fake", dir)
	if err != nil {
		t.Fatal(err)
	}
	types, err := r.Types()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(types["fake_thing"].Schema())
	want, _ := json.Marshal(thing.Schema())
	if string(got) != string(want) {
		t.Errorf("the schema of the type is\n%s, want\n%s", got, want)
	}
	if _, err := r.Binary(t.Context(), "linux", "riscv64"); err == nil || !strings.Contains(err.Error(), "no binary for linux/riscv64") {
		t.Errorf("a missing binary: %v", err)
	}
	if _, err := r.Binary(t.Context(), "darwin", "arm64"); err == nil || !strings.Contains(err.Error(), `the provider fake does not work on macOS: guard its resources with when = host.os.family != "macos"`) {
		t.Errorf("a binary for macOS: %v", err)
	}
	if _, err := OpenRelease("other", dir); err == nil {
		t.Error("opened a provider under another name")
	}
	for protocol, want := range map[int]string{Protocol + 1: "needs a newer tend", Protocol - 1: "too old for this tend"} {
		schema.Protocol = protocol
		if _, err := OpenRelease("fake", write(schema)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("protocol %d: got %v, want %q", protocol, err, want)
		}
	}
}

// TestUnseen: a Read that could not look says so over the protocol, and why, and the
// next one that could does not.
func TestUnseen(t *testing.T) {
	typ, c := startThing(t)
	p, err := start(os.Args[0], "abc", c.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	file := filepath.Join(t.TempDir(), "file")
	reader := p.Types()["fake_reader"]
	if _, exists, err := reader.Read(c, decode(t, reader, map[string]any{"file": file})); exists || err != nil || !c.Unseen || c.Unmet.Now != "its server is down" {
		t.Errorf("exists %v, unseen %v, %+v, %v", exists, c.Unseen, c.Unmet, err)
	}
	if _, exists, err := typ.Read(c, decode(t, typ, map[string]any{"path": file})); exists || err != nil || c.Unseen || c.Unmet.Now != "" {
		t.Errorf("exists %v, unseen %v, %+v, %v", exists, c.Unseen, c.Unmet, err)
	}
}

// The start of what a provider printed is cut between lines, and not in a secret.
func TestTail(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	var long tail
	for range 100 {
		long.Write([]byte(line))
	}
	if got := long.String(); len(got) < 8000 || strings.Trim(got, "x\n") != "" || strings.Index(got, "\n") != 99 {
		t.Errorf("starts %q", got[:120])
	}
	var one tail
	one.Write([]byte(strings.Repeat("x", 9000)))
	if got := one.String(); got != "" {
		t.Errorf("a line that is not whole: %.20q", got)
	}
	var short tail
	short.Write([]byte("a\nb\n"))
	if got := short.String(); got != "a\nb" {
		t.Errorf("%q", got)
	}
}

// TestObservesNothing: what is there, but has nothing to observe, is {} over the
// protocol, as it is from the type itself. With nil, the state would have null
// for it, and the plan after an apply something to record.
func TestObservesNothing(t *testing.T) {
	_, c := startThing(t)
	p, err := start(os.Args[0], "abc", c.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	spec := map[string]any{"log": filepath.Join(t.TempDir(), "log")}
	for name, typ := range map[string]*resource.Type{"itself": daemon, "over the protocol": p.Types()["fake_daemon"]} {
		s, nothing := decode(t, typ, spec), map[string]any{}
		if got, there, err := typ.Read(c, s); !reflect.DeepEqual(got, nothing) || !there || err != nil {
			t.Errorf("%s: read %#v, %v, %v", name, got, there, err)
		}
		if got, err := typ.Desired(c, s); !reflect.DeepEqual(got, nothing) || err != nil {
			t.Errorf("%s: desired %#v, %v", name, got, err)
		}
		if _, before, err := typ.Create(c, s); !reflect.DeepEqual(before, nothing) || err != nil {
			t.Errorf("%s: create found %#v, %v", name, before, err)
		}
	}
}
