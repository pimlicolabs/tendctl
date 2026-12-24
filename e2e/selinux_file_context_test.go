package e2e

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// fcHosts are the hosts selinux_file_context's tests need: labels need an
// SELinux kernel, which RHEL-family droplets run and containers lack.
var fcHosts = hosts{family: "rhel", droplet: true}

// fcHost readies a host: SELinux enabled and semanage installed (it stays
// installed).
func fcHost(h *host) {
	h.t.Helper()
	if !h.selinux() {
		h.t.Skip("SELinux is disabled on this host")
	}
	if h.root("command -v semanage").Run() != nil {
		h.install("policycoreutils-python-utils")
	}
}

// fcTree makes dir and the files under it, labeled by the policy (var_t
// under /srv), as a fixture removed after the test.
func fcTree(h *host, dir string, files ...string) {
	h.t.Helper()
	cmd := "mkdir -p " + dir
	for _, f := range files {
		p := dir + "/" + f
		cmd += " && mkdir -p " + quote(p[:strings.LastIndex(p, "/")]) + " && touch " + quote(p)
	}
	h.fixture(cmd+" && restorecon -R "+dir, "rm -rf "+dir)
}

// fcLabel is the SELinux type of a path's label.
func fcLabel(h *host, path string) string {
	h.t.Helper()
	ctx := strings.TrimSpace(h.sh("stat -c %C " + quote(path)))
	f := strings.Split(ctx, ":")
	if len(f) < 3 {
		h.t.Fatalf("label of %s: %q", path, ctx)
	}
	return f[2]
}

// fcLabels checks the types of paths' labels.
func fcLabels(h *host, want string, paths ...string) {
	h.t.Helper()
	for _, p := range paths {
		if got := fcLabel(h, p); got != want {
			h.t.Fatalf("label of %s: %s, want %s", p, got, want)
		}
	}
}

// fcMapping is spec's local customization as semanage lists it: the type
// of its mapping for all files, "<<None>>", "= <path>" for an equivalence,
// or both, comma-separated; "" when it has none. With policy set, the
// policy's mappings count too.
func fcMapping(h *host, spec string, policy bool) string {
	h.t.Helper()
	cmd := "semanage fcontext -l -C"
	if policy {
		cmd = "semanage fcontext -l"
	}
	var got []string
	for _, line := range strings.Split(h.sh(cmd), "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) >= 4 && f[0] == spec && f[1] == "all" && f[2] == "files":
			if t := strings.Split(f[3], ":"); len(t) >= 3 {
				got = append(got, t[2])
			} else {
				got = append(got, f[3])
			}
		case len(f) == 3 && f[0] == spec && f[1] == "=":
			got = append(got, "= "+f[2])
		}
	}
	return strings.Join(got, ",")
}

// fcRunAlias is how the policy spells /run's paths: target, and alias, the
// spelling it labels as target. Fedora and EL10 label /var/run as /run,
// EL8 and EL9 /run as /var/run.
func fcRunAlias(h *host) (alias, target string) {
	h.t.Helper()
	if regexp.MustCompile(`(?m)^/run\s+/var/run\s*$`).MatchString(h.sh("cat /etc/selinux/targeted/contexts/files/file_contexts.subs_dist")) {
		return "/run", "/var/run"
	}
	return "/var/run", "/run"
}

// fcDiff shows a plan's attribute diffs as "attr old -> new", joined.
func fcDiff(d []engine.FieldDiff) string {
	var s []string
	for _, f := range d {
		s = append(s, fmt.Sprintf("%s %v -> %v", f.Attr, f.Old, f.New))
	}
	return strings.Join(s, ", ")
}

// fcConfig is one selinux_file_context "fc" with type, or with equal when
// typ starts with "=".
func fcConfig(h *host, path, typ string) *graph.Graph {
	h.t.Helper()
	attr := fmt.Sprintf("type = %q", typ)
	if e, ok := strings.CutPrefix(typ, "="); ok {
		attr = fmt.Sprintf("equal = %q", e)
	}
	return h.graph(fmt.Sprintf(`
selinux_file_context "fc" {
  path = %q
  %s
}`, path, attr))
}

// TestSELinuxFileContextInstallsSemanageFirst: semanage, installed in the
// same apply, comes first: plans read the files restorecon uses, without
// semanage.
func TestSELinuxFileContextInstallsSemanageFirst(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		if !h.selinux() {
			t.Skip("SELinux is disabled on this host")
		}
		h.absent("policycoreutils-python-utils")
		fcTree(h, "/srv/tend-fc", "a")
		g := h.graph(`
dnf_package "semanage" {
  name = "policycoreutils-python-utils"
}
selinux_file_context "fc" {
  path       = "/srv/tend-fc(/.*)?"
  type       = "httpd_sys_content_t"
  depends_on = [dnf_package.semanage]
}`)
		if got := summary(h.apply(g)); got != "dnf_package.semanage:create selinux_file_context.fc:create" {
			t.Fatalf("got %s", got)
		}
		fcLabels(h, "httpd_sys_content_t", "/srv/tend-fc", "/srv/tend-fc/a")
		if got := fcMapping(h, "/srv/tend-fc(/.*)?", false); got != "httpd_sys_content_t" {
			t.Fatalf("mapping: %q", got)
		}

		// The mapping goes before semanage.
		h.apply(h.graph(""))
		if h.root("command -v semanage").Run() == nil {
			t.Fatal("semanage is still installed")
		}
		if out := h.sh("cat /etc/selinux/targeted/contexts/files/file_contexts.local"); strings.Contains(out, "/srv/tend-fc") {
			t.Fatalf("file_contexts.local still maps it:\n%s", out)
		}
		fcLabels(h, "var_t", "/srv/tend-fc", "/srv/tend-fc/a")
	})
}

