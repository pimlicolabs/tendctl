package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// TestGroupAndUserOfTheSameName: a user takes the group of its name as its
// primary group, and its removal puts the group back after userdel
// deleted it, as it was then, so the group resource neither fails nor
// drifts. The user is written first: its reference, not the
// file, orders the group first.
func TestGroupAndUserOfTheSameName(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		cfg := func(user bool, gid string) *graph.Graph {
			src := `
group "app" {
  name = "tend-same"
  gid  = ` + gid + `
}`
			if user {
				src = `
user "app" {
  name = group.app.name
}` + src
			}
			return h.graph(src)
		}
		primary := func(name, gid string) {
			t.Helper()
			if got := strings.TrimSpace(h.sh("id -g " + name)); got != gid {
				t.Fatalf("primary gid of %s: %s, want %s", name, got, gid)
			}
		}
		userAbsent := func(name string) {
			t.Helper()
			if h.root("getent passwd "+name).Run() == nil {
				t.Fatalf("user %s exists", name)
			}
		}

		if got := summary(h.apply(cfg(true, "4741"))); got != "group.app:create user.app:create" {
			t.Fatalf("got %s", got)
		}
		primary("tend-same", "4741")
		if got := summary(h.apply(cfg(true, "4744"))); got != "group.app:update" {
			t.Fatalf("got %s", got)
		}
		primary("tend-same", "4744")
		// A password and an administrator the group resource does not
		// manage, set by hand.
		h.sh("gpasswd -A root tend-same && echo " + quote("tend-same:"+uaH0) + " | chgpasswd -e")
		gshadow := func() string { return strings.TrimSpace(h.sh("grep '^tend-same:' /etc/gshadow")) }
		before := gshadow()
		if before != "tend-same:"+uaH0+":root:" {
			t.Fatalf("gshadow: %q", before)
		}

		// Removing only the user keeps the group as it was just before:
		// the gid its resource manages now, and its gshadow entry.
		// userdel deletes it, and the user's removal puts it back.
		if got := summary(h.apply(cfg(false, "4744"))); got != "user.app:delete" {
			t.Fatalf("got %s", got)
		}
		userAbsent("tend-same")
		groupHas(h, "tend-same", "4744")
		if after := gshadow(); after != before {
			t.Fatalf("gshadow before %q, after %q", before, after)
		}

		// Both removed: both gone.
		h.apply(cfg(true, "4744"))
		primary("tend-same", "4744")
		h.apply(h.graph(""))
		userAbsent("tend-same")
		groupAbsent(h, "tend-same")

		// A user of the name of a group tend does not manage keeps it, with
		// the gid it has when the user goes.
		h.fixture("groupadd -g 4742 tend-same2", "userdel tend-same2 || true; groupdel tend-same2 || true")
		h.apply(h.graph(`user "b" { name = "tend-same2" }`))
		primary("tend-same2", "4742")
		h.sh("groupmod -g 4745 tend-same2")
		h.apply(h.graph(""))
		userAbsent("tend-same2")
		groupHas(h, "tend-same2", "4745")
	})
}

