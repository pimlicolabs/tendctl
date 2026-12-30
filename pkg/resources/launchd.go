package resources

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/sys/unix"
	"howett.net/plist"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// LaunchdServiceSpec is a launchd job, optionally with its plist.
type LaunchdServiceSpec struct {
	Name    string `hcl:"name" json:"name" doc:"The job's label, such as \"dev.example.sync\"."`
	Plist   string `hcl:"plist,optional" json:"plist,omitempty" doc:"Content of the job's property list, as XML: /Library/LaunchDaemons/<name>.plist, or ~/Library/LaunchAgents/<name>.plist with user. Write it with plistencode, or read it with file. Its Label must be the name, and it must say what to run, in Program or ProgramArguments. Everyone on the host can read it: keep secrets out. Omit it to manage only the state of a job that something else provides: tend then leaves the file as it is, and refuses to load the job when launchd would not take the file, because another user owns it or others can write it. Taken out of the config, it leaves the file in place: when tend made the file, until the resource is removed, and when a file was there before tend, for good."`
	User    string `hcl:"user,optional" json:"user,omitempty" doc:"Whose job it is: a LaunchAgent of this user, which runs as them while they are logged in at the Mac. Their home directory must exist. While they are not logged in, tend writes the file, and launchd loads the job at their next login. Omit it for a LaunchDaemon, which runs as root, or as the plist's UserName, from boot on."`
	Enabled *bool  `hcl:"enabled,optional" json:"enabled,omitempty" doc:"Load the job at boot, or when the user logs in. It counts whatever the plist's Disabled key says. Default: the value of running."`
	Running *bool  `hcl:"running,optional" json:"running,omitempty" doc:"Keep the job loaded now. What launchd does with a loaded job is up to its plist: it keeps it running (KeepAlive), runs it once (RunAtLoad), or waits for its time, socket or path. So a job that waits for its schedule counts as running, and tend does not start it. false unloads the job, which stops it. Required without plist, and otherwise default true."`
}

func (s *LaunchdServiceSpec) Normalize() error {
	odd := func(r rune) bool {
		return strings.ContainsRune(`/\'"`, r) || unicode.IsSpace(r) || unicode.IsControl(r)
	}
	if s.Name == "" || strings.ContainsFunc(s.Name, odd) || strings.HasSuffix(s.Name, ".plist") {
		return fmt.Errorf("name %q must be a job's label, such as \"dev.example.sync\"", s.Name)
	}
	if s.User != "" {
		if err := checkAccountName("user", s.User); err != nil {
			return err
		}
		if s.User == "root" {
			return errors.New("user is root: omit it, for a LaunchDaemon, which runs as root")
		}
	}
	if err := serviceState(&s.Running, &s.Enabled, "plist", s.Plist); err != nil {
		return err
	}
	if s.Plist == "" {
		return nil
	}
	if err := s.checkPlist(); err != nil {
		return fmt.Errorf("plist: %w", err)
	}
	return nil
}

// checkPlist refuses what launchd does not load: it says no more than
// "Input/output error" then.
func (s *LaunchdServiceSpec) checkPlist() error {
	var job map[string]any
	if format, err := plist.Unmarshal([]byte(s.Plist), &job); err != nil || format != plist.XMLFormat {
		return fmt.Errorf("not a property list in XML%s: write it with plistencode", xmlErrorLine(s.Plist))
	}
	if label, _ := job["Label"].(string); label != s.Name {
		return fmt.Errorf("its Label is %q and must be the name, %q", label, s.Name)
	}
	program, _ := job["Program"].(string)
	args, hasArgs := job["ProgramArguments"]
	list, _ := args.([]any)
	if hasArgs && len(list) == 0 || !hasArgs && program == "" {
		return errors.New("it must say what to run, in Program or ProgramArguments, a list")
	}
	if slices.ContainsFunc(list, func(v any) bool { _, ok := v.(string); return !ok }) {
		return errors.New("every one of ProgramArguments must be text: write a number as \"8080\"")
	}
	// launchd puts what is for another kind of session elsewhere.
	if types, ok := job["LimitLoadToSessionType"]; ok && s.User != "" {
		list, _ := types.([]any)
		if types != any("Aqua") && !slices.Contains(list, any("Aqua")) {
			return errors.New("its LimitLoadToSessionType must have Aqua: tend loads a user's job into the session they log in to")
		}
	}
	return nil
}

// xmlErrorLine says in which line text stops being XML, or nothing. The error
// itself can hold a part of a value that is to stay hidden.
func xmlErrorLine(text string) string {
	dec := xml.NewDecoder(strings.NewReader(text))
	for {
		_, err := dec.Token()
		if syntax, ok := errors.AsType[*xml.SyntaxError](err); ok {
			return fmt.Sprintf(" (line %d)", syntax.Line)
		}
		if err != nil {
			return ""
		}
	}
}

