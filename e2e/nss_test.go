package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// nssSource readies a source of accounts other than /etc/passwd and
// /etc/group: libnss-extrausers on the Debian family, systemd's userdb on
// the RHEL family.
func nssSource(h *host) {
	h.t.Helper()
	undo := "cp -p /tmp/tend-nsswitch /etc/nsswitch.conf; rm /tmp/tend-nsswitch"
	if h.family == "debian" {
		h.install("libnss-extrausers")
		h.fixture(`cp -p /etc/nsswitch.conf /tmp/tend-nsswitch
grep -q '^passwd:.*extrausers' /etc/nsswitch.conf || sed -i -E 's/^(passwd|group):(.*)$/\1:\2 extrausers/' /etc/nsswitch.conf
mkdir -p /var/lib/extrausers`, undo+"; rm -f /var/lib/extrausers/passwd /var/lib/extrausers/group")
		return
	}
	h.fixture(`[ -f /etc/nsswitch.conf ] || printf 'passwd: files systemd\ngroup: files systemd\n' > /etc/nsswitch.conf
cp -p /etc/nsswitch.conf /tmp/tend-nsswitch
sed -i -E '/systemd/! s/^(passwd|group):(.*)$/\1:\2 systemd/' /etc/nsswitch.conf
mkdir -p /etc/userdb`, undo+"; rm -rf /etc/userdb")
}

// nssAccount is the command that adds a user to the source, with a group of
// its own and one called <name>-team, whose gid is the next.
func nssAccount(h *host, name string, id int) string {
	if h.family == "debian" {
		return fmt.Sprintf(`echo '%[1]s:x:%[2]d:%[2]d::/home/%[1]s:/bin/sh' >> /var/lib/extrausers/passwd
printf '%%s\n' '%[1]s:x:%[2]d:' '%[1]s-team:x:%[3]d:%[1]s' >> /var/lib/extrausers/group
install -d -o %[2]d -g %[2]d /home/%[1]s`, name, id, id+1)
	}
	return fmt.Sprintf(`cd /etc/userdb
echo '{"userName":"%[1]s","uid":%[2]d,"gid":%[2]d,"homeDirectory":"/home/%[1]s","shell":"/bin/sh","disposition":"regular"}' > %[1]s.user
echo '{"groupName":"%[1]s","gid":%[2]d}' > %[1]s.group
echo '{"groupName":"%[1]s-team","gid":%[3]d}' > %[1]s-team.group
ln -s %[1]s.user %[2]d.user
ln -s %[1]s.group %[2]d.group
ln -s %[1]s-team.group %[3]d.group
touch %[1]s:%[1]s-team.membership
install -d -o %[2]d -g %[2]d /home/%[1]s`, name, id, id+1)
}

