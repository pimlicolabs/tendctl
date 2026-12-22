package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// SupervisorProgramSpec is a program Supervisor runs.
type SupervisorProgramSpec struct {
	Name        string            `hcl:"name" json:"name" doc:"Program name, as supervisorctl shows it: up to 200 letters, digits, \".\", \"_\" and \"-\". It names the file."`
	Command     string            `hcl:"command" json:"command" doc:"The command line, in supervisor's syntax: expansions such as %(program_name)s work and %% is a literal %. supervisor splits it like a shell but runs no shell: use sh -c for pipes and variables."`
	Environment map[string]string `hcl:"environment,optional" json:"environment,omitempty" doc:"Environment variables of the program. Values are literal: tend quotes them and escapes %."`
	Settings    map[string]string `hcl:"settings,optional" json:"settings,omitempty" doc:"Other [program:x] settings, in supervisor's syntax, such as { user = \"app\", directory = \"/srv/app\", numprocs = 2, process_name = \"%(program_name)s_%(process_num)02d\" }. A user, and a log file's directory, must exist before supervisord reads the file: reference their resources."`
	Running     *bool             `hcl:"running,optional" json:"running,omitempty" doc:"Keep it running, and start it when supervisord starts (autostart). Default true."`
	// TriggerSignal is not observed: it says what a trigger does.
	TriggerSignal string `hcl:"trigger_signal,optional" json:"trigger_signal,omitempty" doc:"What a change to a resource in triggers does while it runs: send this signal, such as \"HUP\", instead of restarting it. Processes the same apply started or restarted get neither."`
	// Sensitive is not observed: it only hides the file in plans.
	Sensitive bool `hcl:"sensitive,optional" json:"sensitive,omitempty" doc:"Hide the program's file in plans: a change to it, by this or another resource, shows as sensitive, without a diff, also in the plan that turns sensitive off; plans show only the file's SHA-256. Set it when environment or settings hold secrets, and pass strong secrets through a variable or env(): a weak one can be guessed from its SHA-256."`
}

