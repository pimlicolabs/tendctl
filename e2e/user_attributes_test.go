package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/config"
	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/resources"
)

// Users tend-u-*, uids 48xx. H0, H1 and H2 are SHA-512 hashes:
// openssl passwd -6 -salt tendsalt<n> tend-pw-<n>.
const (
	uaH0 = "$6$tendsalt0$/B0mhMIRWHpCfrHq3TnDDGnk24xBwgRCKx29dvo4SetZseZsbIIW5cpeuL/AECf8eW0ayW0pogE1oQC/LJzBI0"
	uaH1 = "$6$tendsalt1$RtxHyfPP0mWzOBU/2vZhgmLcALSnpK0j43cnc16GZ4ysXvtZzmmItvyx572xPD.L0a9zC/hN4Daaj4LvXooL6."
	uaH2 = "$6$tendsalt2$eyobwNJcP4UKT7cPO70COu6uVbHeKIMbvsECfFUQlJKLTRcH6PBRkLu9XwhuweNCsI7qh33CCfPAGRS946ZD20"
	// Ansible's test hashes: SHA-512 with rounds, and yescrypt.
	uaRounds   = "$6$rounds=656000$TT4O7jz2M57npccl$33LF6FcUMSW11qrESXL1HX0BS.bsiT6aenFLLiVpsQh6hDtI9pJh5iY7x8J7ePkN4fP8hmElidHXaeD51pbGS."
	uaYescrypt = "$y$jCT$ZiF3ZV39/maUl9Lzt2Hk80$Ih6bI4OXU52OnWWqt3T1BAmVn8eH.4qlcP.8/NOjGN5"
)

// uaDigest is how plans and state show a password field.
func uaDigest(field string) string {
	sum := sha256.Sum256([]byte(field))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// uaPasswd returns fields of a passwd entry, as cut -f takes them, such as
// "3,5" for the uid and the comment.
func uaPasswd(h *host, name, fields string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("getent passwd " + name + " | cut -d: -f" + fields))
}

// uaShadow returns a user's password field.
func uaShadow(h *host, name string) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("getent shadow " + name + " | cut -d: -f2"))
}

