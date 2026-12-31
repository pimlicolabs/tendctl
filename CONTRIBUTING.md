# Adding and changing resource types

The rules the built-in types share. [AGENTS.md](AGENTS.md) has the engineering rules, the
[README](README.md) the layout and how to test. The contract is in the comments of
[pkg/resource/resource.go](pkg/resource/resource.go): read `Ctx`, `Impl` and the optional
interfaces first, then a type like yours: `group.go` (small), `timezone.go` (a setting),
`file_block.go` (part of a file), `npm_package.go` (a tool that installs for a user). Look
in `pkg/resources` for a helper before you write one. Where this file and the code differ,
one of them has a bug: fix it.

A new type is a file in `pkg/resources`, a line in its `resources.go`, a place in
`internal/docs/groups.go`, an example in `internal/docs/examples`, and the page that `go
generate ./internal/docs` writes from them. What needs a section of its own on that
page goes in `internal/docs/notes/<type>.mdx`.

## Types of a provider

Software with an API or server of its own, such as Docker, gets a provider: a program in
`providers/<name>`. The comment of [pkg/provider/provider.go](pkg/provider/provider.go) is
its contract. The rules of this file hold for its types too, with these differences:

- A new type is a file in `providers/<name>`, and an argument of `provider.Main` in its
  `main.go`. Its place in `groups.go`, its example and its page are as above.
- A provider imports only `pkg/provider` and `pkg/resource` of tend. Its types cannot have
  the interfaces that `Type.CoreOnly` names, and have only a part of `Ctx`.
- A secret is a `provider.Secret`: plans and state hold a digest made with the host's key,
  `"hmac:"`, not the SHA-256. An attribute that names a file on the host is a
  `provider.HostFile`.
- A change to the messages or the schema raises `provider.Protocol`. tend works with
  older providers down to `provider.OldestProtocol`, whose comment says when to raise that
  too. This is the one place where tend stays compatible with what is older than itself.
- `release-providers.yml` releases all of tend's own providers together, in the repository
  `pimlicolabs/tend-providers`. When their protocol is newer than that of tend's last
  release, release tend first.

## Systems

A type works on Linux alone unless it says otherwise, with one method that returns every
system it works on, by Go's names:

```go
func (execImpl) Systems() []string { return linuxAndMacOS }
```

A type of macOS alone returns `[]string{"darwin"}`. On another system the engine refuses a
resource of the type before it calls any of the type's methods, and the error says which
`when` to write; a record of it can only be forgotten there. So a type looks at
`runtime.GOOS` only for what differs between the systems it names. `tend schema` and the
reference show them. Say that a type works on a system once its tests are green there.
The types of a provider work on Linux alone.

## Ownership and removal

tend never saves what was on the host before and never puts it back. The data a record
keeps (D) is only what deleting tend's own work needs and the spec does not say. A type is
one of three kinds, which can depend on the spec:

| Kind | Finds the thing there, without a record | The resource leaves the config |
|---|---|---|
| By ID (the default) | adopts it: a name, path or key says it is the same thing | created or imported: deleted. Adopted: the plan fails until `on_remove` or a `removed` block says `"delete"` or `"forget"` |
| `Setting` | sets the value | the value stays unless a `Deleter` says that it goes, files tend wrote for it go; never needs a decision |
| `Matcher` | the plan fails until an `import` block covers it | deleted |

- A `Setting` is a value every host has (time zone, sysctl), or text found by a pattern. A
  `Matcher` has no ID on the host until tend marks it (`cron_job`).
- When the spec does not say whether `Delete` deletes the thing, the type is a `Deleter`,
  which mostly answers from D: `file_line` deletes a line that it added, and `archive`
  and `git_repo` leave a directory that was there. The plan then says what happens, and
  `prevent_destroy` refuses it.
- `Delete` works from state alone, also for what tend adopted, and can run again after a
  failure: what is gone already is no error.
- `Delete` refuses what would lock out root or the user tend connects as. So does the plan
  of a change that comes to the same, such as `absent` for the last key.
- `Delete` leaves what another resource manages (`Ctx.Managed`, `Ctx.Declared`), and what
  someone put in the thing's place since.
- A file tend created, for whichever resource, is deleted when a removal leaves it empty,
  unless another resource keeps it. One that was there before stays, empty.
