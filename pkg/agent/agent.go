// Package agent is the host side of a remote run. The controller copies the
// tend binary to the host and runs `tend agent <command>`; the agent runs the
// engine locally and answers with JSON lines on stdout.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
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
}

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

// Run executes "plan", "apply" or "import" with the input file at inputPath,
// which it deletes once read.
func Run(ctx context.Context, command, inputPath string, w io.Writer) error {
	hostEnv()
	raw, err := os.ReadFile(inputPath)
	os.Remove(inputPath)
	if err != nil {
		return send(w, Message{Error: fmt.Sprintf("read input: %v", err)})
	}
	var in Input
	if err := json.Unmarshal(raw, &in); err != nil {
		return send(w, Message{Error: fmt.Sprintf("parse input: %v", err)})
	}
	e := &engine.Engine{
		Registry: resources.Registry(),
		Store:    state.Store{Dir: state.DefaultDir},
		OnEvent:  func(ev engine.Event) { send(w, Message{Event: &ev}) },
	}
	if in.Graph == nil {
		return send(w, Message{Error: "input has no graph"})
	}
	if command == "import" {
		imported, err := e.Import(ctx, in.Graph, in.Import)
		if err != nil {
			return send(w, Message{Error: err.Error()})
		}
		return send(w, Message{Imported: imported})
	}
	var p *engine.Plan
	switch command {
	case "plan":
		p, err = e.Plan(ctx, in.Graph)
	case "apply":
		p, err = e.Apply(ctx, in.Graph, in.Approved)
	default:
		return fmt.Errorf("unknown agent command %q", command)
	}
	if err != nil {
		return send(w, Message{Error: err.Error(), PlanChanged: errors.Is(err, engine.ErrPlanChanged)})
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
