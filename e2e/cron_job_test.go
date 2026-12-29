package e2e

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// cronUser makes tend-cron, the user whose crontab the tests change. On a
// shared host its crontab goes before the user does, should a test leave
// one, also where crontab is gone, and so do its processes: on the RHEL
// family, crond's PAM session starts the user's systemd manager when a job
// runs, and userdel refuses a user who has processes.
func cronUser(h *host) {
	h.t.Helper()
	h.user("tend-cron")
	h.fixture("true", "rm -f "+cronSpoolOf(h, "tend-cron")+`
loginctl terminate-user tend-cron 2>/dev/null
for i in $(seq 60); do pgrep -u tend-cron >/dev/null || break; sleep 0.5; done; true`)
}

// cronPackage is the package that holds crontab on the host's family.
func cronPackage(h *host) string {
	if h.family == "rhel" {
		return "cronie"
	}
	return "cron"
}

// installCron installs crontab outside tend.
func installCron(h *host) {
	h.t.Helper()
	h.install(cronPackage(h))
}

// crontabOf is a user's crontab as crontab -l prints it.
func crontabOf(h *host, user string) string {
	h.t.Helper()
	return h.sh("crontab -l -u " + user + " 2>/dev/null")
}

// noCrontab fails the test unless user has no crontab.
func noCrontab(t *testing.T, h *host, user string) {
	t.Helper()
	out, err := h.try("crontab -l -u " + user)
	if err == nil || !strings.Contains(out, "no crontab for "+user) {
		t.Fatalf("crontab of %s: %v: %s", user, err, out)
	}
}

// byHand runs a shell command that changes a crontab with the crontab
// command, as a person would, with a cache directory of its own: cronie
// 1.6 and later back the old crontab up there.
func byHand(h *host, cmd string) {
	h.t.Helper()
	h.sh("export XDG_CACHE_HOME=$(mktemp -d); " + cmd + "; rc=$?; rm -rf $XDG_CACHE_HOME; exit $rc")
}

// setCrontab writes a user's crontab by hand.
func setCrontab(user, content string) string {
	return "printf '%s' " + quote(content) + " | crontab -u " + user + " -"
}

// editCrontab edits a user's crontab by hand with a sed script.
func editCrontab(h *host, user, script string) {
	h.t.Helper()
	byHand(h, "crontab -l -u "+user+" | sed "+quote(script)+" | crontab -u "+user+" -")
}

// cronSpoolOf is the file crontab keeps a user's crontab in.
func cronSpoolOf(h *host, user string) string {
	if h.family == "debian" {
		return "/var/spool/cron/crontabs/" + user
	}
	return "/var/spool/cron/" + user
}

// hclQuote quotes s as an HCL string that holds s as it is.
func hclQuote(s string) string {
	q := strconv.Quote(s)
	q = strings.ReplaceAll(q, "${", "$${")
	return strings.ReplaceAll(q, "%{", "%%{")
}

// cronPackages installs crontab in the same apply: apt_package "cron" on
// the Debian family, dnf_package "cronie" on the RHEL family.
const cronPackages = `
apt_package "cron" {
  when = host.os.family == "debian"
  name = "cron"
}

dnf_package "cronie" {
  when = host.os.family == "rhel"
  name = "cronie"
}
`

// forgetAdopted is a removed block that forgets each resource p adopted, for
// tests that are not about them: a host may have the package a test
// installs.
func forgetAdopted(p *engine.Plan) string {
	var out string
	for _, c := range p.Changes {
		if c.Adopt {
			out += removed(c.Address, "forget")
		}
	}
	return out
}

// TestCronJobRuns: cron runs the job a cron_job writes, with the variable
// a cron_env sets, as the user; and root's job in an /etc/cron.d file. On
// a droplet one apply installs cron, writes the jobs and starts the
// service; containers run no init, so the daemon starts by hand.
func TestCronJobRuns(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		h.absent(cronPackage(h))
		cronUser(h)
		h.fixture("true", "rm -f /root/tend-cron-root")
		src := cronPackages + `
cron_env "canary" {
  user  = "tend-cron"
  name  = "CANARY"
  value = "tend-canary $HOME"
}

cron_job "canary" {
  name       = "canary"
  user       = "tend-cron"
  schedule   = "* * * * *"
  command    = "echo \"$CANARY $(id -un)\" > ~/canary"
  depends_on = [apt_package.cron, dnf_package.cronie]
}

file "root_canary" {
  path       = "/etc/cron.d/tend-canary"
  content    = "* * * * * root id -un > /root/tend-cron-root\n"
  depends_on = [apt_package.cron, dnf_package.cronie]
}
`
		unit := map[string]string{"debian": "cron", "rhel": "crond"}[h.family]
		if h.shared {
			src += `
systemd_service "cron" {
  name       = "` + unit + `"
  running    = true
  depends_on = [apt_package.cron, dnf_package.cronie]
}
`
		}
		h.apply(h.graph(src))
		if !h.shared {
			if h.family == "rhel" {
				// crond's PAM account check fails in a container.
				h.fixture(`sed -i 's/^account[[:space:]]\+include[[:space:]]\+system-auth/#&/' /etc/pam.d/crond && grep -q '^#account' /etc/pam.d/crond`,
					`sed -i 's/^#\(account[[:space:]]\+include[[:space:]]\+system-auth\)/\1/' /etc/pam.d/crond`)
			}
			h.daemon(unit, unit)
		}
		want := map[string]string{
			"/home/tend-cron/canary": "tend-canary $HOME tend-cron\n",
			"/root/tend-cron-root":   "root\n",
		}
		for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(5 * time.Second) {
			got := map[string]string{}
			for path := range want {
				out, _ := h.root("cat " + path).Output()
				got[path] = string(out)
			}
			if fmt.Sprint(got) == fmt.Sprint(want) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("after 2 minutes: %q\ncron's log: %s", got, h.sh("journalctl -u "+unit+" -n 20 --no-pager 2>/dev/null; true"))
			}
		}

		h.apply(h.graph(""))
		for _, path := range []string{cronSpoolOf(h, "tend-cron"), "/etc/cron.d/tend-canary"} {
			if h.exists(path) {
				t.Errorf("%s is left", path)
			}
		}
	})
}

