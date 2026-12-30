package resources

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"howett.net/plist"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// jobPlist is a plist with the label and what else its dict holds.
func jobPlist(label, rest string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + label + `</string>
	` + rest + `
</dict>
</plist>
`
}

const sleepArgs = "<key>ProgramArguments</key><array><string>/bin/sleep</string><string>60</string></array>"

func TestLaunchdServiceNormalize(t *testing.T) {
	const args = sleepArgs
	yes := true
	for _, k := range []struct {
		name string
		s    LaunchdServiceSpec
		err  string
	}{
		{"a job of something else", LaunchdServiceSpec{Name: "com.openssh.sshd", Running: &yes}, ""},
		{"a daemon", LaunchdServiceSpec{Name: "x.y", Plist: jobPlist("x.y", args)}, ""},
		{"an agent", LaunchdServiceSpec{Name: "x.y", User: "ada", Plist: jobPlist("x.y", args)}, ""},
		{"Program alone", LaunchdServiceSpec{Name: "x.y", Plist: jobPlist("x.y", "<key>Program</key><string>/bin/ls</string>")}, ""},
		{"an agent for Aqua and more", LaunchdServiceSpec{Name: "x.y", User: "ada", Plist: jobPlist("x.y", args+"<key>LimitLoadToSessionType</key><array><string>Background</string><string>Aqua</string></array>")}, ""},
		{"a daemon for another session", LaunchdServiceSpec{Name: "x.y", Plist: jobPlist("x.y", args+"<key>LimitLoadToSessionType</key><string>System</string>")}, ""},

		{"no name", LaunchdServiceSpec{}, `name "" must be a job's label`},
		{"a path", LaunchdServiceSpec{Name: "a/b"}, "must be a job's label"},
		{"a quote", LaunchdServiceSpec{Name: "a'b"}, "must be a job's label"},
		{"a file name", LaunchdServiceSpec{Name: "x.y.plist"}, "must be a job's label"},
		{"root's agent", LaunchdServiceSpec{Name: "x", User: "root"}, "user is root: omit it"},
		{"no user name", LaunchdServiceSpec{Name: "x", User: "a b"}, "must be a user or group name"},
		{"no XML", LaunchdServiceSpec{Name: "x", Plist: "[Service]\n"}, "plist: not a property list in XML: write it with plistencode"},
		{"broken XML", LaunchdServiceSpec{Name: "x", Plist: jobPlist("x", "<key>Program")}, "plist: not a property list in XML (line 8)"},
		{"another format", LaunchdServiceSpec{Name: "x", Plist: `{ Label = x; Program = "/bin/ls"; }`}, "plist: not a property list in XML"},
		{"another label", LaunchdServiceSpec{Name: "x", Plist: jobPlist("y", args)}, `plist: its Label is "y" and must be the name, "x"`},
		{"nothing to run", LaunchdServiceSpec{Name: "x", Plist: jobPlist("x", "")}, "plist: it must say what to run"},
		{"an empty list", LaunchdServiceSpec{Name: "x", Plist: jobPlist("x", "<key>ProgramArguments</key><array/>")}, "plist: it must say what to run"},
		{"a number to run with", LaunchdServiceSpec{Name: "x", Plist: jobPlist("x", "<key>ProgramArguments</key><array><string>/bin/sleep</string><integer>60</integer></array>")}, `every one of ProgramArguments must be text`},
		{"an agent for another session", LaunchdServiceSpec{Name: "x", User: "ada", Plist: jobPlist("x", args+"<key>LimitLoadToSessionType</key><string>Background</string>")}, "LimitLoadToSessionType must have Aqua"},
	} {
		err := k.s.Normalize()
		if k.err == "" && err != nil || k.err != "" && (err == nil || !strings.Contains(err.Error(), k.err)) {
			t.Errorf("%s: %v, want %q", k.name, err, k.err)
		}
		if err == nil && (!*k.s.Enabled || !*k.s.Running) {
			t.Errorf("%s: not enabled and running by default", k.name)
		}
	}
}

// What launchctl print said on macOS 27.3.1 of jobs in every state.
func TestLaunchdJobState(t *testing.T) {
	for file, want := range map[string]struct {
		failing string
		settled bool
	}{
		"proxy":     {"", false}, // right after it was loaded
		"starting":  {"", true},
		"running":   {"", true},
		"scheduled": {"", true},                                          // it has a StartCalendarInterval
		"done":      {"", true},                                          // RunAtLoad, and exit 0
		"failed":    {"", true},                                          // RunAtLoad, and exit 3
		"crashing":  {"does not stay up: its last exit code is 3", true}, // KeepAlive, and exit 3
		"signal":    {"does not stay up: it was ended by signal Segmentation fault: 11", true},
		"missing":   {`"/opt/tend-e2e/launchd/none" did not start, or ended with 78: EX_CONFIG: is it there`, true},
	} {
		out, err := os.ReadFile("testdata/launchd/" + file + ".txt")
		if err != nil {
			t.Fatal(err)
		}
		props := parseJob(string(out))
		if !filepath.IsAbs(props["path"]) || filepath.Ext(props["path"]) != ".plist" {
			t.Errorf("%s: path %q", file, props["path"])
		}
		st := jobState{Loaded: true, props: props}
		if got := st.failing(&resource.Ctx{}); !strings.Contains(got, want.failing) || (got == "") != (want.failing == "") {
			t.Errorf("%s: failing %q, want %q", file, got, want.failing)
		}
		if got := st.settled(); got != want.settled {
			t.Errorf("%s: settled %v", file, got)
		}
	}
	// Properties of what a job is made of are not the job's.
	out, _ := os.ReadFile("testdata/launchd/running.txt")
	if got := parseJob(string(out)); got["state"] != "running" || got["name"] != "" || got["PATH"] != "" {
		t.Errorf("parsed %v", got)
	}
}

