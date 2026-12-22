// Package cli is the CLI around the tend SDK: every command is one SDK call
// plus rendering.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// exitError ends the program with a status code after its message.
type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

// Run runs the command line in os.Args and returns the exit code.
func Run(version string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err := Root(version).ExecuteContext(ctx)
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
)

// flags shared by the commands that load a config or reach a host.
type flags struct {
	dirs      []string
	vars      []string
	host      string
	sshOpts   []string
	container string
	stateDir  string
	agentBins []string
}

func (f *flags) addConfig(cmd *cobra.Command) {
	cmd.Flags().StringArrayVarP(&f.dirs, "config", "c", []string{"."}, "config directory; repeat to layer directories into one graph")
	cmd.Flags().StringArrayVar(&f.vars, "var", nil, "set a variable: --var name=value (or set TEND_VAR_name in the environment)")
}

func (f *flags) addTarget(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.host, "host", "", "manage a host over SSH (an ssh destination: host, user@host or a config alias)")
	cmd.Flags().StringArrayVar(&f.sshOpts, "ssh-option", nil, "extra ssh argument, such as --ssh-option=-p --ssh-option=2222")
	cmd.Flags().StringVar(&f.container, "container", "", "manage a running Docker container")
	cmd.Flags().StringVar(&f.stateDir, "state-dir", "", "state directory for a local run (default /var/lib/tend)")
	cmd.Flags().StringArrayVar(&f.agentBins, "agent-binary", nil, "tend binary for a host platform: --agent-binary linux/arm64=./tend-arm64")
}

func (f *flags) varMap() (map[string]string, error) {
	m := map[string]string{}
	for _, v := range f.vars {
		k, val, ok := strings.Cut(v, "=")
		if !ok {
			return nil, fmt.Errorf("--var %q: expected name=value", v)
		}
		m[k] = val
	}
	return m, nil
}

// target builds the target the flags name. Over SSH, a login user that is
// not root uses sudo with the password in TEND_SUDO_PASSWORD, or without a
// password when it is unset.
func (f *flags) target() (target.Target, error) {
	bins := map[string]string{}
	for _, b := range f.agentBins {
		k, v, ok := strings.Cut(b, "=")
		if !ok {
			return nil, fmt.Errorf("--agent-binary %q: expected os/arch=path", b)
		}
		bins[k] = v
	}
	switch {
	case f.host != "" && f.container != "":
		return nil, errors.New("--host and --container cannot be used together")
	case f.host != "":
		return &target.Remote{
			Transport:    &target.SSH{Destination: f.host, Options: f.sshOpts},
			Binary:       target.SelfBinary(bins),
			SudoPassword: os.Getenv("TEND_SUDO_PASSWORD"),
		}, nil
	case f.container != "":
		return &target.Remote{Transport: &target.Docker{Container: f.container}, Binary: target.SelfBinary(bins)}, nil
	}
	return &target.Local{StateDir: f.stateDir}, nil
}

// load evaluates the config; nil facts only checks it.
func (f *flags) load(fs *facts.Facts) (*graph.Graph, error) {
	vars, err := f.varMap()
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if name, val, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, "TEND_VAR_") {
			env[strings.TrimPrefix(name, "TEND_VAR_")] = val
		}
	}
	res, diags := config.Load(config.Options{Dirs: f.dirs, Vars: vars, EnvVars: env, Facts: fs, Registry: resources.Registry()})
	if len(diags) > 0 {
		files := map[string]*hcl.File{}
		if res != nil {
			files = res.Files
		}
		width, _, err := term.GetSize(int(os.Stderr.Fd()))
		if err != nil || width <= 0 {
			width = 100
		}
		w := hcl.NewDiagnosticTextWriter(os.Stderr, files, uint(width), term.IsTerminal(int(os.Stderr.Fd())))
		w.WriteDiagnostics(diags)
	}
	if diags.HasErrors() {
		return nil, &exitError{code: 1, msg: "the config has errors"}
	}
	return res.Graph, nil
}

// Root returns the tend command.
func Root(version string) *cobra.Command {
	root := &cobra.Command{
		Use:           "tend",
		Version:       version,
		Short:         "Declarative, stateful configuration for Linux hosts",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(planCmd(), applyCmd(), importCmd(), validateCmd(), fmtCmd(), schemaCmd(), factsCmd(), testCmd(), agentCmd())
	return root
}
