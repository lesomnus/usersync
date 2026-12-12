package roster

import "sort"

// Level is how far a user reaches into one team's folder.
type Level int

const (
	// LevelRead: through a reader group's read-only view.
	LevelRead Level = iota + 1
	// LevelWrite: as a member of the team's own group.
	LevelWrite
)

// Access is, for every ACTIVE user, the folders they reach and how far: write
// for each group they are a member of, read for each team they read through a
// reader group (declared readers and read_all alike, via GroupReaders).
//
// It is the set an SMB session freezes. smbd resolves a user's groups once, when
// the session is set up, and keeps that token until the client disconnects — so
// a member taken out of a team keeps reaching its folder over an open session
// for as long as it stays open. Comparing this set before and after a change is
// how watch finds the sessions that must be ended for a revocation to be one
// (NarrowedUsers).
//
// World access (`anonymous`) is not counted: it is the folder's mode, which the
// kernel checks on every access, so no session caches it.
func (ro *Roster) Access() map[string]map[string]Level {
	active := map[string]bool{}
	for _, u := range ro.Users {
		if u.Status == Active {
			active[u.Name] = true
		}
	}
	out := map[string]map[string]Level{}
	grant := func(user, team string, l Level) {
		if !active[user] {
			return
		}
		m, ok := out[user]
		if !ok {
			m = map[string]Level{}
			out[user] = m
		}
		if m[team] < l {
			m[team] = l
		}
	}
	members := map[string][]string{}
	for _, g := range ro.Groups {
		members[g.Name] = ro.GroupMembership(g)
		for _, u := range members[g.Name] {
			grant(u, g.Name, LevelWrite)
		}
	}
	for _, t := range ro.Groups {
		for _, r := range ro.GroupReaders(t) {
			for _, u := range members[r] {
				grant(u, t.Name, LevelRead)
			}
		}
	}
	return out
}

// NarrowedUsers returns, sorted, the users who were active in prev and whose
// access shrank in next: any folder they reach less far (write to read, or not
// at all), or no longer being active — disabled, reserved, or gone from the
// roster. A user whose access only grew is not listed; a new grant needs a new
// session to be seen, but it does not need the old one ended.
func NarrowedUsers(prev, next *Roster) []string {
	before, after := prev.Access(), next.Access()
	activeBefore := map[string]bool{}
	for _, u := range prev.Users {
		if u.Status == Active {
			activeBefore[u.Name] = true
		}
	}
	activeAfter := map[string]bool{}
	for _, u := range next.Users {
		if u.Status == Active {
			activeAfter[u.Name] = true
		}
	}
	var out []string
	for name := range activeBefore {
		if !activeAfter[name] {
			out = append(out, name)
			continue
		}
		for team, l := range before[name] {
			if after[name][team] < l {
				out = append(out, name)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}
