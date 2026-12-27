package resources

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// bootedAt makes systemdBooted look at path for one test.
func bootedAt(t *testing.T, path string) {
	old := systemdRunDir
	systemdRunDir = path
	t.Cleanup(func() { systemdRunDir = old })
}

func TestSystemdBooted(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		want       bool
	}{
		{"a directory", dir, true},
		{"a link to a directory", link, true},
		{"missing", filepath.Join(dir, "missing"), false},
		{"a file", file, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bootedAt(t, tc.path)
			if got := systemdBooted(); got != tc.want {
				t.Errorf("systemdBooted() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDaemonReload(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}

	t.Run("without systemd it runs nothing", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		args := fakeTool(t, dir, "systemctl", "exit 1\n")
		bootedAt(t, filepath.Join(dir, "missing"))
		if err := daemonReload(c); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(args); !os.IsNotExist(err) {
			t.Fatalf("systemctl ran: %v", err)
		}
	})

	t.Run("with systemd it reloads", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		args := fakeTool(t, dir, "systemctl", "")
		bootedAt(t, dir)
		if err := daemonReload(c); err != nil {
			t.Fatal(err)
		}
		if got := readLines(t, args); !reflect.DeepEqual(got, []string{"daemon-reload"}) {
			t.Fatalf("systemctl ran with %q", got)
		}
	})

	t.Run("a failed reload is an error", func(t *testing.T) {
		dir := t.TempDir()
		onPath(t, dir)
		fakeTool(t, dir, "systemctl", "echo 'Failed to reload daemon: Access denied' >&2; exit 1\n")
		bootedAt(t, dir)
		err := daemonReload(c)
		if err == nil || !strings.Contains(err.Error(), "Access denied") {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestSystemdServiceDelete: with unit_file the unit goes. Without it the
// unit stays as it is, unless its file is one tend wrote for the resource.
func TestSystemdServiceDelete(t *testing.T) {
	needXattr(t, t.TempDir(), "x")
	const gone = "stop x.service, disable x.service, daemon-reload, reset-failed x.service"
	const props = "show x.service -p LoadState,UnitFileState,ActiveState,Type,FragmentPath,Names,DropInPaths,NeedDaemonReload"
	const section = "is-enabled x.service, cat x.service, --root=/ enable x.service"
	for _, k := range []struct {
		name      string
		s         SystemdServiceSpec
		d         unitData
		marked    bool   // tend's mark on the file
		hidden    string // the state of a package's unit under it
		others    bool   // another resource manages the file
		forgotten bool   // another resource's removal forgets the file
		cmds      string
		left      bool
	}{
		{name: "unit_file", s: SystemdServiceSpec{UnitFile: "[Service]"}, cmds: gone},
		{name: "unit_file, another resource's file", s: SystemdServiceSpec{UnitFile: "[Service]"}, others: true, cmds: "stop x.service, disable x.service", left: true},
		{name: "unit_file, a forgotten file", s: SystemdServiceSpec{UnitFile: "[Service]"}, forgotten: true, cmds: "stop x.service, disable x.service", left: true},
		{name: "a setting", left: true},
		{name: "unit_file dropped", marked: true, cmds: gone + ", " + props},
		{name: "unit_file dropped, a package's unit under it", marked: true, hidden: "disabled",
			cmds: gone + ", " + props + ", " + section + ", " + props + ", show -p UnitPath, " + section + ", enable x.service, start x.service"},
		{name: "unit_file dropped with enabled = false, a package's unit under it", s: SystemdServiceSpec{Enabled: new(bool)}, marked: true, hidden: "disabled",
			cmds: gone + ", " + props + ", " + props + ", show -p UnitPath, start x.service"},
		{name: "unit_file dropped, one with nothing to enable under it", marked: true, hidden: "static",
			cmds: gone + ", " + props + ", is-enabled x.service, cat x.service, " + props + ", show -p UnitPath, start x.service"},
		{name: "a file from before tend", d: unitData{HadFile: true}, marked: true, left: true},
		{name: "another resource's file", marked: true, others: true, left: true},
		{name: "a forgotten file", marked: true, forgotten: true, left: true},
		{name: "a user's unit of the same name", s: SystemdServiceSpec{User: "root"}, marked: true, left: true},
	} {
		t.Run(k.name, func(t *testing.T) {
			dir := t.TempDir()
			onPath(t, dir)
			bootedAt(t, dir)
			old := unitDir
			unitDir = dir
			t.Cleanup(func() { unitDir = old })
			load := "not-found"
			if k.hidden != "" {
				load = "loaded"
			}
			args := fakeTool(t, dir, "systemctl", `case $1 in
show) printf 'LoadState=`+load+`\nUnitFileState=`+k.hidden+`\nActiveState=inactive\n' ;;
is-enabled) echo `+k.hidden+` ;;
cat) [ `+k.hidden+` = static ] || echo '[Install]' ;;
--root=*) wants=${1#--root=}/etc/systemd/system/a.target.wants && mkdir -p $wants && ln -s /x $wants/x.service ;;
esac
`)
			s := k.s
			s.Name = "x"
			if err := s.Normalize(); err != nil {
				t.Fatal(err)
			}
			f, err := os.Create(s.unitPath())
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if k.marked {
				if err := markCreated(f); err != nil {
					t.Fatal(err)
				}
			}
			c := &resource.Ctx{Context: context.Background(), Managed: map[string]bool{s.unitPath(): k.others}, Declared: map[string]any{}}
			if k.forgotten {
				c.Declared["file "+s.unitPath()] = &FileSpec{}
			}
			if err := (unitImpl{}).Delete(c, &s, k.d); err != nil {
				t.Fatal(err)
			}
			var got string
			if _, err := os.Stat(args); err == nil {
				got = regexp.MustCompile(`--root=\S+`).ReplaceAllString(strings.Join(readLines(t, args), ", "), "--root=/")
			}
			if got != k.cmds {
				t.Errorf("systemctl ran with %q, want %q", got, k.cmds)
			}
			if _, err := os.Stat(s.unitPath()); (err == nil) != k.left {
				t.Errorf("unit file: %v", err)
			}
			// Again, it finds nothing left to do, or the same.
			if err := (unitImpl{}).Delete(c, &s, k.d); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestConvergeUnitStarted: a unit that tend starts or restarts has read what its
// triggers hold. One that something else has started may not have.
func TestConvergeUnitStarted(t *testing.T) {
	yes, no := true, false
	for _, k := range []struct {
		name, active string
		running      *bool
		change       *unitChange
		cmd          string
		started      bool
	}{
		{"it runs", "active", &yes, nil, "", false},
		{"it runs, with a new file", "active", &yes, &unitChange{}, "restart", true},
		{"it is stopped", "inactive", &yes, nil, "start", true},
		{"it has failed", "failed", &yes, nil, "start", true},
		{"something else is starting it", "activating", &yes, nil, "start", false},
		{"it is to stop", "active", &no, nil, "stop", false},
		{"running is ignored", "inactive", nil, nil, "", false},
		{"running is ignored, with a new file", "active", nil, &unitChange{}, "restart", true},
	} {
		dir := t.TempDir()
		onPath(t, dir)
		args := fakeTool(t, dir, "systemctl", `[ "$1" != show ] || printf 'LoadState=loaded\nUnitFileState=enabled\nActiveState=`+k.active+`\nType=simple\n'`+"\n")
		c := &resource.Ctx{Context: context.Background()}
		if err := convergeUnit(c, &SystemdServiceSpec{Name: "x.service", Enabled: &yes, Running: k.running}, k.change); err != nil {
			t.Fatal(err)
		}
		var cmds []string
		for _, line := range readLines(t, args) {
			if cmd, _, _ := strings.Cut(line, " "); cmd != "show" {
				cmds = append(cmds, cmd)
			}
		}
		if got := strings.Join(cmds, " "); got != k.cmd || c.Started != k.started {
			t.Errorf("%s: ran %q, started %v, want %q", k.name, got, c.Started, k.cmd)
		}
	}
}

// TestStartSocket: what stops for a socket to start is what systemd refuses to
// start it for, and what runs again is all that stopped with that.
func TestStartSocket(t *testing.T) {
	const running, down = "ActiveState=active\nTriggeredBy=x.socket\n", "ActiveState=inactive\nTriggeredBy=x.socket\n"
	for _, k := range []struct {
		name, unit string
		units      map[string]string // their properties
		before     []string          // the services that the socket started before
		refused    bool              // systemd refuses to start the socket while a service runs
		cmds       string
		stopped    string
	}{
		{name: "a service", unit: "x.service", units: map[string]string{"x.service": running}, cmds: "restart x.service"},
		{name: "a socket whose service is down", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": down}, cmds: "restart x.socket"},
		{name: "one that fails by itself", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": down}, refused: true, cmds: "restart x.socket"},
		{name: "one whose service systemd restarts with it", units: map[string]string{"x.socket": "Triggers=x.service\nRequiredBy=x.service\n", "x.service": running}, cmds: "restart x.socket"},
		{name: "one whose service runs", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": running}, refused: true,
			cmds: "restart x.socket, stop x.service, reset-failed x.socket, start x.socket", stopped: "x.service"},
		{name: "a service that is starting", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": "ActiveState=activating\nType=notify\n"}, refused: true,
			cmds: "restart x.socket, stop x.service, reset-failed x.socket, start x.socket", stopped: "x.service"},
		{name: "a oneshot at work, which the next connection starts", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": "ActiveState=activating\nType=oneshot\n"}, refused: true,
			cmds: "restart x.socket, stop x.service, reset-failed x.socket, start x.socket"},
		{name: "a service with another name", units: map[string]string{"x.socket": "Triggers=y@1.service\nAccept=no\n", "y@1.service": running}, refused: true,
			cmds: "restart x.socket, stop y@1.service, reset-failed x.socket, start x.socket", stopped: "y@1.service"},
		{name: "connections that have a service each", units: map[string]string{"x.socket": "Triggers=x@1.service x@2.service\nAccept=yes\n", "x@1.service": running, "x@2.service": running}, refused: true, cmds: "restart x.socket"},
		{name: "a service that it started before", units: map[string]string{"x.socket": "Triggers=x.service\n", "x.service": down, "y.service": "ActiveState=active\n"}, before: []string{"y.service"}, refused: true,
			cmds: "restart x.socket, stop y.service, reset-failed x.socket, start x.socket", stopped: "y.service"},
		{name: "a service with more sockets, and units that stop with it", units: map[string]string{
			"x.socket":        "Triggers=x.service\nConsistsOf=mine.service\n",
			"x.service":       "ActiveState=active\nTriggeredBy=x.socket x.timer y.socket z.socket\nRequiredBy=a.service\nBoundBy=b.service\nConsistsOf=c.service\n",
			"y.socket":        "ActiveState=active\nTriggers=x.service\n",
			"z.socket":        "ActiveState=inactive\nTriggers=x.service\n",
			"a.service":       "ActiveState=active\nRequiredBy=x.service\n",
			"b.service":       "ActiveState=inactive\nConsistsOf=late.service\n",
			"c.service":       "ActiveState=failed\n",
			"late.service":    "ActiveState=active\n",
			"mine.service":    "ActiveState=active\n",
			"another.service": "ActiveState=active\n",
		}, refused: true, cmds: "restart x.socket, stop y.socket x.service, reset-failed x.socket, start x.socket", stopped: "y.socket mine.service x.service a.service late.service"},
	} {
		t.Run(k.name, func(t *testing.T) {
			dir := t.TempDir()
			onPath(t, dir)
			for unit, props := range k.units {
				if err := os.WriteFile(filepath.Join(dir, unit), []byte(props), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			restarts := "0"
			if k.refused {
				restarts = "1"
			}
			args := fakeTool(t, dir, "systemctl", `case $1 in
show) cat `+dir+`/$2 ;;
restart) exit `+restarts+` ;;
esac
`)
			s := SystemdServiceSpec{Name: "x.socket"}
			if k.unit != "" {
				s.Name = k.unit
			}
			stopped, err := startUnit(&resource.Ctx{Context: t.Context()}, &s, "restart", k.before)
			if failed := k.refused && !strings.Contains(k.cmds, "stop"); (err != nil) != failed {
				t.Fatal(err)
			}
			cmds := slices.DeleteFunc(readLines(t, args), func(cmd string) bool { return strings.HasPrefix(cmd, "show") })
			if got := strings.Join(cmds, ", "); got != k.cmds {
				t.Errorf("systemctl ran with %q, want %q", got, k.cmds)
			}
			if got := strings.Join(stopped, " "); got != k.stopped {
				t.Errorf("stopped %q, want %q", got, k.stopped)
			}
		})
	}
}

// TestNothingToEnable: a plan fails for a unit that is to start at boot and that
// systemctl enable would do nothing for, and so does an apply, before it changes
// anything. What systemd calls the unit is not enough to tell.
func TestNothingToEnable(t *testing.T) {
	real, err := exec.LookPath("systemctl")
	if err != nil {
		t.Skip("no systemctl")
	}
	const none, target = "[Service]\nExecStart=/bin/x\n", "[Install]\nWantedBy=multi-user.target\n"
	const also, self = none + "[Install]\nAlso=y.socket\n", none + "[Install]\nAlias=x.service\n"
	yes, no := true, false
	for _, k := range []struct {
		name     string
		unit     string // x.service
		unitFile string
		enabled  *bool
		state    string            // what systemd calls the unit
		notice   string            // what systemctl prints before that, as an error
		host     string            // its files, as systemctl cat prints them
		dropIns  map[string]string // drop-ins on the host, by their path in its directory of units
		files    map[string]string // what file resources write there
		link     string            // a link there, to x.service
		managed  string            // what another resource has there
		leaving  bool              // that resource leaves the config
		changes  bool              // something that the service depends on changes
		ignored  bool
		plan     bool // the plan goes ahead
		apply    bool // and without unit_file, so does the apply
	}{
		{name: "no section", unitFile: none, state: "disabled"},
		{name: "an empty section", unitFile: none + "[Install]\n"},
		{name: "a section with other units alone", unitFile: also},
		{name: "a target", unitFile: none + target, plan: true},
		{name: "an alias alone", unitFile: none + "[Install]\nAlias=y.service\n", plan: true},
		{name: "an alias of its own name alone", unitFile: self},
		{name: "a section that systemctl refuses", unitFile: none + "[Install]\nWantedBy=a/b\n", plan: true},
		{name: "a section lost by a unit that is enabled", unitFile: none, link: "multi-user.target.wants/x.service", plan: true},
		{name: "a section lost by one that has an alias alone", unitFile: none, link: "y.service"},
		{name: "a link of another unit", unitFile: none, link: "multi-user.target.wants/xx.service"},
		{name: "enabled = false", unitFile: none, enabled: &no, plan: true},
		{name: "enabled is ignored", unitFile: none, ignored: true, plan: true},
		{name: "a drop-in on the host", unitFile: none, dropIns: map[string]string{"x.service.d/a.conf": target}, plan: true},
		{name: "one without a section", unitFile: none, dropIns: map[string]string{"x.service.d/a.conf": none}},
		{name: "one of another unit", unitFile: none, dropIns: map[string]string{"xx.service.d/a.conf": target}},
		{name: "no drop-in", unitFile: none, dropIns: map[string]string{"x.service.d/a.conf.bak": target}},
		{name: "a drop-in of a file resource", unitFile: none, files: map[string]string{"x.service.d/a.conf": target}, plan: true},
		{name: "a file resource's without a section", unitFile: none, files: map[string]string{"x.service.d/a.conf": none}},
		{name: "a drop-in of another resource", unitFile: none, managed: "x.service.d/a.conf", plan: true},
		{name: "the directory of drop-ins alone", unitFile: none, managed: "x.service.d"},
		{name: "a link of another resource", unitFile: none, managed: "multi-user.target.wants/x.service", plan: true},
		{name: "the resource's own file", unitFile: none, managed: "x.service"},

		{name: "a package's unit without a section", state: "static", host: none},
		{name: "one that names other units", state: "indirect", host: also},
		{name: "one that is linked", state: "linked", host: none},
		{name: "a linked one that names other units", state: "linked", host: also},
		{name: "a linked one with a target", state: "linked", host: none + target, plan: true, apply: true},
		{name: "one that is linked until the next boot", state: "linked-runtime", host: none},
		{name: "one with a target that is linked until the next boot", state: "linked-runtime", host: none + target, plan: true, apply: true},
		{name: "one that is enabled until the next boot", state: "enabled-runtime", host: none},
		{name: "one with a target that is enabled until the next boot", state: "enabled-runtime", host: none + target, plan: true, apply: true},
		{name: "one with a target", state: "disabled", host: none + target, plan: true, apply: true},
		{name: "one with an alias of its own name alone", state: "disabled", host: self},
		{name: "one that is enabled", state: "enabled", host: none, plan: true, apply: true},
		{name: "one that is not there yet", state: "not-found", plan: true, apply: true},
		{name: "an init script", state: "disabled", notice: "x.service is not a native service, redirecting to systemd-sysv-install.", host: none, plan: true, apply: true},
		{name: "a unit with an alias made by hand", state: "indirect", host: none + target, plan: true, apply: true},
		{name: "a file resource that adds a section", state: "static", host: none, files: map[string]string{"x.service": none + target}, plan: true},
		{name: "a file resource that adds none", state: "static", host: none, files: map[string]string{"x.service": none}},
		{name: "a drop-in for a package's unit", state: "static", host: none, files: map[string]string{"x.service.d/a.conf": target}, plan: true},

		{name: "a unit that a changing package may give one", state: "static", host: none, changes: true, plan: true},
		{name: "a changing package, for a unit_file", unitFile: none, changes: true},
		{name: "a link of another resource, which stays as it is", state: "linked", host: none, managed: "x.service"},
		{name: "a file that a removal takes off a package's unit", state: "static", host: none, managed: "x.service", leaving: true, plan: true},

		{name: "an instance without a section", unit: "x@1.service", state: "static", host: none},
		{name: "an instance that a package's link starts", unit: "x@1.service", state: "static", host: none + target, plan: true, apply: true},
		{name: "a drop-in for the template", unit: "x@1.service", state: "static", host: none, files: map[string]string{"x@.service.d/a.conf": target}, plan: true},
		{name: "a template of a file resource", unit: "x@1.service", state: "static", host: none, files: map[string]string{"x@.service": none + target}, plan: true},
	} {
		t.Run(k.name, func(t *testing.T) {
			dir := t.TempDir()
			onPath(t, dir)
			old := unitDir
			unitDir = filepath.Join(dir, "units")
			t.Cleanup(func() { unitDir = old })
			for path, text := range k.dropIns {
				path = filepath.Join(unitDir, path)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if k.link != "" {
				path := filepath.Join(unitDir, k.link)
				if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.Symlink("/etc/systemd/system/x.service", path)); err != nil {
					t.Fatal(err)
				}
			}
			host := filepath.Join(dir, "host")
			if err := os.WriteFile(host, []byte(k.host), 0o644); err != nil {
				t.Fatal(err)
			}
			// Without the variable, cat shows what systemd has read: not yet this.
			args := fakeTool(t, dir, "systemctl", `case "$*" in
--root=*) exec `+real+` "$@" ;;
is-enabled*) echo "`+k.notice+`" >&2; echo "`+k.state+`"; case "`+k.state+`" in linked*|disabled) exit 1 ;; esac ;;
cat*) [ "$SYSTEMCTL_INSTALL_CLIENT_SIDE" != 1 ] || cat `+host+` ;;
"show -p UnitPath") echo "UnitPath=`+unitDir+`" ;;
show*) printf 'LoadState=loaded\nUnitFileState=`+k.state+`\nActiveState=inactive\n' ;;
esac
`)
			s := SystemdServiceSpec{Name: "x.service", UnitFile: k.unitFile, Enabled: &yes, Running: &yes}
			if k.unit != "" {
				s.Name = k.unit
			}
			if k.enabled != nil {
				s.Enabled = k.enabled
			}
			managed := filepath.Join(unitDir, k.managed)
			c := &resource.Ctx{Context: t.Context(), Files: map[string][]byte{}, Managed: map[string]bool{managed: true}, Leaving: map[string]bool{managed: k.leaving}, Unsettled: k.changes}
			for path, text := range k.files {
				path = filepath.Join(unitDir, path)
				c.Files[path], c.Managed[path] = []byte(text), true
			}
			if k.ignored {
				c.Ignored = map[string]any{"enabled": true}
			}
			const want = " has nothing to enable: set enabled = false, or give the unit an [Install] section with a WantedBy="
			if _, err := (unitImpl{}).Preview(c, &s); (err == nil) != k.plan || err != nil && err.Error() != s.Name+want {
				t.Errorf("plan: %v", err)
			}

			if k.unitFile != "" {
				return // systemd says what the unit is once its file is there
			}
			if err := os.RemoveAll(args); err != nil {
				t.Fatal(err)
			}
			if err := convergeUnit(c, &s, nil); (err == nil) != k.apply || err != nil && err.Error() != s.Name+want {
				t.Errorf("apply: %v", err)
			}
			started := slices.Contains(readLines(t, args), "start "+s.Name)
			if touched := started || slices.Contains(readLines(t, args), "enable "+s.Name); touched != k.apply {
				t.Errorf("systemctl ran with %q", readLines(t, args))
			}
		})
	}
}

// TestShowReloaded: systemd reads its unit files again before a unit is changed
// when it did not read them all, also when it says that it did.
func TestShowReloaded(t *testing.T) {
	const unit = "web-app@1.service"
	for _, k := range []struct {
		name   string
		files  []string // drop-ins on disk
		read   []string // those that systemd read
		need   string   // its NeedDaemonReload
		names  string
		reload bool
	}{
		{name: "no drop-in"},
		{name: "systemd says so", need: "yes", reload: true},
		{name: "read", files: []string{"etc/" + unit + ".d/a.conf"}, read: []string{"etc/" + unit + ".d/a.conf"}},
		{name: "not read", files: []string{"etc/" + unit + ".d/a.conf"}, reload: true},
		{name: "one of two not read", files: []string{"etc/" + unit + ".d/a.conf", "run/" + unit + ".d/b.conf"}, read: []string{"etc/" + unit + ".d/a.conf"}, reload: true},
		{name: "the template's", files: []string{"etc/web-app@.service.d/a.conf"}, reload: true},
		{name: "a prefix's", files: []string{"etc/web-.service.d/a.conf"}, reload: true},
		{name: "all services'", files: []string{"etc/service.d/a.conf"}, reload: true},
		{name: "an alias's", files: []string{"etc/a\\x2db.service.d/a.conf"}, names: unit + ` "a\\x2db.service"`, reload: true},
		{name: "another unit's", files: []string{"etc/web-app@2.service.d/a.conf", "etc/web.service.d/a.conf", "etc/socket.d/a.conf"}},
		{name: "hidden by one that was read", files: []string{"etc/" + unit + ".d/a.conf", "run/" + unit + ".d/a.conf"}, read: []string{"etc/" + unit + ".d/a.conf"}},
		{name: "hides one that was read", files: []string{"etc/" + unit + ".d/a.conf", "run/" + unit + ".d/a.conf"}, read: []string{"run/" + unit + ".d/a.conf"}, reload: true},
		{name: "not a drop-in", files: []string{"etc/" + unit + ".d/a.conf.bak", "etc/" + unit + ".d/.a.conf"}},
	} {
		t.Run(k.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			onPath(t, dir)
			for _, file := range k.files {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, file), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(filepath.Join(dir, "etc"), filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
			var read []string
			for _, file := range k.read {
				read = append(read, filepath.Join(dir, file))
			}
			props := filepath.Join(dir, "props")
			if err := os.WriteFile(props, []byte("Names="+k.names+"\nDropInPaths="+strings.Join(read, " ")+"\nNeedDaemonReload="+k.need+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			args := fakeTool(t, dir, "systemctl", `case "$*" in
"show -p UnitPath") echo "UnitPath=`+dir+`/link `+dir+`/etc `+dir+`/run `+dir+`/missing" ;;
show*) cat `+props+` ;;
esac
`)
			c := &resource.Ctx{Context: context.Background()}
			if _, err := showReloaded(c, &SystemdServiceSpec{Name: unit}); err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(readLines(t, args), "daemon-reload"); got != k.reload {
				t.Errorf("reloaded: %v, want %v", got, k.reload)
			}
		})
	}
}

func TestDropInNames(t *testing.T) {
	for unit, want := range map[string]string{
		"web.service":       "web.service",
		"a-b-c.timer":       "a-b-c.timer a-b-.timer a-.timer",
		"a-b@c-1.2.service": "a-b@c-1.2.service a-b@.service a-.service a-@c-1.2.service a-@.service",
		"a--.service":       "a--.service a-.service",
		"-.mount":           "-.mount",
	} {
		if got := strings.Join(dropInNames(unit), " "); got != want {
			t.Errorf("%s: %s, want %s", unit, got, want)
		}
	}
}

// TestCompareInstall: a unit is enabled again only for a section that enables
// something else, and that names a target or an alias at all.
func TestCompareInstall(t *testing.T) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("no systemctl")
	}
	const unit = "[Unit]\nWants=x\n[Service]\nExecStart=/bin/x\n"
	for _, tc := range []struct {
		name, old, new string
		relink         bool
	}{
		{"other sections", "[Install]\nWantedBy=a.target\n" + unit, "[Service]\nExecStart=/bin/y\n[Install]\nWantedBy=a.target", false},
		{"comments, blanks and order", unit + "[Install]\n# why\nWantedBy=a.target b.target\nAlias=y.service\n", "[Install]\n\n; x\n Alias = y.service\nWantedBy=b.target\nWantedBy=a.target\n", false},
		{"a continued line", "[Install]\nWantedBy=a.target \\\n  b.target\n", "[Install]\nWantedBy=a.target b.target\n", false},
		{"an empty value", "[Install]\nWantedBy=a.target\nWantedBy=\nWantedBy=b.target\n", "[Install]\nWantedBy=b.target\n", false},
		{"another target", "[Install]\nWantedBy=a.target\n", "[Install]\nWantedBy=b.target\n", true},
		{"another key", "[Install]\nWantedBy=a.target\n", "[Install]\nRequiredBy=a.target\n", true},
		{"one more unit", "[Install]\nWantedBy=a.target\n", "[Install]\nWantedBy=a.target\nAlso=x.socket\n", true},
		{"a specifier", "[Install]\nWantedBy=%p.target\n", "[Install]\nWantedBy=x.target\n", false},
		{"the first section", unit, "[Install]\nWantedBy=a.target\n", true},
		{"an alias of its own name", "[Install]\nWantedBy=a.target\n", "[Install]\nWantedBy=a.target\nAlias=x.service\n", false},
		{"commented out", "[Install]\nWantedBy=a.target\n", "[Install]\n#WantedBy=a.target\n", false},
		{"no section", "[Install]\nWantedBy=a.target\n", unit, false},
		{"other units alone", "[Install]\nWantedBy=a.target\n", "[Install]\nAlso=x.socket\n", false},
	} {
		c := &resource.Ctx{Context: t.Context()}
		var ch unitChange
		if err := ch.compareInstall(c, "x.service", []byte(tc.old), []byte(tc.new)); err != nil || ch.relink != tc.relink {
			t.Errorf("%s: relink is %v (%v)", tc.name, ch.relink, err)
		}
	}

	t.Setenv("TMPDIR", "/nonexistent")
	c := &resource.Ctx{Context: t.Context()}
	if err := new(unitChange).compareInstall(c, "x.service", []byte("[Install]\nWantedBy=a.target\n"), []byte("[Install]\nWantedBy=b.target\n")); err == nil {
		t.Error("no error without a temporary directory")
	}
}

// TestSaveUnitFile: what was at a unit's path goes back over the file tend
// wrote there: a file with its mode and tend's mark, a link, or nothing.
func TestSaveUnitFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.service")
	needXattr(t, filepath.Dir(path), "x")
	overwritten := func(before func()) {
		t.Helper()
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		before()
		putBack, err := saveUnitFile(path)
		if err != nil {
			t.Fatal(err)
		}
		m := meta{Mode: "0644"}
		if fi, err := os.Stat(filepath.Dir(path)); err == nil {
			m.Owner, m.Group = statMeta(fi).Owner, statMeta(fi).Group
		}
		if err := writeFile(path, []byte("new"), m, nil, ""); err != nil {
			t.Fatal(err)
		}
		if err := putBack(); err != nil {
			t.Fatal(err)
		}
	}

	overwritten(func() {})
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("nothing there: %v", err)
	}
	overwritten(func() {
		if err := os.Symlink("/dev/null", path); err != nil {
			t.Fatal(err)
		}
	})
	if got, err := os.Readlink(path); got != "/dev/null" {
		t.Fatalf("link: %q %v", got, err)
	}
	overwritten(func() {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString("old"); err != nil {
			t.Fatal(err)
		}
		if err := markCreated(f); err != nil {
			t.Fatal(err)
		}
	})
	b, err := os.ReadFile(path)
	fi, _ := os.Stat(path)
	if marked, _ := createdByTend(path); err != nil || string(b) != "old" || fi.Mode().Perm() != 0o600 || !marked {
		t.Fatalf("file: %q %v, marked %v, %v", b, fi.Mode(), marked, err)
	}
}

func TestStopRunning(t *testing.T) {
	c := &resource.Ctx{Context: context.Background()}
	// The fake systemctl answers is-active from a file, as the unit's state.
	setup := func(t *testing.T, active bool, stop string) (args string) {
		dir := t.TempDir()
		onPath(t, dir)
		state := filepath.Join(dir, "active")
		if active {
			if err := os.WriteFile(state, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return fakeTool(t, dir, "systemctl", `case "$1" in is-active) test -e `+state+`;; stop) `+stop+`;; esac
`)
	}

	t.Run("a running unit is stopped", func(t *testing.T) {
		args := setup(t, true, "true")
		if err := stopRunning(c, "systemd-localed.service"); err != nil {
			t.Fatal(err)
		}
		want := []string{"is-active --quiet systemd-localed.service", "stop systemd-localed.service"}
		if got := readLines(t, args); !reflect.DeepEqual(got, want) {
			t.Fatalf("systemctl ran with %q", got)
		}
	})

	t.Run("an inactive unit is left alone", func(t *testing.T) {
		args := setup(t, false, "exit 1")
		if err := stopRunning(c, "systemd-localed.service"); err != nil {
			t.Fatal(err)
		}
		want := []string{"is-active --quiet systemd-localed.service"}
		if got := readLines(t, args); !reflect.DeepEqual(got, want) {
			t.Fatalf("systemctl ran with %q", got)
		}
	})

	t.Run("a failed stop is an error", func(t *testing.T) {
		setup(t, true, "echo 'Failed to stop systemd-localed.service: Access denied' >&2; exit 1")
		err := stopRunning(c, "systemd-localed.service")
		if err == nil || !strings.Contains(err.Error(), "Access denied") {
			t.Fatalf("err = %v", err)
		}
	})
}

// What tend 0.3.0 wrote in a host's state can still be read, as its removal does.
func TestSpecsOfTend030(t *testing.T) {
	for raw, typ := range map[string]*resource.Type{
		`{"name":"nginx.service","enabled":true,"running":true,"trigger_action":"restart"}`:                          SystemdService,
		`{"name":"nginx.service","unit_file":"[Service]\n","enabled":true,"running":true,"trigger_action":"reload"}`: SystemdService,
		`{"name":"worker","command":"sleep 1","running":true,"trigger_signal":"HUP"}`:                                SupervisorProgram,
	} {
		spec, err := typ.Decode([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if want := typ == SystemdService && !strings.Contains(raw, "unit_file"); typ.IsSetting(&resource.Ctx{}, spec) != want {
			t.Errorf("%s: a setting: %v", raw, !want)
		}
	}
}