// uaGroups returns the groups /etc/group lists the user in, sorted and
// space-separated.
func uaGroups(h *host, name string) string {
	h.t.Helper()
	var out []string
	for _, line := range strings.Split(h.sh("cat /etc/group"), "\n") {
		f := strings.Split(line, ":")
		if len(f) == 4 && slices.Contains(strings.Split(f[3], ","), name) {
			out = append(out, f[0])
		}
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// uaGone fails the test unless the NSS database has no entry for key.
func uaGone(h *host, db, key string) {
	h.t.Helper()
	if out, err := h.root("getent " + db + " " + key).CombinedOutput(); err == nil {
		h.t.Fatalf("%s %s still exists: %s", db, key, out)
	}
}

// uaDiff is a diff as "attr old -> new".
func uaDiff(d []engine.FieldDiff) string {
	var out []string
	for _, x := range d {
		out = append(out, fmt.Sprintf("%s %v -> %v", x.Attr, x.Old, x.New))
	}
	return strings.Join(out, ", ")
}

// uaAttrs lists a diff's attributes.
func uaAttrs(d []engine.FieldDiff) string {
	var out []string
	for _, x := range d {
		out = append(out, x.Attr)
	}
	return strings.Join(out, " ")
}

// uaApplyErr plans and applies g, and returns the apply's error.
func uaApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// uaLoadErr loads a config and returns its error, "" when it loads.
func uaLoadErr(h *host, src string) string {
	h.t.Helper()
	dir := h.t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.hcl"), []byte(src), 0o644); err != nil {
		h.t.Fatal(err)
	}
	fs, err := h.target.Facts(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	if _, diags := config.Load(config.Options{Dirs: []string{dir}, Facts: &fs, Registry: resources.Registry()}); diags.HasErrors() {
		return diags.Error()
	}
	return ""
}

// uaEL8 reports whether the host runs EL8, whose libxcrypt has no yescrypt.
func uaEL8(h *host) bool {
	return h.family == "rhel" && h.os.ID != "fedora" && (h.os.VersionID == "8" || strings.HasPrefix(h.os.VersionID, "8."))
}

// uaBackup is the backup of an adopted user's /etc/shadow entry.
func uaBackup(name string) string {
	sum := sha256.Sum256([]byte("user " + name))
	return "/var/lib/tend/backups/" + hex.EncodeToString(sum[:])[:16] + "-shadow"
}

func TestUserAttributes(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		cfg := func(attrs string) *graph.Graph {
			return h.graph(`
user "app" {
  name = "tend-u-app"
` + attrs + `
}`)
		}
		// Create: the comment goes to useradd as one argument, with no shell.
		created := cfg(`
  uid           = 4801
  comment       = "Full Name; rm -rf /"
  groups        = ["daemon", "bin"]
  password_hash = "` + uaH1 + `"`)
		p := h.apply(created)
		if got := summary(p); got != "user.app:create" {
			t.Fatalf("got %s", got)
		}
		if got := uaPasswd(h, "tend-u-app", "3,5"); got != "4801:Full Name; rm -rf /" {
			t.Fatalf("passwd: %q", got)
		}
		if got := uaGroups(h, "tend-u-app"); got != "bin daemon" {
			t.Fatalf("groups: %q", got)
		}
		if got := uaShadow(h, "tend-u-app"); got != uaH1 {
			t.Fatalf("password: %q", got)
		}

		// The plan and the observed state hold the digest, never the hash or
		// its salt; the stored spec keeps the hash, in a root-only directory.
		raw, _ := json.Marshal(p)
		if !strings.Contains(string(raw), uaDigest(uaH1)) || strings.Contains(string(raw), "tendsalt1") {
			t.Fatalf("plan: %s", raw)
		}
		var st struct {
			Resources map[string]struct {
				Spec     map[string]any `json:"spec"`
				Observed map[string]any `json:"observed"`
			} `json:"resources"`
		}
		if err := json.Unmarshal([]byte(h.sh("cat /var/lib/tend/state.json")), &st); err != nil {
			t.Fatal(err)
		}
		rec := st.Resources["user.app"]
		observed, _ := json.Marshal(rec.Observed)
		if rec.Observed["password_hash"] != uaDigest(uaH1) || strings.Contains(string(observed), "tendsalt1") {
			t.Fatalf("observed: %s", observed)
		}
		if rec.Spec["password_hash"] != uaH1 {
			t.Fatalf("stored spec: %v", rec.Spec)
		}
		if got := strings.TrimSpace(h.sh("stat -c '%a %U' /var/lib/tend")); got != "700 root" {
			t.Fatalf("state directory: %s", got)
		}

		// An update changes the four attributes, in one apply.
		updated := cfg(`
  uid           = 4802
  comment       = ""
  groups        = ["bin", "daemon", "sys"]
  password_hash = "` + uaH2 + `"`)
		p = h.apply(updated)
		if got := summary(p); got != "user.app:update" {
			t.Fatalf("got %s", got)
		}
		if got := uaAttrs(p.Changes[0].Diff); got != "comment groups password_hash uid" {
			t.Fatalf("diff: %s", uaDiff(p.Changes[0].Diff))
		}
		check := func() {
			t.Helper()
			if got := uaPasswd(h, "tend-u-app", "3,5"); got != "4802:" {
				t.Fatalf("passwd: %q", got)
			}
			if got := uaGroups(h, "tend-u-app"); got != "bin daemon sys" {
				t.Fatalf("groups: %q", got)
			}
			if got := uaShadow(h, "tend-u-app"); got != uaH2 {
				t.Fatalf("password: %q", got)
			}
		}
		check()

		// Changes by hand, a lock included, are drift on all four, and the
		// next apply reverts them.
		h.sh("usermod -u 4803 -c X -G sys tend-u-app && usermod -L tend-u-app")
		p = h.plan(updated)
		if len(p.Drift) != 1 || uaAttrs(p.Drift[0].Diff) != "comment groups password_hash uid" || summary(p) != "user.app:update" {
			t.Fatalf("drift: %+v", p)
		}
		h.apply(updated)
		check()

		// Dropping an attribute from the spec changes nothing and is no
		// drift; it is then left alone.
		noComment := cfg(`
  uid           = 4802
  groups        = ["bin", "daemon", "sys"]
  password_hash = "` + uaH2 + `"`)
		if p := h.plan(noComment); !p.Empty() || p.HasDrift() {
			t.Fatalf("dropping comment: %+v", p)
		}
		withShell := cfg(`
  uid           = 4802
  groups        = ["bin", "daemon", "sys"]
  password_hash = "` + uaH2 + `"
  shell         = "/bin/false"`)
		p = h.apply(withShell)
		if summary(p) != "user.app:update" || uaAttrs(p.Changes[0].Diff) != "shell" || p.HasDrift() {
			t.Fatalf("dropping comment, setting shell: %+v", p)
		}
		h.sh("usermod -c Hand tend-u-app")
		if p := h.plan(withShell); !p.Empty() || p.HasDrift() {
			t.Fatalf("unmanaged comment changed: %+v", p)
		}
		// Managing it again is an update, not drift.
		p = h.apply(cfg(`
  uid           = 4802
  comment       = ""
  groups        = ["bin", "daemon", "sys"]
  password_hash = "` + uaH2 + `"
  shell         = "/bin/false"`))
		if summary(p) != "user.app:update" || uaDiff(p.Changes[0].Diff) != "comment Hand -> " || p.HasDrift() {
			t.Fatalf("managing comment again: %+v", p)
		}

		// [] leaves every group.
		h.apply(cfg(`
  groups = []`))
		if got := uaGroups(h, "tend-u-app"); got != "" {
			t.Fatalf("groups: %q", got)
		}

		// Removing a created user deletes it, and its group.
		h.apply(h.graph(""))
		uaGone(h, "passwd", "tend-u-app")
		uaGone(h, "group", "tend-u-app")
		if got := uaGroups(h, "tend-u-app"); got != "" {
			t.Fatalf("still a member of %q", got)
		}
	})
}

