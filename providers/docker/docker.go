package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// errNoDocker says that no Docker Engine answers on the host: it is not
// installed, or not running.
var errNoDocker = errors.New("Docker does not answer on this host")

// docker runs the docker command as root and returns its standard output. Root
// has a clean environment, so DOCKER_HOST and the like of the person running
// tend change nothing; its registry logins are docker_login's.
func docker(c *resource.Ctx, args ...string) (string, error) {
	return run(c, resource.Command{Name: "docker", Args: args})
}

func run(c *resource.Ctx, cmd resource.Command) (string, error) {
	if cmd.User == "" {
		cmd.User = "root"
	}
	out, err := c.Output(cmd)
	switch {
	case err == nil:
		return strings.TrimSpace(out), nil
	case resource.CommandMissing(err):
		return "", fmt.Errorf("%w: docker is not installed: install it first, with an apt_package or dnf_package in depends_on: %w", errNoDocker, err)
	// "Cannot connect to the Docker daemon", and since Docker 29 "failed to
	// connect to the docker API".
	case strings.Contains(strings.ToLower(resource.Printed(err)), "connect to the docker "):
		return "", fmt.Errorf("%w: %w", errNoDocker, err)
	}
	return "", err
}

// missing reports whether err is Docker's answer that there is no such object.
func missing(err error) bool {
	if _, failed := errors.AsType[*exec.ExitError](err); !failed || errors.Is(err, errNoDocker) {
		return false
	}
	text := strings.ToLower(resource.Printed(err))
	return strings.Contains(text, "no such") || strings.Contains(text, "not found")
}

// inspect decodes what Docker has of an object into out, and reports whether
// there is one. kind is "container", "image", "network", "plugin" or "volume".
func inspect(c *resource.Ctx, kind, name string, out any) (bool, error) {
	text, err := docker(c, kind, "inspect", "--format", "{{json .}}", name)
	if missing(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var named struct{ Name string }
	if err := errors.Join(json.Unmarshal([]byte(text), &named), json.Unmarshal([]byte(text), out)); err != nil {
		return false, fmt.Errorf("read what docker %s inspect printed: %w", kind, err)
	}
	// Docker takes the start of an ID for a name, too: "db" can be another
	// container.
	return kind == "image" || strings.TrimPrefix(named.Name, "/") == name, nil
}

// find is inspect for a Read: without a Docker that answers there is nothing,
// since the same apply can install or start it.
func find(c *resource.Ctx, kind, name string, out any) (bool, error) {
	there, err := inspect(c, kind, name, out)
	if errors.Is(err, errNoDocker) {
		c.Unseen, c.Unmet.Now = true, errNoDocker.Error()
		return false, nil
	}
	return there, err
}

// containers finds the containers, running or not, that docker ps's filters
// match.
func containers(c *resource.Ctx, filters ...string) ([]containerInfo, error) {
	ids, err := docker(c, flags([]string{"ps", "--all", "--quiet", "--no-trunc"}, "--filter", filters...)...)
	if err != nil || ids == "" {
		return nil, err
	}
	text, err := docker(c, append([]string{"container", "inspect", "--format", "{{json .}}"}, strings.Fields(ids)...)...)
	if err != nil {
		return nil, err
	}
	var out []containerInfo
	for _, line := range strings.Split(text, "\n") {
		var info containerInfo
		if err := json.Unmarshal([]byte(line), &info); err != nil {
			return nil, fmt.Errorf("read what docker container inspect printed: %w", err)
		}
		out = append(out, info)
	}
	return out, nil
}

// removeNamed deletes the object that inspect finds, if there is one.
func removeNamed(c *resource.Ctx, kind, name string, args ...string) error {
	there, err := inspect(c, kind, name, new(struct{}))
	if err == nil && !there {
		return nil
	}
	return remove(c, append(append([]string{kind, "rm"}, args...), name)...)
}

// remove runs a docker command that deletes something, for a Delete: what is
// gone already is no error, and neither is a Docker that is not installed any
// more.
func remove(c *resource.Ctx, args ...string) error {
	_, err := docker(c, args...)
	if resource.CommandMissing(err) {
		c.Logf("Docker is not installed any more: there is nothing to delete")
		return nil
	}
	if missing(err) {
		return nil
	}
	return err
}

// checkRunning is a CheckRemovals for what only a running Docker can delete.
func checkRunning(c *resource.Ctx, n int) ([]resource.RemovalCheck, error) {
	out := make([]resource.RemovalCheck, n)
	_, err := docker(c, "version", "--format", "{{.Server.Version}}")
	if errors.Is(err, errNoDocker) && !resource.CommandMissing(err) {
		for i := range out {
			out[i] = resource.RemovalCheck{OrForget: true, Problem: "Docker has to run to delete it, and does not answer: start it."}
		}
		return out, nil
	}
	if errors.Is(err, errNoDocker) {
		return out, nil // Delete has nothing to do
	}
	return out, err
}

var objectName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)

func checkName(attr, name string) error {
	if !objectName.MatchString(name) {
		return fmt.Errorf("%s %q: use two or more letters, digits, \"_\", \".\" and \"-\", the first a letter or digit", attr, name)
	}
	return nil
}

// flags appends flag with each of values to args.
func flags(args []string, flag string, values ...string) []string {
	for _, v := range values {
		if v != "" {
			args = append(args, flag+"="+v)
		}
	}
	return args
}

// pairs gives a map as sorted key=value strings.
func pairs(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, k := range sortedKeys(m) {
		out = append(out, k+"="+m[k])
	}
	return out
}
