package reconcile

import (
	"reflect"
	"slices"
	"testing"

	"github.com/lesomnus/usersync/internal/fsops"
	"github.com/lesomnus/usersync/internal/idrange"
	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/usersync/internal/state"
)

func cls() *idrange.Classifier {
	return idrange.New(idrange.Config{
		SystemFloor: 1000,
		UID:         idrange.Set{Manage: idrange.Range{Min: 3000, Max: 6999}},
		GID:         idrange.Set{Manage: idrange.Range{Min: 7000, Max: 7999}},
	})
}

// kinds returns the action kinds in order for concise assertions.
func kinds(as []Action) []Kind {
	ks := make([]Kind, len(as))
	for i, a := range as {
		ks[i] = a.Kind
	}
	return ks
}

func hasKind(as []Action, k Kind) bool {
	for _, a := range as {
		if a.Kind == k {
			return true
		}
	}
	return false
}

func countChange(as []Action) int {
	n := 0
	for _, a := range as {
		if a.Kind.Class() == Change {
			n++
		}
	}
	return n
}

// activeState builds a state with u present (home already provisioned correctly:
// 0700 owned by its UPG) plus an SMB account with the given enabled state.
func activeState(u state.User, enabled bool) *state.State {
	u.HomeExists = true
	u.HomePerm = 0o700
	u.HomeUID = u.UID
	u.HomeGID = u.UID
	s := state.New()
	s.Users[u.Name] = u
	s.Smb[u.Name] = state.Smb{Name: u.Name, Enabled: enabled}
	return s
}

// okHome / okFolder mark a manually-built entry as correctly provisioned so it
// is steady (no drift heal).
func okHome(u state.User) state.User {
	u.HomeExists, u.HomePerm, u.HomeUID, u.HomeGID = true, 0o700, u.UID, u.UID
	return u
}
func okFolder(g state.Group) state.Group {
	g.FolderExists, g.FolderPerm, g.FolderGID = true, 0o2770, g.GID
	return g
}

func TestCreateUserAndGroup(t *testing.T) {
	d := &roster.Roster{
		Groups: []roster.Group{{Name: "team-a", GID: 7001, Members: []string{"skim"}}},
		Users:  []roster.User{{Name: "skim", UID: 3001, FullName: "Sunghyun Kim"}},
	}
	got := Reconcile(d, state.New(), cls())
	if !hasKind(got, CreateGroup) || !hasKind(got, CreateUser) {
		t.Fatalf("want CreateGroup+CreateUser, got %v", kinds(got))
	}
}

func TestIdempotentNoChange(t *testing.T) {
	d := &roster.Roster{
		Groups: []roster.Group{{Name: "team-a", GID: 7001, Members: []string{"skim"}}},
		Users:  []roster.User{{Name: "skim", UID: 3001}},
	}
	s := state.New()
	s.Groups["team-a"] = okFolder(state.Group{Name: "team-a", GID: 7001})
	s.Users["skim"] = okHome(state.User{Name: "skim", UID: 3001, GID: 3001, Groups: []string{"team-a"}})
	s.Smb["skim"] = state.Smb{Name: "skim", Enabled: true}

	got := Reconcile(d, s, cls())
	if len(got) != 0 {
		t.Fatalf("steady state must yield 0 actions, got %v", kinds(got))
	}
}

// A group declared `all: true` puts every ACTIVE user in it without the roster
// listing the membership per user — a reserved account is left out.
func TestAllGroupMembership(t *testing.T) {
	d := &roster.Roster{
		Groups: []roster.Group{
			{Name: "everyone", GID: 7001, All: roster.All{Everyone: true}},
			{Name: "team-a", GID: 7002, Members: []string{"jlee"}},
		},
		Users: []roster.User{
			{Name: "jlee", UID: 3001},
			{Name: "gone", UID: 3002, Status: roster.Reserved},
		},
	}
	s := state.New()
	s.Groups["everyone"] = okFolder(state.Group{Name: "everyone", GID: 7001})
	s.Groups["team-a"] = okFolder(state.Group{Name: "team-a", GID: 7002})
	s.Users["jlee"] = okHome(state.User{Name: "jlee", UID: 3001, Groups: []string{"team-a"}}) // missing everyone
	s.Smb["jlee"] = state.Smb{Name: "jlee", Enabled: true}

	got := Reconcile(d, s, cls())

	var jlee *Action
	for i := range got {
		if got[i].Kind == UpdateUserGroups && got[i].Name == "jlee" {
			jlee = &got[i]
		}
		if got[i].Name == "gone" && got[i].Kind == UpdateUserGroups && slices.Contains(got[i].Groups, "everyone") {
			t.Error("a reserved user was pulled into the all group")
		}
	}
	if jlee == nil {
		t.Fatalf("want an UpdateUserGroups for jlee, got %v", kinds(got))
	}
	if !slices.Contains(jlee.Groups, "everyone") || !slices.Contains(jlee.Groups, "team-a") {
		t.Fatalf("jlee groups = %v, want to include both everyone and team-a", jlee.Groups)
	}
}

