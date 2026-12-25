package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// programSpec decodes and normalizes a supervisor_program spec given as
// JSON.
func programSpec(t *testing.T, spec string) *SupervisorProgramSpec {
	t.Helper()
	s, err := SupervisorProgram.Decode([]byte(spec))
	if err != nil {
		t.Fatal(err)
	}
	return s.(*SupervisorProgramSpec)
}

func TestSupervisorProgramNormalize(t *testing.T) {
	ok := []struct {
		in   string
		want SupervisorProgramSpec
	}{
		{`{"name":"worker","command":"  /srv/app/bin/worker --queue default "}`,
			SupervisorProgramSpec{Name: "worker", Command: "/srv/app/bin/worker --queue default"}},
		{`{"name":"_a.b-C9","command":"sleep 1","running":false}`,
			SupervisorProgramSpec{Name: "_a.b-C9", Command: "sleep 1"}},
		{`{"name":"x","command":"date +%%s; echo %(program_name)s a;b pa#ss\tx"}`,
			SupervisorProgramSpec{Name: "x", Command: "date +%%s; echo %(program_name)s a;b pa#ss\tx"}},
		{`{"name":"x","command":"sleep 1","signal":"sighup"}`,
			SupervisorProgramSpec{Name: "x", Command: "sleep 1", Signal: "HUP"}},
		{`{"name":"x","command":"sleep 1","signal":"USR2"}`,
			SupervisorProgramSpec{Name: "x", Command: "sleep 1", Signal: "USR2"}},
		{`{"name":"x","command":"sleep 1","environment":{"A":"1,2","B_2":"say \"hi\" now","_c":"","D":"50% a;b"}}`,
			SupervisorProgramSpec{Name: "x", Command: "sleep 1", Environment: map[string]string{"A": "1,2", "B_2": `say "hi" now`, "_c": "", "D": "50% a;b"}}},
		{`{"name":"x","command":"sleep 1","settings":{"user":" app ","numprocs":"2","process_name":"%(program_name)s_%(process_num)02d","stderr_syslog":"true"}}`,
			SupervisorProgramSpec{Name: "x", Command: "sleep 1", Settings: map[string]string{"user": "app", "numprocs": "2", "process_name": "%(program_name)s_%(process_num)02d", "stderr_syslog": "true"}}},
		// An expansion is supervisord's to judge.
		{`{"name":"x","command":"sleep 1","settings":{"numprocs":"%(ENV_WORKERS)s"}}`,
			SupervisorProgramSpec{Name: "x", Command: "sleep 1", Settings: map[string]string{"numprocs": "%(ENV_WORKERS)s"}}},
		{`{"name":"` + strings.Repeat("x", 200) + `","command":"sleep 1"}`,
			SupervisorProgramSpec{Name: strings.Repeat("x", 200), Command: "sleep 1"}},
	}
	for _, c := range ok {
		s := programSpec(t, c.in)
		running := s.Running
		s.Running = nil
		if c.want.Signal == "" {
			c.want.Signal = "HUP" // the default
		}
		if !reflect.DeepEqual(*s, c.want) {
			t.Errorf("%s: got %+v", c.in, *s)
		}
		if want := !strings.Contains(c.in, `"running":false`); running == nil || *running != want {
			t.Errorf("%s: running %v", c.in, running)
		}
		// Normalizing the normalized spec changes nothing.
		s.Running = running
		raw, _ := json.Marshal(s)
		if again := programSpec(t, string(raw)); !reflect.DeepEqual(again, s) {
			t.Errorf("%s: not stable: %+v", c.in, again)
		}
	}

	bad := []struct{ in, err string }{
		{`{"name":"","command":"x"}`, `name "" must be a program name of letters, digits, ".", "_" and "-", such as "worker"`},
		{`{"name":".x","command":"x"}`, `name ".x" must be a program name`},
		{`{"name":"a b","command":"x"}`, `name "a b" must be a program name`},
		{`{"name":"a:b","command":"x"}`, `name "a:b" must be a program name`},
		{`{"name":"a/b","command":"x"}`, `name "a/b" must be a program name`},
		{`{"name":"[x]","command":"x"}`, `name "[x]" must be a program name`},
		{`{"name":"ÿé","command":"x"}`, `name "ÿé" must be a program name`},
		{`{"name":"all","command":"x"}`, `name "all" means every program to supervisorctl: choose another`},
		{`{"name":"` + strings.Repeat("x", 201) + `","command":"x"}`, "name is 201 characters long: at most 200 fit in the names of the files made from it, such as its log files"},
		{`{"name":"x","command":"  "}`, "command must not be empty"},
		{`{"name":"x","command":"a\nb"}`, "command must be one line"},
		{`{"name":"x","command":"a\rb"}`, "command must be one line"},
		{`{"name":"x","command":"date +%s"}`, "command: write %% for a literal %; % starts an expansion such as %(program_name)s"},
		{`{"name":"x","command":"echo %d"}`, "command: write %% for a literal %"},
		{`{"name":"x","command":"echo 50%"}`, "command: write %% for a literal %"},
		{`{"name":"x","command":"echo %%%"}`, "command: write %% for a literal %"},
		{`{"name":"x","command":"echo a ;b"}`, `command: supervisor reads " ;" and " #" as a comment; use a script`},
		{`{"name":"x","command":"echo a\t#b"}`, `command: supervisor reads " ;" and " #" as a comment`},
		{`{"name":"x","command":"sleep 1","environment":{"1A":"x"}}`, `environment "1A" must be a variable name of letters, digits and "_", such as "APP_ENV"`},
		{`{"name":"x","command":"sleep 1","environment":{"A-B":"x"}}`, `environment "A-B" must be a variable name`},
		{`{"name":"x","command":"sleep 1","environment":{"A":"a\"b'c"}}`, `environment A: supervisor cannot represent a value with both " and '`},
		{`{"name":"x","command":"sleep 1","environment":{"A":"\"x"}}`, `environment A: supervisor cannot represent a value that starts or ends with a quote: it strips them`},
		{`{"name":"x","command":"sleep 1","environment":{"A":"x'"}}`, `environment A: supervisor cannot represent a value that starts or ends with a quote`},
		{`{"name":"x","command":"sleep 1","environment":{"A":"50% \"hi\""}}`, `environment A: supervisor cannot represent a value that starts or ends with a quote`},
		{`{"name":"x","command":"sleep 1","environment":{"A":"a\nb"}}`, `environment A: supervisor cannot represent a value of more than one line`},
		{`{"name":"x","command":"sleep 1","environment":{"A":"a #b"}}`, `environment A: supervisor cannot represent " ;" or " #" in a value: they start a comment`},
		{`{"name":"x","command":"sleep 1","settings":{"command":"y"}}`, "settings: set command with its own attribute"},
		{`{"name":"x","command":"sleep 1","settings":{"environment":"A=1"}}`, "settings: set environment with its own attribute"},
		{`{"name":"x","command":"sleep 1","settings":{"autostart":"false"}}`, "settings: autostart follows running"},
		{`{"name":"x","command":"sleep 1","settings":{"autorestar":"true"}}`, `settings: "autorestar" is not a [program:x] setting`},
		{`{"name":"x","command":"sleep 1","settings":{"User":"app"}}`, `settings: "User" is not a [program:x] setting`},
		{`{"name":"x","command":"sleep 1","settings":{"directory":" "}}`, "settings directory is empty: leave it out for supervisor's default"},
		{`{"name":"x","command":"sleep 1","settings":{"directory":"/srv/50%"}}`, "settings directory: write %% for a literal %"},
		{`{"name":"x","command":"sleep 1","settings":{"user":"a ;b"}}`, `settings user: supervisor reads " ;" and " #" as a comment`},
		{`{"name":"x","command":"sleep 1","settings":{"user":"a\nb"}}`, "settings user must be one line"},
		{`{"name":"x","command":"sleep 1","settings":{"numprocs":"0"}}`, "settings numprocs must be 1 or more"},
		{`{"name":"x","command":"sleep 1","settings":{"numprocs":" -1 "}}`, "settings numprocs must be 1 or more"},
		{`{"name":"x","command":"sleep 1","settings":{"numprocs":"00"}}`, "settings numprocs must be 1 or more"},
		{`{"name":"x","command":"sleep 1","signal":"SIGFOO"}`, `signal "SIGFOO" must be a signal name, such as "HUP"`},
		{`{"name":"x","command":"sleep 1","signal":"1"}`, `signal "1" must be a signal name`},
	}
	for _, c := range bad {
		_, err := SupervisorProgram.Decode([]byte(c.in))
		if err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: got %v, want %q", c.in, err, c.err)
		}
	}
}

