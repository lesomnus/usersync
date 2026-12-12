package roster

import (
	"fmt"
	"path"
	"strings"
	"time"
)

// Share lends one subdirectory of a group's folder to ANOTHER group, read-write,
// for a while (usersync#35). It is declared on the group that gives:
//
//	groups:
//	  - name: A
//	    shares:
//	      - path: proj          # <groups>/A/proj, the folder lent
//	        to: B               # the group it is lent to
//	        at: collab/proj     # <groups>/B/collab/proj, where B finds it
//	        until: 2027-03-31   # optional; the last day it is lent, inclusive
//	        create: true        # optional; make <groups>/A/proj if it is missing
//
// The grant is a MOUNT, the same id-mapped bind a reader view is, without `ro`
// and narrowed to the subdirectory: A's gid appears as B's inside it, so B's
// members read and write by the ordinary group bits, and what they create lands
// on disk as A's (the mapping runs both ways). Nothing is written onto the
// files, so lending a folder of ten million files costs one mount, and so does
// taking it back.
//
// Why a share and not a merged team: moving A's folder into a joint one breaks
// every path that names it, and has to be undone afterwards. A share leaves A's
// tree where it is, appears at a path B chooses, and goes away by itself on its
// date.
//
// Shares are git-only. The live overlay cannot add, remove or extend one: a
// read-write grant of a whole subtree to another team is the kind of change
// that goes through a review (overlay.go refuses the key outright).
type Share struct {
	// Path is the folder lent, relative to the giving group's folder.
	Path string `yaml:"path"`
	// To is the group it is lent to: a declared group other than the giver.
	To string `yaml:"to"`
	// At is where it appears, relative to the receiving group's folder.
	At string `yaml:"at"`
	// Until is the last day of the loan, inclusive, in the server's local time.
	// Absent means until the declaration is removed.
	Until *Date `yaml:"until,omitempty"`
	// Create makes the folder lent when it does not exist (usersync#39), and
	// any missing directory on the way to it inside the giver's folder, each
	// as the giver's team folder is: root:<giver>, Anonymous.FolderPerm of the
	// giver (setgid included). A directory that exists is never chowned or
	// chmodded, so this only ever makes a few empty directories. Without it a
	// missing folder blocks the share until somebody makes it.
	Create bool `yaml:"create,omitempty"`
}

// Expired reports whether the loan is over at now: from the first instant AFTER
// its last day, in now's location. A share with no Until never expires.
func (s Share) Expired(now time.Time) bool {
	return s.Until != nil && !now.Before(s.Until.End(now.Location()))
}

// Date is a calendar day, written YYYY-MM-DD. It carries no time zone on
// purpose: "until 2027-03-31" is what a person means and writes, and which
// instant that ends at depends on where the server is, which is a fact about the
// server (TZ), not about the roster. End is the ONE place the day is turned into
// an instant, so the mount's expiry and what `usersync roster` tells darak
// cannot disagree about it.
type Date struct {
	Year  int
	Month time.Month
	Day   int
}

// dateLayout is the only spelling a Date accepts: a full ISO 8601 calendar date.
const dateLayout = "2006-01-02"

// ParseDate parses a YYYY-MM-DD calendar date. A day that does not exist
// (2027-02-30) is refused rather than normalised into the next month.
func ParseDate(s string) (Date, error) {
	t, err := time.Parse(dateLayout, strings.TrimSpace(s))
	if err != nil {
		return Date{}, fmt.Errorf("invalid date %q (want YYYY-MM-DD)", s)
	}
	return Date{Year: t.Year(), Month: t.Month(), Day: t.Day()}, nil
}

func (d Date) String() string {
	return fmt.Sprintf("%04d-%02d-%02d", d.Year, d.Month, d.Day)
}

// End is the instant the day is over in loc: midnight at the start of the NEXT
// day. The date is inclusive — a loan until 2027-03-31 lasts through that whole
// day — and is over from this instant on, so the test is now >= End.
func (d Date) End(loc *time.Location) time.Time {
	return time.Date(d.Year, d.Month, d.Day+1, 0, 0, 0, 0, loc)
}