func TestSELinuxFileContextLifecycle(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const spec = "/srv/tend-fc(/.*)?"
		fcTree(h, "/srv/tend-fc", "a", "sub/b")
		all := []string{"/srv/tend-fc", "/srv/tend-fc/a", "/srv/tend-fc/sub", "/srv/tend-fc/sub/b"}
		p := h.apply(fcConfig(h, spec, "httpd_sys_content_t"))
		if got := summary(p); got != "selinux_file_context.fc:create" {
			t.Fatalf("got %s", got)
		}
		if got := fcDiff(p.Changes[0].Diff); got != "mislabeled <nil> -> 0, shadowed <nil> -> false, type <nil> -> httpd_sys_content_t" {
			t.Fatalf("create diff: %s", got)
		}
		fcLabels(h, "httpd_sys_content_t", all...)
		if got := fcMapping(h, spec, false); got != "httpd_sys_content_t" {
			t.Fatalf("mapping: %q", got)
		}

		// Labels changed by hand, and a file moved in with its label.
		h.sh("chcon -t var_t /srv/tend-fc/sub/b && touch /root/tend-fc-moved && mv /root/tend-fc-moved /srv/tend-fc/moved")
		p = h.plan(fcConfig(h, spec, "httpd_sys_content_t"))
		if len(p.Drift) != 1 || fcDiff(p.Drift[0].Diff) != "mislabeled 0 -> 2" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		if summary(p) != "selinux_file_context.fc:update" || fcDiff(p.Changes[0].Diff) != "mislabeled 2 -> 0" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		h.apply(fcConfig(h, spec, "httpd_sys_content_t"))
		all = append(all, "/srv/tend-fc/moved")
		fcLabels(h, "httpd_sys_content_t", all...)

		// The mapping changed by hand.
		h.sh("semanage fcontext -m -t etc_t '" + spec + "'")
		p = h.plan(fcConfig(h, spec, "httpd_sys_content_t"))
		if len(p.Drift) != 1 || fcDiff(p.Drift[0].Diff) != "mislabeled 0 -> 5, type httpd_sys_content_t -> etc_t" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(fcConfig(h, spec, "httpd_sys_content_t"))
		if got := fcMapping(h, spec, false); got != "httpd_sys_content_t" {
			t.Fatalf("mapping: %q", got)
		}
		fcLabels(h, "httpd_sys_content_t", all...)

		// The mapping deleted by hand.
		h.sh("semanage fcontext -d '" + spec + "'")
		p = h.plan(fcConfig(h, spec, "httpd_sys_content_t"))
		if len(p.Drift) != 1 || !p.Drift[0].Gone || summary(p) != "selinux_file_context.fc:create" {
			t.Fatalf("deleted by hand: %s, drift %+v", summary(p), p.Drift)
		}
		h.apply(fcConfig(h, spec, "httpd_sys_content_t"))
		if got := fcMapping(h, spec, false); got != "httpd_sys_content_t" {
			t.Fatalf("mapping: %q", got)
		}

		// Another type.
		p = h.apply(fcConfig(h, spec, "public_content_t"))
		if summary(p) != "selinux_file_context.fc:update" || fcDiff(p.Changes[0].Diff) != "type httpd_sys_content_t -> public_content_t" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		fcLabels(h, "public_content_t", all...)

		// A narrower path: what only the old one covered gets the policy's
		// labels. Back to the wider one: it covers all again.
		const inner = "/srv/tend-fc/sub(/.*)?"
		if got := summary(h.apply(fcConfig(h, inner, "httpd_sys_content_t"))); got != "selinux_file_context.fc:replace" {
			t.Fatalf("a narrower path: %s", got)
		}
		if fcMapping(h, spec, false) != "" || fcMapping(h, inner, false) != "httpd_sys_content_t" {
			t.Fatalf("mappings: %q, %q", fcMapping(h, spec, false), fcMapping(h, inner, false))
		}
		fcLabels(h, "httpd_sys_content_t", "/srv/tend-fc/sub", "/srv/tend-fc/sub/b")
		fcLabels(h, "var_t", "/srv/tend-fc", "/srv/tend-fc/a", "/srv/tend-fc/moved")
		if got := summary(h.apply(fcConfig(h, spec, "public_content_t"))); got != "selinux_file_context.fc:replace" {
			t.Fatalf("a wider path: %s", got)
		}
		fcLabels(h, "public_content_t", all...)

		// Without semanage, the plan still reads the mapping, and the
		// removal fails, saying what it needs.
		h.fixture("mv /usr/sbin/semanage /usr/sbin/semanage.tend", "[ ! -e /usr/sbin/semanage.tend ] || mv /usr/sbin/semanage.tend /usr/sbin/semanage")
		if p := h.plan(fcConfig(h, spec, "public_content_t")); !p.Empty() || p.HasDrift() {
			t.Fatalf("without semanage: %s, drift %+v", summary(p), p.Drift)
		}
		empty := h.graph("")
		want := `semanage is needed to remove selinux_file_context "` + spec + `": remove it before policycoreutils-python-utils (depends_on), or forget it with a removed block (on_remove = "forget")`
		if _, err := h.target.Apply(context.Background(), empty, h.plan(empty), nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("removal without semanage: %v", err)
		}
		h.sh("mv /usr/sbin/semanage.tend /usr/sbin/semanage")
		fcLabels(h, "public_content_t", all...)

		// Removing it deletes the mapping and relabels.
		if got := summary(h.apply(h.graph(""))); got != "selinux_file_context.fc:delete" {
			t.Fatalf("removal: %s", got)
		}
		if got := fcMapping(h, spec, false); got != "" {
			t.Fatalf("mapping after removal: %q", got)
		}
		fcLabels(h, "var_t", all...)
	})
}

// TestSELinuxFileContextAdopted: a local mapping made outside tend is
// adopted, and removing it needs a decision.
func TestSELinuxFileContextAdopted(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const spec = "/srv/tend-fc(/.*)?"
		fcTree(h, "/srv/tend-fc", "a")
		paths := []string{"/srv/tend-fc", "/srv/tend-fc/a"}
		h.fixture("semanage fcontext -a -t public_content_t '"+spec+"' && restorecon -R /srv/tend-fc", "semanage fcontext -d '"+spec+"' 2>/dev/null || true")
		p := h.apply(fcConfig(h, spec, "httpd_sys_content_t"))
		if got := summary(p); got != "selinux_file_context.fc:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := fcDiff(p.Changes[0].Diff); got != "type public_content_t -> httpd_sys_content_t" {
			t.Fatalf("adopt diff: %s", got)
		}
		fcLabels(h, "httpd_sys_content_t", paths...)

		h.undecided(h.graph(""), "selinux_file_context.fc")
		h.apply(h.graph(removed("selinux_file_context.fc", "forget")))
		if got := fcMapping(h, spec, false); got != "httpd_sys_content_t" {
			t.Fatalf("mapping once forgotten: %q", got)
		}
		fcLabels(h, "httpd_sys_content_t", paths...)

		if got := summary(h.apply(fcConfig(h, spec, "httpd_sys_content_t"))); got != "selinux_file_context.fc:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("selinux_file_context.fc", "delete")))
		if got := fcMapping(h, spec, false); got != "" {
			t.Fatalf("mapping after removal: %q", got)
		}
		fcLabels(h, "var_t", paths...)

		// Another expression for the same paths replaces an adopted mapping:
		// deleting the old one leaves the labels of the new one, and a
		// mapping of the path for directories only, which is not tend's.
		const other = "/srv/tend-fc(/a)?"
		h.sh("semanage fcontext -a -t public_content_t '" + spec + "'")
		h.fixture("semanage fcontext -a -f d -t etc_t '"+spec+"'", "semanage fcontext -d -f d '"+spec+"'; semanage fcontext -d '"+other+"' 2>/dev/null || true")
		h.apply(fcConfig(h, "/srv/tend-fc(/.*)?", "httpd_sys_content_t"))
		h.undecided(fcConfig(h, other, "httpd_sys_content_t"), "selinux_file_context.fc")
		if got := summary(h.apply(h.graph(`
selinux_file_context "fc" {
  path = "` + other + `"
  type = "httpd_sys_content_t"
  lifecycle {
    on_remove = "delete"
  }
}`))); got != "selinux_file_context.fc:replace" {
			t.Fatalf("got %s", got)
		}
		if got := fcMapping(h, spec, false); got != "" {
			t.Fatalf("the replaced mapping: %q", got)
		}
		if got := h.sh("semanage fcontext -lCn"); !strings.Contains(got, "directory") {
			t.Fatalf("the mapping for directories is gone:\n%s", got)
		}
		fcLabels(h, "httpd_sys_content_t", paths...)
	})
}

