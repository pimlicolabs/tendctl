package engine

import "github.com/pimlicolabs/tendctl/pkg/resource"

func Run(types []*resource.Type) int {
	for _, t := range types {
		t.CanTrigger()
	}
	return workers()
}

func workers() int { return 5 }
