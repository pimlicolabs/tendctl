package resources

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/resource"
)

// UserSpec is a user account.
type UserSpec struct {
	Name    string  `hcl:"name" json:"name" doc:"User name. A new user's primary group is the group of this name: an existing one, which stays when the user is removed, or one created with the user, which goes with it unless a group resource manages it."`
	System  bool    `hcl:"system,optional" json:"system,omitempty" doc:"Create a system account. Only used when tend creates the user."`
	UID     *int    `hcl:"uid,optional" json:"uid,omitempty" doc:"User ID. Omit it to let the system pick one for a new user, and to leave an existing user's alone. Changing it also changes the owner of the files in the home directory, not of files elsewhere."`
	Comment *string `hcl:"comment,optional" json:"comment,omitempty" doc:"The comment (GECOS) field, usually the full name. Omit it to leave an existing user's alone; \"\" empties it."`
	Home    string  `hcl:"home,optional" json:"home,omitempty" doc:"Home directory. It is not created: manage it with a directory resource. Omit it to leave an existing user's home alone."`
	Shell   string  `hcl:"shell,optional" json:"shell,omitempty" doc:"Login shell. Omit it to leave an existing user's shell alone."`
	// Groups has no omitempty: null (not managed) and [] (none) differ.
	Groups []string `hcl:"groups,optional" json:"groups" doc:"All the user's supplementary groups: the user joins these and leaves the others. Omit it to leave an existing user's groups alone; [] leaves them all. Each must exist: refer to a group resource, as group.docker.name, so it is created first."`
	// PasswordHash is observed as its digest. The stored spec keeps it, in
	// the root-only state directory.
	PasswordHash string `hcl:"password_hash,optional" json:"password_hash,omitempty" doc:"Password hash, as in /etc/shadow: yescrypt ($y$, not on EL8), SHA-512 ($6$), SHA-256 ($5$) or bcrypt ($2b$), as made by openssl passwd -6 or mkpasswd. A leading \"!\" locks it; \"!\" or \"*\" alone disables password login. Plans show only its SHA-256. Pass it through a variable with sensitive = true, and they show a digest that says nothing about it. Omit it to leave the password alone; to set it only once, list it in ignore_changes."`
}

// maxID is the highest uid or gid an account can have: 4294967295 is -1,
// which chown reads as "leave alone".
const maxID = 4294967294

// passwordHash is shadow 4.20's rule for what chpasswd -e writes, taken from
// Fedora 45's chpasswd, narrowed to what libxcrypt can check at login: an
// optional "!" (locked), then nothing, "*", or a yescrypt, bcrypt, SHA-512
// or SHA-256 hash. libxcrypt 4.4.27 and later (Ubuntu 22.04 on, Debian 13,
// Fedora, EL10) refuse a setting with a control character, a space, a
// non-ASCII byte or one of !*:;\, which chpasswd lets through in a SHA
// salt, and bcrypt costs other than 04 to 31.
var passwordHash = regexp.MustCompile(`^!?(|\*` +
	`|\$y\$[./A-Za-z0-9]+\$[./A-Za-z0-9]{1,86}\$[./A-Za-z0-9]{43}` +
	`|\$2[abxy]\$(0[4-9]|[12][0-9]|3[01])\$[./A-Za-z0-9]{53}` +
	`|\$6\$(rounds=[1-9][0-9]{3,8}\$)?` + shaSalt + `\$[./A-Za-z0-9]{86}` +
	`|\$5\$(rounds=[1-9][0-9]{3,8}\$)?` + shaSalt + `\$[./A-Za-z0-9]{43})$`)

// shaSalt is a SHA-crypt salt libxcrypt accepts: 1 to 16 printable ASCII
// characters, except the $ that ends it and !*:;\.
const shaSalt = `[^\x00-\x20!$*:;\\\x7f-\x{10FFFF}]{1,16}`

