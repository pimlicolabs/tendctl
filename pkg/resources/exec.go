package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pimlicolabs/tendctl/pkg/nss"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// ExecSpec is a command that brings the host into a state tend cannot
// describe with other resources, such as running an installer.
type ExecSpec struct {
	Command      string            `hcl:"command" json:"command" doc:"Shell command, run with sh -c. A script, whose first line names its interpreter, as \"#!/bin/bash\" does, is run by that instead: use file() for one next to the config. The same goes for unless and undo."`
	Creates      string            `hcl:"creates,optional" json:"creates,omitempty" doc:"The command has run when this path exists. A leading ~/ is the user's home. Set creates or unless."`
	Unless       string            `hcl:"unless,optional" json:"unless,omitempty" doc:"The command has run when this shell command exits 0. Any other exit status means that it has not, also that of a check that could not tell, such as one that asks a service that is down: write one that fails only when the command should run. When it fails after the command has run, plans and errors show the last lines that it printed. Set creates or unless."`
	Undo         string            `hcl:"undo,optional" json:"undo,omitempty" doc:"Shell command that undoes the command, run when the resource leaves the config, whatever creates or unless says then, and not when it is changed: write it to succeed when nothing is left to undo, as rm -f does. Set undo or irreversible = true."`
	Irreversible bool              `hcl:"irreversible,optional" json:"irreversible,omitempty" doc:"The command cannot be undone: removing the resource leaves the host as it is."`
	User         string            `hcl:"user,optional" json:"user,omitempty" doc:"Run as this user, in their home directory. Default \"root\"."`
	Env          map[string]string `hcl:"env,optional" json:"env,omitempty" doc:"Extra environment variables for command, unless and undo. A value written as ephemeral(expression) goes only to command when it runs. Plans and state keep just its name."`
	Stdin        string            `hcl:"stdin,optional" json:"stdin,omitempty" doc:"Standard input for command alone, as written, without an added newline. Use ephemeral(expression) to supply it only when command runs and keep it out of plans and state."`
	// Ephemeral names the inputs to fetch through graph.Resource.Ephemeral,
	// in the form "stdin" or "env.NAME". The names alone are in plans and state.
	Ephemeral []string `json:"ephemeral,omitempty"`
}

// SetEphemeral records the inputs that a config has set aside until apply.
func (s *ExecSpec) SetEphemeral(names []string) { s.Ephemeral = names }

func (s *ExecSpec) Normalize() error {
	for _, input := range s.Ephemeral {
		if input == "stdin" && s.Stdin == "" {
			continue
		}
		key, ok := strings.CutPrefix(input, "env.")
		if !ok || key == "" || strings.ContainsAny(key, "=\x00") {
			return errors.New("an ephemeral input must be stdin or an environment variable with a valid name")
		}
		if _, exists := s.Env[key]; exists {
			return errors.New("an environment variable cannot have both a regular and an ephemeral value")
		}
	}
	if strings.TrimSpace(s.Command) == "" {
		return errors.New("command must not be empty")
	}
	if (s.Creates == "") == (s.Unless == "") {
		return errors.New("set exactly one of creates or unless, so tend can tell whether the command has run")
	}
	if (s.Undo == "") == !s.Irreversible {
		return errors.New("set undo, or irreversible = true when the command cannot be undone")
	}
	for _, a := range []struct{ name, command string }{{"command", s.Command}, {"unless", s.Unless}, {"undo", s.Undo}} {
		if _, _, err := shebang(a.command); err != nil {
			return fmt.Errorf("%s: %w", a.name, err)
		}
	}
	if s.User == "" {
		s.User = "root"
	}
	return checkAccountName("user", s.User)
}

// execObserved is empty: the resource exists when its guard says the
// command has run.
type execObserved struct{}

type execImpl struct{}

// Exec runs a command once, guarded by creates or unless.
var Exec = resource.Define[ExecSpec, execObserved, struct{}]("exec",
	"A command that runs once: when its creates path is missing or its unless command fails. Changing the command does not run it again; list resources in triggered_by to run it when they change. Removing it runs undo, or leaves the host as it is with irreversible = true. An exec is known by its name in the config: a change of its attributes, also of unless or creates, never runs undo, and runs the command only when the check that it has now fails.",
	false, execImpl{})

// KnownByAddress: nothing on the host says which command brought it into its state.
func (execImpl) KnownByAddress() {}

func (execImpl) Systems() []string { return linuxAndMacOS }

// ID is the check with all that it depends on, as a digest: env can have a secret.
func (execImpl) ID(s *ExecSpec) string {
	raw, _ := json.Marshal(ExecSpec{Creates: s.Creates, Unless: s.Unless, User: s.User, Env: s.Env})
	return sha256Hex(raw)
}

// Setting: what cannot be undone cannot be deleted.
func (execImpl) Setting(c *resource.Ctx, s *ExecSpec) bool { return s.Irreversible }

func (execImpl) Read(c *resource.Ctx, s *ExecSpec) (execObserved, bool, error) {
	absent := func(now, still, printed string) (execObserved, bool, error) {
		c.Unmet = resource.Unmet{Now: now, Still: "the command succeeded, but " + still, Printed: printed}
		return execObserved{}, false, nil
	}
	noUser := fmt.Sprintf("its user %s does not exist", s.User)
	if s.Creates != "" {
		path, err := expandHome(s.Creates, s.User)
		if resource.UserMissing(err) {
			return absent(noUser, noUser, "")
		}
		if err != nil {
			return execObserved{}, false, err
		}
		_, err = os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return absent("its creates path "+s.Creates+" does not exist", "it did not create "+s.Creates, "")
		}
		return execObserved{}, err == nil, err
	}
	err := run(c, s.User, s.Unless, s.Env, "")
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		return absent("its unless fails", "its unless still fails", resource.Printed(err))
	case resource.UserMissing(err):
		return absent(noUser, noUser, "")
	case resource.CommandMissing(err):
		interpreter, _, _ := shebang(s.Unless)
		cannot := "its unless cannot run without " + interpreter
		return absent(cannot, cannot, "")
	}
	return execObserved{}, err == nil, err
}

