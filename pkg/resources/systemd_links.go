package resources

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/pimlicolabs/tendctl/pkg/nss"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// unitLinks compares the links that enable a unit with those that the [Install]
// sections of its files name. systemd makes the links only when a unit is enabled,
// and any of them is enough for it to call the unit enabled.
//
// A link that the sections do not name can be from an earlier section, and is wrong
// then, or someone made it on purpose. Nothing on the host tells the two apart, so
// tend keeps which links the sections named (namedLinks).
type unitLinks struct {
	unit string // the name that systemd has for the unit: the config can have an alias
	file string // where the links lead
	// was and now are what tend keeps of the links until they are right, and then. was
	// is nil when it keeps nothing yet, and now when the sections name no link: those
	// there are stay then, as the unit would not start at boot without them.
	was, now *namedLinks
	// missing are links that the sections name and that are not there, and left those
	// that only an earlier section named.
	missing, left []string
	// also says that the sections name other units to enable than before.
	also bool
	// refused is why systemctl refuses the sections. The unit cannot be enabled then, and
	// its links are left alone.
	refused error
}

// namedLinks is what tend keeps, in its data directory, of the links that the
// [Install] sections of a unit named when they were last seen to.
type namedLinks struct {
	// Files is the SHA-256 of the unit's files, or "" when they are about to change.
	Files string `json:"files"`
	// Links are the links that were there then, by their paths in the directory of
	// units. One that enabling the unit does not make is not among them, so that it is
	// not missed at every plan.
	Links []string `json:"links"`
	// Aliases are those that only an earlier section named, and that stay as long as the
	// config needs them (namesService).
	Aliases []string `json:"aliases,omitempty"`
	// Also holds the Also= lines.
	Also string `json:"also,omitempty"`
}

// lookLinks compares the links of a unit that is, or is to be, enabled. props are what
// show says of it.
func lookLinks(c *resource.Ctx, s *SystemdServiceSpec, props map[string]string) (*unitLinks, error) {
	l := &unitLinks{unit: cmp.Or(props["Id"], s.Name), file: props["FragmentPath"]}
	text, err := unitFiles(c, s)
	if resource.Interrupted(err) {
		return nil, err
	} else if err != nil {
		return l, nil // it has no file
	}
	l.was, err = readNamedLinks(c, s)
	if err == nil && l.was == nil && l.unit != s.Name {
		// The config can have the unit by its own name too, and know its links by that.
		l.was, err = readNamedLinks(c, &SystemdServiceSpec{Name: l.unit, User: s.User})
	}
	if err != nil {
		return nil, err
	}
	dirs, err := linkDirs(s)
	if err != nil {
		return nil, err
	}

	l.now = &namedLinks{Files: sha256Hex(text)}
	if l.was != nil && l.was.Files == l.now.Files {
		l.now.Links, l.now.Also = l.was.Links, l.was.Also
	} else {
		named, refused, err := sectionLinks(c, l.unit, text)
		if err != nil {
			return nil, err
		} else if len(named) == 0 {
			l.now, l.refused = nil, refused
			return l, nil
		}
		l.now.Links = slices.Sorted(maps.Keys(named))
		for _, line := range alsoLines.FindAll(text, -1) {
			l.now.Also += string(line) + "\n"
		}
	}

	known := func(path string) bool { return l.was != nil && slices.Contains(l.was.Links, path) }
	for _, path := range l.now.Links {
		if c.Absent[filepath.Join(dirs[0], path)] {
			continue // a resource keeps it off the host
		}
		there, own := findLink(l.unit, dirs, path)
		// An alias can be another unit's. One that is new to the section moves here.
		if !there || !own && l.was != nil && !known(path) {
			l.missing = append(l.missing, path)
		}
	}
	if l.was != nil {
		for _, path := range slices.Concat(l.was.Links, l.was.Aliases) {
			full := filepath.Join(dirs[0], path)
			if _, own := findLink(l.unit, dirs[:1], path); !own || slices.Contains(l.now.Links, path) || staying(c, full) || forgottenFile(c, full) {
				continue
			}
			if needed, err := namesService(c, s, path, full); err != nil {
				return nil, err
			} else if needed {
				l.now.Aliases = append(l.now.Aliases, path)
			} else {
				l.left = append(l.left, path)
			}
		}
		l.also = l.now.Also != "" && l.now.Also != l.was.Also
	}
	return l, nil
}

