package e2e

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// mountApplyErr plans and applies g, and returns the apply's error.
func mountApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// mountApplyLogs is mountApplyErr, with what the apply logged, a line each.
func mountApplyLogs(h *host, g *graph.Graph) (string, error) {
	h.t.Helper()
	var logs strings.Builder
	_, err := h.target.Apply(context.Background(), g, h.plan(g), func(e engine.Event) {
		if e.Kind == "log" {
			logs.WriteString(e.Message + "\n")
		}
	})
	return logs.String(), err
}

// mountSaveFstab keeps a copy of /etc/fstab, put back after the test, as
// a fixture: the tests edit it by hand. Register it first, so its undo
// runs last.
func mountSaveFstab(h *host) {
	h.t.Helper()
	h.fixture("cp -a /etc/fstab /var/tmp/tend-fstab.orig 2>/dev/null || true",
		"if [ -e /var/tmp/tend-fstab.orig ]; then cat /var/tmp/tend-fstab.orig > /etc/fstab && rm -f /var/tmp/tend-fstab.orig; fi; systemctl daemon-reload")
}

// mountFstabSum is the SHA-256 of /etc/fstab, or "none" without one.
func mountFstabSum(h *host) string {
	h.t.Helper()
	return h.sh("sha256sum /etc/fstab 2>/dev/null || echo none")
}

// mountHasLine reports whether /etc/fstab holds line, whole.
func mountHasLine(h *host, line string) bool {
	return h.root("grep -qFx -- "+quote(line)+" /etc/fstab").Run() == nil
}

// mountedAt lists "<fstype> <source>" for each mount at path, in the order
// /proc/self/mountinfo lists them: the last is on top.
func mountedAt(h *host, path string) []string {
	h.t.Helper()
	escaped := strings.ReplaceAll(path, " ", `\040`)
	out := h.sh("P=" + quote(escaped) + ` awk '$5 == ENVIRON["P"] { for (i = 7; i <= NF; i++) if ($i == "-") { print $(i+1), $(i+2); break } }' /proc/self/mountinfo`)
	return strings.Fields(strings.ReplaceAll(strings.TrimSpace(out), " ", "|"))
}

// mountImage makes an ext4 image of 64M at path, as a fixture, and
// returns its UUID. With loop, it is attached to a loop device, also
// returned, which udev has seen when it returns.
func mountImage(h *host, path string, loop bool) (uuid, dev string) {
	h.t.Helper()
	if h.root("command -v mkfs.ext4").Run() != nil {
		h.install("e2fsprogs")
	}
	h.fixture("truncate -s 64M "+path+" && mkfs.ext4 -q -F "+path,
		"losetup -j "+path+" | cut -d: -f1 | xargs -r -n1 losetup -d; rm -f "+path)
	uuid = strings.TrimSpace(h.sh("blkid -s UUID -o value " + path))
	if loop {
		dev = strings.TrimSpace(h.sh("losetup -f --show " + path))
		h.sh("udevadm settle")
	}
	return uuid, dev
}

// mountSwapCmd is a shell command that makes a swap file of size bytes
// at path that swapon takes: no-copy-on-write on Btrfs (chattr +C fails
// on other filesystems, which need none), fully allocated, formatted.
func mountSwapCmd(path string, size int) string {
	return fmt.Sprintf("touch %[1]s && chmod 600 %[1]s && { chattr +C %[1]s 2>/dev/null || true; } && fallocate -l %[2]d %[1]s && mkswap %[1]s >/dev/null", path, size)
}

// mountDrift checks that the plan of g shows one drift on attr, and an
// update of addr.
func mountDrift(t *testing.T, h *host, g *graph.Graph, addr, attr string) {
	t.Helper()
	p := h.plan(g)
	if len(p.Drift) != 1 || p.Drift[0].Address != addr || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != attr {
		t.Fatalf("drift: %+v", p.Drift)
	}
	if got := summary(p); got != addr+":update" {
		t.Fatalf("changes: %s", got)
	}
}

func TestMountFstabOnly(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		before := mountFstabSum(h)
		src := func(path, options string) string {
			return `
mount "x" {
  path       = "` + path + `"
  source     = "tmpfs"
  fstype     = "tmpfs"
  options    = [` + options + `]
  fstab_only = true
}`
		}
		cfg := func(path, options string) *graph.Graph { return h.graph(src(path, options)) }
		const line = "tmpfs /mnt/tend-fstab-only tmpfs noauto,size=8m 0 0"
		// The plan prints the line that each new entry adds to an fstab, and not
		// the whole of one that tend makes.
		out, err := h.tend(h.config(src("/mnt/tend-fstab-only", `"noauto", "size=8m"`)+`
swap_file "s" {
  path = "/tend-fstab-swapfile"
  size = "16M"
}`), "plan")
		for _, l := range []string{line, "/tend-fstab-swapfile none swap sw 0 0"} {
			if err != nil || strings.Contains(out, "\n        +"+l+"\n") != (before != "none\n") {
				t.Fatalf("tend plan prints %q? fstab before: %s; %v\n%s", l, before, err, out)
			}
		}
		g := cfg("/mnt/tend-fstab-only", `"noauto", "size=8m"`)
		p := h.apply(g)
		if got := summary(p); got != "mount.x:create" {
			t.Fatalf("got %s", got)
		}
		if d := p.Changes[0].TextDiff; !strings.Contains(d, "\n+"+line+"\n") {
			t.Fatalf("text diff: %q", d)
		}
		if !mountHasLine(h, line) || h.exists("/mnt/tend-fstab-only") {
			t.Fatalf("fstab: %s; mount point made: %v", h.sh("cat /etc/fstab"), h.exists("/mnt/tend-fstab-only"))
		}
		if before == "none\n" {
			// EL containers have no fstab: tend made one, root's, 0644.
			if got := h.sh("stat -c '%a %U %G' /etc/fstab"); got != "644 root root\n" {
				t.Fatalf("new fstab: %s", got)
			}
		}

		// Options edited by hand, in place: drift, and the line is written
		// again. (sed -i would replace the file, which then is no longer
		// the one tend made, and stays at removal.)
		h.sh(`c=$(sed 's|^tmpfs /mnt/tend-fstab-only tmpfs noauto,size=8m|tmpfs\t/mnt/tend-fstab-only/ tmpfs size=9m|' /etc/fstab) && printf '%s\n' "$c" > /etc/fstab`)
		mountDrift(t, h, g, "mount.x", "fstab")
		h.apply(g)
		if !mountHasLine(h, line) || strings.Contains(h.sh("cat /etc/fstab"), "size=9m") {
			t.Fatalf("fstab: %s", h.sh("cat /etc/fstab"))
		}

		// Removing it deletes the line, and a file tend made.
		if got := summary(h.apply(h.graph(""))); got != "mount.x:delete" {
			t.Fatalf("got %s", got)
		}
		if got := mountFstabSum(h); got != before {
			t.Fatalf("fstab %s, want %s: %s", got, before, h.sh("cat /etc/fstab 2>&1 || true"))
		}

		// An entry with tabs, two spaces and a comment is the same entry:
		// adopted. Forgotten, tend's line stays; deleted, it goes.
		h.sh(`printf 'tmpfs\t/mnt/tend-x  tmpfs\tdefaults # c' >> /etc/fstab`)
		g = cfg("/mnt/tend-x", `"defaults"`)
		const theirs = "tmpfs /mnt/tend-x tmpfs defaults 0 0"
		p = h.apply(g)
		if got := summary(p); got != "mount.x:create(adopt)" || len(p.Changes[0].Diff) != 0 {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		h.undecided(h.graph(""), "mount.x")
		h.apply(h.graph(removed("mount.x", "forget")))
		if !mountHasLine(h, theirs) {
			t.Fatalf("forgotten: %s", h.sh("cat /etc/fstab"))
		}
		h.apply(g)
		h.apply(h.graph(removed("mount.x", "delete")))
		if got := h.sh("cat /etc/fstab"); strings.Contains(got, "tend-x") {
			t.Fatalf("deleted: %s", got)
		}
	})
}

func TestMountLifecycle(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		before := mountFstabSum(h)
		// pyinfra's input that needs quoting; noauto is Ansible's boot: false.
		const path = "/mnt/tend dir;x"
		cfg := func(options string) *graph.Graph {
			return h.graph(`
mount "t" {
  path    = "` + path + `"
  source  = "tmpfs"
  fstype  = "tmpfs"
  options = [` + options + `]
}`)
		}
		g := cfg(`"noauto", "size=16m"`)
		if got := summary(h.apply(g)); got != "mount.t:create" {
			t.Fatalf("got %s", got)
		}
		if got := mountedAt(h, path); len(got) != 1 || got[0] != "tmpfs|tmpfs" {
			t.Fatalf("mounted: %q", got)
		}
		if !mountHasLine(h, `tmpfs /mnt/tend\040dir;x tmpfs noauto,size=16m 0 0`) {
			t.Fatalf("fstab: %s", h.sh("cat /etc/fstab"))
		}
		if got := h.sh("findmnt -n -o OPTIONS --mountpoint " + quote(path)); !strings.Contains(got, "size=16384k") {
			t.Fatalf("options: %s", got)
		}

		// New options remount: what is in the filesystem stays.
		h.sh("echo kept > " + quote(path+"/f"))
		g = cfg(`"size=32m", "noexec"`)
		if got := summary(h.apply(g)); got != "mount.t:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("findmnt -n -o OPTIONS --mountpoint " + quote(path)); !strings.Contains(got, "size=32768k") || !strings.Contains(got, "noexec") {
			t.Fatalf("options: %s", got)
		}
		if got := h.sh("cat " + quote(path+"/f")); got != "kept\n" {
			t.Fatalf("file: %q", got)
		}

		// Unmounted by hand: drift on mounted, and mounted again.
		h.sh("umount " + quote(path))
		mountDrift(t, h, g, "mount.t", "mounted")
		h.apply(g)
		if got := mountedAt(h, path); len(got) != 1 || got[0] != "tmpfs|tmpfs" {
			t.Fatalf("mounted: %q", got)
		}

		// Another filesystem mounted over it by hand: unmounted, and what was
		// under it is there again, with its files.
		h.sh("echo kept > " + quote(path+"/f") + " && mount -t ramfs ramfs " + quote(path))
		mountDrift(t, h, g, "mount.t", "mounted")
		h.apply(g)
		if got := mountedAt(h, path); len(got) != 1 || got[0] != "tmpfs|tmpfs" {
			t.Fatalf("mounted: %q", got)
		}
		if got := h.sh("cat " + quote(path+"/f")); got != "kept\n" {
			t.Fatalf("file: %q", got)
		}

		// Removing it unmounts it, deletes the line and the mount point.
		if got := summary(h.apply(h.graph(""))); got != "mount.t:delete" {
			t.Fatalf("got %s", got)
		}
		if got := mountedAt(h, path); len(got) != 0 || h.exists(quote(path)) || mountFstabSum(h) != before {
			t.Fatalf("left: %q, %v, %s", got, h.exists(quote(path)), h.sh("cat /etc/fstab"))
		}
	})
}

func TestMountBind(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		h.fixture("mkdir -p /var/tmp/tend-bind-src && echo a > /var/tmp/tend-bind-src/a", "rm -rf /var/tmp/tend-bind-src")
		cfg := func(options string) *graph.Graph {
			return h.graph(`
mount "b" {
  path    = "/mnt/tend-bind"
  source  = "/var/tmp/tend-bind-src"
  fstype  = "none"
  options = [` + options + `]
}`)
		}
		rootRW := func() {
			t.Helper()
			if got := h.sh("findmnt -n -o OPTIONS /"); !strings.HasPrefix(got, "rw") {
				t.Fatalf("the root filesystem went read-only: %s", got)
			}
		}
		if got := summary(h.apply(cfg(`"bind", "ro"`))); got != "mount.b:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat /mnt/tend-bind/a"); got != "a\n" {
			t.Fatalf("bind: %q", got)
		}
		// Only the bind is read-only.
		if h.root("touch /mnt/tend-bind/x").Run() == nil {
			t.Fatal("the bind is writable")
		}
		h.sh("touch /var/tmp/tend-bind-src/y")
		rootRW()

		if got := summary(h.apply(cfg(`"bind"`))); got != "mount.b:update" {
			t.Fatalf("got %s", got)
		}
		h.sh("touch /mnt/tend-bind/x")
		rootRW()

		h.apply(h.graph(""))
		if got := mountedAt(h, "/mnt/tend-bind"); len(got) != 0 || h.exists("/mnt/tend-bind") {
			t.Fatalf("left: %q", got)
		}
		if got := h.sh("ls /var/tmp/tend-bind-src"); got != "a\nx\ny\n" {
			t.Fatalf("source: %q", got)
		}
	})
}

