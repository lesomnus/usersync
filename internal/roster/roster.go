// Package roster defines the declared desired state (users and groups) and its
// YAML loading and validation. It mirrors proto/usersync/roster.proto and is
// kept protojson-compatible: snake_case keys, and a lowercase Status enum.
package roster

import (
	"fmt"
	"slices"
	"strings"
)

// Status is the lifecycle of a user entry. The zero value is Active, so an
// omitted `status` key means active (see plan.md §4 "생명주기"). Whatever the
// status, an entry's presence keeps its uid+name reserved from reuse.
type Status int

const (
	// Active: account exists, SMB enabled.
	Active Status = iota
	// Disabled: account + home kept, SMB disabled (reversible); uid stays reserved.
	Disabled
	// Reserved: no managed account; uid + name reserved to block reuse (tombstone).
	Reserved
)

func (s Status) String() string {
	switch s {
	case Active:
		return "active"
	case Disabled:
		return "disabled"
	case Reserved:
		return "reserved"
	default:
		return fmt.Sprintf("Status(%d)", int(s))
	}
}

// ParseStatus maps a YAML scalar to a Status. Empty and "active" both map to
// Active so the field is optional.
func ParseStatus(s string) (Status, error) {
	switch strings.TrimSpace(s) {
	case "", "active":
		return Active, nil
	case "disabled":
		return Disabled, nil
	case "reserved":
		return Reserved, nil
	default:
		return Active, fmt.Errorf("invalid status %q (want active|disabled|reserved)", s)
	}
}

// UnmarshalYAML implements goccy's BytesUnmarshaler so `status: disabled` parses
// directly to the enum.
func (s *Status) UnmarshalYAML(b []byte) error {
	// A plain scalar arrives unquoted, but be defensive about quoting.
	raw := strings.Trim(strings.TrimSpace(string(b)), `"'`)
	v, err := ParseStatus(raw)
	if err != nil {
		return err
	}
	*s = v
	return nil
}

// MarshalYAML implements goccy's BytesMarshaler so a Status encodes as its
// lowercase name (matching the proto enum value).
func (s Status) MarshalYAML() ([]byte, error) {
	return []byte(s.String()), nil
}

// Anonymous is the level of unauthenticated ("anonymous") access a group's
// folder grants over the web. The zero value is AnonNone, so an omitted
// `anonymous` key means the folder is private to its members and readers.
//
// It governs one thing only: the folder's "other" (world) permission bits, the
// third mode class. AnonNone leaves them closed (2770); AnonRead opens read+
// traverse (2775); AnonWrite opens read+write (2777, a fully public folder).
// The kernel then enforces the result over every path — the web's anonymous
// helper reaches exactly the world-accessible folders and nothing else, and a
// logged-in roster user reaches them the same way an ordinary "other" would.
//
// SMB is deliberately NOT widened to guests: an anonymous folder stays
// `guest ok = no`, so the anonymous (non-account) identity has no way to mount
// it — anonymous access is web-only — while any roster user can still mount it
// because the open "other" bits admit them (smbconf.go).
type Anonymous int

const (
	// AnonNone: no anonymous access; folder is 2770 (members write, readers read).
	AnonNone Anonymous = iota
	// AnonRead: anyone, even not signed in, may READ the folder (2775, o+rx).
	AnonRead
	// AnonWrite: anyone may READ and WRITE — a fully public folder (2777, o+rwx).
	AnonWrite
)

func (a Anonymous) String() string {
	switch a {
	case AnonNone:
		return "none"
	case AnonRead:
		return "read"
	case AnonWrite:
		return "write"
	default:
		return fmt.Sprintf("Anonymous(%d)", int(a))
	}
}

// ParseAnonymous maps a YAML scalar to an Anonymous. Empty and "none" both map
// to AnonNone so the field is optional.
func ParseAnonymous(s string) (Anonymous, error) {
	switch strings.TrimSpace(s) {
	case "", "none":
		return AnonNone, nil
	case "read":
		return AnonRead, nil
	case "write":
		return AnonWrite, nil
	default:
		return AnonNone, fmt.Errorf("invalid anonymous %q (want none|read|write)", s)
	}
}

// UnmarshalYAML implements goccy's BytesUnmarshaler so `anonymous: read` parses
// directly to the enum.
func (a *Anonymous) UnmarshalYAML(b []byte) error {
	raw := strings.Trim(strings.TrimSpace(string(b)), `"'`)
	v, err := ParseAnonymous(raw)
	if err != nil {
		return err
	}
	*a = v
	return nil
}

