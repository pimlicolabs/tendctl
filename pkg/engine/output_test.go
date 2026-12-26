package engine

import (
	"context"
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

const hiddenOutput = " (output hidden)\nThe output is hidden, because the resource holds a sensitive value: on a terminal, tend plan and tend apply show it with --show-sensitive"

// failing is an exec that fails with what command prints, for who runs the test.
func failing(t *testing.T, command, more string) string {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	return "exec \"x\" {\n command = <<-EOT\n" + command + "\nexit 3\nEOT\n creates = \"/none/x\"\n user = \"" + u.Username + "\"\n irreversible = true\n" + more + "\n}\n"
}

// Programs print a secret in spellings of their own: as git has the user of a
// URL, curl its path, apt the name of a file, ssh a host and a key, and a script
// what it reads out of a file. None is in what a run says.
func TestProgramsSpellSecrets(t *testing.T) {
	const given = "env = { S = var.s }"
	for name, c := range map[string]struct{ secret, command, env, not, want string }{
		"git's user":  {"https://ghp_16CharsOrMoreTok3n@127.0.0.1:1/o/r.git", `u=$${S#https://}; echo "fatal: could not read Password for 'https://$${u%%@*}@127.0.0.1'"`, given, "ghp_", hiddenOutput},
		"a short one": {"https://tok3n@127.0.0.1:1/o/r.git", `u=$${S#https://}; echo "no password for $${u%%@*}"`, given, "tok3n", hiddenOutput},
		"curl's path": {"https://127.0.0.1:1/hookPath/Secret55/x?a=b", `u=$${S#https://*/}; echo "404 for /$${u%%[?]*}" >&2`, given, "Secret55", hiddenOutput},
		"apt's file":  {"http://127.0.0.1:8099/hookPathSecret55/apt", `echo "$${S#http://}_dists_stable_InRelease" | tr / _`, given, "Secret55", hiddenOutput},
		"ssh's host":  {"Secret-Host.Example", `echo "connect to host $S" | tr A-Z a-z`, given, "secret-host", hiddenOutput},
		"ssh's key":   {"~/.ssh/deploy-secret", `echo "no such identity: /root$${S#?}"`, given, "deploy-secret", hiddenOutput},
		"reversed":    {"hunter2-Secret", `echo $S | rev`, given, "terceS", hiddenOutput},
		// Not given to the exec: the texts are taken out of what it prints.
		"a value of .env":        {"PORT=1\nTOKEN=dotEnvSecretTok3n\n", `. DIR/env; echo "bad token $TOKEN for port $PORT"`, "", "dotEnvSecretTok3n", "bad token (sensitive) for port 1"},
		"git's user, elsewhere":  {"https://ghp_16CharsOrMoreTok3n@127.0.0.1:1/o/r.git", `u=$(cut -d/ -f3 DIR/env); echo "bad user $${u%%@*}"`, "", "ghp_", "bad user (sensitive)"},
		"curl's path, elsewhere": {"https://127.0.0.1:1/hookPath/Secret55", `echo "404 for /$(cut -d/ -f4- DIR/env)"`, "", "Secret55", "404 for (sensitive)"},
		"apt's file, elsewhere":  {"http://127.0.0.1:8099/hook_PathSecret55/apt/", `echo "partial/$(cut -d/ -f3- DIR/env | sed s/_/%5f/ | tr / _)dists"`, "", "Secret55", "partial/(sensitive)_dists"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := watch(t)
			w.what, w.vars["s"] = name, c.secret
			src := "file \"env\" {\n path = \"DIR/env\"\n content = var.s\n OWN}\n" + failing(t, c.command, c.env+"\ndepends_on = [file.env]")
			_, err := w.e.Apply(context.Background(), w.graph(src), nil)
			if err == nil || !strings.HasPrefix(err.Error(), "exec.x: sh: exit status 3") || !strings.HasSuffix(err.Error(), c.want) {
				t.Errorf("err = %v\nwant ... %s", err, c.want)
			}
			if said := err.Error() + strings.Join(w.event, "\n"); strings.Contains(strings.ToLower(said), strings.ToLower(c.not)) {
				t.Errorf("shows %q: %s", c.not, said)
			}
		})
	}
}

