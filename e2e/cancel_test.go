package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/target"
)

// route is one way to reach a host: tend's flags for it, and the transport
// they stand for.
type route struct {
	flags     []string
	env       []string
	password  string
	transport func() target.Transport
}

// remote is a new target over the route, without a connection yet.
func (r route) remote() *target.Remote {
	return &target.Remote{
		Transport:    r.transport(),
		Binary:       target.SelfBinary(agentBinaries),
		SudoPassword: r.password,
	}
}

func sshRoute(dest, password string, opts []string) route {
	flags := []string{"--host", dest}
	for _, o := range opts {
		flags = append(flags, "--ssh-option="+o)
	}
	return route{flags, []string{"TEND_SUDO_PASSWORD=" + password}, password,
		func() target.Transport { return &target.SSH{Destination: dest, Options: opts} }}
}

// route is the way h.target reaches h.
func (h *host) route() route {
	if h.mac {
		r := sshRoute(os.Getenv("TEND_E2E_MAC"), "", nil)
		for platform, file := range agentBinaries {
			r.flags = append(r.flags, "--agent-binary", platform+"="+file)
		}
		return r
	}
	if h.shared {
		return sshRoute(os.Getenv("TEND_E2E_SSH"), os.Getenv("TEND_E2E_SUDO_PASSWORD"), strings.Fields(os.Getenv("TEND_E2E_SSH_OPTIONS")))
	}
	container := h.container()
	return route{[]string{"--container", container}, nil, "", func() target.Transport { return &target.Docker{Container: container} }}
}

// routes are the ways to reach h: over SSH, as a user whose sudo asks for a
// password, and a container over docker exec as well.
func (h *host) routes() map[string]route {
	h.t.Helper()
	if h.shared {
		return map[string]route{"ssh": h.route()}
	}
	admin := "sudo"
	if h.family == "rhel" {
		admin = "wheel"
	}
	h.install("openssh-server", "sudo")
	key := filepath.Join(h.t.TempDir(), "key")
	if out, err := exec.Command("ssh-keygen", "-q", "-N", "", "-t", "ed25519", "-f", key).CombinedOutput(); err != nil {
		h.t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		h.t.Fatal(err)
	}
	h.sh(`useradd --create-home --shell /bin/bash --groups ` + admin + ` op && echo 'op:let-me-in' | chpasswd
mkdir -m 700 ~op/.ssh && echo ` + quote(strings.TrimSpace(string(pub))) + ` > ~op/.ssh/authorized_keys && chown -R op: ~op/.ssh
ssh-keygen -A >/dev/null && mkdir -p /run/sshd && rm -f /run/nologin && /usr/sbin/sshd`)
	container := h.container()
	ip, err := exec.Command("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", container).Output()
	if err != nil {
		h.t.Fatal(err)
	}
	return map[string]route{
		"docker": h.route(),
		"ssh": sshRoute("op@"+strings.TrimSpace(string(ip)), "let-me-in",
			[]string{"-i", key, "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR"}),
	}
}

// agents lists the agents that run on the host, and what they run.
func (h *host) agents() string {
	h.t.Helper()
	if h.mac {
		return strings.TrimSpace(h.sh(`ps -axo command= | grep -E '^[^ ]*/tend-[0-9a-f]+ agent|(^|[ /])sleep 47 *$' || true`))
	}
	return strings.TrimSpace(h.sh(`for p in /proc/[0-9]*; do tr '\0' ' ' < $p/cmdline 2>/dev/null; echo; done | grep -E '^[^ ]*/tend-[0-9a-f]+ agent|(^|[ /])sleep 47 *$' || true`))
}

// idle waits until no agent runs on the host any more.
func (h *host) idle(within time.Duration) {
	h.t.Helper()
	for deadline := time.Now().Add(within); ; time.Sleep(200 * time.Millisecond) {
		left := h.agents()
		if left == "" {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("still running after %s:\n%s", within, left)
		}
	}
}

const cancelDir = "/opt/tend-e2e/cancel"