// TestMountAdopted: a filesystem mounted by hand is taken over. Forgotten, it
// stays as tend left it; deleted, it is unmounted and its line goes, but not
// the mount point, which tend did not make.
func TestMountAdopted(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		uuid, dev := mountImage(h, "/var/tmp/tend-adopt.img", true)
		h.fixture("mkdir -p /mnt/tend-adopt && echo 'UUID="+uuid+" /mnt/tend-adopt ext4 defaults 0 0' >> /etc/fstab && systemctl daemon-reload && mount /mnt/tend-adopt",
			"umount /mnt/tend-adopt 2>/dev/null; rmdir /mnt/tend-adopt")
		g := h.graph(`
mount "a" {
  path    = "/mnt/tend-adopt"
  source  = "UUID=` + uuid + `"
  fstype  = "ext4"
  options = ["noatime"]
  passno  = 2
}`)
		p := h.apply(g)
		if got := summary(p); got != "mount.a:create(adopt)" || len(p.Changes[0].Diff) != 1 || p.Changes[0].Diff[0].Attr != "fstab" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		converged := func() {
			t.Helper()
			if !mountHasLine(h, "UUID="+uuid+" /mnt/tend-adopt ext4 noatime 0 2") {
				t.Fatalf("fstab: %s", h.sh("cat /etc/fstab"))
			}
			if got := h.sh("findmnt -n -o SOURCE,OPTIONS --mountpoint /mnt/tend-adopt"); !strings.HasPrefix(got, dev+" ") || !strings.Contains(got, "noatime") {
				t.Fatalf("mounted: %s", got)
			}
		}
		converged()

		h.undecided(h.graph(""), "mount.a")
		h.apply(h.graph(removed("mount.a", "forget")))
		converged()

		h.apply(g)
		remove := h.graph(removed("mount.a", "delete"))
		// In use: nothing changes.
		h.sh("systemd-run --quiet --unit=tend-busy --property=WorkingDirectory=/mnt/tend-adopt /usr/bin/sleep 600")
		h.fixture("true", "systemctl stop tend-busy 2>/dev/null; true")
		if err := mountApplyErr(h, remove); err == nil || !strings.Contains(err.Error(), "busy") {
			t.Fatalf("apply: %v", err)
		}
		converged()
		h.sh("systemctl stop tend-busy")
		h.apply(remove)
		if got := mountedAt(h, "/mnt/tend-adopt"); len(got) != 0 || strings.Contains(h.sh("cat /etc/fstab"), "tend-adopt") || !h.exists("/mnt/tend-adopt") {
			t.Fatalf("left: %q %s", got, h.sh("cat /etc/fstab"))
		}
	})
}

func TestMountSourceChange(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		a, devA := mountImage(h, "/var/tmp/tend-src-a.img", true)
		b, devB := mountImage(h, "/var/tmp/tend-src-b.img", true)
		cfg := func(source string) *graph.Graph {
			return h.graph(`
mount "s" {
  path   = "/mnt/tend-src"
  source = "` + source + `"
  fstype = "ext4"
}`)
		}
		h.apply(cfg("UUID=" + a))
		if got := mountedAt(h, "/mnt/tend-src"); len(got) != 1 || got[0] != "ext4|"+devA {
			t.Fatalf("mounted: %q", got)
		}
		p := h.apply(cfg("UUID=" + b))
		if got := summary(p); got != "mount.s:update" {
			t.Fatalf("got %s", got)
		}
		// systemd read the new entry first: its unit for the old device
		// does not take the new mount down.
		time.Sleep(2 * time.Second)
		if got := mountedAt(h, "/mnt/tend-src"); len(got) != 1 || got[0] != "ext4|"+devB {
			t.Fatalf("mounted: %q", got)
		}
		if p := h.plan(cfg("UUID=" + b)); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}

		// The same device by its label, with a space, which /etc/fstab
		// escapes: tend finds it mounted already.
		h.sh("e2label " + devB + " 'tend b' && udevadm settle")
		h.apply(cfg("LABEL=tend b"))
		if got := mountedAt(h, "/mnt/tend-src"); len(got) != 1 || got[0] != "ext4|"+devB || !mountHasLine(h, `LABEL=tend\040b /mnt/tend-src ext4 defaults 0 0`) {
			t.Fatalf("mounted by label: %q, %s", got, h.sh("cat /etc/fstab"))
		}
		h.apply(h.graph(""))
		if got := mountedAt(h, "/mnt/tend-src"); len(got) != 0 || h.exists("/mnt/tend-src") {
			t.Fatalf("left: %q", got)
		}
	})
}

func TestMountImageFile(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		const img = "/var/tmp/tend-image.img"
		mountImage(h, img, false)
		h.apply(h.graph(`
mount "i" {
  path    = "/mnt/tend-image"
  source  = "` + img + `"
  fstype  = "ext4"
  options = ["loop"]
}`))
		got := mountedAt(h, "/mnt/tend-image")
		if len(got) != 1 || !strings.HasPrefix(got[0], "ext4|/dev/loop") {
			t.Fatalf("mounted: %q", got)
		}
		if loops := h.sh("losetup -j " + img); !strings.HasPrefix(loops, strings.TrimPrefix(got[0], "ext4|")+":") {
			t.Fatalf("loop devices: %s", loops)
		}
		h.apply(h.graph(""))
		if got := mountedAt(h, "/mnt/tend-image"); len(got) != 0 || h.exists("/mnt/tend-image") {
			t.Fatalf("left: %q", got)
		}
		if loops := h.sh("losetup -j " + img); loops != "" {
			t.Fatalf("loop device left: %s", loops)
		}
	})
}

// TestMountSourceDeleted: removal unmounts a source deleted by hand, also one
// made again since. A filesystem mounted by hand in its place stays.
func TestMountSourceDeleted(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		const dir, img = "/var/tmp/tend-deleted", "/var/tmp/tend-deleted.img"
		h.fixture("true", "umount /mnt/tend-deleted /mnt/tend-deleted-img 2>/dev/null; rmdir /mnt/tend-deleted /mnt/tend-deleted-img 2>/dev/null; rm -rf "+dir+" "+img)
		g := h.graph(`
mount "dir" {
  path    = "/mnt/tend-deleted"
  source  = "` + dir + `"
  fstype  = "none"
  options = ["bind"]
}

mount "img" {
  path    = "/mnt/tend-deleted-img"
  source  = "` + img + `"
  fstype  = "ext4"
  options = ["loop"]
}`)
		for _, after := range []string{"", " && mkdir " + dir + " && truncate -s 1M " + img} {
			h.sh("rm -rf " + dir + " " + img + " && mkdir " + dir)
			mountImage(h, img, false)
			h.apply(g)
			h.sh("rm -r " + dir + " " + img + after)
			h.apply(h.graph(""))
			for _, path := range []string{"/mnt/tend-deleted", "/mnt/tend-deleted-img"} {
				if got := mountedAt(h, path); len(got) != 0 || h.exists(path) {
					t.Fatalf("%s left: %q", path, got)
				}
			}
		}

		h.sh("rm -rf " + dir + " " + img + " && mkdir " + dir)
		mountImage(h, img, false)
		h.apply(g)
		h.sh("umount /mnt/tend-deleted && mount -t tmpfs tmpfs /mnt/tend-deleted")
		h.apply(h.graph(""))
		if got := mountedAt(h, "/mnt/tend-deleted"); len(got) != 1 || got[0] != "tmpfs|tmpfs" {
			t.Fatalf("mounted by hand: %q", got)
		}
		if strings.Contains(h.sh("cat /etc/fstab"), "tend-deleted") {
			t.Fatalf("fstab: %s", h.sh("cat /etc/fstab"))
		}
	})
}

// TestMountMoved: a new mount point replaces the old one, whose mount, line
// and directory go; an adopted one needs a decision first.
func TestMountMoved(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		cfg := func(path, onRemove string) *graph.Graph {
			lifecycle := ""
			if onRemove != "" {
				lifecycle = "  lifecycle {\n    on_remove = \"" + onRemove + "\"\n  }\n"
			}
			return h.graph("mount \"m\" {\n  path    = \"" + path + "\"\n  source  = \"tmpfs\"\n  fstype  = \"tmpfs\"\n  options = [\"size=8m\"]\n" + lifecycle + "}\n")
		}
		there := func(path string, want bool) {
			t.Helper()
			if got := mountedAt(h, path); (len(got) == 1) != want || mountHasLine(h, "tmpfs "+path+" tmpfs size=8m 0 0") != want {
				t.Fatalf("%s: mounted %q, %s", path, got, h.sh("cat /etc/fstab"))
			}
		}
		h.apply(cfg("/mnt/tend-old", ""))
		if got := summary(h.apply(cfg("/mnt/tend-new", ""))); got != "mount.m:replace" {
			t.Fatalf("got %s", got)
		}
		there("/mnt/tend-old", false)
		there("/mnt/tend-new", true)
		if h.exists("/mnt/tend-old") {
			t.Fatal("mount point left behind")
		}
		h.apply(h.graph(""))

		h.fixture("mkdir -p /mnt/tend-old && echo 'tmpfs /mnt/tend-old tmpfs size=8m 0 0' >> /etc/fstab && systemctl daemon-reload && mount /mnt/tend-old",
			"umount /mnt/tend-old 2>/dev/null; rmdir /mnt/tend-old")
		h.apply(cfg("/mnt/tend-old", ""))
		h.undecided(cfg("/mnt/tend-new", ""), "mount.m")
		h.apply(cfg("/mnt/tend-new", "forget"))
		there("/mnt/tend-old", true)
		there("/mnt/tend-new", true)
		h.apply(h.graph(""))
		there("/mnt/tend-new", true) // forgotten too

		h.apply(cfg("/mnt/tend-old", ""))
		h.apply(cfg("/mnt/tend-new", "delete"))
		there("/mnt/tend-old", false)
		there("/mnt/tend-new", true)
		h.apply(h.graph(""))
		there("/mnt/tend-new", false)
	})
}

func TestMountAutomount(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		g := h.graph(`
mount "auto" {
  path    = "/mnt/tend-auto"
  source  = "tmpfs"
  fstype  = "tmpfs"
  options = ["x-systemd.automount", "size=8m"]
}`)
		h.apply(g)
		if got := mountedAt(h, "/mnt/tend-auto"); len(got) != 1 || !strings.HasPrefix(got[0], "autofs|") {
			t.Fatalf("mounted: %q", got)
		}
		h.sh("ls /mnt/tend-auto")
		if got := mountedAt(h, "/mnt/tend-auto"); len(got) != 2 || got[1] != "tmpfs|tmpfs" {
			t.Fatalf("mounted after access: %q", got)
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}
		// In use: stopping the automount would detach it all the same.
		h.sh("systemd-run --quiet --unit=tend-auto-busy --property=WorkingDirectory=/mnt/tend-auto /usr/bin/sleep 600")
		h.fixture("true", "systemctl stop tend-auto-busy 2>/dev/null; true")
		if err := mountApplyErr(h, h.graph("")); err == nil || !strings.Contains(err.Error(), "busy") {
			t.Fatalf("apply: %v", err)
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("the failed removal changed something: %+v", p)
		}
		h.sh("systemctl stop tend-auto-busy")
		h.apply(h.graph(""))
		if got := mountedAt(h, "/mnt/tend-auto"); len(got) != 0 || h.exists("/mnt/tend-auto") {
			t.Fatalf("left: %q", got)
		}
	})
}

// mountNFSExport exports dir, holding a file f, to 127.0.0.1 over NFS
// as fixtures, through /etc/exports.d/<name>.exports, and starts the NFS
// server unless it runs.
func mountNFSExport(h *host, dir, name string) {
	h.t.Helper()
	if h.family == "debian" {
		h.install("nfs-kernel-server")
	} else {
		h.install("nfs-utils")
	}
	h.fixture("mkdir -p "+dir+" && echo nfs > "+dir+"/f", "rm -rf "+dir)
	h.fixture("mkdir -p /etc/exports.d && echo '"+dir+" 127.0.0.1(rw,sync,no_subtree_check,no_root_squash)' > /etc/exports.d/"+name+".exports && exportfs -ra",
		"rm -f /etc/exports.d/"+name+".exports; exportfs -ra")
	// After the export: on a fresh Fedora 45 install, rpc.mountd exits at
	// once when /var/lib/nfs/etab is missing, which exportfs makes, and
	// every mount then hangs.
	h.fixture("systemctl is-active -q nfs-server || { systemctl start nfs-server && touch /var/tmp/"+name+"-started; }",
		"if [ -e /var/tmp/"+name+"-started ]; then systemctl stop nfs-server; rm -f /var/tmp/"+name+"-started; fi")
}

func TestMountNFS(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		mountNFSExport(h, "/srv/tend-export", "tend")
		// The kernel shows nfs4: fstype is not compared. NFSv4 lists the
		// export path rebuilt from its directories, without the slash
		// fstabs often end it with: the plan after the apply is empty
		// all the same (h.apply), and removal unmounts it.
		h.apply(h.graph(`
mount "nfs" {
  path    = "/mnt/tend-nfs"
  source  = "127.0.0.1:/srv/tend-export"
  fstype  = "nfs"
  options = ["_netdev"]
}
mount "slash" {
  path    = "/mnt/tend-nfs-slash"
  source  = "127.0.0.1:/srv/tend-export/"
  fstype  = "nfs"
  options = ["_netdev"]
}`))
		for _, p := range []string{"/mnt/tend-nfs", "/mnt/tend-nfs-slash"} {
			if got := mountedAt(h, p); len(got) != 1 || !strings.HasPrefix(got[0], "nfs") || !strings.HasSuffix(got[0], "|127.0.0.1:/srv/tend-export") {
				t.Fatalf("mounted at %s: %q", p, got)
			}
			if got := h.sh("cat " + p + "/f"); got != "nfs\n" {
				t.Fatalf("file: %q", got)
			}
		}
		h.apply(h.graph(""))
		for _, p := range []string{"/mnt/tend-nfs", "/mnt/tend-nfs-slash"} {
			if got := mountedAt(h, p); len(got) != 0 || h.exists(p) {
				t.Fatalf("left at %s: %q", p, got)
			}
		}
	})
}

