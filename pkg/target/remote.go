package target

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/agent"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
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
	// Providers finds the providers that graphs name.
	Providers Providers

	goos, goarch string // of the host, once prepared
	prepared     bool
	bin          string // agent path on the host
	root         bool   // the login user is root
	sudo         bool   // sudo took SudoPassword
	// there holds the paths of the providers' binaries known to be on the host.
	there map[string]bool
}

const remoteDir = "${HOME}/.cache/tend"

// machines maps what uname -m prints on the hosts tend runs on to Go's name
// for the architecture.
var machines = map[string]string{"x86_64": "amd64", "aarch64": "arm64"}

// agentPath is where the agent binary at local, with the hash sum, goes on a
// host: its name is made of the hash, so each version of tend has its own.
func agentPath(local string) (path, sum string, err error) {
	if sum, err = provider.SumFile(local); err != nil {
		return "", "", fmt.Errorf("read agent binary: %w", err)
	}
	return remoteDir + "/tend-" + sum[:16], sum, nil
}

// hello is the first command of a run. It prints the host's kernel and
// machine and the login user's ID on a line, and, when the agent for that
// machine is on the host, has it print the host's facts: most runs begin with
// those, and so need no second command for them.
func (r *Remote) hello() (string, error) {
	var agents strings.Builder
	for _, machine := range slices.Sorted(maps.Keys(machines)) {
		local, err := r.Binary("linux", machines[machine])
		if err != nil {
			continue // prepare says so for a host that needs it
		}
		path, _, err := agentPath(local)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&agents, "'Linux %s') agent=%s ;;\n", machine, path)
	}
	return `host=$(uname -sm) && echo "$host $(id -u)" || exit
case $host in
` + agents.String() + `*) exit ;;
esac
if test -x "$agent"; then "$agent" agent facts; fi
exit 0`, nil
}

// prepare makes sure the agent binary is on the host. It returns the agent's
// answer with the host's facts, when this call is the one that connected and
// the agent was there.
func (r *Remote) prepare(ctx context.Context) (*agent.Message, error) {
	if r.prepared {
		return nil, nil
	}
	hello, err := r.hello()
	if err != nil {
		return nil, err
	}
	out, err := r.output(ctx, hello, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", r.Transport, err)
	}
	host, answer, _ := strings.Cut(out, "\n")
	fields := strings.Fields(host)
	if len(fields) != 3 {
		return nil, fmt.Errorf("%s: unexpected answer from uname: %q", r.Transport, host)
	}
	goos, goarch := strings.ToLower(fields[0]), machines[fields[1]]
	if goarch == "" {
		goarch = fields[1]
	}
	r.root = fields[2] == "0"

	local, err := r.Binary(goos, goarch)
	if err != nil {
		return nil, err
	}
	bin, sum, err := agentPath(local)
	if err != nil {
		return nil, err
	}
	r.bin = bin
	// No answer: the agent is not there, or did not run. A new copy of it
	// says why it does not.
	facts := lastMessage(strings.NewReader(answer), nil)
	if facts == nil {
		if err := r.upload(ctx, r.bin, local, sum); err != nil {
			return nil, fmt.Errorf("upload agent to %s: %w", r.Transport, err)
		}
	}
	r.goos, r.goarch, r.prepared = goos, goarch, true
	return facts, nil
}

// upload copies the binary at local to path on the host, whose name is made
// of its hash, sum. The name stays on the host, so a binary that was replaced
// since it was hashed does not get it.
func (r *Remote) upload(ctx context.Context, path, local, sum string) error {
	bin, err := os.ReadFile(local)
	if err != nil {
		return err
	}
	if provider.Sum(bin) != sum {
		return fmt.Errorf("%s changed while tend ran: run tend again", local)
	}
	// cat ends well when the upload is cut short, by a cancel or a broken
	// connection: only a whole binary gets its name.
	tmp := path + "." + nonce()
	_, err = r.output(ctx, fmt.Sprintf("umask 077 && mkdir -p %s && cat > %s && test $(wc -c < %s) -eq %d && chmod 700 %s && mv %s %s || { rm -f %s; exit 1; }",
		remoteDir, tmp, tmp, len(bin), tmp, tmp, path, tmp), bytes.NewReader(bin))
	return err
}

