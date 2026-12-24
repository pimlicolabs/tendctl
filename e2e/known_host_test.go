package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// Keys made with ssh-keygen for these tests; khCert is khEd2 signed as a
// host key by khCA.
const (
	khEd   = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFygGoBVUIv0aQVkNmIox9ZqYf7/W5SIXu+5ABc8V89u"
	khEd2  = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEEWTlZlnomYCMTNCLPb2lFxnZ9PwqKQEsG+3UF0S/d7"
	khEC   = "ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBOPIcdOKD30zzRbLANRMtUjnyRd3mLJ2hfNSv+CuB0hHtF/Pvpx6DUrcgi6FkwkoByypejapqVRXdMfQ2lMixs4="
	khRSA  = "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQCVjmrMJDYWjwM8qZx/GCXEtJzhWJWmmIxEOhOvmTI5qUar8oGLt+OLgfzMh6foOe3IAcYtoahMzesXC6Nba0eSSr4EIUtmon7gjC11a+RARBoVyBALtNrx1JTDJaB1uEYwEgKU7gm0JMELEaTUlB3YiXuWTVw+vlOQ8hSVhIROF1kzaa3/mGOxxigCE7jQGnHL2OGwhmRk4IbhEeQoymIsa33QyUw0QLBnZq/l/L0fGi2QOIzuCOi78vIC/CYxImBzrWIC10m68l3tu/Lb89xSigaD5pQdUAE4tRuo5iwsILHgCBEftc/uCFcUeTt9N6IUSk4rxECslXXwhJvLknz1"
	khCA   = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIG+tVCOfWbasqFz1wjuRC+YXo61Ue/jyvrb5+cf4mhj+"
	khCA2  = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIIE/24qJieamzSI3c6w0iE8NFRIZxvnyDld7NdFhkrXD"
	khCert = "ssh-ed25519-cert-v01@openssh.com AAAAIHNzaC1lZDI1NTE5LWNlcnQtdjAxQG9wZW5zc2guY29tAAAAIJHTfjOXHIc8tHEyav/Xg/4N9wSa3a2dTDB7KJs3x2fSAAAAIEEWTlZlnomYCMTNCLPb2lFxnZ9PwqKQEsG+3UF0S/d7AAAAAAAAAAAAAAACAAAABGhvc3QAAAARAAAADWJhZC50ZW5kLnRlc3QAAAAAAAAAAP//////////AAAAAAAAAAAAAAAAAAAAMwAAAAtzc2gtZWQyNTUxOQAAACBvrVQjn1m2rKhc9cI7kQvmF6OtVHv48r62+fnH+JoY/gAAAFMAAAALc3NoLWVkMjU1MTkAAABAdvPQ25CiRFwwvSZgy+zSHV0qTLMdB3wObisnMv4EtZ5JUhJK1ahuev/ntq8gK9quA2li4H6ZwqVS0i44zZQEBw=="
	// git.tend.test as ssh-keygen -H hashed it, with khRSA.
	khHashedGitRSA = "|1|3HeApiCLD0zDryPnmridupnQcGw=|pbbG0UQMPDN9HgRlmDwl4/75zJM= " + khRSA
	// Ansible's known_hosts test fixture, existing_known_hosts.
	khAnsibleExisting = `example.com ssh-dss AAAAB3NzaC1kc3MAAACBALT8YHxZ59d8yX4oQNPbpdK9AMPRQGKFY9X13S2fp4UMPijiB3ETxU1bAyVTjTbsoag065naFt13aIVl+u0MDPfMuYgVJFEorAZkDlBixvT25zpKyQhI4CtHhZ9Y9YWug4xLqSaFUYEPO31Bie7k8xRfDwsHtzTRPp/0zRURwARHAAAAFQDLx2DZMm3cR8cZtbq4zdSvkXLh0wAAAIAalkQYziu2b5dDRQMiFpDLpPdbymyVhDMmRKnXwAB1+dhGyJLGvfe0xO+ibqGXMp1aZ1iC3a/vHTpYKDVqKIIpFg5r0fxAcAZkJR0aRC8RDxW/IclbIliETD71osIT8I47OFc7vAVCWP8JbV3ZYzR+i98WUkmZ4/ZUzsDl2gi7WAAAAIAsdTGwAo4Fs784TdP2tIHCqxAIz2k4tWmZyeRmXkH5K/P1o9XSh3RNxvFKK7BY6dQK+h9jLunMBs0SCzhMoTcXaJq331kmLJltjq5peo0PnLGnQz5pas0PD7p7gb+soklmHoVp7J2oMC/U4N1Rxr6g9sv8Rpsf1PTPDT3sEbze6A== root@freezer
|1|d71/U7CbOH3Su+d2zxlbmiNfXtI=|g2YSPAVoK7bmg16FCOOPKTZe2BM= ssh-rsa AAAAB3NzaC1yc2EAAAABIwAAAQEAq2A7hRGmdnm9tUDbO9IDSwBK6TbQa+PXYPCPy6rbTrTtw7PHkccKrpp0yVhp5HdEIcKr6pLlVDBfOLX9QUsyCOV0wzfjIJNlGEYsdlLJizHhbn2mUjvSAHQqZETYP81eFzLQNnPHt4EVVUh7VfDESU84KezmD5QlWpXLmvU31/yMf+Se8xhHTvKSCZIFImWwoG6mbUoWf9nzpIoaSjB+weqqUUmpaaasXVal72J+UX2B+2RPW3RcT0eOzQgqlJL3RKrTJvdsjE3JEAvGq3lGHSZXy28G3skua2SmVi/w4yCE6gbODqnTWlg7+wC604ydGXA8VJiS5ap43JXiUFFAaQ==
|1|L0TqxOhAVh6mLZ2lbHdTv3owun0=|vn0La5pbHNxin3XzQQdvaOulvVU= ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBCNLCAA/SjVF3jkmlAlkgh+GtZdgxtusHaK66fcA7XSgCpQOdri1dGmND6pQDGwsxiKMy4Ou1GB2DR4N0G9T5E8=
|1|WPo7yAOdlQKLSuRatNJCmDoga0k=|D/QybGglKokWuEQUe9Okpy5uSh0= ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBCNLCAA/SjVF3jkmlAlkgh+GtZdgxtusHaK66fcA7XSgCpQOdri1dGmND6pQDGwsxiKMy4Ou1GB2DR4N0G9T5E8=
@cert-authority *.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDXh1gk2xgS2MekPvo7ZEKiOT7HoyvOAzai2GqoLXGHO
# example.net ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIM6OSqweGdPdQ/metQaf738AdN3P+itYp1AypOTgXkyj root@localhost
`
	khFile = "/etc/ssh/ssh_known_hosts"
)