var (
	// supervisorName is a program name supervisorctl can address: no
	// " :/" (supervisor's own rule), no "[]" (the section header), no
	// leading "." (include globs skip dotfiles), ASCII (status fails on
	// other names with an expat error).
	supervisorName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	// envName is an environment variable's name.
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// supervisorNameMax is the longest program name: a file name holds 255
// bytes, and the longest made from the name are supervisor's log files
// (<name>-stdout---supervisor-XXXXXXXX.log, 33 more) and tend's temporary
// copies of the program's file and its backup (up to 44 more).
const supervisorNameMax = 200

// supervisorSettings are the [program:x] keys settings takes: those of
// supervisor 4.2 and 4.3 but command, environment and autostart, which
// have attributes.
var supervisorSettings = []string{
	"priority", "autorestart", "startsecs", "startretries", "stopsignal", "stopwaitsecs",
	"stopasgroup", "killasgroup", "exitcodes", "redirect_stderr", "numprocs", "numprocs_start",
	"stdout_capture_maxbytes", "stdout_events_enabled", "stderr_capture_maxbytes", "stderr_events_enabled",
	"serverurl", "user", "umask", "process_name", "directory",
	"stdout_logfile", "stdout_logfile_backups", "stdout_logfile_maxbytes", "stdout_syslog",
	"stderr_logfile", "stderr_logfile_backups", "stderr_logfile_maxbytes", "stderr_syslog",
}

// supervisorSignals are the signals supervisorctl signal takes by name.
var supervisorSignals = []string{"HUP", "INT", "QUIT", "KILL", "USR1", "USR2", "ALRM", "TERM", "CONT", "STOP", "TSTP", "TTIN", "TTOU", "WINCH"}

func (s *SupervisorProgramSpec) Normalize() error {
	if !supervisorName.MatchString(s.Name) {
		return fmt.Errorf(`name %q must be a program name of letters, digits, ".", "_" and "-", such as "worker"`, s.Name)
	}
	if s.Name == "all" {
		return errors.New(`name "all" means every program to supervisorctl: choose another`)
	}
	if len(s.Name) > supervisorNameMax {
		return fmt.Errorf("name is %d characters long: at most %d fit in the names of the files made from it, such as its log files", len(s.Name), supervisorNameMax)
	}
	s.Command = strings.TrimSpace(s.Command)
	if s.Command == "" {
		return errors.New("command must not be empty")
	}
	if err := checkSupervisorValue("command", s.Command); err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(s.Environment)) {
		if !envName.MatchString(k) {
			return fmt.Errorf("environment %q must be a variable name of letters, digits and \"_\", such as \"APP_ENV\"", k)
		}
		if err := checkEnvironmentValue(s.Environment[k]); err != nil {
			return fmt.Errorf("environment %s: supervisor cannot represent %s", k, err)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(s.Settings)) {
		switch {
		case k == "command" || k == "environment":
			return fmt.Errorf("settings: set %s with its own attribute", k)
		case k == "autostart":
			return errors.New("settings: autostart follows running")
		case !slices.Contains(supervisorSettings, k):
			return fmt.Errorf("settings: %q is not a [program:x] setting", k)
		}
		v := strings.TrimSpace(s.Settings[k])
		if v == "" {
			return fmt.Errorf("settings %s is empty: leave it out for supervisor's default", k)
		}
		if err := checkSupervisorValue("settings "+k, v); err != nil {
			return err
		}
		// Below 1, supervisord loads a group without processes, which never
		// runs. Another value, such as an expansion, is supervisord's to
		// judge.
		if n, err := strconv.Atoi(v); k == "numprocs" && err == nil && n < 1 {
			return errors.New("settings numprocs must be 1 or more")
		}
		s.Settings[k] = v
	}
	if s.Running == nil {
		t := true
		s.Running = &t
	}
	if s.TriggerSignal != "" {
		sig := strings.TrimPrefix(strings.ToUpper(s.TriggerSignal), "SIG")
		if !slices.Contains(supervisorSignals, sig) {
			return fmt.Errorf("trigger_signal %q must be a signal name, such as \"HUP\"", s.TriggerSignal)
		}
		s.TriggerSignal = sig
	}
	return nil
}

// checkSupervisorValue checks a value written as is: one line, which
// supervisor's parser reads whole and expands with %.
func checkSupervisorValue(attr, v string) error {
	if strings.ContainsFunc(v, func(r rune) bool { return r != '\t' && unicode.IsControl(r) }) {
		return fmt.Errorf("%s must be one line", attr)
	}
	if inlineComment(v) {
		return fmt.Errorf(`%s: supervisor reads " ;" and " #" as a comment; use a script`, attr)
	}
	for i := 0; i < len(v); i++ {
		if v[i] != '%' {
			continue
		}
		if i+1 == len(v) || (v[i+1] != '%' && v[i+1] != '(') {
			return fmt.Errorf("%s: write %%%% for a literal %%; %% starts an expansion such as %%(program_name)s", attr)
		}
		if v[i+1] == '%' {
			i++
		}
	}
	return nil
}

// inlineComment reports whether supervisor's parser would cut v, written
// after "key=", at an inline comment.
func inlineComment(v string) bool { return commentStart(v, 1) >= 0 }

// commentStart is where an inline comment starts in a line of supervisor's
// ini syntax (Python's configparser, inline_comment_prefixes ";" and "#"):
// the first ";" or "#" at from or after that is at the line's start or
// after whitespace; -1 when there is none.
func commentStart(line string, from int) int {
	for i, r := range line {
		if i < from || (r != ';' && r != '#') {
			continue
		}
		if i == 0 {
			return 0
		}
		if prev, _ := utf8.DecodeLastRuneInString(line[:i]); unicode.IsSpace(prev) {
			return i
		}
	}
	return -1
}

// checkEnvironmentValue checks that a value survives supervisor's
// environment parser once quoted: it keeps no escapes and strips quotes at
// both ends of each value. The error completes "supervisor cannot
// represent".
func checkEnvironmentValue(v string) error {
	switch {
	case strings.ContainsFunc(v, func(r rune) bool { return r != '\t' && unicode.IsControl(r) }):
		return errors.New("a value of more than one line")
	case inlineComment(v):
		return errors.New(`" ;" or " #" in a value: they start a comment`)
	case strings.Contains(v, `"`) && strings.Contains(v, `'`):
		return errors.New(`a value with both " and '`)
	case strings.HasPrefix(v, `"`), strings.HasPrefix(v, `'`), strings.HasSuffix(v, `"`), strings.HasSuffix(v, `'`):
		return errors.New("a value that starts or ends with a quote: it strips them")
	}
	return nil
}

// render is the program's file: the header, command and autostart, then
// environment and the settings, sorted.
func (s *SupervisorProgramSpec) render() []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "[program:%s]\ncommand=%s\nautostart=%t\n", s.Name, s.Command, *s.Running)
	lines := maps.Clone(s.Settings)
	if len(s.Environment) > 0 {
		if lines == nil {
			lines = map[string]string{}
		}
		var env []string
		for _, k := range slices.Sorted(maps.Keys(s.Environment)) {
			env = append(env, k+"="+quoteEnvironment(s.Environment[k]))
		}
		lines["environment"] = strings.Join(env, ",")
	}
	for _, k := range slices.Sorted(maps.Keys(lines)) {
		fmt.Fprintf(&b, "%s=%s\n", k, lines[k])
	}
	return []byte(b.String())
}

