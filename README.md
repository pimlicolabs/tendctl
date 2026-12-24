# tendctl (`tend`): declarative host configuration in HCL

> [!WARNING]
> tend is alpha software. The config language, state format and CLI can
> change in any release, with no migration path: try it on hosts you can
> rebuild before you rely on it. It is provided as is, with no warranty, no
> security guarantees and no bug bounty. See [SECURITY.md](SECURITY.md).

Declarative, stateful configuration for Linux hosts. Like Terraform, tend
keeps state: a resource removed from the config is removed from the host.
Unlike Terraform, it manages what is inside a host — files, packages,
services — and runs on the host itself.

Hosts: Ubuntu 22.04 and later, Debian 13, Fedora 44 and later, CentOS Stream
9 and 10, AlmaLinux and Rocky Linux 8 to 10.

```sh
tend plan  -c config/ --host dev@my-server     # what would change, and what was changed by hand
tend apply -c config/ --host dev@my-server     # plan, ask, apply
tend apply -f fleet.hcl                        # the same for every host of a file, asking once
```

## Configs

A config is one or more directories of `*.hcl` files. `-c` can be repeated to
layer directories (a shared base, then per-person files) into one graph.

```hcl
variable "domain" {}

file "caddyfile" {
  path    = "/etc/caddy/Caddyfile"
  content = templatefile("Caddyfile.tmpl", { domain = var.domain })
}

systemd_service "caddy" {
  name         = "caddy"
  triggered_by = [file.caddyfile]   # restart when the Caddyfile changes
}

exec "bun" {
  command      = "curl -fsSL https://bun.sh/install | bash"
  creates      = "~/.bun/bin/bun"
  user         = host.user
  irreversible = true
}

directory "data" {
  path = "/srv/data"
  lifecycle {
    on_remove = "forget"   # leave it on the host when it leaves the config
  }
}
```

- Expressions can use `var.<name>`, `local.<name>`, `host.<fact>` (`tend facts`
  lists them, including network interfaces), `<type>.<name>.<attribute>` and
  `module.<name>.<output>`; a reference also orders the two resources.
  `host.os.family` is `"debian"` or `"rhel"` (Fedora, RHEL and its rebuilds),
  for `when` on resources that only one family has. `host.selinux` is
  `"enforcing"`, `"permissive"` or `"disabled"`, for
  `when = host.selinux != "disabled"` on resources that need SELinux.
- A number written for a string attribute is its text (`content = 42` is
  `"42"`). A number written otherwise than it reads, such as `3.10` (the
  number 3.1), `0644` or `1.0`, is an error wherever it is, in a local, a
  variable's default or a template too, since only the number would be
  kept: quote it for text, as in `version = "3.10"`, or write the number
  as it reads.
- `variable` blocks take values from `--var name=value` or the environment
  (`TEND_VAR_<name>`); one without a default is required. With a `type`, such
  as `list(string)`, a value that does not fit is an error, and lists and maps
  are given as JSON. `locals` blocks name shared values.
- A `module "caddy" { source = "./modules/caddy" }` block calls another config
  directory, a module. Its other attributes set the module's variables, and the
  caller sees only the module's `output` blocks: values, or resources to list in
  `depends_on`, `triggered_by` and `triggers`. `for_each`, `when`, `depends_on`
  and `triggers` work on a call as on a resource. A module cannot use `env`, and
  reads files only from its own directory. `examples/modules` is one to try.
- Meta-arguments on every resource: `when` (include it only if true),
  `for_each` (a map or a set of strings; `each.key`, `each.value`; instances
  are `type.name["key"]`), `depends_on`, `triggered_by` (react to a change
  of these resources, such as by restarting), `triggers` (the same from the
  other side: have these resources react), and a `lifecycle` block with
  `prevent_destroy`, `on_remove` (`"delete"` or `"forget"`) and
  `ignore_changes`. The three lists may name a resource, or an instance,
  whose `when` is false: it adds nothing, so a resource can depend on the
  package of each family, as in
  `depends_on = [apt_package.ufw, dnf_package.firewalld]`. A reference from
  an attribute to a disabled resource is an error.
- An `import` block (`to`, and `id` for a `cron_job`) takes over something
  already on the host as if tend had created it. A `removed` block (`from`,
  `on_remove`) says what happens to an adopted resource, or to a whole module,
  that left the config.
- Functions read files next to the config (`file`, `templatefile`, `fileset`)
  and work on strings and collections. Configs cannot define functions.
- Resource types cover files, packages, language packages, users and access,
  git, services, system settings, the firewall and SELinux.
- A `provider "docker" {}` block adds the types of a provider, a separate
  program. tend has two, for Docker and PostgreSQL. Releases do not include them
  yet: `scripts/build-provider docker ./tend-docker` builds one, and
  `--provider docker=./tend-docker` says where it is.

The [documentation](site/docs/src/content/docs), served at `/docs/` on the
site, has guides and a reference of every resource type, meta-argument, host
fact, function and command. `tend schema` prints the resource types as JSON.

## Fleets

A fleet file lists hosts and groups, with the config directories and the values
that each of them gets:

