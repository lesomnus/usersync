package cmd

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lesomnus/usersync/internal/roster"
)

// `usersync roster --annotated` is the effective roster for a PERSON: YAML, in
// the roster's own shape, with each entry commented with where it came from —
// git, or the live overlay and who put it there — and each git entry the
// overlay revoked shown commented out where it would have been.
//
// darak shows this text as it is. That is the point of rendering it here: the
// merge exists in one place (roster.Merge), so what someone is shown and what
// the server applies are the same computation, not two that are meant to agree.
//
// It is display output, not an interface: comment wording may change, and it is
// not meant to be parsed (use the JSON). It does stay loadable as YAML.

// annotatedColumn is where comments start, unless the entry is longer.
const annotatedColumn = 26

func renderAnnotated(e *effective) string {
	var b strings.Builder
	ro := e.Roster
	line := func(indent int, text, comment string) {
		s := strings.Repeat(" ", indent) + text
		if comment != "" {
			pad := annotatedColumn - len(s)
			if pad < 2 {
				pad = 2
			}
			s += strings.Repeat(" ", pad) + "# " + comment
		}
		b.WriteString(strings.TrimRight(s, " ") + "\n")
	}

	head := "roster.yaml sha256:" + e.RosterSHA256
	if e.Overlay {
		head += fmt.Sprintf(" · overlay generation %d", e.Merged.Generation)
	} else {
		head += " · no overlay configured"
	}
	line(0, "# "+head, "")

	if len(ro.Groups) == 0 {
		line(0, "groups: []", "")
	} else {
		line(0, "groups:", "")
	}
	for _, g := range ro.Groups {
		l := e.Merged.Live[g.Name]
		if l == nil {
			l = &roster.Live{}
		}
		line(2, "- name: "+yamlScalar(g.Name), "")
		line(4, fmt.Sprintf("gid: %d", g.GID), "git")
		if g.Description != "" {
			line(4, "description: "+yamlScalar(g.Description), "git")
		}
		if g.Anonymous != roster.AnonNone {
			line(4, "anonymous: "+g.Anonymous.String(), "git")
		}
		switch {
		case g.All.Everyone:
			line(4, "all: true", "git")
		case g.All.Profile != "":
			line(4, "all: "+yamlScalar(g.All.Profile), "git")
		}
		if g.ReadAll {
			line(4, "read_all: true", "git")
		}
		if g.ReadAllExempt {
			line(4, "read_all_exempt: true", "git")
		}

		annotateList(line, "owners", g.Owners, nil, l.Owners)
		// read_all groups are listed where they read, as in the JSON, so the
		// list is the whole answer to "who reads this"; they are git's.
		var viaReadAll []string
		for _, r := range ro.GroupReaders(g) {
			if !slices.Contains(g.Readers, r) {
				viaReadAll = append(viaReadAll, r)
			}
		}
		annotateList(line, "readers", g.Readers, viaReadAll, l.Readers)
		if g.All.IsSet() {
			// The resolved cohort, for the reader's benefit: these are not
			// declared one by one, so each is attributed to `all`.
			members := ro.GroupMembership(g)
			if len(members) == 0 {
				line(4, "members: []", "all: none active")
			} else {
				line(4, "members:", "")
				for _, m := range members {
					line(6, "- "+yamlScalar(m), "git, all")
				}
			}
		} else {
			annotateList(line, "members", g.Members, nil, l.Members)
		}
		// Shares are git's alone: the overlay cannot carry them.
		if len(g.Shares) > 0 {
			line(4, "shares:", "")
			for _, s := range g.Shares {
				text := fmt.Sprintf("- { path: %s, to: %s, at: %s", yamlScalar(s.Path), yamlScalar(s.To), yamlScalar(s.At))
				if s.Until != nil {
					text += ", until: " + s.Until.String()
				}
				if s.Create {
					text += ", create: true"
				}
				line(6, text+" }", "git")
			}
		}
		// So are folders.
		if len(g.Folders) > 0 {
			line(4, "folders:", "")
			for _, f := range g.Folders {
				line(6, fmt.Sprintf("- { path: %s, group: %s }", yamlScalar(f.Path), yamlScalar(f.Group)), "git")
			}
		}
	}

	if len(ro.Users) == 0 {
		line(0, "users: []", "")
	} else {
		line(0, "users:", "")
	}
	for _, u := range ro.Users {
		line(2, "- name: "+yamlScalar(u.Name), "")
		line(4, fmt.Sprintf("uid: %d", u.UID), "git")
		if u.FullName != "" {
			line(4, "full_name: "+yamlScalar(u.FullName), "git")
		}
		if u.SSOSubject != "" {
			line(4, "sso_subject: "+yamlScalar(u.SSOSubject), "git")
		}
		if st, ok := e.Merged.Disabled[u.Name]; ok {
			line(4, "status: "+u.Status.String(), stampComment("live", st))
		} else {
			line(4, "status: "+u.Status.String(), "git")
		}
		if u.Profile != "" {
			line(4, "profile: "+yamlScalar(u.Profile), "git")
		}
		if !u.WantsHome() {
			line(4, "home: false", "git")
		}
		if u.Quota != nil {
			line(4, fmt.Sprintf("quota: %d", uint64(*u.Quota)), "git")
		}
	}

	if e.Overlay && len(e.Merged.Issues) > 0 {
		line(0, "", "")
		line(0, "# overlay entries NOT applied:", "")
		for _, i := range e.Merged.Issues {
			line(0, "#   "+oneLineComment(i.String()), "")
		}
	}
	return b.String()
}