func TestUserAdoptedIsRestored(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("groupadd tend-u-ga && groupadd tend-u-gb && useradd -M -u 4811 -c Orig -G tend-u-ga tend-u-old && usermod -p "+quote(uaH0)+" tend-u-old",
			"userdel tend-u-old; groupdel tend-u-ga; groupdel tend-u-gb")
		shell := uaPasswd(h, "tend-u-old", "7")
		entry := strings.TrimSpace(h.sh("getent shadow tend-u-old"))
		restored := func() {
			t.Helper()
			if got := uaPasswd(h, "tend-u-old", "3,5,7"); got != "4811:Orig:"+shell {
				t.Fatalf("passwd: %q", got)
			}
			if got := uaGroups(h, "tend-u-old"); got != "tend-u-ga" {
				t.Fatalf("groups: %q", got)
			}
			if h.exists(uaBackup("tend-u-old")) {
				t.Fatal("password backup left behind")
			}
		}

		p := h.apply(h.graph(`
user "old" {
  name          = "tend-u-old"
  uid           = 4812
  comment       = "New"
  groups        = ["tend-u-gb"]
  password_hash = "` + uaH1 + `"
}`))
		if got := summary(p); got != "user.old:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		want := "comment Orig -> New, groups [tend-u-ga] -> [tend-u-gb], password_hash " + uaDigest(uaH0) + " -> " + uaDigest(uaH1) + ", uid 4811 -> 4812"
		if got := uaDiff(p.Changes[0].Diff); got != want {
			t.Fatalf("diff:\n got %s\nwant %s", got, want)
		}
		if got := uaPasswd(h, "tend-u-old", "3,5"); got != "4812:New" || uaGroups(h, "tend-u-old") != "tend-u-gb" || uaShadow(h, "tend-u-old") != uaH1 {
			t.Fatalf("not converged: %s, %s", got, uaGroups(h, "tend-u-old"))
		}
		if got := h.sh("stat -c %a " + uaBackup("tend-u-old") + " && cat " + uaBackup("tend-u-old")); got != "600\n"+entry {
			t.Fatalf("backup: %q", got)
		}

		// Removing it puts everything back.
		h.apply(h.graph(""))
		restored()
		if got := uaShadow(h, "tend-u-old"); got != uaH0 {
			t.Fatalf("password: %q", got)
		}

		// The password is recorded at adoption even when the spec does not
		// manage it yet: one added later is restored too.
		shellOnly := `
user "old" {
  name  = "tend-u-old"
  shell = "/bin/false"
`
		if got := summary(h.apply(h.graph(shellOnly + "}"))); got != "user.old:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(shellOnly + `  password_hash = "` + uaH1 + `"
}`))); got != "user.old:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		restored()
		if got := uaShadow(h, "tend-u-old"); got != uaH0 {
			t.Fatalf("password: %q", got)
		}

		// A field chpasswd rejects on Fedora 45, as EL8 and EL9 give a new
		// user, is restored all the same.
		h.sh("usermod -p '!!' tend-u-old")
		h.apply(h.graph(`
