package e2e

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// The GitHub CLI's rpm repository, its keys (the 2022 one expired in
// 2026), a v6 key that rpm reads from 4.19 on, tend's test key, which
// tend-2020.asc holds as it expired on 2020-12-31 and tend-renewed.asc
// renewed to never expire, and another test key, which tend-rev-live.asc
// holds as made, tend-rev-subkey.asc with a signing subkey added and
// tend-rev-revoked.asc with that copy revoked.
const (
	dnfRepoGH       = "https://cli.github.com/packages/rpm"
	dnfRepoKey2022  = "2C6106201985B60E6C7AC87323F3D4EA75716059"
	dnfRepoKey2026  = "7F38BBB59D064DBCB3D84D725612B36462313325"
	dnfRepoKeyV6    = "451A6DBE3B0F51EAFBEF3585D53F027762A6C0DEA0A84EE57DB387B016514BBC"
	dnfRepoKeyTend  = "F049723C100B02398C702BF2554882DBD0AACFBE"
	dnfRepoKeyRev   = "25F0816402AC2396E04ABC5421904620DBBA2156"
	dnfRepoRepoPath = "/etc/yum.repos.d/"
	dnfRepoKeyPath  = "/etc/pki/rpm-gpg/RPM-GPG-KEY-"
)

// dnfRepoNameRE is the names dnf_repository takes.
var dnfRepoNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// dnfRepoKey reads a key file of testdata.
func dnfRepoKey(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// dnfRepoKeys are the key files a test config can name with file().
func dnfRepoKeys(t *testing.T) []string {
	t.Helper()
	var files []string
	for _, name := range []string{"github-cli.asc", "github-cli-2022.asc", "github-cli-2026.asc", "v6.asc", "tend-2020.asc", "tend-renewed.asc", "tend-rev-live.asc", "tend-rev-subkey.asc", "tend-rev-revoked.asc"} {
		files = append(files, name, dnfRepoKey(t, name))
	}
	return files
}

// dnfRepoGraph evaluates src with the test keys beside it.
func dnfRepoGraph(t *testing.T, h *host, src string) *graph.Graph {
	t.Helper()
	return h.graph(src, dnfRepoKeys(t)...)
}

// dnfRepoFile is the .repo file tend writes for these attributes.
func dnfRepoFile(name, url string, enabled, repoGPGCheck bool, extra string) string {
	flag := map[bool]string{true: "1", false: "0"}
	return "[" + name + "]\nname=" + name + "\nbaseurl=" + url + "\nenabled=" + flag[enabled] + "\ngpgcheck=1\nrepo_gpgcheck=" + flag[repoGPGCheck] +
		"\ngpgkey=file://" + dnfRepoKeyPath + name + "\n" + extra
}

// dnfRepoKeyring lists the rpm keyring's keys as rpm -q gpg-pubkey names
// them (the fingerprint on rpm 6, the key id's last 8 digits before),
// sorted.
func dnfRepoKeyring(h *host) []string {
	h.t.Helper()
	return strings.Fields(h.sh(`rpm -q gpg-pubkey --qf '%{VERSION}\n' 2>&1 | grep -v 'is not installed' | sort`))
}

// dnfRepoShort is the last 8 hex digits of a key's id, as rpm 4 names it.
func dnfRepoShort(fp string) string {
	fp = strings.ToLower(fp)
	if len(fp) == 64 {
		return fp[8:16]
	}
	return fp[32:]
}

// dnfRepoTrusts reports whether the rpm keyring holds the key.
func dnfRepoTrusts(h *host, fp string) bool {
	h.t.Helper()
	return slices.ContainsFunc(dnfRepoKeyring(h), func(id string) bool { return id == strings.ToLower(fp) || id == dnfRepoShort(fp) })
}

// dnfRepoUntrust is a shell command that takes the keys out of the rpm
// keyring, with the tool this rpm removes keys with, and does nothing for
// keys it does not hold.
func dnfRepoUntrust(fps ...string) string {
	var ids, shorts []string
	for _, fp := range fps {
		ids = append(ids, strings.ToLower(fp), dnfRepoShort(fp))
		shorts = append(shorts, dnfRepoShort(fp))
	}
	return `if rpmkeys --list >/dev/null 2>&1; then
  for id in $(rpmkeys --list | awk '{print $1}' | sed 's/:$//; s/-.*//'); do
    case " ` + strings.Join(ids, " ") + ` " in *" $id "*) rpmkeys --delete $id >/dev/null;; esac
  done
else
  for s in ` + strings.Join(shorts, " ") + `; do rpm -q gpg-pubkey-$s >/dev/null 2>&1 && rpm -e --allmatches gpg-pubkey-$s; done
fi; true`
}

// dnfRepoApplyErr plans and applies g, and returns the apply's error.
func dnfRepoApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

// dnfRepoDrift lists the attributes of the resource's drift, sorted.
func dnfRepoDrift(p *engine.Plan, addr string) string {
	var attrs []string
	for _, d := range p.Drift {
		if d.Address != addr {
			continue
		}
		for _, f := range d.Diff {
			attrs = append(attrs, f.Attr)
		}
	}
	slices.Sort(attrs)
	return strings.Join(attrs, " ")
}

// dnfRepoCopies returns when each copy of the key that the rpm keyring
// holds expires, as RFC 3339 or "never", sorted: rpm keeps the copy it
// imported, which a vendor's renewal does not change.
func dnfRepoCopies(h *host, fp string) []string {
	h.t.Helper()
	text := h.sh(`rpm -q gpg-pubkey --qf '%{DESCRIPTION}\n' 2>/dev/null; true`)
	var copies []string
	for block := range strings.SplitAfterSeq(text, "-----END PGP PUBLIC KEY BLOCK-----") {
		b, err := armor.Decode(strings.NewReader(block))
		if err != nil {
			continue
		}
		entities, _ := openpgp.ReadKeyRing(b.Body)
		for _, e := range entities {
			if !strings.EqualFold(hex.EncodeToString(e.PrimaryKey.Fingerprint), fp) {
				continue
			}
			expires := "never"
			if sig, _ := e.PrimarySelfSignature(); sig != nil && sig.KeyLifetimeSecs != nil && *sig.KeyLifetimeSecs != 0 {
				expires = e.PrimaryKey.CreationTime.Add(time.Duration(*sig.KeyLifetimeSecs) * time.Second).UTC().Format(time.RFC3339)
			}
			copies = append(copies, expires)
		}
	}
	slices.Sort(copies)
	return copies
}

// dnfRepoCopy describes the copy of the key that the rpm keyring holds: its
// subkeys and whether it is revoked, as "<n> subkeys, revoked <bool>", or
// "none".
func dnfRepoCopy(h *host, fp string) string {
	h.t.Helper()
	text := h.sh(`rpm -q gpg-pubkey --qf '%{DESCRIPTION}\n' 2>/dev/null; true`)
	var copies []string
	for block := range strings.SplitAfterSeq(text, "-----END PGP PUBLIC KEY BLOCK-----") {
		b, err := armor.Decode(strings.NewReader(block))
		if err != nil {
			continue
		}
		entities, _ := openpgp.ReadKeyRing(b.Body)
		for _, e := range entities {
			if strings.EqualFold(hex.EncodeToString(e.PrimaryKey.Fingerprint), fp) {
				copies = append(copies, fmt.Sprintf("%d subkeys, revoked %v", len(e.Subkeys), e.Revoked(time.Now())))
			}
		}
	}
	if len(copies) == 0 {
		return "none"
	}
	return strings.Join(copies, "; ")
}

// dnfRepoImport is a shell command that has rpm import the key file of
// testdata, as a person or a vendor's setup would.
func dnfRepoImport(t *testing.T, name string) string {
	return "cat > /tmp/tend-import.asc <<'EOF'\n" + dnfRepoKey(t, name) + "EOF\nrpm --import /tmp/tend-import.asc 2>/dev/null; rm /tmp/tend-import.asc"
}

// dnfRepoAbsent fails the test unless the repository's files are gone.
func dnfRepoAbsent(h *host, name string) {
	h.t.Helper()
	if h.exists(dnfRepoRepoPath+name+".repo") || h.exists(dnfRepoKeyPath+name) {
		h.t.Fatalf("%s's files are left", name)
	}
}

// TestDnfRepository: the repository is created with its unexpired key
// trusted, the expired one left out, and dnf finds its packages; a change
// by hand to the file and the keyring is drift, put back by the next
// apply; removing it deletes its files and takes its key out of the
// keyring.
func TestDnfRepository(t *testing.T) {
	onHosts(t, rhelDropletToo, func(t *testing.T, h *host) {
		before := dnfRepoKeyring(h)
		cfg := dnfRepoGraph(t, h, `
dnf_repository "gh_cli" {
  name = "gh-cli"
  url  = "`+dnfRepoGH+`"
  key  = file("github-cli.asc")
}`)
		if got := summary(h.apply(cfg)); got != "dnf_repository.gh_cli:create" {
			t.Fatalf("got %s", got)
		}
		want := dnfRepoFile("gh-cli", dnfRepoGH, true, false, "")
		if got := h.sh("cat " + dnfRepoRepoPath + "gh-cli.repo"); got != want {
			t.Fatalf("repo file:\n%s", got)
		}
		if got := h.sh("cat " + dnfRepoKeyPath + "gh-cli"); got != dnfRepoKey(t, "github-cli.asc") {
			t.Fatalf("key file:\n%s", got)
		}
		// The 2022 key expired on 2026-09-05: rpm 4.19 and later reject it.
		if dnfRepoTrusts(h, dnfRepoKey2022) || !dnfRepoTrusts(h, dnfRepoKey2026) {
			t.Fatalf("keyring %q", dnfRepoKeyring(h))
		}
		if got := h.sh("dnf -y repoquery --repo gh-cli gh 2>&1"); !strings.Contains(got, "gh-0:") {
			t.Fatalf("repoquery: %s", got)
		}
		if h.selinux() {
			if got := h.sh("stat -c %C " + dnfRepoRepoPath + "gh-cli.repo " + dnfRepoKeyPath + "gh-cli"); !strings.Contains(got, ":system_conf_t:") || !strings.Contains(got, ":cert_t:") {
				t.Fatalf("labels: %s", got)
			}
		}

		// Disabled and the key dropped by hand: drift, put back.
		h.sh("sed -i s/enabled=1/enabled=0/ " + dnfRepoRepoPath + "gh-cli.repo && " + dnfRepoUntrust(dnfRepoKey2026))
		p := h.plan(cfg)
		if got := dnfRepoDrift(p, "dnf_repository.gh_cli"); got != "repo_sha256 trusted" || summary(p) != "dnf_repository.gh_cli:update" {
			t.Fatalf("drift %q, changes %s", got, summary(p))
		}
		if !strings.Contains(p.Changes[0].TextDiff, "-enabled=0\n+enabled=1") {
			t.Fatalf("preview:\n%s", p.Changes[0].TextDiff)
		}
		h.apply(cfg)
		if got := h.sh("cat " + dnfRepoRepoPath + "gh-cli.repo"); got != want {
			t.Fatalf("repo file not put back:\n%s", got)
		}
		if !dnfRepoTrusts(h, dnfRepoKey2026) {
			t.Fatal("key not put back")
		}

		h.apply(h.graph(""))
		dnfRepoAbsent(h, "gh-cli")
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
	})
}

// A .repo file that was changed by hand and is ignored is in no text diff, and
// stays while the keyring gets its key back.
func TestDnfRepositoryIgnoredFile(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		cfg := dnfRepoGraph(t, h, `
dnf_repository "gh_cli" {
  name = "gh-cli"
  url  = "`+dnfRepoGH+`"
  key  = file("github-cli.asc")
  lifecycle {
    ignore_changes = ["repo_sha256"]
  }
}`)
		h.apply(cfg)
		h.sh("sed -i s/enabled=1/enabled=0/ " + dnfRepoRepoPath + "gh-cli.repo && " + dnfRepoUntrust(dnfRepoKey2026))
		p := h.apply(cfg)
		if got := heDiffAttrs(p.Changes[0].Diff); !slices.Equal(got, []string{"trusted"}) || p.Changes[0].TextDiff != "" {
			t.Errorf("diff %q, text diff:\n%s", got, p.Changes[0].TextDiff)
		}
		if got := h.sh("grep enabled " + dnfRepoRepoPath + "gh-cli.repo"); got != "enabled=0\n" || !dnfRepoTrusts(h, dnfRepoKey2026) {
			t.Errorf("repo file has %q, keyring %q", got, dnfRepoKeyring(h))
		}
		h.apply(h.graph(""))
	})
}