// quoteEnvironment quotes an environment value for supervisor: % doubled,
// in double quotes, or single quotes when it holds a double quote.
func quoteEnvironment(v string) string {
	v = strings.ReplaceAll(v, "%", "%%")
	if strings.Contains(v, `"`) {
		return "'" + v + "'"
	}
	return `"` + v + `"`
}

type supervisorObserved struct {
	// ConfigSHA256 is sha256Hex of the program's file, "" for a dangling
	// symlink.
	ConfigSHA256 string `json:"config_sha256"`
	// Running is whether every process of the program is up, when the spec
	// keeps it running, or any, when it does not.
	Running bool `json:"running"`
}

type supervisorData struct {
	// Backup is where what was at the program's path (a file or a symlink)
	// went: moveToBackup with the path as key.
	Backup string `json:"backup,omitempty"`
	// Running is whether an adopted program had a process up.
	Running bool `json:"running,omitempty"`
}

type supervisorProgramImpl struct{}

// SupervisorProgram manages a program Supervisor runs.
var SupervisorProgram = resource.Define[SupervisorProgramSpec, supervisorObserved, supervisorData]("supervisor_program",
	"A program run by Supervisor: its [program:<name>] file, /etc/supervisor/conf.d/<name>.conf on the Debian family or /etc/supervisord.d/<name>.ini on the RHEL family, loaded with supervisorctl update, and whether it runs. supervisor must be installed and supervisord running first: a systemd_service in depends_on. A file supervisord rejects is never left in place. Removing a program tend created stops and unloads it and deletes its file; removing an adopted one restores its file and whether it ran: one that did not run is left unloaded when its file would start it (autostart), until supervisord's next start or update.",
	false, supervisorProgramImpl{})

func (supervisorProgramImpl) ID(s *SupervisorProgramSpec) string { return s.Name }

// supervisorLayout is where a family's supervisor keeps its files.
type supervisorLayout struct {
	// Conf is supervisord's main configuration file.
	Conf string
	// Dir and Ext make a program's file: <Dir>/<name><Ext>.
	Dir, Ext string
}

// layoutFor is the layout of the family's supervisor package.
func layoutFor(family string) (supervisorLayout, error) {
	switch family {
	case "debian":
		return supervisorLayout{Conf: "/etc/supervisor/supervisord.conf", Dir: "/etc/supervisor/conf.d", Ext: ".conf"}, nil
	case "rhel":
		return supervisorLayout{Conf: "/etc/supervisord.conf", Dir: "/etc/supervisord.d", Ext: ".ini"}, nil
	}
	return supervisorLayout{}, errors.New("supervisor_program supports the Debian and RHEL families")
}

// supervisorPaths is the layout of this host's family.
func supervisorPaths() (supervisorLayout, error) {
	o, err := facts.ReadOS()
	if err != nil {
		return supervisorLayout{}, err
	}
	return layoutFor(o.Family)
}

// program is the path of the program's file.
func (l supervisorLayout) program(name string) string {
	return filepath.Join(l.Dir, name+l.Ext)
}

// ManagedPaths keeps the program's file from a purging directory.
func (supervisorProgramImpl) ManagedPaths(c *resource.Ctx, s *SupervisorProgramSpec) ([]string, error) {
	l, err := supervisorPaths()
	if err != nil {
		return nil, err
	}
	return []string{l.program(s.Name)}, nil
}

// SecretPaths: a sensitive program's file stays out of every plan, also of
// another resource's diff of it.
func (supervisorProgramImpl) SecretPaths(c *resource.Ctx, s *SupervisorProgramSpec) []string {
	l, err := supervisorPaths()
	if !s.Sensitive || err != nil {
		return nil
	}
	return followLinks(l.program(s.Name))
}

