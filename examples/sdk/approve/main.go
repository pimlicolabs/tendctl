// Command approve splits a change in two: one run plans it and writes the plan
// to a file, another applies exactly that plan, once somebody has read it.
//
//	approve plan web plan.json
//	approve apply web plan.json
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

func main() {
	if len(os.Args) != 4 {
		log.Fatal("usage: approve plan|apply <container> <plan.json>")
	}
	if err := run(os.Args[1], os.Args[2], os.Args[3]); err != nil {
		log.Fatal(err)
	}
}

func run(command, container, file string) error {
	g, err := desired()
	if err != nil {
		return err
	}
	t := &target.Remote{Transport: &target.Docker{Container: container}, Binary: agentBinary}
	defer t.Close()

	// Ctrl-C ends the context, which stops the run on the host too.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if command == "apply" {
		return apply(ctx, t, g, file)
	}
	return plan(ctx, t, g, file)
}

func desired() (*graph.Graph, error) {
	g := &graph.Graph{}
	return g, errors.Join(
		g.Add("directory", "app", resources.DirectorySpec{Path: "/srv/app"}),
		g.Add("file", "env", resources.FileSpec{Path: "/srv/app/app.env", Content: "PORT=3000\nWORKERS=4\n"}),
	)
}

func plan(ctx context.Context, t target.Target, g *graph.Graph, file string) error {
	p, err := t.Plan(ctx, g)
	if err != nil {
		return err
	}
	show(os.Stdout, p)
	if err := p.Err(); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(file, append(raw, '\n'), 0o600) // it can quote what is on the host
}

func apply(ctx context.Context, t target.Target, g *graph.Graph, file string) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	approved := &engine.Plan{}
	if err := json.Unmarshal(raw, approved); err != nil {
		return err
	}
	if approved.Done() {
		fmt.Println("Nothing to do.")
		return nil
	}
	_, err = t.Apply(ctx, g, approved, func(ev engine.Event) {
		switch ev.Kind {
		case "start":
			fmt.Printf("%s: %s...\n", ev.Address, ev.Action)
		case "log":
			fmt.Printf("%s: %s\n", ev.Address, ev.Message)
		}
	})
	if errors.Is(err, engine.ErrPlanChanged) {
		return fmt.Errorf("nothing was applied, approve a new plan: %w", err)
	}
	return err
}

// show prints a plan for the person who approves it.
func show(w io.Writer, p *engine.Plan) {
	for _, d := range p.Drift {
		switch {
		case d.Reason != "": // not as it was, or it could not be read
			fmt.Fprintf(w, "%s: %s\n", d.Address, d.Reason)
		case d.Gone:
			fmt.Fprintf(w, "changed by hand: %s was deleted\n", d.Address)
		default:
			fmt.Fprintf(w, "changed by hand: %s\n", d.Address)
		}
	}
	for _, c := range p.Changes {
		fmt.Fprintf(w, "%s %s (%s)\n", c.Action, c.Address, c.ID)
		if c.Action == engine.Replace {
			fmt.Fprintf(w, "    %s the old one (%s)\n", c.OldAction, c.OldID)
		}
		if len(c.Takes) > 0 {
			fmt.Fprintf(w, "    deletes with it: %s\n", strings.Join(c.Takes, ", "))
		}
		if c.Action == engine.Update || c.Adopt { // otherwise all of it is new
			for _, d := range c.Diff {
				fmt.Fprintf(w, "    %s: %v -> %v\n", d.Attr, d.Old, d.New)
			}
		}
		switch {
		case c.Sensitive:
			fmt.Fprintln(w, "    content: (sensitive)")
		case c.TextDiff != "":
			fmt.Fprintln(w, "    "+strings.ReplaceAll(strings.TrimSpace(c.TextDiff), "\n", "\n    "))
		}
	}
	for _, n := range p.Notes {
		fmt.Fprintf(w, "note: %s: %s\n", n.Address, n.Message)
	}
	fmt.Fprintf(w, "%d changes\n", len(p.Changes))
}

func agentBinary(goos, goarch string) (string, error) {
	return fmt.Sprintf("bin/tend-%s-%s", goos, goarch), nil
}
