package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// dockerInstall are the commands that install Docker, by image. Each of the
// distributions has another version. findutils has the xargs that dockerd needs,
// which EL8's image lacks.
func dockerInstall(image string) string {
	switch name, _, _ := strings.Cut(imageName(image), "-"); name {
	case "ubuntu":
		return "apt-get update -q && apt-get install -y -q docker.io docker-compose-v2 docker-buildx"
	case "debian":
		return "apt-get update -q && apt-get install -y -q docker.io docker-cli docker-compose docker-buildx"
	case "fedora":
		return "dnf install -y -q moby-engine docker-cli docker-compose docker-buildx"
	}
	return "curl -fsSo /etc/yum.repos.d/docker-ce.repo https://download.docker.com/linux/centos/docker-ce.repo && " +
		"dnf install -y -q docker-ce docker-ce-cli containerd.io docker-compose-plugin docker-buildx-plugin iptables findutils"
}

// dockerImage builds an image of image with Docker in it, and what the tests
// need to pull nothing from Docker Hub, which limits that: a registry and
// busybox. It is named after what it is made from, and stays for the next test.
func dockerImage(t *testing.T, image string) string {
	t.Helper()
	file := "FROM " + image + "\nRUN " + dockerInstall(image) + `
COPY --from=registry:2 /bin/registry /usr/local/bin/registry
COPY --from=busybox:1.37-musl /bin /opt/busybox/bin
`
	tag := fmt.Sprintf("tend-e2e-docker:%s-%.8x", imageName(image), sha256.Sum256([]byte(file)))
	// One at a time: Docker fails one of two builds that end with the same
	// image. The tests that want it can be processes of their own.
	lock, err := os.Create(filepath.Join(os.TempDir(), strings.ReplaceAll(tag, ":", "-")+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if exec.Command("docker", "image", "inspect", tag).Run() == nil {
		return tag
	}
	cmd := exec.Command("docker", "build", "-q", "-t", tag, "-")
	cmd.Stdin = strings.NewReader(file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v: %s", tag, err, out)
	}
	return tag
}

// dockerd starts Docker where no systemd does. The processes leave the root
// cgroup, which could otherwise not limit a container's memory.
const dockerd = `
mkdir -p /sys/fs/cgroup/init
xargs -rn1 < /sys/fs/cgroup/cgroup.procs > /sys/fs/cgroup/init/cgroup.procs 2>/dev/null || :
sed -e 's/ / +/g' -e 's/^/+/' < /sys/fs/cgroup/cgroup.controllers > /sys/fs/cgroup/cgroup.subtree_control || :
setsid dockerd >/var/log/dockerd.log 2>&1 </dev/null &
for i in $(seq 150); do docker version >/dev/null 2>&1 && exit; sleep 0.2; done
tail -n 20 /var/log/dockerd.log; exit 1`

const stopDocker = "p=$(cat /var/run/docker.pid); kill $p; while kill -0 $p 2>/dev/null; do sleep 0.1; done; "

// newDockerHost starts a container in which Docker runs and has the image
// app:1, which sleeps.
func newDockerHost(t *testing.T, image string) *host {
	t.Helper()
	h := newHost(t, dockerImage(t, image), "--privileged", "--init", "-v", "/var/lib/docker")
	h.sh(dockerd)
	h.appImage("app:1", "one")
	return h
}

// appImage builds an image that stops at once when it is told to.
func (h *host) appImage(name, version string) {
	h.t.Helper()
	h.sh(`printf 'FROM scratch\nCOPY bin /bin\nENV VERSION=` + version + ` PATH=/bin\nSTOPSIGNAL SIGKILL\nCMD ["sleep","10000"]\n' | docker build -q -t ` + name + ` -f - /opt/busybox`)
}

// inspect gives a field of a container, network or other object.
func (h *host) inspect(name, format string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("docker inspect --format " + quote(format) + " " + name))
}

// fails applies g, which must fail with an error that has every one of want.
func (h *host) fails(g *graph.Graph, want ...string) {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, nil, nil)
	for _, w := range want {
		if err == nil || !strings.Contains(err.Error(), w) {
			h.t.Fatalf("got %v, want %q", err, w)
		}
	}
}

func want(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %q, want %q", what, got, want)
	}
}

// takes is what the plan says that the change of the resource at addr takes along.
func takes(p *engine.Plan, addr string) string {
	for _, ch := range p.Changes {
		if ch.Address == addr {
			return strings.Join(ch.Takes, ", ")
		}
	}
	return "no change of " + addr
}

var dockerProvider = provided("docker")