type launchdObserved struct {
	// PlistSHA256 is set when the spec manages the plist and a file is there.
	PlistSHA256 string `json:"plist_sha256,omitempty"`
	Enabled     bool   `json:"enabled"`
	Running     bool   `json:"running"`
	// Problems say why launchd does not run a job that it is to run.
	Problems []string `json:"problems,omitempty"`
}

type launchdData struct {
	// HadFile is set when something was at the plist's path before tend
	// managed the job. Otherwise a file there with tend's mark is one tend
	// wrote for this resource, also when plist left the spec since.
	HadFile bool `json:"had_file,omitempty"`
}

type launchdImpl struct{}

// LaunchdService manages a launchd job.
var LaunchdService = resource.Define[LaunchdServiceSpec, launchdObserved, launchdData]("launchd_service",
	"A launchd job on macOS: its plist, whether launchd loads it at boot or login, and whether it is loaded now. With a new plist, tend unloads the job and loads it again, which stops what it is doing. A new plist that launchd does not load, or whose program it cannot start, is taken back. A program that ends with an error and waits to be started again is a problem the plan shows, and an apply then loads the job again. So is a job that launchd has from another plist than the one on disk. Another plist with the job's label in launchd's directories is a problem too, which an apply leaves to you: launchd loads only one of the two. Removing it unloads the job and deletes a plist that tend manages, and leaves a job without plist as it is. When plist was taken out of the config earlier and tend made the file, that job is unloaded and its file deleted too, unless another resource manages the file by then. The plan says what happens.",
	false, launchdImpl{})

func (launchdImpl) Systems() []string { return []string{"darwin"} }

// Setting: without a plist only the job's state is managed. Whoever provides
// the job decides whether it is there.
func (launchdImpl) Setting(_ *resource.Ctx, s *LaunchdServiceSpec) bool { return s.Plist == "" }

func (launchdImpl) ID(s *LaunchdServiceSpec) string {
	if s.User != "" {
		return s.Name + " (user " + s.User + ")"
	}
	return s.Name
}

// launchDaemons is the directory of the system's jobs, and daemonOwner owns the
// files that tend writes there. Unit tests have their own.
var (
	launchDaemons = "/Library/LaunchDaemons"
	daemonOwner   = account{Name: "root"}
)

// launchAgents is the directory of a user's jobs, in their home.
const launchAgents = "Library/LaunchAgents"

// launchdJob is a job, and where launchd and the disk have it.
type launchdJob struct {
	*LaunchdServiceSpec
	// dir holds the job's file, called file in it: the directory of the
	// system's jobs, or the user's home, which no link in it leads out of.
	dir   *os.Root
	file  string
	owner account
	// domain is what launchd loads the job into, and settings is where it
	// keeps which jobs are disabled: for a user, that is there also while they
	// are not logged in, and domain is not.
	domain, settings string
}

// open finds the job's place. ok is false when its user, or their home, does
// not exist. The caller closes dir.
func (s *LaunchdServiceSpec) open(c *resource.Ctx) (j *launchdJob, ok bool, err error) {
	j = &launchdJob{LaunchdServiceSpec: s, file: s.Name + ".plist", owner: daemonOwner, domain: "system", settings: "system"}
	if s.User == "" {
		j.dir, err = openRoot(launchDaemons)
		return j, err == nil, err
	}
	if j.owner, ok, err = lookupAccount(c, s.User); err != nil || !ok {
		return nil, false, err
	}
	j.file = filepath.Join(launchAgents, j.file)
	j.domain, j.settings = "gui/"+strconv.Itoa(j.owner.UID), "user/"+strconv.Itoa(j.owner.UID)
	j.dir, ok, err = openHome(j.owner)
	return j, ok, err
}

// need is open for Create and Update: a missing user or home is an error.
func (s *LaunchdServiceSpec) need(c *resource.Ctx) (*launchdJob, error) {
	j, ok, err := s.open(c)
	switch {
	case err != nil:
		return nil, err
	case j == nil:
		return nil, fmt.Errorf("user %s does not exist", s.User)
	case !ok:
		return nil, fmt.Errorf("home directory %s of %s does not exist: create it first, with a directory resource in depends_on", j.owner.Home, s.User)
	}
	return j, nil
}

func (j *launchdJob) path() string { return filepath.Join(j.dir.Name(), j.file) }

// target names the job to launchctl.
func (j *launchdJob) target() string { return j.domain + "/" + j.Name }

// launchctl runs launchctl, as the user for a job of theirs: launchd then
// reads the paths in their home with no more rights than they have.
func (j *launchdJob) launchctl(c *resource.Ctx, args ...string) (string, error) {
	return c.Run(resource.Command{Name: "launchctl", Args: args, User: j.User})
}

// launchctlExit is the exit code of a launchctl that ran and failed, else 0.
func launchctlExit(err error) int {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode()
	}
	return 0
}

