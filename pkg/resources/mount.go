package resources

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// MountSpec is a filesystem listed in /etc/fstab and mounted at its mount
// point.
type MountSpec struct {
	Path      string   `hcl:"path" json:"path" doc:"Absolute path of the mount point. A missing one is created, mode 0755, when tend mounts it, and deleted, if empty, when the resource is removed. Only root may be able to change the path, not a user, as in their home: mount elsewhere and lead there with a symlink resource."`
	Source    string   `hcl:"source" json:"source" doc:"What to mount, as fstab writes it: \"/dev/vdb1\", \"UUID=...\", \"LABEL=...\", \"host:/export\" for NFS, \"//host/share\" for CIFS, a directory for a bind mount, an image file, or \"tmpfs\". A network share is written as the kernel lists it (findmnt -no SOURCE), without the symlinks an NFS server follows inside its export."`
	FSType    string   `hcl:"fstype" json:"fstype" doc:"Filesystem type: \"ext4\", \"xfs\", \"nfs\", \"cifs\", \"tmpfs\", or \"none\" for a bind mount."`
	Options   []string `hcl:"options,optional" json:"options,omitempty" doc:"Mount options, one per element, as in fstab: [\"noatime\", \"nofail\"]. A change remounts the filesystem; when the kernel refuses the remount, or an option of the filesystem is dropped, which a remount keeps, tend unmounts and mounts it. A change never unmounts tmpfs, which would delete its files: a remount the kernel refuses fails, and a dropped option stays until the next mount, as on a busy filesystem. Adding x-systemd.automount unmounts the filesystem and starts its automount; for tmpfs and a busy filesystem, that waits for the next boot. A new x-systemd.idle-timeout restarts an automount that has nothing mounted; for one in use, it waits for the automount's next start, at the next boot at the latest. Dropping x-systemd.automount stops the automount, which unmounts what it mounted, unless that is tmpfs: then it fails. Default [\"defaults\"]."`
	Passno    int      `hcl:"passno,optional" json:"passno,omitempty" doc:"fsck order at boot: 0 (never, the default), 1 for the root filesystem, 2 for the others."`
	FstabOnly bool     `hcl:"fstab_only,optional" json:"fstab_only,omitempty" doc:"Only write the fstab line: tend neither mounts nor unmounts the filesystem, as for removable media."`
}

var fstypeRe = regexp.MustCompile(`^[A-Za-z0-9_.+-]+$`)

func (s *MountSpec) Normalize() error {
	if err := checkPath(s.Path); err != nil {
		return err
	}
	for _, v := range append([]string{s.Path, s.Source, s.FSType}, s.Options...) {
		if strings.ContainsFunc(v, unicode.IsControl) {
			return fmt.Errorf("%q holds a control character, which /etc/fstab cannot hold", v)
		}
	}
	switch {
	case s.Source == "":
		return errors.New("source must not be empty")
	case strings.HasPrefix(s.Source, "#"):
		return fmt.Errorf("source %q starts with #, which /etc/fstab reads as a comment", s.Source)
	case !fstypeRe.MatchString(s.FSType):
		return fmt.Errorf("fstype %q must be a filesystem type, such as \"ext4\" or \"none\"", s.FSType)
	case s.FSType == "swap":
		return errors.New(`fstype "swap": use a swap_file resource`)
	}
	for _, o := range s.Options {
		if err := checkMountOption(o); err != nil {
			return err
		}
	}
	if len(s.Options) == 0 {
		s.Options = []string{"defaults"}
	}
	if s.bind() {
		if err := checkPath(s.Source); err != nil {
			return fmt.Errorf("source of a bind mount: %w", err)
		}
	}
	if s.Passno < 0 || s.Passno > 2 {
		return fmt.Errorf("passno %d must be 0, 1 or 2", s.Passno)
	}
	return nil
}

// checkMountOption checks one element of options.
func checkMountOption(o string) error {
	name, _, _ := strings.Cut(o, "=")
	switch {
	case o == "":
		return errors.New("options must not hold an empty option")
	case strings.ContainsFunc(o, unicode.IsSpace):
		return fmt.Errorf("option %q holds whitespace", o)
	case strings.HasPrefix(o, "#"):
		return fmt.Errorf("option %q starts with #, which /etc/fstab reads as a comment", o)
	case o == "remount":
		return errors.New(`option "remount": tend remounts when the entry changes`)
	case slices.ContainsFunc([]string{"password", "pass", "password2"}, func(p string) bool { return strings.EqualFold(name, p) }),
		// mount.cifs(8) takes user=name%password too.
		(strings.EqualFold(name, "user") || strings.EqualFold(name, "username")) && strings.Contains(o, "%"):
		return fmt.Errorf("option %q holds a password, which plans, state and the world-readable /etc/fstab would show: use credentials=<file>, written by a sensitive file resource", name)
	}
	quoted := false
	for _, r := range o {
		switch {
		case r == '"':
			quoted = !quoted
		case r == ',' && !quoted:
			return fmt.Errorf("option %q holds a comma: give each option its own element; a comma belongs only inside double quotes, as in context=\"...:s0:c1,c2\"", o)
		}
	}
	if quoted {
		return fmt.Errorf("option %q opens a double quote it does not close", o)
	}
	return nil
}

// hasOption reports whether options holds the option name, alone.
func hasOption(options []string, names ...string) bool {
	return slices.ContainsFunc(options, func(o string) bool { return slices.Contains(names, o) })
}

func (s *MountSpec) bind() bool      { return hasOption(s.Options, "bind", "rbind") }
func (s *MountSpec) automount() bool { return hasOption(s.Options, "x-systemd.automount") }

// sameIdleTimeout reports whether two lists of options say the same about
// how long an automount leaves what it mounted unused before it unmounts it.
func sameIdleTimeout(a, b []string) bool {
	of := func(options []string) (values []string) {
		for _, o := range options {
			if strings.HasPrefix(o, "x-systemd.idle-timeout=") {
				values = append(values, o)
			}
		}
		return values
	}
	return slices.Equal(of(a), of(b))
}