func (s *UserSpec) Normalize() error {
	if err := checkAccountName("user", s.Name); err != nil {
		return err
	}
	if s.UID != nil && (*s.UID < 0 || *s.UID > maxID) {
		return fmt.Errorf("uid %d must be from 0 to %d", *s.UID, maxID)
	}
	if s.Comment != nil && !validComment(*s.Comment) {
		return errors.New(`comment must be valid UTF-8 without ":" or control characters`)
	}
	if s.Home != "" {
		if err := checkPath(s.Home); err != nil {
			return fmt.Errorf("home: %w", err)
		}
	}
	if s.Shell != "" {
		if err := checkPath(s.Shell); err != nil {
			return fmt.Errorf("shell: %w", err)
		}
	}
	if s.Groups != nil {
		for _, g := range s.Groups {
			if err := checkAccountName("group", g); err != nil {
				return fmt.Errorf("groups: %w", err)
			}
		}
		// Sorted in place, so [] stays a non-nil empty list.
		slices.Sort(s.Groups)
		s.Groups = slices.Compact(s.Groups)
	}
	// The error never quotes the value: it is a secret.
	if s.PasswordHash != "" && !passwordHash.MatchString(s.PasswordHash) {
		return errors.New(`password_hash must be a yescrypt, SHA-512, SHA-256 or bcrypt hash, optionally after "!", or "!" or "*"; make one with openssl passwd -6, letting it pick the salt`)
	}
	return nil
}

// validComment reports whether a comment can go in /etc/passwd: ":"
// separates the fields, and a control character, such as a newline, would
// break the line or the tools reading it.
func validComment(c string) bool {
	return utf8.ValidString(c) && !strings.ContainsFunc(c, func(r rune) bool { return r == ':' || unicode.IsControl(r) })
}

// userObserved holds the attributes the spec manages. Groups not managed are
// absent, which differs from [] (none).
type userObserved struct {
	Home    string   `json:"home,omitempty"`
	Shell   string   `json:"shell,omitempty"`
	Comment *string  `json:"comment,omitempty"`
	UID     *int     `json:"uid,omitempty"`
	Groups  []string `json:"groups,omitzero"`
	// PasswordHash is "sha256:" and the hex digest of the shadow field.
	PasswordHash string `json:"password_hash,omitempty"`
}

type userData struct {
	// KeptGroup is set when the group of the user's name existed when tend
	// created the user: it is not the user's to take along, as userdel does.
	KeptGroup bool `json:"kept_group,omitempty"`
}

// userAccount is a user's passwd entry and supplementary groups.
type userAccount struct {
	UID     int
	Comment string
	Home    string
	Shell   string
	Groups  []string
}

type userImpl struct{}

// User manages a user account.
var User = resource.Define[UserSpec, userObserved, userData]("user",
	"A user account. Removing it deletes the account, and the group of its name unless a group resource manages it or it was there when tend created the user; the user's files stay. It fails while a process runs as the user, so neither root nor the user tend connects as is ever deleted. To keep the group of a user that tend adopted, forget the group in the apply that deletes the user, not before.",
	false, userImpl{})

// DeleteUnused: userdel refuses a user who runs processes.
func (userImpl) DeleteUnused() {}

func (userImpl) ID(s *UserSpec) string { return s.Name }

// Needs: a user's primary group is the group of its name, so a group
// resource of that name comes first. After the user, it would take over
// the group useradd made, and removing both would fail: groupdel refuses
// a user's primary group.
func (userImpl) Needs(s *UserSpec) []resource.Need {
	return []resource.Need{{Type: "group", ID: s.Name, What: "its primary group"}}
}

func (userImpl) Read(c *resource.Ctx, s *UserSpec) (userObserved, bool, error) {
	var groups []groupEntry
	if s.Groups != nil {
		// /etc/group first: a line usermod -G cannot change then fails the
		// plan also for a user tend is to create, before useradd runs.
		var err error
		if groups, err = readGroupFile(); err != nil {
			return userObserved{}, false, err
		}
		if err := checkGroupLines(groups, s.Name, s.Groups); err != nil {
			return userObserved{}, false, err
		}
	}
	a, ok, err := readPasswd(c, s.Name)
	if err != nil || !ok {
		return userObserved{}, ok, err
	}
	a.Groups = memberOf(groups, s.Name)
	var field string
	if s.PasswordHash != "" {
		f, ok, err := getentEntry(c, "shadow", s.Name, 9)
		if err != nil {
			return userObserved{}, false, err
		}
		if !ok {
			return userObserved{}, false, fmt.Errorf("%s has no entry in /etc/shadow", s.Name)
		}
		field = f[1]
	}
	return managedUser(s, a, field), true, nil
}

// managedUser keeps the attributes the spec sets: a's, and the digest of
// the password field.
func managedUser(s *UserSpec, a userAccount, field string) userObserved {
	var o userObserved
	if s.Home != "" {
		o.Home = a.Home
	}
	if s.Shell != "" {
		o.Shell = a.Shell
	}
	if s.UID != nil {
		o.UID = &a.UID
	}
	if s.Comment != nil {
		o.Comment = &a.Comment
	}
	if s.Groups != nil {
		o.Groups = append([]string{}, a.Groups...)
	}
	if s.PasswordHash != "" {
		o.PasswordHash = passwordDigest(field)
	}
	return o
}

