# tend · Declarative configuration management for Linux and macOS

[tend](https://tendctl.dev/) manages files, packages, users and services
locally or over SSH. Describe the host in HCL, then run `tend plan` to see
what changed by hand and what `tend apply` would do. Each host keeps its
own state. The agent exits after each run.

If tend created a file and you remove its HCL block, the next plan shows
a deletion by default. If the file was already there, you decide whether
to delete it or leave it on the host.

[Quickstart](https://tendctl.dev/docs/quickstart/) ·
[Documentation](https://tendctl.dev/docs/) ·
[Example fleets](https://github.com/pimlicolabs/tend-examples) ·
[Benchmarks against Ansible and pyinfra](https://tendctl.dev/benchmarks/) ·
[Releases](https://github.com/pimlicolabs/tendctl/releases)

> [!WARNING]
> tend is alpha software. The config language, state format and CLI can
> change in any release, with no migration path: try it on hosts you can
> rebuild before you rely on it. It is provided as is, with no warranty, no
> security guarantees and no bug bounty. See [SECURITY.md](SECURITY.md).

## Install

Install the `tend` CLI from this repository (`tendctl`) on your machine.
It copies a binary to remote hosts over SSH.

The [supported hosts](https://tendctl.dev/docs/install/#supported-hosts)
are Ubuntu 22.04 and later, Debian 13, Fedora 44 and later, CentOS Stream
9 and 10, AlmaLinux and Rocky Linux 8 to 10, and macOS. See the
[guide for Macs](https://tendctl.dev/docs/guides/macos/) for what works
there and what we've tested.

**Linux and macOS** (x86-64 or ARM64)

```sh
curl -fsSL https://tendctl.dev/docs/install.sh | sh
```

The [installer](site/docs/public/install.sh) detects your OS and CPU, verifies
the release checksum and installs to `~/.local/bin`. If needed, add it to your
shell's path with `export PATH="$HOME/.local/bin:$PATH"`.

**Homebrew** (macOS or Linux)

```sh
brew install pimlicolabs/tap/tend
```

Run `tend --version`, then follow the [quickstart](https://tendctl.dev/docs/quickstart/)
to validate your first config without a host. For manual downloads, pinned
versions or a [different target platform](https://tendctl.dev/docs/install/#another-platform),
see the [installation guide](https://tendctl.dev/docs/install/).

## Use tend

From a checkout of this repository, validate the [basic example](examples/basic/)
without root or SSH. With Docker, try it in a throwaway Ubuntu container.
On macOS, [supply a Linux binary](https://tendctl.dev/docs/install/#another-platform)
for the second command.

```sh
tend validate -c examples/basic/
tend test -c examples/basic/
```

With a config and a test host of your own, preview the changes before applying.

```sh
tend plan  -c config/ --host dev@my-server     # what would change, and what was changed by hand
tend apply -c config/ --host dev@my-server     # plan, ask, apply
tend apply -f fleet.hcl                        # the same for every host of a file, asking once
sudo "$(command -v tend)" apply -c config/     # the machine you are on
```

## Configs

A config is one or more directories of `*.hcl` files. `-c` can be repeated to
layer directories (a shared base, then per-person files) into one graph. A
directory without any is an error: an empty config is an empty `main.hcl`.

```hcl
variable "domain" {}

apt_package "caddy" {
  name = "caddy"
}

file "caddyfile" {
  path       = "/etc/caddy/Caddyfile"
  content    = "${var.domain} {\n  reverse_proxy :8099\n}\n"
  depends_on = apt_package.caddy
}

systemd_service "caddy" {
  name         = "caddy"
  running      = true
  depends_on   = apt_package.caddy
  restarted_by = file.caddyfile # restart when the Caddyfile changes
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
    on_remove = "forget" # leave it on the host when it leaves the config
  }
}
```

- Expressions can use `var.<name>`, `local.<name>`, `host.<fact>` (`tend facts`
  lists them, including network interfaces), `<type>.<name>.<attribute>` and
  `module.<name>.<output>`; a reference also orders the two resources.
  `host.os.family` is `"debian"`, `"rhel"` (Fedora, RHEL and its rebuilds) or
  `"macos"`, for `when` on resources that only one family has. `host.selinux` is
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
  caller sees only the module's `output` blocks: values, or resources to name in
  `depends_on`, `triggers` and the like. `for_each`, `when`, `depends_on`
  and `triggers` work on a call as on a resource. A module cannot use `env`, and
  reads files only from its own directory. `examples/modules` is one to try.
- Meta-arguments on every resource: `when` (include it only if true), `for_each`
  (a map or a set of strings; `each.key`, `each.value`; instances are
  `type.name["key"]`), `depends_on`, `triggered_by` (react to a change of these
  resources, such as by running a command again; a `systemd_service` has
  `reloaded_by` and `restarted_by` instead, a `supervisor_program` `signaled_by`
  and `restarted_by`, a `launchd_service` `restarted_by`), `triggers` (the same
  from the other side: have these resources react, as in
  `triggers = systemd_service.caddy.reload`), and a `lifecycle` block with
  `prevent_destroy`, `on_remove` (`"delete"` or `"forget"`) and
  `ignore_changes`. The lists take one resource without brackets, and may name a
  resource, or an instance, whose `when` is false: it adds nothing, so a
  resource can depend on the package of each family, as in `depends_on =
  [apt_package.ufw, dnf_package.firewalld]`. A reference from an attribute to a
  disabled resource is an error.
- An `import` block (`to`, and `id` for a `cron_job`) takes over something
  already on the host as if tend had created it. A `removed` block (`from`,
  `on_remove`) says what happens to an adopted resource, or to a whole module,
  that left the config.
- Functions read files next to the config (`file`, `templatefile`, `fileset`),
  read and write JSON (`jsondecode`, `jsonencode`), and work on strings and
  collections. Configs cannot define functions.
- Resource types cover files, packages, Homebrew, language packages, users and
  access, git, services (systemd's and macOS's launchd), system settings, macOS
  settings, the firewall and SELinux.
- A `provider` block adds the types of a provider, a separate program that tend
  downloads from the `source` in the block: a GitHub repository, any other server, or
  a directory. tend has two of its own, for Docker and PostgreSQL, released together
  in [tend-providers](https://github.com/pimlicolabs/tend-providers/releases)
  and built from this repository. `scripts/build-provider docker ./tend-docker` builds
  one, and `--provider docker=./tend-docker` tries it in place of the release.

The [documentation](https://tendctl.dev/docs/) covers every resource type,
meta-argument, host fact, function and command. `tend schema` prints the
resource types as JSON. See [tend-examples](https://github.com/pimlicolabs/tend-examples)
for complete setups with Terraform, fleet files and verification scripts.

## Fleets

A fleet file lists hosts and groups, with the config directories and the
values that each of them gets. If you use Terraform to provision your
machines, tend can [read their addresses from Terraform output](https://tendctl.dev/docs/guides/fleets/#hosts-from-another-tool).

```hcl
group "all" { # every host is in it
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
A host that leaves a group loses what the group's config created there. A `hosts`
block makes hosts from data, such as a JSON file that Terraform writes:
`for_each = jsondecode(file("hosts.json"))`. A host and a group can give
`ssh_options`, in which relative paths start at the fleet file.

Configs that are run this way can read `fleet.hosts`, `fleet.groups.<group>` and
`fleet.host`: names, groups and values, but no facts of other hosts. `tend hosts`
lists the hosts, and with `--on` shows what each of them gets, and from which
line. `facts`, `validate`, `test`, `import` and `fmt` take `-f` too, and
`plan -f --json` saves the plans of all hosts for `apply -f --plan`. Hosts have no
order, and nothing about a fleet is stored: the state of each host stays on it.

## Independent configs on one host

An administrator can keep using the default state while a team deploys its
applications in a [named state](site/docs/src/content/docs/how-it-works.mdx#named-states):

```sh
tend apply --host server -c infra/
tend apply --host server --state apps -c apps/
```

Use the same name for every `plan`, `apply` and `import` of that config. Omitting
`--state` selects `default`. Each state tracks its own resources. They share a
host lock, but tend does not check for overlap. Give each resource one owner.

## How it works

The controller (your machine, CI, or a program of yours) sends the host a binary
for its platform, collects the host's facts, and evaluates the config into a JSON
graph. Then it runs the binary on the host as an agent, as root (via `sudo`, with
the password in `TEND_SUDO_PASSWORD` when one is needed). The agent locks the
host, reads the state in `/var/lib/tend`, refreshes every resource, plans, and
applies, saving state after every resource. It stops when the controller is
cancelled (Ctrl-C) or gone: it interrupts the command it is at, starts nothing
more and releases the lock. Every command it runs, an
`exec`'s included, gets the `HOME` of the user it runs as, systemd's default
`PATH` (`/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`), the C
locale (`LC_ALL=C`, without `LANGUAGE`) and umask 022, whatever the ssh
session and sudo pass on, and also when tend manages the machine it is on. So tools print the same English messages on every
host, and what they install for every user, such as a language package's
commands, is readable by every user under a hardened umask too. Commands
run as a user, root included (an `exec`'s, a `git_repo`'s, the language
packages' tools), get a clean environment: exactly `HOME`, `USER`,
`LOGNAME`, `PATH` and `LC_ALL=C`, plus the resource's own variables,
and start in the user's home (`/` when it is missing). Nothing else of the
ssh session or sudo reaches them, such as `SUDO_USER` or `XDG_*`.

On macOS, root's `PATH` is `/usr/bin:/bin:/usr/sbin:/sbin`, after
`/usr/local/bin` and `/usr/local/sbin` where only root can change the programs
in them: tend, as root, runs no program that a user can write, and Homebrew's
belong to the user who installed it. One link there to an app in
`/Applications`, which every admin can write, is enough to leave the directory
out. A command that runs as the user who owns Homebrew has its directories
first: `/opt/homebrew/bin`, `/opt/homebrew/sbin`, `/usr/local/bin`,
`/usr/local/sbin`. For another user they come last, so that nobody's `sh` or
`git` runs as somebody else. `git`, `python3` and `make` in `/usr/bin` start
those of the selected developer tools: when a user can write these, as an Xcode
in `/Applications`, root's commands get
`DEVELOPER_DIR=/Library/Developer/CommandLineTools`.

State records whether tend **created** each resource or **adopted** one that
was already there, which it recognizes by a stable identity such as a path or
a name. It keeps no copy of what it changes. Removing a created resource
deletes it. Removing an adopted one fails the plan until `on_remove`, in its
`lifecycle` or in a `removed` block, says `"delete"` or `"forget"`. So does
removing what holds data, such as a `postgres_database` with tables, also when
tend created it. Removing a setting, such as a time zone or a kernel parameter,
leaves its value and needs no decision. A `cron_job` has no such identity: when a
matching entry is there, the plan fails until an `import` says it is the same job.
Resources removed together go in reverse order: each before those it depends on, and a
path before the directory that holds it, the old path of a resource that moves
out of it included, also when that directory gives way to a symlink; and a path
under a symlink before that leads elsewhere. One that depends on what was
deleted or changed by hand, such as the package with the tool that removes it,
goes once the same apply has put that back. Renaming a resource in the config,
or giving its identity (such as its path) to another resource of the same type,
moves its record without touching the host. An `exec` is known by its address in
the config: a change of its attributes never runs its undo, and under a new name it
is recognized by its check. A file that tend made and that
a resource of another type writes from then on, such as a unit file that moves
into a service's `unit_file`, stays tend's own if no one changed it since: it
counts as created, not as adopted.

When a file gets another path, the new one is written first, and the old one is
deleted before a service that lists the file in `restarted_by` restarts. Most types
do so; what can still be in use then, such as an old `user` or `directory`, goes at
the end of the apply. A restart, or another trigger action, that an apply failed
before stays due: the next plan shows it.

Changes made by hand to managed resources are shown as "changed outside tend"
and overwritten by the next apply, except attributes listed in
`ignore_changes`.

Plans show a unified diff for every file they change. Mark a secret with
`sensitive = true` on its variable, or with `sensitive(value)`: the mark
follows it, and no plan, error or log shows the value. A file that holds one
is hidden as a whole, as is one whose resource has `sensitive = true`: every
change to it, whichever resource makes it, shows no content, also in the plan
that takes the mark off. When a program fails for a resource that holds one,
the error leaves out what the program printed. `--show-sensitive` shows all
that on a terminal.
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
pkg/secret     keeps sensitive values out of what tend prints
pkg/hostenv    the environment of what a run starts on a host
pkg/nss        users and groups, as the host looks them up
pkg/plist      property lists of macOS
providers      tend's own: docker (images, containers, Compose projects...) and postgres
cmd/tend       the tend binary
internal/cli   command-line interface and workflows
internal/docs  generates the documentation's reference pages from the code
site/          the website: a landing page, and the documentation in site/docs
e2e/           end-to-end tests on containers and droplets of every distribution, and on a Mac
scripts/       the runner of the e2e tests, and building providers
```

The SDK is the product: everything the CLI does to a host is a call into
`pkg/`. What is the CLI's own is in `internal/cli`: flags, how a plan is printed,
reading a saved plan, `tend fmt` and `tend test`. The
[guide of the Go SDK](https://tendctl.dev/docs/sdk/) shows how to
use the packages from a program, and
[its reference](https://tendctl.dev/docs/reference/go/) has
everything that they export.

## Building

```sh
CGO_ENABLED=0 go build -o bin/tend ./cmd/tend
```

The project is published as `tendctl`; the command is `tend`.

Build static (`CGO_ENABLED=0`): the same binary is copied to hosts as the
agent. To manage a host of another system or architecture, build for it and pass
the binary, such as for a Mac with Apple silicon:

```sh
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o tend-darwin-arm64 ./cmd/tend
bin/tend plan -c config/ --host user@mac --agent-binary darwin/arm64=./tend-darwin-arm64
```

## Testing

```sh
go test ./...                          # unit tests
bin/tend test -c examples/basic        # a config: apply in a container, then require an empty plan
go run ./scripts/e2e affected          # the e2e tests that your change needs: up to 12 minutes
go run ./scripts/e2e                   # all of them: about 20 minutes and $2.50
```

`tend test` refuses a config that needs systemd, such as `examples/service`: check
that one on a real host, with `tend apply` and then `tend plan --detailed-exitcode`.

The e2e tests run on machines that `scripts/e2e` makes at DigitalOcean, and removes,
and on the Mac that `TEND_E2E_MAC` names.
[e2e/README.md](e2e/README.md) says how to write one, which command to use when, and how
to read the result.

Lint: `gofmt -l . && go vet ./... && GOOS=darwin go vet ./...`.

## Documentation

```sh
go generate ./internal/docs            # rewrite the reference pages after changing the code
cd site/docs && npm ci && npm run dev  # preview at http://localhost:4321/docs/
```

The unit tests fail when a reference page is out of date, something has no
description or example, or a config in the documentation does not load.

## Releases

Run the e2e tests on the commit first, with `go run ./scripts/e2e -on all`, which
is red for a flaky test too, and with `TEND_E2E_MAC` set: nothing runs them for you.
Then push a tag such as `v0.1.0`. GitHub runs the lint, the unit tests and the
website's build, then publishes Linux and macOS binaries for amd64 and
arm64 to the GitHub release. Each `tend-<os>-<arch>` has a matching
`.sha256` file for the installer. `SHA256SUMS` lists all four checksums.

After publishing, update the version and source archive checksum in
[the Homebrew formula](https://github.com/pimlicolabs/homebrew-tap/blob/main/Formula/tend.rb).
Check the new formula with `brew test pimlicolabs/tap/tend`.

## License

MIT: see [LICENSE](LICENSE).