// What a command prints is hidden for a removal too, by what its record says, and
// for a resource that the config does not mark any more. Of a resource without a
// sensitive value it is shown.
func TestOutputHiddenByRecord(t *testing.T) {
	w := watch(t)
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	src := "exec \"x\" {\n command = \"touch DIR/made\"\n creates = \"DIR/made\"\n undo = \"echo gone $S | rev; exit 3\"\n user = \"" + u.Username + "\"\n env = { S = var.s }\n}"
	w.apply("made", src)
	for what, src := range map[string]string{"removed": "", "not marked any more, and run again": strings.NewReplacer("touch DIR/made", "echo gone $S | rev; exit 3", "DIR/made", "DIR/other", "var.s", `"plain"`).Replace(src)} {
		w.what = what
		_, err := w.e.Apply(context.Background(), w.graph(src), nil)
		if err == nil || !strings.HasSuffix(err.Error(), "sh: exit status 3"+hiddenOutput) || strings.Contains(err.Error(), "enog") {
			t.Errorf("%s: %v", what, err)
		}
	}
	w = watch(t)
	if _, err := w.e.Apply(context.Background(), w.graph(failing(t, "echo plain", "")), nil); err == nil || !strings.HasSuffix(err.Error(), "exit status 3\nplain") {
		t.Errorf("without a sensitive value: %v", err)
	}
	// Nothing is hidden of a command that prints nothing.
	if _, err := w.e.Apply(context.Background(), w.graph(failing(t, "true", "env = { S = var.s }")), nil); err == nil || !strings.HasSuffix(err.Error(), "exit status 3") {
		t.Errorf("without output: %v", err)
	}
}

// With Reveal errors and events have everything. The plan does not differ from
// one without it, and neither does the state.
func TestRevealShowsOutput(t *testing.T) {
	const src = "fake_note \"y\" {\n name = \"DIR/y\"\n text = var.s\n}\n"
	w := watch(t)
	hidden := w.plan("hidden", src)
	fails := failing(t, `echo "out $S"; echo $S | rev >&2`, "env = { S = var.s }\ndepends_on = [fake_note.y]")
	w.e.Reveal = true
	p, err := w.e.Apply(context.Background(), w.graph(src), hidden)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(p); strings.Contains(string(raw), hunter) {
		t.Errorf("the plan has it: %s", raw)
	}
	_, err = w.e.Apply(context.Background(), w.graph(src+fails), nil)
	if err == nil || !strings.HasSuffix(err.Error(), "sh: exit status 3\nout "+hunter+"\nterceS-2retnuh") {
		t.Errorf("err = %v", err)
	}
	if log := strings.Join(w.event, "\n"); !strings.Contains(log, "writing "+hunter) {
		t.Errorf("events: %s", log)
	}
}

// The output of a provider's command, and of a provider that dies, is hidden
// when the resource has a secret of the provider's type or a sensitive value.
func TestProviderOutputHidden(t *testing.T) {
	providersWork(t)
	bin, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		attrs, want string
		reveal      bool
	}{
		"its own secret":    {"key = var.p\n run = \"echo $KEY | rev; exit 3\"", "fake_note.x: sh: exit status 3" + hiddenOutput, false},
		"a sensitive value": {"text = var.s\n run = \"echo $TEXT | rev; exit 3\"", "fake_note.x: sh: exit status 3" + hiddenOutput, false},
		"none":              {"text = \"plain\"\n run = \"echo $TEXT | rev; exit 3\"", "fake_note.x: sh: exit status 3\nnialp", false},
		"revealed":          {"text = var.s\n run = \"echo $TEXT | rev; exit 3\"", "fake_note.x: sh: exit status 3\nterceS-2retnuh", true},
		"dies":              {"key = var.p\n run = \"die\"", "fake_note.x: the provider ended without an answer" + hiddenOutput, false},
		"dies with none":    {"text = \"plain\"\n run = \"die\"", "fake_note.x: the provider ended without an answer\npanic at PLAIN", false},
		"dies, revealed":    {"text = var.s\n run = \"die\"", "fake_note.x: the provider ended without an answer\npanic at HUNTER2-SECRET", true},
	} {
		// One at a time: a program that is being written cannot start when another
		// process was forked meanwhile.
		t.Run(name, func(t *testing.T) {
			w := watch(t)
			w.vars["p"] = "pr0vider-secret"
			g := w.graph("fake_note \"x\" {\n name = \"DIR/f\"\n " + c.attrs + "\n}")
			delete(w.e.Registry, "fake_note")
			w.e.Providers, w.e.Reveal = []provider.Binary{{Name: "fake", SHA256: provider.Sum(bin), Path: os.Args[0]}}, c.reveal
			if _, err := w.e.Apply(context.Background(), g, nil); err == nil || err.Error() != c.want {
				t.Errorf("err = %v\nwant %s", err, c.want)
			}
		})
	}
}

