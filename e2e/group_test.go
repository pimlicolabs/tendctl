package e2e

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// groupEntry returns a group's gid and members as getent prints them, or
// ok false when getent exits 2: no such group.
func groupEntry(h *host, name string) (gid, members string, ok bool) {
	h.t.Helper()
	out, err := h.try("getent group " + name)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 2 {
		return "", "", false
	}
	if err != nil {
		h.t.Fatalf("getent group %s: %v: %s", name, err, out)
	}
	f := strings.Split(strings.TrimSuffix(out, "\n"), ":")
	if len(f) != 4 || f[0] != name {
		h.t.Fatalf("getent group %s: %q", name, out)
	}
	return f[2], f[3], true
}

// groupHas fails the test unless the group exists with gid.
func groupHas(h *host, name, gid string) {
	h.t.Helper()
	if got, _, ok := groupEntry(h, name); !ok || got != gid {
		h.t.Fatalf("group %s: gid %q (exists %v), want %s", name, got, ok, gid)
	}
}

// groupAbsent fails the test unless the group does not exist.
func groupAbsent(h *host, name string) {
	h.t.Helper()
	if gid, _, ok := groupEntry(h, name); ok {
		h.t.Fatalf("group %s exists, with gid %s", name, gid)
	}
}

// groupApplyErr plans and applies g, and returns the apply's error.
func groupApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// groupNoChange fails the test unless the plan is empty, with no drift.
func groupNoChange(t *testing.T, p *engine.Plan) {
	t.Helper()
	if !p.Empty() || p.HasDrift() {
		t.Fatalf("plan: %s, drift: %+v", summary(p), p.Drift)
	}
}

func TestGroupLifecycle(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		cfg := func(app, sys string) *graph.Graph {
			return h.graph(`
group "app" {
  name = "tend-app-grp"
  ` + app + `
}
group "sys" {
  name   = "tend-sys-grp"
  system = true
  ` + sys + `
}`)
		}

		if got := summary(h.apply(cfg("gid = 4701", ""))); got != "group.app:create group.sys:create" {
			t.Fatalf("got %s", got)
		}
		groupHas(h, "tend-app-grp", "4701")
		sys, _, _ := groupEntry(h, "tend-sys-grp")
		if n, err := strconv.Atoi(sys); err != nil || n >= 1000 {
			t.Fatalf("system group's gid %q is not in the system range", sys)
		}

		if got := summary(h.apply(cfg("gid = 4702", ""))); got != "group.app:update" {
			t.Fatalf("got %s", got)
		}
		groupHas(h, "tend-app-grp", "4702")

		// A gid changed by hand is drift, and the apply sets it back.
		h.sh("groupmod -g 4703 tend-app-grp")
		p := h.plan(cfg("gid = 4702", ""))
		if len(p.Drift) != 1 || p.Drift[0].Address != "group.app" || len(p.Drift[0].Diff) != 1 ||
			fmt.Sprint(p.Drift[0].Diff[0]) != "{gid 4702 4703}" || summary(p) != "group.app:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg("gid = 4702", ""))
		groupHas(h, "tend-app-grp", "4702")

		// A gid the spec leaves alone is not observed.
		h.sh("groupmod -g 4709 tend-sys-grp")
		groupNoChange(t, h.plan(cfg("gid = 4702", "")))

		// Starting to manage the gid it has, and stopping, change nothing
		// and are no drift.
		groupNoChange(t, h.apply(cfg("gid = 4702", "gid = 4709")))
		groupNoChange(t, h.apply(cfg("gid = 4702", "")))
		groupHas(h, "tend-sys-grp", "4709")

		// A group deleted by hand is gone, and created again.
		h.sh("groupdel tend-sys-grp")
		p = h.plan(cfg("gid = 4702", ""))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || p.Drift[0].Address != "group.sys" || summary(p) != "group.sys:create" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg("gid = 4702", ""))
		if _, _, ok := groupEntry(h, "tend-sys-grp"); !ok {
			t.Fatal("tend-sys-grp not created again")
		}

		// Removing a group already deleted by hand succeeds.
		h.sh("groupdel tend-sys-grp")
		if got := summary(h.apply(h.graph(`
group "app" {
  name = "tend-app-grp"
  gid  = 4702
}`))); got != "group.sys:delete" {
			t.Fatalf("got %s", got)
		}
		groupAbsent(h, "tend-sys-grp")

		// Removing a group tend created deletes it.
		if got := summary(h.apply(h.graph(""))); got != "group.app:delete" {
			t.Fatalf("got %s", got)
		}
		groupAbsent(h, "tend-app-grp")
	})
}