func TestParseDisabled(t *testing.T) {
	out, err := os.ReadFile("testdata/launchd/disabled.txt")
	if err != nil {
		t.Fatal(err)
	}
	got := parseDisabled(string(out))
	if enabled, said := got["com.apple.ftpd"]; !said || enabled {
		t.Errorf("com.apple.ftpd: %v %v", enabled, said)
	}
	if enabled, said := got["com.openssh.sshd"]; !said || !enabled {
		t.Errorf("com.openssh.sshd: %v %v", enabled, said)
	}
	if len(got) != 9 {
		t.Errorf("%d jobs: %v", len(got), got)
	}
}

// fakeLaunchd is a launchctl that keeps its state in files: loaded holds the
// path a job was loaded from, runs what its plist said to run, and disabled what
// launchctl enable and disable said. It refuses a job from a file that says so,
// or that disables it, and says of one what the file say holds.
type fakeLaunchd struct {
	t               *testing.T
	dir, jobs, args string
}

func newFakeLaunchd(t *testing.T) *fakeLaunchd {
	f := &fakeLaunchd{t: t, dir: t.TempDir(), jobs: t.TempDir()}
	oldDir, oldOwner := launchDaemons, daemonOwner
	launchDaemons, daemonOwner = f.jobs, account{Name: "root", UID: os.Getuid(), GID: os.Getgid()}
	t.Cleanup(func() { launchDaemons, daemonOwner = oldDir, oldOwner })
	onPath(t, f.dir)
	f.args = fakeTool(t, f.dir, "launchctl", "cd "+f.dir+`
case "$1" in
print)
	[ -e loaded ] || { echo 'Could not find service' >&2; exit 113; }
	printf 'x = {\n\tpath = %s\n' "$(cat loaded)"
	cat runs
	if [ -e say ]; then cat say; else printf '\tstate = running\n\truns = 1\n'; fi ;;
print-disabled)
	[ ! -e disabled ] || printf '\t\t"x" => %s\n' "$(cat disabled)" ;;
bootout)
	[ -e loaded ] || { echo 'Boot-out failed: 3: No such process' >&2; exit 3; }
	[ ! -e stuck ] || exit 5
	rm loaded ;;
bootstrap)
	if [ -e loaded ] || [ "$(cat disabled 2>/dev/null)" = disabled ] || grep -q refuse "$3" ||
		{ [ ! -e disabled ] && grep -q '<key>Disabled</key><true/>' "$3"; }; then
		echo 'Bootstrap failed: 5: Input/output error' >&2; exit 5
	fi
	awk -F '</?string>' '/ProgramArguments/ {
		printf "\tprogram = %s\n\targuments = {\n", $2
		for (i = 2; i < NF; i += 2) printf "\t\t%s\n", $i
		print "\t}" }' "$3" > runs
	echo "$3" > loaded ;;
enable) echo enabled > disabled ;;
disable) echo disabled > disabled ;;
esac
`)
	return f
}

