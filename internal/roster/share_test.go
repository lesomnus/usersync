package roster

import (
	"strings"
	"testing"
	"time"
)

// A share's `until` is a calendar day, inclusive, and the loan is over from the
// first instant of the NEXT day in the server's zone. Seoul has no DST, so the
// instant is fixed; the month and year rollovers are where an off-by-one would
// hide.
func TestDateEnd(t *testing.T) {
	seoul, err := time.LoadLocation("Asia/Seoul")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	for _, tc := range []struct {
		date string
		want string
	}{
		{"2027-03-31", "2027-04-01T00:00:00+09:00"},
		{"2026-12-31", "2027-01-01T00:00:00+09:00"},
		{"2028-02-28", "2028-02-29T00:00:00+09:00"}, // leap year
		{"2027-02-28", "2027-03-01T00:00:00+09:00"},
	} {
		d, err := ParseDate(tc.date)
		if err != nil {
			t.Fatalf("ParseDate(%q): %v", tc.date, err)
		}
		if got := d.End(seoul).Format(time.RFC3339); got != tc.want {
			t.Errorf("%s ends at %s; want %s", tc.date, got, tc.want)
		}
		if d.String() != tc.date {
			t.Errorf("String() = %q; want %q", d.String(), tc.date)
		}
	}
}

// Only YYYY-MM-DD is a date. A day that does not exist is refused rather than
// rolled into the next month, and a timestamp is refused rather than truncated:
// either would move the end of a loan without anybody writing that.
func TestParseDateRefuses(t *testing.T) {
	for _, s := range []string{"", "2027-02-30", "2027-3-31", "2027/03/31", "2027-03-31T00:00:00Z", "tomorrow"} {
		if _, err := ParseDate(s); err == nil {
			t.Errorf("ParseDate(%q) was accepted", s)
		}
	}
}

// The last day is inclusive: the loan is in force all of it, and over at the
// first instant after.
func TestShareExpired(t *testing.T) {
	seoul := time.FixedZone("KST", 9*3600)
	d, _ := ParseDate("2027-03-31")
	s := Share{Until: &d}
	for _, tc := range []struct {
		now  time.Time
		want bool
	}{
		{time.Date(2027, 3, 31, 0, 0, 0, 0, seoul), false},
		{time.Date(2027, 3, 31, 23, 59, 59, 999999999, seoul), false},
		{time.Date(2027, 4, 1, 0, 0, 0, 0, seoul), true},
		{time.Date(2027, 4, 2, 12, 0, 0, 0, seoul), true},
	} {
		if got := s.Expired(tc.now); got != tc.want {
			t.Errorf("Expired(%s) = %v; want %v", tc.now, got, tc.want)
		}
	}
	if (Share{}).Expired(time.Date(9999, 1, 1, 0, 0, 0, 0, seoul)) {
		t.Error("a share with no until expired")
	}
}

func TestNextShareExpiry(t *testing.T) {
	kst := time.FixedZone("KST", 9*3600)
	d := func(s string) *Date { v, _ := ParseDate(s); return &v }
	ro := &Roster{Groups: []Group{
		{Name: "a", Shares: []Share{
			{Path: "p1", To: "b", At: "x", Until: d("2027-03-31")},
			{Path: "p2", To: "b", At: "y", Until: d("2027-01-15")},
			{Path: "p3", To: "b", At: "z"},
		}},
	}}
	now := time.Date(2027, 1, 10, 9, 0, 0, 0, kst)
	if got, want := ro.NextShareExpiry(now), time.Date(2027, 1, 16, 0, 0, 0, 0, kst); !got.Equal(want) {
		t.Errorf("next expiry = %s; want %s", got, want)
	}
	// Once the earlier one has passed, the later one is next.
	now = time.Date(2027, 1, 16, 0, 0, 0, 0, kst)
	if got, want := ro.NextShareExpiry(now), time.Date(2027, 4, 1, 0, 0, 0, 0, kst); !got.Equal(want) {
		t.Errorf("next expiry = %s; want %s", got, want)
	}
	if got := ro.NextShareExpiry(time.Date(2028, 1, 1, 0, 0, 0, 0, kst)); !got.IsZero() {
		t.Errorf("with every share expired, next = %s; want none", got)
	}
}