func TestUpdateGroups(t *testing.T) {
	d := &roster.Roster{
		Groups: []roster.Group{{Name: "team-a", GID: 7001, Members: []string{"jlee"}}, {Name: "team-b", GID: 7002, Members: []string{"jlee"}}},
		Users:  []roster.User{{Name: "jlee", UID: 3002}},
	}
	s := state.New()
	s.Groups["team-a"] = okFolder(state.Group{Name: "team-a", GID: 7001})
	s.Groups["team-b"] = okFolder(state.Group{Name: "team-b", GID: 7002})
	s.Users["jlee"] = okHome(state.User{Name: "jlee", UID: 3002, Groups: []string{"team-a"}}) // missing team-b
	s.Smb["jlee"] = state.Smb{Name: "jlee", Enabled: true}

	got := Reconcile(d, s, cls())
	if len(got) != 1 || got[0].Kind != UpdateUserGroups {
		t.Fatalf("want single UpdateUserGroups, got %v", kinds(got))
	}
}

func TestReEnableOnReappear(t *testing.T) {
	d := &roster.Roster{Users: []roster.User{{Name: "skim", UID: 3001}}}
	got := Reconcile(d, activeState(state.User{Name: "skim", UID: 3001}, false), cls())
	if len(got) != 1 || got[0].Kind != EnableUser {
		t.Fatalf("disabled SMB + active desired => EnableUser, got %v", kinds(got))
	}
}

func TestUIDMismatchRefused(t *testing.T) {
	d := &roster.Roster{Users: []roster.User{{Name: "skim", UID: 3001}}}
	got := Reconcile(d, activeState(state.User{Name: "skim", UID: 3999}, true), cls())
	if len(got) != 1 || got[0].Kind != RefuseUser {
		t.Fatalf("uid mismatch => RefuseUser, got %v", kinds(got))
	}
	if got[0].Kind.Class() != Refuse {
		t.Errorf("RefuseUser must be class Refuse")
	}
}

func TestGIDMismatchRefused(t *testing.T) {
	d := &roster.Roster{Groups: []roster.Group{{Name: "team-a", GID: 7001}}}
	s := state.New()
	s.Groups["team-a"] = state.Group{Name: "team-a", GID: 5000}
	got := Reconcile(d, s, cls())
	if len(got) != 1 || got[0].Kind != RefuseGroup {
		t.Fatalf("gid mismatch => RefuseGroup, got %v", kinds(got))
	}
}

func TestOrphanUserSurfacedAndDisabled(t *testing.T) {
	d := &roster.Roster{} // roster empty; system has a managed user
	// enabled orphan => standing Notice + a disable
	got := Reconcile(d, activeState(state.User{Name: "oldie", UID: 3009}, true), cls())
	if len(got) != 2 || got[0].Kind != OrphanUser || got[1].Kind != DisableUser {
		t.Fatalf("orphan enabled => OrphanUser(notice)+DisableUser, got %v", kinds(got))
	}
	// Already-disabled orphan => the Notice remains (a hand-created account must
	// keep being surfaced), but there are 0 Change actions so apply is idempotent.
	got2 := Reconcile(d, activeState(state.User{Name: "oldie", UID: 3009}, false), cls())
	if len(got2) != 1 || got2[0].Kind != OrphanUser {
		t.Fatalf("disabled orphan => standing OrphanUser notice, got %v", kinds(got2))
	}
	if got2[0].Kind.Class() != Notice || countChange(got2) != 0 {
		t.Errorf("disabled orphan must be a Notice with 0 Change actions, got %d change", countChange(got2))
	}
}

func TestDisabledLifecycle(t *testing.T) {
	d := &roster.Roster{Users: []roster.User{{Name: "park", UID: 3004, Status: roster.Disabled}}}

	// absent => create locked
	if got := Reconcile(d, state.New(), cls()); len(got) != 1 || got[0].Kind != CreateUserDisabled {
		t.Fatalf("disabled+absent => CreateUserDisabled, got %v", kinds(got))
	}
	// present + enabled => disable
	if got := Reconcile(d, activeState(state.User{Name: "park", UID: 3004}, true), cls()); !hasKind(got, DisableUser) {
		t.Fatalf("disabled+enabled => DisableUser, got %v", kinds(got))
	}
	// present + already disabled => steady state
	if got := Reconcile(d, activeState(state.User{Name: "park", UID: 3004}, false), cls()); len(got) != 0 {
		t.Fatalf("disabled+disabled => 0 actions, got %v", kinds(got))
	}
}

