package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// Containers (rootless Docker) set nodump and noatime but never immutable
// or append_only, which need CAP_LINUX_IMMUTABLE: those tests run on
// droplets.

// attrFlags returns lsattr's flags of path, such as "-----d-A---", after
// installing e2fsprogs where lsattr is missing. Tests check single letters:
// ext4 shows e, xfs does not.
func attrFlags(h *host, path string) string {
	h.t.Helper()
	if h.root("command -v lsattr").Run() != nil {
		h.install("e2fsprogs")
	}
	f, _, _ := strings.Cut(h.sh("lsattr -d "+path), " ")
	return f
}

// attrCheck fails the test unless path has each letter of set and none of
// unset.
func attrCheck(h *host, path, set, unset string) {
	h.t.Helper()
	f := attrFlags(h, path)
	for _, l := range set {
		if !strings.ContainsRune(f, l) {
			h.t.Fatalf("%s: flags %s, want %c", path, f, l)
		}
	}
	for _, l := range unset {
		if strings.ContainsRune(f, l) {
			h.t.Fatalf("%s: flags %s, want no %c", path, f, l)
		}
	}
}

// attrApplyErr plans and applies g, and returns the apply's error.
func attrApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// attrDiff is a diff as "attr old -> new".
func attrDiff(d []engine.FieldDiff) string {
	var out []string
	for _, x := range d {
		out = append(out, fmt.Sprintf("%s %v -> %v", x.Attr, x.Old, x.New))
	}
	return strings.Join(out, ", ")
}

// attrSorted sorts a summary's changes, for resources in no set order.
func attrSorted(summary string) string {
	f := strings.Fields(summary)
	slices.Sort(f)
	return strings.Join(f, " ")
}

// attrLine is the attributes line of a block: none when attrs is empty.
func attrLine(attrs string) string {
	if attrs == "" {
		return ""
	}
	return "\n  attributes = " + attrs
}

func TestFileAttributes(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const path = "/etc/tend-attrs"
		cfg := func(content, attrs string) *graph.Graph {
			return h.graph(`
file "f" {
  path    = "` + path + `"
  content = "` + content + `"` + attrLine(attrs) + `
}`)
		}
		if got := summary(h.apply(cfg("one", `["nodump"]`))); got != "file.f:create" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "d", "A")

		p := h.apply(cfg("two", `["nodump"]`))
		if got := summary(p) + " " + p.Changes[0].Diff[0].Attr; got != "file.f:update sha256" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "d", "A")

		// A flag set by hand is drift, and the apply clears it.
		h.sh("chattr +A " + path)
		p = h.plan(cfg("two", `["nodump"]`))
		if len(p.Drift) != 1 || attrDiff(p.Drift[0].Diff) != "attributes [nodump] -> [nodump noatime]" || summary(p) != "file.f:update" {
			t.Fatalf("drift %+v, changes %s", p.Drift, summary(p))
		}
		h.apply(cfg("two", `["nodump"]`))
		attrCheck(h, path, "d", "A")

		// Set two, clear one, clear all.
		p = h.apply(cfg("two", `["noatime", "nodump"]`))
		if got := attrDiff(p.Changes[0].Diff); got != "attributes [nodump] -> [nodump noatime]" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "dA", "")
		h.apply(cfg("two", `["nodump"]`))
		attrCheck(h, path, "d", "A")
		p = h.apply(cfg("two", `[]`))
		if got := attrDiff(p.Changes[0].Diff); got != "attributes [nodump] -> []" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "", "dA")

		// No longer managed: nothing to do, and no drift.
		if p := h.apply(cfg("two", "")); !p.Empty() || p.HasDrift() {
			t.Fatalf("unmanaged: %+v", p)
		}
		// Flags set by hand are left alone, by a rewrite too.
		h.sh("chattr +Ad " + path)
		if p := h.plan(cfg("two", "")); !p.Empty() || p.HasDrift() {
			t.Fatalf("hand flags: %+v", p)
		}
		h.apply(cfg("three", ""))
		attrCheck(h, path, "dA", "")
		if got := h.sh("cat " + path); got != "three" {
			t.Fatalf("content %q", got)
		}

		// Managed again: an update on attributes alone, without drift.
		p = h.apply(cfg("three", `["nodump"]`))
		if p.HasDrift() || summary(p) != "file.f:update" || attrDiff(p.Changes[0].Diff) != "attributes [nodump noatime] -> [nodump]" {
			t.Fatalf("manage again: %+v", p)
		}
		attrCheck(h, path, "d", "A")

		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("file not deleted")
		}
	})
}

