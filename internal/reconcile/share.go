package reconcile

import (
	"slices"
	"sort"
	"time"

	"github.com/lesomnus/usersync/internal/fsops"
	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/usersync/internal/state"
)

// desiredShare is a declared share resolved to gids, with its date kept.
type desiredShare struct {
	fsops.Share
	Until *roster.Date
}

func (d desiredShare) expired(now time.Time) bool {
	return roster.Share{Until: d.Until}.Expired(now)
}

// resolveShares resolves every declared share — expired ones too — to the gids
// of its two groups, sorted by mountpoint. A share whose either group is not in
// the (managed) roster is left out: Validate refuses an undeclared group, so
// that is one dropped as out of scope, which is not ours to mount into or from.
//
// A `create` share carries the mode its folder is made with: the giver's team
// folder's, from the same Anonymous.FolderPerm the group folder is held to.
func resolveShares(ro *roster.Roster) []desiredShare {
	group := map[string]roster.Group{}
	for _, g := range ro.Groups {
		group[g.Name] = g
	}
	var out []desiredShare
	for _, s := range ro.Shares() {
		og, ok1 := group[s.Owner]
		tg, ok2 := group[s.To]
		if !ok1 || !ok2 {
			continue
		}
		fs := fsops.Share{Owner: s.Owner, OwnerGID: og.GID, Path: s.Path, To: s.To, ToGID: tg.GID, At: s.At}
		if s.Create {
			fs.Create, fs.SourcePerm = true, og.Anonymous.FolderPerm()
		}
		out = append(out, desiredShare{Share: fs, Until: s.Until})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key() < out[j].Key() })
	return out
}

// Shares is every declared share as a mount sees it, expired ones included:
// what collection probes. Whether one is still in force is decided here, by
// Reconcile, against the State's clock.
func Shares(ro *roster.Roster) []fsops.Share {
	ds := resolveShares(ro)
	out := make([]fsops.Share, len(ds))
	for i, d := range ds {
		out[i] = d.Share
	}
	return out
}

// reconcileShares returns the share actions in two halves: down, the mounts to
// take away, which run before the reader views; and up, the mounts to make and
// the shares that cannot be, which run after them.
//
// A share in force is mounted unless it is already Correct, which is what makes
// a quiet cycle do nothing. A share past its date, or no longer declared, or
// mounted wrong with nothing to replace it, comes down. Every decision is a
// comparison of mount state; nothing here looks inside the lent folder.
//
// One case is not about the share at all. A reader view of a team is an
// id-mapped --rbind of its whole folder, and the kernel will not id-map a tree
// that holds an id-mapped mount — so a team that RECEIVES a share cannot have a
// new view made while the share is up (EPERM). When this cycle is about to mount
// a view of such a team, its received shares are taken down first and put back
// after: a moment of the empty mountpoint for new lookups (a lazy unmount leaves
// open files working), instead of a reader grant that can never be made. It also
// means a view never contains the share: lent to a team is not lent to that
// team's readers.
func reconcileShares(desired *roster.Roster, actual *state.State, readerActions []Action) (down, up []Action) {
	viewsToMount := map[string]bool{}
	for _, a := range readerActions {
		cur, ok := actual.Groups[a.Name]
		for _, r := range a.Readers {
			if !ok || !cur.ReaderViewsKnown || !slices.Contains(cur.ReaderViews, r.Name) {
				viewsToMount[a.Name] = true
			}
		}
	}

	unmount := func(key string, gid uint32, why string) Action {
		return Action{Kind: UnmountShare, Name: key, GID: gid, Reason: why}
	}
	mount := func(d desiredShare, why string) Action {
		s := d.Share
		return Action{Kind: MountShare, Name: d.Key(), GID: d.ToGID, Share: &s, Reason: why}
	}
	// create makes a `create` share's missing folder (usersync#39), right
	// before its mount.
	create := func(d desiredShare, why string) Action {
		s := d.Share
		return Action{Kind: CreateShareSource, Name: d.SourceKey(), GID: d.OwnerGID, DirPerm: d.SourcePerm, Share: &s,
			Reason: reasonf("lent to %s at %s; %s: make it root:%s %04o, as %s's folder is", d.To, d.At, why, d.Owner, d.SourcePerm, d.Owner)}
	}

	declared := map[string]bool{}
	for _, d := range resolveShares(desired) {
		key := d.Key()
		declared[key] = true
		cur := actual.Shares[key]
		lent := describeShare(d)
		if d.expired(actual.Now) {
			if cur.Mounted {
				down = append(down, unmount(key, d.ToGID, lent+"; that day has passed"))
			}
			continue
		}
		switch {
		case !actual.SharesKnown:
			// The mount table could not be read. MountShare looks again itself
			// and leaves a correct share alone, so asking is safe; nothing is
			// taken down on no information. Nor is anything made over: making
			// the folder takes only what is missing.
			if d.Create {
				up = append(up, create(d, "mount state unknown; whatever is missing"))
			}
			up = append(up, mount(d, lent+"; mount state unknown"))
		case cur.Correct && viewsToMount[d.To]:
			down = append(down, unmount(key, d.ToGID, reasonf("%s; down while %s's reader views are made, back up below", lent, d.To)))
			up = append(up, mount(d, reasonf("%s; back up after %s's reader views", lent, d.To)))
		case cur.Correct:
			// in force and mounted as declared — no-op.
		case cur.Blocked != "":
			if cur.Mounted {
				down = append(down, unmount(key, d.ToGID, lent+"; the mount is not the declared share and cannot be remade: "+cur.Blocked))
			}
			up = append(up, Action{Kind: ShareBlocked, Name: key, GID: d.ToGID, Reason: lent + "; not mounted: " + cur.Blocked})
		case cur.SourceMissing:
			if cur.Mounted {
				down = append(down, unmount(key, d.ToGID, lent+"; the folder it showed is gone, made again below"))
			}
			up = append(up, create(d, "missing"), mount(d, lent))
		case cur.Mounted:
			up = append(up, mount(d, lent+"; the mount there is not the declared share, remount"))
		default:
			up = append(up, mount(d, lent))
		}
	}

	if !actual.SharesKnown {
		return down, up
	}
	keys := make([]string, 0, len(actual.Shares))
	for k := range actual.Shares {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if declared[k] || !actual.Shares[k].Mounted {
			continue
		}
		down = append(down, unmount(k, 0, "a share mount no declaration explains (removed from the roster)"))
	}
	return down, up
}

// describeShare is "lent by A: proj (until 2027-03-31)" for a report line.
func describeShare(d desiredShare) string {
	s := reasonf("lent by %s: %s", d.Owner, d.Path)
	if d.Until != nil {
		s += reasonf(" until %s", d.Until)
	}
	return s
}
