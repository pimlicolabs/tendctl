// tend-docker is tend's provider for Docker. Its types manage what is in a
// Docker Engine that runs on the host; installing and configuring the engine is
// for tend's own types.
package main

import (
	"github.com/pimlicolabs/tendctl/pkg/provider"
)

func main() {
	provider.Main("docker", Compose, Container, Image, Login, Network, Plugin, Volume)
}