// khClient installs the ssh client outside tend: /etc/ssh, and ssh-keygen
// to check the files with.
func khClient(h *host) {
	h.t.Helper()
	if h.root("command -v ssh-keygen").Run() == nil {
		return
	}
	if h.family == "debian" {
		h.install("openssh-client")
	} else {
		h.install("openssh-clients")
	}
}

// khNoSystemFile sets a system known_hosts file the host has aside for the
// test, and puts it back afterwards.
func khNoSystemFile(h *host) {
	h.t.Helper()
	h.fixture("if [ -e "+khFile+" ]; then mv "+khFile+" "+khFile+".tend-saved; fi",
		"if [ -e "+khFile+".tend-saved ]; then mv "+khFile+".tend-saved "+khFile+"; fi")
}

// khList is keys as an HCL list.
func khList(keys ...string) string {
	q := make([]string, len(keys))
	for i, k := range keys {
		q[i] = fmt.Sprintf("%q", k)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// khFound is what ssh-keygen -F finds for name in file, without its
// comments; "" when it finds nothing.
func khFound(h *host, file, name string) string {
	h.t.Helper()
	return h.sh("ssh-keygen -f " + file + " -F " + quote(name) + " | grep -v '^#' || true")
}

// khSSHD makes an sshd answer on the host and returns its port: a
// container runs none, so one is started on 2222; a droplet's own answers
// on 22.
func khSSHD(h *host) string {
	h.t.Helper()
	if h.shared {
		return "22"
	}
	h.install("openssh-server")
	h.sh("ssh-keygen -A >/dev/null && mkdir -p /run/sshd && /usr/sbin/sshd -p 2222 -o UsePAM=no")
	return "2222"
}

// khApplyErr plans and applies g, and returns the apply's error.
func khApplyErr(h *host, g *graph.Graph) error {
	h.t.Helper()
	_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
	return err
}

func TestKnownHostClientInTheSameApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khNoSystemFile(h)
		const pin = `
known_host "git" {
  hosts      = ["git.tend.test"]
  keys       = ["` + khEd + `"]
  depends_on = [apt_package.client, dnf_package.client]
}`
		// Without the client, the apply fails and leaves nothing.
		if !h.exists("/etc/ssh") {
			g := h.graph(`
known_host "git" {
  hosts = ["git.tend.test"]
  keys  = ["` + khEd + `"]
}`)
			err := khApplyErr(h, g)
			if err == nil || !strings.Contains(err.Error(), `the ssh client is not installed: install it first, with apt_package "openssh-client" (Debian family) or dnf_package "openssh-clients" (RHEL family) in depends_on`) {
				t.Fatalf("err = %v", err)
			}
			if h.exists(khFile) {
				t.Fatal("a failed create left the file")
			}

			// keys = [] needs no client: there is nothing to remove.
			if got := summary(h.apply(h.graph(`
known_host "git" {
  hosts = ["git.tend.test"]
  keys  = []
}`))); got != "known_host.git:create" {
				t.Fatalf("got %s", got)
			}
			h.apply(h.graph(""))
			if h.exists("/etc/ssh") {
				t.Fatal("keys = [] made /etc/ssh")
			}
		}

		// The package of each family in depends_on: the other family's adds
		// nothing.
		g := h.graph(`
apt_package "client" {
  when = host.os.family == "debian"
  name = "openssh-client"
}
dnf_package "client" {
  when = host.os.family == "rhel"
  name = "openssh-clients"
}` + pin)
		h.apply(g)
		if got := khFound(h, khFile, "git.tend.test"); got != "git.tend.test "+khEd+"\n" {
			t.Fatalf("ssh-keygen -F: %q", got)
		}

		// A droplet had the client before.
		h.apply(h.graph(removed("apt_package.client", "forget") + removed("dnf_package.client", "forget")))
		if h.exists(khFile) {
			t.Fatal("the file tend created is left")
		}
	})
}

func TestKnownHost(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		khNoSystemFile(h)
		cfg := func(keys ...string) *graph.Graph {
			return h.graph(`
known_host "git" {
  hosts = ["git.tend.test", "192.0.2.10"]
  keys  = ` + khList(keys...) + `
}`)
		}
		file := func(want string) {
			t.Helper()
			if got := h.sh("stat -c '%a %U %G' " + khFile + "; cat " + khFile); got != "644 root root\n"+want {
				t.Fatalf("file: %q, want %q", got, want)
			}
		}
		const names = "git.tend.test,192.0.2.10 "

		if got := summary(h.apply(cfg(khEd, khEC, khRSA))); got != "known_host.git:create" {
			t.Fatalf("got %s", got)
		}
		file(names + khEd + "\n" + names + khEC + "\n" + names + khRSA + "\n")
		if got := khFound(h, khFile, "192.0.2.10"); strings.Count(got, "\n") != 3 {
			t.Fatalf("ssh-keygen -F 192.0.2.10: %q", got)
		}

		// A key swapped by hand is drift, and the apply puts it back.
		h.sh("sed -i 's|" + strings.Fields(khEd)[1] + "|" + strings.Fields(khEd2)[1] + "|' " + khFile)
		p := h.plan(cfg(khEd, khEC, khRSA))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "entries" || summary(p) != "known_host.git:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg(khEd, khEC, khRSA))
		file(names + khEC + "\n" + names + khRSA + "\n" + names + khEd + "\n")

		// Other keys: the old ones go, the new one is added.
		p = h.apply(cfg(khEd2, khEC))
		if got := summary(p); got != "known_host.git:update" || p.Changes[0].Diff[0].Attr != "entries" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		file(names + khEC + "\n" + names + khEd2 + "\n")

		// Removing it deletes the file tend created.
		if got := summary(h.apply(h.graph(""))); got != "known_host.git:delete" {
			t.Fatalf("got %s", got)
		}
		if h.exists(khFile) {
			t.Fatal("file not deleted")
		}
	})
}

