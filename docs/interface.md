# The interface usersync offers

usersync turns `roster.yaml` into system state. Other programs then build on that
state, and on a few of usersync's commands, without importing any of its code.
This page is the list of what they may rely on. Everything not listed here is an
implementation detail and may change without notice.

Today's consumers:

| Consumer | What it uses |
|---|---|
| [darak](https://github.com/lesomnus/darak) | the on-disk layout (it opens files as the user, and routes a reader to their view), `roster`, `roster --annotated`, `member`, `apply`, `audit --json`, `export --format csv`, `passwd`; it writes the live overlay and reads `watch`'s status files |
| Samba | the share block `shares --write` splices into smb.conf |
| a deployment's CI | `render`, `render --check` (a split roster, below) |
| an AD import (PowerShell) | `export --format csv` |

## Rules for changing it

- **Adding is compatible.** A new field in JSON output, a new column at the
  *end* of the CSV, a new command or a new optional flag. A consumer must ignore
  what it does not know.
- **Everything else is a break.** Renaming or removing a field, column, command
  or flag; changing what a value means; moving something on disk. A break bumps
  the version that covers it (`schema` in `roster`'s output) and is called out in
  the release notes, so a consumer can refuse a version it does not understand
  rather than misread it.
- **This page and the tests change together.** Each section names the test that
  pins it. A change that makes one of those tests fail is a change to this page.

Where the layout below says `<home>`, `<groups>` and `<views>`, it means
`paths.home`, `paths.groups` and `paths.views` from `usersync.yaml` (for example
`/srv/data/homes`, `/srv/data/teams` and `/srv/data/views`). `paths.views` is
needed once any group has readers; it must lie outside `<home>` and `<groups>`
and not contain either.

## 1. On-disk layout

| Path | What | Owner | Mode |
|---|---|---|---|
| `<home>/<user>` | a user's home, if their profile has `home: true` (the default) | `<uid>:<uid>` (the user's private group) | `0700` |
| `<groups>/<team>` | a team's folder, one per group | group = the team's gid; the owning **user is not managed** (root when usersync created it) | `2770`; `2775` with `anonymous: read`; `2777` with `anonymous: write` |
| `<views>` | the view namespace | `root:root` | `0711` |
| `<views>/<reader>` | the directory a reader group's views live in (1.1) | `root:<reader>` | `0750` |
| `<views>/<reader>/<team>` | a reader group's read-only **view** of `<team>` (1.1) | as `<team>`, seen through the mapping | as `<team>`, read-only |
| `<groups>/<to>/<at>` | a folder **lent** to `<to>` by another group, `<groups>/<owner>/<path>` (1.2) | as the lent folder, seen through the mapping | as the lent folder, read-write; the mountpoint underneath is `2770 root:<to>` |
| `<groups>/<owner>/<path>` | a folder of `<owner>`'s that **another group owns**, where it is (1.3) | group = that group's gid; the owning user is not managed (root when usersync created it) | as `<groups>/<owner>`: `2775` |

- Team folders carry the setgid bit, so what is created inside takes the team's
  group. Files are meant to be `0660` (`0664`/`0666` with anonymous access);
  usersync sets this through the SMB masks (section 2), not by walking the tree.
- usersync never walks a team's tree to set permissions. Granting or revoking a
  reader, or lending a folder or taking it back, costs one mount, whatever the
  folder holds. The one exception is 1.3: a folder given to another group is
  walked once, when its group changes.

Pinned by: `internal/fsops` (`TestViewPath`, `TestSplitViewPath`, `TestShareKeyOf`), `internal/smbconf`.

### 1.1 Reader views

`readers: [r]` on group `t` is enforced by a mount, not by anything written on
the files:

- **Where:** in the view namespace, `<views>/<r>/<t>`. The team's own folder
  `<groups>/<t>` stays closed to `r`: its members are not in `t`.
- **Why a namespace:** views used to be mounted inside the reader group's own
  folder, `<groups>/<r>/<t>`, next to what its members put there and told apart
  only by the mount table; and a group holding views could not itself have
  readers. The namespace holds nothing else: `<views>` is root `0711` (anyone
  passes through, nobody lists it, so reader group names are not enumerable),
  `<views>/<r>` is `root:<r> 0750`, so only `r` enters it and nobody writes in
  it ([#13](https://github.com/lesomnus/usersync/issues/13)). Any group may have
  readers, including one that is itself a reader.
- **What:** a read-only, id-mapped, recursive bind of `<groups>/<t>`
  (`mount --rbind -o ro,X-mount.idmap=…`). Through it, files owned by `t`'s gid
  appear owned by `r`'s gid, so a reader reads with ordinary mode bits. Every
  write is refused by the kernel with `EROFS`.
- **The mountpoint** is an empty, root-owned `0555` directory that usersync
  creates. usersync refuses to mount over a non-empty directory, or over an
  empty one it did not make (not root-owned `0555`).
- **A view is identified by the mount, not the path.** Only a read-only
  id-mapped mount at `<views>/<r>/<t>` counts as a view. Any other mount with
  that shape is left alone. If one sits where a declared view must go, the grant
  is refused rather than mounted over it.
- **Revocation** is the unmount. The mount table is the only record, so a reader
  removed from the roster is revoked at the next apply.

A consumer that serves files as the user, as darak does, must open the view for
a reader of `t` who is not a member of `t`. It takes the view's path from
`roster`'s `views` (section 3) rather than building it. Opening
`<groups>/<t>/…` instead fails closed (`EACCES`). It cannot grant anything.

`explain` and `plan` report a mountpoint whose view is gone but which is still
there as `<r>@leftover`. `apply` removes it.

### 1.2 Shares

`shares: [{path, to, at, until, create}]` on group `o` lends `<groups>/<o>/<path>` to
group `to` ([#35](https://github.com/lesomnus/usersync/issues/35)):

- **Where:** `<groups>/<to>/<at>`, exactly. A consumer builds this path itself
  from `roster`'s `shares` (section 3); usersync will not move it.
- **What:** the reader view's mount without `ro`, of the subfolder:
  `mount --rbind -o X-mount.idmap=… <groups>/<o>/<path> <groups>/<to>/<at>`.
  `o`'s gid appears as `to`'s, every other uid and gid as itself, and `to`'s own
  gid is not a source. `to`'s members read and write by the group bits; what
  they create is stored with `o`'s gid.
- **The mountpoint** is created if missing, `2770 root:<to>` (and so is any
  missing directory on the way). An existing non-empty `at`, a missing `path`,
  or a symbolic link in either path is not mounted and is reported
  (`share-blocked`); the rest of the run goes on.
- **`create: true`** ([#39](https://github.com/lesomnus/usersync/issues/39)):
  a missing `path` is made instead (`create-share-source <o>/<path>`, before
  the mount), and so is any missing directory on the way inside `<groups>/<o>`,
  each `root:<o>` with the mode `o`'s own folder has (`2770`, `2775` or `2777`
  by its `anonymous`, setgid included). A directory that exists is not chowned
  or chmodded; a link on the way still blocks. Either pod may make it.
- **Retried:** while a share is blocked, `watch` cycles again every minute,
  independent of file changes, until none is.
- **Recognised by the mount:** a read-write id-mapped mount under `<groups>` at
  least two levels deep (outside `<views>`) is a share. One no declaration
  explains is taken down at the next apply.
- **Ending:** when `until` has passed (now ≥ the instant `roster` prints) or the
  entry is removed, `umount -l`. The mountpoint stays, empty. `watch` cycles at
  the earliest coming `until`.
- **Per mount namespace**, like views: every pod that serves data makes its own
  (`apply`/`watch`, with or without `--nss-only`).
- A team's readers do not see the shares it receives: the view of `to` is made
  with its shares down (the kernel will not id-map a tree that holds an
  id-mapped mount), and they go back up beside it.

Pinned by: `internal/fsops` `TestReadShares`, `TestMountShareCommands`,
`TestMountShare*` (real mounts, `-tags mount`), `TestEnsureShareSource*`;
`internal/reconcile` `TestShareLifecycle`, `TestShareCreate*`; `internal/roster`
`TestShareValidation`; `internal/cmd` `TestShareRetrySchedule`.

### 1.3 Folders owned by another group

`folders: [{path, group}]` on group `o` makes `<groups>/<o>/<path>` the folder
of `group` ([#54](https://github.com/lesomnus/usersync/issues/54)):

- **Where:** `<groups>/<o>/<path>`, exactly, and nowhere else. Nothing is
  mounted; the grant is the directory's own group. A consumer builds the path
  from `roster`'s `folders` (section 3).
- **What:** the directory is `root:<group>` with the mode `o`'s folder has,
  setgid included. `group`'s members write it by the group bits and what is
  made inside takes `group`'s gid; everybody who can read `o`'s folder reads
  it by the other bits.
- **Only on `anonymous: read`** (`2775`). Under a private folder another group
  cannot pass the parent (that is a share, 1.2); under `anonymous: write`
  everybody writes already. So the mode is always `2775`.
- **Made if missing** (`ensure-folder <o>/<path>`): the folder as
  `root:<group>`, and any missing directory on the way as `root:<o>`, each with
  `o`'s folder mode.
- **Handed over when its group differs:** every entry inside whose group is the
  folder's current group gets the declared one — files, directories and links
  themselves, never what a link points at — and the folder itself last. Entries
  of any other group, every owning user and every mode are left as they are. The
  walk follows no link and does not leave the filesystem the folder is on. A run
  that stops in the middle is done again from the top by the next one; what was
  already changed is passed over.
- **Costs one `lstat` per run** once the folder is as declared. Only a change of
  group walks.
- **Blocked** (`folder-blocked`, a notice): a symbolic link, or something that
  is not a directory, on the way or in its place. Nothing is made or handed
  over; `watch` cycles again every minute until it is not.
- **Ending:** removing the entry changes nothing on disk — the folder stays
  `group`'s. Declaring `group: <o>` takes it back, by the same hand-over.
- **Only the pod that applies the shared tree** does this. Under `--nss-only`
  the actions are dropped; the web pod sees the result on the shared volume.

Pinned by: `internal/fsops` `TestReadFolders`, `TestEnsureFolder*`,
`TestMountFolder*` (as root, `-tags mount`); `internal/reconcile`
`TestFolderReconcile`; `internal/roster` `TestFolderValidation`;
`internal/executor` `TestFolderActionsRunOnTheServerOnly`.

## 2. SMB shares

`shares` renders, and `shares --write` splices between markers into smb.conf:

- `[homes]`: path `<home>/%U`, `valid users = %S`, masks `0600`/`0700`.
- `[<team>]` for every group, sorted by name: path `<groups>/<team>`, comment
  from `description`, masks matching section 1.
  - Private (`anonymous: none`): `valid users = @<team>`, `force group =
    <team>`. **Readers are not admitted here.** They see the team through its view, in their group's
    `[<reader>.read]` share.
  - Anonymous (`read`/`write`): any account may connect, `guest ok = no`. Access
    without an account is web-only. **No `force group`:** it would make the
    team's gid every connected account's primary group, and a non-member would
    write an `anonymous: read` folder. Who writes is decided by the mode bits,
    as on the web; new files are the team's by the folder's setgid bit.
- `[<reader>.read]`, only with `paths.views`, for every group that is somebody's
  reader: path `<views>/<reader>`, `read only = yes`, `valid users = @<reader>`,
  `guest ok = no`. It holds the reader's views and nothing else. A group name
  ending in `.read` is refused at load, so this name cannot collide.

The share name is the group name. Pinned by: `internal/smbconf`,
`TestCLISharesRendersDescriptionAsComment`.

## 3. Commands

### `usersync roster`: the declaration, as JSON

Prints the roster as declared, not the system state (that is `export`), on
stdout. Logs go to stderr. The exit code is non-zero if the roster does not load.
An authorization decision should rest on this output: it is what an operator
reviewed and committed.

With a live overlay configured (`overlay:` in `usersync.yaml`, below), it is the
**effective** roster — the declaration with the overlay applied, which is what
the server enforces — and three fields say where it differs from git: `live`,
`status_origin` and `source`. An overlay that cannot be read makes the command
fail; it never falls back to the declaration alone. Without `overlay:` the output
is exactly as before (no `source`).

```json
{ "schema": 2, "paths": { "home": "…", "groups": "…", "views": "…" }, "groups": [ … ], "users": [ … ] }
```

| Field | Type | Meaning |
|---|---|---|
| `schema` | int | Version of this shape. Currently `2`. Refuse a number you do not know. |
| `paths.home` / `paths.groups` | string | the configured bases (`<home>`, `<groups>` above) |
| `paths.views` | string, omitted if unset (then no group has readers) | the view namespace (`<views>` above) |
| `groups[].name` / `gid` | string / uint32 | |
| `groups[].description` | string, omitted if empty | display only |
| `groups[].owners` | string[] | users who may change the membership |
| `groups[].readers` | string[] | groups granted a read-only view of this group's folder (1.1): as declared, then every `read_all` group that reaches it. A consumer never expands `read_all` itself. |
| `groups[].views` | `{team, path}[]` | the other side: the teams **this** group may read, sorted by team, each with the absolute path of its view in `<views>`. A consumer opens `path` as given. |
| `groups[].members` | string[] | for an ordinary group, as declared (a disabled user is still listed). For an `all` group, the **resolved cohort**: active users of that profile. A consumer never expands `all` itself. |
| `groups[].all` | bool, omitted if false | a display hint that `members` is a cohort |
| `groups[].read_all` | bool, omitted if false | a display hint that this group reads every group it reaches, and is listed in their `readers` |
| `groups[].anonymous` | `"none"` \| `"read"` \| `"write"` | unauthenticated (web) access to the folder |
| `groups[].shares` | `{path, to, at, until, create}[]`, **omitted** when the group lends nothing | the folders this group lends (1.2), in roster order, expired ones included. `path` is relative to this group's folder, `at` to `to`'s; the mount is `<groups>/<to>/<at>`. `until` is omitted when the share has no end; otherwise it is RFC 3339 with the server's offset, and it is the **first instant the share is over**: the roster's date is inclusive, so `until: 2027-03-31` prints `"2027-04-01T00:00:00+09:00"` on a server in Asia/Seoul. Treat the share as ended when now ≥ `until`. `create` is `true` when usersync makes a missing `path` (1.2), and **omitted** otherwise. |
| `groups[].folders` | `{path, group}[]`, **omitted** when the group declares none | the folders of this group's that another group owns (1.3), in roster order. `path` is relative to this group's folder; `group` is the group whose members write it. |
| `users[].name` / `uid` | string / uint32 | |
| `users[].full_name` | string, omitted if empty | |
| `users[].status` | `"active"` \| `"disabled"` \| `"reserved"` | |
| `users[].home` | bool | whether `<home>/<user>` is provisioned |
| `users[].quota` | uint64 bytes, omitted if unlimited | `0` is a limit (no space), not "unlimited" |
| `users[].sso_subject` | string, omitted if not declared | the person's `sub` at the web's identity provider, exactly as git declares it (never from the overlay). Unique across users. usersync gives it no meaning. |
| `groups[].live` | object, omitted if the overlay did not change this group | `{members, owners, readers}`, each `{added: string[], removed: string[]}`: the overlay entries **applied** to this group. The lists above already include them. |
| `users[].status_origin` | `"live"`, omitted otherwise | the overlay, not git, disabled this account |
| `source` | object, only when `overlay:` is configured | what this output was built from |
| `source.roster_sha256` | hex string | sha256 of `roster.yaml` as read |
| `source.overlay_generation` | uint64 | the overlay's `generation`; `0` while the file does not exist |
| `source.issues` | `{kind, group, field, name, detail}[]` | overlay entries **not** applied. `kind` is `dangling`, `redundant` or `invalid`; `field` is `members`, `owners`, `readers` or `status`; `group` is omitted for a user entry, whose `name` is the user. `detail` is prose. |

Also guaranteed: groups and users come out in roster order, and list fields are
`[]`, never `null` — except `shares` and `folders`, which are absent rather than empty. Only entries this installation manages are printed
(out-of-range ids are skipped with a warning on stderr).

Pinned by: `internal/integration` `TestInterfaceRosterOutput`, byte for byte;
`TestInterfaceRosterWithOverlay` and `internal/cmd` `TestRosterView*` for the
overlay fields, `shares` (`TestRosterViewShares`), `folders`
(`TestRosterViewFolders`) and `sso_subject` (`TestRosterViewSSOSubject`).

`roster --annotated` prints the same effective roster as YAML for a person, each
entry commented with its origin (`# git`, `# live · <by> · <at>`) and each git
entry the overlay revoked commented out. It is meant to be shown as it is; its
comments are not an interface and must not be parsed.

History of `schema`:

- `2` (later, compatible): `groups[].folders` added.
- `2` (later, compatible): `groups[].shares[].create` added.
- `2` (later, compatible): `groups[].shares` added.
- `2`: views are only in `<views>`; the legacy location `<groups>/<reader>/<team>`
  is gone, so `views[].path` is always under `paths.views`. The shape is the
  same as `1`.
- `1`: `paths` and `groups[].views`. A view's path was the legacy location until
  `paths.views` was set.

### The live overlay (`overlay:`), written by darak

usersync reads this file and never writes it. JSON (a subset of YAML; decoded
strictly, so an unknown key makes the whole file unreadable):

```json
{ "generation": 42,
  "groups": [ { "name": "team-a",
                "members": [ { "name": "bob", "op": "add", "by": "alice", "at": "2026-12-12T14:03:00+09:00" } ],
                "owners":  [],
                "readers": [ { "name": "team-b", "op": "remove", "by": "root", "at": "…", "reason": "…" } ] } ],
  "users": [ { "name": "dave", "status": "disabled", "by": "root", "at": "…", "reason": "…" } ] }
```

- `generation` (uint64) is bumped by the writer on every write. usersync only
  echoes it (`roster`'s `source`, `watch`'s status file).
- `op` is `add` or `remove`. `users[].status` may only be `disabled`.
- `by`, `at` (RFC 3339) and `reason` are optional and only displayed.
- A name appears once per list. If one is both added and removed, the removal
  wins and the addition is reported `invalid`.
- Absent file: no overlay, generation 0. Present but unreadable or empty: an
  error, never "no overlay".
- There is no `shares` key. Shares are git-only, and a file carrying one is
  unreadable like any other unknown key.

Merge rules (what is applied, what is reported) are in the
[README](../README.md#live-overlay-overlay). Pinned by: `internal/roster`
`TestMergeRules`, `TestMergeRemovalsFirst`, `TestLoadOverlayRejectsWhatIsNotAccess`,
`TestOverlayRefusesShares`.

### `usersync watch --status-dir <dir> --status-name <name>`

After every cycle, successful or not, `watch` replaces `<dir>/<name>.json`
atomically (temp file + rename, mode `0644`):

```json
{ "name": "usersync-smb", "generation": 42, "roster_sha256": "…",
  "at": "2026-12-12T15:00:02+09:00", "ok": true, "error": "", "closed_sessions": ["carol"] }
```

| Field | Meaning |
|---|---|
| `name` | `--status-name` |
| `generation` / `roster_sha256` | the overlay generation and roster of the state **in force**. A failed cycle leaves them at the last applied state (0 / `""` before the first). |
| `at` | RFC 3339, when the cycle ended |
| `ok` / `error` | whether the cycle fully succeeded; `error` is prose, `""` when ok |
| `closed_sessions` | with `--reload-smb`: users whose SMB sessions this cycle ended because their access narrowed. A user who had no session is not listed. `[]` otherwise. |

Pinned by: `internal/cmd` `TestWriteStatus`, `TestCloseNarrowed`.

### `usersync member add|remove <user> <group> [--json] [--members <dir>]` and `usersync apply`

`member` edits `roster.yaml` in place and does **not** apply it. It touches only
the line that declares the membership and keeps comments and layout. It
refuses to write an edit that leaves a roster that does not load or validate,
such as a name the roster does not declare. `apply` converges the system to the
roster. darak runs them in that order.

With `--members <dir>` the roster is split (`render`, below) and `--roster`
names its base. A group that has a member file `<dir>/<group>` is refused, with
the file's path in the message: its members are changed in that file. Any other
group is edited in the base, and the write is refused unless the edited base
still renders with the member files. A `--roster` that is a rendered file is
refused. Without `--members`, nothing differs from the above.

### `usersync render [--base <file>] [--members <dir>] [--check <roster.yaml>]`

Puts a split roster back together: `--base` (default `roster.base.yaml`), an
ordinary roster, plus a directory (default `rosters`) of **member files**, each
named exactly after a group the base declares, no extension, holding that
group's members:

- one account name per line; whitespace around it is ignored;
- blank lines and lines starting with `#` are ignored; nothing may follow a name
  on its line;
- each name valid, declared as a user in the base, and listed once.

A file for an undeclared group, for an `all` group or for a group that has
`members` in the base, anything in the directory that is not a regular file, and
a missing directory are errors. Each names its file, and line where there is
one, and all of them are reported in one run.

Output, on stdout: a header of `#` comment lines whose first line starts with
``# Generated by `usersync render` ``, then the base byte for byte with a
`members` list added to each group that has a file, names in file order. That is
a roster in the same format as any other, with no new key: everything that reads
`roster.yaml` reads it unchanged. Its exact layout is not an interface (only that
it is deterministic: the same input bytes and the same base names of the two
paths give the same output bytes). It is printed only if it loads and validates
as `validate` would with the same config; the overlay is not read.

`--check <file>` prints nothing and exits 0 when `<file>` is byte for byte the
render. When it is not, it prints a unified diff of `<file>` against the render on
stdout, the reason on stderr, and exits non-zero. Any error above exits non-zero
with nothing on stdout, with or without `--check`.

Pinned by: `internal/roster` `TestRender*`, `TestParseMemberFile*`;
`internal/cmd` `TestRenderCommand`, `TestRenderRoundTripsARealisticRoster`,
`TestMemberWithMemberFiles`; `internal/integration` `TestCLIRender`.

### `usersync audit --json`

Compares the roster with what the system resolves (NSS included). It changes
nothing and needs no root. It exits non-zero when there are findings.

```json
{ "users_checked": 0, "groups_checked": 0, "enumerated_users": 0, "enumerated_groups": 0,
  "findings": [ { "kind": "user|group", "name": "", "code": "", "want": 0, "got": 0, "detail": "" } ] }
```

`code` is one of `missing`, `id-mismatch`, `tombstone-live`, `undeclared`,
`collision`. `want`, `got` and `detail` are omitted when they do not apply.

### `usersync export --format csv`

What the system has, not the declaration. The header is fixed:
`type,name,uid_number,gid_number,unix_home_directory,login_shell`. `type` is
`group` or `user`. A group row leaves the uid, home and shell columns empty.

### `usersync passwd <user>`

Prints the user's deterministic initial SMB password, derived from the seed. It
needs only the seed (`--seed-file` or `USERSYNC_SEED`).

## Not part of the interface

- The YAML schema of `roster.yaml` is documented in the README and in
  `proto/usersync/roster.proto`. It is a file people edit, and it can move
  independently of the JSON above. The same goes for `roster.base.yaml` and the
  member files `render` reads.
- Log lines, the wording of messages and `plan`'s text output.
- Anything under `internal/`. Consumers do not import it, and Go stops them.