// TestSELinuxFileContextOverridesPolicy: a spec the policy defines is
// created as a local override, not adopted; removing it deletes the
// override and the policy's mapping applies again.
func TestSELinuxFileContextOverridesPolicy(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const spec = "/srv/([^/]*/)?rsync(/.*)?"
		if got := fcMapping(h, spec, true); got != "public_content_t" {
			t.Fatalf("the policy maps %s to %q", spec, got)
		}
		fcTree(h, "/srv/tend-fc", "rsync/f")
		fcLabels(h, "public_content_t", "/srv/tend-fc/rsync/f")
		if got := summary(h.apply(fcConfig(h, spec, "httpd_sys_content_t"))); got != "selinux_file_context.fc:create" {
			t.Fatalf("got %s", got)
		}
		fcLabels(h, "httpd_sys_content_t", "/srv/tend-fc/rsync", "/srv/tend-fc/rsync/f")
		fcLabels(h, "var_t", "/srv/tend-fc")

		h.apply(h.graph(""))
		if got := fcMapping(h, spec, false); got != "" {
			t.Fatalf("local mapping after removal: %q", got)
		}
		if got := fcMapping(h, spec, true); got != "public_content_t" {
			t.Fatalf("policy mapping after removal: %q", got)
		}
		fcLabels(h, "public_content_t", "/srv/tend-fc/rsync", "/srv/tend-fc/rsync/f")
	})
}

func TestSELinuxFileContextEqual(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const dir = "/srv/tend-fc-web"
		fcTree(h, dir, "html/index.html", "cgi-bin/run")
		html := []string{dir + "/html", dir + "/html/index.html"}
		cgi := []string{dir + "/cgi-bin", dir + "/cgi-bin/run"}
		p := h.apply(fcConfig(h, dir, "=/var/www"))
		if got := summary(p); got != "selinux_file_context.fc:create" {
			t.Fatalf("got %s", got)
		}
		if got := fcDiff(p.Changes[0].Diff); got != "equal <nil> -> /var/www, mislabeled <nil> -> 0, shadowed <nil> -> false" {
			t.Fatalf("create diff: %s", got)
		}
		if got := fcMapping(h, dir, false); got != "= /var/www" {
			t.Fatalf("mapping: %q", got)
		}
		fcLabels(h, "httpd_sys_content_t", append([]string{dir}, html...)...)
		fcLabels(h, "httpd_sys_script_exec_t", cgi...)

		// The equivalence changed by hand.
		h.sh("semanage fcontext -m -e /var/lib " + dir)
		p = h.plan(fcConfig(h, dir, "=/var/www"))
		if len(p.Drift) != 1 || fcDiff(p.Drift[0].Diff) != "equal /var/www -> /var/lib, mislabeled 0 -> 5" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(fcConfig(h, dir, "=/var/www"))
		if got := fcMapping(h, dir, false); got != "= /var/www" {
			t.Fatalf("mapping: %q", got)
		}
		fcLabels(h, "httpd_sys_script_exec_t", cgi...)

		// From an equivalence to a type: one string, one resource.
		p = h.apply(fcConfig(h, dir, "httpd_sys_rw_content_t"))
		if summary(p) != "selinux_file_context.fc:update" || fcDiff(p.Changes[0].Diff) != "equal /var/www -> <nil>, type <nil> -> httpd_sys_rw_content_t" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		if got := fcMapping(h, dir, false); got != "httpd_sys_rw_content_t" {
			t.Fatalf("mapping: %q", got)
		}
		fcLabels(h, "httpd_sys_rw_content_t", dir)
		fcLabels(h, "var_t", append(html, cgi...)...)

		h.apply(h.graph(""))
		if got := fcMapping(h, dir, false); got != "" {
			t.Fatalf("mapping after removal: %q", got)
		}
		fcLabels(h, "var_t", append(append([]string{dir}, html...), cgi...)...)
	})
}

// TestSELinuxFileContextEqualAdopted: an equivalence made outside tend,
// adopted by a type mapping on its path, goes with it.
func TestSELinuxFileContextEqualAdopted(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const dir = "/srv/tend-fc-web"
		fcTree(h, dir, "html/index.html")
		h.fixture("semanage fcontext -a -e /var/www "+dir+" && restorecon -R "+dir, "semanage fcontext -d "+dir+" 2>/dev/null || true")
		p := h.apply(fcConfig(h, dir, "etc_t"))
		if got := summary(p); got != "selinux_file_context.fc:create(adopt)" || fcDiff(p.Changes[0].Diff) != "equal /var/www -> <nil>, type <nil> -> etc_t" {
			t.Fatalf("got %s %+v", got, p.Changes)
		}
		if got := fcMapping(h, dir, false); got != "etc_t" {
			t.Fatalf("mapping: %q", got)
		}
		fcLabels(h, "etc_t", dir)

		h.apply(h.graph(removed("selinux_file_context.fc", "delete")))
		if got := fcMapping(h, dir, false); got != "" {
			t.Fatalf("mapping after removal: %q", got)
		}
		fcLabels(h, "var_t", dir, dir+"/html", dir+"/html/index.html")
	})
}