func TestGroupNames(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.apply(h.graph(`group "teams" { names = ["tend-ops", "tend-web"] }`))
		ops, _, ok := groupEntry(h, "tend-ops")
		if !ok {
			t.Fatal("tend-ops is missing")
		}
		if web, _, ok := groupEntry(h, "tend-web"); !ok || web == ops {
			t.Fatalf("expected distinct groups, got gids %q and %q", ops, web)
		}
		if got := summary(h.apply(h.graph(`group "teams" { names = ["tend-ops"] }`))); got != `group.teams["tend-web"]:delete` {
			t.Fatalf("plan: %s", got)
		}
		groupAbsent(h, "tend-web")
		groupHas(h, "tend-ops", ops)
		h.apply(h.graph(""))
		groupAbsent(h, "tend-ops")
	})
}

func TestGroupAdopted(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("groupadd -g 4711 tend-adopt-a", "groupdel tend-adopt-a || true")
		h.fixture("groupadd -g 4721 tend-adopt-b", "groupdel tend-adopt-b")
		h.fixture("groupadd -g 4715 tend-adopt-c", "groupdel tend-adopt-c || true")
		h.fixture("useradd -M -N -G tend-adopt-a tend-adopt-u", "userdel tend-adopt-u")
		cfg := func(b string) *graph.Graph {
			return h.graph(`
group "a" {
  name = "tend-adopt-a"
  gid  = 4712
}
group "b" {
  name = "tend-adopt-b"
  ` + b + `
}
group "c" {
  name = "tend-adopt-c"
  gid  = 4716
}`)
		}

		if got := summary(h.apply(cfg(""))); got != "group.a:create(adopt) group.b:create(adopt) group.c:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got, members, _ := groupEntry(h, "tend-adopt-a"); got != "4712" || members != "tend-adopt-u" {
			t.Fatalf("tend-adopt-a: gid %q, members %q", got, members)
		}
		groupHas(h, "tend-adopt-b", "4721")
		groupHas(h, "tend-adopt-c", "4716")
		if got := summary(h.apply(cfg("gid = 4722"))); got != "group.b:update" {
			t.Fatalf("got %s", got)
		}
		groupHas(h, "tend-adopt-b", "4722")

		// Its members' group is deleted, a forgotten one stays as it is,
		// and one already deleted by hand is no error.
		if p := h.plan(h.graph("")); len(p.Problems) != 3 {
			t.Fatalf("problems: %+v", p.Problems)
		}
		h.sh("groupdel tend-adopt-c")
		p := h.apply(h.graph(removed("group.a", "delete") + removed("group.b", "forget") + removed("group.c", "delete")))
		if p.Count(engine.Delete) != 2 || p.Count(engine.Forget) != 1 || len(p.Changes) != 3 {
			t.Fatalf("got %s", summary(p))
		}
		groupAbsent(h, "tend-adopt-a")
		groupHas(h, "tend-adopt-b", "4722")
		groupAbsent(h, "tend-adopt-c")
	})
}

// The group through which the user tend connects as runs sudo is not
// deleted.
func TestGroupOfTheLoginUsersSudoStays(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		name := map[string]string{"debian": "sudo", "rhel": "wheel"}[h.family]
		login := strings.TrimSpace(h.sh("echo $SUDO_USER"))
		gid, before, _ := groupEntry(h, name)
		if !slices.Contains(strings.Split(before, ","), login) {
			t.Skipf("%s is not in %s", login, name)
		}
		h.apply(h.graph(`group "admin" { name = "` + name + `" }`))
		err := groupApplyErr(h, h.graph(removed("group.admin", "delete")))
		if err == nil || !strings.Contains(err.Error(), "deleting the group "+name+" could leave "+login) {
			t.Fatalf("delete: %v", err)
		}
		if got, members, _ := groupEntry(h, name); got != gid || members != before {
			t.Fatalf("%s: gid %s, members %q", name, got, members)
		}
		// As the error says. The delete is on record by now, so without this
		// every later apply on the host would try it again.
		h.apply(h.graph(removed("group.admin", "forget")))
	})
}

