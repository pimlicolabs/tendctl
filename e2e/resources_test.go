package e2e

import (
	"context"
	"encoding/json"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"os"
	"strings"
	"testing"
)

func TestUserAndGitConfig(t *testing.T) {
	h := newHost(t)
	// The image has a user "ubuntu" with shell /bin/bash, whose git config
	// already sets user.email.
	h.apply(h.graph(`
apt_package "git" {
  name = "git"
}`))
	h.sh(`su ubuntu -c 'git config --global user.email orig@example.com'`)
	cfg := h.graph(`
apt_package "git" {
  name = "git"
}

user "svc" {
  name   = "svc"
  system = true
  home   = "/var/lib/svc"
  shell  = "/usr/sbin/nologin"
}

user "login" {
  name  = "ubuntu"
  shell = "/bin/sh"
}

git_config "email" {
  user       = "ubuntu"
  key        = "user.email"
  value      = "tend@example.com"
  depends_on = [apt_package.git]
}

git_config "helper" {
  user       = "ubuntu"
  key        = "credential.https://github.com.helper"
  values     = ["", "/usr/local/bin/helper"]
  depends_on = [apt_package.git]
}`)
	got := summary(h.apply(cfg))
	want := "user.svc:create user.login:create(adopt) git_config.email:create(adopt) git_config.helper:create"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got := strings.TrimSpace(h.sh("getent passwd svc | cut -d: -f6,7; getent passwd ubuntu | cut -d: -f7")); got != "/var/lib/svc:/usr/sbin/nologin\n/bin/sh" {
		t.Fatalf("users: %q", got)
	}
	if got := h.sh(`su ubuntu -c 'git config --global --get-all credential.https://github.com.helper; git config --global user.email'`); got != "\n/usr/local/bin/helper\ntend@example.com\n" {
		t.Fatalf("git config: %q", got)
	}

	// Removing them deletes what tend created and restores what it adopted.
	h.apply(h.graph(`
apt_package "git" {
  name = "git"
}`))
	if got := strings.TrimSpace(h.sh("getent passwd svc || echo gone; getent passwd ubuntu | cut -d: -f7")); got != "gone\n/bin/bash" {
		t.Fatalf("users after removal: %q", got)
	}
	if got := h.sh(`su ubuntu -c 'git config --global user.email; git config --global --get-all credential.https://github.com.helper || echo unset'`); got != "orig@example.com\nunset\n" {
		t.Fatalf("git config after removal: %q", got)
	}
}

func TestDownload(t *testing.T) {
	h := newHost(t)
	const url = "https://github.com/tsl0922/ttyd/releases/download/1.7.7/ttyd.x86_64"
	const sum = "8a217c968aba172e0dbf3f34447218dc015bc4d5e59bf51db2f2cd12b7be4f55"
	h.sh("echo original > /usr/local/bin/ttyd")
	// The image has no CA certificates; real hosts do.
	h.apply(h.graph(`
apt_package "ca" {
  name = "ca-certificates"
}`))
	cfg := func(extra string) string {
		return `
apt_package "ca" {
  name = "ca-certificates"
}

download "ttyd" {
  url  = "` + url + `"
  path = "/usr/local/bin/ttyd"
  mode = "0755"
  ` + extra + `
}`
	}
	pinned := h.graph(cfg(`sha256 = "` + sum + `"`))
	if got := summary(h.apply(pinned)); got != "download.ttyd:create(adopt)" {
		t.Fatalf("got %s", got)
	}
	if got := strings.Fields(h.sh("sha256sum /usr/local/bin/ttyd"))[0]; got != sum {
		t.Fatalf("content %s", got)
	}
	// A pinned download notices a changed file.
	h.sh("echo tampered >> /usr/local/bin/ttyd")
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

	h.apply(h.graph(`
apt_package "ca" {
  name = "ca-certificates"
}`))
	if got := h.sh("cat /usr/local/bin/ttyd"); got != "original\n" {
		t.Fatalf("not restored: %q", got)
	}
}

