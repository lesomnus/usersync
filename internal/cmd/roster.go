package cmd

import (
	"context"
	"encoding/json"
	"io"
	"sort"
	"time"

	"github.com/lesomnus/usersync/internal/fsops"
	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/xli"
	"github.com/lesomnus/xli/flg"
)

// `usersync roster` prints the DECLARATION, where `export` prints what the
// system actually has.
//
// The distinction matters to a caller deciding whether someone is allowed to do
// something. `owners` is applied to /etc/gshadow, so the two normally agree —
// but "normally" is not a basis for an authorization check, and the roster is
// what an operator reviewed and committed. Asking the system instead would mean
// that anyone who could edit gshadow directly could grant themselves the
// delegation, which is a longer way round to the same place but a way round.
//
// It exists in JSON because the consumer is another program: darak shells out to
// `usersync roster` and reads its stdout, and JSON is the natural wire format for
// that subprocess boundary — stable to parse and independent of this file's YAML
// schema, which is free to move without breaking the reader.
func NewCmdRoster() *xli.Command {
	return &xli.Command{
		Name:  "roster",
		Brief: "print the declared roster (not the system state — see `export`)",
		Synop: "Loads and validates roster.yaml and prints the entries this installation manages. Unlike `export`, which scans the system, this is the declaration as written — what an operator committed, which is what an authorization decision should rest on.",

		Flags: append(rosterFlags(),
			&flg.Switch{Name: "annotated", Brief: "print the effective roster as YAML, each entry commented with where it came from (git or the live overlay)"},
		),

		Handler: xli.OnRun(func(ctx context.Context, cmd *xli.Command, next xli.Next) error {
			c := use_config.Must(ctx)
			if err := applyCommonFlags(cmd, c); err != nil {
				return err
			}
			cls := c.Classifier()

			// With a live overlay configured this is the EFFECTIVE roster — git
			// with the overlay applied — because that is what the server enforces,
			// and an authorization decision resting on git alone would honour a
			// grant the overlay has already revoked. `source` and the `live` /
			// `status_origin` fields say which parts came from where.
			e, err := loadEffective(cmd, c, cls)
			if err != nil {
				return err
			}
			warnSkipped(cmd, e.Skipped)

			if annotated, _ := flg.Get[bool](cmd, "annotated"); annotated {
				_, err := io.WriteString(cmd, renderAnnotated(e))
				return err
			}
			enc := json.NewEncoder(cmd)
			enc.SetIndent("", "  ")
			return enc.Encode(newRosterView(e, c.Paths.Home, c.ViewLayout()))
		}),
	}
}

// rosterView is the JSON shape. Written out rather than tagging the roster
// structs, so the YAML schema and this wire format can move independently —
// the YAML is a file people edit, and this is an interface another program
// parses.
//
// It is part of the documented interface (docs/interface.md), and
// internal/integration pins it byte for byte. Adding a field is compatible;
// renaming, removing or changing what a field means is not, and bumps Schema.
type rosterView struct {
	// Schema is the version of this shape. A consumer that finds a number it does
	// not know should refuse rather than guess, because the change that bumped it
	// was by definition one an old reader would misread.
	Schema int `json:"schema"`
	// Paths are this installation's bases, as configured. A consumer that serves
	// files learns where homes and team folders are from here rather than from a
	// constant of its own.
	Paths  pathsView   `json:"paths"`
	Groups []groupView `json:"groups"`
	Users  []userView  `json:"users"`
	// Source is present when an overlay is configured (usersync#36): what this
	// effective roster was built from, so a consumer can tell when its own write
	// has been taken in.
	Source *sourceView `json:"source,omitempty"`
}

type sourceView struct {
	// RosterSHA256 is the hex sha256 of roster.yaml as read.
	RosterSHA256 string `json:"roster_sha256"`
	// OverlayGeneration is the overlay's generation; 0 when the file does not
	// exist yet.
	OverlayGeneration uint64 `json:"overlay_generation"`
	// Issues are the overlay entries that were NOT applied, and why.
	Issues []issueView `json:"issues"`
}

type issueView struct {
	Kind   string `json:"kind"` // dangling | redundant | invalid
	Group  string `json:"group,omitempty"`
	Field  string `json:"field"` // members | owners | readers | status
	Name   string `json:"name"`
	Detail string `json:"detail"`
}