user "old" {
  name          = "tend-u-old"
  password_hash = "` + uaH1 + `"
}`))
		h.apply(h.graph(""))
		restored()
		if got := uaShadow(h, "tend-u-old"); got != "!!" {
			t.Fatalf("password: %q", got)
		}
	})
}

// A group of the user's name becomes its primary group and stays, and its
// primary group can be listed in groups. userdel deletes the group with the
// user, and removal puts it back as it was, /etc/gshadow included: its
// password and its administrators, but for one deleted meanwhile.
func TestUserKeepsAGroupOfItsName(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("useradd -M tend-u-adm && groupadd -g 4821 tend-u-same && gpasswd -A root,tend-u-adm tend-u-same && echo "+quote("tend-u-same:"+uaH0)+" | chgpasswd -e",
			"groupdel tend-u-same; userdel tend-u-adm || true")
		entries := func() string {
			return strings.TrimSpace(h.sh("grep -h '^tend-u-same:' /etc/group /etc/gshadow"))
		}
		before := entries()
		if before != "tend-u-same:x:4821:\ntend-u-same:"+uaH0+":root,tend-u-adm:" {
			t.Fatalf("fixture: %q", before)
		}
		g := h.graph(`
user "same" {
  name   = "tend-u-same"
  groups = ["tend-u-same"]
}`)
		if got := summary(h.apply(g)); got != "user.same:create" {
			t.Fatalf("got %s", got)
		}
		if got := uaPasswd(h, "tend-u-same", "4"); got != "4821" {
			t.Fatalf("gid %s", got)
		}
		if got := uaGroups(h, "tend-u-same"); got != "tend-u-same" {
			t.Fatalf("groups: %q", got)
		}
		h.apply(h.graph(""))
		uaGone(h, "passwd", "tend-u-same")
		if after := entries(); after != before {
			t.Fatalf("the group is not as it was:\nbefore %q\nafter  %q", before, after)
		}

		// An administrator deleted meanwhile is not put back: gpasswd
		// refuses it, and a user made later with its name would inherit it.
		h.apply(g)
		h.sh("userdel tend-u-adm")
		h.apply(h.graph(""))
		if got := entries(); got != "tend-u-same:x:4821:\ntend-u-same:"+uaH0+":root:" {
			t.Fatalf("group: %q", got)
		}
	})
}

func TestUserPasswordHashFormats(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		cfg := func(hash string) *graph.Graph {
			return h.graph(`
user "pw" {
  name          = "tend-u-pw"
  password_hash = "` + hash + `"
}`)
		}
		for _, hash := range []string{uaRounds, "!", "*", "!" + uaH1, uaYescrypt} {
			g := cfg(hash)
			if hash == uaYescrypt && uaEL8(h) {
				if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), "yescrypt hashes cannot be checked on EL8 (libxcrypt 4.1)") {
					t.Fatalf("yescrypt on EL8: %v", err)
				}
				continue
			}
			h.apply(g)
			if got := uaShadow(h, "tend-u-pw"); got != hash {
				t.Fatalf("%s: password %q", hash, got)
			}
		}
		h.apply(h.graph(""))
		uaGone(h, "passwd", "tend-u-pw")
	})
}

// With ignore_changes, the password is set once: a change by hand stays,
// and a change in the config is applied.
func TestUserPasswordSetOnce(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		cfg := func(hash string) *graph.Graph {
			return h.graph(`
