package e2e

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ulikunitz/xz"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// The flatpak tests install from a signed repository built by
// testdata/flatpak/build.sh: org.tend.Platform//1, and org.tend.Hello
// (stable and beta), org.tend.Other, org.tend.Dash-App and org.tend.Viewer,
// which need it; org.tend.Viewer has an extension, org.tend.Viewer.Plugin.
// Beside it, moved is a copy whose summary redirects to it.
const (
	fpDir  = "/var/tmp/tend-flatpak"
	fpRepo = fpDir + "/repo"
	fpURL  = "file://" + fpRepo
	// fpMovedURL is the copy whose summary redirects to fpURL.
	fpMovedURL = "file://" + fpDir + "/moved"
	// fpKeyring is the system installation's keyring of the remote
	// tend-test.
	fpKeyring = "/var/lib/flatpak/repo/tend-test.trustedkeys.gpg"
)

// fpSetup installs flatpak outside tend, unpacks the test repository into
// /var/tmp/tend-flatpak, readable by every user, and on the Debian family
// starts the system bus a user's flatpak asks malcontent through, unless
// it runs. flatpak stays installed on a shared host.
func fpSetup(h *host) {
	h.t.Helper()
	if h.root("command -v flatpak").Run() != nil {
		if h.family == "debian" {
			h.sh("export DEBIAN_FRONTEND=noninteractive; apt-get -o DPkg::Lock::Timeout=600 update -q >/dev/null && apt-get -o DPkg::Lock::Timeout=600 install -y -q --no-install-recommends flatpak dbus >/dev/null")
		} else {
			h.sh("dnf install -y -q flatpak >/dev/null")
		}
	}
	fpRepoFixture(h)
	if h.family == "debian" {
		h.sh("test -S /run/dbus/system_bus_socket || { mkdir -p /run/dbus && dbus-daemon --system --fork; }")
	}
}

// fpRepoFixture unpacks the test repository into /var/tmp/tend-flatpak,
// with key.asc and other.asc beside it for fixtures. The host may lack xz:
// it gets the tar gzipped.
func fpRepoFixture(h *host) {
	h.t.Helper()
	b, err := os.ReadFile("testdata/flatpak/repo.tar.xz")
	if err != nil {
		h.t.Fatal(err)
	}
	r, err := xz.NewReader(bytes.NewReader(b))
	if err != nil {
		h.t.Fatal(err)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := io.Copy(w, r); err != nil {
		h.t.Fatal(err)
	}
	w.Close()
	h.fixture("rm -rf "+fpDir+" && mkdir -p "+fpDir+" && echo "+base64.StdEncoding.EncodeToString(gz.Bytes())+" | base64 -d | tar -xzf - -C "+fpDir+
		" && cat > "+fpDir+"/key.asc <<'EOF'\n"+fpFile(h.t, "key.asc")+"EOF\ncat > "+fpDir+"/other.asc <<'EOF'\n"+fpFile(h.t, "other.asc")+"EOF\nchmod -R a+rX "+fpDir,
		"rm -rf "+fpDir)
}

// fpFile is a file of testdata/flatpak.
func fpFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/flatpak/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fpFingerprints are the fingerprints of the keys in key, one armored
// block or a binary keyring, sorted and joined by spaces.
func fpFingerprints(t *testing.T, key []byte) string {
	t.Helper()
	var r io.Reader = bytes.NewReader(key)
	if bytes.HasPrefix(key, []byte("-----BEGIN")) {
		b, err := armor.Decode(r)
		if err != nil {
			t.Fatal(err)
		}
		r = b.Body
	}
	keys, err := openpgp.ReadKeyRing(r)
	if err != nil {
		t.Fatal(err)
	}
	var fps []string
	for _, k := range keys {
		fps = append(fps, strings.ToUpper(hex.EncodeToString(k.PrimaryKey.Fingerprint)))
	}
	return fpJoin(fps...)
}

// fpJoin sorts fingerprints and joins them by spaces.
func fpJoin(fps ...string) string {
	slices.Sort(fps)
	return strings.Join(fps, " ")
}

// fpIDs maps a plan's addresses to their IDs.
func fpIDs(p *engine.Plan) map[string]string {
	ids := map[string]string{}
	for _, c := range p.Changes {
		ids[c.Address] = c.ID
	}
	return ids
}

// fpHostKeys are the fingerprints of the keys in a keyring on the host.
func fpHostKeys(h *host, path string) string {
	h.t.Helper()
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(h.sh("base64 -w0 " + path)))
	if err != nil {
		h.t.Fatal(err)
	}
	return fpFingerprints(h.t, b)
}

// fpRun runs flatpak on the host: in the system's installation, or as user
// in theirs.
func fpRun(h *host, user, args string) string {
	h.t.Helper()
	if user == "" {
		return h.sh("flatpak --system " + args)
	}
	return h.as(user, "flatpak --user "+args)
}

// fpEndSessions is a shell command that ends user's processes: on a real
// host su -l starts their systemd user manager, which outlives the
// session for a while and keeps userdel from deleting them.
func fpEndSessions(user string) string {
	return "loginctl terminate-user " + user + " 2>/dev/null; for i in $(seq 50); do pgrep -u " + user + " >/dev/null || exit 0; sleep 0.2; done; pkill -KILL -u " + user + "; sleep 1"
}

