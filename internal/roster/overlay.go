package roster

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"

	"github.com/goccy/go-yaml"
)

// The live overlay (usersync#36).
//
// roster.yaml is the declaration: it comes from git, through a review, and it
// is the only place accounts, groups and their numbers are made. The overlay is
// a second, much smaller file written by darak when someone changes access on
// the web, so that a grant or — more to the point — a revocation takes effect
// on the next watch cycle instead of after a commit, a sync and a ConfigMap
// rollout:
//
//	roster.yaml (git)        declaration — accounts, groups, uid/gid
//	  ⊕ roster.live.json     overlay — access only
//	  = effective roster     what every command reads and applies
//
// What the overlay may say is deliberately narrow, and everything else in it is
// refused rather than half-honoured:
//
//   - add or remove a name in a group's `members`, `owners` or `readers`, which
//     WINS over git — an urgent revocation must not wait for a commit;
//   - set an account to `disabled`, and nothing else: it can narrow an account's
//     status but never widen it, so lifting a suspension (or reviving a reserved
//     tombstone) still takes a reviewed change to git;
//   - nothing about existence or identity. It creates no user or group, and
//     never touches uid/gid, names, profiles, quota, home, `anonymous`, `all` or
//     `read_all`. Losing the whole overlay therefore loses only the access that
//     was granted on the web; every account and every file owner survives,
//     because those numbers live in git alone.
//
// It also never writes anything onto files. What an overlay entry changes is a
// group membership, a gshadow line, a view mount or a tdbsam flag — costs that
// scale with the number of entries, not with how many files a folder holds
// (nas-design ADR-1).
//
// Merge is the ONE implementation of these rules. `roster`, `plan`, `apply`,
// `audit`, `explain`, `shares` and `watch` all read the roster through it, and
// `roster --annotated` (which darak shows people) prints its provenance, so what
// a person is shown and what the server enforces cannot drift apart.

// Overlay is the decoded live overlay file. It is JSON on disk, which is a
// subset of YAML, so it is read with the same strict decoder as the roster.
type Overlay struct {
	// Generation is bumped by the writer on every write. usersync does not
	// interpret it beyond echoing it back (roster output, watch status), which is
	// how the writer learns that a given write has been applied.
	Generation uint64         `yaml:"generation"`
	Groups     []OverlayGroup `yaml:"groups,omitempty"`
	Users      []OverlayUser  `yaml:"users,omitempty"`
}

// OverlayGroup is the overlay's say on one group's access lists.
type OverlayGroup struct {
	Name    string         `yaml:"name"`
	Members []OverlayEntry `yaml:"members,omitempty"`
	Owners  []OverlayEntry `yaml:"owners,omitempty"`
	Readers []OverlayEntry `yaml:"readers,omitempty"`
}

// OverlayEntry adds a name to, or removes it from, one access list.
type OverlayEntry struct {
	Name  string `yaml:"name"`
	Op    string `yaml:"op"` // OpAdd | OpRemove
	Stamp `yaml:",inline"`
}

// OverlayUser sets an account's status. The only status it may set is
// "disabled".
type OverlayUser struct {
	Name   string `yaml:"name"`
	Status string `yaml:"status"`
	Stamp  `yaml:",inline"`
}

// Stamp is who made an overlay entry, when, and why. usersync carries it
// through for display (`roster --annotated`); it decides nothing.
type Stamp struct {
	By     string `yaml:"by,omitempty"`
	At     string `yaml:"at,omitempty"`
	Reason string `yaml:"reason,omitempty"`
}

const (
	OpAdd    = "add"
	OpRemove = "remove"
)

// Field names an access list a group carries, as they are spelled in both files.
type Field string

const (
	FieldMembers Field = "members"
	FieldOwners  Field = "owners"
	FieldReaders Field = "readers"
	// FieldStatus is a user's status, the one user field the overlay may set.
	FieldStatus Field = "status"
)

// IssueKind classifies an overlay entry that was not applied.
type IssueKind string

