# End-to-end tests

They run tend on real hosts of every supported distribution, and on a Mac, and check what it
did there.
`go test ./...` leaves them out. Code that touches no host is better tested by a unit
test; what each resource type needs here is in [CONTRIBUTING.md](../CONTRIBUTING.md#tests).

## Write one

Beside the other tests of its type, such as in `cron_job_test.go`.
`go test ./e2e/pick` says when something about its name or its hosts is wrong.

```go
func TestFileOfOneLine(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		dir := h.scratch("line") // an empty directory, which is removed after the test
		g := h.graph(`
file "f" {
  path    = "` + dir + `/f"
  content = "one\n"
}`)
		// apply fails the test unless the plan after it is empty.
		if got := summary(h.apply(g)); got != "file.f:create" {
			t.Fatalf("plan: %s", got)
		}
		if got := h.sh("cat " + dir + "/f"); got != "one\n" { // a command as root
			t.Fatalf("content: %q", got)
		}
		h.apply(h.graph("")) // without the resource: tend deletes it
		if h.exists(dir + "/f") {
			t.Fatal("not deleted")
		}
	})
}
```

The other helpers are in [e2e_test.go](e2e_test.go), above `TestFileLifecycle`. The
second argument of `onHosts` says where the test runs:

| | For | Runs in or on |
|---|---|---|
| `anyHost`, `debianHosts`, `rhelHosts` | most tests; those of one family | containers of seven distributions |
| `dropletToo`, `rhelDropletToo` | a test with a part that containers leave out: SELinux's labels, a service under systemd | the same, and a droplet of Debian 13 and of AlmaLinux 10 (`rhelDropletToo`: only of the second) |
| `droplets`, `hosts{family: "rhel", droplet: true}` | what no container does: systemd, the kernel, mounts, `h.reboot` | droplets of those, Ubuntu 26.04 and CentOS Stream 10 |
| `dockerHosts` | the Docker provider | the seven containers, with Docker in them |
| `macHosts` | what only macOS has | [the Mac](#the-mac) |
| `anyHost.andMac()`, and so for each of the others | a type that works on both | the same Linux hosts, and the Mac |

A container is new for each test. A droplet is not: tests run on it one after the other,
in any order, and before a release those of the first two rows do too. So in every test:

- What you make by hand goes through `h.fixture` with an undo, a login user through
  `h.user`, a directory to work in through `h.scratch`. What tend created is removed after
  the test by itself. What it adopted is only forgotten: the undo of the fixture deletes it,
  or puts a setting's value back. The undos come after that, so what one deletes may be gone
  with tend's directory: use `rm -f`.
- Use names and paths of your own, with `tend` in them. Do not count on what another
  test left, or on a package being there: `h.install` installs it, and it stays.
  A test that needs a host without a package removes it with `h.absent`.
- Each test is a process of its own, and has 25 minutes. `h.graph` uses the host facts
  from the start of the test or the last `h.reboot`. Call `h.readFacts()` after changing
  a fact that the next config needs, such as the hostname.
- Fixture commands share an SSH connection for one test on a droplet and one run per
  Mac. Tests that change firewall rules set `h.freshSSH = true` to check that each new
  connection still gets in. Each test makes its own connections through tend.

## The Mac

Set `TEND_E2E_MAC` to an SSH destination whose user has passwordless `sudo`. With several
Macs, separate them with commas. Each test runs once on the first Mac free to take it.
All the Macs must be set up for the same tests. Without the variable the runner says how
many Mac tests it leaves out.

```sh
TEND_E2E_MAC=mini,vm1,vm2 go run ./scripts/e2e -on mac
```

A VM works too. Give each its own hardware UUID, SSH host keys, and writable disk.
Log the SSH user in to the desktop for tests of LaunchAgents. Enable Remote Login with
full disk access for the tests that remove users. Install the Command Line Tools and
Homebrew with `fish go node pipx pnpm python rust uv`. The test that uninstalls `uv`
needs it listed in `/opt/tend-e2e/brew-installed-by-tests` as described below.

One test runs per Mac at a time. On the machine running the tests it locks
`~/.cache/tend-e2e/mac-<hardware UUID>.lock`, so other runs wait even through another
SSH alias. Use the same controller for all runs on those Macs. A test leaves the Mac as it
was, also when it fails. The tests' tend is built with a state directory of its own there,
`h.stateDir()`, so what people apply with theirs is in `/var/lib/tend` and no test touches it. When
a test is killed, the next one first removes what it left. Only tend's binary stays, in the user's
`~/.cache/tend`. If one Mac stops answering, the others take the work. If none answers for
several minutes during a run, the remaining Mac tests fail and Linux continues.

To make a test run on both, give it `anyHost.andMac()` and look for what a Mac does not have:

| On Linux | For both |
|---|---|
| `/srv/tend-x`, `/opt/x`: the root directory of a Mac is sealed | `h.scratch("x")`: `/srv/tend-x`, and `/opt/tend-e2e/x` on the Mac |
| `/var/lib/tend` | `h.stateDir()` |
| `/etc/tend-x` | works: use it when the test is about such a path, with a fixture that removes it |
| `/home/deploy`, `/root` | `h.home("deploy")`, `h.home("root")` |
| `useradd`, `h.user("deploy")` | `h.user("tend-deploy")`: on the Mac the name must start with `tend-` |
| `su -s`, `runuser` | `h.as("tend-deploy", "id")` |
| `h.routes()["ssh"]`, a user whose `sudo` asks for a password | `h.adminRoute("tend-sudo")`, on the Mac alone |
| the group `root`, or one of the user's own name | `h.group("root")` is `wheel` on the Mac, `h.group("tend-deploy")` is `staff` |
| the users `mail` and `bin` | `_lp` and `_www`, users and groups; `daemon` is on both |
| `setfacl`, `getfacl` | `h.allow(path, inherit)` lets daemon in, `h.acl(path)` shows it |
| `h.installGit()`, `h.install("ca-certificates")` | the same: the Mac has them |
| `stat -c '%a %U'`, `sed -i`, `find dir -printf '%P %m'` | the same: `h.sh` understands them on the Mac, stat with `%a %U %G %u %g %s %h %n %i %Y %Z`, find with one directory, `-printf` last and `%p %P %y %m %u %g %U %G %l %s %C@`. The commands of an exec do not have them |
| `h.install("npm")` | `h.macTool("npm", "node")`: fails the test until a person has installed the formula there. `h.as` finds Homebrew's programs after the system's, `h.sh`, as root, does not |
| `h.absent("uv")` | `h.unbrew("uv")` uninstalls a formula, and installs it again after the test: only one that `/opt/tend-e2e/brew-installed-by-tests` names, a line each, which a person writes there. Without it the test is skipped |
| a program for every user, in `/usr/local/bin` | not there: `mainScope(h)` of `language_test.go` is every user on Linux, and `tend-tester` on the Mac |
| `getent`, `/proc`, `systemctl`, `chattr`, `setfattr` | no: ask `if h.mac` and check it another way, or leave the test on Linux |

`/bin/sh` is an old bash there and the other tools are BSD's: no `mv -T`, `date -d`,
`touch -d '1 day ago'` or `cp --option`. Paths in `/etc`, `/tmp` and `/var` go through a link to
`/private`, and what is made in a directory gets its group. `ssh -W` through the Mac's sshd works to
`127.0.0.1`, not to a name.

Run what a test installed for a user as that user (`h.as`, `s.run`): Python run as root leaves
caches among their files, which the user cannot remove.

`h.sh`, `h.login` and undos refuse to remove, move or `chmod` a path on the Mac without `tend` in
it, one in a variable or with a slash at its end, and a relative one unless `cd` and `&&` stand
before it, or the line `cd <directory> || exit`, with which `h.as` starts in the user's home. They
also refuse to change or delete a user that is not `tend-...`. That catches slips, not everything:
nothing in a test may touch the login user, the network, `sudo` or, but for `h.unbrew`, what Homebrew has
installed.
A test of Homebrew starts with `brewSetup` ([brew_test.go](brew_test.go)): it makes a tap of
small packages, `b.brew` runs brew on those alone, and the test fails when anything else of
Homebrew's changed.
One that purges declares all that was there with `b.others`, and applies only through `b.careful`,
which first fails when the plan names a package that is not the test's.
`h.reboot`, `h.daemon` and `h.absent`, and `h.install` of anything else, are for Linux.

```sh
# A direct go test takes one destination.
export TEND_E2E_MAC=my-mac
go run ./scripts/e2e -on mac -run '^TestFileOfOneLine$'  # on the Mac alone: needs no doctl
TEND_E2E=1 TEND_E2E_IMAGES=none go test -count=1 -v -run '^TestFileOfOneLine$' ./e2e/
```

Tailscale's own SSH server works too, but macOS does not let it delete users: the tests with
`h.user` are skipped through it.

## Run them

`scripts/e2e` makes machines at DigitalOcean, as many as the work needs, and removes them.
It needs [doctl](https://docs.digitalocean.com/reference/doctl/), signed in. With `TEND_E2E_MAC`
set, each of these runs the macOS tests too, one at a time per Mac. The times below are
for Linux alone. The macOS tests take just over an hour on one Mac.

| `go run ./scripts/e2e ...` | When | Takes |
|---|---|---|
| `-run '^TestFileOfOneLine$'` | you work on a test | 1 to 5 min, cents |
| `affected` | a change is ready: the tests that it needs | 1 to 12 min, $0.02 to $1 |
| nothing more | once for a batch of changes, on its last commit | 20 min, $2.50 |
| `-on all` | before a release: all 14 distributions | 40 to 50 min, $5; longer when others hold many of the account's droplets |

- **On a branch that is stacked on another, add `-base tend/x` to each of these.** The
  change is what the tree has since it left the base, `origin/main` by default, and a
  failure is compared with the last full run from before that.
- `-n` only prints how many tests and machines, the time and the cost. `-max 8` keeps to 8
  machines, counting each Mac as one. The runner starts one machine per pool when it
  can, then uses available Macs before renting more Linux machines. When Linux and the
  Macs can start together, the estimate shows how long each needs. Keep the Macs free
  for a release. The total wait for locks can overlap across Macs.
- `-on debian:13,fedora-45` picks a container (`:`) and a droplet (`-`); `-on containers`
  and `-on droplets` all of a kind. Every distribution has both, as listed at the top of
  `scripts/e2e/main.go`: `centos-stream-10` and `quay.io/centos/centos:stream10`. A name
  that is not there is tried as it is. `-on mac` uses only the configured Macs.
- `-on all` runs the container tests in containers of all 14, everything on droplets of the
  seven, and on droplets of the others what a container cannot run, or only in part.
- `affected` runs the tests of the types that the changed functions serve; for the engine,
  and what more than eight types share, a core set. It does not find every surprise, which
  is why the full run stays. For code that only macOS builds it picks tests for the Mac alone.

To go step by step, use containers of your own Docker, or a droplet that you keep:

```sh
TEND_E2E=1 TEND_E2E_IMAGES=debian:13 go test -count=1 -run '^TestFileOfOneLine$' ./e2e/
go run ./scripts/e2e up tend-dev-1 rockylinux-9  # prints how to run tests on it
go run ./scripts/e2e down tend-dev-1
```

## Read the result

It ends with a line for each failure, then the counts, and exit code 1 when it is red. A job
is one test on one image. One that fails runs again on a fresh host, or on the Mac, and is named after both
tries and the last full run before your change:

| Name | Means | Do |
|---|---|---|
| `NEW` | failed twice, and not in that run | look at your change first |
| `KNOWN` | failed twice, and in that run too | compare the two reasons: yours may be another |
| `FLAKY` | passed the second time | read the log; only a normal full run is green with it |
| `FAILED` | nobody knows whose it is: no such run (is `-base` missing?) or result, or no second try | read the log |
| `NOWHERE` | no host ran the test; a full run is red | its `onHosts`, or a skip |
| `SKIPPED` | skipped itself, and did not in that run | see that it is meant to |

The line under it names the test's log, in `~/.cache/tend-e2e/runs`. Under `FLAKY` the runner
also prints a command to repeat just that test on the same image. A focused run leaves the
release result unchanged.

Full runs are kept in `~/.cache/tend-e2e/full`. A run is before your change when a commit of
the base, no later than where your branch left it, has the same files. So a branch's run
counts for main once it is squashed into main as it was. A full run also prints the new failures
that `affected` would have missed in the last five runs. More than one means that the rule in
`e2e/pick` has to change.

A run leaves up to two builders, which run the containers, for the next one, at $0.50 an hour
each. Install the timer that deletes them after half an hour without a run, and what killed runs
left: the four commands are at the top of `scripts/e2e/tend-e2e-reap.service`. Without it, do
so with `go run ./scripts/e2e reap`.
