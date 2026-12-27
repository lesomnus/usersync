// Package state holds the actual system state usersync collects (from getent
// and pdbedit) and reconciles the desired roster against. It is a plain data
// package with no behavior, so it can be constructed by providers and consumed
// by the reconciler and reports without import cycles.
package state

import "time"

// User is an actual unix user account within the managed range.
type User struct {
	Name        string
	UID         uint32
	GID         uint32   // primary group id
	Groups      []string // MANAGED supplementary group names (compared against the roster)
	ExtraGroups []string // supplementary memberships in NON-managed groups, preserved on update
	FullName    string   // GECOS display name
	Home        string
	Shell       string

	// Home directory observation (via fsops.Stat), used to heal a missing or
	// drifted home. HomePerm folds the setgid bit in as 0o2000.
	HomeExists bool
	HomePerm   uint32
	HomeUID    uint32
	HomeGID    uint32

	// Quota is the per-uid byte limit the quota backend currently enforces on this
	// account, 0 if none. It is only meaningful when State.QuotaEnforced is true;
	// otherwise the reconciler leaves quotas untouched.
	Quota uint64
}

// Group is an actual unix group within the managed range.
type Group struct {
	Name string
	GID  uint32

	// Group folder observation (via fsops.Stat). FolderPerm folds the setgid
	// bit in as 0o2000 (so a correct folder reads 0o2770).
	FolderExists bool
	FolderPerm   uint32
	FolderGID    uint32

	// Admins is the group's administrator list from /etc/gshadow, sorted.
	//
	// AdminsKnown separates "this group has no administrators" from "this
	// backend cannot tell": busybox and pw have no gshadow at all, and reporting
	// their silence as an empty list would make every declared owner look like
	// drift on every run.
	Admins      []string
	AdminsKnown bool

	// ReaderViews are the reader groups that currently hold a working read-only
	// view of this group's folder, sorted by name, as read back from the mount
	// table. Compared against the roster's declared reader groups to detect
	// drift. ReaderViewsKnown separates "no readers" from "the mount table could
	// not be read", so silence is never mistaken for "no readers declared".
	ReaderViews      []string
	ReaderViewsKnown bool
}

// Share is the mount state of one share (usersync#35), keyed in State.Shares by
// its mountpoint relative to the group root, "<to>/<at>".
type Share struct {
	// Mounted: a share mount (read-write, id-mapped) is on the mountpoint.
	Mounted bool
	// Correct: it is the declared share — the declared folder, through the
	// declared mapping. Only meaningful for a declared share.
	Correct bool
	// Blocked is why the declared share cannot be mounted now ("" if it can):
	// its folder is missing, the mountpoint is not empty, a link is in the way.
	Blocked string
	// SourceMissing: the folder to lend is missing and the share says
	// `create`, so making it is the first step (usersync#39).
	SourceMissing bool
}

// Folder is one declared folder as found (usersync#54), keyed in State.Folders
// by "<owner>/<path>".
type Folder struct {
	// Exists: it is there, a directory reached without a link.
	Exists bool
	// GID and Perm are its group and mode (setgid folded in as 0o2000).
	GID  uint32
	Perm uint32
	// Blocked is why it cannot be made or handed over ("" if it can).
	Blocked string
}

// Smb is an actual SMB (tdbsam) account and whether it is enabled.
type Smb struct {
	Name    string
	Enabled bool
}

// State is the collected actual system state, keyed by name.
type State struct {
	Users  map[string]User
	Groups map[string]Group
	Smb    map[string]Smb

	// AllUsers/AllGroups map EVERY scanned account name (managed OR not) to its
	// id. They let the reconciler refuse creating a managed entry whose name
	// collides with a pre-existing out-of-range account/group (which the managed
	// Users/Groups maps hide), so a create never lands on someone else's account.
	AllUsers  map[string]uint32
	AllGroups map[string]uint32

	// QuotaEnforced is true when a working quota backend was probed during Collect.
	// The reconciler only proposes quota actions when it is set, so on a system
	// with no quota backend (or one that is down) declared quotas are simply not
	// acted on rather than churned.
	QuotaEnforced bool

	// Shares is every declared share's mount state, and every share mount found
	// that no declaration explains (Mounted, not Correct) — which is how a share
	// taken out of the roster, or out while nothing ran, is found again.
	// SharesKnown separates "none mounted" from "the mount table could not be
	// read", as ReaderViewsKnown does.
	Shares      map[string]Share
	SharesKnown bool

	// Folders is every declared folder as found. FoldersKnown is false when
	// nothing looked (no filesystem to look at), so that silence is not read as
	// "every folder is missing".
	Folders      map[string]Folder
	FoldersKnown bool

	// Now is when this state was observed. A share's `until` is compared with
	// it, which keeps the reconciler a function of its inputs: the clock is one
	// more thing collected, not something it reads. The zero value is before
	// every date, so a State built without it expires nothing.
	Now time.Time
}

// New returns an empty State with initialized maps.
func New() *State {
	return &State{
		Users:     map[string]User{},
		Groups:    map[string]Group{},
		Smb:       map[string]Smb{},
		AllUsers:  map[string]uint32{},
		AllGroups: map[string]uint32{},
		Shares:    map[string]Share{},
		Folders:   map[string]Folder{},
	}
}
