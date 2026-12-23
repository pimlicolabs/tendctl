package target

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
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
	for _, at := range []string{"uname", "test -x", "cat > ${HOME}/.cache/tend/tend-", "cat > ${HOME}/.cache/tend/input-"} {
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
