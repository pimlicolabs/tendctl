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
	cmd.Dir = s.home // as ssh starts it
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

// The state name becomes an argument of the remote shell command. Check it
// before opening the transport, also for callers that don't use the CLI.
func TestRemoteStateName(t *testing.T) {
	r := &Remote{State: "not a name"}
	if _, err := r.Plan(t.Context(), &graph.Graph{}); err == nil || !strings.Contains(err.Error(), "invalid state name") {
		t.Fatalf("Plan: %v", err)
	}
}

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

// An agent can ask for inputs only for an exec in the graph being applied.
// A failing transport can echo a reply, even if the command never starts.
func TestRemoteEphemeral(t *testing.T) {
	calls := 0
	g := &graph.Graph{Resources: []graph.Resource{{
		Type: "exec", Name: "login",
		Spec: []byte(`{"command":"login","ephemeral":["stdin"]}`),
		Ephemeral: func() (map[string]string, error) {
			calls++
			return map[string]string{"stdin": "test-secret-key"}, nil
		},
	}}}
	r, _ := fakeRemote(t, `
set -eu
echo '{"ready":true}'
IFS= read -r graph
case "$graph" in *test-secret-key*) echo "key in graph" >&2; exit 1;; *'"login"'*) ;; *) exit 1;; esac
echo '{"request":"exec.other"}'
IFS= read -r denied
case "$denied" in *"no ephemeral inputs"*) ;; *) exit 1;; esac
echo '{"request":"exec.login"}'
IFS= read -r reply
if [ "$2" = plan ]; then
  case "$reply" in *"no ephemeral inputs"*) ;; *) exit 1;; esac
  echo '{"plan":{"drift":[],"changes":[]}}'
else
  case "$reply" in *"test-secret-key"*) echo "echoed: $reply" >&2;; esac
  exit 1
fi`)
	if _, err := r.Plan(t.Context(), g); err != nil || calls != 0 {
		t.Fatalf("plan: calls=%d, err=%v", calls, err)
	}
	_, err := r.Apply(t.Context(), g, nil, nil)
	if calls != 1 || err == nil || !strings.Contains(err.Error(), "echoed:") || strings.Contains(err.Error(), "test-secret-key") {
		t.Fatalf("apply: calls=%d, err=%v", calls, err)
	}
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

// TestAnotherAnswer: a line of JSON that is no answer to the command, whoever
// printed it, does not count.
func TestAnotherAnswer(t *testing.T) {
	const facts, plan, imported = `{"facts":{}}`, `{"plan":{"drift":[],"changes":[]}}`, `{"imported":[{"address":"x"}]}`
	ctx := context.Background()
	for name, tc := range map[string]struct {
		call   func(r *Remote) error
		answer string
	}{
		"facts":  {func(r *Remote) error { _, err := r.Facts(ctx); return err }, facts},
		"plan":   {func(r *Remote) error { _, err := r.Plan(ctx, &graph.Graph{}); return err }, plan},
		"apply":  {func(r *Remote) error { _, err := r.apply(ctx, nil); return err }, plan},
		"import": {func(r *Remote) error { _, err := r.Import(ctx, &graph.Graph{}, graph.Import{}); return err }, imported},
	} {
		t.Run(name, func(t *testing.T) {
			var others string
			for _, line := range []string{facts, plan, imported, "{}", "null", "[]"} {
				if line != tc.answer {
					others += "echo '" + line + "'; "
				}
			}
			r, _ := fakeRemote(t, others)
			if err := tc.call(r); err == nil || err.Error() != "agent on testhost: the agent exited without an answer" {
				t.Errorf("others alone: %v", err)
			}
			r, _ = fakeRemote(t, "echo '"+tc.answer+"'; "+others)
			if err := tc.call(r); err != nil {
				t.Errorf("the answer, then others: %v", err)
			}
		})
	}
}

// TestHomes: the login user's home can have any name.
func TestHomes(t *testing.T) {
	for _, name := range []string{"John Smith", "a*b", "it's", `a"$x`} {
		r, s := fakeRemote(t, `echo '{"ready":true}'
IFS= read -r graph
case "$graph" in *'"graph"'*) echo '{"plan":{"drift":[],"changes":[]}}';; esac`)
		top, bin := s.home, filepath.Join(s.home, "bin")
		s.home = filepath.Join(top, name)
		if err := os.Mkdir(s.home, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(bin, filepath.Join(s.home, "bin")); err != nil {
			t.Fatal(err)
		}
		if _, err := r.apply(context.Background(), nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := s.cached(t); len(got) != 1 {
			t.Errorf("%s: left in its cache: %q", name, got)
		}
		if entries, _ := os.ReadDir(top); len(entries) != 1 {
			t.Errorf("%s: made beside it: %v", name, entries)
		}
		if entries, _ := os.ReadDir(s.home); len(entries) != 2 {
			t.Errorf("%s: made in it: %v", name, entries)
		}
	}
}

// TestStoppedBeforeTheAgent ends the context at each command that comes
// before the agent: nothing of the run stays on the host.
func TestStoppedBeforeTheAgent(t *testing.T) {
	for _, at := range []string{"uname", "test -x", "cat > " + remoteDir + "/tend-"} {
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

// A cancelled docker exec can finish on the host even after cleanup ran.
// By the time the agent starts, no part of its input may be in the cache.
func TestCancelBeforeInput(t *testing.T) {
	r, s := fakeRemote(t, `for f in "$HOME"/.cache/tend/*; do
  case "$f" in */tend-*) ;; *) echo '{"error":"unexpected file before agent starts"}'; exit 1;; esac
done
echo '{"ready":true}'
if IFS= read -r graph; then echo '{"error":"got the graph"}'; exit 1; fi
echo '{"error":"the agent'"'"'s input ended: nothing was changed","stopped":true}'`)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	s.before = func(command string) {
		if strings.Contains(command, " agent apply ") {
			cancel(errStop)
		}
	}
	if _, err := r.apply(ctx, nil); !errors.Is(err, errStop) || err.Error() != "stop now: nothing was changed" {
		t.Fatalf("err = %v", err)
	}
	if got := s.cached(t); len(got) != 1 || !strings.HasPrefix(got[0], "tend-") {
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

// blind is a transport that reports every command as successful, as Tailscale
// SSH does on macOS.
type blind struct{ Transport }

func (b blind) Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	b.Transport.Run(ctx, command, stdin, stdout, stderr)
	return nil
}

// silent runs nothing.
type silent struct{ *shell }

func (silent) Run(context.Context, string, io.Reader, io.Writer, io.Writer) error { return nil }

// TestExitCodesLost: tend knows what failed on a host that reports every
// command as successful.
func TestExitCodesLost(t *testing.T) {
	const answer = `echo '{"plan":{"drift":[],"changes":[]}}'`
	for _, tc := range []struct {
		name, script string
		host         func(t *testing.T, r *Remote, s *shell)
		want         string // the start of the error; empty means none
		left         int    // files in tend's directory on the host
	}{
		{"works", answer, nil, "", 1},
		{"nothing runs", answer, func(t *testing.T, r *Remote, s *shell) { r.Transport = blind{silent{s}} },
			"connect to testhost: the command did not run to its end", 0},
		{"no upload", answer, func(t *testing.T, r *Remote, s *shell) { s.command(t, "mkdir", "echo no space >&2; exit 1") },
			"upload agent to testhost: exit status 1: no space", 0},
		{"half an upload", answer, func(t *testing.T, r *Remote, s *shell) { r.Transport = blind{cutShort{s}} },
			"upload agent to testhost: exit status 1", 0},
		{"wrong password", answer, func(t *testing.T, r *Remote, s *shell) {
			s.command(t, "id", "echo 1000")
			s.command(t, "sudo", "echo wrong >&2; exit 1")
			r.SudoPassword = "x"
		}, "sudo on testhost: exit status 1: wrong", 1},
		{"sudo wants a password", answer, func(t *testing.T, r *Remote, s *shell) {
			s.command(t, "id", "echo 1000")
			s.command(t, "sudo", "echo 'sudo: a password is required' >&2; exit 1")
		}, "sudo on testhost asks for a password: put it in TEND_SUDO_PASSWORD", 1},
		{"the agent does not start", answer, func(t *testing.T, r *Remote, s *shell) {
			s.before = func(command string) {
				if strings.Contains(command, " agent apply") {
					os.RemoveAll(filepath.Join(s.home, ".cache"))
				}
			}
		}, "agent on testhost: sh: ", 0},
		{"the agent does not finish", `echo '{"event":{"kind":"start"}}'; echo '{}'; exit 1`, nil,
			"agent on testhost: the agent exited without an answer", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s := fakeRemote(t, tc.script)
			r.Transport = blind{s}
			if tc.host != nil {
				tc.host(t, r, s)
			}
			p, err := r.apply(context.Background(), nil)
			if tc.want == "" && (err != nil || p == nil) || tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.want)) {
				t.Errorf("plan %v, err = %v, want %q", p, err, tc.want)
			}
			if got := s.cached(t); len(got) != tc.left {
				t.Errorf("left on the host: %q", got)
			}
		})
	}
}

// TestSelfBinary: the error says what to build and how to pass it.
func TestSelfBinary(t *testing.T) {
	find := SelfBinary(map[string]string{"darwin/arm64": "./tend-mac"})
	if got, err := find("darwin", "arm64"); err != nil || got != "./tend-mac" {
		t.Errorf("%q, %v", got, err)
	}
	_, err := find("plan9", "arm64")
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"the host is plan9/arm64", "--agent-binary plan9/arm64=./tend-plan9-arm64", "CGO_ENABLED=0 GOOS=plan9 GOARCH=arm64 go build -o tend-plan9-arm64 ./cmd/tend"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in: %v", want, err)
		}
	}
}