func TestGroupFailures(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		// Two resources for one group fail the plan.
		g := h.graph(`
group "one" { name = "tend-twice" }
group "two" { name = "tend-twice" }`)
		if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), `both manage group "tend-twice": keep one`) {
			t.Fatalf("plan: %v", err)
		}

		// A gid another group has fails the create, which leaves nothing.
		h.fixture("groupadd -g 4731 tend-taken", "groupdel tend-taken")
		err := groupApplyErr(h, h.graph(`
group "dup" {
  name = "tend-dup-grp"
  gid  = 4731
}`))
		if err == nil || !strings.Contains(err.Error(), "GID '4731' already exists") {
			t.Fatalf("apply: %v", err)
		}
		groupAbsent(h, "tend-dup-grp")
		groupHas(h, "tend-taken", "4731")

		// It fails an adoption too: the group stays as it was, with no
		// record, so that the next plan adopts it again.
		h.fixture("groupadd -g 4732 tend-found", "groupdel tend-found")
		found := h.graph(`
group "found" {
  name = "tend-found"
  gid  = 4731
}`)
		err = groupApplyErr(h, found)
		if err == nil || !strings.Contains(err.Error(), "GID '4731' already exists") {
			t.Fatalf("apply: %v", err)
		}
		groupHas(h, "tend-found", "4732")
		if got := summary(h.plan(found)); got != "group.found:create(adopt)" {
			t.Fatalf("got %s", got)
		}

		// A user's primary group is not deleted, and its record stays until
		// the user is gone.
		h.apply(h.graph(`group "p" { name = "tend-prim-grp" }`))
		h.fixture("useradd -M -N -g tend-prim-grp tend-prim-user", "userdel tend-prim-user || true; groupdel tend-prim-grp || true")
		err = groupApplyErr(h, h.graph(""))
		if err == nil || !strings.Contains(err.Error(), "cannot remove the primary group of user 'tend-prim-user'") {
			t.Fatalf("apply: %v", err)
		}
		if _, _, ok := groupEntry(h, "tend-prim-grp"); !ok {
			t.Fatal("tend-prim-grp deleted")
		}
		h.sh("userdel tend-prim-user")
		if got := summary(h.apply(h.graph(""))); got != "group.p:delete" {
			t.Fatalf("got %s", got)
		}
		groupAbsent(h, "tend-prim-grp")
	})
}

func TestGroupRename(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		cfg := func(name, gid string) *graph.Graph {
			return h.graph(`
group "g" {
  name = "` + name + `"
  ` + gid + `
}`)
		}
		h.apply(cfg("tend-ren-a", ""))

		// A new name is a new group, made before the old one is deleted.
		if got := summary(h.apply(cfg("tend-ren-b", ""))); got != "group.g:replace" {
			t.Fatalf("got %s", got)
		}
		groupAbsent(h, "tend-ren-a")
		if _, _, ok := groupEntry(h, "tend-ren-b"); !ok {
			t.Fatal("tend-ren-b not created")
		}

		// With a fixed gid, the new group cannot take it while the old one
		// holds it: the apply fails and changes nothing.
		h.apply(cfg("tend-ren-b", "gid = 4751"))
		err := groupApplyErr(h, cfg("tend-ren-c", "gid = 4751"))
		if err == nil || !strings.Contains(err.Error(), "GID '4751' already exists") {
			t.Fatalf("apply: %v", err)
		}
		groupHas(h, "tend-ren-b", "4751")
		groupAbsent(h, "tend-ren-c")

		// Going back to the old name changes nothing: the record of the
		// failed replace goes on with it.
		groupNoChange(t, h.apply(cfg("tend-ren-b", "gid = 4751")))
		groupHas(h, "tend-ren-b", "4751")

		// Removing it first, then adding the new name, works.
		h.apply(h.graph(""))
		groupAbsent(h, "tend-ren-b")
		h.apply(cfg("tend-ren-c", "gid = 4751"))
		groupHas(h, "tend-ren-c", "4751")

		// The old group cannot go while it is a user's primary group: the
		// new one is made all the same, and the next apply after the user
		// is gone deletes the old one.
		h.fixture("useradd -M -N -g tend-ren-c tend-ren-user", "userdel tend-ren-user || true; groupdel tend-ren-c || true")
		err = groupApplyErr(h, cfg("tend-ren-d", ""))
		if err == nil || !strings.Contains(err.Error(), "cannot remove the primary group of user 'tend-ren-user'") {
			t.Fatalf("apply: %v", err)
		}
		groupHas(h, "tend-ren-c", "4751")
		if _, _, ok := groupEntry(h, "tend-ren-d"); !ok {
			t.Fatal("tend-ren-d not created")
		}
		h.sh("userdel tend-ren-user")
		if got := summary(h.apply(cfg("tend-ren-d", ""))); got != "group.g:delete" {
			t.Fatalf("got %s", got)
		}
		groupAbsent(h, "tend-ren-c")
		if _, _, ok := groupEntry(h, "tend-ren-d"); !ok {
			t.Fatal("tend-ren-d deleted")
		}
		h.apply(h.graph(""))
		groupAbsent(h, "tend-ren-d")
	})
}