func TestSupervisorProgramRender(t *testing.T) {
	cases := []struct{ in, want string }{
		{`{"name":"worker","command":"/srv/app/bin/worker"}`,
			"[program:worker]\ncommand=/srv/app/bin/worker\nautostart=true\n"},
		{`{"name":"worker","command":"sleep 1","running":false}`,
			"[program:worker]\ncommand=sleep 1\nautostart=false\n"},
		// Environment and the settings come sorted, after autostart.
		{`{"name":"w","command":"sleep 1","settings":{"user":"app","directory":"/srv/app","autorestart":"true"},"environment":{"B":"say \"hi\" now","A":"1,2","C":"50%","D":"","E":"it's"}}`,
			"[program:w]\ncommand=sleep 1\nautostart=true\nautorestart=true\ndirectory=/srv/app\n" +
				`environment=A="1,2",B='say "hi" now',C="50%%",D="",E="it's"` + "\nuser=app\n"},
		{`{"name":"w","command":"sleep 1","environment":{"A":"x"}}`,
			"[program:w]\ncommand=sleep 1\nautostart=true\nenvironment=A=\"x\"\n"},
	}
	for _, c := range cases {
		if got := string(programSpec(t, c.in).render()); got != c.want {
			t.Errorf("%s:\n%s\nwant\n%s", c.in, got, c.want)
		}
	}
}