func TestKnownHostAdopted(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		khClient(h)
		khNoSystemFile(h)
		orig := khAnsibleExisting +
			"alias.tend.test,git.tend.test " + khEd2 + " old\n" +
			khHashedGitRSA + "\n" +
			"git.tend.test " + khEC + " right key\n"
		fileLineFixture(h, khFile, orig)
		h.sh("chmod 0640 " + khFile)
		if h.selinux() {
			h.sh("chcon -t net_conf_t " + khFile)
		}
		kept := func() {
			t.Helper()
			if got := h.sh("stat -c '%a %U' " + khFile); got != "640 root\n" {
				t.Fatalf("metadata: %q", got)
			}
			if h.selinux() && !strings.Contains(h.sh("stat -c %C "+khFile), ":net_conf_t:") {
				t.Fatalf("label lost: %s", h.sh("stat -c %C "+khFile))
			}
		}

		g := h.graph(`
known_host "git" {
  hosts = ["git.tend.test"]
  keys  = ` + khList(khEd, khEC) + `
}`)
		p := h.apply(g)
		if got := summary(p); got != "known_host.git:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		want := khAnsibleExisting +
			"alias.tend.test " + khEd2 + " old\n" +
			"git.tend.test " + khEC + " right key\n" +
			"git.tend.test " + khEd + "\n"
		if got := h.sh("cat " + khFile); got != want {
			t.Fatalf("file: %q, want %q", got, want)
		}
		kept()

		h.undecided(h.graph(""), "known_host.git")
		h.apply(h.graph(removed("known_host.git", "forget")))
		if got := h.sh("cat " + khFile); got != want {
			t.Fatalf("file: %q, want %q", got, want)
		}

		// Deleting it takes the name's keys, and leaves the other lines.
		if got := summary(h.apply(g)); got != "known_host.git:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("known_host.git", "delete")))
		if got, want := h.sh("cat "+khFile), khAnsibleExisting+"alias.tend.test "+khEd2+" old\n"; got != want {
			t.Fatalf("file: %q, want %q", got, want)
		}
		kept()
	})
}

// TestKnownHostReplace changes hosts with names in common: the old record
// is deleted first, so its removal does not take the shared name's entry
// from the new one. The plan shows an adopt, read before the old one went;
// the file tend created stays for the new one, as it is, and still goes at
// the end.
func TestKnownHostReplace(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		khNoSystemFile(h)
		cfg := func(hosts string) *graph.Graph {
			return h.graph(`
known_host "x" {
  hosts = [` + hosts + `]
  keys  = ["` + khEd + `"]
}`)
		}
		h.apply(cfg(`"a.tend.test", "b.tend.test"`))
		if got := h.sh("cat " + khFile); got != "a.tend.test,b.tend.test "+khEd+"\n" {
			t.Fatalf("file: %q", got)
		}
		h.sh("chmod 0600 " + khFile)
		if got := summary(h.apply(cfg(`"a.tend.test"`))); got != "known_host.x:replace(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c %a " + khFile); got != "600\n" {
			t.Fatalf("mode: %q", got)
		}
		if got := khFound(h, khFile, "a.tend.test"); got != "a.tend.test "+khEd+"\n" {
			t.Fatalf("a.tend.test: %q", got)
		}
		if got := khFound(h, khFile, "b.tend.test"); got != "" {
			t.Fatalf("b.tend.test: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(khFile) {
			t.Fatal("file not deleted")
		}
	})
}

func TestKnownHostUserFile(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		khClient(h)
		h.user("tend-kh")
		const ssh = "/home/tend-kh/.ssh"
		cfg := func(hash string) *graph.Graph {
			return h.graph(`
known_host "git" {
  user  = "tend-kh"
  hosts = ["git.tend.test", "2001:db8::1"]
  port  = 2222
  hash  = ` + hash + `
  keys  = ["` + khEd + `"]
}`)
		}
		found := func(name string) string {
			t.Helper()
			return h.as("tend-kh", "ssh-keygen -F "+quote(name)+" | grep -v '^#' || true")
		}

		if got := summary(h.apply(cfg("true"))); got != "known_host.git:create" {
			t.Fatalf("got %s", got)
		}
		group := strings.TrimSpace(h.sh("id -gn tend-kh"))
		if got := h.sh("stat -c '%a %U %G' " + ssh + " " + ssh + "/known_hosts"); got != "700 tend-kh "+group+"\n644 tend-kh "+group+"\n" {
			t.Fatalf("metadata: %q", got)
		}
		if h.selinux() && !strings.Contains(h.sh("stat -c %C "+ssh), ":ssh_home_t:") {
			t.Fatalf("~/.ssh label: %s", h.sh("stat -c %C "+ssh))
		}
		lines := strings.Split(strings.TrimSuffix(h.sh("cat "+ssh+"/known_hosts"), "\n"), "\n")
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "|1|") || !strings.HasSuffix(lines[0], " "+khEd) || !strings.HasPrefix(lines[1], "|1|") {
			t.Fatalf("hashed lines: %q", lines)
		}
		for _, name := range []string{"[git.tend.test]:2222", "[2001:db8::1]:2222"} {
			if got := found(name); !strings.HasSuffix(got, " "+khEd+"\n") || strings.Count(got, "\n") != 1 {
				t.Fatalf("%s: %q", name, got)
			}
		}

		// The user's own ssh-keygen -R is drift, and the key comes back.
		h.as("tend-kh", "ssh-keygen -R '[git.tend.test]:2222' >/dev/null 2>&1 && rm -f ~/.ssh/known_hosts.old")
		if found("[git.tend.test]:2222") != "" {
			t.Fatal("ssh-keygen -R removed nothing")
		}
		p := h.plan(cfg("true"))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "entries" || summary(p) != "known_host.git:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(cfg("true"))
		if got := found("[git.tend.test]:2222"); !strings.HasSuffix(got, " "+khEd+"\n") {
			t.Fatalf("not added again: %q", got)
		}

		// In clear: one line for both names.
		if got := summary(h.apply(cfg("false"))); got != "known_host.git:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + ssh + "/known_hosts"); got != "[git.tend.test]:2222,[2001:db8::1]:2222 "+khEd+"\n" {
			t.Fatalf("file: %q", got)
		}

		// Another port is another resource: the file and ~/.ssh stay for it.
		if got := summary(h.apply(h.graph(`
known_host "git" {
  user  = "tend-kh"
  hosts = ["git.tend.test", "2001:db8::1"]
  port  = 2223
  keys  = ["` + khEd + `"]
}`))); got != "known_host.git:replace" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + ssh + "/known_hosts"); got != "[git.tend.test]:2223,[2001:db8::1]:2223 "+khEd+"\n" {
			t.Fatalf("file: %q", got)
		}

		// Another user is another file: the old one goes, with the ~/.ssh
		// tend created for it.
		h.user("tend-kh2")
		for _, to := range []struct{ user, from string }{{"tend-kh2", "tend-kh"}, {"tend-kh", "tend-kh2"}} {
			if got := summary(h.apply(h.graph(`
known_host "git" {
  user  = "` + to.user + `"
  hosts = ["git.tend.test"]
  keys  = ["` + khEd + `"]
}`))); got != "known_host.git:replace" {
				t.Fatalf("got %s", got)
			}
			if got := h.sh("cat /home/" + to.user + "/.ssh/known_hosts"); got != "git.tend.test "+khEd+"\n" {
				t.Fatalf("file of %s: %q", to.user, got)
			}
			if old := "/home/" + to.from + "/.ssh"; h.exists(old) {
				t.Fatalf("%s left: %s", old, h.sh("ls -la "+old))
			}
		}

		// Removing it deletes the file and ~/.ssh, which tend created.
		h.apply(h.graph(""))
		if h.exists(ssh) {
			t.Fatalf("~/.ssh left: %s", h.sh("ls -la "+ssh))
		}

		// A link out of the home is never followed.
		h.fixture("printf 'x\\n' > /etc/tend-target && mkdir "+ssh+" && ln -s /etc/tend-target "+ssh+"/known_hosts && chown -R tend-kh: "+ssh,
			"rm -rf /etc/tend-target "+ssh)
		if _, err := h.target.Plan(context.Background(), cfg("true")); err == nil || !strings.Contains(err.Error(), ssh+"/known_hosts leads outside /home/tend-kh") {
			t.Fatalf("plan: %v", err)
		}
		if got := h.sh("cat /etc/tend-target"); got != "x\n" {
			t.Fatalf("target: %q", got)
		}
	})
}