// TestUserRemovalFinishesItsGroup: when groupadd fails to put back the group
// userdel deleted with the user, the next apply does, with its gid and its
// gshadow entry, whether it removes the user, makes it again, or first makes
// the group for a group resource.
func TestUserRemovalFinishesItsGroup(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture(`cat > /usr/local/sbin/groupadd <<'EOF'
#!/bin/sh
if rm /run/tend-groupadd-fail 2>/dev/null; then
	echo "groupadd: cannot lock /etc/group; try again later." >&2
	exit 10
fi
exec /usr/sbin/groupadd "$@"
EOF
chmod 755 /usr/local/sbin/groupadd
/usr/sbin/groupadd -g 4781 tend-back
echo `+quote("tend-back:"+uaH0)+` | chgpasswd -e`,
			"rm -f /usr/local/sbin/groupadd /run/tend-groupadd-fail; groupdel tend-back")
		entries := func() string { return h.sh("grep -h '^tend-back:' /etc/group /etc/gshadow || true") }
		before := entries()
		user := h.graph(`user "u" { name = "tend-back" }`)
		// half removes the user and leaves the group deleted.
		half := func(g *graph.Graph) {
			t.Helper()
			h.sh("touch /run/tend-groupadd-fail")
			if err := groupApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "userdel deleted the group tend-back (gid 4781) with the user, and putting it back failed") {
				t.Fatalf("removal: %v", err)
			}
			uaGone(h, "passwd", "tend-back")
			groupAbsent(h, "tend-back")
		}

		h.apply(user)
		half(h.graph(""))
		if got := summary(h.apply(h.graph(""))); got != "user.u:delete" {
			t.Fatalf("got %s", got)
		}
		if got := entries(); got != before {
			t.Fatalf("the group before %q, after %q", before, got)
		}

		// The user comes back instead.
		h.apply(user)
		half(h.graph(""))
		if got := summary(h.apply(user)); got != "user.u:create" {
			t.Fatalf("got %s", got)
		}
		if got := uaPasswd(h, "tend-back", "4"); got != "4781" {
			t.Fatalf("primary gid %s", got)
		}
		if got := entries(); got != before {
			t.Fatalf("the group before %q, after %q", before, got)
		}
		h.apply(h.graph(""))
		if got := entries(); got != before {
			t.Fatalf("the group before %q, after %q", before, got)
		}

		// A group resource keeps it, and takes it over with the same gid. Its
		// removal together with the user's leaves neither.
		grp := `group "g" { name = "tend-back" }
`
		both := h.graph(grp + `user "u" { name = group.g.name }`)
		h.apply(both)
		half(h.graph(grp))
		h.apply(h.graph(grp))
		if got := entries(); got != before {
			t.Fatalf("the group before %q, after %q", before, got)
		}

		// The group resource makes it again before the user's removal, or its
		// Create, gets to: when the user got another name, and when it comes
		// back.
		h.apply(both)
		renamed := h.graph(grp + `user "u" { name = "tend-back-new" }`)
		half(renamed)
		if got := summary(h.apply(renamed)); got != "group.g:create user.u:delete" {
			t.Fatalf("got %s", got)
		}
		if got := entries(); got != before {
			t.Fatalf("the group before %q, after %q", before, got)
		}
		h.apply(both)
		half(h.graph(grp))
		if got := summary(h.apply(both)); got != "group.g:create user.u:create" {
			t.Fatalf("got %s", got)
		}
		if got := entries(); got != before {
			t.Fatalf("the group before %q, after %q", before, got)
		}

		half(h.graph(grp))
		h.apply(h.graph(removed("group.g", "delete")))
		groupAbsent(h, "tend-back")
		if left := strings.TrimSpace(h.sh("ls /var/lib/tend/data 2>/dev/null | grep tend-back || true")); left != "" {
			t.Fatalf("records left: %s", left)
		}
		h.sh("/usr/sbin/groupadd -g 4781 tend-back") // for the fixture's undo
	})
}

// TestGroupForgottenWithItsUser: the group useradd made with a user, which a
// group resource took over, is forgotten in the apply that deletes the user.
// userdel would delete it: it stays, as forgetting it says.
func TestGroupForgottenWithItsUser(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("true", "userdel tend-fg || true; groupdel tend-fg || true")
		h.apply(h.graph(`user "u" { name = "tend-fg" }`))
		if got := summary(h.apply(h.graph(`
group "g" {
  name = "tend-fg"
  gid  = 4761
}
user "u" { name = group.g.name }`))); got != "group.g:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(removed("group.g", "forget")))); got != "user.u:delete group.g:forget" {
			t.Fatalf("got %s", got)
		}
		if h.root("getent passwd tend-fg").Run() == nil {
			t.Fatal("user tend-fg exists")
		}
		groupHas(h, "tend-fg", "4761")
	})
}