const (
	// IssueDangling: the entry names a group or user the roster does not declare
	// — most likely removed from git since the entry was written.
	IssueDangling IssueKind = "dangling"
	// IssueRedundant: git already says the same thing. Harmless; the writer is
	// expected to drop it on its next write.
	IssueRedundant IssueKind = "redundant"
	// IssueInvalid: the entry asks for something the overlay may not do, or an
	// addition that would leave the roster invalid.
	IssueInvalid IssueKind = "invalid"
)

// Issue is an overlay entry that was reported instead of applied.
type Issue struct {
	Kind IssueKind
	// Group is the group whose list the entry is in; empty for a user entry.
	Group string
	Field Field
	// Name is the entry's name: the member, owner or reader for a group entry,
	// the account for a user entry.
	Name   string
	Detail string
}

func (i Issue) String() string {
	where := string(i.Field)
	if i.Group != "" {
		where = fmt.Sprintf("group %q %s", i.Group, i.Field)
	}
	return fmt.Sprintf("%s: %s %q: %s", i.Kind, where, i.Name, i.Detail)
}

// Change is one applied overlay entry: the name, and its stamp.
type Change struct {
	Name string
	Stamp
}

// Delta is what the overlay changed in one access list.
type Delta struct {
	Added   []Change
	Removed []Change
}

// Empty reports whether the overlay changed nothing in this list.
func (d Delta) Empty() bool { return len(d.Added) == 0 && len(d.Removed) == 0 }

// Find returns the change for name, and whether it was added or removed.
func (d Delta) Find(name string) (c Change, added, ok bool) {
	for _, c := range d.Added {
		if c.Name == name {
			return c, true, true
		}
	}
	for _, c := range d.Removed {
		if c.Name == name {
			return c, false, true
		}
	}
	return Change{}, false, false
}

// Live is what the overlay changed on one group.
type Live struct {
	Members Delta
	Owners  Delta
	Readers Delta
}

// Field returns the delta for one access list.
func (l *Live) Field(f Field) *Delta {
	switch f {
	case FieldMembers:
		return &l.Members
	case FieldOwners:
		return &l.Owners
	case FieldReaders:
		return &l.Readers
	}
	return nil
}

// Merged is the effective roster and where each difference from git came from.
type Merged struct {
	// Roster is the effective roster: the git roster with the overlay applied.
	// It is a copy; the git roster passed to Merge is not modified.
	Roster *Roster
	// Generation is the overlay's, or 0 without one.
	Generation uint64
	// Live holds, per group name, the overlay entries that were APPLIED to it. A
	// group the overlay did not change has no entry.
	Live map[string]*Live
	// Disabled holds the accounts the overlay disabled (that git had active).
	Disabled map[string]Stamp
	// Issues are the entries that were reported and not applied, in file order.
	Issues []Issue
}

// ErrOverlayEmpty is returned for an overlay file with nothing in it. An empty
// file is far more likely a truncated write than a deliberate "no overlay", and
// treating it as no overlay would silently lift every revocation it carried.
var ErrOverlayEmpty = errors.New("overlay: file is empty")

// LoadOverlay strictly decodes an overlay. Strict for the reason the roster is:
// a misspelled key (`member:`) decoded leniently would silently drop the
// revocations under it, and a dropped revocation is access nobody meant to
// give.
func LoadOverlay(r io.Reader) (*Overlay, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read overlay: %w", err)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, ErrOverlayEmpty
	}
	var ov Overlay
	if err := yaml.NewDecoder(bytes.NewReader(b), yaml.Strict()).Decode(&ov); err != nil {
		return nil, fmt.Errorf("decode overlay: %w", err)
	}
	return &ov, nil
}

// ReadOverlayFile reads the overlay at path. A file that does not exist is not
// an error: it is "no overlay" (nil, generation 0), exactly the behaviour before
// overlays existed, which is also the state before the writer's first write.
// Any OTHER failure is an error, and callers must not fall back to git alone on
// it — see Merge.
func ReadOverlayFile(path string) (*Overlay, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return LoadOverlay(f)
}

