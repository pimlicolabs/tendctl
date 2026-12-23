package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

type containerSpec struct {
	Name       string   `hcl:"name" json:"name" doc:"The container's name. Another name is another container: tend removes this one, then makes that one."`
	Image      string   `hcl:"image" json:"image" doc:"The image to run, such as \"nginx:1.29\". Docker pulls it when it is not there. The container is made again when the host's image of that name is another one by now."`
	Command    []string `hcl:"command,optional" json:"command,omitempty" doc:"The command and its arguments, in place of the image's. No shell reads it: use [\"sh\", \"-c\", \"...\"] for one."`
	Entrypoint string   `hcl:"entrypoint,optional" json:"entrypoint,omitempty" doc:"The program that command's words are the arguments of, in place of the image's entrypoint. The image's own command is then not used either."`
	Running    *bool    `hcl:"running,optional" json:"running,omitempty" doc:"Whether the container runs. Default true, for a program that keeps running: use an exec with docker run --rm for one that ends."`
	Restart    string   `hcl:"restart,optional" json:"restart,omitempty" doc:"When Docker starts the container again: \"no\", \"on-failure\", \"on-failure:<times>\", \"always\" or \"unless-stopped\", which also brings it back after a reboot. Default \"unless-stopped\"."`

	Env       map[string]string          `hcl:"env,optional" json:"env,omitempty" doc:"Environment variables. Plans show them and state keeps them: use secret_env for secrets."`
	SecretEnv map[string]provider.Secret `hcl:"secret_env,optional" json:"secret_env,omitempty" doc:"Environment variables with secret values, of which plans and state have only a digest. Docker shows them to whoever can use it (docker inspect)."`
	Ports     []string                   `hcl:"ports,optional" json:"ports,omitempty" doc:"Published ports, as docker run -p takes them: \"8080:80\", \"127.0.0.1:8080:80\", \"53:53/udp\" or \"8000-8010:8000-8010\". Docker opens them to other hosts past the host's firewall, unless they name an address such as 127.0.0.1."`
	Volumes   []string                   `hcl:"volumes,optional" json:"volumes,omitempty" doc:"Volumes and host paths to mount, as docker run -v takes them: \"pgdata:/var/lib/postgresql/data\" or \"/srv/app:/app:ro\". Docker makes a volume or a directory that is not there: refer to a docker_volume or directory to have it made first. A changed file in one does not change the container: list the file in triggered_by to make the container again."`
	Tmpfs     []string                   `hcl:"tmpfs,optional" json:"tmpfs,omitempty" doc:"Paths in the container to mount a tmpfs at, with its options if any: \"/run\" or \"/tmp:size=64m\"."`
	Networks  []string                   `hcl:"networks,optional" json:"networks,omitempty" doc:"The networks the container is on: refer to a docker_network's name. Or [\"host\"] for the host's own, or [\"none\"]. Default [\"bridge\"], Docker's default network."`

	User       string   `hcl:"user,optional" json:"user,omitempty" doc:"The user, or uid, and group to run as, such as \"1000:1000\". Omit it for the image's."`
	WorkingDir string   `hcl:"working_dir,optional" json:"working_dir,omitempty" doc:"The working directory in the container. Omit it for the image's."`
	Hostname   string   `hcl:"hostname,optional" json:"hostname,omitempty" doc:"The hostname in the container. Omit it for Docker's choice, the container's short ID."`
	ExtraHosts []string `hcl:"extra_hosts,optional" json:"extra_hosts,omitempty" doc:"Lines for the container's /etc/hosts, such as \"db:10.0.0.5\" or \"host.docker.internal:host-gateway\"."`
	DNS        []string `hcl:"dns,optional" json:"dns,omitempty" doc:"The DNS servers the container asks. Omit it for Docker's."`

	Memory string   `hcl:"memory,optional" json:"memory,omitempty" doc:"The most memory the container can use, such as \"512m\" or \"2g\". Omit it for no limit."`
	CPUs   *float64 `hcl:"cpus,optional" json:"cpus,omitempty" doc:"The most CPUs the container can use, such as 1.5. Omit it for no limit."`

	Init       bool     `hcl:"init,optional" json:"init,omitempty" doc:"Whether a small init runs the command, which passes signals on and reaps processes. Default false."`
	ReadOnly   bool     `hcl:"read_only,optional" json:"read_only,omitempty" doc:"Whether the container's own filesystem is read-only. Default false."`
	Privileged bool     `hcl:"privileged,optional" json:"privileged,omitempty" doc:"Whether the container has every privilege, which is root's on the host. Default false."`
	CapAdd     []string `hcl:"cap_add,optional" json:"cap_add,omitempty" doc:"Linux capabilities to add, such as \"NET_ADMIN\"."`
	CapDrop    []string `hcl:"cap_drop,optional" json:"cap_drop,omitempty" doc:"Linux capabilities to take away, or [\"ALL\"]."`
	Devices    []string `hcl:"devices,optional" json:"devices,omitempty" doc:"Devices of the host the container can use, such as \"/dev/ttyUSB0\" or \"/dev/sda:/dev/xvda:r\"."`

	LogDriver  string            `hcl:"log_driver,optional" json:"log_driver,omitempty" doc:"The log driver, such as \"journald\". Omit it, and log_options, for Docker's default when the container is made; that of an existing one is then left alone."`
	LogOptions map[string]string `hcl:"log_options,optional" json:"log_options,omitempty" doc:"Options of the log driver, such as max-size = \"10m\" of \"json-file\"."`
	Labels     map[string]string `hcl:"labels,optional" json:"labels,omitempty" doc:"The container's labels, besides the image's."`
}