func TestReservedLifecycle(t *testing.T) {
	d := &roster.Roster{Users: []roster.User{{Name: "oldhand", UID: 3005, Status: roster.Reserved}}}

	// absent => nothing (uid reserved via load-time uniqueness, not an action)
	if got := Reconcile(d, state.New(), cls()); len(got) != 0 {
		t.Fatalf("reserved+absent => 0 actions, got %v", kinds(got))
	}
	// present + enabled => standing notice + disable, but never delete
	got := Reconcile(d, activeState(state.User{Name: "oldhand", UID: 3005}, true), cls())
	if len(got) != 2 || got[0].Kind != ReservedPresent || got[1].Kind != DisableUser {
		t.Fatalf("reserved+enabled => ReservedPresent+DisableUser, got %v", kinds(got))
	}
	// present + disabled => STANDING notice remains (no Change action), so the
	// operator keeps being nudged that a reserved account lingers.
	got = Reconcile(d, activeState(state.User{Name: "oldhand", UID: 3005}, false), cls())
	if len(got) != 1 || got[0].Kind != ReservedPresent {
		t.Fatalf("reserved+disabled => ReservedPresent notice, got %v", kinds(got))
	}
	if got[0].Kind.Class() != Notice {
		t.Errorf("ReservedPresent must be a Notice (not a Change), so idempotency holds")
	}
	if countChange(got) != 0 {
		t.Errorf("reserved+disabled must have 0 Change actions (idempotent), got %d", countChange(got))
	}
}

func TestHomeHeal(t *testing.T) {
	// A present active user whose home directory is missing must be healed, and
	// only then (idempotent once the home exists).
	d := &roster.Roster{Users: []roster.User{{Name: "skim", UID: 3001}}}
	s := state.New()
	s.Users["skim"] = state.User{Name: "skim", UID: 3001, HomeExists: false}
	s.Smb["skim"] = state.Smb{Name: "skim", Enabled: true}
	got := Reconcile(d, s, cls())
	if !hasKind(got, EnsureHome) {
		t.Fatalf("missing home => EnsureHome, got %v", kinds(got))
	}
	// once present, no EnsureHome.
	s.Users["skim"] = okHome(state.User{Name: "skim", UID: 3001})
	if got := Reconcile(d, s, cls()); hasKind(got, EnsureHome) {
		t.Fatalf("present home => no EnsureHome, got %v", kinds(got))
	}
}

func TestGroupFolderHeal(t *testing.T) {
	d := &roster.Roster{Groups: []roster.Group{{Name: "team-a", GID: 7001}}}
	s := state.New()
	s.Groups["team-a"] = state.Group{Name: "team-a", GID: 7001, FolderExists: false}
	got := Reconcile(d, s, cls())
	if len(got) != 1 || got[0].Kind != CreateGroup {
		t.Fatalf("present group with missing folder => CreateGroup (idempotent re-ensure), got %v", kinds(got))
	}
	// folder present => no-op.
	s.Groups["team-a"] = okFolder(state.Group{Name: "team-a", GID: 7001})
	if got := Reconcile(d, s, cls()); len(got) != 0 {
		t.Fatalf("present group + folder => 0 actions, got %v", kinds(got))
	}
}

func TestCreatePreservesExistingSmb(t *testing.T) {
	// unix account absent but an SMB account lingers (e.g. manual userdel): the
	// create action must be flagged so the executor does not reset the password.
	d := &roster.Roster{Users: []roster.User{{Name: "skim", UID: 3001}}}
	s := state.New()
	s.Smb["skim"] = state.Smb{Name: "skim", Enabled: true} // SMB present, unix absent
	got := Reconcile(d, s, cls())
	if len(got) != 1 || got[0].Kind != CreateUser {
		t.Fatalf("unix absent => CreateUser, got %v", kinds(got))
	}
	if !got[0].HasSmb {
		t.Error("CreateUser must set HasSmb when an SMB account already exists (do not reset password)")
	}
}

func TestReserveBlocksReuseIsLoaderConcern(t *testing.T) {
	// Sanity: reconcile does not create a reserved user, so the uid is never
	// handed out by usersync; combined with loader uniqueness the number stays
	// reserved. Reconcile with reserved+absent must not emit CreateUser*.
	d := &roster.Roster{Users: []roster.User{{Name: "oldhand", UID: 3005, Status: roster.Reserved}}}
	if got := Reconcile(d, state.New(), cls()); countChange(got) != 0 {
		t.Fatalf("reserved must never create an account, got %v", kinds(got))
	}
}

