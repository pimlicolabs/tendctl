// Command connect reaches a host over ssh, in a Docker container or as the
// machine it runs on, and prints what tend knows about it.
//
//	connect -container web
//	connect -host deploy@web-1 -- -i deploy.key -p 2222
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/target"
)

func main() {
	host := flag.String("host", "", "an ssh destination, such as deploy@web-1")
	container := flag.String("container", "", "a running Docker container")
	flag.Parse()
	if err := connect(open(*host, *container, flag.Args())); err != nil {
		log.Fatal(err)
	}
}

// open returns the target for what the command line names. It connects to
// nothing yet.
func open(host, container string, sshOptions []string) target.Target {
	switch {
	case host != "":
		return &target.Remote{
			Transport: &target.SSH{
				Destination: host,
				Options:     append(sshOptions, "-o", "ConnectTimeout=10"),
			},
			Binary:       agentBinary,
			SudoPassword: os.Getenv("SUDO_PASSWORD"),
		}
	case container != "":
		return &target.Remote{
			Transport: &target.Docker{Container: container},
			Binary:    agentBinary,
		}
	}
	return &target.Local{}
}

func connect(t target.Target) error {
	defer t.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	facts, err := t.Facts(ctx)
	if errors.Is(err, target.ErrUnreachable) {
		return fmt.Errorf("try again later: %w", err)
	}
	if err != nil {
		return err
	}
	fmt.Printf("%s: %s %s on %s, as %s\n", facts.Hostname, facts.OS.ID, facts.OS.VersionID, facts.Arch, facts.User)
	return nil
}

func agentBinary(goos, goarch string) (string, error) {
	return fmt.Sprintf("bin/tend-%s-%s", goos, goarch), nil
}