// cancelConfig makes a file, runs command for as long as it takes, and makes
// another file.
func cancelConfig(command string) string {
	return fmt.Sprintf(`
file "first" {
  path    = "%[1]s/first"
  content = "x"
}
exec "wait" {
  command    = %[2]q
  creates    = "%[1]s/done"
  undo       = "rm -f %[1]s/done"
  depends_on = [file.first]
}
file "last" {
  path       = "%[1]s/last"
  content    = "x"
  depends_on = [exec.wait]
}`, cancelDir, command)
}

const slowCommand = "sleep 47 && touch " + cancelDir + "/done"

// TestCancel ends the context of runs at every stage, over each transport:
// the agent stops within seconds, what it had done is recorded, and the lock
// is free, which every plan after it shows.
func TestCancel(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		h.fixture("true", "rm -rf "+cancelDir)
		for name, r := range h.routes() {
			for _, stage := range []struct {
				name string
				run  func(t *testing.T, h *host, r route)
			}{
				{"command", cancelCommand},
				{"detached", cancelDetached},
				{"between", cancelBetween},
				{"plan", cancelPlan},
				{"connect", cancelConnect},
				{"upload", cancelUpload},
				{"connection lost", cancelLost},
				{"ctrl-c", cancelCtrlC},
				{"ctrl-c, jump host", cancelJump},
				{"second ctrl-c", cancelTwice},
				{"killed", cancelKilled},
				{"wrong password", wrongPassword},
			} {
				t.Run(name+"/"+stage.name, func(t *testing.T) {
					sub := *h
					sub.t = t
					sub.sh("rm -rf " + cancelDir + " && mkdir -p " + cancelDir)
					defer func() {
						sub.sh("rm -rf " + cancelDir)
						// Nothing it recorded is on the host any more.
						if g := sub.graph(""); !sub.plan(g).Done() {
							sub.apply(g)
						}
					}()
					stage.run(t, &sub, r)
				})
			}
		}
	})
}

// stopsSoon fails the test when a run ended later than a few seconds after
// it was told to stop.
func stopsSoon(t *testing.T, told time.Time) {
	t.Helper()
	if took := time.Since(told); took > 10*time.Second {
		t.Errorf("it stopped after %s", took)
	}
}

func cancelCommand(t *testing.T, h *host, r route) {
	g := h.graph(cancelConfig(slowCommand))
	remote := r.remote()
	defer remote.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var told time.Time
	_, err := remote.Apply(ctx, g, nil, func(e engine.Event) {
		if e.Kind == "start" && e.Address == "exec.wait" {
			time.Sleep(time.Second)
			if h.agents() == "" {
				t.Error("no agent seen while it runs")
			}
			told = time.Now()
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "stopped in the middle of exec.wait") {
		t.Fatalf("err = %v", err)
	}
	stopsSoon(t, told)
	h.idle(2 * time.Second)
	if got := summary(h.plan(g)); got != "exec.wait:create file.last:create" {
		t.Fatalf("next plan: %s", got)
	}

	// Again over the connection that is up, by a deadline.
	ctx, cancel = context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	_, err = remote.Apply(ctx, g, nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "stopped in the middle of exec.wait") {
		t.Fatalf("err = %v", err)
	}
	h.idle(2 * time.Second)
	if h.exists(cancelDir + "/done") {
		t.Fatal("the command went on")
	}
	h.apply(h.graph(cancelConfig("touch " + cancelDir + "/done")))
}

// cancelDetached stops commands whose work does not hold their output: one
// that writes a log of its own, and one that does it in the background.
func cancelDetached(t *testing.T, h *host, r route) {
	remote := r.remote()
	defer remote.Close()
	for _, command := range []string{
		"exec >" + cancelDir + "/log 2>&1; sleep 47; touch " + cancelDir + "/done",
		"(trap '' INT; sleep 47; touch " + cancelDir + "/done) >" + cancelDir + "/log 2>&1 & wait",
	} {
		g := h.graph(cancelConfig(command))
		ctx, cancel := context.WithCancel(context.Background())
		var told time.Time
		_, err := remote.Apply(ctx, g, nil, func(e engine.Event) {
			if e.Kind == "start" && e.Address == "exec.wait" {
				time.Sleep(time.Second)
				if !strings.Contains(h.agents(), "sleep 47") {
					t.Error("the command does not run")
				}
				told = time.Now()
				cancel()
			}
		})
		cancel()
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "stopped in the middle of exec.wait") {
			t.Fatalf("%s: err = %v", command, err)
		}
		stopsSoon(t, told)
		h.idle(2 * time.Second)
		if h.exists(cancelDir + "/done") {
			t.Fatalf("%s went on", command)
		}
		if got := summary(h.plan(g)); got != "exec.wait:create file.last:create" {
			t.Fatalf("%s: next plan: %s", command, got)
		}
	}
}

func cancelBetween(t *testing.T, h *host, r route) {
	const files = 300
	var cfg strings.Builder
	for i := range files {
		fmt.Fprintf(&cfg, "file \"f%[1]d\" {\n  path    = \"%[2]s/%[1]d\"\n  content = \"x\"\n}\n", i, cancelDir)
	}
	g := h.graph(cfg.String())
	remote := r.remote()
	defer remote.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := remote.Apply(ctx, g, nil, func(e engine.Event) { cancel() })
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "stopped before file.f") {
		t.Fatalf("err = %v", err)
	}
	h.idle(2 * time.Second)
	made := len(strings.Fields(h.sh("ls " + cancelDir)))
	p := h.plan(g)
	if made == 0 || made == files || len(p.Changes) != files-made || p.HasDrift() {
		t.Fatalf("%d files made, %d changes left, drift %v", made, len(p.Changes), p.Drift)
	}
	for _, c := range p.Changes {
		if c.Adopt {
			t.Errorf("%s was made, but not recorded", c.Address)
		}
	}
	h.apply(g)
}

