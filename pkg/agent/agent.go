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

// Input is what the controller sends for plan and apply.
type Input struct {
	Graph *graph.Graph `json:"graph"`
	// Approved is the plan the person approved; apply refuses to run a
	// different one.
	Approved *engine.Plan `json:"approved,omitempty"`
	// Import is what the import command makes tend's own.
	Import graph.Import `json:"import"`
	// Providers are the binaries of the graph's providers. Each is next to
	// the input file, under the name ProviderFile gives.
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

// Write sends a reply on a line of its own. A password left unread by sudo
// can be a line of JSON too, but cannot start with a NUL.
func (r Reply) Write(w io.Writer) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = w.Write(append(append([]byte{0}, raw...), '\n'))
	return err
}

// whileOpen reads replies and ends the run when the controller disconnects,
// including while the engine is waiting for an input. It asks one at a time.
func whileOpen(ctx context.Context, in io.Reader) (context.Context, <-chan Reply) {
	ctx, cancel := context.WithCancelCause(ctx)
	replies := make(chan Reply)
	go func() {
		defer cancel(ErrInputEnded)
		reader := bufio.NewReader(in)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			if line[0] != 0 {
				continue // the sudo password
			}
			var reply Reply
			if json.Unmarshal(line[1:], &reply) != nil {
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

// Run executes "plan", "apply" or "import" in the selected state with the
// input file at inputPath, which it deletes once read.
//
// The controller keeps in open for as long as the run is to go on. It closes
// it to stop the run, and in ends as well when the controller dies or the
// connection breaks: a run nobody waits for does not go on, holding the
// host's lock. This needs no process ID, which could name another process by
// the time a signal arrives, and no second command on the host.
func Run(ctx context.Context, command, inputPath, stateName string, in io.Reader, w io.Writer) error {
	ctx, replies := whileOpen(ctx, in)
	// Once the connection is broken, writing to it must fail, not kill the
	// agent while it stops. Ignoring the signal instead would make every
	// command the agent runs ignore it.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	raw, err := os.ReadFile(inputPath)
	os.Remove(inputPath)
	if err != nil {
		return send(w, Message{Error: fmt.Sprintf("read input: %v", err)})
	}
	if err := hostenv.Set(); err != nil {
		return send(w, Message{Error: err.Error()})
	}
	var input Input
	if err := json.Unmarshal(raw, &input); err != nil {
		return send(w, Message{Error: fmt.Sprintf("parse input: %v", err)})
	}
	for i, b := range input.Providers {
		input.Providers[i].Path = filepath.Join(filepath.Dir(inputPath), ProviderFile(b.SHA256))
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
