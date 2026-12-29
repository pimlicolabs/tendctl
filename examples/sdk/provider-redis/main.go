// tend-redis is an example of a provider for tend. It adds two resource types for
// what is inside a Redis server on the host: redis_user and redis_library.
package main

import "github.com/pimlicolabs/tendctl/pkg/provider"

func main() { provider.Main("redis", User, Library) }