func TestDirectoryAttributes(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const path = "/srv/tend-attrs"
		cfg := func(attrs string) *graph.Graph {
			return h.graph(`
directory "d" {
  path = "` + path + `"` + attrLine(attrs) + `
}`)
		}
		if got := summary(h.apply(cfg(`["noatime"]`))); got != "directory.d:create" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "A", "d")

		h.sh("chattr -A " + path)
		p := h.plan(cfg(`["noatime"]`))
		if len(p.Drift) != 1 || attrDiff(p.Drift[0].Diff) != "attributes [noatime] -> []" || summary(p) != "directory.d:update" {
			t.Fatalf("drift %+v, changes %s", p.Drift, summary(p))
		}
		h.apply(cfg(`["noatime"]`))
		attrCheck(h, path, "A", "")

		if got := summary(h.apply(cfg(`[]`))); got != "directory.d:update" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "", "A")
		if p := h.apply(cfg("")); !p.Empty() || p.HasDrift() {
			t.Fatalf("unmanaged: %+v", p)
		}

		// A locked directory refuses every write in it: managing a path
		// inside one fails the plan, before anything is read or changed.
		g := h.graph(`
directory "d" {
  path       = "` + path + `"
  attributes = ["immutable"]
}
file "f" {
  path       = "` + path + `/f"
  content    = "x"
  depends_on = [directory.d]
}`)
		if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), "directory "+path+" is immutable, so tend could not manage "+path+"/f in it") {
			t.Fatalf("err = %v", err)
		}

		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("directory not deleted")
		}
	})
}

func TestFileAttributesAdopted(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		attrFlags(h, "/") // e2fsprogs, before the fixtures use chattr
		h.fixture("printf original > /etc/tend-attr && chattr +A /etc/tend-attr",
			"chattr -ia /etc/tend-attr; rm -f /etc/tend-attr")
		h.fixture("mkdir /srv/tend-attr && chattr +d /srv/tend-attr", "chattr -ia /srv/tend-attr; rm -rf /srv/tend-attr")
		g := h.graph(`
file "f" {
  path       = "/etc/tend-attr"
  content    = "managed"
  attributes = ["nodump"]
}
directory "d" {
  path       = "/srv/tend-attr"
  attributes = []
}`)
		if got := attrSorted(summary(h.apply(g))); got != "directory.d:create(adopt) file.f:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, "/etc/tend-attr", "d", "A")
		attrCheck(h, "/srv/tend-attr", "", "dA")

		h.apply(h.graph(removed("file.f", "delete") + removed("directory.d", "delete")))
		if h.exists("/etc/tend-attr") || h.exists("/srv/tend-attr") {
			t.Fatal("not deleted")
		}
	})
}

func TestFileAttributesKeptOnRewrite(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		attrFlags(h, "/")
		h.fixture("mkdir /opt/tend-keep && chattr +d /opt/tend-keep && touch /opt/tend-keep/by-hand",
			"chattr -ia /opt/tend-keep; rm -rf /opt/tend-keep")
		// A new file gets what its directory passes on, as one made by hand
		// does (ext4 and xfs pass d on, btrfs does not).
		inherited := strings.ContainsRune(attrFlags(h, "/opt/tend-keep/by-hand"), 'd')
		cfg := func(content string) *graph.Graph {
			return h.graph(`
file "f" {
  path    = "/opt/tend-keep/f"
  content = "` + content + `"
}`)
		}
		h.apply(cfg("one"))
		if got := strings.ContainsRune(attrFlags(h, "/opt/tend-keep/f"), 'd'); got != inherited {
			t.Fatalf("d on a new file: %v, by hand: %v", got, inherited)
		}

		// A rewrite keeps the replaced file's flags, not the directory's.
		h.sh("chattr -d +A /opt/tend-keep/f")
		h.apply(cfg("two"))
		attrCheck(h, "/opt/tend-keep/f", "A", "d")
		if got := h.sh("cat /opt/tend-keep/f"); got != "two" {
			t.Fatalf("content %q", got)
		}
	})
}