func cancelPlan(t *testing.T, h *host, r route) {
	g := h.graph(`
exec "guard" {
  command      = "true"
  unless       = "sleep 47"
  irreversible = true
}`)
	remote := r.remote()
	defer remote.Close()
	if _, err := remote.Facts(context.Background()); err != nil { // connects
		t.Fatal(err)
	}
	for name, run := range map[string]func(context.Context) error{
		"plan":  func(ctx context.Context) error { _, err := remote.Plan(ctx, g); return err },
		"apply": func(ctx context.Context) error { _, err := remote.Apply(ctx, g, nil, nil); return err },
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		start := time.Now()
		err := run(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "nothing was changed") {
			t.Fatalf("%s: err = %v", name, err)
		}
		stopsSoon(t, start.Add(4*time.Second))
		h.idle(2 * time.Second)
	}
}

// Use a cache of this subtest alone. The test can check every file in
// it and force a fresh upload without clearing anyone else's cache.
const cancelCache = cancelDir + "/.cache/tend"

type privateHome struct{ target.Transport }

func (tr privateHome) Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	return tr.Transport.Run(ctx, "export HOME="+cancelDir+"; "+command, stdin, stdout, stderr)
}

func (r route) privateCache(t *testing.T, h *host) route {
	tr := r.transport()
	defer tr.Close()
	var out bytes.Buffer
	if err := tr.Run(t.Context(), "id -u", nil, &out, &out); err != nil {
		t.Fatal(err)
	}
	uid, err := strconv.Atoi(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatal(err)
	}
	h.sh("chown " + strconv.Itoa(uid) + " " + cancelDir)
	open := r.transport
	r.transport = func() target.Transport { return privateHome{open()} }
	return r
}

