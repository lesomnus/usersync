package reconcile

import (
	"reflect"
	"strings"
	"testing"

	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/usersync/internal/state"
)

// folderRoster: public (anonymous read) holds reports, which is team-a's.
func folderRoster() *roster.Roster {
	return &roster.Roster{Groups: []roster.Group{
		{Name: "public", GID: 7004, Anonymous: roster.AnonRead, Folders: []roster.Folder{{Path: "reports", Group: "team-a"}}},
		{Name: "team-a", GID: 7001},
	}}
}

// folderState: both groups present with correct folders, and the declared
// folder as given (nil: nothing looked).
func folderState(f *state.Folder) *state.State {
	s := state.New()
	pub := okFolder(state.Group{Name: "public", GID: 7004})
	pub.FolderPerm = 0o2775
	s.Groups["public"] = pub
	s.Groups["team-a"] = okFolder(state.Group{Name: "team-a", GID: 7001})
	s.SharesKnown = true
	if f != nil {
		s.FoldersKnown = true
		s.Folders["public/reports"] = *f
	}
	return s
}

func folderActions(as []Action) []Action {
	var out []Action
	for _, a := range as {
		if a.Kind == EnsureFolder || a.Kind == FolderBlocked {
			out = append(out, a)
		}
	}
	return out
}

func TestFolderReconcile(t *testing.T) {
	for _, tc := range []struct {
		what   string
		cur    *state.Folder
		kind   Kind   // the one action expected; -1 for none
		reason string // a substring of its reason
	}{
		{"as declared", &state.Folder{Exists: true, GID: 7001, Perm: 0o2775}, -1, ""},
		{"missing", &state.Folder{}, EnsureFolder, "missing"},
		{"another group's", &state.Folder{Exists: true, GID: 7004, Perm: 0o2775}, EnsureFolder, "hand over"},
		{"mode drifted", &state.Folder{Exists: true, GID: 7001, Perm: 0o2770}, EnsureFolder, "mode 2770, want 2775"},
		{"a link in the way", &state.Folder{Blocked: "x is a symbolic link"}, FolderBlocked, "symbolic link"},
		{"nothing looked", nil, -1, ""},
	} {
		t.Run(tc.what, func(t *testing.T) {
			got := folderActions(Reconcile(folderRoster(), folderState(tc.cur), cls()))
			if tc.kind < 0 {
				if len(got) != 0 {
					t.Fatalf("actions %+v; want none", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("actions %+v; want one %s", got, tc.kind)
			}
			a := got[0]
			if a.Kind != tc.kind || a.Name != "public/reports" || a.GID != 7001 || !strings.Contains(a.Reason, tc.reason) {
				t.Errorf("action = %s %s gid=%d (%s); want %s public/reports gid=7001 mentioning %q", a.Kind, a.Name, a.GID, a.Reason, tc.kind, tc.reason)
			}
			if a.Folder == nil {
				t.Fatal("the action carries no folder")
			}
			if f := *a.Folder; f.Owner != "public" || f.OwnerGID != 7004 || f.OwnerPerm != 0o2775 || f.Path != "reports" || f.Group != "team-a" || f.GID != 7001 {
				t.Errorf("the folder carried is %+v", f)
			}
		})
	}
}

// A blocked folder is a notice, not a change: it does not make a run fail, and
// an idle roster with one stays idle.
func TestFolderBlockedIsANotice(t *testing.T) {
	if c := FolderBlocked.Class(); c != Notice {
		t.Errorf("folder-blocked is class %v; want Notice", c)
	}
	if c := EnsureFolder.Class(); c != Change {
		t.Errorf("ensure-folder is class %v; want Change", c)
	}
}

// The folder is made after the group folder it is in: in a first run both are
// missing, and create-group comes first.
func TestFolderComesAfterItsGroupFolder(t *testing.T) {
	s := state.New()
	s.SharesKnown, s.FoldersKnown = true, true
	var kinds []string
	for _, a := range Reconcile(folderRoster(), s, cls()) {
		if a.Kind == CreateGroup || a.Kind == EnsureFolder {
			kinds = append(kinds, a.Kind.String()+" "+a.Name)
		}
	}
	want := []string{"create-group public", "create-group team-a", "ensure-folder public/reports"}
	if !reflect.DeepEqual(kinds, want) {
		t.Errorf("order %q; want %q", kinds, want)
	}
}

// A folder whose group is not one this installation manages is not ours to
// make or re-own, as a share to such a group is not ours to mount.
func TestFolderOfUnmanagedGroupIsSkipped(t *testing.T) {
	ro := folderRoster()
	ro.Groups = ro.Groups[:1] // team-a dropped as out of scope
	if fs := Folders(ro); len(fs) != 0 {
		t.Errorf("Folders = %+v; want none", fs)
	}
}