// jobState is what launchd says of a job.
type jobState struct {
	// NoSession is set for the job of a user who is not logged in: launchd
	// has no place for it until then.
	NoSession bool
	Loaded    bool
	// Path is the file launchd loaded it from, or for one that is not loaded
	// the file it would load, "" when there is none.
	Path string
	// Disabled is set when launchctl disable keeps launchd from loading the
	// job, and Barred also when the plist's Disabled key does, which counts
	// until launchctl says something else.
	Disabled, Barred bool
	// props are the job's properties, as launchctl print has them, and out is
	// all that it printed.
	props map[string]string
	out   string
}

// look asks launchd for the job's state.
func (j *launchdJob) look(c *resource.Ctx) (jobState, error) {
	st, err := j.print(c)
	if err != nil {
		return st, err
	}
	out, err := j.launchctl(c, "print-disabled", j.settings)
	if err != nil {
		return st, err
	}
	enabled, said := parseDisabled(out)[j.Name]
	st.Disabled = said && !enabled
	st.Barred = st.Disabled
	if said && st.Loaded {
		return st, nil
	}
	path, barred, err := j.find(j.Plist == "", nil)
	if err != nil {
		return st, err
	}
	if !st.Loaded {
		st.Path = path
	}
	if !said {
		st.Barred = barred
	}
	return st, nil
}

// print asks launchd whether it has the job, and for its properties.
func (j *launchdJob) print(c *resource.Ctx) (jobState, error) {
	out, err := j.launchctl(c, "print", j.target())
	switch code := launchctlExit(err); {
	case code == 113: // no such service
		return jobState{}, nil
	case j.User != "" && (code == 112 || code == 125): // no such domain, as root and as the user
		return jobState{NoSession: true}, nil
	case err != nil:
		return jobState{}, err
	}
	props := parseJob(out)
	return jobState{Loaded: true, Path: props["path"], props: props, out: out}, nil
}

// parseJob reads what launchctl print says of a job: its own properties,
// indented by one tab, without those of what it is made of.
func parseJob(out string) map[string]string {
	props := map[string]string{}
	for line := range strings.Lines(out) {
		line, ok := strings.CutPrefix(strings.TrimRight(line, "\n"), "\t")
		if k, v, prop := strings.Cut(line, " = "); ok && prop && v != "{" && !strings.HasPrefix(line, "\t") {
			props[k] = v
		}
	}
	return props
}

// parseDisabled reads launchctl print-disabled: the jobs that launchctl enable
// or disable was run for, and whether each is enabled.
func parseDisabled(out string) map[string]bool {
	jobs := map[string]bool{}
	for line := range strings.Lines(out) {
		label, state, ok := strings.Cut(strings.TrimSpace(line), `" => `)
		if label, quoted := strings.CutPrefix(label, `"`); ok && quoted {
			jobs[label] = state == "enabled"
		}
	}
	return jobs
}

// cannotStart reports whether launchd could not start the job's program when it
// last tried: the program, its interpreter, its user or its working directory is
// missing, or nobody may run it. A program that itself ends with EX_CONFIG looks
// the same: launchd does not always say more.
func (st jobState) cannotStart() bool { return st.props["last exit code"] == "78: EX_CONFIG" }

// failing says why launchd does not have a loaded job up although it is due,
// or is "". A job that ended and is not to start again by itself is none of
// that, whatever its exit code: it had its turn.
func (st jobState) failing(c *resource.Ctx) string {
	code, signal := st.props["last exit code"], st.props["last terminating signal"]
	switch {
	case !st.Loaded || st.props["state"] != "spawn scheduled":
	case st.cannotStart():
		program := st.props["program"]
		if c.HideOutput { // the state has this too, so ShowOutput does not count
			program = resource.OutputHidden
		}
		return st.notStarted(program)
	case signal != "":
		return "it does not stay up: it was ended by signal " + signal
	case code != "0" && code != "(never exited)":
		return "it does not stay up: its last exit code is " + code
	}
	return ""
}

// notStarted says that launchd did not start the program, which launchctl names:
// it is a part of the plist.
func (st jobState) notStarted(program string) string {
	return fmt.Sprintf("%q did not start, or ended with %s: is it there, and executable?", program, st.props["last exit code"])
}

// settled reports whether it is known what became of a job that was just
// loaded: launchd started the program, could not, or has nothing to start yet.
// The state is xpcproxy while a process of launchd's becomes the program.
func (st jobState) settled() bool {
	p := st.props["properties"]
	atLoad := strings.Contains(p, "keepalive") || strings.Contains(p, "runatload")
	return !st.Loaded || st.props["state"] != "xpcproxy" && (st.props["runs"] != "0" || !atLoad)
}

// launchdStart is how long tend waits to see whether launchd could start a
// job's program, which takes some milliseconds.
const launchdStart = 2 * time.Second