func cancelConnect(t *testing.T, h *host, r route) {
	r = r.privateCache(t, h)
	onlyAgent := func(when string) {
		t.Helper()
		if got := strings.Fields(h.sh("ls -A " + cancelCache)); len(got) != 1 || !strings.HasPrefix(got[0], "tend-") {
			t.Errorf("after %s, expected only the agent in the cache: %q", when, got)
		}
	}
	g := h.graph("")
	for _, after := range []time.Duration{0, 20 * time.Millisecond, 100 * time.Millisecond, 300 * time.Millisecond, 600 * time.Millisecond} {
		remote := r.remote()
		ctx, cancel := context.WithTimeout(context.Background(), after)
		_, err := remote.Facts(ctx)
		if err == nil {
			_, err = remote.Plan(ctx, g)
		}
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("after %s: err = %v", after, err)
		}
		// The same target goes on working.
		if _, err := remote.Plan(context.Background(), g); err != nil {
			t.Errorf("after %s, the next plan: %v", after, err)
		}
		remote.Close()
		onlyAgent(after.String())
	}

	// Hit the input itself even when none of the deadlines landed there.
	// Let sudo read the password and the agent read just a few bytes.
	remote := r.remote()
	defer remote.Close()
	transport := remote.Transport
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	remote.Transport = interrupted{transport, " agent plan ", int64(len(r.password) + 8), cancel}
	if _, err := remote.Plan(ctx, g); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("interrupted input: %v", err)
	}
	onlyAgent("interrupted input")
	remote.Transport = transport
	if _, err := remote.Plan(t.Context(), g); err != nil {
		t.Fatalf("plan after interrupted input: %v", err)
	}
	onlyAgent("the next plan")
}

// interrupted cancels the run after a prefix of one command's input.
type interrupted struct {
	target.Transport
	command string
	after   int64
	cancel  context.CancelFunc
}

func (i interrupted) Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	if strings.Contains(command, i.command) {
		stdin = io.MultiReader(io.LimitReader(stdin, i.after), cancelReader{i.cancel})
	}
	return i.Transport.Run(ctx, command, stdin, stdout, stderr)
}

type cancelReader struct{ cancel context.CancelFunc }

func (r cancelReader) Read([]byte) (int, error) {
	r.cancel()
	return 0, io.EOF
}