// TestKnownHostNewUser makes the user, their home and the pin in one
// apply: a user who does not exist yet reads as absent.
func TestKnownHostNewUser(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		g := h.graph(`
user "u" {
  name = "tend-kh-new"
  home = "/home/tend-kh-new"
}
directory "home" {
  path  = "/home/tend-kh-new"
  owner = user.u.name
  group = user.u.name
  mode  = "0700"
}
known_host "git" {
  user       = user.u.name
  hosts      = ["git.tend.test"]
  keys       = ["` + khEd + `"]
  depends_on = [directory.home]
}`)
		p := h.apply(g)
		if got := summary(p); !strings.Contains(got, "known_host.git:create") || strings.Contains(got, "adopt") {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c %U /home/tend-kh-new/.ssh/known_hosts; cat /home/tend-kh-new/.ssh/known_hosts"); got != "tend-kh-new\ngit.tend.test "+khEd+"\n" {
			t.Fatalf("file: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists("/home/tend-kh-new") {
			t.Fatal("home left")
		}
	})
}

// TestKnownHostInAPurgedHome: a directory that purges the home keeps
// ~/.ssh and the file the pin is in.
func TestKnownHostInAPurgedHome(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		h.user("tend-kh")
		const ssh = "/home/tend-kh/.ssh"
		h.fixture("mkdir -m 0700 "+ssh+" && echo 'other.tend.test "+khEC+"' > "+ssh+"/known_hosts && chown -R tend-kh: "+ssh, "rm -rf "+ssh)
		mode := strings.TrimSpace(h.sh("stat -c %a /home/tend-kh"))
		group := strings.TrimSpace(h.sh("id -gn tend-kh"))
		if h.sh("ls -A /home/tend-kh") == ".ssh\n" {
			t.Log("the home has no skeleton files to purge")
		}
		g := h.graph(`
directory "home" {
  path            = "/home/tend-kh"
  owner           = "tend-kh"
  group           = "` + group + `"
  mode            = "0` + mode + `"
  purge_unmanaged = true
}
known_host "git" {
  user  = "tend-kh"
  hosts = ["git.tend.test"]
  keys  = ["` + khEd + `"]
}`)
		p := h.apply(g)
		for _, c := range p.Changes {
			if c.Address == "known_host.git" && (c.Action != "create" || c.Adopt) {
				t.Fatalf("got %s", summary(p))
			}
		}
		if got := h.sh("ls -A /home/tend-kh"); got != ".ssh\n" {
			t.Fatalf("home: %q", got)
		}
		if got := h.sh("cat " + ssh + "/known_hosts"); got != "other.tend.test "+khEC+"\ngit.tend.test "+khEd+"\n" {
			t.Fatalf("file: %q", got)
		}
	})
}

func TestKnownHostMarkers(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		khNoSystemFile(h)
		cfg := func(ca string) *graph.Graph {
			return h.graph(`
known_host "ca" {
  hosts  = ["*.tend.test", "!bastion.tend.test"]
  keys   = ["` + ca + `"]
  marker = "cert-authority"
}
known_host "revoked" {
  hosts  = ["*"]
  keys   = ["` + khCert + `"]
  marker = "revoked"
}
known_host "host" {
  hosts = ["host.tend.test"]
  keys  = ["` + khEC + `"]
}`)
		}
		h.apply(cfg(khCA))
		lines := map[string]bool{}
		for _, l := range strings.Split(h.sh("cat "+khFile), "\n") {
			lines[l] = true
		}
		for _, l := range []string{"@cert-authority *.tend.test,!bastion.tend.test " + khCA, "@revoked * " + khCert, "host.tend.test " + khEC} {
			if !lines[l] {
				t.Fatalf("no line %q in %q", l, h.sh("cat "+khFile))
			}
		}
		if got := h.sh("ssh-keygen -f " + khFile + " -F x.tend.test"); !strings.Contains(got, " CA\n@cert-authority") || !strings.Contains(got, " REVOKED\n@revoked") {
			t.Fatalf("x.tend.test: %q", got)
		}
		if got := h.sh("ssh-keygen -f " + khFile + " -F bastion.tend.test"); strings.Contains(got, " CA\n") {
			t.Fatalf("bastion.tend.test: %q", got)
		}

		// A new CA key leaves the other lines.
		before := h.sh("grep -v '^@cert-authority' " + khFile)
		if got := summary(h.apply(cfg(khCA2))); got != "known_host.ca:update" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("grep -v '^@cert-authority' " + khFile); got != before {
			t.Fatalf("other lines: %q, want %q", got, before)
		}
		if got := h.sh("grep '^@cert-authority' " + khFile); got != "@cert-authority *.tend.test,!bastion.tend.test "+khCA2+"\n" {
			t.Fatalf("CA: %q", got)
		}

		// The file goes with the last of them, whichever created it.
		h.apply(h.graph(`
known_host "host" {
  hosts = ["host.tend.test"]
  keys  = ["` + khEC + `"]
}`))
		if got := h.sh("cat " + khFile); got != "host.tend.test "+khEC+"\n" {
			t.Fatalf("file: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(khFile) {
			t.Fatalf("file left: %q", h.sh("cat "+khFile))
		}
	})
}

