package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

type composeSpec struct {
	Name string            `hcl:"name" json:"name" doc:"The project's name, which its containers, networks and volumes start with. It wins over a name in the file. Another name is another project: tend takes this one down, then brings that one up."`
	File provider.HostFile `hcl:"file" json:"file" doc:"Absolute path of the compose file on the host, whose directory is the project's: relative paths in it and a .env file start there. Refer to the file resource that writes it: a plan then shows what a change to it does to the services."`
}

var projectName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func (s *composeSpec) Normalize() error {
	if !projectName.MatchString(s.Name) {
		return fmt.Errorf("name %q: use lowercase letters, digits, \"-\" and \"_\", the first a letter or digit", s.Name)
	}
	if path := string(s.File); !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("file %q: use an absolute, clean path", path)
	}
	return nil
}

// composeObserved has, for each service, how many of its containers are how,
// and the hash of the config they were made from: "running (config
// 1d9a150c3581)".
type composeObserved struct {
	Services map[string]string `json:"services"`
}

type compose struct{}

// Compose is the docker_compose type.
var Compose = resource.Define[composeSpec, composeObserved, struct{}](
	"docker_compose",
	"A Docker Compose project: the services of a compose file, up and running. tend brings it up with docker compose up, which makes the containers again whose config changed and leaves the others alone, and removes those of services that left the file. A plan compares the containers with the file, also with content the same apply is yet to write. It does not see a change that the same apply makes to another file the project uses, such as an env_file, nor any to a file that a container mounts or is built from: list what writes those in triggered_by, whose changes build and make all containers again. A service that another one waits for with service_completed_successfully may have ended; any other must keep running. Services with volumes_from are not supported. Removing the resource takes the project down, and keeps its named volumes.",
	false,
	compose{},
)

// DeleteBeforeReplace has the old project free its ports for one of another
// name.
func (compose) DeleteBeforeReplace() {}

func (compose) ID(s *composeSpec) string { return s.Name }

const (
	serviceLabel = "com.docker.compose.service"
	hashLabel    = "com.docker.compose.config-hash"
	completed    = "service_completed_successfully"
)

func (t compose) Read(c *resource.Ctx, s *composeSpec) (o composeObserved, exists bool, err error) {
	containers, err := t.containers(c, s)
	if errors.Is(err, errNoDocker) {
		c.Unseen, c.Unmet.Now = true, errNoDocker.Error() // the same apply can install or start it
		return o, false, nil
	}
	if err != nil || len(containers) == 0 {
		return o, false, err
	}
	o.Services = services(containers)
	return o, true, nil
}

// containers finds the project's by the labels Compose gives them, so it needs
// no file.
func (compose) containers(c *resource.Ctx, s *composeSpec) ([]containerInfo, error) {
	return containers(c, "label=com.docker.compose.project="+s.Name, "label=com.docker.compose.oneoff=False")
}

// services describes the containers of a project by service.
func services(containers []containerInfo) map[string]string {
	counts := map[string]map[string]int{}
	for _, i := range containers {
		name := i.Config.Labels[serviceLabel]
		state := ended
		switch {
		case i.running():
			state = "running"
		case i.restarting():
			state = "restarting"
		case i.State.Paused:
			state = "paused"
		case i.State.Status == "created":
			state = "never started"
		case i.State.ExitCode != 0:
			state = fmt.Sprintf("ended with status %d", i.State.ExitCode)
		}
		if counts[name] == nil {
			counts[name] = map[string]int{}
		}
		counts[name][service(state, i.Config.Labels[hashLabel])]++
	}
	out := map[string]string{}
	for name, states := range counts {
		var parts []string
		for _, state := range sortedKeys(states) {
			parts = append(parts, times(states[state], state))
		}
		out[name] = strings.Join(parts, ", ")
	}
	return out
}

// ended is the state of a container whose program ended without an error.
const ended = "ended"

func service(state, hash string) string {
	return fmt.Sprintf("%s (config %s)", state, hash[:min(len(hash), 12)])
}

func times(n int, state string) string {
	if n == 1 {
		return state
	}
	return fmt.Sprintf("%d %s", n, state)
}