func TestAddSmbWhenMissing(t *testing.T) {
	d := &roster.Roster{Users: []roster.User{{Name: "skim", UID: 3001}}}
	s := state.New()
	s.Users["skim"] = okHome(state.User{Name: "skim", UID: 3001}) // exists, no smb account
	got := Reconcile(d, s, cls())
	if len(got) != 1 || got[0].Kind != AddSmb {
		t.Fatalf("active present without smb => AddSmb, got %v", kinds(got))
	}
}

func TestDeterministicOrder(t *testing.T) {
	d := &roster.Roster{
		Users: []roster.User{{Name: "zoe", UID: 3003}, {Name: "amy", UID: 3001}, {Name: "bob", UID: 3002}},
	}
	a := Reconcile(d, state.New(), cls())
	b := Reconcile(d, state.New(), cls())
	if len(a) != 3 {
		t.Fatalf("want 3 actions, got %d", len(a))
	}
	for i := range a {
		if a[i].Name != b[i].Name {
			t.Fatal("reconcile output must be deterministic")
		}
	}
	if a[0].Name != "amy" || a[1].Name != "bob" || a[2].Name != "zoe" {
		t.Fatalf("want name-sorted order, got %s,%s,%s", a[0].Name, a[1].Name, a[2].Name)
	}
}

func TestHomePermDrift(t *testing.T) {
	// Home exists but drifted (0755, owned by root) => must be re-ensured; once
	// correct (0700 owned by the UPG) => no action (idempotent).
	d := &roster.Roster{Users: []roster.User{{Name: "skim", UID: 3001}}}
	s := state.New()
	s.Users["skim"] = state.User{Name: "skim", UID: 3001, HomeExists: true, HomePerm: 0o755, HomeUID: 0, HomeGID: 0}
	s.Smb["skim"] = state.Smb{Name: "skim", Enabled: true}
	if got := Reconcile(d, s, cls()); !hasKind(got, EnsureHome) {
		t.Fatalf("home perm/owner drift => EnsureHome, got %v", kinds(got))
	}
	s.Users["skim"] = okHome(state.User{Name: "skim", UID: 3001})
	if got := Reconcile(d, s, cls()); hasKind(got, EnsureHome) {
		t.Fatalf("correct home => no EnsureHome, got %v", kinds(got))
	}
}

func TestGroupFolderPermDrift(t *testing.T) {
	// Folder exists but lost its setgid bit (0770) => must be re-ensured.
	d := &roster.Roster{Groups: []roster.Group{{Name: "team-a", GID: 7001}}}
	s := state.New()
	s.Groups["team-a"] = state.Group{Name: "team-a", GID: 7001, FolderExists: true, FolderPerm: 0o770, FolderGID: 7001}
	if got := Reconcile(d, s, cls()); len(got) != 1 || got[0].Kind != CreateGroup {
		t.Fatalf("folder perm drift => CreateGroup heal, got %v", kinds(got))
	}
}

func TestAnonymousFolderMode(t *testing.T) {
	// An anonymous:read group wants 2775. A folder still at the private 2770 is
	// drift and must heal to CreateGroup carrying the wider mode; a folder already
	// at 2775 is a no-op.
	d := &roster.Roster{Groups: []roster.Group{{Name: "pub", GID: 7001, Anonymous: roster.AnonRead}}}

	s := state.New()
	s.Groups["pub"] = state.Group{Name: "pub", GID: 7001, FolderExists: true, FolderPerm: 0o2770, FolderGID: 7001}
	got := Reconcile(d, s, cls())
	if len(got) != 1 || got[0].Kind != CreateGroup {
		t.Fatalf("anonymous level raises desired mode => CreateGroup heal, got %v", kinds(got))
	}
	if got[0].DirPerm != 0o2775 {
		t.Fatalf("CreateGroup must carry the anonymous mode 2775, got %04o", got[0].DirPerm)
	}

	s.Groups["pub"] = state.Group{Name: "pub", GID: 7001, FolderExists: true, FolderPerm: 0o2775, FolderGID: 7001}
	if got := Reconcile(d, s, cls()); len(got) != 0 {
		t.Fatalf("folder already at 2775 => no-op, got %v", kinds(got))
	}
}

