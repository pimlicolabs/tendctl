package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/fleet"
)

// addFleet adds the flags of a command that can run on a whole fleet.
func (f *flags) addFleet(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&f.fleet, "fleet", "f", "", "manage the hosts of a fleet file, instead of one host")
	cmd.Flags().StringSliceVar(&f.on, "on", nil, "with a fleet file: only this host, or the hosts of this group; repeat it, or separate names with commas")
	cmd.Flags().IntVar(&f.parallel, "parallel", 10, "with a fleet file: how many hosts to work on at a time")
}

// checkFleet reports whether cmd runs on a fleet, and refuses flags that do
// not go together. An empty value is not a missing flag: --on "$HOSTS" without
// HOSTS must not mean every host, nor -f "$FLEET" this machine.
func (f *flags) checkFleet(cmd *cobra.Command) (bool, error) {
	given := cmd.Flags().Changed
	if !given("fleet") {
		for _, name := range []string{"on", "parallel", "keep-going"} {
			if given(name) {
				return false, fmt.Errorf("--%s needs a fleet file, given with -f", name)
			}
		}
		return false, nil
	}
	for _, name := range []string{"config", "var", "host", "container", "state-dir"} {
		if given(name) {
			return false, fmt.Errorf("--%s cannot be used with -f: the fleet file says how each host is reached and what it gets", name)
		}
	}
	for _, name := range []string{"json", "plan"} {
		if given(name) {
			return false, fmt.Errorf("--%s cannot be used with -f", name)
		}
	}
	switch {
	case f.fleet == "":
		return false, errors.New("-f names no fleet file")
	case given("on") && len(f.on) == 0:
		return false, errors.New("--on names no host")
	case f.parallel < 1:
		return false, errors.New("--parallel must be at least 1")
	}
	return true, nil
}

// openFleet reads the fleet file and returns a run over the hosts that the
// flags select. It connects to none of them yet.
func (f *flags) openFleet() (*fleet.Run, error) {
	file, diags := fleet.Load(f.fleet)
	printDiags(nil, diags)
	if diags.HasErrors() {
		return nil, &exitError{code: 1, msg: "the fleet file has errors"}
	}
	hosts, err := file.Select(f.on)
	if err != nil {
		return nil, err
	}
	binary, err := f.agentBinary()
	if err != nil {
		return nil, err
	}
	providers, err := f.releases()
	if err != nil {
		return nil, err
	}
	return fleet.Open(hosts, fleet.Options{
		Binary:       binary,
		Providers:    providers,
		SSHOptions:   f.sshOpts,
		SudoPassword: os.Getenv("TEND_SUDO_PASSWORD"),
		Parallel:     f.parallel,
		KeepGoing:    f.keepGoing,
	}), nil
}

// planFleet plans every selected host and shows the plans.
func (f *flags) planFleet(ctx context.Context, detailed bool) error {
	run, err := f.openFleet()
	if err != nil {
		return err
	}
	defer run.Close()
	results := run.Plan(ctx)
	if err := cutShort(ctx, results); err != nil {
		return err
	}
	renderPlans(os.Stdout, results, terminalWidth(os.Stdout))
	return ended(results, detailed)
}

// applyFleet plans every selected host, asks once, and applies the plans.
func (f *flags) applyFleet(ctx context.Context, yes bool) error {
	run, err := f.openFleet()
	if err != nil {
		return err
	}
	defer run.Close()
	results := run.Plan(ctx)
	if err := cutShort(ctx, results); err != nil {
		return err
	}
	renderPlans(os.Stdout, results, terminalWidth(os.Stdout))
	todo := toApply(results)
	if len(todo) == 0 {
		return ended(results, false)
	}
	if out := failed(results); len(out) > 0 {
		fmt.Printf("Left out, because they failed: %s.\n", names(out))
	}
	// What only updates tend's records needs no approval.
	if n := changing(todo); n > 0 && !yes {
		if err := approve(ctx, os.Stdin, os.Stdout, term.IsTerminal(int(os.Stdin.Fd())), question(n)); err != nil {
			return err
		}
	}
	fmt.Println()
	prefix := prefixes(todo)
	run.Apply(ctx, func(h *fleet.Host, ev engine.Event) {
		var text strings.Builder
		renderEvent(&text, ev)
		renderLines(os.Stdout, prefix[h], text.String())
	}, func(res *fleet.Result) {
		text := "Apply complete.\n"
		if res.Err != nil {
			text = "Apply failed.\n"
		}
		renderLines(os.Stdout, prefix[res.Host], text)
	})
	renderApplied(os.Stdout, results)
	return ended(results, false)
}

// factsFleet prints the facts of the selected hosts that answer, by name, and
// on standard error why the others do not.
func (f *flags) factsFleet(ctx context.Context) error {
	run, err := f.openFleet()
	if err != nil {
		return err
	}
	defer run.Close()
	results := run.Facts(ctx)
	if err := cutShort(ctx, results); err != nil {
		return err
	}
	out := map[string]facts.Facts{}
	for _, res := range results {
		if res.Err == nil {
			out[res.Host.Name] = res.Facts
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return err
	}
	if out := failed(results); len(out) > 0 {
		renderSections(os.Stderr, out, terminalWidth(os.Stderr))
		return &exitError{code: exitCode(results, false), msg: fmt.Sprintf("%d of %s failed: %s", len(out), hostCount(len(results)), names(out))}
	}
	return nil
}

// cutShort returns the error of a run that a signal ended before it was through
// with every host, and before it changed any.
func cutShort(ctx context.Context, results []*fleet.Result) error {
	for _, res := range results {
		if _, ok := errors.AsType[cancelled](res.Err); ok {
			return fmt.Errorf("%w: nothing was changed", context.Cause(ctx))
		}
	}
	return nil
}

// ended ends a command whose output has said everything.
func ended(results []*fleet.Result, detailed bool) error {
	if code := exitCode(results, detailed); code != 0 {
		return &exitError{code: code}
	}
	return nil
}