func TestDockerContainer(t *testing.T) {
	onHosts(t, dockerHosts, func(t *testing.T, h *host) {
		web := func(attrs string) *graph.Graph {
			return h.graph(dockerProvider + "docker_container \"web\" {\n  name = \"web\"\n  image = \"app:1\"\n" + attrs + "\n}\n")
		}
		const secret = "it's a $ecret"
		full := `
  command     = ["sleep", "20000"]
  env         = { A = "x y", EMPTY = "", VERSION = "mine" }
  secret_env  = { TOKEN = ` + hclString(secret) + ` }
  ports       = ["127.0.0.1:18080:80", "9000-9001:9000-9001/udp"]
  volumes     = ["data:/data", "/srv:/srv:ro"]
  tmpfs       = ["/run:size=1m"]
  user        = "1000:1000"
  working_dir = "/data/"
  hostname    = "webhost"
  extra_hosts = ["db=10.0.0.5", "six:[0:0::1]"]
  dns         = ["10.0.0.53", "2001:DB8::1"]
  memory      = "64m"
  cpus        = 0.5
  init        = true
  read_only   = true
  cap_add     = ["cap_net_admin"]
  cap_drop    = ["ALL"]
  devices     = ["/dev/null:/dev/xnull"]
  log_driver  = "json-file"
  log_options = { max-size = "1m" }
  labels      = { team = "a" }
`
		want(t, "a bare container", summary(h.apply(web(""))), "docker_container.web:create")
		first := h.inspect("web", "{{.Id}}")
		want(t, "restart policy", h.inspect("web", "{{.HostConfig.RestartPolicy.Name}}"), "unless-stopped")

		p := h.apply(web(full))
		want(t, "with every attribute", summary(p), "docker_container.web:update")
		if h.inspect("web", "{{.Id}}") == first {
			t.Error("it was not made again")
		}
		want(t, "the secret", h.sh("docker exec web printenv TOKEN"), secret+"\n")
		raw, _ := json.Marshal(p)
		if strings.Contains(string(raw), "ecret\"") || h.root("grep -r 'a $ecret' /var/lib/tend").Run() == nil {
			t.Errorf("the plan or the state has the secret: %s", raw)
		}
		want(t, "containers", h.sh("docker ps -a --format '{{.Names}}'"), "web\n")

		// In place: whether it runs, and when it starts again.
		id := h.inspect("web", "{{.Id}}")
		h.apply(web(full + "restart = \"on-failure:3\"\nrunning = false"))
		want(t, "stopped", h.inspect("web", "{{.Id}} {{.State.Running}} {{.HostConfig.RestartPolicy.Name}}"), id+" false on-failure")
		h.apply(web(full))
		want(t, "started", h.inspect("web", "{{.Id}} {{.State.Running}}"), id+" true")

		// Changes by hand.
		h.sh("docker stop web")
		p = h.apply(web(full))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "running" {
			t.Errorf("a stopped container: %+v", p)
		}
		h.sh("docker rm -f web")
		if p = h.apply(web(full)); len(p.Drift) != 1 || !p.Drift[0].Gone {
			t.Errorf("a removed container: %+v", p)
		}
		h.sh("docker network create other && docker network connect other web")
		want(t, "a network added by hand", summary(h.apply(web(full))), "docker_container.web:update")

		// Attributes that leave the config leave the container, and the plan
		// does not show what secrets they had.
		p = h.apply(web(""))
		if raw, _ := json.Marshal(p); strings.Contains(string(raw), "a $ecret") || !strings.Contains(string(raw), `"TOKEN":"(hidden`) {
			t.Errorf("the plan of a dropped secret: %s", raw)
		}
		want(t, "bare again", h.inspect("web", "user {{.Config.User}} {{.HostConfig.Memory}} {{.HostConfig.Binds}} {{.HostConfig.CapAdd}} {{.Config.Cmd}}"), "user  0 [] [] [sleep 10000]")

		// One that does not start leaves the old one as it was.
		id = h.inspect("web", "{{.Id}}")
		h.fails(web(`command = ["sh", "-c", "echo oh no; exit 3"]`), "as soon as it was started", "oh no")
		h.fails(web(`command = ["nothere"]`), "nothere")
		want(t, "after failures", h.inspect("web", "{{.Id}} {{.State.Running}}"), id+" true")
		want(t, "containers", h.sh("docker ps -a --format '{{.Names}}'"), "web\n")

		// The image's name moves to another image.
		h.appImage("app:1", "two")
		p = h.apply(web(""))
		if len(p.Changes) != 1 || p.Changes[0].Diff[0].Attr != "image" {
			t.Errorf("another image: %+v", p)
		}
		want(t, "the new image", h.sh("docker exec web printenv VERSION"), "two\n")

		// An ignored change by hand outlives an update that makes it again.
		h.sh("docker rm -f web && docker run -d --name web --restart unless-stopped -e BY=hand app:1")
		ignoring := "lifecycle {\n    ignore_changes = [\"env\"]\n  }\n"
		h.apply(web(ignoring))
		h.apply(web(ignoring + "labels = { a = \"b\" }"))
		want(t, "ignored env", h.sh("docker exec web printenv BY"), "hand\n")

		// The data of a volume without a name goes along.
		h.sh("docker rm -f web && docker run -d --name web --restart unless-stopped -v /var/data app:1 && docker exec web sh -c 'echo kept > /var/data/f'")
		h.apply(web(`labels = { a = "c" }`))
		want(t, "the unnamed volume", h.sh("docker exec web cat /var/data/f"), "kept\n")

		// An apply that was cut short: before the new one was made, and after.
		h.sh("docker rename web web.tend-old")
		h.apply(web(`labels = { a = "d" }`))
		want(t, "the volume of the one set aside", h.sh("docker exec web cat /var/data/f"), "kept\n")
		h.sh("docker create --name web.tend-old app:1")
		h.apply(web(`labels = { a = "e" }`))
		h.sh("docker rename web web.tend-old && docker create --name web --restart unless-stopped --label a=e app:1")
		h.apply(web(`labels = { a = "e" }`))
		want(t, "running containers", h.sh("docker ps --format '{{.Names}}'"), "web\n")
		want(t, "containers", h.sh("docker ps -a --format '{{.Names}}'"), "web\n")

		// Another name makes way for the new one, whose port it had.
		h.apply(web(`ports = ["18080:80"]`))
		moved := h.graph(dockerProvider + "docker_container \"web\" {\n  name = \"web2\"\n  image = \"app:1\"\n  ports = [\"18080:80\"]\n}\n")
		want(t, "another name", summary(h.apply(moved)), "docker_container.web:replace")
		want(t, "containers", h.sh("docker ps -a --format '{{.Names}}'"), "web2\n")
		want(t, "removal", summary(h.apply(h.graph(dockerProvider))), "docker_container.web:delete")
		want(t, "containers", h.sh("docker ps -aq"), "")

		// Docker takes the start of an ID for a name, tend does not.
		id = strings.TrimSpace(h.sh("docker run -d --name victim app:1"))
		hex := h.graph(dockerProvider + "docker_container \"web\" {\n  name = \"" + id[:8] + "\"\n  image = \"app:1\"\n}\n")
		want(t, "the start of an ID", summary(h.apply(hex)), "docker_container.web:create")
		h.sh("docker rm -f $(docker ps -aq --filter name=^" + id[:8] + "$)")
		h.apply(h.graph(dockerProvider))
		want(t, "containers", h.sh("docker ps --format '{{.Names}}'"), "victim\n")
		h.sh("docker rm -f victim")

		// The proxies that the docker command gives every container are no
		// difference.
		h.sh(`mkdir -p /root/.docker && echo '{"proxies":{"default":{"httpProxy":"http://proxy:3128","noProxy":"localhost"}}}' > /root/.docker/config.json`)
		h.apply(web(""))
		want(t, "the proxy", h.sh("docker exec web printenv http_proxy"), "http://proxy:3128\n")
		h.apply(h.graph(dockerProvider))
		h.sh("rm /root/.docker/config.json")

		// A failed create leaves nothing, and what was there is adopted.
		h.fails(web(`command = ["false"]`), "as soon as it was started")
		want(t, "containers", h.sh("docker ps -aq"), "")
		h.sh("docker run -d --name web --restart unless-stopped app:1")
		want(t, "one that was there", summary(h.apply(web(""))), "docker_container.web:create(adopt)")
		h.undecided(h.graph(dockerProvider), "docker_container.web")
		h.apply(h.graph(dockerProvider + removed("docker_container.web", "forget")))
		want(t, "a forgotten one", h.inspect("web", "{{.State.Running}}"), "true")
	})
}

