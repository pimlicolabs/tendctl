package resources

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/nss"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// SystemdServiceSpec is a systemd unit, optionally with its unit file.
type SystemdServiceSpec struct {
	Name     string `hcl:"name" json:"name" doc:"Unit name. Without a suffix, \".service\" is added."`
	UnitFile string `hcl:"unit_file,optional" json:"unit_file,omitempty" doc:"Content of /etc/systemd/system/<unit>. Omit it to manage only the state of a unit that something else provides, such as a package. When its [Install] section changes and the unit is to start at boot, it is enabled for the new targets, and no longer for those that only the old section named; every other link to it stays, and so do all of them when the new section names none. Taken out of the config, it leaves the file in place until the resource is removed."`
	Enabled  *bool  `hcl:"enabled,optional" json:"enabled,omitempty" doc:"Start at boot. Default true. A unit without an [Install] section, such as one that a timer starts, needs false."`
	Running  *bool  `hcl:"running,optional" json:"running,omitempty" doc:"Keep it running. Default true."`
	User     string `hcl:"user,optional" json:"user,omitempty" doc:"Manage the unit in this user's service manager (systemctl --user) instead of the system's. The user needs lingering enabled. Cannot be combined with unit_file."`
}

func (s *SystemdServiceSpec) Normalize() error {
	if s.Name == "" || strings.ContainsAny(s.Name, "/ ") {
		return fmt.Errorf("name %q must be a unit name, such as \"caddy\"", s.Name)
	}
	if !strings.Contains(s.Name, ".") {
		s.Name += ".service"
	}
	t := true
	if s.Enabled == nil {
		s.Enabled = &t
	}
	if s.Running == nil {
		s.Running = &t
	}
	if s.User != "" {
		if err := checkAccountName("user", s.User); err != nil {
			return err
		}
	}
	if s.User != "" && s.UnitFile != "" {
		return errors.New("unit_file cannot be combined with user: install user units with the tool that ships them, or a file resource")
	}
	return nil
}

func (*SystemdServiceSpec) Retired() map[string]string {
	return map[string]string{"trigger_action": "list what reloads the unit in reloaded_by, and what restarts it in restarted_by"}
}

// unitDir holds the unit files tend writes. Unit tests point it elsewhere.
var unitDir = "/etc/systemd/system"

func (s *SystemdServiceSpec) unitPath() string { return filepath.Join(unitDir, s.Name) }

type unitObserved struct {
	// UnitSHA256 is set when the spec manages the unit file.
	UnitSHA256 string `json:"unit_sha256,omitempty"`
	Enabled    bool   `json:"enabled"`
	Running    bool   `json:"running"`
}

type unitData struct {
	// HadFile is set when something was at the unit file's path before tend
	// managed the unit. Otherwise a file there with tend's mark is one tend
	// wrote for this resource, also when unit_file left the spec since.
	HadFile bool `json:"had_file,omitempty"`
}

type unitImpl struct{}

// SystemdService manages a systemd unit.
var SystemdService = resource.Define[SystemdServiceSpec, unitObserved, unitData]("systemd_service",
	"A systemd unit: its unit file, whether it starts at boot and whether it runs. A new unit file whose unit does not start is taken back. A socket does not start while its service runs: to start, change or restart one, tend stops that service, also one that is not in the config, and starts it again after. Removing it stops, disables and deletes a unit with unit_file, and leaves one without it as it is.",
	false, unitImpl{})

func (unitImpl) NeedsSystemd() {}

// Setting: without a unit file only the unit's state is managed. Whoever
// provides the unit, such as a package, decides whether it is there.
func (unitImpl) Setting(c *resource.Ctx, s *SystemdServiceSpec) bool { return s.UnitFile == "" }

func (unitImpl) ID(s *SystemdServiceSpec) string {
	if s.User != "" {
		return s.Name + " (user " + s.User + ")"
	}
	return s.Name
}

// systemctl runs systemctl against the unit's service manager: the system's,
// or the user's, as the user, through their runtime directory. (systemctl
// --machine=<user>@.host would need systemd 248; EL8 has 239.)
func (s *SystemdServiceSpec) systemctl(c *resource.Ctx, args ...string) (string, error) {
	return s.systemctlEnv(c, nil, args...)
}

// systemctlEnv is systemctl with more variables in its environment.
func (s *SystemdServiceSpec) systemctlEnv(c *resource.Ctx, env []string, args ...string) (string, error) {
	cmd := resource.Command{Name: "systemctl", Args: args, Env: env}
	if s.User != "" {
		u, err := nss.Lookup(s.User)
		if err != nil {
			return "", err
		}
		cmd.Args = append([]string{"--user"}, args...)
		cmd.Env = append([]string{"XDG_RUNTIME_DIR=/run/user/" + u.Uid}, env...)
		cmd.User = s.User
	}
	return c.Run(cmd)
}

// show reads the properties that say what the unit is and does.
func show(c *resource.Ctx, s *SystemdServiceSpec) (map[string]string, error) {
	return s.properties(c, s.Name, "LoadState,UnitFileState,ActiveState,Type,FragmentPath,Names,DropInPaths,NeedDaemonReload")
}