// TestSELinuxFileContextNested: a mapping inside another's tree, which
// lists it in triggered_by, is added after it and wins. When the outer one is
// added again by hand, the inner one shows as shadowed, and one apply makes
// it the newest again. When the outer one's path changes, its new mapping
// is the newest, and the inner one, triggered, wins again in the same
// apply.
func TestSELinuxFileContextNested(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		fcTree(h, "/srv/tend-fc", "a", "up/u")
		const outer, outer2, inner = "/srv/tend-fc(/.*)?", "/srv/tend-f[c](/.*)?", "/srv/tend-fc/up(/.*)?"
		cfg := func(outer string) *graph.Graph {
			return h.graph(fmt.Sprintf(`
selinux_file_context "outer" {
  path = %q
  type = "public_content_t"
}
selinux_file_context "inner" {
  path         = %q
  type         = "httpd_sys_rw_content_t"
  triggered_by = [selinux_file_context.outer]
}`, outer, inner))
		}
		g := cfg(outer)
		if got := summary(h.apply(g)); got != "selinux_file_context.outer:create selinux_file_context.inner:create" {
			t.Fatalf("got %s", got)
		}
		fcLabels(h, "public_content_t", "/srv/tend-fc", "/srv/tend-fc/a")
		fcLabels(h, "httpd_sys_rw_content_t", "/srv/tend-fc/up", "/srv/tend-fc/up/u")

		// The outer one added again by hand: now the newest, it wins.
		h.sh("semanage fcontext -d '" + outer + "' && semanage fcontext -a -t public_content_t '" + outer + "'")
		p := h.plan(g)
		drift := map[string]string{}
		for _, d := range p.Drift {
			drift[d.Address] = fcDiff(d.Diff)
		}
		if drift["selinux_file_context.outer"] != "mislabeled 0 -> 2" || drift["selinux_file_context.inner"] != "mislabeled 0 -> 2, shadowed false -> true" || len(drift) != 2 {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(g)
		fcLabels(h, "public_content_t", "/srv/tend-fc", "/srv/tend-fc/a")
		fcLabels(h, "httpd_sys_rw_content_t", "/srv/tend-fc/up", "/srv/tend-fc/up/u")
		if out := h.sh("matchpathcon -n /srv/tend-fc/up/u"); !strings.Contains(out, ":httpd_sys_rw_content_t:") {
			t.Fatalf("matchpathcon: %s", out)
		}

		// The outer one's path changes: a replace adds its new mapping, the
		// newest; the trigger adds the inner one again. h.apply checks that
		// the next plan is empty.
		g = cfg(outer2)
		if got := summary(h.plan(g)); got != "selinux_file_context.outer:replace selinux_file_context.inner:trigger" {
			t.Fatalf("outer's path changed: %s", got)
		}
		h.apply(g)
		fcLabels(h, "public_content_t", "/srv/tend-fc", "/srv/tend-fc/a")
		fcLabels(h, "httpd_sys_rw_content_t", "/srv/tend-fc/up", "/srv/tend-fc/up/u")

		h.apply(h.graph(""))
		for _, spec := range []string{outer, outer2, inner} {
			if got := fcMapping(h, spec, false); got != "" {
				t.Fatalf("%s after removal: %q", spec, got)
			}
		}
		fcLabels(h, "var_t", "/srv/tend-fc", "/srv/tend-fc/a", "/srv/tend-fc/up", "/srv/tend-fc/up/u")
	})
}

// TestSELinuxFileContextNone: "<<none>>" leaves labels alone, as Ansible's
// tests check: a label set by hand is no drift.
func TestSELinuxFileContextNone(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const spec = "/srv/tend-fc(/.*)?"
		fcTree(h, "/srv/tend-fc", "a")
		if got := summary(h.apply(fcConfig(h, spec, "<<none>>"))); got != "selinux_file_context.fc:create" {
			t.Fatalf("got %s", got)
		}
		if got := fcMapping(h, spec, false); got != "<<None>>" {
			t.Fatalf("mapping: %q", got)
		}
		h.sh("chcon -t etc_t /srv/tend-fc/a")
		if p := h.plan(fcConfig(h, spec, "<<none>>")); !p.Empty() || p.HasDrift() {
			t.Fatalf("a label set by hand under <<none>>: %+v", p)
		}

		if got := summary(h.apply(fcConfig(h, spec, "httpd_sys_content_t"))); got != "selinux_file_context.fc:update" {
			t.Fatalf("to a type: %s", got)
		}
		fcLabels(h, "httpd_sys_content_t", "/srv/tend-fc", "/srv/tend-fc/a")
		if got := summary(h.apply(fcConfig(h, spec, "<<none>>"))); got != "selinux_file_context.fc:update" {
			t.Fatalf("back to <<none>>: %s", got)
		}
		fcLabels(h, "httpd_sys_content_t", "/srv/tend-fc", "/srv/tend-fc/a")

		h.apply(h.graph(""))
		if got := fcMapping(h, spec, false); got != "" {
			t.Fatalf("mapping after removal: %q", got)
		}
		fcLabels(h, "var_t", "/srv/tend-fc", "/srv/tend-fc/a")
	})
}

// TestSELinuxFileContextTriggers: a file made after the mapping takes its
// directory's label; the trigger relabels it.
func TestSELinuxFileContextTriggers(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		g := h.graph(`
directory "d" {
  path = "/srv/tend-fc"
}
file "conf" {
  path    = "${directory.d.path}/app.conf"
  content = "x = 1\n"
}
selinux_file_context "conf" {
  path         = "/srv/tend-fc/app[.]conf"
  type         = "etc_t"
  triggered_by = [file.conf]
}`)
		if got := summary(h.apply(g)); got != "directory.d:create file.conf:create selinux_file_context.conf:create" {
			t.Fatalf("got %s", got)
		}
		fcLabels(h, "etc_t", "/srv/tend-fc/app.conf")
		fcLabels(h, "var_t", "/srv/tend-fc")

		h.sh("rm /srv/tend-fc/app.conf")
		if got := summary(h.plan(g)); got != "file.conf:create selinux_file_context.conf:trigger" {
			t.Fatalf("after rm: %s", got)
		}
		h.apply(g)
		fcLabels(h, "etc_t", "/srv/tend-fc/app.conf")

		h.apply(h.graph(""))
		if h.exists("/srv/tend-fc") {
			t.Fatal("/srv/tend-fc is still there")
		}
		if got := fcMapping(h, "/srv/tend-fc/app[.]conf", false); got != "" {
			t.Fatalf("mapping after removal: %q", got)
		}
	})
}

// TestSELinuxFileContextAlias: a type alias is stored as the type it
// names, so the plan shows that type and the resource converges.
func TestSELinuxFileContextAlias(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		h.policyModule("tendfc", "(type tend_fc_t) (roletype object_r tend_fc_t) (typeattributeset file_type (tend_fc_t)) (typealias tend_fc_alias_t) (typealiasactual tend_fc_alias_t tend_fc_t)")
		const spec = "/srv/tend-fc(/.*)?"
		fcTree(h, "/srv/tend-fc", "a")
		g := fcConfig(h, spec, "tend_fc_alias_t")
		p := h.plan(g)
		if summary(p) != "selinux_file_context.fc:create" || !strings.Contains(fcDiff(p.Changes[0].Diff), "type <nil> -> tend_fc_t") {
			t.Fatalf("plan: %+v", p.Changes)
		}
		h.apply(g)
		if got := fcMapping(h, spec, false); got != "tend_fc_t" {
			t.Fatalf("mapping: %q", got)
		}
		fcLabels(h, "tend_fc_t", "/srv/tend-fc", "/srv/tend-fc/a")

		h.apply(h.graph(""))
		if got := fcMapping(h, spec, false); got != "" {
			t.Fatalf("mapping after removal: %q", got)
		}
		fcLabels(h, "var_t", "/srv/tend-fc", "/srv/tend-fc/a")
	})
}