// line is the spec's fstab line, escaped, in the form fstabEntry shows.
func (s *MountSpec) line() string {
	return fmt.Sprintf("%s %s %s %s 0 %d", fstabEscape(s.Source), fstabEscape(s.Path), s.FSType,
		fstabEscape(strings.Join(s.Options, ",")), s.Passno)
}

// rule finds the entries for the mount point and keeps the spec's line.
func (s *MountSpec) rule() lineRule {
	line := s.line()
	return fstabRule(fstabMountKey, s.Path, &line)
}

type mountObserved struct {
	// Fstab holds the entries for the mount point, as fstabEntry shows
	// them. Never null.
	Fstab []string `json:"fstab"`
	// Mounted, unless fstab_only: the spec's source when it is what is
	// mounted at path, the kernel's source when something else is, "" when
	// nothing is.
	Mounted *string `json:"mounted,omitempty"`
}

type mountData struct {
	// CreatedDir is the topmost directory Create made for the mount point,
	// for filesystems that cannot hold tend's mark (markCreated).
	CreatedDir string `json:"created_dir,omitempty"`
}

type mountImpl struct{}

// Mount manages a filesystem in /etc/fstab and its mount.
var Mount = resource.Define[MountSpec, mountObserved, mountData]("mount",
	"A filesystem listed in /etc/fstab and mounted at its mount point: a block device, an image file, a bind mount, tmpfs, NFS or CIFS. A missing mount point is created. A changed entry is remounted with its new options; a different source is mounted in place of what was there, unless /etc/fstab did not list that: then the apply fails until you unmount it. Removing it unmounts it and deletes its line, and the mount point if tend made it and it is empty; a filesystem in use fails the removal. The unmount of a network share waits 30 seconds at most for a server that does not answer. With fstab_only, only the line goes.",
	false, mountImpl{})

// DeleteUnused: umount refuses a filesystem with an open file.
func (mountImpl) DeleteUnused() {}

func (mountImpl) ID(s *MountSpec) string { return s.Path }

// ManagedPaths keeps a purging directory out of the mount point: a
// RemoveAll there would delete the mounted filesystem's content. When a
// symlink leads to the mount point, the directory that holds it may be
// purged under its own name, so the path through it counts too.
func (mountImpl) ManagedPaths(c *resource.Ctx, s *MountSpec) ([]string, error) {
	return followLinks(s.Path), nil
}

func (mountImpl) Read(c *resource.Ctx, s *MountSpec) (mountObserved, bool, error) {
	content, _, err := readText(fstabPath)
	if err != nil {
		return mountObserved{}, false, err
	}
	o := mountObserved{Fstab: fstabEntries(content, fstabMountKey, s.Path)}
	if s.FstabOnly {
		return o, len(o.Fstab) > 0, nil
	}
	mounted, err := s.mounted(c)
	if err != nil {
		return mountObserved{}, false, err
	}
	o.Mounted = &mounted
	return o, len(o.Fstab) > 0 || mounted != "", nil
}

// mounted is what is mounted at the spec's path: the spec's source when
// the top mount mounts it, the kernel's source when something else is, ""
// when nothing is.
func (s *MountSpec) mounted(c *resource.Ctx) (string, error) {
	top, matched, err := s.top(c)
	switch {
	case err != nil:
		return "", err
	case matched:
		return s.Source, nil
	case top != nil:
		return top.Source, nil
	}
	return "", nil
}

// Conceal shows the entries, and the source of another filesystem that is
// mounted, which can be one of theirs, as digests when a resource hides
// /etc/fstab, but for what the config itself says in clear.
func (mountImpl) Conceal(c *resource.Ctx, _, to *MountSpec, o mountObserved) mountObserved {
	if !hidden(c, fstabPath) {
		return o
	}
	o.Fstab = concealLines(o.Fstab, to.line())
	if o.Mounted != nil {
		o.Mounted = &concealLines([]string{*o.Mounted}, to.Source, "")[0]
	}
	return o
}

func (mountImpl) Desired(c *resource.Ctx, s *MountSpec) (mountObserved, error) {
	o := mountObserved{Fstab: []string{s.line()}}
	if !s.FstabOnly {
		o.Mounted = &s.Source
	}
	return o, nil
}

func (mountImpl) Preview(c *resource.Ctx, s *MountSpec) (resource.Preview, error) {
	return fstabPreview(c, s.rule())
}

func (mountImpl) Create(c *resource.Ctx, s *MountSpec, existing *mountObserved) (mountData, error) {
	dir, err := convergeMount(c, s, existing)
	return mountData{CreatedDir: dir}, err
}

func (mountImpl) Update(c *resource.Ctx, s *MountSpec, cur mountObserved, _ mountData) error {
	_, err := convergeMount(c, s, &cur)
	return err
}

// keepUnlisted refuses to unmount another filesystem that /etc/fstab does not
// list: if mounting the spec's source then failed, nothing would say how to
// mount it again.
func (s *MountSpec) keepUnlisted(cur *mountObserved) error {
	if s.FstabOnly || cur == nil || len(cur.Fstab) > 0 || cur.Mounted == nil || *cur.Mounted == "" || *cur.Mounted == s.Source {
		return nil
	}
	return fmt.Errorf("%s has %s mounted, which /etc/fstab does not list: tend could not mount it again if mounting %s failed; unmount it first, or list it in /etc/fstab", s.Path, *cur.Mounted, s.Source)
}