// fpRemotes lists the tests' remotes of an installation, whose names start
// with tend-, one "name url[ options]" a line, each ending in a newline. The
// host may have others: Fedora's flatpak adds its own at the next boot.
func fpRemotes(h *host, user string) string {
	h.t.Helper()
	var b strings.Builder
	for _, line := range strings.Split(fpRun(h, user, "remote-list --show-disabled --columns=name:f,url:f,options:f"), "\n") {
		if line = strings.TrimSpace(strings.ReplaceAll(line, "\t", " ")); strings.HasPrefix(line, "tend-") {
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}

// fpRefs lists the refs of an installation, one "name/arch/branch origin"
// a line, sorted.
func fpRefs(h *host, user string) string {
	h.t.Helper()
	lines := strings.Split(strings.TrimSpace(fpRun(h, user, "list --all --columns=ref:f,origin:f")), "\n")
	slices.Sort(lines)
	return strings.ReplaceAll(strings.Join(lines, "\n"), "\t", " ")
}

// fpPins lists the pinned patterns of the system's installation.
func fpPins(h *host) string {
	h.t.Helper()
	return strings.TrimSpace(h.sh("flatpak --system pin"))
}

// fpCleanup is the undo of tests whose failure can leave tend's refs, pin
// and remotes in the system's installation.
const fpCleanup = "flatpak --system pin --remove runtime/org.tend.Platform/x86_64/1 >/dev/null 2>&1; for r in app/org.tend.Hello/x86_64/stable app/org.tend.Other/x86_64/stable runtime/org.tend.Platform/x86_64/1; do flatpak --system uninstall --noninteractive $r >/dev/null 2>&1; done; for r in tend-test tend-second; do flatpak --system remote-delete --force $r >/dev/null 2>&1; done; true"

// fpApplyErr plans and applies g, and returns the apply's error.
func fpApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// fpApplyLogs applies g, as h.apply does, and returns what resources
// logged.
func fpApplyLogs(h *host, g *graph.Graph) []string {
	h.t.Helper()
	var logs []string
	if _, err := h.target.Apply(context.Background(), g, h.plan(g), func(e engine.Event) {
		if e.Kind == "log" {
			logs = append(logs, e.Message)
		}
	}); err != nil {
		h.t.Fatal(err)
	}
	if again := h.plan(g); !again.Empty() || again.HasDrift() {
		h.t.Fatalf("not converged after apply: %+v", again)
	}
	return logs
}

// fpDrift lists a plan's drift, as "address attr: old -> new", or
// "address gone".
func fpDrift(p *engine.Plan) string {
	var out []string
	for _, d := range p.Drift {
		if d.Gone {
			out = append(out, d.Address+" gone")
		}
		for _, f := range d.Diff {
			out = append(out, fmt.Sprintf("%s %s: %v -> %v", d.Address, f.Attr, f.Old, f.New))
		}
	}
	return strings.Join(out, "\n")
}

// fpRemote is the config of the remote tend-test at url, with key.asc,
// plus extra lines.
func fpRemote(url string, extra ...string) string {
	return `
flatpak_remote "tend" {
  name = "tend-test"
  url  = "` + url + `"
  key  = file("key.asc")
  ` + strings.Join(extra, "\n  ") + `
}`
}

// fpPackage is the config of a flatpak_package from the remote tend-test
// of tend's config.
func fpPackage(label, name string, extra ...string) string {
	return `
flatpak_package "` + label + `" {
  name   = "` + name + `"
  remote = flatpak_remote.tend.name
  ` + strings.Join(extra, "\n  ") + `
}`
}

// fpSecond is the config of the remote tend-second, at the test
// repository.
const fpSecond = `
flatpak_remote "second" {
  name = "tend-second"
  url  = "` + fpURL + `"
  key  = file("key.asc")
}`

// fpFrom is the config of a flatpak_package from the flatpak_remote remote,
// plus extra lines.
func fpFrom(label, name, remote string, extra ...string) string {
	return `
flatpak_package "` + label + `" {
  name   = "` + name + `"
  remote = flatpak_remote.` + remote + `.name
  ` + strings.Join(extra, "\n  ") + `
}`
}

func TestFlatpakRemoteLifecycle(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		key, other := fpFile(t, "key.asc"), fpFile(t, "other.asc")
		keyFP := fpFingerprints(t, []byte(key))
		graphAt := func(url string) *graph.Graph { return h.graph(fpRemote(url), "key.asc", key) }
		g := graphAt(fpURL)
		if got := summary(h.apply(g)); got != "flatpak_remote.tend:create" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRemotes(h, ""); !strings.Contains(got, "tend-test "+fpURL+"\n") {
			t.Fatalf("remotes: %q", got)
		}
		if got := fpHostKeys(h, fpKeyring); got != keyFP {
			t.Fatalf("keyring: %s, want %s", got, keyFP)
		}
		// The key verifies the repository: flatpak lists its refs.
		if got := fpRun(h, "", "remote-ls --all --columns=ref tend-test"); !strings.Contains(got, "app/org.tend.Hello/x86_64/stable") {
			t.Fatalf("remote-ls: %q", got)
		}

		// A new URL is an update.
		h.fixture("cp -r "+fpRepo+" "+fpDir+"/copy", "")
		copyURL := "file://" + fpDir + "/copy"
		if got := summary(h.apply(graphAt(copyURL))); got != "flatpak_remote.tend:update" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRemotes(h, ""); !strings.Contains(got, "tend-test "+copyURL+"\n") {
			t.Fatalf("remotes: %q", got)
		}
		g = graphAt(copyURL)

		// Changes by hand are drift, and the apply puts them right.
		for _, tc := range []struct{ change, drift string }{
			{"flatpak --system remote-modify --disable tend-test", "flatpak_remote.tend enabled: true -> false"},
			{"flatpak --system remote-modify --no-gpg-verify tend-test", "flatpak_remote.tend gpg_verify: true -> false"},
			{"flatpak --system remote-modify --gpg-import=" + fpDir + "/other.asc tend-test", "flatpak_remote.tend keys: [" + keyFP + "] -> [" + fpJoin(keyFP, fpFingerprints(t, []byte(other))) + "]"},
			{": > " + fpKeyring, "flatpak_remote.tend keys: [" + keyFP + "] -> []"},
			{"echo garbage > " + fpKeyring, "flatpak_remote.tend keys: [" + keyFP + "] -> []"},
			{"flatpak --system remote-modify --url=" + fpURL + " tend-test", "flatpak_remote.tend url: " + copyURL + " -> " + fpURL},
		} {
			h.sh(tc.change)
			p := h.plan(g)
			if got := fpDrift(p); got != tc.drift {
				t.Fatalf("%s: drift %q, want %q", tc.change, got, tc.drift)
			}
			if got := summary(h.apply(g)); got != "flatpak_remote.tend:update" {
				t.Fatalf("%s: plan: %s", tc.change, got)
			}
			if got := fpRemotes(h, ""); !strings.Contains(got, "tend-test "+copyURL+"\n") {
				t.Fatalf("%s: remotes: %q", tc.change, got)
			}
			if got := fpHostKeys(h, fpKeyring); got != keyFP {
				t.Fatalf("%s: keyring: %s, want %s", tc.change, got, keyFP)
			}
		}

		// Removing a remote tend added deletes it, with its keyring.
		if got := summary(h.apply(h.graph(""))); got != "flatpak_remote.tend:delete" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-test") {
			t.Fatalf("remotes: %q", got)
		}
		if h.exists(fpKeyring) {
			t.Fatal("keyring left")
		}
	})
}

