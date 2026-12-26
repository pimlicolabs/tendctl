package resource

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/pimlicolabs/tendctl/pkg/hostenv"
)

func TestCommandMissing(t *testing.T) {
	c := &Ctx{Context: context.Background()}
	for _, tc := range []struct {
		cmd  Command
		want bool
	}{
		{Command{Name: "tend-no-such-command"}, true},
		{Command{Name: "/nonexistent/tend"}, true},
		{Command{Name: "sh", Args: []string{"-c", "exit 1"}}, false},
		// It ran and failed, printing "No such file or directory".
		{Command{Name: "ls", Args: []string{"/nonexistent"}}, false},
	} {
		for name, run := range map[string]func(Command) (string, error){"Run": c.Run, "Output": c.Output} {
			_, err := run(tc.cmd)
			if err == nil {
				t.Fatalf("%s %s: no error", name, tc.cmd.Name)
			}
			if got := CommandMissing(err); got != tc.want {
				t.Errorf("%s %s %v: CommandMissing(%v) = %v, want %v", name, tc.cmd.Name, tc.cmd.Args, err, got, tc.want)
			}
		}
	}
	if CommandMissing(nil) {
		t.Error("CommandMissing(nil) = true")
	}
}

// sh is a Command running script with sh -c.
func sh(script string) Command { return Command{Name: "sh", Args: []string{"-c", script}} }

func TestRun(t *testing.T) {
	c := &Ctx{Context: context.Background()}

	// stdout and stderr in the order the command wrote them.
	out, err := c.Run(sh("echo a; echo b >&2; echo c"))
	if err != nil || out != "a\nb\nc\n" {
		t.Errorf("Run = %q, %v; want %q", out, err, "a\nb\nc\n")
	}

	out, err = c.Run(sh("echo a; echo b >&2; exit 3"))
	if out != "a\nb" {
		t.Errorf("failed Run's output = %q, want %q", out, "a\nb")
	}
	if err == nil || err.Error() != "sh: exit status 3\na\nb" {
		t.Errorf("failed Run's error = %v", err)
	}

	out, err = c.Run(Command{Name: "sh", Args: []string{"-c", "cat; echo $TEND_X"}, Stdin: "in\n", Env: []string{"TEND_X=x"}})
	if err != nil || out != "in\nx\n" {
		t.Errorf("Run with stdin and env = %q, %v", out, err)
	}
}

func TestOutput(t *testing.T) {
	c := &Ctx{Context: context.Background()}

	// Success: stdout alone, as printed; stderr dropped.
	out, err := c.Output(sh("echo out; echo err >&2"))
	if err != nil || out != "out\n" {
		t.Errorf("Output = %q, %v; want %q", out, err, "out\n")
	}
	out, err = c.Output(sh("echo err >&2"))
	if err != nil || out != "" {
		t.Errorf("Output of stderr alone = %q, %v; want \"\"", out, err)
	}

	// Failure: stdout returned; the error holds stderr, then stdout, each
	// trimmed, and wraps the exit error.
	for _, tc := range []struct {
		script, out, err string
	}{
		{"echo out; echo err >&2; exit 1", "out\n", "sh: exit status 1\nerr\nout"},
		{"echo err >&2; echo out; exit 1", "out\n", "sh: exit status 1\nerr\nout"},
		{"printf '\\n  e1\\ne2 \\n\\n' >&2; printf ' o1\\n\\no2\\n\\n'; exit 2", " o1\n\no2\n\n", "sh: exit status 2\ne1\ne2\no1\n\no2"},
		{"echo err >&2; exit 1", "", "sh: exit status 1\nerr"},
		{"echo out; exit 1", "out\n", "sh: exit status 1\nout"},
		{"echo; echo ' ' >&2; exit 1", "\n", "sh: exit status 1"},
		{"exit 4", "", "sh: exit status 4"},
	} {
		out, err := c.Output(sh(tc.script))
		if out != tc.out {
			t.Errorf("%s: output %q, want %q", tc.script, out, tc.out)
		}
		if err == nil || err.Error() != tc.err {
			t.Errorf("%s: error %q, want %q", tc.script, err, tc.err)
			continue
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Errorf("%s: errors.As finds no *exec.ExitError in %v", tc.script, err)
		}
		if CommandMissing(err) {
			t.Errorf("%s: CommandMissing(%v) = true", tc.script, err)
		}
	}
	_, err = c.Output(sh("echo out; echo err >&2; exit 1"))
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("exit code of %v: want 1", err)
	}

	// A missing command: the start error, wrapped.
	out, err = c.Output(Command{Name: "tend-no-such-command"})
	if out != "" || !CommandMissing(err) || !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("missing command: %q, %v", out, err)
	}
	if err == nil || err.Error() != `tend-no-such-command: exec: "tend-no-such-command": executable file not found in $PATH` {
		t.Errorf("missing command's error = %q", err)
	}

	// Stdin and Env, as Run takes them.
	out, err = c.Output(Command{Name: "sh", Args: []string{"-c", "cat; echo $TEND_X; echo notice >&2"}, Stdin: "in\n", Env: []string{"TEND_X=x"}})
	if err != nil || out != "in\nx\n" {
		t.Errorf("Output with stdin and env = %q, %v", out, err)
	}

	// A user that does not exist: UserMissing, nothing run.
	_, err = c.Output(Command{Name: "true", User: "tend-no-such-user"})
	if !UserMissing(err) {
		t.Errorf("unknown user: %v is not UserMissing", err)
	}
}