// TestMountNFSServerDown: a plan reads what is mounted from
// /proc/self/mountinfo alone. A stat of a hard NFS mount whose server does
// not answer waits for the server: one unreachable NAS would hang every
// plan on the host.
func TestMountNFSServerDown(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		mountNFSExport(h, "/srv/tend-down", "tend-down")
		// Undone before the export's undo stops the server: never leave a
		// hard NFS mount behind.
		h.fixture("true", "systemctl start nfs-server; umount -f -l /mnt/tend-down 2>/dev/null; rmdir /mnt/tend-down 2>/dev/null; true")
		// actimeo=1: a stat goes to the server after a second, not 60.
		g := h.graph(`
mount "nfs" {
  path    = "/mnt/tend-down"
  source  = "127.0.0.1:/srv/tend-down"
  fstype  = "nfs"
  options = ["_netdev", "actimeo=1"]
}`)
		h.apply(g)
		h.sh("systemctl stop nfs-server && sleep 3")
		// Whatever happens below, the server comes back, and with it a
		// plan stuck on the host, which holds tend's lock.
		h.fixture("systemd-run --unit=tend-nfs-back --on-active=120 systemctl start nfs-server",
			"systemctl stop tend-nfs-back.timer 2>/dev/null; true")
		if out, _ := h.try("timeout -k 5 10 stat /mnt/tend-down >/dev/null 2>&1; echo $?"); strings.TrimSpace(out) != "124" {
			t.Fatalf("a stat of the mount point does not wait for the server (exit %s): the test shows nothing", strings.TrimSpace(out))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		start := time.Now()
		p, err := h.target.Plan(ctx, g)
		took := time.Since(start)
		cancel()
		h.sh("systemctl start nfs-server")
		if err != nil || !p.Empty() || p.HasDrift() {
			for i := 0; i < 20; i++ { // until the stuck plan ends
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				_, perr := h.target.Plan(ctx, g)
				cancel()
				if perr == nil {
					break
				}
				time.Sleep(10 * time.Second)
			}
			t.Fatalf("plan with the NFS server down: %v after %s, %+v", err, took.Round(time.Second), p)
		}
		h.apply(h.graph(""))
		if got := mountedAt(h, "/mnt/tend-down"); len(got) != 0 || h.exists("/mnt/tend-down") {
			t.Fatalf("left: %q", got)
		}
	})
}

// TestMountNFSRemovedServerDown: removing an NFS mount whose server is gone
// ends within a minute. umount takes the share out of the mounts at once,
// and then waits minutes for the server.
func TestMountNFSRemovedServerDown(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		mountNFSExport(h, "/srv/tend-gone", "tend-gone")
		h.fixture("true", "systemctl start nfs-server; umount -f -l /mnt/tend-gone 2>/dev/null; rmdir /mnt/tend-gone 2>/dev/null; true")
		h.apply(h.graph(`
mount "nfs" {
  path    = "/mnt/tend-gone"
  source  = "127.0.0.1:/srv/tend-gone"
  fstype  = "nfs"
  options = ["_netdev", "hard"]
}`))
		h.sh("systemctl stop nfs-server && sleep 3")
		start := time.Now()
		done := make(chan struct{})
		var logs string
		var err error
		go func() {
			defer close(done)
			logs, err = mountApplyLogs(h, h.graph(""))
		}()
		select {
		case <-done:
		case <-time.After(75 * time.Second):
			ps := h.sh("ps -eo pid,ppid,pgid,stat,wchan:32,etime,args | grep '[u]mount'")
			h.sh("systemctl start nfs-server")
			<-done
			t.Fatalf("the removal still waits after 75 seconds: %s", ps)
		}
		took := time.Since(start).Round(time.Second)
		if want := "the server of 127.0.0.1:/srv/tend-gone did not answer"; err != nil || !strings.Contains(logs, want) {
			t.Fatalf("removal: %v after %s, logged %q, want %q", err, took, logs, want)
		}
		if got := mountedAt(h, "/mnt/tend-gone"); len(got) != 0 || h.exists("/mnt/tend-gone") || strings.Contains(h.sh("cat /etc/fstab"), "tend-gone") {
			t.Fatalf("left: %q", got)
		}
		// Nothing of the removal goes on, and tend's lock is free.
		if out, _ := h.root("pgrep -a umount").Output(); len(out) != 0 {
			t.Fatalf("still running: %s", out)
		}
		if p := h.plan(h.graph("")); !p.Empty() {
			t.Fatalf("plan: %+v", p)
		}
	})
}

// mountApplySystemdUp applies g, which unmounts the share at path whose
// server is gone, and returns the apply's error. It fails the test when
// systemd stops answering meanwhile.
func mountApplySystemdUp(h *host, g *graph.Graph, path string) error {
	h.t.Helper()
	p := h.plan(g)
	done := make(chan error, 1)
	go func() {
		_, err := h.target.Apply(context.Background(), g, p, nil)
		done <- err
	}()
	for start := time.Now(); ; {
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			if out, _ := h.root("timeout 20 systemctl show -p Version >/dev/null; echo $?").Output(); strings.TrimSpace(string(out)) != "0" || time.Since(start) > 2*time.Minute {
				h.root("umount -f " + path).Run()
				h.root("systemctl start nfs-server").Run()
				<-done
				h.t.Fatalf("%s into the apply: systemctl show exits %q", time.Since(start).Round(time.Second), out)
			}
		}
	}
}

// TestMountNFSAutomountDroppedServerDown: dropping x-systemd.automount while
// the server of the share it mounted is gone does not leave the unmount to
// systemd, whose every unit would wait with it. The entry cannot be mounted
// without its server, so the apply fails and puts the automount back.
func TestMountNFSAutomountDroppedServerDown(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		mountNFSExport(h, "/srv/tend-gone-auto", "tend-gone-auto")
		h.fixture("true", `systemctl start nfs-server; systemctl stop "$(systemd-escape --path --suffix=automount /mnt/tend-gone-auto)" 2>/dev/null; umount -f -l /mnt/tend-gone-auto 2>/dev/null; rmdir /mnt/tend-gone-auto 2>/dev/null; true`)
		cfg := func(auto string) *graph.Graph {
			return h.graph(`
mount "nfs" {
  path    = "/mnt/tend-gone-auto"
  source  = "127.0.0.1:/srv/tend-gone-auto"
  fstype  = "nfs"
  options = ["_netdev", "retry=0"` + auto + `]
}`)
		}
		h.apply(cfg(`, "x-systemd.automount"`))
		h.sh("cat /mnt/tend-gone-auto/f")
		withLine := mountFstabSum(h)
		// Set off before the server goes: systemd may answer no more.
		h.fixture("systemd-run --quiet --unit=tend-gone-back --on-active=300 systemctl start nfs-server", "systemctl stop tend-gone-back.timer 2>/dev/null; true")
		h.sh("systemctl stop nfs-server && sleep 3")
		g := cfg("")
		err := mountApplySystemdUp(h, g, "/mnt/tend-gone-auto")
		if err == nil || !strings.Contains(err.Error(), "mount") {
			t.Fatalf("apply: %v", err)
		}
		if got := mountedAt(h, "/mnt/tend-gone-auto"); len(got) != 1 || !strings.HasPrefix(got[0], "autofs|") || mountFstabSum(h) != withLine {
			t.Fatalf("not put back: %q, %s", got, h.sh("cat /etc/fstab"))
		}
		h.sh("systemctl start nfs-server")
		h.apply(g)
		if got := mountedAt(h, "/mnt/tend-gone-auto"); len(got) != 1 || !strings.HasPrefix(got[0], "nfs") {
			t.Fatalf("mounted: %q", got)
		}
		h.apply(h.graph(""))
	})
}

// TestMountNFSMovedOffServerDown: the server is gone, so the config takes
// another source, and drops x-systemd.automount with it. The share that the
// automount mounted is not the new source's, and is not left to systemd
// either.
func TestMountNFSMovedOffServerDown(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		mountNFSExport(h, "/srv/tend-moved", "tend-moved")
		h.fixture("mkdir -p /srv/tend-local && echo local > /srv/tend-local/f", "rm -rf /srv/tend-local")
		h.fixture("true", `systemctl start nfs-server; systemctl stop "$(systemd-escape --path --suffix=automount /mnt/tend-moved)" 2>/dev/null; umount -f -l /mnt/tend-moved 2>/dev/null; rmdir /mnt/tend-moved 2>/dev/null; true`)
		h.apply(h.graph(`
mount "data" {
  path    = "/mnt/tend-moved"
  source  = "127.0.0.1:/srv/tend-moved"
  fstype  = "nfs"
  options = ["_netdev", "x-systemd.automount"]
}`))
		h.sh("cat /mnt/tend-moved/f")
		// Set off before the server goes: systemd may answer no more.
		h.fixture("systemd-run --quiet --unit=tend-moved-back --on-active=300 systemctl start nfs-server", "systemctl stop tend-moved-back.timer 2>/dev/null; true")
		h.sh("systemctl stop nfs-server && sleep 3")
		g := h.graph(`
mount "data" {
  path    = "/mnt/tend-moved"
  source  = "/srv/tend-local"
  fstype  = "none"
  options = ["bind"]
}`)
		if err := mountApplySystemdUp(h, g, "/mnt/tend-moved"); err != nil {
			t.Fatal(err)
		}
		if got := mountedAt(h, "/mnt/tend-moved"); len(got) != 1 || h.sh("cat /mnt/tend-moved/f") != "local\n" {
			t.Fatalf("mounted: %q", got)
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}
		h.sh("systemctl start nfs-server")
		h.apply(h.graph(""))
	})
}

// TestMountNFSSymlinkInExport: an NFSv4 client follows a symlink inside the
// export, and the kernel lists where it leads. tend cannot tell that share
// from another, so the apply fails, says what to write, and leaves nothing;
// with that source it settles.
func TestMountNFSSymlinkInExport(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		mountNFSExport(h, "/srv/tend-links", "tend-links")
		h.fixture("mkdir -p /srv/tend-links/real && echo real > /srv/tend-links/real/f && ln -s real /srv/tend-links/rel && ln -s /srv/tend-links/real /srv/tend-links/abs", "true")
		for _, p := range []string{"/mnt/tend-link", "/mnt/tend-autolink"} {
			h.fixture("true", `systemctl stop "$(systemd-escape --path --suffix=automount `+p+`)" 2>/dev/null; umount -l `+p+` 2>/dev/null; rmdir `+p+` 2>/dev/null; true`)
		}
		before := mountFstabSum(h)
		cfg := func(dir string) *graph.Graph {
			return h.graph(`
mount "media" {
  path    = "/mnt/tend-link"
  source  = "127.0.0.1:/srv/tend-links/` + dir + `"
  fstype  = "nfs"
  options = ["_netdev"]
}`)
		}
		const want = `write source = "127.0.0.1:/srv/tend-links/real"`
		for _, link := range []string{"rel", "abs"} {
			if err := mountApplyErr(h, cfg(link)); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: apply: %v, want %q", link, err, want)
			}
			if got := mountedAt(h, "/mnt/tend-link"); len(got) != 0 || h.exists("/mnt/tend-link") || mountFstabSum(h) != before {
				t.Fatalf("%s left: %q, %s", link, got, h.sh("cat /etc/fstab"))
			}
		}
		h.apply(cfg("real"))
		// Changed to the link, the share stays as it was.
		withLine := mountFstabSum(h)
		if err := mountApplyErr(h, cfg("rel")); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("changed: apply: %v, want %q", err, want)
		}
		if h.sh("cat /mnt/tend-link/f") != "real\n" || mountFstabSum(h) != withLine {
			t.Fatalf("changed: %q, %s", mountedAt(h, "/mnt/tend-link"), h.sh("cat /etc/fstab"))
		}
		if p := h.plan(cfg("real")); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan after the failed change: %+v", p)
		}
		h.apply(h.graph(""))

		// An automount mounts the share only when it is used: the apply
		// after that says so, and does not unmount it.
		auto := h.graph(`
mount "auto" {
  path    = "/mnt/tend-autolink"
  source  = "127.0.0.1:/srv/tend-links/rel"
  fstype  = "nfs"
  options = ["_netdev", "x-systemd.automount"]
}`)
		h.apply(auto)
		h.sh("cat /mnt/tend-autolink/f")
		if err := mountApplyErr(h, auto); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("automount: apply: %v, want %q", err, want)
		}
		if got := mountedAt(h, "/mnt/tend-autolink"); len(got) != 2 {
			t.Fatalf("automount: %q", got)
		}
		h.apply(h.graph(""))
		for _, p := range []string{"/mnt/tend-link", "/mnt/tend-autolink"} {
			if got := mountedAt(h, p); len(got) != 0 || h.exists(p) {
				t.Fatalf("left at %s: %q", p, got)
			}
		}
	})
}

