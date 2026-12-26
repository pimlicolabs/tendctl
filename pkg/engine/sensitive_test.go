package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// The test binary is a provider too.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "serve" {
		provider.Main("fake", note)
		return
	}
	os.Exit(m.Run())
}

// noteSpec is that of a fake type that fails and reports in every way that a
// type can, with all that it was given.
type noteSpec struct {
	Name   string            `hcl:"name" json:"name" doc:"The file."`
	Text   string            `hcl:"text,optional" json:"text,omitempty" doc:"A text."`
	Env    map[string]string `hcl:"env,optional" json:"env,omitempty" doc:"More texts."`
	Port   int               `hcl:"port,optional" json:"port,omitempty" doc:"A number."`
	Key    provider.Secret   `hcl:"key,optional" json:"key,omitempty" doc:"A secret."`
	From   provider.HostFile `hcl:"from,optional" json:"from,omitempty" doc:"A file."`
	Refuse string            `hcl:"refuse,optional" json:"refuse,omitempty" doc:"Is quoted in part by an error."`
	Fail   bool              `hcl:"fail,optional" json:"fail,omitempty" doc:"Makes Create fail."`
	Run    string            `hcl:"run,optional" json:"run,omitempty" doc:"A shell command that Create runs, with the texts in its environment; die ends the process, and spill writes the file From to its stderr."`
}

func (s *noteSpec) Normalize() error {
	if len(s.Refuse) > 4 {
		return fmt.Errorf("refuse: %q is not a word", s.Refuse[:len(s.Refuse)-3])
	}
	return nil
}

type noteObserved struct {
	Text  string            `json:"text"`
	Env   map[string]string `json:"env,omitempty"`
	Port  int               `json:"port,omitempty"`
	Lines []string          `json:"lines,omitempty"`
	Count int               `json:"count"`
}

type noteImpl struct{}

var note = resource.Define[noteSpec, noteObserved, struct{}]("fake_note", "A note.", false, noteImpl{})

func (noteImpl) ID(s *noteSpec) string { return s.Name }

func (noteImpl) Read(c *resource.Ctx, s *noteSpec) (o noteObserved, exists bool, err error) {
	raw, err := os.ReadFile(s.Name)
	if errors.Is(err, os.ErrNotExist) {
		return o, false, nil
	}
	return o, err == nil, errors.Join(err, json.Unmarshal(raw, &o))
}

func (noteImpl) Desired(c *resource.Ctx, s *noteSpec) (noteObserved, error) {
	return noteObserved{Text: s.Text, Env: s.Env, Port: s.Port, Lines: []string{strings.ToUpper(s.Text)}, Count: 1}, nil
}

func (i noteImpl) Create(c *resource.Ctx, s *noteSpec, _ *noteObserved) (d struct{}, err error) {
	c.Logf("writing %s, %q and %v", s.Text, s.Text, s.Env)
	if s.Run == "die" {
		fmt.Fprintln(os.Stderr, "panic at", strings.ToUpper(s.Text), strings.ToUpper(string(s.Key)))
		os.Exit(3)
	}
	if s.Run == "spill" {
		raw, _ := os.ReadFile(string(s.From))
		fmt.Fprintln(os.Stderr, "read", strings.ToUpper(string(raw)))
	} else if s.Run != "" {
		if _, err := c.Run(resource.Command{Name: "sh", Args: []string{"-c", s.Run}, Env: []string{"TEXT=" + s.Text, "KEY=" + string(s.Key)}}); err != nil {
			return d, err
		}
	}
	if s.Fail {
		return d, fmt.Errorf("wrote %s, %q and %v", s.Text, s.Text, s.Env)
	}
	o, _ := i.Desired(c, s)
	raw, _ := json.Marshal(o)
	return d, os.WriteFile(s.Name, raw, 0o600)
}

func (i noteImpl) Update(c *resource.Ctx, s *noteSpec, _ noteObserved, _ struct{}) error {
	_, err := i.Create(c, s, nil)
	return err
}

func (noteImpl) Delete(c *resource.Ctx, s *noteSpec, _ struct{}) error {
	c.Logf("deleting %s", s.Text)
	return os.Remove(s.Name)
}

// The secrets of these tests: nothing that a run says may have one.
const (
	hunter  = "hunter2-Secret"
	hunter3 = "hunter3/Se cret"
)

