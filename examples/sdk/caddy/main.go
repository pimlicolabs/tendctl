// Command caddy installs Caddy on a host that it reaches over SSH, and has it
// answer with one line of text. Its middle is the program on tend's landing
// page (site/index.html), which a test compares with this file.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// site is one host and what Caddy answers on it.
type site struct{ Host, Greeting string }

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: caddy <host> <greeting>")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := provision(ctx, site{Host: os.Args[1], Greeting: os.Args[2]}); err != nil {
		log.Fatal(err)
	}
}

// provision logs in as deploy, who must be allowed to use sudo without a
// password.
func provision(ctx context.Context, site site) error {
	// Desired state, built in code: no HCL needed.
	g := &graph.Graph{}
	g.Add("apt_package", "caddy", map[string]any{"name": "caddy"})
	g.Add("file", "caddyfile", map[string]any{
		"path":    "/etc/caddy/Caddyfile",
		"content": caddyfile(site),
	})
	caddy, err := graph.New("systemd_service", "caddy",
		map[string]any{"name": "caddy", "running": true})
	if err != nil {
		return err
	}
	caddy.TriggeredBy = []string{"file.caddyfile"}
	caddy.TriggerActions = map[string]string{"file.caddyfile": "reload"}
	g.Resources = append(g.Resources, caddy)

	t := &target.Remote{
		Transport: &target.SSH{Destination: "deploy@" + site.Host},
		Binary:    agentBinary, // a tend binary per os/arch
	}
	defer t.Close()

	plan, err := t.Plan(ctx, g)
	if err != nil {
		return err
	}
	if err := plan.Err(); err != nil || plan.Done() {
		return err // a problem to settle first, or nothing to do
	}
	_, err = t.Apply(ctx, g, plan, func(ev engine.Event) {
		log.Println(ev.Kind, ev.Address, ev.Action, ev.Message)
	})
	return err
}

// caddyfile has Caddy answer every request on port 80 with the greeting.
func caddyfile(s site) string {
	return fmt.Sprintf(":80 {\n\trespond %q\n}\n", s.Greeting)
}

// agentBinary returns the tend binary that is copied to the host: one for each
// system and architecture that the hosts have.
func agentBinary(goos, goarch string) (string, error) {
	return fmt.Sprintf("bin/tend-%s-%s", goos, goarch), nil
}
