package cmd

import (
	"strings"
	"testing"
	"time"

	"github.com/lesomnus/usersync/internal/fsops"
	"github.com/lesomnus/usersync/internal/roster"
)

// "Who can write teams/a/proj" includes the group it is lent to, and from the
// other side, "what does team-b reach" includes what it is lent: explain shows a
// share on both groups, with its date and whether it is mounted here.
func TestExplainShares(t *testing.T) {
	until, _ := roster.ParseDate("2027-03-31")
	ro := &roster.Roster{Groups: []roster.Group{
		{Name: "team-a", GID: 10001, Shares: []roster.Share{
			{Path: "proj", To: "team-b", At: "collab/proj", Until: &until},
			{Path: "old", To: "team-c", At: "old"},
			{Path: "new", To: "team-c", At: "new", Create: true},
		}},
		{Name: "team-b", GID: 10002},
		{Name: "team-c", GID: 10003},
	}}
	l := fsops.ViewLayout{Groups: "/srv/g"}
	probes := map[string]fsops.ShareProbe{
		"team-b/collab/proj": {Mounted: true, Correct: true},
		"team-c/old":         {Blocked: "the folder to share /srv/g/team-a/old does not exist"},
		"team-c/new":         {SourceMissing: true},
	}
	now := time.Date(2027, 3, 31, 12, 0, 0, 0, time.UTC)

	lends, receives := explainShares(ro, l, "team-a", probes, now)
	if len(lends) != 3 || len(receives) != 0 {
		t.Fatalf("team-a lends %v, receives %v", lends, receives)
	}
	p := lends[0]
	if p.Folder != "/srv/g/team-a/proj" || p.Mount != "/srv/g/team-b/collab/proj" || p.Until != "2027-03-31" || p.Expired || !p.Mounted {
		t.Errorf("proj = %+v", p)
	}
	if s := shareStatus(lends[1]); !strings.Contains(s, "does not exist") {
		t.Errorf("a blocked share reads %q", s)
	}
	if s := shareStatus(lends[2]); !lends[2].Missing || !strings.Contains(s, "next apply makes it") {
		t.Errorf("a create share whose folder is missing reads %q", s)
	}

	_, receives = explainShares(ro, l, "team-b", probes, now)
	if len(receives) != 1 || receives[0].From != "team-a" {
		t.Errorf("team-b receives %v", receives)
	}
	// The day after the last one, it is over — and if it is still up, explain
	// says so instead of calling it fine.
	_, receives = explainShares(ro, l, "team-b", probes, time.Date(2027, 4, 1, 0, 0, 0, 0, time.UTC))
	if s := shareStatus(receives[0]); !strings.HasPrefix(s, "EXPIRED") {
		t.Errorf("an expired share still mounted reads %q", s)
	}

	groups, err := pickGroups(ro, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 3 {
		t.Errorf("by default explain picks %d groups; want the three a share involves", len(groups))
	}
}
