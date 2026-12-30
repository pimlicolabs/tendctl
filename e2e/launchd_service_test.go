package e2e

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/pimlicolabs/tendctl/pkg/engine"
	"github.com/pimlicolabs/tendctl/pkg/graph"
)

// daemons is the directory of the system's jobs.
const daemons = "/Library/LaunchDaemons/"

// jobPlist is the plist of a job that launchd keeps up, or does what else its
// keys say. The program sleeps for the given time, by which a test knows it.
func jobPlist(label, sleep, keys string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>` + label + `</string>
  <key>ProgramArguments</key><array><string>/bin/sleep</string><string>` + sleep + `</string></array>
  ` + keys + `
</dict>
</plist>
`
}

const keepAlive = "<key>KeepAlive</key><true/>"

// job is the resource launchd_service.j, with the plist when it has one, and
// more arguments. Without a plist it is to run, unless these say otherwise.
func job(label, plist, more string) string {
	if plist != "" {
		plist = "  plist = <<EOT\n" + plist + "EOT\n"
	} else if !strings.Contains(more, "running = ") {
		plist = "  running = true\n"
	}
	return "launchd_service \"j\" {\n  name = \"" + label + "\"\n" + plist + more + "\n}\n"
}

// launchdJob is what launchd has of a job: "unloaded", "waiting" for one that
// is loaded and has no process, or the process's ID, user and command.
func (h *host) launchdJob(target string) string {
	h.t.Helper()
	return strings.Join(strings.Fields(h.sh(`out=$(launchctl print `+target+` 2>/dev/null) || { echo unloaded; exit; }
pid=$(echo "$out" | awk '$1 == "pid" { print $3; exit }')
if [ -n "$pid" ]; then ps -o pid=,user=,command= -p $pid; else echo waiting; fi`)), " ")
}

// process checks that a job's process is of the user and sleeps for the given
// time, and returns its ID.
func (h *host) process(target, user, sleep string) string {
	h.t.Helper()
	got := h.launchdJob(target)
	pid, runs, _ := strings.Cut(got, " ")
	if runs != user+" /bin/sleep "+sleep {
		h.t.Fatalf("%s: %q, want %s's sleep %s", target, got, user, sleep)
	}
	return pid
}

// started waits until the job's process is the sleep that its shell becomes.
func (h *host) started(target, sleep string) {
	h.t.Helper()
	h.sh("for i in 1 2 3 4 5 6 7 8 9 10; do pid=$(launchctl print " + target + " | awk '$1 == \"pid\" { print $3; exit }'); [ \"$(ps -o command= -p $pid)\" = '/bin/sleep " + sleep + "' ] && exit; sleep 0.2; done; exit 1")
}

// jobFixture is a job made by hand: a plist in the directory of the system's
// jobs, which launchd has loaded.
func (h *host) jobFixture(label, plist string) {
	h.t.Helper()
	file := daemons + label + ".plist"
	h.fixture("printf %s "+quote(plist)+" > "+file+" && launchctl bootstrap system "+file,
		"launchctl bootout --wait system/"+label+" 2>/dev/null; rm -f "+file)
}

// drifted are the attributes that changed outside tend.
func drifted(p *engine.Plan) string {
	var attrs []string
	for _, c := range p.Drift {
		for _, d := range c.Diff {
			attrs = append(attrs, d.Attr)
		}
	}
	return strings.Join(attrs, " ")
}

// TestLaunchdServiceLifecycle takes a daemon, and an agent of the user who is
// logged in, through their lives.
func TestLaunchdServiceLifecycle(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		f, err := h.target.Facts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		uid := strings.TrimSpace(h.sh("id -u " + f.User))
		for _, k := range []struct {
			label, user, args, file, owner, domain, settings string
		}{
			{"dev.tend.e2e.launchd.run", "root", "", daemons, "root wheel", "system", "system"},
			{"dev.tend.e2e.launchd.agent", f.User, "  user = host.user\n", f.Home + "/Library/LaunchAgents/", f.User + " " + f.Group, "gui/" + uid, "user/" + uid},
		} {
			target, file := k.domain+"/"+k.label, k.file+k.label+".plist"
			disabled := func() bool {
				return strings.Contains(h.sh("launchctl print-disabled "+k.settings), `"`+k.label+`" => disabled`)
			}
			cfg := func(sleep, more string) *graph.Graph {
				return h.graph(job(k.label, jobPlist(k.label, sleep, keepAlive), k.args+more))
			}
			if got := summary(h.apply(cfg("86001", ""))); got != "launchd_service.j:create" {
				t.Fatalf("%s: %s", target, got)
			}
			first := h.process(target, k.user, "86001")
			if got := h.sh("stat -c '%a %U %G' " + file); got != "644 "+k.owner+"\n" {
				t.Fatalf("%s: %q", file, got)
			}

			// A new plist is loaded, which starts another process.
			if got := summary(h.apply(cfg("86002", ""))); got != "launchd_service.j:update" {
				t.Fatalf("%s: %s", target, got)
			}
			second := h.process(target, k.user, "86002")
			if second == first {
				t.Fatalf("%s: not loaded again", target)
			}

			// What someone changes by hand is drift, which the next apply repairs.
			g := cfg("86002", "")
			for _, by := range []struct{ hand, attrs, plan string }{
				{"printf %s " + quote(jobPlist(k.label, "86003", keepAlive)) + " > " + file, "plist_sha256", "update"},
				{"launchctl bootout --wait " + target, "running", "update"},
				{"launchctl disable " + k.settings + "/" + k.label, "enabled", "update"},
				{"launchctl disable " + k.settings + "/" + k.label + "; launchctl bootout --wait " + target + "; rm " + file, "", "create"},
				{"chmod 666 " + file, "problems", "update"},
			} {
				h.sh(by.hand)
				p := h.plan(g)
				if got := drifted(p); got != by.attrs || summary(p) != "launchd_service.j:"+by.plan {
					t.Fatalf("%s: %s: drift of %q, plan %s", target, by.hand, got, summary(p))
				}
				h.apply(g)
				h.process(target, k.user, "86002")
				if got := h.sh("stat -c %a " + file + "; cat " + file); got != "644\n"+jobPlist(k.label, "86002", keepAlive) || disabled() {
					t.Fatalf("%s: after %s: disabled %v, plist %s", target, by.hand, disabled(), got)
				}
			}

			// To run now, but not from the next boot or login on. Its process stays.
			pid := h.process(target, k.user, "86002")
			h.apply(cfg("86002", "  enabled = false"))
			if !disabled() || h.process(target, k.user, "86002") != pid {
				t.Fatalf("%s: disabled %v, %s", target, disabled(), h.launchdJob(target))
			}
			// Not at all.
			h.apply(cfg("86002", "  enabled = false\n  running = false"))
			if got := h.launchdJob(target); got != "unloaded" || !disabled() {
				t.Fatalf("%s: %s, disabled %v", target, got, disabled())
			}
			// Again, with another plist.
			h.apply(cfg("86004", ""))
			h.process(target, k.user, "86004")

			if got := summary(h.apply(h.graph(""))); got != "launchd_service.j:delete" {
				t.Fatalf("%s: %s", target, got)
			}
			if got := h.launchdJob(target); got != "unloaded" || h.exists(file) || disabled() {
				t.Fatalf("%s: left %s, disabled %v", target, got, disabled())
			}
		}
	})
}

// TestLaunchdServiceWaits: a job that waits for its time is as it is to be, and
// so is one whose program ran and ended. One that does not stay up is not.
func TestLaunchdServiceWaits(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		const label = "dev.tend.e2e.launchd.waits"
		h.apply(h.graph(job(label, jobPlist(label, "86011", "<key>StartCalendarInterval</key><dict><key>Month</key><integer>2</integer><key>Day</key><integer>29</integer></dict>"), "")))
		if got := h.launchdJob("system/" + label); got != "waiting" {
			t.Fatalf("a job with a schedule: %s", got)
		}
		// apply plans again, which must find nothing to do.
		h.apply(h.graph(job(label, jobPlist(label, "0", "<key>RunAtLoad</key><true/>"), "")))
		h.sh("for i in 1 2 3 4 5 6 7 8 9 10; do launchctl print system/" + label + " | grep -q 'last exit code = 0' && exit; sleep 0.2; done; exit 1")
		h.apply(h.graph(job(label, jobPlist(label, "0", "<key>RunAtLoad</key><true/>"), "")))

		// sleep fails at once with a time that is none, and launchd tries again.
		g := h.graph(job(label, jobPlist(label, "never", keepAlive), ""))
		if _, err := h.target.Apply(t.Context(), g, h.plan(g), nil); err != nil {
			t.Fatal(err)
		}
		h.sh("for i in 1 2 3 4 5 6 7 8 9 10; do launchctl print system/" + label + " | grep -q 'last exit code = 1' && exit; sleep 0.2; done; exit 1")
		if p := h.plan(g); summary(p) != "launchd_service.j:update" || !strings.Contains(fmt.Sprintf("%+v", p.Changes), "it does not stay up: its last exit code is 1") {
			t.Fatalf("a job that does not stay up: %+v", p.Changes)
		}
	})
}

// TestLaunchdServiceAdopted: a job that was there goes on as it is when its
// plist is the config's, and is loaded again with another one.
func TestLaunchdServiceAdopted(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		const label, target, file = "dev.tend.e2e.launchd.theirs", "system/dev.tend.e2e.launchd.theirs", daemons + "dev.tend.e2e.launchd.theirs.plist"
		h.jobFixture(label, jobPlist(label, "86021", keepAlive))
		pid := h.process(target, "root", "86021")
		same := h.graph(job(label, jobPlist(label, "86021", keepAlive), ""))
		if got := summary(h.apply(same)); got != "launchd_service.j:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		if now := h.process(target, "root", "86021"); now != pid {
			t.Fatal("a job that was as the config says was loaded again")
		}

		// Its removal needs a decision, and forget leaves it.
		h.undecided(h.graph(""), "launchd_service.j")
		h.apply(h.graph(removed("launchd_service.j", "forget")))
		if now := h.process(target, "root", "86021"); now != pid || !h.exists(file) {
			t.Fatal("forgotten, the job did not stay")
		}

		// Without plist only its state is tend's: that stays, without a decision.
		if got := summary(h.apply(h.graph(job(label, "", "  running = false")))); got != "launchd_service.j:create" {
			t.Fatalf("got %s", got)
		}
		if got := h.launchdJob(target); got != "unloaded" {
			t.Fatalf("got %s", got)
		}
		if got := summary(h.apply(h.graph(""))); got != "launchd_service.j:delete" || h.launchdJob(target) != "unloaded" || !h.exists(file) {
			t.Fatalf("%s: left %s, plist %v", got, h.launchdJob(target), h.exists(file))
		}

		if got := summary(h.apply(h.graph(job(label, jobPlist(label, "86022", keepAlive), "")))); got != "launchd_service.j:create(adopt)" {
			t.Fatalf("got %s", got)
		}
		h.process(target, "root", "86022")
		h.apply(h.graph(removed("launchd_service.j", "delete")))
		if got := h.launchdJob(target); got != "unloaded" || h.exists(file) {
			t.Fatalf("left %s, plist %v", got, h.exists(file))
		}

		// No plist has the label.
		h.fails(h.graph(job(label, "", "")), "no plist in launchd's directories has the label "+label)
	})
}

// TestLaunchdServicePlistDropped: tend's own plist stays when plist is taken out
// of the config, and goes with the resource. One that was there before stays.
func TestLaunchdServicePlistDropped(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		const label, target, file = "dev.tend.e2e.launchd.dropped", "system/dev.tend.e2e.launchd.dropped", daemons + "dev.tend.e2e.launchd.dropped.plist"
		with, without := h.graph(job(label, jobPlist(label, "86031", keepAlive), "")), h.graph(job(label, "", ""))
		h.apply(with)
		pid := h.process(target, "root", "86031")
		h.apply(without)
		if h.process(target, "root", "86031") != pid || !h.exists(file) {
			t.Fatal("the job did not stay as it was")
		}
		h.apply(h.graph(""))
		if got := h.launchdJob(target); got != "unloaded" || h.exists(file) {
			t.Fatalf("left %s, plist %v", got, h.exists(file))
		}

		// The plan says so, prevent_destroy refuses it, and with plist back it is
		// tend's own.
		h.apply(with)
		h.apply(h.graph(job(label, "", "  lifecycle {\n    prevent_destroy = true\n  }")))
		h.refused(h.graph(""), "launchd_service.j: removed from config, but it has prevent_destroy")
		h.apply(without)
		if got := summary(h.apply(h.graph(job(label, jobPlist(label, "86033", keepAlive), "")))); got != "launchd_service.j:update" {
			t.Fatalf("plist is back: got %s", got)
		}
		h.process(target, "root", "86033")
		h.apply(without)
		if p := h.apply(h.graph("")); stays(t, p, "launchd_service.j") || h.exists(file) {
			t.Fatalf("removed: %+v, plist %v", p.Changes, h.exists(file))
		}

		h.jobFixture(label, jobPlist(label, "86032", keepAlive))
		h.apply(with)
		h.apply(without)
		if p := h.apply(h.graph("")); !stays(t, p, "launchd_service.j") {
			t.Fatalf("a plist that was there before: %+v", p.Changes)
		}
		h.process(target, "root", "86031")
		if !h.exists(file) {
			t.Fatal("a plist that was there before was deleted")
		}
	})
}

// TestLaunchdServicePlistToAFile: a plist that goes from the job to a file resource
// stays tend's own, also when someone unloaded or disabled the job, which changes
// nothing about the file: removing it needs no decision. One that someone changed is
// adopted.
func TestLaunchdServicePlistToAFile(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		const label, target, path = "dev.tend.e2e.launchd.outlined", "system/dev.tend.e2e.launchd.outlined", daemons + "dev.tend.e2e.launchd.outlined.plist"
		const clean = "launchctl bootout --wait " + target + " 2>/dev/null; launchctl enable " + target + "; rm -f " + path
		h.fixture("true", clean)
		plist := jobPlist(label, "86036", keepAlive)
		file := "file \"plist\" {\n  path = \"" + path + "\"\n  content = <<EOT\n" + plist + "EOT\n}\n"
		for _, by := range []string{"true", "launchctl bootout --wait " + target, "launchctl disable " + target} {
			for after, left := range map[string]string{
				file + job(label, "", ""): "file.plist:delete launchd_service.j:delete",
				file:                      "file.plist:delete",
			} {
				h.apply(h.graph(job(label, plist, "")))
				h.sh(by)
				if got := summary(h.apply(h.graph(after))); !strings.Contains(got, "file.plist:create") || strings.Contains(got, "adopt") {
					t.Errorf("%s: got %s", by, got)
				}
				p := h.plan(h.graph(""))
				if got := attrSorted(summary(p)); got != left || len(p.Problems) > 0 {
					t.Errorf("%s: removed: got %s, problems %+v", by, got, p.Problems)
					h.apply(h.graph(removed("file.plist", "delete")))
				} else {
					h.apply(h.graph(""))
				}
				if h.exists(path) {
					t.Errorf("%s: plist left behind", by)
				}
				h.sh(clean)
			}
		}

		h.apply(h.graph(job(label, plist, "")))
		h.sh("launchctl bootout --wait " + target + "; sed -i s/86036/86037/ " + path)
		if got := summary(h.apply(h.graph(file + job(label, "", "")))); !strings.Contains(got, "file.plist:create(adopt)") {
			t.Fatalf("changed by hand: got %s", got)
		}
		h.undecided(h.graph(""), "file.plist")
		h.apply(h.graph(removed("file.plist", "delete")))
		if h.exists(path) {
			t.Fatal("changed by hand: plist left behind")
		}
	})
}

// TestLaunchdServicePlistFromAFile: a plist that goes from a file resource to
// plist is tend's own, also when an apply fails in between: removing the job then
// needs no decision. Nor does removing the file, when the old config comes back.
func TestLaunchdServicePlistFromAFile(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		const label, target, path = "dev.tend.e2e.launchd.between", "system/dev.tend.e2e.launchd.between", daemons + "dev.tend.e2e.launchd.between.plist"
		dir := h.scratch("between")
		h.fixture("true", "launchctl bootout --wait "+target+" 2>/dev/null; rm -f "+path)
		before := h.graph("file \"plist\" {\n  path = \"" + path + "\"\n  content = <<EOT\n" + jobPlist(label, "86071", keepAlive) + "EOT\n}\n" +
			job(label, "", "  depends_on = [file.plist]"))
		for _, sleep := range []string{"86071", "86072"} {
			after := h.graph(`
exec "prepare" {
  command      = "test -e ` + dir + `/ready"
  unless       = "test -e ` + dir + `/ready"
  irreversible = true
}
` + job(label, jobPlist(label, sleep, keepAlive), "  depends_on = [exec.prepare]"))
			h.sh("rm -f " + dir + "/ready")
			h.apply(before)
			for range 2 {
				h.fails(after, "exec.prepare")
			}
			h.process(target, "root", "86071")
			h.sh("touch " + dir + "/ready")
			if got := summary(h.apply(after)); strings.Contains(got, "adopt") {
				t.Fatalf("got %s", got)
			}
			h.process(target, "root", sleep)
			h.apply(h.graph("")) // no decision
			if got := h.launchdJob(target); got != "unloaded" || h.exists(path) {
				t.Fatalf("left %s, plist %v", got, h.exists(path))
			}

			// Back to the old config after the failure, when the job had made the
			// plist before the file resource did.
			h.sh("rm -f " + dir + "/ready")
			h.apply(h.graph(job(label, jobPlist(label, "86071", keepAlive), "")))
			h.apply(before)
			h.fails(after, "exec.prepare")
			if got := summary(h.apply(before)); got != "" {
				t.Fatalf("the old config: %s", got)
			}
			h.apply(h.graph("")) // no decision
		}
	})
}

// TestLaunchdServiceTakenBack: a plist that launchd does not load, or whose
// program it cannot start, leaves what was there.
func TestLaunchdServiceTakenBack(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		const label, target, file = "dev.tend.e2e.launchd.back", "system/dev.tend.e2e.launchd.back", daemons + "dev.tend.e2e.launchd.back.plist"
		works := jobPlist(label, "86041", keepAlive)
		// launchd loads no job for the desktop into the system.
		refused := jobPlist(label, "86042", keepAlive+"<key>LimitLoadToSessionType</key><string>Aqua</string>")
		missing := strings.Replace(works, "/bin/sleep", "/opt/tend-e2e/none", 1)
		for _, k := range []struct{ plist, err string }{
			{refused, "launchd does not load " + file},
			{missing, `"/opt/tend-e2e/none" did not start, or ended with 78: EX_CONFIG`},
		} {
			h.fails(h.graph(job(label, k.plist, "")), k.err)
			if got := h.launchdJob(target); got != "unloaded" || h.exists(file) {
				t.Fatalf("%s: left %s, plist %v", k.err, got, h.exists(file))
			}
		}
		h.apply(h.graph(job(label, works, "")))
		for _, k := range []struct{ plist, err string }{
			{refused, "launchd does not load " + file},
			{missing, `"/opt/tend-e2e/none" did not start, or ended with 78: EX_CONFIG`},
		} {
			h.fails(h.graph(job(label, k.plist, "")), k.err)
			h.process(target, "root", "86041")
			if p := h.plan(h.graph(job(label, works, ""))); !p.Empty() || p.HasDrift() {
				t.Fatalf("%s: not as it was: %+v", k.err, p)
			}
		}
	})
}

// TestLaunchdServiceRestarted: a job is loaded again when a file it uses
// changes, and once when its plist changes in the same apply.
func TestLaunchdServiceRestarted(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		const label, target = "dev.tend.e2e.launchd.restarted", "system/dev.tend.e2e.launchd.restarted"
		dir := h.scratch("launchd")
		cfg := func(content, sleep, more string) *graph.Graph {
			return h.graph(`
file "conf" {
  path    = "` + dir + `/conf"
  content = "` + content + `"
}
` + job(label, jobPlist(label, sleep, keepAlive), "  restarted_by = file.conf\n"+more))
		}
		h.apply(cfg("one", "86051", ""))
		first := h.process(target, "root", "86051")
		if got := summary(h.apply(cfg("two", "86051", ""))); got != "file.conf:update launchd_service.j:trigger" {
			t.Fatalf("got %s", got)
		}
		second := h.process(target, "root", "86051")
		if second == first {
			t.Fatal("not loaded again")
		}
		// Loaded once with a new plist, by the update and not by the trigger too:
		// the job writes a line at each start. launchd's own count starts again
		// with every load.
		counted := func(conf string) *graph.Graph {
			start := "echo >> " + dir + "/starts; exec /bin/sleep 86052"
			return h.graph(`
file "conf" {
  path    = "` + dir + `/conf"
  content = "` + conf + `"
}
` + job(label, strings.Replace(jobPlist(label, "-c</string><string>"+start, keepAlive), "/bin/sleep", "/bin/sh", 1), "  restarted_by = file.conf\n"))
		}
		h.apply(counted("three"))
		h.started(target, "86052")
		if n := strings.TrimSpace(h.sh("grep -c '' " + dir + "/starts")); n != "1" {
			t.Fatalf("a new plist started the job %s times", n)
		}
		h.apply(counted("four"))
		h.started(target, "86052")
		if n := strings.TrimSpace(h.sh("grep -c '' " + dir + "/starts")); n != "2" {
			t.Fatalf("the trigger had the job started %s times, want 2", n)
		}
		// One that is not to run stays unloaded.
		h.apply(cfg("three", "86052", "  running = false"))
		h.apply(cfg("four", "86052", "  running = false"))
		if got := h.launchdJob(target); got != "unloaded" {
			t.Fatalf("a job that is not to run: %s", got)
		}
	})
}

// TestLaunchdServiceNotLoggedIn: the agent of a user who is not logged in is
// written for their next login, which is no drift.
func TestLaunchdServiceNotLoggedIn(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		const user, label = "tend-launchd", "dev.tend.e2e.launchd.agent"
		agent := func(sleep, more string) *graph.Graph {
			return h.graph(job(label, jobPlist(label, sleep, keepAlive), "  user = \""+user+"\"\n"+more))
		}
		h.fails(agent("86061", ""), "user "+user+" does not exist")
		h.user(user)
		file := h.home(user) + "/Library/LaunchAgents/" + label + ".plist"
		uid := strings.TrimSpace(h.sh("id -u " + user))
		g := agent("86061", "")
		_, logs, err := h.tryApply(g)
		if err != nil || !slices.Contains(logs, "launchd_service.j: "+user+" is not logged in: launchd loads "+label+" at their next login") {
			t.Fatalf("logged %q, %v", logs, err)
		}
		if p := h.plan(g); !p.Empty() || p.HasDrift() {
			t.Fatalf("not converged: %+v", p)
		}
		if got := h.sh("stat -c '%a %U %G' " + file + "; cat " + file); got != "644 "+user+" staff\n"+jobPlist(label, "86061", keepAlive) {
			t.Fatalf("plist: %q", got)
		}
		h.apply(agent("86062", "  enabled = false"))
		if got := h.sh("grep -c 86062 " + file + "; launchctl print-disabled user/" + uid); !strings.HasPrefix(got, "1\n") || !strings.Contains(got, `"`+label+`" => disabled`) {
			t.Fatalf("disabled: %q", got)
		}
		// Enabled by hand: drift.
		h.sh("launchctl enable user/" + uid + "/" + label)
		g = agent("86062", "  enabled = false")
		if p := h.plan(g); drifted(p) != "enabled" {
			t.Fatalf("drift: %+v", p.Drift)
		}
		h.apply(g)
		h.apply(h.graph(""))
		if h.exists(file) || strings.Contains(h.sh("launchctl print-disabled user/"+uid), "=> disabled") {
			t.Fatal("not removed")
		}
	})
}

// TestLaunchdServiceOutdated: a job that launchd has from another plist than the
// one on disk is not as it is to be, and is loaded again.
func TestLaunchdServiceOutdated(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		const label, target, file = "dev.tend.e2e.launchd.outdated", "system/dev.tend.e2e.launchd.outdated", daemons + "dev.tend.e2e.launchd.outdated.plist"
		put := func(plist string) string { return "printf %s " + quote(plist) + " > " + file }
		load := "launchctl bootout --wait " + target + "; launchctl bootstrap system "
		repaired := func(g *graph.Graph, what, problem string) {
			t.Helper()
			if p := h.plan(g); !strings.Contains(fmt.Sprintf("%+v", p.Changes), problem) {
				t.Fatalf("%s: %+v", what, p.Changes)
			}
			h.apply(g) // plans again, which must find nothing to do
		}

		// Its file has the config's content, and nobody had launchd load that.
		want := jobPlist(label, "86071", keepAlive)
		g := h.graph(job(label, want, ""))
		h.jobFixture(label, jobPlist(label, "86072", keepAlive))
		h.sh(put(want))
		repaired(g, "adopted", "launchd has loaded it from an older or another plist")
		pid := h.process(target, "root", "86071")

		h.sh(put(jobPlist(label, "86072", keepAlive)) + "; " + load + file + "; " + put(want))
		repaired(g, "loaded in between", "launchd has loaded it from an older or another plist")
		h.process(target, "root", "86071")

		// From a file that launchd does not read by itself.
		elsewhere := h.scratch("launchd") + "/other.plist"
		h.sh("sed s/86071/86073/ " + file + " > " + elsewhere + "; " + load + elsewhere)
		h.process(target, "root", "86073")
		repaired(g, "another file", "launchd has loaded it from "+elsewhere)
		now := h.process(target, "root", "86071")

		// What a tend that was killed before it had launchd load a plist leaves.
		h.sh("xattr -w user.tend.unloaded 1 " + file)
		repaired(g, "killed", "tend was stopped while it had launchd load its plist")
		if last := h.process(target, "root", "86071"); last == now || now == pid {
			t.Fatal("not loaded again")
		}

		// What launchctl prints of any text is what the plist says.
		odd := "  lead&amp;</string><string></string><string>two\n\tlines\t </string><string>\u00e9 \"q\" \\ %s</string><string>}"
		h.apply(h.graph(job(label, strings.Replace(jobPlist(label, "-c</string><string>exec /bin/sleep 86074</string><string>"+odd, keepAlive), "/bin/sleep", "/bin/sh", 1), "")))
		h.started(target, "86074")
	})
}

// TestLaunchdServiceSameLabel: a plist of another name with the job's label is
// for someone to delete. tend changes nothing beside it, and says that it stays.
func TestLaunchdServiceSameLabel(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		const label, target, file = "dev.tend.e2e.launchd.label", "system/dev.tend.e2e.launchd.label", daemons + "dev.tend.e2e.launchd.label.plist"
		const other = daemons + "dev.tend.e2e.launchd.other-name.plist"
		h.fixture("printf %s "+quote(jobPlist(label, "86081", keepAlive))+" > "+other, "rm -f "+other)
		cfg := job(label, jobPlist(label, "86082", keepAlive), "")
		if p := h.plan(h.graph(cfg)); !strings.Contains(fmt.Sprintf("%+v", p.Changes), other+" has its label too") {
			t.Fatalf("plan: %+v", p.Changes)
		}
		h.fails(h.graph(cfg), other+" has the label "+label+" too")
		if got := h.launchdJob(target); got != "unloaded" || h.exists(file) {
			t.Fatalf("left %s, plist %v", got, h.exists(file))
		}

		// As the error says.
		h.apply(h.graph("file \"other\" {\n  path   = \"" + other + "\"\n  absent = true\n}\n" +
			job(label, jobPlist(label, "86082", keepAlive), "  depends_on = [file.other]")))
		h.process(target, "root", "86082")

		// One that comes later stays when the job goes.
		h.sh("printf %s " + quote(jobPlist(label, "86081", keepAlive)) + " > " + other)
		_, logs, err := h.tryApply(h.graph(removed("launchd_service.j", "delete")))
		if err != nil || !slices.ContainsFunc(logs, func(l string) bool {
			return strings.Contains(l, other+" has the label "+label+" too, and stays")
		}) {
			t.Fatalf("logged %q, %v", logs, err)
		}
		if got := h.launchdJob(target); got != "unloaded" || h.exists(file) || !h.exists(other) {
			t.Fatalf("left %s, plist %v, other %v", got, h.exists(file), h.exists(other))
		}
	})
}

// TestLaunchdServiceNotOurs: a job without plist whose file launchd does not load,
// for its owner or mode. The plan fails and says so, and neither the file nor the job
// changes, unless a resource before it has the file right. launchd takes a user's job
// from a file of root's.
func TestLaunchdServiceNotOurs(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		f, err := h.target.Facts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		const label, target, file = "dev.tend.e2e.launchd.not-ours", "system/dev.tend.e2e.launchd.not-ours", daemons + "dev.tend.e2e.launchd.not-ours.plist"
		// sleep fails at once with a time that is none, and launchd tries again.
		h.jobFixture(label, jobPlist(label, "never", keepAlive))
		crashed := "for i in 1 2 3 4 5 6 7 8 9 10; do launchctl print " + target + " | grep -q 'last exit code = 1' && exit; sleep 0.2; done; exit 1"
		g := h.graph(job(label, "", ""))
		for _, k := range []struct{ hand, stat, err string }{
			{"chown " + f.User + " " + file, "644 " + f.User, f.User + " owns its plist, so launchd does not load it"},
			{"chmod 666 " + file, "666 root", "others can write its plist, so launchd does not load it"},
		} {
			h.sh(crashed)
			h.sh(k.hand)
			for _, loaded := range []bool{true, false} {
				if !loaded {
					h.sh("launchctl bootout --wait " + target)
					if out := h.sh("launchctl bootstrap system " + file + " 2>&1 || true"); !strings.Contains(out, "Input/output error") {
						t.Fatalf("%s: launchd loads it: %s", k.hand, out)
					}
				}
				h.fails(g, file+": "+k.err)
				if _, err := h.target.Plan(t.Context(), g); err == nil || !strings.Contains(err.Error(), k.err) {
					t.Fatalf("%s, loaded %v: planned: %v", k.hand, loaded, err)
				}
				if got := h.sh("stat -c '%a %U' " + file); got != k.stat+"\n" {
					t.Fatalf("%s, loaded %v: the file has %s", k.hand, loaded, got)
				}
				if got := h.launchdJob(target); (got != "unloaded") != loaded {
					t.Fatalf("%s: loaded %v, now %s", k.hand, loaded, got)
				}
			}
			h.sh("chown root " + file + "; chmod 644 " + file + "; launchctl bootstrap system " + file)
		}
		h.sh("launchctl bootout --wait " + target + "; chown " + f.User + " " + file)
		h.apply(h.graph("file \"plist\" {\n  path = \"" + file + "\"\n  content = <<EOT\n" + jobPlist(label, "86111", keepAlive) + "EOT\n}\n" +
			job(label, "", "  depends_on = [file.plist]")))
		h.process(target, "root", "86111")

		const agent = "dev.tend.e2e.launchd.agent-of-root"
		dir, domain := f.Home+"/Library/LaunchAgents", "gui/"+strings.TrimSpace(h.sh("id -u "+f.User))
		h.fixture("test -d "+dir+" || install -d -o "+f.User+" "+dir+"; printf %s "+quote(jobPlist(agent, "86112", keepAlive))+" > "+dir+"/"+agent+".plist",
			"launchctl bootout --wait "+domain+"/"+agent+" 2>/dev/null; rm -f "+dir+"/"+agent+".plist")
		h.apply(h.graph(job(agent, "", "  user = host.user\n") + removed("file.plist", "forget")))
		h.process(domain+"/"+agent, f.User, "86112")
		if got := h.sh("stat -c %U " + dir + "/" + agent + ".plist"); got != "root\n" {
			t.Fatalf("root's file is now %s", got)
		}
	})
}

// TestLaunchdServiceHardLink: tend neither shows nor changes a file that a user
// cannot read and has a hard link to where their plist is.
func TestLaunchdServiceHardLink(t *testing.T) {
	onHosts(t, macHosts, func(t *testing.T, h *host) {
		f, err := h.target.Facts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		const label = "dev.tend.e2e.launchd.agent"
		file, secret := f.Home+"/Library/LaunchAgents/"+label+".plist", h.scratch("launchd")+"/secret"
		g := h.graph(job(label, jobPlist(label, "86101", keepAlive), "  user = host.user\n"))
		h.apply(g)
		h.sh("echo root-only > " + secret + "; chmod 600 " + secret + "; ln -f " + secret + " " + file)
		if _, err := h.target.Plan(t.Context(), g); err == nil || !strings.Contains(err.Error(), file+" has 2 hard links") || strings.Contains(err.Error(), "root-only") {
			t.Fatalf("planned: %v", err)
		}
		if got := h.sh("stat -c '%a %U' " + secret); got != "600 root\n" {
			t.Fatalf("the file has %s", got)
		}
		h.sh("rm " + file)
		h.apply(g)
	})
}