// TestDnfRepositoryAdopted: the vendor's own .repo file, its key imported,
// is adopted. Removing it needs a decision: forget leaves tend's files,
// delete deletes them and keeps the keys, which tend did not add.
func TestDnfRepositoryAdopted(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		vendor := `[gh-cli]
name=packages for the GitHub CLI
baseurl=https://cli.github.com/packages/rpm
enabled=1
gpgcheck=1
gpgkey=https://cli.github.com/packages/githubcli-archive-keyring.asc
`
		h.sh("cat > /tmp/tend-gh-cli.asc <<'EOF'\n" + dnfRepoKey(t, "github-cli.asc") + "EOF")
		h.fixture("printf %s "+quote(vendor)+" > "+dnfRepoRepoPath+"gh-cli.repo && rpm --import /tmp/tend-gh-cli.asc 2>/dev/null; rm /tmp/tend-gh-cli.asc",
			"rm -f "+dnfRepoRepoPath+"gh-cli.repo "+dnfRepoKeyPath+"gh-cli; "+dnfRepoUntrust(dnfRepoKey2022, dnfRepoKey2026))
		before := dnfRepoKeyring(h)
		cfg := dnfRepoGraph(t, h, `
dnf_repository "gh_cli" {
  name = "gh-cli"
  url  = "`+dnfRepoGH+`"
  key  = file("github-cli.asc")
}`)
		p := h.plan(cfg)
		if got := summary(p); got != "dnf_repository.gh_cli:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if d := p.Changes[0].TextDiff; !strings.Contains(d, "\n-gpgkey=https://cli.github.com/packages/githubcli-archive-keyring.asc\n") || !strings.Contains(d, "\n+gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-gh-cli\n") {
			t.Fatalf("preview:\n%s", p.Changes[0].TextDiff)
		}
		h.apply(cfg)
		if got := h.sh("cat " + dnfRepoRepoPath + "gh-cli.repo"); got != dnfRepoFile("gh-cli", dnfRepoGH, true, false, "") {
			t.Fatalf("repo file:\n%s", got)
		}

		h.undecided(h.graph(""), "dnf_repository.gh_cli")
		h.apply(h.graph(removed("dnf_repository.gh_cli", "forget")))
		if got := h.sh("cat " + dnfRepoRepoPath + "gh-cli.repo"); got != dnfRepoFile("gh-cli", dnfRepoGH, true, false, "") || !h.exists(dnfRepoKeyPath+"gh-cli") {
			t.Fatalf("forgotten: repo file:\n%s", got)
		}
		if got := summary(h.apply(cfg)); got != "dnf_repository.gh_cli:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("dnf_repository.gh_cli", "delete")))
		dnfRepoAbsent(h, "gh-cli")
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) || !dnfRepoTrusts(h, dnfRepoKey2022) || !dnfRepoTrusts(h, dnfRepoKey2026) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
	})
}