// TestSELinuxFileContextPlanErrors: what fails the plan, and a type
// semanage rejects, which fails the apply and changes nothing.
func TestSELinuxFileContextPlanErrors(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		alias, target := fcRunAlias(h)
		_, err := h.target.Plan(context.Background(), fcConfig(h, alias+"/tend-fc(/.*)?", "var_run_t"))
		want := fmt.Sprintf("%s/tend-fc(/.*)? is under %s, which SELinux labels as %s: write %q", alias, alias, target, target+"/tend-fc(/.*)?")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("aliased path: %v", err)
		}

		_, err = h.target.Plan(context.Background(), h.graph(`
selinux_file_context "a" {
  path = "/srv/tend-fc(/.*)?"
  type = "var_t"
}
selinux_file_context "b" {
  path = "/srv/tend-fc(/.*)?"
  type = "etc_t"
}`))
		if err == nil || !strings.Contains(err.Error(), `both manage selinux_file_context "/srv/tend-fc(/.*)?"`) {
			t.Fatalf("two resources for one path: %v", err)
		}

		// A type the policy lacks plans; semanage rejects it.
		fcTree(h, "/srv/tend-fc", "a")
		g := fcConfig(h, "/srv/tend-fc(/.*)?", "tend_never_t")
		p := h.plan(g)
		if summary(p) != "selinux_file_context.fc:create" {
			t.Fatalf("plan: %s", summary(p))
		}
		_, err = h.target.Apply(context.Background(), g, p, nil)
		if err == nil || !strings.Contains(err.Error(), "tend_never_t is invalid") {
			t.Fatalf("apply: %v", err)
		}
		if got := fcMapping(h, "/srv/tend-fc(/.*)?", false); got != "" {
			t.Fatalf("mapping after a failed apply: %q", got)
		}
		fcLabels(h, "var_t", "/srv/tend-fc", "/srv/tend-fc/a")
	})
}

// TestSELinuxFileContextExactPathWins: an exact path in the policy wins
// over any regular expression, so a mapping it shadows fails the apply, and
// the mapping added on the way is taken back. (A local exact path is a
// mapping more specific than the tree, meant to win there:
// TestSELinuxFileContextExactTopAndTree.)
func TestSELinuxFileContextExactPathWins(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		h.policyModule("tendfcexact", `(filecon "/srv/tend-fc" any (system_u object_r etc_t ((s0) (s0))))`)
		fcTree(h, "/srv/tend-fc", "a")
		g := fcConfig(h, "/srv/tend-fc(/.*)?", "httpd_sys_content_t")
		p := h.plan(g)
		if summary(p) != "selinux_file_context.fc:create" {
			t.Fatalf("plan: %s", summary(p))
		}
		_, err := h.target.Apply(context.Background(), g, p, nil)
		if err == nil || !strings.Contains(err.Error(), "/srv/tend-fc gets type etc_t from an exact path, which wins over any regular expression: map that path") {
			t.Fatalf("apply: %v", err)
		}
		if got := fcMapping(h, "/srv/tend-fc(/.*)?", false); got != "" {
			t.Fatalf("mapping after a failed apply: %q", got)
		}
		fcLabels(h, "etc_t", "/srv/tend-fc")
		fcLabels(h, "var_t", "/srv/tend-fc/a")
	})
}

// TestSELinuxFileContextRunPath: a mapping under /run, spelled as the
// policy labels it (/var/run/... on EL8 and EL9, where /var/run is a link
// to /run), covers the files under /run: libselinux matches their paths
// with the policy's equivalence put in.
func TestSELinuxFileContextRunPath(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		_, run := fcRunAlias(h)
		g := fcConfig(h, run+"/tend-fc(/.*)?", "httpd_sys_content_t")
		fcTree(h, "/run/tend-fc", "a", "sub/b")
		all := []string{"/run/tend-fc", "/run/tend-fc/a", "/run/tend-fc/sub", "/run/tend-fc/sub/b"}
		fcLabels(h, "var_run_t", all...)
		h.apply(g)
		fcLabels(h, "httpd_sys_content_t", all...)

		h.sh("chcon -t var_run_t /run/tend-fc/sub/b")
		p := h.plan(g)
		if len(p.Drift) != 1 || fcDiff(p.Drift[0].Diff) != "mislabeled 0 -> 1" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(g)
		fcLabels(h, "httpd_sys_content_t", all...)

		h.apply(h.graph(""))
		fcLabels(h, "var_run_t", all...)
	})
}

// TestSELinuxFileContextCustomizable: restorecon leaves a path whose type
// is customizable (customizable_types) as an admin set it. A path the
// mapping itself gave such a type follows the mapping: to another type, and
// back to the policy's at removal; one someone set stays.
func TestSELinuxFileContextCustomizable(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const custom, other = "httpd_user_content_t", "httpd_user_rw_content_t"
		types := strings.Fields(h.sh("cat /etc/selinux/targeted/contexts/customizable_types"))
		if !slices.Contains(types, custom) || !slices.Contains(types, other) {
			t.Fatalf("customizable types: %q", types)
		}
		const spec = "/srv/tend-fc(/.*)?"
		fcTree(h, "/srv/tend-fc", "a", "b")
		mapped := []string{"/srv/tend-fc", "/srv/tend-fc/a"}
		h.apply(fcConfig(h, spec, custom))
		fcLabels(h, custom, append(mapped, "/srv/tend-fc/b")...)

		// Someone else's customizable type is no drift, and stays.
		h.sh("chcon -t " + other + " /srv/tend-fc/b")
		if p := h.plan(fcConfig(h, spec, custom)); !p.Empty() || p.HasDrift() {
			t.Fatalf("a customizable type set by hand: %+v", p)
		}

		p := h.apply(fcConfig(h, spec, "public_content_t"))
		if summary(p) != "selinux_file_context.fc:update" || fcDiff(p.Changes[0].Diff) != "type "+custom+" -> public_content_t" {
			t.Fatalf("plan: %+v", p.Changes)
		}
		fcLabels(h, "public_content_t", mapped...)
		fcLabels(h, other, "/srv/tend-fc/b")

		h.apply(fcConfig(h, spec, custom))
		fcLabels(h, custom, mapped...)
		h.apply(h.graph(""))
		if got := fcMapping(h, spec, false); got != "" {
			t.Fatalf("mapping after removal: %q", got)
		}
		fcLabels(h, "var_t", mapped...)
		fcLabels(h, other, "/srv/tend-fc/b")
	})
}

// TestSELinuxFileContextSlashStar: "<dir>/.*" maps what is under dir, not
// dir itself, whose path the spec's fixed part, "<dir>/", is not.
func TestSELinuxFileContextSlashStar(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		fcTree(h, "/srv/tend-fc", "a", "sub/b")
		under := []string{"/srv/tend-fc/a", "/srv/tend-fc/sub", "/srv/tend-fc/sub/b"}
		h.apply(fcConfig(h, "/srv/tend-fc/.*", "httpd_sys_content_t"))
		fcLabels(h, "httpd_sys_content_t", under...)
		fcLabels(h, "var_t", "/srv/tend-fc")
		h.apply(h.graph(""))
		fcLabels(h, "var_t", append(under, "/srv/tend-fc")...)
	})
}