func TestUserEnv(t *testing.T) {
	got := userEnv("/home/dev", "dev", []string{"PATH=/usr/bin:/bin"}, []string{"X=1", "PATH=/opt/bin"})
	want := []string{"HOME=/home/dev", "USER=dev", "LOGNAME=dev", "PATH=/usr/bin:/bin", "LC_ALL=C", "X=1", "PATH=/opt/bin"}
	if !slices.Equal(got, want) {
		t.Errorf("userEnv = %q, want %q", got, want)
	}
	want = []string{"HOME=/root", "USER=root", "LOGNAME=root", "PATH=/bin", "LC_ALL=C"}
	if got := userEnv("/root", "root", []string{"PATH=/bin"}, nil); !slices.Equal(got, want) {
		t.Errorf("userEnv without env = %q, want %q", got, want)
	}
}

func TestWorkDir(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, dir, home string
		user            bool
		want            string
	}{
		{"dir set", "/srv", home, true, "/srv"},
		{"dir set, no user", "/srv", "", false, "/srv"},
		{"user's home", "", home, true, home},
		{"user's home through a link", "", link, true, link},
		{"home missing", "", filepath.Join(home, "missing"), true, "/"},
		{"home is a file", "", file, true, "/"},
		{"home empty", "", "", true, "/"},
		{"home relative", "", "home", true, "/"},
		{"no user", "", home, false, "/"},
	} {
		if got := workDir(tc.dir, tc.home, tc.user); got != tc.want {
			t.Errorf("%s: workDir(%q, %q, %v) = %q, want %q", tc.name, tc.dir, tc.home, tc.user, got, tc.want)
		}
	}
}

// self is the user the tests run as.
func self(t *testing.T) *user.User {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Skip("no current user:", err)
	}
	return u
}

// envLines is env's output as a sorted list.
func envLines(out string) []string {
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	slices.Sort(lines)
	return lines
}