// Merge applies ov to git and returns the effective roster.
//
// git must already have loaded and validated. validate is the check an
// addition must pass — the caller's full validation (id ranges, view layout),
// so an addition is held to exactly what a git edit would be. It is run once
// per addition, which makes the cost proportional to the number of entries.
// A nil ov yields git unchanged (as a copy) and generation 0.
//
// The order is what makes a bad entry harmless:
//
//  1. every entry is classified first; dangling, redundant and invalid ones are
//     reported and go no further;
//  2. removals — names taken out of a list, accounts disabled — are applied, all
//     of them, before any addition. A removal can only narrow access, so it is
//     always valid, and nothing later in the file can stop it from applying;
//  3. additions are applied ONE AT A TIME, each followed by validate. One that
//     fails is reverted and reported, and the rest carry on.
//
// So a single broken line can cost at most its own grant, never a revocation.
func Merge(git *Roster, ov *Overlay, validate func(*Roster) error) *Merged {
	m := &Merged{
		Roster:   git.clone(),
		Live:     map[string]*Live{},
		Disabled: map[string]Stamp{},
	}
	if ov == nil {
		return m
	}
	m.Generation = ov.Generation
	eff := m.Roster

	groupAt := map[string]int{}
	for i, g := range eff.Groups {
		if _, dup := groupAt[g.Name]; !dup {
			groupAt[g.Name] = i
		}
	}
	userAt := map[string]int{}
	for i, u := range eff.Users {
		if _, dup := userAt[u.Name]; !dup {
			userAt[u.Name] = i
		}
	}

	type op struct {
		group int // index into eff.Groups, or -1 for a user entry
		field Field
		user  int // index into eff.Users, for a user entry
		name  string
		stamp Stamp
	}
	var removes, adds []op
	report := func(kind IssueKind, group string, f Field, name, format string, args ...any) {
		m.Issues = append(m.Issues, Issue{Kind: kind, Group: group, Field: f, Name: name, Detail: fmt.Sprintf(format, args...)})
	}

	// --- 1. classify ---
	for _, og := range ov.Groups {
		gi, ok := groupAt[og.Name]
		for _, fl := range []struct {
			f       Field
			entries []OverlayEntry
		}{{FieldMembers, og.Members}, {FieldOwners, og.Owners}, {FieldReaders, og.Readers}} {
			// Names this list removes. A name both added and removed in one list
			// is the writer's bug; the removal wins, because a removal never widens.
			removed := map[string]bool{}
			for _, e := range fl.entries {
				if e.Op == OpRemove {
					removed[e.Name] = true
				}
			}
			seen := map[string]bool{}
			for _, e := range fl.entries {
				if !ok {
					report(IssueDangling, og.Name, fl.f, e.Name, "group %q is not in the roster", og.Name)
					continue
				}
				g := eff.Groups[gi]
				switch {
				case e.Op != OpAdd && e.Op != OpRemove:
					report(IssueInvalid, og.Name, fl.f, e.Name, "op %q is not %q or %q", e.Op, OpAdd, OpRemove)
					continue
				case seen[e.Name+"\x00"+e.Op]:
					report(IssueInvalid, og.Name, fl.f, e.Name, "listed twice")
					continue
				case e.Op == OpAdd && removed[e.Name]:
					report(IssueInvalid, og.Name, fl.f, e.Name, "both added and removed in the same list; the removal wins")
					continue
				}
				seen[e.Name+"\x00"+e.Op] = true

				if fl.f == FieldMembers && g.All.IsSet() {
					report(IssueInvalid, og.Name, fl.f, e.Name, "%q is an `all` group: its membership is a cohort, which only git changes", og.Name)
					continue
				}
				// The name must be something the roster declares: a user for
				// members and owners, a group for readers.
				if fl.f == FieldReaders {
					if _, ok := groupAt[e.Name]; !ok {
						report(IssueDangling, og.Name, fl.f, e.Name, "group %q is not in the roster", e.Name)
						continue
					}
				} else if _, ok := userAt[e.Name]; !ok {
					report(IssueDangling, og.Name, fl.f, e.Name, "user %q is not in the roster", e.Name)
					continue
				}

				// Compared with git, not with the effective roster so far: an
				// entry is redundant when it says what git says.
				has := slices.Contains(*listOf(&git.Groups[gi], fl.f), e.Name)
				switch {
				case e.Op == OpAdd && has:
					report(IssueRedundant, og.Name, fl.f, e.Name, "git already lists it")
					continue
				case e.Op == OpRemove && !has:
					// A read_all group reads this folder without being listed, and
					// read_all is git's alone. Removing it here cannot work, and
					// calling that "redundant" would tell the writer the access is
					// gone when it is not.
					if fl.f == FieldReaders && readAllReaches(git.Groups[groupAt[e.Name]], git.Groups[gi]) {
						report(IssueInvalid, og.Name, fl.f, e.Name, "%q reads every group through read_all, which only git changes", e.Name)
						continue
					}
					report(IssueRedundant, og.Name, fl.f, e.Name, "git does not list it")
					continue
				}
				o := op{group: gi, field: fl.f, name: e.Name, stamp: e.Stamp}
				if e.Op == OpRemove {
					removes = append(removes, o)
				} else {
					adds = append(adds, o)
				}
			}
		}
	}
	seenUser := map[string]bool{}
	for _, ou := range ov.Users {
		ui, ok := userAt[ou.Name]
		switch {
		case !ok:
			report(IssueDangling, "", FieldStatus, ou.Name, "user %q is not in the roster", ou.Name)
			continue
		case ou.Status != Disabled.String():
			// Not just "active": "reserved" is narrower than disabled, but it
			// removes the account, which is not a thing the overlay may do.
			report(IssueInvalid, "", FieldStatus, ou.Name, "the overlay may only set status %q, not %q; lifting a suspension takes git", Disabled, ou.Status)
			continue
		case seenUser[ou.Name]:
			report(IssueInvalid, "", FieldStatus, ou.Name, "listed twice")
			continue
		}
		seenUser[ou.Name] = true
		if st := git.Users[ui].Status; st != Active {
			// Disabled already, or reserved (no account at all): either way not
			// active, which is all the overlay can ask for.
			report(IssueRedundant, "", FieldStatus, ou.Name, "git already has it %s", st)
			continue
		}
		removes = append(removes, op{group: -1, user: ui, field: FieldStatus, name: ou.Name, stamp: ou.Stamp})
	}

	live := func(group string) *Live {
		l, ok := m.Live[group]
		if !ok {
			l = &Live{}
			m.Live[group] = l
		}
		return l
	}

	// --- 2. removals: all of them, unconditionally ---
	for _, o := range removes {
		if o.group < 0 {
			eff.Users[o.user].Status = Disabled
			m.Disabled[o.name] = o.stamp
			continue
		}
		g := &eff.Groups[o.group]
		l := listOf(g, o.field)
		*l = slices.DeleteFunc(*l, func(s string) bool { return s == o.name })
		d := live(g.Name).Field(o.field)
		d.Removed = append(d.Removed, Change{Name: o.name, Stamp: o.stamp})
	}

	// --- 3. additions: one at a time, each validated ---
	for _, o := range adds {
		g := &eff.Groups[o.group]
		l := listOf(g, o.field)
		before := *l
		*l = append(slices.Clone(before), o.name)
		if validate != nil {
			if err := validate(eff); err != nil {
				*l = before
				report(IssueInvalid, g.Name, o.field, o.name, "not applied: %v", err)
				continue
			}
		}
		d := live(g.Name).Field(o.field)
		d.Added = append(d.Added, Change{Name: o.name, Stamp: o.stamp})
	}
	return m
}

// listOf returns the access list f of g.
func listOf(g *Group, f Field) *[]string {
	switch f {
	case FieldMembers:
		return &g.Members
	case FieldOwners:
		return &g.Owners
	case FieldReaders:
		return &g.Readers
	}
	panic(fmt.Sprintf("roster: no list %q", f))
}

// clone is a copy deep enough that editing a group's lists or a user's status
// on it leaves ro untouched. Pointer fields the overlay never writes (quota,
// home) are shared.
func (ro *Roster) clone() *Roster {
	out := &Roster{
		Profiles: ro.Profiles,
		Groups:   make([]Group, len(ro.Groups)),
		Users:    make([]User, len(ro.Users)),
	}
	for i, g := range ro.Groups {
		g.Members = slices.Clone(g.Members)
		g.Owners = slices.Clone(g.Owners)
		g.Readers = slices.Clone(g.Readers)
		out.Groups[i] = g
	}
	for i, u := range ro.Users {
		u.Groups = slices.Clone(u.Groups)
		out.Users[i] = u
	}
	return out
}