// TestSELinuxFileContextOfALink: a mapping of a symlink labels the link, not
// what it leads to.
func TestSELinuxFileContextOfALink(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		fcTree(h, "/srv/tend-fc", "file")
		h.sh("ln -s file /srv/tend-fc/link && restorecon -R /srv/tend-fc")
		h.apply(fcConfig(h, "/srv/tend-fc/link", "etc_t"))
		fcLabels(h, "etc_t", "/srv/tend-fc/link")
		fcLabels(h, "var_t", "/srv/tend-fc/file")
		h.apply(h.graph(""))
		fcLabels(h, "var_t", "/srv/tend-fc/link", "/srv/tend-fc/file")
	})
}

// TestSELinuxFileContextEqualThenInner: an equivalence leaving the config
// makes way, in the same apply, for a mapping under its path: records
// leaving the config are removed first. The same resource turned from one
// into the other is a replace, which creates the new mapping first: it
// fails, changing nothing, and says to remove the equivalence first.
func TestSELinuxFileContextEqualThenInner(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const dir, inner = "/srv/tend-fc-web", "/srv/tend-fc-web/html(/.*)?"
		fcTree(h, dir, "html/index.html")
		html := []string{dir + "/html", dir + "/html/index.html"}
		h.apply(fcConfig(h, dir, "=/var/www"))
		fcLabels(h, "httpd_sys_content_t", append(html, dir)...)

		p := h.apply(h.graph(fmt.Sprintf(`
selinux_file_context "inner" {
  path = %q
  type = "etc_t"
}`, inner)))
		if got := summary(p); got != "selinux_file_context.fc:delete selinux_file_context.inner:create" {
			t.Fatalf("got %s", got)
		}
		if fcMapping(h, dir, false) != "" || fcMapping(h, inner, false) != "etc_t" {
			t.Fatalf("mappings: %q, %q", fcMapping(h, dir, false), fcMapping(h, inner, false))
		}
		fcLabels(h, "etc_t", html...)
		fcLabels(h, "var_t", dir)
		h.apply(h.graph(""))
		fcLabels(h, "var_t", append(html, dir)...)

		h.apply(fcConfig(h, dir, "=/var/www"))
		g := fcConfig(h, inner, "etc_t")
		p = h.plan(g)
		if got := summary(p); got != "selinux_file_context.fc:replace" {
			t.Fatalf("got %s", got)
		}
		_, err := h.target.Apply(context.Background(), g, p, nil)
		want := inner + " is under " + dir + ", which a local equivalence labels as /var/www, so a mapping there never applies: remove that equivalence first, in an apply before this one"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("apply: %v", err)
		}
		if fcMapping(h, dir, false) != "= /var/www" || fcMapping(h, inner, false) != "" {
			t.Fatalf("mappings after a failed apply: %q, %q", fcMapping(h, dir, false), fcMapping(h, inner, false))
		}
		fcLabels(h, "httpd_sys_content_t", append(html, dir)...)
		h.apply(h.graph(""))
		fcLabels(h, "var_t", append(html, dir)...)
	})
}

// TestSELinuxFileContextNewlineName: libselinux matches "." against a
// newline (PCRE2_DOTALL), so a name holding one is covered, counted and
// relabeled like the others.
func TestSELinuxFileContextNewlineName(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const dir = "/srv/tend-fc"
		nl := `"$(printf '` + dir + `/n\nl.php')"`
		h.fixture("mkdir -p "+dir+" && touch "+nl+" "+dir+"/plain.php && restorecon -R "+dir, "rm -rf "+dir)
		label := func() string {
			f := strings.Split(strings.TrimSpace(h.sh("stat -c %C "+nl)), ":")
			if len(f) < 3 {
				t.Fatalf("label: %q", f)
			}
			return f[2]
		}
		g := fcConfig(h, dir+`/.*\.php`, "httpd_sys_script_exec_t")
		h.apply(g)
		fcLabels(h, "httpd_sys_script_exec_t", dir+"/plain.php")
		if got := label(); got != "httpd_sys_script_exec_t" {
			t.Fatalf("label of the name with a newline: %s", got)
		}

		h.sh("chcon -t var_t " + nl)
		if p := h.plan(g); len(p.Drift) != 1 || fcDiff(p.Drift[0].Diff) != "mislabeled 0 -> 1" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(g)
		if got := label(); got != "httpd_sys_script_exec_t" {
			t.Fatalf("label after the apply: %s", got)
		}
		h.apply(h.graph(""))
		if got := label(); got != "var_t" {
			t.Fatalf("label after removal: %s", got)
		}
	})
}

// TestSELinuxFileContextNestedPatterns: nested mappings whose outer one's
// roots are many, a file pattern or what is under a directory: the inner
// one's paths are among them, and the inner one, more specific, is meant
// to win there. One apply converges.
func TestSELinuxFileContextNestedPatterns(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		for _, tc := range []struct {
			outer, outerType, inner string
			files, outerPaths       []string
		}{
			{`/srv/tend-fc/.*\.php`, "httpd_sys_script_exec_t", `/srv/tend-fc/up/.*\.php`, []string{"a.php", "up/b.php"}, []string{"a.php"}},
			{"/srv/tend-fc/.*", "public_content_t", "/srv/tend-fc/up(/.*)?", []string{"a", "up/u"}, []string{"a"}},
		} {
			fcTree(h, "/srv/tend-fc", tc.files...)
			g := h.graph(fmt.Sprintf(`
selinux_file_context "outer" {
  path = %q
  type = %q
}
selinux_file_context "inner" {
  path         = %q
  type         = "httpd_sys_rw_content_t"
  triggered_by = [selinux_file_context.outer]
}`, tc.outer, tc.outerType, tc.inner))
			h.apply(g)
			var all []string
			for _, f := range tc.files {
				all = append(all, "/srv/tend-fc/"+f)
				if !slices.Contains(tc.outerPaths, f) {
					fcLabels(h, "httpd_sys_rw_content_t", "/srv/tend-fc/"+f)
				}
			}
			for _, f := range tc.outerPaths {
				fcLabels(h, tc.outerType, "/srv/tend-fc/"+f)
			}
			h.apply(h.graph(""))
			fcLabels(h, "var_t", all...)
			h.sh("rm -rf /srv/tend-fc")
		}
	})
}

// TestSELinuxFileContextExactTopAndTree: a directory of one type and what
// is in it of another, as two resources: the exact path wins for the
// directory alone, and the tree's mapping labels everything in it.
func TestSELinuxFileContextExactTopAndTree(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		fcTree(h, "/srv/tend-fc", "a", "sub/b")
		under := []string{"/srv/tend-fc/a", "/srv/tend-fc/sub", "/srv/tend-fc/sub/b"}
		g := h.graph(`
selinux_file_context "top" {
  path = "/srv/tend-fc"
  type = "etc_t"
}
selinux_file_context "tree" {
  path       = "/srv/tend-fc(/.*)?"
  type       = "httpd_sys_content_t"
  depends_on = [selinux_file_context.top]
}`)
		if got := summary(h.apply(g)); got != "selinux_file_context.top:create selinux_file_context.tree:create" {
			t.Fatalf("got %s", got)
		}
		fcLabels(h, "etc_t", "/srv/tend-fc")
		fcLabels(h, "httpd_sys_content_t", under...)
		h.apply(h.graph(""))
		fcLabels(h, "var_t", append(under, "/srv/tend-fc")...)
	})
}

