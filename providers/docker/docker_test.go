package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

func TestImageName(t *testing.T) {
	for in, want := range map[string]string{
		"nginx":                              "nginx:latest",
		"docker.io/library/nginx:1":          "nginx:1",
		"docker.io/grafana/loki":             "grafana/loki:latest",
		"localhost:5000/app":                 "localhost:5000/app:latest",
		"ghcr.io/a/b@sha256:0123":            "ghcr.io/a/b@sha256:0123",
		"registry.example.com:5000/a/app:v2": "registry.example.com:5000/a/app:v2",
	} {
		if got := imageName(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestNormalPorts(t *testing.T) {
	for in, want := range map[string]string{
		"80":                          "80",
		"8080:80":                     "8080:80",
		"8080:80/tcp":                 "8080:80",
		"53:53/udp":                   "53:53/udp",
		"127.0.0.1:8080:80":           "127.0.0.1:8080:80",
		"127.0.0.1::80":               "127.0.0.1::80",
		"[::1]:8080:80":               "[::1]:8080:80",
		"[0:0::1]:8080:80":            "[::1]:8080:80",
		"8000-8001:9000-9001":         "8000:9000 8001:9001",
		"127.0.0.1:9000-9001:1-2/udp": "127.0.0.1:9000:1/udp 127.0.0.1:9001:2/udp",
	} {
		got, err := normalPorts([]string{in, in})
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("%s: got %v, %v, want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"", "http", "80:", "1-3:1-2", "3-1", "80/icmp", "0:80", "70000", "1:80/tcp/udp"} {
		if got, err := normalPorts([]string{in}); err == nil {
			t.Errorf("%q was taken, as %v", in, got)
		}
	}
}

func TestSize(t *testing.T) {
	for in, want := range map[string]string{"512m": "512m", "1024M": "1g", "1.5g": "1536m", "2gb": "2g", "1000": "1000", "1025k": "1025k"} {
		n, err := parseSize(in)
		if got := formatSize(n); err != nil || got != want {
			t.Errorf("%s: got %s, %v, want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"", "m", "-1g", "0", "much", "NaN", "99999999t"} {
		if n, err := parseSize(in); err == nil {
			t.Errorf("%q was taken, as %d", in, n)
		}
	}
}

func TestDeviceName(t *testing.T) {
	for in, want := range map[string]string{
		"/dev/a": "/dev/a", "/dev/a:/dev/a:rwm": "/dev/a", "/dev/a:/dev/b": "/dev/a:/dev/b",
		"/dev/a:r": "/dev/a:/dev/a:r", "/dev/a:/dev/b:rw": "/dev/a:/dev/b:rw",
	} {
		if got := deviceName(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestNormalize(t *testing.T) {
	container := func(change func(*containerSpec)) *containerSpec {
		s := &containerSpec{Name: "web", Image: "nginx"}
		change(s)
		return s
	}
	for want, spec := range map[string]interface{ Normalize() error }{
		"two or more letters":   container(func(s *containerSpec) { s.Name = "w" }),
		"is not an image":       container(func(s *containerSpec) { s.Image = "-v" }),
		"restart \"sometimes\"": container(func(s *containerSpec) { s.Restart = "sometimes" }),
		"env and secret_env": container(func(s *containerSpec) {
			s.Env = map[string]string{"A": ""}
			s.SecretEnv = map[string]provider.Secret{"A": "x"}
		}),
		"not a variable's name":   container(func(s *containerSpec) { s.Env = map[string]string{"A=B": ""} }),
		"absolute path in":        container(func(s *containerSpec) { s.Volumes = []string{"./data:/data"} }),
		"excludes other networks": container(func(s *containerSpec) { s.Networks = []string{"host", "app"} }),
		"has its ports there":     container(func(s *containerSpec) { s.Networks, s.Ports = []string{"host"}, []string{"80:80"} }),
		"memory:":                 container(func(s *containerSpec) { s.Memory = "lots" }),
		"cpus:":                   container(func(s *containerSpec) { s.CPUs = new(0.0) }),
		"lowercase letters":       &composeSpec{Name: "App", File: "/srv/compose.yaml"},
		"absolute, clean path":    &composeSpec{Name: "app", File: "compose.yaml"},
		"set context":             &imageSpec{Name: "app", Target: "x"},
		"has no digest yet":       &imageSpec{Name: "app@sha256:00", Context: "/srv"},
		"Docker's own":            &networkSpec{Name: "host"},
		"set it too":              &networkSpec{Name: "app", Gateway: "10.0.0.1"},
		"not an IP address":       container(func(s *containerSpec) { s.DNS = []string{"dns.example"} }),
		"working_dir":             container(func(s *containerSpec) { s.WorkingDir = "app" }),
		"use the first address":   &networkSpec{Name: "app", Subnet: "10.0.0.1/24"},
		"address in subnet":       &networkSpec{Name: "app", Subnet: "10.0.0.0/24", Gateway: "10.0.1.1"},
		"a part of subnet":        &networkSpec{Name: "app", Subnet: "10.0.0.0/24", IPRange: "10.0.0.0/16"},
		"the host alone":          &loginSpec{Registry: "https://ghcr.io", Username: "a", Password: "b"},
		"line break":              &loginSpec{Username: "a", Password: "b\n"},
		"is not a plugin":         &pluginSpec{},
	} {
		if err := spec.Normalize(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
	s := container(func(s *containerSpec) {
		s.CapAdd, s.Networks = []string{"cap_net_admin", "NET_ADMIN"}, []string{"web", "app"}
		s.ExtraHosts, s.DNS, s.WorkingDir = []string{"db=[0:0::1]"}, []string{"2001:DB8:0::1"}, "/app/"
	})
	if err := s.Normalize(); err != nil || !slices.Equal(s.CapAdd, []string{"NET_ADMIN"}) || !slices.Equal(s.Networks, []string{"app", "web"}) || s.ExtraHosts[0] != "db:::1" || s.DNS[0] != "2001:db8::1" || s.WorkingDir != "/app" || !*s.Running || s.Restart != "unless-stopped" {
		t.Errorf("got %+v, %v", s, err)
	}
}

// TestObserve reads a container that sets everything, as Docker 29 prints it,
// and finds the spec it was made from.
func TestObserve(t *testing.T) {
	var info containerInfo
	if err := json.Unmarshal([]byte(`{"Id":"cfc3e3b745cf7a59","Image":"sha256:b60b",
"Config":{"Hostname":"cfc3e3b745cf","User":"1000","Env":["B=2","TOKEN=s3cret","A=image"],"Cmd":["300"],"Image":"app:1","WorkingDir":"/tmp","Entrypoint":["sleep"],"Labels":{"x":"y","of":"image"}},
"HostConfig":{"Binds":["data:/data","0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef:/kept"],"LogConfig":{"Type":"json-file","Config":{"max-size":"10m","max-file":"2"}},"NetworkMode":"n1",
"PortBindings":{"80/tcp":[{"HostIp":"","HostPort":"8080"}],"81/tcp":[{"HostIp":"","HostPort":""}],"90/udp":[{"HostIp":"127.0.0.1","HostPort":"9000"}]},
"RestartPolicy":{"Name":"on-failure","MaximumRetryCount":3},"CapAdd":["CAP_NET_ADMIN"],"CapDrop":["ALL"],"Dns":["1.1.1.1"],"ExtraHosts":["db:10.0.0.1"],"Privileged":false,"ReadonlyRootfs":true,"Tmpfs":{"/run":"size=1m"},
"Memory":67108864,"NanoCpus":500000000,"Devices":[{"PathOnHost":"/dev/null","PathInContainer":"/dev/xnull","CgroupPermissions":"rwm"}],"Mounts":[{"Type":"bind","Source":"/srv","Target":"/m","ReadOnly":true}],"Init":true},
"State":{"Running":true},
"Mounts":[{"Type":"volume","Name":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","Destination":"/kept"},{"Type":"volume","Name":"data","Destination":"/data"}],
"NetworkSettings":{"Networks":{"n2":{"IPAMConfig":null},"n1":{"Aliases":null}}}}`), &info); err != nil {
		t.Fatal(err)
	}
	var img imageInfo
	img.Config.Env, img.Config.Cmd, img.Config.Labels = []string{"A=image"}, []string{"sleep", "300"}, map[string]string{"of": "image"}
	spec := &containerSpec{
		Name: "web", Image: "app:1", Command: []string{"300"}, Entrypoint: "sleep", Restart: "on-failure:3",
		Env: map[string]string{"B": "2"}, SecretEnv: map[string]provider.Secret{"TOKEN": "s3cret"},
		Ports: []string{"8080:80", "81", "127.0.0.1:9000:90/udp"}, Volumes: []string{"data:/data", "/srv:/m:ro"}, Tmpfs: []string{"/run:size=1m"},
		Networks: []string{"n1", "n2"}, User: "1000", WorkingDir: "/tmp", ExtraHosts: []string{"db:10.0.0.1"}, DNS: []string{"1.1.1.1"},
		Memory: "64m", CPUs: new(0.5), Init: true, ReadOnly: true, CapAdd: []string{"NET_ADMIN"}, CapDrop: []string{"all"},
		Devices: []string{"/dev/null:/dev/xnull"}, LogOptions: map[string]string{"max-size": "10m"}, Labels: map[string]string{"x": "y"},
	}
	if err := spec.Normalize(); err != nil {
		t.Fatal(err)
	}
	secret := spec.SecretEnv
	spec.SecretEnv = nil // Desired has a digest of it
	want, err := container{}.Desired(nil, spec)
	if err != nil {
		t.Fatal(err)
	}
	want.SecretEnv, spec.SecretEnv = map[string]string{"TOKEN": "s3cret"}, secret
	if got := info.observe(spec, img, true); !same(got, want) {
		t.Errorf("observed\n%+v, want\n%+v", got, want)
	}
	if got := info.unnamed(want); len(got) != 1 || !strings.HasSuffix(got[0], ":/kept") {
		t.Errorf("unnamed volumes: %v", got)
	}

	// What the spec does not say is seen, but for what is the image's.
	bare := &containerSpec{Name: "web", Image: "app:1"}
	bare.Normalize()
	got := info.observe(bare, img, true)
	if got.User != "1000" || got.Env["TOKEN"] != "s3cret" || got.Env["A"] != "" || got.Labels["of"] != "" || got.Entrypoint != "sleep" || got.Hostname != "" {
		t.Errorf("observed %+v", got)
	}
}

func TestServices(t *testing.T) {
	made := func(service, status string, running bool, exit int) (i containerInfo) {
		i.Config.Labels = map[string]string{serviceLabel: service, hashLabel: "0123456789abcdef"}
		i.State.Status, i.State.Running, i.State.ExitCode = status, running, exit
		return i
	}
	got := services([]containerInfo{
		made("web", "running", true, 0), made("migrate", "exited", false, 0), made("new", "created", false, 0), made("bad", "exited", false, 3),
		made("two", "running", true, 0), made("two", "running", true, 0), made("half", "running", true, 0), made("half", "exited", false, 0),
	})
	want := map[string]string{
		"web": "running (config 0123456789ab)", "migrate": "ended (config 0123456789ab)", "new": "never started (config 0123456789ab)",
		"bad": "ended with status 3 (config 0123456789ab)", "two": "2 running (config 0123456789ab)",
		"half": "ended (config 0123456789ab), running (config 0123456789ab)",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestRunning(t *testing.T) {
	for _, tc := range []struct {
		name                string
		restarts            int
		ago                 time.Duration
		restarting          bool
		running, comesAndGo bool
	}{
		{"just started", 0, 0, false, true, false},
		{"between two tries", 4, time.Second, true, false, true},
		{"in a try", 4, time.Second, false, false, true},
		{"one that recovered", 4, time.Minute, false, true, false},
	} {
		var i containerInfo
		i.State.Running, i.State.Restarting, i.RestartCount, i.State.StartedAt = true, tc.restarting, tc.restarts, time.Now().Add(-tc.ago)
		if i.running() != tc.running || i.restarting() != tc.comesAndGo {
			t.Errorf("%s: running %v, restarting %v", tc.name, i.running(), i.restarting())
		}
	}
}

func TestVolumeContents(t *testing.T) {
	dir := t.TempDir()
	check := func(driver, at string, options map[string]string, want string, wantSeen bool) {
		t.Helper()
		got, seen := contents(driver, at, options)
		if strings.Join(got, ", ") != want || seen != wantSeen {
			t.Errorf("%s at %s with %v: got %v, seen %t, want %s", driver, at, options, got, seen, want)
		}
	}
	check("local", dir, nil, "", true)
	if err := errors.Join(os.Mkdir(filepath.Join(dir, "base"), 0o700), os.WriteFile(filepath.Join(dir, "PG_VERSION"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	check("local", dir, nil, "PG_VERSION, base/", true)
	check("local", dir, map[string]string{"type": "nfs"}, "", false)
	check("rclone", dir, nil, "", false)
	check("local", filepath.Join(dir, "gone"), nil, "", false)
	for i := range maxTaken {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("x%02d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := contents("local", dir, nil); len(got) != maxTaken+1 || got[maxTaken] != "and 2 more" {
		t.Errorf("got %v", got)
	}
}

func TestMissing(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	for text, want := range map[string]bool{
		"Error response from daemon: No such container: x":      true,
		"Error response from daemon: get x: no such volume":     true,
		"Error response from daemon: network x not found":       true,
		"Error response from daemon: volume is in use - [0123]": false,
	} {
		for _, c.HideOutput = range []bool{false, true} { // which it does not show then
			if _, err := c.Exec("sh", "-c", "echo '"+text+"'; exit 1"); missing(err) != want {
				t.Errorf("%s: %v, want %v", text, err, want)
			}
		}
	}
	if missing(&exec.Error{Name: "docker", Err: exec.ErrNotFound}) {
		t.Error("a docker that is missing is an object that is")
	}
	if missing(errors.New("No such container: x")) {
		t.Error("what docker did not print says that an object is missing")
	}
}

// The options that a volume has can hold a password that it had before.
func TestVolumeOptionsHidden(t *testing.T) {
	live := volumeObserved{Driver: "local", Options: map[string]string{"o": "password=0ld-secret"}}
	for _, hide := range []bool{true, false} {
		err := unchangeable(&resource.Ctx{HideOutput: hide}, "v", live)
		if !strings.Contains(err.Error(), "Docker cannot change a volume") || strings.Contains(err.Error(), "0ld-secret") == hide {
			t.Errorf("hidden %v: %v", hide, err)
		}
	}
}