// UnmarshalYAML implements goccy's BytesUnmarshaler. The scalar is taken as
// text: a YAML timestamp would be read as midnight UTC, which is a different
// day for half the world, and a date here is a calendar day.
func (d *Date) UnmarshalYAML(b []byte) error {
	raw := strings.Trim(strings.TrimSpace(string(b)), `"'`)
	v, err := ParseDate(raw)
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// MarshalYAML writes a Date back as YYYY-MM-DD.
func (d Date) MarshalYAML() ([]byte, error) {
	return []byte(d.String()), nil
}

// OwnedShare is a share together with the group that gives it.
type OwnedShare struct {
	Owner string
	Share
}

// Shares lists every declared share, each with its giver, in roster order. It
// includes expired ones: whether a share is in force is a question about a
// moment (Share.Expired), and the answer changes without the roster changing.
func (ro *Roster) Shares() []OwnedShare {
	var out []OwnedShare
	for _, g := range ro.Groups {
		for _, s := range g.Shares {
			out = append(out, OwnedShare{Owner: g.Name, Share: s})
		}
	}
	return out
}

// NextShareExpiry is the earliest instant after now at which a declared share
// expires, or the zero time when none does. `watch` wakes at it, so a loan ends
// at its instant rather than at whatever change comes next.
func (ro *Roster) NextShareExpiry(now time.Time) time.Time {
	var next time.Time
	for _, s := range ro.Shares() {
		if s.Until == nil {
			continue
		}
		end := s.Until.End(now.Location())
		if !end.After(now) {
			continue
		}
		if next.IsZero() || end.Before(next) {
			next = end
		}
	}
	return next
}

// TrashDir is the name of the per-folder trash darak keeps deleted files in.
// A share may not lend it or be mounted inside it.
const TrashDir = ".trash"

// checkShareRel reports what is wrong with a share's `path` or `at`: it must be
// a non-empty relative path, already clean, with no `.`, `..` or `.trash`
// component. Being clean is required rather than cleaned up, because the same
// string is what darak joins onto a folder to find the mount, and two spellings
// of one directory would be two answers.
func checkShareRel(p string) error {
	switch {
	case p == "":
		return fmt.Errorf("is empty")
	case hasControlOrNewline(p):
		return fmt.Errorf("contains a control character")
	case strings.HasPrefix(p, "/"):
		return fmt.Errorf("is absolute; it is relative to the group's folder")
	}
	for _, c := range strings.Split(p, "/") {
		switch c {
		case "", ".", "..":
			return fmt.Errorf("is not a clean relative path (has an empty, %q or %q component)", ".", "..")
		case TrashDir:
			return fmt.Errorf("has a %q component", TrashDir)
		}
	}
	if path.Clean(p) != p {
		return fmt.Errorf("is not a clean relative path")
	}
	return nil
}

// nests reports whether a and b are the same directory or one is inside the
// other. Both are clean relative paths.
func nests(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// validateShares checks every declared share. The rules, each a refusal:
//
//   - `path` and `at` are clean relative paths (checkShareRel).
//   - `to` is a declared group and not the giver. A group lending to itself
//     would ask the mapping to send a gid to itself and to something else.
//   - `to` is not `anonymous`. Its folder is open to the world, and a folder
//     mounted inside it would be too, as far as the lent folder's own mode
//     allows — the giver lent it to a team, not to everyone.
//   - The first component of `at` is not a group's name: <groups>/<to>/<team>
//     is where a reader view used to be mounted, and an installation that has
//     not moved its views yet still mounts them there.
//   - No two shares of one giver nest (the same folder twice included): there
//     is no share inside a share.
//   - No two shares into one receiver nest at `at`: one mount would sit inside
//     the other.
//   - A group's lent folders and the places it receives shares do not nest. A
//     lent folder that holds a received share, or a share received inside a
//     lent folder, is an id-mapped mount inside the tree of another, and the
//     kernel refuses to id-map a tree that already holds one (EPERM).
func validateShares(ro *Roster, groupByName map[string]Group) []error {
	var errs []error
	received := map[string][]OwnedShare{}
	for _, g := range ro.Groups {
		for i, s := range g.Shares {
			where := fmt.Sprintf("group %q share %d (path %q)", g.Name, i+1, s.Path)
			if err := checkShareRel(s.Path); err != nil {
				errs = append(errs, fmt.Errorf("%s: path %w", where, err))
			}
			if err := checkShareRel(s.At); err != nil {
				errs = append(errs, fmt.Errorf("%s: at %q %w", where, s.At, err))
			} else if first, _, _ := strings.Cut(s.At, "/"); groupByName[first].Name != "" {
				errs = append(errs, fmt.Errorf("%s: at %q starts with the group name %q, where a reader view of that group is mounted — pick another place", where, s.At, first))
			}
			to, declared := groupByName[s.To]
			switch {
			case s.To == "":
				errs = append(errs, fmt.Errorf("%s: no `to` group", where))
			case s.To == g.Name:
				errs = append(errs, fmt.Errorf("%s: a group cannot share with itself", where))
			case !declared:
				errs = append(errs, fmt.Errorf("%s: to %q is not a group in this roster", where, s.To))
			case to.Anonymous != AnonNone:
				errs = append(errs, fmt.Errorf("%s: to %q is anonymous (%s), so its folder is open to the world and a share mounted in it would be too", where, s.To, to.Anonymous))
			default:
				received[s.To] = append(received[s.To], OwnedShare{Owner: g.Name, Share: s})
			}
			for j := 0; j < i; j++ {
				if o := g.Shares[j]; nests(o.Path, s.Path) {
					errs = append(errs, fmt.Errorf("group %q shares %q and %q, which nest — a folder may be lent once, and not inside another lent folder", g.Name, o.Path, s.Path))
				}
			}
		}
	}
	for _, g := range ro.Groups {
		in := received[g.Name]
		for i, s := range in {
			for _, o := range in[:i] {
				if nests(o.At, s.At) {
					errs = append(errs, fmt.Errorf("group %q receives shares at %q (from %q) and %q (from %q), which nest — one would be mounted inside the other", g.Name, o.At, o.Owner, s.At, s.Owner))
				}
			}
			for _, own := range g.Shares {
				if nests(own.Path, s.At) {
					errs = append(errs, fmt.Errorf("group %q lends %q and receives a share from %q at %q, which nest — an id-mapped mount cannot hold another", g.Name, own.Path, s.Owner, s.At))
				}
			}
		}
	}
	return errs
}
