package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/provider"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

type loginSpec struct {
	Registry string          `hcl:"registry,optional" json:"registry,omitempty" doc:"The registry's host, with its port if it has one, such as \"ghcr.io\". Default \"docker.io\", Docker Hub."`
	Username string          `hcl:"username" json:"username" doc:"The user to log in as."`
	Password provider.Secret `hcl:"password" json:"password" doc:"The password, or better an access token that can only pull. Plans show a digest of it. Docker keeps it in ~/.docker/config.json, readable for its user, unless a credential helper is set there."`
	User     string          `hcl:"user,optional" json:"user,omitempty" doc:"The user on the host whose docker command is logged in. Default \"root\", as whom tend's own Docker types pull."`
}

const hub = "docker.io"

func (s *loginSpec) Normalize() error {
	switch s.Registry {
	case "", "index.docker.io", "registry-1.docker.io", "https://index.docker.io/v1/":
		s.Registry = hub
	}
	if strings.ContainsAny(s.Registry, "/ ") || strings.HasPrefix(s.Registry, "-") {
		return fmt.Errorf("registry %q: use the host alone, such as \"ghcr.io\"", s.Registry)
	}
	if s.Username == "" || strings.Contains(s.Username, ":") {
		return errors.New("username cannot be empty or have a colon")
	}
	if s.Password == "" || strings.ContainsAny(string(s.Password), "\r\n") {
		return errors.New("password cannot be empty or have a line break")
	}
	if s.User == "" {
		s.User = "root"
	}
	return nil
}

// key is what Docker keeps the login under.
func (s *loginSpec) key() string {
	if s.Registry == hub {
		return "https://index.docker.io/v1/"
	}
	return s.Registry
}

// args are the arguments of a command for the registry: Docker Hub is none.
func (s *loginSpec) args(args ...string) []string {
	if s.Registry == hub {
		return args
	}
	return append(args, s.Registry)
}

type loginObserved struct {
	Username string `json:"username"`
	Password string `json:"password"` // a digest
}

type login struct{}

// Login is the docker_login type.
var Login = resource.Define[loginSpec, loginObserved, struct{}](
	"docker_login",
	"A login to an image registry, which docker pull and docker compose use. tend logs in with docker login, so the registry checks the password; a plan only compares it with the one kept on the host. List the login in depends_on of what pulls from the registry. Removing the resource logs out.",
	false,
	login{},
)

func (login) ID(s *loginSpec) string { return s.User + ": " + s.Registry }

func (login) Read(c *resource.Ctx, s *loginSpec) (o loginObserved, exists bool, err error) {
	raw, err := c.Output(resource.Command{Name: "sh", User: s.User,
		Args: []string{"-c", `[ ! -e "$HOME/.docker/config.json" ] || cat "$HOME/.docker/config.json"`}})
	if resource.UserMissing(err) || err == nil && strings.TrimSpace(raw) == "" {
		return o, false, nil // the same apply can make the user
	}
	if err != nil {
		return o, false, err
	}
	username, password, exists, err := credentials(c, s, []byte(raw))
	if err != nil || !exists {
		return o, false, err
	}
	o.Username = username
	if password == "" {
		// The registry gave a token in its place, so whether it is the same
		// cannot be told.
		password = string(s.Password)
	}
	if provider.Secret(password).Kept() {
		o.Password = password
	} else {
		o.Password, err = provider.Digest(c, password)
	}
	return o, true, err
}

// credentials finds the registry's login in a config.json, or in the
// credential helper it names. The password is "" when there is a token instead.
func credentials(c *resource.Ctx, s *loginSpec, raw []byte) (username, password string, exists bool, err error) {
	var config struct {
		Auths       map[string]struct{ Auth, IdentityToken string }
		CredsStore  string
		CredHelpers map[string]string
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return "", "", false, fmt.Errorf("the .docker/config.json of %s: %w", s.User, err)
	}
	helper := config.CredHelpers[s.key()]
	if helper == "" {
		helper = config.CredsStore
	}
	if helper != "" {
		out, err := c.Output(resource.Command{Name: "docker-credential-" + helper, Args: []string{"get"}, Stdin: s.key(), User: s.User})
		if err != nil {
			if strings.Contains(resource.Printed(err), "credentials not found") {
				err = nil
			}
			return "", "", false, err
		}
		var got struct{ Username, Secret string }
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			return "", "", false, fmt.Errorf("read what docker-credential-%s printed: %w", helper, err)
		}
		if got.Username == "<token>" {
			return s.Username, "", true, nil
		}
		return got.Username, got.Secret, true, nil
	}
	auth := config.Auths[s.key()]
	text, err := base64.StdEncoding.DecodeString(auth.Auth)
	if auth.Auth == "" || err != nil {
		return "", "", false, nil // none that Docker could use
	}
	username, password, _ = strings.Cut(strings.TrimRight(string(text), "\x00"), ":")
	if auth.IdentityToken != "" {
		password = ""
	}
	return username, password, true, nil
}

func (login) Desired(c *resource.Ctx, s *loginSpec) (loginObserved, error) {
	digest, err := provider.Digest(c, string(s.Password))
	return loginObserved{s.Username, digest}, err
}

func (t login) Create(c *resource.Ctx, s *loginSpec, existing *loginObserved) (struct{}, error) {
	if existing != nil {
		if want, err := t.Desired(c, s); err != nil || want == *existing {
			return struct{}{}, err
		}
	}
	return struct{}{}, t.login(c, s)
}

func (t login) Update(c *resource.Ctx, s *loginSpec, _ loginObserved, _ struct{}) error {
	return t.login(c, s)
}

func (login) login(c *resource.Ctx, s *loginSpec) error {
	_, err := run(c, resource.Command{Name: "docker", User: s.User, Stdin: string(s.Password),
		Args: s.args("login", "--username="+s.Username, "--password-stdin")})
	return err
}

func (login) Delete(c *resource.Ctx, s *loginSpec, _ struct{}) error {
	_, err := run(c, resource.Command{Name: "docker", User: s.User, Args: s.args("logout")})
	if resource.UserMissing(err) || resource.CommandMissing(err) {
		c.Logf("there is no login to remove any more")
		return nil
	}
	return err
}
