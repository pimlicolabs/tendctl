package e2e

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

func TestUserAndGitConfig(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		// tester's shell is /bin/bash, and their git config already sets
		// user.email.
		h.install("git")
		h.user("tester")
		h.as("tester", "git config --global user.email orig@example.com")
		cfg := h.graph(`
user "svc" {
  name   = "svc"
  system = true
  home   = "/var/lib/svc"
  shell  = "/usr/sbin/nologin"
}

user "login" {
  name  = "tester"
  shell = "/bin/sh"
}

git_config "email" {
  user  = "tester"
  key   = "user.email"
  value = "tend@example.com"
}

git_config "helper" {
  user   = "tester"
  key    = "credential.https://github.com.helper"
  values = ["", "/usr/local/bin/helper"]
}`)
		got := summary(h.apply(cfg))
		want := "user.svc:create user.login:create(adopt) git_config.email:create(adopt) git_config.helper:create"
		if got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
		if got := strings.TrimSpace(h.sh("getent passwd svc | cut -d: -f6,7; getent passwd tester | cut -d: -f7")); got != "/var/lib/svc:/usr/sbin/nologin\n/bin/sh" {
			t.Fatalf("users: %q", got)
		}
		if got := h.as("tester", "git config --global --get-all credential.https://github.com.helper; git config --global user.email"); got != "\n/usr/local/bin/helper\ntend@example.com\n" {
			t.Fatalf("git config: %q", got)
		}

		// Removing them deletes what tend created, and what it adopted as the
		// config decides.
		h.undecided(h.graph(""), "git_config.email", "user.login")
		h.apply(h.graph(removed("user.login", "forget") + removed("git_config.email", "delete")))
		if got := strings.TrimSpace(h.sh("getent passwd svc || echo gone; getent passwd tester | cut -d: -f7")); got != "gone\n/bin/sh" {
			t.Fatalf("users after removal: %q", got)
		}
		if got := h.as("tester", "git config --global user.email || echo unset; git config --global --get-all credential.https://github.com.helper || echo unset"); got != "unset\nunset\n" {
			t.Fatalf("git config after removal: %q", got)
		}
	})
}

// A filesystem without extended attributes cannot say where a file came from:
// there only the checksum counts.
func TestDownloadWithoutExtendedAttributes(t *testing.T) {
	onHosts(t, droplets, func(t *testing.T, h *host) {
		const dir = "/mnt/tend-ramfs"
		h.fixture("mkdir "+dir+" && mount -t ramfs ramfs "+dir, "umount "+dir+"; rmdir "+dir)
		cfg := func(version, sum string) *graph.Graph {
			return h.graph(`
download "f" {
  url    = "https://raw.githubusercontent.com/junegunn/fzf/v` + version + `/CHANGELOG.md"
  path   = "` + dir + `/f"
  sha256 = "` + sum + `"
}`)
		}
		const sum1, sum2 = "776c61c0d4299b9d446712311701295af037adbde7a5d0629ab4cf088cd83b95", "126e36a3402a6e66e8c5d0abfb8e54fad781f50acc7ad17c8c028e2510f8fa32"
		if got := summary(h.apply(cfg("0.56.3", sum1))); got != "download.f:create" {
			t.Fatalf("create: %s", got)
		}
		if out, err := h.try("setfattr -n user.tend.url -v x " + dir + "/f || python3 -c 'import os; os.setxattr(\"" + dir + "/f\", \"user.tend.url\", b\"x\")'"); err == nil {
			t.Fatalf("this filesystem has extended attributes: %s", out)
		}
		if p := h.plan(cfg("0.57.0", sum1)); !p.Empty() || p.HasDrift() {
			t.Fatalf("another url alone: %+v", p)
		}
		if got := summary(h.apply(cfg("0.57.0", sum2))); got != "download.f:update" {
			t.Fatalf("update: %s", got)
		}
		// What is there already is adopted, without a note.
		h.apply(h.graph(removed("download.f", "forget")))
		if got := summary(h.apply(cfg("0.57.0", sum2))); got != "download.f:create(adopt)" {
			t.Fatalf("adopt: %s", got)
		}
		h.apply(h.graph(removed("download.f", "delete")))
	})
}

