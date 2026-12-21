package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pimlicolabs/tendctl/pkg/facts"
	"github.com/pimlicolabs/tendctl/pkg/resource"
	"github.com/pimlicolabs/tendctl/pkg/state"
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
	PasswordHash string `hcl:"password_hash,optional" json:"password_hash,omitempty" doc:"Password hash, as in /etc/shadow: yescrypt ($y$, not on EL8), SHA-512 ($6$), SHA-256 ($5$) or bcrypt ($2b$), as made by openssl passwd -6 or mkpasswd. A leading \"!\" locks it; \"!\" or \"*\" alone disables password login. Plans show only its SHA-256: pass it with env() or a variable. Omit it to leave the password alone; to set it only once, list it in ignore_changes."`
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

// userObserved holds the attributes the spec manages.
type userObserved struct {
	Home    string   `json:"home,omitempty"`
	Shell   string   `json:"shell,omitempty"`
	Comment *string  `json:"comment,omitempty"`
	UID     *int     `json:"uid,omitempty"`
	Groups  []string `json:"groups,omitempty"`
	// PasswordHash is "sha256:" and the hex digest of the shadow field.
	PasswordHash string `json:"password_hash,omitempty"`
}

// account is the part of o usermod changes. Attributes o does not hold
// are zero; usermodArgs compares only those the spec manages, which o
// holds.
func (o userObserved) account() userAccount {
	a := userAccount{Home: o.Home, Shell: o.Shell, Groups: o.Groups}
	if o.UID != nil {
		a.UID = *o.UID
	}
	if o.Comment != nil {
		a.Comment = *o.Comment
	}
	return a
}

type userData struct {
	// Original is an adopted user's account before tend changed it, whatever
	// the spec managed. Nil for a user tend created.
	Original *userAccount `json:"original,omitempty"`
	// PasswordBackup is the backup file holding an adopted user's
	// /etc/shadow entry, for its password field and the date of its last
	// change; the field itself never goes into state.
	PasswordBackup string `json:"password_backup,omitempty"`
	// KeptGroup is set when the group of the user's name existed when tend
	// created the user: userdel deletes it, Delete puts it back.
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

// userAccountJSON is userAccount in state. Its text is bytes, which JSON
// keeps as base64: the host's entries need not be UTF-8, such as a Latin-1
// comment, and a JSON string cannot hold every byte.
type userAccountJSON struct {
	UID     int      `json:"uid"`
	Comment []byte   `json:"comment"`
	Home    []byte   `json:"home"`
	Shell   []byte   `json:"shell"`
	Groups  [][]byte `json:"groups"`
}

func (a userAccount) MarshalJSON() ([]byte, error) {
	j := userAccountJSON{UID: a.UID, Comment: []byte(a.Comment), Home: []byte(a.Home), Shell: []byte(a.Shell)}
	for _, g := range a.Groups {
		j.Groups = append(j.Groups, []byte(g))
	}
	return json.Marshal(j)
}

func (a *userAccount) UnmarshalJSON(b []byte) error {
	var j userAccountJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	*a = userAccount{UID: j.UID, Comment: string(j.Comment), Home: string(j.Home), Shell: string(j.Shell)}
	for _, g := range j.Groups {
		a.Groups = append(a.Groups, string(g))
	}
	return nil
}

type userImpl struct{}

// User manages a user account.
var User = resource.Define[UserSpec, userObserved, userData]("user",
	"A user account. Removing a user tend created deletes the account, but not its files; removing an adopted user restores the attributes tend managed.",
	false, userImpl{})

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
		o.Groups = a.Groups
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
		return adoptUser(c, s, *existing)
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

// adoptUser records the whole account, whatever the spec manages, so that
// removal can restore an attribute a later spec manages too, then
// converges it.
func adoptUser(c *resource.Ctx, s *UserSpec, existing userObserved) (userData, error) {
	a, ok, err := readPasswd(c, s.Name)
	if err != nil {
		return userData{}, err
	}
	if !ok {
		return userData{}, fmt.Errorf("user %s does not exist", s.Name)
	}
	// Membership as glibc reads it, odd lines included: recording it
	// changes nothing, so a line usermod -G cannot change concerns only a
	// spec that manages groups, whose plan checked it.
	groups, err := readGroupFile()
	if err != nil {
		return userData{}, err
	}
	a.Groups = memberOf(groups, s.Name)
	d := userData{Original: &a}
	f, ok, err := getentEntry(c, "shadow", s.Name, 9)
	if err != nil {
		return userData{}, err
	}
	if ok {
		if d.PasswordBackup, err = writeBackup(c, s.Name, "/etc/shadow", strings.Join(f, ":")); err != nil {
			return userData{}, err
		}
	}
	if err := converge(c, s, existing); err != nil {
		// Put back what converge changed: the next plan adopts the user
		// again, as it was.
		return userData{}, errors.Join(err, restoreUser(c, s, d))
	}
	return d, nil
}

// writeBackup writes a user's entry of file, such as /etc/shadow, to its
// backup file, readable by root alone, and returns the file's path.
func writeBackup(c *resource.Ctx, name, file, entry string) (string, error) {
	if err := os.MkdirAll(c.BackupDir, 0o700); err != nil {
		return "", err
	}
	p := backupPath(c, "user "+name, file)
	if err := removeTree(p); err != nil {
		return "", err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(entry)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(p)
		return "", fmt.Errorf("back up the %s entry of %s: %w", file, name, err)
	}
	return p, nil
}

// readBackup reads a backup writeBackup made of an entry of file, with
// fields fields.
func readBackup(path, file string, fields int) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f := strings.Split(string(b), ":")
	if len(f) != fields {
		return nil, fmt.Errorf("backup %s is not an %s entry", path, file)
	}
	return f, nil
}