// liveView is what the overlay changed on a group, per list. Only APPLIED
// entries are here; a group the overlay did not change has no `live` at all,
// which means "as git declares".
type liveView struct {
	Members deltaView `json:"members"`
	Owners  deltaView `json:"owners"`
	Readers deltaView `json:"readers"`
}

type deltaView struct {
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
}

type pathsView struct {
	Home   string `json:"home"`
	Groups string `json:"groups"`
	// Views is the view namespace when one is configured (usersync#13).
	Views string `json:"views,omitempty"`
}

// viewEntry is one read-only view a group holds: the team it shows, and where
// apply mounts it. The path is usersync's to decide (docs/interface.md 1.1), so a
// consumer opens it as given and never builds it.
type viewEntry struct {
	Team string `json:"team"`
	Path string `json:"path"`
}

// rosterSchema is the current rosterView.Schema. See docs/interface.md before
// changing it.
const rosterSchema = 2

type groupView struct {
	Name        string   `json:"name"`
	GID         uint32   `json:"gid"`
	Description string   `json:"description,omitempty"`
	Owners      []string `json:"owners"`
	Readers     []string `json:"readers"`
	// Views is the other side of Readers: the teams THIS group may read, each
	// with the path of its view. Readers says who may read a folder; Views says
	// where a member of this group finds what they may read.
	Views   []viewEntry `json:"views"`
	Members []string    `json:"members"`
	All     bool        `json:"all,omitempty"`
	// ReadAll is a display hint, as All is: this group reads every group it
	// reaches, and those already list it in their Readers.
	ReadAll bool `json:"read_all,omitempty"`
	// Anonymous is the folder's unauthenticated-access level: "none", "read", or
	// "write". darak reads this to decide which folders to show anonymous
	// visitors and whether the anonymous helper may write.
	Anonymous string `json:"anonymous"`
	// Shares are the folders this group lends (usersync#35), absent when none.
	Shares []shareView `json:"shares,omitempty"`
	// Folders are the subfolders of this group's folder that another group
	// owns (usersync#54), absent when none.
	Folders []folderView `json:"folders,omitempty"`
	// Live is the overlay's part in this group's lists, when it has one.
	Live *liveView `json:"live,omitempty"`
}

// shareView is one folder a group lends. darak finds the mount itself, as
// <groups>/<to>/<at>, and treats the share as over once now >= until — so the
// day the roster names is resolved HERE, once, into the instant it ends
// (roster.Date.End, in the server's zone), and not again by every reader.
type shareView struct {
	Path string `json:"path"`
	To   string `json:"to"`
	At   string `json:"at"`
	// Until is the first instant the share is over (RFC 3339, with the
	// server's offset): the start of the day AFTER the roster's inclusive date.
	// Absent when the share has no end.
	Until string `json:"until,omitempty"`
	// Create is true when usersync makes the folder if it is missing
	// (usersync#39). Absent otherwise.
	Create bool `json:"create,omitempty"`
}

// folderView is one subfolder of a group's folder owned by another group:
// <groups>/<this group>/<path> is root:<group>.
type folderView struct {
	Path  string `json:"path"`
	Group string `json:"group"`
}

func newFolderViews(folders []roster.Folder) []folderView {
	var out []folderView
	for _, f := range folders {
		out = append(out, folderView{Path: f.Path, Group: f.Group})
	}
	return out
}

func newShareViews(shares []roster.Share) []shareView {
	var out []shareView
	for _, s := range shares {
		v := shareView{Path: s.Path, To: s.To, At: s.At, Create: s.Create}
		if s.Until != nil {
			v.Until = s.Until.End(time.Local).Format(time.RFC3339)
		}
		out = append(out, v)
	}
	return out
}

type userView struct {
	Name     string `json:"name"`
	UID      uint32 `json:"uid"`
	FullName string `json:"full_name,omitempty"`
	Status   string `json:"status"`
	// StatusOrigin is "live" when the overlay, not git, disabled this account.
	StatusOrigin string  `json:"status_origin,omitempty"`
	Home         bool    `json:"home"`            // whether a personal home is provisioned
	Quota        *uint64 `json:"quota,omitempty"` // byte limit (resolved from profile); null = unlimited
	// SSOSubject is the person's `sub` at the web's identity provider, as git
	// declares it. Never from the overlay.
	SSOSubject string `json:"sso_subject,omitempty"`
}

