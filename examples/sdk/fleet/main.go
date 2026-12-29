// Command fleet plans the hosts of a fleet file side by side, and applies the
// plans with -apply. With -save it writes the plans to a file for review, and
// with -plan it applies exactly those.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"

	"github.com/hashicorp/hcl/v2"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/fleet"
)

func main() {
	path := flag.String("fleet", "fleet.hcl", "the fleet file")
	apply := flag.Bool("apply", false, "apply the plans")
	save := flag.String("save", "", "write the plans to this file")
	saved := flag.String("plan", "", "apply the plans in this file")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var err error
	if *saved != "" {
		err = applySaved(ctx, *path, *saved)
	} else {
		err = plan(ctx, *path, flag.Args(), *save, *apply)
	}
	if err != nil {
		log.Fatal(err)
	}
}

var options = fleet.Options{
	Binary:       agentBinary,
	SudoPassword: os.Getenv("SUDO_PASSWORD"),
	Parallel:     10,
}

// load reads the fleet file, and prints what is wrong with it.
func load(path string) (*fleet.Fleet, error) {
	file, diags := fleet.Load(path)
	hcl.NewDiagnosticTextWriter(os.Stderr, nil, 80, false).WriteDiagnostics(diags)
	if diags.HasErrors() {
		return nil, errors.New("the fleet file has errors")
	}
	return file, nil
}

// plan plans the hosts that on names, by their own name or that of a group, or
// all of them.
func plan(ctx context.Context, path string, on []string, save string, apply bool) error {
	file, err := load(path)
	if err != nil {
		return err
	}
	hosts, err := file.Select(on)
	if err != nil {
		return err
	}
	run := fleet.Open(hosts, options)
	defer run.Close()

	results := run.Plan(ctx)
	for _, r := range results {
		if r.Err == nil { // report has the others
			fmt.Printf("%s: %d changes\n", r.Host.Name, len(r.Plan.Changes))
		}
	}
	if save != "" {
		raw, err := json.MarshalIndent(fleet.Save(results), "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(save, raw, 0o600); err != nil {
			return err
		}
	}
	if apply {
		results = run.Apply(ctx, onEvent, onDone)
	}
	return report(results)
}

// applySaved applies the plans in file to the hosts that it has.
func applySaved(ctx context.Context, path, file string) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	saved := &fleet.SavedPlan{}
	if err := json.Unmarshal(raw, saved); err != nil {
		return err
	}
	inventory, err := load(path)
	if err != nil {
		return err
	}
	hosts, err := inventory.SelectSaved(saved)
	if err != nil {
		return err
	}
	run := fleet.Open(hosts, options)
	defer run.Close()
	run.Approve(ctx, saved)
	return report(run.Apply(ctx, onEvent, onDone))
}

// onEvent and onDone are called one at a time, whichever hosts they are about.
func onEvent(h *fleet.Host, ev engine.Event) {
	if ev.Kind == "done" {
		fmt.Printf("%s: %s %s\n", h.Name, ev.Action, ev.Address)
	}
}

func onDone(r *fleet.Result) {
	if r.Applied {
		fmt.Printf("%s: applied\n", r.Host.Name)
	}
}

// report says what went wrong with each host.
func report(results []*fleet.Result) error {
	failed := 0
	for _, r := range results {
		if r.Err == nil {
			continue
		}
		failed++
		fmt.Printf("%s: %v\n", r.Host.Name, r.Err)
		if errors.Is(r.Err, fleet.ErrConfig) {
			hcl.NewDiagnosticTextWriter(os.Stdout, r.Files, 80, false).WriteDiagnostics(r.Diags)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d hosts failed", failed, len(results))
	}
	return nil
}

func agentBinary(goos, goarch string) (string, error) {
	return fmt.Sprintf("bin/tend-%s-%s", goos, goarch), nil
}
