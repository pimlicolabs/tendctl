package resources

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// This file is what file, directory and symlink share to keep their path
// clear (absent = true). Each deletes only its own kind of thing.

// What can be at a path, by the resource type that manages it.
const (
	aFile      = "file"
	aDirectory = "directory"
	aSymlink   = "symlink"
)

// typeAt is the type of what has the mode m, and what a person calls it. typ
// is "" when no type manages it.
func typeAt(m fs.FileMode) (typ, what string) {
	switch {
	case m.IsRegular():
		return aFile, "regular file"
	case m.IsDir():
		return aDirectory, "directory"
	case m&fs.ModeSymlink != 0:
		return aSymlink, "symbolic link"
	}
	return "", fileKind(m)
}

// unwanted finds what an absent resource of type typ is to delete at path,
// walking there as Create does. e is nil when nothing is there, also because a
// directory above it is missing. What is of another type is an error.
func unwanted(path, typ string) (e *entry, fi fs.FileInfo, err error) {
	e, err = walkTo(path)
	if isGone(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	fi, err = e.lstat()
	if err == nil && fi != nil {
		switch is, what := typeAt(fi.Mode()); is {
		case typ:
			return e, fi, nil
		case "":
			err = fmt.Errorf("%s is a %s: tend deletes only files, directories and symbolic links, so delete it by hand", path, what)
		default:
			err = fmt.Errorf("%s is a %s: to delete it, use a %s resource with absent = true instead of a %s", path, what, is, typ)
		}
	}
	e.Close()
	return nil, nil, err
}

// clearPath deletes what is at path with remove, if it is of type
// typ. locked says that tend locked it itself, with the attributes of the spec it
// was last applied with: the lock is lifted first. It returns where the path
// led.
func clearPath(c *resource.Ctx, path, typ string, locked bool, remove func(e *entry) error) (placed, error) {
	e, _, err := unwanted(path, typ)
	if err != nil || e == nil {
		return placed{}, err
	}
	defer e.Close()
	c.Logf("deleting %s", path)
	return e.placed(), e.removeUnlocked(locked, func() error { return remove(e) })
}

// refuseTree is an error when the directory at real, a path with no link on
// the way, must not be deleted with everything in it: it is /, or it holds
// tend's own state or is part of it.
func refuseTree(c *resource.Ctx, real string) error {
	if real == "/" {
		return errors.New("tend does not delete /")
	}
	state := resource.RealFile(c.DataDir)
	// The links that lead to the state are part of it.
	for _, p := range append(resource.Links(c.DataDir), c.DataDir, state) {
		if atOrUnder(p, real) || atOrUnder(real, state) {
			return fmt.Errorf("tend does not delete %s: its own state is in %s", real, filepath.Dir(c.DataDir))
		}
	}
	return nil
}

// refuseManaged is an error when a resource in the config manages something in
// the directory at real, a path with no link on the way. The plan refuses that
// too, but the way there may lead elsewhere since.
func refuseManaged(c *resource.Ctx, real string) error {
	for _, p := range slices.Sorted(maps.Keys(c.Managed)) {
		if atOrUnder(p, real) && staying(c, p) {
			return fmt.Errorf("tend does not delete %s: another resource manages %s", real, p)
		}
	}
	return nil
}

// atOrUnder reports whether path is dir or in it.
func atOrUnder(path, dir string) bool { return path == dir || strings.HasPrefix(path, dir+"/") }

// absentExcludes is the error of a spec with absent set that also has any of the
// attributes in set, which say what a present thing is like; nil without any.
func absentExcludes(set map[string]bool) error {
	var names []string
	for name, is := range set {
		if is {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	return fmt.Errorf("absent excludes %s", strings.Join(names, ", "))
}