// The same of a type of macOS, whose programs are not the ones of a command.
func TestMacOSDefaultOutputHidden(t *testing.T) {
	bin := t.TempDir()
	for name, script := range map[string]string{
		// It prints the value in capitals.
		"defaults": `case $1 in export) echo '<plist version="1.0"><dict/></plist>' ;; *) echo cannot write "` + strings.ToUpper(hunter) + `"; exit 1 ;; esac`,
		"plutil":   "cat",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{
		"var.s":             hiddenOutput,
		"{ token = var.s }": hiddenOutput,
		`"plain"`:           "\ncannot write " + strings.ToUpper(hunter),
	} {
		w := watch(t)
		src := "macos_default \"x\" {\n domain = \"dev.tend.unit\"\n key = \"k\"\n value = " + value + "\n user = \"" + u.Username + "\"\n}"
		_, err := w.e.Apply(context.Background(), w.graph(src), nil)
		if err == nil || err.Error() != "macos_default.x: defaults: exit status 1"+want {
			t.Errorf("%s: %v", value, err)
		}
	}
}

// nosySpec is that of a fake resource.Surveyor, whose Survey runs a command.
type nosySpec struct {
	Word string `hcl:"word" json:"word" doc:"What the command prints reversed."`
	Exit string `hcl:"exit" json:"exit" doc:"How it ends."`
}

type nosyImpl struct{}

func (nosyImpl) Systems() []string                                         { return everySystem }
func (nosyImpl) ID(*nosySpec) string                                       { return "nosy" }
func (nosyImpl) Setting(*resource.Ctx, *nosySpec) bool                     { return true }
func (nosyImpl) Desired(*resource.Ctx, *nosySpec) (o struct{}, err error)  { return o, nil }
func (nosyImpl) Update(*resource.Ctx, *nosySpec, struct{}, struct{}) error { return nil }
func (nosyImpl) Delete(*resource.Ctx, *nosySpec, struct{}) error           { return nil }
func (nosyImpl) Read(*resource.Ctx, *nosySpec) (o struct{}, exists bool, err error) {
	return o, true, nil
}
func (nosyImpl) Create(*resource.Ctx, *nosySpec, *struct{}) (d struct{}, err error) { return d, nil }
func (nosyImpl) Survey(c *resource.Ctx, s *nosySpec) ([]string, error) {
	out, err := c.Exec("sh", "-c", "echo "+s.Word+" | rev; exit "+s.Exit)
	return []string{"it says " + c.Shown(strings.TrimSpace(out)) + " of " + s.Word}, err
}

// What a type looks for on the host is hidden as the rest, and so are the notes
// that it gives: with Reveal, only Clear has them.
func TestSurveyOutputHidden(t *testing.T) {
	for word, want := range map[string]struct{ fails, note string }{
		"var.s":   {hiddenOutput, "it says (output hidden) of (sensitive)"},
		`"plain"`: {"\nnialp", "it says nialp of plain"},
	} {
		w := watch(t)
		w.e.Registry["nosy"] = resource.Define[nosySpec, struct{}, struct{}]("nosy", "", false, nosyImpl{})
		src := "nosy \"x\" {\n word = " + word + "\n exit = \"EXIT\"\n}"
		if _, err := w.e.Plan(context.Background(), w.graph(strings.Replace(src, "EXIT", "3", 1))); err == nil || err.Error() != "nosy.x: read: sh: exit status 3"+want.fails {
			t.Errorf("%s: %v", word, err)
		}
		g := w.graph(strings.Replace(src, "EXIT", "0", 1))
		p, err := w.e.Plan(context.Background(), g)
		if err != nil {
			t.Fatal(err)
		}
		if p.Notes[0].Message != want.note {
			t.Errorf("%s: notes %+v", word, p.Notes)
		}
		if word != "var.s" {
			continue
		}
		w.e.Reveal = true
		if p, err = w.e.Plan(context.Background(), g); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(p.Notes[0].Message, hunter) || p.Clear.Notes[0].Message != "it says terceS-2retnuh of "+hunter {
			t.Errorf("revealed: notes %+v, in clear %+v", p.Notes, p.Clear.Notes)
		}
	}
}

// A type that reads a file which holds a sensitive value has it, though the
// config gives it only the path.
func TestOutputHiddenByFile(t *testing.T) {
	w := watch(t)
	w.what = "a unit's file"
	g := w.graph("file \"f\" {\n path = \"DIR/f\"\n content = var.s\n OWN}")
	pl := &graph.Graph{Resources: append(g.Resources, graph.Resource{Type: "fake_reader", Name: "x", DependsOn: []string{"file.f"}, Spec: json.RawMessage(`{"file":"` + filepath.Join(w.dir, "f") + `"}`)})}
	w.e.Registry["fake_reader"] = reader
	if _, err := w.e.Apply(context.Background(), pl, nil); err == nil || !strings.HasSuffix(err.Error(), "sh: exit status 3"+hiddenOutput) {
		t.Errorf("err = %v", err)
	}
}

// readerSpec is that of a fake type that reads a file of another resource.
type readerSpec struct {
	File string `hcl:"file" json:"file" doc:"The file."`
}

type readerImpl struct{}

var reader = resource.Define[readerSpec, struct{}, struct{}]("fake_reader", "Reads a file.", false, readerImpl{})

func (readerImpl) Systems() []string       { return everySystem }
func (readerImpl) ID(s *readerSpec) string { return s.File }
func (readerImpl) Needs(s *readerSpec) []resource.Need {
	return []resource.Need{{Type: "file", ID: s.File, What: "which writes the file"}}
}
func (readerImpl) Read(*resource.Ctx, *readerSpec) (o struct{}, exists bool, err error) {
	return o, false, nil
}
func (readerImpl) Desired(*resource.Ctx, *readerSpec) (o struct{}, err error) { return o, nil }
func (readerImpl) Create(c *resource.Ctx, s *readerSpec, _ *struct{}) (d struct{}, err error) {
	_, err = c.Exec("sh", "-c", "rev "+s.File+"; exit 3")
	return d, err
}
func (readerImpl) Update(*resource.Ctx, *readerSpec, struct{}, struct{}) error { return nil }
func (readerImpl) Delete(*resource.Ctx, *readerSpec, struct{}) error           { return nil }

// A provider writes what a resource gave it when it works on another one, too:
// here on the file of one, which another resource hides.
func TestProviderOutputHiddenLater(t *testing.T) {
	providersWork(t)
	bin, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	w := watch(t)
	g := w.graph("file \"f\" {\n path = \"DIR/f\"\n content = var.s\n OWN}\nfake_note \"a\" {\n name = \"DIR/a\"\n from = \"DIR/f\"\n run = \"spill\"\n depends_on = [file.f]\n}\nfake_note \"b\" {\n name = \"DIR/b\"\n text = \"plain\"\n run = \"die\"\n depends_on = [fake_note.a]\n}")
	delete(w.e.Registry, "fake_note")
	w.e.Providers = []provider.Binary{{Name: "fake", SHA256: provider.Sum(bin), Path: os.Args[0]}}
	if _, err := w.e.Apply(context.Background(), g, nil); err == nil || err.Error() != "fake_note.b: the provider ended without an answer"+hiddenOutput {
		t.Errorf("err = %v", err)
	}
}

// A provider that does not start is an error of its own.
func TestProviderDoesNotStart(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "p")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	w := watch(t)
	w.e.Providers = []provider.Binary{{Name: "fake", SHA256: provider.Sum([]byte("#!/bin/sh\nexit 3\n")), Path: bin}}
	if _, err := w.e.Plan(context.Background(), w.graph("")); err == nil || !strings.HasPrefix(err.Error(), "provider fake: ") {
		t.Errorf("err = %v", err)
	}
}
