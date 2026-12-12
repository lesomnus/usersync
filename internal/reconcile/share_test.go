package reconcile

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/usersync/internal/state"
)

var kst = time.FixedZone("KST", 9*3600)

func date(s string) *roster.Date {
	d, err := roster.ParseDate(s)
	if err != nil {
		panic(err)
	}
	return &d
}

// shareRoster: team-a lends proj to team-b at collab/proj, until a date if one
// is given.
func shareRoster(until *roster.Date) *roster.Roster {
	return &roster.Roster{Groups: []roster.Group{
		{Name: "team-a", GID: 7001, Shares: []roster.Share{{Path: "proj", To: "team-b", At: "collab/proj", Until: until}}},
		{Name: "team-b", GID: 7002},
	}}
}

// shareState: both groups present with correct folders, the given shares'
// mount state known, and the clock at now.
func shareState(now time.Time, shares map[string]state.Share) *state.State {
	s := state.New()
	s.Groups["team-a"] = okFolder(state.Group{Name: "team-a", GID: 7001})
	s.Groups["team-b"] = okFolder(state.Group{Name: "team-b", GID: 7002})
	s.SharesKnown = true
	s.Now = now
	for k, v := range shares {
		s.Shares[k] = v
	}
	return s
}

type shareStep struct {
	Kind Kind
	Name string
}

func shareSteps(as []Action) []shareStep {
	var out []shareStep
	for _, a := range as {
		switch a.Kind {
		case MountShare, UnmountShare, ShareBlocked, SetGroupReaders, CreateShareSource:
			out = append(out, shareStep{a.Kind, a.Name})
		}
	}
	return out
}

// The lifecycle, one row per moment: mounted when declared, left alone once
// mounted (idempotent), not touched and reported when it cannot be mounted,
// taken down when its date has passed or the declaration is gone, and replaced
// when the mount there is not the declared one.
func TestShareLifecycle(t *testing.T) {
	const key = "team-b/collab/proj"
	before := time.Date(2027, 3, 31, 23, 59, 59, 0, kst)
	after := time.Date(2027, 4, 1, 0, 0, 0, 0, kst)
	mounted := state.Share{Mounted: true, Correct: true}

	for _, tc := range []struct {
		what   string
		ro     *roster.Roster
		actual *state.State
		want   []shareStep
	}{
		{"declared, not mounted", shareRoster(nil), shareState(before, nil),
			[]shareStep{{MountShare, key}}},
		{"declared and mounted: nothing to do", shareRoster(date("2027-03-31")), shareState(before, map[string]state.Share{key: mounted}),
			nil},
		{"the last day is still in force", shareRoster(date("2027-03-31")), shareState(before, nil),
			[]shareStep{{MountShare, key}}},
		{"expired: lazy unmount", shareRoster(date("2027-03-31")), shareState(after, map[string]state.Share{key: mounted}),
			[]shareStep{{UnmountShare, key}}},
		{"expired and already down: nothing", shareRoster(date("2027-03-31")), shareState(after, nil),
			nil},
		{"removed from the roster: unmount", &roster.Roster{Groups: shareRoster(nil).Groups[:1:1]}, shareState(before, map[string]state.Share{key: {Mounted: true}}),
			[]shareStep{{UnmountShare, key}}},
		{"blocked: a notice, no mount", shareRoster(nil), shareState(before, map[string]state.Share{key: {Blocked: "not empty"}}),
			[]shareStep{{ShareBlocked, key}}},
		{"stale mount whose source is gone: down, and a notice", shareRoster(nil), shareState(before, map[string]state.Share{key: {Mounted: true, Blocked: "missing"}}),
			[]shareStep{{UnmountShare, key}, {ShareBlocked, key}}},
		{"stale mount: remount", shareRoster(nil), shareState(before, map[string]state.Share{key: {Mounted: true}}),
			[]shareStep{{MountShare, key}}},
	} {
		got := shareSteps(Reconcile(tc.ro, tc.actual, cls()))
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %v\nwant %v", tc.what, got, tc.want)
		}
	}
}