func TestFileKeepsXattrs(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		set, get := "setfattr -n user.tend -v kept ", "getfattr --absolute-names --only-values -n user.tend "
		if h.mac {
			set, get = "xattr -w user.tend kept ", "printf %s $(xattr -p user.tend /etc/tend-xattr); : "
		} else {
			h.install("attr")
		}
		h.fixture("printf a > /etc/tend-xattr && chmod 0644 /etc/tend-xattr && "+set+"/etc/tend-xattr", "rm -f /etc/tend-xattr")
		h.allow("/etc/tend-xattr", false)
		kept := func() {
			t.Helper()
			if got := h.sh(get + "/etc/tend-xattr"); got != "kept" {
				t.Fatalf("user.tend: %q", got)
			}
			if got := h.acl("/etc/tend-xattr"); !strings.Contains(got, "user:daemon:r--") && !strings.Contains(got, "user:daemon allow read\n") {
				t.Fatalf("ACL lost: %s", got)
			}
		}
		g := h.graph(`
file "f" {
  path    = "/etc/tend-xattr"
  content = "b"
  mode    = "0640"
}`)
		// The spec's mode comes after the copied ACL, so the next plan (in
		// apply) is empty.
		if got := summary(h.apply(g)); got != "file.f:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		kept()
		if got := h.sh("stat -c %a /etc/tend-xattr; cat /etc/tend-xattr"); got != "640\nb" {
			t.Fatalf("file: %q", got)
		}

	})
}

// TestFileAttributesOnAMac: attributes are Linux's. A Mac's file or directory with
// them fails the plan, which says so.
func TestFileAttributesOnAMac(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		for _, typ := range []string{"file", "directory"} {
			_, err := h.target.Plan(t.Context(), h.graph(typ+` "x" {
  path       = "/etc/tend-attributes"
  attributes = ["immutable"]
}`))
			if err == nil || !strings.Contains(err.Error(), typ+".x: ") || !strings.Contains(err.Error(), "leave attributes out on macOS") {
				t.Errorf("%s: err = %v", typ, err)
			}
		}
	})
}

// canLock reports whether the host lets root set immutable: a VM does, a
// rootless container does not.
func canLock(h *host) bool {
	h.t.Helper()
	attrFlags(h, "/")
	return h.root("f=$(mktemp) && chattr +i $f && chattr -i $f && rm -f $f").Run() == nil
}

func TestFileAttributesImmutableNeedsCapability(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared || canLock(h) {
			t.Skip("this host may set immutable")
		}
		// The lock is proven on the empty temp file: the failed create
		// leaves nothing.
		err := attrApplyErr(h, h.graph(`
file "f" {
  path       = "/etc/tend-immutable"
  content    = "x"
  attributes = ["immutable"]
}`))
		if err == nil || !strings.Contains(err.Error(), "needs the CAP_LINUX_IMMUTABLE capability") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("ls -A /etc | grep tend-immutable || true"); got != "" {
			t.Fatalf("left: %q", got)
		}
	})
}

func TestDirectoryAttributesImmutableNeedsCapability(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.shared || canLock(h) {
			t.Skip("this host may set immutable")
		}
		err := attrApplyErr(h, h.graph(`
directory "d" {
  path       = "/srv/tend-immutable"
  attributes = ["append_only"]
}`))
		if err == nil || !strings.Contains(err.Error(), "needs the CAP_LINUX_IMMUTABLE capability") {
			t.Fatalf("err = %v", err)
		}
		if h.exists("/srv/tend-immutable") {
			t.Fatal("the failed create left the directory")
		}
	})
}

