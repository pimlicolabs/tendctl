package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"

	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/spf13/cobra"

	"github.com/pimlicolabs/tendctl/pkg/agent"
	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resources"
)

func validateCmd() *cobra.Command {
	var f flags
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Check the config without a host: syntax, attributes, types and references",
		Long: "Check the config without a host. Host facts, variables without a value and unset\n" +
			"environment variables are treated as unknown, so everything else can be checked.\n" +
			"With a fleet file, check that file and the config of each host in it, with the values\n" +
			"that the host gets: there a variable without a value is an error. It connects to no host.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if onFleet, err := f.checkFleet(cmd); err != nil {
				return err
			} else if onFleet {
				return f.validateFleet(cmd.Context())
			}
			if _, err := f.load(cmd.Context(), nil); err != nil {
				return err
			}
			fmt.Println("The config is valid.")
			return nil
		},
	}
	f.addConfig(cmd)
	cmd.Flags().StringVarP(&f.fleet, "fleet", "f", "", "check a fleet file and the configs of its hosts, instead of one config")
	return cmd
}

func fmtCmd() *cobra.Command {
	var dirs []string
	var fleetFile string
	var check bool
	cmd := &cobra.Command{
		Use:   "fmt",
		Short: "Rewrite config files in the canonical format",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var paths []string
			onFleet := cmd.Flags().Changed("fleet")
			for _, dir := range dirs {
				in, err := config.Files(dir)
				if errors.Is(err, config.ErrNoFiles) && onFleet && !cmd.Flags().Changed("config") {
					continue // the fleet file can be somewhere else
				}
				if err != nil {
					return fmt.Errorf("config directory %s: %w", dir, err)
				}
				paths = append(paths, in...)
			}
			if onFleet {
				if fleetFile == "" {
					return errNoFleetFile
				}
				paths = append(paths, fleetFile)
			}
			// Every file is read before one is written, so that a misspelt -f
			// changes nothing.
			type file struct {
				path      string
				formatted []byte
			}
			var unformatted []file
			var seen []os.FileInfo // the fleet file can be in one of dirs too
			for _, p := range paths {
				info, err := os.Stat(p)
				if err != nil {
					return err
				}
				if slices.ContainsFunc(seen, func(other os.FileInfo) bool { return os.SameFile(info, other) }) {
					continue
				}
				seen = append(seen, info)
				src, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				if out := hclwrite.Format(src); !bytes.Equal(src, out) {
					unformatted = append(unformatted, file{p, out})
				}
			}
			for _, f := range unformatted {
				if !check {
					if err := os.WriteFile(f.path, f.formatted, 0o644); err != nil {
						return err
					}
				}
				fmt.Println(f.path)
			}
			if check && len(unformatted) > 0 {
				return &exitError{code: 1, msg: "these files are not formatted; run tend fmt"}
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVarP(&dirs, "config", "c", []string{"."}, "config directory; repeatable")
	cmd.Flags().StringVarP(&fleetFile, "fleet", "f", "", "format this fleet file too")
	cmd.Flags().BoolVar(&check, "check", false, "only list unformatted files, and fail if there are any")
	return cmd
}

func schemaCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "schema [type]",
		Short: "Print resource types and their attributes as JSON",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			reg := resources.Registry()
			var out any = reg.Schemas()
			if len(args) == 1 {
				t, ok := reg[args[0]]
				if !ok {
					return fmt.Errorf("unknown resource type %q", args[0])
				}
				out = t.Schema()
			}
			return printJSON(out)
		},
	}
}

func factsCmd() *cobra.Command {
	var f flags
	cmd := &cobra.Command{
		Use:   "facts",
		Short: "Print the facts configs see as `host`",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if onFleet, err := f.checkFleet(cmd); err != nil {
				return err
			} else if onFleet {
				return f.factsFleet(cmd.Context())
			}
			t, err := f.target()
			if err != nil {
				return err
			}
			defer t.Close()
			fs, err := t.Facts(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(fs)
		},
	}
	f.addTarget(cmd)
	f.addFleet(cmd)
	return cmd
}