func TestFlatpakRemoteAdopted(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		h.fixture("flatpak --system remote-add --disable --gpg-import="+fpDir+"/other.asc tend-test file:///var/tmp/tend-elsewhere",
			"flatpak --system remote-delete --force tend-test 2>/dev/null || true")
		if got := fpRemotes(h, ""); !strings.Contains(got, "tend-test file:///var/tmp/tend-elsewhere disabled\n") {
			t.Fatalf("remotes: %q", got)
		}

		key := fpFile(t, "key.asc")
		g := h.graph(fpRemote(fpURL)+fpPackage("hello", "org.tend.Hello"), "key.asc", key)
		if got := summary(h.apply(g)); got != "flatpak_remote.tend:create(adopt) flatpak_package.hello:create" {
			t.Fatalf("plan: %s", got)
		}
		converged := func() {
			t.Helper()
			if got := fpRemotes(h, ""); !strings.Contains(got, "tend-test "+fpURL+"\n") {
				t.Fatalf("remotes: %q", got)
			}
			if got, want := fpHostKeys(h, fpKeyring), fpFingerprints(t, []byte(key)); got != want {
				t.Fatalf("keyring: %s, want %s", got, want)
			}
		}
		converged()
		if got := fpRefs(h, ""); got != "org.tend.Hello/x86_64/stable tend-test\norg.tend.Platform/x86_64/1 tend-test" {
			t.Fatalf("refs: %q", got)
		}

		h.undecided(h.graph(""), "flatpak_remote.tend")

		// Forgotten, it stays as tend left it; Hello, which tend installed,
		// goes.
		h.apply(h.graph(removed("flatpak_remote.tend", "forget")))
		converged()
		if got := fpRefs(h, ""); got != "" {
			t.Fatalf("refs: %q", got)
		}

		// Deleted, it goes with its keyring.
		if got := summary(h.apply(h.graph(fpRemote(fpURL), "key.asc", key))); got != "flatpak_remote.tend:create(adopt)" {
			t.Fatalf("plan: %s", got)
		}
		h.apply(h.graph(removed("flatpak_remote.tend", "delete")))
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-test") {
			t.Fatalf("remotes: %q", got)
		}
		if h.exists(fpKeyring) {
			t.Fatal("keyring left")
		}
	})
}

func TestFlatpakRemoteWithInstalledRefs(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		h.apply(h.graph(fpRemote(fpURL), "key.asc", fpFile(t, "key.asc")))
		h.fixture("flatpak --system install --noninteractive tend-test org.tend.Other//stable >/dev/null 2>&1",
			"flatpak --system uninstall --noninteractive app/org.tend.Other/x86_64/stable runtime/org.tend.Platform/x86_64/1 >/dev/null 2>&1 || true")

		// flatpak refuses, naming the refs; tend does not force it.
		err := fpApplyErr(h, h.graph(""))
		if err == nil || !strings.Contains(err.Error(), "app/org.tend.Other/x86_64/stable") || !strings.Contains(err.Error(), `uninstall them first, or forget it (on_remove = "forget")`) {
			t.Fatalf("err = %v", err)
		}
		if got := fpRemotes(h, ""); !strings.Contains(got, "tend-test "+fpURL+"\n") {
			t.Fatalf("remotes: %q", got)
		}

		h.sh("flatpak --system uninstall --noninteractive app/org.tend.Other/x86_64/stable runtime/org.tend.Platform/x86_64/1 >/dev/null 2>&1")
		h.apply(h.graph(""))
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-test") {
			t.Fatalf("remotes: %q", got)
		}
	})
}

func TestFlatpakRemoteNeedsFlatpakToRemove(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		both := h.graph(fpRemote(fpURL)+fpPackage("hello", "org.tend.Hello"), "key.asc", fpFile(t, "key.asc"))
		h.apply(both)
		show := h.hide("flatpak")
		h.unread(both, "flatpak is not installed", "flatpak_remote.tend", "flatpak_package.hello")
		show()
		h.apply(h.graph(fpRemote(fpURL), "key.asc", fpFile(t, "key.asc")))
		show = h.hide("flatpak")

		// Without flatpak the remote reads absent, and cannot be deleted.
		err := fpApplyErr(h, h.graph(""))
		want := `flatpak is needed to remove flatpak_remote "tend-test": remove it before flatpak (depends_on), or forget it with a removed block (on_remove = "forget")`
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v", err)
		}

		show()
		h.apply(h.graph(""))
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-test") {
			t.Fatalf("remotes: %q", got)
		}
	})
}

func TestFlatpakRemoteOfAUser(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		h.user("tend-fp-bob")
		h.fixture("true", fpEndSessions("tend-fp-bob"))
		src := fpRemote(fpURL, `user = "tend-fp-bob"`)

		// A user's installation linked out of the home: tend does not
		// follow it.
		h.as("tend-fp-bob", "mkdir -p ~/.local/share")
		h.sh("ln -s /var/lib/flatpak /home/tend-fp-bob/.local/share/flatpak")
		planFails(t, h, src, []string{"/home/tend-fp-bob/.local/share/flatpak/repo/config leads outside /home/tend-fp-bob"}, "key.asc", fpFile(t, "key.asc"))
		h.sh("rm /home/tend-fp-bob/.local/share/flatpak")

		g := h.graph(src, "key.asc", fpFile(t, "key.asc"))
		if got := summary(h.apply(g)); got != "flatpak_remote.tend:create" {
			t.Fatalf("plan: %s", got)
		}
		if id := h.plan(h.graph("")).Changes[0].ID; id != "tend-test (user tend-fp-bob)" {
			t.Fatalf("id: %q", id)
		}
		if got := fpRemotes(h, "tend-fp-bob"); got != "tend-test "+fpURL+"\n" {
			t.Fatalf("remotes: %q", got)
		}
		keyring := "/home/tend-fp-bob/.local/share/flatpak/repo/tend-test.trustedkeys.gpg"
		if got := h.sh("stat -c '%U %G' " + keyring); got != "tend-fp-bob tend-fp-bob\n" {
			t.Fatalf("keyring owner: %q", got)
		}

		// A rewritten keyring stays the user's.
		h.sh(": > " + keyring)
		if got := summary(h.apply(g)); got != "flatpak_remote.tend:update" {
			t.Fatalf("plan: %s", got)
		}
		if got := h.sh("stat -c '%U %G %a' " + keyring); got != "tend-fp-bob tend-fp-bob 644\n" {
			t.Fatalf("keyring: %q", got)
		}
		if got, want := fpHostKeys(h, keyring), fpFingerprints(t, []byte(fpFile(t, "key.asc"))); got != want {
			t.Fatalf("keyring: %s, want %s", got, want)
		}

		// A keyring linked out of the home fails the plan.
		h.sh("mv " + keyring + " " + keyring + ".saved && ln -s /var/tmp/tend-elsewhere.gpg " + keyring)
		planFails(t, h, src, []string{keyring + " is not a regular file"}, "key.asc", fpFile(t, "key.asc"))
		h.sh("rm " + keyring + " && mv " + keyring + ".saved " + keyring)

		h.apply(h.graph(""))
		if got := fpRemotes(h, "tend-fp-bob"); got != "" {
			t.Fatalf("remotes: %q", got)
		}
	})
}