- When deleting would lose data that the thing holds (`docker_volume`, `postgres_database`),
  the plan needs an `on_remove` also for what tend created (`RemovalCheck.Loses`).
- When the ID changes, the new one is made first, but for a `DeleteBeforeReplace` type. The
  old one goes before what lists the resource in `triggered_by`, so that a service does not
  read both, and otherwise at the end. A type whose removal fails, or leaves a part, while
  something uses the thing, or while there is no other, says so (`DeleteUnused`, as `user`,
  `directory` and `authorized_key`, or `DeleteLast`): its old one goes at the end.
- The plan says what a removal takes along or why it cannot go ahead (`RemovalChecker`).
  What stays because something needs it is logged.
- A type that looks for what no resource declares, other than by path (`homebrew`), is a
  `Surveyor`: the plan notes what stays, and a purge removes only what the plan listed.

`absent = true` keeps a thing off the host. The spec is then a `Setting`: `Read` says it
exists, and the observation whether the thing is there. Its return is drift, and removing
the resource brings nothing back. `Normalize` rejects attributes that describe the thing.
A complete list has `[]` for this (`groups = []`).

## Names

- Type: `<tool>_<thing>` for one tool's object (`snap_package`, `cron_job`), a bare noun
  for what a host has (`user`, `mount`, `sysctl`).
- An attribute name means the same in every type it fits. Exceptions follow the tool, and
  their `doc` says so, such as `path` of `selinux_file_context`, a pattern:
  - `name`: the object's own name in its tool. `path`: an absolute, clean path.
  - `url`: where something is fetched from. `source`, on a package: install from this file
    or URL, not the tool's index (`deb`, `rpm`, cargo's `git` and `path` say more).
  - `version`: one exact version, as the tool prints it (`uv_python` also takes `"3.12"`).
    Where it is optional, unset accepts any: an upgrade is not drift.
  - `key`: key material, or a setting's name; `value`: its value. `content`: text.
  - `port`: a string, `"443"` or `"60000-61000"`. `protocol`: default `"tcp"`.
  - `hold`: default false, which releases a hold made by hand. `sensitive`: only on types
    that write arbitrary text to a file.
- What a type passes on keeps the tool's term: `params` of a kernel module, `inject`.
- `doc` tags are the reference: what it is, what the default does, then "Default X." or
  "Omit it to ...". A type's doc says what removing it does.
- A built-in type can give one required string a plural form when several instances
  commonly share the other settings. For example, `plural:"names,deb"` on `name` lets
  the config use `names` and rules out `deb` with it. The loader makes one instance per
  value, as with `for_each`. The spec and state still hold one `name`.
- An attribute the config omits, so tend does not manage it, is not observed.
- A default is what the rest of the block makes a reader expect. Where nothing else says
  what tend does with the thing, the attribute is required: `running` of a service without
  its file.
- An attribute whose desired value is not the config's alone, such as the latest commit
  of a branch or the version of an interpreter, goes in `Follows` (`Follower`), with the
  attributes that say what it follows. In `ignore_changes` it stays until one of those
  changes.
- A file tend adds to a `.d` directory starts with `tend-` when tend picks its name. Where
  the name is the object's, it is the tool's usual one (`<name>.repo`).

| ID | Of |
|---|---|
| the name or path | most types, also where `user` only runs or owns it, and entries of a fixed file (`hosts_entry`) |
| `<x>`, and `<x> (user <u>)` with a user | things of every user or of one |
| `<user>: <x>` | things only a user has: a crontab entry, an SSH key |
| `<path>: <what>` | part of a file the config names; `<venv>: <name>`, a package in an environment; `<domain>: <key>`, a setting of macOS |
| `8080/tcp`, `rake 13.2.1` | what several attributes identify, as its tool writes them |
| the type's name | what a host has one of: `hostname`, `firewall` |
| its address in the config | what is no thing on the host: `exec` (`KnownByAddress`) |

## Users

- `user` is **whose** the thing is: optional and in the ID, or required where there is
  nothing for everyone. Without it the thing is for every user and made as root; a
  language tool installs in `/usr/local` or `/opt/<tool>`, commands in `/usr/local/bin`.
  With it, the tool runs as the user and installs in their home, commands in
  `~/.local/bin`.
