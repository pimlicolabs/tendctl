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

// ignoredAttr is an attribute of a type, for ignoredPairs.
type ignoredAttr struct {
	name string // as observed
	// base and next are its lines in the config, before and after a change.
	base, next string
	// hand changes it by hand on the resource at $p.
	hand string
	// show prints it, for the resource at $p.
	show string
}

// ignoredPairs has, for each two of attrs, a resource of typ that ignores the
// first and whose config then changes the second. The first is changed by hand
// before, and must stay as it was made, while the second is changed and the
// others stay. A plan can show those of along too: they change with one of attrs.
func ignoredPairs(h *host, dir, typ string, attrs []ignoredAttr, along ...string) {
	h.t.Helper()
	cfg := func(changed bool) *graph.Graph {
		var src strings.Builder
		for _, a := range attrs {
			for _, b := range attrs {
				if a.name == b.name {
					continue
				}
				id := a.name + "-" + b.name
				fmt.Fprintf(&src, "%s %q {\n  path = \"%s/%s\"\n", typ, id, dir, id)
				for _, x := range attrs {
					line := x.base
					if changed && x.name == b.name {
						line = x.next
					}
					src.WriteString("  " + line + "\n")
				}
				fmt.Fprintf(&src, "  lifecycle {\n    ignore_changes = [%q]\n  }\n}\n", a.name)
			}
		}
		return h.graph(src.String())
	}
	show := func(id string) []string {
		var cmds []string
		for _, x := range attrs {
			cmds = append(cmds, "echo $("+x.show+")")
		}
		return strings.Split(strings.TrimSuffix(h.sh("p="+dir+"/"+id+"; "+strings.Join(cmds, "; ")), "\n"), "\n")
	}
	h.apply(cfg(false))
	before := map[string][]string{}
	for _, a := range attrs {
		for _, b := range attrs {
			if a.name != b.name {
				id := a.name + "-" + b.name
				was := show(id)
				h.sh(strings.ReplaceAll(a.hand, "$p", dir+"/"+id))
				before[id] = show(id)
				if slices.Equal(was, before[id]) {
					h.t.Fatalf("%s %s: nothing changed by hand", typ, id)
				}
			}
		}
	}
	if p := h.plan(cfg(false)); !p.Empty() {
		h.t.Fatalf("%s: not ignored: %s", typ, summary(p))
	}
	p := h.apply(cfg(true))
	diffs := map[string][]engine.FieldDiff{}
	for _, ch := range p.Changes {
		diffs[ch.Address] = slices.DeleteFunc(ch.Diff, func(d engine.FieldDiff) bool { return slices.Contains(along, d.Attr) })
	}
	for i, a := range attrs {
		for j, b := range attrs {
			if i == j {
				continue
			}
			id := a.name + "-" + b.name
			if d := diffs[typ+"."+id]; len(d) != 1 || d[0].Attr != b.name {
				h.t.Errorf("%s %s: planned %+v", typ, id, d)
			}
			for k, now := range show(id) {
				if (now != before[id][k]) != (k == j) {
					h.t.Errorf("%s with %s ignored, once %s changed: %s is %q, was %q", typ, a.name, b.name, attrs[k].name, now, before[id][k])
				}
			}
		}
	}
	h.apply(h.graph(""))
}

// ignoredMeta are the attributes files and directories share, a directory's
// with the x bits.
func ignoredMeta(h *host, x int) []ignoredAttr {
	next, hand := "mail", "bin"
	if h.mac {
		next, hand = "_lp", "_www" // each is a user and a group
	}
	return []ignoredAttr{
		{"mode", fmt.Sprintf(`mode = "%04o"`, 0o640|x), fmt.Sprintf(`mode = "%04o"`, 0o600|x&0o700), fmt.Sprintf("chmod %04o $p", 0o604|x), "stat -c %a $p"},
		{"owner", `owner = "daemon"`, `owner = "` + next + `"`, "chown " + hand + " $p", "stat -c %U $p"},
		{"group", `group = "daemon"`, `group = "` + next + `"`, "chgrp " + hand + " $p", "stat -c %G $p"},
	}
}

