// Command load evaluates a directory of *.hcl files and applies it to a running
// Docker container. Without a container it only checks the files. What is wrong
// with them is printed as tend prints it, with the file and the line.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

func main() {
	dir := flag.String("config", "", "a directory with *.hcl files")
	container := flag.String("container", "", "a running Docker container")
	vars := map[string]string{}
	flag.Func("var", "a variable's value, as name=value", func(s string) error {
		name, value, _ := strings.Cut(s, "=")
		vars[name] = value
		return nil
	})
	providers := &provider.Releases{Overrides: map[string]*provider.Release{}}
	flag.Func("provider", "use a provider from a directory, as name=directory", func(s string) error {
		name, path, _ := strings.Cut(s, "=")
		release, err := provider.OpenRelease(name, path)
		if err != nil {
			return err
		}
		providers.Overrides[name] = release
		return nil
	})
	flag.Parse()

	var err error
	ctx := context.Background()
	if *container == "" {
		err = check(ctx, *dir, vars, providers)
	} else {
		err = apply(ctx, *container, *dir, vars, providers)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// load evaluates the config in dir. Without the facts of a host, the config is
// only checked, and its graph is not complete. A provider that it declares is
// downloaded when it is not in the cache.
func load(ctx context.Context, dir string, vars map[string]string, providers *provider.Releases, host *facts.Facts) (*config.Result, error) {
	result, diags := config.Load(config.Options{
		Dirs:      []string{dir},
		Vars:      vars,
		Facts:     host,
		Registry:  resources.Registry(),
		Providers: providers.Types(ctx),
	})
	hcl.NewDiagnosticTextWriter(os.Stderr, result.Files, 80, false).WriteDiagnostics(diags)
	if diags.HasErrors() {
		return nil, errors.New("the config has errors")
	}
	return result, nil
}

// check looks for mistakes without a host, and lists the variables that have no
// value yet.
func check(ctx context.Context, dir string, vars map[string]string, providers *provider.Releases) error {
	result, err := load(ctx, dir, vars, providers, nil)
	if err != nil {
		return err
	}
	for _, v := range result.Variables {
		if !v.Value.IsWhollyKnown() {
			fmt.Println("needs a value:", v.Name)
		}
	}
	fmt.Println("The config is valid.")
	return nil
}

func apply(ctx context.Context, container, dir string, vars map[string]string, providers *provider.Releases) error {
	t := &target.Remote{
		Transport: &target.Docker{Container: container},
		Binary:    agentBinary,
		Providers: providers,
	}
	defer t.Close()

	// The config is evaluated here, with what it may know about the host.
	host, err := t.Facts(ctx)
	if err != nil {
		return err
	}
	result, err := load(ctx, dir, vars, providers, &host)
	if err != nil {
		return err
	}
	g := result.Graph

	// The graph is data: a program can look at it, change it or refuse it.
	for _, r := range g.Resources {
		if r.Type == "exec" {
			return fmt.Errorf("%s: configs of this program cannot run commands", r.Address())
		}
	}

	plan, err := t.Plan(ctx, g)
	if err != nil {
		return err
	}
	if err := plan.Err(); err != nil {
		return err
	}
	if _, err := t.Apply(ctx, g, plan, nil); err != nil {
		return err
	}
	fmt.Printf("%d changes applied\n", len(plan.Changes))
	return nil
}

func agentBinary(goos, goarch string) (string, error) {
	return fmt.Sprintf("bin/tend-%s-%s", goos, goarch), nil
}
