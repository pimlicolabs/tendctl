package main

import (
	"cmp"
	"fmt"
	"math"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// containerInfo is what docker container inspect has, as far as tend reads it.
type containerInfo struct {
	ID     string `json:"Id"`
	Name   string // with a "/" before it
	Image  string // the image's ID
	Config struct {
		Image, User, WorkingDir, Hostname string
		Env, Cmd, Entrypoint              []string
		Labels                            map[string]string
	}
	HostConfig struct {
		NetworkMode string
		Binds       []string
		Mounts      []struct {
			Type, Source, Target string
			ReadOnly             bool
		}
		Tmpfs         map[string]string
		PortBindings  map[string][]struct{ HostIP, HostPort string }
		RestartPolicy struct {
			Name              string
			MaximumRetryCount int
		}
		CapAdd, CapDrop, DNS, ExtraHosts []string
		Devices                          []struct{ PathOnHost, PathInContainer, CgroupPermissions string }
		Memory, NanoCPUs                 int64
		Init, ReadonlyRootfs, Privileged bool
		LogConfig                        struct {
			Type   string
			Config map[string]string
		}
	}
	Mounts []struct{ Type, Name, Destination string }
	// RestartCount is how often Docker started it again by itself since it was
	// last started.
	RestartCount int
	State        struct {
		Status                      string
		Running, Restarting, Paused bool
		ExitCode                    int
		StartedAt                   time.Time
	}
	NetworkSettings struct {
		Networks map[string]struct {
			Aliases    []string
			IPAMConfig struct{ IPv4Address, IPv6Address string }
		}
	}
}

// restarting reports whether the container's program ends again and again.
// Docker starts such a one after a longer wait each time, until it has run for
// ten seconds: in between it is running for a moment, which does not count.
func (i *containerInfo) restarting() bool {
	return i.State.Restarting || i.State.Running && i.RestartCount > 0 && time.Since(i.State.StartedAt) < 10*time.Second
}

func (i *containerInfo) running() bool {
	return i.State.Running && !i.State.Paused && !i.restarting()
}

// observe gives the container as docker_container's attributes; img is the
// image it was made from, if the host still has it. The values of SecretEnv
// are in clear.
func (i *containerInfo) observe(s *containerSpec, img imageInfo, hasImage bool) containerObserved {
	h := i.HostConfig
	o := containerObserved{
		Image: imageName(i.Config.Image), Running: i.running(), Restart: cmp.Or(h.RestartPolicy.Name, "no"),

		CPUs: float64(h.NanoCPUs) / 1e9, Init: h.Init, ReadOnly: h.ReadonlyRootfs, Privileged: h.Privileged,
	}
	for _, line := range h.ExtraHosts {
		o.ExtraHosts = append(o.ExtraHosts, hostLine(line))
	}
	for _, ip := range h.DNS {
		o.DNS = append(o.DNS, address(ip))
	}
	if h.RestartPolicy.MaximumRetryCount > 0 {
		o.Restart += ":" + strconv.Itoa(h.RestartPolicy.MaximumRetryCount)
	}
	if h.Memory > 0 {
		o.Memory = formatSize(h.Memory)
	}

	// Of what the image has too, only what the spec says is shown.
	own := func(live, image, spec string) string {
		if spec == "" && (!hasImage || live == image) {
			return ""
		}
		return live
	}
	o.User = own(i.Config.User, img.Config.User, s.User)
	o.WorkingDir = own(i.Config.WorkingDir, img.Config.WorkingDir, s.WorkingDir)
	if s.Entrypoint != "" || hasImage && !slices.Equal(i.Config.Entrypoint, img.Config.Entrypoint) {
		o.Entrypoint = strings.Join(i.Config.Entrypoint, " ")
	}
	// The image's command goes with its entrypoint.
	if len(s.Command) > 0 || hasImage && len(i.Config.Cmd) > 0 && !slices.Equal(i.Config.Cmd, img.Config.Cmd) {
		o.Command = i.Config.Cmd
	}
	if s.Hostname != "" || h.NetworkMode != "host" && !strings.HasPrefix(i.ID, i.Config.Hostname) {
		o.Hostname = i.Config.Hostname
	}

	set := map[string]bool{}
	for k := range s.Env {
		set[k] = true
	}
	for k := range s.SecretEnv {
		set[k] = true
	}
	o.Env = extra(environment(i.Config.Env), environment(img.Config.Env), hasImage, set)
	for k := range s.SecretEnv {
		if v, ok := o.Env[k]; ok {
			if o.SecretEnv == nil {
				o.SecretEnv = map[string]string{}
			}
			o.SecretEnv[k] = v
			delete(o.Env, k)
		}
	}
	o.Labels = extra(i.Config.Labels, img.Config.Labels, hasImage, s.Labels)

	for port, bindings := range h.PortBindings {
		for _, b := range bindings {
			o.Ports = append(o.Ports, portName(b.HostIP, b.HostPort, port))
		}
	}
	slices.Sort(o.Ports)
	for _, b := range h.Binds {
		if from, _, _ := strings.Cut(b, ":"); !unnamed.MatchString(from) {
			o.Volumes = append(o.Volumes, b)
		}
	}
	for path, options := range h.Tmpfs {
		o.Tmpfs = append(o.Tmpfs, strings.TrimSuffix(path+":"+options, ":"))
	}
	for _, m := range h.Mounts { // docker run --mount's
		switch {
		case m.Type == "tmpfs":
			o.Tmpfs = append(o.Tmpfs, m.Target)
		case m.Source == "":
		case m.ReadOnly:
			o.Volumes = append(o.Volumes, m.Source+":"+m.Target+":ro")
		default:
			o.Volumes = append(o.Volumes, m.Source+":"+m.Target)
		}
	}
	for n := range i.NetworkSettings.Networks {
		o.Networks = append(o.Networks, n)
	}
	if len(o.Networks) == 0 { // another container's
		o.Networks = []string{h.NetworkMode}
	}
	for _, name := range h.CapAdd {
		o.CapAdd = append(o.CapAdd, capability(name))
	}
	for _, name := range h.CapDrop {
		o.CapDrop = append(o.CapDrop, capability(name))
	}
	for _, d := range h.Devices {
		o.Devices = append(o.Devices, deviceName(d.PathOnHost+":"+d.PathInContainer+":"+d.CgroupPermissions))
	}
	for _, list := range [][]string{o.Volumes, o.Tmpfs, o.Networks, o.CapAdd, o.CapDrop, o.ExtraHosts, o.Devices} {
		slices.Sort(list)
	}

	// Docker's defaults for logs, options included, are the daemon's to say.
	if s.LogDriver != "" {
		o.LogDriver = h.LogConfig.Type
	}
	for k := range s.LogOptions {
		if v, ok := h.LogConfig.Config[k]; ok {
			if o.LogOptions == nil {
				o.LogOptions = map[string]string{}
			}
			o.LogOptions[k] = v
		}
	}
	return o
}

// unnamed gives the container's volumes without a name, for the one that takes
// its place, but for those at a path where o mounts something. What an image
// such as a database's declares as a volume is in one: its data would be left
// behind.
func (i *containerInfo) unnamed(o containerObserved) []string {
	taken := map[string]bool{}
	for _, v := range o.Volumes {
		taken[filepath.Clean(strings.Split(v, ":")[1])] = true
	}
	for _, v := range o.Tmpfs {
		path, _, _ := strings.Cut(v, ":")
		taken[filepath.Clean(path)] = true
	}
	var out []string
	for _, m := range i.Mounts {
		if m.Type == "volume" && unnamed.MatchString(m.Name) && !taken[m.Destination] {
			out = append(out, m.Name+":"+m.Destination)
		}
	}
	return out
}

// environment gives a list of KEY=value as a map.
func environment(list []string) map[string]string {
	out := map[string]string{}
	for _, kv := range list {
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

// address writes an IP address in its short form, and leaves what is not one.
func address(s string) string {
	if ip, err := netip.ParseAddr(strings.Trim(s, "[]")); err == nil {
		return ip.String()
	}
	return s
}

// hostLine writes a line of extra_hosts in one way, name:address, or returns
// "".
func hostLine(s string) string {
	name, addr, ok := strings.Cut(strings.Replace(s, "=", ":", 1), ":")
	if !ok || name == "" || addr == "" {
		return ""
	}
	return name + ":" + address(addr)
}

// portName writes a published port as normalPorts does. port is such as
// "80/tcp", and host "" for one that Docker chooses.
func portName(ip, host, port string) string {
	name := strings.TrimSuffix(port, "/tcp")
	ip = address(ip)
	if strings.Contains(ip, ":") {
		ip = "[" + ip + "]"
	}
	switch {
	case ip != "":
		return ip + ":" + host + ":" + name
	case host != "" && host != "0":
		return host + ":" + name
	}
	return name
}

// normalPorts checks published ports and writes each in one way, a range as
// its ports.
func normalPorts(ports []string) ([]string, error) {
	var out []string
	for _, p := range ports {
		bad := fmt.Errorf("ports: %q: use \"<port>:<port in the container>\", with \"<address>:\" before it or \"/udp\" after it if need be", p)
		rest, protocol, _ := strings.Cut(p, "/")
		protocol = cmp.Or(protocol, "tcp")
		if protocol != "tcp" && protocol != "udp" && protocol != "sctp" {
			return nil, bad
		}
		cut := func() (last string) {
			at := strings.LastIndex(rest, ":")
			last, rest = rest[at+1:], rest[:max(at, 0)]
			return last
		}
		inside, host := cut(), cut()
		ip := strings.Trim(rest, "[]")
		from, to, ok := portRange(inside)
		if !ok {
			return nil, bad
		}
		hostFrom, hostTo := 0, 0
		if host != "" {
			if hostFrom, hostTo, ok = portRange(host); !ok || hostTo-hostFrom != to-from {
				return nil, bad
			}
		}
		for n := from; n <= to; n++ {
			h := ""
			if host != "" {
				h = strconv.Itoa(hostFrom + n - from)
			}
			out = append(out, portName(ip, h, strconv.Itoa(n)+"/"+protocol))
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func portRange(s string) (from, to int, ok bool) {
	first, last, isRange := strings.Cut(s, "-")
	if !isRange {
		last = first
	}
	from, err := strconv.Atoi(first)
	to, err2 := strconv.Atoi(last)
	return from, to, err == nil && err2 == nil && from >= 1 && from <= to && to <= 65535
}

// capability writes a capability without the prefix that some versions of
// Docker add.
func capability(name string) string {
	return strings.TrimPrefix(strings.ToUpper(name), "CAP_")
}

// deviceName leaves out of host:container:permissions what is the default.
func deviceName(d string) string {
	parts := strings.Split(d, ":")
	host, inside, permissions := parts[0], parts[0], "rwm"
	switch {
	case len(parts) == 2 && !strings.HasPrefix(parts[1], "/"):
		permissions = parts[1]
	case len(parts) > 2:
		permissions = parts[2]
		fallthrough
	case len(parts) == 2:
		inside = parts[1]
	}
	switch {
	case permissions != "rwm":
		return host + ":" + inside + ":" + permissions
	case inside != host:
		return host + ":" + inside
	}
	return host
}

const units = "kmgt"

// parseSize reads a size as Docker does: 1k is 1024 bytes.
func parseSize(s string) (int64, error) {
	text := strings.TrimSuffix(strings.ToLower(s), "b")
	factor := 1.0
	if text != "" {
		if at := strings.IndexByte(units, text[len(text)-1]); at >= 0 {
			text, factor = text[:len(text)-1], math.Pow(1024, float64(at+1))
		}
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || !(n > 0) || n*factor >= math.MaxInt64 {
		return 0, fmt.Errorf("%q: use a size such as \"512m\" or \"2g\"", s)
	}
	return int64(n * factor), nil
}

// formatSize writes bytes with the largest unit that has no fraction.
func formatSize(n int64) string {
	unit := ""
	for i := 0; i < len(units) && n%1024 == 0 && n > 0; i++ {
		n, unit = n/1024, units[i:i+1]
	}
	return strconv.FormatInt(n, 10) + unit
}

func formatNumber(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
