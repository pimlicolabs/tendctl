// Command provision sets up a directory and a file in a running Docker
// container. It is the smallest whole program with tend's SDK: desired state
// built in Go, a plan, and an apply of that plan.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: provision <container>")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := provision(ctx, os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func provision(ctx context.Context, container string) error {
	// Desired state: everything that this program manages on the host.
	g := &graph.Graph{}
	err := errors.Join(
		g.Add("directory", "app", map[string]any{"path": "/srv/app"}),
		g.Add("file", "env", map[string]any{
			"path":    "/srv/app/app.env",
			"content": "PORT=3000\n",
		}),
	)
	if err != nil {
		return err
	}

	t := &target.Remote{
		Transport: &target.Docker{Container: container},
		Binary:    agentBinary,
	}
	defer t.Close()

	plan, err := t.Plan(ctx, g)
	if err != nil {
		return err
	}
	if err := plan.Err(); err != nil {
		return err // something that the desired state has to settle first
	}
	for _, c := range plan.Changes {
		fmt.Printf("%s %s (%s)\n", c.Action, c.Address, c.ID)
	}
	if plan.Done() {
		fmt.Println("Nothing to do.")
		return nil
	}

	// The host applies this plan, or nothing if it would plan differently now.
	_, err = t.Apply(ctx, g, plan, func(ev engine.Event) {
		if ev.Kind == "done" {
			fmt.Println("done:", ev.Address)
		}
	})
	return err
}

// agentBinary returns the tend binary that is copied to the host: one for each
// system and architecture that the hosts have.
func agentBinary(goos, goarch string) (string, error) {
	return fmt.Sprintf("bin/tend-%s-%s", goos, goarch), nil
}
