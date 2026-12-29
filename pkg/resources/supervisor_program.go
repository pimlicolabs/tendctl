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
)

// SupervisorProgramSpec is a program Supervisor runs.
type SupervisorProgramSpec struct {
	Name        string            `hcl:"name" json:"name" doc:"Program name, as supervisorctl shows it: up to 200 letters, digits, \".\", \"_\" and \"-\". It names the file."`
	Command     string            `hcl:"command" json:"command" doc:"The command line, in supervisor's syntax: expansions such as %(program_name)s work and %% is a literal %. supervisor splits it like a shell but runs no shell: use sh -c for pipes and variables."`
	Environment map[string]string `hcl:"environment,optional" json:"environment,omitempty" doc:"Environment variables of the program. Values are literal: tend quotes them and escapes %."`
	Settings    map[string]string `hcl:"settings,optional" json:"settings,omitempty" doc:"Other [program:x] settings, in supervisor's syntax, such as { user = \"app\", directory = \"/srv/app\", numprocs = 2, process_name = \"%(program_name)s_%(process_num)02d\" }. A user, and a log file's directory, must exist before supervisord reads the file: reference their resources."`
	Running     *bool             `hcl:"running,optional" json:"running,omitempty" doc:"Keep it running, and start it when supervisord starts (autostart). Default true. With \"running\" in ignore_changes, one that someone stopped stays stopped, but a change to its file starts it for a moment, and one that exited or crashed is started again by a change to it or to what triggers it."`
	// Signal is not observed: it says what a trigger does.
	Signal string `hcl:"signal,optional" json:"signal,omitempty" doc:"The signal that a change to a resource in signaled_by sends. Default \"HUP\"."`
	// Sensitive is not observed: it only hides the file in plans.
	Sensitive bool `hcl:"sensitive,optional" json:"sensitive,omitempty" doc:"Hide the program's file in plans: a change to it, by this or another resource, shows as sensitive, without a diff, also in the plan that turns sensitive off; plans show only the file's SHA-256. Set it for a secret in environment or settings that has no mark. A value marked as sensitive, such as a variable with sensitive = true, hides the file by itself. Mark a weak secret: it can be guessed from its SHA-256, but not from the digest that a mark shows instead."`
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
// (<name>-stdout---supervisor-XXXXXXXX.log, 33 more).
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
		// evaluate: converge fails when it comes to less.
		if n, err := strconv.Atoi(v); k == "numprocs" && err == nil && n < 1 {
			return errors.New("settings numprocs must be 1 or more")
		}
		s.Settings[k] = v
	}
	if s.Running == nil {
		t := true
		s.Running = &t
	}
	if s.Signal == "" {
		s.Signal = "HUP"
	}
	sig := strings.TrimPrefix(strings.ToUpper(s.Signal), "SIG")
	if !slices.Contains(supervisorSignals, sig) {
		return fmt.Errorf("signal %q must be a signal name, such as \"HUP\"", s.Signal)
	}
	s.Signal = sig
	return nil
}