func TestFileAttributesImmutable(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "/etc/tend-immutable"
		t.Logf("/etc is on %s", strings.TrimSpace(h.sh("stat -f -c %T /etc")))
		h.fixture("true", "chattr -ia "+path+" 2>/dev/null; rm -f "+path)
		cfg := func(content, mode string) *graph.Graph {
			return h.graph(`
file "f" {
  path       = "` + path + `"
  content    = "` + content + `"
  mode       = "` + mode + `"
  validate   = "grep -q ok %s"
  attributes = ["immutable"]
}`)
		}
		if got := summary(h.apply(cfg("ok1", "0644"))); got != "file.f:create" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "i", "")
		if h.root("echo more >> "+path).Run() == nil {
			t.Fatal("appended to an immutable file")
		}

		// tend lifts its own lock to change the file, and sets it again.
		if got := summary(h.apply(cfg("ok2", "0600"))); got != "file.f:update" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "i", "")
		if got := h.sh("stat -c %a " + path + "; cat " + path); got != "600\nok2" {
			t.Fatalf("file: %q", got)
		}

		// A rejected content changes nothing, the lock included.
		if err := attrApplyErr(h, cfg("bad", "0600")); err == nil || !strings.Contains(err.Error(), "validate "+path) {
			t.Fatalf("err = %v", err)
		}
		attrCheck(h, path, "i", "")
		if got := h.sh("cat " + path + "; ls -A /etc | grep '^\\.tend-immutable' || true"); got != "ok2" {
			t.Fatalf("after a rejected content: %q", got)
		}

		// The lock lifted by hand is drift; the apply sets it again.
		h.sh("chattr -i " + path)
		p := h.plan(cfg("ok2", "0600"))
		if len(p.Drift) != 1 || attrDiff(p.Drift[0].Diff) != "attributes [immutable] -> []" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg("ok2", "0600"))
		attrCheck(h, path, "i", "")

		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("file not deleted")
		}
	})
}

// TestFileAttributesAppendOnly: what a person appends is drift, and tend
// passes from each lock to the other, to both and to none, with the content
// and mode changed under them.
func TestFileAttributesAppendOnly(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "/srv/tend-append-file"
		attrFlags(h, "/")
		h.fixture("true", "chattr -ia "+path+" 2>/dev/null; rm -f "+path)
		cfg := func(content, mode, attrs string) *graph.Graph {
			return h.graph(`
file "f" {
  path    = "` + path + `"
  content = "` + content + `"
  mode    = "` + mode + `"` + attrLine(attrs) + `
}`)
		}
		file := func(want string) {
			t.Helper()
			if got := h.sh("stat -c %a " + path + "; cat " + path); got != want {
				t.Fatalf("file: %q, want %q", got, want)
			}
		}
		log := cfg("one", "0644", `["append_only"]`)
		if got := summary(h.apply(log)); got != "file.f:create" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "a", "i")
		h.sh("printf more >> " + path)
		if p := h.plan(log); len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "sha256" || summary(p) != "file.f:update" {
			t.Fatalf("drift %+v, changes %s", p.Drift, summary(p))
		}
		h.apply(log)
		attrCheck(h, path, "a", "i")
		file("644\none")

		if got := attrDiff(h.apply(cfg("one", "0644", `["immutable"]`)).Changes[0].Diff); got != "attributes [append_only] -> [immutable]" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "i", "a")
		both := cfg("two", "0600", `["append_only", "immutable"]`)
		h.apply(both)
		attrCheck(h, path, "ia", "")
		file("600\ntwo")

		// One of the two lifted by hand.
		h.sh("chattr -ia " + path + " && chattr +i " + path)
		if p := h.plan(both); len(p.Drift) != 1 || attrDiff(p.Drift[0].Diff) != "attributes [immutable append_only] -> [immutable]" {
			t.Fatalf("drift %+v", p.Drift)
		}
		h.apply(both)
		attrCheck(h, path, "ia", "")

		h.apply(cfg("three", "0644", `["nodump"]`))
		attrCheck(h, path, "d", "ia")
		file("644\nthree")

		h.apply(log)
		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("file not deleted")
		}
	})
}