func TestRunAsSelf(t *testing.T) {
	u := self(t)
	t.Setenv("TEND_AGENT_ONLY", "x")
	c := &Ctx{Context: context.Background()}
	path := os.Getenv("PATH")

	// Exactly the clean set, then Env; switching to oneself needs no
	// privilege, whoever runs the tests.
	out, err := c.Run(Command{Name: "env", User: u.Username, Env: []string{"X=1"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"HOME=" + u.HomeDir, "USER=" + u.Username, "LOGNAME=" + u.Username, "PATH=" + path, "LC_ALL=C", "X=1"}
	slices.Sort(want)
	if got := envLines(out); !slices.Equal(got, want) {
		t.Errorf("env as %s = %q, want %q", u.Username, got, want)
	}

	// A PATH in Env wins over the agent's.
	out, err = c.Run(Command{Name: "sh", Args: []string{"-c", "echo $PATH"}, User: u.Username, Env: []string{"PATH=/tend/bin:" + path}})
	if err != nil || out != "/tend/bin:"+path+"\n" {
		t.Errorf("PATH from Env = %q, %v", out, err)
	}

	// It starts in the home when that is a directory, else in /; Dir wins.
	want1 := "/"
	if fi, err := os.Stat(u.HomeDir); err == nil && fi.IsDir() && filepath.IsAbs(u.HomeDir) {
		want1 = u.HomeDir
	}
	if out, err := c.Run(Command{Name: "pwd", Args: []string{"-P"}, User: u.Username}); err != nil || out != mustReal(t, want1)+"\n" {
		t.Errorf("pwd as %s = %q, %v; want %s", u.Username, out, err, want1)
	}
	dir := t.TempDir()
	if out, err := c.Run(Command{Name: "pwd", Args: []string{"-P"}, User: u.Username, Dir: dir}); err != nil || out != mustReal(t, dir)+"\n" {
		t.Errorf("pwd in Dir = %q, %v; want %s", out, err, dir)
	}
}

func mustReal(t *testing.T, p string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func TestOutputAsSelf(t *testing.T) {
	u := self(t)
	t.Setenv("TEND_AGENT_ONLY", "x")
	c := &Ctx{Context: context.Background()}
	out, err := c.Output(Command{Name: "sh", Args: []string{"-c", "env; echo notice >&2"}, User: u.Username})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"HOME=" + u.HomeDir, "USER=" + u.Username, "LOGNAME=" + u.Username, "PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
	slices.Sort(want)
	// sh may export PWD, SHLVL and _ of its own.
	var got []string
	for _, line := range envLines(out) {
		if k, _, _ := strings.Cut(line, "="); k != "PWD" && k != "SHLVL" && k != "_" && k != "OLDPWD" {
			got = append(got, line)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("Output as %s = %q, want %q", u.Username, got, want)
	}
}

func TestRunDefaultsToRoot(t *testing.T) {
	t.Setenv("TEND_AGENT_ONLY", "x")
	t.Chdir(t.TempDir())
	c := &Ctx{Context: context.Background()}

	// Without User or Dir: in /, with the agent's environment and PWD
	// matching.
	out, err := c.Run(sh(`pwd -P; echo "$PWD $TEND_AGENT_ONLY"`))
	if err != nil || out != "/\n/ x\n" {
		t.Errorf("Run without User or Dir = %q, %v", out, err)
	}
	out, err = c.Run(Command{Name: "sh", Args: []string{"-c", `pwd -P; echo "$PWD $TEND_AGENT_ONLY $X"`}, Env: []string{"X=1"}})
	if err != nil || out != "/\n/ x 1\n" {
		t.Errorf("Run with Env = %q, %v", out, err)
	}
	dir := t.TempDir()
	out, err = c.Output(Command{Name: "pwd", Args: []string{"-P"}, Dir: dir})
	if err != nil || out != mustReal(t, dir)+"\n" {
		t.Errorf("Output in Dir = %q, %v; want %s", out, err, dir)
	}

	// A missing Dir fails like a missing command: callers that set Dir
	// check it first.
	_, err = c.Run(Command{Name: "true", Dir: filepath.Join(dir, "missing")})
	if !CommandMissing(err) {
		t.Errorf("missing Dir: %v", err)
	}
}

func TestKeep(t *testing.T) {
	c := &Ctx{Context: context.Background()}
	calls := 0
	fail := errors.New("not yet")
	get := func() (string, error) {
		calls++
		if calls < 3 {
			return "", fail
		}
		return fmt.Sprint("v", calls), nil
	}
	for i, want := range []struct {
		v     string
		err   error
		calls int
	}{{"", fail, 1}, {"", fail, 2}, {"v3", nil, 3}, {"v3", nil, 3}} {
		v, err := c.Keep("k", get)
		if v != want.v || err != want.err || calls != want.calls {
			t.Errorf("call %d: %q, %v after %d calls; want %q, %v after %d", i, v, err, calls, want.v, want.err, want.calls)
		}
	}
	// Keys are apart, and each run has its own.
	if v, _ := c.Keep("other", func() (string, error) { return "o", nil }); v != "o" {
		t.Errorf("other key = %q", v)
	}
	if v, _ := (&Ctx{}).Keep("k", func() (string, error) { return "new run", nil }); v != "new run" {
		t.Errorf("new run = %q", v)
	}
}

func TestRunValue(t *testing.T) {
	c := &Ctx{Context: context.Background()}
	if v := RunValue[[]string](c, "k"); *v != nil {
		t.Fatalf("first = %q, want the zero value", *v)
	}
	*RunValue[[]string](c, "k") = append(*RunValue[[]string](c, "k"), "a")
	if v := RunValue[[]string](c, "k"); !slices.Equal(*v, []string{"a"}) {
		t.Errorf("kept = %q", *v)
	}
	// Keys are apart, and each run has its own.
	if v := RunValue[[]string](c, "other"); *v != nil {
		t.Errorf("other key = %q", *v)
	}
	if v := RunValue[[]string](&Ctx{}, "k"); *v != nil {
		t.Errorf("new run = %q", *v)
	}
}

func TestSwitchTo(t *testing.T) {
	u := self(t)
	if attr, err := switchTo(u); err != nil || attr != nil {
		t.Errorf("switchTo(self) = %+v, %v; want nil", attr, err)
	}
	other := "root"
	if os.Getuid() == 0 {
		other = "nobody"
	}
	o, err := user.Lookup(other)
	if err != nil {
		t.Skip(err)
	}
	attr, err := switchTo(o)
	if err != nil {
		t.Fatal(err)
	}
	if attr == nil || attr.Credential == nil {
		t.Fatalf("switchTo(%s) = %+v: no credential", other, attr)
	}
	cred := attr.Credential
	if fmt.Sprint(cred.Uid) != o.Uid || fmt.Sprint(cred.Gid) != o.Gid {
		t.Errorf("switchTo(%s) = uid %d gid %d, want %s %s", other, cred.Uid, cred.Gid, o.Uid, o.Gid)
	}
	gids, _ := o.GroupIds()
	if runtime.GOOS == "darwin" { // root is in more than a process can have
		gids = gids[:min(len(gids), 16)]
	}
	if len(cred.Groups) != len(gids) {
		t.Errorf("switchTo(%s) groups %v, want %v", other, cred.Groups, gids)
	}
	if _, err := switchTo(&user.User{Uid: "x", Username: "bad"}); err == nil {
		t.Error("switchTo with uid x: no error")
	}
}

// TestRunAsAnotherUser switches for real: as root only.
func TestRunAsAnotherUser(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("switching to another user needs root")
	}
	u, err := user.Lookup("nobody")
	if err != nil {
		t.Skip(err)
	}
	t.Setenv("TEND_AGENT_ONLY", "x")
	c := &Ctx{Context: context.Background()}
	out, err := c.Output(Command{Name: "sh", Args: []string{"-c", `id -u; id -g; pwd -P; echo "$HOME $USER $LOGNAME $LC_ALL $TEND_AGENT_ONLY $X"`}, User: "nobody", Env: []string{"X=1"}})
	if err != nil {
		t.Fatal(err)
	}
	dir := "/"
	if fi, err := os.Stat(u.HomeDir); err == nil && fi.IsDir() {
		dir = mustReal(t, u.HomeDir)
	}
	want := u.Uid + "\n" + u.Gid + "\n" + dir + "\n" + u.HomeDir + " nobody nobody C  1\n"
	if out != want {
		t.Errorf("as nobody: %q, want %q", out, want)
	}
	// Each has the PATH of their own (hostenv.PathOf), and root tend's.
	uid, _ := strconv.Atoi(u.Uid)
	for name, want := range map[string]string{"nobody": hostenv.PathOf(uid), "root": os.Getenv("PATH")} {
		if out, err := c.Output(Command{Name: "sh", Args: []string{"-c", "echo $PATH"}, User: name}); err != nil || out != want+"\n" {
			t.Errorf("PATH as %s: %q, %v; want %s", name, out, err, want)
		}
	}
	// root as root: no switch, the clean environment, from root's home.
	root, err := user.Lookup("root")
	if err != nil {
		t.Fatal(err)
	}
	out, err = c.Output(Command{Name: "sh", Args: []string{"-c", `id -u; echo "$HOME $TEND_AGENT_ONLY"`}, User: "root"})
	if err != nil || out != "0\n"+root.HomeDir+" \n" {
		t.Errorf("as root: %q, %v", out, err)
	}
}

// TestCommandCancelled cancels commands that left children holding their
// output: the call returns soon after, with an error, and the children of the
// command's process group are gone.
func TestCommandCancelled(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		// alive: the child left the process group, so it is not killed.
		alive bool
	}{
		{"child of a waiting command", `trap '' TERM HUP; sh -c 'trap "" TERM HUP; echo $$ >"$PIDFILE"; echo started; exec sleep 60'; true`, false},
		{"child of a command that exited", `sh -c 'echo $$ >"$PIDFILE"; echo started; exec sleep 60' &`, false},
		{"child in a session of its own", `setsid sh -c 'echo $$ >"$PIDFILE"; echo started; exec sleep 60'`, true},
	} {
		for name, call := range map[string]func(*Ctx, Command) (string, error){"Run": (*Ctx).Run, "Output": (*Ctx).Output} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				if tc.alive {
					if _, err := exec.LookPath("setsid"); err != nil {
						t.Skip(err)
					}
				}
				pidFile := filepath.Join(t.TempDir(), "pid")
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				cmd := sh(tc.script)
				cmd.Env = []string{"PIDFILE=" + pidFile}
				// More than a pipe holds, which nobody reads.
				cmd.Stdin = strings.Repeat("x", 1<<20)
				type result struct {
					out string
					err error
				}
				done := make(chan result, 1)
				go func() {
					out, err := call(&Ctx{Context: ctx}, cmd)
					done <- result{out, err}
				}()
				pid := 0
				for start := time.Now(); pid == 0; time.Sleep(10 * time.Millisecond) {
					if b, err := os.ReadFile(pidFile); err == nil {
						pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
					}
					if time.Since(start) > 10*time.Second {
						t.Fatal("the child did not start")
					}
				}
				defer syscall.Kill(pid, syscall.SIGKILL)
				// Time for a command that does not wait to exit, and for the
				// child's output to be read.
				time.Sleep(200 * time.Millisecond)
				cancel()
				select {
				case r := <-done:
					if r.err == nil {
						t.Error("no error")
					}
					if !strings.Contains(r.out, "started") {
						t.Errorf("output %q lacks what the child printed", r.out)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("still waiting 10 seconds after the cancel")
				}
				// init may take a moment to reap a killed child.
				alive := true
				for range 100 {
					if alive = syscall.Kill(pid, 0) == nil; alive == tc.alive {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				if alive != tc.alive {
					t.Errorf("child alive: %v, want %v", alive, tc.alive)
				}
			})
		}
	}
}

// TestCommandLeftChild: a command's output ends when the last process that
// holds it does, not when the command exits.
func TestCommandLeftChild(t *testing.T) {
	c := &Ctx{Context: context.Background()}
	out, err := c.Run(sh("(sleep 0.5; echo late) & echo early"))
	if err != nil || out != "early\nlate\n" {
		t.Errorf("Run = %q, %v; want both lines", out, err)
	}
}

// TestCommandSession: a command leads a session of its own, without a
// terminal. In tend's session, opening the terminal to ask something would
// stop it forever.
func TestCommandSession(t *testing.T) {
	if os.Getenv("TEND_TEST_SESSION") != "" { // the command
		sid, err := unix.Getsid(0)
		tty, terr := os.Open("/dev/tty")
		if terr == nil {
			tty.Close()
		}
		fmt.Printf("leads=%v err=%v terminal=%v\n", sid == os.Getpid(), err, terr == nil)
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := &Ctx{Context: context.Background()}
	cmd := Command{Name: self, Args: []string{"-test.run=^TestCommandSession$"}, Env: []string{"TEND_TEST_SESSION=1"}}
	for name, run := range map[string]func(Command) (string, error){"Run": c.Run, "Output": c.Output} {
		if out, err := run(cmd); err != nil || !strings.Contains(out, "leads=true err=<nil> terminal=false") {
			t.Errorf("%s: %q, %v", name, out, err)
		}
	}
}

// TestCommandInterrupted ends a run's context while a command runs: the
// command gets a SIGINT and time to end by itself, and the commands after it,
// an operation's way back, run.
func TestCommandInterrupted(t *testing.T) {
	defer func(d time.Duration) { interruptWait = d }(interruptWait)
	interruptWait = time.Second
	for _, tc := range []struct {
		name, script string
		ok           bool
		out          string
	}{
		{"ends at once", "echo started; sleep 60; echo not here", false, "started"},
		{"finishes what it is at", `trap 'echo finishing; sleep 0.3; echo finished; exit 0' INT; echo started; while :; do sleep 0.05; done`, true, "started\nfinishing\nfinished\n"},
		{"fails after cleaning up", `trap 'echo cleaned; exit 3' INT; echo started; while :; do sleep 0.05; done`, false, "started\ncleaned"},
		{"ignores it and is killed", `trap '' INT; echo started; sleep 60`, false, "started"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := &Ctx{Context: WithInterrupt(ctx)}
			time.AfterFunc(300*time.Millisecond, cancel)
			start := time.Now()
			out, err := c.Run(sh(tc.script))
			if (err == nil) != tc.ok || out != tc.out {
				t.Errorf("got %q, %v", out, err)
			}
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("took %s", took)
			}
			if out, err := c.Run(sh("sleep 0.1; echo next")); err != nil || out != "next\n" {
				t.Errorf("the next command: %q, %v", out, err)
			}
			// A timeout of the type's own still ends a command, and at once.
			timed, stop := context.WithTimeout(c, 200*time.Millisecond)
			defer stop()
			if _, err := (&Ctx{Context: timed}).Run(sh("sleep 60")); err == nil {
				t.Error("a command outlived its timeout")
			}
		})
	}
}

// TestCommandInterruptedUnits: an interrupted command that does several things
// in one has the time for each of them.
func TestCommandInterruptedUnits(t *testing.T) {
	defer func(d time.Duration) { interruptWait = d }(interruptWait)
	interruptWait = 300 * time.Millisecond
	for units, ok := range map[int]bool{0: false, 20: true} {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(300*time.Millisecond, cancel)
		cmd := sh(`trap '' INT; sleep 1.5`)
		cmd.Units = units
		if _, err := (&Ctx{Context: WithInterrupt(ctx)}).Run(cmd); (err == nil) != ok {
			t.Errorf("%d units: err = %v", units, err)
		}
		cancel()
	}
}

// TestCommandCtrlC: a command that asks for it finds the interrupt on its
// standard input too, which is open and empty until then.
func TestCommandCtrlC(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(300*time.Millisecond, cancel)
	cmd := sh(`trap '' INT; head -c 1 | od -An -tx1 | tr -d ' \n'`)
	cmd.CtrlC = true
	if out, err := (&Ctx{Context: WithInterrupt(ctx)}).Run(cmd); err != nil || out != "03" {
		t.Errorf("read %q, %v", out, err)
	}
	// One that does not read it ends as ever.
	cmd = sh("echo done")
	cmd.CtrlC = true
	if out, err := (&Ctx{Context: context.Background()}).Run(cmd); err != nil || out != "done\n" {
		t.Errorf("got %q, %v", out, err)
	}
}

// TestCommandInterruptedWhole: of an interrupted command nothing goes on, with
// its output closed as well, wherever the work is done.
func TestCommandInterruptedWhole(t *testing.T) {
	defer func(d time.Duration) { interruptWait = d }(interruptWait)
	for _, tc := range []struct {
		name, script string
		wait         time.Duration
	}{
		{"a child, with its output in a log", `exec >"$DIR/log" 2>&1; sh -c 'echo $$ >"$DIR/pid"; exec sleep 60'; touch "$DIR/after"`, time.Minute},
		{"a background job", `sh -c 'echo $$ >"$DIR/pid"; exec sleep 60' >"$DIR/log" 2>&1 & wait`, time.Minute},
		{"a background job that holds the output", `sh -c 'echo $$ >"$DIR/pid"; exec sleep 60' & wait`, time.Minute},
		{"a background job of a script that is done", `sh -c 'echo $$ >"$DIR/pid"; exec sleep 60' &`, time.Minute},
		{"a child that ignores it, with its output in a log", `exec >"$DIR/log" 2>&1; sh -c 'trap "" INT; echo $$ >"$DIR/pid"; exec sleep 60'; true`, 300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			interruptWait = tc.wait
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			time.AfterFunc(500*time.Millisecond, cancel)
			cmd := sh(tc.script)
			cmd.Env = []string{"DIR=" + dir}
			start := time.Now()
			_, err := (&Ctx{Context: WithInterrupt(ctx)}).Run(cmd)
			if !Interrupted(err) || !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v", err)
			}
			// How it ended is no answer to what it was run for.
			if _, ok := errors.AsType[*exec.ExitError](err); ok {
				t.Error("the error gives an exit status")
			}
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("took %s", took)
			}
			b, _ := os.ReadFile(filepath.Join(dir, "pid"))
			pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
			if pid == 0 {
				t.Fatal("the work did not start")
			}
			defer syscall.Kill(pid, syscall.SIGKILL)
			for deadline := time.Now().Add(2 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the work goes on")
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "after")); err == nil {
				t.Error("the script went on")
			}
		})
	}
}