// passwordDigest stands in for a password field in plans and state.
func passwordDigest(field string) string { return "sha256:" + sha256Hex([]byte(field)) }

// readPasswd reads name's passwd entry; Groups stays nil. Not there: exists
// false.
func readPasswd(c *resource.Ctx, name string) (a userAccount, exists bool, err error) {
	f, ok, err := getentEntry(c, "passwd", name, 7)
	if err != nil || !ok {
		return a, ok, err
	}
	if a.UID, err = parseID(f[2]); err != nil {
		return a, false, fmt.Errorf("passwd entry of %s: %w", name, err)
	}
	a.Comment, a.Home, a.Shell = f[4], f[5], f[6]
	return a, true, nil
}

// groupFile is where usermod -G writes membership. It is read directly, not
// through NSS: a group only LDAP or sssd has is one usermod cannot change.
const groupFile = "/etc/group"

type groupEntry struct {
	Name    string
	Members []string
	// odd is set for a line of more than four fields: glibc reads members
	// from it, but usermod -G cannot change it. It says which line.
	odd error
}

func readGroupFile() ([]groupEntry, error) {
	b, err := os.ReadFile(groupFile)
	if err != nil {
		return nil, err
	}
	return parseGroupFile(string(b)), nil
}

// parseGroupFile parses /etc/group by the shape of its lines, as glibc,
// which grants membership at login, and usermod -G, which writes it, read
// them. A line of four fields is a group, even one that starts with "#".
// A shorter line, such as a blank line, a comment or other text, names no
// member and usermod -G leaves it as it is: it is skipped, as are NIS "+"
// and "-" lines. A longer line is a group too, whose members glibc reads
// from everything after the third ":", but which usermod -G cannot change:
// it is marked odd.
func parseGroupFile(content string) []groupEntry {
	var out []groupEntry
	for i, line := range strings.Split(content, "\n") {
		f := strings.Split(line, ":")
		if len(f) < 4 || line[0] == '+' || line[0] == '-' {
			continue
		}
		g := groupEntry{Name: f[0]}
		if m := strings.Join(f[3:], ":"); m != "" {
			g.Members = strings.Split(m, ",")
		}
		if len(f) > 4 {
			g.odd = fmt.Errorf("%s line %d is not name:password:gid:members: %q", groupFile, i+1, line)
		}
		out = append(out, g)
	}
	return out
}