// properties reads properties of any unit. With SELinux, systemd denies access
// to a loaded unit whose file was deleted, until it reads the unit files again.
func (s *SystemdServiceSpec) properties(c *resource.Ctx, unit, names string) (map[string]string, error) {
	args := []string{"show", unit, "-p", names}
	out, err := s.systemctl(c, args...)
	if err != nil && s.User == "" && strings.Contains(resource.Printed(err), "Access denied") {
		if err := daemonReload(c); err != nil {
			return nil, err
		}
		out, err = s.systemctl(c, args...)
	}
	if err != nil {
		return nil, err
	}
	props := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			props[k] = v
		}
	}
	return props, nil
}

// showReloaded is show for a unit that is about to be changed. When its file
// or a drop-in is newer than what systemd read, such as one that a file
// resource just wrote, systemd reads them again first: a restart alone would
// run what it read before.
func showReloaded(c *resource.Ctx, s *SystemdServiceSpec) (map[string]string, error) {
	props, err := show(c, s)
	if err != nil {
		return nil, err
	}
	if props["NeedDaemonReload"] != "yes" {
		if unread, err := unreadDropIn(c, s, props); err != nil || !unread {
			return props, err
		}
	}
	if _, err := s.systemctl(c, "daemon-reload"); err != nil {
		return nil, err
	}
	return show(c, s)
}

// unreadDropIn reports whether the unit with these properties has a drop-in
// that systemd did not read. systemd 257 and later look on disk for
// NeedDaemonReload, as this does, and so does 239. Those between look only in
// the directories that were there when they last read the unit files, and miss
// a drop-in whose directory is new too.
func unreadDropIn(c *resource.Ctx, s *SystemdServiceSpec, props map[string]string) (bool, error) {
	dirs, err := unitPath(c, s)
	if err != nil {
		return false, err
	}
	var paths []string // the directories of drop-ins, in systemd's order
	add := func(names ...string) {
		for _, dir := range dirs {
			for _, name := range names {
				paths = append(paths, filepath.Join(dir, name+".d"))
			}
		}
	}
	add(dropInNames(s.Name)...)
	for _, alias := range showList(props["Names"]) {
		add(dropInNames(alias)...)
	}
	add(strings.TrimPrefix(filepath.Ext(s.Name), ".")) // for all units of the type

	read := showList(props["DropInPaths"])
	seen := map[string]bool{} // a file hides those of its name in later directories
	for _, path := range paths {
		dir, err := filepath.EvalSymlinks(path) // as DropInPaths has it
		if err != nil {
			continue // most are not there, and systemd passes over the others too
		}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			name := e.Name()
			if seen[name] || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".conf") {
				continue
			}
			seen[name] = true
			if !slices.Contains(read, filepath.Join(dir, name)) {
				return true, nil
			}
		}
	}
	return false, nil
}

// dropInNames returns the names under which a unit can have a directory of
// drop-ins, as systemd.unit(5) has them: its own, its template's, and those cut
// off after a dash, such as a-.service for a-b.service.
func dropInNames(unit string) []string {
	names := []string{unit}
	suffix := filepath.Ext(unit)
	prefix, instance, _ := strings.Cut(strings.TrimSuffix(unit, suffix), "@")
	if instance != "" {
		names = append(names, dropInNames(prefix+"@"+suffix)...)
		suffix = "@" + instance + suffix
	}
	if i := strings.LastIndex(strings.TrimSuffix(prefix, "-"), "-"); i > 0 {
		names = append(names, dropInNames(prefix[:i+1]+suffix)...)
	}
	return names
}

// unitPath returns the directories that the unit's service manager reads unit
// files and drop-ins from, the first ones before the others.
func unitPath(c *resource.Ctx, s *SystemdServiceSpec) ([]string, error) {
	out, err := s.systemctl(c, "show", "-p", "UnitPath")
	return showList(strings.TrimPrefix(strings.TrimSpace(out), "UnitPath=")), err
}