func (execImpl) Desired(c *resource.Ctx, s *ExecSpec) (execObserved, error) {
	return execObserved{}, nil
}

func (execImpl) Create(c *resource.Ctx, s *ExecSpec, existing *execObserved) (struct{}, error) {
	if existing != nil {
		return struct{}{}, nil // done before tend managed it
	}
	return struct{}{}, runCommand(c, s)
}

func (execImpl) Update(c *resource.Ctx, s *ExecSpec, _ execObserved, _ struct{}) error { return nil }

func (execImpl) Delete(c *resource.Ctx, s *ExecSpec, _ struct{}) error {
	if s.Irreversible {
		return nil
	}
	err := run(c, s.User, s.Undo, s.Env, "")
	if resource.UserMissing(err) {
		// As in Read, nothing of a user who is gone exists.
		c.Logf("undo not run: user %s does not exist", s.User)
		return nil
	}
	return err
}

func (execImpl) Trigger(c *resource.Ctx, s *ExecSpec) error {
	return runCommand(c, s)
}

// runCommand is only for the forward command. A guard or undo can run from
// state alone and must never get the inputs meant for the command.
func runCommand(c *resource.Ctx, s *ExecSpec) error {
	stdin := s.Stdin
	env := s.Env
	if len(s.Ephemeral) > 0 {
		if c.Ephemeral == nil {
			return errors.New("missing ephemeral inputs for command")
		}
		values, err := c.Ephemeral()
		if err != nil {
			return err
		}
		env = make(map[string]string, len(s.Env)+len(values))
		maps.Copy(env, s.Env)
		for _, k := range s.Ephemeral {
			text, ok := values[k]
			if !ok {
				return fmt.Errorf("missing ephemeral input for %s", k)
			}
			if k == "stdin" {
				stdin = text
			} else {
				if strings.ContainsRune(text, 0) {
					return fmt.Errorf("ephemeral input for %s contains a NUL byte", k)
				}
				env[strings.TrimPrefix(k, "env.")] = text
			}
		}
		was := c.HideOutput
		c.HideOutput = true
		defer func() { c.HideOutput = was }()
	}
	return run(c, s.User, s.Command, env, stdin)
}

// run runs a shell command or a script.
func run(c *resource.Ctx, user, command string, env map[string]string, stdin string) error {
	cmd := resource.Command{Name: "sh", Args: []string{"-c", command}, User: user, Stdin: stdin}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		cmd.Env = append(cmd.Env, k+"="+env[k])
	}
	name, args, err := shebang(command)
	if err != nil {
		return err
	}
	if name != "" {
		script, err := writeScript(c, command, user)
		if err != nil {
			return err
		}
		defer os.RemoveAll(filepath.Dir(script))
		cmd.Name, cmd.Args = name, append(args, script)
	}
	_, err = c.Run(cmd)
	return err
}

// shebang reads the #! line of a script as the kernel does: the path of
// the interpreter and at most one argument, whatever spaces that has. name is
// empty for a shell command.
func shebang(command string) (name string, args []string, err error) {
	line, ok := strings.CutPrefix(command, "#!")
	if !ok {
		return "", nil, nil
	}
	line, _, _ = strings.Cut(line, "\n")
	if strings.HasSuffix(line, "\r") {
		return "", nil, errors.New("the script has Windows line endings (CRLF): save it with LF")
	}
	line = strings.Trim(line, " \t")
	if !strings.HasPrefix(line, "/") {
		return "", nil, fmt.Errorf("the script's first line, %q, must name its interpreter by its full path, such as #!/bin/bash or #!/usr/bin/env python3", "#!"+line)
	}
	if i := strings.IndexAny(line, " \t"); i >= 0 {
		return line[:i], []string{strings.TrimLeft(line[i:], " \t")}, nil
	}
	return line, nil, nil
}

// writeScript writes a script to a file for its interpreter, and returns its
// path in a directory of its own, which the caller removes. Only the user can
// reach that: Python imports modules from the script's directory, and anyone
// can put some in /tmp. It is not under the agent's TMPDIR, which may be
// root's alone. An unnamed file would not do: Node.js looks its script up by
// its real path.
func writeScript(c *resource.Ctx, script, user string) (path string, err error) {
	dir, err := os.MkdirTemp("/tmp", "tend-exec-")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
		}
	}()
	path = filepath.Join(dir, "script")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		return "", err
	}
	a, exists, err := lookupAccount(c, user)
	if err != nil {
		return "", err
	}
	if !exists {
		return path, nil // running it says so
	}
	for _, p := range []string{path, dir} {
		if err := os.Chown(p, a.UID, a.GID); err != nil {
			return "", err
		}
	}
	return path, nil
}

// expandHome replaces a leading ~/ with the user's home directory.
func expandHome(p, name string) (string, error) {
	if !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	u, err := nss.Lookup(name)
	if err != nil {
		return "", fmt.Errorf("creates: %w", err)
	}
	return filepath.Join(u.HomeDir, p[2:]), nil
}