// TestSELinuxFileContextEqualAndInnerTogether: an equivalence and a mapping
// under its path in one config. The mapping would never apply under the
// equivalence: the plan fails, in either order, and nothing is changed. A
// mapping of the equivalence's own substitute is what the error asks for.
func TestSELinuxFileContextEqualAndInnerTogether(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const dir, under = "/srv/tend-fc-web", "/tend-uploads(/.*)?"
		fcTree(h, dir, "index.html", "tend-uploads/u")
		web := fmt.Sprintf(`
selinux_file_context "web" {
  path  = %q
  equal = "/var/www"
}`, dir)
		uploads := func(path string) string {
			return fmt.Sprintf(`
selinux_file_context "uploads" {
  path = %q
  type = "httpd_sys_rw_content_t"
}`, path)
		}
		inner := dir + under
		want := inner + " is under " + dir + ", which another selinux_file_context labels as /var/www, so a mapping there never applies: write \"/var/www" + under + "\", or drop one of them"
		for _, src := range []string{web + uploads(inner), uploads(inner) + web} {
			if _, err := h.target.Plan(context.Background(), h.graph(src)); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("plan: %v", err)
			}
		}

		// Forgotten, the equivalence stays on the host, and in the way.
		h.fixture("true", "semanage fcontext -d "+dir+" 2>/dev/null; true")
		h.apply(h.graph(web))
		if _, err := h.target.Plan(context.Background(), h.graph(uploads(inner)+removed("selinux_file_context.web", "forget"))); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("plan that forgets the equivalence: %v", err)
		}

		h.apply(h.graph(web + uploads("/var/www"+under)))
		fcLabels(h, "httpd_sys_content_t", dir, dir+"/index.html")
		fcLabels(h, "httpd_sys_rw_content_t", dir+"/tend-uploads", dir+"/tend-uploads/u")
		h.apply(h.graph(""))
		fcLabels(h, "var_t", dir, dir+"/index.html", dir+"/tend-uploads", dir+"/tend-uploads/u")
	})
}

// TestSELinuxFileContextPolicyCustomizable: paths the policy gives a
// customizable type (~/public_html: httpd_user_content_t) are relabeled to
// the mapping, though restorecon leaves such a type as an admin set it: it
// came from the file contexts. Removal puts the policy's back.
func TestSELinuxFileContextPolicyCustomizable(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const dir = "/home/tend-fc/public_html"
		paths := []string{dir, dir + "/sub", dir + "/index.html"}
		h.fixture("mkdir -p "+dir+"/sub && touch "+dir+"/index.html && restorecon -R /home/tend-fc", "rm -rf /home/tend-fc")
		fcLabels(h, "httpd_user_content_t", paths...)
		h.apply(fcConfig(h, dir+"(/.*)?", "httpd_sys_content_t"))
		fcLabels(h, "httpd_sys_content_t", paths...)
		h.apply(h.graph(""))
		fcLabels(h, "httpd_user_content_t", paths...)
	})
}

// TestSELinuxFileContextNestedCustomizable: an outer mapping of a
// customizable type and an inner one in its tree, in one apply: the outer
// one gives the inner paths its type first, and the inner one relabels them.
func TestSELinuxFileContextNestedCustomizable(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		fcTree(h, "/srv/tend-fc", "a", "up/u")
		h.apply(h.graph(`
selinux_file_context "outer" {
  path = "/srv/tend-fc(/.*)?"
  type = "httpd_user_content_t"
}
selinux_file_context "inner" {
  path         = "/srv/tend-fc/up(/.*)?"
  type         = "httpd_sys_rw_content_t"
  triggered_by = [selinux_file_context.outer]
}`))
		fcLabels(h, "httpd_user_content_t", "/srv/tend-fc", "/srv/tend-fc/a")
		fcLabels(h, "httpd_sys_rw_content_t", "/srv/tend-fc/up", "/srv/tend-fc/up/u")
		h.apply(h.graph(""))
		fcLabels(h, "var_t", "/srv/tend-fc", "/srv/tend-fc/a", "/srv/tend-fc/up", "/srv/tend-fc/up/u")
	})
}

// TestSELinuxFileContextFailedRelabel: a create whose relabel fails (an
// immutable file) leaves no mapping, and the labels as they were. An update
// that fails, then or on a type semanage rejects, leaves the mapping and the
// labels it found.
func TestSELinuxFileContextFailedRelabel(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const spec = "/srv/tend-fc(/.*)?"
		fcTree(h, "/srv/tend-fc", "a", "b")
		paths := []string{"/srv/tend-fc", "/srv/tend-fc/a", "/srv/tend-fc/b"}
		h.fixture("chattr +i /srv/tend-fc/b", "chattr -i /srv/tend-fc/b")
		g := fcConfig(h, spec, "httpd_sys_content_t")
		if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err == nil || !strings.Contains(err.Error(), "restorecon") {
			t.Fatalf("relabeling an immutable file: %v", err)
		}
		if got := fcMapping(h, spec, false); got != "" {
			t.Fatalf("mapping after the failed create: %q", got)
		}
		fcLabels(h, "var_t", paths...)
		h.sh("chattr -i /srv/tend-fc/b")
		if got := summary(h.apply(g)); got != "selinux_file_context.fc:create" {
			t.Fatalf("retry: %s", got)
		}
		fcLabels(h, "httpd_sys_content_t", paths...)

		h.sh("chattr +i /srv/tend-fc/b")
		for typ, want := range map[string]string{"public_content_t": "restorecon", "tend_never_t": "tend_never_t is invalid"} {
			bad := fcConfig(h, spec, typ)
			if _, err := h.target.Apply(context.Background(), bad, h.plan(bad), nil); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("update to %s: %v", typ, err)
			}
			if got := fcMapping(h, spec, false); got != "httpd_sys_content_t" {
				t.Fatalf("mapping after the failed update to %s: %q", typ, got)
			}
			fcLabels(h, "httpd_sys_content_t", paths...)
			if p := h.plan(g); !p.Empty() || p.HasDrift() {
				t.Fatalf("after the failed update to %s: %s, drift %+v", typ, summary(p), p.Drift)
			}
		}
		h.sh("chattr -i /srv/tend-fc/b")
	})
}

