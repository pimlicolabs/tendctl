package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// refused plans g, which must fail with want in the error.
func (h *host) refused(g *graph.Graph, want string) {
	h.t.Helper()
	if _, err := h.target.Plan(context.Background(), g); err == nil || !strings.Contains(err.Error(), want) {
		h.t.Fatalf("plan: %v, want %q", err, want)
	}
}

// Two resources of different types that write one file are refused: they
// would rewrite each other on every apply. A record of one of them whose
// path the other takes over leaves the other's file in place.
func TestTwoTypesWriteOneFile(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.supervisor()
		_, path := supervisorFiles(h, "tend-web")
		file := func(path, seconds string) string {
			return `
file "web" {
  path    = "` + path + `"
  content = "[program:tend-web]\ncommand=/bin/sleep ` + seconds + `\n"
  lifecycle {
    on_remove = "delete"
  }
}`
		}
		program := func(name string) string {
			return `
supervisor_program "web" {
  name    = "` + name + `"
  command = "/bin/sleep 5555"
  lifecycle {
    on_remove = "delete"
  }
}`
		}
		both := h.graph(file(path, "4444") + program("tend-web"))
		h.refused(both, "file.web and supervisor_program.web both manage "+path+": keep one")
		if h.exists(path) {
			t.Fatal("a refused plan wrote the file")
		}

		// From one type to the other in one apply.
		h.apply(h.graph(file(path, "4444")))
		h.refused(both, "both manage "+path)
		h.apply(h.graph(program("tend-web")))

		// The program takes the path of a file that moves: h.apply checks
		// that removing the file's old path, after that, leaves it alone.
		h.apply(h.graph(file(path, "4444")))
		h.apply(h.graph(file("/etc/tend-elsewhere", "4444") + program("tend-web")))
		if got := h.sh("cat " + path); !strings.Contains(got, "sleep 5555") {
			t.Fatalf("the program's file: %q", got)
		}
		if got := h.programStates("tend-web"); !slices.Equal(got, []string{"STARTING"}) && !slices.Equal(got, []string{"RUNNING"}) {
			t.Fatalf("states %q", got)
		}

		// The same the other way round: a program renamed while a file
		// takes its old path.
		h.apply(h.graph(program("tend-web")))
		h.apply(h.graph(file(path, "4444") + program("tend-web2")))
		if got := h.sh("cat " + path); !strings.Contains(got, "sleep 4444") {
			t.Fatalf("the file: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("not deleted")
		}
	})
}

// A file resource and a symlink or a download at one path are refused, and
// so is a file at a drop-in another type writes; a resource that edits part
// of the file is not.
func TestOneFileOneWriter(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		file := func(path string) string {
			return `
file "f" {
  path    = "` + path + `"
  content = "a\n"
}`
		}
		others := map[string]string{
			"/etc/tend-one": `
symlink "x" {
  path   = "/etc/tend-one"
  target = "/etc/hosts"
}`,
			"/etc/tend-two": `
download "x" {
  path = "/etc/tend-two"
  url  = "https://example.com/"
}`,
			"/etc/tend-three": `
directory "x" {
  path = "/etc/tend-three"
}`,
		}
		if !h.mac {
			others["/etc/sysctl.d/tend-vm.swappiness.conf"] = `
sysctl "x" {
  key   = "vm.swappiness"
  value = "10"
}`
			others["/etc/hostname"] = `
hostname "x" {
  name = "tend"
}`
		}
		for path, other := range others {
			h.refused(h.graph(file(path)+other), "both manage "+path+": keep one")
		}
		h.apply(h.graph(file("/etc/tend-one") + `
file_line "x" {
  path       = "/etc/tend-one"
  line       = "a"
  depends_on = [file.f]
}`))
	})
}