// unknown is what is desired of a project whose services cannot be known
// before the apply.
func unknown(why string) composeObserved {
	return composeObserved{map[string]string{"(all)": "running, as the compose file says (" + why + ")"}}
}

func (t compose) Desired(c *resource.Ctx, s *composeSpec) (o composeObserved, err error) {
	content, err := s.File.Content(c)
	if errors.Is(err, fs.ErrNotExist) {
		return unknown("not there yet"), nil
	}
	if err != nil {
		return o, err
	}
	_, err = docker(c, "compose", "version")
	if _, failed := errors.AsType[*exec.ExitError](err); failed || resource.CommandMissing(err) {
		return unknown("Docker Compose is not installed yet"), nil
	}
	if err != nil {
		return o, err
	}
	config := func(file string, args ...string) (string, error) {
		out, err := run(c, resource.Command{Name: "docker", Stdin: file, Args: append([]string{
			"compose", "--project-name=" + s.Name, "--project-directory=" + filepath.Dir(string(s.File)), "--file=-", "config"}, args...)})
		if err != nil {
			err = fmt.Errorf("the compose file %s: %w", s.File, err)
		}
		return out, err
	}
	text, err := config(string(content), "--format=json")
	if err != nil {
		// Such as an env_file that the same apply writes.
		if strings.Contains(resource.Printed(err), "no such file or directory") {
			return unknown("a file it names is not there yet"), nil
		}
		return o, err
	}
	var project struct {
		Services map[string]struct {
			VolumesFrom []string `json:"volumes_from"`
			Scale       *int
			Deploy      struct{ Replicas *int }
			// DependsOn has the services this one waits for.
			DependsOn map[string]struct{ Condition string } `json:"depends_on"`
		}
	}
	if err := json.Unmarshal([]byte(text), &project); err != nil {
		return o, fmt.Errorf("read what docker compose config printed: %w", err)
	}
	// Of the file as Compose read it: up hashes what is in an env_file too, and
	// some versions of config --hash do not.
	hashes, err := config(text, "--hash=*")
	if err != nil {
		return o, err
	}
	ends := map[string]bool{}
	for name, svc := range project.Services {
		if len(svc.VolumesFrom) > 0 {
			return o, fmt.Errorf("the compose file %s has volumes_from in the service %s, with which Compose does not tell whether its containers are up to date: list the volumes in each service instead", s.File, name)
		}
		for name, dep := range svc.DependsOn {
			ends[name] = ends[name] || dep.Condition == completed
		}
	}
	o.Services = map[string]string{}
	for _, line := range strings.Split(hashes, "\n") {
		name, hash, _ := strings.Cut(line, " ")
		svc := project.Services[name]
		n := 1
		for _, set := range []*int{svc.Deploy.Replicas, svc.Scale} {
			if set != nil {
				n = *set
			}
		}
		state := "running"
		if ends[name] {
			state = ended
		}
		if n > 0 {
			o.Services[name] = times(n, service(state, hash))
		}
	}
	if err := t.resolve(c, s, text, o.Services, config); err != nil {
		return o, err
	}
	if len(o.Services) == 0 {
		return o, fmt.Errorf("the compose file %s runs no service", s.File)
	}
	return o, nil
}

