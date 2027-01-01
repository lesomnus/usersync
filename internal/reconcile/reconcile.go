// Package reconcile is the pure core: given the desired roster and the actual
// system state, it computes the ordered list of actions that converge the
// system to the roster. It performs no I/O and executes nothing, so it is fully
// unit-testable without root. See plan.md §5 for the state table.
package reconcile

import (
	"fmt"
	"slices"
	"sort"

	"github.com/lesomnus/usersync/internal/fsops"
	"github.com/lesomnus/usersync/internal/idrange"
	"github.com/lesomnus/usersync/internal/quota"
	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/usersync/internal/state"
)

func reasonf(format string, args ...any) string { return fmt.Sprintf(format, args...) }

// mergeGroups returns the sorted, de-duplicated union of the desired managed
// groups and the preserved non-managed memberships, so a supplementary-group
// update replaces the set WITHOUT dropping memberships in protected/out-of-scope
// groups (e.g. docker, sudo).
func mergeGroups(desired, preserved []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, g := range desired {
		if !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	for _, g := range preserved {
		if !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	sort.Strings(out)
	return out
}

// resolveReaders pairs a group's reader NAMES (declared, and read_all —
// roster.GroupReaders) with their gids from the
// roster's own group table, sorted by name and de-duplicated so the result
// compares directly against the view names read back from the mount table. A
// name with no gid is skipped here because load-time Validate already refuses an
// undeclared reader, so this cannot silently drop a real one.
func resolveReaders(names []string, gidOf map[string]uint32) []fsops.ReaderGroup {
	seen := map[string]bool{}
	var out []fsops.ReaderGroup
	for _, name := range names {
		gid, ok := gidOf[name]
		if !ok || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, fsops.ReaderGroup{Name: name, GID: gid})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// readerNames is the name half of a reader set, in the same order.
func readerNames(rs []fsops.ReaderGroup) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.Name
	}
	return out
}

// homeDrifted reports whether a present user's home directory is missing or has
// drifted from the desired 0700 owned by its UPG (uid == gid == UID). A user who
// declares `home: false` wants no directory, so it never drifts — a home left
// behind from before is not removed (usersync never deletes data), it just stops
// being maintained.
func homeDrifted(u roster.User, cur state.User) bool {
	if !u.WantsHome() {
		return false
	}
	return !cur.HomeExists || cur.HomePerm != 0o700 || cur.HomeUID != u.UID || cur.HomeGID != u.UID
}

// quotaAction returns the quota step for a user, or nil if none is needed. It is
// gated on actual.QuotaEnforced: with no working quota backend the reconciler
// proposes nothing, so a declared quota simply is not acted on rather than
// churning. A Reserved user has no account, so it is skipped. Comparison is in
// ENFORCED space (quota.EnforceBytes), so a declared 0 reads back as its 1-byte
// enforcement and does not re-drift every run. A new user has no state entry, so
// cur is the zero value (Quota 0) and a declared quota becomes a SetUserQuota
// that runs after the account is created (appended after reconcileUser's create).
// refusedUser reports whether reconcileUser refused the account (uid mismatch or
// a create-path collision), in which case no quota is proposed for it.
func refusedUser(acts []Action) bool {
	for _, a := range acts {
		if a.Kind == RefuseUser {
			return true
		}
	}
	return false
}

func quotaAction(u roster.User, actual *state.State) *Action {
	if !actual.QuotaEnforced || u.Status == roster.Reserved {
		return nil
	}
	cur := actual.Users[u.Name]
	if u.Quota == nil {
		if cur.Quota != 0 {
			return &Action{Kind: ClearUserQuota, Name: u.Name, UID: u.UID, Status: u.Status,
				Reason: "quota removed from roster"}
		}
		return nil
	}
	want := quota.EnforceBytes(uint64(*u.Quota))
	if cur.Quota != want {
		return &Action{Kind: SetUserQuota, Name: u.Name, UID: u.UID, QuotaBytes: uint64(*u.Quota),
			Status: u.Status, Reason: reasonf("enforce %d bytes", want)}
	}
	return nil
}

// folderDrifted reports whether a present group's folder is missing or has
// drifted from the desired setgid mode (2770, or 2775/2777 when the group grants
// anonymous read/write) owned by the group. Changing a group's `anonymous` level
// changes the desired mode, so a level change surfaces here as drift and heals
// through the same CreateGroup path.
func folderDrifted(g roster.Group, cur state.Group) bool {
	return !cur.FolderExists || cur.FolderPerm != g.Anonymous.FolderPerm() || cur.FolderGID != g.GID
}

// Kind is the type of a reconcile action.
type Kind int

const (
	// --- groups ---
	CreateGroup     Kind = iota // group absent: groupadd + create folder
	RefuseGroup                 // gid mismatch or guard violation (manual)
	OrphanGroup                 // managed group not in roster: report only, never deleted
	SetGroupAdmins              // declared owners differ from /etc/gshadow: gpasswd -A
	SetGroupReaders             // declared reader groups differ from the mounted read-only views
	// --- users ---
	CreateUser         // active, absent: full create + SMB enable
	CreateUserDisabled // disabled, absent: create locked + SMB disabled
	UpdateUserGroups   // supplementary groups differ: usermod -G (replace)
	AddSmb             // user present but no SMB account: smbpasswd -a + enable
	EnableUser         // SMB disabled but should be active: smbpasswd -e
	DisableUser        // SMB active but should be off: smbpasswd -d
	EnsureHome         // present user whose home directory is missing: (re)create it
	SetUserQuota       // declared quota differs from what the fs enforces: set it
	ClearUserQuota     // quota removed from roster but still enforced: clear it
	RefuseUser         // uid mismatch or guard violation (manual)
	OrphanUser         // managed user not in roster: auto-disable (home kept)
	ReservedPresent    // reserved status but the account still exists: standing notice
	// --- shares (usersync#35) ---
	MountShare        // a declared share in force is not mounted as declared: mount it
	UnmountShare      // a share mount that is expired, undeclared or stale: lazy unmount
	ShareBlocked      // a declared share cannot be mounted (folder missing, point not empty): notice
	CreateShareSource // a `create` share's folder is missing: make it, as the giver's folder is (usersync#39)
	// --- folders (usersync#54) ---
	EnsureFolder  // a declared folder is missing, or its group or mode is not the declared one
	FolderBlocked // a declared folder cannot be made or handed over (a link in the way): notice
)

// Class groups kinds by how a report and the idempotency check treat them.
type Class int

const (
	// Change: apply performs a mutation. Idempotency means zero Change actions.
	Change Class = iota
	// Refuse: needs manual intervention; makes apply exit non-zero.
	Refuse
	// Notice: informational (orphan), no mutation.
	Notice
)

// Class reports how the kind is classified.
func (k Kind) Class() Class {
	switch k {
	case RefuseGroup, RefuseUser:
		return Refuse
	case OrphanGroup, OrphanUser, ReservedPresent, ShareBlocked, FolderBlocked:
		return Notice
	default:
		return Change
	}
}

func (k Kind) String() string {
	switch k {
	case CreateGroup:
		return "create-group"
	case RefuseGroup:
		return "refuse-group"
	case OrphanGroup:
		return "orphan-group"
	case SetGroupAdmins:
		return "set-group-admins"
	case SetGroupReaders:
		return "set-group-readers"
	case CreateUser:
		return "create-user"
	case CreateUserDisabled:
		return "create-user-disabled"
	case UpdateUserGroups:
		return "update-user-groups"
	case AddSmb:
		return "add-smb"
	case EnableUser:
		return "enable-user"
	case DisableUser:
		return "disable-user"
	case EnsureHome:
		return "ensure-home"
	case SetUserQuota:
		return "set-user-quota"
	case ClearUserQuota:
		return "clear-user-quota"
	case RefuseUser:
		return "refuse-user"
	case OrphanUser:
		return "orphan-user"
	case ReservedPresent:
		return "reserved-present"
	case MountShare:
		return "mount-share"
	case UnmountShare:
		return "unmount-share"
	case ShareBlocked:
		return "share-blocked"
	case CreateShareSource:
		return "create-share-source"
	case EnsureFolder:
		return "ensure-folder"
	case FolderBlocked:
		return "folder-blocked"
	default:
		return "unknown"
	}
}

// Action is a single reconcile step. It carries enough for both report
// rendering and provider/samba dispatch, but nothing config-specific (home
// paths and shell are supplied by the executor).
type Action struct {
	Kind       Kind
	Name       string
	UID        uint32
	GID        uint32
	FullName   string
	Groups     []string // desired supplementary groups (create / update)
	Status     roster.Status
	HasSmb     bool   // create*: an SMB account already exists — do not reset its password
	Home       bool   // create*: create the home directory (false for a `home: false` user)
	Reason     string // for refuse / orphan / status context
	DirPerm    uint32 // create-group: the setgid folder mode to ensure (2770/2775/2777)
	QuotaBytes uint64 // set-user-quota: the DECLARED byte limit (backend applies EnforceBytes)

	// Readers is the set of groups that get a read-only view of this group's
	// folder (set-group-readers). Names and gids travel together because the
	// view is located by the reader's name and mapped to the reader's gid.
	Readers []fsops.ReaderGroup

	// Share is the share to mount (mount-share) or whose folder to make
	// (create-share-source). For mount-share, unmount-share and share-blocked
	// Name is the mountpoint relative to the group root, "<to>/<at>", and GID
	// the receiving group's. For create-share-source Name is the folder made,
	// "<owner>/<path>", GID the giving group's, and DirPerm its mode.
	Share *fsops.Share

	// Folder is the declared folder to make or hand over (ensure-folder), or
	// that cannot be (folder-blocked). Name is "<owner>/<path>", GID the gid of
	// the group that is to own it, and DirPerm its mode.
	Folder *fsops.Folder
}

// Reconcile computes the actions to converge actual to desired. The classifier
// is a defense-in-depth guard: any entry that is not Managed is refused even if
// the loader should have filtered it. The output is deterministic (groups then
// users, each sorted by name, then orphans sorted by name).
func Reconcile(desired *roster.Roster, actual *state.State, cls *idrange.Classifier) []Action {
	var out []Action

	desiredGroups := append([]roster.Group(nil), desired.Groups...)
	sort.Slice(desiredGroups, func(i, j int) bool { return desiredGroups[i].Name < desiredGroups[j].Name })
	desiredUsers := append([]roster.User(nil), desired.Users...)
	sort.Slice(desiredUsers, func(i, j int) bool { return desiredUsers[i].Name < desiredUsers[j].Name })

	desiredGroupNames := map[string]bool{}
	desiredGroupGID := map[string]uint32{}
	desiredUserNames := map[string]bool{}
	for _, g := range desiredGroups {
		desiredGroupNames[g.Name] = true
		desiredGroupGID[g.Name] = g.GID
	}
	for _, u := range desiredUsers {
		desiredUserNames[u.Name] = true
	}

	// Group-administrator actions, held back until after the users exist, and
	// reader-view actions, held back until after every group folder exists.
	var ownerActions []Action
	var readerActions []Action

	// Reverse indexes to detect a desired id already held by a DIFFERENT name
	// (would make the create's useradd/groupadd fail cryptically).
	uidOwner := map[uint32]string{}
	for n, u := range actual.Users {
		uidOwner[u.UID] = n
	}
	gidOwner := map[uint32]string{}
	for n, g := range actual.Groups {
		gidOwner[g.GID] = n
	}

	// --- groups ---
	for _, g := range desiredGroups {
		if cls.GID(g.GID) != idrange.Managed {
			out = append(out, Action{Kind: RefuseGroup, Name: g.Name, GID: g.GID, Reason: "gid not in managed range"})
			continue
		}
		cur, ok := actual.Groups[g.Name]
		switch {
		case !ok:
			if _, exists := actual.AllGroups[g.Name]; exists {
				out = append(out, Action{Kind: RefuseGroup, Name: g.Name, GID: g.GID,
					Reason: "a group with this name already exists outside the managed range — reconcile it manually"})
				break
			}
			if owner, held := gidOwner[g.GID]; held && owner != g.Name {
				out = append(out, Action{Kind: RefuseGroup, Name: g.Name, GID: g.GID,
					Reason: reasonf("gid %d already held by group %q", g.GID, owner)})
				break
			}
			out = append(out, Action{Kind: CreateGroup, Name: g.Name, GID: g.GID, DirPerm: g.Anonymous.FolderPerm(), Reason: g.Description})
		case cur.GID != g.GID:
			out = append(out, Action{Kind: RefuseGroup, Name: g.Name, GID: g.GID,
				Reason: reasonf("gid %d desired, %d actual — change is manual", g.GID, cur.GID)})
		case folderDrifted(g, cur):
			// group exists but its folder is missing or its perms/owner drifted
			// (or a partial create, or the anonymous level changed): CreateGroup's
			// dispatch is idempotent for the group and re-ensures the folder to the
			// desired setgid mode.
			out = append(out, Action{Kind: CreateGroup, Name: g.Name, GID: g.GID, DirPerm: g.Anonymous.FolderPerm(), Reason: "group folder missing or wrong perms"})
		}
		// Owners are compared separately from the create/folder cases above,
		// because a group can be entirely correct and still have the wrong
		// administrators — and because the answer is "unknown" on a backend with
		// no gshadow, which must not read as "they are all missing".
		//
		// A group about to be created has no administrators yet, so declared
		// owners are drift by definition.
		//
		// COLLECTED, not appended: `gpasswd -A` needs both the group AND every
		// named user to exist, and the users are created by the loop below. On a
		// fresh system, emitting these here fails with "user does not exist" and
		// the delegation lands only if someone runs apply a second time.
		switch {
		case !ok && len(g.Owners) > 0:
			ownerActions = append(ownerActions, Action{Kind: SetGroupAdmins, Name: g.Name, GID: g.GID,
				Groups: slices.Clone(g.Owners),
				Reason: reasonf("owners %v declared on a new group", g.Owners)})
		case ok && cur.AdminsKnown && adminsDrifted(g, cur):
			ownerActions = append(ownerActions, Action{Kind: SetGroupAdmins, Name: g.Name, GID: g.GID,
				Groups: slices.Clone(g.Owners),
				Reason: reasonf("owners %v declared, %v actual", g.Owners, cur.Admins)})
		}

		// Reader groups. A reader reads through a read-only view of this folder
		// mounted inside their OWN group folder, so what is compared is which
		// views exist, not what is written on the files.
		//
		// A brand-new group (state absent, or ReaderViewsKnown false) with
		// declared readers is drift by definition.
		//
		// COLLECTED, not appended, for the same reason the owner actions are: the
		// view lives in the READER's folder, and that folder is made by the
		// reader's own CreateGroup, which is emitted by a later iteration of this
		// loop whenever the reader sorts after the team.
		wantReaders := resolveReaders(desired.GroupReaders(g), desiredGroupGID)
		wantNames := readerNames(wantReaders)
		switch {
		case len(wantReaders) == 0 && (!ok || !cur.ReaderViewsKnown):
			// nothing declared and nothing to compare against — no-op.
		case !ok || !cur.ReaderViewsKnown:
			if len(wantReaders) > 0 {
				readerActions = append(readerActions, Action{Kind: SetGroupReaders, Name: g.Name, GID: g.GID,
					Readers: wantReaders,
					Reason:  reasonf("readers %v declared on a new group", wantNames)})
			}
		case !slices.Equal(wantNames, cur.ReaderViews):
			readerActions = append(readerActions, Action{Kind: SetGroupReaders, Name: g.Name, GID: g.GID,
				Readers: wantReaders,
				Reason:  reasonf("readers %v declared, %v mounted", wantNames, cur.ReaderViews)})
		}
		// present, gid matches, folder correct, owners agree, readers agree => no-op.
	}

	// --- reader views and shares (after every group folder exists) ---
	//
	// Share mounts that are going away come down BEFORE the views are made, and
	// the ones to make go up after. The order is not cosmetic: a view is an
	// id-mapped --rbind of a whole team folder, and the kernel refuses to id-map
	// a tree that already holds an id-mapped mount — which a share received by
	// that team is. See reconcileShares.
	shareDown, shareUp := reconcileShares(desired, actual, readerActions)
	// Declared folders (usersync#54) go first of the three. They are plain
	// directories inside a group folder that exists by now, and the roster
	// refuses one that nests with a share, so no mount is in their way.
	out = append(out, reconcileFolders(desired, actual)...)
	out = append(out, shareDown...)
	out = append(out, readerActions...)
	out = append(out, shareUp...)

	// Membership is declared on the group — either an explicit `groups[].members`
	// list or, for an `all` group, a whole cohort. GroupMembership resolves both to
	// account names (the ONE place `all` is expanded), and we invert it here into
	// each user's supplementary set, which is what usermod -G works from. An `all`
	// group holds only ACTIVE users — a reserved or disabled account is left out,
	// since the point of an `all` group is being read by everyone who can sign in.
	userGroups := map[string][]string{}
	for _, g := range desiredGroups {
		for _, m := range desired.GroupMembership(g) {
			userGroups[m] = append(userGroups[m], g.Name)
		}
	}

	// --- users ---
	for _, u := range desiredUsers {
		u.Groups = userGroups[u.Name] // inverted from the groups' member lists
		acts := reconcileUser(u, actual, cls, uidOwner)
		out = append(out, acts...)
		// Quota rides alongside the account actions, but not when the user was
		// refused (uid mismatch / collision): there is no account to cap. It is
		// appended last so a SetUserQuota lands after the CreateUser it belongs to.
		if !refusedUser(acts) {
			if qa := quotaAction(u, actual); qa != nil {
				out = append(out, *qa)
			}
		}
	}

	// --- group administrators (after the users they name) ---
	out = append(out, ownerActions...)

	// --- orphan groups (managed, present, not desired) ---
	for _, name := range sortedGroupNames(actual.Groups) {
		if desiredGroupNames[name] {
			continue
		}
		g := actual.Groups[name]
		if cls.GID(g.GID) != idrange.Managed {
			continue // out of scope / protected: not ours to notice
		}
		out = append(out, Action{Kind: OrphanGroup, Name: name, GID: g.GID, Reason: "absent from roster; not deleted"})
	}

	// --- orphan users (managed, present, not desired) => auto-disable ---
	for _, name := range sortedUserNames(actual.Users) {
		if desiredUserNames[name] {
			continue
		}
		au := actual.Users[name]
		if cls.UID(au.UID) != idrange.Managed {
			continue
		}
		// Always surface an orphan as a standing Notice (report-only, so it is safe
		// even for an odd scanned name) — a hand-created account must not be a
		// monitoring blind spot. Only DISABLE (an exec) when the name is a valid
		// account name; a name like "-x" must never reach an exec argument.
		out = append(out, Action{Kind: OrphanUser, Name: name, UID: au.UID,
			Reason: "absent from roster; home kept. Prefer status: disabled/reserved to keep uid reserved"})
		if roster.ValidName(name) {
			if sm, ok := actual.Smb[name]; ok && sm.Enabled {
				out = append(out, Action{Kind: DisableUser, Name: name, UID: au.UID, Reason: "orphan: absent from roster"})
			}
		}
	}

	return out
}

func reconcileUser(u roster.User, actual *state.State, cls *idrange.Classifier, uidOwner map[uint32]string) []Action {
	if cls.UID(u.UID) != idrange.Managed {
		return []Action{{Kind: RefuseUser, Name: u.Name, UID: u.UID, Status: u.Status, Reason: "uid not in managed range"}}
	}
	cur, present := actual.Users[u.Name]
	sm, hasSmb := actual.Smb[u.Name]

	// uid mismatch is refused regardless of status.
	if present && cur.UID != u.UID {
		return []Action{{Kind: RefuseUser, Name: u.Name, UID: u.UID, Status: u.Status,
			Reason: reasonf("uid %d desired, %d actual — change is manual", u.UID, cur.UID)}}
	}

	// Collisions on the create path. Refuse instead of silently mutating someone
	// else's account or letting useradd/groupadd fail cryptically.
	if !present && u.Status != roster.Reserved {
		// A pre-existing account with this name but an out-of-range uid is hidden
		// from managed Users, so `present` is false — a create would land on it
		// (usermod -G / -L on the wrong account). Refuse.
		if _, exists := actual.AllUsers[u.Name]; exists {
			return []Action{{Kind: RefuseUser, Name: u.Name, UID: u.UID, Status: u.Status,
				Reason: "an account with this name already exists outside the managed range — reconcile it manually"}}
		}
		// A pre-existing group with this name whose gid != uid can't be the UPG.
		if gid, exists := actual.AllGroups[u.Name]; exists && gid != u.UID {
			return []Action{{Kind: RefuseUser, Name: u.Name, UID: u.UID, Status: u.Status,
				Reason: reasonf("a group named %q (gid %d) already exists; the UPG needs gid == uid %d", u.Name, gid, u.UID)}}
		}
		if owner, ok := uidOwner[u.UID]; ok && owner != u.Name {
			return []Action{{Kind: RefuseUser, Name: u.Name, UID: u.UID, Status: u.Status,
				Reason: reasonf("uid %d already held by %q — reserve or purge it before reusing", u.UID, owner)}}
		}
		// The UPG's gid is the uid, which is outside the team-group window, so
		// its holder is looked for among EVERY scanned group: actual.Groups (and
		// gidOwner with it) keeps the managed team groups only and can never hold
		// this number. A group of the user's own name is the UPG itself, left by
		// an interrupted create (the check above let it through because its gid
		// is the uid); the create then makes no group, so nothing collides.
		if _, upg := actual.AllGroups[u.Name]; !upg {
			if owner, ok := groupHolding(actual.AllGroups, u.UID); ok {
				return []Action{{Kind: RefuseUser, Name: u.Name, UID: u.UID, Status: u.Status,
					Reason: reasonf("UPG gid %d already held by group %q", u.UID, owner)}}
			}
		}
	}

	switch u.Status {
	case roster.Reserved:
		// Desired: no managed account. Never create, never delete. If an account
		// lingers, emit a standing Notice so the operator keeps seeing it; if its
		// SMB is still enabled, also disable it.
		if !present {
			return nil
		}
		out := []Action{{Kind: ReservedPresent, Name: u.Name, UID: u.UID, Status: u.Status,
			Reason: "reserved: account present; purge to fully remove"}}
		if hasSmb && sm.Enabled {
			out = append(out, Action{Kind: DisableUser, Name: u.Name, UID: u.UID, Status: u.Status, Reason: "status: reserved"})
		}
		return out

	case roster.Disabled:
		if !present {
			return []Action{{Kind: CreateUserDisabled, Name: u.Name, UID: u.UID, FullName: u.FullName,
				Groups: u.Groups, Status: u.Status, HasSmb: hasSmb, Home: u.WantsHome(), Reason: "disabled"}}
		}
		var out []Action
		if !sameGroupSet(u.Groups, cur.Groups) {
			out = append(out, Action{Kind: UpdateUserGroups, Name: u.Name, UID: u.UID, Groups: mergeGroups(u.Groups, cur.ExtraGroups), Status: u.Status})
		}
		if homeDrifted(u, cur) {
			out = append(out, Action{Kind: EnsureHome, Name: u.Name, UID: u.UID, Status: u.Status, Reason: "home directory missing or wrong perms"})
		}
		if hasSmb && sm.Enabled {
			out = append(out, Action{Kind: DisableUser, Name: u.Name, UID: u.UID, Status: u.Status, Reason: "status: disabled"})
		}
		return out

	default: // Active
		if !present {
			return []Action{{Kind: CreateUser, Name: u.Name, UID: u.UID, FullName: u.FullName,
				Groups: u.Groups, Status: u.Status, HasSmb: hasSmb, Home: u.WantsHome()}}
		}
		var out []Action
		if !sameGroupSet(u.Groups, cur.Groups) {
			out = append(out, Action{Kind: UpdateUserGroups, Name: u.Name, UID: u.UID, Groups: mergeGroups(u.Groups, cur.ExtraGroups), Status: u.Status})
		}
		if homeDrifted(u, cur) {
			out = append(out, Action{Kind: EnsureHome, Name: u.Name, UID: u.UID, Status: u.Status, Reason: "home directory missing or wrong perms"})
		}
		switch {
		case !hasSmb:
			out = append(out, Action{Kind: AddSmb, Name: u.Name, UID: u.UID, Status: u.Status, Reason: "no SMB account"})
		case !sm.Enabled:
			out = append(out, Action{Kind: EnableUser, Name: u.Name, UID: u.UID, Status: u.Status, Reason: "re-activate"})
		}
		return out
	}
}

// groupHolding names the group that has gid, among all scanned groups (name ->
// gid). Where several share the number it is the first by name, so the refusal
// reads the same on every run.
func groupHolding(all map[string]uint32, gid uint32) (string, bool) {
	name, found := "", false
	for n, g := range all {
		if g == gid && (!found || n < name) {
			name, found = n, true
		}
	}
	return name, found
}

// sameGroupSet compares two supplementary-group lists as sets (order/dup-insensitive).
func sameGroupSet(a, b []string) bool {
	as := append([]string(nil), a...)
	bs := append([]string(nil), b...)
	sort.Strings(as)
	sort.Strings(bs)
	as = dedupSorted(as)
	bs = dedupSorted(bs)
	if len(as) != len(bs) {
		return false
	}
	for i := range as {
		if as[i] != bs[i] {
			return false
		}
	}
	return true
}

func dedupSorted(s []string) []string {
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

func sortedGroupNames(m map[string]state.Group) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func sortedUserNames(m map[string]state.User) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// adminsDrifted compares the declared owners with what gshadow holds.
//
// Order-insensitive: gpasswd writes them sorted, but a hand edit need not, and
// re-running gpasswd because someone typed the same two names the other way
// round would make `plan` permanently dirty.
func adminsDrifted(g roster.Group, cur state.Group) bool {
	want := slices.Clone(g.Owners)
	have := slices.Clone(cur.Admins)
	slices.Sort(want)
	slices.Sort(have)
	return !slices.Equal(want, have)
}
