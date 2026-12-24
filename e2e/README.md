# End-to-end tests

They run tend on real hosts of every supported distribution and check what it did there.
`go test ./...` leaves them out. Code that touches no host is better tested by a unit
test; what each resource type needs here is in [CONTRIBUTING.md](../CONTRIBUTING.md#tests).

## Write one

Beside the other tests of its type, such as in `cron_job_test.go`.
`go test ./e2e/pick` says when something about its name or its hosts is wrong.

```go
func TestFileOfOneLine(t *testing.T) {
	onHosts(t, anyHost, func(t *testing.T, h *host) {
		h.fixture("mkdir /srv/tend-line", "rm -r /srv/tend-line") // made by hand, and its undo
		g := h.graph(`
file "f" {
  path    = "/srv/tend-line/f"
  content = "one\n"
}`)
		// apply fails the test unless the plan after it is empty.
		if got := summary(h.apply(g)); got != "file.f:create" {
			t.Fatalf("plan: %s", got)
		}
		if got := h.sh("cat /srv/tend-line/f"); got != "one\n" { // a command as root
			t.Fatalf("content: %q", got)
		}
		h.apply(h.graph("")) // without the resource: tend deletes it
		if h.exists("/srv/tend-line/f") {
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

A container is new for each test. A droplet is not: tests run on it one after the other,
in any order, and before a release those of the first two rows do too. So in every test:

- What you make by hand goes through `h.fixture` with an undo, a login user through
  `h.user`. What tend created is removed after the test by itself. What it adopted is only
  forgotten: the undo of the fixture deletes it, or puts a setting's value back. The undos
  come after that, so what one deletes may be gone with tend's directory: use `rm -f`.
- Use names and paths of your own, with `tend` in them. Do not count on what another
  test left, or on a package being there: `h.install` installs it, and it stays.
  A test that needs a host without a package removes it with `h.absent`.
- Each test is a process of its own, and has 25 minutes.

## Run them

`scripts/e2e` makes machines at DigitalOcean, as many as the work needs, and removes them.
It needs [doctl](https://docs.digitalocean.com/reference/doctl/), signed in.

| `go run ./scripts/e2e ...` | When | Takes |
|---|---|---|
| `-run '^TestFileOfOneLine$'` | you work on a test | 1 to 5 min, cents |
| `affected` | a change is ready: the tests that it needs | 1 to 12 min, $0.02 to $1 |
| nothing more | once for a batch of changes, on its last commit | 20 min, $2.50 |
| `-on all` | before a release: all 14 distributions | 40 min, $5 |

- **On a branch that is stacked on another, add `-base tend/x` to each of these.** The
  change is what the tree has since it left the base, `origin/main` by default, and a
  failure is compared with the last full run from before that.
- `-n` only prints how many tests and machines, the time and the cost. `-max 8` keeps to 8
  machines.
- `-on debian:13,fedora-45` picks a container (`:`) and a droplet (`-`); `-on containers`
  and `-on droplets` all of a kind. Every distribution has both, as listed at the top of
  `scripts/e2e/main.go`: `centos-stream-10` and `quay.io/centos/centos:stream10`. A name
  that is not there is tried as it is.
- `-on all` runs the container tests in containers of all 14, everything on droplets of the
  seven, and on droplets of the others what a container cannot run, or only in part.
- `affected` runs the tests of the types that the changed functions serve; for the engine,
  and what more than eight types share, a core set. It does not find every surprise, which
  is why the full run stays.

To go step by step, use containers of your own Docker, or a droplet that you keep:

```sh
TEND_E2E=1 TEND_E2E_IMAGES=debian:13 go test -count=1 -run '^TestFileOfOneLine$' ./e2e/
go run ./scripts/e2e up tend-dev-1 rockylinux-9  # prints how to run tests on it
go run ./scripts/e2e down tend-dev-1
```

## Read the result

It ends with a line for each failure, then the counts, and exit code 1 when it is red. A job
is one test on one image. One that fails runs again on a fresh host, and is named after both
tries and the last full run before your change:

| Name | Means | Do |
|---|---|---|
| `NEW` | failed twice, and not in that run | look at your change first |
| `KNOWN` | failed twice, and in that run too | compare the two reasons: yours may be another |
| `FLAKY` | passed the second time | read the log; only a normal full run is green with it |
| `FAILED` | nobody knows whose it is: no such run (is `-base` missing?) or result, or no second try | read the log |
| `NOWHERE` | no host ran the test; a full run is red | its `onHosts`, or a skip |
| `SKIPPED` | skipped itself, and did not in that run | see that it is meant to |

The line under it names the test's log, in `~/.cache/tend-e2e/runs`. Full runs are kept in
`~/.cache/tend-e2e/full`; one is before your change when a commit of the base, no later than
where your branch left it, has the same files. So a branch's run counts for main once it is
squashed into main as it was. A full run also prints the new failures that `affected` would have
missed in the last five: more than one means that the rule in `e2e/pick` has to change.

A run leaves up to two builders, which run the containers, for the next one, at $0.50 an hour
each. Install the timer that deletes them after half an hour without a run, and what killed runs
left: the four commands are at the top of `scripts/e2e/tend-e2e-reap.service`. Without it, do
so with `go run ./scripts/e2e reap`.