// TestDockerCancel cancels an apply while Docker stops the old container, which
// takes its ten seconds: that one has to be running afterwards.
func TestDockerCancel(t *testing.T) {
	onHosts(t, dockerHosts, func(t *testing.T, h *host) {
		h.sh(`printf 'FROM app:1\nSTOPSIGNAL SIGTERM\n' | docker build -q -t slow:1 -`)
		cfg := func(label string) *graph.Graph {
			return h.graph(dockerProvider + "docker_container \"slow\" {\n  name = \"slow\"\n  image = \"slow:1\"\n  labels = { v = \"" + label + "\" }\n}\n")
		}
		h.apply(cfg("1"))
		id := h.inspect("slow", "{{.Id}}")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		g := cfg("2")
		go func() {
			_, err := h.target.Apply(ctx, g, nil, nil)
			done <- err
		}()
		h.sh("for i in $(seq 200); do docker inspect slow.tend-old slow >/dev/null 2>&1 && break; sleep 0.1; done; sleep 1")
		cancel()
		if err := <-done; err == nil {
			t.Fatal("the apply went through")
		}
		time.Sleep(11 * time.Second) // a stop that still goes on would end it
		want(t, "the old container", h.inspect("slow", "{{.Id}} {{.State.Running}}"), id+" true")
		want(t, "containers", h.sh("docker ps -a --format '{{.Names}}'"), "slow\n")
		h.apply(cfg("2"))
	})
}

