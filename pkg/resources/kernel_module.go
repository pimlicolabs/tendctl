package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// KernelModuleSpec is a kernel module, loaded now and at every boot, or
// unloaded and blocked.
type KernelModuleSpec struct {
	Name   string            `hcl:"name" json:"name" doc:"The module's name as /proc/modules lists it, such as \"br_netfilter\": letters, digits and \"_\". Not an alias."`
	Params map[string]string `hcl:"params,optional" json:"params,omitempty" doc:"Parameters passed whenever the module loads, such as { numdummies = 2 }. If the module is loaded already they take effect at its next load, such as the next boot. Not for a module built into the kernel."`
	Absent bool              `hcl:"absent,optional" json:"absent,omitempty" doc:"Make sure the module is not loaded and cannot be: tend unloads it with rmmod, leaving the modules it pulled in loaded, and writes /etc/modprobe.d/tend-<name>.conf with \"blacklist <name>\" and \"install <name> /bin/false\". kmod runs only the first install command it reads for a module: tend fails when a file read before its own gives the module one that loads anything. Removing the resource deletes that file and loads the module again if it was loaded before. Excludes params."`
}

var (
	// moduleNamePattern is a module's name as the kernel lists it: kmod
	// reads "-" as "_", so a name with "-" would be a second ID for the
	// module. MODULE_NAME_LEN is 56 with the NUL.
	moduleNamePattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,55}$`)
	// moduleParamPattern is a parameter's name, a C identifier. The kernel
	// reads "-" as "_" in it too.
	moduleParamPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func (s *KernelModuleSpec) Normalize() error {
	if !moduleNamePattern.MatchString(s.Name) {
		if canon := strings.ReplaceAll(s.Name, "-", "_"); canon != s.Name && moduleNamePattern.MatchString(canon) {
			return fmt.Errorf("name %q: write %q, as the kernel lists it", s.Name, canon)
		}
		return fmt.Errorf("name %q must be a module name, such as \"br_netfilter\"", s.Name)
	}
	if len(s.Params) == 0 {
		s.Params = nil
	}
	if s.Absent && s.Params != nil {
		return errors.New("absent excludes params")
	}
	for _, k := range slices.Sorted(maps.Keys(s.Params)) {
		if !moduleParamPattern.MatchString(k) {
			if canon := strings.ReplaceAll(k, "-", "_"); canon != k && moduleParamPattern.MatchString(canon) {
				return fmt.Errorf("params: write %q, not %q", canon, k)
			}
			return fmt.Errorf("params: %q must be a parameter name", k)
		}
		if v := s.Params[k]; !moduleParamValue(v) {
			return fmt.Errorf("params.%s: %q must not be empty or contain spaces, quotes, backslashes or control characters", k, v)
		}
	}
	return nil
}

// moduleParamValue reports whether v can be written unquoted on an options
// line, as one argument the kernel reads back as it is.
func moduleParamValue(v string) bool {
	return v != "" && !strings.ContainsFunc(v, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || r == '"' || r == '\\'
	})
}

// Where kernel_module keeps its files, and where the kernel shows loaded
// modules. Unit tests point them elsewhere.
var (
	modulesLoadDir = "/etc/modules-load.d"
	modprobeDir    = "/etc/modprobe.d"
	sysModuleDir   = "/sys/module"
	// kernelModulesDir has a directory for each installed kernel's
	// release, and bootDir the kernels' initramfs images.
	kernelModulesDir = "/lib/modules"
	bootDir          = "/boot"
)

// moduleLoadPath lists the module for systemd-modules-load at boot.
func moduleLoadPath(name string) string {
	return filepath.Join(modulesLoadDir, "tend-"+name+".conf")
}

// moduleOptionsPath holds the module's parameters, or its block. "tend-"
// sorts after the distributions' files, so kmod reads its values last.
func moduleOptionsPath(name string) string {
	return filepath.Join(modprobeDir, "tend-"+name+".conf")
}

// modulePaths are both files, in the order Create backs them up.
func modulePaths(name string) []string {
	return []string{moduleLoadPath(name), moduleOptionsPath(name)}
}

// moduleBlockContent keeps a module from loading: systemd-modules-load and
// alias loads skip a blacklisted module, and modprobe by name runs the
// install command, which fails, instead of loading it.
func moduleBlockContent(name string) string {
	return "blacklist " + name + "\ninstall " + name + " /bin/false\n"
}

// renderModuleOptions is the options line of tend's file, keys sorted.
func renderModuleOptions(name string, params map[string]string) string {
	var b strings.Builder
	b.WriteString("options " + name)
	for _, k := range slices.Sorted(maps.Keys(params)) {
		b.WriteString(" " + k + "=" + params[k])
	}
	return b.String() + "\n"
}

// moduleFileMeta is the ownership and mode of tend's files.
var moduleFileMeta = meta{Owner: "root", Group: "root", Mode: "0644"}

type moduleObserved struct {
	// Boot: /etc/modules-load.d/tend-<name>.conf lists the module.
	Boot bool `json:"boot"`
	// Params maps each parameter the spec or tend's options file sets to
	// the value modprobe passes when it loads the module; "" when none.
	Params map[string]string `json:"params,omitempty"`
	// Loaded: /sys/module/<name>/initstate reads "live". Observed only
	// with absent.
	Loaded bool `json:"loaded,omitempty"`
	// Blocked, with absent: tend's options file holds exactly
	// moduleBlockContent, and kmod's install command for the module, the
	// first it reads, loads nothing. Without absent: kmod's configuration
	// keeps the module from loading at boot (keepsFromBoot), as tend's
	// block does until absent is switched off.
	Blocked bool `json:"blocked,omitempty"`
}

type moduleData struct {
	// Loaded: the module was loaded (initstate "live") or built in when
	// Create ran. Removal leaves it loaded or, with absent, loads it again.
	Loaded bool `json:"loaded,omitempty"`
	// LoadBackup and OptionsBackup hold, in the backup directory, what was
	// at /etc/modules-load.d/tend-<name>.conf and
	// /etc/modprobe.d/tend-<name>.conf before Create; empty when nothing
	// was.
	LoadBackup    string `json:"load_backup,omitempty"`
	OptionsBackup string `json:"options_backup,omitempty"`
}

type kernelModuleImpl struct{}

// KernelModule loads a kernel module now and at every boot, or blocks it.
var KernelModule = resource.Define[KernelModuleSpec, moduleObserved, moduleData]("kernel_module",
	`A kernel module, loaded now and at every boot: tend loads it with modprobe, lists it in /etc/modules-load.d/tend-<name>.conf and writes its parameters to /etc/modprobe.d/tend-<name>.conf, which sorts after the distribution's files so its values win. tend fails when kmod's configuration keeps the module from loading at boot: a blacklist line, or an install command that loads nothing, such as /bin/false. Parameters apply when the module loads: changing them does not reload a loaded module. A module built into the kernel is always loaded and takes no parameters. With absent = true, tend unloads the module alone, with rmmod, and blocks it instead. When an installed kernel's initramfs holds the module and a copy of /etc/modprobe.d (initramfs-tools copies it always, dracut in hostonly mode), tend rebuilds that initramfs after each change, so the parameters and the block hold from the start of the boot. Removing it deletes both files, putting back any file that was at their paths, and unloads the module with rmmod if tend loaded it and its reference count is 0: an unloaded network driver's interfaces go with it, and the modules it pulled in stay loaded. Removing an absent one loads the module again if it was loaded before.`,
	false, kernelModuleImpl{})

func (kernelModuleImpl) ID(s *KernelModuleSpec) string { return s.Name }

// ManagedPaths keeps both files from a purging directory, with or without
// absent.
func (kernelModuleImpl) ManagedPaths(c *resource.Ctx, s *KernelModuleSpec) ([]string, error) {
	return modulePaths(s.Name), nil
}

func (kernelModuleImpl) Read(c *resource.Ctx, s *KernelModuleSpec) (moduleObserved, bool, error) {
	live, err := moduleLive(s.Name)
	if err != nil {
		return moduleObserved{}, false, err
	}
	options, _, err := readText(moduleOptionsPath(s.Name))
	if err != nil {
		return moduleObserved{}, false, err
	}
	ownBlock := string(options) == moduleBlockContent(s.Name)
	if s.Absent {
		o := moduleObserved{Loaded: live}
		if ownBlock {
			// tend's install line holds only if kmod reads no other one
			// for the module before it.
			cfg, err := showModprobeConfig(c, s.Name)
			if err != nil {
				return moduleObserved{}, false, err
			}
			o.Blocked = cfg.installLoadsNothing()
		}
		return o, true, nil
	}
	// tend's block makes it exist too: the resource was absent until
	// this apply, and switching absent off is an update that loads it.
	builtin := false
	if !live && !ownBlock {
		if builtin, err = moduleBuiltin(s.Name); err != nil || !builtin {
			return moduleObserved{}, false, err
		}
	}
	list, _, err := readText(moduleLoadPath(s.Name))
	if err != nil {
		return moduleObserved{}, false, err
	}
	cfg, err := showModprobeConfig(c, s.Name)
	if err != nil {
		return moduleObserved{}, false, err
	}
	// Nothing keeps a built-in module from loading.
	o := moduleObserved{Boot: listsModule(string(list), s.Name), Blocked: !builtin && cfg.keepsFromBoot()}
	keys := slices.Collect(maps.Keys(s.Params))
	for k := range parseModprobeConfig(string(options), s.Name).Params {
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return o, true, nil
	}
	o.Params = map[string]string{}
	for _, k := range keys {
		o.Params[k] = cfg.Params[k]
	}
	return o, true, nil
}

func (kernelModuleImpl) Desired(c *resource.Ctx, s *KernelModuleSpec) (moduleObserved, error) {
	if s.Absent || s.Params != nil {
		builtin, err := moduleBuiltin(s.Name)
		switch {
		case err != nil:
			return moduleObserved{}, err
		case builtin && s.Absent:
			return moduleObserved{}, fmt.Errorf("module %s is built into the kernel: it cannot be unloaded or blocked", s.Name)
		case builtin:
			return moduleObserved{}, fmt.Errorf("module %s is built into the kernel: set its parameters on the kernel command line (%s.<param>=<value>) or under /sys/module/%s/parameters", s.Name, s.Name, s.Name)
		}
	}
	if s.Absent {
		return moduleObserved{Blocked: true}, nil
	}
	return moduleObserved{Boot: true, Params: s.Params}, nil
}

func (kernelModuleImpl) Create(c *resource.Ctx, s *KernelModuleSpec, existing *moduleObserved) (moduleData, error) {
	missing, err := resolveModule(c, s.Name)
	switch {
	case err != nil:
		return moduleData{}, err
	case missing != "" && !s.Absent:
		release, err := kernelRelease()
		if err != nil {
			return moduleData{}, err
		}
		return moduleData{}, fmt.Errorf("%s: install its package (linux-modules-extra-%s, kernel-modules-extra, DKMS), or reboot into the kernel it was built for", missing, release)
	}
	// What Create finds now, not at plan: a package installed earlier in
	// this run may have loaded the module.
	loaded, err := moduleLive(s.Name)
	if err != nil {
		return moduleData{}, err
	}
	if !loaded && !s.Absent {
		if loaded, err = moduleBuiltin(s.Name); err != nil {
			return moduleData{}, err
		}
	}
	builds, err := moduleInitramfs(c, s.Name)
	if err != nil {
		return moduleData{}, err
	}
	d, moved, err := moduleBackUp(c, s.Name)
	if err != nil {
		return moduleData{}, errors.Join(err, restoreModuleBackups(c, moved))
	}
	d.Loaded = loaded
	if s.Absent {
		err = blockModule(c, s.Name)
	} else {
		var params map[string]string
		if existing != nil {
			params = existing.Params
		}
		err = enableModule(c, s, loaded, params)
	}
	// stepped: the module was loaded or unloaded as the spec says.
	stepped, rebuilt := err == nil, 0
	if stepped {
		rebuilt, err = rebuildInitramfs(c, builds)
	}
	if err != nil {
		// A failed create leaves nothing: the files and the module as
		// Create found them, and the images it rebuilt built again.
		uerr := undoModuleCreate(c, s.Name, moved)
		if uerr == nil && stepped {
			uerr = restoreModuleState(c, s, loaded)
		}
		if uerr == nil {
			_, uerr = rebuildInitramfs(c, builds[:rebuilt])
		}
		if uerr != nil {
			return moduleData{}, fmt.Errorf("%w; and %w", err, uerr)
		}
		return moduleData{}, err
	}
	return d, nil
}

func (kernelModuleImpl) Update(c *resource.Ctx, s *KernelModuleSpec, current moduleObserved, _ moduleData) error {
	builds, err := moduleInitramfs(c, s.Name)
	if err != nil {
		return err
	}
	saved, err := saveModuleFiles(s.Name)
	if err != nil {
		return err
	}
	// As Create, what Update finds, to put back.
	loaded, err := moduleLive(s.Name)
	if err == nil && !loaded && !s.Absent {
		loaded, err = moduleBuiltin(s.Name)
	}
	if err != nil {
		return err
	}
	if s.Absent {
		err = blockModule(c, s.Name)
	} else {
		err = enableModule(c, s, loaded, current.Params)
	}
	stepped, rebuilt := err == nil, 0
	if stepped {
		rebuilt, err = rebuildInitramfs(c, builds)
	}
	if err != nil {
		// A failed update puts back what was there: the files, the block
		// among them when the module came back and is in use now; the
		// module loaded or not, as Update found it; and the images it
		// rebuilt, built again with the files.
		uerr := restoreSavedModuleFiles(saved)
		if uerr == nil && stepped {
			uerr = restoreModuleState(c, s, loaded)
		}
		if uerr == nil {
			_, uerr = rebuildInitramfs(c, builds[:rebuilt])
		}
		if uerr != nil {
			return fmt.Errorf("%w; and %w", err, uerr)
		}
		return err
	}
	return nil
}

func (kernelModuleImpl) Delete(c *resource.Ctx, s *KernelModuleSpec, _ state.Ownership, d moduleData) error {
	builds, err := moduleInitramfs(c, s.Name)
	if err != nil {
		return err
	}
	if err := restoreModuleFiles(c, s.Name, d); err != nil {
		return err
	}
	switch {
	case s.Absent && d.Loaded:
		c.Logf("modprobe %s", s.Name)
		if _, err := c.Exec("modprobe", s.Name); err != nil {
			return err
		}
	case !s.Absent && !d.Loaded:
		if err := unloadModule(c, s.Name); err != nil {
			return err
		}
	}
	_, err = rebuildInitramfs(c, builds)
	return err
}

// restoreModuleState puts the module back as Create or Update found it,
// loaded or not, after it loaded or unloaded the module and a later step
// failed.
func restoreModuleState(c *resource.Ctx, s *KernelModuleSpec, loaded bool) error {
	switch {
	case s.Absent && loaded:
		return loadModule(c, s.Name)
	case !s.Absent && !loaded:
		return unloadModule(c, s.Name)
	}
	return nil
}

// enableModule writes the module's files, checks that kmod takes their
// values, and loads the module unless it is loaded: a loaded module keeps
// the parameters it was loaded with, and a change to them is logged.
// params is what Read observed before.
func enableModule(c *resource.Ctx, s *KernelModuleSpec, loaded bool, params map[string]string) error {
	if err := writeModuleFiles(s); err != nil {
		return err
	}
	if err := checkModuleConfig(c, s); err != nil {
		return err
	}
	if !loaded {
		return loadModule(c, s.Name)
	}
	if !maps.Equal(params, s.Params) {
		c.Logf("parameters of %s apply at its next load", s.Name)
	}
	return nil
}

// writeModuleFiles lists the module in tend's modules-load file and writes
// its parameters to tend's options file, or removes that file when there
// are none. Directories it makes stay at removal.
func writeModuleFiles(s *KernelModuleSpec) error {
	for _, dir := range []string{modulesLoadDir, modprobeDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if err := writeFile(moduleLoadPath(s.Name), []byte(s.Name+"\n"), moduleFileMeta, nil, ""); err != nil {
		return err
	}
	if s.Params == nil {
		return removeFile(moduleOptionsPath(s.Name))
	}
	return writeFile(moduleOptionsPath(s.Name), []byte(renderModuleOptions(s.Name, s.Params)), moduleFileMeta, nil, "")
}

// blockModule writes the block, removes the module from tend's
// modules-load file, and unloads the module alone, with rmmod: modprobe -r
// would also unload the modules it pulled in that no module uses, such as
// bridge under br_netfilter with its bridges, or one another resource
// keeps loaded. The block comes first, so nothing loads the module in
// between. kmod runs only the first install command it reads for a module:
// one in a file read before tend's that loads anything fails the block,
// naming it, before the module is unloaded. A module in use is not
// unloaded: that fails, naming its holders.
func blockModule(c *resource.Ctx, name string) error {
	if err := os.MkdirAll(modprobeDir, 0o755); err != nil {
		return err
	}
	if err := writeFile(moduleOptionsPath(name), []byte(moduleBlockContent(name)), moduleFileMeta, nil, ""); err != nil {
		return err
	}
	if err := removeFile(moduleLoadPath(name)); err != nil {
		return err
	}
	cfg, err := showModprobeConfig(c, name)
	if err != nil {
		return err
	}
	if !cfg.installLoadsNothing() {
		return fmt.Errorf("module %s cannot be blocked: kmod runs only the first install command it reads for a module, and a file read before tend-%s.conf gives it %q (modprobe --showconfig | grep \"^install \"): remove that line, or make it load nothing, such as with /bin/false", name, name, cfg.Install)
	}
	if live, err := moduleLive(name); err != nil || !live {
		return err
	}
	inUse, holders, err := moduleInUse(name)
	switch {
	case err != nil:
		return err
	case inUse:
		return fmt.Errorf("%s is in use (holders: %s): stop what uses it first", name, holders)
	}
	c.Logf("rmmod %s", name)
	_, err = c.Exec("rmmod", name)
	return err
}

// unloadModule unloads a module tend loaded, with rmmod: modprobe -r would
// also unload the modules it pulled in, which others may use without
// holding them (bridge under docker). A module in use stays loaded.
func unloadModule(c *resource.Ctx, name string) error {
	if live, err := moduleLive(name); err != nil || !live {
		return err
	}
	inUse, holders, err := moduleInUse(name)
	if err != nil {
		return err
	}
	if !inUse {
		c.Logf("rmmod %s", name)
		out, rerr := c.Exec("rmmod", name)
		if rerr == nil {
			return nil
		}
		if !strings.Contains(out, "in use") {
			return rerr
		}
		// Taken since the check.
		if _, holders, err = moduleInUse(name); err != nil {
			return err
		}
	}
	c.Logf("%s stays loaded: in use (holders: %s)", name, holders)
	return nil
}

// loadModule loads the module with modprobe, its parameters from the
// configuration alone: on its command line they would win now but not at
// boot.
func loadModule(c *resource.Ctx, name string) error {
	c.Logf("modprobe %s", name)
	if _, err := c.Exec("modprobe", name); err != nil {
		return err
	}
	if live, err := moduleLive(name); err != nil || live {
		return err
	}
	return fmt.Errorf("modprobe %s ran but the kernel lists no module %s: an install command replaces loading it (modprobe --showconfig | grep \"^install %s \")", name, name, name)
}

// checkModuleConfig fails when kmod's configuration, with tend's files
// written, keeps the module from loading at boot or gives a parameter
// another value than the spec's. An install command that loads anything
// is the admin's: tend cannot tell what it does, and loadModule checks
// that a module it loads is loaded.
func checkModuleConfig(c *resource.Ctx, s *KernelModuleSpec) error {
	cfg, err := showModprobeConfig(c, s.Name)
	if err != nil {
		return err
	}
	if cfg.keepsFromBoot() {
		// Nothing keeps a built-in module from loading.
		builtin, err := moduleBuiltin(s.Name)
		switch {
		case err != nil:
			return err
		case builtin:
		case cfg.Blacklisted:
			return fmt.Errorf("module %s is blacklisted (modprobe --showconfig lists \"blacklist %s\"), so systemd-modules-load skips it at boot", s.Name, s.Name)
		default:
			return fmt.Errorf("module %s has an install command that loads nothing (modprobe --showconfig lists %q), so systemd-modules-load cannot load it at boot", s.Name, cfg.Install)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(s.Params)) {
		if v := cfg.Params[k]; v != s.Params[k] {
			return fmt.Errorf("parameter %s of %s: a file sorting after tend-%s.conf, or the kernel command line, sets it to %q (modprobe --showconfig | grep \"^options %s \")", k, s.Name, s.Name, v, s.Name)
		}
	}
	return nil
}

// resolveModule checks with modprobe -R that name is a module's own name,
// not an alias: blacklist and install lines match module names, and
// /sys/module lists them. missing is kmod's message when it finds no
// module of that name.
func resolveModule(c *resource.Ctx, name string) (missing string, err error) {
	out, err := c.Exec("modprobe", "-R", name)
	if err != nil {
		for line := range strings.Lines(out) {
			if msg, ok := strings.CutPrefix(strings.TrimSpace(line), "modprobe: FATAL: "); ok && strings.Contains(msg, " not found") {
				return msg, nil
			}
		}
		return "", err
	}
	var names []string
	for line := range strings.Lines(out) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "modprobe:") {
			names = append(names, line)
		}
	}
	switch {
	case len(names) == 0:
		return fmt.Sprintf("Module %s not found", name), nil
	case len(names) > 1 || names[0] != name:
		return "", fmt.Errorf("%q is an alias of %s: name the module", name, strings.Join(names, ", "))
	}
	return "", nil
}

// moduleBackUp moves what is at the module's two paths to the backup
// directory, before Create writes anything, and records the backups in d.
// A backup already taken holds the original, from an earlier Create of
// this resource: the engine creates a module unloaded by hand again,
// keeping the record's undo data. It is recorded, and what is at the path,
// tend's own file, is left to be written over. moved lists the paths moved
// now, which undoing the create puts back, also when it fails halfway.
func moduleBackUp(c *resource.Ctx, name string) (d moduleData, moved []string, err error) {
	backups := []*string{&d.LoadBackup, &d.OptionsBackup}
	for i, p := range modulePaths(name) {
		b := backupPath(c, p, p)
		if fi, err := lstat(b); err != nil {
			return d, moved, err
		} else if fi != nil {
			*backups[i] = b
			continue
		}
		if fi, err := lstat(p); err != nil || fi == nil {
			if err != nil {
				return d, moved, err
			}
			continue
		}
		if *backups[i], err = moveToBackup(c, p, p); err != nil {
			return d, moved, err
		}
		moved = append(moved, p)
	}
	return d, moved, nil
}

// undoModuleCreate removes what a failed Create wrote at the module's
// paths, putting back the originals it moved.
func undoModuleCreate(c *resource.Ctx, name string, moved []string) error {
	for _, p := range modulePaths(name) {
		if !slices.Contains(moved, p) {
			if err := removeFile(p); err != nil {
				return err
			}
		}
	}
	return restoreModuleBackups(c, moved)
}

// restoreModuleBackups moves the originals of paths back from the backup
// directory.
func restoreModuleBackups(c *resource.Ctx, paths []string) error {
	for _, p := range paths {
		if err := restoreBackup(backupPath(c, p, p), p); err != nil {
			return err
		}
	}
	return nil
}

// restoreModuleFiles is Delete's file step: each path gets its original
// back, or is removed. A backup that is gone was put back by an earlier
// run, and the path holds the original. Without a backup in d, a leftover
// at the backup path is tend's own file, which a Create the engine ran
// again moved there: it goes too.
func restoreModuleFiles(c *resource.Ctx, name string, d moduleData) error {
	backups := []string{d.LoadBackup, d.OptionsBackup}
	for i, p := range modulePaths(name) {
		if backups[i] != "" {
			if err := restoreBackup(backups[i], p); err != nil {
				return err
			}
			continue
		}
		if err := removeFile(p); err != nil {
			return err
		}
		if err := removeTree(backupPath(c, p, p)); err != nil {
			return err
		}
	}
	return nil
}

// savedModuleFile is one of the module's paths as an update found it.
type savedModuleFile struct {
	path    string
	exists  bool
	content []byte
	meta    meta
}

// saveModuleFiles reads both paths before an update writes them, so a
// failed update can put them back.
func saveModuleFiles(name string) ([]savedModuleFile, error) {
	var saved []savedModuleFile
	for _, p := range modulePaths(name) {
		fi, err := lstat(p)
		if err != nil {
			return nil, err
		}
		f := savedModuleFile{path: p}
		if fi != nil {
			if !fi.Mode().IsRegular() {
				return nil, fmt.Errorf("%s is not a regular file", p)
			}
			if f.content, err = os.ReadFile(p); err != nil {
				return nil, err
			}
			f.exists, f.meta = true, statMeta(fi)
		}
		saved = append(saved, f)
	}
	return saved, nil
}

func (f savedModuleFile) restore() error {
	if !f.exists {
		return removeFile(f.path)
	}
	return writeFile(f.path, f.content, f.meta, nil, "")
}

// restoreSavedModuleFiles puts back both paths as saveModuleFiles found
// them.
func restoreSavedModuleFiles(saved []savedModuleFile) error {
	for _, f := range saved {
		if err := f.restore(); err != nil {
			return err
		}
	}
	return nil
}

// moduleLive reports whether the kernel lists the module as loaded:
// /sys/module/<name>/initstate reads "live". Built-in modules have no
// initstate.
func moduleLive(name string) (bool, error) {
	b, err := os.ReadFile(filepath.Join(sysModuleDir, name, "initstate"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return strings.TrimSpace(string(b)) == "live", err
}

// moduleInUse reports whether a loaded module's reference count is above
// 0, and its holders: the modules that use it, joined by ", ", or "none
// listed" (a mounted filesystem or an open device holds it).
func moduleInUse(name string) (inUse bool, holders string, err error) {
	dir := filepath.Join(sysModuleDir, name)
	b, err := os.ReadFile(filepath.Join(dir, "refcnt"))
	if err != nil {
		return false, "", err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return false, "", fmt.Errorf("%s/refcnt: %w", dir, err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "holders"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, "", err
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return n > 0, moduleHolders(names), nil
}

// moduleHolders words the holders of a module for messages.
func moduleHolders(names []string) string {
	if len(names) == 0 {
		return "none listed"
	}
	return strings.Join(names, ", ")
}

// kernelRelease is the running kernel's release, as uname -r prints it.
func kernelRelease() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	return strings.TrimSpace(string(b)), err
}

// moduleBuiltin reports whether the running kernel has the module built
// in: /lib/modules/<release>/modules.builtin lists it. A missing file
// lists none.
func moduleBuiltin(name string) (bool, error) {
	release, err := kernelRelease()
	if err != nil {
		return false, err
	}
	b, err := os.ReadFile(filepath.Join(kernelModulesDir, release, "modules.builtin"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for line := range strings.Lines(string(b)) {
		if moduleFileName(strings.TrimSpace(line)) == name {
			return true, nil
		}
	}
	return false, nil
}

// moduleFileName is the module a module file's path names, compressed or
// not, such as "dm_mod" for "kernel/drivers/md/dm-mod.ko" (a
// modules.builtin line) or "usb_storage" for
// "usr/lib/modules/<release>/kernel/drivers/usb/storage/usb-storage.ko.zst";
// "" for a path that is not a module's.
func moduleFileName(p string) string {
	base := path.Base(p)
	for _, ext := range []string{".gz", ".xz", ".zst"} {
		base = strings.TrimSuffix(base, ext)
	}
	name, ok := strings.CutSuffix(base, ".ko")
	if !ok {
		return ""
	}
	return strings.ReplaceAll(name, "-", "_")
}

// moduleInitramfs returns the commands that build again the initramfs
// images, of the installed kernels, that hold the module and a copy of
// /etc/modprobe.d: they can load the module at boot, before the root
// filesystem, with tend's options file as it was when they were built.
// The images are dracut's when it is installed, else initramfs-tools'
// (update-initramfs); with neither there are none.
func moduleInitramfs(c *resource.Ctx, name string) (builds [][]string, err error) {
	dracut := commandExists("dracut")
	if !dracut && !commandExists("update-initramfs") {
		return nil, nil
	}
	releases, err := os.ReadDir(kernelModulesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, r := range releases {
		release := r.Name()
		// Fedora's and EL's name, then the Debian family's.
		for _, p := range []string{"initramfs-" + release + ".img", "initrd.img-" + release} {
			image := filepath.Join(bootDir, p)
			if fi, err := os.Stat(image); err != nil || !fi.Mode().IsRegular() {
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					return nil, err
				}
				continue
			}
			held, err := readInitramfs(c, image, dracut)
			if err != nil {
				return nil, err
			}
			if held.Copies && slices.Contains(held.Modules, name) {
				build := []string{"update-initramfs", "-u", "-k", release}
				if dracut {
					build = []string{"dracut", "--force", image, release}
				}
				builds = append(builds, build)
			}
			break
		}
	}
	return builds, nil
}

// commandExists reports whether name is a program on PATH.
func commandExists(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// initramfsContent is what an initramfs image holds that kernel_module
// needs to know.
type initramfsContent struct {
	// Size and Time, the modification time in nanoseconds, are the image's
	// when it was listed: a build writes another.
	Size int64 `json:"size"`
	Time int64 `json:"time"`
	// Copies: the image holds a copy of /etc/modprobe.d.
	Copies bool `json:"copies"`
	// Modules are the modules it holds, sorted.
	Modules []string `json:"modules"`
}

// initramfsCachePath keeps the content of each image, by its path, in the
// data directory: listing an image takes seconds (8 on Ubuntu 24.04, 17 on
// EL8), and every change to a kernel_module asks for each image.
func initramfsCachePath(c *resource.Ctx) string {
	return filepath.Join(c.DataDir, "kernel_module-initramfs.json")
}

// readInitramfs returns what an image holds: from the data directory when
// it has the image as it is now, else listed with lsinitrd for dracut's,
// lsinitramfs for initramfs-tools', and kept there. Entries of images that
// are gone are dropped.
func readInitramfs(c *resource.Ctx, image string, dracut bool) (initramfsContent, error) {
	fi, err := os.Stat(image)
	if err != nil {
		return initramfsContent{}, err
	}
	cache := map[string]initramfsContent{}
	raw, err := os.ReadFile(initramfsCachePath(c))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return initramfsContent{}, err
	}
	if json.Unmarshal(raw, &cache) != nil {
		// Missing or unreadable: every image is listed again.
		cache = map[string]initramfsContent{}
	}
	if held, ok := cache[image]; ok && held.Size == fi.Size() && held.Time == fi.ModTime().UnixNano() {
		return held, nil
	}
	lister := "lsinitramfs"
	if dracut {
		lister = "lsinitrd"
	}
	listing, err := c.Exec(lister, image)
	if err != nil {
		return initramfsContent{}, err
	}
	held := parseInitramfsListing(listing, dracut)
	held.Size, held.Time = fi.Size(), fi.ModTime().UnixNano()
	cache[image] = held
	for p := range cache {
		if fi, err := lstat(p); err != nil || fi == nil {
			delete(cache, p)
		}
	}
	if raw, err = json.Marshal(cache); err != nil {
		return initramfsContent{}, err
	}
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		return initramfsContent{}, err
	}
	self := meta{Mode: "0600", Owner: userName(uint32(os.Getuid())), Group: groupName(uint32(os.Getgid()))}
	if err := writeFile(initramfsCachePath(c), raw, self, nil, ""); err != nil {
		return initramfsContent{}, err
	}
	return held, nil
}

// parseInitramfsListing reads lsinitramfs's listing, a path a line, or
// lsinitrd's, a header, then ls -l lines that end with the path.
// initramfs-tools copies /etc/modprobe.d into every image; dracut only in
// hostonly mode, which lists the host's files it copied in
// lib/dracut/hostonly-files.
func parseInitramfsListing(listing string, dracut bool) initramfsContent {
	held := initramfsContent{Copies: !dracut}
	for line := range strings.Lines(listing) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		p := fields[len(fields)-1]
		if strings.HasSuffix(p, "lib/dracut/hostonly-files") {
			held.Copies = true
		} else if name := moduleFileName(p); name != "" && strings.Contains(p, "lib/modules/") {
			held.Modules = append(held.Modules, name)
		}
	}
	slices.Sort(held.Modules)
	held.Modules = slices.Compact(held.Modules)
	return held
}

// rebuildInitramfs runs the builds moduleInitramfs returned, so the images
// hold tend's files as they are now. rebuilt counts the builds that ran
// before one failed.
func rebuildInitramfs(c *resource.Ctx, builds [][]string) (rebuilt int, err error) {
	for i, build := range builds {
		c.Logf("%s", strings.Join(build, " "))
		if _, err := c.Exec(build[0], build[1:]...); err != nil {
			return i, err
		}
	}
	return len(builds), nil
}

// listsModule reports whether a modules-load.d file lists the module, as
// systemd-modules-load reads it: each line trimmed, empty lines and those
// starting with "#" or ";" skipped, "-" read as "_".
func listsModule(content, name string) bool {
	for line := range strings.Lines(content) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if strings.ReplaceAll(line, "-", "_") == name {
			return true
		}
	}
	return false
}

// modprobeConfig is what kmod's configuration says of one module.
type modprobeConfig struct {
	// Params maps each parameter kmod passes when it loads the module to
	// its value: the last one given, as the kernel applies them in order.
	Params map[string]string
	// Blacklisted: a "blacklist <name>" line.
	Blacklisted bool
	// Install is the first install line whose module pattern matches the
	// name, trimmed, such as "install dummy /bin/false"; "" when none. kmod
	// runs that line's command instead of loading the module, and no other
	// install line's.
	Install string
}

// noLoadCommands are install commands that load nothing, as CIS benchmarks
// and Ubuntu block modules with them.
var noLoadCommands = []string{"/bin/false", "/usr/bin/false", "/bin/true", "/usr/bin/true", "false", "true"}

// installLoadsNothing reports whether kmod's install command for the module
// is one that loads nothing. Without one, kmod loads the module.
func (cfg modprobeConfig) installLoadsNothing() bool {
	_, rest := cutModprobeField(cfg.Install)
	_, cmd := cutModprobeField(rest)
	return cfg.Install != "" && slices.Contains(noLoadCommands, strings.TrimSpace(cmd))
}

// keepsFromBoot reports whether the configuration keeps a loadable module
// from loading at boot: systemd-modules-load skips a blacklisted module,
// and runs the install command instead of loading it.
func (cfg modprobeConfig) keepsFromBoot() bool {
	return cfg.Blacklisted || cfg.installLoadsNothing()
}

// parseModprobeConfig reads what modprobe --showconfig prints, or a
// modprobe.d file, for one module. kmod prints the lines of each kind in
// the order it read them (files sorted by name across its directories),
// options then those of the kernel command line, module names with "_".
// It stops at the indexes, which follow the configuration. kmod's own
// messages, which c.Exec mixes in, are skipped. "#" in the middle of a line
// is part of it, as kmod reads it. blacklist and options lines name the
// module; an install line's module is a pattern, as kmod matches it with
// fnmatch.
func parseModprobeConfig(out, name string) modprobeConfig {
	cfg := modprobeConfig{Params: map[string]string{}}
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "# End of configuration files") {
			break
		}
		if strings.HasPrefix(line, "modprobe:") {
			continue
		}
		kind, rest := cutModprobeField(line)
		mod, args := cutModprobeField(rest)
		mod = moduleUnderscores(mod)
		if kind == "install" && cfg.Install == "" {
			if match, err := path.Match(mod, name); match && err == nil {
				cfg.Install = strings.TrimSpace(line)
			}
		}
		if mod != name {
			continue
		}
		switch kind {
		case "blacklist":
			cfg.Blacklisted = true
		case "options":
			for _, a := range splitModuleArgs(args) {
				cfg.Params[a[0]] = a[1]
			}
		}
	}
	return cfg
}

// moduleUnderscores writes a module's name, or an install line's pattern,
// as kmod keeps it: "-" becomes "_", except inside brackets.
func moduleUnderscores(s string) string {
	b, inBrackets := []byte(s), false
	for i, ch := range b {
		switch {
		case ch == '[':
			inBrackets = true
		case ch == ']':
			inBrackets = false
		case ch == '-' && !inBrackets:
			b[i] = '_'
		}
	}
	return string(b)
}

// showModprobeConfig is kmod's configuration for the module, as
// modprobe --showconfig prints it.
func showModprobeConfig(c *resource.Ctx, name string) (modprobeConfig, error) {
	out, err := c.Exec("modprobe", "--showconfig")
	if err != nil {
		return modprobeConfig{}, err
	}
	return parseModprobeConfig(out, name), nil
}

// cutModprobeField returns the first blank-separated field of s and what
// follows it.
func cutModprobeField(s string) (field, rest string) {
	s = strings.TrimLeft(s, " \t")
	if i := strings.IndexAny(s, " \t\r\n"); i >= 0 {
		return s[:i], s[i:]
	}
	return s, ""
}

// kernelSpace is what the kernel's isspace matches.
func kernelSpace(b byte) bool {
	return b == ' ' || (b >= '\t' && b <= '\r')
}

// splitModuleArgs splits module parameters as the kernel's next_arg does,
// into key and value pairs in order: arguments are separated by blanks
// outside double quotes; a quote opening the value, or the argument, is
// dropped with the quote that ends it; a bare key has the value "". Keys
// read "-" as "_", as the kernel's parameq does.
func splitModuleArgs(args string) [][2]string {
	var out [][2]string
	s := skipKernelSpaces(args)
	for s != "" {
		inQuote, quoted := false, false
		if s[0] == '"' {
			s = s[1:]
			inQuote, quoted = true, true
		}
		i, equals := 0, -1
		for ; i < len(s); i++ {
			if kernelSpace(s[i]) && !inQuote {
				break
			}
			if equals < 0 && s[i] == '=' {
				equals = i
			}
			if s[i] == '"' {
				inQuote = !inQuote
			}
		}
		// The kernel ends the strings with NULs: cut is where one replaces
		// a closing quote.
		cut := i
		keyEnd, valStart := i, i
		if equals >= 0 {
			keyEnd, valStart = equals, equals+1
			if valStart < i && s[valStart] == '"' {
				valStart++
				if s[i-1] == '"' {
					cut = i - 1
				}
			}
		}
		if quoted && i > 0 && s[i-1] == '"' {
			cut = i - 1
		}
		key := s[:min(keyEnd, cut)]
		val := s[valStart:max(valStart, cut)]
		out = append(out, [2]string{strings.ReplaceAll(key, "-", "_"), val})
		s = skipKernelSpaces(s[i:])
	}
	return out
}

// skipKernelSpaces drops the blanks s starts with, as the kernel's
// skip_spaces does.
func skipKernelSpaces(s string) string {
	for s != "" && kernelSpace(s[0]) {
		s = s[1:]
	}
	return s
}