- Or it is **who runs or owns** the thing: default `"root"`, not in the ID.

While the user or their home is missing, `Read` reports absent, since the same apply may
make them. `Create` fails, and `Delete` has nothing to do. `resource.UserMissing` tells
only a missing user; `scope.go` and `home.go` look at the home too.

## Tools, daemons and guards

- A type never installs the tool it uses: the config does, in `depends_on`. Tools are
  found on the `PATH` of the user they run as (`pkg/hostenv`), after the user's own copy
  where a tool installs itself in the home (rustup's cargo, pnpm); no attribute says where
  one is.
- One apply installs the tool and what needs it. So while the tool is missing
  (`resource.CommandMissing`), `Read` goes by the thing's files, and reports absent when
  they show nothing. What only the tool or its daemon can tell, such as a role of a
  PostgreSQL that is down, it reports absent with `Ctx.Unseen`, and says in `Ctx.Unmet`
  what keeps it from looking: tend then adopts what `Create` finds, and the plan says that
  the thing could not be read, and why. Without that, the plan would say that it was
  deleted, tend would take it for its own and delete it unasked, and a plan that removes
  it would take it for gone and leave out what that triggers.
  Where nothing in an apply lets `Read` look, such as a permission of macOS, it fails.
  `Desired` gives `"<what> (not installed yet)"` for a value it cannot know. `Create`
  fails.
- `Read` and `Desired` change nothing, also not through a tool that makes directories.
- Write the files a daemon reads, which works in containers too. A running one then loads
  them with its own command, such as `supervisorctl update` or `ufw reload`. Stop only one
  that the next request starts again (`systemd-timedated`, `systemd-localed`): any other
  stays down. Go through the daemon where others listen to it (`hostname`), or where it
  would overwrite the files (a running firewalld).
- What takes effect later, such as at the next boot, is logged and is not drift.
- A type that needs a running systemd for all it does says so (`NeedsSystemd`): `tend test`
  then refuses it with a reason, since its containers have none.
- `Read` of a type of one family of Linux starts with `requireFamily`, of an SELinux type with
  `selinuxEnabled`: the error says which `when` to write.
- A package of a language tool observes `problems`, sentences on what keeps it from
  working (`<bin>/<cmd> is missing`); desired is none, so any means a reinstall.

## Trigger actions

- A type that can react to a change implements `Triggered`, and takes `triggered_by`. One
  that can react in more ways than one implements `NamedTriggers` instead: each action has
  a name, for `triggers`, and an argument, `<participle>_by`. So does a service that can
  only restart, which then reads as the others do. List the actions weakest first, where
  each does all that those before it do: of those that fire together, only the last
  runs.
- A trigger is owed until its action has run, or until the type itself did what the action
  does. `Create` and `Update` say the latter with `Ctx.Started`: set it when what the
  sources hold has been read, as after a start, and not when it already ran. A `Create`
  that found nothing before it has started what it made, unless it says otherwise.
- An attribute that a type loses goes in `Retired`, with what to write instead. The config
  says it, and a state that has the attribute can still be read.

## Paths and secrets

- tend is root in directories that users can write. Reach a path of the config through the
  walk in `walk.go`, which follows only links that root alone can change. In a home, work
  through an `os.Root` or as the user.
- A type that writes or edits a file names it (`FileOwner`, `PathKeeper`), so a purging
  directory keeps it. One that follows a link there names every path the link leads
  through and the file at its end (`followLinks`), or the purge deletes that.
- A `FileOwner` whose ID is a name, not the path, and that also observes something else,
  such as whether a service runs, says whether its files are as the last apply left them
  (`FileChecker`). They then stay tend's own when another resource takes them over, whatever
  became of the rest. A `Setting` needs none: its file can have been there before.
- A missing parent of a path in the config is an error; only `directory` and `mount` make
  theirs. A missing system directory for tend's files (`/etc/sysctl.d`) is made and stays,
  as `~/.local/bin` does. A `~/.ssh` or mount point tend made goes when empty.
- The plan shows the text that a change writes, as a diff (`Previewer`). A type that edits
  part of a file passes it through `edits`: without that, the plan of a create leaves out
  the lines that it adds to a file which is there.
- Plans, logs, errors and observations hold no secret, but `"sha256:"` and all 64 hex
  digits of its digest. (An attribute named `sha256` or `*_sha256` is bare hex.) State
  keeps the spec, and only root can read it. A doc says "Plans show only its SHA-256", or
  "Plans show it and state keeps it: keep secrets out".
- A type does nothing for a sensitive value: the engine hides it (`pkg/engine/sensitive.go`),
  in the files that the type names too. An error or log line quotes a setting whole, or not
  at all: a part of a secret is not found.
- What a program printed is hidden when its resource holds a sensitive value. The error of
  `Ctx.Run`, `Exec` and `Output` does that by itself; what you quote of the output goes
  through `Ctx.Shown`, or `Ctx.Misread` for an error that quotes it. The same goes for what
  a server or the kernel says (`Ctx.Conceal`), and for a setting that is shown in part, such
  as a URL without its password (`withoutLogin`). To look for a text in
  the output of a command that failed, use `resource.Printed(err)`, not `err.Error()`. An
  observation goes into the state: leave the output out by `Ctx.HideOutput` alone.
- A URL or option that is shown as written takes no credentials: `Normalize` rejects them
  and says where they go, such as the tool's own file, made `sensitive`. The error does not
  quote them: `loginError` and `badURL` make it for a URL. One with nothing of the spec in
  it is a `resource.PlainError`, which is shown for a sensitive value too.

## Failures and messages

- A failed `Create` leaves nothing that the next plan would adopt: undo what was done, and
  join the undo's error. A failed `Update` puts back what it took apart.
- A command that Ctrl-C stopped gave no answer: check `resource.Interrupted` before you
  take a failure to mean "not there".

- A `Read` that reports absent what nobody can delete, such as an `exec` whose check fails,
  says in `Ctx.Unmet` how that reads.

One cause reads the same in every type:

| Cause | Message |
|---|---|
| No user | `user <u> does not exist` |
| No home | `home directory <h> of <u> does not exist: create it first, with a directory resource in depends_on` |
| No parent | `the parent directory of <path> does not exist: create it first, with a directory resource in depends_on` |
| No tool | `<tool> is not installed: install it first, with an apt_package or dnf_package in depends_on`, or, when the package names differ, `with apt_package "<a>" (Debian family) or dnf_package "<b>" (RHEL family) in depends_on` |
| No tool, on a Mac | `<tool> is not installed: install it first, with brew_package "<formula>" in depends_on`; for root, which runs nothing from Homebrew's directories, `root has no <tool>: ...`, which says what to do instead, mostly to set `user` (`language_tool.go`; `pythonMissing` for a Python) |
| No tool to remove with | `<tool> is needed to remove <type> "<id>": remove it before <tool> (depends_on), or forget it with a removed block (on_remove = "forget")` |
| Old tool | `<tool> <version> is too old: <type> needs <min> or later` |
| Root's Python that others can change | `root runs no Python in <path>, as not only root can change it (<who>): ...`, which says to build it anew, or what else puts it right; for an interpreter that the config names, `root does not run <python>, as not only root can change it (<who>): set python to one that only root can change, or user to the user it is for` (`python_trust.go`) |
| Installed by hand from elsewhere | `<name> was installed from <origin>, which a reinstall by tend would replace with the package of that name on the index: set source, or uninstall it first` (`otherOrigin`) |
| Excluded attributes | `absent excludes <attributes>` |
| Password in a URL | `<attribute> holds a password or token, which plans and logs would show: <where it goes>` |
| Kept, or waiting (log) | `keeping <x>: <y> needs it`; `waiting: <reason>`, once per reason |

## Tests

Unit tests touch no host: what `Normalize` accepts and rejects, every parser and command
builder. End-to-end tests are named `Test<Type>...`, which `-run` picks by; types of one
tool can share a file (`git_test.go`, `systemd_test.go`). They check the plan and the
host, through its own tools. [e2e/README.md](e2e/README.md) says how to write and run
them. Every type needs, on each family it supports, macOS included:

- create, then an empty plan; an update; a change by hand that shows as drift;
- removal: a created one is deleted; an adopted one fails the plan, goes with `"delete"`
  and stays with `"forget"`; a setting keeps its value;
- a failed create that leaves nothing, and where they apply: the tool or the user made in
  the same apply, `absent`, triggers, secrets, a reboot.