// ignoredFlags are the attributes that only Linux has.
func ignoredFlags(h *host) []ignoredAttr {
	if h.mac {
		return nil
	}
	attrFlags(h, "/etc") // installs lsattr
	return []ignoredAttr{{"attributes", `attributes = ["nodump"]`, `attributes = []`, "chattr +A $p", "lsattr -d $p | cut -d' ' -f1 | tr -cd dA"}}
}

// Changing one attribute keeps what was done by hand to another one that
// ignore_changes lists.
func TestFileKeepsIgnoredAttributes(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		ignoredPairs(h, h.scratch("ignored"), "file", slices.Concat(ignoredMeta(h, 0), ignoredFlags(h),
			[]ignoredAttr{{"sha256", `content = "one"`, `content = "two"`, "printf hand > $p", "cat $p"}}))
	})
}

func TestDirectoryKeepsIgnoredAttributes(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		purged := h.scratch("ignored-purge") + "/d"
		ignoredPairs(h, h.scratch("ignored"), "directory", append(ignoredMeta(h, 0o111), ignoredFlags(h)...))

		// Entries that nothing manages stay, when they are ignored, through a
		// change of the rest.
		cfg := func(mode string) *graph.Graph {
			return h.graph(`
directory "d" {
  path            = "` + purged + `"
  mode            = "` + mode + `"
  purge_unmanaged = true
  lifecycle {
    ignore_changes = ["unmanaged"]
  }
}`)
		}
		h.apply(cfg("0755"))
		h.sh("touch " + purged + "/by-hand")
		h.apply(cfg("0750"))
		if got := h.sh("stat -c %a " + purged + "; ls " + purged); got != "750\nby-hand\n" {
			t.Fatalf("got %q", got)
		}
	})
}

// A list that the config begins to set to none is applied, though it is
// ignored: that is a change in the config. Then it is left alone.
func TestIgnoredListSetToNone(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		attrFlags(h, "/etc") // installs lsattr
		const file, dir = "/etc/tend-ignored-none", "/opt/tend-ignored-none"
		cfg := func(groups, attributes string) *graph.Graph {
			return h.graph(`
user "u" {
  name = "tend-u-none"
  ` + groups + `
  lifecycle {
    ignore_changes = ["groups"]
  }
}
file "f" {
  path    = "` + file + `"
  content = "f"
  ` + attributes + `
  lifecycle {
    ignore_changes = ["attributes"]
  }
}
directory "d" {
  path = "` + dir + `"
  ` + attributes + `
  lifecycle {
    ignore_changes = ["attributes"]
  }
}`)
		}
		byHand := func() { h.sh("usermod -G mail tend-u-none && chattr +d " + file + " " + dir) }
		h.apply(cfg("", ""))
		byHand()
		none := cfg("groups = []", "attributes = []")
		h.apply(none)
		if got := uaGroups(h, "tend-u-none"); got != "" {
			t.Errorf("groups %q", got)
		}
		attrCheck(h, file, "", "d")
		attrCheck(h, dir, "", "d")
		byHand()
		if p := h.plan(none); !p.Empty() || p.HasDrift() {
			t.Errorf("not ignored: %s %+v", summary(p), p.Drift)
		}
		h.apply(h.graph(""))
	})
}

