package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/fleet"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// addFleet adds the flags of a command that can run on a whole fleet.
func (f *flags) addFleet(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&f.fleet, "fleet", "f", "", "manage the hosts of a fleet file, instead of one host")
	cmd.Flags().StringArrayVar(&f.on, "on", nil, "with a fleet file: only this host, or the hosts of this group; repeat it, or separate names with commas")
	cmd.Flags().IntVar(&f.parallel, "parallel", 10, "with a fleet file: how many hosts to work on at a time")
}

// addOne adds the flags of a command that can work on one host of a fleet.
func (f *flags) addOne(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&f.fleet, "fleet", "f", "", "take the host, its config and its values from a fleet file")
	cmd.Flags().StringArrayVar(&f.on, "on", nil, "with a fleet file: the host, which must be named")
}

// errNoFleetFile is that of -f "$FLEET" without FLEET, which must not pass for
// a command without -f.
var errNoFleetFile = errors.New("-f names no fleet file")

// checkFleet reports whether cmd runs on a fleet, and refuses flags that do
// not go together. As with -f, --on "$HOSTS" without HOSTS must not mean every
// host, nor --plan "$PLAN" that nothing was reviewed.
func (f *flags) checkFleet(cmd *cobra.Command) (bool, error) {
	given := cmd.Flags().Changed
	if !given("fleet") {
		for _, name := range []string{"on", "parallel", "keep-going"} {
			if given(name) {
				return false, fmt.Errorf("--%s needs a fleet file, given with -f", name)
			}
		}
		for _, c := range [][2]string{{"host", "on that host"}, {"container", "in that container"}} {
			if given("state-dir") && given(c[0]) {
				return false, fmt.Errorf("--state-dir cannot be used with --%s: the state of such a run is %s, in %s", c[0], c[1], state.DefaultDir)
			}
		}
		return false, nil
	}
	for _, c := range [][2]string{
		{"config", "set config in the fleet file, on a host or a group"},
		{"var", "set vars in the fleet file, on a host or a group"},
		{"host", "pick hosts of the fleet file with --on"},
		{"container", "pick hosts of the fleet file with --on"},
		{"state-dir", "each host of a fleet has its state in " + state.DefaultDir},
	} {
		if given(c[0]) {
			return false, fmt.Errorf("--%s cannot be used with -f: %s", c[0], c[1])
		}
	}
	switch {
	case f.fleet == "":
		return false, errNoFleetFile
	case given("plan") && cmd.Flag("plan").Value.String() == "":
		return false, errors.New("--plan names no file")
	case given("on") && strings.TrimSpace(strings.Join(f.on, "")) == "":
		return false, errors.New("--on names no host or group")
	case given("parallel") && f.parallel < 1:
		return false, errors.New("--parallel must be at least 1")
	}
	return true, nil
}

// hosts reads the fleet file and returns the hosts that the flags select. For
// the apply of a saved plan these are its hosts, unless --on is given.
func (f *flags) hosts(saved *fleet.SavedPlan) ([]*fleet.Host, error) {
	file, diags := fleet.Load(f.fleet)
	printDiags(nil, diags)
	if diags.HasErrors() {
		return nil, &exitError{code: 1, msg: "the fleet file has errors"}
	}
	if saved != nil && len(f.on) == 0 {
		return file.SelectSaved(saved)
	}
	return file.Select(splitNames(f.on))
}

// splitNames returns the names in the values of --on. White space separates
// them as commas do, so that a list that tend printed, or a file with a name on
// each line, can be given as it is. Nothing between two commas stays a name,
// which no host has: it can come from a variable that is not set.
func splitNames(values []string) []string {
	var names []string
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if in := strings.Fields(part); len(in) > 0 {
				names = append(names, in...)
			} else {
				names = append(names, "")
			}
		}
	}
	return names
}

// openFleet returns a run over what hosts returns. It connects to none of them
// yet.
func (f *flags) openFleet(saved *fleet.SavedPlan) (*fleet.Run, error) {
	hosts, err := f.hosts(saved)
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
	return fleet.Open(hosts, f.fleetOptions(binary, providers)), nil
}

