package e2e

import "path"

// langScope is where a test of a language's packages installs them: for user,
// or for every user when that is "".
type langScope struct {
	h *host
	// user is the spec's, and owner who the files are, as "<user> <group>".
	user, owner string
	// prefix is /usr/local or the user's ~/.local, and bin has the commands.
	prefix, bin string
}

// everyScope installs for every user.
func everyScope(h *host) langScope {
	return langScope{h, "", "root root", "/usr/local", "/usr/local/bin"}
}

// userScope installs for user, whom h.user made.
func userScope(h *host, user string) langScope {
	group := user
	if h.mac {
		group = "staff"
	}
	prefix := h.home(user) + "/.local"
	return langScope{h, user, user + " " + group, prefix, prefix + "/bin"}
}

// mainScope is what most tests use: every user, but on the Mac the user
// tend-tester, whom it makes. Homebrew's tools work only for users there, and what
// a test installs for every user would be in directories that are not the tests'.
func mainScope(h *host) langScope {
	h.t.Helper()
	if !h.mac {
		return everyScope(h)
	}
	h.user("tend-tester")
	return userScope(h, "tend-tester")
}

// bothScopes are the scopes that a test goes through: every user and tend-tester,
// whom it makes, on the Mac only the second.
func bothScopes(h *host) []langScope {
	h.t.Helper()
	h.user("tend-tester")
	if h.mac {
		return []langScope{userScope(h, "tend-tester")}
	}
	return []langScope{everyScope(h), userScope(h, "tend-tester")}
}

// attr is the line of a config that installs in s, "" for every user.
func (s langScope) attr() string {
	if s.user == "" {
		return ""
	}
	return "\n  user = \"" + s.user + "\"\n"
}

// id is the ID of the resource that id names for every user.
func (s langScope) id(id string) string {
	if s.user == "" {
		return id
	}
	return id + " (user " + s.user + ")"
}

// run runs a command as the owner. On a droplet sudo may keep the login
// user's HOME and omit /usr/local/bin, where a test installs Node.js.
func (s langScope) run(cmd string) string {
	s.h.t.Helper()
	if s.user == "" {
		return s.h.sh("cd / && export HOME=/root PATH=/usr/local/bin:$PATH && " + cmd)
	}
	return s.h.as(s.user, cmd)
}

// fixture runs a command as the owner, and undo in the end. What a command
// changed in a user's home goes with it.
func (s langScope) fixture(cmd, undo string) {
	s.h.t.Helper()
	if s.user == "" {
		s.h.fixture("cd / && export HOME=/root && "+cmd, "cd / && export HOME=/root; "+undo)
		return
	}
	s.run(cmd)
}

// has reports whether the command name is in bin, a dangling link included.
func (s langScope) has(name string) bool {
	p := path.Join(s.bin, name)
	return s.h.root("test -e "+p+" || test -L "+p).Run() == nil
}