// A sysctl whose key changes leaves its old drop-in to the file resource
// that takes that over.
func TestDropInTakenOver(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		swappiness, pressure := strings.TrimSpace(h.sh("sysctl -n vm.swappiness")), strings.TrimSpace(h.sh("sysctl -n vm.vfs_cache_pressure"))
		// The file resource adopts the drop-in, so the end of the test leaves it.
		h.fixture("true", "rm -f /etc/sysctl.d/tend-vm.swappiness.conf && sysctl -w vm.swappiness="+swappiness+" vm.vfs_cache_pressure="+pressure)
		tuned := func(key string) string {
			return `
sysctl "x" {
  key   = "` + key + `"
  value = "77"
}`
		}
		h.apply(h.graph(tuned("vm.swappiness")))
		h.apply(h.graph(`
file "f" {
  path    = "/etc/sysctl.d/tend-vm.swappiness.conf"
  content = "# mine\n"
}` + tuned("vm.vfs_cache_pressure")))
		if got := h.sh("cat /etc/sysctl.d/tend-vm.swappiness.conf"); got != "# mine\n" {
			t.Fatalf("the drop-in: %q", got)
		}
	})
}

// Two resources that reach one file by two paths, one through a symlink, are
// refused. A resource that changes from one of the paths to the other goes
// on as it is.
func TestOneFileByTwoPaths(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		file := func(name, path, content string) string {
			return `
file "` + name + `" {
  path    = "` + path + `"
  content = "` + content + `"
  mode    = "0755"
}`
		}
		tool, legacy := "/usr/bin/tend-deploy-tool", "/bin/tend-deploy-tool"
		if h.mac {
			tool, legacy = "/private/etc/tend-deploy-tool", "/etc/tend-deploy-tool"
		}
		h.refused(h.graph(file("tool", tool, "new")+file("legacy", legacy, "old")),
			"file.tool and file.legacy both manage "+tool+", as "+tool+" and "+legacy+": use one path")
		h.refused(h.graph(file("tool", tool, "new")+`
file_line "x" {
  path = "`+legacy+`"
  line = "x"
}`), "use one path")
		if h.exists(tool) {
			t.Fatal("a refused plan wrote the file")
		}

		h.apply(h.graph(file("tool", legacy, "new")))
		inode := h.sh("stat -c %i " + tool)
		if p := h.apply(h.graph(file("tool", tool, "new"))); !p.Empty() || !slices.Equal(p.Unrecorded, []string{"file.tool"}) {
			t.Fatalf("another path of the same file: %s", summary(p))
		}
		if got := summary(h.apply(h.graph(file("renamed", legacy, "new")))); got != "file.renamed:move" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c %i " + tool); got != inode {
			t.Fatal("the file was written again")
		}
		h.apply(h.graph(""))
		if h.exists(tool) {
			t.Fatal("not deleted")
		}
	})
}

// Two blocks with one marker in one file, reached under two names as
// Debian's nginx links sites-enabled to sites-available, are refused, and
// dropping either leaves the other's.
func TestFileBlocksThroughASymlink(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("nginx")
		h.sh(`mkdir -p ` + dir + `/sites-available ` + dir + `/sites-enabled
printf 'server {}\n' | tee ` + dir + `/sites-available/default > ` + dir + `/sites-enabled/default`)
		block := func(name, sites, content string) string {
			return `
file_block "` + name + `" {
  path    = "` + dir + `/` + sites + `/default"
  content = "` + content + `"
}`
		}
		gzip, status := block("gzip", "sites-available", "gzip on;"), block("status", "sites-enabled", "status;")
		// Two files so far; then one is a link to the other.
		h.apply(h.graph(gzip + status))
		h.sh("ln -sfn ../sites-available/default " + dir + "/sites-enabled/default")
		h.refused(h.graph(gzip+status), "file_block.gzip and file_block.status both manage "+dir+"/sites-available/default, as "+
			dir+"/sites-available/default and "+dir+"/sites-enabled/default: use one path")
		if got := summary(h.apply(h.graph(gzip))); got != "file_block.status:forget" {
			t.Fatalf("got %s", got)
		}
		want := "server {}\n# BEGIN TEND MANAGED BLOCK\ngzip on;\n# END TEND MANAGED BLOCK\n"
		if got := h.sh("cat " + dir + "/sites-available/default"); got != want {
			t.Fatalf("the file: %q", got)
		}
		// Several blocks share the file by one path, and one can change to
		// the other name of it, alone.
		h.apply(h.graph(gzip + strings.Replace(block("status", "sites-available", "status;"), "{", "{\n  marker = \"# {mark} STATUS\"", 1)))
		h.apply(h.graph(gzip))
		if p := h.apply(h.graph(block("gzip", "sites-enabled", "gzip on;"))); !p.Empty() {
			t.Fatalf("another path of the same block: %s", summary(p))
		}
		h.apply(h.graph(""))
		if got := h.sh("cat " + dir + "/sites-available/default"); got != "server {}\n" {
			t.Fatalf("the file: %q", got)
		}
	})
}