// loadScript loads the job $1 into the domain $2 from the file $3, anew when it
// is loaded. It is one command, so that what stops tend in between does not
// leave the job unloaded: unloading the job that has the connection tend came
// by, such as a VPN's, breaks it.
const loadScript = `if launchctl print "$1" >/dev/null 2>&1; then
	launchctl bootout --wait "$1" || exit
fi
exec launchctl bootstrap "$2" "$3"`

// load has launchd read the job's file at path and do what it says.
func (j *launchdJob) load(c *resource.Ctx, path string) error {
	c.Started = true
	_, err := c.Run(resource.Command{Name: "sh", Args: []string{"-c", loadScript, "sh", j.target(), j.domain, path}, User: j.User, Finish: true})
	if resource.Interrupted(err) {
		return err
	}
	if err != nil {
		// With its path, as zsh, which Macs log in with, has a log of its own.
		return fmt.Errorf("launchd does not load %s. Its log says why: /usr/bin/log show --last 5m --predicate 'process == \"launchd\" AND eventMessage CONTAINS \"Bootstrap by\"'\n%w", path, err)
	}
	st, err := j.print(c)
	for deadline := time.Now().Add(launchdStart); err == nil && !st.settled() && time.Now().Before(deadline); st, err = j.print(c) {
		// Not until c is done: a command has to meet that, or the first one of
		// the way back does, and does not run.
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		return err
	}
	if strings.Contains(st.props["properties"], "partial import") {
		c.Logf("launchd ignores a part of %s: a key it does not know, or a value of another type than it takes", path)
	}
	if st.cannotStart() {
		return errors.New(st.notStarted(c.Shown(st.props["program"])))
	}
	return nil
}

// unload has launchd stop the job and forget it until it is loaded again. One
// that is not loaded is no error.
func (j *launchdJob) unload(c *resource.Ctx) error {
	_, err := j.launchctl(c, "bootout", "--wait", j.target())
	if err == nil || resource.Interrupted(err) {
		return err
	}
	if st, perr := j.print(c); perr != nil || st.Loaded {
		return errors.Join(err, perr)
	}
	return nil
}

// setBarred has launchd load the job at boot or login, or not.
func (j *launchdJob) setBarred(c *resource.Ctx, barred bool) error {
	verb := "enable"
	if barred {
		verb = "disable"
	}
	_, err := j.launchctl(c, verb, j.settings+"/"+j.Name)
	return err
}

// converge makes launchd have the job as enabled and running say, where nil
// leaves it as it is, from the file at path. With reload, a job that is loaded
// is loaded anew. launchd loads no job that is disabled, so one that is to run
// all the same is enabled for that moment.
func (j *launchdJob) converge(c *resource.Ctx, path string, enabled, running *bool, reload bool) error {
	st, err := j.look(c)
	if err != nil {
		return err
	}
	barred := st.Barred
	if enabled != nil {
		barred = !*enabled
	}
	run := st.Loaded
	if running != nil {
		run = *running
	}
	is := st.Barred // from here on, what it is by now
	switch {
	case st.NoSession:
		if run && !barred {
			c.Logf("%s is not logged in: launchd loads %s at their next login", j.User, j.Name)
		}
	case run && (!st.Loaded || reload):
		if j.Plist == "" {
			if err := j.loadable(path); err != nil {
				return err // nothing changed
			}
		}
		if is {
			if err := j.setBarred(c, false); err != nil {
				return err
			}
			is = false
		}
		err = j.load(c, path)
	case !run && st.Loaded:
		err = j.unload(c)
	}
	if err != nil {
		barred = st.Barred
	}
	if is != barred {
		err = errors.Join(err, j.setBarred(c, barred))
	}
	return err
}

// jobFile is what is at the path of a job's plist: a file, a link, or nothing.
type jobFile struct {
	content []byte
	meta    idMeta
	there   bool
	// link is the target when it is a symbolic link. tend does not follow it,
	// and puts its own file there.
	link string
	// mine is set for a file that has tend's mark.
	mine bool
	// unloaded is set for a file that has unloadedXattr.
	unloaded bool
}

// unloadedXattr marks a plist that tend wrote until launchd was told of it.
// Nothing else shows that a tend that was killed in between left the job
// running from the plist before: launchd does not say all it has of a job.
const unloadedXattr = "user.tend.unloaded"