func TestCronJobLifecycle(t *testing.T) {
	onHosts(t, dropletToo, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		src := func(schedule string) string {
			return `
cron_job "backup" {
  name     = "backup"
  user     = "tend-cron"
  schedule = "` + schedule + `"
  command  = "/usr/local/bin/tend-backup --all > /dev/null"
}`
		}
		cfg := func(schedule string) *graph.Graph { return h.graph(src(schedule)) }
		const job = "/usr/local/bin/tend-backup --all > /dev/null\n"
		if got := summary(h.apply(cfg("0 0 31 2 *"))); got != "cron_job.backup:create" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != "# tend: backup\n0 0 31 2 * "+job {
			t.Fatalf("crontab: %q", got)
		}
		if h.selinux() {
			if got := h.sh("stat -c %C " + cronSpoolOf(h, "tend-cron")); !strings.Contains(got, ":user_cron_spool_t:") {
				t.Fatalf("spool file's label: %s", got)
			}
		}

		// A new schedule changes the job in place.
		if got := summary(h.apply(cfg("0 0 30 2 *"))); got != "cron_job.backup:update" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != "# tend: backup\n0 0 30 2 * "+job {
			t.Fatalf("crontab: %q", got)
		}

		// The schedule edited by hand: drift, fixed.
		editCrontab(h, "tend-cron", "s/^0 0 30 2 /0 0 29 2 /")
		p := h.plan(cfg("0 0 30 2 *"))
		if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "schedule" || p.Drift[0].Diff[0].Old != "0 0 30 2 *" || p.Drift[0].Diff[0].New != "0 0 29 2 *" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg("0 0 30 2 *"))
		if got := crontabOf(h, "tend-cron"); got != "# tend: backup\n0 0 30 2 * "+job {
			t.Fatalf("crontab: %q", got)
		}

		// The marker deleted by hand: the job is anyone's, and an import takes
		// it back.
		editCrontab(h, "tend-cron", "/^# tend: backup$/d")
		h.undecided(cfg("0 0 30 2 *"), "cron_job.backup")
		if got := crontabOf(h, "tend-cron"); got != "0 0 30 2 * "+job {
			t.Fatalf("crontab: %q", got)
		}
		if got := summary(h.apply(h.graph(src("0 0 30 2 *") + imported("cron_job.backup")))); got != "cron_job.backup:update(import)" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != "# tend: backup\n0 0 30 2 * "+job {
			t.Fatalf("crontab: %q", got)
		}

		// The job deleted by hand, the marker left: gone, and put back
		// under the marker.
		byHand(h, setCrontab("tend-cron", "MAILTO=\"\"\n# tend: backup\n\n0 0 31 2 * true\n"))
		p = h.plan(cfg("0 0 30 2 *"))
		if len(p.Drift) != 1 || !p.Drift[0].Gone {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(cfg("0 0 30 2 *"))
		if got := crontabOf(h, "tend-cron"); got != "MAILTO=\"\"\n# tend: backup\n0 0 30 2 * "+job+"\n0 0 31 2 * true\n" {
			t.Fatalf("crontab: %q", got)
		}

		// Removed: the entry goes, the rest stays.
		h.apply(h.graph(""))
		if got := crontabOf(h, "tend-cron"); got != "MAILTO=\"\"\n\n0 0 31 2 * true\n" {
			t.Fatalf("crontab: %q", got)
		}
		// Created again on an empty crontab, then removed: no crontab is
		// left, and tend left no backup of it.
		byHand(h, "crontab -r -u tend-cron")
		h.apply(cfg("0 0 31 2 *"))
		h.apply(h.graph(""))
		noCrontab(t, h, "tend-cron")
		if got := h.sh("ls /root/.cache/crontab /home/*/.cache/crontab 2>/dev/null | grep tend-cron; true"); got != "" {
			t.Fatalf("crontab's backups: %s", got)
		}

		// Another user: the job moves to their crontab, and the rest of the
		// old one stays.
		h.user("tend-cron2")
		const other = "0 0 31 2 * true\n"
		byHand(h, setCrontab("tend-cron", other))
		h.apply(cfg("0 0 31 2 *"))
		moved := h.graph(strings.Replace(src("0 0 31 2 *"), `"tend-cron"`, `"tend-cron2"`, 1))
		if got := summary(h.apply(moved)); got != "cron_job.backup:replace" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != other {
			t.Fatalf("tend-cron's crontab: %q", got)
		}
		if got := crontabOf(h, "tend-cron2"); got != "# tend: backup\n0 0 31 2 * "+job {
			t.Fatalf("tend-cron2's crontab: %q", got)
		}
		h.apply(h.graph(""))
		noCrontab(t, h, "tend-cron2")
	})
}

// handCrontab is a crontab written by hand and by other tools, with
// jobs that never run (31 February, or once a year).
const handCrontab = `# Edit this file to introduce tasks to be run by cron.
#
# m h  dom mon dow   command
MAILTO=ops@example.com
0 0 31 2 * /usr/local/bin/tend-hand-written
#Ansible: rotate
0 0 31 2 * /usr/sbin/logrotate /etc/tend-logrotate.conf
# pyinfra-name=backup
@yearly borg prune --glob-archives yearly-* --keep-last 6
0	0	31	2	*	/usr/local/bin/tend-tabbed
`

// importedBy is an import block with an id.
func importedBy(to, id string) string {
	return "\nimport {\n  to = " + to + "\n  id = " + hclQuote(id) + "\n}\n"
}

// TestCronJobImport: entries like the config's, which tend did not write,
// fail the plan until an import takes each over: by its command, by its
// whole line, by the schedule and command, by the command alone, or with
// tend import. They are tend's own then, so removal deletes them.
func TestCronJobImport(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		byHand(h, setCrontab("tend-cron", handCrontab))
		cfg := func(rotateName string) string {
			return `
cron_job "hand" {
  name     = "hand"
  user     = "tend-cron"
  schedule = "0 0 31 2 *"
  command  = "/usr/local/bin/tend-hand-written --new"
}

cron_job "rotate" {
  name     = "` + rotateName + `"
  user     = "tend-cron"
  schedule = "0 0 31 2 *"
  command  = "/usr/sbin/logrotate /etc/tend-logrotate.conf"
}

cron_job "backup" {
  name     = "backup"
  user     = "tend-cron"
  schedule = "@monthly"
  command  = "borg prune --glob-archives yearly-* --keep-last 6"
}

cron_job "tabbed" {
  name     = "tabbed"
  user     = "tend-cron"
  schedule = "0 0 31 2 *"
  command  = "/usr/local/bin/tend-tabbed"
}`
		}

		// Without an import only what does the same as the config's entry is a
		// problem: hand's command and backup's schedule differ. Nothing
		// changes, not even what needs no decision.
		p := h.undecided(h.graph(cfg("rotate")), "cron_job.rotate", "cron_job.tabbed")
		if msg := p.Problems[0].Message; !strings.Contains(msg, "to = cron_job.rotate") || !strings.Contains(msg, "tend import cron_job.rotate") {
			t.Fatalf("message: %s", msg)
		}
		if got := crontabOf(h, "tend-cron"); got != handCrontab {
			t.Fatalf("crontab:\n%s", got)
		}

		// tend import on this host, for one: the next apply takes it over.
		imports := importedBy("cron_job.hand", "/usr/local/bin/tend-hand-written") +
			importedBy("cron_job.rotate", "0 0 31 2 * /usr/sbin/logrotate /etc/tend-logrotate.conf") +
			imported("cron_job.backup")
		g := h.graph(cfg("rotate") + imports)
		h.undecided(g, "cron_job.tabbed")
		done, err := h.target.Import(context.Background(), g, graph.Import{To: "cron_job.tabbed", ID: "/usr/local/bin/tend-tabbed"})
		if err != nil || len(done) != 1 || !done[0].Pending {
			t.Fatalf("tend import: %+v, %v", done, err)
		}
		if got := crontabOf(h, "tend-cron"); got != handCrontab {
			t.Fatalf("tend import changed the crontab:\n%s", got)
		}
		if got := summary(h.apply(g)); got != "cron_job.hand:create(import) cron_job.rotate:create(import) cron_job.backup:create(import) cron_job.tabbed:create(import)" {
			t.Fatalf("got %s", got)
		}
		const before, rotate, after = `# Edit this file to introduce tasks to be run by cron.
#
# m h  dom mon dow   command
MAILTO=ops@example.com
# tend: hand
0 0 31 2 * /usr/local/bin/tend-hand-written --new
#Ansible: rotate
`, "0 0 31 2 * /usr/sbin/logrotate /etc/tend-logrotate.conf\n", `# pyinfra-name=backup
# tend: backup
@monthly borg prune --glob-archives yearly-* --keep-last 6
# tend: tabbed
0	0	31	2	*	/usr/local/bin/tend-tabbed
`
		if got := crontabOf(h, "tend-cron"); got != before+"# tend: rotate\n"+rotate+after {
			t.Fatalf("crontab:\n%s", got)
		}

		// Renamed: replaced, so the job is there once, under the new marker.
		if got := summary(h.apply(h.graph(cfg("logrotate") + imports))); got != "cron_job.rotate:replace" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != before+after+"# tend: logrotate\n"+rotate {
			t.Fatalf("crontab:\n%s", got)
		}

		// Removed: the entries go, without a decision, and the rest stays.
		h.apply(h.graph(""))
		if got := crontabOf(h, "tend-cron"); got != `# Edit this file to introduce tasks to be run by cron.
#
# m h  dom mon dow   command
MAILTO=ops@example.com
#Ansible: rotate
# pyinfra-name=backup
` {
			t.Fatalf("crontab:\n%s", got)
		}
	})
}

