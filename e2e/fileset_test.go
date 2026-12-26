package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
	"github.com/pimlicolabs/tendctl/pkg/state"
)

// mirrorConfig mirrors src, a directory on this machine, onto dest, as the
// README's recipe does, leaving out __pycache__ and .DS_Store.
func mirrorConfig(src, dest string, purge bool) string {
	p := "purge_unmanaged = false"
	if purge {
		p = "purge_unmanaged = true\n  purge_exclude   = [\"__pycache__\"]"
	}
	return `
locals {
  src     = "` + src + `"
  ignored = "{**/__pycache__/**,**/.DS_Store}"
}

directory "app" {
  path            = "` + dest + `"
  ` + p + `
}

directory "app_tree" {
  for_each        = setsubtract(dirset(local.src, "**"), dirset(local.src, local.ignored))
  path            = "${directory.app.path}/${each.key}"
  ` + p + `
}

file "app" {
  for_each       = setsubtract(fileset(local.src, "**"), fileset(local.src, local.ignored))
  path           = "${directory.app.path}/${each.key}"
  content_base64 = filebase64("${local.src}/${each.key}")
  mode           = fileexecutable("${local.src}/${each.key}") ? "0755" : "0644"
  depends_on     = [directory.app_tree]
}

symlink "app" {
  for_each   = symlinkset(local.src, "**")
  path       = "${directory.app.path}/${each.key}"
  target     = each.value
  depends_on = [directory.app_tree]
}
`
}

