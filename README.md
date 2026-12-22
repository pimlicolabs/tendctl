# tendctl (`tend`): declarative host configuration in HCL

Declarative, stateful configuration for Linux hosts. Like Terraform, tend
keeps state: a resource removed from the config is removed from the host.
Unlike Terraform, it manages what is inside a host — files, packages,
services — and runs on the host itself.

Hosts: Ubuntu 22.04 and later, Debian 13, Fedora 44 and later, CentOS Stream
9 and 10, AlmaLinux and Rocky Linux 8 to 10.

```sh
tend plan  -c config/ --host dev@my-server     # what would change, and what was changed by hand
tend apply -c config/ --host dev@my-server     # plan, ask, apply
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
  name     = "caddy"
  triggers = [file.caddyfile]   # restart when the Caddyfile changes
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
    on_remove = "forget"   # never delete data
  }
}
```

- Expressions can use `var.<name>`, `local.<name>`, `host.<fact>` (`tend facts`
  lists them, including network interfaces) and `<type>.<name>.<attribute>`; a
  reference also orders the two resources. `host.os.family` is `"debian"` or
  `"rhel"` (Fedora, RHEL and its rebuilds), for `when` on resources that only
  one family has. `host.selinux` is `"enforcing"`, `"permissive"` or
  `"disabled"`, for `when = host.selinux != "disabled"` on resources that need
  SELinux.
- A number written for a string attribute is its text (`content = 42` is
  `"42"`). A number written otherwise than it reads, such as `3.10` (the
  number 3.1), `0644` or `1.0`, is an error wherever it is, in a local, a
  variable's default or a template too, since only the number would be
  kept: quote it for text, as in `version = "3.10"`, or write the number
  as it reads.
- `variable` blocks take values from `--var name=value` or the environment
  (`TEND_VAR_<name>`); one without a default is required. `locals` blocks name
  shared values.
- Meta-arguments on every resource: `when` (include it only if true),
  `for_each` (a map or a set of strings; `each.key`, `each.value`; instances
  are `type.name["key"]`), `depends_on`, `triggers`, and a `lifecycle` block
  with `prevent_destroy`, `on_remove` (`"delete"` or `"forget"`) and
  `ignore_changes`. `depends_on` and `triggers` may name a resource, or an
  instance, whose `when` is false: it adds nothing, so a resource can depend
  on the package of each family, as in
  `depends_on = [apt_package.ufw, dnf_package.firewalld]`. A reference from
  an attribute to a disabled resource is an error.
- Functions: `file` (UTF-8 text), `filebase64` (any bytes, for a file's
  `content_base64`), `templatefile` (HCL template syntax), `fileset`, `dirset`
  and `symlinkset` (list a directory of the config), `fileexecutable`, `env`,
  and a fixed set of string and collection functions, `setsubtract` among
  them. Paths are relative to the config file's directory. Configs cannot
  define functions.
- Resource types: `file`, `file_line`, `file_block`, `file_replace`,
  `directory`, `symlink`, `download`, `archive`, `apt_repository`,
  `apt_package`, `debconf`, `dnf_package`, `dnf_repository`,
  `snap_package`, `flatpak_remote`, `flatpak_package`, `python_venv`,
  `pip_package`, `pipx_package`, `uv_tool`, `uv_python`, `npm_package`,
  `pnpm_package`, `gem_package`, `cargo_package`, `go_package`, `group`,
  `user`, `authorized_key`, `known_host`, `git_config`, `git_repo`,
  `git_bare_repo`, `exec`, `systemd_service`, `cron_job`, `cron_env`,
  `supervisor_program`, `hostname`, `hosts_entry`, `timezone`, `locale`,
  `system_locale`, `sysctl`, `kernel_module`, `mount`, `swap_file`,
  `firewall`, `firewall_port`, `selinux_boolean`, `selinux_file_context`,
  `selinux_port`.
  `tend schema` prints every type and attribute as JSON. A `user` takes the
  `group` of its name as its primary group: when the config has both, the
  user must refer to the group (`name = group.app.name`) or list it in
  `depends_on`, or the plan fails. Removing the user then keeps the group.
  Language packages (`pipx_package`, `uv_tool`, `uv_python`,
  `npm_package`, `gem_package`, `cargo_package`) put their commands in
  `/usr/local/bin`, or a user's `~/.local/bin`, without claiming those
  paths, whose names a tool may know only once it installs: don't purge
  those directories (`purge_unmanaged`), or each apply deletes the
  commands and the next puts them back.
  A `file` and a `file_line`, `file_block` or `file_replace` on one path
  fight: each apply undoes the other, and every plan shows the change. So
  do a `file` or `symlink` and a type that writes the same path:
  - `timezone`: /etc/localtime and /etc/timezone;
  - `sysctl`: its drop-in, /etc/sysctl.d/tend-<key>.conf;
  - `kernel_module`: /etc/modules-load.d/tend-<name>.conf and
    /etc/modprobe.d/tend-<name>.conf;
  - `mount` and `swap_file`: /etc/fstab.

### Mirroring a directory

`fileset`, `dirset` and `symlinkset` mirror a tree of the config onto one
resource per path, each with its own diff, drift, adoption and restore:

```hcl
locals {
  src  = "files/app"                        # relative to this .hcl file's directory
  skip = "{**/__pycache__/**,**/.DS_Store}" # left out of the mirror
}

directory "app" {
  path            = "/opt/app"
  purge_unmanaged = true
  purge_exclude   = ["__pycache__"] # what Python writes on the host
}

directory "app_tree" {
  for_each        = setsubtract(dirset(local.src, "**"), dirset(local.src, local.skip))
  path            = "${directory.app.path}/${each.key}"
  purge_unmanaged = true
  purge_exclude   = ["__pycache__"]
}

file "app" {
  for_each       = setsubtract(fileset(local.src, "**"), fileset(local.src, local.skip))
  path           = "${directory.app.path}/${each.key}"
  content_base64 = filebase64("${local.src}/${each.key}")
  mode           = fileexecutable("${local.src}/${each.key}") ? "0755" : "0644"
  depends_on     = [directory.app_tree]
}

symlink "app" {
  for_each   = symlinkset(local.src, "**")
  path       = "${directory.app.path}/${each.key}"
  target     = each.value
  depends_on = [directory.app_tree]
}
```

- Directories come from `dirset`, empty ones included; files and links
  depend on them, since tend never creates a missing parent.
- Links are mirrored as links, their targets as written; none is followed.
- Of the local modes, only the owner's exec bit is read, the one bit git
  keeps; modes and owners are set in the blocks.
- `purge_unmanaged` deletes what the source no longer has and what was added
  by hand. `setsubtract` leaves paths out of the mirror; `purge_exclude`
  keeps them on the host. Without it, the `__pycache__` a Python program
  writes beside its modules is deleted at every apply.
- `filebase64` keeps bytes exactly: `file` fails on binary content, and
  strings are normalized to Unicode NFC.
- Content travels in the plan and sits in state. Mirror config trees you
  edit; put large or versioned artifacts in an `archive` or a `download`.

## How it works

The controller (your machine, CI, or the portal) evaluates the config into a
JSON graph, using facts it first collects from the host. It copies its own
binary to the host and runs it there as an agent, as root (via `sudo`, with
the password in `TEND_SUDO_PASSWORD` when one is needed). The agent locks the
host, reads the state in `/var/lib/tend`, refreshes every resource, plans, and
applies, saving state after every resource. Every command it runs, an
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
was already there. Removing a created resource deletes it; removing an adopted
one restores the original (tend keeps a backup). Resources removed together
go in reverse order: each before those it depends on, and a path before the
directory that holds it, the old path of a resource that moves out of it
included. Renaming a resource in the config, or giving its identity (such as
its path) to another resource of the same type, moves its record without
touching the host.

Changes made by hand to managed resources are shown as "changed outside tend"
and overwritten by the next apply, except attributes listed in
`ignore_changes`.

Plans show a unified diff for every file they change. Set `sensitive = true`
on files, lines and blocks that hold secrets: every change to such a file,
whichever resource makes it, shows as sensitive, with no content, also in the
plan that turns `sensitive` off. A user's `password_hash` shows only as its
SHA-256; the state, which root alone can read, keeps it. `tend plan --json`
holds no variable values,
so it can be stored and shown as it is. `tend apply --plan plan.json` applies
exactly that plan, with the same config and inputs: if the host would now be
changed differently, it changes nothing and exits 4.

Exit codes: 0 success, 1 error, 2 changes (`plan --detailed-exitcode`), 3 the
host could not be reached (retrying may help), 4 the plan changed
(`apply --plan`). Output is plain lines, with no colour or progress bars.

When tend takes over a host another tool set up, everything it finds is
adopted, so removing it later would restore the state before tend. `tend own
<address>...` marks the resources that tool created as owned, so removing
them deletes them, as on a host tend set up itself.

## Layout

```
pkg/graph      the desired-state graph: the contract between configs and the engine
pkg/state      state file, lock, ownership records
pkg/resource   the contract resource types implement
pkg/resources  built-in resource types
pkg/engine     plan and apply on the host it runs on
pkg/config     HCL loader: directories of *.hcl -> graph
pkg/facts      host facts
pkg/target     local, SSH and Docker targets; the remote side of a run
pkg/agent      the host side of a remote run (`tend agent`)
cmd/tend       the CLI: flags and rendering only
e2e/           end-to-end tests on containers and droplets of every distribution
scripts/       sandbox droplets for testing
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
go test ./pkg/...                      # unit tests
TEND_E2E=1 go test -timeout 60m ./e2e/ # containers of five distributions (needs Docker)
tend test -c examples/basic            # a config: apply in a container, then require an empty plan
```

The e2e tests run on containers of `ubuntu:24.04`, `debian:13`, `fedora:45`,
`rockylinux/rockylinux:9` and `almalinux:10`, in parallel; `TEND_E2E_IMAGES`
picks some, comma-separated. A test that only one family has, or that needs
a real host, says so with `onHosts`.

Containers do not run systemd, load kernel modules or mount filesystems.
Every test, including those, runs on a sandbox droplet of any image:

```sh
SANDBOX_IMAGE=rockylinux-9-x64 scripts/sandbox test tend-dev-1 -run TestSystemd
```

`scripts/sandbox test` creates the droplet, runs the tests on it alone, and
destroys it. To keep one for a while, `scripts/sandbox up tend-dev-1` prints
its address (a "dev" user with password sudo), and the tests run on it with:

```sh
TEND_E2E=1 TEND_E2E_IMAGES=none TEND_E2E_SSH=dev@<address> \
  TEND_E2E_SSH_OPTIONS="-i $HOME/.ssh/tend-sandbox -o UserKnownHostsFile=$HOME/.config/tend-sandbox/known_hosts" \
  TEND_E2E_SUDO_PASSWORD=$(cat ~/.config/tend-sandbox/password) \
  go test ./e2e/
scripts/sandbox down tend-dev-1
```

Lint: `gofmt -l . && go vet ./...`.

## Releases

Push a tag such as `v0.1.0`. CI tests it and publishes static binaries,
`tend-linux-amd64` and `tend-linux-arm64`, with `SHA256SUMS`, as a GitHub
release.