// TestCommandLeavesDaemon: a command that does its work though it is
// interrupted keeps the daemon it started, as in any run.
func TestCommandLeavesDaemon(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(500*time.Millisecond, cancel)
	out, err := (&Ctx{Context: WithInterrupt(ctx)}).Run(sh(`trap 'exit 0' INT; sleep 60 >/dev/null 2>&1 & echo $!; wait`))
	pid, _ := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || pid == 0 {
		t.Fatalf("%q, %v", out, err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Errorf("the daemon is gone: %v", err)
	}
}

// TestCommandTimeoutAfterTheEnd: a timeout of a type's own holds for the
// command that the end of the run interrupts, and for the ones after it.
func TestCommandTimeoutAfterTheEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timed, stop := context.WithTimeout(WithInterrupt(ctx), time.Second)
	defer stop()
	time.AfterFunc(200*time.Millisecond, cancel)
	c := &Ctx{Context: timed}
	start := time.Now()
	if _, err := c.Run(sh("trap '' INT; sleep 60")); !Interrupted(err) {
		t.Errorf("err = %v", err)
	}
	if out, err := c.Run(sh("echo late")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("after the timeout: %q, %v", out, err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %s", took)
	}
}

// TestCommandFinishes: a run that ends lets a command with Finish end by
// itself, and the operation go on, but does not start one.
func TestCommandFinishes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &Ctx{Context: WithInterrupt(ctx)}
	time.AfterFunc(200*time.Millisecond, cancel)
	cmd := sh("sleep 0.6; echo done")
	cmd.Finish = true
	for _, when := range []string{"while it runs", "the rest"} {
		if out, err := c.Run(cmd); err != nil || out != "done\n" {
			t.Errorf("%s: %q, %v", when, out, err)
		}
	}
	c = &Ctx{Context: WithInterrupt(ctx)}
	if out, err := c.Run(cmd); !errors.Is(err, context.Canceled) {
		t.Errorf("started after the end: %q, %v", out, err)
	}
}