// TestDnfRepositoryKeyRotation: the keyring follows the spec's keys: a key
// added is imported, a key dropped leaves the keyring, also when a person
// removed or rotated the key file before the config did.
func TestDnfRepositoryKeyRotation(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.fixture("true", dnfRepoUntrust(dnfRepoKey2026, dnfRepoKeyTend))
		before := dnfRepoKeyring(h)
		gh, tend := dnfRepoKey(t, "github-cli-2026.asc"), dnfRepoKey(t, "tend-renewed.asc")
		cfg := func(key string) *graph.Graph {
			return h.graph(`
dnf_repository "gh_cli" {
  name    = "gh-cli"
  url     = "`+dnfRepoGH+`"
  key     = file("keys.asc")
  enabled = false
}`, "keys.asc", key)
		}
		trusts := func(step string, gh, tend bool) {
			t.Helper()
			if dnfRepoTrusts(h, dnfRepoKey2026) != gh || dnfRepoTrusts(h, dnfRepoKeyTend) != tend {
				t.Fatalf("%s: keyring %q", step, dnfRepoKeyring(h))
			}
		}
		h.apply(cfg(gh))
		trusts("one key", true, false)
		if got := summary(h.apply(cfg(gh + tend))); got != "dnf_repository.gh_cli:update" {
			t.Fatalf("got %s", got)
		}
		trusts("both keys", true, true)
		h.apply(cfg(tend))
		trusts("rotated", false, true)
		if got := h.sh("cat " + dnfRepoKeyPath + "gh-cli"); got != tend {
			t.Fatalf("key file:\n%s", got)
		}

		// The key file removed by hand, then the rotation.
		h.apply(cfg(gh + tend))
		h.sh("rm " + dnfRepoKeyPath + "gh-cli")
		h.apply(cfg(tend))
		trusts("rotated after the key file was lost", false, true)

		// The key file rotated by hand, then the config.
		h.apply(cfg(gh + tend))
		h.sh("cat > " + dnfRepoKeyPath + "gh-cli <<'EOF'\n" + tend + "EOF")
		h.apply(cfg(tend))
		trusts("rotated by hand first", false, true)

		h.apply(h.graph(""))
		dnfRepoAbsent(h, "gh-cli")
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
	})
}

// TestDnfRepositorySharedKey: a key two repositories use stays trusted
// while either is left, through a rename, and goes with the last.
func TestDnfRepositorySharedKey(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		before := dnfRepoKeyring(h)
		repo := func(addr, name string) string {
			return `
dnf_repository "` + addr + `" {
  name    = "` + name + `"
  url     = "` + dnfRepoGH + `"
  key     = file("github-cli-2026.asc")
  enabled = false
}`
		}
		h.apply(dnfRepoGraph(t, h, repo("gh_cli", "gh-cli")+repo("mirror", "gh-mirror")))
		p := h.apply(dnfRepoGraph(t, h, repo("gh_cli", "gh-cli")+repo("mirror", "gh-mirror2")))
		if got := summary(p); got != "dnf_repository.mirror:replace" {
			t.Fatalf("rename: %s", got)
		}
		dnfRepoAbsent(h, "gh-mirror")
		if !dnfRepoTrusts(h, dnfRepoKey2026) {
			t.Fatal("the rename took the key out")
		}
		h.apply(dnfRepoGraph(t, h, repo("mirror", "gh-mirror2")))
		dnfRepoAbsent(h, "gh-cli")
		if !dnfRepoTrusts(h, dnfRepoKey2026) {
			t.Fatal("removing gh-cli took gh-mirror2's key out")
		}
		h.apply(h.graph(""))
		dnfRepoAbsent(h, "gh-mirror2")
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
	})
}

// TestDnfRepositoryValidatesFirst: a disabled repository is written
// without downloading anything; enabling one whose metadata cannot be
// downloaded fails and changes nothing, and so does creating one.
func TestDnfRepositoryValidatesFirst(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		before := dnfRepoKeyring(h)
		bad := "https://cli.github.com/packages/nonexistent"
		cfg := func(name string, enabled bool) *graph.Graph {
			return dnfRepoGraph(t, h, `
dnf_repository "gh_cli" {
  name    = "`+name+`"
  url     = "`+bad+`"
  key     = file("github-cli-2026.asc")
  enabled = `+map[bool]string{true: "true", false: "false"}[enabled]+`
}`)
		}
		h.apply(cfg("gh-cli", false))
		if got := h.sh("dnf repolist --disabled 2>&1"); !strings.Contains(got, "gh-cli") {
			t.Fatalf("repolist: %s", got)
		}
		err := dnfRepoApplyErr(h, cfg("gh-cli", true))
		if err == nil || !strings.Contains(err.Error(), "Failed to download metadata") {
			t.Fatalf("enabling: %v", err)
		}
		if got := h.sh("cat " + dnfRepoRepoPath + "gh-cli.repo"); got != dnfRepoFile("gh-cli", bad, false, false, "") {
			t.Fatalf("repo file changed:\n%s", got)
		}

		h.apply(h.graph(""))
		err = dnfRepoApplyErr(h, cfg("gh-bad", true))
		if err == nil || !strings.Contains(err.Error(), "Failed to download metadata") {
			t.Fatalf("creating: %v", err)
		}
		dnfRepoAbsent(h, "gh-bad")
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
		if p := h.plan(cfg("gh-bad", true)); summary(p) != "dnf_repository.gh_cli:create" {
			t.Fatalf("after the failure: %s", summary(p))
		}
	})
}

// TestDnfRepositoryV6Key: rpm 4.19 and later trust a v6 key, which tend
// finds in the keyring and removes again; older rpm refuses it, and the
// failed create leaves nothing, the key it imported first included.
func TestDnfRepositoryV6Key(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		before := dnfRepoKeyring(h)
		cfg := h.graph(`
dnf_repository "v6" {
  name    = "tend-v6"
  url     = "`+dnfRepoGH+`"
  key     = file("keys.asc")
  enabled = false
}`, "keys.asc", dnfRepoKey(t, "github-cli-2026.asc")+dnfRepoKey(t, "v6.asc"))
		if h.root("rpmkeys --list").Run() != nil { // rpm 4.14 and 4.16
			err := dnfRepoApplyErr(h, cfg)
			if err == nil || !strings.Contains(err.Error(), "Unsupported version of key: V6") {
				t.Fatalf("apply: %v", err)
			}
			dnfRepoAbsent(h, "tend-v6")
			if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
				t.Fatalf("keyring %q, before %q", got, before)
			}
			return
		}
		h.apply(cfg)
		if !dnfRepoTrusts(h, dnfRepoKeyV6) || !dnfRepoTrusts(h, dnfRepoKey2026) {
			t.Fatalf("keys not trusted: %q", dnfRepoKeyring(h))
		}
		h.apply(h.graph(""))
		dnfRepoAbsent(h, "tend-v6")
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
	})
}

// TestDnfRepositoryRepoGpgcheck: with repo_gpgcheck, the apply leaves dnf
// the key for the metadata's signature, so dnf needs no prompt to import
// it; module_hotfixes is written as dnf reads it.
func TestDnfRepositoryRepoGpgcheck(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.apply(dnfRepoGraph(t, h, `
dnf_repository "gh_cli" {
  name            = "gh-cli"
  url             = "`+dnfRepoGH+`"
  key             = file("github-cli.asc")
  repo_gpgcheck   = true
  module_hotfixes = true
}`))
		if got := h.sh("cat " + dnfRepoRepoPath + "gh-cli.repo"); got != dnfRepoFile("gh-cli", dnfRepoGH, true, true, "module_hotfixes=1\n") {
			t.Fatalf("repo file:\n%s", got)
		}
		h.sh("dnf makecache --repo gh-cli </dev/null")
		if got := h.sh("dnf repoquery --repo gh-cli gh </dev/null 2>&1"); !strings.Contains(got, "gh-0:") {
			t.Fatalf("repoquery: %s", got)
		}
		h.apply(h.graph(""))
		dnfRepoAbsent(h, "gh-cli")
	})
}

