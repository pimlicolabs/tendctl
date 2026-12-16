package target

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/agent"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// AgentBinary returns the path of a tend binary built for a host's OS and
// architecture (Go's names, such as "linux" and "amd64").
type AgentBinary func(goos, goarch string) (string, error)

// SelfBinary uses the running executable when the host matches this
// machine, and binaries[goos/goarch] otherwise.
func SelfBinary(binaries map[string]string) AgentBinary {
	return func(goos, goarch string) (string, error) {
		if p, ok := binaries[goos+"/"+goarch]; ok {
			return p, nil
		}
		if goos == runtime.GOOS && goarch == runtime.GOARCH {
			return os.Executable()
		}
		return "", fmt.Errorf("the host is %s/%s and this tend is %s/%s: pass a tend binary built for %s/%s",
			goos, goarch, runtime.GOOS, runtime.GOARCH, goos, goarch)
	}
}

// Remote manages a host through a transport: it copies the tend binary to
// the host and runs it there as an agent, as root.
type Remote struct {
	Transport Transport
	Binary    AgentBinary
	// SudoPassword is used when the login user is not root. Empty means
	// sudo must not ask for a password.
	SudoPassword string

	prepared bool
	bin      string // agent path on the host
	root     bool   // the login user is root
}

const remoteDir = "${HOME}/.cache/tend"

// prepare makes sure the agent binary is on the host.
func (r *Remote) prepare(ctx context.Context) error {
	if r.prepared {
		return nil
	}
	out, err := r.output(ctx, "uname -sm; id -u", nil)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", r.Transport, err)
	}
	fields := strings.Fields(out)
	if len(fields) != 3 {
		return fmt.Errorf("%s: unexpected answer from uname: %q", r.Transport, out)
	}
	goos, goarch := strings.ToLower(fields[0]), map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[fields[1]]
	if goarch == "" {
		goarch = fields[1]
	}
	r.root = fields[2] == "0"

	local, err := r.Binary(goos, goarch)
	if err != nil {
		return err
	}
	bin, err := os.ReadFile(local)
	if err != nil {
		return fmt.Errorf("read agent binary: %w", err)
	}
	sum := sha256.Sum256(bin)
	r.bin = remoteDir + "/tend-" + hex.EncodeToString(sum[:])[:16]
	if _, err := r.output(ctx, "test -x "+r.bin, nil); err != nil {
		upload := fmt.Sprintf("umask 077 && mkdir -p %s && cat > %s.tmp && chmod 700 %s.tmp && mv %s.tmp %s",
			remoteDir, r.bin, r.bin, r.bin, r.bin)
		if _, err := r.output(ctx, upload, bytes.NewReader(bin)); err != nil {
			return fmt.Errorf("upload agent to %s: %w", r.Transport, err)
		}
	}
	r.prepared = true
	return nil
}

// output runs a command and returns its stdout; a failure includes stderr.
func (r *Remote) output(ctx context.Context, command string, stdin io.Reader) (string, error) {
	var stdout, stderr bytes.Buffer
	if err := r.Transport.Run(ctx, command, stdin, &stdout, &stderr); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return stdout.String(), nil
}

func (r *Remote) Facts(ctx context.Context) (facts.Facts, error) {
	if err := r.prepare(ctx); err != nil {
		return facts.Facts{}, err
	}
	// Facts are gathered as the login user, not root: host.user is the
	// person's account.
	m, err := r.agent(ctx, r.bin+" agent facts", nil, nil)
	if err != nil {
		return facts.Facts{}, err
	}
	if m.Facts == nil {
		return facts.Facts{}, errors.New("agent sent no facts")
	}
	return *m.Facts, nil
}

func (r *Remote) Plan(ctx context.Context, g *graph.Graph) (*engine.Plan, error) {
	m, err := r.run(ctx, "plan", agent.Input{Graph: g}, nil)
	if err != nil {
		return nil, err
	}
	return m.Plan, nil
}

func (r *Remote) Apply(ctx context.Context, g *graph.Graph, approved *engine.Plan, onEvent func(engine.Event)) (*engine.Plan, error) {
	m, err := r.run(ctx, "apply", agent.Input{Graph: g, Approved: approved}, onEvent)
	if err != nil {
		return nil, err
	}
	return m.Plan, nil
}

func (r *Remote) Own(ctx context.Context, addrs []string) ([]string, error) {
	m, err := r.run(ctx, "own", agent.Input{Own: addrs}, nil)
	if err != nil {
		return nil, err
	}
	if m.Owned == nil {
		return nil, errors.New("agent did not answer the own command")
	}
	return *m.Owned, nil
}

// run executes an agent command as root and returns its final message.
func (r *Remote) run(ctx context.Context, command string, in agent.Input, onEvent func(engine.Event)) (*agent.Message, error) {
	if err := r.prepare(ctx); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	// The input can hold secrets: it goes into a file only the login user
	// can read, and the agent deletes it once read.
	var nonce [8]byte
	rand.Read(nonce[:])
	input := remoteDir + "/input-" + hex.EncodeToString(nonce[:]) + ".json"
	if _, err := r.output(ctx, fmt.Sprintf("umask 077 && mkdir -p %s && cat > %s", remoteDir, input), bytes.NewReader(raw)); err != nil {
		return nil, fmt.Errorf("upload input to %s: %w", r.Transport, err)
	}
	cmd := fmt.Sprintf("%s agent %s --input %s", r.bin, command, input)
	var stdin io.Reader
	switch {
	case r.root:
	case r.SudoPassword != "":
		// -k: always ask, so the password line is consumed even when sudo
		// has cached credentials. -p '': no prompt on the output.
		cmd = "sudo -k -S -p '' " + cmd
		stdin = strings.NewReader(r.SudoPassword + "\n")
	default:
		cmd = "sudo -n " + cmd
	}
	m, err := r.agent(ctx, cmd, stdin, onEvent)
	if err != nil {
		r.output(ctx, "rm -f "+input, nil)
		return nil, err
	}
	return m, nil
}

// agent runs an agent command, forwards its events and returns its final
// message.
func (r *Remote) agent(ctx context.Context, command string, stdin io.Reader, onEvent func(engine.Event)) (*agent.Message, error) {
	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		err := r.Transport.Run(ctx, command, stdin, pw, &stderr)
		pw.CloseWithError(err)
		done <- err
	}()
	var last *agent.Message
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var m agent.Message
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			continue // not protocol output
		}
		if m.Event != nil {
			if onEvent != nil {
				onEvent(*m.Event)
			}
			continue
		}
		last = &m
	}
	runErr := <-done
	if last != nil && last.Error != "" {
		if last.PlanChanged {
			// Keep the agent's account of what differs.
			return nil, fmt.Errorf("%w%s", engine.ErrPlanChanged, strings.TrimPrefix(last.Error, engine.ErrPlanChanged.Error()))
		}
		return nil, errors.New(last.Error)
	}
	if runErr != nil || last == nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		if msg == "" {
			msg = "the agent exited without an answer"
		}
		if errors.Is(runErr, ErrUnreachable) {
			return nil, fmt.Errorf("%w: %s: %s", ErrUnreachable, r.Transport, msg)
		}
		return nil, fmt.Errorf("agent on %s: %s", r.Transport, msg)
	}
	return last, nil
}

func (r *Remote) Close() error { return r.Transport.Close() }