// TestCronJobImportAmbiguous: an import that matches two entries fails the
// plan until its id is the whole line of one. One that matches none creates
// the entry.
func TestCronJobImportAmbiguous(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		const src = `
cron_job "j" {
  name     = "j"
  user     = "tend-cron"
  schedule = "0 0 29 2 *"
  command  = "/usr/local/bin/tend-x"
}`
		byHand(h, setCrontab("tend-cron", "0 0 31 2 * /usr/local/bin/tend-x\n0 0 30 2 * /usr/local/bin/tend-x\n"))
		for _, imp := range []string{imported("cron_job.j"), importedBy("cron_job.j", "/usr/local/bin/tend-x")} {
			if _, err := h.target.Plan(context.Background(), h.graph(src+imp)); err == nil || !strings.Contains(err.Error(), "tend-cron's crontab has 2 entries like it") {
				t.Fatalf("err = %v", err)
			}
		}
		if got := summary(h.apply(h.graph(src + importedBy("cron_job.j", "0 0 30 2 * /usr/local/bin/tend-x")))); got != "cron_job.j:create(import)" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != "0 0 31 2 * /usr/local/bin/tend-x\n# tend: j\n0 0 29 2 * /usr/local/bin/tend-x\n" {
			t.Fatalf("crontab:\n%s", got)
		}
		h.apply(h.graph(""))
		if got := crontabOf(h, "tend-cron"); got != "0 0 31 2 * /usr/local/bin/tend-x\n" {
			t.Fatalf("crontab:\n%s", got)
		}
		byHand(h, "crontab -r -u tend-cron")
		if got := summary(h.apply(h.graph(src + imported("cron_job.j")))); got != "cron_job.j:create" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(""))
		noCrontab(t, h, "tend-cron")
	})
}

// TestCronJobMarkerDeletedByHand: a job of tend's that lost its marker is
// not written a second time when the config changes its schedule, its command
// or its name too: the plan fails until an import, in the config or from
// tend import, takes it back, and then changes it in place.
func TestCronJobMarkerDeletedByHand(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		src := func(name, schedule, command string) string {
			return `
cron_job "backup" {
  name     = "` + name + `"
  user     = "tend-cron"
  schedule = "` + schedule + `"
  command  = "` + command + `"
}`
		}
		const other = "0 0 31 2 * /usr/local/bin/tend-other\n"
		for _, now := range []struct{ name, schedule, command, action string }{
			{"backup", "0 0 31 2 *", "true --all", "update"},
			{"backup", "0 0 30 2 *", "true --all", "update"},
			{"backup", "0 0 30 2 *", "true --some", "update"},
			{"backup-2", "0 0 30 2 *", "true --some", "replace"},
		} {
			for _, command := range []bool{false, true} {
				byHand(h, setCrontab("tend-cron", other))
				h.apply(h.graph(src("backup", "0 0 31 2 *", "true --all")))
				editCrontab(h, "tend-cron", "/^# tend: backup$/d")
				cfg := src(now.name, now.schedule, now.command)
				h.undecided(h.graph(cfg), "cron_job.backup")
				if got := crontabOf(h, "tend-cron"); got != other+"0 0 31 2 * true --all\n" {
					t.Fatalf("%+v: crontab: %q", now, got)
				}
				g := h.graph(cfg + imported("cron_job.backup"))
				if command {
					g = h.graph(cfg)
					got, err := h.target.Import(context.Background(), g, graph.Import{To: "cron_job.backup"})
					if err != nil || len(got) != 1 || !got[0].Pending {
						t.Fatalf("%+v: tend import: %+v, %v", now, got, err)
					}
				}
				if got := summary(h.apply(g)); got != "cron_job.backup:"+now.action+"(import)" {
					t.Fatalf("%+v: got %s", now, got)
				}
				if got := crontabOf(h, "tend-cron"); got != other+"# tend: "+now.name+"\n"+now.schedule+" "+now.command+"\n" {
					t.Fatalf("%+v: crontab: %q", now, got)
				}
				h.apply(h.graph(""))
				if got := crontabOf(h, "tend-cron"); got != other {
					t.Fatalf("%+v: left: %q", now, got)
				}
			}
		}

		// A schedule changed by hand, which the config ignores, before the
		// marker was deleted: an import keeps it.
		ignored := strings.TrimSuffix(src("backup", "0 0 31 2 *", "true --all"), "}") + `  lifecycle {
    ignore_changes = ["schedule"]
  }
}`
		h.apply(h.graph(ignored))
		byHand(h, setCrontab("tend-cron", other+"0 0 30 2 * true --all\n"))
		h.undecided(h.graph(ignored), "cron_job.backup")
		if got := summary(h.apply(h.graph(ignored + imported("cron_job.backup")))); got != "cron_job.backup:update(import)" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != other+"# tend: backup\n0 0 30 2 * true --all\n" {
			t.Fatalf("crontab: %q", got)
		}
		h.apply(h.graph(""))

		// A new name and schedule, with the marker in place, next to a copy
		// of the old entry that is someone else's: the copy stays.
		h.apply(h.graph(src("backup", "0 0 31 2 *", "true --all")))
		editCrontab(h, "tend-cron", "$a 0 0 31 2 * true --all")
		if got := summary(h.apply(h.graph(src("backup-2", "0 0 30 2 *", "true --all")))); got != "cron_job.backup:replace" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != other+"0 0 31 2 * true --all\n# tend: backup-2\n0 0 30 2 * true --all\n" {
			t.Fatalf("crontab: %q", got)
		}
		h.apply(h.graph(""))
		byHand(h, setCrontab("tend-cron", other))

		// A note put between the marker and the job, then a new schedule:
		// the job is under no marker then, and is not written twice either.
		h.apply(h.graph(src("backup", "0 0 31 2 *", "true --all")))
		editCrontab(h, "tend-cron", "/^# tend: backup$/a # A note.")
		cfg := src("backup", "0 0 30 2 *", "true --all")
		h.undecided(h.graph(cfg), "cron_job.backup")
		h.apply(h.graph(cfg + imported("cron_job.backup")))
		if got := crontabOf(h, "tend-cron"); got != other+"# A note.\n# tend: backup\n0 0 30 2 * true --all\n" {
			t.Fatalf("crontab: %q", got)
		}
	})
}

