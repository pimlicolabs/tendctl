// Command selfagent plans a file in a running Docker container without a tend
// binary to ship: it copies itself there, and is the agent too.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"

	"github.com/pimlicolabs/tendctl/pkg/agent"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resources"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	// What target.Remote runs on the host: `selfagent agent facts`, or
	// `selfagent agent plan --input <file> --state <name>`. Check this first.
	if len(os.Args) > 1 && os.Args[1] == "agent" {
		if err := serve(ctx, os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}

	if len(os.Args) != 2 {
		log.Fatal("usage: selfagent <container>")
	}
	if err := plan(ctx, os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

// serve is the host side of a run. Only pkg/agent may write to its output.
func serve(ctx context.Context, args []string) error {
	switch {
	case len(args) == 1 && args[0] == "facts":
		return agent.Facts(os.Stdout)
	case len(args) == 5 && args[1] == "--input" && args[3] == "--state":
		return agent.Run(ctx, args[0], args[2], args[4], os.Stdin, os.Stdout)
	}
	return fmt.Errorf("agent: unexpected arguments %q", args)
}

func plan(ctx context.Context, container string) error {
	g := &graph.Graph{}
	if err := g.Add("file", "motd", resources.FileSpec{Path: "/etc/motd", Content: "Hello.\n"}); err != nil {
		return err
	}
	t := &target.Remote{
		Transport: &target.Docker{Container: container},
		Binary:    target.SelfBinary(nil),
	}
	defer t.Close()
	p, err := t.Plan(ctx, g)
	if err != nil {
		return err
	}
	fmt.Printf("%d changes\n", len(p.Changes))
	return p.Err()
}