var restartPolicy = regexp.MustCompile(`^(no|always|unless-stopped|on-failure(:[1-9][0-9]*)?)$`)

func (s *containerSpec) Normalize() (err error) {
	if err := checkName("name", s.Name); err != nil {
		return err
	}
	if s.Image == "" || strings.ContainsAny(s.Image, " \t\n") || strings.HasPrefix(s.Image, "-") {
		return fmt.Errorf("image %q is not an image", s.Image)
	}
	s.Image = imageName(s.Image)
	if s.Running == nil {
		s.Running = new(true)
	}
	if s.Restart == "" {
		s.Restart = "unless-stopped"
	}
	if !restartPolicy.MatchString(s.Restart) {
		return fmt.Errorf("restart %q: use \"no\", \"on-failure\", \"on-failure:<times>\", \"always\" or \"unless-stopped\"", s.Restart)
	}
	for _, k := range slices.Concat(sortedKeys(s.Env), sortedKeys(s.SecretEnv)) {
		if k == "" || strings.ContainsAny(k, "= \t\n") {
			return fmt.Errorf("env: %q is not a variable's name", k)
		}
	}
	for _, k := range sortedKeys(s.SecretEnv) {
		if _, both := s.Env[k]; both {
			return fmt.Errorf("%s is in env and secret_env: keep one", k)
		}
	}
	if s.Ports, err = normalPorts(s.Ports); err != nil {
		return err
	}
	for _, v := range s.Volumes {
		from, to, ok := strings.Cut(v, ":")
		if !ok || !strings.HasPrefix(to, "/") || !strings.HasPrefix(from, "/") && !objectName.MatchString(from) {
			return fmt.Errorf("volumes: %q: use \"<volume or absolute path>:<absolute path in the container>\", and \":ro\" after it for read-only", v)
		}
	}
	for _, v := range s.Tmpfs {
		if !strings.HasPrefix(v, "/") {
			return fmt.Errorf("tmpfs: %q: use an absolute path in the container", v)
		}
	}
	if len(s.Networks) == 0 {
		s.Networks = []string{"bridge"}
	}
	for _, n := range s.Networks {
		if err := checkName("networks", n); err != nil {
			return err
		}
		if (n == "host" || n == "none") && len(s.Networks) > 1 {
			return fmt.Errorf("networks: %q excludes other networks", n)
		}
	}
	if s.Networks[0] == "host" && len(s.Ports) > 0 {
		return errors.New("ports: a container on the host's network has its ports there already: drop ports")
	}
	if s.Memory != "" {
		n, err := parseSize(s.Memory)
		if err != nil {
			return fmt.Errorf("memory: %w", err)
		}
		s.Memory = formatSize(n)
	}
	if s.CPUs != nil && *s.CPUs <= 0 {
		return errors.New("cpus: use a number above 0")
	}
	for _, list := range []*[]string{&s.CapAdd, &s.CapDrop} {
		for i, name := range *list {
			(*list)[i] = capability(name)
		}
	}
	for i, h := range s.ExtraHosts {
		if s.ExtraHosts[i] = hostLine(h); s.ExtraHosts[i] == "" {
			return fmt.Errorf("extra_hosts: %q: use \"<name>:<address>\"", h)
		}
	}
	for i, ip := range s.DNS {
		if _, err := netip.ParseAddr(ip); err != nil {
			return fmt.Errorf("dns: %q is not an IP address", ip)
		}
		s.DNS[i] = address(ip)
	}
	if s.WorkingDir != "" {
		if !filepath.IsAbs(s.WorkingDir) {
			return fmt.Errorf("working_dir %q: use an absolute path", s.WorkingDir)
		}
		s.WorkingDir = filepath.Clean(s.WorkingDir)
	}
	for i, d := range s.Devices {
		if !strings.HasPrefix(d, "/") {
			return fmt.Errorf("devices: %q: use an absolute path", d)
		}
		s.Devices[i] = deviceName(d)
	}
	// Their order means nothing, unlike that of command and dns.
	for _, list := range []*[]string{&s.Volumes, &s.Tmpfs, &s.Networks, &s.CapAdd, &s.CapDrop, &s.ExtraHosts, &s.Devices} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
	}
	if len(s.Command) == 0 {
		s.Command = nil
	}
	return nil
}