// TestKnownHostRemoveAll: keys = [] removes every key of the names, and
// makes nothing where there is nothing to remove: no ~/.ssh, no user.
func TestKnownHostRemoveAll(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		khNoSystemFile(h)
		orig := "# pinned\nold.tend.test " + khEd + "\nold.tend.test,keep.tend.test " + khEC + "\n"
		fileLineFixture(h, khFile, orig)
		h.user("tend-kh-nossh")
		if h.exists("/home/tend-kh-nossh/.ssh") {
			t.Fatal("the new home has ~/.ssh")
		}
		g := h.graph(`
known_host "old" {
  hosts = ["old.tend.test"]
  keys  = []
}
known_host "nossh" {
  user  = "tend-kh-nossh"
  hosts = ["old.tend.test"]
  keys  = []
}
known_host "nouser" {
  user  = "tend-kh-nouser"
  hosts = ["old.tend.test"]
  keys  = []
}`)
		p := h.apply(g)
		for _, c := range p.Changes {
			if c.Action != "create" || c.Adopt {
				t.Fatalf("got %s", summary(p))
			}
		}
		if len(p.Changes) != 3 {
			t.Fatalf("got %s", summary(p))
		}
		const left = "# pinned\nkeep.tend.test " + khEC + "\n"
		if got := h.sh("cat " + khFile); got != left {
			t.Fatalf("file: %q", got)
		}
		if h.exists("/home/tend-kh-nossh/.ssh") {
			t.Fatal("keys = [] made ~/.ssh")
		}

		// A key added by hand is drift, and removed.
		h.sh("echo 'old.tend.test " + khRSA + "' >> " + khFile)
		p = h.plan(g)
		if len(p.Drift) != 1 || p.Drift[0].Address != "known_host.old" || summary(p) != "known_host.old:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(g)
		if got := h.sh("cat " + khFile); got != left {
			t.Fatalf("file: %q", got)
		}

		// Removing it needs no decision, and leaves the file as it is.
		h.apply(h.graph(""))
		if got := h.sh("cat " + khFile); got != left {
			t.Fatalf("file: %q", got)
		}
	})
}

func TestKnownHostInputs(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		khNoSystemFile(h)
		// pyinfra's false matches and malformed lines, a tab and a CRLF
		// line: none of them is host.tend.test's, but the last line.
		orig := "[host.tend.test]:2222 " + khEd + "\n" +
			"other-host.tend.test " + khEd + "\n" +
			"host.tend.test.example " + khEd + "\n" +
			"x.tend.test " + khEd + " host.tend.test\n" +
			"# host.tend.test " + khEd + "\n" +
			"@cert-authority host.tend.test " + khCA + "\n" +
			"host.tend.test\n" +
			"host.tend.test ssh-ed25519\n" +
			"@cert-authority\n" +
			"tab.tend.test\t" + khEd2 + "\r\n" +
			"HOST.tend.test " + khEd + "\n"
		fileLineFixture(h, khFile, orig)
		before := h.sh("sha256sum " + khFile)
		p := h.apply(h.graph(`
known_host "host" {
  hosts = ["Host.Tend.Test"]
  keys  = ["` + khEd + `"]
}`))
		if got := summary(p); got != "known_host.host:create(adopt)" || len(p.Changes[0].Diff) != 0 {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		if got := h.sh("sha256sum " + khFile); got != before {
			t.Fatalf("file changed: %q", h.sh("cat "+khFile))
		}
		h.apply(h.graph(removed("known_host.host", "delete")))
		if got, want := h.sh("cat "+khFile), strings.TrimSuffix(orig, "HOST.tend.test "+khEd+"\n"); got != want {
			t.Fatalf("file: %q, want %q", got, want)
		}

		for attrs, want := range map[string]string{
			`hosts = ["host.tend.test:2222"]` + "\nkeys = []":                                     "set port = 2222",
			`hosts = ["*.tend.test"]` + "\nkeys = []\nhash = true":                                "hash cannot be true with a pattern",
			`hosts = ["h.tend.test"]` + "\nkeys = [\"ssh-dss AAAAB3NzaC1kc3MAAAACAAEAAAACAAE=\"]": "ssh-dss (DSA) keys are not supported",
			`hosts = ["h.tend.test"]` + "\nkeys = [\"h.tend.test " + khEd + "\"]":                 "keys: this is a known_hosts line",
		} {
			if err := fileBlockLoadErr(h, "known_host \"bad\" {\n"+attrs+"\n}\n"); !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %q", attrs, err, want)
			}
		}
	})
}

// TestKnownHostSSHAcceptsPin checks the pins with ssh itself: the pinned
// key passes host key verification, and a wrong one does not.
func TestKnownHostSSHAcceptsPin(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		khNoSystemFile(h)
		port := khSSHD(h)
		h.user("tend-kh")
		hostKey := strings.Join(strings.Fields(h.sh("cat /etc/ssh/ssh_host_ed25519_key.pub"))[:2], " ")
		cfg := func(attrs, key string) *graph.Graph {
			return h.graph(`
known_host "local" {
  hosts = ["localhost"]
  port  = ` + port + `
  keys  = ["` + key + `"]
  ` + attrs + `
}`)
		}
		ssh := func(want string) {
			t.Helper()
			got := h.as("tend-kh", "ssh -o BatchMode=yes -o StrictHostKeyChecking=yes -o HostKeyAlgorithms=ssh-ed25519 -p "+port+" localhost true 2>&1; true")
			if !strings.Contains(got, want) {
				t.Fatalf("ssh: %q, want %q", got, want)
			}
		}

		h.apply(cfg("", hostKey))
		ssh("Permission denied")
		h.apply(cfg(`user = "tend-kh"`+"\n  hash = true", hostKey))
		if h.exists(khFile) {
			t.Fatal("the system file is left")
		}
		ssh("Permission denied")
		h.apply(cfg(`user = "tend-kh"`+"\n  hash = true", khEd))
		ssh("Host key verification failed")
	})
}