func removeBackup(path string) error {
	if path == "" {
		return nil
	}
	return removeFile(path)
}

func (userImpl) Update(c *resource.Ctx, s *UserSpec, current userObserved, _ userData) error {
	return converge(c, s, current)
}

// converge runs one usermod for the attributes that differ from the spec,
// then sets the password if its digest differs.
func converge(c *resource.Ctx, s *UserSpec, current userObserved) error {
	if args := usermodArgs(s, s.account(), current.account()); len(args) > 0 {
		if _, err := c.Exec("usermod", append(args, s.Name)...); err != nil {
			return err
		}
	}
	if s.PasswordHash != "" && current.PasswordHash != passwordDigest(s.PasswordHash) {
		return setPassword(c, s.Name, s.PasswordHash)
	}
	return nil
}

// account is the part of the spec usermod sets; attributes it leaves alone
// are zero.
func (s *UserSpec) account() userAccount {
	a := userAccount{Home: s.Home, Shell: s.Shell, Groups: s.Groups}
	if s.UID != nil {
		a.UID = *s.UID
	}
	if s.Comment != nil {
		a.Comment = *s.Comment
	}
	return a
}

// usermodArgs are usermod's options that change have into want, for the
// attributes s manages. None when they are equal.
func usermodArgs(s *UserSpec, want, have userAccount) []string {
	var args []string
	if s.UID != nil && want.UID != have.UID {
		args = append(args, "--uid", strconv.Itoa(want.UID))
	}
	if s.Comment != nil && want.Comment != have.Comment {
		args = append(args, "--comment", want.Comment)
	}
	if s.Home != "" && want.Home != have.Home {
		args = append(args, "--home", want.Home)
	}
	if s.Shell != "" && want.Shell != have.Shell {
		args = append(args, "--shell", want.Shell)
	}
	if s.Groups != nil && !slices.Equal(want.Groups, have.Groups) {
		args = append(args, "--groups", strings.Join(want.Groups, ","))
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

func (userImpl) Delete(c *resource.Ctx, s *UserSpec, own state.Ownership, d userData) error {
	if own == state.Adopted {
		return restoreUser(c, s, d)
	}
	return deleteUser(c, s.Name, d)
}

// deleteUser deletes a user tend created. The group of its name, which
// userdel deletes with it, stays when it was there before the user, or
// while a group resource manages it, such as one that took over the group
// useradd made.
func deleteUser(c *resource.Ctx, name string, d userData) error {
	return userdel(c, name, d.KeptGroup || c.Declared["group "+name] != nil)
}

// restoreUser puts back the attributes of an adopted user that the last
// applied spec manages and that differ now, then removes the backup of its
// password. A user deleted meanwhile has nothing to restore.
func restoreUser(c *resource.Ctx, s *UserSpec, d userData) error {
	now, ok, err := readPasswd(c, s.Name)
	if err != nil {
		return err
	}
	if !ok {
		return removeBackup(d.PasswordBackup)
	}
	if d.Original != nil {
		var have []groupEntry
		if s.Groups != nil {
			if have, err = readGroupFile(); err != nil {
				return err
			}
			now.Groups = memberOf(have, s.Name)
		}
		if args := restoreArgs(s, *d.Original, now, have); len(args) > 0 {
			if out, err := c.Exec("usermod", append(args, s.Name)...); err != nil {
				return cannotRestoreUser(s.Name, commandReason(out, err))
			}
		}
	}
	if s.PasswordHash != "" && d.PasswordBackup != "" {
		if err := restorePassword(c, s.Name, d.PasswordBackup); err != nil {
			return err
		}
	}
	return removeBackup(d.PasswordBackup)
}

// restorePassword puts back the password field and the date of its last
// change from the backup of an adopted user's /etc/shadow entry.
func restorePassword(c *resource.Ctx, name, backup string) error {
	saved, err := readBackup(backup, "/etc/shadow", 9)
	if errors.Is(err, fs.ErrNotExist) {
		return cannotRestoreUser(name, fmt.Sprintf("backup %s of its password is missing", backup))
	}
	if err != nil {
		return cannotRestoreUser(name, err.Error())
	}
	now, ok, err := getentEntry(c, "shadow", name, 9)
	if err != nil {
		return err
	}
	if !ok {
		now = nil
	}
	for _, cmd := range passwordRestoreCommands(name, saved, now) {
		if out, err := c.Run(cmd); err != nil {
			return cannotRestoreUser(name, commandReason(out, err))
		}
	}
	return nil
}

// passwordRestoreCommands put back saved's password field and the date of
// its last change, the fields of /etc/shadow tend changes, where they
// differ from now (nil: no entry). Writing the field sets the date to
// today, which would cancel a change forced at the next login (chage -d 0)
// and restart the password's ageing, so the date follows it.
func passwordRestoreCommands(name string, saved, now []string) []resource.Command {
	var cmds []resource.Command
	if now == nil || now[1] != saved[1] {
		cmds = append(cmds, restorePasswordCommand(name, saved[1]))
	}
	if len(cmds) > 0 || now[2] != saved[2] {
		day := saved[2]
		if day == "" {
			day = "-1" // no date: chage writes an empty field
		}
		cmds = append(cmds, resource.Command{Name: "chage", Args: []string{"--lastday", day, name}})
	}
	return cmds
}

// restoreArgs are usermod's options that put back orig's attributes the
// spec manages. Of the original groups, only those /etc/group still has
// are used: usermod -G fails on a missing one.
func restoreArgs(s *UserSpec, orig, now userAccount, have []groupEntry) []string {
	if s.Groups != nil {
		var kept []string
		for _, g := range orig.Groups {
			if slices.ContainsFunc(have, func(e groupEntry) bool { return e.Name == g }) {
				kept = append(kept, g)
			}
		}
		orig.Groups = kept
	}
	return usermodArgs(s, orig, now)
}

// restorePasswordCommand writes back an original password field: with
// chpasswd -e when it is a hash Normalize accepts, else with usermod -p,
// since shadow 4.20's chpasswd rejects other fields ("!!", "*LK*", MD5,
// DES). Those are lock markers or hashes nobody should keep secret.
func restorePasswordCommand(name, field string) resource.Command {
	if passwordHash.MatchString(field) {
		return passwordCommand(name, field)
	}
	return resource.Command{Name: "usermod", Args: []string{"-p", field, name}}
}

func cannotRestoreUser(name, reason string) error {
	return fmt.Errorf("cannot restore user %s: %s; set lifecycle { on_remove = \"forget\" } to remove the resource without restoring it", name, reason)
}

// commandReason is what a failed command said, or its error when it said
// nothing.
func commandReason(out string, err error) string {
	if s := strings.TrimSpace(out); s != "" {
		return s
	}
	return err.Error()
}