// TestCronJobInALoadedCrontab: an apply that updates a job, and first loads a
// crontab that has the same one without tend's marker, fails instead of adding
// a second one, and the next plan asks for an import.
func TestCronJobInALoadedCrontab(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		// cronie 1.6 and later keep a backup of what the exec replaces.
		h.fixture("true", "rm -f /root/.cache/crontab/crontab.tend-cron.bak")
		cfg := func(table, hour string) *graph.Graph {
			return h.graph(`
file "cron" {
  path    = "/etc/tend-app.cron"
  content = "` + table + `"
}
exec "load" {
  command      = "crontab -u tend-cron /etc/tend-app.cron"
  unless       = "crontab -u tend-cron -l"
  irreversible = true
  triggered_by = [file.cron]
}
cron_job "backup" {
  name       = "backup"
  command    = "/usr/local/bin/backup"
  user       = "tend-cron"
  schedule   = "0 ` + hour + ` * * *"
  depends_on = [exec.load]
}`)
		}
		h.apply(cfg(`MAILTO=root\n`, "1"))
		after := cfg(`MAILTO=root\n0 2 * * * /usr/local/bin/backup\n`, "2")
		p := h.plan(after)
		if _, err := h.target.Apply(context.Background(), after, p, nil); err == nil || !strings.Contains(err.Error(), "disappeared during apply") {
			t.Fatalf("plan %s: %v", summary(p), err)
		}
		if tab := crontabOf(h, "tend-cron"); strings.Count(tab, "/usr/local/bin/backup") != 1 {
			t.Fatalf("crontab:\n%s", tab)
		}
		h.undecided(after, "cron_job.backup")
	})
}

// TestCronJobRemovedWithoutItsMarker: a job that lost its marker by hand is
// not dropped as if it were gone: the plan fails, also when its schedule was
// changed too, until the line is back or the job is forgotten.
func TestCronJobRemovedWithoutItsMarker(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		g := h.graph(`
cron_job "backup" {
  name     = "backup"
  user     = "tend-cron"
  schedule = "0 0 31 2 *"
  command  = "true --all"
}`)
		h.apply(g)
		for _, job := range []string{"0 0 31 2 * true --all\n", "0 0 30 2 * true --all\n"} {
			byHand(h, setCrontab("tend-cron", job))
			p := h.undecided(h.graph(""), "cron_job.backup")
			if want := `without the line "# tend: backup" right above it`; !strings.Contains(p.Problems[0].Message, want) {
				t.Fatalf("problem %q, want %q", p.Problems[0].Message, want)
			}
			if got := crontabOf(h, "tend-cron"); got != job {
				t.Fatalf("crontab: %q", got)
			}
		}
		h.apply(h.graph(removed("cron_job.backup", "forget")))
		if got := crontabOf(h, "tend-cron"); got != "0 0 30 2 * true --all\n" {
			t.Fatalf("forgotten: crontab %q", got)
		}

		byHand(h, "crontab -r -u tend-cron")
		h.apply(g)
		editCrontab(h, "tend-cron", "/^# tend: backup$/d")
		h.undecided(h.graph(""), "cron_job.backup")
		editCrontab(h, "tend-cron", "1i # tend: backup")
		if got := summary(h.apply(h.graph(""))); got != "cron_job.backup:delete" {
			t.Fatalf("got %s", got)
		}
		noCrontab(t, h, "tend-cron")
	})
}

// TestCronJobIgnoredChangeSurvivesUpdates: a schedule or a command changed
// by hand that ignore_changes names stays when the config changes the other.
func TestCronJobIgnoredChangeSurvivesUpdates(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		for _, tc := range []struct{ ignored, byHand, schedule, command, want string }{
			{"schedule", "s/^0 0 31 2 /0 0 29 2 /", "0 0 31 2 *", "true --pdf", "0 0 29 2 * true --pdf"},
			{"command", "s/true$/true -v/", "0 0 30 2 *", "true", "0 0 30 2 * true -v"},
		} {
			cfg := func(schedule, command string) *graph.Graph {
				return h.graph(`
cron_job "report" {
  name     = "report"
  user     = "tend-cron"
  schedule = "` + schedule + `"
  command  = "` + command + `"
  lifecycle {
    ignore_changes = ["` + tc.ignored + `"]
  }
}`)
			}
			h.apply(cfg("0 0 31 2 *", "true"))
			editCrontab(h, "tend-cron", tc.byHand)
			if p := h.plan(cfg("0 0 31 2 *", "true")); !p.Empty() || p.HasDrift() {
				t.Fatalf("%s: got %s, drift %+v", tc.ignored, summary(p), p.Drift)
			}
			if got := summary(h.apply(cfg(tc.schedule, tc.command))); got != "cron_job.report:update" {
				t.Fatalf("%s: got %s", tc.ignored, got)
			}
			if got := crontabOf(h, "tend-cron"); got != "# tend: report\n"+tc.want+"\n" {
				t.Fatalf("%s: crontab: %q", tc.ignored, got)
			}
			h.apply(h.graph(""))
		}
	})
}