```hcl
group "all" {                      # every host is in it
  config = ["./base"]
}

group "web" {
  config = ["./web"]
  vars   = { domain = "example.com" }
}

host "web-1" {
  ssh    = "deploy@203.0.113.11"
  groups = ["web"]
}
```

`tend plan -f fleet.hcl` plans the hosts side by side and shows the plans
together; `tend apply` asks once, then applies them. `--on web,db-1` picks groups
and hosts, `--parallel` says how many at a time (10), and after a host has failed
no other is started unless `--keep-going` is given. A host's values win over its
groups', and these over those of `all`; two groups that disagree are an error.
A host that leaves a group loses what the group's config created there.

Configs that are run this way can read `fleet.hosts`, `fleet.groups.<group>` and
`fleet.host`: names, groups and values, but no facts of other hosts. `tend hosts`
shows what each host gets, and from which line. `facts`, `validate`, `test`,
`import` and `fmt` take `-f` too, and `plan -f --json` saves the plans of all hosts
for `apply -f --plan`. Hosts have no order, and nothing about a fleet is stored:
the state of each host stays on it.

## How it works

The controller (your machine, CI, or the portal) evaluates the config into a
JSON graph, using facts it first collects from the host. It copies its own
binary to the host and runs it there as an agent, as root (via `sudo`, with
the password in `TEND_SUDO_PASSWORD` when one is needed). The agent locks the
host, reads the state in `/var/lib/tend`, refreshes every resource, plans, and
applies, saving state after every resource. It stops when the controller is
cancelled (Ctrl-C) or gone: it interrupts the command it is at, starts nothing
more and releases the lock. Every command it runs, an
`exec`'s included, gets systemd's default `PATH`
(`/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`), the C
locale (`LC_ALL=C`, without `LANGUAGE`) and umask 022, whatever the ssh
session and sudo pass on, so tools print the same English messages on every
host, and what they install for every user, such as a language package's
commands, is readable by every user under a hardened umask too. Commands
run as a user, root included (an `exec`'s, a `git_repo`'s, the language
packages' tools), get a clean environment: exactly `HOME`, `USER`,
`LOGNAME`, that `PATH` and `LC_ALL=C`, plus the resource's own variables,
and start in the user's home (`/` when it is missing). Nothing else of the
ssh session or sudo reaches them, such as `SUDO_USER` or `XDG_*`.

State records whether tend **created** each resource or **adopted** one that
was already there, which it recognizes by a stable identity such as a path or
a name. It keeps no copy of what it changes. Removing a created resource
deletes it. Removing an adopted one fails the plan until `on_remove`, in its
`lifecycle` or in a `removed` block, says `"delete"` or `"forget"`. Removing a
setting, such as a time zone or a kernel parameter, leaves its value and needs
no decision. A `cron_job` has no such identity: when a matching entry is
there, the plan fails until an `import` says it is the same job. Resources
removed together go in reverse order: each before those it depends on, and a
path before the directory that holds it, the old path of a resource that moves
out of it included, also when that directory gives way to a symlink; and a path
under a symlink before that leads elsewhere. One that depends on what was
deleted or changed by hand, such as the package with the tool that removes it,
goes once the same apply has put that back. Renaming a resource in the config,
or giving its identity (such as its path) to another resource of the same type,
moves its record without touching the host. A file that tend made and that
a resource of another type writes from then on, such as a unit file that moves
into a service's `unit_file`, stays tend's own if no one changed it since: it
counts as created, not as adopted.

Changes made by hand to managed resources are shown as "changed outside tend"
and overwritten by the next apply, except attributes listed in
`ignore_changes`.

Plans show a unified diff for every file they change. Set `sensitive = true`
on files, lines and blocks that hold secrets: every change to such a file,
whichever resource makes it, shows as sensitive, with no content, also in the
plan that turns `sensitive` off, and errors leave out what `validate` printed.
A user's `password_hash` shows only as its SHA-256; the state, which root alone
can read, keeps it. `tend plan --json` does not list the variables, but its diffs
show what other files will hold, so store it as you store the values that the
config gets. `tend apply --plan plan.json` applies exactly that plan, with the
same config and inputs: if the host would now be changed differently, it changes
nothing and exits 4.

Exit codes: 0 success, 1 error, 2 changes (`plan --detailed-exitcode`), 3 the
host could not be reached, or the connection broke (retrying may help), 4 the
plan changed (`apply --plan`), 130 cancelled with Ctrl-C. With a fleet file, 3 and
4 mean that every host that failed did so for that reason, and other failures are
1. Output is plain lines, with no colour or progress bars.

When tend takes over a host another tool set up, everything it finds is
adopted. An `import` block, or `tend import <address> [id]`, takes over what
that tool created as owned, so removing it deletes it, as on a host tend set
up itself.

## Layout

```
pkg/graph      the desired-state graph: the contract between configs and the engine
pkg/state      state file, lock, ownership records
pkg/resource   the contract resource types implement
pkg/resources  built-in resource types
pkg/engine     plan and apply on the host it runs on
pkg/config     HCL loader: directories of *.hcl -> graph
pkg/fleet      fleet files, and plans and applies over their hosts
pkg/facts      host facts
pkg/target     local, SSH and Docker targets; the remote side of a run
pkg/agent      the host side of a remote run (`tend agent`)
pkg/provider   the contract of providers, programs that add resource types
providers      tend's own: docker (images, containers, Compose projects...) and postgres
cmd/tend       the tend binary
internal/cli   the CLI: flags and rendering only
internal/docs  generates the documentation's reference pages from the code
site/          the website: a landing page, and the documentation in site/docs
e2e/           end-to-end tests on containers and droplets of every distribution
scripts/       sandbox droplets for testing, and building providers
```

The SDK is the product: everything the CLI does is a call into `pkg/`.

## Building

```sh
CGO_ENABLED=0 go build -o bin/tend ./cmd/tend
```

The project is published as `tendctl`; the command is `tend`. Packages also
install a `tendctl` link to the same binary, for hosts where another `tend`
is already installed.

Build static (`CGO_ENABLED=0`): the same binary is copied to hosts as the
agent. To manage a host of another architecture, build for it and pass
`--agent-binary linux/arm64=./tend-arm64`.

## Testing

```sh
go test ./...                          # unit tests
go run ./scripts/e2e affected          # the e2e tests that your change needs
tend test -c examples/basic            # a config: apply in a container, then require an empty plan
go run ./scripts/e2e -run '^TestFile'  # some e2e tests, on every image
go run ./scripts/e2e                   # all of them: about 30 minutes and $3
```

`scripts/e2e` runs the e2e tests on machines that it makes at DigitalOcean, as
many as the work needs, and removes: droplets, and containers on builders. It
needs [doctl](https://docs.digitalocean.com/reference/doctl/), signed in, and
prints the time and the cost before it starts; `-n` stops there. A few tests
take 3 to 5 minutes. `-on containers` and `-on droplets` run only a part,
`-on debian:13,fedora-45` the containers of one image and the droplets of
another.

A test that fails runs again on a fresh host. Each failure then has a name:

| Name | Means |
|---|---|
| `NEW` | It failed twice, and not in the last full run before your change: look at your change first |
| `KNOWN` | It failed twice, and in that run too. Its reason then is printed as well: yours may be another |
| `FLAKY` | It passed the second time |
| `FAILED` | Nobody knows whose it is: that run has no result of it there, or there was no such run, or this one has no second result, because it stopped or the machines went away |

Any of them makes the run red, except that a full run only lists flaky tests. A
full run is also red for a test that no host ran, and lists the tests that
skipped themselves and did not in the last one. The output of each test is in
`~/.cache/tend-e2e/runs`.

The results of every full run are kept in `~/.cache/tend-e2e/full`. The last one
before your change is the newest that had the files of a commit of `origin/main`,
from the one where your branch left it on back: what main got since is not in your
files. So the full run of a branch counts once the branch is squashed into main as
it was. For a change that is stacked on another branch, give that: `-base tend/x`.

A run leaves two builders for the next one, at $0.50 an hour each. `go run
./scripts/e2e reap` deletes the builders that no run has used for half an hour,
and what killed runs left. Install `scripts/e2e/tend-e2e-reap.timer`, which runs
it every 15 minutes: without it the builders stay.

`affected` asks `go run ./e2e/pick` for the tests that a change needs, everything
since the tree left `-base`: those of the resource types that the changed
functions serve, or, for the engine and for what more than eight types share, a
core set with a lifecycle test of every type.

It finds the tests that go with a change, not every surprise: the whole suite
still runs once for a batch of changes, and before a release. Each full run
prints which new failures the picker would have missed, in the last five. More
than one there means that its rule has to change.

A test says with `onHosts` where it can run: on one family only, on a real host,
since containers do not run systemd, load kernel modules or mount filesystems,
or in a container with Docker, as the Docker provider's do. To work on a test,
run it in containers on your own machine, as many at once as it has CPUs, or on a
droplet that you keep:

```sh
TEND_E2E=1 TEND_E2E_IMAGES=debian:13 go test -count=1 -run '^TestFileLifecycle$' ./e2e/
go run ./scripts/e2e up tend-dev-1 rockylinux-9  # prints how to run tests on it
go run ./scripts/e2e down tend-dev-1
```

Lint: `gofmt -l . && go vet ./...`.

## Documentation

```sh
go generate ./internal/docs            # rewrite the reference pages after changing the code
cd site/docs && npm ci && npm run dev  # preview at http://localhost:4321/docs/
```

The unit tests fail when a reference page is out of date, something has no
description or example, or a config in the documentation does not load.

## Releases

Run the e2e tests on the commit first, with `go run ./scripts/e2e`: nothing runs
them for you. Then push a tag such as `v0.1.0`. GitHub runs the lint, the unit
tests and the website's build, and publishes static binaries, `tend-linux-amd64`
and `tend-linux-arm64`, with `SHA256SUMS`, as a GitHub release.

## License

MIT: see [LICENSE](LICENSE).
