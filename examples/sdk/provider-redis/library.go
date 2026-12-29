package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

type librarySpec struct {
	Name string            `hcl:"name" json:"name" doc:"The library's name, as in the first line of its code: #!lua name=<name>. Another name is another library."`
	File provider.HostFile `hcl:"file" json:"file" doc:"Absolute path of the file on the host that has the code. Refer to the file resource that writes it."`
}

var libraryName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

func (s *librarySpec) Normalize() error {
	if !libraryName.MatchString(s.Name) {
		return fmt.Errorf("name %q: use letters, digits and \"_\"", s.Name)
	}
	if path := string(s.File); !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("file %q: use an absolute, clean path", path)
	}
	return nil
}

type libraryObserved struct {
	CodeSHA256 string `json:"code_sha256"`
}

func observeCode(code []byte) libraryObserved {
	sum := sha256.Sum256(code)
	return libraryObserved{hex.EncodeToString(sum[:])}
}

type library struct{}

// Library is the redis_library type.
var Library = resource.Define[librarySpec, libraryObserved, struct{}](
	"redis_library",
	"A library of functions in the Redis server on the host (7.0 or later). "+
		"tend runs redis-cli, which has to get in on port 6379 without a password. "+
		"Removing the resource deletes the library from the server.",
	false,
	library{},
)

func (library) ID(s *librarySpec) string { return s.Name }

func (library) Read(c *resource.Ctx, s *librarySpec) (o libraryObserved, exists bool, err error) {
	var live []struct {
		Code string `json:"library_code"`
	}
	err = query(c, &live, "FUNCTION", "LIST", "LIBRARYNAME", s.Name, "WITHCODE")
	if err != nil || len(live) == 0 {
		return o, false, unseen(c, err)
	}
	return observeCode([]byte(live[0].Code)), true, nil
}

func (library) Desired(c *resource.Ctx, s *librarySpec) (o libraryObserved, err error) {
	code, err := s.File.Content(c)
	if err != nil {
		return o, err
	}
	if nameIn(code) != s.Name {
		return o, fmt.Errorf("the first line of %s has to be #!lua name=%s", s.File, s.Name)
	}
	return observeCode(code), nil
}

var firstLine = regexp.MustCompile(`^#!\w+ name=(\w+)`)

// nameIn returns the name that the code of a library says it has, or "".
func nameIn(code []byte) string {
	if m := firstLine.FindSubmatch(code); m != nil {
		return string(m[1])
	}
	return ""
}

func (t library) Create(c *resource.Ctx, s *librarySpec, _ *libraryObserved) (struct{}, error) {
	return struct{}{}, t.load(c, s)
}

func (t library) Update(c *resource.Ctx, s *librarySpec, _ libraryObserved, _ struct{}) error {
	return t.load(c, s)
}

func (library) load(c *resource.Ctx, s *librarySpec) error {
	code, err := s.File.Content(c)
	if err != nil {
		return err
	}
	_, err = redis(c, string(code), "FUNCTION", "LOAD", "REPLACE")
	return err
}

func (library) Delete(c *resource.Ctx, s *librarySpec, _ struct{}) error {
	_, err := redis(c, "", "FUNCTION", "DELETE", s.Name)
	if strings.Contains(resource.Printed(err), "Library not found") {
		return nil // somebody deleted it by hand
	}
	return deleted(c, err)
}

func (library) CheckRemovals(c *resource.Ctx, specs []*librarySpec) ([]resource.RemovalCheck, error) {
	return checkRemovals(c, len(specs))
}