user "once" {
  name          = "tend-u-once"
  password_hash = "` + hash + `"
  lifecycle {
    ignore_changes = ["password_hash"]
  }
}`)
		}
		h.apply(cfg(uaH1))
		h.sh("usermod -p " + quote(uaH0) + " tend-u-once")
		if p := h.plan(cfg(uaH1)); !p.Empty() || p.HasDrift() {
			t.Fatalf("a password changed by hand: %+v", p)
		}
		if got := summary(h.apply(cfg(uaH2))); got != "user.once:update" {
			t.Fatalf("got %s", got)
		}
		if got := uaShadow(h, "tend-u-once"); got != uaH2 {
			t.Fatalf("password: %q", got)
		}
		h.apply(h.graph(""))
		uaGone(h, "passwd", "tend-u-once")
	})
}

// Attributes in ignore_changes keep what was set by hand while an apply
// converges the others, after a change in the config or drift. A change to
// them in the config still applies.
func TestUserIgnoredAttributesSurviveOtherUpdates(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		cfg := func(comment, groups string) *graph.Graph {
			return h.graph(`
user "ig" {
  name          = "tend-u-ig"
  comment       = "` + comment + `"
  groups        = ` + groups + `
  password_hash = "` + uaH1 + `"
  lifecycle {
    ignore_changes = ["groups", "password_hash"]
  }
}`)
		}
		h.apply(cfg("A", `["bin"]`))
		h.sh("usermod -p " + quote(uaH0) + " -aG daemon tend-u-ig")
		if p := h.plan(cfg("A", `["bin"]`)); !p.Empty() || p.HasDrift() {
			t.Fatalf("changes by hand to ignored attributes: %+v", p)
		}
		kept := func(step, groups string) {
			t.Helper()
			if got := uaShadow(h, "tend-u-ig"); got != uaH0 {
				t.Errorf("%s: the password set by hand was replaced: %q", step, got)
			}
			if got := uaGroups(h, "tend-u-ig"); got != groups {
				t.Errorf("%s: groups %q, want %q", step, got, groups)
			}
		}
		// The config changes the comment.
		p := h.apply(cfg("B", `["bin"]`))
		if summary(p) != "user.ig:update" || uaAttrs(p.Changes[0].Diff) != "comment" {
			t.Fatalf("config change: %s %s", summary(p), uaDiff(p.Changes[0].Diff))
		}
		kept("config change", "bin daemon")
		// The user changes their full name, as chfn does: drift.
		h.sh("usermod -c 'Changed By Hand' tend-u-ig")
		p = h.apply(cfg("B", `["bin"]`))
		if summary(p) != "user.ig:update" || uaAttrs(p.Changes[0].Diff) != "comment" || len(p.Drift) != 1 || uaAttrs(p.Drift[0].Diff) != "comment" {
			t.Fatalf("drift: %s %s, drift %+v", summary(p), uaDiff(p.Changes[0].Diff), p.Drift)
		}
		kept("drift", "bin daemon")
		// The config changes groups, ignored: the change applies.
		h.apply(cfg("B", `[]`))
		kept("groups changed in the config", "")
		// groups = [], which the plan shows as no groups, ignored.
		h.sh("usermod -aG daemon tend-u-ig")
		p = h.apply(cfg("C", `[]`))
		if summary(p) != "user.ig:update" || uaAttrs(p.Changes[0].Diff) != "comment" {
			t.Fatalf("groups = []: %s %s", summary(p), uaDiff(p.Changes[0].Diff))
		}
		kept("groups = []", "daemon")
		h.apply(h.graph(""))
		uaGone(h, "passwd", "tend-u-ig")
	})
}

// An adopted user's comment, home and shell that are not UTF-8, as a
// Latin-1 comment, come back byte for byte.
func TestUserAdoptedNonUTF8IsRestored(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture(`useradd -M -c "$(printf 'J\366hn')" -d "$(printf '/home/j\366hn')" -s "$(printf '/bin/sh\366')" tend-u-latin`, "userdel tend-u-latin")
		entry := func() string { return h.sh("getent passwd tend-u-latin | od -An -tx1") }
		before := entry()
		p := h.apply(h.graph(`
