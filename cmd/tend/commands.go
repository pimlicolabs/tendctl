package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/spf13/cobra"

	"github.com/pimlicolabs/tendctl/pkg/agent"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/resources"
)

func validateCmd() *cobra.Command {
	var f flags
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Check the config without a host: syntax, attributes, types and references",
		Long: "Check the config without a host. Host facts, variables without a value and unset\n" +
			"environment variables are treated as unknown, so everything else can be checked.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := f.load(nil); err != nil {
				return err
			}
			fmt.Println("The config is valid.")
			return nil
		},
	}
	f.addConfig(cmd)
	return cmd
}

func fmtCmd() *cobra.Command {
	var dirs []string
	var check bool
	cmd := &cobra.Command{
		Use:   "fmt",
		Short: "Rewrite config files in the canonical format",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var unformatted []string
			for _, dir := range dirs {
				paths, err := filepath.Glob(filepath.Join(dir, "*.hcl"))
				if err != nil {
					return err
				}
				for _, p := range paths {
					src, err := os.ReadFile(p)
					if err != nil {
						return err
					}
					out := hclwrite.Format(src)
					if bytes.Equal(src, out) {
						continue
					}
					unformatted = append(unformatted, p)
					if !check {
						if err := os.WriteFile(p, out, 0o644); err != nil {
							return err
						}
					}
				}
			}
			for _, p := range unformatted {
				fmt.Println(p)
			}
			if check && len(unformatted) > 0 {
				return &exitError{code: 1, msg: "these files are not formatted; run tend fmt"}
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVarP(&dirs, "config", "c", []string{"."}, "config directory; repeatable")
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
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(out)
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
			t, err := f.target()
			if err != nil {
				return err
			}
			defer t.Close()
			fs, err := t.Facts(cmd.Context())
			if err != nil {
				return err
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(fs)
		},
	}
	f.addTarget(cmd)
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
			"Containers do not run systemd, so configs that manage services need a real host.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			var nonce [4]byte
			rand.Read(nonce[:])
			name := "tend-test-" + hex.EncodeToString(nonce[:])
			out, err := exec.CommandContext(ctx, "docker", "run", "-d", "--name", name, image, "sleep", "infinity").CombinedOutput()
			if err != nil {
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
	cmd.Flags().StringVar(&image, "image", "ubuntu:24.04", "container image to test in")
	cmd.Flags().BoolVar(&keep, "keep", false, "keep the container afterwards")
	return cmd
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
	for _, name := range []string{"plan", "apply", "own"} {
		var input string
		c := &cobra.Command{
			Use:  name,
			Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if input == "" {
					return errors.New("--input is required")
				}
				return agent.Run(cmd.Context(), name, input, os.Stdout)
			},
		}
		c.Flags().StringVar(&input, "input", "", "input file, deleted once read")
		cmd.AddCommand(c)
	}
	return cmd
}

func ownCmd() *cobra.Command {
	var f flags
	cmd := &cobra.Command{
		Use:   "own <address>...",
		Short: "Mark adopted resources as owned, so removing them deletes them",
		Long: "Mark adopted resources as owned, as if tend had created them. Removing an adopted\n" +
			"resource from the config restores what was there before tend managed it; removing\n" +
			"an owned one deletes it. Use this when tend takes over a host another tool set up,\n" +
			"for the resources that tool created. It changes only tend's state on the host.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, addrs []string) error {
			t, err := f.target()
			if err != nil {
				return err
			}
			defer t.Close()
			owned, err := t.Own(cmd.Context(), addrs)
			if err != nil {
				return err
			}
			if len(owned) == 0 {
				fmt.Println("Nothing to change: tend already owns them.")
				return nil
			}
			for _, a := range owned {
				fmt.Println("owned:", a)
			}
			return nil
		},
	}
	f.addTarget(cmd)
	return cmd
}
