// Package agent is the host side of a remote run. The controller copies the
// tend binary to the host and runs `tend agent <command>`; the agent runs the
// engine locally and answers with JSON lines on stdout.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Input is what the controller sends for plan and apply.
type Input struct {
	Graph *graph.Graph `json:"graph"`
	// Approved is the plan the person approved; apply refuses to run a
	// different one.
	Approved *engine.Plan `json:"approved,omitempty"`
	// Import is what the import command makes tend's own.
	Import graph.Import `json:"import"`
	// Providers are the binaries of the graph's providers. Each is in the
	// directory Run is given, under the name ProviderFile gives.
	Providers []provider.Binary `json:"providers,omitempty"`
}

// ProviderFile is the name of the file in which the controller sends the
// provider binary with that SHA-256.
func ProviderFile(sum string) string { return "provider-" + sum }

// Message is one line of agent output. Exactly one field is set; the last
// line carries Plan, Facts or Error.
type Message struct {
	Event *engine.Event `json:"event,omitempty"`
	Plan  *engine.Plan  `json:"plan,omitempty"`
	Facts *facts.Facts  `json:"facts,omitempty"`
	// Imported answers the import command.
	Imported []engine.Imported `json:"imported,omitempty"`
	Error    string            `json:"error,omitempty"`
	// PlanChanged is set with Error when the approved plan no longer matches.
	PlanChanged bool `json:"plan_changed,omitempty"`
	// Stopped is set with Error when the end of the agent's input stopped
	// the run. Error says how far it came.
	Stopped bool `json:"stopped,omitempty"`
}

// hostPath is systemd's default PATH. sudo's secure_path on the RHEL
// family lacks /usr/local/bin, where uv, Go archives and pip-installed
// tools go.
const hostPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// hostUmask is the umask every command the agent runs gets, as systemd
// gives services: what a tool installs for every user (in /usr/local,
// /opt/uv, /opt/pipx) is readable by every user.
const hostUmask = 0o022

// hostEnv sets what every command the agent runs inherits: systemd's
// default PATH, the C locale and umask 022, so the operator's ssh session
// and sudo (such as LANG=de_DE.UTF-8, or a hardened host's umask 027)
// change neither where tools are found, nor how they print, nor who can
// read what they make. LANGUAGE goes too: Python's gettext, which dnf 4,
// semanage, ufw and firewalld's tools use, reads it before LC_ALL.
func hostEnv() {
	os.Setenv("PATH", hostPath)
	os.Setenv("LC_ALL", "C")
	os.Unsetenv("LANGUAGE")
	syscall.Umask(hostUmask)
}

// Facts writes the host's facts.
func Facts(w io.Writer) error {
	hostEnv()
	f, err := facts.Gather()
	if err != nil {
		return send(w, Message{Error: err.Error()})
	}
	return send(w, Message{Facts: &f})
}

// ErrInputEnded is what ends a run that its controller stopped or left: the
// error of a Message with Stopped starts with it.
var ErrInputEnded = errors.New("the agent's input ended")

// whileOpen returns a context that ends when in does.
func whileOpen(ctx context.Context, in io.Reader) context.Context {
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		// Nothing more is sent on it.
		io.Copy(io.Discard, in)
		cancel(ErrInputEnded)
	}()
	return ctx
}

// InputLine is the line that carries an agent's input to it: raw, the Input
// as JSON, after mark, which the agent is started with.
func InputLine(mark string, raw []byte) []byte {
	return slices.Concat([]byte(mark), []byte(" "), raw, []byte("\n"))
}

// readInput returns the input of the InputLine with mark. A line before it is
// the sudo password, when sudo asked for none: no password is the mark of
// this run.
func readInput(in *bufio.Reader, mark string) ([]byte, error) {
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return nil, fmt.Errorf("%w: nothing was changed", ErrInputEnded)
		}
		if raw, ok := bytes.CutPrefix(line, []byte(mark+" ")); ok {
			return raw, nil
		}
	}
}

// Run executes "plan", "apply" or "import" with the input that in brings in
// the InputLine with mark: it can hold secrets, and so is in no file and no
// argument on the host. The providers' binaries are in dir.
//
// The controller keeps in open after that line for as long as the run is to
// go on. It closes it to stop the run, and in ends as well when the controller
// dies or the connection breaks: a run nobody waits for does not go on,
// holding the host's lock. This needs no process ID, which could name another
// process by the time a signal arrives, and no second command on the host.
func Run(ctx context.Context, command, dir, mark string, in io.Reader, w io.Writer) error {
	hostEnv()
	// Once the connection is broken, writing to it must fail, not kill the
	// agent while it stops. Ignoring the signal instead would make every
	// command the agent runs ignore it.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	rest := bufio.NewReader(in)
	raw, err := readInput(rest, mark)
	if err != nil {
		return send(w, Message{Error: err.Error(), Stopped: true})
	}
	ctx = whileOpen(ctx, rest)
	var input Input
	if err := json.Unmarshal(raw, &input); err != nil {
		return send(w, Message{Error: fmt.Sprintf("parse input: %v", err)})
	}
	for i, b := range input.Providers {
		input.Providers[i].Path = filepath.Join(dir, ProviderFile(b.SHA256))
	}
	e := &engine.Engine{
		Registry:  resources.Registry(),
		Store:     state.Store{Dir: state.DefaultDir},
		OnEvent:   func(ev engine.Event) { send(w, Message{Event: &ev}) },
		Providers: input.Providers,
	}
	if input.Graph == nil {
		return send(w, Message{Error: "input has no graph"})
	}
	if command == "import" {
		imported, err := e.Import(ctx, input.Graph, input.Import)
		if err != nil {
			return send(w, Message{Error: err.Error()})
		}
		return send(w, Message{Imported: imported})
	}
	var p *engine.Plan
	switch command {
	case "plan":
		p, err = e.Plan(ctx, input.Graph)
	case "apply":
		p, err = e.Apply(ctx, input.Graph, input.Approved)
	default:
		return fmt.Errorf("unknown agent command %q", command)
	}
	if err != nil {
		return send(w, Message{
			Error:       err.Error(),
			PlanChanged: errors.Is(err, engine.ErrPlanChanged),
			Stopped:     errors.Is(err, ErrInputEnded),
		})
	}
	return send(w, Message{Plan: p})
}

func send(w io.Writer, m Message) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = w.Write(append(raw, '\n'))
	return err
}