// memberOf returns the sorted names of the groups that list user as a
// member, exactly.
func memberOf(groups []groupEntry, user string) []string {
	var out []string
	for _, g := range groups {
		if slices.Contains(g.Members, user) {
			out = append(out, g.Name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// checkGroupLines fails on an odd line that converging user's groups to
// want would have to change: one that lists user, or names a group in
// want. Odd lines of other groups do not concern the user.
func checkGroupLines(groups []groupEntry, user string, want []string) error {
	for _, g := range groups {
		if g.odd != nil && (slices.Contains(g.Members, user) || slices.Contains(want, g.Name)) {
			return g.odd
		}
	}
	return nil
}

func (userImpl) Desired(c *resource.Ctx, s *UserSpec) (userObserved, error) {
	o := userObserved{Home: s.Home, Shell: s.Shell, UID: s.UID, Comment: s.Comment, Groups: s.Groups}
	if s.PasswordHash != "" {
		if yescrypt(s.PasswordHash) {
			host, err := facts.ReadOS()
			if err != nil {
				return o, err
			}
			if err := checkYescrypt(host, s.PasswordHash); err != nil {
				return o, err
			}
		}
		o.PasswordHash = passwordDigest(s.PasswordHash)
	}
	return o, nil
}

func yescrypt(hash string) bool { return strings.HasPrefix(strings.TrimPrefix(hash, "!"), "$y$") }

// checkYescrypt refuses a yescrypt hash on EL8, whose libxcrypt 4.1 cannot
// check one: the user could never log in with it.
func checkYescrypt(host facts.OS, hash string) error {
	el8 := host.Family == "rhel" && host.ID != "fedora" && (host.VersionID == "8" || strings.HasPrefix(host.VersionID, "8."))
	if el8 && yescrypt(hash) {
		return errors.New("yescrypt hashes cannot be checked on EL8 (libxcrypt 4.1): use a SHA-512 hash, made by openssl passwd -6")
	}
	return nil
}

func (userImpl) Create(c *resource.Ctx, s *UserSpec, existing *userObserved) (userData, error) {
	if existing != nil {
		return userData{}, converge(c, s, *existing)
	}
	if _, err := putGroupBack(c, s.Name, nil); err != nil {
		return userData{}, err // what a removal of the user left undone
	}
	// A group of the user's name becomes its primary group, and stays:
	// useradd --user-group fails when it exists.
	var d userData
	group := []string{"--user-group"}
	_, ok, err := groupGID(c, s.Name)
	if err != nil {
		return d, err
	}
	if ok {
		group, d.KeptGroup = []string{"--gid", s.Name}, true
	}
	if _, err := c.Exec("useradd", append(append(group, useraddArgs(s)...), s.Name)...); err != nil {
		return userData{}, err
	}
	// useradd --groups only adds the user to groups: a line of /etc/group
	// that names it already, as a hand edit leaves it, keeps it. converge
	// takes it out, as it sets the password. A failed Create leaves
	// nothing, so the next plan does not adopt a half-made user.
	o, _, err := userImpl{}.Read(c, s)
	if err == nil {
		err = converge(c, s, o)
	}
	if err != nil {
		return userData{}, errors.Join(err, deleteUser(c, s.Name, d))
	}
	return d, nil
}

// useraddArgs are useradd's options for s, after the primary group's.
func useraddArgs(s *UserSpec) []string {
	args := []string{"--no-create-home"}
	if s.System {
		args = append(args, "--system")
	}
	if s.UID != nil {
		args = append(args, "--uid", strconv.Itoa(*s.UID))
	}
	if s.Comment != nil {
		args = append(args, "--comment", *s.Comment)
	}
	if s.Home != "" {
		args = append(args, "--home-dir", s.Home)
	}
	if s.Shell != "" {
		args = append(args, "--shell", s.Shell)
	}
	if len(s.Groups) > 0 {
		args = append(args, "--groups", strings.Join(s.Groups, ","))
	}
	return args
}

func (userImpl) Update(c *resource.Ctx, s *UserSpec, current userObserved, _ userData) error {
	return converge(c, s, current)
}

// converge runs one usermod for the attributes that differ from the spec,
// then sets the password if its digest differs.
func converge(c *resource.Ctx, s *UserSpec, current userObserved) error {
	if args := usermodArgs(s, current); len(args) > 0 {
		if _, err := c.Exec("usermod", append(args, s.Name)...); err != nil {
			return err
		}
	}
	if s.PasswordHash != "" && current.PasswordHash != passwordDigest(s.PasswordHash) {
		return setPassword(c, s.Name, s.PasswordHash)
	}
	return nil
}

// usermodArgs are usermod's options that change current into s, for the
// attributes s manages. None when they are equal.
func usermodArgs(s *UserSpec, current userObserved) []string {
	var args []string
	if s.UID != nil && (current.UID == nil || *s.UID != *current.UID) {
		args = append(args, "--uid", strconv.Itoa(*s.UID))
	}
	if s.Comment != nil && (current.Comment == nil || *s.Comment != *current.Comment) {
		args = append(args, "--comment", *s.Comment)
	}
	if s.Home != "" && s.Home != current.Home {
		args = append(args, "--home", s.Home)
	}
	if s.Shell != "" && s.Shell != current.Shell {
		args = append(args, "--shell", s.Shell)
	}
	if s.Groups != nil && !slices.Equal(s.Groups, current.Groups) {
		args = append(args, "--groups", strings.Join(s.Groups, ","))
	}
	return args
}

// passwordCommand sets a password field with chpasswd -e, which reads it
// from stdin: arguments show in ps and audit logs.
func passwordCommand(name, field string) resource.Command {
	return resource.Command{Name: "chpasswd", Args: []string{"-e"}, Stdin: name + ":" + field + "\n"}
}

func setPassword(c *resource.Ctx, name, field string) error {
	_, err := c.Run(passwordCommand(name, field))
	return err
}

func (userImpl) Delete(c *resource.Ctx, s *UserSpec, d userData) error {
	return deleteUser(c, s.Name, d)
}

// deleteUser deletes a user. The group of its name, which userdel deletes
// with it, stays when it was there before tend created the user, or while a
// group resource manages it, such as one that took over the group useradd
// made. userdel refuses a user who runs processes, which root and the user
// tend connects as always do: it is never forced.
func deleteUser(c *resource.Ctx, name string, d userData) error {
	return userdel(c, name, d.KeptGroup || c.Declared["group "+name] != nil)
}
