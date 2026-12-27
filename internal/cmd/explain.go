package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lesomnus/usersync/internal/fsops"
	"github.com/lesomnus/usersync/internal/reconcile"
	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/xli"
	"github.com/lesomnus/xli/arg"
	"github.com/lesomnus/xli/flg"
)

// NewCmdExplain answers "who can read this folder, and what makes that true".
//
// It exists because the answer stopped being written on the folder. While
// readers were POSIX ACL entries, `getfacl` told an operator the whole story for
// free; now the grant is a read-only mount, and the story is split between the
// roster (who is declared) and the mount table (what is actually in force). A
// tool that puts the two back together is not a convenience — without it this
// design is a step backwards in what an operator can find out.
func NewCmdExplain() *xli.Command {
	return &xli.Command{
		Name:  "explain",
		Brief: "show who can read a group's folder, what it lends and is lent, and what grants it",
		Synop: "For each named group (default: every group that declares readers or shares), prints the folder's mode and owner, the reader groups the roster declares, the folders it lends and is lent read-write (shares), and whether each view and share is actually mounted in THIS mount namespace. Reads only; needs no root.",

		Args: arg.Args{
			&arg.RestStrings{Name: "group", Brief: "groups to explain (default: those with readers or shares)"},
		},
		Flags: append(rosterFlags(), &flg.Switch{Name: "json", Brief: "machine-readable result"}),

		Handler: xli.OnRun(func(ctx context.Context, cmd *xli.Command, next xli.Next) error {
			c := use_config.Must(ctx)
			if err := applyCommonFlags(cmd, c); err != nil {
				return err
			}
			ro, skipped, err := loadRoster(cmd, c, c.Classifier())
			if err != nil {
				return err
			}
			warnSkipped(cmd, skipped)

			names, _ := arg.Get[[]string](cmd, "group")
			groups, err := pickGroups(ro, names)
			if err != nil {
				return err
			}

			fs := fsops.OS{}
			// A failure here is reported rather than fatal: "the mount table could
			// not be read" is itself part of the answer, and printing the declared
			// side is still worth more than an error.
			views, viewsErr := fs.ReadReaderViews(c.ViewLayout())
			shares, sharesErr := fs.ReadShares(c.ViewLayout(), reconcile.Shares(ro))
			if viewsErr == nil {
				viewsErr = sharesErr
			}
			folders := fs.ReadFolders(c.ViewLayout(), reconcile.Folders(ro))

			out := make([]groupExplain, 0, len(groups))
			for _, g := range groups {
				e := explainGroup(fs, ro, c.ViewLayout(), g, views)
				e.Lends, e.Receives = explainShares(ro, c.ViewLayout(), g.Name, shares, time.Now())
				e.Folders, e.Owns = explainFolders(ro, c.ViewLayout(), g.Name, folders)
				out = append(out, e)
			}
			if jsonRequested(cmd) {
				enc := json.NewEncoder(cmd)
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}
			if viewsErr != nil {
				fmt.Fprintf(errW(cmd), "warning: could not read the mount table, so no view or share is reported as mounted: %v\n", viewsErr)
			}
			for i, e := range out {
				if i > 0 {
					cmd.Println()
				}
				printExplain(cmd, e)
			}
			return nil
		}),
	}
}