// convergeMount writes the spec's fstab line, then, unless fstab_only,
// mounts it (mountNow). Of cur, nil for nothing there, what was changed by
// hand and the lifecycle ignores stays. It returns the topmost directory it
// made. A failure puts back /etc/fstab, what it unmounted and the
// directories it made (Ansible #59183: an entry that does not mount can stop
// the next boot).
func convergeMount(c *resource.Ctx, s *MountSpec, cur *mountObserved) (string, error) {
	old, existed, err := readText(fstabPath)
	if err != nil {
		return "", err
	}
	_, oldOptions := fstabMount(old, s.Path)
	changed := cur == nil || !slices.Equal(cur.Fstab, []string{s.line()})
	keepMount, keepEntry := s.FstabOnly, ignored(c, "fstab")
	if cur != nil {
		if !keepMount {
			if keepMount, err = s.keepsMounted(c, *cur, oldOptions); err != nil {
				return "", err
			}
		}
		// The entries as they are: cur shows the spec's in place of ones
		// changed by hand that the lifecycle ignores.
		now := mountObserved{Fstab: fstabEntries(old, fstabMountKey, s.Path), Mounted: cur.Mounted}
		if err := s.keepUnlisted(&now); err != nil {
			return "", err
		}
	}
	// One that is mounted as it should be is left alone, wherever it is.
	if !keepMount && (changed || *cur.Mounted != s.Source) {
		if who, err := swappable(s.Path); err != nil {
			return "", err
		} else if who != "" {
			return "", fmt.Errorf("%s could be swapped for a link (%s), which mount, run as root, would follow: mount at a path only root can change, such as one under /srv, and lead to it with a symlink resource", s.Path, who)
		}
	}
	// undo puts /etc/fstab back and, when unmounted, mounts what the entry
	// that was there mounted (an automount is started again).
	undo := func(err error, unmounted bool) error {
		errs := []error{err, putFstab(c, old, existed)}
		if unmounted && oldOptions != nil {
			errs = append(errs, mountEntry(c, s.Path, oldOptions))
		}
		return errors.Join(errs...)
	}
	stopped := false
	if changed && !keepMount && hasOption(oldOptions, "x-systemd.automount") && !s.automount() && systemdBooted() {
		// Before the edit, while systemd still has the unit.
		if err := s.switchOffAutomount(c); err != nil {
			return "", err
		}
		stopped = true
	}
	if !keepEntry {
		if err := editFstab(c, s.rule()); err != nil {
			return "", undo(err, stopped)
		}
	}
	if keepMount {
		return "", nil
	}
	dir, unmounted, err := mountNow(c, s, changed, oldOptions)
	if err != nil {
		// Not c: the mount point is in c.Managed for this very resource.
		// Only what this call made: not marked ones an earlier apply made.
		return "", errors.Join(undo(err, stopped || unmounted), removeMountPoint(nil, s.Path, dir, false))
	}
	return dir, nil
}

// keepsMounted reports whether what is mounted at the path was changed by
// hand, and the lifecycle ignores that: cur shows the spec's source as
// mounted, and it is not. An idle automount of the entry with the options old
// is no such change, though the spec may drop x-systemd.automount.
func (s *MountSpec) keepsMounted(c *resource.Ctx, cur mountObserved, old []string) (bool, error) {
	if cur.Mounted == nil || *cur.Mounted != s.Source {
		return false, nil
	}
	top, matched, err := s.top(c)
	if err != nil || matched {
		return false, err
	}
	return top == nil || top.FSType != "autofs" || !hasOption(old, "x-systemd.automount"), nil
}

// switchOffAutomount stops the automount systemd made from the entry for
// the spec's path, which the spec no longer marks x-systemd.automount.
// Stopping it unmounts its autofs and what it mounted, which a remount
// would leave in place, the automount still running. A memory filesystem
// it mounted, which the spec would keep, is refused instead: unmounting it
// deletes its files.
func (s *MountSpec) switchOffAutomount(c *resource.Ctx) error {
	top, matched, err := s.top(c)
	if err != nil {
		return err
	}
	if top != nil && matched && slices.Contains(memoryFilesystems, top.FSType) {
		unit, err := unitName(c, s.Path, "automount")
		if err != nil {
			return err
		}
		return fmt.Errorf("x-systemd.automount dropped from %s: stopping its automount unmounts the %s it mounted, which deletes its files; stop %s yourself, and the next apply mounts it", s.Path, top.FSType, unit)
	}
	return stopAutomount(c, s.Path)
}

// stopAutomount stops the automount unit for path, which unmounts its
// autofs and whatever is mounted over that. A unit that is not loaded (exit
// 5) is gone with its entry already.
func stopAutomount(c *resource.Ctx, path string) error {
	top, on, err := automounted(path)
	if err != nil {
		return err
	}
	if on && slices.Contains(networkFilesystems, top.FSType) {
		// systemd would unmount it in its own process, and every unit of the
		// host would wait with it for a server that does not answer. What
		// umount refuses, as a busy share, it only detaches, without waiting.
		if _, err := unmount(c, path, top); err != nil {
			if _, refused := errors.AsType[*exec.ExitError](err); !refused {
				return err
			}
		}
	}
	err = automountJob(c, path, resource.Command{Args: []string{"stop"}})
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 5 {
		return nil
	}
	return err
}