// The mount carries everything the executor needs, and the report says whose
// folder it is and until when.
func TestMountShareCarriesTheShare(t *testing.T) {
	got := Reconcile(shareRoster(date("2027-03-31")), shareState(time.Date(2027, 1, 1, 0, 0, 0, 0, kst), nil), cls())
	var a *Action
	for i := range got {
		if got[i].Kind == MountShare {
			a = &got[i]
		}
	}
	if a == nil || a.Share == nil {
		t.Fatalf("no mount-share with a share in %v", kinds(got))
	}
	s := *a.Share
	if s.Owner != "team-a" || s.OwnerGID != 7001 || s.Path != "proj" || s.To != "team-b" || s.ToGID != 7002 || s.At != "collab/proj" {
		t.Errorf("share = %+v", s)
	}
	if a.GID != 7002 || !strings.Contains(a.Reason, "team-a") || !strings.Contains(a.Reason, "2027-03-31") {
		t.Errorf("action = %+v", a)
	}
}

// Without a readable mount table nothing comes down, and the declared shares
// are asked for — MountShare leaves a correct one alone.
func TestSharesUnknown(t *testing.T) {
	s := shareState(time.Date(2027, 1, 1, 0, 0, 0, 0, kst), nil)
	s.SharesKnown = false
	got := shareSteps(Reconcile(shareRoster(nil), s, cls()))
	if want := []shareStep{{MountShare, "team-b/collab/proj"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v; want %v", got, want)
	}
}

// A view of team-b is an id-mapped rbind of its folder, which the kernel refuses
// while a share is mounted inside it. When a view of team-b is about to be
// MOUNTED, its received share comes down first and goes back up after; when
// team-b's views are only being taken away, the share is left alone.
func TestSharesStepAsideForTheReceiversViews(t *testing.T) {
	const key = "team-b/collab/proj"
	ro := shareRoster(nil)
	ro.Groups = append(ro.Groups, roster.Group{Name: "team-b-ro", GID: 7003})
	ro.Groups[1].Readers = []string{"team-b-ro"}

	s := shareState(time.Date(2027, 1, 1, 0, 0, 0, 0, kst), map[string]state.Share{key: {Mounted: true, Correct: true}})
	s.Groups["team-b-ro"] = okFolder(state.Group{Name: "team-b-ro", GID: 7003})
	s.Groups["team-b"] = okReaders(s.Groups["team-b"]) // no view yet
	got := shareSteps(Reconcile(ro, s, cls()))
	want := []shareStep{{UnmountShare, key}, {SetGroupReaders, "team-b"}, {MountShare, key}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("a view to mount:\n got %v\nwant %v", got, want)
	}

	// The view is up already: nothing moves.
	s.Groups["team-b"] = okReaders(s.Groups["team-b"], "team-b-ro")
	if got := shareSteps(Reconcile(ro, s, cls())); len(got) != 0 {
		t.Errorf("with the view in place: %v; want nothing", got)
	}

	// A reader taken away only unmounts: the share stays up.
	ro.Groups[1].Readers = nil
	got = shareSteps(Reconcile(ro, s, cls()))
	if want := []shareStep{{SetGroupReaders, "team-b"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("a view to take away:\n got %v\nwant %v", got, want)
	}
}

// createRoster is shareRoster with `create: true`, and team-a at the given
// anonymous level.
func createRoster(anon roster.Anonymous) *roster.Roster {
	ro := shareRoster(nil)
	ro.Groups[0].Anonymous = anon
	ro.Groups[0].Shares[0].Create = true
	return ro
}

// A `create` share whose folder is missing (usersync#39): the folder is made,
// then mounted, in that order, and only when the probe found it missing. A
// blocked share stays blocked — `create` makes a folder, not a way past a
// non-empty point or a link.
func TestShareCreate(t *testing.T) {
	const key = "team-b/collab/proj"
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, kst)
	for _, tc := range []struct {
		what  string
		probe map[string]state.Share
		want  []shareStep
	}{
		{"missing: make it, then mount", map[string]state.Share{key: {SourceMissing: true}},
			[]shareStep{{CreateShareSource, "team-a/proj"}, {MountShare, key}}},
		{"there already: just mount", nil,
			[]shareStep{{MountShare, key}}},
		{"mounted and correct: nothing", map[string]state.Share{key: {Mounted: true, Correct: true}},
			nil},
		{"a stale mount of a folder since deleted: down, make, mount", map[string]state.Share{key: {Mounted: true, SourceMissing: true}},
			[]shareStep{{UnmountShare, key}, {CreateShareSource, "team-a/proj"}, {MountShare, key}}},
		{"blocked: still only a notice", map[string]state.Share{key: {Blocked: "is a symbolic link"}},
			[]shareStep{{ShareBlocked, key}}},
	} {
		got := shareSteps(Reconcile(createRoster(roster.AnonNone), shareState(now, tc.probe), cls()))
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %v\nwant %v", tc.what, got, tc.want)
		}
	}

	// Past its date nothing is made.
	ro := createRoster(roster.AnonNone)
	ro.Groups[0].Shares[0].Until = date("2026-12-31")
	if got := shareSteps(Reconcile(ro, shareState(now, map[string]state.Share{key: {SourceMissing: true}}), cls())); got != nil {
		t.Errorf("an expired share: %v; want nothing", got)
	}
}