// TestDnfRepositoryIdTaken: a repository id another .repo file defines
// fails the plan: dnf5 would let one replace the other.
func TestDnfRepositoryIdTaken(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		name := "baseos"
		if h.os.ID == "fedora" {
			name = "updates"
		}
		planFails(t, h, `
dnf_repository "taken" {
  name = "`+name+`"
  url  = "`+dnfRepoGH+`"
  key  = file("github-cli.asc")
}`, []string{"repository " + name + " is already defined in ", "name this resource differently, or remove that file"}, dnfRepoKeys(t)...)
	})
}

func TestDnfRepositoryNeedsRHEL(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		planFails(t, h, `
dnf_repository "gh_cli" {
  name = "gh-cli"
  url  = "`+dnfRepoGH+`"
  key  = file("github-cli.asc")
}`, []string{"dnf_repository works only on the rhel family, and this host is ", `guard it with when = host.os.family == "rhel"`}, dnfRepoKeys(t)...)
	})
}

// TestDnfRepositoryAndPackage: a package installs from the repository in
// the same apply, and dnf imports no key for it: the keyring gains the
// repository's unexpired key alone. The empty config removes both.
func TestDnfRepositoryAndPackage(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		// gh needs git, from the distribution, whose key dnf imports where
		// no package came from it yet (the Rocky 8 container): install it
		// first, outside tend, so the apply installs gh alone.
		h.install("git")
		before := dnfRepoKeyring(h)
		cfg := dnfRepoGraph(t, h, `
dnf_repository "gh_cli" {
  name = "gh-cli"
  url  = "`+dnfRepoGH+`"
  key  = file("github-cli.asc")
}

dnf_package "gh" {
  name       = "gh"
  depends_on = [dnf_repository.gh_cli]
}`)
		if got := summary(h.apply(cfg)); got != "dnf_repository.gh_cli:create dnf_package.gh:create" {
			t.Fatalf("got %s", got)
		}
		if h.root("rpm -q gh").Run() != nil {
			t.Fatal("gh not installed")
		}
		if got, want := len(dnfRepoKeyring(h)), len(before)+1; got != want || !dnfRepoTrusts(h, dnfRepoKey2026) {
			t.Fatalf("keyring %q: %d keys, want %d", dnfRepoKeyring(h), got, want)
		}
		h.apply(h.graph(""))
		dnfRepoAbsent(h, "gh-cli")
		if h.root("rpm -q gh").Run() == nil {
			t.Fatal("gh left")
		}
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
	})
}

// TestDnfRepositoryExpiredKey: an expired key in the spec stays out of the
// keyring, so dnf5's expired-pgp-keys plugin, on the Fedora cloud image,
// which deletes expired keys at every transaction, makes no drift: a dnf
// transaction outside tend leaves the next plan empty.
func TestDnfRepositoryExpiredKey(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		if h.os.ID == "fedora" && h.root("rpm -q libdnf5-plugin-expired-pgp-keys").Run() != nil {
			h.fixture("dnf -y -q install libdnf5-plugin-expired-pgp-keys >/dev/null", "dnf -y -q remove libdnf5-plugin-expired-pgp-keys >/dev/null")
		}
		h.fixture("true", dnfRepoUntrust(dnfRepoKey2022, dnfRepoKey2026))
		// A dnf transaction outside tend: a small package, in and out.
		transaction := func() {
			if h.root("rpm -q tree").Run() == nil {
				h.sh("dnf -y -q reinstall tree >/dev/null 2>&1")
			} else {
				h.sh("dnf -y -q install tree >/dev/null 2>&1 && dnf -y -q remove tree >/dev/null 2>&1")
			}
		}
		// The first install from the distribution imports its key where
		// none came from it yet (the Rocky 8 container).
		transaction()
		before := dnfRepoKeyring(h)
		cfg := dnfRepoGraph(t, h, `
dnf_repository "gh_cli" {
  name = "gh-cli"
  url  = "`+dnfRepoGH+`"
  key  = file("github-cli.asc")
}`)
		h.apply(cfg)
		if dnfRepoTrusts(h, dnfRepoKey2022) || !dnfRepoTrusts(h, dnfRepoKey2026) {
			t.Fatalf("keyring %q", dnfRepoKeyring(h))
		}
		for i := range 2 {
			transaction()
			if p := h.plan(cfg); len(p.Drift) > 0 || len(p.Changes) > 0 {
				t.Fatalf("after dnf transaction %d: drift %q, changes %s", i+1, dnfRepoDrift(p, "dnf_repository.gh_cli"), summary(p))
			}
		}
		h.apply(h.graph(""))
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
	})
}

// TestDnfRepositoryRenewedKey: the keyring holds a key in the copy it
// imported first, which a vendor's renewal of the key's expiry leaves as
// it was. The spec's renewed copy is merged into a copy that lacks the
// renewal, whoever imported it; a copy put back by hand is drift; the
// spec's expired copy is never imported.
func TestDnfRepositoryRenewedKey(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		// The copy as first published, imported before tend, as a vendor's
		// setup would have when it was new.
		h.fixture(dnfRepoImport(t, "tend-2020.asc"), dnfRepoUntrust(dnfRepoKeyTend))
		before := dnfRepoKeyring(h)
		expired, renewed := []string{"2020-12-31T12:00:00Z"}, []string{"never"}
		if got := dnfRepoCopies(h, dnfRepoKeyTend); !slices.Equal(got, expired) {
			t.Fatalf("fixture: copies %q", got)
		}
		cfg := func(key string) *graph.Graph {
			return dnfRepoGraph(t, h, `
dnf_repository "tend" {
  name    = "tend-renewed"
  url     = "`+dnfRepoGH+`"
  key     = file("`+key+`")
  enabled = false
}`)
		}
		p := h.apply(cfg("tend-renewed.asc"))
		if got := summary(p); got != "dnf_repository.tend:create" {
			t.Fatalf("got %s", got)
		}
		if got := dnfRepoCopies(h, dnfRepoKeyTend); !slices.Equal(got, renewed) {
			t.Fatalf("renewed: copies %q", got)
		}

		// The spec's copy expired: nothing for the keyring to trust.
		h.apply(cfg("tend-2020.asc"))
		if got := dnfRepoCopies(h, dnfRepoKeyTend); !slices.Equal(got, renewed) {
			t.Fatalf("expired spec: copies %q", got)
		}

		// The expired copy put back by hand: drift, and the renewed one
		// replaces it again.
		g := cfg("tend-renewed.asc")
		h.apply(g)
		h.sh(dnfRepoUntrust(dnfRepoKeyTend) + "\n" + dnfRepoImport(t, "tend-2020.asc"))
		p = h.plan(g)
		if got := dnfRepoDrift(p, "dnf_repository.tend"); got != "trusted" || summary(p) != "dnf_repository.tend:update" {
			t.Fatalf("drift %q, changes %s", got, summary(p))
		}
		h.apply(g)
		if got := dnfRepoCopies(h, dnfRepoKeyTend); !slices.Equal(got, renewed) {
			t.Fatalf("put back: copies %q", got)
		}

		// The key was there before tend: it stays, in its renewed copy.
		h.apply(h.graph(""))
		dnfRepoAbsent(h, "tend-renewed")
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
	})
}

