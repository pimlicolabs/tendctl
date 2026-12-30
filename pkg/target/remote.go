package target

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/agent"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// AgentBinary returns the path of a tend binary built for a host's OS and
// architecture (Go's names, such as "linux" and "amd64").
type AgentBinary func(goos, goarch string) (string, error)

// SelfBinary returns an AgentBinary that gives the file that binaries has for
// a host, by "<goos>/<goarch>", such as "linux/arm64", and the running
// executable for a host of this machine's system and architecture that
// binaries does not have.
//
// The running executable must then be an agent itself, as tend is: Remote
// starts it on the host as "<binary> agent facts" and as "<binary> agent
// <command> --input <file> --state <name>", which package agent answers. Nothing checks
// that it is one.
func SelfBinary(binaries map[string]string) AgentBinary {
	return func(goos, goarch string) (string, error) {
		if p, ok := binaries[goos+"/"+goarch]; ok {
			return p, nil
		}
		if goos == runtime.GOOS && goarch == runtime.GOARCH {
			return os.Executable()
		}
		return "", fmt.Errorf("the host is %[1]s/%[2]s and this tend is %[3]s/%[4]s: pass a tend built for the host with --agent-binary %[1]s/%[2]s=./tend-%[1]s-%[2]s. In tend's source, this builds it: CGO_ENABLED=0 GOOS=%[1]s GOARCH=%[2]s go build -o tend-%[1]s-%[2]s ./cmd/tend",
			goos, goarch, runtime.GOOS, runtime.GOARCH)
	}
}

// Remote manages a host through a transport: it copies the tend binary to
// the host and runs it there as an agent, as root.
//
// The first call connects, finds out what the host is and copies the binary,
// which stays on the host in ~/.cache/tend of the login user, under a name made
// of its hash. Later calls use that, so one Remote serves all calls for its
// host.
type Remote struct {
	// State selects a state on the host. Empty means "default".
	State string
	// Transport reaches the host.
	Transport Transport
	// Binary finds the agent for the host. The agent must be built from the
	// same version of tend as this package: nothing checks that.
	Binary AgentBinary
	// SudoPassword is used when the login user is not root. Empty means
	// sudo must not ask for a password.
	SudoPassword string
	// Providers finds the providers that graphs declare.
	Providers *provider.Releases
	// Reveal is engine.Engine.Reveal.
	Reveal bool
	// HideClient keeps what the transport's client writes out of errors: ssh
	// quotes the options that it was given, in spellings of its own. What the
	// host writes comes through it too, and cannot be told from that.
	HideClient bool

	goos, goarch string // of the host, once prepared
	prepared     bool
	bin          string // agent path on the host
	root         bool   // the login user is root
	sudo         bool   // sudo took SudoPassword
}

// remoteDir is where tend's files are on the host, as a word of sh to which a name
// can be added: a home can have spaces in it.
const remoteDir = `"${HOME}"/.cache/tend`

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
	if len(fields) != 3 && r.HideClient { // a LocalCommand of ssh's writes there too
		return fmt.Errorf("%s: unexpected answer from uname: %s", r.Transport, clientHidden)
	} else if len(fields) != 3 {
		return fmt.Errorf("%s: unexpected answer from uname: %q", r.Transport, out)
	}
	goos, goarch := strings.ToLower(fields[0]), map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[fields[1]]
	if goarch == "" {
		goarch = fields[1]
	}
	r.root = fields[2] == "0"

	local, err := r.Binary(goos, goarch)
	if err != nil {
		return fmt.Errorf("%s: %w", r.Transport, err)
	}
	bin, err := os.ReadFile(local)
	if err != nil {
		return fmt.Errorf("read agent binary: %w", err)
	}
	r.bin = remoteDir + "/tend-" + provider.Sum(bin)[:16]
	if err := r.upload(ctx, r.bin, bin); err != nil {
		return fmt.Errorf("upload agent to %s: %w", r.Transport, err)
	}
	r.goos, r.goarch, r.prepared = goos, goarch, true
	return nil
}