func TestPreservesNonManagedGroups(t *testing.T) {
	// skim is in team-a (managed) and docker (non-managed, preserved). A managed
	// group change must NOT strip docker.
	d := &roster.Roster{
		Groups: []roster.Group{{Name: "team-a", GID: 7001, Members: []string{"skim"}}, {Name: "team-b", GID: 7002, Members: []string{"skim"}}},
		Users:  []roster.User{{Name: "skim", UID: 3001}},
	}
	s := state.New()
	s.Groups["team-a"] = okFolder(state.Group{Name: "team-a", GID: 7001})
	s.Groups["team-b"] = okFolder(state.Group{Name: "team-b", GID: 7002})
	u := okHome(state.User{Name: "skim", UID: 3001, Groups: []string{"team-a"}}) // managed
	u.ExtraGroups = []string{"docker"}                                           // non-managed, must survive
	s.Users["skim"] = u
	s.Smb["skim"] = state.Smb{Name: "skim", Enabled: true}

	got := Reconcile(d, s, cls())
	if len(got) != 1 || got[0].Kind != UpdateUserGroups {
		t.Fatalf("want UpdateUserGroups, got %v", kinds(got))
	}
	set := map[string]bool{}
	for _, g := range got[0].Groups {
		set[g] = true
	}
	if !set["docker"] || !set["team-a"] || !set["team-b"] {
		t.Errorf("update must preserve docker and include team-a+team-b, got %v", got[0].Groups)
	}
}

func TestCrossNameUIDCollisionRefused(t *testing.T) {
	// newbie wants uid 3001, but oldie already holds it.
	d := &roster.Roster{Users: []roster.User{{Name: "newbie", UID: 3001}}}
	s := state.New()
	s.Users["oldie"] = okHome(state.User{Name: "oldie", UID: 3001})
	got := Reconcile(d, s, cls())
	// newbie -> RefuseUser; oldie -> orphan notice
	if !hasKind(got, RefuseUser) {
		t.Fatalf("uid held by another name => RefuseUser, got %v", kinds(got))
	}
}

func TestRefuseCreateWhenNameExistsOutOfRange(t *testing.T) {
	// A pre-existing account named "alice" at an out-of-range uid (hidden from
	// managed Users) must block a create — never mutate someone else's account.
	d := &roster.Roster{Users: []roster.User{{Name: "alice", UID: 3001}}}
	s := state.New()
	s.AllUsers["alice"] = 500 // system account, out of managed range
	got := Reconcile(d, s, cls())
	if len(got) != 1 || got[0].Kind != RefuseUser {
		t.Fatalf("create colliding with out-of-range account => RefuseUser, got %v", kinds(got))
	}
}

func TestRefuseCreateOnUPGGroupMismatch(t *testing.T) {
	d := &roster.Roster{Users: []roster.User{{Name: "alice", UID: 3001}}}
	s := state.New()
	s.AllGroups["alice"] = 500 // group named alice at gid != uid (UPG needs 3001)
	got := Reconcile(d, s, cls())
	if len(got) != 1 || got[0].Kind != RefuseUser {
		t.Fatalf("UPG name/gid mismatch => RefuseUser, got %v", kinds(got))
	}
}

// The number side of the same guard. A group somebody made by hand with a gid
// inside the USER window is not a managed group, so only the unfiltered scan
// shows it; the refusal used to look among the managed groups, never matched,
// and the create went on to fail in `groupadd -g 3001` on every run.
func TestRefuseCreateWhenUPGGIDHeldByAnotherGroup(t *testing.T) {
	d := &roster.Roster{Users: []roster.User{{Name: "alice", UID: 3001}}}
	s := state.New()
	s.AllGroups["handmade"] = 3001
	got := Reconcile(d, s, cls())
	if len(got) != 1 || got[0].Kind != RefuseUser {
		t.Fatalf("UPG gid held by another group => RefuseUser, got %v", kinds(got))
	}
	if want := `UPG gid 3001 already held by group "handmade"`; got[0].Reason != want {
		t.Errorf("reason = %q, want %q", got[0].Reason, want)
	}
}

// A group with the user's name and gid == uid is the UPG an interrupted create
// left behind. The create makes no group then, so it is not a collision.
func TestCreateGoesOnWhenTheUPGAlreadyExists(t *testing.T) {
	d := &roster.Roster{Users: []roster.User{{Name: "alice", UID: 3001}}}
	s := state.New()
	s.AllGroups["alice"] = 3001
	got := Reconcile(d, s, cls())
	if len(got) != 1 || got[0].Kind != CreateUser {
		t.Fatalf("an existing UPG => CreateUser, got %v", kinds(got))
	}
}

func TestOrphanInvalidNameSurfacedNotExeced(t *testing.T) {
	// A scanned account with an unsafe name must still be SURFACED (report-only
	// Notice) but must never reach an exec argument (no DisableUser).
	d := &roster.Roster{}
	s := activeState(state.User{Name: "-x", UID: 3009}, true)
	got := Reconcile(d, s, cls())
	if hasKind(got, DisableUser) {
		t.Fatalf("invalid scanned name must NOT be exec'd, got %v", kinds(got))
	}
	if !hasKind(got, OrphanUser) {
		t.Fatalf("invalid-named orphan must still be surfaced as a Notice, got %v", kinds(got))
	}
}