// TestDnfRepositoryRenewedKeyInstalls: with an expired copy of the
// repository's key in the keyring, rpm 4.19 and later refuse its packages;
// once the spec holds the renewed key, they install. The test signs a
// package with a key built in 2020 that expired that year, renews the
// key, and serves the package from a file:// repository.
func TestDnfRepositoryRenewedKeyInstalls(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		if h.root("rpmkeys --list").Run() != nil {
			t.Skip("rpm before 4.19 ignores expiry")
		}
		h.install("rpm-build", "rpm-sign", "createrepo_c", "gnupg2")
		h.fixture(`set -e
export GNUPGHOME=/root/tend-exp-gnupg
rm -rf $GNUPGHOME /srv/tend-exp-repo /root/tend-exp-build; mkdir -m 700 $GNUPGHOME
gpg --batch --pinentry-mode loopback --passphrase '' --faked-system-time 20200101T000000 --quick-gen-key 'tend expiring <tend-exp@example.com>' rsa2048 sign 1y 2>/dev/null
fpr=$(gpg --list-keys --with-colons tend-exp@example.com | awk -F: '/^fpr/{print $10; exit}')
echo $fpr > /root/tend-exp.fpr
gpg --export --armor $fpr > /root/tend-exp-old.asc
gpg --batch --pinentry-mode loopback --passphrase '' --quick-set-expire $fpr 3y 2>/dev/null
gpg --export --armor $fpr > /root/tend-exp-new.asc
mkdir -p /root/tend-exp-build/SPECS
printf 'Name: tend-exp-test\nVersion: 1\nRelease: 1\nSummary: test\nLicense: MIT\nBuildArch: noarch\n%%description\ntest\n%%files\n' > /root/tend-exp-build/SPECS/t.spec
rpmbuild --define "_topdir /root/tend-exp-build" -bb /root/tend-exp-build/SPECS/t.spec >/dev/null 2>&1
rpmsign --define "_gpg_name $fpr" --addsign /root/tend-exp-build/RPMS/noarch/*.rpm >/dev/null 2>&1
mkdir -p /srv/tend-exp-repo && cp /root/tend-exp-build/RPMS/noarch/*.rpm /srv/tend-exp-repo/ && createrepo_c -q /srv/tend-exp-repo
rpm --import /root/tend-exp-old.asc 2>/dev/null`,
			"rpm -e tend-exp-test 2>/dev/null; rm -rf /root/tend-exp-gnupg /srv/tend-exp-repo /root/tend-exp-build /root/tend-exp-old.asc /root/tend-exp-new.asc /root/tend-exp.fpr")
		fpr := strings.TrimSpace(h.sh("cat /root/tend-exp.fpr"))
		h.fixture("true", dnfRepoUntrust(fpr))
		old, renewed := h.sh("cat /root/tend-exp-old.asc"), h.sh("cat /root/tend-exp-new.asc")
		cfg := func(key string) *graph.Graph {
			return h.graph(`
dnf_repository "exp" {
  name = "tend-exp"
  url  = "file:///srv/tend-exp-repo"
  key  = file("`+key+`")
}`, "old.asc", old, "new.asc", renewed)
		}
		h.apply(cfg("old.asc"))
		if out, err := h.try("dnf -y install tend-exp-test"); err == nil {
			t.Fatalf("installed with the expired copy:\n%s", out)
		}
		h.apply(cfg("new.asc"))
		out, err := h.try("dnf -y install tend-exp-test")
		h.root("rpm -e tend-exp-test").Run()
		h.apply(h.graph(""))
		if err != nil {
			t.Fatalf("the renewed key is not the one rpm trusts: %v\n%s", err, out)
		}
	})
}

// TestDnfRepositoryHidesCredentials: the plan shows no diff of a .repo
// file it replaces that holds credentials, a private repository's, nor of
// one whose content a resource hides (a sensitive file).
func TestDnfRepositoryHidesCredentials(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		repo := func(addr, name string) string {
			return `
dnf_repository "` + addr + `" {
  name    = "` + name + `"
  url     = "` + dnfRepoGH + `"
  key     = file("github-cli-2026.asc")
  enabled = false
}`
		}
		vendor := "[tend-priv]\nname=private\nbaseurl=https://cli.github.com/packages/rpm\nenabled=0\nusername=tend\npassword=hunter2-secret\n"
		h.fixture("printf %s "+quote(vendor)+" > "+dnfRepoRepoPath+"tend-priv.repo", "rm -f "+dnfRepoRepoPath+"tend-priv.repo")
		g := dnfRepoGraph(t, h, repo("priv", "tend-priv"))
		p := h.plan(g)
		if got := summary(p); got != "dnf_repository.priv:create(adopt)" || !p.Changes[0].Sensitive || p.Changes[0].TextDiff != "" {
			t.Fatalf("adopting credentials: %s, sensitive %v, diff:\n%s", got, p.Changes[0].Sensitive, p.Changes[0].TextDiff)
		}
		h.apply(g)
		h.apply(h.graph(removed("dnf_repository.priv", "delete")))

		// A token in the URL's path, which no rule finds, in a sensitive file.
		h.apply(h.graph(`
file "sec" {
  path      = "/etc/yum.repos.d/tend-sec.repo"
  content   = "[tend-sec]\nname=tend-sec\nbaseurl=https://cli.github.com/packages/rpm/s3cr3t-t0ken/\nenabled=0\n"
  sensitive = true
}`))
		g = dnfRepoGraph(t, h, repo("sec", "tend-sec"))
		p = h.plan(g)
		var shown bool
		for _, c := range p.Changes {
			shown = shown || strings.Contains(c.TextDiff, "s3cr3t-t0ken")
			if c.Address == "dnf_repository.sec" && !c.Sensitive {
				t.Errorf("%s is not sensitive", c.Address)
			}
		}
		h.apply(g)
		h.apply(h.graph(""))
		if shown {
			t.Fatalf("the plan shows the sensitive file's content: %s", summary(p))
		}
	})
}

// TestDnfRepositoryLeavesOthersAlone: the plan fails where writing the
// repository's files would change other repositories: its .repo file
// defining others, which tend's file would drop, and its key file being
// another repository's key.
func TestDnfRepositoryLeavesOthersAlone(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.fixture(`printf '[tend-multi]\nbaseurl=https://example.com/a\nenabled=0\n\n[tend-multi-source]\nbaseurl=https://example.com/b\nenabled=0\n' > `+dnfRepoRepoPath+`tend-multi.repo
printf '[tend-vendor]\nbaseurl=https://example.com/v\nenabled=0\ngpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-tend-vendor-$releasever\n' > `+dnfRepoRepoPath+`tend-vendor.repo`,
			"rm -f "+dnfRepoRepoPath+"tend-multi.repo "+dnfRepoRepoPath+"tend-vendor.repo")
		repo := func(name string) string {
			return `
dnf_repository "x" {
  name    = "` + name + `"
  url     = "` + dnfRepoGH + `"
  key     = file("github-cli-2026.asc")
  enabled = false
}`
		}
		planFails(t, h, repo("tend-multi"), []string{"repository tend-multi-source is defined in " + dnfRepoRepoPath + "tend-multi.repo, which this resource would replace: name this resource differently"}, dnfRepoKeys(t)...)
		planFails(t, h, repo("tend-vendor-9"), []string{"repository tend-vendor in " + dnfRepoRepoPath + "tend-vendor.repo takes its key from file:///etc/pki/rpm-gpg/RPM-GPG-KEY-tend-vendor-$releasever, this resource's key file: name this resource differently"}, dnfRepoKeys(t)...)

		// The distribution's: a key file in /etc/pki/rpm-gpg that its
		// repositories name (EL; Fedora's are in /usr/share), and a .repo
		// file named other than its repositories.
		if key := strings.TrimSpace(h.sh(`for k in $(grep -hoE 'file:///etc/pki/rpm-gpg/RPM-GPG-KEY-[A-Za-z0-9_-]+([[:space:]]|$)' /etc/yum.repos.d/*.repo 2>/dev/null | sort -u); do test -f "${k#file://}" && echo "$k" && break; done; true`)); key != "" {
			planFails(t, h, repo(strings.TrimPrefix(key, "file:///etc/pki/rpm-gpg/RPM-GPG-KEY-")), []string{"takes its key from " + key}, dnfRepoKeys(t)...)
		}
		for _, f := range strings.Fields(h.sh("ls /etc/yum.repos.d/*.repo 2>/dev/null; true")) {
			name := strings.TrimSuffix(path.Base(f), ".repo")
			ids := strings.Fields(h.sh(`sed -n 's/^\[\(.*\)\]$/\1/p' ` + f))
			if len(ids) > 0 && !slices.Contains(ids, name) && dnfRepoNameRE.MatchString(name) && name != "main" {
				planFails(t, h, repo(name), []string{" is defined in " + f + ", which this resource would replace"}, dnfRepoKeys(t)...)
				break
			}
		}
	})
}