func TestAptRepositoryAndPackages(t *testing.T) {
	h := newHost(t)
	key, err := os.ReadFile("testdata/github-cli.asc")
	if err != nil {
		t.Fatal(err)
	}
	// A tiny local package, to install from a .deb file.
	h.sh(`mkdir -p /tmp/pkg/DEBIAN && printf 'Package: tend-test\nVersion: 1.0\nArchitecture: all\nMaintainer: tend\nDescription: test\n' > /tmp/pkg/DEBIAN/control && dpkg-deb -b /tmp/pkg /tmp/tend-test_1.0.deb >/dev/null`)
	cfg := h.graph(`
apt_repository "github_cli" {
  name  = "github-cli"
  uri   = "https://cli.github.com/packages"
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
}

func TestGitRepo(t *testing.T) {
	h := newHost(t)
	const repo = "https://github.com/ikaros-labs/expose-dev-server"
	cfg := h.graph(`
apt_package "git" {
  name = "git"
}

git_repo "eds" {
  url        = "` + repo + `"
  path       = "/home/ubuntu/eds"
  user       = "ubuntu"
  depends_on = [apt_package.git]
}`)
	h.apply(cfg)
	head := strings.TrimSpace(h.sh("su ubuntu -c 'git -C /home/ubuntu/eds rev-parse HEAD'"))
	remote := strings.Fields(h.sh("su ubuntu -c 'git ls-remote " + repo + " refs/heads/main'"))[0]
	if head != remote || strings.TrimSpace(h.sh("stat -c %U /home/ubuntu/eds")) != "ubuntu" {
		t.Fatalf("checkout at %s, remote at %s", head, remote)
	}
	// Moving the checkout away from the branch is drift; apply moves it back.
	h.sh("su ubuntu -c 'git -C /home/ubuntu/eds reset -q --hard HEAD~1'")
	if p := h.plan(cfg); !p.HasDrift() || summary(p) != "git_repo.eds:update" {
		t.Fatalf("not noticed: %+v", p)
	}
	h.apply(cfg)
	// When the remote can't be asked (no credentials, no network), the plan
	// fails instead of planning a change.
	h.sh("git config --system url./nonexistent.insteadOf " + repo)
	if _, err := h.target.Plan(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "find the latest commit of main") {
		t.Fatalf("plan with an unreachable remote: %v", err)
	}
	h.sh("git config --system --unset url./nonexistent.insteadOf")
	h.apply(h.graph(""))
	if h.exists("/home/ubuntu/eds") {
		t.Fatal("checkout not removed")
	}
}

func TestFileValidateAndDirectoryParents(t *testing.T) {
	h := newHost(t)
	bad := h.graph(`
file "checked" {
  path     = "/etc/checked"
  content  = "not good"
  validate = "grep -q ok %s"
}`)
	p := h.plan(bad)
	if _, err := h.target.Apply(context.Background(), bad, p, nil); err == nil || !strings.Contains(err.Error(), "validate /etc/checked") {
		t.Fatalf("invalid content: %v", err)
	}
	if h.exists("/etc/checked") || strings.TrimSpace(h.sh("ls -A /etc | grep -c tend || true")) != "0" {
		t.Fatal("invalid content was written or left behind")
	}
	h.apply(h.graph(`
file "checked" {
  path     = "/etc/checked"
  content  = "ok"
  validate = "grep -q ok %s"
}

directory "deep" {
  path  = "/home/ubuntu/.config/app/data"
  owner = "ubuntu"
  group = "ubuntu"
  mode  = "0700"
}`))
	if got := h.sh("stat -c '%U %a' /home/ubuntu/.config /home/ubuntu/.config/app /home/ubuntu/.config/app/data"); got != "ubuntu 755\nubuntu 755\nubuntu 700\n" {
		t.Fatalf("parents: %q", got)
	}
}

func TestRemovingAFileInAPurgingDirectory(t *testing.T) {
	h := newHost(t)
	cfg := func(files string) string {
		return `
directory "d" {
  path            = "/etc/purged"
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
	if h.exists("/etc/purged/b") || !h.exists("/etc/purged/a") {
		t.Fatal("wrong files")
	}
}

func TestPlanShowsTextDiffsAndHidesSensitiveContent(t *testing.T) {
	h := newHost(t)
	cfg := func(page, secret string) string {
		return `
file "page" {
  path    = "/etc/page.txt"
  content = "title\n` + page + `\nfooter\n"
}

file "secret" {
  path      = "/etc/secret.env"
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
}

// What belongs to a user can be planned before the user exists: it reads as
// absent, and the apply creates the user first.
func TestResourcesOfAUserCreatedInTheSameApply(t *testing.T) {
	h := newHost(t)
	const src = `
apt_package "git" {
  name = "git"
}

user "dev" {
  name = "dev"
  home = "/home/dev"
}

directory "home" {
  path  = "/home/dev"
  owner = user.dev.name
  group = user.dev.name
}

git_config "email" {
  user       = "dev"
  key        = "user.email"
  value      = "dev@example.com"
  depends_on = [apt_package.git, directory.home]
}

exec "creates" {
  command    = "touch ~/created"
  creates    = "~/created"
  undo       = "rm ~/created"
  user       = "dev"
  depends_on = [directory.home]
}

exec "unless" {
  command      = "touch ~/unless"
  unless       = "test -e ~/unless"
  irreversible = true
  user         = "dev"
  depends_on   = [directory.home]
}
`
	// The container runs no systemd, so the user's unit is only planned.
	p := h.plan(h.graph(src + `
systemd_service "user_unit" {
  name = "app.service"
  user = "dev"
}
`))
	for _, c := range p.Changes {
		if c.Action != engine.Create {
			t.Errorf("%s: %s, want create", c.Address, c.Action)
		}
	}
	if got := summary(p); !strings.Contains(got, "systemd_service.user_unit:create") {
		t.Fatalf("the user's unit is not planned: %s", got)
	}

	h.apply(h.graph(src))
	if got := h.sh("su dev -s /bin/sh -c 'git config --global user.email'"); got != "dev@example.com\n" {
		t.Fatalf("user.email: %q", got)
	}
	if got := h.sh("stat -c %U /home/dev/created /home/dev/unless"); got != "dev\ndev\n" {
		t.Fatalf("owners: %q", got)
	}
}