func (supervisorProgramImpl) Read(c *resource.Ctx, s *SupervisorProgramSpec) (supervisorObserved, bool, error) {
	var o supervisorObserved
	l, err := supervisorPaths()
	if err != nil {
		return o, false, err
	}
	// Absent while its file is: nothing else runs, so a plan works before
	// supervisor is installed.
	path := l.program(s.Name)
	if fi, err := lstat(path); err != nil || fi == nil {
		return o, false, err
	}
	content, err := readProgram(path)
	if err != nil {
		return o, false, err
	}
	if content != nil {
		o.ConfigSHA256 = sha256Hex(content)
	}
	st, err := l.status(c, s.Name)
	if err != nil {
		return o, false, err
	}
	o.Running = programRunning(st.Procs, *s.Running)
	return o, true, nil
}

// readProgram reads the file at path, through a symlink: nil when nothing
// is there, as at the end of a dangling symlink.
func readProgram(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

func (supervisorProgramImpl) Desired(c *resource.Ctx, s *SupervisorProgramSpec) (supervisorObserved, error) {
	return supervisorObserved{ConfigSHA256: sha256Hex(s.render()), Running: *s.Running}, nil
}

func (supervisorProgramImpl) Preview(c *resource.Ctx, s *SupervisorProgramSpec) (resource.Preview, error) {
	l, err := supervisorPaths()
	if err != nil {
		return resource.Preview{}, err
	}
	path := l.program(s.Name)
	current, err := readProgram(path)
	if err != nil {
		return resource.Preview{}, err
	}
	return textPreview(path, current, s.render(), s.Sensitive || hidden(c, path)), nil
}

func (supervisorProgramImpl) Create(c *resource.Ctx, s *SupervisorProgramSpec, existing *supervisorObserved) (supervisorData, error) {
	var d supervisorData
	l, err := supervisorPaths()
	if err != nil {
		return d, err
	}
	if err := l.guard(s.Name); err != nil {
		return d, err
	}
	st, err := l.reachable(c, s.Name)
	if err != nil {
		return d, err
	}
	path := l.program(s.Name)
	own := state.Owned
	putBack := func() error { return removeFile(path) }
	if existing != nil {
		own = state.Adopted
		d.Running = upCount(st.Procs) > 0
		if d.Backup, err = moveToBackup(c, path, path); err != nil {
			return d, err
		}
		putBack = func() error { return restoreBackup(d.Backup, path) }
	}
	reloaded, err := l.apply(c, s, putBack)
	if err != nil {
		return d, err
	}
	if err := l.converge(c, s, reloaded); err != nil {
		// A failed Create leaves nothing: undo it as its removal would.
		if uerr := (supervisorProgramImpl{}).Delete(c, s, own, d); uerr != nil {
			return d, fmt.Errorf("%w; and undoing it: %w", err, uerr)
		}
		return d, err
	}
	return d, nil
}

func (supervisorProgramImpl) Update(c *resource.Ctx, s *SupervisorProgramSpec, cur supervisorObserved, _ supervisorData) error {
	l, err := supervisorPaths()
	if err != nil {
		return err
	}
	if err := l.guard(s.Name); err != nil {
		return err
	}
	st, err := l.reachable(c, s.Name)
	if err != nil {
		return err
	}
	path := l.program(s.Name)
	reloaded := false
	switch {
	case cur.ConfigSHA256 != sha256Hex(s.render()):
		prev, err := readProgram(path)
		if err != nil {
			return err
		}
		putBack := func() error {
			if prev == nil {
				return removeFile(path)
			}
			return writeFile(path, prev, supervisorFileMeta, nil, "")
		}
		if reloaded, err = l.apply(c, s, putBack); err != nil {
			return err
		}
	case len(st.Procs) == 0:
		// A group removed by hand: load it again. A loaded one needs no
		// reread, which another file supervisord rejects would fail.
		out, err := l.ctl(c, "update", s.Name)
		if err != nil {
			return updateError(s.Name, out, err)
		}
		reloaded = loadedAnew(s.Name, out)
	}
	return l.converge(c, s, reloaded)
}

// Trigger restarts the program's processes, or sends them trigger_signal,
// except those tend started in this run (an Update that changes the file
// restarts them all): they started with what the triggers' resources hold
// now, and a signal could reach one before it handles the signal.
func (supervisorProgramImpl) Trigger(c *resource.Ctx, s *SupervisorProgramSpec) error {
	if !*s.Running {
		return nil
	}
	l, err := supervisorPaths()
	if err != nil {
		return err
	}
	st, err := l.status(c, s.Name)
	if err != nil {
		return err
	}
	targets := []string{s.Name + ":*"}
	if slices.ContainsFunc(st.Procs, func(p supervisorProc) bool { return startedInRun(c, s.Name, p.Name) }) {
		targets = nil
		for _, p := range st.Procs {
			if isUp(p.State) && !startedInRun(c, s.Name, p.Name) {
				targets = append(targets, s.Name+":"+p.Name)
			}
		}
		if len(targets) == 0 {
			return nil
		}
	}
	if s.TriggerSignal != "" {
		_, err = l.ctl(c, append([]string{"signal", s.TriggerSignal}, targets...)...)
	} else {
		_, err = l.ctl(c, append([]string{"restart"}, targets...)...)
	}
	return err
}

// errStartedInRun marks, in the run's c.Once, a process tend started in
// this run.
var errStartedInRun = errors.New("started in this run")

// startedKey is the c.Once key that marks the process proc of the program
// name as started in this run.
func startedKey(name, proc string) string {
	return "supervisor_program started " + name + ":" + proc
}

// markStarted notes that tend started the process in this run.
func markStarted(c *resource.Ctx, name, proc string) {
	_ = c.Once(startedKey(name, proc), func() error { return errStartedInRun })
}

// startedInRun reports whether tend started the process in this run.
func startedInRun(c *resource.Ctx, name, proc string) bool {
	return errors.Is(c.Once(startedKey(name, proc), func() error { return nil }), errStartedInRun)
}

// Delete works on the file, and tells supervisord only when it answers:
// with supervisord stopped or supervisor removed, the file is gone, so its
// next start does not load the program.
func (supervisorProgramImpl) Delete(c *resource.Ctx, s *SupervisorProgramSpec, own state.Ownership, d supervisorData) error {
	l, err := supervisorPaths()
	if err != nil {
		return err
	}
	path := l.program(s.Name)
	adopted := own == state.Adopted && d.Backup != ""
	if adopted {
		// A backup that is gone was put back by an earlier run, which
		// failed after: the file is left alone.
		if err := restoreBackup(d.Backup, path); err != nil {
			return err
		}
	} else if err := removeFile(path); err != nil {
		return err
	}
	st, ok, err := l.answers(c, s.Name)
	if err != nil || !ok {
		return err
	}
	if adopted && (d.Running || keepsStopped(path, s.Name)) {
		return l.reload(c, s.Name, d.Running)
	}
	// Otherwise the program is unloaded: stop and remove need no reread,
	// which another file supervisord rejects would fail, and a restored
	// file that would start the program stays unloaded, so its command
	// does not run.
	if len(st.Procs) == 0 {
		return nil
	}
	for _, args := range [][]string{{"stop", s.Name + ":*"}, {"remove", s.Name}} {
		if _, err := l.ctl(c, args...); err != nil {
			return err
		}
	}
	return nil
}

// reload has supervisord load an adopted program's restored file, then
// starts or stops its processes as they were. A restored file that defines
// no program of the name leaves no group, and nothing to start or stop.
func (l supervisorLayout) reload(c *resource.Ctx, name string, running bool) error {
	if out, err := l.ctl(c, "update", name); err != nil {
		if noSuchGroup(out, name) {
			return nil
		}
		return updateError(name, out, err)
	}
	verb := "stop"
	if running {
		verb = "start"
	}
	if out, err := l.ctl(c, verb, name+":*"); err != nil && !noSuchGroup(out, name) {
		return err
	}
	return nil
}

// keepsStopped reports whether the file at path, read through a symlink,
// defines the program with autostart off: supervisord loads it stopped.
func keepsStopped(path, name string) bool {
	content, err := readProgram(path)
	if err != nil {
		return false
	}
	for _, sec := range parseINI(content) {
		if definesProgram(sec.Name, name) {
			// supervisor's booleans, case-insensitive; an expansion is
			// unknown here, and counts as autostart.
			return slices.Contains([]string{"false", "no", "off", "0"}, strings.ToLower(sec.Values["autostart"]))
		}
	}
	return false
}

// supervisorFileMeta is a program file's ownership and mode: root's alone,
// since its environment may hold secrets.
var supervisorFileMeta = meta{Mode: "0600", Owner: "root", Group: "root"}

// ctl runs supervisorctl with the main configuration: without -c it reads
// a supervisord.conf in the working directory first.
func (l supervisorLayout) ctl(c *resource.Ctx, args ...string) (string, error) {
	return c.Exec("supervisorctl", append([]string{"-c", l.Conf}, args...)...)
}

// groupStatus is what supervisorctl status tells of a program's group.
type groupStatus struct {
	// Procs are its processes; none when supervisord has not loaded the
	// group, or does not answer.
	Procs []supervisorProc
	// Missing is set when supervisorctl is not installed, Down when
	// supervisord does not answer.
	Missing, Down bool
}

// supervisorProc is a process of a program's group: its name, the part
// after "<group>:" (the group's own name for a single process), and its
// state.
type supervisorProc struct{ Name, State string }

// status asks supervisord for the states of the program's processes.
func (l supervisorLayout) status(c *resource.Ctx, name string) (groupStatus, error) {
	out, err := l.ctl(c, "status", name+":*")
	if resource.CommandMissing(err) {
		return groupStatus{Missing: true}, nil
	}
	code := 0
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		code = ee.ExitCode()
	} else if err != nil {
		return groupStatus{}, err
	}
	st, ok := parseStatus(name, out, code)
	if !ok {
		return st, err
	}
	return st, nil
}