func (*SupervisorProgramSpec) Retired() map[string]string {
	return map[string]string{"trigger_signal": "name the signal in signal, and list what sends it in signaled_by"}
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

type supervisorProgramImpl struct{}

// SupervisorProgram manages a program Supervisor runs.
var SupervisorProgram = resource.Define[SupervisorProgramSpec, supervisorObserved, struct{}]("supervisor_program",
	"A program run by Supervisor: its [program:<name>] file, /etc/supervisor/conf.d/<name>.conf on the Debian family or /etc/supervisord.d/<name>.ini on the RHEL family, loaded with supervisorctl update, and whether it runs. supervisor must be installed and supervisord running first: a systemd_service in depends_on. A file supervisord rejects is never left in place. Removing it stops and unloads the program and deletes its file, and fails while the file defines another program or a [group:x] lists this one.",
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

// OwnedFiles keeps the program's file from a purging directory.
func (supervisorProgramImpl) OwnedFiles(c *resource.Ctx, s *SupervisorProgramSpec) ([]string, error) {
	l, err := supervisorPaths()
	if err != nil {
		return nil, err
	}
	return []string{l.program(s.Name)}, nil
}

// FilesUnchanged: that the program was stopped says nothing about its file.
func (supervisorProgramImpl) FilesUnchanged(_ *resource.Ctx, s *SupervisorProgramSpec, was supervisorObserved) (bool, error) {
	l, err := supervisorPaths()
	if err != nil {
		return false, err
	}
	return fileHas(l.program(s.Name), was.ConfigSHA256)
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
	if ignored(c, "config_sha256") {
		return resource.Preview{}, nil
	}
	l, err := supervisorPaths()
	if err != nil {
		return resource.Preview{}, err
	}
	path := l.program(s.Name)
	current, err := readProgram(path)
	if err != nil {
		return resource.Preview{}, err
	}
	return textPreview(path, current, s.render(), hides(c, s.Sensitive, path)), nil
}

func (supervisorProgramImpl) Create(c *resource.Ctx, s *SupervisorProgramSpec, existing *supervisorObserved) (struct{}, error) {
	var none struct{}
	l, err := supervisorPaths()
	if err != nil {
		return none, err
	}
	if err := l.guard(s.Name); err != nil {
		return none, err
	}
	st, err := l.reachable(c, s.Name)
	if err != nil {
		return none, err
	}
	reloaded, err := l.apply(c, s, st)
	if err != nil {
		return none, err
	}
	err = l.converge(c, s, reloaded, func(string) bool { return *s.Running })
	if err != nil && existing == nil {
		// A failed Create leaves nothing for the next plan to adopt.
		if uerr := l.remove(c, s.Name, false); uerr != nil {
			err = fmt.Errorf("%w; and undoing it: %w", err, uerr)
		}
	}
	return none, err
}

// Update leaves each process up or down as it is when cur shows running as
// converged: with ignore_changes, someone else may have stopped them. A
// changed file that autostarts the program starts a stopped one for a
// moment: supervisord cannot load it otherwise.
func (supervisorProgramImpl) Update(c *resource.Ctx, s *SupervisorProgramSpec, cur supervisorObserved, _ struct{}) error {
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
	reloaded := false
	switch {
	case cur.ConfigSHA256 != sha256Hex(s.render()):
		if reloaded, err = l.apply(c, s, st); err != nil {
			return err
		}
	case len(st.Procs) == 0:
		// A group removed by hand: load it again. A loaded one needs no
		// reread, which another file supervisord rejects would fail.
		if reloaded, err = l.load(c, s.Name, st); err != nil {
			return err
		}
	}
	return l.converge(c, s, reloaded, s.toBeUp(st.Procs, cur.Running == *s.Running))
}

// toBeUp returns which processes are to be up, for a program whose processes
// are procs: as the spec says, or with keep as they are.
func (s *SupervisorProgramSpec) toBeUp(procs []supervisorProc, keep bool) func(proc string) bool {
	return func(proc string) bool {
		if keep {
			return wasUp(procs, proc, *s.Running)
		}
		return *s.Running
	}
}

func (supervisorProgramImpl) TriggerActions() []resource.TriggerAction {
	const but = " With \"running\" in ignore_changes, stopped processes stay stopped. Processes that tend itself started or restarted after the change are left alone."
	return []resource.TriggerAction{
		{Name: triggerSignal, Argument: "signaled_by", Doc: "Sends the program's processes the signal in signal, if it is to run." + but},
		{Name: triggerRestart, Argument: "restarted_by", Doc: "Restarts the program's processes, if it is to run." + but},
	}
}

const triggerSignal = "signal"

// Trigger restarts the program's processes that are up, or sends them its
// signal, except those tend started in this run (an Update that
// changes the file restarts them all): they started with what the triggers'
// resources hold now, and a signal could reach one before it handles the
// signal. It first starts those that are down and should be up: an earlier
// resource of the same run stopped them, such as for a migration, or with
// running ignored they ended by themselves. Those that someone stopped stay
// down when running is ignored.
func (supervisorProgramImpl) Trigger(c *resource.Ctx, s *SupervisorProgramSpec, action string) error {
	_, ignored := c.Ignored["running"]
	if !ignored && !*s.Running {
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
	up := s.toBeUp(st.Procs, ignored)
	down := func(p supervisorProc) bool { return up(p.Name) && !isUp(p.State) }
	if slices.ContainsFunc(st.Procs, down) || !ignored && len(st.Procs) == 0 {
		cur := supervisorObserved{ConfigSHA256: sha256Hex(s.render()), Running: ignored && *s.Running}
		if err := (supervisorProgramImpl{}).Update(c, s, cur, struct{}{}); err != nil {
			return err
		}
		if st, err = l.status(c, s.Name); err != nil {
			return err
		}
	}
	var procs []string
	for _, p := range st.Procs {
		if isUp(p.State) && !startedInRun(c, s.Name, p.Name) {
			procs = append(procs, p.Name)
		}
	}
	verb := []string{"restart"}
	if action == triggerSignal {
		verb = []string{"signal", s.Signal}
	}
	return l.act(c, s.Name, procs, len(procs) == len(st.Procs), verb...)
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

// Delete deletes the file, unless that would take another program with it
// or keep supervisord from starting (alone, ungrouped), and tells supervisord only when it answers: with
// supervisord stopped or supervisor removed, its next start does not load
// the program. It unloads it with stop and remove, not update, which another
// file supervisord rejects would fail. A file that another resource in the
// config manages by now stays, and only the program is unloaded.
func (supervisorProgramImpl) Delete(c *resource.Ctx, s *SupervisorProgramSpec, _ struct{}) error {
	l, err := supervisorPaths()
	if err != nil {
		return err
	}
	return l.remove(c, s.Name, leftToAnother(c, l.program(s.Name)))
}

// remove stops the program and unloads it, after deleting its file unless
// keepFile is set.
func (l supervisorLayout) remove(c *resource.Ctx, name string, keepFile bool) error {
	if !keepFile {
		if err := l.alone(name); err != nil {
			return err
		}
		if err := l.ungrouped(name); err != nil {
			return err
		}
		if err := removeFile(l.program(name)); err != nil {
			return err
		}
	}
	st, ok, err := l.answers(c, name)
	switch {
	case err != nil || !ok:
		return err
	case len(st.Procs) == 0:
		return l.unloadEmpty(c, name)
	}
	for _, args := range [][]string{{"stop", name + ":*"}, {"remove", name}} {
		if _, err := l.ctl(c, args...); err != nil {
			return err
		}
	}
	return nil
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

// wasUp reports whether the process proc is to run after a reload that
// leaves the program's processes as they were, in procs: whether it was up,
// or for one that was not there, whether any was. In a program to keep
// running (want), only STOPPED means that someone stopped it: one that exited
// or crashed counts as up, and so does a program that had no processes.
func wasUp(procs []supervisorProc, proc string, want bool) bool {
	if len(procs) == 0 {
		return want
	}
	up := func(p supervisorProc) bool {
		return isUp(p.State) || want && (p.State == "EXITED" || p.State == "FATAL")
	}
	if i := slices.IndexFunc(procs, func(p supervisorProc) bool { return p.Name == proc }); i >= 0 {
		return up(procs[i])
	}
	return slices.ContainsFunc(procs, up)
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

// load has supervisord, whose status of the group is st, load the program's
// file: update rereads every file, and adds, restarts or removes this group
// alone. reloaded is whether update added the group or loaded it anew.
func (l supervisorLayout) load(c *resource.Ctx, name string, st groupStatus) (reloaded bool, err error) {
	if len(st.Procs) == 0 {
		if err := l.unloadEmpty(c, name); err != nil {
			return false, err
		}
	}
	out, err := l.ctl(c, "update", name)
	if err != nil {
		return false, updateError(c, name, out, err)
	}
	return loadedAnew(name, out), nil
}

// unloadEmpty removes the program's group if supervisord loaded it with no
// processes, as when numprocs came to 0. supervisorctl finds a group by its
// processes, so status and update say that there is no such group; remove
// alone knows it.
func (l supervisorLayout) unloadEmpty(c *resource.Ctx, name string) error {
	out, err := l.ctl(c, "remove", name)
	if strings.TrimSpace(out) == "ERROR: no such process/group: "+name {
		return nil
	}
	return err
}

// apply writes the program's file and has supervisord load it. When
// supervisord fails, what was at the path is put back: supervisord changed
// nothing, and must not find a file it rejects at its next start.
func (l supervisorLayout) apply(c *resource.Ctx, s *SupervisorProgramSpec, st groupStatus) (reloaded bool, err error) {
	path := l.program(s.Name)
	putBack, err := heldProgram(path)
	if err != nil {
		return false, err
	}
	if err := writeFile(path, s.render(), supervisorFileMeta, nil, ""); err != nil {
		return false, err
	}
	if reloaded, err = l.load(c, s.Name, st); err == nil {
		return reloaded, nil
	}
	if perr := putBack(); perr != nil {
		err = fmt.Errorf("%w; and putting back %s: %w", err, path, perr)
	}
	return false, err
}

// heldProgram holds what is at path, a file, a link or nothing, in memory,
// and returns what puts it back.
func heldProgram(path string) (putBack func() error, err error) {
	fi, err := lstat(path)
	if err != nil {
		return nil, err
	}
	if fi == nil {
		return func() error { return removeFile(path) }, nil
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		return func() error {
			if err := removeFile(path); err != nil {
				return err
			}
			return os.Symlink(target, path)
		}, err
	}
	content, err := os.ReadFile(path)
	return func() error { return writeFile(path, content, statMeta(fi), nil, "") }, err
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

// act runs supervisorctl verb on the program's processes procs, if any: with
// all, on its whole group, which supervisorctl does at once instead of
// waiting for one process after the other.
func (l supervisorLayout) act(c *resource.Ctx, name string, procs []string, all bool, verb ...string) error {
	if len(procs) == 0 {
		return nil
	}
	targets := []string{name + ":*"}
	if !all {
		targets = nil
		for _, p := range procs {
			targets = append(targets, name+":"+p)
		}
	}
	_, err := l.ctl(c, append(verb, targets...)...)
	return err
}

// converge starts the program's processes that are not up and should be, by
// up, and stops those that are up and should not be. start waits startsecs
// for each, and fails on a spawn error or a missing command; it does not
// wait for them to stay up after. The processes tend starts here, all of
// them when the group was just loaded anew (reloaded), are marked as
// started in this run, for Trigger. A program without processes cannot run.
func (l supervisorLayout) converge(c *resource.Ctx, s *SupervisorProgramSpec, reloaded bool, up func(proc string) bool) error {
	st, err := l.status(c, s.Name)
	switch {
	case err != nil:
		return err
	case st.Missing:
		return errSupervisorMissing
	case st.Down:
		return errSupervisordDown
	case len(st.Procs) == 0 && *s.Running:
		return fmt.Errorf("supervisord loaded %s with no processes: settings numprocs = %q comes to less than 1 there", s.Name, s.Settings["numprocs"])
	}
	var start, stop []string
	wanted, begun := 0, 0
	for _, p := range st.Procs {
		switch want, is := up(p.Name), isUp(p.State); {
		case want:
			wanted++
			if reloaded || !is {
				begun++
				markStarted(c, s.Name, p.Name)
			}
			if !is {
				start = append(start, p.Name)
			}
		case is:
			stop = append(stop, p.Name)
		}
	}
	// With some of them already up, Trigger does the rest.
	c.Started = wanted > 0 && begun == wanted
	// start on the whole group leaves its processes that are up alone, as
	// stop leaves those that are not.
	if err := l.act(c, s.Name, stop, wanted == 0, "stop"); err != nil {
		return err
	}
	return l.act(c, s.Name, start, wanted == len(st.Procs), "start")
}

// cantReread is supervisord's reason for rejecting its configuration, in
// supervisorctl's report of the XML-RPC fault.
var cantReread = regexp.MustCompile(`CANT_REREAD: (.*)["']>: file: `)

// updateError explains a failed supervisorctl update <name>.
func updateError(c *resource.Ctx, name, out string, err error) error {
	if m := cantReread.FindStringSubmatch(out); m != nil {
		return fmt.Errorf("supervisord rejects its configuration: %s", c.Shown(m[1]))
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
	others, err := l.sections(conf, patterns, path)
	if err != nil {
		return err
	}
	for _, sec := range others {
		if n, ok := definedName(sec.Name); ok && n == name {
			return fmt.Errorf("%s also defines [%s]; supervisor would merge them: remove it there", sec.File, sec.Name)
		}
	}
	return l.alone(name)
}

// alone checks that the program's file holds no section but the program's,
// which writing or deleting the file would drop.
func (l supervisorLayout) alone(name string) error {
	path := l.program(name)
	content, err := readProgram(path)
	if err != nil {
		return err
	}
	for _, sec := range parseINI(content) {
		if !definesProgram(sec.Name, name) {
			return fmt.Errorf("%s also defines [%s]: move it to a file of its own first", path, sec.Name)
		}
	}
	return nil
}

// ungrouped checks that no [group:x] section lists the program: without
// its file supervisord would reject the configuration, and not start again.
func (l supervisorLayout) ungrouped(name string) error {
	conf, err := os.ReadFile(l.Conf)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	secs, err := l.sections(conf, includePatterns(conf, filepath.Dir(l.Conf)), l.program(name))
	if err != nil {
		return err
	}
	for _, sec := range secs {
		if !strings.HasPrefix(sec.Name, "group:") {
			continue
		}
		for p := range strings.SplitSeq(sec.Values["programs"], ",") {
			if strings.TrimSpace(p) == name {
				return fmt.Errorf("%s lists %s in the programs of [%s]: remove it there first", sec.File, name, sec.Name)
			}
		}
	}
	return nil
}

// fileSection is a section and the file that holds it.
type fileSection struct {
	File string
	iniSection
}

// sections are the sections of the main configuration, conf, and of the
// files its include patterns match, but the one at except.
func (l supervisorLayout) sections(conf []byte, patterns []string, except string) ([]fileSection, error) {
	files := []string{l.Conf}
	for _, p := range patterns {
		m, err := filepath.Glob(p)
		if err != nil {
			continue // a bad pattern matches nothing, as for supervisor
		}
		files = append(files, m...)
	}
	var out []fileSection
	for _, f := range slices.Compact(files) {
		if f == except {
			continue
		}
		content := conf
		if f != l.Conf {
			var err error
			if content, err = os.ReadFile(f); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.EISDIR) {
				continue // gone, or a directory supervisor skips too
			} else if err != nil {
				return nil, err
			}
		}
		for _, sec := range parseINI(content) {
			out = append(out, fileSection{f, sec})
		}
	}
	return out, nil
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