// upload makes sure the binary bin is on the host at path, whose name is made
// of its hash.
func (r *Remote) upload(ctx context.Context, path string, bin []byte) error {
	if _, err := r.output(ctx, "test -x "+path, nil); err == nil {
		return nil
	}
	return r.write(ctx, path, "700", bin)
}

// write makes the file at path, in remoteDir, with content and mode. cat ends
// well when its input is cut short, by a cancel or a broken connection: only a
// whole file gets its name, and nothing stays of another.
func (r *Remote) write(ctx context.Context, path, mode string, content []byte) error {
	tmp := path + "." + nonce()
	_, err := r.output(ctx, fmt.Sprintf("umask 077 && mkdir -p %s && cat > %s && test $(wc -c < %s) -eq %d && chmod %s %s && mv %s %s || { rm -f %s; exit 1; }",
		remoteDir, tmp, tmp, len(content), mode, tmp, tmp, path, tmp), bytes.NewReader(content))
	return err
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

// exitMark starts the line that output has the host print after a command, with
// the command's exit code.
const exitMark = "tend-exit:"

// clientHidden stands for what the client wrote (Remote.HideClient).
const clientHidden = "what ssh printed is hidden, because ssh_options has a sensitive value or one from the environment: on a terminal, tend plan and tend apply show it with --show-sensitive"

// written is what the client wrote, as errors show it.
func (r *Remote) written(stderr *bytes.Buffer) string {
	msg := strings.TrimSpace(stderr.String())
	if msg != "" && r.HideClient {
		return clientHidden
	}
	return msg
}

// output runs a command and returns its stdout; a failure includes stderr.
// The exit code comes in the output: some hosts report every command as
// successful, such as Tailscale SSH on macOS, and a command that did not run
// to its end prints none. No command it runs changes what tend manages: once
// ctx has ended, a failure says so.
func (r *Remote) output(ctx context.Context, command string, stdin io.Reader) (string, error) {
	var stdout, stderr bytes.Buffer
	err := r.Transport.Run(ctx, "("+command+"); echo "+exitMark+"$?", stdin, &stdout, &stderr)
	out, exit, ended := strings.Cut(stdout.String(), exitMark)
	if err == nil {
		switch code, _, _ := strings.Cut(exit, "\n"); {
		case !ended:
			err = errors.New("the command did not run to its end")
		case code != "0":
			err = fmt.Errorf("exit status %s", code)
		default:
			return out, nil
		}
	}
	if ctx.Err() != nil {
		return "", fmt.Errorf("%w: nothing was changed", context.Cause(ctx))
	}
	msg := r.written(&stderr)
	if msg == "" && errors.Is(err, ErrUnreachable) {
		msg = connectionLost
	}
	if msg != "" {
		return "", fmt.Errorf("%w: %s", err, msg)
	}
	return "", err
}

// Facts implements Target. The agent gathers the facts as the login user, so
// it needs no sudo.
func (r *Remote) Facts(ctx context.Context) (facts.Facts, error) {
	if err := r.prepare(ctx); err != nil {
		return facts.Facts{}, err
	}
	// Facts are gathered as the login user, not root: host.user is the
	// person's account.
	m, err := r.agent(ctx, r.bin+" agent facts", "", func(m *agent.Message) bool { return m.Facts != nil }, nil, nil)
	if err != nil {
		return facts.Facts{}, err
	}
	return *m.Facts, nil
}

// Plan implements Target. The agent plans as root.
func (r *Remote) Plan(ctx context.Context, g *graph.Graph) (*engine.Plan, error) {
	m, err := r.run(ctx, "plan", agent.Input{Graph: g, Reveal: r.Reveal}, nil)
	if err != nil {
		return nil, err
	}
	m.Plan.Clear = m.Clear
	return m.Plan, nil
}

// Apply implements Target. The agent applies as root. With an error the plan
// is nil, and the error wraps engine.ErrPlanChanged, ErrUnreachable or the
// cause of the context's end where one of them is the reason. For a plan
// with problems it has the text of engine.ErrUndecided but does not wrap it:
// ask engine.Plan.Err after Plan.
func (r *Remote) Apply(ctx context.Context, g *graph.Graph, approved *engine.Plan, onEvent func(engine.Event)) (*engine.Plan, error) {
	m, err := r.run(ctx, "apply", agent.Input{Graph: g, Approved: approved, Reveal: r.Reveal}, onEvent)
	if err != nil {
		return nil, err
	}
	return m.Plan, nil
}

// Import implements Target. The agent runs as root.
func (r *Remote) Import(ctx context.Context, g *graph.Graph, imp graph.Import) ([]engine.Imported, error) {
	m, err := r.run(ctx, "import", agent.Input{Graph: g, Import: imp}, nil)
	if err != nil {
		return nil, err
	}
	return m.Imported, nil
}

// run executes an agent command as root and returns its final message.
func (r *Remote) run(ctx context.Context, command string, in agent.Input, onEvent func(engine.Event)) (_ *agent.Message, err error) {
	name := cmp.Or(r.State, state.DefaultName)
	if err := state.ValidateName(name); err != nil {
		return nil, err
	}
	// The engine hides what is sensitive in what it says, but the agent can
	// fail in other ways.
	var sent []string
	defer func() {
		if err != nil && !r.Reveal {
			texts := engine.SecretTexts(in.Graph)
			texts.Add(sent...)
			err = texts.Error(err)
		}
	}()
	if err := r.prepare(ctx); err != nil {
		return nil, err
	}
	if in.Providers, err = binaries(ctx, r.Providers, in.Graph, r.goos, r.goarch); err != nil {
		return nil, err
	}
	for _, b := range in.Providers {
		bin, err := os.ReadFile(b.Path)
		if err == nil {
			err = r.upload(ctx, remoteDir+"/"+agent.ProviderFile(b.SHA256), bin)
		}
		if err != nil {
			return nil, fmt.Errorf("upload provider %s to %s: %w", b.Name, r.Transport, err)
		}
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
	// stays open, and sudo would wait there for a second try.
	if password != "" && !r.sudo {
		if _, err := r.output(ctx, sudoPassword+"true", strings.NewReader(password+"\n")); err != nil {
			return nil, fmt.Errorf("sudo on %s: %w", r.Transport, err)
		}
		r.sudo = true
	}
	// The input can hold secrets: it goes into a file only the login user
	// can read, and the agent deletes it once read. When there is no agent to
	// do that, tend does, also after ctx has ended.
	input := remoteDir + "/input-" + nonce() + ".json"
	remove := func(err error) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, left := r.output(ctx, "rm -f "+input, nil); left != nil {
			return fmt.Errorf("%w\nThe input of the run may still be on the host, in %s: it can hold secrets", err, input)
		}
		return err
	}
	if err := r.write(ctx, input, "600", raw); err != nil {
		return nil, remove(fmt.Errorf("upload input to %s: %w", r.Transport, err))
	}
	// An older agent would silently ignore a new JSON field and use the
	// default state. It refuses a flag it does not know. ValidateName above
	// restricts the name to a single shell word.
	cmd := fmt.Sprintf("%s agent %s --input %s --state %s", r.bin, command, input, name)
	switch {
	case r.root:
	case password != "":
		cmd = sudoPassword + cmd
	default:
		cmd = "sudo -n " + cmd
	}
	answers := func(m *agent.Message) bool { return m.Plan != nil }
	if command == "import" {
		answers = func(m *agent.Message) bool { return m.Imported != nil }
	}
	// The agent can ask only for this host's configured command inputs.
	// It never supplies an expression, file name or environment lookup.
	inputs := make(map[string]graph.Resource)
	if command == "apply" {
		for _, res := range in.Graph.Resources {
			if res.Ephemeral != nil {
				inputs[res.Address()] = res
			}
		}
	}
	reply := func(address string) agent.Reply {
		resolve := inputs[address].Ephemeral
		if resolve == nil {
			return agent.Reply{Address: address, Error: "no ephemeral inputs for this command"}
		}
		values, err := resolve()
		if err != nil {
			return agent.Reply{Address: address, Error: err.Error()}
		}
		for _, v := range values {
			sent = append(sent, v)
		}
		return agent.Reply{Address: address, Values: values}
	}
	m, err := r.agent(ctx, cmd, password, answers, onEvent, reply)
	if err != nil {
		if command == "apply" && errors.Is(err, ErrUnreachable) {
			err = fmt.Errorf("%w\nThe apply stops on the host as well, once the host notices: what it does until then is recorded, and the next apply goes on from there", err)
		}
		return nil, remove(err)
	}
	return m, nil
}

// sudoPassword runs a command with the password on its standard input.
// -k: always ask, so the password line is consumed even when sudo has cached
// credentials. The empty -p: no prompt on the output.
const sudoPassword = "sudo -k -S -p '' "

// asksPassword is what sudo -n says when it would have to ask, and what sudo-rs
// says.
var asksPassword = regexp.MustCompile(`(?m)^sudo: (a password is required|interactive authentication is required)`)

// stopTimeout is how long an agent has to answer once it is told to stop.
// Unit tests shorten it.
var stopTimeout = 30 * time.Second

// agent runs an agent command, forwards its events and returns its final
// message: an error, or what answers accepts. Anything else on the host can print
// a line of JSON too. password, unless empty, is for the sudo that command starts
// with.
//
// When ctx ends, the agent is told to stop by the end of its input, and its
// answer says how far it came. The answer also counts when it is that the
// command was done.
func (r *Remote) agent(ctx context.Context, command, password string, answers func(*agent.Message) bool, onEvent func(engine.Event), reply func(string) agent.Reply) (*agent.Message, error) {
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
	if password != "" {
		io.WriteString(input, password+"\n") // a pipe holds it unread
	}

	// The client goes on after ctx, for the answer, until abandon.
	clientCtx, abandon := context.WithCancel(context.WithoutCancel(ctx))
	defer abandon()
	defer context.AfterFunc(clientCtx, func() { output.Close() })()
	timeout := stopTimeout // read here: the function can outlive this one
	defer context.AfterFunc(ctx, func() {
		input.Close()
		time.AfterFunc(timeout, abandon)
	})()

	var stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		err := r.Transport.Run(clientCtx, command, stdin, stdout, &stderr)
		stdin.Close()
		stdout.Close()
		done <- err
	}()
	var last *agent.Message
	sc := bufio.NewScanner(output)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var m agent.Message
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			continue // not protocol output
		}
		if m.Request != "" && reply != nil && ctx.Err() == nil {
			if err := reply(m.Request).Write(input); err != nil {
				input.Close() // stop the agent if the reply was cut short
			}
			continue
		}
		if m.Event != nil {
			if onEvent != nil {
				onEvent(*m.Event)
			}
			continue
		}
		if m.Error != "" || answers(&m) {
			last = &m
		}
	}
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
	msg := r.written(&stderr)
	if ee, ok := errors.AsType[*exec.ExitError](runErr); ok && msg == clientHidden {
		msg = ee.Error() + ": " + msg
	}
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
	case password == "" && asksPassword.Match(stderr.Bytes()):
		return nil, fmt.Errorf("sudo on %s asks for a password: put it in TEND_SUDO_PASSWORD, or in the sudo_password of the host in a fleet file", r.Transport)
	case ctx.Err() != nil:
		return nil, fmt.Errorf("%w: agent on %s: %s", context.Cause(ctx), r.Transport, msg)
	case errors.Is(runErr, ErrUnreachable):
		return nil, fmt.Errorf("%w: lost the connection to %s: %s", ErrUnreachable, r.Transport, msg)
	}
	return nil, fmt.Errorf("agent on %s: %s", r.Transport, msg)
}

// Close implements Target: it closes the transport.
func (r *Remote) Close() error { return r.Transport.Close() }