// mountNow makes the spec's source the top mount at its path, from the
// fstab line already written: something else on top is unmounted, then
// the line is mounted (an automount is started); a mount of the source
// whose entry changed from one with the options old (nil: none) takes the
// new one (restartAutomount, switchOnAutomount, remount). It returns the
// topmost directory it made, and whether it unmounted anything.
func mountNow(c *resource.Ctx, s *MountSpec, changed bool, old []string) (created string, unmounted bool, err error) {
	top, matched, err := s.top(c)
	if err != nil {
		return "", false, err
	}
	if top != nil && !matched {
		if !changed && top.FSType == "nfs4" && strings.HasPrefix(s.FSType, "nfs") {
			// The automount of this same entry may have mounted it, which no
			// apply saw. It may also be another share: one mounted by hand, or
			// by an earlier entry.
			_, on, err := automounted(s.Path)
			if err != nil {
				return "", false, err
			}
			if on {
				source, err := s.listed(c)
				if err != nil {
					return "", false, err
				}
				if source == top.Source {
					return "", false, s.misnamed(c, top)
				}
			}
		}
		if _, err := unmount(c, s.Path, top); err != nil {
			return "", false, err
		}
		unmounted = true
		if top, matched, err = s.top(c); err != nil {
			return "", true, err
		}
	}
	switch {
	case !matched:
		if err := s.checkFileBind(); err != nil {
			return "", unmounted, err
		}
		if created, err = makeMountPoint(s.Path); err != nil {
			return "", unmounted, err
		}
		if err := s.mountSource(c); err != nil {
			return created, unmounted, err
		}
		return created, unmounted, s.checkListed(c)
	case changed && top.FSType == "autofs":
		if sameIdleTimeout(old, s.Options) || !systemdBooted() {
			return "", unmounted, nil // the next mount takes the entry
		}
		again, err := restartAutomount(c, s)
		return "", unmounted || again || err != nil, err
	case changed:
		if s.automount() && systemdBooted() {
			again, err := switchOnAutomount(c, s, top, old)
			if again || err != nil {
				return "", unmounted || again, err
			}
		}
		again, err := remount(c, s.Path, top, old, s.Options)
		return "", unmounted || again, err
	}
	return "", unmounted, nil
}

// switchOnAutomount starts the automount of the spec's entry, already
// written, while its source, top, is mounted without one. systemd starts
// none over a mount, so the source is unmounted first, and mounted when it
// is used. One that is busy or memory-backed stays mounted, and the
// automount starts at the next boot, as logged: that is no drift. So does a
// new idle timeout wait, when the automount runs already: top is what it
// mounted, and restarting it would take that away from who uses it. It
// reports whether it unmounted.
func switchOnAutomount(c *resource.Ctx, s *MountSpec, top *mountInfo, old []string) (bool, error) {
	if _, on, err := automounted(s.Path); err != nil {
		return false, err
	} else if on {
		if !sameIdleTimeout(old, s.Options) {
			idleTimeoutWaits(c, s)
		}
		return false, nil
	}
	why := ""
	if slices.Contains(memoryFilesystems, top.FSType) {
		why = "unmounting " + top.FSType + " would delete its files"
	} else if out, err := unmount(c, s.Path, top); resource.Interrupted(err) {
		return false, err
	} else if err != nil {
		why = "it cannot be unmounted now: " + execMessage(c, out, err)
	} else {
		return true, mountEntry(c, s.Path, s.Options)
	}
	c.Logf("the automount of %s starts at the next boot: %s", s.Path, why)
	return false, nil
}

// idleTimeoutWaits logs that the spec's new idle timeout is not in force yet.
func idleTimeoutWaits(c *resource.Ctx, s *MountSpec) {
	c.Logf("the new x-systemd.idle-timeout of %s applies when its automount next starts, at the next boot at the latest: %s is in use now", s.Path, s.Source)
}

// mountUsed reports whether systemd mounts something at path, or has it mounted
// or unmounts it: someone used the path since tend looked, and waits for the
// mount. Without its automount they would get an error.
func mountUsed(c *resource.Ctx, path string) (bool, error) {
	unit, err := unitName(c, path, "mount")
	if err != nil {
		return false, err
	}
	out, err := c.Output(resource.Command{Name: "systemctl", Args: []string{"show", "-p", "ActiveState", unit}})
	if err != nil {
		return false, err
	}
	_, state, _ := strings.Cut(strings.TrimSpace(out), "=")
	return state != "inactive" && state != "failed", nil
}

// restartAutomount restarts the automount of the spec's entry, which has
// nothing mounted: the kernel takes its idle timeout only when it starts. It
// reports whether it did: one that someone uses by now is left, as logged, so
// that is asked last. systemd does both halves as one job, which goes on when
// tend is stopped or lost, so the path is not left without its automount. It
// must not fail for the starts before it, of which systemd allows 5 in 10 s:
// reset-failed forgets them.
func restartAutomount(c *resource.Ctx, s *MountSpec) (bool, error) {
	if err := systemctlUnit(c, "reset-failed", s.Path, "automount"); err != nil {
		return false, err
	}
	if used, err := mountUsed(c, s.Path); err != nil || used {
		if used {
			idleTimeoutWaits(c, s)
		}
		return false, err
	}
	return true, automountJob(c, s.Path, resource.Command{Args: []string{"restart"}, Finish: true})
}

// automountJob runs systemctl with cmd's verb, stop or restart, on the
// automount of path, and on nothing else. Without nofail in the entry,
// local-fs.target requires the automount: it would stop or restart too, with
// every service that requires it, and can take the host to emergency mode when
// the automount does not start again.
func automountJob(c *resource.Ctx, path string, cmd resource.Command) error {
	unit, err := unitName(c, path, "automount")
	if err != nil {
		return err
	}
	cmd.Name = "systemctl"
	cmd.Args = append(cmd.Args, "--job-mode=ignore-dependencies", unit)
	_, err = c.Run(cmd)
	return err
}

// automounted reports whether an automount's autofs is mounted at path,
// alone or under what it mounted, and gives the top mount there, nil when
// nothing is mounted.
func automounted(path string) (top *mountInfo, on bool, err error) {
	content, err := os.ReadFile(mountinfoPath)
	if err != nil {
		return nil, false, err
	}
	mounts, point := parseMountinfo(content), kernelPath(path)
	return topMount(mounts, point), slices.ContainsFunc(mounts, func(m mountInfo) bool {
		return m.Point == point && m.FSType == "autofs"
	}), nil
}

// checkListed fails when the kernel lists the network share that the spec's
// entry just mounted under another source, and unmounts it: an NFSv4 client
// follows a symlink in the export, and lists where it leads. Read could not
// tell such a share from another one, so every apply would mount it again,
// and its removal would leave it mounted.
func (s *MountSpec) checkListed(c *resource.Ctx) error {
	content, err := os.ReadFile(mountinfoPath)
	if err != nil {
		return err
	}
	top := topMount(parseMountinfo(content), kernelPath(s.Path))
	if top == nil || !slices.Contains(networkFilesystems, top.FSType) {
		return nil
	}
	if matched, err := s.mounts(*top, hostProbe(c)); err != nil || matched {
		return err
	}
	_, err = unmount(c, s.Path, top)
	return errors.Join(s.misnamed(c, top), err)
}