func TestFileAttributesImmutableAdopted(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "/etc/tend-immutable"
		attrFlags(h, "/")
		label := ""
		if h.selinux() {
			label = " && chcon -t net_conf_t " + path
		}
		h.fixture("printf original > "+path+label+" && chattr +i "+path, "chattr -ia "+path+"; rm -f "+path)
		cfg := func(attrs string) *graph.Graph {
			return h.graph(`
file "f" {
  path    = "` + path + `"
  content = "managed"` + attrLine(attrs) + `
}`)
		}

		// Without attributes, tend does not lift a lock set by hand.
		if err := attrApplyErr(h, cfg("")); err == nil || !strings.Contains(err.Error(), path+" is immutable (chattr +i)") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("cat " + path); got != "original" {
			t.Fatalf("content %q", got)
		}
		attrCheck(h, path, "i", "")

		if got := summary(h.apply(cfg("[]"))); got != "file.f:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "", "i")
		if got := h.sh("cat " + path); got != "managed" {
			t.Fatalf("content %q", got)
		}
		if h.selinux() && !strings.Contains(h.sh("stat -c %C "+path), ":net_conf_t:") {
			t.Fatalf("label lost: %s", h.sh("stat -c %C "+path))
		}

		// Locked by hand since, it goes with its lock, which tend manages.
		h.sh("chattr +i " + path)
		h.apply(h.graph(removed("file.f", "delete")))
		if h.exists(path) {
			t.Fatal("not deleted")
		}
	})
}

func TestFileInLockedDirectory(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const dir = "/srv/tend-locked"
		attrFlags(h, "/")
		h.fixture("mkdir "+dir+" && chattr +i "+dir, "chattr -i "+dir+"; rm -rf "+dir)
		for _, block := range []string{
			`file "f" {
  path    = "` + dir + `/f"
  content = "x"
}`,
			`symlink "f" {
  path   = "` + dir + `/f"
  target = "/etc/hostname"
}`,
		} {
			if err := attrApplyErr(h, h.graph(block)); err == nil || !strings.Contains(err.Error(), dir+" is immutable (chattr +i)") {
				t.Fatalf("err = %v", err)
			}
			if got := h.sh("ls -A " + dir); got != "" {
				t.Fatalf("left: %q", got)
			}
		}
	})
}

func TestDirectoryAttributesAppendOnly(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "/srv/tend-append"
		attrFlags(h, "/")
		h.fixture("true", "chattr -ia "+path+" 2>/dev/null; rm -rf "+path)
		cfg := func(mode string) string {
			return `
directory "d" {
  path       = "` + path + `"
  mode       = "` + mode + `"
  attributes = ["append_only"]
}`
		}
		g := h.graph(cfg("0755") + `
file "f" {
  path       = "` + path + `/f"
  content    = "x"
  depends_on = [directory.d]
}`)
		if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), "directory "+path+" is append-only, so tend could not manage "+path+"/f in it") {
			t.Fatalf("err = %v", err)
		}

		if got := summary(h.apply(h.graph(cfg("0755")))); got != "directory.d:create" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "a", "")
		h.sh("touch " + path + "/by-hand")
		if h.root("rm "+path+"/by-hand").Run() == nil {
			t.Fatal("removed an entry of an append-only directory")
		}
		if got := summary(h.apply(h.graph(cfg("0700")))); got != "directory.d:update" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, path, "a", "")
		if got := h.sh("stat -c %a " + path); got != "700\n" {
			t.Fatalf("mode %q", got)
		}

		// tend lifts its own lock to remove the directory, with what is in it.
		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("directory not deleted")
		}
	})
}

func TestDirectoryRemovalStopsAtALockedEntry(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const path = "/srv/tend-tree"
		attrFlags(h, "/")
		h.fixture("true", "chattr -i "+path+"/locked 2>/dev/null; rm -rf "+path)
		h.apply(h.graph(`
directory "d" {
  path = "` + path + `"
}`))
		// Enough others that some come after it, in whatever order the file
		// system lists them.
		h.sh("cd " + path + " && touch locked $(seq 20) && chattr +i locked")

		// tend lifts no lock it did not set: that entry stays, alone.
		if err := attrApplyErr(h, h.graph("")); err == nil || !strings.Contains(err.Error(), path+"/locked is immutable (chattr +i)") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("ls -A " + path); got != "locked\n" {
			t.Fatalf("left: %q", got)
		}

		// Cleared by hand, the next apply finishes the removal.
		h.sh("chattr -i " + path + "/locked")
		if got := summary(h.apply(h.graph(""))); got != "directory.d:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(path) {
			t.Fatal("directory not deleted")
		}
	})
}