// watched is an engine of which every output is searched for the secrets.
type watched struct {
	t     *testing.T
	e     *Engine
	dir   string
	vars  map[string]string
	what  string // the step, for errors
	event []string
}

func watch(t *testing.T) *watched {
	w := &watched{t: t, dir: t.TempDir(), vars: map[string]string{"s": hunter}}
	reg := resources.Registry()
	reg["fake_note"] = note
	for name, t := range reg { // what they say of secrets, they say everywhere
		here := *t
		here.Systems = everySystem
		reg[name] = &here
	}
	w.e = &Engine{Registry: reg, Store: state.Store{Dir: t.TempDir()}, OnEvent: func(ev Event) {
		raw, _ := json.Marshal(ev)
		w.event = append(w.event, string(raw))
	}}
	return w
}

// search fails the test when text has a secret, in clear or as a digest that
// anybody can make.
func (w *watched) search(text string) {
	w.t.Helper()
	for _, s := range []string{hunter, hunter3, strings.ToUpper(hunter), "hunter"} {
		for _, form := range []string{s, digest(s), digest(s + "\n"), digest("T=" + s), digest("T=" + s + "\n"), digest("a\nT=" + s + "\nz\n")} {
			if strings.Contains(text, form) {
				w.t.Errorf("%s: shows %q: %s", w.what, form, text)
			}
		}
	}
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// graph loads a config, in which DIR is the directory of the files and OWN makes
// a file that of who runs the test.
func (w *watched) graph(src string) *graph.Graph {
	w.t.Helper()
	u, err := user.Current()
	if err != nil {
		w.t.Fatal(err)
	}
	g, err := user.LookupGroupId(u.Gid)
	if err != nil {
		w.t.Fatal(err)
	}
	dir := w.t.TempDir()
	src = strings.NewReplacer("DIR", w.dir, "OWN", fmt.Sprintf("owner = %q\n group = %q\n", u.Username, g.Name)).Replace(src)
	if err := os.WriteFile(filepath.Join(dir, "main.hcl"), []byte("variable \"s\" { sensitive = true }\nvariable \"p\" { default = \"\" }\n"+src), 0o600); err != nil {
		w.t.Fatal(err)
	}
	res, diags := config.Load(config.Options{Dirs: []string{dir}, Vars: w.vars, Facts: &facts.Facts{OS: facts.OS{ID: "ubuntu"}}, Registry: w.e.Registry})
	if diags.HasErrors() {
		w.t.Fatal(diags)
	}
	return res.Graph
}

func (w *watched) said(p *Plan, err error) {
	w.t.Helper()
	raw, jerr := json.Marshal(p)
	if jerr != nil {
		w.t.Fatal(jerr)
	}
	w.search(string(raw))
	if p != nil && p.Err() != nil {
		w.search(p.Err().Error())
	}
	if err != nil {
		w.search(err.Error())
	}
	w.search(strings.Join(w.event, "\n"))
}

func (w *watched) plan(what, src string) *Plan {
	w.t.Helper()
	w.what = what
	p, err := w.e.Plan(context.Background(), w.graph(src))
	w.said(p, err)
	if err != nil {
		w.t.Fatalf("%s: %v", what, err)
	}
	return p
}

func (w *watched) apply(what, src string) *Plan {
	w.t.Helper()
	w.what = what
	p, err := w.e.Apply(context.Background(), w.graph(src), nil)
	w.said(p, err)
	if err != nil {
		w.t.Fatalf("%s: %v", what, err)
	}
	return p
}

// every has a resource of each file type that is given a secret, and what is at
// its path before.
var every = map[string]struct {
	src    string
	before string
}{
	"file":             {src: "file \"x\" {\n path = \"DIR/f\"\n content = \"a\\nT=${var.s}\\nz\\n\"\n OWN}"},
	"file, only it":    {src: "file \"x\" {\n path = \"DIR/f\"\n content = var.s\n OWN}"},
	"file, base64":     {src: "file \"x\" {\n path = \"DIR/f\"\n content_base64 = \"${var.s == \"" + hunter + "\" ? \"aHVudGVyMi1TZWNyZXQ=\" : \"aHVudGVyMy9TZSBjcmV0\"}\"\n OWN}"},
	"file_line":        {src: "file_line \"x\" {\n path = \"DIR/f\"\n line = \"T=${var.s}\"\n regexp = \"^T=\"\n}", before: "a\nT=old\nz\n"},
	"file_line, by it": {src: "file_line \"x\" {\n path = \"DIR/f\"\n line = \"T=${var.s}\"\n}", before: "a\nz\n"},
	"file_block":       {src: "file_block \"x\" {\n path = \"DIR/f\"\n content = \"T=${var.s}\\n\"\n marker = \"# {mark} m\"\n}", before: "a\nz\n"},
	"file_replace":     {src: "file_replace \"x\" {\n path = \"DIR/f\"\n regexp = \"^T=.*$\"\n replacement = \"T=${var.s}\"\n}", before: "a\nT=old\nz\n"},
	"symlink":          {src: "symlink \"x\" {\n path = \"DIR/f\"\n target = \"/none/${var.s}\"\n}"},
	"a plain type":     {src: "fake_note \"x\" {\n name = \"DIR/f\"\n text = var.s\n env = { A = \"b ${var.s}\" }\n}"},
	"its name":         {src: "fake_note \"x\" {\n name = \"DIR/${var.s == \"" + hunter + "\" ? \"" + hunter + "\" : \"other\"}\"\n}"},
}

// A secret is in nothing that a run says, from the first plan to the removal.
func TestSensitiveLife(t *testing.T) {
	for name, c := range every {
		t.Run(name, func(t *testing.T) {
			w := watch(t)
			file := filepath.Join(w.dir, "f")
			if c.before != "" {
				if err := os.WriteFile(file, []byte(c.before), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			src, plain := c.src, strings.ReplaceAll(c.src, "var.s", "var.p")
			remove := "\nremoved {\n from = " + strings.Fields(src)[0] + ".x\n on_remove = \"delete\"\n}\n"

			if p := w.plan("first plan", src); p.Empty() {
				t.Error("nothing to do")
			}
			w.apply("first apply", src)
			if p := w.plan("second plan", src); !p.Done() {
				raw, _ := json.Marshal(p)
				t.Errorf("not done: %s", raw)
			}
			// Someone writes another secret there, and takes ours away.
			if fi, err := os.Lstat(file); err == nil && fi.Mode().IsRegular() {
				was, _ := os.ReadFile(file)
				os.WriteFile(file, []byte(strings.ReplaceAll(string(was), hunter, hunter3)), 0o600)
				w.vars["p"] = hunter3
				w.plan("drift", src)
				os.WriteFile(file, was, 0o600)
			}
			w.vars = map[string]string{"s": hunter3, "p": "none"}
			w.plan("another secret", src)
			// It is no secret any more, with a new value: the old one is.
			w.vars = map[string]string{"s": "none", "p": "changed"}
			w.plan("not sensitive any more", plain)
			w.vars["p"] = hunter // the config says now that it is none, but not until it is applied
			w.plan("not sensitive any more, the same", plain)
			w.vars = map[string]string{"s": hunter3}
			w.apply("apply another secret", src)
			w.plan("removal", remove)
			w.apply("apply the removal", remove)
			if p := w.plan("last plan", ""); !p.Done() {
				t.Errorf("not done: %+v", p)
			}
		})
	}
}

// Another resource that edits a file with a secret in it shows no line of it.
func TestSensitiveFileOfOthers(t *testing.T) {
	const line = "\nfile_line \"y\" {\n path = \"DIR/f\"\n line = \"z=2\"\n regexp = \"^z\"\n depends_on = [%s]\n}"
	for name, src := range map[string]string{
		"file_line":    every["file_line"].src + fmt.Sprintf(line, "file_line.x"),
		"file_block":   every["file_block"].src + fmt.Sprintf(line, "file_block.x"),
		"file_replace": every["file_replace"].src + fmt.Sprintf(line, "file_replace.x"),
	} {
		w := watch(t)
		if err := os.WriteFile(filepath.Join(w.dir, "f"), []byte("a\nT="+hunter+"\nz=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p := w.plan(name, src)
		i := slices.IndexFunc(p.Changes, func(c Change) bool { return c.Address == "file_line.y" })
		if i < 0 || !p.Changes[i].Sensitive || p.Changes[i].TextDiff != "" {
			t.Errorf("%s: %+v", name, p.Changes)
		}
	}
}

// What a type logs, and says when it fails, has no secret; the rest is there.
func TestSensitiveInErrorsAndEvents(t *testing.T) {
	const src = "fake_note \"x\" {\n name = \"DIR/f\"\n text = \"curl -H 'token: ${var.s}' x\"\n env = { A = upper(var.s), B = \"plain\" }\n fail = true\n}"
	w := watch(t)
	w.what = "a failed apply"
	_, err := w.e.Apply(context.Background(), w.graph(src), nil)
	w.said(nil, err)
	if err == nil || !strings.Contains(err.Error(), "wrote (sensitive)") || !strings.Contains(err.Error(), "B:plain") {
		t.Errorf("err = %v", err)
	}
	if log := strings.Join(w.event, "\n"); !strings.Contains(log, "writing (sensitive)") || !strings.Contains(log, "B:plain") {
		t.Errorf("events: %s", log)
	}
	// A type can quote a part of what it was given.
	g := w.graph("")
	g.Resources = []graph.Resource{{Type: "fake_note", Name: "x", Spec: json.RawMessage(`{"name":"/x","refuse":"` + hunter + `"}`), Sensitive: []string{"refuse"}}}
	w.what = "a spec that is refused"
	_, err = w.e.Plan(context.Background(), g)
	w.said(nil, err)
	if err == nil || !strings.Contains(err.Error(), "sensitive here: refuse") {
		t.Errorf("err = %v", err)
	}
	if _, err = w.e.Import(context.Background(), g, graph.Import{To: "fake_note.x"}); err == nil || strings.Contains(err.Error(), "hunter") {
		t.Errorf("import: %v", err)
	}
}

// What tend or a tool makes of a secret before it says it is hidden as well.
func TestSensitiveInOtherForms(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	const quoted = "'${replace(var.s, \"'\", \"'\\\\''\")}'"
	fails := func(command string) string {
		return "exec \"x\" {\n command = " + command + "\n creates = \"/none/x\"\n user = \"" + u.Username + "\"\n env = { J = jsonencode({ p = var.s }) }\n irreversible = true\n}"
	}
	for name, c := range map[string]struct {
		s, src string
		not    []string // in anything that is said
		want   string   // in the error
	}{
		"quoted for a shell": {"hun'ter2", fails(`"echo login ` + quoted + `; exit 1"`), []string{"hun'ter2"}, "exit status 1 (output hidden)"},
		"changed and back":   {"hunter2-Secret", fails(`"echo ${replace(var.s, "-", "_")} | tr _ -; exit 1"`), []string{"hunter2"}, "exit status 1 (output hidden)"},
		"a file and a part":  {"A=1\nDB_PASSWORD=hunter2\nAPI_KEY=sk-live-1234\n", fails(`"printf %s '${var.s}' | grep -n .; echo '${split("=", split("\n", var.s)[1])[1]}' >&2; exit 1"`), []string{"hunter2", "sk-live"}, "exit status 1 (output hidden)"},
		"a parent":           {"hunter2/sub/deep", "file \"x\" {\n path = \"DIR/${var.s}/f\"\n content = \"\"\n OWN}", []string{"hunter2"}, "the parent directory of (sensitive) does not exist"},
		"a name in a form of the type": {"Hunter2.Example", "hosts_entry \"a\" {\n address = \"10.0.0.1\"\n names = [var.s]\n}\nhosts_entry \"b\" {\n address = \"10.0.0.2\"\n names = [var.s]\n}",
			[]string{"hunter2", "Hunter2"}, "both manage"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := watch(t)
			w.vars["s"], w.what = c.s, name
			_, err := w.e.Apply(context.Background(), w.graph(c.src), nil)
			w.said(nil, err)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			said := err.Error() + strings.Join(w.event, "\n")
			for _, not := range c.not {
				if strings.Contains(said, not) {
					t.Errorf("shows %q: %s", not, said)
				}
			}
		})
	}
	// It is refused before anything runs, without the part that is wrong.
	w := watch(t)
	g := w.graph("")
	g.Resources = []graph.Resource{{Type: "download", Name: "x", Spec: json.RawMessage(`{"path":"/x","url":"http://u:hunter2/x#y@h/"}`), Sensitive: []string{"url"}}}
	if _, err := w.e.Plan(context.Background(), g); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a URL that is wrong: %v", err)
	}
}

// Who marks a secret and changes it in one go does not see the old one.
func TestSensitiveFromNowOn(t *testing.T) {
	for name, src := range map[string]string{
		"the name": "fake_note \"x\" {\n name = \"DIR/${var.s}\"\n text = \"\"\n}",
		"a text":   "fake_note \"x\" {\n name = \"DIR/f\"\n text = \"t ${var.s}\"\n}",
		"a file":   every["file"].src,
	} {
		w := watch(t)
		w.vars["p"] = hunter
		if _, err := w.e.Apply(context.Background(), w.graph(strings.ReplaceAll(src, "var.s", "var.p")), nil); err != nil {
			t.Fatal(err)
		}
		w.event, w.vars = nil, map[string]string{"s": "hunter3-Secret"}
		if p := w.plan(name, src); len(p.Changes) != 1 {
			t.Errorf("%s: %+v", name, p)
		}
		w.apply(name, src)
	}
}

// What to decide about an adopted resource is asked without its secret name.
func TestSensitiveInProblems(t *testing.T) {
	w := watch(t)
	name := filepath.Join(w.dir, hunter)
	if err := os.WriteFile(name, []byte(`{"text":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	w.apply("adopt", "fake_note \"x\" {\n name = \"DIR/${var.s}\"\n}")
	p := w.plan("remove", "")
	if len(p.Problems) != 1 || !strings.Contains(p.Problems[0].Message, "(sensitive) was on the host before") {
		t.Errorf("%+v", p.Problems)
	}
}

// An exec shows its secret not in its label, and nothing of what its command
// prints, on either stream. Neither does the validate of a file.
func TestSensitiveCommands(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	const fails = `"echo out ${var.s}; echo err $T >&2; printf %s '${var.s}' >&2; exit 3"`
	for name, c := range map[string]struct{ src, id string }{
		"unless":   {`command = ` + fails + "\nunless = \"test -e '/none/${var.s}'\"\nenv = { T = \"plain\" }", "unless (sensitive)"},
		"creates":  {`command = ` + fails + "\ncreates = \"/none/${var.s}\"\nenv = { T = \"plain\" }", "creates (sensitive)"},
		"command":  {`command = ` + fails + "\ncreates = \"/none/x\"\nenv = { T = \"plain\" }", "creates /none/x"},
		"env":      {"command = \"echo out $T; echo err $T >&2; exit 3\"\ncreates = \"/none/x\"\nenv = { T = var.s }", "creates /none/x"},
		"a script": {"command = \"#!/bin/sh\\necho out ${var.s}\\necho err $T >&2\\nexit 3\\n\"\ncreates = \"/none/x\"\nenv = { T = var.s }", "creates /none/x"},
	} {
		w := watch(t)
		src := "exec \"x\" {\n" + c.src + "\nuser = \"" + u.Username + "\"\nirreversible = true\n}"
		if p := w.plan(name, src); p.Changes[0].ID != c.id {
			t.Errorf("%s: its ID is %q, want %q", name, p.Changes[0].ID, c.id)
		}
		_, err := w.e.Apply(context.Background(), w.graph(src), nil)
		w.said(nil, err)
		if err == nil || !strings.Contains(err.Error(), "exec.x: ") || !strings.Contains(err.Error(), ": exit status 3 (output hidden)\n") {
			t.Errorf("%s: %v", name, err)
		}
	}
	w := watch(t)
	w.what = "validate"
	_, err = w.e.Apply(context.Background(), w.graph("file \"x\" {\npath = \"DIR/f\"\ncontent = \"T=${var.s}\"\nvalidate = \"cat %s; echo ${var.s} >&2; false\"\nOWN}"), nil)
	if w.said(nil, err); err == nil || !strings.Contains(err.Error(), "f: exit status 1 (output hidden)") {
		t.Errorf("validate: %v", err)
	}
}

// An approved plan is one for its secret: with another one, the host does not
// produce it.
func TestSensitiveApproval(t *testing.T) {
	for name, c := range every {
		w := watch(t)
		if c.before != "" {
			os.WriteFile(filepath.Join(w.dir, "f"), []byte(c.before), 0o600)
		}
		raw, err := json.Marshal(w.plan(name, c.src))
		if err != nil {
			t.Fatal(err)
		}
		var saved Plan
		if err := json.Unmarshal(raw, &saved); err != nil {
			t.Fatal(err)
		}
		w.vars["s"] = hunter3
		p, err := w.e.Apply(context.Background(), w.graph(c.src), &saved)
		w.said(p, err)
		if !errors.Is(err, ErrPlanChanged) {
			t.Errorf("%s: err = %v", name, err)
		}
		w.vars["s"] = hunter
		if _, err := w.e.Apply(context.Background(), w.graph(c.src), &saved); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// With Reveal there is a second plan with what the first one hides.
func TestReveal(t *testing.T) {
	for name, c := range every {
		w := watch(t)
		w.e.Reveal = true
		if c.before != "" {
			os.WriteFile(filepath.Join(w.dir, "f"), []byte(c.before), 0o600)
		}
		p := w.plan(name, c.src)
		if raw, _ := json.Marshal(p.Clear); !strings.Contains(string(raw), hunter) || strings.Contains(string(raw), "hmac:") {
			t.Errorf("%s: %s", name, raw)
		}
	}
	// The same for a file that only has the flag.
	w := watch(t)
	w.e.Reveal = true
	p := w.plan("flag", "file \"x\" {\n path = \"DIR/f\"\n content = \"text\"\n sensitive = true\n OWN}")
	if ch, clear := p.Changes[0], p.Clear.Changes[0]; !ch.Sensitive || ch.TextDiff != "" || clear.Sensitive || !strings.Contains(clear.TextDiff, "+text") {
		t.Errorf("%+v, clear %+v", ch, clear)
	}
	w.e.Reveal = false
	if p := w.plan("without", ""); p.Clear != nil {
		t.Error("Clear without Reveal")
	}
}

// What is not sensitive in a resource that has a secret still shows.
func TestSensitiveHidesNoMore(t *testing.T) {
	w := watch(t)
	p := w.plan("a note", "fake_note \"x\" {\n name = \"DIR/f\"\n text = \"plain\"\n env = { A = var.s }\n port = 80\n}\nfake_note \"y\" {\n name = \"DIR/g\"\n text = \"other\"\n}")
	got := map[string]any{}
	for _, d := range p.Changes[0].Diff {
		got[d.Attr] = d.New
	}
	if p.Changes[0].ID != w.dir+"/f" || got["text"] != "plain" || got["port"] != float64(80) || got["count"] != float64(1) {
		t.Errorf("%+v", p.Changes[0])
	}
	for _, attr := range []string{"env", "lines"} {
		if s, _ := got[attr].(string); !strings.HasPrefix(s, "hmac:") {
			t.Errorf("%s shows %v", attr, got[attr])
		}
	}
	if raw, _ := json.Marshal(p.Changes[1]); !strings.Contains(string(raw), `["OTHER"]`) {
		t.Errorf("%s", raw)
	}
}

// The type of a provider, with a sensitive value in an attribute that the
// provider does not mark. Its record has that in clear, as every record, and
// the digest of its own secret.
func TestSensitiveInProvider(t *testing.T) {
	providersWork(t)
	bin, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	w := watch(t)
	const src = "fake_note \"x\" {\n name = \"DIR/f\"\n text = \"T=${var.s}\"\n key = var.s\n}"
	graphs := map[string]*graph.Graph{}
	for _, s := range []string{hunter, hunter3} {
		w.vars["s"] = s
		graphs[s] = w.graph(src)
	}
	delete(w.e.Registry, "fake_note")
	w.e.Providers = []provider.Binary{{Name: "fake", SHA256: provider.Sum(bin), Path: os.Args[0]}}
	for _, what := range []string{hunter, hunter3} {
		w.what = what
		p, err := w.e.Plan(context.Background(), graphs[what])
		if w.said(p, err); err != nil || len(p.Changes) != 1 {
			t.Fatalf("%+v, %v", p, err)
		}
		p, err = w.e.Apply(context.Background(), graphs[what], p)
		if w.said(p, err); err != nil {
			t.Fatal(err)
		}
	}
	st, err := w.e.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	rec := st.Resources["fake_note.x"]
	if !slices.Equal(rec.Sensitive, []string{"key", "text"}) || !slices.Equal(rec.Secrets, []string{hunter3}) || !strings.Contains(string(rec.Spec), `"key": "hmac:`) {
		t.Errorf("%+v, spec %s", rec, rec.Spec)
	}
}

// keyFile is a sensitive text of several lines, some of which say nothing.
const keyFile = "[global]\nprocess-max=4\npin=12\nkey=" + hunter + "\n"

func (w *watched) write(content string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.dir, "f"), []byte(content), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// A file that has an ordinary line of a sensitive text shows its diff, and so do
// an attribute and an ID.
func TestSensitiveLineHidesNoFile(t *testing.T) {
	w := watch(t)
	w.vars["s"] = keyFile
	const src = `
file "key" {
  path    = "DIR/key"
  content = var.s
  OWN
}
file "conf" {
  path    = "DIR/conf"
  content = "[global]\nprocess-max=4\nbucket=%s\n"
  OWN
}
fake_note "x" {
  name = "DIR/note"
  text = "[global] %s"
}
file_line "x" {
  path = "DIR/f"
  line = "[global] # %s"
}
`
	w.write("")
	w.apply("first", fmt.Sprintf(src, "one", "one", "one"))
	p := w.plan("another bucket", fmt.Sprintf(src, "two", "two", "two"))
	raw, _ := json.Marshal(p)
	for _, want := range []string{` [global]\n process-max=4\n-bucket=one\n+bucket=two\n`, `"old":"[global] one","new":"[global] two"`, `/f: \"[global] # two\"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the plan has no %s: %s", want, raw)
		}
	}
	if strings.Contains(string(raw), "hmac:") {
		t.Errorf("the plan hides something: %s", raw)
	}
}

// change returns the change of the resource at addr.
func change(t *testing.T, p *Plan, addr string) Change {
	t.Helper()
	i := slices.IndexFunc(p.Changes, func(c Change) bool { return c.Address == addr })
	if i < 0 {
		t.Fatalf("%s does not change: %+v", addr, p.Changes)
	}
	return p.Changes[i]
}

// A file that something else wrote with a sensitive text of several lines, such as
// an exec that got it in env, has no mark. A diff has only some of its lines, and
// after an edit the file does too: then only what the config has in clear shows.
func TestSensitiveLinesOnTheHost(t *testing.T) {
	const (
		held = "fake_note \"x\" {\n name = \"DIR/note\"\n env = { K = var.s }\n}\n"
		port = held + "file_line \"port\" {\n path = \"DIR/f\"\n regexp = \"^port=\"\n line = \"port=2\"\n}"
	)
	w := watch(t)
	w.vars["s"] = keyFile
	var p *Plan
	var ch Change
	for what, content := range map[string]string{"the whole text": keyFile, "without a line": strings.TrimPrefix(keyFile, "[global]\n")} {
		w.write(content + "port=1\n")
		p = w.plan(what, port)
		ch = change(t, p, "file_line.port")
		if want := " (sensitive)\n (sensitive)\n (sensitive)\n-(sensitive)\n+port=2\n"; ch.Sensitive || !strings.HasSuffix(ch.TextDiff, want) || ch.Hidden == "" {
			t.Errorf("%s: %+v", what, ch)
		}
	}
	// A saved plan is that of the same host.
	w.write("process-max=4\npin=12\nkey=" + hunter + "\nport=1\n")
	p = w.plan("to save", port)
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var saved Plan
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	w.write("process-max=5\npin=12\nkey=" + hunter + "\nport=1\n")
	if _, err := w.e.Apply(context.Background(), w.graph(port), &saved); !errors.Is(err, ErrPlanChanged) {
		t.Errorf("another line on the host: %v", err)
	}
	w.write("process-max=4\npin=12\nkey=" + hunter + "\nport=1\n")
	if _, err := w.e.Apply(context.Background(), w.graph(port), &saved); err != nil {
		t.Errorf("the saved plan: %v", err)
	}

	// The line itself, as a file_line observes it, copies it and has it in its ID.
	w.write("process-max=4\nkey=" + hunter + "\n")
	p = w.plan("the line replaced", held+"file_line \"key\" {\n path = \"DIR/f\"\n regexp = \"^key=\"\n line = \"key=none\"\n}")
	ch = change(t, p, "file_line.key")
	if old, _ := ch.Diff[0].Old.(string); !strings.HasPrefix(old, "hmac:") || !strings.HasSuffix(ch.TextDiff, "-(sensitive)\n+key=none\n") {
		t.Errorf("the line replaced: %+v", ch)
	}
	p = w.plan("the line copied", held+"file_replace \"key\" {\n path = \"DIR/f\"\n regexp = \"(?m)^(key=.*)$\"\n replacement = \"# $1\"\n}")
	if ch = change(t, p, "file_replace.key"); !strings.HasSuffix(ch.TextDiff, "-(sensitive)\n+(sensitive)\n") {
		t.Errorf("the line copied: %+v", ch)
	}
}

// A file on the host can have a line of a sensitive text as it is, and the secret
// beside it in another way, such as in quotes or since changed by hand. The plan
// that takes the file over shows only what the config has in clear.
func TestSensitiveLineBesideAnother(t *testing.T) {
	const src = `
file "key" {
  path    = "DIR/key"
  content = var.s
  OWN
}
file "env" {
  path    = "DIR/f"
  content = "[global]\nuser=app\nport=2\n"
  OWN
}`
	w := watch(t)
	w.vars["s"] = "[global]\nuser=somebody\npw=" + hunter + "\n"
	w.write("[global]\nuser=somebody\npw: 'Secret-by-hand'\nport=1\n")
	ch := change(t, w.plan("taken over", src), "file.env")
	if want := " [global]\n-(sensitive)\n-(sensitive)\n-(sensitive)\n+user=app\n+port=2\n"; ch.Sensitive || !strings.HasSuffix(ch.TextDiff, want) {
		t.Errorf("%+v", ch)
	}
}

// A config that has the whole of a sensitive text in clear too, read a second time
// without the mark, does not make its lines ordinary: a diff can have three of them.
func TestSensitiveTextInClearToo(t *testing.T) {
	const key = "-----BEGIN KEY-----\n" + hunter + "\n" + hunter + "+2\n" + hunter + "+3\n" + hunter + "+4\n"
	const src = "file \"key\" {\n path = \"DIR/key\"\n content = var.s\n OWN\n}\nfile \"f\" {\n path = \"DIR/f\"\n content = \"%s\\n${file(\"DIR/clear\")}\"\n OWN\n}"
	w := watch(t)
	w.vars["s"] = key
	if err := os.WriteFile(filepath.Join(w.dir, "clear"), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	w.apply("first", fmt.Sprintf(src, "# one"))
	w.plan("another first line", fmt.Sprintf(src, "# two"))
}

// The line of a key that was in the config in clear is not shown by the plan that
// moves the key to a sensitive value of another resource.
func TestSensitiveLineOutOfTheConfig(t *testing.T) {
	w := watch(t)
	w.write("a\n")
	if _, err := w.e.Apply(context.Background(), w.graph("file_line \"x\" {\n path = \"DIR/f\"\n line = \"key="+hunter+"\"\n}"), nil); err != nil {
		t.Fatal(err)
	}
	w.event, w.vars["s"] = nil, keyFile
	const src = "file \"key\" {\n path = \"DIR/key\"\n content = var.s\n OWN\n}\n"
	if ch := change(t, w.plan("moved", src), "file_line.x"); !strings.HasSuffix(ch.ID, `/f: "(sensitive)"`) {
		t.Errorf("its ID is %q", ch.ID)
	}
	w.apply("moved", src)
}

// A resource that writes one line of a key, or a text made around the key, is
// hidden by the mark, also when somebody changed the file.
func TestSensitiveLineOfAKey(t *testing.T) {
	const line = `split("\n", var.s)[3]`
	for name, src := range map[string]string{
		"file_line":  "file_line \"x\" {\n path = \"DIR/f\"\n line = " + line + "\n}",
		"file_block": "file_block \"x\" {\n path = \"DIR/f\"\n content = \"${" + line + "}\\n\"\n marker = \"# {mark} m\"\n}",
		"file":       "file \"x\" {\n path = \"DIR/f\"\n content = \"a\\n${" + line + "}\\n\"\n OWN\n}",
		"a template": "file \"x\" {\n path = \"DIR/f\"\n content = \"# made\\n%{ for l in split(\"\\n\", var.s) }${l}\\n%{ endfor }\"\n OWN\n}",
		"indented":   "file \"x\" {\n path = \"DIR/f\"\n content = \"a:\\n  ${indent(2, var.s)}\"\n OWN\n}",
	} {
		w := watch(t)
		w.vars["s"] = keyFile
		w.write("[global]\nkey=old\n")
		if ch := change(t, w.plan(name, src), strings.Fields(src)[0]+".x"); !ch.Sensitive || ch.TextDiff != "" {
			t.Errorf("%s: %+v", name, ch)
		}
		w.apply(name, src)
		w.write("process-max=4\nkey=" + hunter + "\nby hand\n")
		w.plan(name+", by hand", src)
		w.plan(name+", removed", "")
		// Another resource takes the file, without a secret.
		w.plan(name+", another", "file \"y\" {\n path = \"DIR/f\"\n content = \"[global]\\n\"\n OWN\n}\nremoved {\n from = "+strings.Fields(src)[0]+".x\n on_remove = \"forget\"\n}")
	}
}