// resolve corrects the hashes of services that share a namespace with another
// one, as with network_mode: "service:vpn": for such a one, up puts the
// other's container in place of its name first. While that container is to be
// made again, so is this one: its hash is then left as another one.
func (t compose) resolve(c *resource.Ctx, s *composeSpec, text string, want map[string]string, config func(file string, args ...string) (string, error)) error {
	var project map[string]any
	numbers := json.NewDecoder(strings.NewReader(text))
	numbers.UseNumber()
	if err := numbers.Decode(&project); err != nil {
		return err
	}
	all, _ := project["services"].(map[string]any)
	shares := map[string][]string{} // the services each one names
	for name, svc := range all {
		svc, _ := svc.(map[string]any)
		for _, attr := range []string{"network_mode", "pid", "ipc"} {
			mode, _ := svc[attr].(string)
			if other, ok := strings.CutPrefix(mode, "service:"); ok {
				shares[name] = append(shares[name], other)
			}
		}
	}
	if len(shares) == 0 {
		return nil
	}
	now, err := t.containers(c, s)
	if err != nil {
		if errors.Is(err, errNoDocker) {
			return nil
		}
		return err
	}
	slices.SortFunc(now, func(a, b containerInfo) int { return strings.Compare(a.Name, b.Name) })
	ids := map[string]string{}
	for _, i := range now {
		if name := i.Config.Labels[serviceLabel]; ids[name] == "" {
			ids[name] = i.ID
		}
	}
	for name := range shares {
		svc := all[name].(map[string]any)
		for _, attr := range []string{"network_mode", "pid", "ipc"} {
			mode, _ := svc[attr].(string)
			if other, ok := strings.CutPrefix(mode, "service:"); ok && ids[other] != "" {
				svc[attr] = "container:" + ids[other]
			}
		}
	}
	resolved, err := json.Marshal(project)
	if err != nil {
		return err
	}
	hashes, err := config(string(resolved), "--hash=*")
	if err != nil {
		return err
	}
	live := services(now)
	final := maps.Clone(want)
	for _, line := range strings.Split(hashes, "\n") {
		name, hash, _ := strings.Cut(line, " ")
		if want[name] != "" && len(shares[name]) > 0 {
			state, _, _ := strings.Cut(want[name], " (config ")
			final[name] = service(state, hash)
		}
	}
	for name, others := range shares {
		if want[name] != "" && !slices.ContainsFunc(others, func(other string) bool { return live[other] != final[other] }) {
			want[name] = final[name]
		}
	}
	return nil
}

func (t compose) Create(c *resource.Ctx, s *composeSpec, existing *composeObserved) (struct{}, error) {
	if existing != nil {
		if want, err := t.Desired(c, s); err != nil || same(want, *existing) {
			return struct{}{}, err
		}
		return struct{}{}, t.up(c, s)
	}
	err := t.up(c, s)
	if err != nil {
		if downErr := t.down(c, s); downErr != nil {
			err = fmt.Errorf("%w\nand the project cannot be taken down: %w", err, downErr)
		}
	}
	return struct{}{}, err
}

func (t compose) Update(c *resource.Ctx, s *composeSpec, _ composeObserved, _ struct{}) error {
	return t.up(c, s)
}

func (t compose) Trigger(c *resource.Ctx, s *composeSpec) error {
	return t.up(c, s, "--build", "--force-recreate")
}

// up brings the project up, and fails when a service does not keep running.
func (t compose) up(c *resource.Ctx, s *composeSpec, args ...string) error {
	project := []string{"compose", "--project-name=" + s.Name, "--file=" + string(s.File)}
	if _, err := docker(c, slices.Concat(project, []string{"up", "--detach", "--remove-orphans", "--quiet-pull"}, args)...); err != nil {
		return err
	}
	time.Sleep(settle)
	now, err := t.containers(c, s)
	if err != nil {
		return err
	}
	want, err := t.Desired(c, s)
	if err != nil {
		return err
	}
	live := services(now)
	var errs []error
	for _, name := range sortedKeys(want.Services) {
		if is := live[name]; is != want.Services[name] {
			errs = append(errs, fmt.Errorf("the service %s is not %s but %s%s", name, want.Services[name], orNone(is),
				logs(c, slices.Concat(project, []string{"logs", "--no-color", "--tail=20", name})...)))
		}
	}
	return errors.Join(errs...)
}

func orNone(state string) string {
	if state == "" {
		return "not there"
	}
	return state
}

// down goes by the labels too: the file can be gone, or another one.
func (compose) down(c *resource.Ctx, s *composeSpec) error {
	return remove(c, "compose", "--project-name="+s.Name, "down", "--remove-orphans")
}

func (t compose) Delete(c *resource.Ctx, s *composeSpec, _ struct{}) error { return t.down(c, s) }

func (compose) CheckRemovals(c *resource.Ctx, specs []*composeSpec) ([]resource.RemovalCheck, error) {
	return checkRunning(c, len(specs))
}
