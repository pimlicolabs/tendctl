package main

import (
	"os"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/resources"
)

func main() { os.Exit(engine.Run(resources.Registry())) }