user "l" {
  name    = "tend-u-latin"
  comment = "New"
  home    = "/home/new"
  shell   = "/bin/sh"
}`))
		if summary(p) != "user.l:create(adopt)" || uaAttrs(p.Changes[0].Diff) != "comment home shell" {
			t.Fatalf("adopt: %s %s", summary(p), uaDiff(p.Changes[0].Diff))
		}
		if got := uaPasswd(h, "tend-u-latin", "5-7"); got != "New:/home/new:/bin/sh" {
			t.Fatalf("converged: %q", got)
		}
		h.apply(h.graph(""))
		if after := entry(); after != before {
			t.Errorf("not restored byte for byte:\nbefore %s\nafter  %s", before, after)
		}
	})
}

// Lines of /etc/group with fewer than four fields, such as a comment, name
// no member: glibc skips them and usermod keeps them, and so does tend. A
// line with more than four fields that lists the user, a member glibc reads
// and usermod cannot remove, fails the plan, before useradd changes
// anything.
func TestUserGroupFileLines(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		g := h.graph(`
user "gl" {
  name   = "tend-u-gl"
  groups = ["bin"]
}`)
		h.fixture("printf '# tend-u-gl comment\\ntend-u-gl-short\\n' >> /etc/group", "sed -i '/^# tend-u-gl comment$/d; /^tend-u-gl-short$/d' /etc/group")
		if got := summary(h.apply(g)); got != "user.gl:create" {
			t.Fatalf("got %s", got)
		}
		if got := uaGroups(h, "tend-u-gl"); got != "bin" {
			t.Fatalf("groups %q", got)
		}
		h.apply(h.graph(""))
		uaGone(h, "passwd", "tend-u-gl")

		h.fixture("echo 'tend-u-gl-long:x:4899:tend-u-gl,x:y' >> /etc/group", "sed -i '/^tend-u-gl-long:/d' /etc/group")
		if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), `is not name:password:gid:members: "tend-u-gl-long:x:4899:tend-u-gl,x:y"`) {
			t.Fatalf("plan: %v", err)
		}
		uaGone(h, "passwd", "tend-u-gl")
		h.sh("sed -i '/^tend-u-gl-long:/d' /etc/group")
		if got := summary(h.plan(g)); got != "user.gl:create" {
			t.Errorf("next plan: %s", got)
		}
	})
}

func TestUserFailedCreateLeavesNothing(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		g := h.graph(`
user "fail" {
  name   = "tend-u-fail"
  groups = ["tend-u-nosuch"]
}`)
		if err := uaApplyErr(h, g); err == nil || !strings.Contains(err.Error(), "tend-u-nosuch") {
			t.Fatalf("apply: %v", err)
		}
		uaGone(h, "passwd", "tend-u-fail")
		uaGone(h, "group", "tend-u-fail")
		// Nothing was recorded: the next plan creates it again.
		if got := summary(h.plan(g)); got != "user.fail:create" {
			t.Fatalf("got %s", got)
		}
	})
}

// Restoring an adopted user's uid fails when another user took it
// meanwhile: the record stays, and the removal works once the uid is free.
func TestUserRestoreFailsWhenUIDTaken(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("useradd -M -u 4831 tend-u-held", "userdel tend-u-held")
		h.apply(h.graph(`
user "held" {
  name = "tend-u-held"
  uid  = 4832
}`))
		h.fixture("useradd -M -u 4831 tend-u-blk", "userdel tend-u-blk || true")
		empty := h.graph("")
		err := uaApplyErr(h, empty)
		if err == nil || !strings.Contains(err.Error(), "cannot restore user tend-u-held: ") || !strings.Contains(err.Error(), "4831") ||
			!strings.Contains(err.Error(), `; set lifecycle { on_remove = "forget" } to remove the resource without restoring it`) {
			t.Fatalf("removal: %v", err)
		}
		if got := summary(h.plan(empty)); got != "user.held:delete" {
			t.Fatalf("the record is gone: %s", got)
		}
		h.sh("userdel tend-u-blk")
		h.apply(empty)
		if got := uaPasswd(h, "tend-u-held", "3"); got != "4831" {
			t.Fatalf("uid %s", got)
		}
	})
}

// A rename replaces the user create-first: with a fixed uid, useradd fails
// and nothing changes. Removing it first, then adding the new name, works.
func TestUserRenameWithFixedUIDFails(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		cfg := func(name string) *graph.Graph {
			return h.graph(`