// problems says what is wrong with the links, a sentence each.
func (l *unitLinks) problems() []string {
	var out []string
	for _, path := range l.missing {
		out = append(out, "the link "+path+" is missing")
	}
	for _, path := range l.left {
		out = append(out, "the link "+path+" is left of an earlier [Install] section")
	}
	if l.also {
		out = append(out, "Also= changed since the unit was enabled")
	}
	if l.refused != nil && l.was != nil { // otherwise tend has not seen to its links yet
		out = append(out, "systemctl refuses the [Install] section")
	}
	return out
}

// makeMissing makes the links that are missing, and no other: systemctl enable would
// also enable the units that Also= names, which someone can have disabled since, and take
// an alias back that another unit has by now. So systemctl does it only when Also=
// changed.
func (l *unitLinks) makeMissing(c *resource.Ctx, s *SystemdServiceSpec) error {
	for _, path := range l.missing {
		if err := makeLink(c, s, path, l.file); err != nil {
			return err
		}
	}
	if l.also {
		dirs, err := linkDirs(s)
		if err != nil {
			return err
		}
		before := linksIn(dirs[0])
		if _, err := s.systemctl(c, "enable", "--force", l.unit); err != nil {
			return err
		}
		after := linksIn(dirs[0])
		for path, target := range before {
			if after[path] != target {
				if err := makeLink(c, s, path, target); err != nil {
					return err
				}
			}
		}
	}
	_, err := s.systemctl(c, "daemon-reload") // enable alone does it by itself
	return err
}

// removeLeft removes the links that are left of an earlier section.
func (l *unitLinks) removeLeft(c *resource.Ctx, s *SystemdServiceSpec) error {
	if len(l.left) == 0 {
		return nil
	}
	for _, path := range l.left {
		if err := removeLink(c, s, path); err != nil {
			return err
		}
	}
	_, err := s.systemctl(c, "daemon-reload")
	return err
}

// keep records the links, once they are right.
func (l *unitLinks) keep(c *resource.Ctx, s *SystemdServiceSpec) error {
	if l.now == nil {
		return nil
	}
	dirs, err := linkDirs(s)
	if err != nil {
		return err
	}
	l.now.Links = slices.DeleteFunc(slices.Clone(l.now.Links), func(path string) bool {
		there, _ := findLink(l.unit, dirs, path)
		return !there
	})
	return l.now.write(c, s)
}

// beforeNewFile records the links that the unit's files name now, before tend writes
// another one: also when it is killed then, it knows which are of an earlier section.
func beforeNewFile(c *resource.Ctx, s *SystemdServiceSpec) error {
	props, err := show(c, s)
	if err != nil {
		return err
	}
	l, err := lookLinks(c, s, props)
	if err != nil || l.now == nil {
		return err
	}
	if l.was != nil {
		for _, path := range slices.Concat(l.was.Links, l.was.Aliases) {
			if !slices.Contains(l.now.Links, path) {
				l.now.Links = append(l.now.Links, path)
			}
		}
	}
	l.now.Files, l.now.Aliases = "", nil
	return l.keep(c, s)
}

// linkDirs returns the directories whose links enable the unit: first the one in which
// systemctl enable makes them, and for a user's unit also that of every user's.
func linkDirs(s *SystemdServiceSpec) ([]string, error) {
	if s.User == "" {
		return []string{unitDir}, nil
	}
	u, err := nss.Lookup(s.User)
	if err != nil {
		return nil, err
	}
	return []string{filepath.Join(u.HomeDir, ".config/systemd/user"), "/etc/systemd/user"}, nil
}