func TestShareLoads(t *testing.T) {
	ro, err := Load(strings.NewReader(`groups:
  - name: team-a
    gid: 7001
    shares:
      - path: proj
        to: team-b
        at: collab/proj
        until: 2027-03-31
      - { path: data/raw, to: team-c, at: raw, create: true }
  - { name: team-b, gid: 7002 }
  - { name: team-c, gid: 7003, all: true }
`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.Validate(testClassifier(), PolicyError); err != nil {
		t.Fatalf("a valid share was refused: %v", err)
	}
	s := ro.Groups[0].Shares
	if len(s) != 2 || s[0].Until == nil || s[0].Until.String() != "2027-03-31" || s[1].Until != nil || s[0].Create || !s[1].Create {
		t.Fatalf("shares = %+v", s)
	}
}

func TestShareBadUntilRefused(t *testing.T) {
	_, err := Load(strings.NewReader(`groups:
  - name: team-a
    gid: 7001
    shares: [{ path: proj, to: team-b, at: proj, until: 2027-02-30 }]
  - { name: team-b, gid: 7002 }
`))
	if err == nil {
		t.Fatal("a share until a day that does not exist was loaded")
	}
}

// Each rule refuses the roster, and says which share.
func TestShareValidation(t *testing.T) {
	base := func(shares ...Share) *Roster {
		return &Roster{Groups: []Group{
			{Name: "team-a", GID: 7001, Shares: shares},
			{Name: "team-b", GID: 7002},
			{Name: "team-c", GID: 7003},
			{Name: "public", GID: 7004, Anonymous: AnonRead},
		}}
	}
	for _, tc := range []struct {
		what   string
		ro     *Roster
		reject string // substring of the error; "" means accepted
	}{
		{"ok", base(Share{Path: "proj", To: "team-b", At: "collab/proj"}), ""},
		{"same folder to two places of different groups is still one folder twice",
			base(Share{Path: "proj", To: "team-b", At: "p"}, Share{Path: "proj", To: "team-c", At: "p"}), "nest"},
		{"siblings are fine",
			base(Share{Path: "proj/a", To: "team-b", At: "a"}, Share{Path: "proj/b", To: "team-b", At: "b"}), ""},
		{"a prefix that is not a parent does not nest",
			base(Share{Path: "proj", To: "team-b", At: "p"}, Share{Path: "project", To: "team-c", At: "p"}), ""},
		{"empty path", base(Share{Path: "", To: "team-b", At: "p"}), "path is empty"},
		{"empty at", base(Share{Path: "p", To: "team-b", At: ""}), "is empty"},
		{"absolute path", base(Share{Path: "/etc", To: "team-b", At: "p"}), "absolute"},
		{"absolute at", base(Share{Path: "p", To: "team-b", At: "/srv"}), "absolute"},
		{"dotdot path", base(Share{Path: "../team-c", To: "team-b", At: "p"}), "clean"},
		{"dotdot inside at", base(Share{Path: "p", To: "team-b", At: "x/../../team-c"}), "clean"},
		{"dot", base(Share{Path: "./p", To: "team-b", At: "p"}), "clean"},
		{"trailing slash", base(Share{Path: "p/", To: "team-b", At: "p"}), "clean"},
		{"double slash", base(Share{Path: "p//q", To: "team-b", At: "p"}), "clean"},
		{"trash path", base(Share{Path: ".trash/x", To: "team-b", At: "p"}), ".trash"},
		{"trash at", base(Share{Path: "p", To: "team-b", At: "x/.trash"}), ".trash"},
		{"newline", base(Share{Path: "p\nq", To: "team-b", At: "p"}), "control"},
		{"self", base(Share{Path: "p", To: "team-a", At: "p"}), "itself"},
		{"undeclared", base(Share{Path: "p", To: "ghost", At: "p"}), "not a group"},
		{"no to", base(Share{Path: "p", At: "p"}), "no `to`"},
		{"anonymous receiver", base(Share{Path: "p", To: "public", At: "p"}), "anonymous"},
		{"at in a reader view's place", base(Share{Path: "p", To: "team-b", At: "team-c/p"}), "reader view"},
		{"nested paths", base(Share{Path: "proj", To: "team-b", At: "a"}, Share{Path: "proj/sub", To: "team-c", At: "b"}), "nest"},
		{"nested ats", base(Share{Path: "p", To: "team-b", At: "collab"}, Share{Path: "q", To: "team-b", At: "collab/q"}), "one would be mounted inside the other"},
		{"same at in different receivers is fine", base(Share{Path: "p", To: "team-b", At: "x"}, Share{Path: "q", To: "team-c", At: "x"}), ""},
		{"nested ats from two givers", &Roster{Groups: []Group{
			{Name: "team-a", GID: 7001, Shares: []Share{{Path: "p", To: "team-c", At: "x"}}},
			{Name: "team-b", GID: 7002, Shares: []Share{{Path: "q", To: "team-c", At: "x/y"}}},
			{Name: "team-c", GID: 7003},
		}}, "nest"},
		{"lending a folder that holds a received share", &Roster{Groups: []Group{
			{Name: "team-a", GID: 7001, Shares: []Share{{Path: "p", To: "team-b", At: "in/p"}}},
			{Name: "team-b", GID: 7002, Shares: []Share{{Path: "in", To: "team-c", At: "x"}}},
			{Name: "team-c", GID: 7003},
		}}, "an id-mapped mount cannot hold another"},
		{"lending and receiving side by side", &Roster{Groups: []Group{
			{Name: "team-a", GID: 7001, Shares: []Share{{Path: "p", To: "team-b", At: "in/p"}}},
			{Name: "team-b", GID: 7002, Shares: []Share{{Path: "out", To: "team-a", At: "x"}}},
		}}, ""},
		// The giver's own `anonymous` is no special case: its folder is open
		// already, and lending part of it to a team narrows nothing.
		{"anonymous giver", &Roster{Groups: []Group{
			{Name: "public", GID: 7004, Anonymous: AnonRead, Shares: []Share{{Path: "p", To: "team-b", At: "p"}}},
			{Name: "team-b", GID: 7002},
		}}, ""},
		{"an all group may receive", &Roster{Groups: []Group{
			{Name: "team-a", GID: 7001, Shares: []Share{{Path: "p", To: "staff", At: "p"}}},
			{Name: "staff", GID: 7002, All: All{Everyone: true}},
		}}, ""},
	} {
		_, err := tc.ro.Validate(testClassifier(), PolicyError)
		switch {
		case tc.reject == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.what, err)
		case tc.reject != "" && err == nil:
			t.Errorf("%s: accepted; want a refusal mentioning %q", tc.what, tc.reject)
		case tc.reject != "" && !strings.Contains(err.Error(), tc.reject):
			t.Errorf("%s: refused with %v; want it to mention %q", tc.what, err, tc.reject)
		}
	}
}

// Shares are git-only: the overlay has no `shares` key, and its strict decoder
// refuses the file rather than ignoring it.
func TestOverlayRefusesShares(t *testing.T) {
	for _, src := range []string{
		`{"generation":1,"groups":[{"name":"team-a","shares":[{"path":"p","to":"team-b","at":"p"}]}]}`,
		`{"generation":1,"shares":[{"path":"p","to":"team-b","at":"p"}]}`,
		`{"generation":1,"groups":[{"name":"team-a","shares":[{"path":"p","to":"team-b","at":"p","create":true}]}]}`,
	} {
		if _, err := LoadOverlay(strings.NewReader(src)); err == nil {
			t.Errorf("an overlay with shares was read: %s", src)
		}
	}
}