// TestKnownHostNegationOnItsLine: ssh applies a "!" pattern only to the
// names on its line. A CA pinned by hand for *.tend.test alone, adopted by
// a pin that excludes bastion.tend.test, is written again with the
// exclusion on its line; the exclusion dropped by hand is drift, put back
// the same way.
func TestKnownHostNegationOnItsLine(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		khNoSystemFile(h)
		fileLineFixture(h, khFile, "@cert-authority *.tend.test "+khCA+"\n")
		g := h.graph(`
known_host "ca" {
  hosts  = ["*.tend.test", "!bastion.tend.test"]
  keys   = ["` + khCA + `"]
  marker = "cert-authority"
}`)
		trusted := func() {
			t.Helper()
			if got := h.sh("cat " + khFile); got != "@cert-authority *.tend.test,!bastion.tend.test "+khCA+"\n" {
				t.Fatalf("file: %q", got)
			}
			if got := h.sh("ssh-keygen -f " + khFile + " -F x.tend.test"); !strings.Contains(got, " CA\n@cert-authority") {
				t.Fatalf("x.tend.test: %q", got)
			}
			if got := h.sh("ssh-keygen -f " + khFile + " -F bastion.tend.test || true"); strings.Contains(got, " CA\n") {
				t.Fatalf("bastion.tend.test trusts the CA: %q", got)
			}
		}

		p := h.apply(g)
		if got := summary(p); got != "known_host.ca:create(adopt)" || len(p.Changes[0].Diff) != 1 || p.Changes[0].Diff[0].Attr != "entries" {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		trusted()

		h.sh("sed -i 's/,!bastion.tend.test//' " + khFile)
		p = h.plan(g)
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "entries" || summary(p) != "known_host.ca:update" {
			t.Fatalf("drift: %+v, changes: %s", p.Drift, summary(p))
		}
		h.apply(g)
		trusted()

		h.apply(h.graph(removed("known_host.ca", "delete")))
		if got := h.sh("cat " + khFile); got != "" {
			t.Fatalf("file: %q", got)
		}
	})
}

// TestKnownHostSharedLine: three names share a line. A pin takes its name
// off it for its own key; one that keeps the line's key takes only its name
// off at removal, and the other pin and the third name stay.
func TestKnownHostSharedLine(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		khNoSystemFile(h)
		fileLineFixture(h, khFile, "a.tend.test,b.tend.test,c.tend.test "+khEd2+"\n")
		pin := func(name, key string) string {
			return `
known_host "` + name + `" {
  hosts = ["` + name + `.tend.test"]
  keys  = ["` + key + `"]
}`
		}
		file := func(want string) {
			t.Helper()
			if got := h.sh("cat " + khFile); got != want {
				t.Fatalf("file: %q, want %q", got, want)
			}
		}
		h.apply(h.graph(pin("a", khEd2) + pin("b", khEC)))
		file("a.tend.test,c.tend.test " + khEd2 + "\nb.tend.test " + khEC + "\n")
		h.apply(h.graph(pin("b", khEC) + removed("known_host.a", "delete")))
		file("c.tend.test " + khEd2 + "\nb.tend.test " + khEC + "\n")
		h.apply(h.graph(removed("known_host.b", "delete")))
		file("c.tend.test " + khEd2 + "\n")
	})
}

// TestKnownHostNameOfTwoPins: a name two pins list, with the same key, keeps
// its entry when one of them goes, and when one's names change. A pin alone
// that lists fewer names is still tend's own: no removal needs a decision.
func TestKnownHostNameOfTwoPins(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		khNoSystemFile(h)
		pin := func(name, hosts string) string {
			return `
known_host "` + name + `" {
  hosts = ` + hosts + `
  keys  = ["` + khEd + `"]
}`
		}
		one := pin("one", `["a.tend.test"]`)
		found := func(want ...string) {
			t.Helper()
			for _, name := range []string{"a.tend.test", "b.tend.test", "c.tend.test"} {
				if got := khFound(h, khFile, name) != ""; got != slices.Contains(want, name) {
					t.Fatalf("%s: found %v, want %q: %q", name, got, want, h.sh("cat "+khFile))
				}
			}
		}
		h.apply(h.graph(pin("all", `["a.tend.test", "b.tend.test", "c.tend.test"]`)))
		h.apply(h.graph(pin("all", `["a.tend.test", "b.tend.test", "c.tend.test"]`) + one))
		h.apply(h.graph(pin("all", `["b.tend.test", "c.tend.test"]`) + one))
		found("a.tend.test", "b.tend.test", "c.tend.test")
		h.apply(h.graph(pin("all", `["a.tend.test", "b.tend.test"]`) + one))
		found("a.tend.test", "b.tend.test")
		// It found the shared name there: that is an adoption.
		h.apply(h.graph(one + removed("known_host.all", "delete")))
		found("a.tend.test")
		h.apply(h.graph(removed("known_host.one", "delete")))
		if h.exists(khFile) {
			t.Fatalf("the file tend created is left: %q", h.sh("cat "+khFile))
		}

		// Fewer names, with no other pin: still tend's own.
		h.apply(h.graph(pin("all", `["a.tend.test", "b.tend.test"]`)))
		h.apply(h.graph(pin("all", `["a.tend.test"]`)))
		h.apply(h.graph(""))
		if h.exists(khFile) {
			t.Fatalf("the file tend created is left: %q", h.sh("cat "+khFile))
		}
	})
}