// TestMountNFSOverAutomount: another share over the automount of the entry,
// which an earlier entry left there or a person mounted, is unmounted, and is
// not taken for the entry's own under another name.
func TestMountNFSOverAutomount(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		mountNFSExport(h, "/srv/tend-over-a", "tend-over-a")
		mountNFSExport(h, "/srv/tend-over-b", "tend-over-b")
		h.sh("echo b > /srv/tend-over-b/f")
		h.fixture("true", `systemctl stop "$(systemd-escape --path --suffix=automount /mnt/tend-over)" 2>/dev/null; umount -l /mnt/tend-over 2>/dev/null; rmdir /mnt/tend-over 2>/dev/null; true`)
		cfg := func(dir string) *graph.Graph {
			return h.graph(`
mount "nfs" {
  path    = "/mnt/tend-over"
  source  = "127.0.0.1:/srv/tend-over-` + dir + `"
  fstype  = "nfs"
  options = ["_netdev", "x-systemd.automount"]
}`)
		}
		settled := func(when string) {
			t.Helper()
			if got := mountedAt(h, "/mnt/tend-over"); len(got) != 1 || !strings.HasPrefix(got[0], "autofs|") {
				t.Fatalf("%s: mounted %q, want the automount alone", when, got)
			}
			if f := h.sh("cat /mnt/tend-over/f"); f != "b\n" {
				t.Fatalf("%s: the automount mounts %q", when, f)
			}
			if out := h.sh("ls -d /tmp/tend-mount-* 2>/dev/null; true"); out != "" {
				t.Fatalf("%s: left %s", when, out)
			}
		}
		// The entry is moved to b by hand while a is still mounted.
		h.apply(cfg("a"))
		h.sh("cat /mnt/tend-over/f && sed -i s,/srv/tend-over-a,/srv/tend-over-b, /etc/fstab && systemctl daemon-reload")
		h.apply(cfg("b"))
		settled("entry moved by hand")
		// a is mounted by hand over the automount of b.
		h.sh("umount /mnt/tend-over && mount -t nfs 127.0.0.1:/srv/tend-over-a /mnt/tend-over")
		if got := mountedAt(h, "/mnt/tend-over"); len(got) != 2 || !strings.HasSuffix(got[1], "/srv/tend-over-a") {
			t.Fatalf("by hand: mounted %q", got)
		}
		h.apply(cfg("b"))
		settled("mounted by hand")
		h.apply(h.graph(""))
	})
}

// TestMountFailureRollsBack: a mount that fails leaves nothing behind,
// not even the fstab line that could stop the next boot (Ansible #59183).
// Containers cannot mount, so it runs there too.
func TestMountFailureRollsBack(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		before := mountFstabSum(h)
		g := h.graph(`
mount "bad" {
  path   = "/mnt/tend-fail/deep"
  source = "UUID=00000000-0000-0000-0000-000000000000"
  fstype = "ext4"
}`)
		err := mountApplyErr(h, g)
		if err == nil || h.shared && !strings.Contains(err.Error(), "UUID=00000000-0000-0000-0000-000000000000") {
			t.Fatalf("apply: %v", err)
		}
		if got := mountFstabSum(h); got != before || h.exists("/mnt/tend-fail") {
			t.Fatalf("left: fstab %s (was %s), mount point %v", got, before, h.exists("/mnt/tend-fail"))
		}
		if got := summary(h.plan(g)); got != "mount.bad:create" {
			t.Fatalf("got %s", got)
		}
	})
}

func TestMountInputs(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		for attrs, want := range map[string]string{
			`path = "mnt/x"` + "\nsource = \"tmpfs\"\nfstype = \"tmpfs\"":                                           `path "mnt/x" must be absolute`,
			`path = "/mnt/x/"` + "\nsource = \"tmpfs\"\nfstype = \"tmpfs\"":                                         `path "/mnt/x/" is not clean`,
			`path = "/mnt/x\ty"` + "\nsource = \"tmpfs\"\nfstype = \"tmpfs\"":                                       "control character",
			`path = "/mnt/x"` + "\nsource = \"#tmpfs\"\nfstype = \"tmpfs\"":                                         "starts with #",
			`path = "/mnt/x"` + "\nsource = \"\"\nfstype = \"tmpfs\"":                                               "source must not be empty",
			`path = "/mnt/x"` + "\nsource = \"srv/a\"\nfstype = \"none\"\noptions = [\"bind\"]":                     "source of a bind mount",
			`path = "/mnt/x"` + "\nsource = \"tmpfs\"\nfstype = \"tmp fs\"":                                         "must be a filesystem type",
			`path = "/mnt/x"` + "\nsource = \"/swapfile\"\nfstype = \"swap\"":                                       "use a swap_file resource",
			`path = "/mnt/x"` + "\nsource = \"tmpfs\"\nfstype = \"tmpfs\"\noptions = [\"\"]":                        "empty option",
			`path = "/mnt/x"` + "\nsource = \"tmpfs\"\nfstype = \"tmpfs\"\noptions = [\"size=1m noexec\"]":          "holds whitespace",
			`path = "/mnt/x"` + "\nsource = \"tmpfs\"\nfstype = \"tmpfs\"\noptions = [\"size=1m,noexec\"]":          "holds a comma",
			`path = "/mnt/x"` + "\nsource = \"tmpfs\"\nfstype = \"tmpfs\"\noptions = [\"remount\"]":                 "tend remounts when the entry changes",
			`path = "/mnt/x"` + "\nsource = \"//h/s\"\nfstype = \"cifs\"\noptions = [\"password=x\"]":               "use credentials=<file>",
			`path = "/mnt/x"` + "\nsource = \"//h/s\"\nfstype = \"cifs\"\noptions = [\"pass=x\"]":                   "holds a password",
			`path = "/mnt/x"` + "\nsource = \"//h/s\"\nfstype = \"cifs\"\noptions = [\"password2=x\"]":              "holds a password",
			`path = "/mnt/x"` + "\nsource = \"//h/s\"\nfstype = \"cifs\"\noptions = [\"username=bob%x\"]":           `option "username" holds a password`,
			`path = "/mnt/x"` + "\nsource = \"//h/s\"\nfstype = \"cifs\"\noptions = [\"user=bob%x\"]":               `option "user" holds a password`,
			`path = "/mnt/x"` + "\nsource = \"//h/s\"\nfstype = \"cifs\"\noptions = [\"username=WG/bob%x\"]":        "use credentials=<file>",
			`path = "/mnt/x"` + "\nsource = \"tmpfs\"\nfstype = \"tmpfs\"\npassno = 3":                              "passno 3 must be 0, 1 or 2",
			`path = "/mnt/x"` + "\nsource = \"tmpfs\"\nfstype = \"tmpfs\"\noptions = [\"context=\\\"a,b\"]":         "does not close",
			`path = "/mnt/x"` + "\nsource = \"tmpfs\"\nfstype = \"tmpfs\"\noptions = [\"#x\"]":                      "starts with #",
			`path = "/mnt/x"` + "\nsource = \"/srv/a/\"\nfstype = \"none\"\noptions = [\"rbind\"]":                  "is not clean",
			`path = "/mnt/x"` + "\nsource = \"tmpfs\"\nfstype = \"tmpfs\"\noptions = [\"context=\\\"a\\\"\", \"\"]": "empty option",
		} {
			if err := fileBlockLoadErr(h, "mount \"bad\" {\n"+attrs+"\n}\n"); !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %q", attrs, err, want)
			}
		}
		for attrs, want := range map[string]string{
			`path = "swapfile"` + "\nsize = \"1G\"":                 "must be absolute",
			`path = "/"` + "\nsize = \"1G\"":                        "root directory",
			`path = "/swap file"` + "\nsize = \"1G\"":               "holds whitespace, a backslash or a control character",
			`path = "/swap\\\\file"` + "\nsize = \"1G\"":            "a backslash",
			`path = "/swapfile"` + "\nsize = \"1G\"\nabsent = true": "absent excludes size",
			`path = "/swapfile"`:                                    "size is required unless absent is set",
			`path = "/swapfile"` + "\nsize = \"512\"":               `size "512" must be mebibytes or gibibytes, such as "512M" or "2G"`,
			`path = "/swapfile"` + "\nsize = \"1.5G\"":              "must be mebibytes or gibibytes",
			`path = "/swapfile"` + "\nsize = \"0M\"":                "must be mebibytes or gibibytes",
		} {
			if err := fileBlockLoadErr(h, "swap_file \"bad\" {\n"+attrs+"\n}\n"); !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %q", attrs, err, want)
			}
		}
		// One path, one resource.
		for typ, attrs := range map[string]string{
			"mount":     `path = "/mnt/tend-dup"` + "\nsource = \"tmpfs\"\nfstype = \"tmpfs\"\nfstab_only = true",
			"swap_file": `path = "/tend-dup-swap"` + "\nsize = \"1024M\"",
		} {
			g := h.graph(fmt.Sprintf("%s \"a\" {\n%s\n}\n%s \"b\" {\n%s\n}\n", typ, attrs, typ, strings.Replace(attrs, "1024M", "1G", 1)))
			if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), "both manage "+typ) {
				t.Errorf("%s twice: %v", typ, err)
			}
		}
	})
}

func TestSwapFile(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		before := mountFstabSum(h)
		const path = "/tend-swapfile"
		cfg := func(size string) *graph.Graph {
			return h.graph(`
swap_file "s" {
  path = "` + path + `"
  size = "` + size + `"
}`)
		}
		active := func() bool { return h.root("grep -q '^"+path+" ' /proc/swaps").Run() == nil }
		file := func(size int) string {
			t.Helper()
			st := strings.Fields(h.sh("stat -c '%a %U %s %b %B %i' " + path))
			blocks, _ := strconv.Atoi(st[3])
			unit, _ := strconv.Atoi(st[4])
			if st[0] != "600" || st[1] != "root" || st[2] != strconv.Itoa(size) || blocks*unit < size {
				t.Fatalf("file: %q", st)
			}
			sig := h.sh("dd if=" + path + " bs=1 skip=$(( $(getconf PAGESIZE) - 10 )) count=10 2>/dev/null")
			if sig != "SWAPSPACE2" {
				t.Fatalf("signature: %q", sig)
			}
			return st[5]
		}

		g := cfg("64M")
		if got := summary(h.apply(g)); got != "swap_file.s:create" {
			t.Fatalf("got %s", got)
		}
		ino := file(64 << 20)
		if !active() || !mountHasLine(h, path+" none swap sw 0 0") {
			t.Fatalf("swaps: %s, fstab: %s", h.sh("cat /proc/swaps"), h.sh("cat /etc/fstab"))
		}

		// Turned off by hand: drift, turned on again, the same file.
		h.sh("swapoff " + path)
		mountDrift(t, h, g, "swap_file.s", "active")
		h.apply(g)
		if !active() || file(64<<20) != ino {
			t.Fatalf("swaps: %s", h.sh("cat /proc/swaps"))
		}

		// A mode changed by hand is drift, and one that let others in makes the
		// file anew: whoever opened it meanwhile has another one.
		for _, k := range []struct {
			mode string
			anew bool
		}{{"644", true}, {"620", true}, {"400", false}} {
			h.sh("chmod " + k.mode + " " + path)
			mountDrift(t, h, g, "swap_file.s", "mode")
			h.apply(g)
			now := file(64 << 20)
			if !active() || (now != ino) != k.anew {
				t.Fatalf("mode %s: inode %s, before %s; swaps: %s", k.mode, now, ino, h.sh("cat /proc/swaps"))
			}
			ino = now
		}

		// A new size makes it again, and turns it on.
		g = cfg("128M")
		if got := summary(h.apply(g)); got != "swap_file.s:update" {
			t.Fatalf("got %s", got)
		}
		file(128 << 20)
		if !active() {
			t.Fatalf("swaps: %s", h.sh("cat /proc/swaps"))
		}

		if got := summary(h.apply(h.graph(""))); got != "swap_file.s:delete" {
			t.Fatalf("got %s", got)
		}
		if active() || h.exists(path) || mountFstabSum(h) != before {
			t.Fatalf("left: %s %v %s", h.sh("cat /proc/swaps"), h.exists(path), h.sh("cat /etc/fstab"))
		}
	})
}

func TestSwapFileAdopted(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		const path = "/tend-swapfile-adopt"
		h.fixture(mountSwapCmd(path, 64<<20)+" && echo '"+path+" none swap defaults 0 0' >> /etc/fstab",
			"swapoff "+path+" 2>/dev/null; rm -f "+path)
		ino := h.sh("stat -c %i " + path)
		active := func() bool { return h.root("grep -q '^"+path+" ' /proc/swaps").Run() == nil }
		g := h.graph(`
swap_file "a" {
  path = "` + path + `"
  size = "64M"
}`)
		if got := summary(h.apply(g)); got != "swap_file.a:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		converged := func() {
			t.Helper()
			if !active() || !mountHasLine(h, path+" none swap sw 0 0") || h.sh("stat -c %i "+path) != ino {
				t.Fatalf("swaps: %s, fstab: %s", h.sh("cat /proc/swaps"), h.sh("cat /etc/fstab"))
			}
		}
		converged()

		h.undecided(h.graph(""), "swap_file.a")
		h.apply(h.graph(removed("swap_file.a", "forget")))
		converged()

		h.apply(g)
		h.apply(h.graph(removed("swap_file.a", "delete")))
		if active() || h.exists(path) || strings.Contains(h.sh("cat /etc/fstab"), path) {
			t.Fatalf("left: %s, %s", h.sh("cat /proc/swaps"), h.sh("cat /etc/fstab"))
		}
	})
}