// A directory that purges keeps what another resource manages in it by a
// path that leads there another way.
func TestPurgeKeepsPathsThroughASymlink(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("purge")
		h.sh("mkdir -p " + dir + "/tend-real/a " + dir + "/tend-real/b && ln -s tend-real " + dir + "/tend-link && touch " + dir + "/tend-real/a/other " + dir + "/tend-real/b/other")
		config := func(files string) *graph.Graph {
			return h.graph(`
directory "a" {
  path            = "` + dir + `/tend-link/a"
  purge_unmanaged = true
}

directory "b" {
  path            = "` + dir + `/tend-real/b"
  purge_unmanaged = true
}` + files)
		}
		h.apply(config(`
file "a" {
  path    = "` + dir + `/tend-real/a/f"
  content = "a"
}

file "b" {
  path    = "` + dir + `/tend-link/b/f"
  content = "b"
}`))
		if got := h.sh("cd " + dir + "/tend-real && ls a b"); got != "a:\nf\n\nb:\nf\n" {
			t.Fatalf("left %q", got)
		}
		if got := summary(h.apply(config(""))); got != "file.b:delete file.a:delete" {
			t.Fatalf("got %s", got)
		}
	})
}

// A resource that gets a path through a link which the same apply points
// elsewhere is made at the link's new target, and what it had is deleted. One
// is removed from where it was made, however its path leads there or away by
// then.
func TestNewPathThroughARetargetedLink(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		rel := h.scratch("releases")
		h.sh("mkdir -p " + rel + "/r1 " + rel + "/r2 && printf 'a\\n' | tee " + rel + "/r1/list > " + rel + "/r2/list")
		config := func(release, path string) *graph.Graph {
			return h.graph(`
symlink "current" {
  path   = "` + rel + `/current"
  target = "` + release + `"
}

file "conf" {
  path       = "` + rel + `/` + path + `/conf"
  content    = "x\n"
  depends_on = [symlink.current]
}

file_line "l" {
  path       = "` + rel + `/` + path + `/list"
  line       = "b"
  depends_on = [symlink.current]
}`)
		}
		tree := func(want string) {
			t.Helper()
			if got := h.sh("cd " + rel + " && ls r1 r2 && cat r1/list && echo - && cat r2/list"); got != want {
				t.Fatalf("on the host: %q, want %q", got, want)
			}
		}
		h.apply(config("r1", "r1"))
		if got := summary(h.apply(config("r2", "current"))); !strings.HasPrefix(got, "symlink.current:update file.conf:replace") {
			t.Fatalf("got %s", got)
		}
		tree("r1:\nlist\n\nr2:\nconf\nlist\na\n-\na\nb\n")
		// The old path may be the one that leads elsewhere: the new one is
		// where the file is.
		if got := summary(h.apply(config("r1", "r2"))); got != "symlink.current:update" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		const before = "r1:\nlist\n\nr2:\nlist\na\n-\na\n"
		tree(before)

		// The path is written anew, to lead where it did through the link:
		// nothing changes, and removal takes what the first apply made.
		h.apply(config("r1", "r1"))
		if got := summary(h.apply(config("r1", "current"))); got != "" {
			t.Fatalf("got %s", got)
		}
		tree("r1:\nconf\nlist\n\nr2:\nlist\na\nb\n-\na\n")
		h.apply(h.graph(""))
		tree(before)

		// A deploy moves the link: an archive goes from the release it was
		// extracted into, and the next one keeps its own.
		h.sh("cd " + rel + " && mkdir r1/app r2/app && ln -s r1 current")
		one, sum1 := putArchive(h, "one.tar", tarOf(t, []archiveEntry{{name: "one", mode: 0o644, body: "1"}}))
		two, sum2 := putArchive(h, "two.tar", tarOf(t, []archiveEntry{{name: "two", mode: 0o644, body: "2"}}))
		const deletes = `lifecycle { on_remove = "delete" }`
		second := archiveBlock("two", rel+"/r2/app", two, sum2, 0, deletes)
		h.apply(h.graph(second + archiveBlock("one", rel+"/current/app", one, sum1, 0, deletes)))
		h.sh("cd " + rel + " && echo other > r1/app/two && ln -sfn r2 current")
		apps := func(want string) {
			t.Helper()
			if got := h.sh("cd " + rel + " && ls r1/app r2/app"); got != want {
				t.Fatalf("on the host: %q, want %q", got, want)
			}
		}
		if got := summary(h.apply(h.graph(second))); got != "archive.one:delete" {
			t.Fatalf("got %s", got)
		}
		apps("r1/app:\ntwo\n\nr2/app:\ntwo\n")
		if got := summary(h.apply(h.graph(second))); got != "" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		apps("r1/app:\ntwo\n\nr2/app:\n")
	})
}