func TestDockerCompose(t *testing.T) {
	onHosts(t, dockerHosts, func(t *testing.T, h *host) {
		h.sh("mkdir -p /srv/app")
		app := func(content, attrs, more string) *graph.Graph {
			return h.graph(dockerProvider+`
file "compose" {
  path    = "/srv/app/compose.yaml"
  content = file("compose.yaml")
}
docker_compose "app" {
  name = "app"
  file = file.compose.path
`+attrs+"\n}\n"+more, "compose.yaml", content)
		}
		const base = `
services:
  web:
    image: app:1
    environment: {LEVEL: info, PRICE: "$$5"}
    depends_on: {migrate: {condition: service_completed_successfully}}
    volumes: [data:/data]
  migrate:
    image: app:1
    command: ["true"]
  worker:
    image: app:1
    scale: 2
volumes: {data: {}}
`
		names := func() string {
			return strings.Join(strings.Fields(h.sh("docker ps -a --format '{{.Names}}' | sort")), " ")
		}
		want(t, "a new project", summary(h.apply(app(base, "", ""))), "file.compose:create docker_compose.app:create")
		want(t, "containers", names(), "app-migrate-1 app-web-1 app-worker-1 app-worker-2")
		want(t, "the file's path", h.inspect("app-web-1", `{{index .Config.Labels "com.docker.compose.project.config_files"}}`), "/srv/app/compose.yaml")

		// The plan knows what a new file changes before it is written.
		worker := h.inspect("app-worker-1", "{{.Id}}")
		p := h.apply(app(strings.Replace(base, "info", "debug", 1), "", ""))
		want(t, "a changed file", summary(p), "file.compose:update docker_compose.app:update")
		diff, _ := json.Marshal(p.Changes[1].Diff)
		var services []struct{ Old, New map[string]string }
		if err := json.Unmarshal(diff, &services); err != nil || len(services) != 1 {
			t.Fatalf("diff %s: %v", diff, err)
		}
		for name, was := range services[0].Old {
			if changed := was != services[0].New[name]; changed != (name == "web") {
				t.Errorf("the plan has %s from %q to %q", name, was, services[0].New[name])
			}
		}
		want(t, "the service that stays", h.inspect("app-worker-1", "{{.Id}}"), worker)
		want(t, "a comment", summary(h.apply(app("# hello"+strings.Replace(base, "info", "debug", 1), "", ""))), "file.compose:update")

		// Changes by hand.
		h.sh("docker stop app-web-1 && docker rm -f app-worker-2")
		if p = h.apply(app(base, "", "")); len(p.Drift) != 1 {
			t.Errorf("no drift: %+v", p)
		}
		h.sh("docker compose -p app down")
		if p = h.apply(app(base, "", "")); len(p.Drift) != 1 || !p.Drift[0].Gone {
			t.Errorf("a project taken down by hand: %+v", p)
		}

		// A file whose changes by hand are kept.
		keeping := h.graph(dockerProvider+`
file "compose" {
  path    = "/srv/app/compose.yaml"
  content = file("compose.yaml")
  lifecycle {
    ignore_changes = ["sha256"]
  }
}
docker_compose "app" {
  name = "app"
  file = file.compose.path
}
`, "compose.yaml", base)
		h.apply(keeping)
		h.sh("sed -i s/info/byhand/ /srv/app/compose.yaml")
		want(t, "a file changed by hand", summary(h.apply(keeping)), "docker_compose.app:update")
		want(t, "its variable", h.sh("docker exec app-web-1 printenv LEVEL"), "byhand\n")
		h.apply(app(base+"\n# again\n", "", ""))

		// An env_file changed by hand shows, too.
		h.sh("echo A=1 > /srv/app/env")
		withEnv := strings.Replace(base, "  worker:\n", "  worker:\n    env_file: [env]\n", 1)
		h.apply(app(withEnv, "", ""))
		h.sh("echo A=2 > /srv/app/env")
		want(t, "a changed env_file", summary(h.apply(app(withEnv, "", ""))), "docker_compose.app:update")
		want(t, "its variable", h.sh("docker exec app-worker-1 printenv A"), "2\n")
		h.apply(app(base, "", ""))

		// A trigger makes the containers again.
		web := h.inspect("app-web-1", "{{.Id}}")
		conf := func(v string) string {
			return "file \"conf\" {\n  path = \"/srv/app/conf\"\n  content = \"" + v + "\"\n}\n"
		}
		h.apply(app(base, "triggered_by = [file.conf]", conf("a")))
		web = h.inspect("app-web-1", "{{.Id}}")
		want(t, "a trigger", summary(h.apply(app(base, "triggered_by = [file.conf]", conf("b")))), "file.conf:update docker_compose.app:trigger")
		if h.inspect("app-web-1", "{{.Id}}") == web {
			t.Error("the trigger did not make the containers again")
		}

		// A service that leaves the file goes, and one that fails is told.
		h.fails(app(base+"\n# now\n", "", "docker_compose \"b\" {\n  name = \"b\"\n  file = \"/srv/app/compose.yaml\"\n}\n"), "docker_compose.b must come after file.compose")
		only := "services: {web: {image: \"app:1\", volumes: [\"data:/data\"]}}\nvolumes: {data: {}}\n"
		h.apply(app(only, "", ""))
		want(t, "containers", names(), "app-web-1")
		h.fails(app(strings.Replace(only, `"app:1",`, `"app:1", command: [sh, -c, "echo oh no; exit 3"],`, 1), "", ""), "the service web is not running", "but ended with status 3", "oh no")
		h.fails(app(strings.Replace(only, `"app:1",`, `"app:1", restart: always, command: [sh, -c, "echo oh no; exit 3"],`, 1), "", ""), "but restarting", "oh no")
		h.fails(app("services: [", "", ""), "the compose file /srv/app/compose.yaml")
		h.apply(app(only, "", ""))

		// Removal goes without the file, and keeps the volume.
		h.sh("docker exec app-web-1 sh -c 'echo kept > /data/f'; rm /srv/app/compose.yaml")
		h.apply(h.graph(dockerProvider))
		want(t, "containers", names(), "")
		want(t, "volumes", h.sh("docker volume ls -q"), "app_data\n")
	})
}