// mirrorSource makes a source tree on this machine. Entries: "f:<path>" a
// file holding its own path (mode 0644), "x:<path>" the same with mode 0775,
// "d:<path>" a directory, "l:<path>:<target>" a symbolic link, "p:<path>" a
// FIFO.
func mirrorSource(t *testing.T, root string, entries ...string) {
	t.Helper()
	for _, e := range entries {
		kind, rest, _ := strings.Cut(e, ":")
		name, target, _ := strings.Cut(rest, ":")
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		switch kind {
		case "f", "x":
			err = os.WriteFile(p, []byte(name+"\n"), 0o644)
			if err == nil && kind == "x" {
				err = os.Chmod(p, 0o775)
			}
		case "d":
			err = os.Mkdir(p, 0o755)
		case "p":
			err = syscall.Mkfifo(p, 0o644)
		case "l":
			os.Remove(p)
			err = os.Symlink(target, p)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// mirrorIgnored reports whether the recipe leaves a source path out.
func mirrorIgnored(rel string) bool {
	return slices.Contains(strings.Split(rel, "/"), "__pycache__") || filepath.Base(rel) == ".DS_Store"
}

// wantMirror lists what the mirror of src at dest holds, as hostMirror
// prints it, and the SHA-256 of each file.
func wantMirror(t *testing.T, src, dest string) ([]string, map[string]string) {
	t.Helper()
	var lines []string
	sums := map[string]string{}
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		host := dest
		if rel != "." {
			host = dest + "/" + rel
		}
		if mirrorIgnored(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case !fi.Mode().IsRegular() && fi.Mode()&(fs.ModeDir|fs.ModeSymlink) == 0:
			// FIFOs, sockets and devices are not mirrored.
		case fi.IsDir():
			lines = append(lines, "d 755 "+host+" ")
		case fi.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			lines = append(lines, "l 777 "+host+" "+target)
		default:
			mode := "644"
			if fi.Mode()&0o100 != 0 {
				mode = "755"
			}
			lines = append(lines, "f "+mode+" "+host+" ")
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			sums[rel] = hex.EncodeToString(sum[:])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(lines)
	return lines, sums
}

// hostMirror lists dest on the host, "<type> <mode> <path> <target>" for each
// entry, and the SHA-256 of each file. A name can hold a line break.
func hostMirror(h *host, dest string) ([]string, map[string]string) {
	h.t.Helper()
	h.findutils()
	lines := strings.Split(strings.TrimSuffix(h.sh("find "+dest+" -printf '%y %m %p %l\\0'"), "\x00"), "\x00")
	slices.Sort(lines)
	sums := map[string]string{}
	for _, l := range strings.Split(strings.TrimSuffix(h.sh("cd "+dest+` && find . -type f -exec sh -c 'for f; do s=$(sha256sum < "$f"); printf "%s  %s\\0" "${s%% *}" "$f"; done' sh {} +`), "\x00"), "\x00") {
		sum, name, _ := strings.Cut(l, "  ")
		sums[strings.TrimPrefix(name, "./")] = sum
	}
	return lines, sums
}

// checkMirror requires the host's dest to be exactly the mirror of src.
func checkMirror(t *testing.T, h *host, src, dest string) {
	t.Helper()
	want, wantSums := wantMirror(t, src, dest)
	got, gotSums := hostMirror(h, dest)
	if !slices.Equal(got, want) {
		t.Fatalf("mirror:\n got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(gotSums) != len(wantSums) {
		t.Fatalf("checksums: got %v, want %v", gotSums, wantSums)
	}
	for name, sum := range wantSums {
		if gotSums[name] != sum {
			t.Fatalf("%s: SHA-256 %s, want %s", name, gotSums[name], sum)
		}
	}
}

func mirrorActions(p *engine.Plan) map[string]string {
	out := map[string]string{}
	for _, c := range p.Changes {
		out[c.Address] = string(c.Action)
	}
	return out
}

func TestDirectoryMirror(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dest := h.scratch("mirror") + "/app"
		// Every character that something on the way could take for its own:
		// HCL, a pattern, a shell, an address in the state.
		const odd = "-q\"s'\\[x]*?{a,b}\t\n${x}%{y} é日"
		src := t.TempDir()
		mirrorSource(t, src,
			"f:text.txt", "x:bin/run.sh", "f:yet () another {} file $$ __.txt",
			"f:d1/d2/d3/d4/leaf.txt", "d:empty", "f:sub/x.conf", "f:sub/inner/y.conf",
			"f:.hidden", "f:__pycache__/x.pyc", "f:sub/__pycache__/y.pyc", "f:.DS_Store", "f:sub/.DS_Store",
			"l:rel:text.txt", "l:abs:/etc/hostname", "l:dangling:no-such-file", "l:self:self",
			"l:dirlink:d1", "l:share:/usr/share", "l:loop:.", "l:sub/up:..", "p:fifo",
			"f:"+odd+"/"+odd, "l:"+odd+"/l:"+odd,
		)
		// The umask of a checkout (0664 under umask 002) does not reach
		// the host: only the owner's exec bit does.
		if err := os.WriteFile(filepath.Join(src, "a.conf"), []byte("a\n"), 0o664); err != nil {
			t.Fatal(err)
		}
		os.Chmod(filepath.Join(src, "a.conf"), 0o664)
		all := make([]byte, 256)
		for i := range all {
			all[i] = byte(i)
		}
		if err := os.WriteFile(filepath.Join(src, "data.bin"), all, 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := func() *graph.Graph { return h.graph(mirrorConfig(src, dest, true)) }

		p := h.apply(cfg())
		for addr, action := range mirrorActions(p) {
			if action != "create" {
				t.Errorf("%s: %s", addr, action)
			}
		}
		if want, _ := wantMirror(t, src, dest); len(p.Changes) != len(want) {
			t.Errorf("%d changes for\n%s", len(p.Changes), strings.Join(want, "\n"))
		}
		checkMirror(t, h, src, dest)

		// Changes to the source: an edit, an exec bit taken away, a subtree
		// deleted, a directory added, a link retargeted.
		os.WriteFile(filepath.Join(src, "text.txt"), []byte("edited\n"), 0o644)
		os.Chmod(filepath.Join(src, "bin/run.sh"), 0o664)
		os.RemoveAll(filepath.Join(src, "sub"))
		mirrorSource(t, src, "f:new/x.conf", "l:rel:a.conf")
		p = h.apply(cfg())
		want := map[string]string{
			`file.app["text.txt"]`:            "update",
			`file.app["bin/run.sh"]`:          "update",
			`file.app["sub/x.conf"]`:          "delete",
			`file.app["sub/inner/y.conf"]`:    "delete",
			`directory.app_tree["sub"]`:       "delete",
			`directory.app_tree["sub/inner"]`: "delete",
			`symlink.app["sub/up"]`:           "delete",
			`directory.app_tree["new"]`:       "create",
			`file.app["new/x.conf"]`:          "create",
			`symlink.app["rel"]`:              "update",
		}
		if got := mirrorActions(p); !maps.Equal(got, want) {
			t.Fatalf("changes: %s", summary(p))
		}
		checkMirror(t, h, src, dest)

		// Changes by hand on the host: each is drift, and one apply undoes
		// them all.
		h.sh("cd " + dest + " && echo more >> a.conf && chmod 0600 text.txt && touch new/stray && mkdir straydir" +
			" && ln -sfn /etc rel && rm abs")
		p = h.plan(cfg())
		drift := map[string]string{}
		for _, d := range p.Drift {
			var attrs []string
			for _, f := range d.Diff {
				attrs = append(attrs, f.Attr)
			}
			if d.Gone {
				attrs = append(attrs, "gone")
			}
			drift[d.Address] = strings.Join(attrs, ",")
		}
		wantDrift := map[string]string{
			`file.app["a.conf"]`:        "sha256",
			`file.app["text.txt"]`:      "mode",
			`directory.app_tree["new"]`: "unmanaged",
			`directory.app`:             "unmanaged",
			`symlink.app["rel"]`:        "target",
			`symlink.app["abs"]`:        "gone",
		}
		if !maps.Equal(drift, wantDrift) {
			t.Fatalf("drift: %v", drift)
		}
		h.apply(cfg())
		checkMirror(t, h, src, dest)

		// Removing it deletes everything it created.
		h.apply(h.graph(""))
		if h.exists(dest) {
			t.Fatalf("%s left behind: %s", dest, h.sh("find "+dest))
		}
	})
}

// TestDirectoryMirrorState: each file of a mirror records that it depends on
// the block of directories, not on every directory in it, so the state does
// not grow with their product. A record that names each directory is removed
// in the same order.
func TestDirectoryMirrorState(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dest := h.scratch("mirror") + "/app"
		stateFile := h.stateDir() + "/state.json"
		src := t.TempDir()
		const dirs = 20
		for i := range dirs {
			mirrorSource(t, src, fmt.Sprintf("f:d%02d/f", i))
		}
		read := func() *state.State {
			var st state.State
			if err := json.Unmarshal([]byte(h.sh("cat "+stateFile)), &st); err != nil {
				t.Fatal(err)
			}
			return &st
		}
		var tree []string
		for i := range dirs {
			tree = append(tree, fmt.Sprintf(`directory.app_tree["d%02d"]`, i))
		}
		for _, instances := range []bool{false, true} {
			h.apply(h.graph(mirrorConfig(src, dest, false)))
			checkMirror(t, h, src, dest)
			st := read()
			for i := range dirs {
				rec := st.Resources[fmt.Sprintf(`file.app["d%02d/f"]`, i)]
				if got := strings.Join(rec.DependsOn, " "); got != "directory.app directory.app_tree" {
					t.Fatalf("recorded %s", got)
				}
				if instances {
					rec.DependsOn = append([]string{"directory.app"}, tree...)
				}
			}
			if instances {
				raw, err := json.Marshal(st)
				if err != nil {
					t.Fatal(err)
				}
				h.sh("echo " + base64.StdEncoding.EncodeToString(raw) + " | base64 -d > " + stateFile)
			}
			// Every file goes before any directory.
			got := strings.Fields(summary(h.apply(h.graph(""))))
			if len(got) != 2*dirs+1 || got[2*dirs] != "directory.app:delete" {
				t.Fatalf("removed %q", got)
			}
			for i, c := range got[:2*dirs] {
				if strings.HasPrefix(c, "file.app[") != (i < dirs) {
					t.Fatalf("removed %q", got)
				}
			}
			if h.exists(dest) {
				t.Fatal("left behind: " + h.sh("find "+dest))
			}
		}
	})
}

// TestBlockTriggers: a trigger that names a for_each block fires when one of
// its instances changes, comes or goes.
func TestBlockTriggers(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const dir, log = "/etc/tend-sites", "/var/log/tend-sites"
		h.fixture("mkdir "+dir, "rm -rf "+dir+" "+log)
		cfg := func(sites string) *graph.Graph {
			return h.graph(`
exec "reload" {
  command      = "cat ` + dir + `/* >> ` + log + `; echo >> ` + log + `"
  unless       = "test -f ` + log + `"
  irreversible = true
  triggered_by = [file.site]
}
file "site" {
  for_each = {` + sites + `}
  path     = "` + dir + `/${each.key}"
  content  = each.value
}`)
		}
		for _, tc := range []struct{ sites, plan, log string }{
			{`a = "1", b = "2"`, `file.site["a"]:create file.site["b"]:create exec.reload:create`, "12\n"},
			{`a = "1", b = "3"`, `file.site["b"]:update exec.reload:trigger`, "12\n13\n"},
			{`a = "1", b = "3", c = "4"`, `file.site["c"]:create exec.reload:trigger`, "12\n13\n134\n"},
			{`b = "3", c = "4"`, `file.site["a"]:delete exec.reload:trigger`, "12\n13\n134\n34\n"},
		} {
			if got := summary(h.apply(cfg(tc.sites))); got != tc.plan {
				t.Fatalf("%s: got %s", tc.sites, got)
			}
			if got := h.sh("cat " + log); got != tc.log {
				t.Fatalf("%s: log %q", tc.sites, got)
			}
		}
	})
}