// read reads what is at the plist's path.
func (j *launchdJob) read() (jobFile, error) {
	fi, err := j.dir.Lstat(j.file)
	switch {
	case isGone(err):
		return jobFile{}, nil
	case escapes(err):
		return jobFile{}, leadsOutside(j.dir, j.path())
	case err != nil:
		return jobFile{}, err
	case fi.Mode()&fs.ModeSymlink != 0:
		target, err := j.dir.Readlink(j.file)
		return jobFile{there: true, link: target}, err
	case !fi.Mode().IsRegular():
		return jobFile{}, fmt.Errorf("%s is not a regular file", j.path())
	}
	f, err := openNoFollowIn(j.dir, j.file)
	if err != nil {
		return jobFile{}, err
	}
	defer f.Close()
	if fi, err = f.Stat(); err != nil {
		return jobFile{}, err
	}
	if !fi.Mode().IsRegular() {
		return jobFile{}, fmt.Errorf("%s was replaced while tend read it", j.path())
	}
	if err := refuseHardLinksIn(j.dir, f, j.file, j.path()); err != nil {
		return jobFile{}, err
	}
	file := jobFile{there: true, meta: idMeta{UID: int(statOf(fi).Uid), GID: int(statOf(fi).Gid), Mode: fi.Mode() & permBits}}
	if file.content, err = readAllIn(f, j.path()); err != nil {
		return jobFile{}, err
	}
	if file.mine, err = fdCreatedByTend(f); err != nil {
		return jobFile{}, err
	}
	mark, err := getXattr(f, unloadedXattr)
	if unsupported(err) {
		err = nil
	}
	file.unloaded = mark != ""
	return file, err
}

// meta is what the job's file is to have.
func (j *launchdJob) meta() idMeta { return idMeta{UID: j.owner.UID, GID: j.owner.GID, Mode: 0o644} }

// refused says why launchd does not load the job from a file with its owner
// and mode, at the next boot or login, or is "".
func (j *launchdJob) refused(f jobFile) string {
	switch {
	case !f.there || f.link != "":
		return ""
	case f.meta.UID != j.owner.UID:
		return fmt.Sprintf("%s owns its plist, so launchd does not load it", userName(uint32(f.meta.UID)))
	case f.meta.Mode&0o022 != 0:
		return "others can write its plist, so launchd does not load it"
	}
	return ""
}

// loadable refuses to load a job without plist from a file at path that launchd
// does not load, for its owner or mode. The file is not tend's, so tend does not
// make it root's either: it can say what another user wrote.
func (j *launchdJob) loadable(path string) error {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return nil // launchd says what it makes of that
	}
	f := jobFile{there: true, meta: idMeta{UID: int(statOf(fi).Uid), Mode: fi.Mode() & permBits}}
	if j.User != "" && f.meta.UID == 0 {
		f.meta.UID = j.owner.UID // launchd takes a user's job from root too
	}
	if why := j.refused(f); why != "" {
		return fmt.Errorf("%s: %s. Without plist, tend leaves the file as it is: check what it runs, then make it %s's, with mode 0644, or set plist", path, why, j.owner.Name)
	}
	return nil
}

// outdated says why the job that launchd has is not the one of the spec's plist,
// which is in the file f, or is "". launchd reads a plist only when it loads the
// job. It names the file and what the job runs, so other keys that someone
// changed after that are not seen.
func (j *launchdJob) outdated(f jobFile, st jobState) string {
	if j.Plist == "" || !st.Loaded || string(f.content) != j.Plist {
		return ""
	}
	if f.unloaded {
		return "tend was stopped while it had launchd load its plist, so launchd can still have the one before"
	}
	from, err := os.Stat(st.Path)
	if at, aerr := j.dir.Stat(j.file); err != nil || aerr != nil || !os.SameFile(from, at) {
		return "launchd has loaded it from " + st.Path
	}
	var job struct {
		Program          string
		ProgramArguments []string
	}
	if _, err := plist.Unmarshal(f.content, &job); err != nil {
		return "" // Normalize read it
	}
	// launchctl prints them as they are, line breaks too.
	args := ""
	if len(job.ProgramArguments) > 0 {
		args = "\n\targuments = {\n\t\t" + strings.Join(job.ProgramArguments, "\n\t\t") + "\n\t}\n"
		if job.Program == "" {
			job.Program = job.ProgramArguments[0]
		}
	}
	if !strings.Contains(st.out, "\n\tprogram = "+job.Program+"\n") || !strings.Contains(st.out, args) ||
		args == "" && strings.Contains(st.out, "\n\targuments = {\n") {
		return "launchd has loaded it from an older or another plist, and runs what that says"
	}
	return ""
}

// write puts content at the plist's path, with that owner and mode, through
// dir. A new file gets tend's mark, and one that is there keeps what it has.
// With unloaded it gets unloadedXattr too, until loaded takes that away.
func (j *launchdJob) write(content []byte, m idMeta, unloaded bool) error {
	was, err := j.read()
	if err != nil {
		return err
	}
	var f *os.File
	if was.there && was.link == "" {
		if f, err = openNoFollowIn(j.dir, j.file); err != nil {
			return err
		}
	}
	own := func(tmp *os.File) error {
		if err := m.apply(tmp); err != nil || !unloaded {
			return err
		}
		if err := setXattr(tmp, unloadedXattr, "1"); err != nil && !unsupported(err) {
			return fmt.Errorf("mark %s as not loaded: %w", j.path(), err)
		}
		return nil
	}
	_, err = replaceFileIn(j.dir, j.file, j.path(), f, &m, own, func([]byte) ([]byte, error) { return content, nil })
	return err
}