// What an earlier resource of the same apply does to an attribute that
// ignore_changes lists stays too, when there was nothing of it yet as the plan
// was made.
func TestIgnoredChangesMadeInTheApply(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		scratch := h.scratch("ignored")
		dir, app := scratch+"/dir", scratch+"/app"
		source, sum := putArchive(h, "ignored-late.tar", tarOf(t, []archiveEntry{
			{name: "conf", mode: 0o644, body: "conf"},
			{name: "deleted", mode: 0o644, body: "deleted"},
		}))
		cfg := func(mode, owner, rest, after string) *graph.Graph {
			return h.graph(rest + `
directory "d" {
  path            = "` + dir + `"
  mode            = "` + mode + `"
  purge_unmanaged = true
  depends_on      = [` + after + `]
  lifecycle {
    ignore_changes = ["unmanaged"]
  }
}
` + archiveBlock("app", app, source, sum, 0, `owner = "`+owner+`"`, "depends_on = ["+after+"]", "lifecycle {\n    ignore_changes = [\"changed\"]\n  }"))
		}
		h.apply(cfg("0755", "root", "", ""))
		p := h.apply(cfg("0750", "daemon", `
exec "make" {
  command = "touch `+dir+`/report && printf edited > `+app+`/conf && rm `+app+`/deleted"
  creates = "`+dir+`/report"
  undo    = "true"
}
`, "exec.make"))
		if got := summary(p); got != "exec.make:create directory.d:update archive.app:update" && got != "exec.make:create archive.app:update directory.d:update" {
			t.Errorf("got %s", got)
		}
		if got := h.sh("stat -c %a " + dir + "; ls " + dir + "; cd " + app + "; ls; cat conf; stat -c ' %U' conf"); got != "750\nreport\nconf\nedited daemon\n" {
			t.Errorf("got %q", got)
		}
		h.apply(h.graph(""))
	})
}

// The text diff of a plan holds what the apply writes: not a file's content
// that was changed by hand and is ignored, but a change of the config to it.
func TestFileIgnoredContentIsNotPreviewed(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		path := h.scratch("ignored") + "/conf"
		cfg := func(content, mode, extra string) *graph.Graph {
			return h.graph(`
file "app" {
  path    = "` + path + `"
  content = "` + content + `"
  mode    = "` + mode + `"
  ` + extra + `
  lifecycle {
    ignore_changes = ["sha256"]
  }
}`)
		}
		const four, eight = "workers = 4\\n", "workers = 8\\n"
		h.apply(cfg(four, "0640", ""))
		h.sh("echo workers = 16 > " + path)
		if ch := h.plan(cfg(four, "0600", "sensitive = true")).Changes; len(ch) != 1 || ch[0].Sensitive || ch[0].TextDiff != "" {
			t.Errorf("sensitive: %+v", ch)
		}
		p := h.apply(cfg(four, "0600", ""))
		if got := heDiffAttrs(p.Changes[0].Diff); !slices.Equal(got, []string{"mode"}) || p.Changes[0].TextDiff != "" {
			t.Errorf("mode: %q, text diff:\n%s", got, p.Changes[0].TextDiff)
		}
		if got := h.sh("stat -c %a " + path + "; cat " + path); got != "600\nworkers = 16\n" {
			t.Errorf("got %q", got)
		}
		p = h.apply(cfg(eight, "0600", ""))
		if d := p.Changes[0].TextDiff; !strings.Contains(d, "-workers = 16\n+workers = 8\n") {
			t.Errorf("content: text diff:\n%s", d)
		}
		if got := h.sh("cat " + path); got != "workers = 8\n" {
			t.Errorf("got %q", got)
		}
		h.apply(h.graph(""))
	})
}

func TestDownloadKeepsIgnoredAttributes(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		h.install("ca-certificates")
		dir := h.scratch("ignored")
		cp := "cp -p"
		if h.mac {
			cp = "cp -pX" // without the extended attributes, where the URL is
		}
		pin := func(version, sum string) string {
			return `url = "https://raw.githubusercontent.com/junegunn/fzf/v` + version + `/CHANGELOG.md"
  sha256 = "` + sum + `"`
		}
		ignoredPairs(h, dir, "download", append(ignoredMeta(h, 0), ignoredAttr{"sha256",
			pin("0.56.3", "776c61c0d4299b9d446712311701295af037adbde7a5d0629ab4cf088cd83b95"), pin("0.57.0", "126e36a3402a6e66e8c5d0abfb8e54fad781f50acc7ad17c8c028e2510f8fa32"), "printf hand > $p", "sha256sum < $p"}), "url")

		// Without a hash, the content is known by where it came from, which a
		// file put there by hand does not say.
		ignoredPairs(h, dir, "download", append(ignoredMeta(h, 0), ignoredAttr{"url",
			`url = "https://raw.githubusercontent.com/junegunn/fzf/v0.56.3/CHANGELOG.md"`,
			`url = "https://raw.githubusercontent.com/junegunn/fzf/v0.57.0/CHANGELOG.md"`,
			cp + " $p $p.new && printf hand > $p.new && mv $p.new $p", "sha256sum < $p"}))
	})
}