// TestKnownHostKeysEmptiedAndBack: keys = [] makes a pin a setting, and keys
// make it one tend's removal deletes again.
func TestKnownHostKeysEmptiedAndBack(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		h.user("tend-kh")
		const ssh = "/home/tend-kh/.ssh"
		pin := func(keys ...string) *graph.Graph {
			return h.graph(`
known_host "x" {
  user  = "tend-kh"
  hosts = ["a.tend.test"]
  keys  = ` + khList(keys...) + `
}`)
		}
		h.apply(pin())
		if h.exists(ssh) {
			t.Fatal("keys = [] made ~/.ssh")
		}
		// Written without the mark (ssh-keygen -R), the file is still known
		// as tend's, through a time as a setting too.
		h.apply(pin(khEd))
		h.sh("cp " + ssh + "/known_hosts /root/tend-kh-copy && rm " + ssh + "/known_hosts && cp /root/tend-kh-copy " + ssh + "/known_hosts && rm /root/tend-kh-copy")
		h.apply(pin())
		h.apply(h.graph(""))
		if h.exists(ssh) {
			t.Fatalf("left: %s", h.sh("ls -la "+ssh))
		}

		// One adopted, emptied and pinned again is tend's own.
		h.sh("install -d -m 0700 -o tend-kh " + ssh + " && echo 'a.tend.test " + khEC + "' > " + ssh + "/known_hosts")
		h.apply(pin(khEd))
		h.undecided(h.graph(""), "known_host.x")
		h.apply(pin())
		h.apply(pin(khEd))
		h.apply(h.graph(""))
		if got := h.sh("cat " + ssh + "/known_hosts"); got != "" {
			t.Fatalf("file: %q", got)
		}
	})
}

// TestKnownHostLinesAsSSHReadsThem: lines that look like a pin but that
// ssh reads otherwise are not taken for it. A "!" pattern on the line that
// excludes the name, a tab after a marker with a space later in the line
// (the marker then runs to that space), and a name that differs from the
// pin's but for Unicode case folding (U+212A, KELVIN SIGN; ssh lowercases
// ASCII only): after the apply ssh-keygen finds the pin, and removal takes
// it away.
func TestKnownHostLinesAsSSHReadsThem(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		khNoSystemFile(h)
		for _, tc := range []struct {
			name, orig, pin, action, lookup, after, removed string
		}{
			{"excluded on its line", "k.tend.test,!*.tend.test " + khEd + "\n", `
known_host "k" {
  hosts = ["k.tend.test"]
  keys  = ["` + khEd + `"]
}`, "known_host.k:create(adopt)", "k.tend.test", "k.tend.test " + khEd + "\n", ""},
			{"tab after the marker", "@cert-authority\t*.tend.test " + khCA + "\n", `
known_host "ca" {
  hosts  = ["*.tend.test"]
  keys   = ["` + khCA + `"]
  marker = "cert-authority"
}`, "known_host.ca:create", "x.tend.test", "@cert-authority\t*.tend.test " + khCA + "\n@cert-authority *.tend.test " + khCA + "\n", "@cert-authority\t*.tend.test " + khCA + "\n"},
			{"kelvin sign", "\u212a.tend.test " + khEd + "\n", `
known_host "k" {
  hosts = ["k.tend.test"]
  keys  = ["` + khEd + `"]
}`, "known_host.k:create", "k.tend.test", "\u212a.tend.test " + khEd + "\nk.tend.test " + khEd + "\n", "\u212a.tend.test " + khEd + "\n"},
		} {
			fileLineFixture(h, khFile, tc.orig)
			if got := h.sh("ssh-keygen -l -f " + khFile + " -F " + tc.lookup + " | grep -v '^#' || true"); got != "" {
				t.Fatalf("%s: ssh-keygen finds %q before the apply", tc.name, got)
			}
			if got := summary(h.apply(h.graph(tc.pin))); got != tc.action {
				t.Fatalf("%s: got %s", tc.name, got)
			}
			if got := h.sh("cat " + khFile); got != tc.after {
				t.Fatalf("%s: file %q, want %q", tc.name, got, tc.after)
			}
			if got := h.sh("ssh-keygen -l -f " + khFile + " -F " + tc.lookup + " | grep -v '^#' || true"); strings.Count(got, "\n") != 1 {
				t.Fatalf("%s: ssh-keygen finds %q", tc.name, got)
			}
			h.apply(h.graph(removed(strings.Split(tc.action, ":")[0], "delete")))
			if got := h.sh("cat " + khFile); got != tc.removed {
				t.Fatalf("%s: file %q after removal, want %q", tc.name, got, tc.removed)
			}
		}
	})
}

// TestKnownHostSignatureAlgorithmName: a line whose type field names a
// signature algorithm, rsa-sha2-512, holds an RSA key to ssh, which trusts
// it. It is one of the name's keys, so the apply removes it, and ssh then
// refuses the host's RSA key, which is not pinned.
func TestKnownHostSignatureAlgorithmName(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		khNoSystemFile(h)
		port := khSSHD(h)
		if !h.exists("/etc/ssh/ssh_host_rsa_key.pub") {
			t.Skip("the host has no RSA host key")
		}
		h.user("tend-kh")
		name := "localhost"
		if port != "22" {
			name = "[localhost]:" + port
		}
		fileLineFixture(h, khFile, name+" rsa-sha2-512 "+strings.Fields(h.sh("cat /etc/ssh/ssh_host_rsa_key.pub"))[1]+"\n")
		ssh := func(want string) {
			t.Helper()
			got := h.as("tend-kh", "ssh -o BatchMode=yes -o StrictHostKeyChecking=yes -o HostKeyAlgorithms=rsa-sha2-512 -p "+port+" localhost true 2>&1; true")
			if !strings.Contains(got, want) {
				t.Fatalf("ssh: %q, want %q", got, want)
			}
		}
		ssh("Permission denied")

		p := h.apply(h.graph(`
known_host "local" {
  hosts = ["localhost"]
  port  = ` + port + `
  keys  = ["` + khEd + `"]
}`))
		if got := summary(p); got != "known_host.local:create(adopt)" || len(p.Changes[0].Diff) != 1 {
			t.Fatalf("got %s %+v", got, p.Changes[0].Diff)
		}
		if got := h.sh("cat " + khFile); got != name+" "+khEd+"\n" {
			t.Fatalf("file: %q", got)
		}
		ssh("Host key verification failed")
	})
}

