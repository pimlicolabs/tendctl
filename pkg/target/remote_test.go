package target

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/agent"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
)

// shell is a transport whose host is this machine, with a home of its own,
// and commands of its own in home/bin.
type shell struct {
	home string
	// before sees each command before it runs.
	before func(command string)
}

// command puts a shell script in the host's PATH.
func (s *shell) command(t *testing.T, name, script string) {
	t.Helper()
	dir := filepath.Join(s.home, "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (s *shell) String() string { return "testhost" }

func (s *shell) Close() error { return nil }

func (s *shell) Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	if s.before != nil {
		s.before(command)
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Env = append(os.Environ(), "HOME="+s.home, "PATH="+s.home+"/bin:"+os.Getenv("PATH"))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.WaitDelay = outputDelay
	return cmd.Run()
}

// fakeRemote is a Remote whose agent is a shell script, and whose login user
// is root.
func fakeRemote(t *testing.T, script string) (*Remote, *shell) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agent")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &shell{home: t.TempDir()}
	s.command(t, "id", "echo 0")
	return &Remote{Transport: s, Binary: func(string, string) (string, error) { return bin, nil }}, s
}

// cached lists what tend left in its directory on the host.
func (s *shell) cached(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.home, ".cache/tend"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

var errStop = errors.New("stop now")

// TestAgentStopped ends the context of a run whose agent has started.
func TestAgentStopped(t *testing.T) {
	defer func(d time.Duration) { stopTimeout = d }(stopTimeout)
	stopTimeout = time.Second
	const start = `echo '{"event":{"kind":"start"}}'; `
	for _, tc := range []struct {
		name, script, want string
	}{
		{"says how far it came", start + `cat; echo '{"error":"the agent'"'"'s input ended: stopped before x","stopped":true}'`, "stop now: stopped before x"},
		{"was done by then", start + `cat; echo '{"plan":{"drift":[],"changes":[]}}'`, ""},
		{"failed by itself", start + `cat; echo '{"error":"x: no"}'`, "x: no"},
		{"does not answer", start + `exec sleep 60`, "stop now: testhost did not answer within 1s"},
		{"dies", start + `cat; echo gone >&2; exit 1`, "stop now: agent on testhost: gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s := fakeRemote(t, tc.script)
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			begin := time.Now()
			p, err := r.apply(ctx, func(engine.Event) { cancel(errStop) })
			if took := time.Since(begin); took > 10*time.Second {
				t.Errorf("took %s", took)
			}
			if tc.want == "" {
				if err != nil || p == nil {
					t.Fatalf("plan %v, err = %v", p, err)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) || errors.Is(err, errStop) != strings.HasPrefix(tc.want, "stop now") {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
			// Only the agent's binary stays, not the input.
			if got := s.cached(t); len(got) != 1 {
				t.Errorf("left on the host: %q", got)
			}
		})
	}
}

func (r *Remote) apply(ctx context.Context, onEvent func(engine.Event)) (*engine.Plan, error) {
	return r.Apply(ctx, &graph.Graph{}, nil, onEvent)
}

// TestAgentAnswerCounts: the final answer counts, however the client ends.
func TestAgentAnswerCounts(t *testing.T) {
	r, _ := fakeRemote(t, `echo '{"plan":{"drift":[],"changes":[]}}'; exit 1`)
	if p, err := r.apply(context.Background(), nil); err != nil || p == nil {
		t.Fatalf("plan %v, err = %v", p, err)
	}
	r, _ = fakeRemote(t, `echo broken >&2; exit 1`)
	if _, err := r.apply(context.Background(), nil); err == nil || err.Error() != "agent on testhost: broken" {
		t.Fatalf("err = %v", err)
	}
}

// TestStoppedBeforeTheAgent ends the context at each command that comes
// before the agent: nothing of the run stays on the host.
func TestStoppedBeforeTheAgent(t *testing.T) {
	for _, at := range []string{"uname", "cat > ${HOME}/.cache/tend/tend-"} {
		t.Run(at, func(t *testing.T) {
			r, s := fakeRemote(t, `echo '{"error":"the agent ran"}'`)
			ctx, cancel := context.WithCancelCause(context.Background())
			s.before = func(command string) {
				if strings.Contains(command, at) {
					cancel(errStop)
				}
			}
			_, err := r.apply(ctx, nil)
			if !errors.Is(err, errStop) || !strings.HasSuffix(err.Error(), "stop now: nothing was changed") {
				t.Fatalf("err = %v", err)
			}
			for _, name := range s.cached(t) {
				if strings.Contains(name, "input") || strings.Count(name, ".") > 0 {
					t.Errorf("%s stays on the host", name)
				}
			}
		})
	}
}

// factsAgent is an agent that knows its facts, and plans nothing. It keeps
// the line with its input in the host's home.
const factsAgent = `case $2 in
facts) echo '{"facts":{"hostname":"h"}}' ;;
*) grep -m 1 "^$3 " > "$HOME/input"; echo '{"plan":{"drift":[],"changes":[]}}' ;;
esac`

// TestCommands: a run takes as few commands as it needs. Each is a round trip
// to the host, and on a slow link most of what a run takes.
func TestCommands(t *testing.T) {
	r, s := fakeRemote(t, factsAgent)
	var commands []string
	s.before = func(command string) { commands = append(commands, command) }
	run := func(want int) {
		t.Helper()
		commands = nil
		r.prepared = false // a new run
		f, err := r.Facts(context.Background())
		if err != nil || f.Hostname != "h" {
			t.Fatalf("facts %+v, err = %v", f, err)
		}
		if _, err := r.Plan(context.Background(), &graph.Graph{}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.apply(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		if len(commands) != want {
			t.Errorf("%d commands, want %d:\n%s", len(commands), want, strings.Join(commands, "\n---\n"))
		}
	}
	// The first run on a host: the platform, the agent, its facts, a plan and
	// an apply.
	run(5)
	// Later ones: the platform and the facts in one, a plan and an apply.
	run(3)
	if got := s.cached(t); len(got) != 1 {
		t.Errorf("on the host: %q", got)
	}
}

// TestInput: the agent reads its input after the password, however long it
// is, and nothing of it is left on the host.
func TestInput(t *testing.T) {
	r, s := fakeRemote(t, factsAgent)
	s.command(t, "id", "echo 1000")
	// One that asks for no password, and so leaves it to the agent.
	s.command(t, "sudo", `shift 4; exec "$@"`)
	r.SudoPassword = "secret"
	big, err := graph.New("file", "f", map[string]string{"content": strings.Repeat("x", 1<<20)})
	if err != nil {
		t.Fatal(err)
	}
	g := &graph.Graph{Resources: []graph.Resource{big}}
	if _, err := r.Plan(context.Background(), g); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(s.home, "input"))
	if err != nil {
		t.Fatal(err)
	}
	_, raw, _ := strings.Cut(strings.TrimSuffix(string(got), "\n"), " ")
	var in agent.Input
	if err := json.Unmarshal([]byte(raw), &in); err != nil || len(in.Graph.Resources) != 1 || len(in.Graph.Resources[0].Spec) < 1<<20 {
		t.Fatalf("the agent read %d bytes: %v", len(got), err)
	}
	if got := s.cached(t); len(got) != 1 {
		t.Errorf("on the host: %q", got)
	}
}

// TestAgentBroken: an agent on the host that does not answer is replaced, and
// the new copy says what is wrong.
func TestAgentBroken(t *testing.T) {
	r, s := fakeRemote(t, factsAgent)
	if _, err := r.Facts(context.Background()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.home, ".cache/tend", s.cached(t)[0])
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.prepared = false
	if f, err := r.Facts(context.Background()); err != nil || f.Hostname != "h" {
		t.Fatalf("facts %+v, err = %v", f, err)
	}
}

// TestAgentChanged: a binary that was replaced after tend hashed it does not
// go to the host under the name of the old hash, where it would stay.
func TestAgentChanged(t *testing.T) {
	r, s := fakeRemote(t, factsAgent)
	bin, _ := r.Binary("linux", "amd64")
	info, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.SumFile(bin); err != nil {
		t.Fatal(err)
	}
	// Another file of the same size and time: the hash tend holds is the old one.
	other := bytes.Repeat([]byte("#"), int(info.Size()))
	if err := errors.Join(os.WriteFile(bin, other, 0o755), os.Chtimes(bin, info.ModTime(), info.ModTime())); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Facts(context.Background()); err == nil || !strings.Contains(err.Error(), "changed while tend ran") {
		t.Fatalf("err = %v", err)
	}
	if got := s.cached(t); len(got) != 0 {
		t.Fatalf("left on the host: %q", got)
	}
}

// cutShort runs only the first bytes of each upload, as a connection that
// breaks does: what reads it on the host sees a normal end.
type cutShort struct{ *shell }

func (c cutShort) Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	if stdin != nil && strings.Contains(command, "cat >") {
		err := c.shell.Run(ctx, command, io.LimitReader(stdin, 5), stdout, stderr)
		return errors.Join(fmt.Errorf("%w: broken", ErrUnreachable), err)
	}
	return c.shell.Run(ctx, command, stdin, stdout, stderr)
}

// TestUploadCutShort: half a binary does not become the agent, which every
// later run would take for whole.
func TestUploadCutShort(t *testing.T) {
	r, s := fakeRemote(t, `echo '{"plan":{"drift":[],"changes":[]}}'`)
	r.Transport = cutShort{s}
	if _, err := r.apply(context.Background(), nil); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("err = %v", err)
	}
	if got := s.cached(t); len(got) != 0 {
		t.Fatalf("left on the host: %q", got)
	}
	r.Transport = s
	if _, err := r.apply(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
}

// gone loses the connection without a word during commands that hold part.
type gone struct {
	*shell
	part string
}

func (g gone) Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	if strings.Contains(command, g.part) {
		return fmt.Errorf("%w: ssh h: exit status 255", ErrUnreachable)
	}
	return g.shell.Run(ctx, command, stdin, stdout, stderr)
}

// TestConnectionGone: ssh says nothing when it gives up on a host, so tend
// says what may have happened, during the upload as during the apply.
func TestConnectionGone(t *testing.T) {
	for _, part := range []string{"cat >", " agent apply"} {
		r, s := fakeRemote(t, "")
		r.Transport = gone{s, part}
		_, err := r.apply(context.Background(), nil)
		if !errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), "the connection was closed or the host stopped answering") {
			t.Errorf("during %q: %v", part, err)
		}
	}
}

// TestSudoPassword: a wrong password fails at once, though the agent's
// input stays open.
func TestSudoPassword(t *testing.T) {
	r, s := fakeRemote(t, `echo '{"plan":{"drift":[],"changes":[]}}'`)
	s.command(t, "id", "echo 1000")
	// It asks up to three times, as the real one does.
	s.command(t, "sudo", `shift 4
for i in 1 2 3; do
  IFS= read -r p || { echo "no password was provided" >&2; exit 1; }
  if [ "$p" = right ]; then exec "$@"; fi
done
exit 1`)
	r.SudoPassword = "wrong"
	if _, err := r.apply(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "sudo on testhost: exit status 1: no password was provided") {
		t.Fatalf("err = %v", err)
	}
	r.SudoPassword = "right"
	if _, err := r.apply(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
}