func TestDownload(t *testing.T) {
	onHosts(t, dropletToo.andMac(), func(t *testing.T, h *host) {
		const url = "https://github.com/tsl0922/ttyd/releases/download/1.7.7/ttyd.x86_64"
		const sum = "8a217c968aba172e0dbf3f34447218dc015bc4d5e59bf51db2f2cd12b7be4f55"
		// Some images have no CA certificates; real hosts do.
		h.install("ca-certificates")
		path := "/usr/local/bin/tend-ttyd"
		if h.mac {
			path = h.scratch("download") + "/tend-ttyd" // there may be no /usr/local/bin
		}
		h.fixture("echo original > "+path, "rm -f "+path)
		cfg := func(extra string) string {
			return `
download "ttyd" {
  url  = "` + url + `"
  path = "` + path + `"
  mode = "0755"
  ` + extra + `
}`
		}
		pinned := h.graph(cfg(`sha256 = "` + sum + `"`))
		if got := summary(h.apply(pinned)); got != "download.ttyd:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := strings.Fields(h.sh("sha256sum " + path))[0]; got != sum {
			t.Fatalf("content %s", got)
		}
		if h.selinux() && !strings.Contains(h.sh("stat -c %C "+path), ":bin_t:") {
			t.Fatalf("label: %s", h.sh("stat -c %C "+path))
		}
		// A pinned download notices a changed file.
		h.sh("echo tampered >> " + path)
		if p := h.plan(pinned); !p.HasDrift() || summary(p) != "download.ttyd:update" {
			t.Fatalf("tampering not noticed: %+v", p)
		}
		h.apply(pinned)

		// Unpinned, the URL identifies the content, as recorded with the file:
		// the same URL changes nothing, a new URL downloads again.
		unpinned := h.graph(cfg(""))
		if got := summary(h.apply(unpinned)); got != "" {
			t.Fatalf("switching to unpinned: %s", got)
		}
		moved := h.graph(strings.Replace(cfg(""), url, url+"?v=2", 1))
		if got := summary(h.apply(moved)); got != "download.ttyd:update" {
			t.Fatalf("new url: %s", got)
		}

		// A wrong checksum fails without touching the file.
		wrong := h.graph(cfg(`sha256 = "` + strings.Repeat("0", 64) + `"`))
		p := h.plan(wrong)
		if _, err := h.target.Apply(context.Background(), wrong, p, nil); err == nil || !strings.Contains(err.Error(), "not the expected") {
			t.Fatalf("wrong checksum: %v", err)
		}

		// Pinned, a new URL is a change too: one with the same content is
		// recorded, one with other content fails.
		if got := summary(h.apply(pinned)); got != "download.ttyd:update" {
			t.Fatalf("back to the first url: %s", got)
		}
		other := h.graph(strings.Replace(cfg(`sha256 = "`+sum+`"`), "ttyd.x86_64", "SHA256SUMS", 1))
		p = h.plan(other)
		if summary(p) != "download.ttyd:update" || len(p.Changes[0].Diff) != 1 || p.Changes[0].Diff[0].Attr != "url" || p.HasDrift() {
			t.Fatalf("another url with the old checksum: %+v", p)
		}
		if _, err := h.target.Apply(context.Background(), other, p, nil); err == nil || !strings.Contains(err.Error(), "not the expected "+sum) {
			t.Fatalf("another url with the old checksum: %v", err)
		}
		if p := h.plan(pinned); !p.Empty() {
			t.Fatalf("not as it was after the failure: %s", summary(p))
		}

		// Removing it needs a decision: forget leaves it, delete deletes it.
		h.undecided(h.graph(""), "download.ttyd")
		h.apply(h.graph(removed("download.ttyd", "forget")))
		if got := strings.Fields(h.sh("sha256sum " + path))[0]; got != sum {
			t.Fatalf("forgotten: content %s", got)
		}
		if got := summary(h.apply(pinned)); got != "download.ttyd:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("download.ttyd", "delete")))
		if h.exists(path) {
			t.Fatal("not deleted")
		}
		// One tend created goes without a decision.
		h.apply(pinned)
		h.apply(h.graph(""))
		if h.exists(path) {
			t.Fatal("not deleted")
		}
	})
}

