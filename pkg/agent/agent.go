// Package agent is the host side of a remote run. The controller copies the
// tend binary to the host and runs `tend agent <command>`; the agent runs the
// engine locally and answers with JSON lines on stdout.
package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/hostenv"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// Input is what the controller sends for plan, apply and import.
type Input struct {
	Graph *graph.Graph `json:"graph"`
	// Approved is the plan the person approved; apply refuses to run a
	// different one.
	Approved *engine.Plan `json:"approved,omitempty"`
	// Import is what the import command makes tend's own.
	Import graph.Import `json:"import"`
	// Providers are the binaries of the graph's providers. Each is next to
	// the agent, under the name ProviderFile gives.
	Providers []provider.Binary `json:"providers,omitempty"`
	// Reveal is engine.Engine.Reveal: a plan then has Message.Clear.
	Reveal bool `json:"reveal,omitempty"`
}

// ProviderFile is the name of the file in which the controller sends the
// provider binary with that SHA-256.
func ProviderFile(sum string) string { return "provider-" + sum }

// Message is one line of agent output. Exactly one field is set, but for those
// that go with another; the last line carries Plan, Facts, Imported or Error.
type Message struct {
	// Ready asks for the graph and other input after sudo has finished
	// reading the password.
	Ready bool `json:"ready,omitempty"`
	// Request asks the controller for the ephemeral inputs of this exec
	// address. It answers on the agent's standard input.
	Request string        `json:"request,omitempty"`
	Event   *engine.Event `json:"event,omitempty"`
	Plan    *engine.Plan  `json:"plan,omitempty"`
	// Clear is the Clear of Plan, which its own JSON leaves out.
	Clear *engine.Plan `json:"clear,omitempty"`
	Facts *facts.Facts `json:"facts,omitempty"`
	// Imported answers the import command.
	Imported []engine.Imported `json:"imported,omitempty"`
	Error    string            `json:"error,omitempty"`
	// PlanChanged is set with Error when the approved plan no longer matches.
	PlanChanged bool `json:"plan_changed,omitempty"`
	// Stopped is set with Error when the end of the agent's input stopped
	// the run. Error says how far it came.
	Stopped bool `json:"stopped,omitempty"`
}

// Facts writes the host's facts.
func Facts(w io.Writer) error {
	if err := hostenv.Set(); err != nil {
		return send(w, Message{Error: err.Error()})
	}
	f, err := facts.Gather()
	if err != nil {
		return send(w, Message{Error: err.Error()})
	}
	return send(w, Message{Facts: &f})
}

// ErrInputEnded is what ends a run that its controller stopped or left: the
// error of a Message with Stopped starts with it.
var ErrInputEnded = errors.New("the agent's input ended")

// Reply is the controller's answer to a request for command inputs.
type Reply struct {
	Address string            `json:"address"`
	Values  map[string]string `json:"values,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// Write sends the graph and other input to the agent after it sends Ready.
func (in Input) Write(w io.Writer) error { return write(w, in) }

// Write sends a reply on a line of its own.
func (r Reply) Write(w io.Writer) error { return write(w, r) }

// A password left unread by sudo can be a line of JSON too, but cannot
// start with a NUL.
func write(w io.Writer, v any) error {
	if _, err := w.Write([]byte{0}); err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(v)
}

// read accepts only whole messages. A disconnect can come after the last
// byte of the JSON but before the newline.
func read(r *bufio.Reader, v any) error {
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return ErrInputEnded
		}
		if line[0] == 0 {
			return json.Unmarshal(line[1:], v)
		}
	}
}

// whileOpen reads replies and ends the run when the controller disconnects,
// including while the engine is waiting for an input. It asks one at a time.
func whileOpen(ctx context.Context, in *bufio.Reader) (context.Context, <-chan Reply) {
	ctx, cancel := context.WithCancelCause(ctx)
	replies := make(chan Reply)
	go func() {
		defer cancel(ErrInputEnded)
		for {
			var reply Reply
			if read(in, &reply) != nil {
				return
			}
			select {
			case replies <- reply:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ctx, replies
}

func request(ctx context.Context, w io.Writer, replies <-chan Reply, address string) (map[string]string, error) {
	if err := send(w, Message{Request: address}); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case reply := <-replies:
		if reply.Address != address {
			return nil, errors.New("unexpected reply to command input request")
		}
		if reply.Error != "" {
			return nil, errors.New(reply.Error)
		}
		return reply.Values, nil
	}
}

// Run executes "plan", "apply" or "import" in the selected state. The
// agent sends Ready and reads one Input before taking the lock.
//
// The controller keeps in open for as long as the run is to go on. It closes
// it to stop the run, and in ends as well when the controller dies or the
// connection breaks: a run nobody waits for does not go on, holding the
// host's lock. This needs no process ID, which could name another process by
// the time a signal arrives, and no second command on the host.
func Run(ctx context.Context, command, stateName string, in io.Reader, w io.Writer) error {
	// Once the connection is broken, writing to it must fail, not kill the
	// agent while it stops. Ignoring the signal instead would make every
	// command the agent runs ignore it.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	if err := send(w, Message{Ready: true}); err != nil {
		return err
	}
	reader := bufio.NewReader(in)
	var input Input
	if err := read(reader, &input); err != nil {
		if err == ErrInputEnded {
			return send(w, Message{Error: err.Error() + ": nothing was changed", Stopped: true})
		}
		return send(w, Message{Error: fmt.Sprintf("parse input: %v", err)})
	}
	ctx, replies := whileOpen(ctx, reader)
	if err := hostenv.Set(); err != nil {
		return send(w, Message{Error: err.Error()})
	}
	if len(input.Providers) > 0 {
		bin, err := os.Executable()
		if err != nil {
			return send(w, Message{Error: fmt.Sprintf("find provider directory: %v", err)})
		}
		for i, b := range input.Providers {
			input.Providers[i].Path = filepath.Join(filepath.Dir(bin), ProviderFile(b.SHA256))
		}
	}
	store, err := state.NewStore(state.DefaultDir, stateName)
	if err != nil {
		return send(w, Message{Error: err.Error()})
	}
	e := &engine.Engine{
		Registry:  resources.Registry(),
		Store:     store,
		OnEvent:   func(ev engine.Event) { send(w, Message{Event: &ev}) },
		Providers: input.Providers,
		Reveal:    input.Reveal,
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
		for i, r := range input.Graph.Resources {
			if r.Type == "exec" {
				address := r.Address()
				input.Graph.Resources[i].Ephemeral = func() (map[string]string, error) {
					return request(ctx, w, replies, address)
				}
			}
		}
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
	return send(w, Message{Plan: p, Clear: p.Clear})
}

func send(w io.Writer, m Message) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = w.Write(append(raw, '\n'))
	return err
}