// containerObserved is the whole container, as far as the type's attributes can
// say, and leaves out what is as the image or Docker has it by default: a
// container is made from its spec alone, so what the spec does not say is not
// to be there.
type containerObserved struct {
	Image      string            `json:"image"`
	Command    []string          `json:"command,omitempty"`
	Entrypoint string            `json:"entrypoint,omitempty"`
	Running    bool              `json:"running"`
	Restart    string            `json:"restart"`
	Env        map[string]string `json:"env,omitempty"`
	SecretEnv  map[string]string `json:"secret_env,omitempty"` // digests
	Ports      []string          `json:"ports,omitempty"`
	Volumes    []string          `json:"volumes,omitempty"`
	Tmpfs      []string          `json:"tmpfs,omitempty"`
	Networks   []string          `json:"networks,omitempty"`
	User       string            `json:"user,omitempty"`
	WorkingDir string            `json:"working_dir,omitempty"`
	Hostname   string            `json:"hostname,omitempty"`
	ExtraHosts []string          `json:"extra_hosts,omitempty"`
	DNS        []string          `json:"dns,omitempty"`
	Memory     string            `json:"memory,omitempty"`
	CPUs       float64           `json:"cpus,omitempty"`
	Init       bool              `json:"init,omitempty"`
	ReadOnly   bool              `json:"read_only,omitempty"`
	Privileged bool              `json:"privileged,omitempty"`
	CapAdd     []string          `json:"cap_add,omitempty"`
	CapDrop    []string          `json:"cap_drop,omitempty"`
	Devices    []string          `json:"devices,omitempty"`
	LogDriver  string            `json:"log_driver,omitempty"`
	LogOptions map[string]string `json:"log_options,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
}

type container struct{}

// Container is the docker_container type.
var Container = resource.Define[containerSpec, containerObserved, struct{}](
	"docker_container",
	"A container of the host's Docker Engine. Docker cannot change most of a container, so a change makes it again from the config, and puts the old one back when the new one does not start; only restart and running change in place. A plan compares every attribute here with the container, also those the config omits, but for log_driver and log_options. A change of a resource in triggered_by makes the container again, as for a file it mounts. Volumes stay when the container is made again or removed, unnamed ones too. For several containers that belong together, use docker_compose.",
	false,
	container{},
)

// DeleteBeforeReplace has the old container free its ports for one of another
// name.
func (container) DeleteBeforeReplace() {}

func (container) ID(s *containerSpec) string { return s.Name }

func (container) Read(c *resource.Ctx, s *containerSpec) (o containerObserved, exists bool, err error) {
	var info containerInfo
	exists, err = find(c, "container", s.Name, &info)
	if err != nil || !exists {
		return o, false, err
	}
	o, err = observe(c, s, &info)
	for k := range o.Env {
		if _, set := s.Env[k]; !set {
			// Plans show it, and it can be a secret: one that was in secret_env.
			o.Env[k] = "(hidden, as the config does not set it)"
		}
	}
	return o, true, err
}

// observe has the values that Read hides, for a container that is made again.
func observe(c *resource.Ctx, s *containerSpec, info *containerInfo) (containerObserved, error) {
	var img, named imageInfo
	hasImage, err := inspect(c, "image", info.Image, &img)
	if err != nil {
		return containerObserved{}, err
	}
	proxies, err := proxyEnv()
	if err != nil {
		return containerObserved{}, err
	}
	img.Config.Env = append(img.Config.Env, proxies...)
	o := info.observe(s, img, hasImage)
	if _, err := inspect(c, "image", imageName(info.Config.Image), &named); err != nil {
		return o, err
	}
	if named.ID != "" && named.ID != info.Image {
		o.Image += outdated
	}
	for k, v := range o.SecretEnv {
		if o.SecretEnv[k], err = provider.Digest(c, v); err != nil {
			return o, err
		}
	}
	return o, nil
}

// proxyEnv gives the variables that the docker command sets in every container
// it makes, from the proxies in root's config.json: they are no one's change.
func proxyEnv() ([]string, error) {
	raw, err := os.ReadFile("/root/.docker/config.json")
	if errors.Is(err, os.ErrNotExist) || err == nil && len(raw) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var config struct {
		Proxies map[string]struct{ HTTPProxy, HTTPSProxy, FTPProxy, NoProxy, AllProxy string }
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, fmt.Errorf("root's .docker/config.json: %w", err)
	}
	p, ok := config.Proxies["unix:///var/run/docker.sock"]
	if !ok {
		p = config.Proxies["default"]
	}
	var out []string
	for _, kv := range [][2]string{{"HTTP_PROXY", p.HTTPProxy}, {"HTTPS_PROXY", p.HTTPSProxy}, {"FTP_PROXY", p.FTPProxy}, {"NO_PROXY", p.NoProxy}, {"ALL_PROXY", p.AllProxy}} {
		if kv[1] != "" {
			out = append(out, kv[0]+"="+kv[1], strings.ToLower(kv[0])+"="+kv[1])
		}
	}
	return out, nil
}

// outdated is what follows an image in the observation of a container that
// runs an earlier image of that name.
const outdated = " (an earlier one)"

func (container) Desired(c *resource.Ctx, s *containerSpec) (containerObserved, error) {
	o := containerObserved{
		Image: s.Image, Command: s.Command, Entrypoint: s.Entrypoint, Running: *s.Running, Restart: s.Restart,
		Env: s.Env, Ports: s.Ports, Volumes: s.Volumes, Tmpfs: s.Tmpfs, Networks: s.Networks,
		User: s.User, WorkingDir: s.WorkingDir, Hostname: s.Hostname, ExtraHosts: s.ExtraHosts, DNS: s.DNS,
		Memory: s.Memory, Init: s.Init, ReadOnly: s.ReadOnly, Privileged: s.Privileged,
		CapAdd: s.CapAdd, CapDrop: s.CapDrop, Devices: s.Devices,
		LogDriver: s.LogDriver, LogOptions: s.LogOptions, Labels: s.Labels,
	}
	if s.CPUs != nil {
		o.CPUs = *s.CPUs
	}
	if len(s.SecretEnv) > 0 {
		o.SecretEnv = map[string]string{}
	}
	for k, v := range s.SecretEnv {
		var err error
		if o.SecretEnv[k], err = provider.Digest(c, string(v)); err != nil {
			return o, err
		}
	}
	return o, nil
}

func (t container) Create(c *resource.Ctx, s *containerSpec, existing *containerObserved) (struct{}, error) {
	want, err := t.Desired(c, s)
	if err != nil {
		return struct{}{}, err
	}
	if existing != nil {
		if same(want, *existing) {
			return struct{}{}, nil
		}
		return struct{}{}, t.Update(c, s, *existing, struct{}{})
	}
	if again, err := t.takeBack(c, s.Name); err != nil || again {
		if err == nil {
			err = t.recreate(c, s)
		}
		return struct{}{}, err
	}
	err = t.create(c, s.Name, want, t.secrets(s), nil)
	if err == nil && want.Running {
		err = t.start(c, s.Name)
	}
	if err != nil {
		if rmErr := removeNamed(c, "container", s.Name, "--force", "--volumes"); rmErr != nil {
			err = fmt.Errorf("%w\nand the container cannot be removed: %w", err, rmErr)
		}
	}
	return struct{}{}, err
}

func (container) secrets(s *containerSpec) map[string]string {
	out := map[string]string{}
	for k, v := range s.SecretEnv {
		out[k] = string(v)
	}
	return out
}

func (t container) Update(c *resource.Ctx, s *containerSpec, current containerObserved, _ struct{}) error {
	want, err := t.Desired(c, s)
	if err != nil {
		return err
	}
	again, err := t.takeBack(c, s.Name)
	if err != nil {
		return err
	}
	inPlace := current
	inPlace.Running, inPlace.Restart = want.Running, want.Restart
	if again || !same(inPlace, want) {
		return t.recreate(c, s)
	}
	if current.Restart != want.Restart {
		if _, err := docker(c, "update", "--restart="+want.Restart, s.Name); err != nil {
			return err
		}
	}
	switch {
	case current.Running == want.Running:
		return nil
	case want.Running:
		return t.start(c, s.Name)
	}
	_, err = docker(c, "stop", s.Name)
	return err
}

func (t container) Trigger(c *resource.Ctx, s *containerSpec) error {
	if *resource.RunValue[bool](c, "made container "+s.Name) {
		return nil // by the update before it
	}
	if _, err := t.takeBack(c, s.Name); err != nil {
		return err
	}
	return t.recreate(c, s)
}

// asideSuffix is what the name of the old container ends with while recreate
// makes the new one. One is left when the host goes down meanwhile.
const asideSuffix = ".tend-old"

// takeBack looks for a container that a recreate cut short left set aside. If
// the new one runs, the old one goes. Else the old one, which may still run, is
// back in its place, and the container is to be made again.
func (container) takeBack(c *resource.Ctx, name string) (again bool, err error) {
	old := name + asideSuffix
	var now containerInfo
	if there, err := inspect(c, "container", old, new(struct{})); err != nil || !there {
		return false, err
	}
	if there, err := inspect(c, "container", name, &now); err != nil {
		return false, err
	} else if there && now.State.Running {
		return false, removeNamed(c, "container", old, "--force")
	}
	if err := removeNamed(c, "container", name, "--force"); err != nil {
		return false, err
	}
	_, err = docker(c, "rename", old, name)
	return true, err
}

// recreate makes the container again. The old one runs until the new one is
// made, and is back when that does not start.
func (t container) recreate(c *resource.Ctx, s *containerSpec) error {
	var info containerInfo
	there, err := inspect(c, "container", s.Name, &info)
	if err != nil {
		return err
	}
	if !there {
		return fmt.Errorf("the container %s %w", s.Name, resource.ErrDisappeared)
	}
	live, err := observe(c, s, &info)
	if err != nil {
		return err
	}
	want, err := t.Desired(c, s)
	if err != nil {
		return err
	}
	if want, err = keepIgnored(c, want, live); err != nil {
		return err
	}
	want.Image = strings.TrimSuffix(want.Image, outdated)
	secrets := t.secrets(s)
	if _, ignored := c.Ignored["secret_env"]; ignored {
		// Its values, of which want has digests.
		env := environment(info.Config.Env)
		for k := range want.SecretEnv {
			secrets[k] = env[k]
		}
	}
	var img imageInfo
	if there, err := inspect(c, "image", want.Image, &img); err != nil {
		return err
	} else if !there { // before the name is taken from the old one
		if _, err := docker(c, "pull", "--quiet", want.Image); err != nil {
			return err
		}
	}

	old := s.Name + asideSuffix
	if _, err := docker(c, "rename", s.Name, old); err != nil {
		return err
	}
	stopped := false
	err = t.create(c, s.Name, want, secrets, info.unnamed(want))
	if err == nil && (info.State.Running || info.State.Restarting) {
		stopped = true
		_, err = docker(c, "stop", old)
	}
	if err == nil && want.Running {
		err = t.start(c, s.Name)
	}
	if err == nil {
		*resource.RunValue[bool](c, "made container "+s.Name) = true
		_, err = docker(c, "container", "rm", "--force", old)
		return err
	}
	back := func(args ...string) {
		if _, backErr := docker(c, args...); backErr != nil && !missing(backErr) {
			err = fmt.Errorf("%w\nand the old container cannot be put back: %w", err, backErr)
		}
	}
	if rmErr := removeNamed(c, "container", s.Name, "--force"); rmErr != nil {
		return fmt.Errorf("%w\nand the old container, %s, cannot be put back: %w", err, old, rmErr)
	}
	back("rename", old, s.Name)
	if stopped {
		// A stop that Ctrl-C cut short goes on in Docker, and would end the
		// container after the start: this waits for it.
		back("stop", s.Name)
		back("start", s.Name)
	}
	return err
}

// create makes the container o, without starting it. secrets has the values
// of o.SecretEnv, and more is further volumes, which o does not show.
func (container) create(c *resource.Ctx, name string, o containerObserved, secrets map[string]string, more []string) error {
	args := []string{"container", "create", "--name=" + name, "--restart=" + o.Restart, "--network=" + o.Networks[0]}
	args = flags(args, "--env", pairs(o.Env)...)
	// Its value comes from the command's environment: any user can read the
	// arguments.
	var env []string
	for _, k := range sortedKeys(o.SecretEnv) {
		args = append(args, "--env="+k)
		env = append(env, k+"="+secrets[k])
	}
	args = flags(args, "--publish", o.Ports...)
	args = flags(args, "--volume", slices.Concat(o.Volumes, more)...)
	args = flags(args, "--tmpfs", o.Tmpfs...)
	args = flags(args, "--user", o.User)
	args = flags(args, "--workdir", o.WorkingDir)
	args = flags(args, "--hostname", o.Hostname)
	args = flags(args, "--add-host", o.ExtraHosts...)
	args = flags(args, "--dns", o.DNS...)
	args = flags(args, "--memory", o.Memory)
	if o.CPUs > 0 {
		args = append(args, "--cpus="+formatNumber(o.CPUs))
	}
	args = flags(args, "--cap-add", o.CapAdd...)
	args = flags(args, "--cap-drop", o.CapDrop...)
	args = flags(args, "--device", o.Devices...)
	args = flags(args, "--log-driver", o.LogDriver)
	args = flags(args, "--log-opt", pairs(o.LogOptions)...)
	args = flags(args, "--label", pairs(o.Labels)...)
	args = flags(args, "--entrypoint", o.Entrypoint)
	args = append(args, fmt.Sprintf("--init=%t", o.Init), fmt.Sprintf("--read-only=%t", o.ReadOnly), fmt.Sprintf("--privileged=%t", o.Privileged))
	args = append(append(args, o.Image), o.Command...)
	if _, err := run(c, resource.Command{Name: "docker", Args: args, Env: env}); err != nil {
		return err
	}
	// Docker before 25 takes one network when it makes a container.
	for _, n := range o.Networks[1:] {
		if _, err := docker(c, "network", "connect", n, name); err != nil {
			return err
		}
	}
	return nil
}

// settle is how long a container that was started must keep running for the
// start to count.
const settle = time.Second

// start starts the container, and fails when its program ends at once.
func (container) start(c *resource.Ctx, name string) error {
	if _, err := docker(c, "start", name); err != nil {
		return err
	}
	time.Sleep(settle)
	var info containerInfo
	if there, err := inspect(c, "container", name, &info); err != nil {
		return err
	} else if there && info.running() {
		return nil
	}
	status := ""
	if info.State.ExitCode != 0 { // 0 also while Docker tries again
		status = fmt.Sprintf(" with status %d", info.State.ExitCode)
	}
	return fmt.Errorf("the container ended%s as soon as it was started%s", status, logs(c, "logs", "--tail=20", name))
}

// logs is what a docker command prints of a container's last output, for an
// error.
func logs(c *resource.Ctx, args ...string) string {
	out, err := c.Run(resource.Command{Name: "docker", Args: args, User: "root"})
	if out = strings.TrimSpace(out); err != nil || out == "" {
		return ""
	}
	return ":\n" + out
}

func (container) Delete(c *resource.Ctx, s *containerSpec, _ struct{}) error {
	var info containerInfo
	there, err := find(c, "container", s.Name, &info)
	if err != nil {
		return err
	}
	if there && info.State.Running {
		if _, err := docker(c, "stop", s.Name); err != nil && !missing(err) {
			return err
		}
	}
	if err := errors.Join(removeNamed(c, "container", s.Name, "--force"), removeNamed(c, "container", s.Name+asideSuffix, "--force")); err != nil {
		return err
	}
	for _, m := range info.Mounts {
		if m.Type == "volume" && unnamed.MatchString(m.Name) {
			c.Logf("keeping the unnamed volume it had at %s: docker volume rm %s deletes it", m.Destination, m.Name)
		}
	}
	return nil
}

func (container) CheckRemovals(c *resource.Ctx, specs []*containerSpec) ([]resource.RemovalCheck, error) {
	return checkRunning(c, len(specs))
}

// unnamed matches the name Docker gives a volume without one.
var unnamed = regexp.MustCompile(`^[0-9a-f]{64}$`)

// extra returns the entries of live that the image does not have, or has
// otherwise, and those that the spec sets. Without the image, which someone
// removed, it is only these.
func extra[V any](live, image map[string]string, hasImage bool, spec map[string]V) map[string]string {
	out := maps.Clone(live)
	maps.DeleteFunc(out, func(k, v string) bool {
		if _, set := spec[k]; set {
			return false
		}
		was, is := image[k]
		return !hasImage || is && was == v
	})
	return out
}
