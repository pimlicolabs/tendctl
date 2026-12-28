package resources

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// fakeSockets is a systemd with units that have these properties, or those of
// "<unit> after" once one was restarted. A restart of the socket fails when it is
// refused, and so does the start of one of failing. As systemd does for a unit that
// it has forgotten, it cannot reset a count. cmds returns what ran, but for the
// looks at properties.
func fakeSockets(t *testing.T, units map[string]string, refused bool, failing ...string) (cmds func() string) {
	dir := t.TempDir()
	onPath(t, dir)
	for unit, props := range units {
		if err := os.WriteFile(filepath.Join(dir, unit), []byte(props), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	restart := "0"
	if refused {
		restart = "1"
	}
	args := fakeTool(t, dir, "systemctl", `case $1 in
show) if [ -e `+dir+`/restarted ] && [ -e "`+dir+`/$2 after" ]; then cat "`+dir+`/$2 after"; else cat `+dir+`/$2; fi ;;
restart) touch `+dir+`/restarted; exit `+restart+` ;;
start) case " `+strings.Join(failing, " ")+` " in *" $2 "*) exit 1 ;; esac ;;
reset-failed) exit 1 ;;
esac
`)
	fakeTool(t, dir, "systemd-run", `printf 'together %s\n' "$*" | sed 's/--quiet --no-block --collect --property=Type=oneshot //; s/--property=Wants=//g; s/ true$//' >> `+args+"\n")
	return func() string {
		cmds := slices.DeleteFunc(readLines(t, args), func(cmd string) bool { return strings.HasPrefix(cmd, "show") })
		return strings.Join(cmds, ", ")
	}
}

// TestSocketStart: what stops for a socket to start is what systemd refuses to start
// it for, and what would start that again. What runs again is all that stopped.
func TestSocketStart(t *testing.T) {
	const running, down = "ActiveState=active\nTriggeredBy=x.socket\n", "ActiveState=inactive\nTriggeredBy=x.socket\n"
	for _, k := range []struct {
		name, unit string
		units      map[string]string // their properties
		former     []string          // the services that the socket started before
		listened   string            // where it did
		refused    bool              // systemd refuses to start the socket while a service runs
		cmds       string
		stopped    string
		left       string
	}{
		{name: "a service", unit: "x.service", units: map[string]string{"x.service": running}, cmds: "restart x.service"},
		{name: "a socket whose service is down", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": down}, cmds: "restart x.socket"},
		{name: "one that fails by itself", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": down}, refused: true, cmds: "restart x.socket, reset-failed x.socket, start x.socket"},
		{name: "one whose service systemd restarts with it", units: map[string]string{"x.socket": "Triggers=x.service\nRequiredBy=x.service\n", "x.service": running}, cmds: "restart x.socket"},
		{name: "one whose service runs", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": running}, refused: true,
			cmds: "restart x.socket, stop x.service, reset-failed x.socket x.service, start x.socket", stopped: "x.service"},
		{name: "a service that a connection starts before the restart", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": down, "x.service after": running}, refused: true,
			cmds: "restart x.socket, stop x.service, reset-failed x.socket x.service, start x.socket", stopped: "x.service"},
		{name: "a service that ends after the restart", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": running, "x.service after": down}, refused: true,
			cmds: "restart x.socket, reset-failed x.socket x.service, start x.socket", stopped: "x.service"},
		{name: "a service that is starting", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": "ActiveState=activating\nType=notify\n"}, refused: true,
			cmds: "restart x.socket, stop x.service, reset-failed x.socket x.service, start x.socket", stopped: "x.service"},
		{name: "a oneshot at work, which the next connection starts", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": "ActiveState=activating\nType=oneshot\n"}, refused: true,
			cmds: "restart x.socket, stop x.service, reset-failed x.socket, start x.socket"},
		{name: "a service with another name", units: map[string]string{"x.socket": "Triggers=y@1.service\nAccept=no\n", "y@1.service": running}, refused: true,
			cmds: "restart x.socket, stop y@1.service, reset-failed x.socket y@1.service, start x.socket", stopped: "y@1.service"},
		{name: "connections that have a service each", units: map[string]string{"x.socket": "Triggers=x@1.service x@2.service\nAccept=yes\n", "x@1.service": running, "x@2.service": running}, refused: true,
			cmds: "restart x.socket, reset-failed x.socket, start x.socket"},
		{name: "a service that it started before", units: map[string]string{
			"x.socket":     "Triggers=x.service\nListen=[::]:80 (Stream)\nListen=/run/x.sock (Stream)\n",
			"x.service":    down,
			"y.service":    "ActiveState=active\nTriggeredBy=z.socket\nConsistsOf=part.service\n",
			"z.socket":     "ActiveState=active\nTriggers=y.service\n",
			"part.service": "ActiveState=active\n",
		}, former: []string{"y.service"}, listened: ":80 (Stream)", refused: true,
			cmds:    "restart x.socket, stop z.socket y.service, reset-failed x.socket z.socket y.service part.service, together x.socket z.socket, start x.socket",
			stopped: "z.socket y.service part.service", left: "y.service part.service"},
		{name: "a service that it started before, elsewhere", units: map[string]string{
			"x.socket":  "Triggers=x.service\nListen=127.0.0.1:81 (Stream)\nListen=127.0.0.1:80 (Datagram)\n",
			"x.service": running,
			"y.service": "ActiveState=active\n",
		}, former: []string{"y.service"}, listened: ":80 (Stream)", refused: true,
			cmds: "restart x.socket, stop x.service, reset-failed x.socket x.service, start x.socket", stopped: "x.service"},
		{name: "a path whose file is there", units: map[string]string{
			"x.socket":  "Triggers=x.service\n",
			"x.service": "ActiveState=active\nTriggeredBy=x.socket x.path\n",
			"x.path":    "ActiveState=active\nTriggers=x.service\n",
		}, refused: true, cmds: "restart x.socket, stop x.path x.service, reset-failed x.socket x.path x.service, together x.socket x.path, start x.socket", stopped: "x.path x.service"},
		{name: "another socket of a service that has just ended", units: map[string]string{
			"x.socket":  "Triggers=x.service\n",
			"x.service": "ActiveState=failed\nTriggeredBy=x.socket y.socket\n",
			"y.socket":  "ActiveState=active\nTriggers=x.service\n",
		}, refused: true, cmds: "restart x.socket, stop y.socket, reset-failed x.socket y.socket, together x.socket y.socket, start x.socket", stopped: "y.socket"},
		{name: "a name with a backslash", units: map[string]string{
			"x.socket":        "Triggers=x.service\n",
			"x.service":       "ActiveState=active\nTriggeredBy=x.socket \"a\\\\x2db.socket\"\n",
			`a\x2db.socket`:   "ActiveState=active\nTriggers=x.service\n",
			"another.service": "ActiveState=active\n",
		}, refused: true, cmds: `restart x.socket, stop a\x2db.socket x.service, reset-failed x.socket a\x2db.socket x.service, together x.socket a\\x2db.socket, start x.socket`, stopped: `a\x2db.socket x.service`},
		{name: "a service with more sockets, and units that stop with it", units: map[string]string{
			"x.socket":        "Triggers=x.service\nConsistsOf=mine.service\n",
			"x.service":       "ActiveState=active\nTriggeredBy=x.socket x.timer y.socket z.socket\nRequiredBy=a.service\nBoundBy=b.service\nConsistsOf=c.service\nPropagatesStopTo=side.service\n",
			"y.socket":        "ActiveState=active\nTriggers=x.service\n",
			"z.socket":        "ActiveState=inactive\nTriggers=x.service\n",
			"a.service":       "ActiveState=active\nRequiredBy=x.service\n",
			"b.service":       "ActiveState=inactive\nConsistsOf=late.service\n",
			"c.service":       "ActiveState=failed\n",
			"side.service":    "ActiveState=active\n",
			"late.service":    "ActiveState=active\n",
			"mine.service":    "ActiveState=active\n",
			"another.service": "ActiveState=active\n",
		}, refused: true,
			cmds:    "restart x.socket, stop y.socket x.service, reset-failed x.socket y.socket x.service mine.service a.service side.service late.service, together x.socket y.socket, start x.socket",
			stopped: "y.socket x.service mine.service a.service side.service late.service"},
	} {
		t.Run(k.name, func(t *testing.T) {
			cmds := fakeSockets(t, k.units, k.refused)
			s := SystemdServiceSpec{Name: "x.socket"}
			if k.unit != "" {
				s.Name = k.unit
			}
			st := socketStart{former: k.former, listened: []string{k.listened}}
			if err := st.run(&resource.Ctx{Context: t.Context()}, &s, "restart"); err != nil {
				t.Fatal(err)
			}
			if got := cmds(); got != k.cmds {
				t.Errorf("ran %q, want %q", got, k.cmds)
			}
			if got := strings.Join(st.stopped, " "); got != k.stopped {
				t.Errorf("stopped %q, want %q", got, k.stopped)
			}
			if got := strings.Join(st.left, " "); got != k.left {
				t.Errorf("left %q, want %q", got, k.left)
			}
		})
	}
}

// TestSocketStartFails: when the socket does not start, no other service has taken
// over, so one that it started before does not stay down without an error.
func TestSocketStartFails(t *testing.T) {
	c, s := &resource.Ctx{Context: t.Context()}, &SystemdServiceSpec{Name: "x.socket"}
	cmds := fakeSockets(t, map[string]string{
		"x.socket":  "Triggers=x.service\nListen=127.0.0.1:80 (Stream)\n",
		"x.service": "ActiveState=inactive\n",
		"y.service": "ActiveState=active\n",
	}, true, "x.socket", "y.service")
	st := socketStart{former: []string{"y.service"}, listened: []string{":80 (Stream)"}}
	if err := st.run(c, s, "restart"); err == nil {
		t.Fatal("the socket started")
	}
	if err := st.again(c, s); err == nil {
		t.Error("the service stays down without an error")
	}
	const want = "restart x.socket, stop y.service, reset-failed x.socket y.service, start x.socket, start y.service"
	if got := cmds(); got != want {
		t.Errorf("ran %q, want %q", got, want)
	}
}

// TestListenPorts: what one socket has open is known by its port or path.
func TestListenPorts(t *testing.T) {
	for listen, want := range map[string]string{
		"127.0.0.1:80 (Stream)":                 ":80 (Stream)",
		"[::]:80 (Datagram)":                    ":80 (Datagram)",
		"/run/a:80.sock (Stream)":               "/run/a:80.sock (Stream)",
		"@a:80 (Stream)":                        "@a:80 (Stream)",
		"/run/x.fifo (FIFO)\n[::1]:22 (Stream)": "/run/x.fifo (FIFO)|:22 (Stream)",
	} {
		if got := strings.Join(listenPorts(map[string]string{"Listen": listen}), "|"); got != want {
			t.Errorf("%q: got %q, want %q", listen, got, want)
		}
	}
}

// TestSocketStartAgain: a service that needs the socket it no longer has stays
// stopped. The failure of any other is an error, and keeps none from starting.
func TestSocketStartAgain(t *testing.T) {
	stopped := []string{"y.socket", "z.path", "former.service", "x.service"}
	for _, k := range []struct {
		name string
		left []string
		cmds string
		err  bool
	}{
		{"a former service", []string{"former.service"}, "together y.socket z.path, start y.socket, start z.path, start former.service, stop former.service, reset-failed former.service, start x.service", false},
		{"its service", nil, "together y.socket z.path, start y.socket, start z.path, start former.service, start x.service", true},
	} {
		t.Run(k.name, func(t *testing.T) {
			cmds := fakeSockets(t, nil, false, "former.service")
			st := socketStart{stopped: stopped, left: k.left}
			if err := st.again(&resource.Ctx{Context: t.Context()}, &SystemdServiceSpec{Name: "x.socket"}); (err != nil) != k.err {
				t.Errorf("err = %v", err)
			}
			if got := cmds(); got != k.cmds {
				t.Errorf("ran %q, want %q", got, k.cmds)
			}
		})
	}
}

// TestSocketHalt: for the old file to go back, all that a connection can have
// started stops, and the socket then starts with the others of its service. The
// service of the old file stops for that too, when it ran on until then. When nothing
// stopped for the socket, nothing else does.
func TestSocketHalt(t *testing.T) {
	c, s := &resource.Ctx{Context: t.Context()}, &SystemdServiceSpec{Name: "x.socket"}
	units := map[string]string{"x.socket": "Triggers=new.service\n", "new.service": "ActiveState=inactive\nTriggeredBy=x.socket\n"}
	cmds := fakeSockets(t, units, false)
	st := socketStart{stopped: []string{"y.socket", "part.service"}, left: []string{"part.service"}}
	if err := st.halt(c, s); err != nil {
		t.Fatal(err)
	}
	if got, want := cmds(), "stop x.socket, stop y.socket part.service new.service, reset-failed x.socket y.socket part.service"; got != want {
		t.Errorf("ran %q, want %q", got, want)
	}

	cmds = fakeSockets(t, map[string]string{"x.socket": "Triggers=old.service\n", "old.service": "ActiveState=active\nTriggeredBy=x.socket\n"}, false)
	if err := st.run(c, s, "start"); err != nil {
		t.Fatal(err)
	}
	if got, want := cmds(), "stop old.service, reset-failed x.socket y.socket part.service old.service, together x.socket y.socket, start x.socket"; got != want {
		t.Errorf("the old file: ran %q, want %q", got, want)
	}
	if got := strings.Join(st.stopped, " "); got != "y.socket part.service old.service" || st.left != nil {
		t.Errorf("stopped %q, left %q", got, st.left)
	}

	cmds = fakeSockets(t, units, false)
	st = socketStart{former: []string{"old.service"}}
	if err := st.halt(c, s); err != nil {
		t.Fatal(err)
	}
	if got := cmds(); got != "stop x.socket" {
		t.Errorf("nothing stopped: ran %q", got)
	}
}