// TestDockerComposeServices has services that depend on each other: one that
// shares another one's network, and one that others come to wait for while they
// run.
func TestDockerComposeServices(t *testing.T) {
	onHosts(t, dockerHosts, func(t *testing.T, h *host) {
		shared := "\nservices:\n  a: {image: \"app:1\"}\n  b: {image: \"app:1\", network_mode: \"service:a\", pid: \"service:a\"}\n"
		second := func(content string) *graph.Graph {
			return h.graph(dockerProvider+`
file "compose" {
  path    = "/srv/second.yaml"
  content = file("compose.yaml")
}
docker_compose "second" {
  name = "second"
  file = file.compose.path
}
`, "compose.yaml", content)
		}
		h.apply(second(shared))
		p := h.apply(second(strings.Replace(shared, "a: {image: \"app:1\"}", "a: {image: \"app:1\", environment: {X: y}}", 1)))
		if raw, _ := json.Marshal(p); !strings.Contains(string(raw), `"b":`) {
			t.Errorf("the plan: %s", raw)
		}
		h.apply(second("services:\n  a: {image: \"app:1\"}\n"))
		h.apply(second("services:\n  a: {image: \"app:1\", depends_on: {m: {condition: service_completed_successfully}}}\n  m: {image: \"app:1\", command: [\"true\"]}\n"))
		h.fails(second("services:\n  a: {image: \"app:1\"}\n  b: {image: \"app:1\", volumes_from: [a]}\n"), "volumes_from")
		h.apply(h.graph(dockerProvider))
	})
}

// registryUser is "tend" with the password "right", as htpasswd writes it.
const registryUser = `tend:$2y$05$PK9uGGu.QAtYuaA4G2RP1uYssq0huWh1sJqMmqRgpRKMdUWgtld/K`