// TestSELinuxFileContextDeleteRetry: a removal whose relabel fails (an
// immutable file) has deleted the mapping already; the next apply finishes
// it, the mapping's customizable type included (3.11).
func TestSELinuxFileContextDeleteRetry(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const spec = "/srv/tend-fc(/.*)?"
		fcTree(h, "/srv/tend-fc", "a", "b")
		paths := []string{"/srv/tend-fc", "/srv/tend-fc/a", "/srv/tend-fc/b"}
		h.apply(fcConfig(h, spec, "httpd_user_content_t"))
		fcLabels(h, "httpd_user_content_t", paths...)
		h.fixture("chattr +i /srv/tend-fc/b", "chattr -i /srv/tend-fc/b")
		empty := h.graph("")
		if _, err := h.target.Apply(context.Background(), empty, h.plan(empty), nil); err == nil {
			t.Fatal("the removal relabeled an immutable file")
		}
		if got := fcMapping(h, spec, false); got != "" {
			t.Fatalf("mapping after the failed removal: %q", got)
		}
		h.sh("chattr -i /srv/tend-fc/b")
		if got := summary(h.apply(empty)); got != "selinux_file_context.fc:delete" {
			t.Fatalf("retry: %s", got)
		}
		fcLabels(h, "var_t", paths...)
	})
}

// TestSELinuxFileContextNeedsSELinux: without SELinux the plan fails with
// the shared message, and the guard the message names plans nothing.
func TestSELinuxFileContextNeedsSELinux(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		if h.selinux() {
			t.Skip("SELinux runs on this host")
		}
		_, err := h.target.Plan(context.Background(), fcConfig(h, "/srv/tend-fc(/.*)?", "httpd_sys_content_t"))
		want := `SELinux is disabled on this host: selinux_file_context needs it enabled; guard it with when = host.selinux != "disabled"`
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("plan: %v", err)
		}
		p := h.plan(h.graph(`
selinux_file_context "fc" {
  when = host.selinux != "disabled"
  path = "/srv/tend-fc(/.*)?"
  type = "httpd_sys_content_t"
}`))
		if !p.Empty() {
			t.Fatalf("guarded: %s", summary(p))
		}
	})
}

// fcSELinuxOff turns SELinux off from the next boot on: selinux=0 for EL9
// and later, SELINUX=disabled for EL8 (selinux_port's test says why
// both). fcSELinuxOn undoes both, relabeling at the next boot.
const (
	fcSELinuxOff = "cp -a /etc/selinux/config /var/tmp/tend-selinux-config && sed -i 's/^SELINUX=.*/SELINUX=disabled/' /etc/selinux/config && grubby --update-kernel ALL --args selinux=0"
	fcSELinuxOn  = "grubby --update-kernel ALL --remove-args selinux && if [ -f /var/tmp/tend-selinux-config ]; then mv /var/tmp/tend-selinux-config /etc/selinux/config && touch /.autorelabel; fi"
)

// TestSELinuxFileContextDisabledLater: SELinux turned off after the apply.
// The plan asks for the when guard; with it, the removal deletes the
// mapping from the policy store, offline, and the relabel at the next boot
// with SELinux puts the policy's labels back. Last in the file, as it
// boots twice.
func TestSELinuxFileContextDisabledLater(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const spec = "/srv/tend-fc(/.*)?"
		fcTree(h, "/srv/tend-fc", "a")
		h.apply(fcConfig(h, spec, "httpd_sys_content_t"))
		if h.root("command -v grubby").Run() != nil {
			h.install("grubby")
		}
		// If the test stops while SELinux is off, it is back from the next
		// boot on.
		h.fixture(fcSELinuxOff, fcSELinuxOn)
		h.reboot()
		if h.selinux() {
			t.Fatal("SELinux is still enabled")
		}
		_, err := h.target.Plan(context.Background(), fcConfig(h, spec, "httpd_sys_content_t"))
		if err == nil || !strings.Contains(err.Error(), `SELinux is disabled on this host: selinux_file_context needs it enabled; guard it with when = host.selinux != "disabled"`) {
			t.Fatalf("plan: %v", err)
		}
		guarded := h.graph(`
selinux_file_context "fc" {
  when = host.selinux != "disabled"
  path = "/srv/tend-fc(/.*)?"
  type = "httpd_sys_content_t"
}`)
		if got := summary(h.apply(guarded)); got != "selinux_file_context.fc:delete" {
			t.Fatalf("guarded: %s", got)
		}
		if got := fcMapping(h, spec, false); got != "" {
			t.Fatalf("mapping, SELinux off: %q", got)
		}

		h.sh(fcSELinuxOn)
		h.reboot()
		if !h.selinux() {
			t.Fatal("SELinux is still disabled")
		}
		if got := fcMapping(h, spec, false); got != "" {
			t.Fatalf("mapping, SELinux on again: %q", got)
		}
		fcLabels(h, "var_t", "/srv/tend-fc", "/srv/tend-fc/a")
	})
}

// TestSELinuxFileContextEquallySpecific: two mappings of different types,
// neither more specific than the other, that both match a path would take
// turns winning, one apply after the other: the plan fails, also before the
// path is there. Ones that share no path, or give one type, are fine, and a
// forgotten one is no rival: nothing adds its mapping again.
func TestSELinuxFileContextEquallySpecific(t *testing.T) {
	onHosts(t, fcHosts, func(t *testing.T, h *host) {
		fcHost(h)
		const base = "/srv/tend-fc"
		const sites, apps = base + "/(www|web)(/.*)?", base + "/(web|api)(/.*)?"
		mapping := func(name, path, typ string) string {
			return fmt.Sprintf(`
selinux_file_context %q {
  path = %q
  type = %q
}`, name, path, typ)
		}
		web := `
directory "web" {
  path = "` + base + `/web"
}`
		both := mapping("sites", sites, "httpd_sys_content_t") + mapping("apps", apps, "httpd_sys_rw_content_t")
		fails := func(what, src string) {
			t.Helper()
			_, err := h.target.Plan(context.Background(), h.graph(src))
			if err == nil || !strings.Contains(err.Error(), "both match "+base+"/web, and neither is more specific") {
				t.Fatalf("%s: %v", what, err)
			}
		}
		fcTree(h, base, "www/a", "api/c")
		h.apply(h.graph(both))
		fails("a path the apply makes", both+web)
		h.sh("mkdir " + base + "/web && touch " + base + "/web/b && restorecon -R " + base)
		fails("an existing path", both)

		// The one that leaves is out of the way, forgotten or deleted.
		h.fixture("true", "semanage fcontext -d "+quote(apps)+" 2>/dev/null; true")
		g := h.graph(mapping("sites", sites, "httpd_sys_content_t") + removed("selinux_file_context.apps", "forget"))
		if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err != nil {
			t.Fatal(err)
		}
		h.apply(g)
		fcLabels(h, "httpd_sys_content_t", base+"/www/a", base+"/web/b")
		h.sh("semanage fcontext -d " + quote(apps))

		// One is more specific, or both give one type.
		h.apply(h.graph(mapping("sites", sites, "httpd_sys_content_t") + mapping("apps", base+"/web(/.*)?", "httpd_sys_rw_content_t")))
		h.apply(h.graph(mapping("sites", sites, "httpd_sys_content_t") + mapping("apps", apps, "httpd_sys_content_t")))
		fcLabels(h, "httpd_sys_content_t", base+"/www/a", base+"/web/b", base+"/api")
		h.apply(h.graph(""))
	})
}