func testCmd() *cobra.Command {
	var f flags
	var image string
	var keep bool
	cmd := &cobra.Command{
		Use:   "test",
		Short: "Apply the config in a throwaway container, then check a second plan is empty",
		Long: "Start a container from --image, apply the config there, and plan again. The test\n" +
			"fails if the apply fails or the second plan is not empty: the config is not idempotent.\n" +
			"A container does not run systemd: a config with resources that need it, such as a\n" +
			"systemd_service, is refused. Check that one on a real host: tend apply, then\n" +
			"tend plan --detailed-exitcode.\n" +
			"With a fleet file, apply the config of one of its hosts, with the values that it gets.\n" +
			"The host itself is not reached.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := f.pickOne(cmd); err != nil {
				return err
			}
			checked, err := f.result(ctx, nil)
			if err != nil {
				return err
			}
			if err := withoutSystemd(checked.Graph, checked.Unsure); err != nil {
				return err
			}
			var nonce [4]byte
			rand.Read(nonce[:])
			name := "tend-test-" + hex.EncodeToString(nonce[:])
			run := exec.CommandContext(ctx, "docker", "run", "-d", "--name", name, image, "sleep", "infinity")
			// Out of reach of the terminal's Ctrl-C, which ends it through ctx.
			run.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			out, err := run.CombinedOutput()
			if err != nil {
				if ctx.Err() != nil {
					exec.Command("docker", "rm", "-f", name).Run()
					return fmt.Errorf("%w: nothing was tested", context.Cause(ctx))
				}
				return fmt.Errorf("start container: %v: %s", err, strings.TrimSpace(string(out)))
			}
			if keep {
				defer fmt.Printf("\nKept container %s.\n", name)
			} else {
				defer exec.Command("docker", "rm", "-f", name).Run()
			}
			f.container = name
			t, g, err := prepare(cmd, &f)
			if err != nil {
				return err
			}
			defer t.Close()
			// The container's facts can bring in resources that were not sure.
			if err := withoutSystemd(g, nil); err != nil {
				return err
			}

			fmt.Printf("Applying in %s (%s):\n\n", name, image)
			p, err := t.Plan(ctx, g)
			if err != nil {
				return err
			}
			renderPlan(os.Stdout, p)
			fmt.Println()
			if _, err := t.Apply(ctx, g, p, func(ev engine.Event) { renderEvent(os.Stdout, ev) }); err != nil {
				return fmt.Errorf("apply failed: %w", err)
			}
			second, err := t.Plan(ctx, g)
			if err != nil {
				return err
			}
			if !second.Empty() || second.HasDrift() {
				fmt.Println("\nSecond plan:")
				renderPlan(os.Stdout, second)
				return &exitError{code: 1, msg: "the config is not idempotent: the second plan is not empty"}
			}
			fmt.Println("\nPass: applied, and a second plan is empty.")
			return nil
		},
	}
	f.addConfig(cmd)
	f.addAgentBinary(cmd)
	f.addOne(cmd)
	cmd.Flags().StringVar(&image, "image", "ubuntu:24.04", "container image to test in")
	cmd.Flags().BoolVar(&keep, "keep", false, "keep the container afterwards")
	return cmd
}

// withoutSystemd fails when g has resources that need systemd, which a container
// of tend test does not run. Those in unsure are not counted.
func withoutSystemd(g *graph.Graph, unsure map[string]bool) error {
	const named = 3
	types := resources.Registry()
	var need []string
	for _, r := range g.Resources {
		// The type of a provider is not in the registry, and cannot say so.
		if t := types[r.Type]; t != nil && t.NeedsSystemd() && !unsure[r.Address()] {
			need = append(need, r.Address())
		}
	}
	if len(need) == 0 {
		return nil
	}
	more := ""
	if len(need) > named {
		need, more = need[:named], fmt.Sprintf(" and %d more", len(need)-named)
	}
	return fmt.Errorf("tend test cannot apply %s%s: a container of tend test does not run systemd\n"+
		"Check this config on a real host: tend apply, then tend plan --detailed-exitcode", strings.Join(need, ", "), more)
}

func agentCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "agent",
		Short:  "Host side of a remote run (used by tend itself)",
		Hidden: true,
	}
	cmd.AddCommand(&cobra.Command{
		Use:  "facts",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return agent.Facts(os.Stdout) },
	})
	for _, name := range []string{"plan", "apply", "import"} {
		var input, stateName string
		c := &cobra.Command{
			Use:  name,
			Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if input == "" {
					return errors.New("--input is required")
				}
				return agent.Run(cmd.Context(), name, input, stateName, os.Stdin, os.Stdout)
			},
		}
		c.Flags().StringVar(&input, "input", "", "input file, deleted once read")
		addState(c, &stateName)
		cmd.AddCommand(c)
	}
	return cmd
}

func importCmd() *cobra.Command {
	var f flags
	cmd := &cobra.Command{
		Use:   "import <address> [id]",
		Short: "Make what is on one host tend's own, as if tend had created it",
		Long: "Make what is on one host tend's own, as if tend had created it: removing it from the\n" +
			"config then deletes it, without asking what to do. The resource must be in the config,\n" +
			"such as file.motd or module.site[\"blog\"].file.vhost. An address without a key stands for\n" +
			"every instance of a for_each block, and for every copy of a module.\n" +
			"One tend adopted becomes its own at once. One it does not manage yet is taken over by\n" +
			"the next apply, whose plan shows it. The id names what to take over for a type that\n" +
			"needs one, such as a cron_job's command. An import block does the same on every host.\n" +
			"It changes only tend's state on the host.",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			imp := graph.Import{To: args[0]}
			if len(args) == 2 {
				imp.ID = args[1]
			}
			if err := f.pickOne(cmd); err != nil {
				return err
			}
			// How a host of a fleet file is reached can be sensitive.
			hide := func(err error) error {
				if f.one != nil {
					return f.one.Hide(err)
				}
				return err
			}
			t, g, err := prepare(cmd, &f)
			if err != nil {
				return hide(err)
			}
			defer t.Close()
			imported, err := t.Import(cmd.Context(), g, imp)
			if err != nil {
				return hide(err)
			}
			for _, i := range imported {
				if i.Pending {
					fmt.Printf("%s: the next apply takes it over\n", i.Address)
				} else {
					fmt.Printf("%s: tend's own now\n", i.Address)
				}
			}
			return nil
		},
	}
	f.addConfig(cmd)
	addState(cmd, &f.state)
	f.addTarget(cmd)
	f.addOne(cmd)
	return cmd
}
