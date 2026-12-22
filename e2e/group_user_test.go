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