// provide makes sure the providers' binaries are on the host, each under the
// name of its hash. One command asks about all that this target has not seen
// there yet.
func (r *Remote) provide(ctx context.Context, bins []provider.Binary) error {
	var ask []string
	for _, b := range bins {
		if !r.there[b.SHA256] {
			ask = append(ask, agent.ProviderFile(b.SHA256))
		}
	}
	if len(ask) == 0 {
		return nil
	}
	out, err := r.output(ctx, fmt.Sprintf(`for f in %s; do test -x %s/$f || echo $f; done`, strings.Join(ask, " "), remoteDir), nil)
	if err != nil {
		return fmt.Errorf("look for providers on %s: %w", r.Transport, err)
	}
	missing := strings.Fields(out)
	if r.there == nil {
		r.there = map[string]bool{}
	}
	for _, b := range bins {
		file := agent.ProviderFile(b.SHA256)
		if slices.Contains(missing, file) {
			if err := r.upload(ctx, remoteDir+"/"+file, b.Path, b.SHA256); err != nil {
				return fmt.Errorf("upload provider %s to %s: %w", b.Name, r.Transport, err)
			}
		}
		r.there[b.SHA256] = true
	}
	return nil
}

// nonce names a file on the host that no other run uses.
func nonce() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// connectionLost is said of a connection that ended while the client printed
// nothing: ssh gives up on a host that does not answer without a word.
const connectionLost = "the connection was closed or the host stopped answering"

// output runs a command and returns its stdout; a failure includes stderr.
// No command it runs changes what tend manages: once ctx has ended, a
// failure says so.
func (r *Remote) output(ctx context.Context, command string, stdin io.Reader) (string, error) {
	var stdout, stderr bytes.Buffer
	if err := r.Transport.Run(ctx, command, stdin, &stdout, &stderr); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("%w: nothing was changed", context.Cause(ctx))
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" && errors.Is(err, ErrUnreachable) {
			msg = connectionLost
		}
		if msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return stdout.String(), nil
}