func TestDirectoryMirrorAdopts(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dest := h.scratch("mirror")
		h.sh("mkdir -p " + dest + "/sub && chmod 0700 " + dest + "/sub && printf original > " + dest + "/a.conf" +
			" && chmod 0640 " + dest + "/a.conf && chown daemon:daemon " + dest + "/a.conf && echo keep > " + dest + "/keep.txt")
		src := t.TempDir()
		mirrorSource(t, src, "f:a.conf", "f:sub/b.conf", "f:c.conf", "d:new", "l:link:a.conf")
		p := h.apply(h.graph(mirrorConfig(src, dest, false)))
		want := `directory.app:create(adopt) directory.app_tree["new"]:create directory.app_tree["sub"]:create(adopt) ` +
			`file.app["a.conf"]:create(adopt) file.app["c.conf"]:create file.app["sub/b.conf"]:create symlink.app["link"]:create`
		if got := summary(p); got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
		checkMirrorWithout(t, h, src, dest, "keep.txt")

		// What was there needs decisions, which one removed block makes for
		// every instance of a for_each; what tend created goes anyway.
		h.undecided(h.graph(""), `file.app["a.conf"]`, `directory.app_tree["sub"]`, "directory.app")
		h.apply(h.graph(removed("directory.app", "forget") + removed("directory.app_tree", "delete") + removed("file.app", "delete")))
		if got := h.sh("ls -A " + dest); got != "keep.txt\n" {
			t.Fatalf("left: %q", got)
		}
	})
}

// checkMirrorWithout checks a mirror of src at dest that also holds extra
// files of its own.
func checkMirrorWithout(t *testing.T, h *host, src, dest string, extra ...string) {
	t.Helper()
	want, _ := wantMirror(t, src, dest)
	got, _ := hostMirror(h, dest)
	var kept []string
	for _, l := range got {
		if !slices.ContainsFunc(extra, func(e string) bool { return strings.Contains(l, " "+dest+"/"+e+" ") }) {
			kept = append(kept, l)
		}
	}
	// The adopted file's mode and owner are the mirror's now.
	if !slices.Equal(kept, want) {
		t.Fatalf("mirror:\n got:\n%s\nwant:\n%s", strings.Join(kept, "\n"), strings.Join(want, "\n"))
	}
}