// pickGroups resolves the named groups, or selects the ones worth explaining
// when none were named: those that grant a reader and those that are one, and
// those that lend a folder and those that are lent one.
func pickGroups(ro *roster.Roster, names []string) ([]roster.Group, error) {
	byName := map[string]roster.Group{}
	for _, g := range ro.Groups {
		byName[g.Name] = g
	}
	if len(names) > 0 {
		out := make([]roster.Group, 0, len(names))
		for _, n := range names {
			g, ok := byName[n]
			if !ok {
				return nil, fmt.Errorf("no group %q in the roster", n)
			}
			out = append(out, g)
		}
		return out, nil
	}

	involved := map[string]bool{}
	for _, g := range ro.Groups {
		if rs := ro.GroupReaders(g); len(rs) > 0 {
			involved[g.Name] = true
			for _, r := range rs {
				involved[r] = true
			}
		}
	}
	for _, s := range ro.Shares() {
		involved[s.Owner], involved[s.To] = true, true
	}
	for _, f := range ro.Folders() {
		involved[f.Owner], involved[f.Group] = true, true
	}
	var out []roster.Group
	for _, g := range ro.Groups {
		if involved[g.Name] {
			out = append(out, g)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

type readerExplain struct {
	Name    string `json:"name"`
	GID     uint32 `json:"gid"`
	View    string `json:"view"`
	Mounted bool   `json:"mounted"`
}

type groupExplain struct {
	Name    string `json:"name"`
	GID     uint32 `json:"gid"`
	Folder  string `json:"folder"`
	Exists  bool   `json:"exists"`
	Perm    uint32 `json:"perm"`
	OwnerID uint32 `json:"owner_uid"`
	GroupID uint32 `json:"owner_gid"`
	Members int    `json:"members"`
	// Anonymous is the world-facing level; it grants read to everyone, which is
	// a bigger statement than any reader group and so belongs in this answer.
	Anonymous string `json:"anonymous"`
	// Readers are the groups this one grants read-only, and Reads are the groups
	// that grant it read-only — both directions of the same relation, because an
	// operator asks it both ways.
	Readers []readerExplain `json:"readers"`
	Reads   []string        `json:"reads"`
	// Lends are the folders this group lends to another, read-write, and
	// Receives the ones lent to it (usersync#35): the same relation both ways,
	// as Readers and Reads are. Absent when there are none.
	Lends    []shareExplain `json:"lends,omitempty"`
	Receives []shareExplain `json:"receives,omitempty"`
	// Folders are the subfolders of this group's folder that another group
	// owns, and Owns the subfolders of other groups' folders that this one owns
	// (usersync#54). Absent when there are none.
	Folders []folderExplain `json:"folders,omitempty"`
	Owns    []folderExplain `json:"owns,omitempty"`
}

// folderExplain is one declared folder as `explain` reports it.
type folderExplain struct {
	In     string `json:"in"`     // the group whose folder holds it
	Folder string `json:"folder"` // <groups>/<in>/<path>
	Group  string `json:"group"`  // the group declared to own it
	GID    uint32 `json:"gid"`    // that group's gid
	Exists bool   `json:"exists"`
	// OwnerGID and Perm are what is on disk now, when it exists.
	OwnerGID uint32 `json:"owner_gid"`
	Perm     uint32 `json:"perm"`
	// WantPerm is the mode it is held to: the holding group's folder mode.
	WantPerm uint32 `json:"want_perm"`
	// Blocked is why it cannot be made or handed over, when it cannot.
	Blocked string `json:"blocked,omitempty"`
}

// explainFolders lists the declared folders inside group's folder, and the ones
// group owns inside others'.
func explainFolders(ro *roster.Roster, l fsops.ViewLayout, group string, probes map[string]fsops.FolderProbe) (holds, owns []folderExplain) {
	for _, f := range reconcile.Folders(ro) {
		if f.Owner != group && f.Group != group {
			continue
		}
		p := probes[f.Key()]
		e := folderExplain{
			In: f.Owner, Folder: f.Dir(l.Groups), Group: f.Group, GID: f.GID,
			Exists: p.Exists, OwnerGID: p.GID, Perm: p.Perm, WantPerm: f.OwnerPerm, Blocked: p.Blocked,
		}
		if f.Owner == group {
			holds = append(holds, e)
		}
		if f.Group == group && f.Owner != group {
			owns = append(owns, e)
		}
	}
	return holds, owns
}

// folderStatus is a declared folder's state in a line of `explain`.
func folderStatus(f folderExplain) string {
	switch {
	case f.Blocked != "":
		return "NOT DONE — " + f.Blocked
	case !f.Exists:
		return "MISSING — the next apply makes it"
	case f.OwnerGID != f.GID:
		return fmt.Sprintf("group is gid %d — the next apply hands it over", f.OwnerGID)
	case f.Perm != f.WantPerm:
		return fmt.Sprintf("mode=%04o, want %04o — the next apply sets it", f.Perm, f.WantPerm)
	default:
		return fmt.Sprintf("mode=%04o", f.Perm)
	}
}

// shareExplain is one share as `explain` reports it.
type shareExplain struct {
	From   string `json:"from"`
	Folder string `json:"folder"` // the folder lent: <groups>/<from>/<path>
	To     string `json:"to"`
	Mount  string `json:"mount"` // where it appears: <groups>/<to>/<at>
	// Until is the last day of the loan as the roster writes it, inclusive.
	Until   string `json:"until,omitempty"`
	Expired bool   `json:"expired"`
	// Mounted: the declared share is mounted, in THIS mount namespace.
	Mounted bool `json:"mounted"`
	// Blocked is why it cannot be mounted, when it cannot.
	Blocked string `json:"blocked,omitempty"`
	// Missing: the folder does not exist yet and the share says `create`, so
	// the next apply makes it and mounts it (usersync#39).
	Missing bool `json:"missing,omitempty"`
}

// explainShares lists the shares group lends and receives, each with its mount
// state as probed from here.
func explainShares(ro *roster.Roster, l fsops.ViewLayout, group string, probes map[string]fsops.ShareProbe, now time.Time) (lends, receives []shareExplain) {
	for _, s := range ro.Shares() {
		if s.Owner != group && s.To != group {
			continue
		}
		fs := fsops.Share{Owner: s.Owner, Path: s.Path, To: s.To, At: s.At}
		p := probes[fs.Key()]
		e := shareExplain{
			From:    s.Owner,
			Folder:  fs.Source(l.Groups),
			To:      s.To,
			Mount:   fs.Point(l.Groups),
			Expired: s.Expired(now),
			Mounted: p.Correct,
			Blocked: p.Blocked,
			Missing: p.SourceMissing,
		}
		if s.Until != nil {
			e.Until = s.Until.String()
		}
		if s.Owner == group {
			lends = append(lends, e)
		} else {
			receives = append(receives, e)
		}
	}
	return lends, receives
}

// shareStatus is a share's state in a line of `explain`.
func shareStatus(s shareExplain) string {
	switch {
	case s.Expired && s.Mounted:
		return "EXPIRED but still mounted — the next apply takes it down"
	case s.Expired:
		return "expired"
	case s.Mounted:
		return "mounted"
	case s.Blocked != "":
		return "NOT MOUNTED — " + s.Blocked
	case s.Missing:
		return "NOT MOUNTED — the folder does not exist yet; the next apply makes it (create: true) and mounts it"
	default:
		return "NOT MOUNTED — nobody in the receiving group can reach it from here"
	}
}

func shareTerm(s shareExplain) string {
	if s.Until == "" {
		return "read-write"
	}
	return "read-write, until " + s.Until
}

func explainGroup(fs fsops.OS, ro *roster.Roster, l fsops.ViewLayout, g roster.Group, views map[string][]string) groupExplain {
	folder := filepath.Join(l.Groups, g.Name)
	e := groupExplain{
		Name:      g.Name,
		GID:       g.GID,
		Folder:    folder,
		Members:   len(ro.GroupMembership(g)),
		Anonymous: g.Anonymous.String(),
	}
	e.Exists, e.Perm, e.OwnerID, e.GroupID = fs.Stat(folder)

	gidOf := map[string]uint32{}
	for _, other := range ro.Groups {
		gidOf[other.Name] = other.GID
		for _, r := range ro.GroupReaders(other) {
			if r == g.Name {
				e.Reads = append(e.Reads, other.Name)
			}
		}
	}
	sort.Strings(e.Reads)

	mounted := map[string]bool{}
	for _, r := range views[g.Name] {
		mounted[r] = true
	}
	for _, r := range ro.GroupReaders(g) {
		e.Readers = append(e.Readers, readerExplain{
			Name:    r,
			GID:     gidOf[r],
			View:    l.Path(g.Name, r),
			Mounted: mounted[r],
		})
	}
	sort.Slice(e.Readers, func(i, j int) bool { return e.Readers[i].Name < e.Readers[j].Name })
	return e
}

func printExplain(cmd *xli.Command, e groupExplain) {
	cmd.Printf("%s  gid=%d  %s\n", e.Name, e.GID, e.Folder)
	if e.Exists {
		cmd.Printf("  folder   mode=%04o owner=%d:%d, %d member(s)\n", e.Perm, e.OwnerID, e.GroupID, e.Members)
	} else {
		cmd.Printf("  folder   MISSING — apply has not created it, %d member(s)\n", e.Members)
	}
	if e.Anonymous != "none" {
		cmd.Printf("  world    anonymous %s — every signed-in user and the web's anonymous identity can read this\n", e.Anonymous)
	}

	switch {
	case len(e.Readers) == 0:
		cmd.Println("  readers  none declared")
	default:
		cmd.Println("  readers  declared in the roster, granted by a read-only view of this folder:")
		for _, r := range e.Readers {
			status := "mounted"
			if !r.Mounted {
				// Not an error on its own: a view is per mount namespace, so a
				// command run outside the serving container is expected to see none.
				status = "NOT MOUNTED — nobody in this group can read it from here"
			}
			cmd.Printf("    %-24s gid=%-6d %s   %s\n", r.Name, r.GID, r.View, status)
		}
	}
	if len(e.Reads) > 0 {
		cmd.Printf("  reads    this group is a reader of: %s\n", strings.Join(e.Reads, ", "))
	}
	for _, s := range e.Lends {
		cmd.Printf("  lends    %s to %s (%s) at %s   %s\n", s.Folder, s.To, shareTerm(s), s.Mount, shareStatus(s))
	}
	for _, s := range e.Receives {
		cmd.Printf("  receives %s from %s (%s) at %s   %s\n", s.Folder, s.From, shareTerm(s), s.Mount, shareStatus(s))
	}
	for _, f := range e.Folders {
		cmd.Printf("  folder   %s is %s's to write (gid=%d)   %s\n", f.Folder, f.Group, f.GID, folderStatus(f))
	}
	for _, f := range e.Owns {
		cmd.Printf("  owns     %s, in %s's folder   %s\n", f.Folder, f.In, folderStatus(f))
	}
}