// MarshalYAML encodes an Anonymous as its lowercase name.
func (a Anonymous) MarshalYAML() ([]byte, error) {
	return []byte(a.String()), nil
}

// FolderPerm is the directory mode a group's folder must have for this level,
// with the setgid bit folded in as 0o2000 (matching state.Group.FolderPerm, so
// the reconciler compares desired against observed directly). Only the "other"
// nibble changes with the level; owner and group stay rwx/rwx.
func (a Anonymous) FolderPerm() uint32 {
	switch a {
	case AnonRead:
		return 0o2775
	case AnonWrite:
		return 0o2777
	default:
		return 0o2770
	}
}

// All selects a whole cohort as a group's membership, instead of naming each
// account in `members`. `all: true` is every active user; `all: <profile>` is
// every active user whose EFFECTIVE profile is that name — a user with no
// `profile:` counts as "default", so `all: default` is exactly the users who
// inherit the default policy.
//
// It is inclusion by cohort, never subtraction. POSIX has no "everyone except X"
// and neither does this: "non-intern" is expressed positively as `all: default`
// (the default-profile cohort), not as an exclusion of the intern profile. The
// zero value is not an `all` group.
type All struct {
	Everyone bool   // all: true
	Profile  string // all: <profile-name>
}

// IsSet reports whether this is an `all` group at all.
func (a All) IsSet() bool { return a.Everyone || a.Profile != "" }

// IsZero lets goccy honour `omitempty` on a non-`all` group.
func (a All) IsZero() bool { return !a.IsSet() }

// UnmarshalYAML accepts `all: true`/`all: false` (a bool → every active user) or
// `all: <profile>` (a string → that profile's cohort).
func (a *All) UnmarshalYAML(unmarshal func(any) error) error {
	var raw any
	if err := unmarshal(&raw); err != nil {
		return err
	}
	switch v := raw.(type) {
	case bool:
		a.Everyone = v
	case string:
		switch s := strings.TrimSpace(v); s {
		case "", "false":
			// not an `all` group
		case "true":
			a.Everyone = true
		default:
			a.Profile = s
		}
	default:
		return fmt.Errorf("all must be a bool (every user) or a profile name, got %T", raw)
	}
	return nil
}

// MarshalYAML encodes `all` back to true / false / <profile>.
func (a All) MarshalYAML() ([]byte, error) {
	switch {
	case a.Everyone:
		return []byte("true"), nil
	case a.Profile != "":
		return []byte(a.Profile), nil
	default:
		return []byte("false"), nil
	}
}