func (f *fakeLaunchd) set(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// load has the fake launchd have the job x, which runs sleepArgs, from its usual
// path.
func (f *fakeLaunchd) load() {
	f.set("loaded", f.plist())
	f.set("runs", "\tprogram = /bin/sleep\n\targuments = {\n\t\t/bin/sleep\n\t\t60\n\t}\n")
}

func (f *fakeLaunchd) plist() string { return filepath.Join(f.jobs, "x.plist") }

func (f *fakeLaunchd) write(content string) {
	f.t.Helper()
	if err := os.WriteFile(f.plist(), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// changes are the commands that changed something, since the last call.
func (f *fakeLaunchd) changes() string {
	f.t.Helper()
	var cmds []string
	if _, err := os.Stat(f.args); err == nil {
		for _, line := range readLines(f.t, f.args) {
			if verb, _, _ := strings.Cut(line, " "); !strings.HasPrefix(verb, "print") {
				cmds = append(cmds, verb)
			}
		}
		os.Remove(f.args)
	}
	return strings.Join(cmds, " ")
}

// state is whether the job is loaded and what launchctl said of it.
func (f *fakeLaunchd) state() string {
	state := "unloaded"
	if _, err := os.Stat(filepath.Join(f.dir, "loaded")); err == nil {
		state = "loaded"
	}
	disabled, _ := os.ReadFile(filepath.Join(f.dir, "disabled"))
	return strings.TrimSpace(state + " " + string(disabled))
}

func (f *fakeLaunchd) ctx() *resource.Ctx {
	return &resource.Ctx{Context: context.Background(), Managed: map[string]bool{}, Declared: map[string]any{}}
}

func normalized(t *testing.T, s LaunchdServiceSpec) *LaunchdServiceSpec {
	t.Helper()
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	return &s
}

// TestLaunchdServiceConverges: from what is on the host, tend runs only what is
// needed to have it as the spec says, and the next Read says that it is.
func TestLaunchdServiceConverges(t *testing.T) {
	yes, no := true, false
	old, new := jobPlist("x", sleepArgs), jobPlist("x", sleepArgs+"<key>KeepAlive</key><true/>")
	barring := jobPlist("x", sleepArgs+"<key>Disabled</key><true/>")
	for _, k := range []struct {
		name             string
		file             string // at the plist's path before
		loaded, disabled bool
		s                LaunchdServiceSpec
		cmds, state      string
		started          bool
	}{
		{name: "nothing there", s: LaunchdServiceSpec{Plist: new}, cmds: "bootstrap", state: "loaded", started: true},
		{name: "as it is to be", file: new, loaded: true, s: LaunchdServiceSpec{Plist: new}, state: "loaded"},
		{name: "a new plist", file: old, loaded: true, s: LaunchdServiceSpec{Plist: new}, cmds: "bootout bootstrap", state: "loaded", started: true},
		{name: "unloaded by hand", file: new, s: LaunchdServiceSpec{Plist: new}, cmds: "bootstrap", state: "loaded", started: true},
		{name: "disabled by hand", file: new, loaded: true, disabled: true, s: LaunchdServiceSpec{Plist: new}, cmds: "enable", state: "loaded enabled"},
		{name: "disabled and unloaded", file: new, disabled: true, s: LaunchdServiceSpec{Plist: new}, cmds: "enable bootstrap", state: "loaded enabled", started: true},
		{name: "its plist disables it", s: LaunchdServiceSpec{Plist: barring}, cmds: "enable bootstrap", state: "loaded enabled", started: true},
		{name: "its new plist disables it", file: old, loaded: true, s: LaunchdServiceSpec{Plist: barring}, cmds: "enable bootout bootstrap", state: "loaded enabled", started: true},
		{name: "its plist would disable it from the next boot on", file: barring, loaded: true, s: LaunchdServiceSpec{Plist: barring}, cmds: "enable", state: "loaded enabled"},
		{name: "to run now only", s: LaunchdServiceSpec{Plist: new, Enabled: &no}, cmds: "bootstrap disable", state: "loaded disabled", started: true},
		{name: "to run now only, with a new plist", file: old, loaded: true, disabled: true, s: LaunchdServiceSpec{Plist: new, Enabled: &no}, cmds: "enable bootout bootstrap disable", state: "loaded disabled", started: true},
		{name: "from the next boot on", file: new, loaded: true, s: LaunchdServiceSpec{Plist: new, Enabled: &yes, Running: &no}, cmds: "bootout", state: "unloaded"},
		{name: "a new plist for the next boot", s: LaunchdServiceSpec{Plist: new, Enabled: &yes, Running: &no}, state: "unloaded"},
		{name: "not at all", file: new, loaded: true, s: LaunchdServiceSpec{Plist: new, Running: &no}, cmds: "bootout disable", state: "unloaded disabled"},
		{name: "another's job", file: old, s: LaunchdServiceSpec{Running: &yes}, cmds: "bootstrap", state: "loaded", started: true},
		{name: "another's job, that its plist disables", file: barring, s: LaunchdServiceSpec{Running: &yes}, cmds: "enable bootstrap", state: "loaded enabled", started: true},
	} {
		t.Run(k.name, func(t *testing.T) {
			f := newFakeLaunchd(t)
			c := f.ctx()
			if k.file != "" {
				f.write(k.file)
			}
			if k.loaded {
				f.load()
			}
			if k.disabled {
				f.set("disabled", "disabled")
			}
			k.s.Name = "x"
			s := normalized(t, k.s)
			o, exists, err := launchdImpl{}.Read(c, s)
			if err != nil || exists != (k.file != "") {
				t.Fatalf("exists %v, %v", exists, err)
			}
			if exists {
				err = launchdImpl{}.Update(c, s, o, launchdData{})
			} else {
				_, err = launchdImpl{}.Create(c, s, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := f.changes(); got != k.cmds || f.state() != k.state || c.Started != k.started {
				t.Errorf("ran %q: %s, started %v; want %q: %s", got, f.state(), c.Started, k.cmds, k.state)
			}
			got, _, err := launchdImpl{}.Read(c, s)
			want, _ := launchdImpl{}.Desired(c, s)
			if err != nil || got.PlistSHA256 != want.PlistSHA256 || got.Enabled != want.Enabled || got.Running != want.Running || len(got.Problems) > 0 {
				t.Errorf("then: %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

// TestLaunchdServiceIgnored: what ignore_changes names stays as someone left
// it, also when a new plist has the job loaded again.
func TestLaunchdServiceIgnored(t *testing.T) {
	old, new := jobPlist("x", sleepArgs), jobPlist("x", sleepArgs+"<key>KeepAlive</key><true/>")
	for _, k := range []struct {
		name, ignored string
		loaded        bool
		cmds, state   string
		trigger       string
	}{
		{"unloaded", "running", false, "enable", "unloaded enabled", ""},
		{"loaded", "running", true, "enable bootout bootstrap", "loaded enabled", "bootout bootstrap"},
		{"disabled", "enabled", true, "enable bootout bootstrap disable", "loaded disabled", "enable bootout bootstrap disable"},
	} {
		f := newFakeLaunchd(t)
		f.write(old)
		f.set("disabled", "disabled")
		if k.loaded {
			f.load()
		}
		c := f.ctx()
		c.Ignored = map[string]any{k.ignored: true}
		s := normalized(t, LaunchdServiceSpec{Name: "x", Plist: new})
		if err := (launchdImpl{}).Update(c, s, launchdObserved{PlistSHA256: "old"}, launchdData{}); err != nil {
			t.Fatal(err)
		}
		if got := f.changes(); got != k.cmds || f.state() != k.state {
			t.Errorf("%s: ran %q: %s, want %q: %s", k.name, got, f.state(), k.cmds, k.state)
		}
		if err := (launchdImpl{}).Trigger(c, s, triggerRestart); err != nil {
			t.Fatal(err)
		}
		if got := f.changes(); got != k.trigger || f.state() != k.state {
			t.Errorf("%s: triggered, ran %q: %s, want %q", k.name, got, f.state(), k.trigger)
		}
	}
}

// TestLaunchdServiceTakenBack: a new plist that launchd refuses, or whose
// program it cannot start, goes, and what was there comes back as it was.
func TestLaunchdServiceTakenBack(t *testing.T) {
	needXattr(t, t.TempDir(), "x")
	old := jobPlist("x", sleepArgs)
	refused := jobPlist("x", sleepArgs+"<key>refuse</key><true/>")
	missing := "\tprogram = /opt/none\n\tstate = spawn scheduled\n\truns = 1\n\tlast exit code = 78: EX_CONFIG\n"
	for _, k := range []struct {
		name             string
		file, link       string
		loaded, disabled bool
		say, err         string
		state            string
	}{
		{name: "nothing was there", err: "launchd does not load", state: "unloaded"},
		{name: "a program that is not there", say: missing, err: `"/opt/none" did not start, or ended with 78: EX_CONFIG: is it there`, state: "unloaded"},
		{name: "a job that ran", file: old, loaded: true, err: "/usr/bin/log show --last 5m", state: "loaded"},
		{name: "a job that did not run", file: old, disabled: true, err: "Input/output error", state: "unloaded disabled"},
		{name: "a job that ran but was disabled", file: old, loaded: true, disabled: true, err: "Input/output error", state: "loaded disabled"},
		{name: "a link", link: "../elsewhere", err: "Input/output error", state: "unloaded"},
	} {
		t.Run(k.name, func(t *testing.T) {
			f := newFakeLaunchd(t)
			if k.file != "" {
				f.write(k.file)
				if err := os.Chmod(f.plist(), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if k.link != "" {
				if err := os.Symlink(k.link, f.plist()); err != nil {
					t.Fatal(err)
				}
			}
			if k.loaded {
				f.load()
			}
			if k.disabled {
				f.set("disabled", "disabled")
			}
			s := LaunchdServiceSpec{Name: "x", Plist: refused}
			if k.say != "" {
				f.set("say", k.say)
				s.Plist = old
			}
			if _, err := (launchdImpl{}).Create(f.ctx(), normalized(t, s), nil); err == nil || !strings.Contains(err.Error(), k.err) {
				t.Errorf("error %v, want %q", err, k.err)
			}
			if got := f.state(); got != k.state {
				t.Errorf("left %s, want %s", got, k.state)
			}
			if link, _ := os.Readlink(f.plist()); link != k.link {
				t.Errorf("link to %q, want %q", link, k.link)
			}
			if k.link != "" {
				return
			}
			b, _ := os.ReadFile(f.plist())
			if string(b) != k.file {
				t.Errorf("left the file %q, want %q", b, k.file)
			}
			if k.file == "" {
				if _, err := os.Lstat(f.plist()); !os.IsNotExist(err) {
					t.Errorf("a file is left: %v", err)
				}
				return
			}
			fi, err := os.Stat(f.plist())
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("the file has %v, %v", fi.Mode(), err)
			}
			if mine, err := createdByTend(f.plist()); err != nil || mine {
				t.Errorf("the file has tend's mark: %v, %v", mine, err)
			}
		})
	}
}

// TestLaunchdServiceCancelled: a run that is stopped while tend waits for the
// job it loaded leaves what was there.
func TestLaunchdServiceCancelled(t *testing.T) {
	old, new := jobPlist("x", sleepArgs), jobPlist("x", strings.Replace(sleepArgs, "60", "61", 1))
	for _, before := range []string{"", old} {
		f := newFakeLaunchd(t)
		f.set("say", "\tstate = xpcproxy\n\truns = 0\n\tproperties = keepalive\n")
		want := "unloaded"
		if before != "" {
			f.write(before)
			f.load()
			want = "loaded"
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			for ctx.Err() == nil {
				if runs, _ := os.ReadFile(filepath.Join(f.dir, "runs")); strings.Contains(string(runs), "\t\t61\n\t}") {
					time.Sleep(20 * time.Millisecond)
					cancel()
				}
				time.Sleep(time.Millisecond)
			}
		}()
		c := f.ctx()
		c.Context = resource.WithInterrupt(ctx)
		if _, err := (launchdImpl{}).Create(c, normalized(t, LaunchdServiceSpec{Name: "x", Plist: new}), nil); !errors.Is(err, context.Canceled) {
			t.Errorf("error %v", err)
		}
		if got := f.state(); got != want {
			t.Errorf("left %s, want %s", got, want)
		}
		if b, _ := os.ReadFile(f.plist()); string(b) != before {
			t.Errorf("left the file %q, want %q", b, before)
		}
		if runs, _ := os.ReadFile(filepath.Join(f.dir, "runs")); before != "" && !strings.Contains(string(runs), "\t\t60\n") {
			t.Errorf("launchd has %s", runs)
		}
	}
}

// TestLaunchdServiceOutdated: a job that launchd has from another plist than the
// one on disk is loaded again.
func TestLaunchdServiceOutdated(t *testing.T) {
	needXattr(t, t.TempDir(), "x")
	text := jobPlist("x", sleepArgs)
	for _, k := range []struct{ name, plist, set, content, problem string }{
		{"as it is", text, "", "", ""},
		{"other arguments", text, "runs", "\tprogram = /bin/sleep\n\targuments = {\n\t\t/bin/sleep\n\t\t60\n\t\t1\n\t}\n", "an older or another plist"},
		{"another program", text, "runs", "\tprogram = /bin/slee\n\targuments = {\n\t\t/bin/sleep\n\t\t60\n\t}\n", "an older or another plist"},
		{"no arguments any more", jobPlist("x", "<key>Program</key><string>/bin/sleep</string>"), "", "", "an older or another plist"},
		{"another file", text, "loaded", "/nonexistent/y.plist", "launchd has loaded it from /nonexistent/y.plist"},
		{"tend killed before it was loaded", text, "", "marked", "tend was stopped while"},
	} {
		t.Run(k.name, func(t *testing.T) {
			f := newFakeLaunchd(t)
			c := f.ctx()
			f.write(k.plist)
			f.load()
			if k.set != "" {
				f.set(k.set, k.content)
			} else if k.content != "" {
				if err := with(f.plist(), func(f *os.File) error { return setXattr(f, unloadedXattr, "1") }); err != nil {
					t.Fatal(err)
				}
			}
			s := normalized(t, LaunchdServiceSpec{Name: "x", Plist: k.plist})
			o, _, err := launchdImpl{}.Read(c, s)
			if err != nil || len(o.Problems) > 1 || !strings.Contains(strings.Join(o.Problems, ""), k.problem) || (len(o.Problems) == 0) != (k.problem == "") {
				t.Fatalf("problems %q, %v, want %q", o.Problems, err, k.problem)
			}
			if k.problem == "" {
				return
			}
			if err := (launchdImpl{}).Update(c, s, o, launchdData{}); err != nil {
				t.Fatal(err)
			}
			if got := f.changes(); got != "bootout bootstrap" {
				t.Errorf("ran %q", got)
			}
			if k.name == "no arguments any more" {
				return // the fake tells only arguments
			}
			if o, _, err = (launchdImpl{}).Read(c, s); err != nil || len(o.Problems) > 0 {
				t.Errorf("then problems %q, %v", o.Problems, err)
			}
		})
	}
}

// TestLaunchdServiceOther: another plist with the label is a problem that tend
// leaves to someone, and says that it stays.
func TestLaunchdServiceOther(t *testing.T) {
	f := newFakeLaunchd(t)
	var logs []string
	c := f.ctx()
	c.Log = func(msg string) { logs = append(logs, msg) }
	other := filepath.Join(f.jobs, "other.plist")
	if err := os.WriteFile(other, []byte(jobPlist("x", sleepArgs)), 0o644); err != nil {
		t.Fatal(err)
	}
	s := normalized(t, LaunchdServiceSpec{Name: "x", Plist: jobPlist("x", sleepArgs)})
	o, exists, err := launchdImpl{}.Read(c, s)
	if err != nil || !exists || len(o.Problems) != 1 || !strings.Contains(o.Problems[0], other+" has its label too") {
		t.Errorf("exists %v, problems %q, %v", exists, o.Problems, err)
	}
	if _, err := (launchdImpl{}).Create(c, s, &o); err == nil || !strings.Contains(err.Error(), other+" has the label x too") {
		t.Errorf("error %v", err)
	}
	if _, err := os.Lstat(f.plist()); f.changes() != "" || !os.IsNotExist(err) {
		t.Errorf("something changed: %v", err)
	}
	f.write(s.Plist)
	if err := (launchdImpl{}).Delete(c, s, launchdData{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); err != nil || len(logs) != 1 || !strings.Contains(logs[0], other+" has the label x too, and stays") {
		t.Errorf("logged %q, %v", logs, err)
	}
}

// TestLaunchdServiceProblems: a job that does not stay up is loaded again, and
// a plist that launchd would not load at boot gets its mode back, for which the
// job goes on running.
func TestLaunchdServiceProblems(t *testing.T) {
	f := newFakeLaunchd(t)
	c := f.ctx()
	s := normalized(t, LaunchdServiceSpec{Name: "x", Plist: jobPlist("x", sleepArgs)})
	f.write(s.Plist)
	f.load()
	if err := os.Chmod(f.plist(), 0o664); err != nil {
		t.Fatal(err)
	}
	fix := func(want, cmds string) {
		t.Helper()
		o, _, err := launchdImpl{}.Read(c, s)
		if err != nil || len(o.Problems) != 1 || !strings.Contains(o.Problems[0], want) {
			t.Fatalf("problems %q, %v, want %q", o.Problems, err, want)
		}
		if err := (launchdImpl{}).Update(c, s, o, launchdData{}); err != nil {
			t.Fatal(err)
		}
		if got := f.changes(); got != cmds {
			t.Errorf("ran %q, want %q", got, cmds)
		}
	}
	fix("others can write its plist", "")
	if fi, err := os.Stat(f.plist()); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode %v, %v", fi.Mode(), err)
	}
	f.set("say", "\tstate = spawn scheduled\n\truns = 9\n\tlast exit code = 3\n")
	fix("it does not stay up: its last exit code is 3", "bootout bootstrap")
	s.Running = new(bool) // one that is not to run has none
	if o, _, err := (launchdImpl{}).Read(c, s); err != nil || len(o.Problems) > 0 || !o.Running {
		t.Errorf("read %+v, %v", o, err)
	}
}

// TestLaunchdServiceNotOurs: without plist, tend leaves a file that launchd does
// not load as it is. The plan of what would load it fails, and so does an apply,
// before it stops the job.
func TestLaunchdServiceNotOurs(t *testing.T) {
	const crashing = "\tstate = spawn scheduled\n\truns = 9\n\tlast exit code = 3\n"
	const writable, owned = "others can write its plist, so launchd does not load it", " owns its plist, so launchd does not load it"
	for _, k := range []struct {
		name    string
		loaded  bool
		say     string
		mode    os.FileMode
		theirs  bool // the file is another user's
		ignored string
		settled bool // nothing changes the file before
		err     string
		plans   bool
	}{
		{"it crashes", true, crashing, 0o664, false, "", true, writable, false},
		{"it crashes, another user's", true, crashing, 0o644, true, "", true, owned, false},
		{"it crashes, ignored", true, crashing, 0o664, false, "problems", true, writable, true},
		{"it is not loaded", false, "", 0o664, false, "", true, writable, false},
		{"it is not loaded, ignored", false, "", 0o664, false, "running", true, "", true},
		{"it is not loaded, and its file changes before", false, "", 0o664, false, "", false, writable, true},
		{"it runs", true, "", 0o664, false, "", true, "", true},
	} {
		t.Run(k.name, func(t *testing.T) {
			f := newFakeLaunchd(t)
			if k.theirs {
				daemonOwner.UID++
			}
			text := jobPlist("x", sleepArgs)
			f.write(text)
			if err := os.Chmod(f.plist(), k.mode); err != nil {
				t.Fatal(err)
			}
			if k.loaded {
				f.load()
			}
			if k.say != "" {
				f.set("say", k.say)
			}
			refused := func(what string, err error, want string) {
				t.Helper()
				if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), f.plist()+": ") || !strings.Contains(err.Error(), want)) {
					t.Errorf("%s: %v, want %q", what, err, want)
				}
			}
			c, s, before := f.ctx(), normalized(t, LaunchdServiceSpec{Name: "x", Running: new(true)}), f.state()
			c.Ignored, c.Unsettled = map[string]any{k.ignored: nil}, !k.settled
			want := k.err
			if k.plans {
				want = ""
			}
			_, err := launchdImpl{}.Preview(c, s)
			refused("planned", err, want)
			o, _, err := launchdImpl{}.Read(c, s)
			if err != nil {
				t.Fatal(err)
			}
			refused("updated", launchdImpl{}.Update(c, s, o, launchdData{}), k.err)
			if k.loaded {
				want := writable
				if k.theirs {
					want = owned
				}
				refused("restarted", launchdImpl{}.Trigger(c, s, triggerRestart), want)
			}
			if got := f.changes(); got != "" || f.state() != before {
				t.Errorf("ran %q, is %s", got, f.state())
			}
			if fi, err := os.Stat(f.plist()); err != nil || fi.Mode().Perm() != k.mode {
				t.Errorf("mode %v, %v", fi.Mode(), err)
			}
			if got, err := os.ReadFile(f.plist()); err != nil || string(got) != text {
				t.Errorf("content %q, %v", got, err)
			}
		})
	}
}

func TestLaunchdServiceTrigger(t *testing.T) {
	yes, no := true, false
	for _, k := range []struct {
		name             string
		running, enabled *bool
		loaded, disabled bool
		cmds             string
	}{
		{"it runs", &yes, &yes, true, false, "bootout bootstrap"},
		{"something unloaded it", &yes, &yes, false, false, "bootstrap"},
		{"it is not to run", &no, &yes, false, false, ""},
		{"it is not to start at boot", &yes, &no, true, true, "enable bootout bootstrap disable"},
	} {
		f := newFakeLaunchd(t)
		s := normalized(t, LaunchdServiceSpec{Name: "x", Plist: jobPlist("x", sleepArgs), Running: k.running, Enabled: k.enabled})
		f.write(s.Plist)
		if k.loaded {
			f.load()
		}
		if k.disabled {
			f.set("disabled", "disabled")
		}
		if err := (launchdImpl{}).Trigger(f.ctx(), s, triggerRestart); err != nil {
			t.Fatal(err)
		}
		if got := f.changes(); got != k.cmds {
			t.Errorf("%s: ran %q, want %q", k.name, got, k.cmds)
		}
	}
}

// TestLaunchdServiceDelete: with plist the job goes. Without it the job stays as
// it is, unless its file is one tend wrote for the resource.
func TestLaunchdServiceDelete(t *testing.T) {
	needXattr(t, t.TempDir(), "x")
	text := jobPlist("x", sleepArgs)
	for _, k := range []struct {
		name             string
		plist            string
		d                launchdData
		marked, disabled bool
		others           bool // another resource manages the file
		forgotten        bool // another resource's removal forgets the file
		cmds             string
		left             bool
	}{
		{name: "plist", plist: text, cmds: "bootout"},
		{name: "plist, disabled", plist: text, disabled: true, cmds: "bootout enable"},
		{name: "plist, another resource's file", plist: text, others: true, cmds: "bootout", left: true},
		{name: "plist, a forgotten file", plist: text, disabled: true, forgotten: true, cmds: "bootout", left: true},
		{name: "a setting", left: true},
		{name: "plist dropped", marked: true, cmds: "bootout"},
		{name: "a file from before tend", d: launchdData{HadFile: true}, marked: true, left: true},
		{name: "another resource's file", marked: true, others: true, left: true},
	} {
		t.Run(k.name, func(t *testing.T) {
			f := newFakeLaunchd(t)
			f.write(text)
			f.load()
			if k.marked {
				if err := with(f.plist(), markCreated); err != nil {
					t.Fatal(err)
				}
			}
			if k.disabled {
				f.set("disabled", "disabled")
			}
			c := f.ctx()
			c.Managed[f.plist()] = k.others
			if k.forgotten {
				c.Declared["file "+f.plist()] = &FileSpec{}
			}
			s := normalized(t, LaunchdServiceSpec{Name: "x", Plist: k.plist, Running: new(true)})
			// Of a setting, the plan says what Delete then does.
			if deletes, err := (launchdImpl{}).Deletes(c, s, k.d); err != nil || deletes != (k.plist != "" || !k.left) {
				t.Errorf("deletes: %v, %v", deletes, err)
			}
			if err := (launchdImpl{}).Delete(c, s, k.d); err != nil {
				t.Fatal(err)
			}
			if got := f.changes(); got != k.cmds {
				t.Errorf("ran %q, want %q", got, k.cmds)
			}
			if _, err := os.Stat(f.plist()); (err == nil) != k.left {
				t.Errorf("plist: %v", err)
			}
			// Again, it finds nothing left to do, or the same.
			if err := (launchdImpl{}).Delete(c, s, k.d); err != nil {
				t.Fatal(err)
			}
		})
	}

	// A job that does not stop is an error, and keeps its file.
	f := newFakeLaunchd(t)
	f.write(text)
	f.load()
	f.set("stuck", "")
	if err := (launchdImpl{}).Delete(f.ctx(), normalized(t, LaunchdServiceSpec{Name: "x", Plist: text}), launchdData{}); err == nil {
		t.Error("no error for a job that does not stop")
	}
	if _, err := os.Stat(f.plist()); err != nil {
		t.Error(err)
	}
}

func TestFindPlist(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	binary, err := plist.Marshal(map[string]any{"Label": "com.openssh.sshd", "Disabled": true}, plist.BinaryFormat)
	if err != nil {
		t.Fatal(err)
	}
	write("ssh.plist", string(binary))
	write("a.plist", jobPlist("a", sleepArgs))
	write("b.plist", jobPlist("c", sleepArgs))
	write("broken.plist", "broken <")
	write("d.txt", jobPlist("d", sleepArgs))
	write("odd.plist", jobPlist("odd", "<key>Disabled</key><dict><key>on</key><true/></dict>"))
	if err := os.Symlink("/nonexistent/linked.plist", filepath.Join(dir, "linked.plist")); err != nil {
		t.Fatal(err)
	}
	d, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, k := range []struct {
		label  string
		named  bool
		file   string
		barred bool
	}{
		{"a", false, "a.plist", false},
		{"com.openssh.sshd", false, "ssh.plist", true}, // its file has another name
		{"com.openssh.sshd", true, "", false},
		{"b", false, "", false}, // the file has another label
		{"c", false, "b.plist", false},
		{"broken", true, "broken.plist", false}, // launchd says what is wrong with it
		{"linked", true, "linked.plist", false}, // out of the directory: tend does not read it
		{"d", false, "", false},
		{"odd", false, "odd.plist", false},
		{"none", false, "", false},
	} {
		path, barred, err := findPlist(d, dir, k.label, k.named, nil)
		want := ""
		if k.file != "" {
			want = filepath.Join(dir, k.file)
		}
		if err != nil || path != want || barred != k.barred {
			t.Errorf("%s: %q, %v, %v, want %q, %v", k.label, path, barred, err, want, k.barred)
		}
	}
}

// TestLaunchdServiceNoJob: a job without plist that nothing provides is absent,
// and Create says what is missing.
func TestLaunchdServiceNoJob(t *testing.T) {
	f := newFakeLaunchd(t)
	s := normalized(t, LaunchdServiceSpec{Name: "x", Running: new(true)})
	if _, exists, err := (launchdImpl{}).Read(f.ctx(), s); err != nil || exists {
		t.Errorf("exists %v, %v", exists, err)
	}
	if _, err := (launchdImpl{}).Create(f.ctx(), s, nil); err == nil || !strings.Contains(err.Error(), "no plist in launchd's directories has the label x") {
		t.Errorf("error %v", err)
	}
	if owned, err := (launchdImpl{}).OwnedFiles(f.ctx(), s); err != nil || owned != nil {
		t.Errorf("owns %v, %v", owned, err)
	}
	s.Plist = "x"
	if owned, err := (launchdImpl{}).OwnedFiles(f.ctx(), s); err != nil || !slices.Equal(owned, []string{f.plist()}) {
		t.Errorf("owns %v, %v", owned, err)
	}
}

// TestLaunchdAgentFile: a user's plist is written inside their home, with the
// directories a new home lacks, and through no link that leads out of it.
func TestLaunchdAgentFile(t *testing.T) {
	home, out := t.TempDir(), t.TempDir()
	r, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	j := &launchdJob{
		LaunchdServiceSpec: &LaunchdServiceSpec{Name: "x", User: "ada"},
		dir:                r, file: launchAgents + "/x.plist", owner: account{Name: "ada", UID: os.Getuid(), GID: os.Getgid()},
	}
	path := filepath.Join(home, launchAgents, "x.plist")
	for range 2 {
		if err := j.makeDir(); err != nil {
			t.Fatal(err)
		}
		if err := j.write([]byte("text"), j.meta(), false); err != nil {
			t.Fatal(err)
		}
	}
	for p, mode := range map[string]os.FileMode{"Library": 0o700, launchAgents: 0o755, launchAgents + "/x.plist": 0o644} {
		if fi, err := os.Stat(filepath.Join(home, p)); err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v, %v", p, fi.Mode(), err)
		}
	}
	if f, err := j.read(); err != nil || string(f.content) != "text" || f.meta != j.meta() {
		t.Errorf("read %+v, %v", f, err)
	}

	// Another name of a file that the user cannot read is not read.
	theirs := filepath.Join(out, "theirs")
	if err := errors.Join(os.WriteFile(theirs, []byte("theirs"), 0o600), os.Remove(path), os.Link(theirs, path)); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != 0 {
		if f, err := j.read(); err == nil || !strings.Contains(err.Error(), "has 2 hard links") || f.content != nil {
			t.Errorf("read %+v, %v", f, err)
		}
	}

	// Nor does it become the user's when they put it there while tend writes.
	done, swapped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(swapped)
		mine, link := filepath.Join(home, "mine"), filepath.Join(home, "link")
		for {
			select {
			case <-done:
				return
			default:
			}
			os.WriteFile(mine, []byte("mine"), 0o666)
			os.Rename(mine, path)
			os.Link(theirs, link)
			os.Rename(link, path)
		}
	}()
	for range 500 {
		j.write([]byte("text"), j.meta(), false) // which fails when it finds the link
	}
	close(done)
	<-swapped
	if fi, err := os.Stat(theirs); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("a file from elsewhere: %v, %v", fi.Mode(), err)
	}

	// A link at the path is replaced, not followed.
	if err := errors.Join(os.Remove(path), os.Symlink(theirs, path)); err != nil {
		t.Fatal(err)
	}
	if f, err := j.read(); err != nil || f.link != theirs || f.content != nil {
		t.Errorf("read %+v, %v", f, err)
	}
	if err := j.write([]byte("text"), j.meta(), false); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(theirs); string(b) != "theirs" {
		t.Errorf("wrote %q through the link", b)
	}

	// One on the way out of the home is refused.
	if err := errors.Join(os.RemoveAll(filepath.Join(home, launchAgents)), os.Symlink(out, filepath.Join(home, launchAgents))); err != nil {
		t.Fatal(err)
	}
	if _, err := j.read(); err == nil || !strings.Contains(err.Error(), "leads outside "+home) {
		t.Errorf("read: %v", err)
	}
	if _, _, err := j.find(false, nil); err == nil || !strings.Contains(err.Error(), "leads outside "+home) {
		t.Errorf("find: %v", err)
	}
	if err := j.write([]byte("text"), j.meta(), false); err == nil {
		t.Error("wrote out of the home")
	}
}
