package reconcile

import (
	"sort"

	"github.com/lesomnus/usersync/internal/fsops"
	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/usersync/internal/state"
)

// Folders is every declared folder (usersync#54) resolved to gids and to the
// mode it must have — the declaring group's folder mode — sorted by path: what
// collection looks at, and what reconcileFolders compares against.
//
// A folder whose either group is not in the (managed) roster is left out, as a
// share is: Validate refuses an undeclared group, so that is one dropped as out
// of scope, whose folder is not ours to make or re-own.
func Folders(ro *roster.Roster) []fsops.Folder {
	group := map[string]roster.Group{}
	for _, g := range ro.Groups {
		group[g.Name] = g
	}
	var out []fsops.Folder
	for _, f := range ro.Folders() {
		og, ok1 := group[f.Owner]
		tg, ok2 := group[f.Group]
		if !ok1 || !ok2 {
			continue
		}
		out = append(out, fsops.Folder{
			Owner: f.Owner, OwnerGID: og.GID, OwnerPerm: og.Anonymous.FolderPerm(),
			Path: f.Path, Group: f.Group, GID: tg.GID,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key() < out[j].Key() })
	return out
}

// reconcileFolders returns one action per declared folder that is not as
// declared: ensure-folder when it is missing or its group or mode differs,
// folder-blocked when a link or a non-directory is in the way.
//
// A folder that exists with the declared group and mode is nothing to do, and
// finding that out cost one stat. Only a change of group walks the folder
// (fsops.EnsureFolder), and that is once: afterwards the folder's own group is
// the declared one.
//
// When nothing looked at the filesystem (FoldersKnown false) nothing is
// proposed: making and handing over are both things to do on information.
func reconcileFolders(desired *roster.Roster, actual *state.State) []Action {
	if !actual.FoldersKnown {
		return nil
	}
	var out []Action
	for _, f := range Folders(desired) {
		f := f
		cur := actual.Folders[f.Key()]
		ensure := func(why string) Action {
			return Action{Kind: EnsureFolder, Name: f.Key(), GID: f.GID, DirPerm: f.OwnerPerm, Folder: &f, Reason: why}
		}
		switch {
		case cur.Blocked != "":
			out = append(out, Action{Kind: FolderBlocked, Name: f.Key(), GID: f.GID, Folder: &f,
				Reason: reasonf("%s's; not done: %s", f.Group, cur.Blocked)})
		case !cur.Exists:
			out = append(out, ensure(reasonf("%s's; missing: make it root:%s %04o, as %s's folder is", f.Group, f.Group, f.OwnerPerm, f.Owner)))
		case cur.GID != f.GID:
			out = append(out, ensure(reasonf("%s's; its group is gid %d: hand over what is in it, then the folder", f.Group, cur.GID)))
		case cur.Perm != f.OwnerPerm:
			out = append(out, ensure(reasonf("%s's; mode %04o, want %04o as %s's folder is", f.Group, cur.Perm, f.OwnerPerm, f.Owner)))
		}
	}
	return out
}
