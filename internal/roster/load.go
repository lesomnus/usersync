package roster

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"

	"github.com/goccy/go-yaml"
	"github.com/lesomnus/usersync/internal/idrange"
)

// NamePattern is the account/group name this tool will create: a lowercase
// letter or underscore, then lowercase/digit/underscore/hyphen/dot, up to 32
// characters. Safe as a shadow-utils name and as a Samba smb.conf section name.
//
// What each part is for:
//
//   - The FIRST character carries most of the weight: it forbids a leading '-',
//     which useradd and groupadd would read as a flag, and it forbids a name
//     that is '.' or '..'.
//   - No whitespace, '/' or control characters. A newline is the real smb.conf
//     injection vector — a group name becomes a `[<name>]` share section — and
//     hasControlOrNewline below is what stops it. shadow-utils refuses those
//     itself, one layer down, so this is the second of two.
//   - 32 characters is the shadow-utils limit.
//
// A dot used to be excluded too, on the same "smb.conf injection" grounds. That
// was wrong, and it was checked rather than argued before being removed:
// `groupadd team.a` succeeds, `[team.a]` passes testparm, the share mounts, and
// a file written into it comes out group `team.a` with setgid intact. A dot
// cannot close a `[...]` section; only a newline can. Meanwhile
// `firstname.lastname` is what most organisations actually call people, and a
// directory service will hand us exactly that — so excluding it bought nothing
// and would have had to be undone later, after uids were already on disk.
const NamePattern = `^[a-z_][a-z0-9_.-]{0,31}$`

var reName = regexp.MustCompile(NamePattern)

// reservedSmbSection are Samba section names a group must not use, since a
// group name becomes a `[<name>]` share section: `global` would merge usersync
// directives into Samba's global defaults, `homes`/`printers` collide with
// Samba's special sections.
var reservedSmbSection = map[string]bool{"global": true, "homes": true, "printers": true}

func validName(s string) bool { return reName.MatchString(s) }

// ReadShareSuffix is reserved at the end of a group name: `shares` names a
// reader group's read-only share [<reader>.read] (usersync#13), and a group
// called that would be a second section of the same name.
const ReadShareSuffix = ".read"

// ValidName reports whether s is a usersync-manageable account/group name (safe
// as a CLI arg and an smb.conf section). Exported so callers that take a name
// from argv or a system scan can guard it before it reaches an exec argument.
func ValidName(s string) bool { return validName(s) }