func TestDockerImageAndLogin(t *testing.T) {
	onHosts(t, dockerHosts, func(t *testing.T, h *host) {
		h.sh(`mkdir -p /srv/registry && printf '%s\n' ` + quote(registryUser) + ` > /srv/registry/users && printf '
version: 0.1
storage: {filesystem: {rootdirectory: /srv/registry/data}, delete: {enabled: true}}
http: {addr: "127.0.0.1:5000"}
auth: {htpasswd: {realm: test, path: /srv/registry/users}}
' > /srv/registry/config.yml
setsid registry serve /srv/registry/config.yml >/var/log/registry.log 2>&1 </dev/null &
for i in $(seq 50); do docker login -u tend -p right localhost:5000 >/dev/null 2>&1 && break; sleep 0.1; done
for v in 1 2; do docker build -q -t localhost:5000/app:$v --label 'dev.tend.build={"context":"/elsewhere"}' - <<EOT
FROM app:1
LABEL v=$v
EOT
docker push -q localhost:5000/app:$v; docker image rm localhost:5000/app:$v; done
docker logout localhost:5000`)

		login := func(password string) string {
			return "docker_login \"r\" {\n  registry = \"localhost:5000\"\n  username = \"tend\"\n  password = \"" + password + "\"\n}\n"
		}
		image := func(v, attrs string) string {
			return "docker_image \"app\" {\n  name = \"localhost:5000/app:" + v + "\"\n  depends_on = [docker_login.r]\n" + attrs + "}\n"
		}
		const run = "docker_container \"app\" {\n  name = \"app\"\n  image = docker_image.app.name\n  triggered_by = docker_image.app\n}\n"
		// Its password is a secret, so what docker prints is only shown when asked for.
		h.fails(h.graph(dockerProvider+login("wrong")), "docker_login.r: docker: exit status 1 (output hidden)\nThe output is hidden")
		h.target.(*target.Remote).Reveal = true
		h.fails(h.graph(dockerProvider+login("wrong")), "docker_login.r", "nauthorized")
		h.target.(*target.Remote).Reveal = false
		p := h.apply(h.graph(dockerProvider + login("right") + image("1", "") + run))
		want(t, "all at once", summary(p), "docker_login.r:create docker_image.app:create docker_container.app:create")
		// tend plan --detailed-exitcode exits 0 only then. The image has nothing to observe.
		if p := h.plan(h.graph(dockerProvider + login("right") + image("1", "") + run)); !p.Done() {
			t.Errorf("the plan after the apply has something to record: %q", p.Unrecorded)
		}
		if raw, _ := json.Marshal(p); strings.Contains(string(raw), "right") {
			t.Errorf("the plan has the password: %s", raw)
		}

		// Another version: the old image goes once the container has moved on,
		// though it triggers the container.
		want(t, "another version", summary(h.apply(h.graph(dockerProvider+login("right")+image("2", "")+run))), "docker_image.app:replace docker_container.app:update")
		want(t, "images", h.sh("docker image ls --format '{{.Tag}}' localhost:5000/app"), "2\n")

		// A login changed or removed by hand.
		h.sh("docker logout localhost:5000")
		if p = h.apply(h.graph(dockerProvider + login("right") + image("2", "") + run)); len(p.Drift) != 1 || !p.Drift[0].Gone {
			t.Errorf("logged out by hand: %+v", p)
		}
		h.sh(`sed -i "s/$(printf tend:right | base64)/$(printf tend:other | base64)/" /root/.docker/config.json`)
		want(t, "another password", summary(h.apply(h.graph(dockerProvider+login("right")+image("2", "")+run))), "docker_login.r:update")

		// For another user.
		h.user("tester")
		h.sh("usermod -aG docker tester")
		h.apply(h.graph(dockerProvider + login("right") + image("2", "") + run + strings.Replace(strings.Replace(login("right"), `"r"`, `"t"`, 1), "username", "user = \"tester\"\n  username", 1)))
		h.sh("grep -q localhost:5000 /home/tester/.docker/config.json")

		// The image leaves the config with its container, in one apply.
		h.apply(h.graph(dockerProvider + login("right")))
		want(t, "images", h.sh("docker image ls -q localhost:5000/app"), "")
		h.apply(h.graph(dockerProvider))
		if h.root("grep -q localhost:5000 /root/.docker/config.json").Run() == nil {
			t.Error("still logged in")
		}
	})
}

func TestDockerImageBuild(t *testing.T) {
	onHosts(t, dockerHosts, func(t *testing.T, h *host) {
		h.sh("mkdir -p /srv/src")
		cfg := func(greeting, attrs string) *graph.Graph {
			return h.graph(dockerProvider + `
file "greeting" {
  path = "/srv/src/greeting"
  content = "` + greeting + `"
}
file "dockerfile" {
  path = "/srv/src/Dockerfile"
  content = <<-EOT
    FROM app:1 AS base
    ARG LEVEL=none
    ENV LEVEL=$LEVEL
    COPY greeting /greeting
    FROM base AS debug
    ENV DEBUG=1
    FROM base
  EOT
}
docker_image "built" {
  name         = "built:1"
  context      = "/srv/src"
  triggered_by = [file.greeting, file.dockerfile]
` + attrs + `
}
docker_container "built" {
  name         = "built"
  image        = docker_image.built.name
  triggered_by = [docker_image.built]
}
`)
		}
		h.apply(cfg("hello", ""))
		want(t, "the file", h.sh("docker exec built cat /greeting"), "hello")
		p := h.apply(cfg("bye", ""))
		want(t, "a changed context", summary(p), "file.greeting:update docker_image.built:trigger docker_container.built:trigger")
		want(t, "the file", h.sh("docker exec built cat /greeting"), "bye")
		h.apply(cfg("bye", "build_args = { LEVEL = \"info\" }\n  target = \"debug\""))
		want(t, "arguments and target", h.sh("docker exec built sh -c 'echo $LEVEL $DEBUG'"), "info 1\n")

		// Someone else's image under the name is built over.
		h.sh("docker tag app:1 built:1")
		if p = h.apply(cfg("bye", "")); len(p.Drift) == 0 {
			t.Errorf("no drift: %+v", p)
		}
		h.fails(cfg("bye", "target = \"nothere\""), "nothere")
		h.apply(h.graph(dockerProvider))
		want(t, "images", h.sh("docker image ls -q built"), "")
	})
}