func TestDirectoryMirrorOntoALink(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("mirror")
		// A destination that is a link to a directory is not followed:
		// point the config at the directory itself.
		h.sh("mkdir -p " + dir + "/tend-real && ln -s " + dir + "/tend-real " + dir + "/tend-link")
		src := t.TempDir()
		mirrorSource(t, src, "f:a.conf")
		g := h.graph(mirrorConfig(src, dir+"/tend-link", true))
		if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), dir+"/tend-link exists but is not a directory") {
			t.Fatalf("err = %v", err)
		}
		if got := h.sh("ls -A " + dir + "/tend-real"); got != "" {
			t.Fatalf("written through the link: %q", got)
		}
	})
}

func TestDirectoryPurgesWhatRemovalLeaves(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		purged := h.scratch("purge")
		h.sh("printf original > " + purged + "/pre.conf")
		dir := `
directory "d" {
  path            = "` + purged + `"
  mode            = "0750"
  purge_unmanaged = true
}`
		p := h.apply(h.graph(dir + `
file "pre" {
  path    = "${directory.d.path}/pre.conf"
  content = "managed"
}
file "kept" {
  path    = "${directory.d.path}/kept.conf"
  content = "kept"
  lifecycle {
    on_remove = "forget"
  }
}`))
		if got := summary(p); got != "directory.d:create(adopt) file.pre:create(adopt) file.kept:create" {
			t.Fatalf("got %s", got)
		}

		// Both files are forgotten, the adopted one by a removed block, and
		// the purge deletes them in the same apply.
		g := h.graph(dir + removed("file.pre", "forget"))
		if got := summary(h.plan(g)); got != "file.kept:forget file.pre:forget directory.d:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(g)
		if got := h.sh("ls -A " + purged); got != "" {
			t.Fatalf("left: %q", got)
		}

	})
}

// applyWithoutParent applies a config with one resource at
// /etc/tend-no-such-dir/x, and requires it to fail with checkParent's
// message and leave nothing.
func applyWithoutParent(t *testing.T, h *host, src string) {
	t.Helper()
	g := h.graph(src)
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	const want = "the parent directory of /etc/tend-no-such-dir/x does not exist: create it first, with a directory resource in depends_on"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v", err)
	}
	if h.exists("/etc/tend-no-such-dir") {
		t.Fatal("parent created")
	}
	// Nothing was recorded: the next plan creates it again.
	if p := h.plan(g); !strings.HasSuffix(summary(p), ":create") {
		t.Fatalf("got %s", summary(p))
	}
}

func TestFileMissingParent(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		applyWithoutParent(t, h, `
file "x" {
  path    = "/etc/tend-no-such-dir/x"
  content = "x"
}`)
		// A parent that is a link to a directory is followed: /var/run
		// links to /run.
		paths := []string{"/var/run/tend-test"}
		if h.root("test -L /etc/ssl/certs && test -d /etc/ssl/certs").Run() == nil {
			paths = append(paths, "/etc/ssl/certs/tend-test.pem")
		}
		for _, p := range paths {
			h.apply(h.graph(`
file "x" {
  path    = "` + p + `"
  content = "x"
}`))
			if got := h.sh("cat " + p); got != "x" {
				t.Fatalf("%s: %q", p, got)
			}
			h.apply(h.graph(""))
			if h.exists(p) {
				t.Fatalf("%s not removed", p)
			}
		}
	})
}

func TestSymlinkMissingParent(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		applyWithoutParent(t, h, `
symlink "x" {
  path   = "/etc/tend-no-such-dir/x"
  target = "/etc/hostname"
}`)
		h.apply(h.graph(`
symlink "x" {
  path   = "/var/run/tend-test-link"
  target = "/etc/hostname"
}`))
		if got := h.sh("readlink /var/run/tend-test-link"); got != "/etc/hostname\n" {
			t.Fatalf("link: %q", got)
		}
		h.apply(h.graph(""))
		if h.root("test -L /var/run/tend-test-link").Run() == nil {
			t.Fatal("link not removed")
		}
	})
}

func TestDownloadMissingParent(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		// Nothing is fetched: the parent is checked first.
		applyWithoutParent(t, h, `
download "x" {
  url    = "https://example.invalid/x"
  path   = "/etc/tend-no-such-dir/x"
  sha256 = "`+strings.Repeat("0", 64)+`"
}`)
	})
}

