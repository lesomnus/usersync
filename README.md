# usersync

Declarative reconciler for SMB-only users and groups. Declare the desired users
and groups in a version-controlled `roster.yaml`; `usersync` converges the system
to that declaration idempotently — creating unix accounts (`useradd`/`groupadd`),
setting SMB-only access (nologin + locked unix password + `smbpasswd`), and
managing group folders — with a strict safety model and no dependencies beyond a
single static Go binary.

See [`plan.md`](./plan.md) for the full design and
[`identity-roadmap.md`](./identity-roadmap.md) for why one password backs both
the web and SMB paths, and what changes when an on-prem AD arrives.

## Model

`roster.yaml` is the single source of truth. The loop is **edit → `plan` → `apply`**.

```yaml
# roster.yaml — desired state
groups:
  - { name: team-a, gid: 10001, description: Perception team, members: [skim] }
users:
  - { name: skim, uid: 3001, full_name: Sunghyun Kim }
  - { name: park, uid: 3004, status: disabled }   # SMB off, home + uid kept
  - { name: oldhand, uid: 3005, status: reserved } # no account; uid burned so it is never reused
```

Membership is declared on the **group**, in `members`, next to `owners` and
`readers` — the group is the one place a team is described. A user in no group's
`members` is home-only. (`groups[].members` names must be declared users; a name
that is not is a refusal to load.)

Ids live in a reserved band: **uid 3000–9999** (users, each with a UPG whose gid
equals its uid) and **gid 10000–19999** (team groups). The band is what a future
on-prem AD has to carry verbatim as RFC2307 `uidNumber`/`gidNumber` — see
[`identity-roadmap.md`](./identity-roadmap.md).

`usersync.yaml` holds operational settings (paths, the managed id window, the
protected id ranges, seed, backend). Both files are decoded **strictly** — an
unknown key is an error, not a silent fallback to the safe-looking default.

`roster.yaml`'s shape is mirrored by
[`proto/usersync/roster.proto`](./proto/usersync/roster.proto) and stays
protojson-compatible. (No codegen is wired up yet; the `gen/` path in its
`go_package` is aspirational.)

## Commands

```
usersync plan            # dry-run: collect state, diff against roster, print actions (no changes)
usersync plan --commands # also print the exact backend commands each action would run
usersync apply           # execute the actions (root; idempotent; never deletes)
usersync export          # print the current managed state as a roster.yaml (bootstrap / drift)
usersync export --format csv    # the RFC2307 id assignments, for seeding a directory
usersync export --format ldif --base-dn 'OU=X,DC=corp,DC=example,DC=com'
usersync audit           # read-only: does what the system resolves match the roster?
usersync explain         # read-only: who can read (or, by a share, write) each folder, and is it actually mounted?
usersync detach <user>   # release the LOCAL account, keep the home (hand the name to AD)
usersync purge <user>    # DANGEROUS: archive home, delete account + UPG, reserve the uid
usersync shares          # print the smb.conf [homes]+[<team>] block from the roster
usersync shares --write  # splice it into smb.conf (testparm-validated, .bak kept); --reload reloads smbd
usersync passwd <user>   # print a user's seed-derived initial SMB password (to deliver / reset to)
usersync validate        # static-check config + roster (no root, no system access) — a CI/pre-commit gate
usersync roster          # print the DECLARED roster as JSON (vs `export`, which scans the system)
usersync roster --annotated  # the effective roster as YAML, each entry commented with its origin (git / live)
usersync watch           # apply now, then again on every roster / overlay / config change (long-running)
usersync watch --reload-smb  # the SMB server's loop: also smb.conf + reload, and close narrowed sessions
usersync member add <user> <team>      # edit team membership IN the roster (no system change)
usersync member remove <user> <team>   #   preserves comments and layout; run `apply` after
usersync render          # a split roster: roster.base.yaml + rosters/<group> → roster.yaml on stdout
usersync render --check roster.yaml    # CI gate: non-zero, with a diff, unless roster.yaml is exactly the render
usersync detach --keep-upg <user>   # recommended form: leaves the UPG so `ls -l` still names the group
usersync config          # print the effective configuration after defaults
usersync version         # print the build stamp
```

Note: `xli` expects flags before positional args, so put every flag ahead of the
positional user, e.g. `usersync passwd --seed-file s user` or `usersync purge --yes <user>`.