// listed is the source the kernel lists for the spec's NFS share. To see it,
// the share is mounted once more, in a mount namespace that ends with the
// command, so nothing else on the host sees that mount. It is "" when the
// share cannot be mounted now.
func (s *MountSpec) listed(c *resource.Ctx) (string, error) {
	dir, err := os.MkdirTemp("", "tend-mount-")
	if err != nil {
		return "", err
	}
	defer os.Remove(dir)
	ctx, cancel := context.WithTimeout(c.Context, serverTimeout)
	defer cancel()
	bounded := *c
	bounded.Context = ctx
	out, err := bounded.Output(resource.Command{Name: "unshare", Args: []string{
		"--mount", "sh", "-c", `mount -t "$1" -o "$2" --source "$3" --target "$4" && cat /proc/self/mountinfo`, "sh",
		// One try, in the foreground, whatever the options say. The share may
		// be mounted already, and SELinux can refuse to mount it again with
		// what that mount caches.
		s.FSType, strings.Join(s.Options, ",") + ",fg,retry=0,nosharecache", s.Source, dir}})
	if err != nil {
		return "", c.Err()
	}
	if top := topMount(parseMountinfo([]byte(out)), kernelPath(dir)); top != nil {
		return top.Source, nil
	}
	return "", nil
}

// misnamed is the error for a share the spec's entry mounted as top, whose
// source is not the spec's.
func (s *MountSpec) misnamed(c *resource.Ctx, top *mountInfo) error {
	return fmt.Errorf("the kernel lists %s, mounted at %s, as %s: write source = %q", s.Source, s.Path, c.Shown(top.Source), c.Shown(top.Source))
}

// networkFilesystems have a server, as the kernel names their types.
var networkFilesystems = []string{"nfs", "nfs4", "cifs", "smb3"}

// serverTimeout is how long tend waits for the server of a network share.
// Unit tests shorten it.
var serverTimeout = 30 * time.Second

// unmount unmounts top, the filesystem mounted at path, and returns what
// umount printed. umount takes a network share out of the mounts first, and
// then tells its server, for minutes when that does not answer. It is killed
// after serverTimeout: once the share is no longer mounted, the kernel ends
// the rest by itself, and that is no failure.
func unmount(c *resource.Ctx, path string, top *mountInfo) (string, error) {
	if !slices.Contains(networkFilesystems, top.FSType) {
		return c.Exec("umount", path)
	}
	ctx, cancel := context.WithTimeout(c.Context, serverTimeout)
	defer cancel()
	bounded := *c
	bounded.Context = ctx
	out, err := bounded.Exec("umount", path)
	if err == nil || c.Err() != nil || ctx.Err() == nil {
		return out, err
	}
	content, err := os.ReadFile(mountinfoPath)
	if err != nil {
		return "", err
	}
	if slices.ContainsFunc(parseMountinfo(content), func(m mountInfo) bool { return m.ID == top.ID }) {
		return "", fmt.Errorf("umount %s did not finish in %s: the server of %s does not answer; bring it back, or detach the share with umount -l %s, and apply again", path, serverTimeout, c.Shown(top.Source), path)
	}
	c.Logf("%s is unmounted, but the server of %s did not answer in %s: the kernel goes on releasing the share", path, c.Shown(top.Source), serverTimeout)
	return "", nil
}

// mountSource mounts the spec's source from its entry in /etc/fstab, which
// may have other options than the spec's when the lifecycle ignores a change
// to it by hand. When it was removed, or now has another source, the spec's
// is mounted as the spec says.
func (s *MountSpec) mountSource(c *resource.Ctx) error {
	content, _, err := readText(fstabPath)
	if err != nil {
		return err
	}
	source, options := fstabMount(content, s.Path)
	if source != s.Source {
		_, err := c.Exec("mount", "-t", s.FSType, "-o", strings.Join(s.Options, ","), "--source", s.Source, "--target", s.Path)
		return err
	}
	if !s.automount() {
		options = nil // no automount, though the entry may have one now
	}
	return mountEntry(c, s.Path, options)
}

// mountEntry mounts the entry for path in /etc/fstab, whose options are
// options: an automount entry by starting its automount unit, where
// systemd runs.
func mountEntry(c *resource.Ctx, path string, options []string) error {
	if hasOption(options, "x-systemd.automount") && systemdBooted() {
		return systemctlUnit(c, "start", path, "automount")
	}
	_, err := c.Exec("mount", "--target", path)
	return err
}

// remount makes top, the filesystem mounted at path, take the options of
// its entry in /etc/fstab, already written, which replaced an entry with
// the options old. A remount changes only what it names: when old names
// an option of the filesystem that options leaves out, the filesystem is
// unmounted and mounted, unless it is busy or memory-backed (tmpfs, whose
// files unmounting deletes); then the remount is all, and the dropped
// option stays until the next mount, as logged: that is no drift. When
// the kernel refuses the remount, as ext4 does a new data=, the filesystem
// is unmounted and mounted; for a memory-backed one, the refusal fails the
// remount. It reports whether it unmounted.
func remount(c *resource.Ctx, path string, top *mountInfo, old, options []string) (bool, error) {
	dropped := droppedOptions(old, options)
	memory := slices.Contains(memoryFilesystems, top.FSType)
	why := ""
	if len(dropped) > 0 && !hasOption(options, "bind", "rbind") {
		if memory {
			why = "unmounting " + top.FSType + " would delete its files"
		} else if out, err := unmount(c, path, top); resource.Interrupted(err) {
			return false, err
		} else if err != nil {
			why = "it cannot be unmounted now: " + execMessage(c, out, err)
		} else {
			_, err := c.Exec("mount", "--target", path)
			return true, err
		}
	}
	if out, err := c.Exec("mount", "-o", remountOptions(options), "--target", path); resource.Interrupted(err) {
		return false, err
	} else if err != nil {
		if memory {
			return false, fmt.Errorf("the kernel refuses to remount %s at %s with %s: %s; tend does not unmount it, which would delete its files: unmount it yourself, and the next apply mounts it with these options", top.FSType, path, withoutLogin(c, strings.Join(options, ","), fstabRedact), execMessage(c, out, err))
		}
		if _, err := unmount(c, path, top); err != nil {
			return false, err
		}
		_, err = c.Exec("mount", "--target", path)
		return true, err
	}
	if why != "" {
		shown := withoutLogin(c, strings.Join(dropped, ","), fstabRedact)
		if hidden(c, fstabPath) {
			shown = textDigest(shown)
		}
		c.Logf("dropping %s from %s applies at its next mount: a remount keeps it, and %s", shown, path, why)
	}
	return false, nil
}