func cancelUpload(t *testing.T, h *host, r route) {
	remote := r.privateCache(t, h).remote()
	defer remote.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	transport := remote.Transport
	remote.Transport = interrupted{transport, "chmod 700", 1 << 20, cancel}
	if _, err := remote.Facts(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	time.Sleep(time.Second)
	if got := strings.TrimSpace(h.sh("ls -A " + cancelCache)); got != "" {
		t.Fatalf("left on the host: %s", got)
	}
	remote.Transport = transport
	if _, err := remote.Facts(t.Context()); err != nil {
		t.Fatalf("the next run: %v", err)
	}
}

func cancelLost(t *testing.T, h *host, r route) {
	remote := r.remote()
	defer remote.Close()
	if _, ok := remote.Transport.(*target.SSH); !ok {
		t.Skip("docker exec has no connection of its own to lose")
	}
	g := h.graph(cancelConfig(slowCommand))
	var told time.Time
	_, err := remote.Apply(context.Background(), g, nil, func(e engine.Event) {
		if e.Kind == "start" && e.Address == "exec.wait" {
			time.Sleep(time.Second)
			told = time.Now()
			// The sshd process of the agent's connection.
			if h.mac {
				h.sh(`p=$(ps -axo pid=,command= | grep -E '^ *[0-9]+ [^ ]*/tend-[0-9a-f]+ agent apply' | awk '{ print $1; exit }')
while [ "${p:-1}" -gt 1 ]; do
  case $(ps -o command= -p $p) in sshd-session:*) kill -9 $p; exit 0;; esac
  p=$(ps -o ppid= -p $p | tr -d ' ')
done; echo "no sshd above an agent"; exit 1`)
				return
			}
			h.sh(`for d in /proc/[0-9]*; do
  tr '\0' ' ' < $d/cmdline 2>/dev/null | grep -qE '^[^ ]*/tend-[0-9a-f]+ agent apply' || continue
  p=${d#/proc/}
  while [ "$p" -gt 1 ]; do
    case $(cat /proc/$p/comm) in sshd*) kill -9 $p; exit 0;; esac
    p=$(awk '/^PPid:/ { print $2 }' /proc/$p/status)
  done
done; echo "no sshd above an agent"; exit 1`)
		}
	})
	if !errors.Is(err, target.ErrUnreachable) || !strings.Contains(err.Error(), "lost the connection to") || !strings.Contains(err.Error(), "stops on the host as well") {
		t.Fatalf("err = %v", err)
	}
	stopsSoon(t, told)
	h.idle(5 * time.Second)
	if got := summary(h.plan(g)); got != "exec.wait:create file.last:create" {
		t.Fatalf("next plan: %s", got)
	}
}

// TestNetworkGone drops the packets of the connection while a command runs,
// so that neither side hears that it is gone: tend gives up after a while,
// and what the host does is recorded. A command that takes long and prints
// nothing is not taken for that.
func TestNetworkGone(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		if h.root("command -v nft").Run() != nil {
			h.install("nftables")
		}
		h.fixture("mkdir -p "+cancelDir, "rm -rf "+cancelDir)

		dest, password := os.Getenv("TEND_E2E_SSH"), os.Getenv("TEND_E2E_SUDO_PASSWORD")
		opts := strings.Fields(os.Getenv("TEND_E2E_SSH_OPTIONS"))
		quiet := sshRoute(dest, password, append(slices.Clone(opts), "-o", "ServerAliveInterval=1", "-o", "ServerAliveCountMax=3")).remote()
		defer quiet.Close()
		if _, err := quiet.Apply(context.Background(), h.graph(cancelConfig("sleep 15 && touch "+cancelDir+"/done")), nil, nil); err != nil {
			t.Fatalf("a command that prints nothing for 15 seconds, with a limit of 3: %v", err)
		}
		h.apply(h.graph(""))

		remote := sshRoute(dest, password, opts).remote()
		defer remote.Close()
		if _, err := remote.Facts(context.Background()); err != nil { // connects
			t.Fatal(err)
		}
		// Every command of the run shares the one connection.
		var conn bytes.Buffer
		if err := remote.Transport.Run(context.Background(), "echo $SSH_CONNECTION", nil, &conn, &conn); err != nil {
			t.Fatal(err)
		}
		port := strings.Fields(conn.String())[1]
		h.fixture("true", "nft delete table inet tend_gone 2>/dev/null || true")
		g := h.graph(cancelConfig(slowCommand))
		var gone time.Time
		result := make(chan error, 1)
		go func() {
			_, err := remote.Apply(context.Background(), g, nil, func(e engine.Event) {
				if e.Kind == "start" && e.Address == "exec.wait" {
					time.Sleep(time.Second)
					h.sh(`nft -f - <<'EOF'
table inet tend_gone {
  chain in { type filter hook input priority -300; tcp sport ` + port + ` drop; }
  chain out { type filter hook output priority -300; tcp dport ` + port + ` drop; }
}
EOF`)
					gone = time.Now()
				}
			})
			result <- err
		}()
		select {
		case err := <-result:
			if !errors.Is(err, target.ErrUnreachable) || !strings.Contains(err.Error(), "the host stopped answering") {
				t.Fatalf("err = %v", err)
			}
			took := time.Since(gone)
			t.Logf("it gave up after %s: %v", took, err)
			if took < time.Minute {
				t.Errorf("it gave up after %s", took)
			}
		case <-time.After(4 * time.Minute):
			t.Fatal("tend still waits")
		}
		h.idle(5 * time.Second) // the command took 47 seconds
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("next plan: %s, drift %+v", summary(p), p.Drift)
		}
	})
}

// cli starts tend apply over the route in a process group of its own, as a
// shell does, and waits until it runs exec.wait.
func (h *host) cli(r route, command string) (cmd *exec.Cmd, out *syncBuffer) {
	h.t.Helper()
	dir := h.t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.hcl"), []byte(cancelConfig(command)), 0o644); err != nil {
		h.t.Fatal(err)
	}
	cmd, out = start(h.t, r.env, append([]string{"apply", "-y", "-c", dir}, r.flags...)...)
	waitFor(h.t, out, "exec.wait: create...")
	time.Sleep(time.Second)
	return cmd, out
}

// start starts tend in a process group of its own, as a shell does.
func start(t *testing.T, env []string, args ...string) (cmd *exec.Cmd, out *syncBuffer) {
	t.Helper()
	cmd = exec.Command(agentBinary, args...)
	cmd.Env = append(os.Environ(), env...)
	out = &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	return cmd, out
}