// A keyring tend writes in place of one that is gone, the system's or a
// user's, has the SELinux type of the one flatpak made. In a home that need
// not be the policy's: flatpak's own files on AlmaLinux 10 differ from it.
func TestFlatpakKeyringLabels(t *testing.T) {
	onHosts(t, selinuxHosts, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("SELinux is disabled on this host")
		}
		fpSetup(h)
		h.user("tend-fp-erin")
		h.fixture("true", fpEndSessions("tend-fp-erin"))
		keyrings := fpKeyring + " /home/tend-fp-erin/.local/share/flatpak/repo/tend-test.trustedkeys.gpg"
		g := h.graph(fpRemote(fpURL)+`
flatpak_remote "erin" {
  name = "tend-test"
  url  = "`+fpURL+`"
  key  = file("key.asc")
  user = "tend-fp-erin"
}`, "key.asc", fpFile(t, "key.asc"))
		types := func() string {
			t.Helper()
			return h.sh("stat -c %C " + keyrings + " | cut -d: -f3")
		}
		h.apply(g)
		flatpaks := types()
		h.sh("rm " + keyrings)
		if got := summary(h.apply(g)); got != "flatpak_remote.tend:update flatpak_remote.erin:update" {
			t.Fatalf("plan: %s", got)
		}
		if got := types(); got != flatpaks {
			t.Fatalf("types %q, flatpak's were %q", got, flatpaks)
		}
		h.apply(h.graph(""))
	})
}

// A remote whose summary redirects (xa.redirect-url, as Flathub's
// https://dl.flathub.org/repo does to .../repo/) keeps the config's URL:
// remote-add follows the redirect, and so would later updates.
func TestFlatpakRemoteRedirectedURL(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		// The repository redirects: a remote added by hand follows it.
		h.fixture("flatpak --system remote-add --gpg-import="+fpDir+"/key.asc tend-probe "+fpMovedURL, "flatpak --system remote-delete --force tend-probe")
		if got := fpRemotes(h, ""); !strings.Contains(got, "tend-probe "+fpURL+"\n") {
			t.Fatalf("remotes: %q", got)
		}

		g := h.graph(fpRemote(fpMovedURL)+fpPackage("hello", "org.tend.Hello"), "key.asc", fpFile(t, "key.asc"))
		if got := summary(h.apply(g)); got != "flatpak_remote.tend:create flatpak_package.hello:create" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRemotes(h, ""); !strings.Contains(got, "tend-test "+fpMovedURL+"\n") {
			t.Fatalf("remotes: %q", got)
		}
		// Reading the summary again keeps it.
		fpRun(h, "", "remote-ls tend-test")
		fpRun(h, "", "update --noninteractive --appstream tend-test")
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %s; drift %s", summary(p), fpDrift(p))
		}
		h.apply(h.graph(""))
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-test") {
			t.Fatalf("remotes: %q", got)
		}
	})
}

// Renaming a remote replaces it: its packages move to the new one, with
// what flatpak installed along with them, so the old one goes in the same
// apply.
func TestFlatpakRemoteRename(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		key := fpFile(t, "key.asc")
		cfg := func(name string) *graph.Graph {
			return h.graph(`
flatpak_remote "tend" {
  name = "`+name+`"
  url  = "`+fpURL+`"
  key  = file("key.asc")
}`+fpPackage("viewer", "org.tend.Viewer"), "key.asc", key)
		}
		h.apply(cfg("tend-test"))
		if got := fpRefs(h, ""); got != "org.tend.Platform/x86_64/1 tend-test\norg.tend.Viewer.Plugin/x86_64/stable tend-test\norg.tend.Viewer/x86_64/stable tend-test" {
			t.Fatalf("refs: %q", got)
		}
		if got := summary(h.apply(cfg("tend-renamed"))); got != "flatpak_remote.tend:replace flatpak_package.viewer:update" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRefs(h, ""); got != "org.tend.Platform/x86_64/1 tend-renamed\norg.tend.Viewer.Plugin/x86_64/stable tend-renamed\norg.tend.Viewer/x86_64/stable tend-renamed" {
			t.Fatalf("refs: %q", got)
		}
		// They stay dependencies, unpinned: a later --unused takes them.
		if got := fpPins(h); got != "" {
			t.Fatalf("pins: %q", got)
		}
		if got := fpRemotes(h, ""); got != "tend-renamed "+fpURL+"\n" {
			t.Fatalf("remotes: %q", got)
		}
		h.apply(h.graph(""))
		if got := fpRefs(h, ""); got != "" {
			t.Fatalf("refs: %q", got)
		}
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-") {
			t.Fatalf("remotes: %q", got)
		}
	})
}

func TestFlatpakPackageLifecycle(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		g := h.graph(fpRemote(fpURL)+fpPackage("dash", "org.tend.Dash-App")+fpPackage("hello", "org.tend.Hello", `branch = "beta"`),
			"key.asc", fpFile(t, "key.asc"))
		if got := summary(h.apply(g)); got != "flatpak_remote.tend:create flatpak_package.dash:create flatpak_package.hello:create" {
			t.Fatalf("plan: %s", got)
		}
		want := "org.tend.Dash-App/x86_64/stable tend-test\norg.tend.Hello/x86_64/beta tend-test\norg.tend.Platform/x86_64/1 tend-test"
		if got := fpRefs(h, ""); got != want {
			t.Fatalf("refs: %q", got)
		}
		// tend pinned nothing: Platform came along.
		if got := fpPins(h); got != "" {
			t.Fatalf("pins: %q", got)
		}
		if got := fpIDs(h.plan(h.graph(""))); got["flatpak_package.dash"] != "org.tend.Dash-App//stable" || got["flatpak_package.hello"] != "org.tend.Hello//beta" {
			t.Fatalf("ids: %v", got)
		}

		// Reinstalled by hand from another remote: drift on origin.
		h.fixture("flatpak --system remote-add --gpg-import="+fpDir+"/key.asc tend-second "+fpURL,
			"flatpak --system remote-delete --force tend-second")
		h.sh("flatpak --system install --noninteractive --reinstall tend-second app/org.tend.Dash-App/x86_64/stable >/dev/null 2>&1")
		if got := fpDrift(h.plan(g)); got != "flatpak_package.dash origin: tend-test -> tend-second" {
			t.Fatalf("drift: %q", got)
		}
		if got := summary(h.apply(g)); got != "flatpak_package.dash:update" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRefs(h, ""); got != want {
			t.Fatalf("refs: %q", got)
		}

		// Uninstalled by hand: installed again.
		h.sh("flatpak --system uninstall --noninteractive app/org.tend.Hello/x86_64/beta >/dev/null 2>&1")
		if got := fpDrift(h.plan(g)); got != "flatpak_package.hello gone" {
			t.Fatalf("drift: %q", got)
		}
		if got := summary(h.apply(g)); got != "flatpak_package.hello:create" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRefs(h, ""); got != want {
			t.Fatalf("refs: %q", got)
		}

		// Removing them uninstalls the apps, then the runtime nothing uses,
		// then the remote.
		h.apply(h.graph(""))
		if got := fpRefs(h, ""); got != "" {
			t.Fatalf("refs: %q", got)
		}
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-test") {
			t.Fatalf("remotes: %q", got)
		}
	})
}

