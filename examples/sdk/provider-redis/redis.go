package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// errNoServer says that no Redis answers on the host: it is not installed, or it
// does not run.
var errNoServer = errors.New("no Redis server answers on this host")

// redis runs a command in the server and returns the answer, as JSON. input, if
// there is any, is the command's last argument: redis-cli reads it from its
// standard input. Any user of the host can read the arguments of a process.
func redis(c *resource.Ctx, input string, command ...string) (string, error) {
	args := []string{"-e", "--json"} // -e: an error of the server is one of redis-cli
	if input != "" {
		args = append(args, "-x")
	}
	out, err := c.Output(resource.Command{Name: "redis-cli", Args: append(args, command...), Stdin: input})
	switch {
	case resource.CommandMissing(err):
		return "", fmt.Errorf("%w: redis-cli is not installed: install it first, with an apt_package or dnf_package in depends_on: %w", errNoServer, err)
	case strings.Contains(resource.Printed(err), "Could not connect"):
		return "", fmt.Errorf("%w: %w", errNoServer, err)
	case strings.Contains(resource.Printed(err), "NOAUTH"):
		return "", fmt.Errorf("Redis asks tend for a password: its user default must have none: %w", err)
	}
	return out, err
}

// query runs a command that changes nothing, and decodes the answer into out.
func query(c *resource.Ctx, out any, command ...string) error {
	text, err := redis(c, "", command...)
	if err != nil {
		return err
	}
	return c.Misread("redis-cli", json.Unmarshal([]byte(text), out))
}

// unseen is for the error of a Read. A server that does not answer is none: an
// earlier resource of the same apply can install or start it. Read then reports
// the resource absent, and tend says that it could not be read.
func unseen(c *resource.Ctx, err error) error {
	if !errors.Is(err, errNoServer) {
		return err
	}
	c.Unseen, c.Unmet.Now = true, errNoServer.Error()
	return nil
}

// deleted is for the error of a Delete: without Redis there is nothing to delete.
func deleted(c *resource.Ctx, err error) error {
	if !resource.CommandMissing(err) {
		return err
	}
	c.Logf("Redis is not installed any more: there is nothing to delete")
	return nil
}

// checkRemovals is the CheckRemovals of both types. Only a server that runs can
// delete something, so the plan fails when it is stopped.
func checkRemovals(c *resource.Ctx, n int) ([]resource.RemovalCheck, error) {
	checks := make([]resource.RemovalCheck, n)
	_, err := redis(c, "", "PING")
	if !errors.Is(err, errNoServer) {
		return checks, err
	}
	if resource.CommandMissing(err) {
		return checks, nil // Delete has nothing to do
	}
	for i := range checks {
		checks[i].Problem = "Redis has to run to delete it, and does not answer: start it."
		checks[i].OrForget = true
	}
	return checks, nil
}