// TestCommandTimeoutInARun: a timeout of a type's own kills the command, and
// does not count as the end of the run.
func TestCommandTimeoutInARun(t *testing.T) {
	c := &Ctx{Context: WithInterrupt(context.Background())}
	timed, stop := context.WithTimeout(c, 200*time.Millisecond)
	defer stop()
	start := time.Now()
	if _, err := (&Ctx{Context: timed}).Run(sh("trap '' INT; sleep 60")); err == nil || time.Since(start) > 10*time.Second {
		t.Errorf("err = %v after %s", err, time.Since(start))
	}
	timed, stop = context.WithTimeout(c, 0)
	defer stop()
	if _, err := (&Ctx{Context: timed}).Run(sh("true")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
}

// A command that closed its output and was then stopped has not exited: it is
// killed at the timeout.
func TestStoppedCommandIsKilled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	pid := filepath.Join(t.TempDir(), "pid")
	c := &Ctx{Context: ctx}
	hung := time.AfterFunc(20*time.Second, func() {
		b, _ := os.ReadFile(pid)
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			syscall.Kill(n, syscall.SIGKILL)
		}
	})
	start := time.Now()
	_, err := c.Exec("sh", "-c", "echo $$ > "+pid+"; exec >&- 2>&-; kill -STOP $$")
	if !hung.Stop() || err == nil {
		t.Errorf("returned after %s: %v", time.Since(start), err)
	}
}