// namesService reports whether the config has a service by the name of this link at
// full, an alias, as it can have sshd for ssh on Debian, and there is no unit of that name
// without the link. It stays then, when the section names it no more. When there is one,
// such as after a package was split in two, the link would hide it.
func namesService(c *resource.Ctx, s *SystemdServiceSpec, path, full string) (bool, error) {
	other := &SystemdServiceSpec{Name: path, User: s.User}
	if !slices.Contains(fileNames(s.Name), path) && !declared(c, "systemd_service", unitImpl{}.ID(other)) {
		return false, nil
	}
	hides, err := hidesUnit(c, other, full)
	return !hides, err
}

// findLink looks for a link in the directories. own says that it is one to the unit:
// one by another name, an alias, can be another unit's.
func findLink(unit string, dirs []string, path string) (there, own bool) {
	for _, dir := range dirs {
		full := filepath.Join(dir, path)
		if _, err := os.Lstat(full); err != nil {
			continue
		}
		there = true
		target, err := os.Readlink(full)
		if names := fileNames(unit); err == nil && (filepath.Base(path) == unit || slices.Contains(names, filepath.Base(target))) {
			return true, true
		}
	}
	return there, false
}

// makeLink makes a link that enables a unit, in the place of one that leads to another
// unit, but not of a file. What is in a home is made as the user.
func makeLink(c *resource.Ctx, s *SystemdServiceSpec, path, target string) error {
	dirs, err := linkDirs(s)
	if err != nil {
		return err
	}
	path = filepath.Join(dirs[0], path)
	if fi, err := lstatPlain(path); err != nil {
		return err
	} else if fi != nil && fi.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("%s is to be a link to %s, but is a file", path, target)
	}
	if s.User == "" {
		return errors.Join(removeFile(path), os.MkdirAll(filepath.Dir(path), 0o755), os.Symlink(target, path))
	}
	if _, err := c.Run(resource.Command{Name: "mkdir", Args: []string{"-p", "--", filepath.Dir(path)}, User: s.User}); err != nil {
		return err
	}
	_, err = c.Run(resource.Command{Name: "ln", Args: []string{"-sfT", "--", target, path}, User: s.User})
	return err
}

// removeLink removes a link that enables the unit, and its directory when that is empty
// then, as systemctl disable does. What is in a home is removed as the user.
func removeLink(c *resource.Ctx, s *SystemdServiceSpec, path string) error {
	if s.User == "" {
		return removeUnitLink(c, path)
	}
	dirs, err := linkDirs(s)
	if err != nil {
		return err
	}
	path = filepath.Join(dirs[0], path)
	if _, err := c.Run(resource.Command{Name: "rm", Args: []string{"-f", "--", path}, User: s.User}); err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != dirs[0] && !staying(c, dir) {
		_, err = c.Run(resource.Command{Name: "rmdir", Args: []string{"--ignore-fail-on-non-empty", "--", dir}, User: s.User})
	}
	return err
}

func namedLinksPath(c *resource.Ctx, s *SystemdServiceSpec) string {
	return filepath.Join(c.DataDir, "systemd_service-"+sha256Hex([]byte(unitImpl{}.ID(s)))[:16]+".json")
}

// readNamedLinks returns nil when tend has not seen to the unit's links yet.
func readNamedLinks(c *resource.Ctx, s *SystemdServiceSpec) (*namedLinks, error) {
	raw, err := os.ReadFile(namedLinksPath(c, s))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	n := new(namedLinks)
	if json.Unmarshal(raw, n) != nil {
		return nil, nil
	}
	return n, nil
}

// write saves n, readable by root alone.
func (n *namedLinks) write(c *resource.Ctx, s *SystemdServiceSpec) error {
	raw, err := json.Marshal(n)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		return err
	}
	self := meta{Mode: "0600", Owner: userName(uint32(os.Getuid())), Group: groupName(uint32(os.Getgid()))}
	return writeFile(namedLinksPath(c, s), raw, self, nil, "")
}

func removeNamedLinks(c *resource.Ctx, s *SystemdServiceSpec) error {
	if err := os.Remove(namedLinksPath(c, s)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