// TestFileInLockedDirectoryThroughLink: a directory locked by hand and
// reached through a link, as /var/run or /lib are, is refused like any
// locked directory, naming the directory the link reaches.
func TestFileInLockedDirectoryThroughLink(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const dir, link = "/srv/tend-locked-real", "/srv/tend-locked-link"
		attrFlags(h, "/")
		h.fixture("mkdir "+dir+" && ln -s "+dir+" "+link+" && chattr +i "+dir, "chattr -i "+dir+"; rm -rf "+dir+" "+link)
		for _, block := range []string{
			`file "f" {
  path    = "` + link + `/f"
  content = "x"
}`,
			`symlink "f" {
  path   = "` + link + `/f"
  target = "/etc/hostname"
}`,
			`directory "d" {
  path = "` + link + `/sub"
}`,
		} {
			if err := attrApplyErr(h, h.graph(block)); err == nil || !strings.Contains(err.Error(), dir+" is immutable (chattr +i)") {
				t.Fatalf("err = %v", err)
			}
			if got := h.sh("ls -A " + dir); got != "" {
				t.Fatalf("left: %q", got)
			}
		}
	})
}

// TestFileAttributesHardLinkKeepsItsLock: tend lifts a lock only for the
// change at its own path. Adopting a locked file renames a new inode over
// it, and the original inode keeps its lock at its other hard link, which
// tend does not manage; deleting the file leaves that link alone too.
func TestFileAttributesHardLinkKeepsItsLock(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const a, b = "/srv/tend-hardlink-a", "/srv/tend-hardlink-b"
		attrFlags(h, "/")
		h.fixture("printf original > "+a+" && ln "+a+" "+b+" && chattr +i "+a,
			"chattr -ia "+a+" "+b+" 2>/dev/null; rm -f "+a+" "+b)
		attrCheck(h, b, "i", "")
		if got := summary(h.apply(h.graph(`
file "f" {
  path       = "` + a + `"
  content    = "managed"
  attributes = ["immutable"]
}`))); got != "file.f:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, a, "i", "")
		attrCheck(h, b, "i", "")
		if got := h.sh("cat " + b); got != "original" {
			t.Fatalf("%s: %q", b, got)
		}
		h.apply(h.graph(removed("file.f", "delete")))
		if got := h.sh("cat " + b); h.exists(a) || got != "original" {
			t.Fatalf("after the removal: %s exists: %v, %s: %q", a, h.exists(a), b, got)
		}
		attrCheck(h, b, "i", "")
	})
}

// TestDirectoryRemovedWhileAdoptedFileMovesOut: a directory tend created
// leaves the config while a file adopted in it moves out, which its
// on_remove allows. The file's old path is deleted first, and the directory
// then with everything in it.
func TestDirectoryRemovedWhileAdoptedFileMovesOut(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		scratch := h.scratch("move-out")
		dir, moved := scratch+"/own", scratch+"/moved"
		d := `
directory "d" {
  path = "` + dir + `"
}`
		h.apply(h.graph(d))
		h.sh("printf original > " + dir + "/g")
		if got := summary(h.apply(h.graph(d + `
file "g" {
  path    = "` + dir + `/g"
  content = "managed"
}`))); got != "file.g:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		g := h.graph(`
file "g" {
  path    = "` + moved + `"
  content = "managed"
  lifecycle {
    on_remove = "delete"
  }
}`)
		p := h.plan(g)
		if got := summary(p); got != "directory.d:delete file.g:replace" {
			t.Fatalf("got %s", got)
		}
		if _, err := h.target.Apply(context.Background(), g, p, nil); err != nil {
			t.Fatalf("apply: %v", err)
		}
		if h.exists(dir) {
			t.Fatalf("%s is still there", dir)
		}
		if got := h.sh("cat " + moved); got != "managed" {
			t.Fatalf("%s: %q", moved, got)
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("not converged: %s", summary(p))
		}
	})
}
