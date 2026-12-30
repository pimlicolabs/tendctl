// Package cli is the CLI around the tend SDK: every command is one SDK call
// plus rendering.
package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/hashicorp/hcl/v2"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/fleet"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/state"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// exitError ends the program with a status code after its message.
type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

// cancelled ends the context of a command that a signal stops.
type cancelled struct{ signal syscall.Signal }

func (cancelled) Error() string { return "cancelled" }

// untilSignal returns a context that ends at the first Ctrl-C or SIGTERM. A
// second one ends tend itself, at once.
func untilSignal() context.Context {
	ctx, cancel := context.WithCancelCause(context.Background())
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		s := <-signals
		signal.Stop(signals)
		fmt.Fprintln(os.Stderr, "\nStopping. Press Ctrl-C again to quit without waiting for that.")
		cancel(cancelled{s.(syscall.Signal)})
	}()
	return ctx
}

// Run runs the command line in os.Args and returns the exit code.
func Run(version string) int {
	err := Root(version).ExecuteContext(untilSignal())
	if err == nil {
		return 0
	}
	var ee *exitError
	if errors.As(err, &ee) {
		if ee.msg != "" {
			fmt.Fprintln(os.Stderr, "Error:", ee.msg)
		}
		return ee.code
	}
	fmt.Fprintln(os.Stderr, "Error:", err)
	if c, ok := errors.AsType[cancelled](err); ok {
		return exitSignal + int(c.signal)
	}
	switch {
	case errors.Is(err, target.ErrUnreachable):
		return exitUnreachable
	case errors.Is(err, engine.ErrPlanChanged):
		return exitPlanChanged
	}
	return 1
}

// Exit codes besides 0 (success) and 1 (error). plan --detailed-exitcode
// exits 2 when an apply has something to do.
const (
	exitChanges     = 2
	exitUnreachable = 3 // the host could not be reached; retrying may help
	exitPlanChanged = 4 // apply --plan: the host no longer produces the saved plan
	// Plus the signal's number, 130 for Ctrl-C: cancelled, as a shell reports
	// a command that a signal ended.
	exitSignal = 128
)

// flags shared by the commands that load a config or reach a host.
type flags struct {
	dirs      []string
	vars      []string
	host      string
	sshOpts   []string
	container string
	state     string
	stateDir  string
	agentBins []string
	providers []string
	// found is what releases returns.
	found *provider.Releases

	fleet     string
	on        []string
	parallel  int
	keepGoing bool
	// reveal is set by --show-sensitive.
	reveal bool
	// one is the host of the fleet file that a command for one host works on.
	// Its config is applied to container instead when that is set, for test.
	one *fleet.Host
}

func (f *flags) addConfig(cmd *cobra.Command) {
	cmd.Flags().StringArrayVarP(&f.dirs, "config", "c", []string{"."}, "config directory; repeat to layer directories into one graph")
	cmd.Flags().StringArrayVar(&f.vars, "var", nil, "set a variable: --var name=value, with a list, map or object as JSON (or set TEND_VAR_name in the environment)")
	f.addProvider(cmd)
}

func (f *flags) addProvider(cmd *cobra.Command) {
	cmd.Flags().StringArrayVar(&f.providers, "provider", nil, "use a provider from this directory, such as one that you built, in place of the release that the config declares: --provider name=./dir")
}

func (f *flags) addTarget(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.host, "host", "", "manage a host over SSH (an ssh destination: host, user@host or a config alias)")
	cmd.Flags().StringArrayVar(&f.sshOpts, "ssh-option", nil, "extra ssh argument, such as --ssh-option=-p --ssh-option=2222 (with a fleet file, relative paths start in the directory of that file)")
	cmd.Flags().StringVar(&f.container, "container", "", "manage a running Docker container")
	cmd.Flags().StringVar(&f.stateDir, "state-dir", "", "root directory for all states and their lock on a local run only (default /var/lib/tend)")
	f.addAgentBinary(cmd)
}

func addState(cmd *cobra.Command, name *string) {
	cmd.Flags().StringVar(name, "state", state.DefaultName, "name of the state to use on each host")
	cmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		return state.ValidateName(*name)
	}
}

func (f *flags) addAgentBinary(cmd *cobra.Command) {
	cmd.Flags().StringArrayVar(&f.agentBins, "agent-binary", nil, "tend binary for the hosts of another platform than this machine's: --agent-binary darwin/arm64=./tend-darwin-arm64 for Macs; repeat for more platforms")
}

// addReveal adds --show-sensitive to a command that shows what then.
func (f *flags) addReveal(cmd *cobra.Command, what string) {
	cmd.Flags().BoolVar(&f.reveal, "show-sensitive", false, "show sensitive values "+what+"; only on a terminal")
}