// TestGroupUserOfItsNameComesAfter: a user and a group of one name with no
// reference or depends_on between them fail the plan, whichever is written
// first. In the config's order, a user first would make the group with
// useradd, the group resource would take it over, and removing both would
// fail at every apply: groupdel refuses the user's primary group.
func TestGroupUserOfItsNameComesAfter(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		user := `
user "u" { name = "tend-nr" }`
		group := `
group "g" {
  name = "tend-nr"
  gid  = 4746
}`
		const want = "user.u must come after group.g, its primary group: refer to it or list it in depends_on"
		for _, src := range []string{user + group, group + user} {
			if _, err := h.target.Plan(context.Background(), h.graph(src)); err == nil || err.Error() != want {
				t.Fatalf("plan: %v", err)
			}
		}
		groupAbsent(h, "tend-nr")
		if h.root("getent passwd tend-nr").Run() == nil {
			t.Fatal("user tend-nr created")
		}
	})
}

// TestGroupKeptWhenItsUserIsRemoved: a group resource takes over the group
// useradd made for a user tend created, and renumbers it. Removing only the
// user keeps the group with the gid its resource manages now, although
// userdel deletes it; removing both deletes both.
func TestGroupKeptWhenItsUserIsRemoved(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("true", "userdel tend-ku || true; groupdel tend-ku || true")
		group := func(gid string) string {
			return `
group "g" {
  name = "tend-ku"
  gid  = ` + gid + `
}`
		}
		const user = `
user "u" { name = group.g.name }`
		userAbsent := func() {
			t.Helper()
			if h.root("getent passwd tend-ku").Run() == nil {
				t.Fatal("user tend-ku exists")
			}
		}
		for _, both := range []bool{false, true} {
			h.apply(h.graph(`user "u" { name = "tend-ku" }`))
			if got := summary(h.apply(h.graph(group("4756") + user))); got != "group.g:create(adopt)" {
				t.Fatalf("got %s", got)
			}
			if got := summary(h.apply(h.graph(group("4757") + user))); got != "group.g:update" {
				t.Fatalf("got %s", got)
			}
			if got := strings.TrimSpace(h.sh("id -g tend-ku")); got != "4757" {
				t.Fatalf("primary gid of tend-ku: %s", got)
			}
			if both {
				// The user goes first, and the group useradd made with it.
				if got := summary(h.apply(h.graph(removed("group.g", "delete")))); got != "user.u:delete group.g:delete" {
					t.Fatalf("got %s", got)
				}
				userAbsent()
				groupAbsent(h, "tend-ku")
				continue
			}
			// h.apply also checks that the next plan is empty, with no drift.
			if got := summary(h.apply(h.graph(group("4757")))); got != "user.u:delete" {
				t.Fatalf("got %s", got)
			}
			userAbsent()
			groupHas(h, "tend-ku", "4757")
			h.apply(h.graph(removed("group.g", "delete")))
			groupAbsent(h, "tend-ku")
		}
	})
}

// TestGroupNamesAndIDsAtTheLimits: names Ubuntu's groupadd and useradd
// take for hex or octal numbers fail the plan on every host (Debian, Fedora
// and EL accept them). The names just past that rule, the other unusual ones
// the plan accepts, and the highest gids it accepts apply everywhere.
func TestGroupNamesAndIDsAtTheLimits(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		for _, name := range []string{"0x47", "0xFF", "0x", "0o7", "0o"} {
			for _, typ := range []string{"group", "user"} {
				// Built as the SDK builds it: config.Load runs the same
				// check, and fails before a plan.
				r, err := graph.New(typ, "n", map[string]string{"name": name})
				if err != nil {
					t.Fatal(err)
				}
				want := typ + ` "` + name + `" must be a user or group name`
				if _, err := h.target.Plan(context.Background(), &graph.Graph{Resources: []graph.Resource{r}}); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("plan of %s %q: %v", typ, name, err)
				}
			}
			groupAbsent(h, name)
		}
		names := []string{"0X47", "0xg", "0o8", ".tend-dot", "_tend-us", "tend-m$", "Tend-Up", "tend-" + strings.Repeat("n", 27)}
		var src strings.Builder
		for i, n := range names {
			fmt.Fprintf(&src, "group \"n%d\" { name = %q }\n", i, n)
		}
		gids := map[string]string{"tend-id-16": "65536", "tend-id-31": "2147483648", "tend-id-32": "4294967294"}
		for n, gid := range gids {
			fmt.Fprintf(&src, "group %q {\n  name = %q\n  gid  = %s\n}\n", n, n, gid)
		}
		if p := h.apply(h.graph(src.String())); p.Count("create") != len(names)+len(gids) {
			t.Fatalf("got %s", summary(p))
		}
		for n, gid := range gids {
			groupHas(h, n, gid)
		}
		for _, n := range names {
			if _, _, ok := groupEntry(h, n); !ok {
				t.Fatalf("group %s not created", n)
			}
		}
		h.apply(h.graph(""))
		for _, n := range names {
			groupAbsent(h, n)
		}
		for n := range gids {
			groupAbsent(h, n)
		}
	})
}