func TestFileContentBase64(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		const path = "/etc/tend-b64"
		b64 := base64.StdEncoding.EncodeToString
		sum := func(b []byte) string {
			s := sha256.Sum256(b)
			return hex.EncodeToString(s[:])
		}
		hostSum := func(p string) string {
			s, _, _ := strings.Cut(h.sh("sha256sum "+p), " ")
			return s
		}
		cfg := func(attr, value string) *graph.Graph {
			return h.graph(`
file "b" {
  path = "` + path + `"
  ` + attr + ` = "` + value + `"
}`)
		}
		all := make([]byte, 256)
		for i := range all {
			all[i] = byte(i)
		}

		// A binary file: no text diff.
		p := h.apply(cfg("content_base64", b64(all)))
		if got := summary(p); got != "file.b:create" || p.Changes[0].TextDiff != "" {
			t.Fatalf("got %s %q", got, p.Changes[0].TextDiff)
		}
		if got := hostSum(path); got != sum(all) {
			t.Fatalf("sha256 %s, want %s", got, sum(all))
		}

		// A byte changed by hand is drift, and the next apply puts it back.
		h.sh(`printf 'Z' | dd of=` + path + ` bs=1 seek=10 conv=notrunc 2>/dev/null`)
		p = h.plan(cfg("content_base64", b64(all)))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "sha256" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg("content_base64", b64(all)))
		if got := hostSum(path); got != sum(all) {
			t.Fatalf("not fixed: sha256 %s", got)
		}

		// Text given as base64 gets a diff once both sides are text.
		h.apply(cfg("content_base64", b64([]byte("one\n"))))
		p = h.apply(cfg("content_base64", b64([]byte("two\n"))))
		if d := p.Changes[0].TextDiff; !strings.Contains(d, "-one") || !strings.Contains(d, "+two") {
			t.Fatalf("diff: %q", d)
		}
		// The same bytes as content: nothing to do, nothing changed.
		if p := h.plan(cfg("content", `two\n`)); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %+v", p)
		}

		// Removing a created one deletes it.
		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("file not deleted")
		}

		// Adopting an existing binary file.
		const adopted = "/etc/tend-b64-adopted"
		h.fixture(`printf '\000\001\377\376tend' > `+adopted+` && chmod 0600 `+adopted, "rm -f "+adopted)
		if got := summary(h.apply(h.graph(`
file "b" {
  path           = "` + adopted + `"
  content_base64 = "` + b64(all) + `"
}`))); got != "file.b:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := hostSum(adopted); got != sum(all) {
			t.Fatalf("sha256 %s", got)
		}
	})
}

func TestDirectoryMirrorPathChangesType(t *testing.T) {
	// A source path that becomes another kind of entry: the old record goes
	// first, so one apply converges, the paths under it included.
	cases := []struct {
		name          string
		before, after []string
		plan          string
	}{
		{"file to directory", []string{"f:x"}, []string{"f:x/in"},
			`file.app["x"]:delete directory.app_tree["x"]:create file.app["x/in"]:create`},
		{"directory to file", []string{"f:x/in"}, []string{"f:x"},
			`file.app["x/in"]:delete directory.app_tree["x"]:delete file.app["x"]:create`},
		{"link to file", []string{"f:t", "l:x:t"}, []string{"f:t", "f:x"},
			`symlink.app["x"]:delete file.app["x"]:create`},
		{"file to link", []string{"f:t", "f:x"}, []string{"f:t", "l:x:t"},
			`file.app["x"]:delete symlink.app["x"]:create`},
		{"directory to link", []string{"f:t", "f:x/in"}, []string{"f:t", "l:x:t"},
			`file.app["x/in"]:delete directory.app_tree["x"]:delete symlink.app["x"]:create`},
		{"link to directory", []string{"f:t", "l:x:t"}, []string{"f:t", "f:x/in"},
			`symlink.app["x"]:delete directory.app_tree["x"]:create file.app["x/in"]:create`},
	}
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dest := h.scratch("mirror") + "/app"
		for _, c := range cases {
			src := t.TempDir()
			mirrorSource(t, src, c.before...)
			h.apply(h.graph(mirrorConfig(src, dest, true)))
			if err := os.RemoveAll(src); err != nil {
				t.Fatal(err)
			}
			mirrorSource(t, src, c.after...)
			if got := summary(h.apply(h.graph(mirrorConfig(src, dest, true)))); got != c.plan {
				t.Errorf("%s: got  %s\nwant %s", c.name, got, c.plan)
			}
			checkMirror(t, h, src, dest)
			h.apply(h.graph(""))
			if h.exists(dest) {
				t.Fatalf("%s: left behind: %s", c.name, h.sh("find "+dest))
			}
		}
	})
}

func TestDirectoryBecomesALinkAsItsFileMoves(t *testing.T) {
	// A directory gives way to a link, and the file in it moves: to the
	// directory the link leads to, or elsewhere. The old file is removed
	// while its path is still the old one, never through the link: there it
	// is the new file, or one tend does not manage.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("moves")
		before := `
directory "old" {
  path = "` + dir + `/tend-old"
}

file "conf" {
  path    = "${directory.old.path}/app.conf"
  content = "port = 8080"
}`
		h.apply(h.graph(before))
		p := h.apply(h.graph(`
directory "new" {
  path = "` + dir + `/tend-new"
}

symlink "old" {
  path   = "` + dir + `/tend-old"
  target = directory.new.path
}

file "conf" {
  path    = "${directory.new.path}/app.conf"
  content = "port = 8080"
}`))
		if got := summary(p); got != "directory.new:create directory.old:delete symlink.old:create file.conf:replace" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + dir + "/tend-old/app.conf"); got != "port = 8080" {
			t.Fatalf("file: %q", got)
		}
		h.apply(h.graph(""))

		h.sh("mkdir " + dir + "/tend-new && printf theirs > " + dir + "/tend-new/app.conf")
		h.apply(h.graph(before))
		h.apply(h.graph(`
symlink "old" {
  path   = "` + dir + `/tend-old"
  target = "` + dir + `/tend-new"
}

file "conf" {
  path    = "` + dir + `/tend-moved"
  content = "port = 8080"
}`))
		if got := h.sh("cat " + dir + "/tend-old/app.conf " + dir + "/tend-moved"); got != "theirsport = 8080" {
			t.Fatalf("files: %q", got)
		}
	})
}