func TestFlatpakPackageSharedRuntime(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		key := fpFile(t, "key.asc")
		platform := fpPackage("platform", "org.tend.Platform", `branch = "1"`)
		hello := fpPackage("hello", "org.tend.Hello", "depends_on = [flatpak_package.platform]")
		other := fpPackage("other", "org.tend.Other")
		h.apply(h.graph(fpRemote(fpURL)+platform+hello+other, "key.asc", key))
		if got := fpPins(h); got != "runtime/org.tend.Platform/x86_64/1" {
			t.Fatalf("pins: %q", got)
		}

		// Other still needs Platform: it stays, unpinned, so that a later
		// --unused takes it once nothing needs it.
		logs := fpApplyLogs(h, h.graph(fpRemote(fpURL)+other, "key.asc", key))
		if want := "keeping runtime/org.tend.Platform/x86_64/1: org.tend.Other needs it"; !slices.Contains(logs, want) {
			t.Fatalf("logs: %q, want %q", logs, want)
		}
		if got := fpRefs(h, ""); got != "org.tend.Other/x86_64/stable tend-test\norg.tend.Platform/x86_64/1 tend-test" {
			t.Fatalf("refs: %q", got)
		}
		if got := fpPins(h); got != "" {
			t.Fatalf("pins: %q", got)
		}

		h.apply(h.graph(""))
		if got := fpRefs(h, ""); got != "" {
			t.Fatalf("refs: %q", got)
		}
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-test") {
			t.Fatalf("remotes: %q", got)
		}
	})
}

func TestFlatpakPackageAdopted(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		key := fpFile(t, "key.asc")
		h.fixture("flatpak --system remote-add --gpg-import="+fpDir+"/key.asc tend-a "+fpURL+" && flatpak --system install --noninteractive tend-a org.tend.Hello//stable >/dev/null 2>&1",
			"flatpak --system uninstall --noninteractive app/org.tend.Hello/x86_64/stable runtime/org.tend.Platform/x86_64/1 >/dev/null 2>&1; flatpak --system remote-delete --force tend-a")
		if got := fpRefs(h, ""); got != "org.tend.Hello/x86_64/stable tend-a\norg.tend.Platform/x86_64/1 tend-a" {
			t.Fatalf("refs: %q", got)
		}

		const remote = `
flatpak_remote "b" {
  name = "tend-b"
  url  = "` + fpURL + `"
  key  = file("key.asc")
}
`
		g := h.graph(remote+`
flatpak_package "hello" {
  name   = "org.tend.Hello"
  remote = flatpak_remote.b.name
}

flatpak_package "platform" {
  name   = "org.tend.Platform"
  branch = "1"
  remote = flatpak_remote.b.name
}`, "key.asc", key)
		if got := summary(h.apply(g)); got != "flatpak_remote.b:create flatpak_package.hello:create(adopt) flatpak_package.platform:create(adopt)" {
			t.Fatalf("plan: %s", got)
		}
		installed := func() {
			t.Helper()
			if got := fpRefs(h, ""); got != "org.tend.Hello/x86_64/stable tend-b\norg.tend.Platform/x86_64/1 tend-b" {
				t.Fatalf("refs: %q", got)
			}
			if got := fpPins(h); got != "runtime/org.tend.Platform/x86_64/1" {
				t.Fatalf("pins: %q", got)
			}
		}
		installed()

		without := func(onRemove string) *graph.Graph {
			return h.graph(remote+removed("flatpak_package.hello", onRemove)+removed("flatpak_package.platform", onRemove), "key.asc", key)
		}
		h.undecided(h.graph(remote, "key.asc", key), "flatpak_package.platform", "flatpak_package.hello")
		h.apply(without("forget"))
		installed()

		if got := summary(h.apply(g)); got != "flatpak_package.hello:create(adopt) flatpak_package.platform:create(adopt)" {
			t.Fatalf("plan: %s", got)
		}
		h.apply(without("delete"))
		if got := fpRefs(h, ""); got != "" {
			t.Fatalf("refs: %q", got)
		}
		if got := fpPins(h); got != "" {
			t.Fatalf("pins: %q", got)
		}
		h.apply(h.graph(""))
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-b") {
			t.Fatalf("remotes: %q", got)
		}
	})
}

func TestFlatpakPackagePerUser(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		g := h.graph(`
user "alice" {
  name = "tend-fp-alice"
  home = "/home/tend-fp-alice"
}

directory "home" {
  path  = "/home/tend-fp-alice"
  owner = user.alice.name
  group = user.alice.name
  mode  = "0700"
}

flatpak_remote "tend" {
  name       = "tend-test"
  url        = "`+fpURL+`"
  key        = file("key.asc")
  user       = user.alice.name
  depends_on = [directory.home]
}

flatpak_package "hello" {
  name   = "org.tend.Hello"
  remote = flatpak_remote.tend.name
  user   = user.alice.name
}`, "key.asc", fpFile(t, "key.asc"))
		// The user and home are missing at plan time: everything is a
		// create.
		p := h.plan(g)
		for _, c := range p.Changes {
			if c.Action != engine.Create || c.Adopt {
				t.Errorf("%s: %s, want a new create", c.Address, c.Action)
			}
		}
		h.apply(g)
		if got := fpRefs(h, "tend-fp-alice"); got != "org.tend.Hello/x86_64/stable tend-test\norg.tend.Platform/x86_64/1 tend-test" {
			t.Fatalf("her refs: %q", got)
		}
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-test") {
			t.Fatalf("system remotes: %q", got)
		}
		if got := h.sh("stat -c '%U %G' /home/tend-fp-alice/.local/share/flatpak/repo/tend-test.trustedkeys.gpg"); got != "tend-fp-alice tend-fp-alice\n" {
			t.Fatalf("keyring owner: %q", got)
		}

		// She disables the remote: drift, fixed.
		fpRun(h, "tend-fp-alice", "remote-modify --disable tend-test")
		if got := fpDrift(h.plan(g)); got != "flatpak_remote.tend enabled: true -> false" {
			t.Fatalf("drift: %q", got)
		}
		h.apply(g)
		if got := fpRemotes(h, "tend-fp-alice"); got != "tend-test "+fpURL+"\n" {
			t.Fatalf("her remotes: %q", got)
		}

		h.sh(fpEndSessions("tend-fp-alice"))
		h.apply(h.graph(""))
		if h.exists("/home/tend-fp-alice") || h.root("getent passwd tend-fp-alice").Run() == nil {
			t.Fatal("the user or home is left")
		}
	})
}