// TestCronJobFoundByItsMarker: an entry whose marker is in place already, as
// when the state was lost, is tend's own; renamed, it is the same single job
// under the new marker; removed, it goes.
func TestCronJobFoundByItsMarker(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		const job = "0 0 31 2 * /usr/local/bin/tend-x\n"
		byHand(h, setCrontab("tend-cron", "MAILTO=ops@example.com\n# tend: old\n"+job))
		cfg := func(name string) *graph.Graph {
			return h.graph(`
cron_job "j" {
  name     = "` + name + `"
  user     = "tend-cron"
  schedule = "0 0 31 2 *"
  command  = "/usr/local/bin/tend-x"
}`)
		}
		if got := summary(h.apply(cfg("old"))); got != "cron_job.j:create" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(cfg("new"))); got != "cron_job.j:replace" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != "MAILTO=ops@example.com\n# tend: new\n"+job {
			t.Fatalf("crontab after the rename:\n%s", got)
		}
		h.apply(h.graph(""))
		if got := crontabOf(h, "tend-cron"); got != "MAILTO=ops@example.com\n" {
			t.Fatalf("crontab after the removal:\n%s", got)
		}
	})
}

// TestCronJobInputs: names, commands and schedules of Ansible's and
// pyinfra's tests and bug reports are written as they are, and read back
// as written. A command may start with "=" after five fields, and after a
// nickname when quoted (unquoted, the config is refused: cron would read a
// variable).
func TestCronJobInputs(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		commands := map[string]string{
			"evil job; $(whoami)": "backup /etc; rm -rf /",
			"quoted argument":     "command_to_be 'with_a_quoted_argument'",
			"anchors":             "echo $HOME ^x$",
			"backslash":           "echo foo\\bar $HOME `date`",
			"wildcard":            "find /tmp -name '*.log' -delete",
			"cron job that contain non-ascii chars in job (これは日本語です; This is Japanese)": `echo "うどんは好きだがお化け👻は苦手である。"`,
			"percent": `printf 'a\%b'`,
			"equals":  "=tend-x",
		}
		schedules := []string{"@reboot", "@hourly", "@daily", "@midnight", "@weekly", "@monthly", "@yearly", "@annually", "* * * 1 1,2,3", "0 0 * jan-mar mon-fri"}
		var items, quoted []string
		for name, command := range commands {
			items = append(items, "    "+hclQuote(name)+" = "+hclQuote(command))
		}
		for _, s := range schedules {
			quoted = append(quoted, hclQuote(s))
		}
		cfg := func(special string) *graph.Graph {
			return h.graph(`
cron_job "command" {
  for_each = {
` + strings.Join(items, "\n") + `
  }
  name     = each.key
  user     = "tend-cron"
  schedule = "0 0 31 2 *"
  command  = each.value
}

cron_job "schedule" {
  for_each = toset([` + strings.Join(quoted, ", ") + `])
  name     = "schedule ${each.key}"
  user     = "tend-cron"
  schedule = each.key
  command  = "true"
}

cron_job "special" {
  name     = "special"
  user     = "tend-cron"
  schedule = "` + special + `"
  command  = "echo special"
}

cron_job "quoted" {
  name     = "quoted"
  user     = "tend-cron"
  schedule = "@yearly"
  command  = "'=tend-x'"
}`)
		}
		h.apply(cfg("@daily"))
		got := crontabOf(h, "tend-cron")
		entries := map[string]string{"special": "@daily echo special", "quoted": "@yearly '=tend-x'"}
		for name, command := range commands {
			entries[name] = "0 0 31 2 * " + command
		}
		for _, s := range schedules {
			entries["schedule "+s] = s + " true"
		}
		for name, line := range entries {
			if !strings.Contains(got, "# tend: "+name+"\n"+line+"\n") {
				t.Errorf("%s: no %q in\n%s", name, line, got)
			}
		}
		if n := strings.Count(got, "\n"); n != 2*len(entries) {
			t.Fatalf("%d lines:\n%s", n, got)
		}

		// A nickname to fields and back, in place.
		at := slices.Index(strings.Split(got, "\n"), "@daily echo special")
		for _, s := range []string{"0 0 31 2 *", "@daily"} {
			if got := summary(h.apply(cfg(s))); got != "cron_job.special:update" {
				t.Fatalf("got %s", got)
			}
			if line := strings.Split(crontabOf(h, "tend-cron"), "\n")[at]; line != s+" echo special" {
				t.Fatalf("line %d: %q", at, line)
			}
		}

		h.apply(h.graph(""))
		noCrontab(t, h, "tend-cron")
	})
}

func TestCronEnv(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		mailto := func(value string) string {
			return `
cron_env "mailto" {
  user  = "tend-cron"
  name  = "MAILTO"
  value = ` + hclQuote(value) + `
}`
		}

		// Created on an empty crontab.
		if got := summary(h.apply(h.graph(mailto("")))); got != "cron_env.mailto:create" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != "MAILTO=\"\"\n" {
			t.Fatalf("crontab: %q", got)
		}
		show := h.hide("crontab")
		h.unread(h.graph(mailto("")), "crontab is not installed", "cron_env.mailto")
		show()
		editCrontab(h, "tend-cron", `s/^MAILTO=""$/MAILTO=me@example.com/`)
		p := h.plan(h.graph(mailto("")))
		if len(p.Drift) != 1 || p.Drift[0].Diff[0].Attr != "value" || p.Drift[0].Diff[0].New != "me@example.com" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(h.graph(mailto("")))
		if got := crontabOf(h, "tend-cron"); got != "MAILTO=\"\"\n" {
			t.Fatalf("crontab: %q", got)
		}
		h.apply(h.graph(""))
		noCrontab(t, h, "tend-cron")

		// Adopted: the line above every entry that sets it, untouched while
		// its value is the config's; the one under an entry is someone's.
		const fixture = "MAILTO = me@example.com\ncron_tz = Europe/Amsterdam\n0 0 31 2 * true\nMAILTO=late@example.com\n"
		byHand(h, setCrontab("tend-cron", fixture))
		if got := summary(h.apply(h.graph(mailto("me@example.com")))); got != "cron_env.mailto:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != fixture {
			t.Fatalf("crontab: %q", got)
		}
		// A new value rewrites that line alone; a variable with a " in its
		// value goes on top, in single quotes.
		if got := summary(h.apply(h.graph(mailto("ops@example.com") + `
cron_env "q" {
  user  = "tend-cron"
  name  = "Q"
  value = "a\"b"
}`))); got != "cron_env.mailto:update cron_env.q:create" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != "Q='a\"b'\nMAILTO=\"ops@example.com\"\ncron_tz = Europe/Amsterdam\n0 0 31 2 * true\nMAILTO=late@example.com\n" {
			t.Fatalf("crontab: %q", got)
		}
		// Removal deletes tend's own line; the adopted one needs a decision:
		// forget leaves it, delete deletes it, and no other.
		h.undecided(h.graph(""), "cron_env.mailto")
		h.apply(h.graph(removed("cron_env.mailto", "forget")))
		const rest = "cron_tz = Europe/Amsterdam\n0 0 31 2 * true\nMAILTO=late@example.com\n"
		if got := crontabOf(h, "tend-cron"); got != "MAILTO=\"ops@example.com\"\n"+rest {
			t.Fatalf("forgotten: crontab %q", got)
		}
		if got := summary(h.apply(h.graph(mailto("ops@example.com")))); got != "cron_env.mailto:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("cron_env.mailto", "delete")))
		if got := crontabOf(h, "tend-cron"); got != rest {
			t.Fatalf("deleted: crontab %q", got)
		}

		// Another name is another variable: an adopted one that is replaced
		// is deleted or left as on_remove says, and the new one is tend's.
		renamed := func(name, onRemove string) *graph.Graph {
			return h.graph(`
cron_env "tz" {
  user  = "tend-cron"
  name  = "` + name + `"
  value = "Europe/Amsterdam"
  ` + onRemove + `
}`)
		}
		for _, on := range []string{"forget", "delete"} {
			if got := summary(h.apply(renamed("cron_tz", ""))); got != "cron_env.tz:create(adopt)" {
				t.Fatalf("got %s", got)
			}
			h.undecided(renamed("TEND_TZ", ""), "cron_env.tz")
			if got := summary(h.apply(renamed("TEND_TZ", "lifecycle {\n    on_remove = \""+on+"\"\n  }"))); got != "cron_env.tz:replace" {
				t.Fatalf("got %s", got)
			}
			left := rest
			if on == "delete" {
				left = strings.TrimPrefix(rest, "cron_tz = Europe/Amsterdam\n")
			}
			if got := crontabOf(h, "tend-cron"); got != "TEND_TZ=\"Europe/Amsterdam\"\n"+left {
				t.Fatalf("%s: crontab %q", on, got)
			}
			h.apply(renamed("TEND_TZ", ""))
			h.apply(h.graph(""))
			if got := crontabOf(h, "tend-cron"); got != left {
				t.Fatalf("%s, removed: crontab %q", on, got)
			}
		}
		byHand(h, setCrontab("tend-cron", rest))

		// The longest variable line Debian's crontab takes, 998 bytes (one
		// more is refused there, and the config's Normalize refuses it), is
		// written everywhere.
		long := strings.Repeat("a", 994)
		h.apply(h.graph(`
cron_env "long" {
  user  = "tend-cron"
  name  = "V"
  value = "` + long + `"
}`))
		if got := crontabOf(h, "tend-cron"); got != `V="`+long+"\"\n"+rest {
			t.Fatalf("crontab: %q", got)
		}
		h.apply(h.graph(""))
		if got := crontabOf(h, "tend-cron"); got != rest {
			t.Fatalf("crontab: %q", got)
		}
	})
}