// TestSwapFileOfAUser: a swap file that a user owns, active, with memory
// swapped out to it, is made anew for root: a process of theirs that has the
// old one open reads nothing of what the host swaps out from then on.
func TestSwapFileOfAUser(t *testing.T) { swapFileHeldOpen(t, "chown tester:") }

// TestSwapFileOpenToOthers: the same for a file of root's that a user could
// open because of its mode.
func TestSwapFileOpenToOthers(t *testing.T) { swapFileHeldOpen(t, "chmod 644") }

// swapFileHeldOpen adopts a swap file, active, with memory swapped out to it,
// that letIn, a command that takes its path, let a user open.
func swapFileHeldOpen(t *testing.T, letIn string) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		h.user("tester")
		const path = "/tend-swapfile-user"
		h.fixture(mountSwapCmd(path, 512<<20)+" && "+letIn+" "+path+" && swapon --priority 1000 "+path,
			"swapoff "+path+" 2>/dev/null; rm -f "+path)
		// tester's process, which prints the UUID in the header of the file it
		// has open once it is told to.
		h.fixture("rm -f /tmp/tend-swap-*", "touch /tmp/tend-swap-read; sleep 1; rm -f /tmp/tend-swap-*")
		h.as("tester", "nohup sh -c 'exec 3<"+path+"; touch /tmp/tend-swap-open; while [ ! -e /tmp/tend-swap-read ]; do sleep 0.2; done; dd bs=1 skip=1036 count=16 <&3 2>/dev/null | od -An -tx1 > /tmp/tend-swap-uuid; touch /tmp/tend-swap-done' >/dev/null 2>&1 </dev/null &")
		h.sh("for i in $(seq 50); do test -e /tmp/tend-swap-open && exit 0; sleep 0.2; done; exit 1")
		if h.exists("/sys/fs/cgroup/cgroup.controllers") {
			h.fixture("systemd-run --quiet --unit=tend-swapper bash -c 'x=$(head -c 90000000 /dev/zero | tr \"\\0\" x); while :; do if [ ! -e /run/tend-swapper ]; then printf %s \"$x\" | md5sum > /run/tend-swapper.new; mv /run/tend-swapper.new /run/tend-swapper; fi; sleep 0.2; done'"+
				" && for i in $(seq 300); do test -s /run/tend-swapper && exit 0; sleep 0.2; done; exit 1",
				"systemctl stop tend-swapper; rm -f /run/tend-swapper /run/tend-swapper.new")
			h.sh("systemctl set-property --runtime tend-swapper MemorySwapMax=infinity MemoryMax=40M")
			// The limit can be in place before the kernel has reclaimed the
			// memory. Wait for the pages to reach this particular swap file.
			for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
				used, err := strconv.Atoi(strings.TrimSpace(h.sh("awk '$1 == \"" + path + "\" { print $4 }' /proc/swaps")))
				if err == nil && used >= 10<<10 {
					break
				}
				if err != nil || time.Since(start) > 5*time.Second {
					t.Fatalf("expected at least 10 MiB swapped to %s:\n%s", path, h.sh("cat /proc/swaps"))
				}
			}
			// So that swapoff can take it back.
			h.sh("systemctl set-property --runtime tend-swapper MemoryMax=infinity")
		}

		g := h.graph(`
swap_file "u" {
  path = "` + path + `"
  size = "512M"
}`)
		p := h.apply(g)
		if got := summary(p); got != "swap_file.u:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		uuid := h.sh("dd if=" + path + " bs=1 skip=1036 count=16 2>/dev/null | od -An -tx1")
		h.sh("touch /tmp/tend-swap-read; for i in $(seq 50); do test -e /tmp/tend-swap-done && exit 0; sleep 0.2; done; exit 1")
		if held := h.sh("cat /tmp/tend-swap-uuid"); held == uuid || len(held) < 32 {
			t.Fatalf("tester has the host's swap open: %q, the swap file %q", held, uuid)
		}
		if got := h.sh("stat -c '%a %U %s' " + path); got != "600 root 536870912\n" || h.root("grep -q '^"+path+" ' /proc/swaps").Run() != nil {
			t.Fatalf("file %q, swaps %s", got, h.sh("cat /proc/swaps"))
		}
		if h.exists("/run/tend-swapper") {
			// Its memory came through.
			got := h.sh("systemctl is-active tend-swapper; rm /run/tend-swapper; for i in $(seq 100); do test -s /run/tend-swapper && break; sleep 0.2; done; cat /run/tend-swapper")
			if want := "active\n" + h.sh(`head -c 90000000 /dev/zero | tr '\0' x | md5sum`); got != want {
				t.Fatalf("the process whose memory was swapped out: %q, want %q", got, want)
			}
		}
		h.apply(h.graph(removed("swap_file.u", "delete")))
		if h.exists(path) {
			t.Fatal("swap file left")
		}
	})
}

// TestSwapFileOpenWithoutMemory: a file that let others in, and that swapoff
// has no memory to take back, stays on and is closed, and the apply says that
// it is not made anew.
func TestSwapFileOpenWithoutMemory(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		// Swap of the host's own, as Fedora's in zram, has room for what is in
		// the file. It cannot be turned off for the test: on Fedora 44 systemd
		// starts it again with the next service, and on both 44 and 45 its
		// device is at times still busy when it stops, and then it cannot be
		// started again. So it stays on, and a process is promised as much
		// memory as it holds, which waits for input and touches none of it.
		const promised = `$(awk '$1 == "Committed_AS:" { print $2 }' /proc/meminfo)`
		other, err := strconv.Atoi(strings.TrimSpace(h.sh("awk 'NR > 1 { kb += $3 } END { print kb + 0 }' /proc/swaps")))
		if err != nil {
			t.Fatal(err)
		}
		if other > 0 {
			h.fixture(fmt.Sprintf("want=$(( %s + %d )) && systemd-run --quiet --unit=tend-promised sh -c 'sleep infinity | dd bs=%dK of=/dev/null'"+
				" && for i in $(seq 50); do test %[1]s -gt $want && exit 0; sleep 0.2; done; exit 1", promised, other/2, other),
				"systemctl stop tend-promised")
		}
		const path = "/tend-swapfile-full"
		g := h.graph(`
swap_file "f" {
  path = "` + path + `"
  size = "512M"
}`)
		h.apply(g)
		file := func() string {
			return strings.TrimSpace(h.sh("stat -c '%a %U %i' " + path + "; grep -q '^" + path + " ' /proc/swaps && echo on || echo off"))
		}
		before, fstab := file(), mountFstabSum(h)

		// The kernel promises no more memory than 64M less than it has promised
		// already, besides the file: without its 512M that is too much.
		h.sh("chmod 644 " + path)
		h.fixture(fmt.Sprintf("sysctl -qw vm.overcommit_kbytes=$(( %s - %d - 65536 )) vm.overcommit_memory=2", promised, other),
			"sysctl -qw vm.overcommit_memory=0 vm.overcommit_ratio=50")
		err = mountApplyErr(h, g)
		h.sh("sysctl -qw vm.overcommit_memory=0 vm.overcommit_ratio=50")
		for _, want := range []string{
			"swapoff " + path + ": not enough free memory to take back what is swapped out",
			path + " has mode 0600 now, but could not be made anew: a process that had it open can still read what is swapped out",
		} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("apply: %v, want %q", err, want)
			}
		}
		if got := file(); got != before || mountFstabSum(h) != fstab {
			t.Fatalf("file %q, before %q; fstab: %s", got, before, h.sh("cat /etc/fstab"))
		}
		if p := h.plan(g); !p.Empty() {
			t.Fatalf("plan after: %s", summary(p))
		}
		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("swap file left")
		}
	})
}

func TestSwapFileAbsent(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		// Ansible's swap1 and swap2, active and listed.
		sizes := map[string]int{"/tend-swap1": 32 << 20, "/tend-swap2": 48 << 20}
		for _, path := range []string{"/tend-swap1", "/tend-swap2"} {
			h.fixture(mountSwapCmd(path, sizes[path])+" && swapon "+path+" && echo '"+path+" none swap sw 0 0' >> /etc/fstab",
				"swapoff "+path+" 2>/dev/null; rm -f "+path)
		}
		active := func(path string) bool { return h.root("grep -q '^"+path+" ' /proc/swaps").Run() == nil }
		g := h.graph(`
swap_file "gone" {
  for_each = toset(["/tend-swap1", "/tend-swap2"])
  path     = each.key
  absent   = true
}`)
		p := h.apply(g)
		if got := summary(p); got != `swap_file.gone["/tend-swap1"]:create swap_file.gone["/tend-swap2"]:create` {
			t.Fatalf("got %s", got)
		}
		for path := range sizes {
			if active(path) || h.exists(path) || strings.Contains(h.sh("cat /etc/fstab"), path) {
				t.Fatalf("%s left: %s %s", path, h.sh("cat /proc/swaps"), h.sh("cat /etc/fstab"))
			}
		}

		// One made again by hand is drift, and goes again.
		h.sh(mountSwapCmd("/tend-swap1", 16<<20) + " && swapon /tend-swap1")
		p = h.plan(g)
		if len(p.Drift) != 1 || p.Drift[0].Address != `swap_file.gone["/tend-swap1"]` || summary(p) != `swap_file.gone["/tend-swap1"]:update` {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(g)
		if active("/tend-swap1") || h.exists("/tend-swap1") {
			t.Fatalf("left: %s", h.sh("cat /proc/swaps"))
		}

		// Removal needs no decision and brings nothing back.
		h.apply(h.graph(""))
		for path := range sizes {
			if active(path) || h.exists(path) {
				t.Fatalf("%s is back: %s", path, h.sh("cat /proc/swaps"))
			}
		}
	})
}

// TestSwapFileAbsentTurnedOff: absent is a setting; without it tend makes the
// file, its own, and deletes it without a decision. Adopted, then absent, it
// goes with the apply, and one made after that is tend's.
func TestSwapFileAbsentTurnedOff(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		const path = "/tend-swapfile-both"
		cfg := func(attr string) *graph.Graph {
			return h.graph("swap_file \"b\" {\n  path = \"" + path + "\"\n  " + attr + "\n}\n")
		}
		there := func(want bool) {
			t.Helper()
			active := h.root("grep -q '^"+path+" ' /proc/swaps").Run() == nil
			if active != want || h.exists(path) != want || mountHasLine(h, path+" none swap sw 0 0") != want {
				t.Fatalf("%s, %s", h.sh("cat /proc/swaps"), h.sh("cat /etc/fstab"))
			}
		}
		h.apply(cfg("absent = true"))
		h.apply(cfg(`size = "32M"`))
		there(true)
		if got := summary(h.apply(h.graph(""))); got != "swap_file.b:delete" {
			t.Fatalf("got %s", got)
		}
		there(false)

		h.fixture(mountSwapCmd(path, 32<<20), "swapoff "+path+" 2>/dev/null; rm -f "+path)
		if got := summary(h.apply(cfg(`size = "32M"`))); got != "swap_file.b:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(cfg("absent = true"))
		there(false)
		h.apply(cfg(`size = "32M"`))
		there(true)
		// Deleted by hand and made again.
		h.sh("swapoff " + path + " && rm " + path)
		h.apply(cfg(`size = "32M"`))
		there(true)
		h.apply(h.graph(""))
		there(false)
	})
}

// TestSwapFileFailedCreateLeavesNothing: swapon refuses a file on tmpfs,
// and the Create puts everything back. Containers refuse swapon too.
func TestSwapFileFailedCreateLeavesNothing(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		before, swaps := mountFstabSum(h), h.sh("cat /proc/swaps")
		g := h.graph(`
swap_file "run" {
  path = "/run/tend-swapfile"
  size = "16M"
}`)
		err := mountApplyErr(h, g)
		if err == nil || h.shared && !strings.Contains(err.Error(), "swapon") {
			t.Fatalf("apply: %v", err)
		}
		if mountFstabSum(h) != before || h.sh("cat /proc/swaps") != swaps || h.sh("ls -A /run | grep tend-swapfile || true") != "" {
			t.Fatalf("left: %s %s %s", h.sh("cat /etc/fstab 2>&1 || true"), h.sh("cat /proc/swaps"), h.sh("ls -A /run"))
		}
	})
}