// waitFor waits until text is in out.
func waitFor(t *testing.T, out *syncBuffer, text string) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !strings.Contains(out.String(), text); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q in: %s", text, out)
		}
	}
}

// ctrlC does what a terminal does.
func ctrlC(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
}

func cancelCtrlC(t *testing.T, h *host, r route) {
	cmd, out := h.cli(r, slowCommand)
	told := time.Now()
	ctrlC(t, cmd)
	err := cmd.Wait()
	stopsSoon(t, told)
	if code := cmd.ProcessState.ExitCode(); code != 130 || !strings.Contains(out.String(), "Error: cancelled: stopped in the middle of exec.wait") {
		t.Fatalf("%v: %s", err, out)
	}
	h.idle(2 * time.Second)
	if got := summary(h.plan(h.graph(cancelConfig(slowCommand)))); got != "exec.wait:create file.last:create" {
		t.Fatalf("next plan: %s", got)
	}
}

// cancelJump: the jump host's ssh, which carries the connection, survives the
// terminal's Ctrl-C too. The host is its own jump host here, and
// goes to itself by 127.0.0.1: a Mac's sshd ends when it is to go to a name.
func cancelJump(t *testing.T, h *host, r route) {
	s, ok := r.transport().(*target.SSH)
	if !ok {
		t.Skip("docker exec has no jump host")
	}
	jump := "ProxyCommand=ssh -o BatchMode=yes " + strings.Join(s.Options, " ") + " -W 127.0.0.1:%p " + s.Destination
	r.flags = append(slices.Clone(r.flags), "--ssh-option=-o", "--ssh-option="+jump)
	cancelCtrlC(t, h, r)
}

// cancelTwice: tend waits for a command that does not end at an interrupt,
// until the second Ctrl-C. What the command does is still recorded.
func cancelTwice(t *testing.T, h *host, r route) {
	command := "trap '' INT; sleep 8; touch " + cancelDir + "/done"
	cmd, out := h.cli(r, command)
	ctrlC(t, cmd)
	time.Sleep(time.Second)
	if h.agents() == "" {
		t.Fatalf("the agent did not wait for its command: %s", out)
	}
	told := time.Now()
	ctrlC(t, cmd)
	cmd.Wait()
	if status := cmd.ProcessState.Sys().(syscall.WaitStatus); !status.Signaled() || time.Since(told) > 2*time.Second {
		t.Fatalf("tend ended with %v after %s: %s", cmd.ProcessState, time.Since(told), out)
	}
	h.idle(15 * time.Second)
	if got := summary(h.plan(h.graph(cancelConfig(command)))); got != "file.last:create" {
		t.Fatalf("next plan: %s", got)
	}
}

// cancelKilled: the agent stops when tend is gone.
func cancelKilled(t *testing.T, h *host, r route) {
	cmd, _ := h.cli(r, slowCommand)
	cmd.Process.Kill()
	cmd.Wait()
	h.idle(10 * time.Second)
	if h.exists(cancelDir + "/done") {
		t.Fatal("the command went on")
	}
}

// wrongPassword: sudo asks again for a password it refuses, and the agent's
// input, which stays open for as long as a run goes on, has no second one.
// Without a password tend says where to put it.
func wrongPassword(t *testing.T, h *host, r route) {
	if r.password == "" {
		t.Skip("no sudo")
	}
	r.password = "wrong"
	remote := r.remote()
	defer remote.Close()
	start := time.Now()
	_, err := remote.Plan(context.Background(), h.graph(""))
	if err == nil || !strings.Contains(err.Error(), "sudo on ") {
		t.Fatalf("err = %v", err)
	}
	t.Log(err)
	stopsSoon(t, start)

	r.password = ""
	remote = r.remote()
	defer remote.Close()
	if _, err := remote.Plan(context.Background(), h.graph("")); err == nil || !strings.Contains(err.Error(), " asks for a password: put it in TEND_SUDO_PASSWORD") {
		t.Fatalf("without a password: %v", err)
	}
}