// Owners drift is its own action: a group can be entirely correct and still
// have the wrong administrators.
func TestSetGroupAdminsOnDrift(t *testing.T) {
	ro := &roster.Roster{
		Groups: []roster.Group{{Name: "team-a", GID: 7001, Owners: []string{"alice"}}},
		Users:  []roster.User{{Name: "alice", UID: 3001, Groups: []string{"team-a"}}},
	}
	base := func(admins []string, known bool) *state.State {
		st := state.New()
		st.Groups["team-a"] = state.Group{
			Name: "team-a", GID: 7001,
			FolderExists: true, FolderPerm: 0o2770, FolderGID: 7001,
			Admins: admins, AdminsKnown: known,
		}
		st.AllGroups["team-a"] = 7001
		return st
	}

	t.Run("declared owner missing", func(t *testing.T) {
		got := kindsFor(t, ro, base(nil, true), SetGroupAdmins)
		if len(got) != 1 || got[0].Name != "team-a" {
			t.Fatalf("actions = %v, want one set-group-admins for team-a", got)
		}
		if len(got[0].Groups) != 1 || got[0].Groups[0] != "alice" {
			t.Errorf("admins = %v, want [alice]", got[0].Groups)
		}
	})

	t.Run("already correct is a no-op", func(t *testing.T) {
		if got := kindsFor(t, ro, base([]string{"alice"}, true), SetGroupAdmins); len(got) != 0 {
			t.Errorf("actions = %v, want none", got)
		}
	})

	// Order is not drift. gpasswd writes them sorted but a hand edit need not,
	// and re-running on a reordering would make `plan` permanently dirty.
	t.Run("order does not matter", func(t *testing.T) {
		ro2 := &roster.Roster{
			Groups: []roster.Group{{Name: "team-a", GID: 7001, Owners: []string{"bob", "alice"}}},
			Users:  []roster.User{{Name: "alice", UID: 3001}, {Name: "bob", UID: 3002}},
		}
		if got := kindsFor(t, ro2, base([]string{"alice", "bob"}, true), SetGroupAdmins); len(got) != 0 {
			t.Errorf("actions = %v, want none", got)
		}
	})

	// A backend with no gshadow cannot tell. Proposing the change anyway would
	// mean every run forever reports the same drift it can never fix.
	t.Run("unknown is not drift", func(t *testing.T) {
		if got := kindsFor(t, ro, base(nil, false), SetGroupAdmins); len(got) != 0 {
			t.Errorf("actions = %v, want none when the backend has no gshadow", got)
		}
	})
}