func (r *Remote) Facts(ctx context.Context) (facts.Facts, error) {
	// Facts are gathered as the login user, not root: host.user is the
	// person's account.
	m, err := r.prepare(ctx)
	if err == nil && m == nil {
		m, err = r.agent(ctx, r.bin+" agent facts", "", nil, nil)
	}
	switch {
	case err != nil:
		return facts.Facts{}, err
	case m.Error != "":
		return facts.Facts{}, errors.New(m.Error)
	case m.Facts == nil:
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

func (r *Remote) Import(ctx context.Context, g *graph.Graph, imp graph.Import) ([]engine.Imported, error) {
	m, err := r.run(ctx, "import", agent.Input{Graph: g, Import: imp}, nil)
	if err != nil {
		return nil, err
	}
	return m.Imported, nil
}

// run executes an agent command as root and returns its final message.
func (r *Remote) run(ctx context.Context, command string, in agent.Input, onEvent func(engine.Event)) (*agent.Message, error) {
	if _, err := r.prepare(ctx); err != nil {
		return nil, err
	}
	var err error
	if in.Providers, err = r.Providers.binaries(in.Graph, r.goos, r.goarch); err != nil {
		return nil, err
	}
	if err := r.provide(ctx, in.Providers); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	password := ""
	if !r.root {
		password = r.SudoPassword
	}
	// A wrong password shows here, where the input ends after it. The agent's
	// goes on with the agent's input, and sudo would take that for a second
	// try.
	if password != "" && !r.sudo {
		if _, err := r.output(ctx, sudoPassword+"true", strings.NewReader(password+"\n")); err != nil {
			return nil, fmt.Errorf("sudo on %s: %w", r.Transport, err)
		}
		r.sudo = true
	}
	// The input can hold secrets: the agent reads it from its standard input,
	// so it is in no file on the host, and no command line shows it.
	mark := nonce()
	cmd := fmt.Sprintf("%s agent %s %s", r.bin, command, mark)
	switch {
	case r.root:
	case password != "":
		cmd = sudoPassword + cmd
	default:
		cmd = "sudo -n " + cmd
	}
	m, err := r.agent(ctx, cmd, password, agent.InputLine(mark, raw), onEvent)
	if err != nil {
		if command == "apply" && errors.Is(err, ErrUnreachable) {
			return nil, fmt.Errorf("%w\nThe apply stops on the host as well, once the host notices: what it does until then is recorded, and the next apply goes on from there", err)
		}
		return nil, err
	}
	return m, nil
}

// sudoPassword runs a command with the password on its standard input.
// -k: always ask, so the password line is consumed even when sudo has cached
// credentials. The empty -p: no prompt on the output.
const sudoPassword = "sudo -k -S -p '' "

// stopTimeout is how long an agent has to answer once it is told to stop.
// Unit tests shorten it.
var stopTimeout = 30 * time.Second

// agent runs an agent command, forwards its events and returns its final
// message. password, unless empty, is for the sudo that command starts with,
// and line, unless nil, is the agent's input (agent.InputLine).
//
// When ctx ends, the agent is told to stop by the end of its input, and its
// answer says how far it came. The answer also counts when it is that the
// command was done.
func (r *Remote) agent(ctx context.Context, command, password string, line []byte, onEvent func(engine.Event)) (*agent.Message, error) {
	// Pipes of the operating system, which the client gets as they are: with
	// a reader or a writer in between, the client would be waited for until
	// that ends too, and the end of tend itself would not close them.
	stdin, input, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer input.Close()
	output, stdout, err := os.Pipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	defer output.Close()
	// More than a pipe holds unread: it is written while the client runs, until
	// the pipe is closed.
	first := line
	if password != "" {
		first = slices.Concat([]byte(password+"\n"), line)
	}
	go input.Write(first)

	// The client goes on after ctx, for the answer, until abandon.
	clientCtx, abandon := context.WithCancel(context.WithoutCancel(ctx))
	defer abandon()
	defer context.AfterFunc(clientCtx, func() { output.Close() })()
	defer context.AfterFunc(ctx, func() {
		input.Close()
		time.AfterFunc(stopTimeout, abandon)
	})()

	var stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		err := r.Transport.Run(clientCtx, command, stdin, stdout, &stderr)
		stdin.Close()
		stdout.Close()
		done <- err
	}()
	last := lastMessage(output, onEvent)
	runErr := <-done
	switch {
	case last == nil:
	case last.Error == "":
		return last, nil // however the connection ended after it
	case last.PlanChanged:
		// Keep the agent's account of what differs.
		return nil, fmt.Errorf("%w%s", engine.ErrPlanChanged, strings.TrimPrefix(last.Error, engine.ErrPlanChanged.Error()))
	case last.Stopped && ctx.Err() != nil:
		return nil, fmt.Errorf("%w%s", context.Cause(ctx), strings.TrimPrefix(last.Error, agent.ErrInputEnded.Error()))
	default:
		return nil, errors.New(last.Error)
	}

	if clientCtx.Err() != nil {
		return nil, fmt.Errorf("%w: %s did not answer within %s that it stopped: what it was doing may still be running there, and tend's lock is held until that ends", context.Cause(ctx), r.Transport, stopTimeout)
	}
	msg := strings.TrimSpace(stderr.String())
	switch {
	case msg != "":
	case errors.Is(runErr, ErrUnreachable):
		msg = connectionLost
	case runErr != nil:
		msg = runErr.Error()
	default:
		msg = "the agent exited without an answer"
	}
	switch {
	case ctx.Err() != nil:
		return nil, fmt.Errorf("%w: agent on %s: %s", context.Cause(ctx), r.Transport, msg)
	case errors.Is(runErr, ErrUnreachable):
		return nil, fmt.Errorf("%w: lost the connection to %s: %s", ErrUnreachable, r.Transport, msg)
	}
	return nil, fmt.Errorf("agent on %s: %s", r.Transport, msg)
}

// lastMessage reads what an agent printed: it passes the events on and
// returns the last message that is none, or nil when there is no such.
func lastMessage(out io.Reader, onEvent func(engine.Event)) *agent.Message {
	var last *agent.Message
	sc := bufio.NewScanner(out)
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
	return last
}

func (r *Remote) Close() error { return r.Transport.Close() }