func TestAptRepositoryLifecycle(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		key, err := os.ReadFile("testdata/github-cli.asc")
		if err != nil {
			t.Fatal(err)
		}
		h.install("ca-certificates")
		// A tiny local package, to install from a .deb file.
		h.fixture(`mkdir -p /tmp/pkg/DEBIAN && printf 'Package: tend-test\nVersion: 1.0\nArchitecture: all\nMaintainer: tend\nDescription: test\n' > /tmp/pkg/DEBIAN/control && dpkg-deb -b /tmp/pkg /tmp/tend-test_1.0.deb >/dev/null`,
			"rm -rf /tmp/pkg /tmp/tend-test_1.0.deb")
		cfg := h.graph(`
apt_repository "github_cli" {
  name  = "github-cli"
  url   = "https://cli.github.com/packages"
  suite = "stable"
  key   = file("github-cli.asc")
}

apt_package "gh" {
  name       = "gh"
  depends_on = [apt_repository.github_cli]
}

apt_package "local" {
  name    = "tend-test"
  deb     = "/tmp/tend-test_1.0.deb"
  version = "1.0"
}`, "github-cli.asc", string(key))
		if got := summary(h.apply(cfg)); got != "apt_repository.github_cli:create apt_package.gh:create apt_package.local:create" {
			t.Fatalf("got %s", got)
		}
		if !installed(h, "gh") || !installed(h, "tend-test") {
			t.Fatal("packages not installed")
		}
		h.apply(h.graph(""))
		if installed(h, "gh") || installed(h, "tend-test") || h.exists("/etc/apt/sources.list.d/github-cli.sources") || h.exists("/etc/apt/keyrings/github-cli.asc") {
			t.Fatal("not removed")
		}
	})
}

func TestGitRepo(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		eds := h.home("tend-tester") + "/eds"
		const repo = "https://github.com/ikaros-labs/expose-dev-server"
		h.installGit()
		h.user("tend-tester")
		cfg := h.graph(`
git_repo "eds" {
  url  = "` + repo + `"
  path = "` + eds + `"
  user = "tend-tester"
}`)
		h.apply(cfg)
		head := strings.TrimSpace(h.as("tend-tester", "git -C "+eds+" rev-parse HEAD"))
		remote := strings.Fields(h.as("tend-tester", "git ls-remote "+repo+" refs/heads/main"))[0]
		if head != remote || strings.TrimSpace(h.sh("stat -c %U "+eds)) != "tend-tester" {
			t.Fatalf("checkout at %s, remote at %s", head, remote)
		}
		// Moving the checkout away from the branch is drift; apply moves it back.
		h.as("tend-tester", "git -C "+eds+" reset -q --hard HEAD~1")
		if p := h.plan(cfg); !p.HasDrift() || summary(p) != "git_repo.eds:update" {
			t.Fatalf("not noticed: %+v", p)
		}
		h.apply(cfg)
		// When the remote can't be asked (no credentials, no network), the plan
		// fails instead of planning a change.
		h.as("tend-tester", "git config --global url./nonexistent.insteadOf "+repo)
		if _, err := h.target.Plan(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "find the latest commit of main") {
			t.Fatalf("plan with an unreachable remote: %v", err)
		}
		h.as("tend-tester", "git config --global --unset url./nonexistent.insteadOf")
		h.apply(h.graph(""))
		if h.exists(eds) {
			t.Fatal("checkout not removed")
		}
	})
}

func TestFileValidateAndDirectoryParents(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		conf := h.home("tend-tester") + "/.config"
		h.user("tend-tester")
		bad := h.graph(`
file "checked" {
  path     = "/etc/tend-checked"
  content  = "not good"
  validate = "grep -q ok %s"
}`)
		p := h.plan(bad)
		if _, err := h.target.Apply(context.Background(), bad, p, nil); err == nil || !strings.Contains(err.Error(), "validate /etc/tend-checked") {
			t.Fatalf("invalid content: %v", err)
		}
		if h.exists("/etc/tend-checked") || strings.TrimSpace(h.sh("ls -A /etc | grep -c tend || true")) != "0" {
			t.Fatal("invalid content was written or left behind")
		}
		h.apply(h.graph(`
file "checked" {
  path     = "/etc/tend-checked"
  content  = "ok"
  validate = "grep -q ok %s"
}

directory "deep" {
  path  = "` + conf + `/app/data"
  owner = "tend-tester"
  group = "` + h.group("tend-tester") + `"
  mode  = "0700"
}`))
		if got := h.sh("stat -c '%U %a' " + conf + " " + conf + "/app " + conf + "/app/data"); got != "tend-tester 755\ntend-tester 755\ntend-tester 700\n" {
			t.Fatalf("parents: %q", got)
		}
	})
}