// hasControlOrNewline reports whether s contains any control character (incl.
// newline/CR/tab), which must never reach a command argument or smb.conf.
func hasControlOrNewline(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// maxSubject bounds sso_subject. OpenID Connect caps `sub` at 255 ASCII
// characters.
const maxSubject = 255

// checkSubject refuses an sso_subject that could not be a provider's `sub`, or
// that would read as one thing and compare as another: whitespace anywhere,
// control characters, more than 255 bytes. Whoever consumes it compares it byte
// for byte, so what is written here is exactly what must arrive.
func checkSubject(s string) error {
	switch {
	case len(s) > maxSubject:
		return fmt.Errorf("is longer than %d bytes", maxSubject)
	case hasControlOrNewline(s):
		return errors.New("must be a single line (no control/newline chars)")
	case strings.ContainsFunc(s, unicode.IsSpace):
		return errors.New("must not contain whitespace")
	}
	return nil
}

// Policy decides how an out-of-scope (neither managed nor protected) entry is
// handled during validation.
type Policy int

const (
	// PolicyError refuses the whole roster if any entry is out of scope.
	PolicyError Policy = iota
	// PolicySkip drops out-of-scope entries with a warning and continues.
	PolicySkip
)

// Skipped records an entry dropped by PolicySkip so it can be reported instead
// of silently vanishing.
type Skipped struct {
	Kind   string // "user" or "group"
	Name   string
	ID     uint32 // uid or gid
	Reason string
}

// Load strictly decodes a roster from r. Unknown keys and duplicate keys are
// rejected so typos surface immediately. It does not validate semantics; call
// Validate for that.
func Load(r io.Reader) (*Roster, error) {
	var ro Roster
	dec := yaml.NewDecoder(r, yaml.Strict())
	if err := dec.Decode(&ro); err != nil {
		if errors.Is(err, io.EOF) {
			return &ro, nil // empty document is a valid empty roster
		}
		return nil, fmt.Errorf("decode roster: %w", err)
	}
	// Fold profiles into the users so everything downstream (validate, reconcile,
	// the roster print) sees the resolved policy, not a reference.
	if err := ro.ResolveProfiles(); err != nil {
		return nil, fmt.Errorf("resolve profiles: %w", err)
	}
	return &ro, nil
}

// Validate checks the roster against the id classifier and referential rules,
// dropping out-of-scope entries when policy is PolicySkip. It mutates ro to
// remove skipped entries and returns the skipped list plus a combined error of
// all hard failures.
//
// Rules (plan.md §4):
//   - name and uid/gid must be unique across ALL entries (any status) — this is
//     what reserves a retired uid/name from reuse.
//   - full_name must not contain ',' or ':' (GECOS field separators).
//   - sso_subject, where given, is one line of at most 255 bytes with no
//     whitespace, and no two users (any status) share one.
//   - each user's supplementary group must be a defined group.
//   - Protected ids are always a hard error; out-of-scope ids error or skip.
//
// Validate DOES NOT MODIFY the receiver. It used to: it narrowed ro.Users and
// ro.Groups to the managed subset in place, which made "check this roster" and
// "throw away the parts I do not manage" the same call. That is fine for a
// process that validates and then exits, and a trap for anything that validates
// and then WRITES the file back — under `on_out_of_scope: skip` the entries it
// dropped would be gone from disk, and a dropped entry is a released uid
// reservation, which is the one thing this file exists to prevent.
//
// Callers that want the narrowed view ask for it: Validate reports, Managed
// selects.
func (ro *Roster) Validate(cls *idrange.Classifier, policy Policy) ([]Skipped, error) {
	var errs []error
	var skipped []Skipped

	// --- uniqueness across ALL declared entries (reuse guard: a retired uid/name
	// stays reserved and cannot be reused, so duplicates are rejected even across
	// entries that will later be dropped) ---
	seenGroupName := map[string]bool{}
	seenGID := map[uint32]string{}
	for _, g := range ro.Groups {
		if !validName(g.Name) {
			errs = append(errs, fmt.Errorf("invalid group name %q (must match %s)", g.Name, reName))
		}
		if reservedSmbSection[g.Name] {
			errs = append(errs, fmt.Errorf("group name %q is a reserved Samba section name", g.Name))
		}
		if strings.HasSuffix(g.Name, ReadShareSuffix) {
			errs = append(errs, fmt.Errorf("group name %q ends in %q, which names a reader group's read-only share ([<reader>%s]) — pick another name", g.Name, ReadShareSuffix, ReadShareSuffix))
		}
		if hasControlOrNewline(g.Description) {
			errs = append(errs, fmt.Errorf("group %q description must be a single line (no control/newline chars)", g.Name))
		}
		if seenGroupName[g.Name] {
			errs = append(errs, fmt.Errorf("duplicate group name %q", g.Name))
		}
		seenGroupName[g.Name] = true
		if prev, ok := seenGID[g.GID]; ok {
			errs = append(errs, fmt.Errorf("duplicate gid %d (groups %q and %q)", g.GID, prev, g.Name))
		} else {
			seenGID[g.GID] = g.Name
		}
	}

	// Owners must be users this roster declares. An owner who is not would be
	// written into gshadow as a name the system may not resolve, and
	// `gpasswd -A` fails at apply — so catching it here turns a half-applied run
	// into a refusal to load.
	declaredUser := map[string]bool{}
	for _, u := range ro.Users {
		declaredUser[u.Name] = true
	}
	for _, g := range ro.Groups {
		seenOwner := map[string]bool{}
		for _, o := range g.Owners {
			if !validName(o) {
				errs = append(errs, fmt.Errorf("group %q owner %q is not a valid name (must match %s)", g.Name, o, reName))
				continue
			}
			if seenOwner[o] {
				errs = append(errs, fmt.Errorf("group %q lists owner %q twice", g.Name, o))
			}
			seenOwner[o] = true
			if !declaredUser[o] {
				errs = append(errs, fmt.Errorf("group %q owner %q is not a user in this roster", g.Name, o))
			}
		}
	}

	// Readers name OTHER declared groups. The read-only view is mounted in the
	// reader group's directory in the view namespace and maps to its gid, so a
	// name that is not declared has neither — there would be nowhere to put the
	// view and no id to map to. It is a refusal to load, exactly as an undeclared owner is.
	groupByName := make(map[string]Group, len(ro.Groups))
	for _, g := range ro.Groups {
		groupByName[g.Name] = g
	}
	for _, g := range ro.Groups {
		if g.ReadAll && g.ReadAllExempt {
			errs = append(errs, fmt.Errorf("group %q is both read_all and read_all_exempt; a read_all group never reads itself, so remove read_all_exempt", g.Name))
		}
		// A reader group is a read-only grant. On a folder already open to the
		// world (anonymous read or write), that grant adds nothing and, worse,
		// contradicts the intent — so the two are refused together rather than one
		// silently winning.
		if g.Anonymous != AnonNone && len(g.Readers) > 0 {
			errs = append(errs, fmt.Errorf("group %q is anonymous (%s) and also lists readers — a read-only reader is meaningless on a world-open folder; remove one", g.Name, g.Anonymous))
		}
		seenReader := map[string]bool{}
		for _, r := range g.Readers {
			switch {
			case !validName(r):
				errs = append(errs, fmt.Errorf("group %q reader %q is not a valid name (must match %s)", g.Name, r, reName))
				continue
			case r == g.Name:
				// The writer group already has rwx; naming it a reader would ask
				// for a weaker grant on the same gid, which is meaningless.
				errs = append(errs, fmt.Errorf("group %q lists itself as a reader", g.Name))
			case seenReader[r]:
				errs = append(errs, fmt.Errorf("group %q lists reader %q twice", g.Name, r))
			case !seenGroupName[r]:
				errs = append(errs, fmt.Errorf("group %q reader %q is not a group in this roster", g.Name, r))
			case readAllReaches(groupByName[r], g):
				errs = append(errs, fmt.Errorf("group %q lists reader %q, which is read_all and reads it already — remove it from readers", g.Name, r))
			}
			seenReader[r] = true
		}
	}

	// Shares lend a subdirectory to another declared group (share.go).
	errs = append(errs, validateShares(ro, groupByName)...)

	// Folders give a subdirectory to another declared group, in place (folder.go).
	errs = append(errs, validateFolders(ro, groupByName)...)

	// Members name users this roster declares. A member who is not would be pushed
	// into usermod -G for a name the system cannot resolve — so a name that does
	// not exist is a refusal to load, exactly as an undeclared owner is. An `all`
	// group IS every user, so listing members on it is a contradiction, not a
	// refinement.
	for _, g := range ro.Groups {
		if g.All.IsSet() && len(g.Members) > 0 {
			errs = append(errs, fmt.Errorf("group %q is an `all` group (a whole cohort) and also lists members — remove the members list", g.Name))
		}
		// `all: <profile>` selects a profile's cohort, so the profile must exist.
		// "default" is always valid: it is the cohort every untagged user inherits,
		// declared as a `default` profile or not.
		if p := g.All.Profile; p != "" && p != "default" {
			if _, ok := ro.Profiles[p]; !ok {
				errs = append(errs, fmt.Errorf("group %q is `all: %s` but no profile %q is declared", g.Name, p, p))
			}
		}
		seenMember := map[string]bool{}
		for _, m := range g.Members {
			switch {
			case !validName(m):
				errs = append(errs, fmt.Errorf("group %q member %q is not a valid name (must match %s)", g.Name, m, reName))
			case seenMember[m]:
				errs = append(errs, fmt.Errorf("group %q lists member %q twice", g.Name, m))
			case !declaredUser[m]:
				errs = append(errs, fmt.Errorf("group %q member %q is not a user in this roster", g.Name, m))
			}
			seenMember[m] = true
		}
	}

	seenUserName := map[string]bool{}
	seenUID := map[uint32]string{}
	seenSubject := map[string]string{}
	for _, u := range ro.Users {
		if u.SSOSubject != "" {
			if err := checkSubject(u.SSOSubject); err != nil {
				errs = append(errs, fmt.Errorf("user %q sso_subject %w", u.Name, err))
			} else if prev, ok := seenSubject[u.SSOSubject]; ok {
				// Any status, as for uids: a disabled account still says whose it
				// was, and the same person on two accounts is a typo either way.
				errs = append(errs, fmt.Errorf("users %q and %q have the same sso_subject — one person cannot be two accounts", prev, u.Name))
			} else {
				seenSubject[u.SSOSubject] = u.Name
			}
		}
		if !validName(u.Name) {
			errs = append(errs, fmt.Errorf("invalid user name %q (must match %s)", u.Name, reName))
		}
		if seenUserName[u.Name] {
			errs = append(errs, fmt.Errorf("duplicate user name %q", u.Name))
		}
		seenUserName[u.Name] = true
		if prev, ok := seenUID[u.UID]; ok {
			errs = append(errs, fmt.Errorf("duplicate uid %d (users %q and %q) — a retired uid stays reserved, it cannot be reused", u.UID, prev, u.Name))
		} else {
			seenUID[u.UID] = u.Name
		}
		if i := strings.IndexAny(u.FullName, ",:"); i >= 0 {
			errs = append(errs, fmt.Errorf("user %q full_name contains forbidden %q (GECOS separator)", u.Name, u.FullName[i]))
		}
		if hasControlOrNewline(u.FullName) {
			errs = append(errs, fmt.Errorf("user %q full_name must be a single line (no control/newline chars)", u.Name))
		}
	}

	// A user and a group may not share a name. The two lists are separate here
	// but not in /etc/group: every account gets a private group of its own name
	// (gid == uid), so a team group of that name takes the entry first, and the
	// user is then refused at every apply until the roster changes. A reserved
	// user has no account and no private group, so it is left out.
	for _, u := range ro.Users {
		if u.Status == Reserved {
			continue
		}
		if g, ok := groupByName[u.Name]; ok {
			errs = append(errs, fmt.Errorf("user %q (uid %d) and group %q (gid %d) have the same name — the user's private group (gid == uid) needs that name in /etc/group; rename one", u.Name, u.UID, g.Name, g.GID))
		}
	}

	keptGroups := ro.Groups[:0:0]
	for _, g := range ro.Groups {
		switch cls.GID(g.GID) {
		case idrange.Protected:
			errs = append(errs, fmt.Errorf("group %q gid %d is protected (< system_floor or reserved) — refusing", g.Name, g.GID))
		case idrange.OutOfScope:
			if policy == PolicySkip {
				skipped = append(skipped, Skipped{Kind: "group", Name: g.Name, ID: g.GID, Reason: "gid out of manage scope"})
			} else {
				errs = append(errs, fmt.Errorf("group %q gid %d is out of manage scope (use on_out_of_scope: skip to ignore)", g.Name, g.GID))
			}
		default: // Managed
			keptGroups = append(keptGroups, g)
		}
	}

	keptUsers := ro.Users[:0:0]
	for _, u := range ro.Users {
		switch cls.UID(u.UID) {
		case idrange.Protected:
			errs = append(errs, fmt.Errorf("user %q uid %d is protected (< system_floor or reserved) — refusing", u.Name, u.UID))
		case idrange.OutOfScope:
			if policy == PolicySkip {
				skipped = append(skipped, Skipped{Kind: "user", Name: u.Name, ID: u.UID, Reason: "uid out of manage scope"})
			} else {
				errs = append(errs, fmt.Errorf("user %q uid %d is out of manage scope (use on_out_of_scope: skip to ignore)", u.Name, u.UID))
			}
		default: // Managed
			keptUsers = append(keptUsers, u)
		}
	}

	if len(errs) > 0 {
		return skipped, errors.Join(errs...)
	}
	// Deliberately NOT assigned back onto ro. See the doc comment.
	_, _ = keptGroups, keptUsers
	return skipped, nil
}

// Managed returns a COPY of the roster narrowed to the entries this
// installation manages: protected and out-of-scope ids are dropped.
//
// Call it after Validate, on a roster Validate accepted. The reconciler works
// from this; anything that writes the roster back to disk must write the
// ORIGINAL, because the difference between the two is exactly the set of
// entries whose uid is reserved but not managed here.
func (ro *Roster) Managed(cls *idrange.Classifier) *Roster {
	out := &Roster{
		Groups: make([]Group, 0, len(ro.Groups)),
		Users:  make([]User, 0, len(ro.Users)),
	}
	for _, g := range ro.Groups {
		if cls.GID(g.GID) == idrange.Managed {
			out.Groups = append(out.Groups, g)
		}
	}
	for _, u := range ro.Users {
		if cls.UID(u.UID) == idrange.Managed {
			out.Users = append(out.Users, u)
		}
	}
	return out
}