// TestDnfRepositoryKeyCopy: the rpm keyring holds all the spec's copy says
// of a key: a subkey the vendor added and its revocation reach rpm, merged
// into the copy it holds; a config going back to an older copy takes
// nothing out of it.
func TestDnfRepositoryKeyCopy(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.fixture("true", dnfRepoUntrust(dnfRepoKeyRev))
		before := dnfRepoKeyring(h)
		cfg := func(key string) *graph.Graph {
			return dnfRepoGraph(t, h, `
dnf_repository "rev" {
  name    = "tend-rev"
  url     = "`+dnfRepoGH+`"
  key     = file("`+key+`")
  enabled = false
}`)
		}
		step := func(key, plan, copy string) {
			t.Helper()
			if got := summary(h.apply(cfg(key))); got != plan {
				t.Fatalf("%s: %s", key, got)
			}
			if got := dnfRepoCopy(h, dnfRepoKeyRev); got != copy {
				t.Fatalf("%s: the keyring's copy has %s, want %s", key, got, copy)
			}
		}
		step("tend-rev-live.asc", "dnf_repository.rev:create", "0 subkeys, revoked false")
		step("tend-rev-subkey.asc", "dnf_repository.rev:update", "1 subkeys, revoked false")
		step("tend-rev-revoked.asc", "dnf_repository.rev:update", "1 subkeys, revoked true")
		// The revocation stays: the keyring's copy holds the older one.
		step("tend-rev-live.asc", "dnf_repository.rev:update", "1 subkeys, revoked true")

		// The copy as first published put back by hand: drift, and the
		// config's copy reaches the keyring again.
		h.apply(cfg("tend-rev-revoked.asc"))
		h.sh(dnfRepoUntrust(dnfRepoKeyRev) + "\n" + dnfRepoImport(t, "tend-rev-live.asc"))
		p := h.plan(cfg("tend-rev-revoked.asc"))
		if got := dnfRepoDrift(p, "dnf_repository.rev"); got != "trusted" || summary(p) != "dnf_repository.rev:update" {
			t.Fatalf("drift %q, changes %s", got, summary(p))
		}
		h.apply(cfg("tend-rev-revoked.asc"))
		if got := dnfRepoCopy(h, dnfRepoKeyRev); got != "1 subkeys, revoked true" {
			t.Fatalf("put back: %s", got)
		}

		h.apply(h.graph(""))
		dnfRepoAbsent(h, "tend-rev")
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
	})
}

// TestDnfRepositoryRevokedKeyRefused: once the config holds the revoked
// copy of the repository's key, rpm 4.19 and later refuse the packages it
// signed. The test signs a package with a key it makes, serves it from a
// file:// repository, then revokes the key.
func TestDnfRepositoryRevokedKeyRefused(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		if h.root("rpmkeys --list").Run() != nil {
			t.Skip("rpm before 4.19 ignores revocations")
		}
		h.install("rpm-build", "rpm-sign", "createrepo_c", "gnupg2")
		h.fixture(`set -e
export GNUPGHOME=/root/tend-rev-gnupg
rm -rf $GNUPGHOME /srv/tend-rev-repo /root/tend-rev-build; mkdir -m 700 $GNUPGHOME
gpg --batch --pinentry-mode loopback --passphrase '' --quick-gen-key 'tend revoked <tend-rev@example.com>' rsa2048 sign never 2>/dev/null
fpr=$(gpg --list-keys --with-colons tend-rev@example.com | awk -F: '/^fpr/{print $10; exit}')
echo $fpr > /root/tend-rev.fpr
gpg --export --armor $fpr > /root/tend-rev-live.asc
mkdir -p /root/tend-rev-build/SPECS
printf 'Name: tend-rev-test\nVersion: 1\nRelease: 1\nSummary: test\nLicense: MIT\nBuildArch: noarch\n%%description\ntest\n%%files\n' > /root/tend-rev-build/SPECS/t.spec
rpmbuild --define "_topdir /root/tend-rev-build" -bb /root/tend-rev-build/SPECS/t.spec >/dev/null 2>&1
rpmsign --define "_gpg_name $fpr" --addsign /root/tend-rev-build/RPMS/noarch/*.rpm >/dev/null 2>&1
mkdir -p /srv/tend-rev-repo && cp /root/tend-rev-build/RPMS/noarch/*.rpm /srv/tend-rev-repo/ && createrepo_c -q /srv/tend-rev-repo
sed 's/^:-----BEGIN/-----BEGIN/' $GNUPGHOME/openpgp-revocs.d/$fpr.rev > /root/tend-rev.rev
gpg --batch --import /root/tend-rev.rev 2>/dev/null
gpg --export --armor $fpr > /root/tend-rev-revoked.asc`,
			"rpm -e tend-rev-test 2>/dev/null; rm -rf /root/tend-rev-gnupg /srv/tend-rev-repo /root/tend-rev-build /root/tend-rev-live.asc /root/tend-rev-revoked.asc /root/tend-rev.rev /root/tend-rev.fpr")
		fpr := strings.TrimSpace(h.sh("cat /root/tend-rev.fpr"))
		h.fixture("true", dnfRepoUntrust(fpr))
		live, revoked := h.sh("cat /root/tend-rev-live.asc"), h.sh("cat /root/tend-rev-revoked.asc")
		cfg := func(key string) *graph.Graph {
			return h.graph(`
dnf_repository "rev" {
  name = "tend-rev-signed"
  url  = "file:///srv/tend-rev-repo"
  key  = file("`+key+`")
}`, "live.asc", live, "revoked.asc", revoked)
		}
		install := func() (string, error) {
			out, err := h.try("dnf -y install tend-rev-test")
			h.root("rpm -e tend-rev-test").Run()
			return out, err
		}
		h.apply(cfg("live.asc"))
		if out, err := install(); err != nil {
			t.Fatalf("does not install with the live key: %v\n%s", err, out)
		}
		if got := summary(h.apply(cfg("revoked.asc"))); got != "dnf_repository.rev:update" {
			t.Fatalf("revoked: %s", got)
		}
		out, err := install()
		h.apply(h.graph(""))
		if err == nil {
			t.Fatalf("the config holds the revoked key, and rpm still installs a package it signed:\n%s", out)
		}
	})
}