// TestCronJobNoteUnderMarker: someone puts a note, or a blank line,
// between tend's marker and the job tend created. The plan shows drift on
// marked; the apply puts the marker back above the job, the note above it,
// and adds no second job; removal deletes the job and its marker, and
// keeps the note.
func TestCronJobNoteUnderMarker(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		g := h.graph(`
cron_job "j" {
  name     = "j"
  user     = "tend-cron"
  schedule = "0 0 31 2 *"
  command  = "/usr/local/bin/tend-x"
}`)
		const job = "0 0 31 2 * /usr/local/bin/tend-x\n"
		if got := summary(h.apply(g)); got != "cron_job.j:create" {
			t.Fatalf("got %s", got)
		}
		for _, between := range []string{"# nightly backup, see ticket 123", ""} {
			byHand(h, setCrontab("tend-cron", "# tend: j\n"+between+"\n"+job))
			p := h.plan(g)
			if len(p.Drift) != 1 || len(p.Drift[0].Diff) != 1 || p.Drift[0].Diff[0].Attr != "marked" {
				t.Fatalf("%q under the marker: drift %+v", between, p.Drift)
			}
			if got := summary(p); got != "cron_job.j:update" {
				t.Fatalf("%q under the marker: got %s", between, got)
			}
			h.apply(g)
			if got, want := crontabOf(h, "tend-cron"), between+"\n# tend: j\n"+job; got != want {
				t.Fatalf("%q under the marker: crontab %q, want %q", between, got, want)
			}
		}
		byHand(h, setCrontab("tend-cron", "# tend: j\n# nightly backup, see ticket 123\n"+job))
		h.apply(h.graph(""))
		if got := crontabOf(h, "tend-cron"); got != "# nightly backup, see ticket 123\n" {
			t.Fatalf("removed: crontab %q", got)
		}
	})
}

// TestCronEnvOthersLines: lines someone adds or deletes beside the one
// cron_env manages, the line above every entry that sets the variable.
func TestCronEnvOthersLines(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		mailto := func(value string) *graph.Graph {
			return h.graph(`
cron_env "m" {
  user  = "tend-cron"
  name  = "MAILTO"
  value = ` + hclQuote(value) + `
}`)
		}
		const job = "0 0 31 2 * true\n"

		// Someone adds an earlier line above the one tend created: cron
		// uses tend's, the plan is empty, and removal deletes tend's line
		// alone.
		byHand(h, setCrontab("tend-cron", job))
		if got := summary(h.apply(mailto(""))); got != "cron_env.m:create" {
			t.Fatalf("got %s", got)
		}
		byHand(h, setCrontab("tend-cron", "MAILTO=me@example.com\nMAILTO=\"\"\n"+job))
		if p := h.plan(mailto("")); !p.Empty() || p.HasDrift() {
			t.Fatalf("an earlier line: plan %s, drift %+v", summary(p), p.Drift)
		}
		h.apply(h.graph(""))
		if got := crontabOf(h, "tend-cron"); got != "MAILTO=me@example.com\n"+job {
			t.Fatalf("an earlier line, removed: crontab %q", got)
		}

		// Someone adds a line under tend's, above every entry: cron uses
		// theirs, and tend cannot tell which line is its own. The plan and
		// the removal fail, and change nothing, until one line is left.
		byHand(h, setCrontab("tend-cron", job))
		h.apply(mailto(""))
		const later = "MAILTO=\"\"\nMAILTO=me@example.com\n" + job
		byHand(h, setCrontab("tend-cron", later))
		const two = `tend-cron's crontab sets MAILTO 2 times above its first entry: delete the extra lines`
		if _, err := h.target.Plan(context.Background(), mailto("")); err == nil || !strings.Contains(err.Error(), two) {
			t.Fatalf("a line under tend's: plan: %v", err)
		}
		empty := h.graph("")
		if _, err := h.target.Apply(context.Background(), empty, h.plan(empty), nil); err == nil || !strings.Contains(err.Error(), two) {
			t.Fatalf("a line under tend's: removal: %v", err)
		}
		if got := crontabOf(h, "tend-cron"); got != later {
			t.Fatalf("a line under tend's: crontab %q", got)
		}
		editCrontab(h, "tend-cron", "/^MAILTO=me@example.com$/d")
		h.apply(empty)
		if got := crontabOf(h, "tend-cron"); got != job {
			t.Fatalf("a line under tend's, removed: crontab %q", got)
		}

		// The adopted line deleted by hand: a line under an entry is
		// someone's own and is never rewritten. A line goes on top, tend's own
		// now, so removal deletes it without a decision.
		const fixture = "MAILTO=me@example.com\n" + job + "MAILTO=late@example.com\n0 0 30 2 * true\n"
		byHand(h, setCrontab("tend-cron", fixture))
		if got := summary(h.apply(mailto("me@example.com"))); got != "cron_env.m:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		editCrontab(h, "tend-cron", "1d")
		p := h.plan(mailto("me@example.com"))
		if len(p.Drift) != 1 || !p.Drift[0].Gone {
			t.Fatalf("the adopted line deleted: drift %+v", p.Drift)
		}
		h.apply(mailto("me@example.com"))
		if got := crontabOf(h, "tend-cron"); got != "MAILTO=\"me@example.com\"\n"+job+"MAILTO=late@example.com\n0 0 30 2 * true\n" {
			t.Fatalf("the adopted line deleted: crontab %q", got)
		}
		h.apply(h.graph(""))
		if got := crontabOf(h, "tend-cron"); got != job+"MAILTO=late@example.com\n0 0 30 2 * true\n" {
			t.Fatalf("the adopted line deleted, removed: crontab %q", got)
		}
	})
}