// A directory that moves and leaves a link to its new place at the old one:
// removing what was at the old paths leaves what the apply made at the new
// ones, which the link leads to by then.
func TestDirectoryMovesBehindALink(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		scratch := h.scratch("moves")
		before, after := scratch+"/old", scratch+"/new"
		archive, sum := putArchive(h, "moved.tar", tarOf(t, []archiveEntry{{name: "index.html", mode: 0o644, body: "page"}}))
		config := func(dir, link string) *graph.Graph {
			return h.graph(link + `
directory "app" {
  path = "` + dir + `"
}

file "conf" {
  path    = "${directory.app.path}/conf"
  content = "x\n"
}

file_line "conf" {
  path       = "${directory.app.path}/list"
  line       = "b"
  create     = true
  depends_on = [directory.app]
}
` + archiveBlock("web", "${directory.app.path}/web", archive, sum, 0))
		}
		h.apply(config(before, ""))
		h.apply(config(after, `
symlink "app" {
  path   = "`+before+`"
  target = "`+after+`"
}
`))
		if got := h.sh("cd " + before + " && cat conf list web/index.html"); got != "x\nb\npage" {
			t.Fatalf("after the move: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(after) || h.exists(before) {
			t.Fatal("not deleted")
		}
	})
}

// An archive extracted into another's directory, by a path that leads there
// another way, keeps what is its own.
func TestArchivesNestedThroughASymlink(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		dir := h.scratch("nested")
		h.sh("mkdir " + dir + "/tend-real && ln -s tend-real " + dir + "/tend-link")
		outer, sum := putArchive(h, "outer.tar", tarOf(t, []archiveEntry{{name: "webapps/ROOT/index.html", mode: 0o644, body: "the outer page"}}))
		inner, is := putArchive(h, "inner.tar", tarOf(t, []archiveEntry{{name: "index.html", mode: 0o644, body: "inner"}}))
		for _, dirs := range [][2]string{{"link", "real"}, {"real", "link"}} {
			h.apply(h.graph(archiveBlock("outer", dir+"/tend-"+dirs[0]+"/app", outer, sum, 0) +
				strings.Replace(archiveBlock("inner", dir+"/tend-"+dirs[1]+"/app/webapps/ROOT", inner, is, 0), "{", "{\n  depends_on = [archive.outer]", 1)))
			if got := h.sh("cat " + dir + "/tend-real/app/webapps/ROOT/index.html"); got != "inner" {
				t.Fatalf("outer by the %s: %q", dirs[0], got)
			}
			h.apply(h.graph(""))
		}
	})
}