// procs is the status of a group of the processes given as name, state,
// name, state...
func procs(nameState ...string) groupStatus {
	var st groupStatus
	for i := 0; i < len(nameState); i += 2 {
		st.Procs = append(st.Procs, supervisorProc{Name: nameState[i], State: nameState[i+1]})
	}
	return st
}

func TestSupervisorProgramStatus(t *testing.T) {
	// pyinfra's fixture lines, as status <name>:* never prints them
	// together: each group in turn.
	const all = `web                              RUNNING   pid 1001, uptime 1:23:45
web2                             STOPPED   Not started
starting_proc                    STARTING
workers:worker_0                 STOPPED   Not started
workers:worker_1                 EXITED    Sep 28 01:00 PM
backoff_proc                     BACKOFF   Exited too quickly (process log may have details)
fatal_proc                       FATAL     Exited too quickly (process log may have details)
a-very-long-program-name-indeed:a-very-long-program-name-indeed_00 RUNNING   pid 7, uptime 0:00:01
`
	cases := []struct {
		name   string
		out    string
		code   int
		want   groupStatus
		failed bool
	}{
		{"web", all, 3, procs("web", "RUNNING"), false},
		{"web2", all, 3, procs("web2", "STOPPED"), false},
		{"workers", all, 3, procs("worker_0", "STOPPED", "worker_1", "EXITED"), false},
		{"backoff_proc", all, 3, procs("backoff_proc", "BACKOFF"), false},
		{"a-very-long-program-name-indeed", all, 3, procs("a-very-long-program-name-indeed_00", "RUNNING"), false},
		{"web", "web:web_00 RUNNING pid 1\nweb:web_01 STARTING\n", 0, procs("web_00", "RUNNING", "web_01", "STARTING"), false},
		{"web", "web: ERROR (no such group)\n", 4, groupStatus{}, false},
		{"web", "web: ERROR (no such group)\nweb:web_00 RUNNING\n", 3, procs("web_00", "RUNNING"), false},
		{"web", "unix:///var/run/supervisor.sock no such file\n", 4, groupStatus{Down: true}, false},
		{"web", "unix:///run/supervisor/supervisor.sock refused connection\n", 4, groupStatus{Down: true}, false},
		{"web", "http://localhost:9001 refused connection\n", 4, groupStatus{Down: true}, false},
		{"web", "error: <class 'xmlrpc.client.Fault'>, <Fault 6: 'SHUTDOWN_STATE'>: file: /usr/lib/python3.13/xmlrpc/client.py line: 642\n", 1, groupStatus{Down: true}, false},
		{"web", "error: <class 'ConnectionResetError'>, [Errno 104] Connection reset by peer: file: /usr/lib64/python3.9/socket.py line: 716\n", 1, groupStatus{Down: true}, false},
		{"web", "web2: ERROR (no such group)\n", 4, groupStatus{}, true},
		{"web", "error: <class 'xmlrpc.client.Fault'>, <Fault 2: 'INCORRECT_PARAMETERS'>: file: x.py line: 1\n", 1, groupStatus{}, true},
		{"web", "Error: could not find config file /etc/supervisord.conf\n", 2, groupStatus{}, true},
	}
	for _, c := range cases {
		st, ok := parseStatus(c.name, c.out, c.code)
		if ok == c.failed || !reflect.DeepEqual(st, c.want) {
			t.Errorf("%s, exit %d, %q: got %+v, %v", c.name, c.code, c.out, st, ok)
		}
	}

	running := []struct {
		states        []string
		forRun, forNo bool
	}{
		{nil, false, false},
		{[]string{"RUNNING"}, true, true},
		{[]string{"STARTING", "BACKOFF"}, true, true},
		{[]string{"RUNNING", "STOPPED"}, false, true},
		{[]string{"FATAL"}, false, false},
		{[]string{"STOPPED", "EXITED", "STOPPING", "UNKNOWN"}, false, false},
	}
	for _, c := range running {
		var st groupStatus
		for i, state := range c.states {
			st.Procs = append(st.Procs, supervisorProc{Name: fmt.Sprint(i), State: state})
		}
		if got := programRunning(st.Procs, true); got != c.forRun {
			t.Errorf("%v, running wanted: %v", c.states, got)
		}
		if got := programRunning(st.Procs, false); got != c.forNo {
			t.Errorf("%v, running not wanted: %v", c.states, got)
		}
	}
}