// parseStatus reads the output and exit code of supervisorctl status
// <name>:*. ok is false for an output it does not know, a failure.
func parseStatus(name, out string, code int) (st groupStatus, ok bool) {
	text := strings.TrimSpace(out)
	switch {
	case strings.HasPrefix(text, "unix://"), strings.HasPrefix(text, "http://"):
		// "no such file", "refused connection": supervisord is not there.
		return groupStatus{Down: true}, true
	case strings.Contains(text, "'SHUTDOWN_STATE'"), strings.Contains(text, "<class 'ConnectionResetError'>"):
		// supervisord is shutting down, or went while asked.
		return groupStatus{Down: true}, true
	case code == 0, code == 3: // 3: not every process is running
		for line := range strings.Lines(text) {
			// Long names push the state right: fields, not columns.
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			if f[0] == name {
				st.Procs = append(st.Procs, supervisorProc{Name: name, State: f[1]})
			} else if proc, ok := strings.CutPrefix(f[0], name+":"); ok && proc != "" {
				st.Procs = append(st.Procs, supervisorProc{Name: proc, State: f[1]})
			}
		}
		return st, true
	case code == 4 && noSuchGroup(text, name):
		return groupStatus{}, true
	}
	return groupStatus{}, false
}

// noSuchGroup reports whether supervisorctl's output says supervisord has
// no group of the name: status, start and stop of <name>:* print
// "<name>: ERROR (no such group)", update "ERROR: no such group: <name>".
func noSuchGroup(out, name string) bool {
	out = strings.TrimSpace(out)
	return out == name+": ERROR (no such group)" || out == "ERROR: no such group: "+name
}