Other programs build on what these commands print and on the folders and mounts
`apply` leaves behind. What they may rely on, and the rules for changing it, is
in [`docs/interface.md`](docs/interface.md).

The account backend is auto-detected (`provider: auto`): shadow-utils
(`useradd`), busybox (`adduser`), or BSD `pw` — set `provider:` to pin one.

`--config` is a **root** flag and goes before the subcommand:
`usersync --config alt.yaml plan`. Putting it after (`usersync plan --config …`)
is rejected.

Per-command flags: `--roster`, `--skip-out-of-scope`, `--home-base`,
`--groups-base` on every roster-reading command; `--json` on `plan`/`apply`/`audit`;
`--seed-file` on `plan`/`apply`/`passwd`. A command only accepts a flag it
actually reads — `export --json` is an error, not a no-op.

`detach` also takes `--keep-upg` (keep the user's private group locally),
`--keep-smb` (leave the SMB account alone), and `--yes`. `render` takes
`--base`, `--members`, `--check` and `--skip-out-of-scope` (and no `--roster`);
`member` also takes `--members` (below).

Bootstrapping an already-configured server, then staying declarative:

```sh
usersync export > roster.yaml     # absorb current state (ONE TIME — see below)
usersync plan                     # should show zero actions
$EDITOR roster.yaml               # make changes
usersync plan --commands          # review
usersync apply                    # converge
```

> `export` reads the existing `roster.yaml` to carry forward what no scan can
> see: group descriptions, and `status: reserved` tombstones (a reserved user
> has no account by definition). But `export > roster.yaml` makes the **shell**
> truncate the file before usersync opens it, so that one form still loses them.
> After the initial bootstrap, export somewhere else and diff:
> `usersync export > roster.new.yaml && diff roster.yaml roster.new.yaml`.

### Team owners

A group may declare `owners`: the people allowed to add and remove its members.

```yaml
groups:
  - name: team-a
    gid: 10001
    owners: [skim]
```

This is not a usersync invention. POSIX keeps group administrators in the third
field of `/etc/gshadow`, `gpasswd -A` is what writes them, and an administrator
there can run `gpasswd -a`/`-d` on that group **without being root**. usersync
applies the field, so `getent gshadow` and the roster agree and `plan` reports a
disagreement instead of the roster asserting something nothing enforces. An
on-prem AD later carries the same fact as the group's `managedBy`.

Two things it does not do:

- **The roster still owns the membership list.** An owner who runs `gpasswd -a`
  adds a member, and the next `apply` takes them back out, because
  `groups[].members` is the desired state and apply replaces the set exactly. The
  durable path is an edit to the roster — see `usersync member` below.
- **It grants nothing where users cannot log in.** With `/usr/sbin/nologin` and a
  locked unix password, no member can run `gpasswd` at all, so the gshadow entry
  is a record rather than an access control. The enforcement is whatever front
  end people actually reach.

Every name must be a user declared in the same roster. Only shadow-utils has
gshadow; on busybox and pw the field is reported as unsupported rather than
silently dropped.

### Read-only groups (`readers`)

A group may declare `readers`: other groups whose members may read its folder but
not write it.

```yaml
groups:
  - name: team-a
    gid: 10001
    readers: [team-a-ro]   # members of team-a-ro read team-a, and cannot write it
  - name: team-a-ro
    gid: 10011             # an ordinary group; people join it via users[].groups
```

Mode bits cannot express this — owner, group, other, and no room to split reads
from writes inside one group — so the grant is a **mount**, not something written
on the files. Each reader group gets a read-only, id-mapped bind of the team's
folder in the view namespace, `paths.views`, and a read-only share to reach it
by:

```yaml
paths:
  groups: /srv/data/teams
  views: /srv/data/views      # outside groups and home; needed once any group has readers
```

```
on disk       <groups>/team-a              root:team-a  2770 / 0660   (unchanged)
the view      <views>/team-a-ro/team-a     read-only, team-a's gid mapped to team-a-ro's
its folder    <views>/team-a-ro            root:team-a-ro 0750 — only the group enters, nobody writes
its share     [team-a-ro.read]             read only, @team-a-ro
```

A reader therefore reads by the ordinary group mode bit — the files look like
theirs — and every write is refused by the kernel with `EROFS`. The verdict is
the kernel's, so SMB and the web agree without either being configured for it.
A group name may not end in `.read`.

The reason it is a mount is cost. Written onto the files, declaring a reader had
to reach every file in the tree: on a real share (12.4M files) that was 22
minutes of writes, on the startup path, every time. A mount is one operation
whether the folder holds ten files or ten million.

What follows from that:

- **Readers are not members**, so the team's own folder stays closed to them. If
  the view is missing they are denied, never accidentally admitted.
- **Mounts belong to a mount namespace**, so every container that serves the data
  makes its own. `apply --nss-only` keeps this one action for that reason.
- **They do not survive a reboot**, and do not need to: `apply` remakes them, in
  constant time.
- **A file owned by a reader group is invisible in that group's view** (the
  mapping's destination cannot also be a source). Nothing chgrps to a reader
  group.

`usersync explain <group>` prints who can read a folder and whether each view is
actually mounted — the question `getfacl` used to answer for free, now that the
answer is split between the roster and the mount table.

Views used to be mounted inside the reader group's own folder,
`<groups>/team-a-ro/team-a`, where they shared a namespace with what its members
put there and kept a reader group from having readers of its own. That location
is gone (usersync#13). A config written during the move may still say
`legacy_views: false`; it is accepted and means nothing.

#### Reading everything: `read_all`

A group that should read every folder — an auditor, a backup operator — says so
once instead of being added to every team's `readers`:

```yaml
groups:
  - name: all-teams-reader
    gid: 10030
    read_all: true          # a reader of every other group, new ones included
  - name: wed-test
    gid: 10026
    read_all_exempt: true   # but not this one
```

It is the same read-only view a declared reader gets, one per folder, and it
reaches every group except itself, those open to the world already
(`anonymous`), and those marked `read_all_exempt`. Naming a `read_all` group in a
`readers` list it reaches anyway is refused as redundant. `roster` lists it in
the `readers` of every folder it reaches, as `all` is resolved into `members`.

Like any reader, it needs `paths.views`.

### Lending a folder: `shares`

Sometimes one team has to work in a subfolder of another's for a while. Moving
the folder into a joint team breaks every path that names it and has to be
undone afterwards, so instead the team that owns it **lends** it (usersync#35):

```yaml
groups:
  - name: team-a
    gid: 10001
    shares:
      - path: proj            # <groups>/team-a/proj — relative to team-a's folder
        to: team-b            # a declared group, not team-a itself
        at: collab/proj       # <groups>/team-b/collab/proj — relative to team-b's folder
        until: 2027-03-31     # optional: the last day, inclusive, in the server's time zone
        create: true          # optional: make <groups>/team-a/proj if it does not exist
  - name: team-b
    gid: 10002
```

The grant is the reader view's mount without `ro`, narrowed to the subfolder:

```
lent      <groups>/team-a/proj            on disk, unchanged
mounted   <groups>/team-b/collab/proj     rw, id-mapped: team-a's gid shows as team-b's,
                                          every other id as itself (team-b's own gid is not a source)
```

team-b's members read and write it by the group bits, in their own folder, over
SMB and the web alike; what they create lands on disk as **team-a's** (the
mapping runs backwards, and setgid inheritance carries team-a's gid). Nothing in
the lent tree is chowned, chmodded or walked — lending, keeping and ending a
share each cost one mount operation, whatever the folder holds.

- **The mountpoint** is created if missing (`2770 root:team-b`, and so is any
  missing directory on the way). If `at` already exists it must be an empty
  directory: a non-empty one is not mounted over — that would hide team-b's
  files — and is reported as `share-blocked` (a notice, not a failure), as is a
  `path` that does not exist. A symbolic link anywhere in either path also
  blocks the share: mount(8) follows links, and both trees are written by people.
- **`create: true`** (default false, usersync#39) makes a missing `path` instead
  of blocking on it: the folder, and any missing directory on the way inside
  team-a's folder, is made as team-a's team folder is — `root:team-a`, the mode
  that group's folder has (`2770`, or `2775`/`2777` when team-a is
  `anonymous`), setgid included — and then mounted as usual. `plan` shows it as
  `create-share-source team-a/proj` before the `mount-share`. A directory that
  already exists is never chowned or chmodded, nothing is walked, and a link on
  the way still blocks it. Both pods may make it (`--nss-only` too); a `mkdir`
  that finds it already made takes it as it is. team-a's own folder is not made
  this way: it is the group folder.
- **Blocked shares are retried:** while any share is left blocked (a missing
  `path` without `create`, a non-empty `at`, a link), `watch` runs its cycle
  again every minute, apart from file changes, until none is — so a folder made
  or files moved by hand are picked up without a restart. Never more often than
  that: every cycle pushes the next retry a minute past itself.
- **Ending it** — `until` passing, or the entry leaving the roster — is a lazy
  unmount (`umount -l`): new lookups stop at once, SMB's included, and a file
  already open keeps working until closed. The (empty) mountpoint stays. `watch`
  cycles at the earliest coming `until`, so a share ends at its instant (within
  `--interval`), not at the next unrelated change. A share found mounted that no
  entry declares — removed while nothing ran — is taken down on the next cycle:
  a read-write id-mapped mount inside a team folder is something only usersync
  makes.
- **Every pod that serves the data** makes its own, as views: `apply --nss-only`
  and `watch --nss-only` keep the share actions.
- **Validation** refuses the roster on: a `path`/`at` that is empty, absolute,
  not clean, or has a `.`, `..` or `.trash` component; `to` undeclared, the giver
  itself, or `anonymous` (its folder is open to the world, and the lent folder
  would be too); an `at` whose first component is a group name (where a legacy
  reader view would be); two shares of one group whose `path`s nest (the same
  folder twice included); two shares into one group whose `at`s nest; and a
  group's lent `path`s nesting with the `at`s it receives (an id-mapped tree
  cannot hold another). An `all` group may receive a share; an `anonymous` group
  may lend one.
- **A team that receives a share and has readers:** the kernel will not id-map
  a tree that holds an id-mapped mount, so a view of team-b cannot be made while
  a share is mounted in it. When a view of team-b is to be mounted, apply takes
  team-b's received shares down first and remounts them after, in the same run.
  The view does not contain the share: lent to a team is not lent to its readers.
- Shares are **git-only**. The live overlay refuses the key.

`plan` shows `create-share-source` / `mount-share` / `unmount-share` /
`share-blocked`, `explain` lists what a group lends and is lent and whether each
is mounted here, and `roster` prints `shares` with `until` resolved to the
instant it ends (and `"create": true` when set)
([docs/interface.md](./docs/interface.md)).

### A folder another team writes: `folders`

A folder everybody may read (`anonymous: read`) is written by its members only.
When one team should keep one subfolder of it up to date, listing that whole
team among the members gives them the rest of the folder too, and the list has
to be kept in step with the team by hand. Instead the folder is given to the
team (usersync#54):

```yaml
groups:
  - name: public
    gid: 19999
    anonymous: read
    members: [alice]
    folders:
      - path: reports         # <groups>/public/reports — relative to public's folder
        group: team-a         # is root:team-a, with public's folder mode (2775)
  - name: team-a
    gid: 10001
    members: [bob, carol]
```

Nothing is mounted. The grant is the directory's own group: team-a's members
write `reports` by the group bits, over SMB and the web alike, setgid carries
team-a's gid to whatever is made inside, and everybody else goes on reading it
as they read the rest of `public`. Who may write follows team-a's membership
from then on, with nothing more to edit here.

- **A missing folder is made** (`root:team-a`, `2775`; any missing directory on
  the way is `public`'s).
- **A folder that already holds things is handed over, once.** A directory
  inside that still belongs to `public` is of no use to team-a, so when the
  folder's group is not the declared one, every entry inside that has the
  folder's current group is given the new one — the folder itself last — and
  nothing else is touched: not the owning user, not a mode, not an entry of some
  third group. Links are re-owned themselves and never followed, and the walk
  stays on one filesystem. `plan` shows `ensure-folder public/reports` with the
  reason; after that the folder costs one `lstat` a run.
- **Blocked** when a symbolic link, or something that is not a directory, is on
  the way or in its place: `folder-blocked`, a notice. `watch` tries again every
  minute, as it does for a blocked share.
- **Removing the entry leaves the folder as it is** — still team-a's. To give
  it back, declare `group: public`: the same hand-over, the other way.
- **Only on an `anonymous: read` group.** Under a private folder team-a could
  not get past the parent directory; that case is a share, above. Under
  `anonymous: write` everybody writes already.
- **Validation** also refuses: a `path` that is empty, absolute, not clean, or
  has a `.`, `..` or `.trash` component; an undeclared `group`; two folders of
  one group that nest; and a folder that nests with a folder the group lends or
  a place it receives a share.
- **Where it runs:** on the pod that applies the shared tree. `--nss-only`
  drops the folder actions; the result is on the shared volume either way.
- Folders are **git-only**. The live overlay refuses the key.

`explain` lists the folders a group gives and the ones it owns, and whether each
is as declared here; `roster` prints `folders`
([docs/interface.md](./docs/interface.md)).

### Editing membership from a program

`usersync member` is for callers that are not a person — a web UI, a script. It
edits `roster.yaml` through the document's syntax tree rather than by decoding
and re-encoding it, so comments, blank lines and `members: [alice, bob]` flow style
all survive and a membership change shows up as **one changed line**. Decoding
and re-encoding the shipped roster rewrites 17 of its 46 lines, which is not
data loss but is the difference between a reviewable change and a file that
says everything changed.

The edited roster is loaded and validated **before** it is written, so an edit
that would make the roster unloadable is refused rather than saved — otherwise a
bad call would be discovered at the next boot, by a server that will not start.

It changes the declaration only. `usersync apply` still converges the system,
which leaves room for `plan` in between exactly as there is for a hand edit.

One caveat, once: the printer emits a single space before a trailing comment, so
the first machine write re-aligns hand-aligned inline comments. Subsequent
writes do not.

### Splitting the roster: `render`

`roster.yaml` is one file, so whoever may change a team's members may also change
every account and uid in it, under the same review. To give each team its own
file — and its own CODEOWNERS line — the roster can be kept in parts and
**rendered** into the one file the servers read (usersync#42):

```
roster.base.yaml    accounts and uids, profiles, groups and gids, owners, readers,
                    shares, every permission-like field — the central part
rosters/<group>     that group's members, one account name per line
roster.yaml         generated: usersync render --base roster.base.yaml --members rosters
```

```yaml
# roster.base.yaml
groups:
  - { name: rl,        gid: 10014, readers: [rl-reader] }   # members: rosters/rl
  - { name: rl-reader, gid: 10033 }                         # members: rosters/rl-reader
  - { name: dev-resources, gid: 10025, all: default }       # an `all` group: no file
```

```
# rosters/rl
aswin.nahrendra
donghu.kim
# 2026-12: joined for the collaboration
kiyoung.song
```

**Pods keep reading a single `roster.yaml`.** Rendering happens where the files
are edited — in CI — and its output is an ordinary roster with no new key, so
`apply`, `watch`, `roster`, the live overlay and darak are unchanged, and an
older usersync reads it as well. `roster.base.yaml` is an ordinary roster too:
the groups whose members moved are declared without `members`.

The rules, each a refusal that names the file and line:

- **A file's name is a group's name**, exactly, without an extension, and the
  group must be declared in the base. The directory holds member files only: any
  other file, a subdirectory or a link is an error. It must exist.
- **One name per line.** Whitespace around it is ignored, and so are blank lines
  and lines starting with `#` (a comment cannot follow a name on its line). Each
  name must be a valid name, a user the base declares, and listed once.
- **A group's members are in one place.** A member file for a group that also has
  `members` in the base (even `[]`) is an error, and so is one for an `all`
  group. A group without a file keeps its `members` in the base, so groups can
  move one at a time; with no files at all the render is the base plus the header.
- A member file can only say who is in its group — there is no room in the format
  for anything else. A group that reaches other teams' data (`read_all`, or one
  named in someone's `readers` or `shares`) should still have its file owned by
  whoever owns the base; that is the deployment's CODEOWNERS.

What `render` prints is the base **byte for byte** — comments, blank lines, the
padding inside `{ … }` — with `members` added to each group that has a file, in
the file's order, under a header that says the file is generated and from what.
The list takes the style of the group it goes into: a one-line `{ … }` group gets
`members: [a, b]` before its closing brace and stays one line; a block group gets
a block list, one name per line, so a change to a long team is one line of
roster.yaml's diff. The same inputs always give the same bytes (the header names
the sources by their base names, so how the paths were spelt does not matter).

The result is checked as `validate` checks a roster, with the config —
strict load, names and ids, the id windows, references, `paths.views` — and
nothing is printed unless it passes. The live overlay is not read: it is merged
on the server, over whatever `roster.yaml` it is given.

`--check roster.yaml` is the PR gate: it renders, compares, and exits non-zero
with a short diff (on stdout; the reason on stderr) unless the file is exactly the
render — or if any rule above fails. A push workflow then renders and commits
`roster.yaml` whenever the base or a member file changes. To go back, stop the
workflow and edit `roster.yaml` directly again.

`usersync member` edits a roster in place, which for a split roster would be
overwritten by the next render. Given the directory, `member --members rosters
--roster roster.base.yaml …` edits the base for a group still declared there,
and **refuses** a group that has a member file, naming the file to edit instead
(a `--roster` that is itself a rendered file is refused too). Without
`--members` it behaves as before.

## Live overlay (`overlay:`)

Every change through git takes a commit, a sync and a rollout before `watch`
sees it — tens of seconds to minutes, which is too slow for "take this person's
access away now". So the roster has a second, much smaller layer:

```
roster.yaml (git)       declaration — accounts, groups, uid/gid. Only here.
  ⊕ roster.live.json    overlay — access only, written by darak
  = effective roster    what usersync applies
```

`overlay: <path>` in `usersync.yaml` turns it on (a relative path is relative to
the working directory, like `roster.yaml`). Every command that reads the roster —
`roster`, `plan`, `apply`, `audit`, `explain`, `shares`, `validate`, `watch` —
reads the effective roster, through one merge. Unset, or set to a file that does
not exist yet, is the roster alone, exactly as before.

```json
{ "generation": 42,
  "groups": [ { "name": "team-a",
      "members": [ { "name": "bob",   "op": "add",    "by": "alice", "at": "2026-12-12T14:03:00+09:00" },
                   { "name": "carol", "op": "remove", "by": "root",  "at": "2026-12-12T15:00:00+09:00", "reason": "left" } ],
      "owners": [], "readers": [ { "name": "team-b", "op": "add", "by": "root", "at": "…" } ] } ],
  "users": [ { "name": "dave", "status": "disabled", "by": "root", "at": "…", "reason": "…" } ] }
```

What it may do, and nothing else:

| | git | overlay |
|---|:---:|:---:|
| create users and groups; uid/gid, names, profile, quota, home | ✓ | ✗ |
| **add** to `members` / `owners` / `readers` | ✓ | ✓ |
| **remove** from `members` / `owners` / `readers` (including what git granted) | ✓ | ✓ |
| **disable** an account | ✓ | ✓ |
| re-enable a disabled or reserved account | ✓ | ✗ — only git |
| `anonymous`, `all`, `read_all` | ✓ | ✗ |

The overlay wins over git for access, because an urgent revocation must not wait
for a commit. Status only narrows. Anything else — `gid`, `anonymous`, a status
other than `disabled`, a misspelled key — makes the file unreadable (it is
decoded strictly, like the roster).

How it is merged:

1. `roster.yaml` loads and validates as always; a failure there is fatal as always.
2. Removals (`remove`, `disabled`) apply first, all of them. A removal only
   narrows access, so it is always valid.
3. Additions apply one at a time, and the roster is validated after each. One
   that fails is reverted and reported; the rest still apply.
4. Entries that are not applied are reported as `issues` (in `roster`'s JSON,
   as warnings on stderr elsewhere): `dangling` (names a group or user the roster
   does not declare), `redundant` (git already says so), `invalid` (anything the
   overlay may not do, or an addition that failed validation).

An overlay that exists but cannot be read is **not** treated as absent: that
would lift every revocation in it. Commands fail; `watch` keeps the last state it
applied and says so.

It never writes onto files. What an entry changes is a group membership, a
gshadow line, a view mount or a tdbsam flag: the cost is per entry, not per file.
Losing the whole overlay loses only the access granted on the web — every account
and every file owner is in git.

`usersync roster` then prints the effective roster, with `groups[].live` (what
the overlay added and removed), `users[].status_origin: "live"` and a `source`
block (`roster_sha256`, `overlay_generation`, `issues`); see
[`docs/interface.md`](docs/interface.md). `usersync roster --annotated` is the
same for a person:

```yaml
# roster.yaml sha256:… · overlay generation 42
groups:
  - name: team-a
    gid: 10001            # git
    members:
      - alice             # git
      - bob               # live · alice · 2026-12-12 14:03
      # - carol           # git, revoked by live · root · 2026-12-12 15:00 · left
```

### `watch`

`usersync watch` applies the roster, then polls `roster.yaml`, the overlay and
`usersync.yaml` (every `--interval`, default 2s) and applies again on a change.
A change that does not load leaves the last good state in force.

- `--status-dir <dir> --status-name <name>` writes `<dir>/<name>.json` after every
  cycle, atomically, whether it succeeded or not:
  `{ "name", "generation", "roster_sha256", "at", "ok", "error", "closed_sessions" }`.
  On a failed cycle `generation` and `roster_sha256` stay those of the state
  still in force. This is how the overlay's writer knows a write has taken
  effect on each pod.
- `--reload-smb` (the SMB server) also rewrites smb.conf and reloads smbd, and
  **ends the SMB sessions of users whose access narrowed**. smbd fixes a user's
  groups when a session is set up, so a member removed from a team keeps reaching
  its folder over an open session until the client reconnects. After each apply,
  watch compares the effective roster with the one it applied before; anyone who
  reaches some folder less far than before (write → read → nothing, counting
  reader groups and `read_all`) or is no longer active has their smbd connection
  shut down (`smbstatus --json` to find the process, `smbcontrol <pid> shutdown`
  to end exactly it). The client reconnects with the new groups. Not on the first
  cycle, not with `--nss-only`. Who was closed is in `closed_sessions`; a close
  that fails is retried on the next cycle.
- A share's `until` is a moment, not a file change, so watch also cycles when the
  earliest coming one passes. If the roster does not load at that moment, the
  last good roster is applied again: it includes the date its share ends.

## Lifecycle (`status`) and uid reuse

Don't delete a user to offboard them — deleting frees the uid, and reusing a uid
later hands the old owner's files (by numeric uid) to a new person. Instead keep
the entry and set its `status`:

| status               | account        | SMB      | home | uid reserved |
| -------------------- | -------------- | -------- | ---- | ------------ |
| `active` (default)   | present        | enabled  | kept | yes          |
| `disabled`           | present, locked| disabled | kept | yes          |
| `reserved`           | none           | none     | —    | yes          |

Uniqueness of names and uids is enforced across all statuses, so a `reserved`
tombstone permanently blocks its uid from reuse.

## Whose account it is (`sso_subject`)

A web front end that signs people in with a company identity provider (darak)
has to decide which account a signed-in person is. usersync does not decide it
and does nothing with the answer; it only carries it:

```yaml
users:
  - { name: skim, uid: 3001, sso_subject: 01a08b1a-3bb3-8fbb-9102-f4c0ebcc253c }
```

`sso_subject` is the provider's `sub` for this account's person. It is optional,
written as the provider gives it (one line, no whitespace, at most 255 bytes),
and no two users may share one, whatever their status. It is declared in git and
nowhere else: the live overlay cannot set it, just as it cannot set a uid.
`usersync roster` prints it (docs/interface.md); what it means is the
consumer's — darak's is in its own docs.

The key is strict like every other, so every usersync that reads the roster —
the web tier's and the SMB tier's — has to know it before a roster that uses it
lands.

## After a directory takes over: `mode: audit`

Setting `mode: audit` in `usersync.yaml` says the accounts belong to something
else now. `apply` and `purge` refuse — an apply would try to recreate what the
directory owns — while `detach` and `shares` stay available, because releasing
local ownership moves *towards* that state and smb.conf is not an account.

What usersync keeps doing is the part nothing else does: the roster is still the
ledger of which number belongs to whom, and `usersync audit` checks that the
directory agrees with it. It is read-only, needs no root, and exits non-zero on
any disagreement, so it runs from cron:

```
AUDIT (roster vs. what the system resolves)
  ✗ group team-a           declared 10001, but resolves to 19999 — files stay on 10001
  ✗ user  ghost            declared 3009, but the name does not resolve
  ✗ user  intruder         resolves to 3007 inside the managed band but is not in the roster
  ✗ user  park             declared 3004, but resolves to 100042 — files stay on 3004
Summary: 4 users, 1 groups checked — 4 findings
         (undeclared/collision checks saw 5 users and 4 groups in the enumeration)
```

It also reports a reserved tombstone that has come back to life, and two names
that resolve to the same number — neither of which the roster's own uniqueness
check can see, because it validates what is *declared*, not what the directory
*answers*.

Declared entries are checked with a **keyed** lookup (one `getent passwd <name>`
each), because winbind does not enumerate domain accounts unless
`winbind enum users = yes` — reading them out of the enumeration would report
every handed-over user as missing. The undeclared/collision sweep necessarily
does come from the enumeration, so it sees local accounts and not the directory;
the run prints how many names that was, so a clean result is not read as proof
that nothing else is out there.

## Carrying the numbers into a directory

Files are owned by a numeric uid, and on a snapshotting filesystem the historical
ones cannot be chown'd at all — so if a directory service invents its own numbers
when it takes over, every snapshot ends up pointing at an identity that no longer
matches. `export --format csv|ldif` renders the assignments already in use so
they can be seeded into AD's RFC2307 `uidNumber`/`gidNumber` attributes instead,
which makes the handover a no-op for every file:

```sh
usersync export --format csv > ids.csv
```
```powershell
Import-Csv ids.csv | Where-Object type -eq 'group' |
  ForEach-Object { Set-ADGroup $_.name -Replace @{gidNumber=[int]$_.gid_number} }
Import-Csv ids.csv | Where-Object type -eq 'user'  |
  ForEach-Object { Set-ADUser  $_.name -Replace @{uidNumber=[int]$_.uid_number; gidNumber=[int]$_.gid_number} }
```

CSV identifies accounts by name (`sAMAccountName`) and lets PowerShell resolve
the DN; LDIF has to build one, and assumes each account's CN equals its name,
which AD does not guarantee. Prefer CSV unless you have checked. Reserved
tombstones are skipped by both — they have no account to seed, and their uids
stay blocked by the reservation of the whole band.

## Handing a user over to a directory service

`detach` is the migration counterpart of `purge`: it deletes the local unix
account, its UPG and its tdbsam entry, but leaves the home directory and every
file in it alone, so winbind/AD can answer for that name instead. It refuses
unless the roster still declares the user — that entry keeps the uid reserved and
makes the step reversible, since `usersync apply` recreates the local account.

After releasing the account it looks the name up again and **fails** if it now
resolves to a different uid: the files are owned by a number, so a name that
comes back pointing somewhere else means the data and the identity have come
apart. See [`identity-roadmap.md`](./identity-roadmap.md).

## Safety

- **Protected ids are untouchable**: any uid/gid below `system_floor` (default and
  minimum **1000** — it can be raised but never lowered) or inside a `protect`
  range is never created, modified, disabled, or deleted, and declaring one is a
  hard error.
- **`apply` never deletes** — absence from the roster disables SMB (home kept).
  Deletion happens only via `purge`.
- **Out-of-scope entries** (neither managed nor protected) are refused by default;
  `on_out_of_scope: skip` / `--skip-out-of-scope` warns and skips them instead.
- **Passwords** are seed-derived and set only at creation, so a user's own change
  is preserved. The seed is never stored in the roster (`seed.secret` or
  `USERSYNC_SEED`).

## Build & test

```sh
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o usersync .   # static binary
go build ./...          # compile check
go test ./...           # the pure core (idrange/reconcile/roster/secret) needs no root
```

CI publishes two images on every push to main: `ghcr.io/lesomnus/usersync` (the
binary) and `ghcr.io/lesomnus/usersync-smb` (the SMB file server,
`deploy/smb-server`). Each carries a CycloneDX SBOM of its linux/amd64 image
([lesomnus/sbom-attach](https://github.com/lesomnus/sbom-attach)) — the Debian
packages and the Go modules, with their licenses — as a plain referrer and as a
cosign attestation signed keylessly by `ci.yaml` on `main`:

```sh
oras discover ghcr.io/lesomnus/usersync-smb@sha256:…     # the referrer
cosign verify-attestation --type cyclonedx \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/lesomnus/usersync/.github/workflows/ci.yaml@refs/heads/main \
  ghcr.io/lesomnus/usersync-smb@sha256:…
```

## License

Apache-2.0 — see [LICENSE](./LICENSE).