// annotateList prints one access list: the effective entries (git's, then the
// overlay's additions), then git's entries the overlay revoked, commented out.
// extra are entries that are in force without being declared in the list
// (read_all readers).
func annotateList(line func(int, string, string), key string, eff, extra []string, d roster.Delta) {
	if len(eff)+len(extra)+len(d.Removed) == 0 {
		return
	}
	if len(eff)+len(extra) == 0 {
		line(4, key+": []", "")
	} else {
		line(4, key+":", "")
	}
	for _, n := range eff {
		if c, added, ok := d.Find(n); ok && added {
			line(6, "- "+yamlScalar(n), stampComment("live", c.Stamp))
		} else {
			line(6, "- "+yamlScalar(n), "git")
		}
	}
	for _, n := range extra {
		line(6, "- "+yamlScalar(n), "git, read_all")
	}
	for _, c := range d.Removed {
		line(6, "# - "+yamlScalar(c.Name), stampComment("git, revoked by live", c.Stamp))
	}
}

// stampComment is "<what> · by · at · reason", leaving out what is not known.
func stampComment(what string, s roster.Stamp) string {
	parts := []string{what}
	if s.By != "" {
		parts = append(parts, s.By)
	}
	if s.At != "" {
		parts = append(parts, displayTime(s.At))
	}
	if s.Reason != "" {
		parts = append(parts, s.Reason)
	}
	return oneLineComment(strings.Join(parts, " · "))
}

// displayTime shortens an RFC 3339 time to minutes, in the offset it was
// written in (the writer's local time is what a person there expects). Anything
// else is shown as given.
func displayTime(at string) string {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return at
	}
	return t.Format("2006-01-02 15:04")
}

// oneLineComment keeps overlay-supplied text (a reason, a name) from ending the
// comment and starting YAML of its own.
func oneLineComment(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

var plainScalar = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

// yamlScalar writes s bare when it is an unambiguous plain YAML string, and
// double-quoted (JSON quoting is valid YAML) otherwise — including the words
// YAML would read as something other than a string.
func yamlScalar(s string) string {
	switch strings.ToLower(s) {
	case "true", "false", "yes", "no", "on", "off", "y", "n", "null", "~":
	default:
		if plainScalar.MatchString(s) {
			return s
		}
	}
	q, _ := json.Marshal(s)
	return string(q)
}