func TestDockerNetworkAndVolume(t *testing.T) {
	onHosts(t, dockerHosts, func(t *testing.T, h *host) {
		cfg := func(network, volume, more string) *graph.Graph {
			return h.graph(dockerProvider + `
docker_network "app" {
  name = "app"
` + network + `
}
docker_volume "data" {
  name = "data"
` + volume + `
}
` + more)
		}
		const web = `
docker_container "web" {
  name     = "web"
  image    = "app:1"
  networks = [docker_network.app.name, "bridge"]
  volumes  = ["${docker_volume.data.name}:/data"]
}
`
		want(t, "all at once", summary(h.apply(cfg("", "", web))), "docker_network.app:create docker_volume.data:create docker_container.web:create")

		// Docker cannot change a network: its containers go back on the new one,
		// a stopped one and one that is not tend's too.
		h.sh("docker run -d --name other --network app --network-alias db app:1 && docker create --name off --network app app:1")
		id := h.inspect("web", "{{.Id}}")
		p := h.apply(cfg(`
  subnet   = "10.99.0.0/24"
  gateway  = "10.99.0.254"
  ip_range = "10.99.0.128/25"
  internal = true
  options  = { "com.docker.network.bridge.name" = "tendbr" }
  labels   = { a = "b" }`, "", web))
		want(t, "another subnet", summary(p), "docker_network.app:update")
		want(t, "the container", h.inspect("web", "{{.Id}}"), id)
		// Both the name and its alias must reach the same container.
		// Its address can change when Docker makes the network again.
		resolves := func(from, name string) {
			t.Helper()
			ip := h.inspect("other", "{{.NetworkSettings.Networks.app.IPAddress}}")
			if !strings.HasPrefix(ip, "10.99.0.") {
				t.Fatalf("other on app has address %q, want one in 10.99.0.0/24", ip)
			}
			out := h.sh("docker exec " + from + " nslookup -type=A " + name + " 127.0.0.11")
			if !slices.Contains(strings.Fields(out), ip) {
				t.Fatalf("lookup of %s from %s, want %s: %s", name, from, ip, out)
			}
		}
		h.sh("docker start off")
		resolves("off", "db")
		resolves("web", "other")
		h.fails(cfg("driver = \"nothere\"", "", web), "nothere")
		want(t, "a subnet the config leaves alone", summary(h.apply(cfg("ip_range = \"10.99.0.128/25\"\n  subnet = \"10.99.0.0/24\"", "", web))), "docker_network.app:update")
		h.apply(cfg("internal = true", "", web))
		want(t, "the subnet", h.inspect("app", "{{(index .IPAM.Config 0).Subnet}}"), "10.99.0.0/24")
		h.sh("docker run -d --name fixed --network app --ip 10.99.0.7 app:1")
		h.fails(cfg("subnet = \"10.98.0.0/24\"", "", web), "the container fixed has the fixed address 10.99.0.7")
		h.apply(cfg("", "", web))
		want(t, "a fixed address", h.inspect("fixed", "{{.NetworkSettings.Networks.app.IPAddress}}"), "10.99.0.7")
		h.sh("docker rm -f fixed")
		resolves("web", "db")
		h.sh("docker rm -f other off")

		// Docker cannot change a volume, so the plan says so.
		h.fails(cfg("", `labels = { a = "b" }`, web), "docker_volume.data", "Docker cannot change a volume")

		// Data is not deleted without a word. The network and the container go
		// first, in the same apply.
		h.sh("docker exec web sh -c 'echo mine > /data/f'")
		p = h.undecided(h.graph(dockerProvider), "docker_volume.data")
		if !strings.Contains(p.Problems[0].Message, "The volume data holds data") {
			t.Errorf("got %s", p.Problems[0].Message)
		}
		p = h.apply(h.graph(dockerProvider + removed("docker_volume.data", "delete")))
		want(t, "what goes with the volume", takes(p, "docker_volume.data"), "f")
		want(t, "what is left", h.sh("docker ps -aq; docker volume ls -q; docker network ls -q --filter name=app"), "")

		// tend cannot look into one that is mounted with options.
		h.apply(h.graph(dockerProvider + "docker_volume \"ram\" {\n  name = \"ram\"\n  options = { type = \"tmpfs\", device = \"tmpfs\" }\n}\n"))
		p = h.apply(h.graph(dockerProvider + removed("docker_volume.ram", "delete")))
		want(t, "what goes with a mounted one", takes(p, "docker_volume.ram"), "what is in it, which tend cannot list")

		// An empty one needs no decision, and one from before is adopted.
		h.sh("docker network create --label own=1 app")
		want(t, "a network that was there", summary(h.apply(cfg("", "", ""))), "docker_network.app:create(adopt) docker_volume.data:create")
		h.apply(cfg("internal = true", "", ""))
		want(t, "labels tend does not manage", h.inspect("app", "{{.Labels}} {{.Internal}}"), "map[own:1] true")
		p = h.apply(h.graph(dockerProvider + removed("docker_network.app", "delete")))
		want(t, "what goes with an empty one", takes(p, "docker_volume.data"), "")
		want(t, "what is left", h.sh("docker volume ls -q; docker network ls -q --filter name=app"), "")
	})
}

