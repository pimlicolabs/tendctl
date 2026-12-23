# Adding and changing resource types

The rules the built-in types share. [AGENTS.md](AGENTS.md) has the engineering
rules, the [README](README.md) the layout and how to test. The contract is in the
comments of [pkg/resource/resource.go](pkg/resource/resource.go): read `Ctx`, `Impl`
and the optional interfaces first, then a type like yours: `group.go` (small),
`timezone.go` (a setting), `npm_package.go` (a tool that installs for a user). Look
in `pkg/resources` for a helper before you write one. Where this file and the code
differ, one of them has a bug: fix it.

A new type is a file in `pkg/resources`, a line in its `resources.go`, a place in
`internal/docs/groups.go`, an example in `internal/docs/examples`, and the page that
`go generate ./internal/docs` writes from them.

## Ownership and removal

tend never saves what was on the host before and never puts it back. The data a
record keeps (D) is only what deleting tend's own work needs and the spec does not
say. A type is one of three kinds, which can depend on the spec:

| Kind | Finds the thing there, without a record | The resource leaves the config |
|---|---|---|
| By ID (the default) | adopts it: a name, path or key says it is the same thing | created or imported: deleted. Adopted: the plan fails until `on_remove` or a `removed` block says `"delete"` or `"forget"` |
| `Setting` | sets the value | the value stays, files tend wrote for it go; never needs a decision |
| `Matcher` | the plan fails until an `import` block covers it | deleted |

- A `Setting` is a value every host has (time zone, sysctl), or text found by a
  pattern. A `Matcher` has no ID on the host until tend marks it (`cron_job`).
- `Delete` works from state alone, also for what tend adopted, and can run again
  after a failure: what is gone already is no error.
- `Delete` refuses what would lock out root or the user tend connects as. It leaves
  what another resource manages (`Ctx.Managed`, `Ctx.Declared`), and what someone
  put in the thing's place since.
- What a removal takes along, or why it cannot go ahead, belongs in the plan
  (`RemovalChecker`). What stays because something needs it is logged.

`absent = true` keeps a thing off the host. The spec is then a `Setting`: `Read`
says it exists, and the observation whether the thing is there. Its return is drift,
and removing the resource brings nothing back. `Normalize` rejects attributes that
describe the thing. A complete list has `[]` for this (`groups = []`).

## Names

- Type: `<tool>_<thing>` for one tool's object (`snap_package`, `cron_job`), a bare
  noun for what a host has (`user`, `mount`, `sysctl`).
- An attribute name means the same in every type it fits:
  - `name`: the object's own name in its tool. `path`: an absolute, clean path.
  - `url`: where something is fetched from. `source`, on a package: install from
    this file or URL instead of the tool's index.
  - `version`: one exact version, as the tool prints it. Unset accepts any, so an
    upgrade is not drift.
  - `key`: key material, or a setting's name; `value`: its value. `content`: text.
  - `port`: a string, `"443"` or `"60000-61000"`. `protocol`: default `"tcp"`.
  - `hold`: default false, which releases a hold made by hand. `sensitive`: only on
    types that write arbitrary text to a file.
- Settings a type passes to its tool keep the tool's term, so its documentation
  applies: `params` of a kernel module, `options` of a snap, `inject` of pipx.
- `doc` tags are the reference: what it is, what the default does, then "Default X."
  or "Omit it to ...". A type's doc says what removing it does.
- An attribute the config omits, so tend does not manage it, is not observed.
- A file tend adds to a `.d` directory starts with `tend-` when tend picks its name.
  Where the name is the object's, it is the tool's usual one (`<name>.repo`).

| ID | Of |
|---|---|
| the name or path | most types, also where `user` is only who runs or owns it |
| `<x>`, and `<x> (user <u>)` with a user | things of every user or of one |
| `<user>: <x>` | things only a user has: a crontab entry, an SSH key |
| `<path>: <what>` | part of a file; `<venv>: <name>`, a package in an environment |
| the type's name | what a host has one of: `hostname`, `firewall` |

## Users