// loaded takes unloadedXattr off the plist: launchd has the job as it is to be.
func (j *launchdJob) loaded() error {
	f, err := openNoFollowIn(j.dir, j.file)
	if isGone(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if err := unix.Fremovexattr(int(f.Fd()), unloadedXattr); err != nil && !errors.Is(err, errNoXattr) && !unsupported(err) {
		return fmt.Errorf("mark %s as loaded: %w", j.path(), err)
	}
	return nil
}

// putBack makes the plist's path what it was.
func (j *launchdJob) putBack(was jobFile) error {
	if was.there && was.link == "" {
		return j.write(was.content, was.meta, true)
	}
	err := j.removeFile()
	if err == nil && was.link != "" {
		err = j.dir.Symlink(was.link, j.file)
	}
	return err
}

func (j *launchdJob) removeFile() error {
	if err := j.dir.Remove(j.file); err != nil && !isGone(err) {
		return err
	}
	return nil
}

// makeDir makes the directory of a user's jobs, theirs, when it is missing: a
// Mac makes it, and in a new home ~/Library too, when it first needs it.
func (j *launchdJob) makeDir() error {
	if j.User == "" {
		return nil
	}
	err := mkdirIn(j.dir, filepath.Dir(launchAgents), 0o700, j.owner)
	if err == nil || errors.Is(err, fs.ErrExist) {
		err = mkdirIn(j.dir, launchAgents, 0o755, j.owner)
	}
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	return err
}

// find finds the job's plist: the one at its path, or with everywhere any that
// has its name or label in the directories that launchd reads at boot or login,
// but not the file skip. path is "" when there is none. barred is what the
// plist's Disabled key says.
func (j *launchdJob) find(everywhere bool, skip fs.FileInfo) (path string, barred bool, err error) {
	dirs := []string{filepath.Dir(j.path())}
	switch {
	case !everywhere:
	case j.User == "":
		dirs = append(dirs, "/System/Library/LaunchDaemons")
	default:
		dirs = append(dirs, "/Library/LaunchAgents", "/System/Library/LaunchAgents")
	}
	for i, dir := range dirs {
		var d *os.Root
		if i == 0 {
			d, err = j.dir.OpenRoot(filepath.Dir(j.file))
		} else {
			d, err = openRoot(dir)
		}
		switch {
		case isGone(err):
			continue
		case escapes(err):
			return "", false, leadsOutside(j.dir, dir)
		case err != nil:
			return "", false, err
		}
		path, barred, err = findPlist(d, dir, j.Name, !everywhere, skip)
		d.Close()
		if err != nil || path != "" {
			return path, barred, err
		}
	}
	return "", false, nil
}

// other is another plist that has the label, or "". launchd loads only one of
// them at boot or login, and it is not said which.
func (j *launchdJob) other() (string, error) {
	own, err := j.dir.Lstat(j.file)
	if err != nil && !isGone(err) {
		return "", err
	}
	path, _, err := j.find(true, own)
	return path, err
}

// findPlist finds the plist of the job label in the directory d, at path dir:
// <label>.plist, or unless named is set any that has the label, but not the file
// skip. A file that is no plist, or that tend does not read, such as a link out
// of a home, is only found by its name.
func findPlist(d *os.Root, dir, label string, named bool, skip fs.FileInfo) (path string, barred bool, err error) {
	names := []string{label + ".plist"}
	if !named {
		all, err := readNames(d)
		if err != nil {
			return "", false, err
		}
		slices.Sort(all)
		names = append(names, all...)
	}
	for i, name := range names {
		if filepath.Ext(name) != ".plist" {
			continue
		}
		if fi, err := d.Lstat(name); err != nil || os.SameFile(fi, skip) {
			continue
		}
		content, _, err := readFileIn(d, name)
		var job map[string]any
		// Most of hundreds do not have the label anywhere.
		if err == nil && bytes.Contains(content, []byte(label)) {
			_, err = plist.Unmarshal(content, &job)
		}
		if l, _ := job["Label"].(string); l == label || i == 0 && err != nil {
			barred, _ := job["Disabled"].(bool)
			return filepath.Join(dir, name), barred, nil
		}
	}
	return "", false, nil
}

// OwnedFiles keeps the plist a purging directory would otherwise delete.
func (launchdImpl) OwnedFiles(c *resource.Ctx, s *LaunchdServiceSpec) ([]string, error) {
	if s.Plist == "" {
		return nil, nil
	}
	if s.User == "" {
		return []string{filepath.Join(launchDaemons, s.Name+".plist")}, nil
	}
	a, ok, err := lookupAccount(c, s.User)
	if err != nil || !ok || !filepath.IsAbs(a.Home) {
		return nil, err
	}
	return []string{filepath.Join(a.Home, launchAgents, s.Name+".plist")}, nil
}

// FilesUnchanged: that the job was unloaded or disabled says nothing about its plist.
func (launchdImpl) FilesUnchanged(c *resource.Ctx, s *LaunchdServiceSpec, was launchdObserved) (bool, error) {
	j, ok, err := s.open(c)
	if err != nil || !ok {
		return false, err
	}
	defer j.dir.Close()
	f, err := j.read()
	return err == nil && f.there && f.link == "" && sha256Hex(f.content) == was.PlistSHA256, err
}

func (launchdImpl) Read(c *resource.Ctx, s *LaunchdServiceSpec) (launchdObserved, bool, error) {
	var o launchdObserved
	j, ok, err := s.open(c)
	if err != nil || !ok {
		return o, false, err
	}
	defer j.dir.Close()
	st, err := j.look(c)
	if err != nil {
		return o, false, err
	}
	exists := st.Loaded || st.Path != ""
	if s.Plist != "" {
		f, err := j.read()
		if err != nil {
			return o, false, err
		}
		if f.there {
			exists = true
			o.PlistSHA256 = sha256Hex(f.content)
		}
		if why := j.refused(f); why != "" {
			o.Problems = append(o.Problems, why)
		}
		other, err := j.other()
		if err != nil {
			return o, false, err
		}
		if other != "" {
			exists = true
			o.Problems = append(o.Problems, other+" has its label too, and launchd loads only one of the two at boot or login")
		}
		if why := j.outdated(f, st); why != "" && *s.Running {
			o.Problems = append(o.Problems, why)
		}
	}
	o.Enabled, o.Running = !st.Barred, st.Loaded
	if st.NoSession {
		o.Running = *s.Running // decided at the next login
	}
	if why := st.failing(c); why != "" && *s.Running {
		o.Problems = append(o.Problems, why)
	}
	return o, exists, nil
}

func (launchdImpl) Desired(_ *resource.Ctx, s *LaunchdServiceSpec) (launchdObserved, error) {
	o := launchdObserved{Enabled: *s.Enabled, Running: *s.Running}
	if s.Plist != "" {
		o.PlistSHA256 = sha256Hex([]byte(s.Plist))
	}
	return o, nil
}

// Preview shows the change to the plist. Without one, it refuses to load a job
// that launchd would not take, unless something changes the file before.
func (launchdImpl) Preview(c *resource.Ctx, s *LaunchdServiceSpec) (resource.Preview, error) {
	if s.Plist == "" && (c.Unsettled || !*s.Running) || s.Plist != "" && ignored(c, "plist_sha256") {
		return resource.Preview{}, nil
	}
	j, ok, err := s.open(c)
	if err != nil || !ok {
		return resource.Preview{}, err
	}
	defer j.dir.Close()
	if s.Plist == "" {
		st, err := j.look(c)
		if err == nil && (!st.Loaded && !st.NoSession && !ignored(c, "running") || st.failing(c) != "" && !ignored(c, "problems")) {
			err = j.loadable(st.Path)
		}
		return resource.Preview{}, err
	}
	f, err := j.read()
	if err != nil {
		return resource.Preview{}, err
	}
	return textPreview(j.path(), f.content, []byte(s.Plist), hides(c, false, j.path())), nil
}

func (launchdImpl) Create(c *resource.Ctx, s *LaunchdServiceSpec, existing *launchdObserved) (launchdData, error) {
	j, err := s.need(c)
	if err != nil {
		return launchdData{}, err
	}
	defer j.dir.Close()
	was, err := j.read()
	if err != nil {
		return launchdData{}, err
	}
	if existing == nil {
		existing = &launchdObserved{}
	}
	return launchdData{HadFile: was.there}, j.apply(c, was, *existing)
}

func (launchdImpl) Update(c *resource.Ctx, s *LaunchdServiceSpec, cur launchdObserved, _ launchdData) error {
	j, err := s.need(c)
	if err != nil {
		return err
	}
	defer j.dir.Close()
	was, err := j.read()
	if err != nil {
		return err
	}
	return j.apply(c, was, cur)
}

// apply writes the plist when it differs from cur, and has launchd hold the job
// as the spec says, loaded anew for a new plist, or when it does not stay up or
// launchd has it from another one.
// was is what is at the plist's path. When a new plist fails, what was there
// goes back, and the job is as it was: a service stays up, and the next apply
// does not adopt what a failed one left.
func (j *launchdJob) apply(c *resource.Ctx, was jobFile, cur launchdObserved) error {
	enabled, running := j.Enabled, j.Running
	if ignored(c, "enabled") {
		enabled = nil
	}
	if ignored(c, "running") {
		running = nil
	}
	if j.Plist != "" {
		other, err := j.other()
		if err != nil {
			return err
		}
		if other != "" {
			return fmt.Errorf("%s has the label %s too, and launchd loads only one of the two at boot or login: delete it first, such as with a file resource with absent = true in depends_on, or omit plist to manage only the state of the job", other, j.Name)
		}
	}
	before, err := j.look(c)
	if err != nil {
		return err
	}
	if j.Plist == "" || cur.PlistSHA256 == sha256Hex([]byte(j.Plist)) {
		if j.Plist != "" && len(cur.Problems) > 0 && j.refused(was) != "" {
			if err := j.write(was.content, j.meta(), was.unloaded); err != nil {
				return err
			}
		}
		path, err := j.source(before)
		if err != nil {
			return err
		}
		again := len(cur.Problems) > 0 && (before.failing(c) != "" || j.outdated(was, before) != "")
		if err := j.converge(c, path, enabled, running, again); err != nil || !was.unloaded {
			return err
		}
		return j.loaded()
	}
	if err := j.makeDir(); err != nil {
		return err
	}
	if err := j.write([]byte(j.Plist), j.meta(), true); err != nil {
		return err // nothing changed
	}
	if err = j.converge(c, j.path(), enabled, running, true); err == nil {
		return j.loaded()
	}
	wasEnabled := !before.Barred
	err = errors.Join(err, j.putBack(was))
	back := j.converge(c, before.Path, &wasEnabled, &before.Loaded, true)
	if back == nil && was.there && was.link == "" {
		back = j.loaded()
	}
	return errors.Join(err, back)
}

// source is the file to load the job from: the spec's, or else the one that
// launchd has it from, or would load.
func (j *launchdJob) source(st jobState) (string, error) {
	switch {
	case j.Plist != "":
		return j.path(), nil
	case filepath.IsAbs(st.Path) || st.Loaded: // launchctl submit makes one without a file
		return st.Path, nil
	}
	return "", fmt.Errorf("no plist in launchd's directories has the label %s: install what provides the job first, in depends_on, or set plist", j.Name)
}

func (launchdImpl) TriggerActions() []resource.TriggerAction {
	return []resource.TriggerAction{
		{Name: triggerRestart, Argument: "restarted_by", Doc: "Loads the job again if it is to run: launchd stops it, reads its plist, and does what that says. A job that waits for its schedule goes on waiting, and is not run. With \"running\" in ignore_changes, a job that is not loaded stays so. A job that tend itself loaded after the change is left alone."},
	}
}

// Trigger loads a job that is to run again, or with running ignored one that is
// loaded. launchd reads a plist only then, so this holds also for one that
// another resource writes.
func (launchdImpl) Trigger(c *resource.Ctx, s *LaunchdServiceSpec, _ string) error {
	running := s.Running
	if ignored(c, "running") {
		running = nil
	} else if !*running {
		return nil
	}
	j, err := s.need(c)
	if err != nil {
		return err
	}
	defer j.dir.Close()
	st, err := j.look(c)
	if err != nil {
		return err
	}
	path, err := j.source(st)
	if err != nil {
		return err
	}
	return j.converge(c, path, nil, running, true)
}

// Deletes: a plist that tend wrote goes with its job, also once plist has left
// the spec.
func (launchdImpl) Deletes(c *resource.Ctx, s *LaunchdServiceSpec, d launchdData) (bool, error) {
	if s.Plist != "" {
		return true, nil
	}
	j, ok, err := s.open(c)
	if err != nil || !ok {
		return false, err
	}
	defer j.dir.Close()
	return j.wrotePlist(c, d)
}

// wrotePlist reports whether the job's file is one tend wrote for this resource
// and no other resource, such as a file, has taken over.
func (j *launchdJob) wrotePlist(c *resource.Ctx, d launchdData) (bool, error) {
	f, err := j.read()
	return f.mine && !d.HadFile && !c.Managed[j.path()] && !forgottenFile(c, j.path()), err
}

// Delete unloads the job and deletes its plist. Without plist it leaves the job
// as it is, unless tend wrote its file while plist was set. A job that
// launchctl disabled is enabled again, as the next one of its name would
// otherwise not load.
func (launchdImpl) Delete(c *resource.Ctx, s *LaunchdServiceSpec, d launchdData) error {
	j, ok, err := s.open(c)
	if err != nil || !ok {
		return err
	}
	defer j.dir.Close()
	if s.Plist == "" {
		if wrote, err := j.wrotePlist(c, d); err != nil || !wrote {
			return err
		}
	}
	if err := j.unload(c); err != nil {
		return err
	}
	if staying(c, j.path()) || forgottenFile(c, j.path()) {
		return nil // another resource's file, which stays
	}
	if err := j.removeFile(); err != nil {
		return err
	}
	other, err := j.other()
	if err != nil {
		return err
	}
	if other != "" {
		c.Logf("%s has the label %s too, and stays: launchd loads the job from it at the next boot or login", other, j.Name)
	}
	st, err := j.look(c)
	if err != nil || !st.Disabled {
		return err
	}
	return j.setBarred(c, false)
}