// A package that moves to another remote takes what flatpak installed
// along with it, its runtime, so the old remote can go: in the same apply,
// where the old remote is removed after the package moved, or in the next.
func TestFlatpakPackageMovesRemote(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		key := fpFile(t, "key.asc")
		hello := func(remote string) string { return fpFrom("hello", "org.tend.Hello", remote) }
		refs := func(remote string) string {
			return "org.tend.Hello/x86_64/stable " + remote + "\norg.tend.Platform/x86_64/1 " + remote
		}
		h.apply(h.graph(fpRemote(fpURL)+hello("tend"), "key.asc", key))

		// One apply: the old remote goes after the package moved.
		if got := summary(h.apply(h.graph(fpSecond+hello("second"), "key.asc", key))); got != "flatpak_remote.second:create flatpak_package.hello:update flatpak_remote.tend:delete" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRefs(h, ""); got != refs("tend-second") {
			t.Fatalf("refs: %q", got)
		}
		if got := fpRemotes(h, ""); got != "tend-second "+fpURL+"\n" {
			t.Fatalf("remotes: %q", got)
		}

		// Two applies: the package moves back while both remotes stay, then
		// the other remote goes.
		if got := summary(h.apply(h.graph(fpRemote(fpURL)+fpSecond+hello("tend"), "key.asc", key))); got != "flatpak_remote.tend:create flatpak_package.hello:update" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRefs(h, ""); got != refs("tend-test") {
			t.Fatalf("refs: %q", got)
		}
		if got := summary(h.apply(h.graph(fpRemote(fpURL)+hello("tend"), "key.asc", key))); got != "flatpak_remote.second:delete" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpPins(h); got != "" {
			t.Fatalf("pins: %q", got)
		}
		h.apply(h.graph(""))
		if got := fpRefs(h, ""); got != "" {
			t.Fatalf("refs: %q", got)
		}
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-") {
			t.Fatalf("remotes: %q", got)
		}
	})
}

// A package that moves to another remote leaves the runtime it shares
// with another app from the old remote there: that app keeps the old
// remote in use anyway, and moved, the runtime would keep the new remote
// in use once the package leaves it.
func TestFlatpakPackageMoveLeavesSharedRuntime(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		h.fixture("true", fpCleanup)
		key := fpFile(t, "key.asc")
		other := fpFrom("other", "org.tend.Other", "tend")
		h.apply(h.graph(fpRemote(fpURL)+fpSecond+fpFrom("hello", "org.tend.Hello", "tend")+other, "key.asc", key))
		if got := summary(h.apply(h.graph(fpRemote(fpURL)+fpSecond+fpFrom("hello", "org.tend.Hello", "second")+other, "key.asc", key))); got != "flatpak_package.hello:update" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRefs(h, ""); got != "org.tend.Hello/x86_64/stable tend-second\norg.tend.Other/x86_64/stable tend-test\norg.tend.Platform/x86_64/1 tend-test" {
			t.Fatalf("refs: %q", got)
		}

		// Hello and tend-second leave in one apply; Other stays.
		if got := summary(h.apply(h.graph(fpRemote(fpURL)+other, "key.asc", key))); got != "flatpak_package.hello:delete flatpak_remote.second:delete" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRefs(h, ""); got != "org.tend.Other/x86_64/stable tend-test\norg.tend.Platform/x86_64/1 tend-test" {
			t.Fatalf("refs: %q", got)
		}
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-second") {
			t.Fatalf("remotes: %q", got)
		}
		h.apply(h.graph(""))
		if got := fpRefs(h, ""); got != "" {
			t.Fatalf("refs: %q", got)
		}
	})
}

// A remote that leaves the config with what it depends on waits, with
// that, for the package that moves off it.
func TestFlatpakRemoteLeavesWithItsDependency(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		h.fixture("true", fpCleanup+"; rm -f /var/tmp/tend-fp-marker")
		key := fpFile(t, "key.asc")
		h.apply(h.graph(`
file "marker" {
  path    = "/var/tmp/tend-fp-marker"
  content = "x"
}
`+fpRemote(fpURL, "depends_on = [file.marker]")+fpPackage("hello", "org.tend.Hello"), "key.asc", key))
		if got := summary(h.apply(h.graph(fpSecond+fpFrom("hello", "org.tend.Hello", "second"), "key.asc", key))); got != "flatpak_remote.second:create flatpak_package.hello:update flatpak_remote.tend:delete file.marker:delete" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRefs(h, ""); got != "org.tend.Hello/x86_64/stable tend-second\norg.tend.Platform/x86_64/1 tend-second" {
			t.Fatalf("refs: %q", got)
		}
		if got := fpRemotes(h, ""); got != "tend-second "+fpURL+"\n" {
			t.Fatalf("remotes: %q", got)
		}
		if h.exists("/var/tmp/tend-fp-marker") {
			t.Fatal("marker left")
		}
		h.apply(h.graph(""))
	})
}

// The runtime an app of the config pulled in, added to the config later,
// is adopted and pinned. Deleting it removes it, though its app goes first
// and its --unused finds it pinned, and then the remote.
func TestFlatpakPackageRuntimeAddedLater(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		h.fixture("true", fpCleanup)
		key := fpFile(t, "key.asc")
		h.apply(h.graph(fpRemote(fpURL)+fpPackage("hello", "org.tend.Hello"), "key.asc", key))
		g := h.graph(fpRemote(fpURL)+fpPackage("platform", "org.tend.Platform", `branch = "1"`)+fpPackage("hello", "org.tend.Hello", "depends_on = [flatpak_package.platform]"), "key.asc", key)
		if got := summary(h.apply(g)); got != "flatpak_package.platform:create(adopt)" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpPins(h); got != "runtime/org.tend.Platform/x86_64/1" {
			t.Fatalf("pins: %q", got)
		}
		if got := summary(h.apply(h.graph(removed("flatpak_package.platform", "delete")))); got != "flatpak_package.hello:delete flatpak_package.platform:delete flatpak_remote.tend:delete" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRefs(h, ""); got != "" {
			t.Fatalf("refs: %q", got)
		}
		if got := fpPins(h); got != "" {
			t.Fatalf("pins: %q", got)
		}
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-test") {
			t.Fatalf("remotes: %q", got)
		}
	})
}

// A package whose name changes from an app to the runtime it pulled in is
// replaced, the old ref first. The plan reads the runtime installed, but
// the old ref's --unused can take it, and Create installs it again:
// removing it then uninstalls it, as one tend installed, and the remote
// goes.
func TestFlatpakPackageReplacedByItsRuntime(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		h.fixture("true", fpCleanup)
		key := fpFile(t, "key.asc")
		h.apply(h.graph(fpRemote(fpURL)+fpPackage("x", "org.tend.Hello"), "key.asc", key))
		if got := summary(h.apply(h.graph(fpRemote(fpURL)+fpPackage("x", "org.tend.Platform", `branch = "1"`), "key.asc", key))); got != "flatpak_package.x:replace(adopt)" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRefs(h, ""); got != "org.tend.Platform/x86_64/1 tend-test" {
			t.Fatalf("refs: %q", got)
		}
		if got := fpPins(h); got != "runtime/org.tend.Platform/x86_64/1" {
			t.Fatalf("pins: %q", got)
		}
		h.apply(h.graph(""))
		if got := fpRefs(h, ""); got != "" {
			t.Fatalf("refs: %q", got)
		}
		if got := fpPins(h); got != "" {
			t.Fatalf("pins: %q", got)
		}
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-test") {
			t.Fatalf("remotes: %q", got)
		}
	})
}