func (f *flags) fleetOptions(binary target.AgentBinary, providers *provider.Releases) fleet.Options {
	return fleet.Options{
		State:        f.state,
		Binary:       binary,
		Providers:    providers,
		SSHOptions:   f.sshOpts,
		SudoPassword: os.Getenv("TEND_SUDO_PASSWORD"),
		Parallel:     f.parallel,
		KeepGoing:    f.keepGoing,
		Reveal:       f.reveal,
	}
}

// pickOne sets the host that a command for one host works on, when cmd is given
// a fleet file. It reaches nothing.
func (f *flags) pickOne(cmd *cobra.Command) error {
	onFleet, err := f.checkFleet(cmd)
	if err != nil || !onFleet {
		return err
	}
	// Also when the file has only one: it can get another one later.
	if len(f.on) == 0 {
		return errors.New("name one host with --on")
	}
	hosts, err := f.hosts(nil)
	if err != nil {
		return err
	}
	if len(hosts) != 1 {
		return fmt.Errorf("name one host with --on, not %s", hostCount(len(hosts)))
	}
	f.one = hosts[0]
	return nil
}

// planFleet plans every selected host and shows the plans. As JSON they are a
// saved plan, and what is wrong with the hosts goes to standard error.
func (f *flags) planFleet(ctx context.Context, asJSON, detailed bool) error {
	run, err := f.openFleet(nil)
	if err != nil {
		return err
	}
	defer run.Close()
	results := run.Plan(ctx)
	if err := cutShort(ctx, os.Stderr, results); err != nil {
		return err
	}
	if asJSON {
		if err := printJSON(fleet.Save(results)); err != nil {
			return err
		}
		renderTrouble(os.Stderr, results, terminalWidth(os.Stderr))
		return endedNaming(results, detailed)
	}
	renderPlans(os.Stdout, results, terminalWidth(os.Stdout))
	return ended(results, detailed)
}

// applyFleet plans every selected host, asks once, and applies the plans. Those
// saved in planFile, unless it is empty, are approved: they take the place of
// planning and asking.
func (f *flags) applyFleet(ctx context.Context, yes bool, planFile string) error {
	var saved *fleet.SavedPlan
	if planFile != "" {
		var err error
		if saved, err = readFleetPlan(planFile); err != nil {
			return err
		}
	}
	run, err := f.openFleet(saved)
	if err != nil {
		return err
	}
	defer run.Close()
	var results []*fleet.Result
	if saved != nil {
		results = run.Approve(ctx, saved)
	} else {
		results = run.Plan(ctx)
	}
	if err := cutShort(ctx, os.Stderr, results); err != nil {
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
	if n := changing(todo); n > 0 && !yes && saved == nil {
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
		renderDone(os.Stdout, prefix[res.Host], res)
	})
	renderApplied(os.Stdout, results)
	return ended(results, false)
}

// factsFleet prints the facts of the selected hosts that answer, by name, and
// on standard error why the others do not.
func (f *flags) factsFleet(ctx context.Context) error {
	run, err := f.openFleet(nil)
	if err != nil {
		return err
	}
	defer run.Close()
	results := run.Facts(ctx)
	if err := cutShort(ctx, os.Stderr, results); err != nil {
		return err
	}
	out := map[string]facts.Facts{}
	for _, res := range results {
		if res.Err == nil {
			out[res.Host.Name] = res.Facts
		}
	}
	if err := printJSON(out); err != nil {
		return err
	}
	renderTrouble(os.Stderr, results, terminalWidth(os.Stderr))
	return endedNaming(results, false)
}