// TestUserGroupsFromGroupResources: users join groups tend creates in the
// same apply, and leaving them keeps the groups.
func TestUserGroupsFromGroupResources(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		groups := `
group "g" { name = "tend-ug-g" }
group "same" {
  name = "tend-ug-same"
  gid  = 4743
}`
		users := `
user "u" {
  name   = "tend-ug-u"
  groups = [group.g.name]
}
user "same" {
  name       = "tend-ug-same"
  depends_on = [group.same]
}`
		if got := summary(h.apply(h.graph(groups + users))); got != "group.g:create group.same:create user.u:create user.same:create" {
			t.Fatalf("got %s", got)
		}
		if _, members, _ := groupEntry(h, "tend-ug-g"); members != "tend-ug-u" {
			t.Fatalf("members of tend-ug-g: %q", members)
		}
		if got := strings.TrimSpace(h.sh("id -g tend-ug-same")); got != "4743" {
			t.Fatalf("primary gid of tend-ug-same: %s", got)
		}

		// Removing only the users keeps both groups, with no drift.
		p := h.apply(h.graph(groups))
		if p.Count("delete") != 2 || len(p.Changes) != 2 {
			t.Fatalf("got %s", summary(p))
		}
		if _, members, ok := groupEntry(h, "tend-ug-g"); !ok || members != "" {
			t.Fatalf("tend-ug-g: exists %v, members %q", ok, members)
		}
		groupHas(h, "tend-ug-same", "4743")

		// Removing everything deletes all.
		h.apply(h.graph(groups + users))
		h.apply(h.graph(""))
		groupAbsent(h, "tend-ug-g")
		groupAbsent(h, "tend-ug-same")
		for _, u := range []string{"tend-ug-u", "tend-ug-same"} {
			if h.root("getent passwd "+u).Run() == nil {
				t.Fatalf("user %s exists", u)
			}
		}
	})
}

// TestUserCreatedButNotReadBack: an account useradd made is tend's own even
// when the look at it right after that fails, and the apply with it: the
// next plan is empty, and removing the user deletes the account.
func TestUserCreatedButNotReadBack(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		// /usr/local/sbin comes first in the agent's PATH: of the looks at
		// the account after useradd, the one that is part of creating it
		// works, and the next fails, as when sssd or nscd restarts.
		h.fixture(`cat > /usr/local/sbin/useradd <<'EOF'
#!/bin/sh
/usr/sbin/useradd "$@" && touch /run/tend-getent-1
EOF
cat > /usr/local/sbin/getent <<'EOF'
#!/bin/sh
if [ "$1" = passwd ]; then
  rm /run/tend-getent-2 2>/dev/null && exit 1
  mv /run/tend-getent-1 /run/tend-getent-2 2>/dev/null
fi
exec /usr/bin/getent "$@"
EOF
chmod 755 /usr/local/sbin/useradd /usr/local/sbin/getent`,
			"rm -f /usr/local/sbin/useradd /usr/local/sbin/getent /run/tend-getent-*")
		g := h.graph(`
user "u" {
  name = "tend-unread"
}`)
		_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
		if err == nil || !strings.Contains(err.Error(), "user.u: read after apply: ") {
			t.Fatalf("err = %v", err)
		}
		h.sh("/usr/bin/getent passwd tend-unread")
		if p := h.apply(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("got %s, drift %+v", summary(p), p.Drift)
		}
		if got := summary(h.apply(h.graph(""))); got != "user.u:delete" {
			t.Fatalf("got %s", got)
		}
		if h.root("/usr/bin/getent passwd tend-unread").Run() == nil {
			t.Fatal("the account is left")
		}
	})
}

// TestAccountFilesKeepTheirLabels: the files of users and groups have the
// labels the policy gives them after every kind of change, a group that a
// user's removal puts back included. sshd and login read them confined.
func TestAccountFilesKeepTheirLabels(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("SELinux is disabled on this host")
		}
		check := func(when string) {
			t.Helper()
			if got := h.sh("restorecon -n -v /etc/passwd /etc/shadow /etc/group /etc/gshadow"); got != "" {
				t.Fatalf("%s: labels differ from the policy:\n%s", when, got)
			}
		}
		check("before")
		group := func(gid string) string {
			return `
group "g" {
  name = "tend-lbl"
  gid  = ` + gid + `
}`
		}
		user := func(comment, hash string) string {
			return `
user "u" {
  name          = group.g.name
  comment       = "` + comment + `"
  groups        = ["bin"]
  password_hash = "` + hash + `"
}`
		}
		h.apply(h.graph(group("4771") + user("A", uaH1)))
		check("created")
		h.apply(h.graph(group("4772") + user("B", uaH2)))
		check("updated")
		h.apply(h.graph(group("4772")))
		groupHas(h, "tend-lbl", "4772")
		check("the user removed")
		h.apply(h.graph(""))
		groupAbsent(h, "tend-lbl")
		check("the group removed")
	})
}