// isTerminal is replaced by unit tests.
var isTerminal = func(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// checkReveal refuses --show-sensitive where what is printed stays: in a file, a
// pipe or a log. json and saved say that the command has that flag.
func (f *flags) checkReveal(json, saved bool) error {
	switch {
	case !f.reveal:
		return nil
	case json:
		return errors.New("--show-sensitive cannot be used with --json: a saved plan holds no sensitive values")
	case saved:
		return errors.New("--show-sensitive cannot be used with --plan: a saved plan holds no sensitive values")
	case !isTerminal(os.Stdout) || !isTerminal(os.Stderr): // which has the errors
		return errors.New("--show-sensitive shows sensitive values only on a terminal, and the output or the errors go elsewhere")
	}
	return nil
}

func (f *flags) varMap() (map[string]string, error) {
	m := map[string]string{}
	for _, v := range f.vars {
		k, val, ok := strings.Cut(v, "=")
		if !ok {
			// Not what it is: that can be a value without its name.
			return nil, errors.New("--var: expected name=value")
		}
		m[k] = val
	}
	return m, nil
}

// releases returns what finds the providers of configs: those that the flags
// name are used in place of what a config declares.
func (f *flags) releases() (*provider.Releases, error) {
	if f.found != nil {
		return f.found, nil
	}
	out := &provider.Releases{
		Overrides: map[string]*provider.Release{},
		// As GitHub's own command does.
		GitHubToken: cmp.Or(os.Getenv("GH_TOKEN"), os.Getenv("GITHUB_TOKEN")),
		Log:         func(line string) { fmt.Fprintln(os.Stderr, line) },
	}
	for _, p := range f.providers {
		name, dir, ok := strings.Cut(p, "=")
		if !ok {
			return nil, fmt.Errorf("--provider %q: expected name=directory", p)
		}
		r, err := provider.OpenRelease(name, dir)
		if err != nil {
			return nil, fmt.Errorf("--provider %s: %w", name, err)
		}
		out.Overrides[name] = r
	}
	f.found = out
	return out, nil
}

// agentBinary finds the tend binary for a host.
func (f *flags) agentBinary() (target.AgentBinary, error) {
	bins := map[string]string{}
	for _, b := range f.agentBins {
		k, v, ok := strings.Cut(b, "=")
		if !ok {
			return nil, fmt.Errorf("--agent-binary %q: expected os/arch=path", b)
		}
		bins[k] = v
	}
	return target.SelfBinary(bins), nil
}

// target builds the target the flags name. Over SSH, a login user that is
// not root uses sudo with the password in TEND_SUDO_PASSWORD, or without a
// password when it is unset.
func (f *flags) target() (target.Target, error) {
	binary, err := f.agentBinary()
	if err != nil {
		return nil, err
	}
	providers, err := f.releases()
	if err != nil {
		return nil, err
	}
	switch {
	case f.host != "" && f.container != "":
		return nil, errors.New("--host and --container cannot be used together")
	case f.host != "":
		return &target.Remote{
			State:        f.state,
			Transport:    &target.SSH{Destination: f.host, Options: f.sshOpts},
			Binary:       binary,
			SudoPassword: os.Getenv("TEND_SUDO_PASSWORD"),
			Providers:    providers,
			Reveal:       f.reveal,
		}, nil
	case f.container != "":
		return &target.Remote{State: f.state, Transport: &target.Docker{Container: f.container}, Binary: binary, Providers: providers, Reveal: f.reveal}, nil
	case f.one != nil:
		t, err := f.one.Target(f.fleetOptions(binary, providers))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.one.Name, err)
		}
		return t, nil
	}
	return &target.Local{State: f.state, StateDir: f.stateDir, Providers: providers, Reveal: f.reveal}, nil
}

// load evaluates the config; nil facts only checks it.
func (f *flags) load(ctx context.Context, fs *facts.Facts) (*graph.Graph, error) {
	res, err := f.result(ctx, fs)
	if err != nil {
		return nil, err
	}
	return res.Graph, nil
}

// result is load, with what else is known about the config.
func (f *flags) result(ctx context.Context, fs *facts.Facts) (*config.Result, error) {
	vars, err := f.varMap()
	if err != nil {
		return nil, err
	}
	providers, err := f.releases()
	if err != nil {
		return nil, err
	}
	if f.one != nil {
		res, diags := f.one.Config(fs, providers.Types(ctx))
		printDiags(res.Files, diags)
		if diags.HasErrors() {
			return nil, &exitError{code: 1, msg: f.one.Name + ": " + fleet.ErrConfig.Error()}
		}
		return res, nil
	}
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if name, val, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, "TEND_VAR_") {
			env[strings.TrimPrefix(name, "TEND_VAR_")] = val
		}
	}
	res, diags := config.Load(config.Options{Dirs: f.dirs, Vars: vars, EnvVars: env, Facts: fs, Registry: resources.Registry(), Providers: providers.Types(ctx)})
	var files map[string]*hcl.File
	if res != nil {
		files = res.Files
	}
	printDiags(files, diags)
	if diags.HasErrors() {
		return nil, &exitError{code: 1, msg: "the config has errors"}
	}
	return res, nil
}

// printDiags prints diagnostics on standard error, with the lines of files that
// they are about.
func printDiags(files map[string]*hcl.File, diags hcl.Diagnostics) {
	w := hcl.NewDiagnosticTextWriter(os.Stderr, files, uint(terminalWidth(os.Stderr)), term.IsTerminal(int(os.Stderr.Fd())))
	w.WriteDiagnostics(diags)
}

// terminalWidth is how wide to print on out: as its terminal, or 100.
func terminalWidth(out *os.File) int {
	if width, _, err := term.GetSize(int(out.Fd())); err == nil && width > 0 {
		return width
	}
	return 100
}

// Root returns the tend command.
func Root(version string) *cobra.Command {
	root := &cobra.Command{
		Use:           "tend",
		Version:       version,
		Short:         "Declarative, stateful configuration for Linux hosts and Macs",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(planCmd(), applyCmd(), importCmd(), validateCmd(), fmtCmd(), schemaCmd(), factsCmd(), hostsCmd(), testCmd(), agentCmd())
	return root
}