func newRosterView(e *effective, homeBase string, l fsops.ViewLayout) rosterView {
	ro := e.Roster
	v := rosterView{
		Schema: rosterSchema,
		Paths:  pathsView{Home: homeBase, Groups: l.Groups, Views: l.Views},
		Groups: []groupView{},
		Users:  []userView{},
	}
	views := viewsByReader(ro, l)
	for _, g := range ro.Groups {
		v.Groups = append(v.Groups, groupView{
			Name:        g.Name,
			GID:         g.GID,
			Description: g.Description,
			Owners:      nonNilStrings(g.Owners),
			// Resolved, as Members is: read_all groups are listed on every
			// folder they read, so a consumer reads one list and never expands
			// read_all itself.
			Readers: nonNilStrings(ro.GroupReaders(g)),
			Views:   nonNilViews(views[g.Name]),
			// Resolved: for an `all` group this is the concrete cohort (every active
			// user, or the profile's cohort), so a consumer reads one member list and
			// never expands `all` itself. `all` stays a display hint below.
			Members:   nonNilStrings(ro.GroupMembership(g)),
			Anonymous: g.Anonymous.String(),
			All:       g.All.IsSet(),
			ReadAll:   g.ReadAll,
			Shares:    newShareViews(g.Shares),
			Folders:   newFolderViews(g.Folders),
			Live:      newLiveView(e.Merged.Live[g.Name]),
		})
	}
	for _, u := range ro.Users {
		uv := userView{
			Name:       u.Name,
			UID:        u.UID,
			FullName:   u.FullName,
			Status:     u.Status.String(),
			Home:       u.WantsHome(),
			SSOSubject: u.SSOSubject,
		}
		if _, ok := e.Merged.Disabled[u.Name]; ok {
			uv.StatusOrigin = "live"
		}
		if u.Quota != nil {
			b := uint64(*u.Quota)
			uv.Quota = &b
		}
		v.Users = append(v.Users, uv)
	}
	if e.Overlay {
		v.Source = &sourceView{
			RosterSHA256:      e.RosterSHA256,
			OverlayGeneration: e.Merged.Generation,
			Issues:            []issueView{},
		}
		for _, i := range e.Merged.Issues {
			v.Source.Issues = append(v.Source.Issues, issueView{
				Kind: string(i.Kind), Group: i.Group, Field: string(i.Field), Name: i.Name, Detail: i.Detail,
			})
		}
	}
	return v
}

func newLiveView(l *roster.Live) *liveView {
	if l == nil {
		return nil
	}
	names := func(cs []roster.Change) []string {
		out := []string{}
		for _, c := range cs {
			out = append(out, c.Name)
		}
		return out
	}
	d := func(d roster.Delta) deltaView { return deltaView{Added: names(d.Added), Removed: names(d.Removed)} }
	return &liveView{Members: d(l.Members), Owners: d(l.Owners), Readers: d(l.Readers)}
}

// viewsByReader inverts readers: for each reader group, the teams it may read
// and where each view is mounted, sorted by team. It is computed from the
// declaration with the same layout apply mounts by, so the two cannot disagree.
// The path is the layout's primary one: the view namespace once configured, so
// a consumer that opens it as given moves with it.
func viewsByReader(ro *roster.Roster, l fsops.ViewLayout) map[string][]viewEntry {
	out := map[string][]viewEntry{}
	for _, t := range ro.Groups {
		for _, r := range ro.GroupReaders(t) {
			out[r] = append(out[r], viewEntry{Team: t.Name, Path: l.Path(t.Name, r)})
		}
	}
	for r := range out {
		sort.Slice(out[r], func(i, j int) bool { return out[r][i].Team < out[r][j].Team })
	}
	return out
}

func nonNilViews(v []viewEntry) []viewEntry {
	if v == nil {
		return []viewEntry{}
	}
	return v
}

// nonNilStrings keeps an absent list from encoding as `null`, which every
// consumer then has to special-case.
func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