// execMessage is what a failed command printed, or its error when it
// printed nothing or its output is hidden.
func execMessage(c *resource.Ctx, out string, err error) string {
	if out = strings.TrimSpace(out); out != "" && !c.HidesOutput() {
		return out
	}
	return err.Error()
}

// memoryFilesystems keep their files only while mounted.
var memoryFilesystems = []string{"tmpfs", "ramfs"}

// mountOnlyOptions are the options of mount itself, not of a filesystem
// (libmount's optmap.c): the VFS flags, which a remount sets or clears
// whether it names them or not (atime aside: see remountOptions), and the
// options mount, systemd and the loop setup read, which the kernel never
// sees. Options starting with x-, X- or verity. are of the second kind.
var mountOnlyOptions = []string{
	"ro", "rw", "exec", "noexec", "suid", "nosuid", "dev", "nodev", "sync", "async", "dirsync",
	"remount", "bind", "rbind", "sub", "nosub", "silent", "loud", "mand", "nomand",
	"atime", "noatime", "iversion", "noiversion", "diratime", "nodiratime", "relatime", "norelatime",
	"strictatime", "nostrictatime", "lazytime", "nolazytime", "symfollow", "nosymfollow",
	"private", "rprivate", "shared", "rshared", "slave", "rslave", "unbindable", "runbindable",
	"defaults", "auto", "noauto", "user", "nouser", "users", "nousers", "owner", "noowner",
	"group", "nogroup", "_netdev", "comment", "nofail", "loop", "offset", "sizelimit",
	"encryption", "uhelper", "helper",
}

// droppedOptions lists the options of old that are the filesystem's own
// (not in mountOnlyOptions) and that options does not name, as such or
// with "no" before or taken away: size=8m, when options sets no size, or
// data=journal. A remount keeps them in force.
func droppedOptions(old, options []string) []string {
	key := func(o string) string {
		name, _, _ := strings.Cut(o, "=")
		return strings.TrimPrefix(name, "no")
	}
	named := map[string]bool{}
	for _, o := range options {
		named[key(o)] = true
	}
	var dropped []string
	for _, o := range old {
		name, _, _ := strings.Cut(o, "=")
		if slices.Contains(mountOnlyOptions, name) || named[key(o)] ||
			slices.ContainsFunc([]string{"x-", "X-", "verity."}, func(p string) bool { return strings.HasPrefix(name, p) }) {
			continue
		}
		dropped = append(dropped, o)
	}
	return dropped
}

// remountOptions is mount's -o for a remount to an entry with options:
// mount adds the entry's own. A bind mount is remounted as one, or the
// filesystem under it would take its options, such as ro. Without an atime
// option the kernel keeps the one in force, so relatime, the kernel's
// default, is named: a remount then gives what a mount at boot gives.
func remountOptions(options []string) string {
	o := "remount"
	if hasOption(options, "bind", "rbind") {
		o += ",bind"
	}
	if !hasOption(options, "noatime", "relatime", "strictatime") {
		o += ",relatime"
	}
	return o
}

// systemctlUnit runs systemctl verb on the unit systemd names for path,
// with the suffix, such as "automount".
func systemctlUnit(c *resource.Ctx, verb, path, suffix string) error {
	unit, err := unitName(c, path, suffix)
	if err != nil {
		return err
	}
	_, err = c.Exec("systemctl", verb, unit)
	return err
}

// unitName is the unit systemd names for path, with the suffix.
func unitName(c *resource.Ctx, path, suffix string) (string, error) {
	unit, err := c.Exec("systemd-escape", "--path", "--suffix="+suffix, path)
	return strings.TrimSpace(unit), err
}

// checkFileBind refuses to bind-mount a file onto a missing path: tend
// makes directories, and a file goes only onto a file.
func (s *MountSpec) checkFileBind() error {
	if !s.bind() {
		return nil
	}
	if fi, err := os.Stat(s.Source); err != nil || fi.IsDir() {
		return nil // mount says what is wrong with the source
	}
	if fi, err := lstat(s.Path); err != nil || fi != nil {
		return err
	}
	return fmt.Errorf("mount point %s does not exist: a file is bind-mounted only onto a file; create it first, with a file resource in depends_on", s.Path)
}

// makeMountPoint makes path and its missing parents, mode 0755, each
// marked as tend's (markCreated), and returns the topmost directory it
// made, "" when path was there.
func makeMountPoint(path string) (string, error) {
	var missing []string
	for p := path; ; p = filepath.Dir(p) {
		fi, err := lstat(p)
		if err != nil {
			return "", err
		}
		if fi != nil {
			break
		}
		missing = append(missing, p)
	}
	if len(missing) == 0 {
		return "", nil
	}
	created := missing[len(missing)-1]
	for _, p := range slices.Backward(missing) {
		if err := makeDir(p); err != nil {
			return "", errors.Join(err, removeMountPoint(nil, path, created, false))
		}
	}
	return created, nil
}