// TestDnfRepositoryRecreated: both files removed by hand, the next apply
// creates the repository again; the keys tend imported for it stay its
// own: a key the config drops later leaves the keyring, and removal leaves
// the keyring as before.
func TestDnfRepositoryRecreated(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.fixture("true", dnfRepoUntrust(dnfRepoKey2026, dnfRepoKeyTend))
		before := dnfRepoKeyring(h)
		gh, tend := dnfRepoKey(t, "github-cli-2026.asc"), dnfRepoKey(t, "tend-renewed.asc")
		cfg := func(key string) *graph.Graph {
			return h.graph(`
dnf_repository "r" {
  name    = "tend-recreate"
  url     = "`+dnfRepoGH+`"
  key     = file("keys.asc")
  enabled = false
}`, "keys.asc", key)
		}
		h.apply(cfg(gh + tend))
		if !dnfRepoTrusts(h, dnfRepoKey2026) || !dnfRepoTrusts(h, dnfRepoKeyTend) {
			t.Fatalf("keys not imported: %q", dnfRepoKeyring(h))
		}
		h.sh("rm " + dnfRepoRepoPath + "tend-recreate.repo " + dnfRepoKeyPath + "tend-recreate")
		if got := summary(h.apply(cfg(gh + tend))); got != "dnf_repository.r:create" {
			t.Fatalf("recreate: %s", got)
		}
		h.apply(cfg(tend))
		if dnfRepoTrusts(h, dnfRepoKey2026) || !dnfRepoTrusts(h, dnfRepoKeyTend) {
			t.Fatalf("rotated: keyring %q", dnfRepoKeyring(h))
		}

		// Removed by hand again, and created again with a key dropped.
		h.apply(cfg(gh + tend))
		h.sh("rm " + dnfRepoRepoPath + "tend-recreate.repo " + dnfRepoKeyPath + "tend-recreate")
		if got := summary(h.apply(cfg(tend))); got != "dnf_repository.r:create" {
			t.Fatalf("recreate: %s", got)
		}
		if dnfRepoTrusts(h, dnfRepoKey2026) || !dnfRepoTrusts(h, dnfRepoKeyTend) {
			t.Fatalf("recreated without a key: keyring %q", dnfRepoKeyring(h))
		}

		h.apply(h.graph(""))
		dnfRepoAbsent(h, "tend-recreate")
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
	})
}

// TestDnfRepositoryKeepsKeysFromBefore: a key the keyring held before tend
// stays when the repository is renamed, or handed to a second repository
// with the same key, and then removed: tend did not add it.
func TestDnfRepositoryKeepsKeysFromBefore(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.fixture(dnfRepoImport(t, "github-cli-2026.asc"), dnfRepoUntrust(dnfRepoKey2026))
		before := dnfRepoKeyring(h)
		if !dnfRepoTrusts(h, dnfRepoKey2026) {
			t.Fatalf("fixture: keyring %q", before)
		}
		repo := func(addr, name string) string {
			return `
dnf_repository "` + addr + `" {
  name    = "` + name + `"
  url     = "` + dnfRepoGH + `"
  key     = file("github-cli-2026.asc")
  enabled = false
}`
		}
		kept := func(step string) {
			t.Helper()
			if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
				t.Fatalf("%s: keyring %q, before %q", step, got, before)
			}
		}
		h.apply(dnfRepoGraph(t, h, repo("r", "tend-old")))
		if got := summary(h.apply(dnfRepoGraph(t, h, repo("r", "tend-new")))); got != "dnf_repository.r:replace" {
			t.Fatalf("rename: %s", got)
		}
		dnfRepoAbsent(h, "tend-old")
		h.apply(h.graph(""))
		dnfRepoAbsent(h, "tend-new")
		kept("renamed, then removed")

		h.apply(dnfRepoGraph(t, h, repo("a", "tend-a")))
		h.apply(dnfRepoGraph(t, h, repo("a", "tend-a")+repo("b", "tend-b")))
		h.apply(dnfRepoGraph(t, h, repo("b", "tend-b")))
		kept("the first removed")
		h.apply(h.graph(""))
		dnfRepoAbsent(h, "tend-a")
		dnfRepoAbsent(h, "tend-b")
		kept("both removed")
	})
}

// TestDnfRepositoryRemovalKeepsManagedFiles renames a repository while file
// resources take over its old files: removing the old name, after that,
// leaves them. Both at once are refused. The files are tend's own, also when
// someone took the key out of the rpm keyring: removing them needs no decision.
// When someone changed one of them, they are adopted.
func TestDnfRepositoryRemovalKeepsManagedFiles(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		repo := func(name string) string {
			return `
dnf_repository "r" {
  name       = "` + name + `"
  url        = "` + dnfRepoGH + `"
  key        = file("github-cli-2026.asc")
  enabled    = false
}`
		}
		files := `
file "repo" {
  path    = "` + dnfRepoRepoPath + `tend-old.repo"
  content = "[tend-old]\nname=mine\nbaseurl=https://example.com/\nenabled=0\n"
}

file "key" {
  path    = "` + dnfRepoKeyPath + `tend-old"
  content = "mine"
}`
		h.refused(dnfRepoGraph(t, h, files+repo("tend-old")), "both manage "+dnfRepoRepoPath+"tend-old.repo: keep one")
		for _, by := range []struct{ name, hand, adopts string }{
			{"nobody", "true", ""},
			{"rpm", dnfRepoUntrust(dnfRepoKey2026), ""},
			{"hand, the .repo file", "echo '# theirs' >> " + dnfRepoRepoPath + "tend-old.repo", "(adopt)"},
			{"hand, the key file", "echo theirs >> " + dnfRepoKeyPath + "tend-old", "(adopt)"},
		} {
			h.apply(dnfRepoGraph(t, h, repo("tend-old")))
			h.sh(by.hand)
			want := "dnf_repository.r:replace file.key:create" + by.adopts + " file.repo:create" + by.adopts
			if got := attrSorted(summary(h.apply(dnfRepoGraph(t, h, files+repo("tend-new"))))); got != want {
				t.Fatalf("changed by %s: got %s, want %s", by.name, got, want)
			}
			if got := h.sh("cat " + dnfRepoRepoPath + "tend-old.repo " + dnfRepoKeyPath + "tend-old"); got != "[tend-old]\nname=mine\nbaseurl=https://example.com/\nenabled=0\nmine" {
				t.Fatalf("the files: %q", got)
			}
			after := ""
			if by.adopts != "" {
				h.undecided(h.graph(""), "file.key", "file.repo")
				after = removed("file.key", "delete") + removed("file.repo", "delete")
			}
			h.apply(h.graph(after))
			dnfRepoAbsent(h, "tend-old")
		}
	})
}