// TestCancelPackage ends a run while a package's own install script runs: the
// package manager finishes the package, which is recorded, and needs no repair
// by hand, as it does when it is killed there.
func TestCancelPackage(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const dir = "/var/tmp/tend-cancel-package"
		script := "touch " + dir + "/installing; sleep 5; touch " + dir + "/installed"
		pkg := `
apt_package "slow" {
  name = "tend-test-slow"
  deb  = "` + dir + `/slow.deb"
}`
		h.fixture("mkdir "+dir, "rm -rf "+dir)
		if h.family == "debian" {
			h.sh("mkdir -p " + dir + `/p/DEBIAN
printf 'Package: tend-test-slow\nVersion: 1.0\nArchitecture: all\nMaintainer: tend\nDescription: test\n' > ` + dir + `/p/DEBIAN/control
printf '%s\n' '#!/bin/sh' ` + quote(script) + ` > ` + dir + `/p/DEBIAN/postinst
chmod 755 ` + dir + `/p/DEBIAN/postinst
dpkg-deb -b ` + dir + `/p ` + dir + `/slow.deb >/dev/null`)
		} else {
			h.install("rpm-build")
			h.sh("cd " + dir + ` && printf '%s\n' 'Name: tend-test-slow' 'Version: 1.0' 'Release: 1' 'Summary: test' 'License: MIT' 'BuildArch: noarch' '%description' 'test' '%post -p /bin/sh' ` + quote(script) + ` '%files' > slow.spec
rpmbuild -bb --define "_topdir ` + dir + `/build" --define "_rpmdir ` + dir + `" --define "_rpmfilename slow.rpm" slow.spec >/dev/null 2>&1`)
			pkg = `
dnf_package "slow" {
  name = "tend-test-slow"
  rpm  = "` + dir + `/slow.rpm"
}`
		}
		g := h.graph(pkg)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			for ctx.Err() == nil {
				if h.root("test -e "+dir+"/installing").Run() == nil {
					cancel()
				}
				time.Sleep(200 * time.Millisecond)
			}
		}()
		_, err := h.target.Apply(ctx, g, nil, nil)
		// The package is installed, and the config has nothing more to do.
		if err != nil {
			t.Fatal(err)
		}
		if ctx.Err() == nil {
			t.Fatal("the script did not run")
		}
		if !h.exists(dir + "/installed") {
			t.Error("the install script was cut short")
		}
		h.idle(2 * time.Second)
		if p := h.plan(g); !p.Done() {
			t.Errorf("next plan: %+v", p)
		}
		if h.family == "debian" {
			if got := strings.TrimSpace(h.sh("dpkg --audit")); got != "" {
				t.Errorf("dpkg --audit: %s", got)
			}
		}
		// It is recorded as installed by tend, which so removes it unasked.
		h.apply(h.graph(""))
	})
}

// TestCancelServiceRemoval ends a run while a service that leaves the config is
// being stopped: its unit file and its record stay, and the next apply goes on.
func TestCancelServiceRemoval(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const unit = "tend-cancel-slow.service"
		h.apply(h.graph(`
systemd_service "slow" {
  name      = "` + unit + `"
  unit_file = <<-EOF
    [Service]
    ExecStart=/bin/sleep 7777
    ExecStop=/bin/sleep 8
    [Install]
    WantedBy=multi-user.target
  EOF
}`))
		empty := h.graph("")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, err := h.target.Apply(ctx, empty, nil, func(e engine.Event) {
			if e.Kind == "start" {
				time.AfterFunc(2*time.Second, cancel)
			}
		})
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "stopped in the middle of systemd_service.slow") {
			t.Fatalf("err = %v", err)
		}
		if !h.exists("/etc/systemd/system/" + unit) {
			t.Error("the unit file is gone, and the service may still run")
		}
		if got := summary(h.plan(empty)); got != "systemd_service.slow:delete" {
			t.Errorf("next plan: %s", got)
		}
		h.apply(empty)
		if got := strings.TrimSpace(h.sh("systemctl show -p ActiveState --value " + unit)); got != "inactive" {
			t.Errorf("the service is %s", got)
		}
		if got := strings.TrimSpace(h.sh("find /etc/systemd/system -name " + unit)); got != "" {
			t.Errorf("left: %s", got)
		}
	})
}

// syncBuffer is a buffer that can be read while a command writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