// TestAccountsOutsideEtcPasswd: a user and a group that only the name
// service switch knows, as those of LDAP, own files and run commands like
// local ones, also when they come into being in the same apply.
func TestAccountsOutsideEtcPasswd(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.os.VersionID == "8" || strings.HasPrefix(h.os.VersionID, "8.") {
			t.Skip("its systemd has no /etc/userdb")
		}
		h.install("git")
		nssSource(h)
		h.fixture(nssAccount(h, "tend-nss", 60123), "rm -rf /home/tend-nss")
		h.fixture("mkdir -p /srv/tend-nss", "rm -rf /srv/tend-nss /home/tend-nss2")
		if got := h.sh("getent passwd tend-nss | cut -d: -f3; grep tend-nss /etc/passwd /etc/group || true"); got != "60123\n" {
			t.Fatalf("fixture: %q", got)
		}

		cfg := func(branch string) string {
			return `
file "f" {
  path    = "/srv/tend-nss/f"
  content = "x"
  owner   = "tend-nss"
  group   = "tend-nss-team"
}
directory "d" {
  path  = "/srv/tend-nss/d"
  owner = "tend-nss"
  group = "tend-nss"
}
git_bare_repo "app" {
  path           = "/srv/tend-nss/app.git"
  user           = "tend-nss"
  default_branch = "` + branch + `"
}
git_config "name" {
  user  = "tend-nss"
  key   = "user.name"
  value = "Tend"
}
exec "id" {
  command = "{ id -u; id -g; id -G; echo $HOME; } > ~/id"
  creates = "~/id"
  undo    = "rm ~/id"
  user    = "tend-nss"
}`
		}
		h.apply(h.graph(cfg("main")))
		// The groups are the host's own answer: the systemd 252 to 257 of EL9
		// and EL10 leaves the team out of it.
		if got, want := h.sh("cat /home/tend-nss/id"), "60123\n60123\n"+h.sh("id -G tend-nss")+"/home/tend-nss\n"; got != want {
			t.Fatalf("ran as %q, want %q", got, want)
		}
		if got := h.sh("cd /srv/tend-nss && stat -c '%n %u:%g' f d app.git app.git/HEAD /home/tend-nss/.gitconfig"); got !=
			"f 60123:60124\nd 60123:60123\napp.git 60123:60123\napp.git/HEAD 60123:60123\n/home/tend-nss/.gitconfig 60123:60123\n" {
			t.Fatalf("owners: %s", got)
		}
		h.apply(h.graph(cfg("trunk")))
		if got := h.sh("cat /srv/tend-nss/app.git/HEAD"); got != "ref: refs/heads/trunk\n" {
			t.Fatalf("HEAD: %s", got)
		}

		// A plan names owners as the host does, and by number those nobody
		// knows.
		h.sh("chown 60129:60129 /srv/tend-nss/f")
		p := h.plan(h.graph(cfg("trunk")))
		if got := akDiff(p.Changes[0].Diff); len(p.Changes) != 1 || got != "group: 60129 -> tend-nss-team\nowner: 60129 -> tend-nss" {
			t.Fatalf("got %s: %s", summary(p), got)
		}
		h.apply(h.graph(cfg("trunk")))

		// The user the plan does not find yet is there once the apply
		// comes to what is theirs.
		h.apply(h.graph(cfg("trunk") + `
exec "account" {
  command = <<-EOT
` + nssAccount(h, "tend-nss2", 60133) + `
EOT
  unless  = "getent passwd tend-nss2"
  irreversible = true
}
git_config "name2" {
  user       = "tend-nss2"
  key        = "user.name"
  value      = "Tend"
  depends_on = [exec.account]
}
file "f2" {
  path       = "/srv/tend-nss/f2"
  content    = "x"
  owner      = "tend-nss2"
  group      = "tend-nss2-team"
  depends_on = [exec.account]
}`))
		if got := h.sh("stat -c %u:%g /srv/tend-nss/f2 /home/tend-nss2/.gitconfig"); got != "60133:60134\n60133:60133\n" {
			t.Fatalf("owners: %s", got)
		}
		h.apply(h.graph(""))
		if got := h.sh("ls -A /srv/tend-nss"); got != "" {
			t.Fatalf("left: %s", got)
		}
	})
}

// TestGitBareRepoOwnerWithoutAccount: git runs as the account a repository
// belongs to, so one of a uid no account has, as in a backup of another
// host, is left alone, and its owner named.
func TestGitBareRepoOwnerWithoutAccount(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		h.user("tend-git")
		const repo = "/srv/tend-ghost/app.git"
		h.fixture("mkdir -p /srv/tend-ghost && git init -q --bare -b master "+repo+" && chown -R 60139:60139 "+repo, "rm -rf /srv/tend-ghost")
		g := h.graph(`
git_bare_repo "app" {
  path = "` + repo + `"
  user = "tend-git"
}`)
		p := h.plan(g)
		if got := akDiff(p.Changes[0].Diff); got != "default_branch: master -> main\nowners: [60139] -> [tend-git]" {
			t.Fatalf("got %s: %s", summary(p), got)
		}
		if _, err := h.target.Apply(context.Background(), g, p, nil); err == nil || !strings.Contains(err.Error(), repo+" belongs to uid 60139, which has no account: ") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("stat -c %u " + repo + "; cat " + repo + "/HEAD"); got != "60139\nref: refs/heads/master\n" {
			t.Fatalf("changed: %s", got)
		}
		h.sh("chown -R tend-git: " + repo)
		h.apply(g)
		h.apply(h.graph(removed("git_bare_repo.app", "delete")))
	})
}
