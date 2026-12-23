package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/resource"
)

type imageSpec struct {
	Name       string            `hcl:"name" json:"name" doc:"The image, as docker pull takes it, such as \"nginx:1.29\" or \"ghcr.io/acme/app@sha256:...\". Without a tag it is \"latest\". Another name is another image: tend pulls that one and removes this one."`
	Context    string            `hcl:"context,optional" json:"context,omitempty" doc:"Build the image instead of pulling it, from this build context: an absolute path of a directory on the host, or the URL of a git repository. tend does not look for changes in it: list what writes it in triggered_by, such as a git_repo."`
	Dockerfile string            `hcl:"dockerfile,optional" json:"dockerfile,omitempty" doc:"The Dockerfile to build, relative to context. Default \"Dockerfile\"."`
	BuildArgs  map[string]string `hcl:"build_args,optional" json:"build_args,omitempty" doc:"Values for the Dockerfile's ARGs. The image and plans show them: keep secrets out."`
	Target     string            `hcl:"target,optional" json:"target,omitempty" doc:"The stage of the Dockerfile to build. Omit it for the last one."`
}

func (s *imageSpec) Normalize() error {
	if s.Name == "" || strings.ContainsAny(s.Name, " \t\n") || strings.HasPrefix(s.Name, "-") {
		return fmt.Errorf("name %q is not an image", s.Name)
	}
	s.Name = imageName(s.Name)
	if s.Context == "" {
		if s.Dockerfile != "" || len(s.BuildArgs) > 0 || s.Target != "" {
			return errors.New("dockerfile, build_args and target are for an image that is built: set context")
		}
		return nil
	}
	if !filepath.IsAbs(s.Context) && !strings.Contains(s.Context, "://") {
		return fmt.Errorf("context %q: use an absolute path or a URL", s.Context)
	}
	if strings.Contains(s.Name, "@") {
		return errors.New("name: an image that is built has no digest yet: use a tag")
	}
	if s.Dockerfile == "" {
		s.Dockerfile = "Dockerfile"
	}
	return nil
}

// imageName is the one name that Docker's several for an image are the same as:
// docker.io/library/nginx, docker.io/nginx and nginx are nginx:latest.
func imageName(name string) string {
	name = strings.TrimPrefix(name, "index.docker.io/")
	name = strings.TrimPrefix(name, "docker.io/")
	name = strings.TrimPrefix(name, "library/")
	if !strings.Contains(name, "@") && !strings.Contains(name[strings.LastIndex(name, "/")+1:], ":") {
		name += ":latest"
	}
	return name
}

// imageObserved says how tend built the image, and is empty for one that is to
// be pulled, or that someone else built.
type imageObserved struct {
	Context    string            `json:"context,omitempty"`
	Dockerfile string            `json:"dockerfile,omitempty"`
	BuildArgs  map[string]string `json:"build_args,omitempty"`
	Target     string            `json:"target,omitempty"`
}

// buildLabel is the label of an image tend built: its imageObserved.
const buildLabel = "dev.tend.build"

// imageInfo is what docker image inspect has.
type imageInfo struct {
	ID     string `json:"Id"`
	Config struct {
		Env, Cmd, Entrypoint []string
		User, WorkingDir     string
		Labels               map[string]string
	}
}

type image struct{}

// Image is the docker_image type.
var Image = resource.Define[imageSpec, imageObserved, struct{}](
	"docker_image",
	"An image in the host's Docker Engine, pulled from a registry or built on the host. tend pulls an image when there is none of its name, and does not look whether a tag such as \"latest\" has moved since: name a version, or a digest. A change of a resource in triggered_by pulls or builds it again; list the image in the triggered_by of a docker_container that is to follow. As with docker build, the image that was there stays without a name, until docker image prune deletes it. Removing the resource deletes the image, once the containers that used it are gone or have moved on.",
	false,
	image{},
)

func (image) DeleteLast() {}

func (image) ID(s *imageSpec) string { return s.Name }

func (image) Read(c *resource.Ctx, s *imageSpec) (o imageObserved, exists bool, err error) {
	var info imageInfo
	exists, err = find(c, "image", s.Name, &info)
	// The label goes with the image to a registry, so one that was pulled can
	// have it.
	if label := info.Config.Labels[buildLabel]; s.Context != "" && label != "" {
		// One that cannot be read is not tend's: the image counts as pulled.
		if json.Unmarshal([]byte(label), &o) != nil {
			o = imageObserved{}
		}
	}
	return o, exists, err
}

func (image) Desired(_ *resource.Ctx, s *imageSpec) (imageObserved, error) {
	return imageObserved{s.Context, s.Dockerfile, s.BuildArgs, s.Target}, nil
}

func (t image) Create(c *resource.Ctx, s *imageSpec, existing *imageObserved) (struct{}, error) {
	if existing != nil {
		if want, _ := t.Desired(c, s); want.equal(*existing) {
			return struct{}{}, nil
		}
	}
	return struct{}{}, t.make(c, s)
}

func (o imageObserved) equal(p imageObserved) bool {
	return o.Context == p.Context && o.Dockerfile == p.Dockerfile && o.Target == p.Target && maps.Equal(o.BuildArgs, p.BuildArgs)
}

func (t image) Update(c *resource.Ctx, s *imageSpec, _ imageObserved, _ struct{}) error {
	return t.make(c, s)
}

func (t image) Trigger(c *resource.Ctx, s *imageSpec) error {
	if *resource.RunValue[bool](c, "made "+s.Name) {
		return nil
	}
	return t.make(c, s)
}

// make pulls or builds the image, also when there is one of its name.
func (t image) make(c *resource.Ctx, s *imageSpec) error {
	if s.Context == "" {
		if _, err := docker(c, "pull", "--quiet", s.Name); err != nil {
			return err
		}
	} else {
		o, _ := t.Desired(c, s)
		label, err := json.Marshal(o)
		if err != nil {
			return err
		}
		file := s.Dockerfile
		if filepath.IsAbs(s.Context) && !filepath.IsAbs(file) {
			file = filepath.Join(s.Context, file)
		}
		args := []string{"build", "--quiet", "--tag=" + s.Name, "--file=" + file, "--label=" + buildLabel + "=" + string(label)}
		args = flags(args, "--build-arg", pairs(s.BuildArgs)...)
		args = flags(args, "--target", s.Target)
		if _, err := docker(c, append(args, s.Context)...); err != nil {
			return err
		}
	}
	*resource.RunValue[bool](c, "made "+s.Name) = true
	return nil
}

func (image) Delete(c *resource.Ctx, s *imageSpec, _ struct{}) error {
	return remove(c, "image", "rm", s.Name)
}

func (image) CheckRemovals(c *resource.Ctx, specs []*imageSpec) ([]resource.RemovalCheck, error) {
	return checkRunning(c, len(specs))
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