// supervisorctl update <name> names the group when it adds it or loads it
// anew, and prints nothing for one whose configuration did not change.
func TestSupervisorProgramLoadedAnew(t *testing.T) {
	cases := []struct {
		out  string
		want bool
	}{
		{"web: added process group\n", true},
		{"web: stopped\nweb: updated process group\n", true},
		{"web: stopped\nweb: removed process group\n", false},
		{"", false},
		{"ERROR: no such group: web\n", false},
		{"myweb: added process group\n", false},
	}
	for _, c := range cases {
		if got := loadedAnew("web", c.out); got != c.want {
			t.Errorf("%q: %v", c.out, got)
		}
	}
}

// A process keeps its state over a reload; a new one follows the others.
func TestSupervisorProgramWasUp(t *testing.T) {
	for _, k := range []struct {
		procs groupStatus
		proc  string
		keep  bool // the program is to run
		want  bool
	}{
		{procs("web", "RUNNING"), "web", true, true},
		{procs("web", "BACKOFF"), "web", true, true},
		{procs("web", "EXITED"), "web", true, true}, // about to restart, or done
		{procs("web", "EXITED"), "web", false, false},
		{procs("web", "RUNNING"), "web", false, true},
		{procs("web", "STOPPED"), "web", true, false},
		{procs("web", "FATAL"), "web", true, true}, // crashed: nobody stopped it
		{procs("web", "FATAL"), "web", false, false},
		{procs("web_0", "STOPPED", "web_1", "RUNNING"), "web_0", true, false},
		{procs("web_0", "STOPPED", "web_1", "RUNNING"), "web_2", true, true},
		{procs("web_0", "STOPPED"), "web_1", true, false},
		{procs(), "web", true, true}, // as the config says
		{procs(), "web", false, false},
	} {
		if got := wasUp(k.procs.Procs, k.proc, k.keep); got != k.want {
			t.Errorf("%s of %v, to run %v: %v, want %v", k.proc, k.procs.Procs, k.keep, got, k.want)
		}
	}
}