// Group is a shared (team) group and its backing folder.
type Group struct {
	Name        string `yaml:"name"`
	GID         uint32 `yaml:"gid"`
	Description string `yaml:"description,omitempty"`

	// Owners are the group's administrators — the people who may add and remove
	// its members.
	//
	// Not an invention: POSIX already has this, in the third field of
	// /etc/gshadow, and `gpasswd -A` is what sets it. An administrator there can
	// run `gpasswd -a`/`-d` on that group WITHOUT being root, which is exactly
	// the delegation being declared. usersync applies it, so the roster and the
	// system can be compared (`usersync audit`) instead of the roster asserting
	// something nothing enforces.
	//
	// Where the users have /usr/sbin/nologin and a locked unix password, no
	// member can run gpasswd, so the gshadow entry is a RECORD rather than an
	// access control — enforcement is whatever front end people actually reach.
	// It is still worth writing where POSIX keeps it: `getent gshadow` then
	// agrees with the roster, and an on-prem AD carries the same fact as a
	// group's `managedBy`.
	//
	// Only shadow-utils has gshadow. busybox and pw have no equivalent, so this
	// is reported as unsupported on those backends rather than silently dropped.
	//
	// Note what it does NOT change: the roster still owns the membership list.
	// An administrator who runs `gpasswd -a` adds a member, and the next
	// `usersync apply` takes them back out, because `users[].groups` is the
	// desired state and apply replaces the set exactly. The delegation is real
	// but the durable path is an edit to this file — which is what
	// `usersync member` is for.
	Owners []string `yaml:"owners,omitempty"`

	// Readers are OTHER groups whose members may READ this group's folder but
	// not write it. Each name must be a group declared in the same roster;
	// membership in a reader group is expressed the ordinary way, through
	// `users[].groups`, so nothing new manages people.
	//
	// It is groups rather than a list of users on purpose. mode bits have three
	// classes — owner, this group, other — with no room to split "writes" from
	// "reads" inside one group, and opening `other` would publish the folder to
	// everyone.
	//
	// The split is made by a MOUNT rather than by anything written on the files:
	// each reader group gets a read-only, id-mapped bind of this folder in the
	// view namespace (<views>/<reader>/<this group>), and the mapping makes the
	// folder's gid appear to be the reader's own. So a reader reads by the
	// ordinary group mode bit, and every write is refused by the kernel with
	// EROFS — over the web path and SMB alike, exactly as the mode bits are
	// (nas-design.md ADR-1).
	//
	// That it is a mount and not a file attribute is the point: declaring a
	// reader costs one mount whether the folder holds ten files or ten million.
	// Writing the grant onto the files instead meant touching every one of them,
	// which on a real share (12.4M files) took 22 minutes of writes and could
	// not be done inside any startup budget.
	//
	// Two consequences worth knowing before declaring one:
	//
	//   - A reader is NOT a member of this group, so the team's own folder stays
	//     closed to them. Reaching it through the view is the only way in, and
	//     failing to make the view denies access rather than granting it.
	//   - The mapping's destination is the reader's gid, so a file on disk owned
	//     BY the reader group is not visible through the view. Nothing chgrps to
	//     a reader group, and nothing should.
	//
	// This does NOT reopen the self-service-sharing non-goal. That was refused
	// for the group explosion of granting arbitrary user sets access to
	// arbitrary folders — O(2^n). A reader group per team is O(teams): a second
	// named axis on a team that already exists, not an arbitrary combination.
	Readers []string `yaml:"readers,omitempty"`

	// Anonymous opens this group's folder to unauthenticated web visitors. See
	// the Anonymous type. `read` makes it world-readable (any roster user OR an
	// anonymous web visitor may read; roster members still gate writes), `write`
	// makes it fully public (anyone may read and write). It is web-facing access
	// via open "other" bits, NOT an SMB guest share — the anonymous identity can
	// never mount over SMB. A reader group and anonymous access are mutually
	// exclusive (load.go): a read-only reader is meaningless on a folder already
	// open to the world.
	Anonymous Anonymous `yaml:"anonymous,omitempty"`

	// Members are the accounts on this team — the membership, declared on the
	// group where owners and readers already live. Each name must be a user
	// declared in the same roster; a name that is not is a refusal to load, the
	// same as an undeclared owner. Membership is read and written here, not on the
	// user: `groups[].members` is the desired set, and apply reconciles each named
	// account's supplementary groups to match (usermod -G). A user in no group's
	// members is home-only. Mutually exclusive with All (which IS every user).
	Members []string `yaml:"members,omitempty"`

	// All, when true, makes this group contain EVERY active managed user, without
	// listing each in `members`. usersync maintains the membership: an account
	// added to the roster joins automatically, one disabled or reserved leaves. It
	// is the counterpart of Anonymous, on the other side of the
	// anonymous line — where Anonymous opens the folder's "other" bits to the
	// world (the nobody identity included), an `all` group is a real POSIX group
	// nobody is in, so used as a reader it grants read to every signed-in user and
	// to no anonymous visitor. That distinction cannot be a mode bit (there is no
	// "other except nobody"), which is why it is a group.
	//
	// The point is to name "everyone" once. `readers: [staff]` on any folder, with
	// staff declared `all: true`, is read for all registered users with no
	// per-user upkeep — the tedious alternative being to add the group to all of
	// them by hand and to remember every new hire. The group is otherwise ordinary
	// (it has a gid and a folder of its own), so its folder doubles as a
	// company-wide shared space, or is simply left unused.
	All All `yaml:"all,omitempty"`

	// ReadAll makes this group a reader of every other group, including the ones
	// declared later, without naming it in each one's `readers` (usersync#13). It
	// is how "may read everything" is said once: an auditor, a backup operator.
	// The grant is the same read-only view as a declared reader's.
	//
	// It skips groups whose folders are open to the world already (`anonymous`),
	// groups that opt out with ReadAllExempt, and itself. Naming a read_all group
	// in a `readers` list it would reach anyway is refused as redundant; on an
	// exempt group it is how that group is still shared with it.
	ReadAll bool `yaml:"read_all,omitempty"`

	// ReadAllExempt keeps read_all groups out of this group's folder, for a folder
	// that must not be read by everything that reads everything: a test fixture
	// whose access is the thing under test, say.
	ReadAllExempt bool `yaml:"read_all_exempt,omitempty"`

	// Shares lend subdirectories of this group's folder to other groups,
	// read-write, by an id-mapped mount — see Share (usersync#35).
	Shares []Share `yaml:"shares,omitempty"`

	// Folders are subdirectories of this group's folder that another group
	// owns and writes, where they are — see Folder (usersync#54).
	Folders []Folder `yaml:"folders,omitempty"`
}