// An adopted runtime that tend pinned, then imported, is removed without a
// decision: its pin goes, and an app still needs it, so it stays.
func TestFlatpakPackageImportedRuntimeUnpinned(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		h.fixture("flatpak --system remote-add --gpg-import="+fpDir+"/key.asc tend-a "+fpURL+" && flatpak --system install --noninteractive tend-a org.tend.Hello//stable >/dev/null 2>&1",
			"flatpak --system pin --remove runtime/org.tend.Platform/x86_64/1 >/dev/null 2>&1; flatpak --system uninstall --noninteractive app/org.tend.Hello/x86_64/stable runtime/org.tend.Platform/x86_64/1 >/dev/null 2>&1; flatpak --system remote-delete --force tend-a")
		key := fpFile(t, "key.asc")
		remote := `
flatpak_remote "a" {
  name = "tend-a"
  url  = "` + fpURL + `"
  key  = file("key.asc")
}`
		if got := summary(h.apply(h.graph(remote+fpFrom("platform", "org.tend.Platform", "a", `branch = "1"`), "key.asc", key))); got != "flatpak_remote.a:create(adopt) flatpak_package.platform:create(adopt)" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpPins(h); got != "runtime/org.tend.Platform/x86_64/1" {
			t.Fatalf("pins: %q", got)
		}
		if got := summary(h.apply(h.graph(remote+fpFrom("platform", "org.tend.Platform", "a", `branch = "1"`)+imported("flatpak_package.platform"), "key.asc", key))); got != "flatpak_package.platform:import(import)" {
			t.Fatalf("plan: %s", got)
		}
		logs := fpApplyLogs(h, h.graph(remote, "key.asc", key))
		if want := "keeping runtime/org.tend.Platform/x86_64/1: org.tend.Hello needs it"; !slices.Contains(logs, want) {
			t.Fatalf("logs: %q, want %q", logs, want)
		}
		if got := fpPins(h); got != "" {
			t.Fatalf("pins: %q", got)
		}
		if got := fpRefs(h, ""); got != "org.tend.Hello/x86_64/stable tend-a\norg.tend.Platform/x86_64/1 tend-a" {
			t.Fatalf("refs: %q", got)
		}
		h.apply(h.graph(removed("flatpak_remote.a", "forget")))
	})
}

// A remote and package that move from the system to a user are replaced,
// the old package first: created first, her Hello would take the system's
// runtime, which the system package's removal then takes away.
func TestFlatpakPackageChangesUser(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		h.user("tend-fp-frank")
		h.fixture("true", fpEndSessions("tend-fp-frank"))
		key := fpFile(t, "key.asc")
		h.apply(h.graph(fpRemote(fpURL)+fpPackage("hello", "org.tend.Hello"), "key.asc", key))
		g := h.graph(fpRemote(fpURL, `user = "tend-fp-frank"`)+fpPackage("hello", "org.tend.Hello", `user = "tend-fp-frank"`), "key.asc", key)
		if got := summary(h.apply(g)); got != "flatpak_remote.tend:replace flatpak_package.hello:replace" {
			t.Fatalf("plan: %s", got)
		}
		if got := fpRefs(h, "tend-fp-frank"); got != "org.tend.Hello/x86_64/stable tend-test\norg.tend.Platform/x86_64/1 tend-test" {
			t.Fatalf("her refs: %q", got)
		}
		if got := fpRefs(h, ""); got != "" {
			t.Fatalf("system refs: %q", got)
		}
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-test") {
			t.Fatalf("system remotes: %q", got)
		}
		h.sh(fpEndSessions("tend-fp-frank"))
		h.apply(h.graph(""))
		if got := fpRefs(h, "tend-fp-frank"); got != "" {
			t.Fatalf("her refs: %q", got)
		}
		h.sh(fpEndSessions("tend-fp-frank"))
	})
}

// An adopted ref that is replaced needs a decision, which lifecycle makes:
// forgotten, the old one stays beside the new; deleted, it goes, though the
// remote it came from is gone. One uninstalled by hand and installed again
// is tend's, and its removal needs no decision.
func TestFlatpakPackageAdoptedReplaced(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		h.fixture("flatpak --system remote-add --gpg-import="+fpDir+"/key.asc tend-a "+fpURL+" && flatpak --system install --noninteractive tend-a org.tend.Hello//stable org.tend.Hello//beta >/dev/null 2>&1",
			"flatpak --system uninstall --noninteractive app/org.tend.Hello/x86_64/beta >/dev/null 2>&1; "+fpCleanup+"; flatpak --system remote-delete --force tend-a 2>/dev/null || true")
		key := fpFile(t, "key.asc")
		cfg := func(name, branch, onRemove string) *graph.Graph {
			extra := []string{`branch = "` + branch + `"`}
			if onRemove != "" {
				extra = append(extra, "lifecycle {\n    on_remove = \""+onRemove+"\"\n  }")
			}
			return h.graph(fpRemote(fpURL)+fpPackage("x", name, extra...), "key.asc", key)
		}
		refs := func(want ...string) {
			t.Helper()
			if got := fpRefs(h, ""); got != strings.Join(want, "\n") {
				t.Fatalf("refs: %q, want %q", got, want)
			}
		}
		if got := summary(h.apply(cfg("org.tend.Hello", "stable", ""))); got != "flatpak_remote.tend:create flatpak_package.x:create(adopt)" {
			t.Fatalf("plan: %s", got)
		}
		h.undecided(cfg("org.tend.Hello", "beta", ""), "flatpak_package.x")
		if got := summary(h.apply(cfg("org.tend.Hello", "beta", "forget"))); got != "flatpak_package.x:replace(adopt)" {
			t.Fatalf("plan: %s", got)
		}
		refs("org.tend.Hello/x86_64/beta tend-test", "org.tend.Hello/x86_64/stable tend-test", "org.tend.Platform/x86_64/1 tend-test")

		// The remote beta came from is gone: it is uninstalled all the same.
		h.sh("flatpak --system install --noninteractive --reinstall tend-a app/org.tend.Hello/x86_64/beta >/dev/null 2>&1 && flatpak --system remote-delete --force tend-a")
		if got := summary(h.apply(cfg("org.tend.Other", "stable", "delete"))); got != "flatpak_package.x:replace" {
			t.Fatalf("plan: %s", got)
		}
		refs("org.tend.Hello/x86_64/stable tend-test", "org.tend.Other/x86_64/stable tend-test", "org.tend.Platform/x86_64/1 tend-test")

		if got := summary(h.apply(cfg("org.tend.Hello", "stable", "delete"))); got != "flatpak_package.x:replace(adopt)" {
			t.Fatalf("plan: %s", got)
		}
		refs("org.tend.Hello/x86_64/stable tend-test", "org.tend.Platform/x86_64/1 tend-test")
		h.sh("flatpak --system uninstall --noninteractive app/org.tend.Hello/x86_64/stable >/dev/null 2>&1")
		if got := summary(h.apply(cfg("org.tend.Hello", "stable", ""))); got != "flatpak_package.x:create" {
			t.Fatalf("plan: %s", got)
		}
		h.apply(h.graph(""))
		refs("")
		if got := fpRemotes(h, ""); strings.Contains(got, "tend-") {
			t.Fatalf("remotes: %q", got)
		}
	})
}