func TestSymlinkLeadsElsewhereAsItsFileMoves(t *testing.T) {
	// A link leads elsewhere, and the file that was managed through it
	// moves: to the link's new target, or elsewhere. The old file is removed
	// while the link still leads to it.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("moves")
		cfg := func(target, path string) *graph.Graph {
			return h.graph(`
symlink "cur" {
  path   = "` + dir + `/tend-cur"
  target = "` + target + `"
}

file "conf" {
  path       = "` + path + `"
  content    = "port = 8080"
  depends_on = [symlink.cur]
}`)
		}
		h.sh("mkdir " + dir + "/tend-rev-1 " + dir + "/tend-rev-2")
		h.apply(cfg(dir+"/tend-rev-1", dir+"/tend-cur/conf"))
		if got := summary(h.apply(cfg(dir+"/tend-rev-2", dir+"/tend-rev-2/conf"))); got != "symlink.cur:update file.conf:replace" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + dir + "/tend-cur/conf; ls -A " + dir + "/tend-rev-1"); got != "port = 8080" {
			t.Fatalf("files: %q", got)
		}
		h.apply(h.graph(""))

		h.sh("printf theirs > " + dir + "/tend-rev-2/conf")
		h.apply(cfg(dir+"/tend-rev-1", dir+"/tend-cur/conf"))
		h.apply(cfg(dir+"/tend-rev-2", dir+"/tend-moved"))
		if got := h.sh("cat " + dir + "/tend-cur/conf " + dir + "/tend-moved; ls -A " + dir + "/tend-rev-1"); got != "theirsport = 8080" {
			t.Fatalf("files: %q", got)
		}
	})
}

func TestDirectoryMirrorMovesIntoItself(t *testing.T) {
	// The old destination's removal keeps the new one, which is inside it;
	// the other way round, the new one adopts the parent the old one made.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("mirror")
		h.findutils()
		src := t.TempDir()
		mirrorSource(t, src, "f:a.conf", "f:sub/b.conf", "l:l:a.conf")
		h.apply(h.graph(mirrorConfig(src, dir+"/tend-nest", true)))
		h.sh("touch " + dir + "/tend-nest/sub/stray")
		h.apply(h.graph(mirrorConfig(src, dir+"/tend-nest/v2", true)))
		if got := h.sh("find " + dir + "/tend-nest -mindepth 1 -maxdepth 1"); got != dir+"/tend-nest/v2\n" {
			t.Fatalf("old mirror left: %s", got)
		}
		checkMirror(t, h, src, dir+"/tend-nest/v2")
		h.apply(h.graph(""))
		if got := h.sh("ls -A " + dir + "/tend-nest"); got != "" {
			t.Fatalf("left: %q", got)
		}
		h.sh("rmdir " + dir + "/tend-nest")

		h.apply(h.graph(mirrorConfig(src, dir+"/tend-up/v1", true)))
		h.apply(h.graph(mirrorConfig(src, dir+"/tend-up", true)))
		checkMirror(t, h, src, dir+"/tend-up")
		h.apply(h.graph(removed("directory.app", "delete")))
		if h.exists(dir + "/tend-up") {
			t.Fatal("not deleted")
		}
	})
}

func TestDirectoryMirrorAdoptedLeavesPurging(t *testing.T) {
	// Adopted entries of every kind leave a purging mirror, an adopted
	// directory holding a created file among them: one apply forgets them,
	// then purges them, as it does one that is deleted.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dest := h.scratch("mirror")
		h.sh("mkdir -p " + dest + "/olddir && echo orig > " + dest + "/f && ln -s /etc " + dest + "/l1 && ln -s /etc " + dest + "/l2")
		src := t.TempDir()
		mirrorSource(t, src, "f:f", "f:olddir/x", "l:l1:f", "l:l2:f", "f:stay")
		h.apply(h.graph(mirrorConfig(src, dest, true)))
		for _, n := range []string{"f", "olddir", "l1", "l2"} {
			if err := os.RemoveAll(filepath.Join(src, n)); err != nil {
				t.Fatal(err)
			}
		}
		g := h.graph(mirrorConfig(src, dest, true) + removed(`file.app["f"]`, "forget") + removed(`symlink.app["l1"]`, "delete") +
			removed(`symlink.app["l2"]`, "forget") + removed(`directory.app_tree["olddir"]`, "forget"))
		p := h.plan(g)
		// In reverse of the order they were adopted, and olddir after what
		// is in it.
		want := `symlink.app["l2"]:forget symlink.app["l1"]:delete file.app["olddir/x"]:delete file.app["f"]:forget ` +
			`directory.app_tree["olddir"]:forget directory.app:update`
		if got := summary(p); got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
		if d := p.Changes[len(p.Changes)-1].Diff; len(d) != 1 || fmt.Sprint(d[0].Old) != "[f l2 olddir]" {
			t.Fatalf("diff: %+v", d)
		}
		h.apply(g)
		if got := h.sh("ls -A " + dest); got != "stay\n" {
			t.Fatalf("left: %q", got)
		}
	})
}