// supervisorUp are supervisor's RUNNING_STATES: a process starting, or
// waiting to retry a start, counts as up.
var supervisorUp = []string{"RUNNING", "STARTING", "BACKOFF"}

// isUp reports whether a process in the state is up.
func isUp(state string) bool { return slices.Contains(supervisorUp, state) }

// upCount counts the processes that are up.
func upCount(procs []supervisorProc) int {
	n := 0
	for _, p := range procs {
		if isUp(p.State) {
			n++
		}
	}
	return n
}

// programRunning is the observed running: every process up, and at least
// one, when the spec keeps it running; any up when it does not. A program
// with only some processes up then differs from both.
func programRunning(procs []supervisorProc, want bool) bool {
	up := upCount(procs)
	if want {
		return up > 0 && up == len(procs)
	}
	return up > 0
}

var (
	errSupervisorMissing = errors.New("supervisor is not installed: install it first, with an apt_package or dnf_package in depends_on")
	errSupervisordDown   = errors.New(`supervisord is not running: add systemd_service "supervisor" (Debian family) or "supervisord" (RHEL family) to depends_on`)
)

// supervisordWait is how long reachable waits for supervisord to answer:
// a service the same apply starts, such as Debian's (Type=simple), opens
// its socket a moment after systemctl start returns.
var supervisordWait = 10 * time.Second