// The folder is made as the giver's team folder is: root:<giver> and the mode
// Anonymous.FolderPerm gives that group, setgid included.
func TestShareCreateCarriesTheGiversFolderMode(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, kst)
	for anon, perm := range map[roster.Anonymous]uint32{
		roster.AnonNone:  0o2770,
		roster.AnonRead:  0o2775,
		roster.AnonWrite: 0o2777,
	} {
		got := Reconcile(createRoster(anon), shareState(now, map[string]state.Share{"team-b/collab/proj": {SourceMissing: true}}), cls())
		var a *Action
		for i := range got {
			if got[i].Kind == CreateShareSource {
				a = &got[i]
			}
		}
		if a == nil || a.Share == nil {
			t.Fatalf("%s: no create-share-source in %v", anon, kinds(got))
		}
		if a.Name != "team-a/proj" || a.GID != 7001 || a.DirPerm != perm || a.Kind.Class() != Change {
			t.Errorf("%s: action = %+v", anon, a)
		}
		if s := *a.Share; !s.Create || s.SourcePerm != perm || s.OwnerGID != 7001 || s.Path != "proj" {
			t.Errorf("%s: share = %+v", anon, s)
		}
		if want := fmt.Sprintf("root:team-a %04o", perm); !strings.Contains(a.Reason, want) {
			t.Errorf("%s: reason %q does not say %q", anon, a.Reason, want)
		}
	}
	// A share without `create` carries no mode, and the probe asks it for none.
	for _, s := range Shares(shareRoster(nil)) {
		if s.Create || s.SourcePerm != 0 {
			t.Errorf("a share without create: %+v", s)
		}
	}
}

// Without a mount table a `create` share is asked to be made too: making it
// touches only what is missing, and MountShare checks again.
func TestSharesUnknownCreate(t *testing.T) {
	s := shareState(time.Date(2027, 1, 1, 0, 0, 0, 0, kst), nil)
	s.SharesKnown = false
	got := shareSteps(Reconcile(createRoster(roster.AnonNone), s, cls()))
	if want := []shareStep{{CreateShareSource, "team-a/proj"}, {MountShare, "team-b/collab/proj"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v; want %v", got, want)
	}
}

// Shares into a group that is not managed here are not ours to mount.
func TestShareToUnmanagedGroupIsSkipped(t *testing.T) {
	ro := &roster.Roster{Groups: []roster.Group{
		{Name: "team-a", GID: 7001, Shares: []roster.Share{{Path: "p", To: "elsewhere", At: "p"}}},
	}}
	if got := Shares(ro); len(got) != 0 {
		t.Errorf("Shares = %v; want none", got)
	}
}