func TestDirectoryPurgesAdoptedDirectoryLeaving(t *testing.T) {
	// An adopted directory with a created file in it leaves a purging
	// directory: the file is deleted, the directory forgotten and purged.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		purged := h.scratch("purge")
		h.sh("mkdir -p " + purged + "/olddir")
		dir := `
directory "d" {
  path            = "` + purged + `"
  purge_unmanaged = true
}`
		h.apply(h.graph(dir + `
directory "old" {
  path = "${directory.d.path}/olddir"
}
file "x" {
  path    = "${directory.old.path}/x"
  content = "x"
}`))
		g := h.graph(dir + removed("directory.old", "forget"))
		if got := summary(h.plan(g)); got != "file.x:delete directory.old:forget directory.d:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(g)
		if got := h.sh("ls -A " + purged); got != "" {
			t.Fatalf("left: %q", got)
		}
	})
}

// failedApply applies g, which must fail.
func failedApply(t *testing.T, h *host, g *graph.Graph) {
	t.Helper()
	if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err == nil {
		t.Fatal("apply did not fail")
	}
}

func TestFileLifecycleKeptAfterAFailedApply(t *testing.T) {
	// A lifecycle that changes nothing on the host is committed with the
	// record: a later resource that fails does not undo it.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("lifecycle")
		a := func(lc string) string {
			return `
file "a" {
  path    = "` + dir + `/tend-lc-a"
  content = "a"
` + lc + `
}`
		}
		b := `
file "b" {
  path    = "` + dir + `/tend-lc-b"
  content = "b"
}`
		h.apply(h.graph(a("")))
		// prevent_destroy on a; b is created, then c is refused by its
		// validate.
		failedApply(t, h, h.graph(a("lifecycle {\n  prevent_destroy = true\n}")+b+`
file "c" {
  path       = "`+dir+`/tend-lc-c"
  content    = "c"
  validate   = "false %s"
  depends_on = [file.b]
}`))
		if got := h.sh("cat " + dir + "/tend-lc-b"); got != "b" {
			t.Fatalf("b: %q", got)
		}
		_, err := h.target.Plan(context.Background(), h.graph(b))
		if err == nil || err.Error() != "file.a: removed from config, but it has prevent_destroy" {
			t.Fatalf("plan without file.a: err = %v", err)
		}
		h.apply(h.graph(a("") + b))
		h.apply(h.graph(""))
	})
}

func TestDirectoryForgetKeptAfterAFailedApply(t *testing.T) {
	// The same with on_remove = "forget", for a directory that holds data:
	// its removal forgets it. It holds too when the resource that fails
	// comes first, so that the apply never reaches the directory.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("lifecycle")
		cfg := func(attrs, failing string) *graph.Graph {
			return h.graph(`
directory "data" {
  path = "` + dir + `/tend-lc-data"
` + attrs + `
}
` + failing)
		}
		failing := func(attrs string) string {
			return `
file "c" {
  path     = "` + dir + `/tend-lc-c"
  content  = "c"
  validate = "false %s"
` + attrs + `
}`
		}
		const forget = `
  lifecycle {
    on_remove = "forget"
  }`
		for _, g := range []*graph.Graph{
			cfg(forget, failing("  depends_on = [directory.data]")),
			cfg("  depends_on = [file.c]"+forget, failing("")),
		} {
			h.sh("rm -rf " + dir + "/tend-lc-data")
			h.apply(cfg("", ""))
			h.sh("echo precious > " + dir + "/tend-lc-data/db")
			failedApply(t, h, g)
			if got := summary(h.apply(h.graph(""))); got != "directory.data:forget" {
				t.Fatalf("removal: %s", got)
			}
			if got := h.sh("cat " + dir + "/tend-lc-data/db"); got != "precious\n" {
				t.Fatalf("data: %q", got)
			}
		}
	})
}

func TestDirectoryMirrorKeepsExcludedHostFiles(t *testing.T) {
	// What a Python program writes beside the mirrored modules matches
	// purge_exclude: it is neither purged nor shown as changed outside
	// tend. A stray file still is.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dest := h.scratch("mirror") + "/app"
		h.findutils()
		src := t.TempDir()
		mirrorSource(t, src, "f:app.py", "f:pkg/mod.py", "f:__pycache__/app.cpython-312.pyc")
		g := h.graph(mirrorConfig(src, dest, true))
		h.apply(g)
		h.sh("mkdir -p " + dest + "/__pycache__ " + dest + "/pkg/__pycache__ && touch " + dest +
			"/__pycache__/app.cpython-312.pyc " + dest + "/pkg/__pycache__/mod.cpython-312.pyc")
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("after the program ran: %s, drift %+v", summary(p), p.Drift)
		}
		h.sh("touch " + dest + "/pkg/stray")
		p := h.plan(g)
		if got := summary(p); got != `directory.app_tree["pkg"]:update` || len(p.Drift) != 1 ||
			fmt.Sprint(p.Drift[0].Diff[0].New) != "[stray]" {
			t.Fatalf("stray: %s, drift %+v", got, p.Drift)
		}
		h.apply(g)
		if got := h.sh("cd " + dest + " && find . | LC_ALL=C sort | tr '\\n' ' '"); got !=
			". ./__pycache__ ./__pycache__/app.cpython-312.pyc ./app.py ./pkg ./pkg/__pycache__ ./pkg/__pycache__/mod.cpython-312.pyc ./pkg/mod.py " {
			t.Fatalf("host: %s", got)
		}
		h.apply(h.graph(""))
		if h.exists(dest) {
			t.Fatal("left behind")
		}
	})
}