// A renamed remote that was adopted needs a decision, which lifecycle
// makes. Forgotten, it stays, without the package that moved off it;
// deleted, it goes once the package moved.
func TestFlatpakRemoteAdoptedReplaced(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		h.fixture("for r in tend-a tend-b; do flatpak --system remote-add --gpg-import="+fpDir+"/key.asc $r "+fpURL+" || exit 1; done",
			fpCleanup+"; for r in tend-a tend-b tend-c; do flatpak --system remote-delete --force $r 2>/dev/null; done; true")
		key := fpFile(t, "key.asc")
		cfg := func(name, lifecycle string) *graph.Graph {
			return h.graph(`
flatpak_remote "tend" {
  name = "`+name+`"
  url  = "`+fpURL+`"
  key  = file("key.asc")
  `+lifecycle+`
}`+fpPackage("hello", "org.tend.Hello"), "key.asc", key)
		}
		remotes := func(want ...string) {
			t.Helper()
			var got []string
			for line := range strings.Lines(fpRemotes(h, "")) {
				got = append(got, strings.Fields(line)[0])
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("remotes: %q, want %q", got, want)
			}
		}
		if got := summary(h.apply(cfg("tend-a", ""))); got != "flatpak_remote.tend:create(adopt) flatpak_package.hello:create" {
			t.Fatalf("plan: %s", got)
		}
		h.undecided(cfg("tend-b", ""), "flatpak_remote.tend")
		if got := summary(h.apply(cfg("tend-b", "lifecycle {\n on_remove = \"forget\"\n }"))); got != "flatpak_remote.tend:replace(adopt) flatpak_package.hello:update" {
			t.Fatalf("plan: %s", got)
		}
		remotes("tend-a", "tend-b")

		if got := summary(h.apply(cfg("tend-c", "lifecycle {\n on_remove = \"delete\"\n }"))); got != "flatpak_remote.tend:replace flatpak_package.hello:update" {
			t.Fatalf("plan: %s", got)
		}
		remotes("tend-a", "tend-c")
		h.apply(h.graph(""))
		remotes("tend-a")
	})
}

// With its user deleted by hand, what was in their installation is out of
// tend's reach: the removal goes through.
func TestFlatpakUserGone(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		h.fixture("useradd --create-home --shell /bin/bash tend-fp-grace", "if getent passwd tend-fp-grace; then userdel --remove tend-fp-grace; fi")
		h.apply(h.graph(fpRemote(fpURL, `user = "tend-fp-grace"`)+fpPackage("hello", "org.tend.Hello", `user = "tend-fp-grace"`), "key.asc", fpFile(t, "key.asc")))
		h.sh(fpEndSessions("tend-fp-grace"))
		h.sh("userdel -r tend-fp-grace")
		if got := summary(h.apply(h.graph(""))); got != "flatpak_package.hello:delete flatpak_remote.tend:delete" {
			t.Fatalf("plan: %s", got)
		}
	})
}

func TestFlatpakPackageInTheSameApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.absent("flatpak")
		fpRepoFixture(h)
		// The package of each family in depends_on: the other family's adds
		// nothing.
		g := h.graph(`
apt_package "flatpak" {
  when = host.os.family == "debian"
  name = "flatpak"
}

dnf_package "flatpak" {
  when = host.os.family == "rhel"
  name = "flatpak"
}

flatpak_remote "tend" {
  name       = "tend-test"
  url        = "`+fpURL+`"
  key        = file("key.asc")
  depends_on = [apt_package.flatpak, dnf_package.flatpak]
}`+fpPackage("hello", "org.tend.Hello"), "key.asc", fpFile(t, "key.asc"))
		h.apply(g)
		if got := fpRefs(h, ""); got != "org.tend.Hello/x86_64/stable tend-test\norg.tend.Platform/x86_64/1 tend-test" {
			t.Fatalf("refs: %q", got)
		}
	})
}

func TestFlatpakPackageErrors(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		fpSetup(h)
		key := fpFile(t, "key.asc")

		// A user who does not exist, or has no home: the plan shows creates,
		// the apply fails and makes nothing.
		h.fixture("useradd -M -d /home/tend-fp-nohome tend-fp-nohome", "userdel tend-fp-nohome")
		for user, want := range map[string]string{
			"tend-fp-nobody": "user tend-fp-nobody does not exist",
			"tend-fp-nohome": "home directory /home/tend-fp-nohome of tend-fp-nohome does not exist: create it first, with a directory resource in depends_on",
		} {
			g := h.graph(fpRemote(fpURL, `user = "`+user+`"`)+fpPackage("hello", "org.tend.Hello", `user = "`+user+`"`), "key.asc", key)
			if got := summary(h.plan(g)); got != "flatpak_remote.tend:create flatpak_package.hello:create" {
				t.Fatalf("%s: plan: %s", user, got)
			}
			if err := fpApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: err = %v, want %q", user, err, want)
			}
		}
		if h.exists("/home/tend-fp-nohome") {
			t.Fatal("home created")
		}

		h.user("tend-fp-dave")
		h.fixture("true", fpEndSessions("tend-fp-dave"))
		h.apply(h.graph(fpRemote(fpURL), "key.asc", key))
		for _, tc := range []struct{ src, want string }{
			// A user's package needs a remote of their own.
			{fpPackage("hello", "org.tend.Hello", `user = "tend-fp-dave"`), `remote "tend-test" is not in tend-fp-dave's flatpak installation: add it with flatpak_remote`},
			{`
flatpak_package "hello" {
  name   = "org.tend.Hello"
  remote = "nope"
}`, `remote "nope" is not in the system's flatpak installation: add it with flatpak_remote`},
			{fpPackage("hello", "org.tend.Hello", `branch = "nope"`), "Nothing matches org.tend.Hello in remote tend-test"},
			{fpPackage("platform", "org.tend.Platform"), "Nothing matches org.tend.Platform in remote tend-test"},
		} {
			err := fpApplyErr(h, h.graph(fpRemote(fpURL)+tc.src, "key.asc", key))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			// A failed create leaves nothing.
			if got := fpRefs(h, "") + fpRefs(h, "tend-fp-dave"); got != "" {
				t.Fatalf("refs: %q", got)
			}
		}
		h.apply(h.graph(""))
	})
}