// A new archive, owner or group leaves entries changed by hand as they are,
// when that is ignored, but for the owner and group.
func TestArchiveKeepsIgnoredChanges(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("ignored") + "/app"
		h.findutils()
		tree := func(version string) []byte {
			return tarOf(t, []archiveEntry{
				{name: "app/bin/tool", mode: 0o755, body: "tool " + version},
				{name: "app/conf", mode: 0o640, body: "conf " + version},
				{name: "app/deleted", mode: 0o644, body: "deleted " + version},
				{name: "app/plain", mode: 0o644, body: "plain " + version},
			})
		}
		v1, sum1 := putArchive(h, "ignored-1.tar", tree("1"))
		v2, sum2 := putArchive(h, "ignored-2.tar", tree("2"))
		cfg := func(source, sum, owner, group string, strip int) *graph.Graph {
			return h.graph(archiveBlock("app", dir, source, sum, strip, `owner = "`+owner+`"`, `group = "`+group+`"`,
				"lifecycle {\n    ignore_changes = [\"changed\"]\n  }"))
		}
		next := "mail"
		if h.mac {
			next = "_lp" // a user and a group
		}
		list := func() string {
			return h.sh("cd " + dir + " && for f in $(find . -type f | LC_ALL=C sort); do echo \"$f $(stat -c '%a %U %G' $f) $(cat $f)\"; done")
		}
		h.apply(cfg(v1, sum1, "daemon", "daemon", 1))
		h.sh("cd " + dir + " && printf 'by hand' > conf && rm deleted && chmod 0700 bin/tool")
		if p := h.plan(cfg(v1, sum1, "daemon", "daemon", 1)); !p.Empty() {
			t.Fatalf("not ignored: %s", summary(p))
		}
		for _, tc := range []struct {
			g    *graph.Graph
			attr string
			want string
		}{
			{cfg(v1, sum1, next, "daemon", 1), "owner", "./bin/tool 700 mail daemon tool 1\n./conf 640 mail daemon by hand\n./plain 644 mail daemon plain 1\n"},
			{cfg(v1, sum1, next, next, 1), "group", "./bin/tool 700 mail mail tool 1\n./conf 640 mail mail by hand\n./plain 644 mail mail plain 1\n"},
			{cfg(v2, sum2, next, next, 1), "sha256", "./bin/tool 700 mail mail tool 2\n./conf 640 mail mail by hand\n./plain 644 mail mail plain 2\n"},
		} {
			p := h.apply(tc.g)
			if d := p.Changes[0].Diff; len(d) != 1 || d[0].Attr != tc.attr {
				t.Errorf("%s: planned %+v", tc.attr, d)
			}
			if got := strings.ReplaceAll(list(), next, "mail"); got != tc.want {
				t.Errorf("%s:\n%s\nwant\n%s", tc.attr, got, tc.want)
			}
		}
		// Edited entries the new layout has no place for stay as well.
		h.apply(cfg(v2, sum2, next, next, 0))
		if got, want := strings.ReplaceAll(list(), next, "mail"), "./app/bin/tool 755 mail mail tool 2\n./app/conf 640 mail mail conf 2\n./app/deleted 644 mail mail deleted 2\n./app/plain 644 mail mail plain 2\n./bin/tool 700 mail mail tool 2\n./conf 640 mail mail by hand\n"; got != want {
			t.Errorf("strip_components:\n%s\nwant\n%s", got, want)
		}
	})
}