func TestSwapFileRefusesOtherFiles(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		const path = "/var/tmp/tend-notswap"
		h.fixture("dd if=/dev/zero of="+path+" bs=1M count=1 status=none && chmod 600 "+path, "rm -f "+path)
		sum := h.sh("sha256sum " + path)
		for _, attrs := range []string{`size = "1M"`, "absent = true"} {
			g := h.graph("swap_file \"s\" {\npath = \"" + path + "\"\n" + attrs + "\n}\n")
			_, err := h.target.Plan(context.Background(), g)
			if err == nil || !strings.Contains(err.Error(), path+" is not a swap file (no mkswap signature): tend does not format or delete it") {
				t.Fatalf("%s: %v", attrs, err)
			}
		}
		if got := h.sh("sha256sum " + path); got != sum {
			t.Fatalf("file changed")
		}
	})
}

// TestMountSurvivesReboot: what tend mounted and turned on comes back at
// boot from /etc/fstab. nofail keeps a broken entry from stopping the
// droplet's boot.
func TestMountSurvivesReboot(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		const img = "/var/tmp/tend-reboot.img"
		mountImage(h, img, false)
		g := h.graph(`
mount "tmp" {
  path    = "/mnt/tend-reboot-tmp"
  source  = "tmpfs"
  fstype  = "tmpfs"
  options = ["size=16m", "nofail"]
}

mount "img" {
  path    = "/mnt/tend-reboot-img"
  source  = "` + img + `"
  fstype  = "ext4"
  options = ["loop", "nofail"]
}

swap_file "swap" {
  path = "/tend-reboot-swapfile"
  size = "64M"
}`)
		h.apply(g)
		h.reboot()
		if got := mountedAt(h, "/mnt/tend-reboot-tmp"); len(got) != 1 || got[0] != "tmpfs|tmpfs" {
			t.Fatalf("tmpfs after the reboot: %q", got)
		}
		if got := mountedAt(h, "/mnt/tend-reboot-img"); len(got) != 1 || !strings.HasPrefix(got[0], "ext4|/dev/loop") {
			t.Fatalf("image after the reboot: %q", got)
		}
		if h.root("grep -q '^/tend-reboot-swapfile ' /proc/swaps").Run() != nil {
			t.Fatalf("swap after the reboot: %s", h.sh("cat /proc/swaps"))
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("after the reboot: %+v", p)
		}
		h.apply(h.graph(""))
		for _, path := range []string{"/mnt/tend-reboot-tmp", "/mnt/tend-reboot-img"} {
			if got := mountedAt(h, path); len(got) != 0 || h.exists(path) {
				t.Fatalf("%s left: %q", path, got)
			}
		}
		if h.exists("/tend-reboot-swapfile") || strings.Contains(h.sh("cat /proc/swaps /etc/fstab"), "tend-reboot") {
			t.Fatalf("swap left: %s", h.sh("cat /proc/swaps /etc/fstab"))
		}
	})
}

// TestMountUnicodeSpacePath: libmount and the kernel split fields at ASCII
// blanks only, so a no-break space (U+00A0, from a copy-paste) belongs to
// the path, and tend reads back the line it wrote.
func TestMountUnicodeSpacePath(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		before := mountFstabSum(h)
		const path = "/mnt/tend-nb\u00a0sp"
		g := h.graph(`
mount "u" {
  path       = "` + path + `"
  source     = "tmpfs"
  fstype     = "tmpfs"
  fstab_only = true
}`)
		if got := summary(h.apply(g)); got != "mount.u:create" {
			t.Fatalf("got %s", got)
		}
		h.apply(g)
		if !mountHasLine(h, "tmpfs "+path+" tmpfs defaults 0 0") || strings.Count(h.sh("cat /etc/fstab"), "tend-nb") != 1 {
			t.Fatalf("fstab: %q", h.sh("cat /etc/fstab"))
		}
		// findmnt reads the path whole.
		if got := h.sh("findmnt -s -n -o TARGET | grep -c 'tend-nb.*sp$' || true"); got != "1\n" {
			t.Fatalf("findmnt --fstab: %s", h.sh("findmnt -s -n -o TARGET"))
		}
		h.apply(h.graph(""))
		if got := mountFstabSum(h); got != before {
			t.Fatalf("left: %q", h.sh("cat /etc/fstab 2>&1 || true"))
		}
	})
}

// TestMountSymlinkedParentPurge: a purging directory at the real parent
// of a mount point reached through a symlink keeps out of the mounted
// filesystem: ManagedPaths gives the path the link leads to too.
func TestMountSymlinkedParentPurge(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		before := mountFstabSum(h)
		h.fixture("mkdir -p /var/tmp/tend-real && ln -sfn /var/tmp/tend-real /tend-mlink",
			"umount /var/tmp/tend-real/data 2>/dev/null; rm -rf /tend-mlink /var/tmp/tend-real; true")
		g := h.graph(`
directory "real" {
  path            = "/var/tmp/tend-real"
  purge_unmanaged = true
}
mount "d" {
  path       = "/tend-mlink/data"
  source     = "tmpfs"
  fstype     = "tmpfs"
  options    = ["size=8m"]
  depends_on = [directory.real]
}`)
		h.apply(g)
		h.sh("echo keep > /tend-mlink/data/f")
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %s, drift %+v", summary(p), p.Drift)
		}
		h.apply(g)
		if got := h.sh("cat /var/tmp/tend-real/data/f"); got != "keep\n" {
			t.Fatalf("file in the mounted filesystem: %q", got)
		}
		h.apply(h.graph(removed("directory.real", "forget")))
		if got := mountedAt(h, "/var/tmp/tend-real/data"); len(got) != 0 || h.exists("/var/tmp/tend-real/data") || !h.exists("/tend-mlink") || mountFstabSum(h) != before {
			t.Fatalf("left: %q, %s", got, h.sh("ls -la /var/tmp/tend-real; cat /etc/fstab"))
		}
	})
}

// TestMountFstabOnlyTurnedOff: a mount point that an Update makes carries
// tend's mark, so removal deletes it.
func TestMountFstabOnlyTurnedOff(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		before := mountFstabSum(h)
		cfg := func(only bool) *graph.Graph {
			return h.graph(fmt.Sprintf(`
mount "m" {
  path       = "/mnt/tend-fo/x"
  source     = "tmpfs"
  fstype     = "tmpfs"
  options    = ["size=8m"]
  fstab_only = %v
}`, only))
		}
		h.fixture("true", "umount /mnt/tend-fo/x 2>/dev/null; rmdir /mnt/tend-fo/x /mnt/tend-fo 2>/dev/null; true")
		h.apply(cfg(true))
		if h.exists("/mnt/tend-fo") {
			t.Fatal("fstab_only made the mount point")
		}
		if got := summary(h.apply(cfg(false))); got != "mount.m:update" {
			t.Fatalf("got %s", got)
		}
		if got := mountedAt(h, "/mnt/tend-fo/x"); len(got) != 1 {
			t.Fatalf("mounted: %q", got)
		}
		h.apply(h.graph(""))
		if got := mountedAt(h, "/mnt/tend-fo/x"); len(got) != 0 || h.exists("/mnt/tend-fo") || mountFstabSum(h) != before {
			t.Fatalf("left: mounted %q, %s", got, h.sh("ls -ld /mnt/tend-fo /mnt/tend-fo/x 2>&1 || true"))
		}
	})
}

// TestMountUnlistedIsKept: a filesystem mounted by hand, which /etc/fstab
// does not list, is not replaced: if the new mount failed, tend could not put
// it back. The apply fails before anything changes.
func TestMountUnlistedIsKept(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		before := mountFstabSum(h)
		const img = "/var/tmp/tend-hand.img"
		mountImage(h, img, false)
		h.fixture("mkdir -p /mnt/tend-hand && mount -o loop "+img+" /mnt/tend-hand && echo kept > /mnt/tend-hand/marker",
			"umount /mnt/tend-hand 2>/dev/null; rmdir /mnt/tend-hand 2>/dev/null; true")
		was := mountedAt(h, "/mnt/tend-hand")
		g := h.graph(`
mount "h" {
  path    = "/mnt/tend-hand"
  source  = "tmpfs"
  fstype  = "tmpfs"
  options = ["size=8m"]
}`)
		if got := summary(h.plan(g)); got != "mount.h:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		err := mountApplyErr(h, g)
		if err == nil || !strings.Contains(err.Error(), "/mnt/tend-hand has "+strings.TrimPrefix(was[0], "ext4|")+" mounted, which /etc/fstab does not list: tend could not mount it again if mounting tmpfs failed; unmount it first, or list it in /etc/fstab") {
			t.Fatalf("apply: %v", err)
		}
		if got := mountedAt(h, "/mnt/tend-hand"); len(got) != 1 || got[0] != was[0] || h.sh("cat /mnt/tend-hand/marker") != "kept\n" || mountFstabSum(h) != before {
			t.Fatalf("changed: mounted %q (was %q), fstab %s", got, was, h.sh("cat /etc/fstab"))
		}
	})
}

// TestMountDroppedOption: an option of the filesystem dropped from the
// entry is gone after the update, as after a fresh mount of the entry,
// and the files stay.
func TestMountDroppedOption(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		const img = "/var/tmp/tend-drop.img"
		mountImage(h, img, false)
		cfg := func(opts string) *graph.Graph {
			return h.graph(`
mount "d" {
  path    = "/mnt/tend-drop"
  source  = "` + img + `"
  fstype  = "ext4"
  options = [` + opts + `]
}`)
		}
		h.apply(cfg(`"loop", "data=journal"`))
		h.sh("echo kept > /mnt/tend-drop/marker")
		if got := summary(h.apply(cfg(`"loop"`))); got != "mount.d:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("findmnt -n -o OPTIONS --mountpoint /mnt/tend-drop"); strings.Contains(got, "data=journal") || h.sh("cat /mnt/tend-drop/marker") != "kept\n" {
			t.Fatalf("after data=journal was dropped: %s", got)
		}
		h.apply(h.graph(""))
		if got := mountedAt(h, "/mnt/tend-drop"); len(got) != 0 || h.exists("/mnt/tend-drop") {
			t.Fatalf("left: %q", got)
		}
		if loops := h.sh("losetup -j " + img); loops != "" {
			t.Fatalf("loop device left: %s", loops)
		}
	})
}

// TestSwapFileSymlinkedDir: /proc/swaps names the file where the symlinked
// directory leads, and tend sees it active there.
func TestSwapFileSymlinkedDir(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		before := mountFstabSum(h)
		h.fixture("mkdir -p /var/tmp/tend-swapdir && ln -sfn /var/tmp/tend-swapdir /tend-swaplink",
			"swapoff /var/tmp/tend-swapdir/swapfile 2>/dev/null; rm -rf /tend-swaplink /var/tmp/tend-swapdir; true")
		g := h.graph(`
swap_file "l" {
  path = "/tend-swaplink/swapfile"
  size = "32M"
}`)
		if got := summary(h.apply(g)); got != "swap_file.l:create" {
			t.Fatalf("got %s", got)
		}
		if h.root("grep -q '^/var/tmp/tend-swapdir/swapfile ' /proc/swaps").Run() != nil {
			t.Fatalf("swaps: %s", h.sh("cat /proc/swaps"))
		}
		h.apply(h.graph(""))
		if strings.Contains(h.sh("cat /proc/swaps"), "tend-swapdir") || h.exists("/var/tmp/tend-swapdir/swapfile") || mountFstabSum(h) != before {
			t.Fatalf("left: %s %s", h.sh("cat /proc/swaps"), h.sh("cat /etc/fstab"))
		}
	})
}

// TestMountTmpfsRefusedRemount: options the kernel refuses to remount a
// tmpfs with, a size below what it holds or a limit on one mounted
// without, fail the apply, which puts the entry back. The tmpfs keeps
// its files: a fresh mount would delete them.
func TestMountTmpfsRefusedRemount(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		paths := []string{"/mnt/tend-shrink", "/mnt/tend-unlimit"}
		for _, p := range paths {
			h.fixture("true", "umount "+p+" 2>/dev/null; rmdir "+p+" 2>/dev/null; true")
		}
		cfg := func(shrink, unlimit string) *graph.Graph {
			return h.graph(fmt.Sprintf(`
mount "shrink" {
  path    = "/mnt/tend-shrink"
  source  = "tmpfs"
  fstype  = "tmpfs"
  options = [%q]
}
mount "unlimit" {
  path    = "/mnt/tend-unlimit"
  source  = "tmpfs"
  fstype  = "tmpfs"
  options = [%q]
}`, shrink, unlimit))
		}
		h.apply(cfg("size=32m", "size=0"))
		for _, p := range paths {
			h.sh("dd if=/dev/zero of=" + p + "/data bs=1M count=16 status=none && echo kept > " + p + "/marker")
		}
		withLines := mountFstabSum(h)
		// One apply each: an apply stops at the first failure.
		for i, g := range []*graph.Graph{cfg("size=8m", "size=0"), cfg("size=32m", "size=8m")} {
			err := mountApplyErr(h, g)
			if want := "the kernel refuses to remount tmpfs at " + paths[i] + " with size=8m: "; err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("apply: %v, want %q", err, want)
			}
			if mountFstabSum(h) != withLines {
				t.Fatalf("fstab not put back: %s", h.sh("cat /etc/fstab"))
			}
			for _, p := range paths {
				if got := h.sh("cat " + p + "/marker 2>&1 || true"); got != "kept\n" {
					t.Fatalf("%s: marker %q, mounted %s", p, got, h.sh("findmnt -n -o OPTIONS --mountpoint "+p))
				}
			}
		}
		h.apply(h.graph(""))
		for _, p := range paths {
			if got := mountedAt(h, p); len(got) != 0 || h.exists(p) {
				t.Fatalf("%s left: %q", p, got)
			}
		}
	})
}