// TestDockerPlugin installs a plugin made of the registry, which listens on the
// socket that Docker expects of one, and serves it from the registry too.
func TestDockerPlugin(t *testing.T) {
	onHosts(t, dockerHosts, func(t *testing.T, h *host) {
		h.sh(`mkdir -p /srv/p/rootfs/run/docker/plugins && cp /usr/local/bin/registry /srv/p/rootfs/ && printf '
version: 0.1
storage: {inmemory: {}}
http: {net: unix, addr: /run/docker/plugins/p.sock}
' > /srv/p/rootfs/config.yml && cat > /srv/p/config.json <<'EOT'
{"description":"test","entrypoint":["/registry","serve","/config.yml"],"interface":{"types":["tend.test/1.0"],"socket":"p.sock"},
"env":[{"name":"LEVEL","settable":["value"],"value":"info"}],"linux":{"capabilities":null}}
EOT
printf 'version: 0.1\nstorage: {inmemory: {}}\nhttp: {addr: "127.0.0.1:5000"}\n' > /srv/r.yml
setsid registry serve /srv/r.yml >/var/log/registry.log 2>&1 </dev/null &
for i in $(seq 50); do docker pull localhost:5000/none 2>&1 | grep -q 'refused' || break; sleep 0.1; done
for v in 1 2; do docker plugin create localhost:5000/p:$v /srv/p && docker plugin push localhost:5000/p:$v && docker plugin rm localhost:5000/p:$v; done`)
		plugin := func(v, attrs string) *graph.Graph {
			return h.graph(dockerProvider + "docker_plugin \"p\" {\n  name = \"localhost:5000/p:" + v + "\"\n  alias = \"p\"\n" + attrs + "\n}\n")
		}
		state := func() string {
			return h.sh("docker plugin inspect --format '{{.Name}} {{.PluginReference}} {{.Enabled}} {{.Settings.Env}}' $(docker plugin ls -q)")
		}
		h.apply(plugin("1", ""))
		want(t, "installed", state(), "p:latest localhost:5000/p:1 true [LEVEL=info]\n")
		h.apply(plugin("1", `settings = { LEVEL = "debug" }`))
		want(t, "a setting", state(), "p:latest localhost:5000/p:1 true [LEVEL=debug]\n")
		h.apply(plugin("2", `settings = { LEVEL = "debug" }`))
		want(t, "an upgrade", state(), "p:latest localhost:5000/p:2 true [LEVEL=debug]\n")
		h.apply(plugin("2", "enabled = false"))
		h.sh("docker plugin enable p")
		if p := h.apply(plugin("2", "enabled = false")); len(p.Drift) != 1 {
			t.Errorf("enabled by hand: %+v", p)
		}
		h.apply(plugin("2", ""))
		h.apply(h.graph(dockerProvider))
		want(t, "plugins", h.sh("docker plugin ls -q"), "")
	})
}

// TestDockerFirstApply plans everything while Docker is not installed, and
// applies it with what installs and starts Docker.
func TestDockerFirstApply(t *testing.T) {
	onHosts(t, dockerHosts, func(t *testing.T, h *host) {
		// Without docker in the PATH, it is not installed.
		h.sh(stopDocker + "mv $(command -v docker) /opt/docker")
		cfg := dockerProvider + `
exec "docker" {
  command = "cp /opt/docker /usr/bin/docker; setsid dockerd >/var/log/dockerd.log 2>&1 </dev/null & for i in $(seq 100); do docker version >/dev/null 2>&1 && exit; sleep 0.2; done; exit 1"
  unless  = "docker version"
  irreversible = true
}
file "env" {
  path = "/srv/app.env"
  content = "A=b"
}
file "compose" {
  path = "/srv/compose.yaml"
  content = "services: {web: {image: \"app:1\", env_file: [app.env]}}"
}
docker_compose "app" {
  name         = "app"
  file         = file.compose.path
  triggered_by = [file.env]
  depends_on   = [exec.docker]
}
docker_network "n" {
  name = "nn"
  depends_on = [exec.docker]
}
docker_container "c" {
  name = "cc"
  image = "app:1"
  networks = [docker_network.n.name]
}
`
		h.fails(h.graph(dockerProvider+"docker_network \"n\" {\n  name = \"nn\"\n}\n"), "docker is not installed")
		h.apply(h.graph(cfg))
		want(t, "containers", h.sh("docker ps --format '{{.Names}}' | sort"), "app-web-1\ncc\n")

		// While Docker is down, nothing is known to be gone, and nothing can be
		// removed.
		h.sh(stopDocker)
		h.unread(h.graph(cfg), "Docker does not answer on this host", "docker_compose.app", "docker_container.c", "docker_network.n")
		p := h.undecided(h.graph(dockerProvider), "docker_compose.app", "docker_container.c", "docker_network.n")
		if !strings.Contains(p.Problems[0].Message, "Docker has to run") {
			t.Errorf("got %s", p.Problems[0].Message)
		}
	})
}