// kindsFor reconciles and returns the actions of one kind.
func kindsFor(t *testing.T, ro *roster.Roster, st *state.State, kind Kind) []Action {
	t.Helper()
	var out []Action
	for _, a := range Reconcile(ro, st, cls()) {
		if a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

// A group being created has no administrators yet, so declared owners must be
// applied then too -- otherwise a new team's owner is set only if someone later
// notices the drift.
func TestSetGroupAdminsOnCreate(t *testing.T) {
	ro := &roster.Roster{
		Groups: []roster.Group{{Name: "team-a", GID: 7001, Owners: []string{"alice"}}},
		Users:  []roster.User{{Name: "alice", UID: 3001}},
	}
	st := state.New() // nothing exists

	acts := Reconcile(ro, st, cls())

	at := map[Kind]int{}
	for i, a := range acts {
		at[a.Kind] = i
	}
	for _, k := range []Kind{CreateGroup, CreateUser, SetGroupAdmins} {
		if _, ok := at[k]; !ok {
			t.Fatalf("kinds = %v, want %v present", kinds(acts), k)
		}
	}
	// Order is load-bearing twice over: `gpasswd -A alice team-a` needs the
	// GROUP to exist and it needs the USER alice to exist. Emitting it in the
	// group loop fails on a fresh system with "user does not exist", and the
	// delegation then lands only if somebody runs apply again.
	if at[SetGroupAdmins] < at[CreateGroup] {
		t.Errorf("set-group-admins at %d precedes create-group at %d", at[SetGroupAdmins], at[CreateGroup])
	}
	if at[SetGroupAdmins] < at[CreateUser] {
		t.Errorf("set-group-admins at %d precedes create-user at %d", at[SetGroupAdmins], at[CreateUser])
	}
}

// okReaders marks a folder's mounted reader views as known and matching the
// named groups, so a group whose readers already agree is steady.
func okReaders(g state.Group, readers ...string) state.Group {
	g.ReaderViewsKnown = true
	g.ReaderViews = readers
	return g
}

// A team with a declared reader group emits a SetGroupReaders carrying the
// reader's name AND gid — the name says where the view goes (inside that
// group's folder) and the gid is what the mapping produces. Both come from the
// roster, so neither depends on the reader group existing on the system yet.
func TestReadersEmitSetGroupReaders(t *testing.T) {
	d := &roster.Roster{
		Groups: []roster.Group{
			{Name: "perception", GID: 7001, Readers: []string{"perception-ro"}},
			{Name: "perception-ro", GID: 7011},
		},
	}
	got := Reconcile(d, state.New(), cls())
	if !hasKind(got, SetGroupReaders) {
		t.Fatalf("want SetGroupReaders, got %v", kinds(got))
	}
	for _, a := range got {
		if a.Kind == SetGroupReaders && a.Name == "perception" {
			want := []fsops.ReaderGroup{{Name: "perception-ro", GID: 7011}}
			if !reflect.DeepEqual(a.Readers, want) {
				t.Errorf("Readers = %v; want %v", a.Readers, want)
			}
		}
	}
}

// The view is mounted inside the READER's folder, so that folder has to exist
// first — and the reader may sort after the team, which is the case that would
// otherwise pass by luck. Every SetGroupReaders therefore follows every
// CreateGroup, not just its own team's.
func TestSetGroupReadersFollowsEveryCreateGroup(t *testing.T) {
	d := &roster.Roster{
		Groups: []roster.Group{
			{Name: "aa", GID: 7001, Readers: []string{"zz-ro"}}, // reader sorts last
			{Name: "zz-ro", GID: 7011},
		},
	}
	got := Reconcile(d, state.New(), cls())
	lastCreate, firstReaders := -1, -1
	for i, a := range got {
		if a.Kind == CreateGroup {
			lastCreate = i
		}
		if a.Kind == SetGroupReaders && firstReaders < 0 {
			firstReaders = i
		}
	}
	if firstReaders < 0 || lastCreate < 0 {
		t.Fatalf("expected both kinds, got %v", kinds(got))
	}
	if firstReaders < lastCreate {
		t.Errorf("set-group-readers at %d precedes create-group at %d; the reader's folder would not exist yet", firstReaders, lastCreate)
	}
}

// When the mounted views already match the declared readers, nothing is
// proposed — the feature is idempotent, and on a folder of any size it costs one
// read of the mount table to say so.
func TestReadersSteadyWhenViewsMatch(t *testing.T) {
	d := &roster.Roster{
		Groups: []roster.Group{
			{Name: "perception", GID: 7001, Readers: []string{"perception-ro"}},
			{Name: "perception-ro", GID: 7011},
		},
	}
	s := state.New()
	s.Groups["perception"] = okReaders(okFolder(state.Group{Name: "perception", GID: 7001}), "perception-ro")
	s.Groups["perception-ro"] = okReaders(okFolder(state.Group{Name: "perception-ro", GID: 7011}))
	if got := Reconcile(d, s, cls()); hasKind(got, SetGroupReaders) {
		t.Errorf("readers already correct, but proposed %v", kinds(got))
	}
}

// A reader removed from the roster must bring the view down — while it is
// mounted, a group the roster no longer declares still reads the folder.
func TestReadersDriftWhenRosterNarrows(t *testing.T) {
	d := &roster.Roster{
		Groups: []roster.Group{{Name: "perception", GID: 7001}}, // no readers now
	}
	s := state.New()
	s.Groups["perception"] = okReaders(okFolder(state.Group{Name: "perception", GID: 7001}), "perception-ro")
	got := Reconcile(d, s, cls())
	if !hasKind(got, SetGroupReaders) {
		t.Fatalf("a stale view was not corrected: %v", kinds(got))
	}
	for _, a := range got {
		if a.Kind == SetGroupReaders && len(a.Readers) != 0 {
			t.Errorf("want an empty reader set to unmount the view, got %v", a.Readers)
		}
	}
}

func sz(n uint64) *roster.Size { s := roster.Size(n); return &s }

// findKind returns the first action of kind k, or nil.
func findKind(as []Action, k Kind) *Action {
	for i := range as {
		if as[i].Kind == k {
			return &as[i]
		}
	}
	return nil
}

// Quota actions are only proposed when a backend is enforcing; the declared value
// rides on the action, a declared 0 does not re-drift against its 1-byte
// enforcement, and removing a quota clears it.
func TestQuotaReconcile(t *testing.T) {
	no := false
	// Not enforcing: even a declared quota proposes nothing.
	d := &roster.Roster{Users: []roster.User{{Name: "intern", UID: 3067, Home: &no, Quota: sz(0)}}}
	s := state.New() // QuotaEnforced=false
	s.Users["intern"] = state.User{Name: "intern", UID: 3067}
	if a := findKind(Reconcile(d, s, cls()), SetUserQuota); a != nil {
		t.Fatal("no quota action when backend is not enforcing")
	}

	// Enforcing, intern absent: create + SetUserQuota carrying the DECLARED 0,
	// ordered after the CreateUser (the account must exist first).
	s = state.New()
	s.QuotaEnforced = true
	got := Reconcile(d, s, cls())
	q := findKind(got, SetUserQuota)
	if q == nil {
		t.Fatalf("want SetUserQuota, got %v", kinds(got))
	}
	if q.QuotaBytes != 0 {
		t.Errorf("SetUserQuota carries declared %d, want 0", q.QuotaBytes)
	}
	ci, qi := -1, -1
	for i, a := range got {
		if a.Kind == CreateUser && a.Name == "intern" {
			ci = i
		}
		if a.Kind == SetUserQuota && a.Name == "intern" {
			qi = i
		}
	}
	if ci < 0 || qi < ci {
		t.Errorf("SetUserQuota(%d) must follow CreateUser(%d)", qi, ci)
	}

	// Present with the 1-byte enforcement already in place: a declared 0 is steady.
	s = activeState(state.User{Name: "intern", UID: 3067, Quota: 1}, true)
	s.QuotaEnforced = true
	if a := findKind(Reconcile(d, s, cls()), SetUserQuota); a != nil {
		t.Errorf("declared 0 vs enforced 1 byte must not re-drift, got %+v", a)
	}

	// Quota removed from the roster but still enforced: ClearUserQuota.
	d2 := &roster.Roster{Users: []roster.User{{Name: "u", UID: 3001}}}
	s = activeState(state.User{Name: "u", UID: 3001, Quota: 100}, true)
	s.QuotaEnforced = true
	if a := findKind(Reconcile(d2, s, cls()), ClearUserQuota); a == nil {
		t.Errorf("want ClearUserQuota when roster drops a quota still in force")
	}

	// A real cap already matching: steady.
	d3 := &roster.Roster{Users: []roster.User{{Name: "u", UID: 3001, Quota: sz(100)}}}
	s = activeState(state.User{Name: "u", UID: 3001, Quota: 100}, true)
	s.QuotaEnforced = true
	if a := findKind(Reconcile(d3, s, cls()), SetUserQuota); a != nil {
		t.Errorf("matching quota must not drift, got %+v", a)
	}
}

// A `home: false` user is created without a home, and a present one never drifts
// even when no home directory exists.
func TestHomeFalse(t *testing.T) {
	no := false
	d := &roster.Roster{Users: []roster.User{{Name: "intern", UID: 3067, Home: &no}}}

	// Create: the CreateUser action must carry Home=false.
	got := Reconcile(d, state.New(), cls())
	var cu *Action
	for i := range got {
		if got[i].Kind == CreateUser && got[i].Name == "intern" {
			cu = &got[i]
		}
	}
	if cu == nil {
		t.Fatalf("want CreateUser for intern, got %v", kinds(got))
	}
	if cu.Home {
		t.Error("home: false user's CreateUser must have Home=false")
	}

	// Present but home dir absent: must NOT propose EnsureHome.
	s := activeState(state.User{Name: "intern", UID: 3067}, true) // okHome not applied → home absent
	s.Users["intern"] = state.User{Name: "intern", UID: 3067}     // HomeExists=false
	if hasKind(Reconcile(d, s, cls()), EnsureHome) {
		t.Error("home: false user must never drift into EnsureHome")
	}
}

// A read_all group is mounted on every folder it reaches, through the same
// SetGroupReaders a declared reader gets.
func TestReadAllEmitsSetGroupReaders(t *testing.T) {
	d := &roster.Roster{
		Groups: []roster.Group{
			{Name: "audit", GID: 7090, ReadAll: true},
			{Name: "perception", GID: 7001, Readers: []string{"perception-ro"}},
			{Name: "perception-ro", GID: 7011},
		},
	}
	want := map[string][]fsops.ReaderGroup{
		"perception":    {{Name: "audit", GID: 7090}, {Name: "perception-ro", GID: 7011}},
		"perception-ro": {{Name: "audit", GID: 7090}},
	}
	got := map[string][]fsops.ReaderGroup{}
	for _, a := range Reconcile(d, state.New(), cls()) {
		if a.Kind == SetGroupReaders {
			got[a.Name] = a.Readers
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SetGroupReaders = %v; want %v", got, want)
	}
}