// validateFleet checks the config of every host without connecting to it, and
// prints on standard error what is wrong with them.
func (f *flags) validateFleet(ctx context.Context) error {
	hosts, err := f.hosts(nil)
	if err != nil {
		return err
	}
	providers, err := f.releases()
	if err != nil {
		return err
	}
	var results []*fleet.Result
	for _, h := range hosts {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		c, diags := h.Config(nil, providers.Types(ctx))
		res := &fleet.Result{Host: h, Diags: diags, Files: c.Files}
		if diags.HasErrors() {
			res.Err = fleet.ErrConfig
		}
		results = append(results, res)
	}
	renderTrouble(os.Stderr, results, terminalWidth(os.Stderr))
	if err := endedNaming(results, false); err != nil {
		return err
	}
	fmt.Printf("The fleet is valid: %s.\n", hostCount(len(hosts)))
	return nil
}

func hostsCmd() *cobra.Command {
	var f flags
	cmd := &cobra.Command{
		Use:   "hosts",
		Short: "List the hosts of a fleet file, or what some of them get",
		Long: "List the hosts of a fleet file: how each is reached, and its groups. With --on, show what\n" +
			"each of these hosts gets: its config directories and the group that each comes from, and\n" +
			"the variables of its config, with their values and where each is written. The value of a\n" +
			"variable that the fleet file reads from the environment is not shown, and neither is a\n" +
			"sensitive one without --show-sensitive. It connects to no host.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := f.checkFleet(cmd); err != nil {
				return err
			}
			if err := f.checkReveal(false, false); err != nil {
				return err
			}
			hosts, err := f.hosts(nil)
			if err != nil {
				return err
			}
			if len(f.on) == 0 {
				renderHosts(os.Stdout, hosts, f.reveal)
				return nil
			}
			providers, err := f.releases()
			if err != nil {
				return err
			}
			results, vars := variablesOf(hosts, providers.Types(cmd.Context()))
			renderDetails(os.Stdout, results, vars, f.reveal, terminalWidth(os.Stdout))
			if bad := failed(results); len(bad) > 0 {
				fmt.Println() // the error is not about the last host
				return &exitError{code: 1, msg: someFailed(bad, len(hosts))}
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&f.fleet, "fleet", "f", "", "the fleet file")
	cmd.MarkFlagRequired("fleet")
	cmd.Flags().StringArrayVar(&f.on, "on", nil, "show what this host gets, or each host of this group; repeat it, or separate names with commas")
	f.addProvider(cmd)
	f.addReveal(cmd, "in clear")
	return cmd
}

// variablesOf evaluates the variables of each host's config without connecting
// to it. A host has failed when not every one got a value. Other errors of its
// config change nothing in what it gets.
func variablesOf(hosts []*fleet.Host, providers func(graph.Provider) (resource.Registry, error)) ([]*fleet.Result, map[*fleet.Host][]config.Variable) {
	var results []*fleet.Result
	vars := map[*fleet.Host][]config.Variable{}
	for _, h := range hosts {
		c, diags := h.Config(nil, providers)
		res := &fleet.Result{Host: h, Diags: diags, Files: c.Files}
		if vars[h] = c.Variables; c.Variables == nil {
			res.Err = fleet.ErrConfig
		}
		results = append(results, res)
	}
	return results, vars
}

// cutShort returns the error of a run that a signal ended before it was through
// with every host, and before it changed any. It prints on w which hosts those
// are: one of them may never answer.
func cutShort(ctx context.Context, w io.Writer, results []*fleet.Result) error {
	left := where(results, func(res *fleet.Result) bool {
		_, ok := errors.AsType[cancelled](res.Err)
		return ok
	})
	if len(left) == 0 {
		return nil
	}
	fmt.Fprintf(w, "Not finished: %s\n", names(left))
	return fmt.Errorf("%w: nothing was changed", context.Cause(ctx))
}

// ended ends a command whose output has said everything.
func ended(results []*fleet.Result, detailed bool) error {
	if code := exitCode(results, detailed); code != 0 {
		return &exitError{code: code}
	}
	return nil
}

// endedNaming is ended for output that does not say which hosts failed.
func endedNaming(results []*fleet.Result, detailed bool) error {
	if bad := failed(results); len(bad) > 0 {
		return &exitError{code: exitCode(results, detailed), msg: someFailed(bad, len(results))}
	}
	return ended(results, detailed)
}