func TestRemovingAFileInAPurgingDirectory(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cfg := func(files string) string {
			return `
directory "d" {
  path            = "/etc/tend-purged"
  purge_unmanaged = true
}

file "f" {
  for_each = toset([` + files + `])
  path     = "${directory.d.path}/${each.key}"
  content  = each.key
}`
		}
		h.apply(h.graph(cfg(`"a", "b"`)))
		// The file's own delete removes it; the directory has nothing to purge.
		if got := summary(h.apply(h.graph(cfg(`"a"`)))); got != `file.f["b"]:delete` {
			t.Fatalf("got %s", got)
		}
		if h.exists("/etc/tend-purged/b") || !h.exists("/etc/tend-purged/a") {
			t.Fatal("wrong files")
		}
	})
}

func TestPlanShowsTextDiffsAndHidesSensitiveContent(t *testing.T) {
	onHosts(t, anyHost.andMac(), func(t *testing.T, h *host) {
		cfg := func(page, secret string) string {
			return `
file "page" {
  path    = "/etc/tend-page.txt"
  content = "title\n` + page + `\nfooter\n"
}

file "secret" {
  path      = "/etc/tend-secret.env"
  content   = "TOKEN=` + secret + `\n"
  mode      = "0600"
  sensitive = true
}`
		}
		h.apply(h.graph(cfg("old line", "first-secret-value")))
		p := h.plan(h.graph(cfg("new line", "second-secret-value")))
		byAddr := map[string]engine.Change{}
		for _, c := range p.Changes {
			byAddr[c.Address] = c
		}
		page := byAddr["file.page"]
		if !strings.Contains(page.TextDiff, "-old line\n+new line\n") || page.Sensitive {
			t.Fatalf("page: %+v", page)
		}
		secret := byAddr["file.secret"]
		if !secret.Sensitive || secret.TextDiff != "" {
			t.Fatalf("secret: %+v", secret)
		}
		raw, _ := json.Marshal(p)
		if strings.Contains(string(raw), "secret-value") {
			t.Fatalf("the plan shows the secret: %s", raw)
		}
		// Applying exactly this plan, after it went through JSON, works.
		h.apply(h.graph(cfg("new line", "second-secret-value")))
	})
}

// What belongs to a user can be planned before the user exists: it reads as
// absent, and the apply creates the user first.
func TestResourcesOfAUserCreatedInTheSameApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.install("git")
		const src = `
user "app" {
  name = "tend-app"
  home = "/home/tend-app"
}

directory "home" {
  path  = "/home/tend-app"
  owner = user.app.name
  group = user.app.name
}

git_config "email" {
  user       = "tend-app"
  key        = "user.email"
  value      = "app@example.com"
  depends_on = [directory.home]
}

exec "creates" {
  command    = "touch ~/created"
  creates    = "~/created"
  undo       = "rm ~/created"
  user       = "tend-app"
  depends_on = [directory.home]
}

exec "unless" {
  command      = "touch ~/unless"
  unless       = "test -e ~/unless"
  irreversible = true
  user         = "tend-app"
  depends_on   = [directory.home]
}
`
		// The user's unit is only planned: containers run no systemd.
		p := h.plan(h.graph(src + `
systemd_service "user_unit" {
  name    = "app.service"
  running = true
  user    = "tend-app"
}
`))
		for _, c := range p.Changes {
			if c.Action != engine.Create || c.Adopt {
				t.Errorf("%s: %s, want a new create", c.Address, c.Action)
			}
		}
		if got := summary(p); !strings.Contains(got, "systemd_service.user_unit:create") {
			t.Fatalf("the user's unit is not planned: %s", got)
		}

		h.apply(h.graph(src))
		if got := h.as("tend-app", "git config --global user.email"); got != "app@example.com\n" {
			t.Fatalf("user.email: %q", got)
		}
		if got := h.sh("stat -c %U /home/tend-app/created /home/tend-app/unless"); got != "tend-app\ntend-app\n" {
			t.Fatalf("owners: %q", got)
		}
	})
}