// readAllReaches reports whether read_all group r reads g without being named.
func readAllReaches(r, g Group) bool {
	return r.ReadAll && r.Name != g.Name && g.Anonymous == AnonNone && !g.ReadAllExempt
}

// GroupReaders returns the groups that may read g's folder: its declared
// `readers`, then every read_all group that reaches it, in roster order. It is
// the ONE place read_all is resolved, as GroupMembership is for `all`, so the
// mounts, the shares and the roster export cannot disagree on who reads what.
func (ro *Roster) GroupReaders(g Group) []string {
	out := append([]string{}, g.Readers...)
	for _, r := range ro.Groups {
		if readAllReaches(r, g) && !slices.Contains(out, r.Name) {
			out = append(out, r.Name)
		}
	}
	return out
}

// HasReadAll reports whether any group is read_all.
func (ro *Roster) HasReadAll() bool {
	for _, g := range ro.Groups {
		if g.ReadAll {
			return true
		}
	}
	return false
}

// GroupMembership returns the accounts a group contains: its explicit `members`
// for an ordinary group, or the selected cohort for an `all` group — every active
// user for `all: true`, or the active users whose effective profile matches for
// `all: <profile>`. It is the ONE place `all` is resolved, so the flag cannot
// come to mean two different things in the reconciler and the roster export.
func (ro *Roster) GroupMembership(g Group) []string {
	if !g.All.IsSet() {
		return g.Members
	}
	var out []string
	for _, u := range ro.Users {
		if u.Status != Active {
			continue
		}
		if g.All.Everyone || u.effectiveProfileName() == g.All.Profile {
			out = append(out, u.Name)
		}
	}
	return out
}

// User is a managed SMB-only user.
type User struct {
	Name     string `yaml:"name"`
	UID      uint32 `yaml:"uid"`
	FullName string `yaml:"full_name,omitempty"`
	Status   Status `yaml:"status,omitempty"`

	// SSOSubject is who this account's person is at the identity provider a web
	// front end signs people in with: the provider's `sub` for them. Optional.
	// usersync does nothing with it but check it and print it (`usersync
	// roster`); a consumer that signs people in (darak) decides what it means.
	// Declared here, beside the uid, because which person an account belongs to
	// is the same kind of decision as which number it has: made once, in review,
	// and never from a running program — the live overlay cannot set it.
	SSOSubject string `yaml:"sso_subject,omitempty"`

	// Profile names a profile (from Roster.Profiles) this user inherits policy
	// from. Empty falls back to the "default" profile if one is declared, else the
	// built-in defaults. A user's own fields always win over the profile's.
	Profile string `yaml:"profile,omitempty"`

	// Quota caps the bytes this user's uid may own on the managed store. Absent
	// (nil) is unlimited; a value (including 0) is a real limit. Enforced by the
	// filesystem quota backend if one is configured (see the quota package).
	Quota *Size `yaml:"quota,omitempty"`

	// Home controls whether this user gets a personal home directory (and thus a
	// personal `\\host\<name>` SMB share). Absent (nil) means yes — the default,
	// what everyone has. `home: false` skips it: the account still exists, still
	// has a passwd home PATH (useradd -d, needed by the tools) and still gets team
	// access, but no directory is created there, so the [homes] share simply has
	// nothing to serve them. For an account that is only ever a reader of a team
	// (an intern, a contractor) a personal home is dead space.
	Home *bool `yaml:"home,omitempty"`

	// Groups is the user's supplementary groups, but it is NOT read from the
	// roster (yaml:"-", so a stray `groups:` under a user is rejected by strict
	// decode). Membership is declared on the group, in `groups[].members`;
	// reconcile fills this in per user by inverting that, and the rest of the
	// pipeline reads it here as before.
	Groups []string `yaml:"-"`
}

// WantsHome reports whether this user should have a home directory. The default
// (Home unset) is yes.
func (u User) WantsHome() bool { return u.Home == nil || *u.Home }

// Roster is the complete declared desired state.
type Roster struct {
	// Profiles are reusable per-user policy bundles, inherited via `profile:` (or
	// the "default" profile for users that name none). It exists so an operator
	// declares "interns get no home and a zero quota" once, not on every account.
	Profiles map[string]Profile `yaml:"profiles,omitempty"`

	Groups []Group `yaml:"groups,omitempty"`
	Users  []User  `yaml:"users,omitempty"`
}