user "r" {
  name = "` + name + `"
  uid  = 4841
}`)
		}
		h.apply(cfg("tend-u-r1"))
		renamed := cfg("tend-u-r2")
		if got := summary(h.plan(renamed)); got != "user.r:replace" {
			t.Fatalf("got %s", got)
		}
		if err := uaApplyErr(h, renamed); err == nil || !strings.Contains(err.Error(), "not unique") {
			t.Fatalf("rename: %v", err)
		}
		if got := uaPasswd(h, "tend-u-r1", "3"); got != "4841" {
			t.Fatalf("tend-u-r1: uid %q", got)
		}
		uaGone(h, "passwd", "tend-u-r2")
		h.apply(h.graph(""))
		h.apply(renamed)
		if got := uaPasswd(h, "tend-u-r2", "3"); got != "4841" {
			t.Fatalf("tend-u-r2: uid %q", got)
		}
		h.apply(h.graph(""))
		uaGone(h, "passwd", "tend-u-r2")

		// Two users of one name fail the plan.
		if _, err := h.target.Plan(context.Background(), h.graph(`
user "a" {
  name = "tend-u-dup"
}
user "b" {
  name = "tend-u-dup"
}`)); err == nil || !strings.Contains(err.Error(), `user.a and user.b both manage user "tend-u-dup": keep one`) {
			t.Fatalf("two users of one name: %v", err)
		}
	})
}

// Removing an adopted user puts back its password field and the date of
// its last change: chpasswd sets the date to today, which would cancel a
// change forced at the next login (0) and restart the password's ageing.
func TestUserRestoreKeepsPasswordAge(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		shadow := func() string { return strings.TrimSpace(h.sh("getent shadow tend-u-age | cut -d: -f2-")) }
		for _, day := range []string{"0", "19000", "-1"} {
			h.fixture("useradd -M tend-u-age && usermod -p "+quote(uaH0)+" tend-u-age && chage -d "+day+" -M 90 tend-u-age", "userdel tend-u-age || true")
			before := shadow()
			h.apply(h.graph(`
user "age" {
  name          = "tend-u-age"
  password_hash = "` + uaH1 + `"
}`))
			if got := shadow(); !strings.HasPrefix(got, uaH1+":") || got == before {
				t.Fatalf("chage -d %s: not converged: %q", day, got)
			}
			h.apply(h.graph(""))
			if after := shadow(); after != before {
				t.Errorf("chage -d %s: not restored:\nbefore %s\nafter  %s", day, before, after)
			}
			h.sh("userdel tend-u-age")
		}
	})
}

// uaLogin reports whether pw logs in with user's password field: whether
// the host's libcrypt, which pam_unix checks passwords with, gives the field
// back. checked is false when the host has no perl or python to call it.
func uaLogin(h *host, user, pw string) (login, checked bool) {
	h.t.Helper()
	py := `import ctypes, sys
try:
    L = ctypes.CDLL("libcrypt.so.2")
except OSError:
    L = ctypes.CDLL("libcrypt.so.1")
L.crypt.restype = ctypes.c_char_p
L.crypt.argtypes = [ctypes.c_char_p, ctypes.c_char_p]
print("yes" if L.crypt(sys.argv[1].encode(), sys.argv[2].encode()) == sys.argv[2].encode() else "no")`
	out := strings.TrimSpace(h.sh(`f=$(getent shadow ` + user + ` | cut -d: -f2); pw=` + quote(pw) + `
if command -v perl >/dev/null; then perl -e 'print crypt($ARGV[0], $ARGV[1]) eq $ARGV[1] ? "yes" : "no"' "$pw" "$f"
elif py=$(command -v python3 || command -v /usr/libexec/platform-python); then "$py" -c ` + quote(py) + ` "$pw" "$f"
else echo none; fi`))
	return out == "yes", out != "none"
}

// A hash the plan accepts logs in. Salts may hold any printable ASCII
// character but !*:;\, which libxcrypt refuses on Debian 13, Ubuntu,
// Fedora and EL10, though chpasswd writes them: such a hash fails the plan.
func TestUserPasswordHashLogsIn(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		src := func(hash string) string {
			return `
