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
// more arguments.
func job(label, plist, more string) string {
	if plist != "" {
		plist = "  plist = <<EOT\n" + plist + "EOT\n"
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

		h.jobFixture(label, jobPlist(label, "86032", keepAlive))
		h.apply(with)
		h.apply(without)
		h.apply(h.graph(""))
		h.process(target, "root", "86031")
		if !h.exists(file) {
			t.Fatal("a plist that was there before was deleted")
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
		// launchd counts a job's starts from when it was loaded.
		h.apply(cfg("three", "86052", ""))
		if h.process(target, "root", "86052") == second || !strings.Contains(h.sh("launchctl print "+target), "\n\truns = 1\n") {
			t.Fatal("not loaded once with a new plist")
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