// showList splits a list that systemctl show printed. Newer ones quote an item
// with a backslash, as in the name of a mount.
func showList(value string) []string {
	return strings.Fields(strings.NewReplacer(`"`, "", `\\`, `\`).Replace(value))
}

// OwnedFiles keeps the unit file a purging directory would otherwise
// delete.
func (unitImpl) OwnedFiles(c *resource.Ctx, s *SystemdServiceSpec) ([]string, error) {
	if s.UnitFile == "" {
		return nil, nil
	}
	return []string{s.unitPath()}, nil
}

// HidesFile: a unit file in unitDir hides one of its name, or for an instance
// of its template's, in the other directories systemd reads, such as a
// package's or those of transient units and of what generators wrote. It also
// hides an init script of its name, for which systemd generates a unit only
// while there is no other. A mount, a swap or a slice can be there without any
// file.
func (unitImpl) HidesFile(c *resource.Ctx, s *SystemdServiceSpec) (bool, error) {
	switch filepath.Ext(s.Name) {
	case ".mount", ".swap", ".slice":
		return true, nil
	}
	dirs, err := unitPath(c, s)
	if err != nil {
		return false, err
	}
	var paths []string
	for _, dir := range dirs {
		for _, name := range fileNames(s.Name) {
			paths = append(paths, filepath.Join(dir, name))
		}
	}
	if script, ok := strings.CutSuffix(s.Name, ".service"); ok {
		for _, dir := range []string{"/etc/init.d", "/etc/rc.d/init.d"} {
			paths = append(paths, filepath.Join(dir, script), filepath.Join(dir, script+".sh"))
		}
	}
	for _, path := range paths {
		if path == s.unitPath() {
			continue
		}
		if fi, err := lstat(path); err != nil || fi != nil {
			return fi != nil, err
		}
	}
	return false, nil
}

func (unitImpl) Read(c *resource.Ctx, s *SystemdServiceSpec) (unitObserved, bool, error) {
	var o unitObserved
	fileExists := false
	if s.UnitFile != "" {
		sum, err := sha256File(s.unitPath())
		switch {
		case err == nil:
			o.UnitSHA256, fileExists = sum, true
		case !errors.Is(err, os.ErrNotExist):
			return o, false, err
		}
	}
	// A user's unit cannot exist before the user does. Once the user
	// exists, reading it needs their service manager running: lingering.
	if s.User != "" {
		if _, err := nss.Lookup(s.User); resource.UserMissing(err) {
			return o, false, nil
		} else if err != nil {
			return o, false, err
		}
	}
	props, err := show(c, s)
	if err != nil {
		return o, false, err
	}
	if props["LoadState"] == "not-found" && !fileExists {
		return o, false, nil
	}
	o.Enabled = startsAtBoot(props)
	o.Running = unitActive(props)
	return o, true, nil
}

// startsAtBoot reports whether a unit with these properties starts at boot.
func startsAtBoot(props map[string]string) bool { return props["UnitFileState"] == "enabled" }

// unitActive reports whether a unit with these properties runs.
func unitActive(props map[string]string) bool {
	return props["ActiveState"] == "active" || props["ActiveState"] == "reloading"
}

// unitUp reports whether a unit with these properties is to be restarted for a
// change: it runs, or it is starting and may have read what was there before.
// A oneshot is activating while it does its work: its next run has the change.
func unitUp(props map[string]string) bool {
	return unitActive(props) || props["ActiveState"] == "activating" && props["Type"] != "oneshot"
}

func (unitImpl) Desired(c *resource.Ctx, s *SystemdServiceSpec) (unitObserved, error) {
	o := unitObserved{Enabled: *s.Enabled, Running: *s.Running}
	if s.UnitFile != "" {
		o.UnitSHA256 = sha256Hex([]byte(s.UnitFile))
	}
	return o, nil
}

// Preview fails the plan for a unit that is to start at boot and has nothing to
// enable. One that the apply may still give something passes: convergeUnit looks
// again.
func (unitImpl) Preview(c *resource.Ctx, s *SystemdServiceSpec) (resource.Preview, error) {
	if !*s.Enabled || ignored(c, "enabled") {
		return resource.Preview{}, nil
	}
	var can bool
	var err error
	if s.UnitFile != "" {
		can, err = sectionEnables(c, s.Name, []byte(s.UnitFile))
	} else if can = c.Unsettled; !can { // such as by a new version of its package
		can, err = canEnable(c, s)
	}
	if !can && err == nil {
		can, err = othersEnable(c, s)
	}
	if !can && err == nil {
		err = errNothingToEnable(s)
	}
	return resource.Preview{}, err
}

func errNothingToEnable(s *SystemdServiceSpec) error {
	return fmt.Errorf("%s has nothing to enable: set enabled = false, or give the unit an [Install] section with a WantedBy=", s.Name)
}

// canEnable reports whether the unit on the host is enabled, or systemctl enable
// has something to do for it: without that, enable ends without an error.
func canEnable(c *resource.Ctx, s *SystemdServiceSpec) (bool, error) {
	// show can have the state from before a file or a link of the unit changed.
	state, err := s.systemctl(c, "is-enabled", s.Name)
	if resource.Interrupted(err) {
		return false, err
	}
	switch strings.TrimSpace(state) {
	case "disabled", "static", "indirect", "linked", "linked-runtime", "enabled-runtime":
	default:
		// Enabled, or enabling it fails and says why. An init script ends up here too:
		// systemctl, which can enable it, prints a notice before its state.
		return true, nil
	}
	// Each of these can have something to enable or nothing, so its file and its
	// drop-ins decide. An instance that a package's link starts is static, a unit
	// with an alias made by hand is indirect, and one whose file is linked from
	// elsewhere is linked until it is enabled, all three also with a target. One
	// whose only alias is its own name is disabled. By itself cat shows what systemd
	// has read, not a drop-in, or a file that hides a package's, that came since.
	// With this variable it looks on disk, as is-enabled does.
	text, err := s.systemctlEnv(c, []string{"SYSTEMCTL_INSTALL_CLIENT_SIDE=1"}, "cat", s.Name)
	if err != nil {
		return false, err
	}
	return sectionEnables(c, s.Name, []byte(text))
}

// othersEnable reports whether something beside the unit file enables the unit, or
// may: a drop-in or a link, or without unit_file a file of the unit. Of what other
// resources have there, a plan knows only what a file resource writes. Without
// unit_file, canEnable went by what is on the host, which only a resource that the
// service depends on (c.Unsettled) or a removal can change; for a new unit file,
// the drop-ins and links on the host count too.
func othersEnable(c *resource.Ctx, s *SystemdServiceSpec) (bool, error) {
	paths := slices.Collect(maps.Keys(c.Managed))
	if s.UnitFile != "" {
		for path := range linksIn(unitDir) {
			if strings.HasSuffix(path, "/"+s.Name) {
				return true, nil
			}
		}
		dirs, err := unitPath(c, s)
		if err != nil {
			return false, err
		}
		for _, dir := range dirs {
			dropIns, _ := filepath.Glob(filepath.Join(dir, "*.d", "*.conf")) // fails for a bad pattern alone
			paths = append(paths, dropIns...)
		}
	}
	names := fileNames(s.Name)
	for _, path := range paths {
		name := filepath.Base(path)
		of, dropIn := strings.CutSuffix(filepath.Base(filepath.Dir(path)), ".d")
		if dropIn && strings.HasSuffix(name, ".conf") {
			name = of
		}
		if !slices.Contains(names, name) || s.UnitFile != "" && path == s.unitPath() {
			continue
		}
		text, known := c.Files[path]
		if !known && (s.UnitFile != "" && c.Managed[path] || c.Leaving[path]) {
			return true, nil
		} else if !known {
			text, _ = os.ReadFile(path)
		}
		if enables, err := sectionEnables(c, s.Name, text); enables || err != nil {
			return enables, err
		}
	}
	return false, nil
}

// fileNames returns the names that a unit's file can have: its own, and that of
// its template.
func fileNames(unit string) []string {
	if prefix, instance, ok := strings.Cut(unit, "@"); ok {
		return []string{unit, prefix + "@" + filepath.Ext(instance)}
	}
	return []string{unit}
}

func (unitImpl) Create(c *resource.Ctx, s *SystemdServiceSpec, existing *unitObserved) (unitData, error) {
	fi, err := lstat(s.unitPath())
	if err != nil {
		return unitData{}, err
	}
	var cur unitObserved
	if existing != nil {
		cur = *existing
	}
	return unitData{HadFile: fi != nil}, applyUnit(c, s, cur, *s.Enabled)
}

// applyUnit writes the unit file when it differs from cur, and sets the
// unit's state. A running unit whose file changed is restarted, and with
// relink one that is enabled gets the links of a changed [Install] section.
// When that fails, the file that was there goes back, or none, with the links
// there were, and the unit runs as cur shows it: a service stays up, and the
// next apply does not adopt what a failed one left.
func applyUnit(c *resource.Ctx, s *SystemdServiceSpec, cur unitObserved, relink bool) error {
	if s.UnitFile == "" || cur.UnitSHA256 == sha256Hex([]byte(s.UnitFile)) {
		return convergeUnit(c, s, nil)
	}
	change := &unitChange{undo: func() error { return nil }}
	if relink {
		old, err := currentUnitFile(c, s)
		if err != nil {
			return err
		}
		if err := change.compareInstall(c, s.Name, old, []byte(s.UnitFile)); err != nil {
			return err
		}
	}
	if isSocket(s.Name) {
		props, err := s.properties(c, s.Name, "Accept,Triggers")
		if err != nil {
			return err
		}
		change.services = socketServices(props)
	}
	putBack, err := saveUnitFile(s.unitPath())
	if err != nil {
		return err
	}
	if err := writeUnitFile(s); err != nil {
		return err // nothing changed
	}
	if err = daemonReload(c); err == nil {
		err = convergeUnit(c, s, change)
	}
	if err == nil {
		return nil
	}
	halted := haltUnit(c, s)
	replaced := replaceUnitFile(c, s, func() error { return errors.Join(change.undo(), putBack()) }, cur.Enabled, cur.Running)
	return errors.Join(err, halted, replaced, startAgain(c, s, change.stopped))
}

// unitChange is what a new unit file changes about the links that enable its
// unit. systemd makes them from [Install] only when a unit is enabled, and
// any link is enough for it to call a unit enabled.
type unitChange struct {
	// relink is set when a unit that is enabled is to be enabled again.
	relink bool
	// stale are the links that the old file's section made, and the new one's
	// does not.
	stale []string
	// undo puts the links back as they were.
	undo func() error
	// services are those that a socket starts with the old file. They have its
	// address open.
	services []string
	// stopped are the units that stopped for a socket to start.
	stopped []string
}

// alsoLines finds the Also= lines of a unit file, with those that continue
// them: they enable other units, with the links of those units' own files.
var alsoLines = regexp.MustCompile(`(?m)^[ \t]*Also[ \t]*=(?:.*\\\n)*.*$`)

// compareInstall sets relink when the [Install] sections of two files of the
// unit differ in what they enable. A new one that names no target or alias
// does not count: without the old links the unit would not start at boot,
// which it is to do. An empty old file, or none, made no links.
func (ch *unitChange) compareInstall(c *resource.Ctx, unit string, old, new []byte) error {
	if len(old) == 0 {
		return nil
	}
	before, err := sectionLinks(c, unit, old)
	if err != nil {
		return err
	}
	after, err := sectionLinks(c, unit, new)
	if err != nil || after == nil {
		ch.relink = true // enabling the unit works, or fails and says why
		return err
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			ch.stale = append(ch.stale, path)
		}
	}
	same := len(ch.stale) == 0 && len(before) == len(after) &&
		slices.EqualFunc(alsoLines.FindAll(old, -1), alsoLines.FindAll(new, -1), bytes.Equal)
	ch.relink = len(after) > 0 && !same
	return nil
}

// sectionLinks returns the links that enabling a unit with this file makes, as
// linksIn does, or nil when systemctl refuses the file. systemctl makes them,
// in an empty root: it alone knows the specifiers and names it takes.
//
// An alias of the unit's own name does not count, as it starts nothing. systemd 239
// makes a link for it, for which the file has to be out of the way, where a
// package's is. Newer ones make none.
func sectionLinks(c *resource.Ctx, unit string, file []byte) (map[string]string, error) {
	root, err := os.MkdirTemp("", "tend-unit-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	dir := filepath.Join(root, "usr/lib/systemd/system")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, unit), alsoLines.ReplaceAll(file, nil), 0o644); err != nil {
		return nil, err
	}
	if _, err := c.Exec("systemctl", "--root="+root, "enable", unit); resource.Interrupted(err) {
		return nil, err
	} else if err != nil {
		c.Logf("cannot tell the links of an [Install] section of %s: %v", unit, err)
		return nil, nil
	}
	links := linksIn(filepath.Join(root, "etc/systemd/system"))
	delete(links, unit)
	return links, nil
}

// sectionEnables reports whether enabling the unit makes a link for the [Install]
// section of this file or drop-in. One that systemctl refuses counts: enabling the
// unit fails then, and says why.
func sectionEnables(c *resource.Ctx, unit string, file []byte) (bool, error) {
	if !bytes.Contains(file, []byte("[Install]")) {
		return false, nil
	}
	links, err := sectionLinks(c, unit, file)
	return links == nil || len(links) > 0, err
}

// linksIn returns the links in a directory of units that enable units: each
// one's target, by its path in the directory.
func linksIn(dir string) map[string]string {
	links := map[string]string{}
	for _, pattern := range []string{"*", "*.wants/*", "*.requires/*", "*.upholds/*"} {
		paths, _ := filepath.Glob(filepath.Join(dir, pattern)) // fails for a bad pattern alone
		for _, path := range paths {
			if target, err := os.Readlink(path); err == nil {
				links[strings.TrimPrefix(path, dir+"/")] = target
			}
		}
	}
	return links
}

// setEnabled enables or disables the unit, and records how to undo what that
// does to the links. One that is enabled gets the links of its new file, also
// where one leads to another unit, such as an alias that moves. Only then do
// the stale ones go, so that it starts at boot also when tend is killed in
// between, and systemctl makes again those that a drop-in names.
func (ch *unitChange) setEnabled(c *resource.Ctx, s *SystemdServiceSpec, was bool) error {
	before := linksIn(unitDir)
	args := []string{"enable", s.Name}
	if !*s.Enabled {
		args = []string{"disable", s.Name}
	} else if was {
		args = []string{"enable", "--force", s.Name}
	}
	_, err := s.systemctl(c, args...)
	if was && *s.Enabled && err == nil && len(ch.stale) > 0 {
		for _, path := range ch.stale {
			// A link by another name, an alias, can be another unit's by now.
			if filepath.Base(path) == s.Name || filepath.Base(before[path]) == s.Name {
				err = errors.Join(err, removeUnitLink(c, path))
			}
		}
		if err == nil {
			_, err = s.systemctl(c, args...)
		}
	}
	after := linksIn(unitDir)
	ch.undo = func() error {
		var errs []error
		for path, target := range after {
			if before[path] != target {
				errs = append(errs, removeUnitLink(c, path))
			}
		}
		for path, target := range before {
			if after[path] != target {
				path = filepath.Join(unitDir, path)
				errs = append(errs, os.MkdirAll(filepath.Dir(path), 0o755), os.Symlink(target, path))
			}
		}
		return errors.Join(errs...)
	}
	return err
}

// removeUnitLink removes a link in unitDir, and its directory when that is
// empty then, as systemctl disable does. What another resource manages stays.
func removeUnitLink(c *resource.Ctx, path string) error {
	path = filepath.Join(unitDir, path)
	if staying(c, path) || forgottenFile(c, path) {
		return nil
	}
	if err := removeFile(path); err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != unitDir && !staying(c, dir) {
		os.Remove(dir) // fails while it holds others
	}
	return nil
}

// currentUnitFile is the content of the unit's file: the one at tend's path, or
// else the one that it will hide, such as a package's. It is empty when there
// is none.
func currentUnitFile(c *resource.Ctx, s *SystemdServiceSpec) ([]byte, error) {
	content, err := os.ReadFile(s.unitPath())
	if !errors.Is(err, os.ErrNotExist) {
		return content, err
	}
	props, err := show(c, s)
	if err != nil || props["FragmentPath"] == "" {
		return nil, err
	}
	content, err = os.ReadFile(props["FragmentPath"])
	if errors.Is(err, os.ErrNotExist) {
		err = nil // deleted since systemd read it
	}
	return content, err
}

// saveUnitFile reads what is at path, a file, a link or nothing, and returns
// what puts it back once tend wrote another file there.
func saveUnitFile(path string) (putBack func() error, err error) {
	fi, err := lstat(path)
	switch {
	case err != nil:
		return nil, err
	case fi == nil:
		return func() error { return removeFile(path) }, nil
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(path)
		return func() error { return errors.Join(removeFile(path), os.Symlink(target, path)) }, err
	}
	content, err := os.ReadFile(path)
	return func() error { return writeFile(path, content, statMeta(fi), nil, "") }, err
}

// writeUnitFile writes the unit file, marked as tend's when it is new.
func writeUnitFile(s *SystemdServiceSpec) error {
	fi, err := lstat(s.unitPath())
	if err != nil {
		return err
	}
	if err := writeFile(s.unitPath(), []byte(s.UnitFile), meta{Mode: "0644", Owner: "root", Group: "root"}, nil, ""); err != nil || fi != nil {
		return err
	}
	f, err := os.Open(s.unitPath())
	if err != nil {
		return err
	}
	defer f.Close()
	return markCreated(f)
}

// convergeUnit sets whether the unit starts at boot and runs; without Running
// it neither starts nor stops it. change is what a new unit file changes, or
// nil when the file did not change: a unit that is up is restarted for it.
func convergeUnit(c *resource.Ctx, s *SystemdServiceSpec, change *unitChange) error {
	props, err := showReloaded(c, s)
	if err != nil {
		return err
	}
	restart := change != nil
	if !restart {
		change = &unitChange{}
	}
	if enabled := startsAtBoot(props); enabled != *s.Enabled || enabled && change.relink {
		if !enabled {
			if can, err := canEnable(c, s); err != nil {
				return err
			} else if !can {
				return errNothingToEnable(s)
			}
		}
		if err := change.setEnabled(c, s, enabled); err != nil {
			return err
		}
	}
	switch {
	case restart && unitUp(props) && (s.Running == nil || *s.Running):
		c.Started = true
		change.stopped, err = startUnit(c, s, "restart", change.services)
	case s.Running == nil:
	case *s.Running && !unitActive(props):
		// For one that is starting already, a start only waits for it.
		c.Started = props["ActiveState"] != "activating"
		change.stopped, err = startUnit(c, s, "start", change.services)
	case !*s.Running && unitActive(props):
		_, err = s.systemctl(c, "stop", s.Name)
	}
	if err != nil && restart {
		return err // the old file goes back first
	}
	return errors.Join(err, startAgain(c, s, change.stopped))
}

// startUnit starts or restarts the unit. systemd does not start a socket while a
// service of it runs, except that a restart takes along one that requires the
// socket. Any other stops for it, and so does one of services, which the socket
// started before. startUnit returns the units that ran and may have stopped, for
// startAgain.
func startUnit(c *resource.Ctx, s *SystemdServiceSpec, verb string, services []string) (stopped []string, err error) {
	var stop []string
	if isSocket(s.Name) {
		if stop, stopped, err = heldBy(c, s, services); err != nil {
			return nil, err
		}
	}
	if _, err = s.systemctl(c, verb, s.Name); err == nil {
		return nil, nil
	} else if len(stop) == 0 || resource.Interrupted(err) {
		return stopped, err
	}
	c.Logf("stopping %s: %s does not start while its service runs", strings.Join(stop, ", "), s.Name)
	if _, err = s.systemctl(c, append([]string{"stop"}, stop...)...); err != nil {
		return stopped, err
	}
	// The start that systemd refused counts for the limit of 5 in 10 s.
	if _, err = s.systemctl(c, "reset-failed", s.Name); err == nil {
		_, err = s.systemctl(c, "start", s.Name)
	}
	return stopped, err
}

// startAgain starts what stopped for a socket, each on its own: newer systemctl
// starts none of several when it cannot start one.
func startAgain(c *resource.Ctx, s *SystemdServiceSpec, units []string) error {
	var errs []error
	for _, unit := range units {
		c.Logf("starting %s again", unit)
		_, err := s.systemctl(c, "start", unit)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func isSocket(unit string) bool { return filepath.Ext(unit) == ".socket" }

// socketServices returns the services that a socket with these properties starts.
// With Accept, an instance serves one connection, such as the one tend came
// through: it does not have the socket, and does not keep it from starting.
func socketServices(props map[string]string) []string {
	return slices.DeleteFunc(showList(props["Triggers"]), func(unit string) bool {
		return props["Accept"] == "yes" && strings.Contains(unit, "@")
	})
}

// heldBy returns what has to stop for the socket to start: its services, with
// those given, and their other sockets, which could start them again at once. ran
// is what runs of these and of the units that stop with them. Sockets come first
// in both, as one starts only before its service.
func heldBy(c *resource.Ctx, s *SystemdServiceSpec, services []string) (stop, ran []string, err error) {
	add := func(list []string, unit string) []string {
		if isSocket(unit) {
			return slices.Insert(list, 0, unit)
		}
		return append(list, unit)
	}
	units := append([]string{s.Name}, services...)
	for i := 0; i < len(units); i++ {
		unit := units[i]
		props, err := s.properties(c, unit, "ActiveState,Type,Accept,Triggers,TriggeredBy,RequiredBy,RequisiteOf,BoundBy,ConsistsOf")
		if err != nil {
			return nil, nil, err
		}
		service := slices.Contains(services, unit)
		down := props["ActiveState"] == "inactive" || props["ActiveState"] == "failed"
		if service && down {
			continue
		}
		if i > 0 && !down && (service || isSocket(unit)) {
			stop = add(stop, unit)
		}
		if i > 0 && unitUp(props) {
			ran = add(ran, unit)
		}
		// These stop when the unit does.
		with := showList(strings.Join([]string{props["RequiredBy"], props["RequisiteOf"], props["BoundBy"], props["ConsistsOf"]}, " "))
		for _, by := range showList(props["TriggeredBy"]) {
			if isSocket(by) {
				with = append(with, by)
			}
		}
		if isSocket(unit) {
			started := socketServices(props)
			services, with = append(services, started...), append(with, started...)
		}
		for _, unit := range with {
			if !slices.Contains(units, unit) {
				units = append(units, unit)
			}
		}
	}
	return stop, ran, nil
}

// Update leaves an attribute that cur shows as converged as it is on the
// host: with ignore_changes, someone else may have stopped the unit or
// disabled it.
func (unitImpl) Update(c *resource.Ctx, s *SystemdServiceSpec, cur unitObserved, _ unitData) error {
	props, err := show(c, s)
	if err != nil {
		return err
	}
	live := unitObserved{UnitSHA256: cur.UnitSHA256, Enabled: startsAtBoot(props), Running: unitActive(props)}
	want := *s
	if cur.Enabled == *s.Enabled {
		want.Enabled = &live.Enabled
	}
	if cur.Running == *s.Running {
		want.Running, live.Running = nil, unitUp(props)
	}
	_, ignored := c.Ignored["enabled"]
	return applyUnit(c, &want, live, *s.Enabled && !ignored)
}

const (
	triggerReload  = "reload"
	triggerRestart = "restart"
)

func (unitImpl) TriggerActions() []resource.TriggerAction {
	const but = " With \"running\" in ignore_changes, a stopped unit stays stopped. A unit that tend itself started or restarted after the change is left alone."
	return []resource.TriggerAction{
		{Name: triggerReload, Argument: "reloaded_by", Doc: "Reloads the unit if it is to run, so that its main process stays. It needs an ExecReload." + but},
		{Name: triggerRestart, Argument: "restarted_by", Doc: "Restarts the unit if it is to run." + but},
	}
}

// Trigger restarts or reloads a unit that is to run, or with running ignored
// one that is up. A unit to run that is down was stopped by an earlier
// resource of the same run, such as for a migration: it starts again.
func (unitImpl) Trigger(c *resource.Ctx, s *SystemdServiceSpec, action string) error {
	_, ignored := c.Ignored["running"]
	if !ignored && !*s.Running {
		return nil
	}
	props, err := showReloaded(c, s)
	if err != nil || ignored && !unitUp(props) {
		return err
	}
	// systemd reloads only an active unit: for one that is starting, a reload
	// just waits for the start.
	if action == triggerReload && unitActive(props) {
		_, err = s.systemctl(c, "reload", s.Name)
		return err
	}
	stopped, err := startUnit(c, s, "restart", nil)
	return errors.Join(err, startAgain(c, s, stopped))
}

// Delete stops, disables and deletes the unit. Without unit_file it leaves
// the unit as it is, unless tend wrote its file while unit_file was set: that
// file goes, and a unit the file hid, such as a package's, takes over the
// state.
func (unitImpl) Delete(c *resource.Ctx, s *SystemdServiceSpec, d unitData) error {
	enabled, running := false, false
	if s.UnitFile == "" {
		if wrote, err := s.wroteUnit(c, d); err != nil || !wrote {
			return err
		}
		enabled, running = *s.Enabled, *s.Running
	} else if fi, err := lstat(s.unitPath()); err != nil {
		return err
	} else if fi == nil {
		// Deleted by hand. Newer systemd (252 does, 249 does not) neither
		// disables nor stops a unit without its file.
		if err := os.WriteFile(s.unitPath(), []byte(s.UnitFile), 0o644); err != nil {
			return err
		}
		if err := daemonReload(c); err != nil {
			return err
		}
	}
	if err := stopUnit(c, s); err != nil {
		return err
	}
	if staying(c, s.unitPath()) || forgottenFile(c, s.unitPath()) {
		return nil // another resource's file, which stays
	}
	return replaceUnitFile(c, s, func() error { return removeFile(s.unitPath()) }, enabled, running)
}

// wroteUnit reports whether the unit's file is one tend wrote for this
// resource and no other resource, such as a file, has taken over.
func (s *SystemdServiceSpec) wroteUnit(c *resource.Ctx, d unitData) (bool, error) {
	if s.User != "" || d.HadFile || c.Managed[s.unitPath()] || forgottenFile(c, s.unitPath()) {
		return false, nil
	}
	if fi, err := lstat(s.unitPath()); err != nil || fi == nil {
		return false, err
	}
	return createdByTend(s.unitPath())
}

// forgottenFile reports whether a resource whose removal leaves the file at
// path as it is (on_remove = "forget") had it: such a path is in c.Declared
// alone, not in c.Managed.
func forgottenFile(c *resource.Ctx, path string) bool {
	return !c.Absent[path] && slices.ContainsFunc([]string{"file", "download", "symlink"}, func(typ string) bool { return declared(c, typ, path) })
}

// replaceUnitFile changes the file of a stopped unit with edit, and gives the
// unit that is there then, if any, the state. One with nothing to enable only
// runs.
func replaceUnitFile(c *resource.Ctx, s *SystemdServiceSpec, edit func() error, enabled, running bool) error {
	if err := edit(); err != nil {
		return err
	}
	if err := daemonReload(c); err != nil {
		return err
	}
	c.Exec("systemctl", "reset-failed", s.Name)
	if !enabled && !running {
		return nil
	}
	left := *s
	left.UnitFile, left.Enabled, left.Running = "", &enabled, &running
	if _, exists, err := (unitImpl{}).Read(c, &left); err != nil || !exists {
		return err
	}
	if enabled {
		can, err := canEnable(c, &left)
		if err != nil {
			return err
		}
		enabled = can
	}
	return convergeUnit(c, &left, nil)
}

// stopUnit stops and disables the unit. It fails when the unit still runs;
// one that is gone is no error.
func stopUnit(c *resource.Ctx, s *SystemdServiceSpec) error {
	if err := haltUnit(c, s); err != nil {
		return err
	}
	if _, err := s.systemctl(c, "disable", s.Name); resource.Interrupted(err) {
		return err
	}
	return nil
}

// haltUnit stops the unit, as stopUnit does, and leaves its links. (disable
// --now does not say on every systemd that the stop failed: 255 does not.)
func haltUnit(c *resource.Ctx, s *SystemdServiceSpec) error {
	if _, err := s.systemctl(c, "stop", s.Name); resource.Interrupted(err) {
		return err // systemd goes on stopping it
	} else if err != nil {
		if props, showErr := show(c, s); showErr == nil && props["ActiveState"] == "active" {
			return err
		}
	}
	return nil
}

// systemdRunDir is the directory systemd makes when it boots the host,
// which sd_booted(3) checks. Unit tests point it elsewhere.
var systemdRunDir = "/run/systemd/system"

// systemdBooted reports whether systemd runs this host, as sd_booted(3)
// decides: /run/systemd/system is a directory. Containers without
// systemd have none, so types that tell a daemon about the files they
// wrote skip it there.
func systemdBooted() bool {
	fi, err := os.Stat(systemdRunDir)
	return err == nil && fi.IsDir()
}

// daemonReload makes systemd read unit files and /etc/fstab again, so the
// units it generates match them. Without systemd (containers) it does
// nothing: the next systemctl call that needs systemd fails with its own
// message.
func daemonReload(c *resource.Ctx) error {
	if !systemdBooted() {
		return nil
	}
	_, err := c.Exec("systemctl", "daemon-reload")
	return err
}

// stopRunning stops unit when it runs, and does nothing otherwise. It makes
// a daemon that caches a file tend wrote read it again: the next request,
// a command or a D-Bus call, starts it, and it reads the file then. A
// stop, not a restart: restarts count against systemd's start limit (5 in
// 10 s), which a few changes in a row reach, and a restarted daemon runs
// on for its idle timeout, so the next change restarts it again; and
// before systemd 255 try-restart fails on a masked unit, while stop works
// on one. Callers check systemdBooted first.
func stopRunning(c *resource.Ctx, unit string) error {
	if _, err := c.Exec("systemctl", "is-active", "--quiet", unit); resource.Interrupted(err) {
		return err
	} else if err != nil {
		return nil
	}
	_, err := c.Exec("systemctl", "stop", unit)
	return err
}