- `user` is **whose** the thing is: optional and in the ID, or required where there
  is nothing for everyone. Without it the thing is for every user and made as root;
  a language tool installs in `/usr/local` or `/opt/<tool>`, with commands in
  `/usr/local/bin`. With it, the tool runs as the user and installs in their home,
  with commands in `~/.local/bin`.
- Or it is **who runs or owns** the thing: default `"root"`, not in the ID.

While the user or their home is missing, `Read` reports absent
(`resource.UserMissing`), since the same apply may make them. `Create` fails, and
`Delete` has nothing to do.

## Tools, daemons and guards

- A type never installs the tool it uses: the config does, in `depends_on`. Tools
  are found on the agent's `PATH`; no attribute says where one is.
- One apply installs the tool and what needs it. So while the tool is missing
  (`resource.CommandMissing`), `Read` goes by the thing's files, and reports absent
  when they show nothing: what it misses, tend would take for its own and delete
  unasked. `Desired` gives `"<what> (not installed yet)"` for a value it cannot
  know, and `Create` fails.
- `Read` and `Desired` change nothing on the host, also not through a tool that
  creates its directories when it lists.
- Write the files a daemon reads, which works in containers too, then stop a daemon
  that caches them. Go through it only where others listen to it (`hostname`).
- What takes effect later, such as at the next boot, is logged and is not drift.
- A type of one family calls `requireFamily` first in `Read`, an SELinux type
  `selinuxEnabled`: the error says which `when` to write.
- A package of a language tool observes `problems`, sentences on what keeps it from
  working (`<bin>/<cmd> is missing`); desired is none, so any means a reinstall.

## Paths and secrets

- tend is root in directories that users can write. Reach a path of the config
  through the walk in `walk.go`, which follows only links that root alone can
  change. In a home, work through an `os.Root` or as the user.
- A type that writes or edits a file names it (`FileOwner`, `PathKeeper`), so a
  purging directory keeps it.
- A missing parent is an error. A directory made for tend's files stays without them.
- Plans, logs, errors and observations hold no secret, but `"sha256:"` and all 64
  hex digits of its digest. (An attribute named `sha256` or `*_sha256` is bare hex.)
  State keeps the spec, and only root can read it. A doc says "Plans show only its
  SHA-256", or "Plans show it and state keeps it: keep secrets out".
- A URL or option that is shown as written takes no credentials: `Normalize` rejects
  them and says where they go, such as the tool's own file, made `sensitive`.

## Failures and messages

- A failed `Create` leaves nothing that the next plan would adopt: undo what was
  done, and join the undo's error. A failed `Update` puts back what it took apart.
- A command that Ctrl-C stopped gave no answer: check `resource.Interrupted` before
  you take a failure to mean "not there".

One cause reads the same in every type:

| Cause | Message |
|---|---|
| No user | `user <u> does not exist` |
| No home | `home directory <h> of <u> does not exist: create it first, with a directory resource in depends_on` |
| No parent | `parent directory <d> does not exist: create it first, with a directory resource in depends_on` |
| No tool | `<tool> is not installed: install it first, with an apt_package or dnf_package in depends_on`, or, when the package names differ, `with apt_package "<a>" (Debian family) or dnf_package "<b>" (RHEL family) in depends_on` |
| No tool to remove with | `<tool> is needed to remove <type> "<id>": remove it before <tool> (depends_on), or forget it with a removed block (on_remove = "forget")` |
| Old tool | `<tool> <version> is too old: <type> needs <min> or later` |
| Excluded attributes | `absent excludes <attributes>` |
| Kept, or waiting (log) | `keeping <x>: <y> needs it`; `waiting: <reason>`, once per reason |

## Tests

Unit tests touch no host: what `Normalize` accepts and rejects, every parser and
command builder. End-to-end tests are named `Test<Type>...`, in
`e2e/<type>_test.go`, and check the plan and the host, through its own tools. Every
type needs, on each family it supports:

- create, then an empty plan; an update; a change by hand that shows as drift;
- removal: a created one is deleted; an adopted one fails the plan, goes with
  `"delete"` and stays with `"forget"`; a setting keeps its value;
- a failed create that leaves nothing, and where they apply: the tool or the user
  made in the same apply, `absent`, triggers, secrets, a reboot.