// reachable asks supervisord for the program's status, and fails with a
// hint when supervisor is missing or supervisord does not answer.
func (l supervisorLayout) reachable(c *resource.Ctx, name string) (groupStatus, error) {
	deadline := time.Now().Add(supervisordWait)
	for logged := false; ; logged = true {
		st, err := l.status(c, name)
		switch {
		case err != nil:
			return st, err
		case st.Missing:
			return st, errSupervisorMissing
		case !st.Down:
			return st, nil
		case !time.Now().Before(deadline):
			return st, errSupervisordDown
		}
		if !logged {
			c.Logf("waiting: supervisord does not answer yet")
		}
		select {
		case <-c.Done():
			return st, c.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// answers asks supervisord for the program's status, when it can be told
// about the program: its configuration is there and it answers. ok is
// false when it cannot.
func (l supervisorLayout) answers(c *resource.Ctx, name string) (st groupStatus, ok bool, err error) {
	if fi, err := lstat(l.Conf); err != nil || fi == nil {
		return st, false, err
	}
	st, err = l.status(c, name)
	return st, err == nil && !st.Missing && !st.Down, err
}

// apply writes the program's file and has supervisord load it: update
// rereads every file, and adds, restarts or removes this group alone.
// reloaded is whether update added the group or loaded it anew. When the
// write or supervisord fails, putBack restores what was at the path, and
// supervisord, which changed nothing, never loads, nor finds at its next
// start, a file it rejects.
func (l supervisorLayout) apply(c *resource.Ctx, s *SupervisorProgramSpec, putBack func() error) (reloaded bool, err error) {
	err = writeFile(l.program(s.Name), s.render(), supervisorFileMeta, nil, "")
	if err == nil {
		var out string
		if out, err = l.ctl(c, "update", s.Name); err != nil {
			err = updateError(s.Name, out, err)
		}
		reloaded = loadedAnew(s.Name, out)
	}
	if err == nil {
		return reloaded, nil
	}
	if perr := putBack(); perr != nil {
		return false, fmt.Errorf("%w; and putting back %s: %w", err, l.program(s.Name), perr)
	}
	return false, err
}

// loadedAnew reports whether supervisorctl update <name> added the group
// or loaded it anew, stopping it first: its processes are new, and start
// at once when they autostart. A group whose configuration did not change
// is left as it is, and named in no line.
func loadedAnew(name, out string) bool {
	for line := range strings.Lines(out) {
		switch strings.TrimSpace(line) {
		case name + ": added process group", name + ": updated process group":
			return true
		}
	}
	return false
}

// converge starts the program's processes that are not up when it should
// run, or stops those up when it should not. start waits startsecs for
// each, and fails on a spawn error or a missing command; it does not wait
// for them to stay up after. The processes tend starts here, all of them
// when the group was just loaded anew (reloaded), are marked as started in
// this run, for Trigger.
func (l supervisorLayout) converge(c *resource.Ctx, s *SupervisorProgramSpec, reloaded bool) error {
	st, err := l.status(c, s.Name)
	if err != nil {
		return err
	}
	up := upCount(st.Procs)
	if !*s.Running {
		if up > 0 {
			_, err = l.ctl(c, "stop", s.Name+":*")
		}
		return err
	}
	for _, p := range st.Procs {
		if reloaded || !isUp(p.State) {
			markStarted(c, s.Name, p.Name)
		}
	}
	if up == 0 || up < len(st.Procs) {
		_, err = l.ctl(c, "start", s.Name+":*")
	}
	return err
}

// cantReread is supervisord's reason for rejecting its configuration, in
// supervisorctl's report of the XML-RPC fault.
var cantReread = regexp.MustCompile(`CANT_REREAD: (.*)["']>: file: `)

// updateError explains a failed supervisorctl update <name>.
func updateError(name, out string, err error) error {
	if m := cantReread.FindStringSubmatch(out); m != nil {
		return fmt.Errorf("supervisord rejects its configuration: %s", m[1])
	}
	if noSuchGroup(out, name) {
		return fmt.Errorf("supervisord has no group %s: a [group:x] section in another file lists it in its programs; remove it there", name)
	}
	return err
}

// definedName is the name of the program, group or event listener pool a
// section of supervisor's configuration defines, as supervisord reads it:
// after "program:", "fcgi-program:" or "group:" stripped
// (process_or_group_name), so [program: web] is web; after
// "eventlistener:" as written. ok is false for another section.
func definedName(section string) (name string, ok bool) {
	kind, name, ok := strings.Cut(section, ":")
	switch {
	case !ok:
		return "", false
	case kind == "program", kind == "fcgi-program", kind == "group":
		return strings.TrimSpace(name), true
	case kind == "eventlistener":
		return name, true
	}
	return "", false
}

// definesProgram reports whether a section is a [program:x] section of
// the program name, as supervisord reads it.
func definesProgram(section, name string) bool {
	n, ok := definedName(section)
	return ok && n == name && strings.HasPrefix(section, "program:")
}

// guard checks, before anything is written, that supervisord will load the
// program's file as the program alone: the main configuration includes it,
// its directory exists, no other file defines a section of its name
// (supervisor merges two sections of one name, strict=False, and of two
// spellings of one name, such as [program: web], loads only one), and the
// file at the path holds no other section, which writing it would drop.
func (l supervisorLayout) guard(name string) error {
	path := l.program(name)
	conf, err := os.ReadFile(l.Conf)
	if errors.Is(err, fs.ErrNotExist) {
		return errSupervisorMissing
	}
	if err != nil {
		return err
	}
	patterns := includePatterns(conf, filepath.Dir(l.Conf))
	if !slices.ContainsFunc(patterns, func(p string) bool { ok, _ := filepath.Match(p, path); return ok }) {
		return fmt.Errorf("%s does not include %s", l.Conf, path)
	}
	if err := checkParent(path); err != nil {
		return err
	}
	others := []string{l.Conf}
	for _, p := range patterns {
		m, err := filepath.Glob(p)
		if err != nil {
			continue // a bad pattern matches nothing, as for supervisor
		}
		others = append(others, m...)
	}
	for _, f := range slices.Compact(others) {
		if f == path {
			continue
		}
		content := conf
		if f != l.Conf {
			if content, err = os.ReadFile(f); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.EISDIR) {
				continue // gone, or a directory supervisor skips too
			} else if err != nil {
				return err
			}
		}
		for _, sec := range iniSections(content) {
			if n, ok := definedName(sec); ok && n == name {
				return fmt.Errorf("%s also defines [%s]; supervisor would merge them: remove it there", f, sec)
			}
		}
	}
	own, err := readProgram(path)
	if err != nil {
		return err
	}
	for _, sec := range iniSections(own) {
		if !definesProgram(sec, name) {
			return fmt.Errorf("%s also defines [%s]: move it to a file of its own first", path, sec)
		}
	}
	return nil
}

// iniSection is a section of a file in supervisor's ini syntax.
type iniSection struct {
	Name string
	// Values holds its settings by key, lowercased; a continuation line
	// adds a line to its key's value.
	Values map[string]string
}

// parseINI reads content as supervisor's parser, Python's configparser,
// does, enough to find sections and settings: full-line and inline
// comments, keys lowercased, continuation lines indented deeper than their
// key. A section repeated in the file is merged, as with strict=False.
func parseINI(content []byte) []iniSection {
	var out []iniSection
	cur, key, indent := -1, "", 0
	for line := range strings.Lines(string(content)) {
		line = strings.TrimRight(line, "\r\n")
		v := line
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") {
			continue
		}
		if i := commentStart(line, 0); i >= 0 {
			v = line[:i]
		}
		if v = strings.TrimSpace(v); v == "" {
			continue
		}
		level := len(line) - len(strings.TrimLeftFunc(line, unicode.IsSpace))
		if cur >= 0 && key != "" && level > indent {
			out[cur].Values[key] += "\n" + v
			continue
		}
		indent = level
		if end := strings.LastIndex(v, "]"); strings.HasPrefix(v, "[") && end > 1 {
			name := v[1:end]
			if cur = slices.IndexFunc(out, func(s iniSection) bool { return s.Name == name }); cur < 0 {
				out = append(out, iniSection{Name: name, Values: map[string]string{}})
				cur = len(out) - 1
			}
			key = ""
			continue
		}
		k, val, ok := cutOption(v)
		if cur < 0 || !ok {
			key = ""
			continue
		}
		key = strings.ToLower(k)
		out[cur].Values[key] = val
	}
	return out
}

// cutOption splits "key = value" at the first "=" or ":".
func cutOption(line string) (key, value string, ok bool) {
	i := strings.IndexAny(line, "=:")
	if i < 0 {
		return "", "", false
	}
	return strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:]), true
}

// iniSections lists the names of the sections in content.
func iniSections(content []byte) []string {
	var names []string
	for _, s := range parseINI(content) {
		names = append(names, s.Name)
	}
	return names
}

// includePatterns are the patterns of the [include] files setting of a
// supervisord.conf in dir, absolute and clean: a relative one is relative
// to dir, and %(here)s is dir. A pattern with another expansion, whose
// value only supervisord knows, is left out.
func includePatterns(conf []byte, dir string) []string {
	var out []string
	for _, s := range parseINI(conf) {
		if s.Name != "include" {
			continue
		}
		for _, p := range strings.Fields(s.Values["files"]) {
			p = strings.ReplaceAll(p, "%(here)s", dir)
			if strings.Contains(p, "%") {
				continue
			}
			if !filepath.IsAbs(p) {
				p = filepath.Join(dir, p)
			}
			out = append(out, filepath.Clean(p))
		}
	}
	return out
}