// TestDnfRepositoryCommentedSections: a section header followed by a
// comment, which dnf 4 and dnf5 read as the repository, counts as any
// other: its id taken in another file, another repository in the
// resource's file, and another repository's key file are refused.
func TestDnfRepositoryCommentedSections(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.fixture(`mkdir -p /etc/pki/rpm-gpg
printf '[tend-dup] # the vendor repository\nname=vendor\nbaseurl=https://example.com/vendor\nenabled=0\n' > `+dnfRepoRepoPath+`tend-vendor-dup.repo
printf '[tend-own]\nname=a\nbaseurl=https://example.com/a\nenabled=0\n\n[tend-own-source] # sources\nname=b\nbaseurl=https://example.com/b\nenabled=0\n' > `+dnfRepoRepoPath+`tend-own.repo
printf '  [tend-kv] # the vendor repository\nname=v\nbaseurl=https://example.com/v\nenabled=0\ngpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-tend-kshared\n' > `+dnfRepoRepoPath+`tend-kv.repo
cp /dev/null /etc/pki/rpm-gpg/RPM-GPG-KEY-tend-kshared`,
			"rm -f "+dnfRepoRepoPath+"tend-vendor-dup.repo "+dnfRepoRepoPath+"tend-own.repo "+dnfRepoRepoPath+"tend-kv.repo /etc/pki/rpm-gpg/RPM-GPG-KEY-tend-kshared")
		if got := h.sh("dnf -q repolist --all 2>&1"); !strings.Contains(got, "tend-dup") || !strings.Contains(got, "tend-own-source") || !strings.Contains(got, "tend-kv") {
			t.Fatalf("dnf does not read the fixtures: %s", got)
		}
		repo := func(name string) string {
			return `
dnf_repository "x" {
  name    = "` + name + `"
  url     = "` + dnfRepoGH + `"
  key     = file("github-cli-2026.asc")
  enabled = false
}`
		}
		planFails(t, h, repo("tend-dup"), []string{"repository tend-dup is already defined in " + dnfRepoRepoPath + "tend-vendor-dup.repo"}, dnfRepoKeys(t)...)
		planFails(t, h, repo("tend-own"), []string{"repository tend-own-source is defined in " + dnfRepoRepoPath + "tend-own.repo, which this resource would replace"}, dnfRepoKeys(t)...)
		planFails(t, h, repo("tend-kshared"), []string{"repository tend-kv in " + dnfRepoRepoPath + "tend-kv.repo takes its key from file:///etc/pki/rpm-gpg/RPM-GPG-KEY-tend-kshared, this resource's key file"}, dnfRepoKeys(t)...)
	})
}

// TestDnfRepositoryAdoptedLink: a .repo file and a key file that are
// symlinks to a vendor's files elsewhere are adopted: tend's files replace
// the links, not what they point to, and removal leaves the targets too.
func TestDnfRepositoryAdoptedLink(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		vendor := "[tend-link]\nname=vendor\nbaseurl=https://cli.github.com/packages/rpm\nenabled=0\n"
		key := dnfRepoKey(t, "tend-renewed.asc")
		h.fixture("mkdir -p /etc/tend-vendor /etc/pki/rpm-gpg && printf %s "+quote(vendor)+" > /etc/tend-vendor/tend-link.repo && printf %s "+quote(key)+" > /etc/tend-vendor/key && "+
			"ln -s /etc/tend-vendor/tend-link.repo "+dnfRepoRepoPath+"tend-link.repo && ln -s ../../tend-vendor/key "+dnfRepoKeyPath+"tend-link",
			"rm -rf /etc/tend-vendor "+dnfRepoRepoPath+"tend-link.repo "+dnfRepoKeyPath+"tend-link; "+dnfRepoUntrust(dnfRepoKey2026))
		g := dnfRepoGraph(t, h, `
dnf_repository "l" {
  name    = "tend-link"
  url     = "`+dnfRepoGH+`"
  key     = file("github-cli-2026.asc")
  enabled = false
}`)
		if got := summary(h.apply(g)); got != "dnf_repository.l:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c %F " + dnfRepoRepoPath + "tend-link.repo " + dnfRepoKeyPath + "tend-link"); got != "regular file\nregular file\n" {
			t.Fatalf("tend's files: %s", got)
		}
		h.apply(h.graph(removed("dnf_repository.l", "delete")))
		dnfRepoAbsent(h, "tend-link")
		if got := h.sh("cat /etc/tend-vendor/tend-link.repo /etc/tend-vendor/key"); got != vendor+key {
			t.Fatalf("the links' targets changed:\n%s", got)
		}
	})
}

// TestDnfRepositoryRemovalLeavesOthersAlone: a person put another
// repository in the resource's .repo file, or pointed another one at its key
// file. The plan refuses to go on, and doing as it says, naming the
// resource differently, does not delete what the other repository needs:
// the removal of the old one fails until that is moved.
func TestDnfRepositoryRemovalLeavesOthersAlone(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.fixture("true", "rm -f "+dnfRepoRepoPath+"tend-r1.repo "+dnfRepoRepoPath+"tend-other.repo "+dnfRepoKeyPath+"tend-r1; "+dnfRepoUntrust(dnfRepoKey2026))
		before := dnfRepoKeyring(h)
		repo := func(name string) *graph.Graph {
			return dnfRepoGraph(t, h, `
dnf_repository "r" {
  name    = "`+name+`"
  url     = "`+dnfRepoGH+`"
  key     = file("github-cli-2026.asc")
  enabled = false
}`)
		}
		fails := func(g *graph.Graph, want string) {
			t.Helper()
			if err := dnfRepoApplyErr(h, g); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want %q", err, want)
			}
			if !h.exists(dnfRepoRepoPath+"tend-r1.repo") || !h.exists(dnfRepoKeyPath+"tend-r1") || !dnfRepoTrusts(h, dnfRepoKey2026) {
				t.Fatal("the failed removal took part of the repository")
			}
		}
		h.apply(repo("tend-r1"))
		h.sh(`printf '\n[tend-other]\nbaseurl=https://example.com/o\nenabled=0\n' >> ` + dnfRepoRepoPath + `tend-r1.repo`)
		inFile := "repository tend-other is defined in " + dnfRepoRepoPath + "tend-r1.repo, which removing this resource deletes: move it to a file of its own"
		fails(repo("tend-r2"), inFile)
		fails(h.graph(""), inFile)

		h.sh(`printf '[tend-other]\nbaseurl=https://example.com/o\nenabled=0\ngpgkey=file://` + dnfRepoKeyPath + `tend-r1\n' > ` + dnfRepoRepoPath + `tend-other.repo
sed -i '/^$/,$d' ` + dnfRepoRepoPath + `tend-r1.repo`)
		fails(h.graph(""), "repository tend-other in "+dnfRepoRepoPath+"tend-other.repo takes its key from file://"+dnfRepoKeyPath+"tend-r1, which removing this resource deletes: give it a key file of its own")

		h.sh("rm " + dnfRepoRepoPath + "tend-other.repo")
		h.apply(h.graph(""))
		dnfRepoAbsent(h, "tend-r1")
		dnfRepoAbsent(h, "tend-r2")
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
	})
}

// TestDnfRepositoryReplaceForgets: a rename with on_remove forget leaves the
// old repository whole: its key stays trusted when the new one, which
// shares it, is removed. Taken on again and deleted, it goes with the key,
// which tend added.
func TestDnfRepositoryReplaceForgets(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		h.fixture("true", "rm -f "+dnfRepoRepoPath+"tend-f1.repo "+dnfRepoKeyPath+"tend-f1; "+dnfRepoUntrust(dnfRepoKey2026))
		before := dnfRepoKeyring(h)
		repo := func(name string) *graph.Graph {
			return dnfRepoGraph(t, h, `
dnf_repository "r" {
  name    = "`+name+`"
  url     = "`+dnfRepoGH+`"
  key     = file("github-cli-2026.asc")
  enabled = false
  lifecycle {
    on_remove = "forget"
  }
}`)
		}
		h.apply(repo("tend-f1"))
		h.apply(repo("tend-f2"))
		h.apply(h.graph(removed("dnf_repository.r", "delete")))
		dnfRepoAbsent(h, "tend-f2")
		if !h.exists(dnfRepoRepoPath+"tend-f1.repo") || !h.exists(dnfRepoKeyPath+"tend-f1") || !dnfRepoTrusts(h, dnfRepoKey2026) {
			t.Fatal("the forgotten repository did not stay whole")
		}
		if got := summary(h.apply(repo("tend-f1"))); got != "dnf_repository.r:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("dnf_repository.r", "delete")))
		dnfRepoAbsent(h, "tend-f1")
		if got := dnfRepoKeyring(h); !slices.Equal(got, before) {
			t.Fatalf("keyring %q, before %q", got, before)
		}
	})
}