// TestKnownHostUserFileLinkedAway: tend created the user's file, and the
// user then put a link to a file of their own in the home in its place.
// Removal takes tend's line out of that file, through the link, but marks
// neither it nor anything else behind a link as made by tend, so no later
// resource takes the user's file for tend's.
func TestKnownHostUserFileLinkedAway(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.root("command -v getfattr").Run() != nil {
			h.install("attr")
		}
		h.user("tend-kh")
		if h.root("setfattr -n user.tend.probe -v 1 /home/tend-kh && setfattr -x user.tend.probe /home/tend-kh").Run() != nil {
			t.Skip("no user extended attributes on the home's filesystem")
		}
		g := h.graph(`
known_host "x" {
  user  = "tend-kh"
  hosts = ["x.tend.test"]
  keys  = ["` + khEd + `"]
}`)
		h.apply(g)
		h.as("tend-kh", "printf 'other.tend.test %s\\n' '"+khEC+"' > ~/kh-real && cat ~/.ssh/known_hosts >> ~/kh-real && ln -sf ../kh-real ~/.ssh/known_hosts")
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("plan: %s %+v", summary(p), p.Drift)
		}
		mark := func(path string) string {
			return h.sh("getfattr --absolute-names -n user.tend.created " + path + " 2>/dev/null || true")
		}
		if got := mark("/home/tend-kh/kh-real"); got != "" {
			t.Fatalf("marked before the removal: %q", got)
		}

		h.apply(h.graph(""))
		if got := h.sh("cat /home/tend-kh/kh-real"); got != "other.tend.test "+khEC+"\n" {
			t.Fatalf("kh-real: %q", got)
		}
		if got := mark("/home/tend-kh/kh-real"); got != "" {
			t.Fatalf("the removal marked the user's own file as tend's: %q", got)
		}
		if got := h.sh("readlink /home/tend-kh/.ssh/known_hosts"); got != "../kh-real\n" {
			t.Fatalf("link: %q", got)
		}
	})
}

// TestKnownHostSSHDirIsALink: the user's ~/.ssh is a relative link to a
// directory in the home, as dotfiles managers make it. tend writes
// known_hosts behind the link, and removing the pin deletes the file it
// created, as when ~/.ssh is a directory; the link and the directory stay.
// A replace keeps the file for the new pin, whose removal deletes it too.
func TestKnownHostSSHDirIsALink(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		h.user("tend-kh")
		h.as("tend-kh", "mkdir -p ~/dotfiles/ssh && chmod 700 ~/dotfiles/ssh && ln -s dotfiles/ssh ~/.ssh")
		const real = "/home/tend-kh/dotfiles/ssh/known_hosts"
		pin := func(hosts string) *graph.Graph {
			return h.graph(`
known_host "x" {
  user  = "tend-kh"
  hosts = ` + hosts + `
  keys  = ["` + khEd + `"]
}`)
		}
		kept := func() {
			t.Helper()
			if got := h.sh("readlink /home/tend-kh/.ssh; stat -c '%a %U' /home/tend-kh/dotfiles/ssh"); got != "dotfiles/ssh\n700 tend-kh\n" {
				t.Fatalf("link and directory: %q", got)
			}
		}

		if got := summary(h.apply(pin(`["git.tend.test"]`))); got != "known_host.x:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("stat -c '%a %U' " + real + "; cat " + real); got != "644 tend-kh\ngit.tend.test "+khEd+"\n" {
			t.Fatalf("file: %q", got)
		}
		if got := h.as("tend-kh", "ssh-keygen -F git.tend.test | grep -v '^#'"); got != "git.tend.test "+khEd+"\n" {
			t.Fatalf("ssh-keygen -F: %q", got)
		}
		h.apply(h.graph(""))
		kept()
		if h.exists(real) {
			t.Fatalf("the file tend created is left: %q", h.sh("cat "+real))
		}

		// A replace: the old pin's removal leaves the emptied file to the
		// new one, with tend's mark, so the new pin's removal deletes it.
		if h.root("command -v setfattr").Run() != nil {
			h.install("attr")
		}
		if h.root("setfattr -n user.tend.probe -v 1 /home/tend-kh && setfattr -x user.tend.probe /home/tend-kh").Run() != nil {
			t.Skip("no user extended attributes on the home's filesystem")
		}
		h.apply(pin(`["git.tend.test", "alias.tend.test"]`))
		if got := summary(h.apply(pin(`["git.tend.test"]`))); got != "known_host.x:replace(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := h.sh("cat " + real); got != "git.tend.test "+khEd+"\n" {
			t.Fatalf("file after the replace: %q", got)
		}
		h.apply(h.graph(""))
		kept()
		if h.exists(real) {
			t.Fatalf("the file tend created is left after a replace: %q", h.sh("cat "+real))
		}
	})
}

// TestKnownHostNameItsLineExcludes: ssh never trusts a line's keys for a
// host one of the line's "!" patterns matches, so hosts that list a name
// beside a "!" pattern excluding it pin nothing for that name: the config
// is refused. ssh-keygen -F shows ssh's reading of such lines first.
func TestKnownHostNameItsLineExcludes(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		khClient(h)
		const scratch = "/etc/ssh/tend-kh-excludes"
		h.fixture("printf '%s\\n' 'git.tend.test,!git.tend.test "+khEd+"' 'x.tend.test,!*.tend.test "+khEd+"' '@cert-authority *.tend.test,!*.tend.test "+khCA+"' > "+scratch,
			"rm -f "+scratch)
		for _, name := range []string{"git.tend.test", "x.tend.test", "y.tend.test"} {
			if got := khFound(h, scratch, name); got != "" {
				t.Fatalf("ssh-keygen -F %s: %q", name, got)
			}
		}
		h.sh("rm -f " + scratch)

		for hosts, want := range map[string]string{
			`["git.tend.test", "!git.tend.test"]`: `hosts: "!git.tend.test" excludes "git.tend.test": ssh never trusts the keys`,
			`["git.tend.test", "!GIT.tend.test"]`: `hosts: "!git.tend.test" excludes "git.tend.test"`,
			`["x.tend.test", "!*.tend.test"]`:     `hosts: "!*.tend.test" excludes "x.tend.test"`,
		} {
			if err := fileBlockLoadErr(h, "known_host \"bad\" {\nhosts = "+hosts+"\nkeys = [\""+khEd+"\"]\n}\n"); !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %q", hosts, err, want)
			}
		}
		err := fileBlockLoadErr(h, "known_host \"bad\" {\nhosts = [\"*.tend.test\", \"!*.tend.test\"]\nkeys = [\""+khCA+"\"]\nmarker = \"cert-authority\"\n}\n")
		if want := `hosts: "!*.tend.test" excludes "*.tend.test"`; !strings.Contains(err.Error(), want) {
			t.Errorf("cert-authority: %v, want %q", err, want)
		}
	})
}