// makeDir makes the directory p, mode 0755 whatever the agent's umask,
// marked as tend's.
func makeDir(p string) error {
	e, err := walkTo(p)
	if err != nil {
		return err
	}
	defer e.Close()
	d, err := e.mkdir(0o755)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Chmod(0o755); err != nil {
		return err
	}
	return markCreated(d)
}

// removeMountPoint removes path, then its parents, while they are empty
// directories tend made: those up to created, the topmost one Create made
// (kept in state, for filesystems without user extended attributes), and, when
// marked, any makeMountPoint marked, as an Update makes them too. It stops
// at a directory a resource that stays in the config manages (c nil: none
// does). One already gone is passed: a removal may run again.
func removeMountPoint(c *resource.Ctx, path, created string, marked bool) error {
	for p := path; p != "/"; p = filepath.Dir(p) {
		if c != nil && staying(c, p) {
			return nil
		}
		fi, err := lstat(p)
		if err != nil {
			return err
		}
		if fi == nil {
			continue
		}
		made := fi.IsDir() && created != "" && (p == created || strings.HasPrefix(p, created+"/"))
		if !made && marked && fi.IsDir() {
			if made, err = createdByTend(p); err != nil {
				return err
			}
		}
		if !made {
			return nil
		}
		err = removeEmpty(p)
		switch {
		case errors.Is(err, syscall.ENOTEMPTY), errors.Is(err, syscall.EEXIST), errors.Is(err, syscall.EBUSY):
			return nil
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return err
		}
	}
	return nil
}

// Delete unmounts the spec's source, also one deleted or detached since,
// deletes the entries for the mount point and removes the directories tend
// made for it. Another filesystem mounted there since stays, also one that a
// link put in the way leads to. A busy filesystem, or one at a path someone
// could swap for a link, which umount follows, fails it before /etc/fstab
// changes.
func (mountImpl) Delete(c *resource.Ctx, s *MountSpec, d mountData) error {
	if !s.FstabOnly {
		top, matched, err := s.top(c)
		if link, ok := errors.AsType[*linkError](err); ok {
			c.Logf("keeping what is mounted at %s: %v", s.Path, link)
			return editFstab(c, fstabRule(fstabMountKey, s.Path, nil))
		}
		if err != nil {
			return err
		}
		who, err := swappable(s.Path)
		if err != nil {
			return err
		}
		ours := top != nil && (matched || s.mountsGone(*top, hostProbe(c)))
		if ours && who != "" {
			return fmt.Errorf("%s could be swapped for a link (%s), which umount, run as root, would follow: unmount it yourself, then apply again", s.Path, who)
		}
		// What an automount mounted goes first: stopping the automount would
		// detach it even while it is in use.
		if ours && top.FSType != "autofs" {
			if _, err := unmount(c, s.Path, top); err != nil {
				return err
			}
		}
		if s.automount() && who == "" && systemdBooted() {
			if err := stopAutomount(c, s.Path); err != nil {
				return err
			}
		}
	}
	if err := editFstab(c, fstabRule(fstabMountKey, s.Path, nil)); err != nil {
		return err
	}
	if s.FstabOnly {
		return nil
	}
	return removeMountPoint(c, s.Path, d.CreatedDir, true)
}

// mountinfoPath lists the mounts the agent sees. Unit tests point it
// elsewhere.
var mountinfoPath = "/proc/self/mountinfo"

// mountInfo is one line of /proc/self/mountinfo, unescaped.
type mountInfo struct {
	ID, Parent int
	Root       string // what of the filesystem is mounted, "/" for all of it
	Point      string
	FSType     string
	Source     string
}

// parseMountinfo reads /proc/self/mountinfo (proc(5)): mount ID, parent
// ID, major:minor, root, mount point, options, optional fields, "-",
// filesystem type, source, super options. Lines it cannot read are
// skipped.
func parseMountinfo(content []byte) []mountInfo {
	var out []mountInfo
	for _, l := range splitLines(content) {
		f := blankFields(l)
		sep := slices.Index(f, "-")
		if sep < 6 || len(f) < sep+3 {
			continue
		}
		id, err1 := strconv.Atoi(f[0])
		parent, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			continue
		}
		out = append(out, mountInfo{
			ID:     id,
			Parent: parent,
			Root:   fstabUnescape(f[3]),
			Point:  fstabUnescape(f[4]),
			FSType: fstabUnescape(f[sep+1]),
			Source: fstabUnescape(f[sep+2]),
		})
	}
	return out
}

// topMount is the mount at point that no other mount there sits on, nil
// when nothing is mounted at point. Several mounts stack at a point when
// each is mounted over the one before.
func topMount(mounts []mountInfo, point string) *mountInfo {
	var at []mountInfo
	under := map[int]bool{}
	for _, m := range mounts {
		if m.Point == point {
			at = append(at, m)
			under[m.Parent] = true
		}
	}
	for _, m := range slices.Backward(at) {
		if !under[m.ID] {
			return &m
		}
	}
	return nil
}

// kernelPath is path as the kernel lists it in mountinfo and /proc/swaps:
// the directories that lead to it with their symlinks resolved, when they
// exist.
func kernelPath(path string) string {
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(dir, filepath.Base(path))
	}
	return path
}