// TestMountAutomountSwitchedOff: x-systemd.automount dropped from the
// options stops the automount, which unmounts its autofs and what it
// mounted, and mounts the entry: no autofs stays under it, nor after
// removal. A tmpfs the automount mounted is refused: unmounting it would
// delete its files.
func TestMountAutomountSwitchedOff(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		paths := []string{"/mnt/tend-auto-idle", "/mnt/tend-auto-bind", "/mnt/tend-auto-tmp"}
		for _, p := range paths {
			h.fixture("true", `systemctl stop "$(systemd-escape --path --suffix=automount `+p+`)" 2>/dev/null; umount -l `+p+` 2>/dev/null; umount -l `+p+` 2>/dev/null; rmdir `+p+` 2>/dev/null; true`)
		}
		h.fixture("mkdir -p /var/tmp/tend-auto-src && echo src > /var/tmp/tend-auto-src/f", "rm -rf /var/tmp/tend-auto-src")
		unit := func(p string) string {
			return strings.TrimSpace(h.sh(`systemctl is-active "$(systemd-escape --path --suffix=automount ` + p + `)" || true`))
		}
		cfg := func(idle, bind, tmp string) *graph.Graph {
			return h.graph(`
mount "idle" {
  path    = "/mnt/tend-auto-idle"
  source  = "tmpfs"
  fstype  = "tmpfs"
  options = [` + idle + `"size=8m"]
}
mount "bind" {
  path    = "/mnt/tend-auto-bind"
  source  = "/var/tmp/tend-auto-src"
  fstype  = "none"
  options = [` + bind + `"bind"]
}
mount "tmp" {
  path    = "/mnt/tend-auto-tmp"
  source  = "tmpfs"
  fstype  = "tmpfs"
  options = [` + tmp + `"size=8m"]
}`)
		}
		const auto = `"x-systemd.automount", `
		h.apply(cfg(auto, auto, auto))
		h.sh("ls /mnt/tend-auto-bind /mnt/tend-auto-tmp && echo kept > /mnt/tend-auto-tmp/marker")
		for _, p := range paths[1:] {
			if got := mountedAt(h, p); len(got) != 2 || !strings.HasPrefix(got[0], "autofs|") {
				t.Fatalf("%s after access: %q", p, got)
			}
		}

		// The idle one and the bind: the entry mounted alone, the
		// automount stopped.
		if got := summary(h.apply(cfg("", "", auto))); !strings.Contains(got, "mount.bind:update") || !strings.Contains(got, "mount.idle:update") || strings.Contains(got, "mount.tmp") {
			t.Fatalf("got %s", got)
		}
		if got := mountedAt(h, paths[0]); !slices.Equal(got, []string{"tmpfs|tmpfs"}) || unit(paths[0]) == "active" {
			t.Fatalf("%s: %q, automount %s", paths[0], got, unit(paths[0]))
		}
		if got := mountedAt(h, paths[1]); len(got) != 1 || strings.HasPrefix(got[0], "autofs|") || h.sh("cat "+paths[1]+"/f") != "src\n" || unit(paths[1]) == "active" {
			t.Fatalf("%s: %q, automount %s", paths[1], got, unit(paths[1]))
		}

		// The tmpfs: refused, files and automount kept.
		withLines := mountFstabSum(h)
		err := mountApplyErr(h, cfg("", "", ""))
		if want := "x-systemd.automount dropped from /mnt/tend-auto-tmp: stopping its automount unmounts the tmpfs it mounted, which deletes its files"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("apply: %v, want %q", err, want)
		}
		if mountFstabSum(h) != withLines || h.sh("cat /mnt/tend-auto-tmp/marker") != "kept\n" || unit(paths[2]) != "active" {
			t.Fatalf("fstab %s, automount %s", h.sh("cat /etc/fstab"), unit(paths[2]))
		}

		h.apply(h.graph(""))
		for _, p := range paths {
			if got := mountedAt(h, p); len(got) != 0 || h.exists(p) {
				t.Fatalf("%s left: %q", p, got)
			}
		}
	})
}

// TestMountAutomountSwitchedOn: x-systemd.automount added to the options of
// what is mounted already starts the automount, for which the filesystem is
// unmounted first: systemd starts none over a mount. One in use, or a tmpfs,
// which would lose its files, stays mounted, with its other options applied,
// and the apply says so.
func TestMountAutomountSwitchedOn(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		mountNFSExport(h, "/srv/tend-on", "tend-on")
		names := []string{"bind", "nfs", "busy", "tmp"}
		for _, n := range names {
			p := "/mnt/tend-on-" + n
			h.fixture("true", `systemctl stop "$(systemd-escape --path --suffix=automount `+p+`)" 2>/dev/null; umount -l `+p+` 2>/dev/null; umount -l `+p+` 2>/dev/null; rmdir `+p+` 2>/dev/null; true`)
		}
		h.fixture("mkdir -p /var/tmp/tend-on-src && echo src > /var/tmp/tend-on-src/f", "rm -rf /var/tmp/tend-on-src")
		unit := func(n string) string {
			return strings.TrimSpace(h.sh(`systemctl is-active "$(systemd-escape --path --suffix=automount /mnt/tend-on-` + n + `)" || true`))
		}
		mount := func(n, source, fstype, opts string) string {
			return `
mount "` + n + `" {
  path    = "/mnt/tend-on-` + n + `"
  source  = "` + source + `"
  fstype  = "` + fstype + `"
  options = [` + opts + `]
}`
		}
		cfg := func(opts string) *graph.Graph {
			return h.graph(mount("bind", "/var/tmp/tend-on-src", "none", `"bind"`+opts) +
				mount("nfs", "127.0.0.1:/srv/tend-on", "nfs", `"_netdev"`+opts) +
				mount("busy", "/var/tmp/tend-on-src", "none", `"bind"`+opts) +
				mount("tmp", "tmpfs", "tmpfs", `"size=8m"`+opts))
		}
		h.apply(cfg(""))
		h.sh("echo kept > /mnt/tend-on-tmp/marker")
		h.fixture("systemd-run --quiet --unit=tend-on-hold --property=WorkingDirectory=/mnt/tend-on-busy /usr/bin/sleep 600",
			"systemctl stop tend-on-hold 2>/dev/null; true")

		on := cfg(`, "noexec", "x-systemd.automount", "x-systemd.idle-timeout=600"`)
		logs, err := mountApplyLogs(h, on)
		if err != nil {
			t.Fatal(err)
		}
		if p := h.plan(on); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}
		for _, n := range names[:2] {
			if got := mountedAt(h, "/mnt/tend-on-"+n); len(got) != 1 || !strings.HasPrefix(got[0], "autofs|") || unit(n) != "active" {
				t.Fatalf("%s: %q, automount %s", n, got, unit(n))
			}
			h.sh("cat /mnt/tend-on-" + n + "/f")
			if got := mountedAt(h, "/mnt/tend-on-"+n); len(got) != 2 {
				t.Fatalf("%s after access: %q", n, got)
			}
			if strings.Contains(logs, "/mnt/tend-on-"+n+" ") {
				t.Fatalf("%s: logged %q", n, logs)
			}
		}
		for _, n := range names[2:] {
			if got := mountedAt(h, "/mnt/tend-on-"+n); len(got) != 1 || strings.HasPrefix(got[0], "autofs|") || unit(n) == "active" {
				t.Fatalf("%s: %q, automount %s", n, got, unit(n))
			}
			if want := "the automount of /mnt/tend-on-" + n + " starts at the next boot"; !strings.Contains(logs, want) {
				t.Fatalf("logged %q, want %q", logs, want)
			}
			if got := h.sh("findmnt -n -o OPTIONS --mountpoint /mnt/tend-on-" + n); !strings.Contains(got, "noexec") {
				t.Fatalf("%s: not remounted: %s", n, got)
			}
		}
		if got := h.sh("cat /mnt/tend-on-tmp/marker"); got != "kept\n" {
			t.Fatalf("marker: %q", got)
		}
		h.sh("systemctl stop tend-on-hold")
		h.apply(h.graph(""))
		for _, n := range names {
			if got := mountedAt(h, "/mnt/tend-on-"+n); len(got) != 0 || h.exists("/mnt/tend-on-"+n) {
				t.Fatalf("%s left: %q", n, got)
			}
		}
	})
}

// TestMountIdleTimeout: a new x-systemd.idle-timeout applies at once to an
// automount that has nothing mounted, and touches nothing else on the host.
// One in use keeps its mount and its old timeout, as logged. Stopping tend at
// any moment leaves the path with its automount, and the entry it has.
func TestMountIdleTimeout(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		names := []string{"idle", "used"}
		unit := func(n string) string { return "mnt-tend\\x2dtimeout\\x2d" + n + ".automount" }
		for _, n := range names {
			p := "/mnt/tend-timeout-" + n
			h.fixture("true", "systemctl stop '"+unit(n)+"' 2>/dev/null; umount -l "+p+" 2>/dev/null; rmdir "+p+" 2>/dev/null; systemctl start local-fs.target")
		}
		h.fixture("mkdir -p /var/tmp/tend-timeout && echo src > /var/tmp/tend-timeout/f", "rm -rf /var/tmp/tend-timeout")
		cfg := func(more string) *graph.Graph {
			var b strings.Builder
			for _, n := range names {
				b.WriteString(`
mount "` + n + `" {
  path    = "/mnt/tend-timeout-` + n + `"
  source  = "/var/tmp/tend-timeout"
  fstype  = "none"
  options = ["bind", "x-systemd.automount"` + more + `]
}`)
			}
			return h.graph(b.String())
		}
		set := func(v string) string { return `, "x-systemd.idle-timeout=` + v + `"` }
		// timeout is the idle timeout, in seconds, the kernel has for the
		// automount of n, "" when the path has none.
		timeout := func(n string) string {
			return strings.TrimSpace(h.sh(`awk '$5 == "/mnt/tend-timeout-` + n + `" && / - autofs / { print }' /proc/self/mountinfo | grep -o 'timeout=[0-9]*' | cut -d= -f2`))
		}
		h.apply(cfg(set("600")))
		h.fixture(`printf '[Unit]\nRequires=local-fs.target\n[Service]\nExecStart=/bin/sleep infinity\n' > /run/systemd/system/tend-needs-fs.service && systemctl daemon-reload && systemctl start tend-needs-fs`,
			"systemctl stop tend-needs-fs; rm /run/systemd/system/tend-needs-fs.service; systemctl daemon-reload")
		running := "systemctl show -p MainPID,ActiveState tend-needs-fs; systemctl is-active local-fs.target"
		before := h.sh(running)
		h.sh("cat /mnt/tend-timeout-used/f")
		if len(mountedAt(h, "/mnt/tend-timeout-used")) != 2 || timeout("idle") != "600" {
			t.Fatalf("used: %q; idle: %s", mountedAt(h, "/mnt/tend-timeout-used"), timeout("idle"))
		}

		// More changes in a row than systemd allows a unit starts.
		for _, k := range []struct{ more, want string }{
			{set("300"), "300"}, {set("5min20s"), "320"}, {"", "0"}, {set("200"), "200"}, {set("210"), "210"}, {set("220"), "220"}, {set("230"), "230"},
		} {
			g := cfg(k.more)
			logs, err := mountApplyLogs(h, g)
			if err != nil {
				t.Fatalf("%s: %v", k.more, err)
			}
			if got := timeout("idle"); got != k.want {
				t.Fatalf("%s: timeout %q, want %s", k.more, got, k.want)
			}
			if got := timeout("used"); got != "600" || len(mountedAt(h, "/mnt/tend-timeout-used")) != 2 {
				t.Fatalf("%s: used: timeout %q, mounts %q", k.more, got, mountedAt(h, "/mnt/tend-timeout-used"))
			}
			if !strings.Contains(logs, "the new x-systemd.idle-timeout of /mnt/tend-timeout-used applies when its automount next starts") || strings.Contains(logs, "timeout-idle") {
				t.Fatalf("%s: logged %q", k.more, logs)
			}
			if p := h.plan(g); !p.Empty() || p.HasDrift() {
				t.Fatalf("%s: plan %+v", k.more, p)
			}
			if got := h.sh(running); got != before {
				t.Fatalf("%s: was %s, now %s", k.more, before, got)
			}
		}
		// Another option leaves the automount as it is.
		h.apply(cfg(set("230") + `, "noexec"`))
		if got := timeout("idle"); got != "230" {
			t.Fatalf("timeout %q", got)
		}

		// Stopped at any moment.
		const wait = 70 * time.Millisecond
		stopped, restarted := 0, 0
		for i := range 16 {
			value := strconv.Itoa(700 + i)
			ctx, cancel := context.WithCancel(context.Background())
			_, err := h.target.Apply(ctx, cfg(set(value)), nil, func(e engine.Event) {
				if e.Kind == "start" && e.Address == "mount.idle" {
					time.AfterFunc(time.Duration(i)*wait, cancel)
				}
			})
			cancel()
			if err != nil {
				stopped++
			}
			entry := h.sh("grep ' /mnt/tend-timeout-idle ' /etc/fstab")
			if got := timeout("idle"); got == "" || !strings.Contains(entry, "idle-timeout="+got+",") && !strings.Contains(entry, "idle-timeout="+got+" ") {
				t.Fatalf("stopped after %v (%v): timeout %q, entry %s", time.Duration(i)*wait, err, got, entry)
			}
			if timeout("idle") == value {
				restarted++
			}
			if got := h.sh(running); got != before {
				t.Fatalf("stopped after %v: was %s, now %s", time.Duration(i)*wait, before, got)
			}
		}
		if stopped == 0 || restarted == 0 || restarted == 16 {
			t.Errorf("of 16 applies, %d were stopped, and %d restarted the automount", stopped, restarted)
		}
		t.Logf("of 16 applies, %d were stopped, and %d restarted the automount", stopped, restarted)
		h.sh("cat /mnt/tend-timeout-idle/f")
		h.apply(h.graph(""))
		for _, n := range names {
			if got := mountedAt(h, "/mnt/tend-timeout-"+n); len(got) != 0 || h.exists("/mnt/tend-timeout-"+n) {
				t.Fatalf("%s left: %q", n, got)
			}
		}
	})
}

