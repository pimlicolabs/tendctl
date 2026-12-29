// Command graph builds the desired state of a host in Go, with what a graph
// can say about its resources: order, triggers, policies and secrets. It plans
// it on a running Docker container, and applies it with -apply.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"maps"
	"slices"

	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

func main() {
	container := flag.String("container", "", "a running Docker container")
	apply := flag.Bool("apply", false, "apply the plan")
	token := flag.String("token", "s3cret", "the app's token")
	flag.Parse()
	if err := run(context.Background(), *container, *token, *apply); err != nil {
		log.Fatal(err)
	}
}

// desired is what the host is to have: an app's settings, and a file for each
// of its sites.
func desired(token string, sites map[string]int) (*graph.Graph, error) {
	dir, err := graph.New("directory", "app", resources.DirectorySpec{Path: "/srv/app"})
	if err != nil {
		return nil, err
	}

	settings, err := json.Marshal(map[string]string{"token": token})
	if err != nil {
		return nil, err
	}
	config, err := graph.New("file", "config", resources.FileSpec{
		Path:    "/srv/app/config.json",
		Content: string(settings),
		Mode:    "0600",
	})
	if err != nil {
		return nil, err
	}
	config.DependsOn = []string{dir.Address()}
	config.Sensitive = []string{"content"}
	config.Lifecycle.PreventDestroy = true

	g := &graph.Graph{Resources: []graph.Resource{dir, config}}

	// One file for each site: file.site["blog"], file.site["shop"]. The names
	// are sorted, so that every run builds the same graph.
	site := graph.Step{Type: "file", Name: "site"}
	for _, name := range slices.Sorted(maps.Keys(sites)) {
		r, err := graph.New("file", site.At(name).Instance(), resources.FileSpec{
			Path:    "/srv/app/" + name + ".site",
			Content: fmt.Sprintf("port %d\n", sites[name]),
		})
		if err != nil {
			return nil, err
		}
		r.DependsOn = []string{dir.Address()}
		g.Resources = append(g.Resources, r)
	}

	// Runs again when a site or the settings change.
	reload, err := graph.New("exec", "reload", resources.ExecSpec{
		Command:      "date > /srv/app/reloaded",
		Creates:      "/srv/app/reloaded",
		Irreversible: true,
	})
	if err != nil {
		return nil, err
	}
	reload.TriggeredBy = []string{config.Address(), site.String()}
	g.Resources = append(g.Resources, reload)

	// The host has /etc/issue already. With an import it becomes tend's own, as
	// if tend had made it.
	issue := resources.FileSpec{Path: "/etc/issue", Content: "Managed by tend.\n"}
	if err := g.Add("file", "issue", issue); err != nil {
		return nil, err
	}
	g.Imports = append(g.Imports, graph.Import{To: "file.issue"})

	// An earlier version of this program wrote a file.motd. Leave it there.
	g.Removed = append(g.Removed, graph.Removed{From: "file.motd", OnRemove: graph.OnRemoveForget})

	return g, g.Validate()
}

func run(ctx context.Context, container, token string, apply bool) error {
	g, err := desired(token, map[string]int{"shop": 3100, "blog": 3000})
	if err != nil {
		return err
	}
	t := &target.Remote{Transport: &target.Docker{Container: container}, Binary: agentBinary}
	defer t.Close()
	plan, err := t.Plan(ctx, g)
	if err != nil {
		return err
	}
	for _, c := range plan.Changes {
		fmt.Printf("%s %s (%s)", c.Action, c.Address, c.ID)
		if len(c.TriggeredBy) > 0 {
			fmt.Printf(", triggered by %v", c.TriggeredBy)
		}
		fmt.Println()
	}
	if err := plan.Err(); err != nil || !apply {
		return err
	}
	_, err = t.Apply(ctx, g, plan, nil)
	return err
}

func agentBinary(goos, goarch string) (string, error) {
	return fmt.Sprintf("bin/tend-%s-%s", goos, goarch), nil
}