// TestCronJobNeedsCron: without crontab, the plan creates the job and the
// apply fails, leaving nothing; with the package in depends_on, one apply
// installs it and writes the job.
func TestCronJobNeedsCron(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.absent(cronPackage(h))
		cronUser(h)
		const job = `
cron_job "backup" {
  name       = "backup"
  user       = "tend-cron"
  schedule   = "0 0 31 2 *"
  command    = "true"
  depends_on = [apt_package.cron, dnf_package.cronie]
}`
		alone := h.graph(strings.Replace(job, "  depends_on = [apt_package.cron, dnf_package.cronie]\n", "", 1))
		p := h.plan(alone)
		if got := summary(p); got != "cron_job.backup:create" {
			t.Fatalf("got %s", got)
		}
		_, err := h.target.Apply(context.Background(), alone, p, nil)
		if want := `crontab is not installed: install it first, with apt_package "cron" (Debian family) or dnf_package "cronie" (RHEL family) in depends_on`; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v", err)
		}
		if h.exists(cronSpoolOf(h, "tend-cron")) {
			t.Fatal("a crontab was written")
		}

		// The package in depends_on: one apply.
		pkg := "apt_package.cron"
		if h.family == "rhel" {
			pkg = "dnf_package.cronie"
		}
		if got := summary(h.apply(h.graph(cronPackages + job))); got != pkg+":create cron_job.backup:create" {
			t.Fatalf("got %s", got)
		}
		if got := crontabOf(h, "tend-cron"); got != "# tend: backup\n0 0 31 2 * true\n" {
			t.Fatalf("crontab: %q", got)
		}

		// Without crontab, the plan does not know that the job is gone.
		show := h.hide("crontab")
		h.unread(h.graph(cronPackages+job), "crontab is not installed", "cron_job.backup")
		show()

		// crontab removed by hand, the spool file left: removing the job
		// needs crontab back. Debian 13's apt puts cronie in cron's place,
		// so this runs on the RHEL family.
		if h.family == "rhel" {
			h.absent(cronPackage(h))
			g := h.graph("")
			_, err := h.target.Apply(context.Background(), g, h.plan(g), nil)
			if want := `crontab is needed to remove cron_job "tend-cron: backup": remove it before the cron or cronie package (depends_on), or forget it with a removed block (on_remove = "forget")`; err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v", err)
			}
			installCron(h)
		}
		h.apply(h.graph(""))
		if h.exists(cronSpoolOf(h, "tend-cron")) {
			t.Fatal("the crontab is left")
		}
		if h.family == "rhel" && h.root("rpm -q cronie").Run() == nil {
			t.Fatal("cronie, which tend installed, is left")
		}
	})
}

// TestCronJobRemovedOnceCronIsBack: with cron removed by hand, dropping a
// cron_job waits for the same apply to install cron again, also when the
// config has the resource whose trigger listed the job before cron, and when
// a directory the job depends on is forgotten with it.
func TestCronJobRemovedOnceCronIsBack(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		cronUser(h)
		pkg := "apt_package.cron"
		if h.family == "rhel" {
			pkg = "dnf_package.cronie"
		}
		first := h.apply(h.graph(cronPackages + `
cron_job "backup" {
  name       = "backup"
  user       = "tend-cron"
  schedule   = "0 0 31 2 *"
  command    = "true"
  depends_on = [apt_package.cron, dnf_package.cronie]
}`))
		h.absent(cronPackage(h))
		if !h.exists(cronSpoolOf(h, "tend-cron")) {
			t.Fatal("the crontab went with the package")
		}
		if got := summary(h.apply(h.graph(cronPackages))); got != pkg+":create cron_job.backup:delete" {
			t.Fatalf("got %s", got)
		}
		noCrontab(t, h, "tend-cron")

		h.fixture("true", "rm -rf /opt/tend-cron-log /opt/tend-cron-dir")
		log := func(triggers string) string {
			return `
exec "log" {
  command      = "echo ran >> /opt/tend-cron-log"
  creates      = "/opt/tend-cron-log"
  irreversible = true
  triggered_by = [` + triggers + `]
}
` + cronPackages
		}
		h.apply(h.graph(log("cron_job.backup") + `
directory "d" {
  path = "/opt/tend-cron-dir"
}

cron_job "backup" {
  name       = "backup"
  user       = "tend-cron"
  schedule   = "0 0 31 2 *"
  command    = "true"
  depends_on = [apt_package.cron, dnf_package.cronie, directory.d]
}`))
		h.absent(cronPackage(h))
		if got := summary(h.apply(h.graph(log("") + removed("directory.d", "forget")))); got != pkg+":create cron_job.backup:delete directory.d:forget exec.log:trigger" {
			t.Fatalf("got %s", got)
		}
		noCrontab(t, h, "tend-cron")
		if got := h.sh("cat /opt/tend-cron-log; ls -d /opt/tend-cron-dir"); got != "ran\nran\n/opt/tend-cron-dir\n" {
			t.Fatalf("got %q", got)
		}
		h.apply(h.graph(forgetAdopted(first)))
	})
}