// An archive puts its own back where another resource leaves the config, also
// when it ignores what was changed by hand: that removal is tend's.
func TestArchiveTakesBackWhenChangesAreIgnored(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("ignored") + "/app"
		tree := func(version string) []byte {
			return tarOf(t, []archiveEntry{
				{name: "conf", mode: 0o644, body: "conf " + version},
				{name: "deleted", mode: 0o644, body: "deleted " + version},
				{name: "logs", mode: 0o644, body: "logs " + version},
				{name: "x", mode: 0o644, body: "x " + version},
			})
		}
		v1, sum1 := putArchive(h, "ignored-back-1.tar", tree("1"))
		v2, sum2 := putArchive(h, "ignored-back-2.tar", tree("2"))
		cfg := func(source, sum, others string) *graph.Graph {
			return h.graph(archiveBlock("app", dir, source, sum, 0, "lifecycle {\n    ignore_changes = [\"changed\"]\n  }") + others)
		}
		conf := `
file "conf" {
  path    = "` + dir + `/conf"
  content = "ours"
}
`
		logs := `
symlink "logs" {
  path   = "` + dir + `/logs"
  target = "/var/log"
}
`
		check := func(p *engine.Plan, plan, want string) {
			t.Helper()
			if got := summary(p); got != plan || p.HasDrift() {
				t.Errorf("got %s, drift %+v; want %s", got, p.Drift, plan)
			}
			if got := h.sh("cd " + dir + " && for f in *; do echo \"$f: $(cat $f 2>/dev/null)\"; done"); got != want {
				t.Errorf("%s:\n%s\nwant\n%s", plan, got, want)
			}
		}
		h.apply(cfg(v1, sum1, conf+logs))
		h.sh("rm " + dir + "/deleted")
		if p := h.plan(cfg(v1, sum1, conf+logs)); !p.Empty() {
			t.Fatalf("not ignored: %s", summary(p))
		}
		// With a new archive, and without one.
		check(h.apply(cfg(v2, sum2, conf)), "symlink.logs:delete archive.app:update", "conf: ours\nlogs: logs 2\nx: x 2\n")
		check(h.apply(cfg(v2, sum2, "")), "file.conf:delete archive.app:update", "conf: conf 2\nlogs: logs 2\nx: x 2\n")
		h.apply(h.graph(""))
	})
}

// Locks set by hand are lifted for a change of the rest, and set again.
func TestIgnoredLocksStay(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		cfg := func(content, mode string) *graph.Graph {
			return h.graph(`
file "f" {
  path       = "/etc/tend-ignored-lock"
  content    = "` + content + `"
  attributes = ["nodump"]
  lifecycle {
    ignore_changes = ["attributes"]
  }
}

directory "d" {
  path       = "/etc/tend-ignored-lock.d"
  mode       = "` + mode + `"
  attributes = []
  lifecycle {
    ignore_changes = ["attributes"]
  }
}`)
		}
		h.apply(cfg("one", "0755"))
		h.sh("chattr +i /etc/tend-ignored-lock /etc/tend-ignored-lock.d")
		if got := summary(h.apply(cfg("two", "0700"))); attrSorted(got) != "directory.d:update file.f:update" {
			t.Fatalf("got %s", got)
		}
		attrCheck(h, "/etc/tend-ignored-lock", "id", "")
		attrCheck(h, "/etc/tend-ignored-lock.d", "i", "d")
		if got := h.sh("cat /etc/tend-ignored-lock; stat -c ' %a' /etc/tend-ignored-lock.d"); got != "two 700\n" {
			t.Fatalf("got %q", got)
		}
		h.apply(h.graph(""))
	})
}

// applyLate applies g, whose exec gives the host something that another
// resource ignores and the plan did not know of. It does not plan again, as
// h.apply does: that plan has a new desired value for it.
func applyLate(h *host, g *graph.Graph) {
	h.t.Helper()
	if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err != nil {
		h.t.Fatal(err)
	}
}

// lateExec is an exec whose command makes the file creates.
func lateExec(command, creates string) string {
	return fmt.Sprintf(`
exec "late" {
  command = %q
  creates = %q
  undo    = "true"
}
`, command, creates)
}