// TestMountAutomountStopsNoService: stopping an automount, because its entry
// drops x-systemd.automount or is removed, leaves local-fs.target, which
// requires it, and the services that require that as they are.
func TestMountAutomountStopsNoService(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		names := []string{"dropped", "removed"}
		for _, n := range names {
			p := "/mnt/tend-stop-" + n
			h.fixture("true", `systemctl stop "$(systemd-escape --path --suffix=automount `+p+`)" 2>/dev/null; umount -l `+p+` 2>/dev/null; rmdir `+p+` 2>/dev/null; systemctl start local-fs.target`)
		}
		mount := func(n, options string) string {
			return `
mount "` + n + `" {
  path    = "/mnt/tend-stop-` + n + `"
  source  = "tmpfs"
  fstype  = "tmpfs"
  options = ["size=8m"` + options + `]
}`
		}
		const auto = `, "x-systemd.automount"`
		h.apply(h.graph(mount("dropped", auto) + mount("removed", auto)))
		h.fixture(`printf '[Unit]\nRequires=local-fs.target\n[Service]\nExecStart=/bin/sleep infinity\n' > /run/systemd/system/tend-needs-fs.service && systemctl daemon-reload && systemctl start tend-needs-fs`,
			"systemctl stop tend-needs-fs; rm /run/systemd/system/tend-needs-fs.service; systemctl daemon-reload")
		const running = "systemctl show -p MainPID,ActiveState tend-needs-fs; systemctl is-active local-fs.target || true"
		before := h.sh(running)
		for _, cfg := range []string{mount("dropped", "") + mount("removed", auto), mount("dropped", "")} {
			h.apply(h.graph(cfg))
			if got := h.sh(running); got != before {
				t.Fatalf("was %s, now %s, after %s", before, got, cfg)
			}
		}
		if got := mountedAt(h, "/mnt/tend-stop-dropped"); len(got) != 1 || !strings.HasPrefix(got[0], "tmpfs|") || h.exists("/mnt/tend-stop-removed") {
			t.Fatalf("dropped: %q", got)
		}
		h.apply(h.graph(""))
	})
}

// TestMountAdoptedPasswordHidden: a CIFS entry written by hand with a
// password, which a mount moves to credentials=, as Normalize says to:
// plans and state show the password as its SHA-256.
func TestMountAdoptedPasswordHidden(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		h.sh(`printf '//nas/tend /mnt/tend-cifs cifs username=bob,password=hunter2secret,uid=0 0 0\n' >> /etc/fstab`)
		g := h.graph(`
mount "c" {
  path       = "/mnt/tend-cifs"
  source     = "//nas/tend"
  fstype     = "cifs"
  options    = ["credentials=/etc/tend.creds", "uid=0"]
  fstab_only = true
}`)
		p := h.plan(g)
		if got := summary(p); got != "mount.c:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		digest := "password=sha256:" + fmt.Sprintf("%x", sha256.Sum256([]byte("hunter2secret")))
		diff, text := fmt.Sprint(p.Changes[0].Diff), p.Changes[0].TextDiff
		if strings.Contains(diff, "hunter2secret") || strings.Contains(text, "hunter2secret") || !strings.Contains(diff, digest) || !strings.Contains(text, digest) {
			t.Fatalf("diff %s\ntext diff %s", diff, text)
		}
		h.apply(g)
		if got := h.sh("grep -rl hunter2secret /var/lib/tend 2>/dev/null || true"); got != "" {
			t.Fatalf("state files holding the password: %s", got)
		}
		h.apply(h.graph(removed("mount.c", "delete")))
	})
}

// TestMountIgnoredChanges: a change by hand to the entry or to what is
// mounted that the lifecycle ignores stays while the other converges.
func TestMountIgnoredChanges(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		names := []string{"entry", "other", "off"}
		for _, n := range names {
			p := "/mnt/tend-ign-" + n
			h.fixture("true", "umount "+p+" 2>/dev/null; rmdir "+p+" 2>/dev/null; true")
		}
		h.fixture("mkdir -p /var/tmp/tend-ign && echo src > /var/tmp/tend-ign/f", "rm -rf /var/tmp/tend-ign")
		cfg := func(only bool, off string) *graph.Graph {
			src := ""
			for _, n := range names {
				ignored, options, fstabOnly := "fstab", "", only
				if n == "off" {
					ignored, options, fstabOnly = "mounted", off, false
				}
				src += fmt.Sprintf(`
mount %q {
  path       = "/mnt/tend-ign-%s"
  source     = "/var/tmp/tend-ign"
  fstype     = "none"
  options    = ["bind"%s]
  fstab_only = %v
  lifecycle {
    ignore_changes = [%q]
  }
}`, n, n, options, fstabOnly, ignored)
			}
			return h.graph(src)
		}
		h.apply(cfg(true, ""))
		// By hand: another option, another source, a filesystem unmounted.
		h.sh(`sed -i -e '\|/mnt/tend-ign-entry |s/ bind / bind,noexec /' -e '\|/mnt/tend-ign-other |s|^/var/tmp/tend-ign |/var/tmp |' /etc/fstab && umount /mnt/tend-ign-off`)
		if p := h.plan(cfg(true, "")); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}
		g := cfg(false, `, "noatime"`)
		p := h.apply(g)
		if got := summary(p); got != "mount.entry:update mount.other:update mount.off:update" {
			t.Fatalf("got %s", got)
		}
		// Only the entry that the apply writes is shown.
		for _, ch := range p.Changes {
			if d := ch.TextDiff; (d != "") != (ch.Address == "mount.off") {
				t.Errorf("%s: text diff:\n%s", ch.Address, d)
			}
		}
		for _, n := range names[:2] {
			if got := h.sh("cat /mnt/tend-ign-" + n + "/f"); got != "src\n" {
				t.Fatalf("%s: not mounted: %q", n, got)
			}
		}
		if got := h.sh("findmnt -n -o OPTIONS --mountpoint /mnt/tend-ign-entry"); !strings.Contains(got, "noexec") {
			t.Fatalf("mounted without the entry's own option: %s", got)
		}
		if got := mountedAt(h, "/mnt/tend-ign-off"); len(got) != 0 {
			t.Fatalf("mounted again: %q", got)
		}
		fstab := h.sh("cat /etc/fstab")
		if !mountHasLine(h, "/var/tmp/tend-ign /mnt/tend-ign-entry none bind,noexec 0 0") || !mountHasLine(h, "/var/tmp /mnt/tend-ign-other none bind 0 0") || !mountHasLine(h, "/var/tmp/tend-ign /mnt/tend-ign-off none bind,noatime 0 0") {
			t.Fatalf("fstab: %s", fstab)
		}
		h.apply(h.graph(""))
	})
}

// TestSwapFileIgnoredChanges: a change by hand that the lifecycle ignores
// stays while the file is made again for a new size, or turned on again.
func TestSwapFileIgnoredChanges(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		const path = "/tend-swapignore"
		h.fixture("true", "swapoff "+path+" 2>/dev/null; rm -f "+path)
		state := func() string {
			return strings.TrimSpace(h.sh("stat -c '%s %a %U' " + path + "; grep -q '^" + path + " ' /proc/swaps && echo on || echo off; grep '^" + path + "[[:space:]]' /etc/fstab || echo none"))
		}
		const mib = 1 << 20
		line := path + " none swap sw 0 0"
		for _, k := range []struct {
			ignored, byHand, size, after string
		}{
			{"active", "swapoff " + path, "48M", fmt.Sprintf("%d 600 root\noff\n%s", 48*mib, line)},
			{"mode", "chmod 0640 " + path, "48M", fmt.Sprintf("%d 640 root\non\n%s", 48*mib, line)},
			{"owner", "chown daemon " + path, "48M", fmt.Sprintf("%d 600 daemon\non\n%s", 48*mib, line)},
			{"fstab", "sed -i '\\|^" + path + " |s/ sw / sw,pri=5 /' /etc/fstab", "48M", fmt.Sprintf("%d 600 root\non\n%s none swap sw,pri=5 0 0", 48*mib, path)},
			// An entry that differs only in its spacing stays as well.
			{"fstab", "sed -i '\\|^" + path + " |s/ /\\t/g' /etc/fstab", "48M", fmt.Sprintf("%d 600 root\non\n%s", 48*mib, strings.ReplaceAll(line, " ", "\t"))},
			// The size stays, and the file that was made by hand is turned on.
			{"size", "swapoff " + path + " && dd if=/dev/zero of=" + path + " bs=1M count=64 status=none && mkswap " + path + " >/dev/null", "32M", fmt.Sprintf("%d 600 root\non\n%s", 64*mib, line)},
		} {
			cfg := func(size string) *graph.Graph {
				return h.graph(`
swap_file "s" {
  path = "` + path + `"
  size = "` + size + `"
  lifecycle {
    ignore_changes = ["` + k.ignored + `"]
  }
}`)
			}
			h.apply(cfg("32M"))
			h.sh(k.byHand)
			p := h.apply(cfg(k.size))
			if got := summary(p); got != "swap_file.s:update" || p.Changes[0].TextDiff != "" {
				t.Fatalf("%s: got %s, text diff:\n%s", k.ignored, got, p.Changes[0].TextDiff)
			}
			if got := state(); got != k.after {
				t.Fatalf("%s: %q, want %q", k.ignored, got, k.after)
			}
			h.apply(h.graph(""))
			if h.exists(path) || strings.Contains(h.sh("cat /proc/swaps /etc/fstab"), path) {
				t.Fatalf("%s left", k.ignored)
			}
		}
	})
}

// Someone who uses an automounted path while its idle timeout changes waits
// for the mount that systemd is making for them, and gets it: the automount is
// not restarted under it.
func TestMountIdleTimeoutWhileMounting(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		mountSaveFstab(h)
		const path = "/mnt/tend-mounting"
		unit := func(suffix string) string { return "'mnt-tend\\x2dmounting." + suffix + "'" }
		// A filesystem that takes three seconds to mount.
		h.fixture(`printf '#!/bin/sh\ncase "$*" in *remount*) exec mount -i -t tmpfs "$@";; esac\nsleep 3\nexec mount -i -t tmpfs tmpfs "$2"\n' > /sbin/mount.tendslow && chmod 755 /sbin/mount.tendslow`,
			"systemctl stop "+unit("automount")+"; umount -l "+path+"; rm -f /sbin/mount.tendslow /tmp/tend-reader; rmdir "+path+"; true")
		cfg := func(timeout int) *graph.Graph {
			return h.graph(fmt.Sprintf(`
mount "slow" {
  path    = %q
  source  = "tmpfs"
  fstype  = "tendslow"
  options = ["x-systemd.automount", "x-systemd.idle-timeout=%d"]
}`, path, timeout))
		}
		h.apply(cfg(600))
		for i := range 4 {
			// As soon as the entry changes, before the automount is looked at.
			timeout := 300 + i
			h.sh(fmt.Sprintf(`rm -f /tmp/tend-reader; nohup sh -c 'until grep -q idle-timeout=%d /etc/fstab; do sleep 0.01; done; ls %s; echo rc=$? > /tmp/tend-reader' >/dev/null 2>&1 </dev/null &`, timeout, path))
			logs, err := mountApplyLogs(h, cfg(timeout))
			if err != nil {
				t.Fatal(err)
			}
			if got := h.sh("for i in $(seq 100); do test -e /tmp/tend-reader && exec cat /tmp/tend-reader; sleep 0.1; done; echo none"); got != "rc=0\n" {
				t.Fatalf("the reader got %q; logged %q", got, logs)
			}
			if !strings.Contains(logs, "applies when its automount next starts, at the next boot at the latest: tmpfs is in use now") {
				t.Fatalf("logged %q", logs)
			}
			if m := mountedAt(h, path); len(m) != 2 || !strings.HasPrefix(m[0], "autofs") {
				t.Fatalf("mounts %q", m)
			}
			h.sh("umount " + path)
		}
		h.apply(h.graph(""))
	})
}