func TestDirectoryMirrorAdoptedLinkChangesType(t *testing.T) {
	// A link that was there becomes a file or a directory in the source:
	// once its removal is decided, one apply converges.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dest := h.scratch("mirror") + "/app"
		for entry, want := range map[string]string{
			"f:x":    `symlink.app["x"]:delete file.app["x"]:create`,
			"f:x/in": `symlink.app["x"]:delete directory.app_tree["x"]:create file.app["x/in"]:create`,
		} {
			h.sh("mkdir -p " + dest + " && ln -s /etc " + dest + "/x")
			src := t.TempDir()
			mirrorSource(t, src, "f:t", "l:x:t")
			if got := summary(h.apply(h.graph(mirrorConfig(src, dest, false)))); !strings.Contains(got, `symlink.app["x"]:create(adopt)`) {
				t.Fatalf("got %s", got)
			}
			os.Remove(filepath.Join(src, "x"))
			mirrorSource(t, src, entry)
			cfg := mirrorConfig(src, dest, false)
			h.undecided(h.graph(cfg), `symlink.app["x"]`)
			if got := summary(h.apply(h.graph(cfg + removed(`symlink.app["x"]`, "delete")))); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			checkMirror(t, h, src, dest)
			h.apply(h.graph(removed("directory.app", "delete")))
			if h.exists(dest) {
				t.Fatal("not deleted")
			}
		}
	})
}

func TestDirectoryReplaceKeepsAnothersPath(t *testing.T) {
	// a moves from x to y while b takes x: b goes on with the record of x,
	// and the host keeps x.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("take")
		h.apply(h.graph(`
directory "a" {
  path = "` + dir + `/tend-take-x"
}`))
		g := h.graph(`
directory "a" {
  path = "` + dir + `/tend-take-y"
}
directory "b" {
  path = "` + dir + `/tend-take-x"
}`)
		if got := summary(h.apply(g)); got != "directory.a:create directory.b:move" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("ls -d " + dir + "/tend-take-x " + dir + "/tend-take-y | tr '\\n' ' '"); got != dir+"/tend-take-x "+dir+"/tend-take-y " {
			t.Fatalf("host: %s", got)
		}
		h.apply(h.graph(""))
		if h.exists(dir+"/tend-take-x") || h.exists(dir+"/tend-take-y") {
			t.Fatal("left behind")
		}
	})
}

func TestFileReplaceKeepsAnothersPath(t *testing.T) {
	// The same for an adopted file: b goes on with the record of x, so
	// removing b needs a decision.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("take")
		h.sh("printf original > " + dir + "/tend-take-f")
		h.apply(h.graph(`
file "a" {
  path    = "` + dir + `/tend-take-f"
  content = "a"
}`))
		g := h.graph(`
file "a" {
  path    = "` + dir + `/tend-take-g"
  content = "a"
}
file "b" {
  path    = "` + dir + `/tend-take-f"
  content = "b"
}`)
		p := h.apply(g)
		if got := summary(p); got != "file.a:create file.b:update" || p.Changes[1].MovedFrom != "file.a" {
			t.Fatalf("got %s %+v", got, p.Changes)
		}
		if got := h.sh("cat " + dir + "/tend-take-f " + dir + "/tend-take-g"); got != "ba" {
			t.Fatalf("host: %q", got)
		}
		h.undecided(h.graph(""), "file.b")
		h.apply(h.graph(removed("file.b", "delete")))
		if h.exists(dir+"/tend-take-f") || h.exists(dir+"/tend-take-g") {
			t.Fatal("left behind")
		}
	})
}

// purgedReplace is a purging directory at dir with a file in it at name,
// with more in the file's block.
func purgedReplace(h *host, dir, name, more string) *graph.Graph {
	return h.graph(`
directory "d" {
  path            = "` + dir + `"
  purge_unmanaged = true
}
file "f" {
  path    = "${directory.d.path}/` + name + `"
  content = "f"
` + more + `
}`)
}

func TestDirectoryPurgeFileReplacedInside(t *testing.T) {
	// A created file in a purging directory gets a new path: its old path
	// is left to the replaced record, which deletes it, so the directory
	// was not changed outside tend.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("purge") + "/d"
		h.apply(purgedReplace(h, dir, "a", ""))
		g := purgedReplace(h, dir, "b", "")
		p := h.plan(g)
		if got := summary(p); got != "file.f:replace" || p.HasDrift() {
			t.Fatalf("got %s, drift %+v", got, p.Drift)
		}
		h.apply(g)
		if got := h.sh("ls -A " + dir); got != "b\n" {
			t.Fatalf("host: %q", got)
		}
		h.apply(h.graph(""))
	})
}

func TestDirectoryPurgeAdoptedFileReplacedInside(t *testing.T) {
	// The same for an adopted file whose old path is forgotten: that goes
	// before the purge runs, so one apply converges.
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("purge")
		h.sh("printf orig > " + dir + "/a")
		h.apply(purgedReplace(h, dir, "a", ""))
		h.undecided(purgedReplace(h, dir, "b", ""), "file.f")
		g := purgedReplace(h, dir, "b", "  lifecycle {\n    on_remove = \"forget\"\n  }")
		if got := summary(h.plan(g)); got != "directory.d:update file.f:replace" {
			t.Fatalf("got %s", got)
		}
		h.apply(g)
		if got := h.sh("ls -A " + dir); got != "b\n" {
			t.Fatalf("host: %q", got)
		}
	})
}
