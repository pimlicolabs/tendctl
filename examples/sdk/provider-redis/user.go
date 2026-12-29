package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

type userSpec struct {
	Name     string           `hcl:"name" json:"name" doc:"The user's name. Another name is another user."`
	Password *provider.Secret `hcl:"password,optional" json:"password,omitempty" doc:"The password. Omit it to leave the user's passwords alone; a new user then has none."`
	Enabled  *bool            `hcl:"enabled,optional" json:"enabled,omitempty" doc:"Whether one can log in as the user. Default true."`
	Keys     []string         `hcl:"keys" json:"keys" doc:"Patterns of the keys that the user can use, such as \"app:*\"."`
	Commands []string         `hcl:"commands" json:"commands" doc:"The commands that the user can run, such as \"get\". It takes no categories, such as @read."`
}

var commandName = regexp.MustCompile(`^[a-z0-9._-]+$`)

// Normalize sets the defaults and checks what the config says.
func (s *userSpec) Normalize() error {
	switch {
	case s.Name == "" || strings.ContainsAny(s.Name, " \x00"):
		return fmt.Errorf("name %q: it cannot be empty or hold a space", s.Name)
	case s.Name == "default":
		return errors.New(`name "default": this user comes with the server, and tend itself logs in as it`)
	case s.Password != nil && *s.Password == "":
		return errors.New("password cannot be empty: omit it for a user without one")
	}
	if s.Enabled == nil {
		s.Enabled = new(true)
	}
	for _, k := range s.Keys {
		if k == "" || strings.ContainsAny(k, " \x00") {
			return fmt.Errorf("keys %q: a pattern cannot be empty or hold a space", k)
		}
		if k == "*" && len(s.Keys) > 1 {
			return errors.New(`keys: "*" has all keys, so leave out the others`)
		}
	}
	for _, name := range s.Commands {
		// A list with categories comes back from Redis as another one.
		if !commandName.MatchString(name) {
			return fmt.Errorf("commands %q: use the name of a command, in lower case, such as \"get\"", name)
		}
	}
	// Redis gives them back in an order of its own. Read sorts them too.
	slices.Sort(s.Keys)
	slices.Sort(s.Commands)
	s.Keys, s.Commands = slices.Compact(s.Keys), slices.Compact(s.Commands)
	return nil
}

// userObserved is what tend compares and shows in a plan.
type userObserved struct {
	Password string   `json:"password,omitempty"` // a digest
	Enabled  bool     `json:"enabled"`
	Keys     []string `json:"keys"`
	Commands []string `json:"commands"`
}

type user struct{}

// User is the redis_user type.
var User = resource.Define[userSpec, userObserved, struct{}](
	"redis_user",
	"A user of the Redis server on the host (7.0 or later). "+
		"tend runs redis-cli, which has to get in on port 6379 without a password. "+
		"Redis writes its users to its aclfile, or to redis.conf when it has none. "+
		"Removing the resource deletes the user.",
	false, // the ID is not a path
	user{},
)

func (user) ID(s *userSpec) string { return s.Name }

func (user) Read(c *resource.Ctx, s *userSpec) (o userObserved, exists bool, err error) {
	var live *struct { // null when there is no such user
		Flags, Passwords []string
		Commands, Keys   string
	}
	err = query(c, &live, "ACL", "GETUSER", s.Name)
	if err != nil || live == nil {
		return o, false, unseen(c, err)
	}
	o.Enabled = slices.Contains(live.Flags, "on")
	o.Keys = rules(live.Keys, "~")
	o.Commands = rules(strings.TrimPrefix(live.Commands, "-@all"), "+")
	if s.Password != nil {
		stored := strings.Join(live.Passwords, " ")
		if slices.Contains(live.Flags, "nopass") {
			stored = "any password"
		}
		o.Password, err = observePassword(c, *s.Password, stored)
	}
	return o, true, err
}

// rules reads the rules of a user, such as "~app:* ~jobs". It leaves out the
// sign that all of them have when tend made them. A rule with another sign, made
// by hand, keeps it.
func rules(text, sign string) []string {
	out := strings.Fields(text)
	for i := range out {
		out[i] = strings.TrimPrefix(out[i], sign)
	}
	slices.Sort(out)
	return out
}

// observePassword returns what stands for the user's password: the digest of
// want when the server has that one, and otherwise the digest of what it has.
func observePassword(c *resource.Ctx, want provider.Secret, stored string) (string, error) {
	switch {
	case stored == "":
		return "", nil
	case want.Kept(): // from the state, which has only the digest
		return string(want), nil
	case stored == hash(want):
		return provider.Digest(c, string(want))
	}
	return provider.Digest(c, stored)
}

// hash is a password as Redis keeps it.
func hash(password provider.Secret) string {
	sum := sha256.Sum256([]byte(password))
	return hex.EncodeToString(sum[:])
}

func (user) Desired(c *resource.Ctx, s *userSpec) (o userObserved, err error) {
	o = userObserved{Enabled: *s.Enabled, Keys: s.Keys, Commands: s.Commands}
	if s.Password != nil {
		o.Password, err = provider.Digest(c, string(*s.Password))
	}
	return o, err
}

func (t user) Create(c *resource.Ctx, s *userSpec, existing *userObserved) (struct{}, error) {
	var current userObserved // a new user is disabled and can do nothing
	if existing != nil {
		current = *existing
	}
	return struct{}{}, t.Update(c, s, current, struct{}{})
}

func (t user) Update(c *resource.Ctx, s *userSpec, current userObserved, _ struct{}) error {
	want, err := t.Desired(c, s)
	if err != nil {
		return err
	}
	command, password := append([]string{"ACL", "SETUSER", s.Name}, changes(current, want)...), ""
	if s.Password != nil && want.Password != current.Password {
		command, password = append(command, "resetpass"), "#"+hash(*s.Password)
	}
	// A server that cannot save its users fails here, before anything changed.
	if err := save(c); err != nil {
		return err
	}
	if _, err := redis(c, password, command...); err != nil {
		return err
	}
	return save(c)
}

// changes returns the arguments of ACL SETUSER that turn a user from current to
// want. They leave alone what does not differ: it can be an attribute that the
// config ignores.
func changes(current, want userObserved) []string {
	var out []string
	if want.Enabled != current.Enabled {
		out = append(out, map[bool]string{true: "on", false: "off"}[want.Enabled])
	}
	if !slices.Equal(want.Keys, current.Keys) {
		out = append(out, "resetkeys")
		for _, k := range want.Keys {
			out = append(out, "~"+k)
		}
	}
	if !slices.Equal(want.Commands, current.Commands) {
		out = append(out, "nocommands")
		for _, name := range want.Commands {
			out = append(out, "+"+name)
		}
	}
	return out
}

// save has the server write its users to disk. Without it they are gone after a
// restart.
func save(c *resource.Ctx) error {
	var config struct{ ACLFile string }
	if err := query(c, &config, "CONFIG", "GET", "aclfile"); err != nil {
		return err
	}
	command := []string{"CONFIG", "REWRITE"}
	if config.ACLFile != "" {
		command = []string{"ACL", "SAVE"}
	}
	_, err := redis(c, "", command...)
	return err
}

func (user) Delete(c *resource.Ctx, s *userSpec, _ struct{}) error {
	// Redis deletes a user that is not there without an error.
	if _, err := redis(c, "", "ACL", "DELUSER", s.Name); err != nil {
		return deleted(c, err)
	}
	return save(c)
}

func (user) CheckRemovals(c *resource.Ctx, specs []*userSpec) ([]resource.RemovalCheck, error) {
	return checkRemovals(c, len(specs))
}