user "login" {
  name          = "tend-u-login"
  password_hash = "` + strings.ReplaceAll(hash, `"`, `\"`) + `"
}`
		}
		// openssl passwd -6 or -5 -salt <salt> pw.
		for _, hash := range []string{
			"$6$\"#%&'()+,-./<=>?$r9PRRQvggMR0iT5lrLCnUacn54aM1QSJE./f3anNRdgew1gQypc/OFQs5L6oQSO/c5F7Nz.IxpOTlE7PZSOnp1",
			"$6$@[]^_`{|}~AZaz09$C0IwCgOINHf7qe7zcTQH80p5Q1QvETVZ80FRCVUcxm/5wQz.n02ThxJrIIiVh3yxQ7DozeI71a/lwkzqvKuHN/",
			"$5$\"#%&'()+,-./<=>?$H0UxROPO7dTz6BgZdSy16Yp4xZT9PTEIFkl9yAFQmoA",
		} {
			h.apply(h.graph(src(hash)))
			if got := uaShadow(h, "tend-u-login"); got != hash {
				t.Fatalf("password %q, want %q", got, hash)
			}
			if login, checked := uaLogin(h, "tend-u-login", "pw"); !checked {
				t.Log("no perl or python to check a login with")
			} else if !login {
				t.Errorf("%s: pw does not log in", hash)
			} else if login, _ := uaLogin(h, "tend-u-login", "other"); login {
				t.Errorf("%s: another password logs in", hash)
			}
		}
		// openssl passwd -6 -salt 'tend salt!' pw.
		odd := "$6$tend salt!$mTTCPZsXtRQdQMP9.D45S2UNR3gHxgEh022bbmVFcONESnxbsijBj7wNiZuJgP5VKnpdGOD14JMMvp6Fb1.HT/"
		if err := uaLoadErr(h, src(odd)); !strings.Contains(err, "password_hash must be a yescrypt, SHA-512, SHA-256 or bcrypt hash") || strings.Contains(err, "tend salt") {
			t.Errorf("config: %s", err)
		}
		h.apply(h.graph(""))
		uaGone(h, "passwd", "tend-u-login")
	})
}

// useradd --groups only adds groups: a line of /etc/group that names the
// user before it exists, as a hand edit leaves it, is taken out at create,
// and the next plan is empty.
func TestUserStaleMembershipOnCreate(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		stale := `sed -i 's/^\(tend-u-stg:[^:]*:[^:]*:\)$/\1tend-u-stale/' /etc/group`
		h.fixture("groupadd tend-u-stg && "+stale, "userdel tend-u-stale || true; groupdel tend-u-stg")
		for _, groups := range []string{`["bin"]`, `[]`} {
			if got := uaGroups(h, "tend-u-stale"); got != "tend-u-stg" {
				t.Fatalf("fixture: %q", got)
			}
			p := h.apply(h.graph(`
user "stale" {
  name   = "tend-u-stale"
  groups = ` + groups + `
}`))
			if got := summary(p); got != "user.stale:create" {
				t.Fatalf("got %s", got)
			}
			want := map[string]string{`["bin"]`: "bin", `[]`: ""}[groups]
			if got := uaGroups(h, "tend-u-stale"); got != want {
				t.Errorf("groups = %s: in %q", groups, got)
			}
			h.apply(h.graph(""))
			uaGone(h, "passwd", "tend-u-stale")
			h.sh(stale)
		}
	})
}

// A line of /etc/group of more than four fields that neither lists the
// user nor is a group it should join does not concern it: the user is
// adopted, managing groups or not, and restored.
func TestUserOddGroupLineOfAnotherGroup(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("useradd -M -c Orig -G daemon tend-u-odd", "userdel tend-u-odd")
		h.fixture("echo 'tend-u-odd-long:x:4878:root,x:y' >> /etc/group", "sed -i '/^tend-u-odd-long:/d' /etc/group")
		for _, attrs := range []string{"", `
  groups  = ["bin"]`} {
			p := h.apply(h.graph(`
user "odd" {
  name    = "tend-u-odd"
  comment = "New"` + attrs + `
}`))
			if got := summary(p); got != "user.odd:create(adopt)" {
				t.Fatalf("got %s", got)
			}
			want := "New daemon"
			if attrs != "" {
				want = "New bin"
			}
			if got := uaPasswd(h, "tend-u-odd", "5") + " " + uaGroups(h, "tend-u-odd"); got != want {
				t.Errorf("converged: %q, want %q", got, want)
			}
			h.apply(h.graph(""))
			if got := uaPasswd(h, "tend-u-odd", "5") + " " + uaGroups(h, "tend-u-odd"); got != "Orig daemon" {
				t.Errorf("restored: %q", got)
			}
		}
	})
}