// TestCronJobForgottenWithoutCrontab: with crontab gone, a cron_job cannot be
// removed, but it can be forgotten, by a removed block or by its own
// on_remove, though the apply that sets that fails without crontab, there or
// at the removal of another job. On the RHEL family: Debian 13's apt puts
// cronie in cron's place.
func TestCronJobForgottenWithoutCrontab(t *testing.T) {
	onHosts(t, rhelHosts, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		job := func(onRemove string) *graph.Graph {
			return h.graph(`
cron_job "backup" {
  name     = "backup"
  user     = "tend-cron"
  schedule = "0 0 31 2 *"
  command  = "true"
  lifecycle {
    on_remove = "` + onRemove + `"
  }
}`)
		}
		h.apply(job("delete"))
		h.absent("cronie")
		failedApply(t, h, h.graph(""))
		if got := summary(h.plan(h.graph(removed("cron_job.backup", "forget")))); got != "cron_job.backup:forget" {
			t.Fatalf("got %s", got)
		}
		failedApply(t, h, job("forget"))
		if got := summary(h.apply(h.graph(""))); got != "cron_job.backup:forget" {
			t.Fatalf("got %s", got)
		}
		h.install("cronie")
		if got := crontabOf(h, "tend-cron"); got != "# tend: backup\n0 0 31 2 * true\n" {
			t.Fatalf("crontab: %q", got)
		}

		h.apply(h.graph(`
cron_job "backup" {
  name     = "backup"
  user     = "tend-cron"
  schedule = "0 0 31 2 *"
  command  = "true"
}

cron_job "other" {
  name       = "other"
  user       = "tend-cron"
  schedule   = "0 0 31 2 *"
  command    = "false"
  depends_on = [cron_job.backup]
}`))
		h.absent("cronie")
		failedApply(t, h, h.graph(removed("cron_job.backup", "forget")))
		if got := summary(h.plan(h.graph(""))); got != "cron_job.other:delete cron_job.backup:forget" {
			t.Fatalf("got %s", got)
		}
		h.apply(h.graph(removed("cron_job.other", "forget")))
	})
}

// TestCronJobDeniedUser: a user /etc/cron.allow leaves out reads as
// absent; the apply fails, writing nothing, until the same apply lists
// the user first. Debian's crontab applies cron.allow to root's -u too.
func TestCronJobDeniedUser(t *testing.T) {
	onHosts(t, debianHosts, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		h.fixture("test ! -e /etc/cron.allow && echo root > /etc/cron.allow", "rm -f /etc/cron.allow")
		const job = `
cron_job "backup" {
  name     = "backup"
  user     = "tend-cron"
  schedule = "0 0 31 2 *"
  command  = "true"
`
		g := h.graph(job + "}")
		p := h.plan(g)
		if got := summary(p); got != "cron_job.backup:create" {
			t.Fatalf("got %s", got)
		}
		_, err := h.target.Apply(context.Background(), g, p, nil)
		if want := "tend-cron may not use crontab: list it in /etc/cron.allow, or remove it from /etc/cron.deny"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v", err)
		}
		if h.exists(cronSpoolOf(h, "tend-cron")) {
			t.Fatal("a crontab was written")
		}

		g = h.graph(`
file_line "allow" {
  path = "/etc/cron.allow"
  line = "tend-cron"
}` + job + `  depends_on = [file_line.allow]
}`)
		if got := summary(h.apply(g)); got != "file_line.allow:create cron_job.backup:create" {
			t.Fatalf("got %s", got)
		}
		// Left out again by hand: its job is there, which only this user's
		// crontab could tell.
		h.sh("sed -i /tend-cron/d /etc/cron.allow")
		h.unread(g, "tend-cron may not use crontab", "cron_job.backup")
		h.apply(g)
		if got := crontabOf(h, "tend-cron"); got != "# tend: backup\n0 0 31 2 * true\n" {
			t.Fatalf("crontab: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(cronSpoolOf(h, "tend-cron")) {
			t.Fatal("the crontab is left")
		}
		if got := h.sh("cat /etc/cron.allow"); got != "root\n" {
			t.Fatalf("cron.allow: %q", got)
		}
	})
}

// TestCronJobBesideALineCrontabRefuses: crontab installs a crontab whole, so
// a wrong line that someone wrote into the spool file fails the apply with
// crontab's message, and the crontab stays as it is.
func TestCronJobBesideALineCrontabRefuses(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		cronUser(h)
		byHand(h, setCrontab("tend-cron", "0 0 31 2 * true\n"))
		// Without O_CREAT, which protected_regular refuses root in Debian's
		// sticky spool directory.
		h.sh("echo '61 0 31 2 * bad' | dd of=" + cronSpoolOf(h, "tend-cron") + " oflag=append conv=notrunc,nocreat status=none")
		before := crontabOf(h, "tend-cron")
		if !strings.HasSuffix(before, "\n61 0 31 2 * bad\n") {
			t.Fatalf("fixture: %q", before)
		}
		g := h.graph(`
cron_job "j" {
  name     = "j"
  user     = "tend-cron"
  schedule = "0 0 30 2 *"
  command  = "true"
}`)
		if _, err := h.target.Apply(context.Background(), g, h.plan(g), nil); err == nil || !strings.Contains(err.Error(), "bad minute") {
			t.Fatalf("err = %v", err)
		}
		if got := crontabOf(h, "tend-cron"); got != before {
			t.Fatalf("crontab: %q, was %q", got, before)
		}
		editCrontab(h, "tend-cron", "/bad$/d")
		if got := summary(h.apply(g)); got != "cron_job.j:create" {
			t.Fatalf("without the line: %s", got)
		}
	})
}

// TestCronJobOfAUserCreatedInTheSameApply: the user's crontab reads as
// absent until the user exists, so one apply creates the user, then the
// job and the variable.
func TestCronJobOfAUserCreatedInTheSameApply(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		installCron(h)
		g := h.graph(`
user "app" {
  name = "tend-cron-app"
}

cron_env "mailto" {
  user  = user.app.name
  name  = "MAILTO"
  value = ""
}

cron_job "backup" {
  name     = "backup"
  user     = user.app.name
  schedule = "0 0 31 2 *"
  command  = "true"
}`)
		p := h.plan(g)
		for _, c := range p.Changes {
			if c.Action != engine.Create || c.Adopt {
				t.Errorf("%s: %s, want a new create", c.Address, c.Action)
			}
		}
		if len(p.Changes) != 3 {
			t.Fatalf("got %s", summary(p))
		}
		h.apply(g)
		if got := crontabOf(h, "tend-cron-app"); got != "MAILTO=\"\"\n# tend: backup\n0 0 31 2 * true\n" {
			t.Fatalf("crontab: %q", got)
		}

		// The user deleted by hand, with the crontab: the plan says that it
		// is the user who is missing, and the apply makes all three again.
		byHand(h, "crontab -r -u tend-cron-app && userdel -r tend-cron-app")
		h.unread(g, "user tend-cron-app does not exist", "cron_env.mailto", "cron_job.backup")
		h.apply(g)
		if got := crontabOf(h, "tend-cron-app"); got != "MAILTO=\"\"\n# tend: backup\n0 0 31 2 * true\n" {
			t.Fatalf("crontab after the user is back: %q", got)
		}
		h.apply(h.graph(""))
		if h.exists(cronSpoolOf(h, "tend-cron-app")) {
			t.Fatal("the crontab is left")
		}
		if h.root("getent passwd tend-cron-app").Run() == nil {
			t.Fatal("the user is left")
		}
	})
}