// What tend starts in a run is marked for that run alone, process by
// process; asking does not mark.
func TestSupervisorProgramStartedInRun(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	markStarted(c, "web", "web_00")
	for _, q := range []struct {
		name, proc string
		want       bool
	}{
		{"web", "web_00", true},
		{"web", "web_01", false},
		{"web", "web_01", false},
		{"web2", "web_00", false},
	} {
		if got := startedInRun(c, q.name, q.proc); got != q.want {
			t.Errorf("%s:%s: %v", q.name, q.proc, got)
		}
	}
	if startedInRun(&resource.Ctx{Context: context.Background()}, "web", "web_00") {
		t.Error("marked in another run")
	}
}

// What supervisord rejects is replaced by what was at the path: nothing, a
// file with its mode, or a link, also a dangling one.
func TestSupervisorProgramHeld(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "web.conf")
	replaced := func() func() error {
		t.Helper()
		putBack, err := heldProgram(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("rejected"), 0o600); err != nil {
			t.Fatal(err)
		}
		return putBack
	}

	if err := replaced()(); err != nil {
		t.Fatal(err)
	}
	if fi, err := lstat(path); err != nil || fi != nil {
		t.Errorf("nothing before: %v, %v", fi, err)
	}

	if err := os.WriteFile(path, []byte("original"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := replaced()(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if fi, err := os.Lstat(path); err != nil || string(b) != "original" || fi.Mode() != 0o640 {
		t.Errorf("a file before: %q, %v, %v", b, fi, err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere.conf", path); err != nil {
		t.Fatal(err)
	}
	if err := replaced()(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(path); err != nil || got != "nowhere.conf" {
		t.Errorf("a link before: %q, %v", got, err)
	}
}

func TestSupervisorProgramUpdateError(t *testing.T) {
	out := `error: <class 'xmlrpc.client.Fault'>, <Fault 92: "CANT_REREAD: Invalid user name tend-nosuch in section 'program:bad' (file: '/etc/supervisor/conf.d/bad.conf')">: file: /usr/lib/python3.13/xmlrpc/client.py line: 642`
	if got := updateError(&resource.Ctx{}, "bad", out, os.ErrInvalid).Error(); got != "supervisord rejects its configuration: Invalid user name tend-nosuch in section 'program:bad' (file: '/etc/supervisor/conf.d/bad.conf')" {
		t.Errorf("CANT_REREAD: %s", got)
	}
	if got := updateError(&resource.Ctx{}, "bad", "ERROR: no such group: bad", os.ErrInvalid).Error(); got != "supervisord has no group bad: a [group:x] section in another file lists it in its programs; remove it there" {
		t.Errorf("no such group: %s", got)
	}
	if got := updateError(&resource.Ctx{}, "bad", "something else", os.ErrInvalid); got != os.ErrInvalid {
		t.Errorf("other: %v", got)
	}
}

func TestSupervisorProgramLayout(t *testing.T) {
	deb, err := layoutFor("debian")
	if err != nil || deb.Conf != "/etc/supervisor/supervisord.conf" || deb.program("worker") != "/etc/supervisor/conf.d/worker.conf" {
		t.Errorf("debian: %+v, %v", deb, err)
	}
	rhel, err := layoutFor("rhel")
	if err != nil || rhel.Conf != "/etc/supervisord.conf" || rhel.program("worker") != "/etc/supervisord.d/worker.ini" {
		t.Errorf("rhel: %+v, %v", rhel, err)
	}
	if _, err := layoutFor("arch"); err == nil || err.Error() != "supervisor_program supports the Debian and RHEL families" {
		t.Errorf("arch: %v", err)
	}
}

func TestSupervisorProgramINI(t *testing.T) {
	conf := `; supervisor config file
[unix_http_server]
file=/var/run/supervisor.sock   ; (the path to the socket file)

[include]
Files = a/*.conf ; relative
   /abs/*.ini
	%(here)s/here/*.conf  # here
   %(ENV_X)s/*.conf
#[program:commented]
  ; [program:indented-comment]
[program:web] ; a comment
command=sleep 1 ;x
[program:web]
user=app
[ program:spaced ]
`
	secs := parseINI([]byte(conf))
	var names []string
	for _, s := range secs {
		names = append(names, s.Name)
	}
	if want := []string{"unix_http_server", "include", "program:web", " program:spaced "}; !reflect.DeepEqual(names, want) {
		t.Errorf("sections: %q", names)
	}
	if got := secs[2].Values; !reflect.DeepEqual(got, map[string]string{"command": "sleep 1", "user": "app"}) {
		t.Errorf("program:web: %q", got)
	}
	if got, want := includePatterns([]byte(conf), "/etc/supervisor"), []string{"/etc/supervisor/a/*.conf", "/abs/*.ini", "/etc/supervisor/here/*.conf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("patterns: %q", got)
	}
	if got := includePatterns([]byte("[include]\nfiles = supervisord.d/*.ini\n"), "/etc"); !reflect.DeepEqual(got, []string{"/etc/supervisord.d/*.ini"}) {
		t.Errorf("rhel's patterns: %q", got)
	}
	if got := includePatterns([]byte("[supervisord]\n"), "/etc"); got != nil {
		t.Errorf("no include: %q", got)
	}
}

func TestSupervisorProgramGuard(t *testing.T) {
	setup := func(t *testing.T, conf string, files map[string]string) supervisorLayout {
		t.Helper()
		dir := t.TempDir()
		l := supervisorLayout{Conf: filepath.Join(dir, "supervisord.conf"), Dir: filepath.Join(dir, "conf.d"), Ext: ".conf"}
		if err := os.Mkdir(l.Dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if conf != "" {
			conf = strings.ReplaceAll(conf, "{dir}", dir)
			if err := os.WriteFile(l.Conf, []byte(conf), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for name, content := range files {
			var err error
			if content == "<dir>" {
				err = os.Mkdir(filepath.Join(l.Dir, name), 0o755)
			} else {
				err = os.WriteFile(filepath.Join(l.Dir, name), []byte(content), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		return l
	}
	const relative = "[supervisord]\n[include]\nfiles = conf.d/*.conf\n"
	const absolute = "[supervisord]\n[include]\nfiles = {dir}/conf.d/*.conf\n"

	// Included, alone with its name: relative and absolute patterns; a
	// program whose name begins with the program's, the program's own file,
	// its header spelled with spaces, a file the patterns leave out, a
	// directory they match, a section supervisor does not read as a program
	// and an event listener pool named with a space (supervisor keeps it)
	// pass.
	for _, conf := range []string{relative, absolute} {
		for _, own := range []string{"[program:web]\ncommand=sleep 2\n", "[program: web ]\ncommand=sleep 2\n"} {
			l := setup(t, conf, map[string]string{
				"web2.conf":   "[program:web2]\ncommand=sleep 1\n[program: web2]\n",
				"web.conf":    own,
				"notes.txt":   "[program:web]\n",
				"subdir.conf": "<dir>",
				"other.conf":  "[ program:web]\n[program :web]\n[eventlistener: web]\n",
			})
			if err := l.guard("web"); err != nil {
				t.Errorf("%s %q: %v", conf, own, err)
			}
		}
	}

	cases := []struct {
		conf  string
		files map[string]string
		err   string
	}{
		{"", nil, "supervisor is not installed: install it first, with an apt_package or dnf_package in depends_on"},
		{"[supervisord]\n[include]\nfiles = conf.d/*.ini\n", nil, "supervisord.conf does not include {dir}/conf.d/web.conf"},
		{"[supervisord]\n", nil, "supervisord.conf does not include {dir}/conf.d/web.conf"},
		{relative, map[string]string{"other.conf": "[program:a]\n[program:web]\ncommand=x\n"}, "{dir}/conf.d/other.conf also defines [program:web]; supervisor would merge them: remove it there"},
		{relative, map[string]string{"other.conf": "[group:web]\nprograms=a\n"}, "{dir}/conf.d/other.conf also defines [group:web]"},
		{relative, map[string]string{"other.conf": "[fcgi-program:web]\n"}, "also defines [fcgi-program:web]"},
		{relative, map[string]string{"other.conf": "[eventlistener:web]\n"}, "also defines [eventlistener:web]"},
		// Spaces around the name: supervisor strips them.
		{relative, map[string]string{"aa.conf": "[program: web]\ncommand=x\n"}, "{dir}/conf.d/aa.conf also defines [program: web]; supervisor would merge them: remove it there"},
		{relative, map[string]string{"other.conf": "[program:web\t]\n"}, "also defines [program:web\t]"},
		{relative, map[string]string{"other.conf": "[group: web ]\nprograms=a\n"}, "also defines [group: web ]"},
		{relative, map[string]string{"other.conf": "[fcgi-program: web]\n"}, "also defines [fcgi-program: web]"},
		{relative + "[program: web]\ncommand=x\n", nil, "{dir}/supervisord.conf also defines [program: web]"},
		{relative + "[program:web]\ncommand=x\n", nil, "{dir}/supervisord.conf also defines [program:web]; supervisor would merge them"},
		{relative, map[string]string{"web.conf": "[program:web]\ncommand=x\n[program:worker]\ncommand=y\n"}, "{dir}/conf.d/web.conf also defines [program:worker]: move it to a file of its own first"},
		{relative, map[string]string{"web.conf": "[group:web]\nprograms=web\n"}, "{dir}/conf.d/web.conf also defines [group:web]: move it to a file of its own first"},
		{relative, map[string]string{"web.conf": "[program: web]\n[program:web2]\n"}, "{dir}/conf.d/web.conf also defines [program:web2]: move it to a file of its own first"},
	}
	for _, c := range cases {
		l := setup(t, c.conf, c.files)
		dir := filepath.Dir(l.Conf)
		want := strings.ReplaceAll(c.err, "{dir}", dir)
		if err := l.guard("web"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q %v: got %v, want %q", c.conf, c.files, err, want)
		}
	}

	// The program's directory missing: the message for a missing parent.
	l := setup(t, relative, nil)
	if err := os.Remove(l.Dir); err != nil {
		t.Fatal(err)
	}
	if err := l.guard("web"); err == nil || err.Error() != "the parent directory of "+filepath.Join(l.Dir, "web"+l.Ext)+" does not exist: create it first, with a directory resource in depends_on" {
		t.Errorf("missing directory: %v", err)
	}

	// A symlink at the program's path is read through; a dangling one holds
	// no section.
	l = setup(t, relative, nil)
	target := filepath.Join(t.TempDir(), "web.conf")
	if err := os.Symlink(target, l.program("web")); err != nil {
		t.Fatal(err)
	}
	if err := l.guard("web"); err != nil {
		t.Errorf("dangling link: %v", err)
	}
	if err := os.WriteFile(target, []byte("[program:other]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.guard("web"); err == nil || !strings.Contains(err.Error(), "also defines [program:other]") {
		t.Errorf("linked file: %v", err)
	}

	// Listed in a group: a [group:x] of another program, of one whose name
	// begins with the program's, and one in a comment pass.
	for _, c := range []struct{ content, err string }{
		{"[group:g]\nprograms=a, web2\n;programs=web\n[program:a]\nprograms=web\n", ""},
		{"[group:g]\nprograms=a, web\n", "{file} lists web in the programs of [group:g]: remove it there first"},
		{"[group:g]\nprograms=a,\n  web\n", "{file} lists web in the programs of [group:g]"},
	} {
		l := setup(t, relative, map[string]string{"g.conf": c.content})
		err := l.ungrouped("web")
		if want := strings.ReplaceAll(c.err, "{file}", l.program("g")); want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%q: got %v, want %q", c.content, err, want)
		}
	}
	if err := setup(t, "", nil).ungrouped("web"); err != nil {
		t.Errorf("without supervisor: %v", err)
	}
}