// top reads the top mount at the spec's path, reached as walkTo reaches it, a
// path of the kernel's (kernelPath), nil when there is none, and
// whether it mounts the spec's source. The path itself is looked at only
// when nothing is mounted there, for a symlink: a mount point is no
// symlink, and a stat of a hard NFS mount whose server does not answer
// waits for the server, which would hang every plan on the host.
func (s *MountSpec) top(c *resource.Ctx) (*mountInfo, bool, error) {
	content, err := os.ReadFile(mountinfoPath)
	if err != nil {
		return nil, false, err
	}
	e, err := walkTo(s.Path)
	if isGone(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer e.Close()
	top := topMount(parseMountinfo(content), e.path)
	if top == nil {
		fi, err := e.lstat()
		if err != nil {
			return nil, false, err
		}
		if fi != nil && fi.Mode()&os.ModeSymlink != 0 {
			return nil, false, fmt.Errorf("%s is a symlink: mount at the path it points to", s.Path)
		}
		return nil, false, nil
	}
	ok, err := s.mounts(*top, hostProbe(c))
	return top, ok, err
}

// mountProbe is what telling a mount's source apart reads on the host.
// Unit tests replace it.
type mountProbe struct {
	// stat gives the device and inode of path, links followed, and
	// whether it is a regular file.
	stat func(path string) (dev, ino uint64, regular bool, err error)
	// blkid finds the device a tag (UUID=...) names; ok is false when no
	// device has it.
	blkid func(tag string) (dev string, ok bool, err error)
	// backingFile is the file the loop device dev reads, "" when dev is no
	// loop device in use.
	backingFile func(dev string) string
	// realPath is path with its symlinks resolved.
	realPath func(path string) (string, error)
}

// hostProbe reads the host.
func hostProbe(c *resource.Ctx) mountProbe {
	return mountProbe{
		stat: func(path string) (uint64, uint64, bool, error) {
			fi, err := os.Stat(path)
			if err != nil {
				return 0, 0, false, err
			}
			st := fi.Sys().(*syscall.Stat_t)
			return uint64(st.Dev), uint64(st.Ino), fi.Mode().IsRegular(), nil
		},
		blkid: func(tag string) (string, bool, error) {
			out, err := c.Exec("blkid", "-l", "-o", "device", "-t", tag)
			if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 2 {
				return "", false, nil
			}
			if err != nil {
				return "", false, err
			}
			return strings.TrimSpace(out), true, nil
		},
		backingFile: func(dev string) string {
			if !strings.HasPrefix(dev, "/dev/loop") {
				return ""
			}
			b, err := os.ReadFile(filepath.Join("/sys/block", filepath.Base(dev), "loop/backing_file"))
			if err != nil {
				return ""
			}
			return strings.TrimSuffix(string(b), "\n")
		},
		realPath: filepath.EvalSymlinks,
	}
}

// tagPrefixes are the fstab tags blkid resolves to a device.
var tagPrefixes = []string{"UUID=", "LABEL=", "PARTUUID=", "PARTLABEL="}

func hasTag(source string) bool {
	return slices.ContainsFunc(tagPrefixes, func(t string) bool { return strings.HasPrefix(source, t) })
}

// mounts reports whether top, the top mount at the spec's path, mounts the
// spec's source:
//  1. an automount's autofs, before it mounts the source;
//  2. for a bind mount, the source's own directory or file;
//  3. for a tag (UUID=...), the device blkid finds, as in 4;
//  4. for a local path, the loop device that reads it, when it is a regular
//     file, or else the same device, symlinks resolved (/dev/mapper/vg-lv
//     is /dev/dm-0);
//  5. otherwise the same source (tmpfs, host:/export, //host/share), the
//     path of a network share cleaned (netSource).
//
// The filesystem type is not compared: NFS mounts show as nfs4.
func (s *MountSpec) mounts(top mountInfo, p mountProbe) (bool, error) {
	if s.automount() && top.FSType == "autofs" {
		return true, nil
	}
	if s.bind() {
		dev, ino, _, err := p.stat(s.Path)
		if err != nil {
			return false, err
		}
		sdev, sino, _, err := p.stat(s.Source)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return err == nil && dev == sdev && ino == sino, err
	}
	src := s.Source
	if hasTag(src) {
		dev, ok, err := p.blkid(src)
		if err != nil || !ok {
			return false, err
		}
		src = dev
	}
	if !strings.HasPrefix(src, "/") || strings.HasPrefix(src, "//") {
		// Not a local path: //host/share is a CIFS share.
		return netSource(src) == netSource(top.Source), nil
	}
	if _, _, regular, err := p.stat(src); err == nil && regular {
		real, err := p.realPath(src)
		if err != nil {
			return false, err
		}
		return p.backingFile(top.Source) == real, nil
	}
	return samePath(p, src, top.Source), nil
}

// mountsGone reports whether top mounts the spec's source as it was before it
// was deleted, or its device detached. mounts then says no: the path or the
// tag names nothing, or something new. The kernel marks a deleted directory
// or file of a bind mount, and a deleted file under a loop device; of a
// detached device, only the name is left.
func (s *MountSpec) mountsGone(top mountInfo, p mountProbe) bool {
	src := kernelPath(s.Source)
	if s.bind() {
		root, deleted := strings.CutSuffix(top.Root, "//deleted")
		return deleted && strings.HasSuffix(src, root)
	}
	if file, deleted := strings.CutSuffix(p.backingFile(top.Source), " (deleted)"); deleted {
		return file == src
	}
	missing := func(path string) bool {
		_, _, _, err := p.stat(path)
		return errors.Is(err, fs.ErrNotExist)
	}
	if hasTag(s.Source) {
		if _, found, err := p.blkid(s.Source); found || err != nil {
			return false
		}
	} else if !strings.HasPrefix(s.Source, "/dev/") || !missing(s.Source) {
		return false
	}
	return strings.HasPrefix(top.Source, "/dev/") && missing(top.Source)
}

// netSource is a source with the path of a network share cleaned, as the
// kernel may list it: NFSv4 rebuilds "host:/export/" from the export's
// directories as "host:/export", and CIFS drops the slash after
// "//host/share/". Other sources stay as they are.
func netSource(src string) string {
	if strings.HasPrefix(src, "//") {
		return "/" + path.Clean(src[1:])
	}
	if i := strings.Index(src, ":/"); i > 0 {
		return src[:i+1] + path.Clean(src[i+1:])
	}
	return src
}

// samePath reports whether a and b name the same file once their symlinks
// are resolved; a path that cannot be resolved is compared as written.
func samePath(p mountProbe, a, b string) bool {
	resolve := func(x string) string {
		if r, err := p.realPath(x); err == nil {
			return r
		}
		return filepath.Clean(x)
	}
	return resolve(a) == resolve(b)
}
