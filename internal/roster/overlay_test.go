package roster

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const overlayGitYAML = `groups:
  - name: team-a
    gid: 7001
    owners: [alice]
    members: [alice, carol]
    readers: [team-b]
  - name: team-b
    gid: 7002
    members: [bob]
  - name: team-c
    gid: 7003
    members: [carol]
  - name: everyone
    gid: 7004
    all: true
  - name: public
    gid: 7005
    anonymous: read
  - name: audit
    gid: 7006
    read_all: true
users:
  - name: alice
    uid: 3001
  - name: bob
    uid: 3002
  - name: carol
    uid: 3003
  - name: dave
    uid: 3004
  - name: erin
    uid: 3005
    status: disabled
  - name: frank
    uid: 3006
    status: reserved
`

func overlayGit(t *testing.T) *Roster {
	t.Helper()
	ro, err := Load(strings.NewReader(overlayGitYAML))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.Validate(testClassifier(), PolicyError); err != nil {
		t.Fatal(err)
	}
	return ro
}

func strictValidate(ro *Roster) error {
	_, err := ro.Validate(testClassifier(), PolicyError)
	return err
}

func loadOverlay(t *testing.T, src string) *Overlay {
	t.Helper()
	ov, err := LoadOverlay(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	return ov
}

func group(ro *Roster, name string) Group {
	for _, g := range ro.Groups {
		if g.Name == name {
			return g
		}
	}
	return Group{}
}

func user(ro *Roster, name string) User {
	for _, u := range ro.Users {
		if u.Name == name {
			return u
		}
	}
	return User{}
}

// Every row of the issue's table, one overlay entry at a time: what it does to
// the effective roster, and what (if anything) it reports.
func TestMergeRules(t *testing.T) {
	type want struct {
		group   string
		field   Field
		list    []string // the effective list afterwards
		status  map[string]Status
		issue   IssueKind // "" = no issue
		applied bool      // recorded in Live / Disabled
	}
	for _, tc := range []struct {
		name    string
		overlay string
		want    want
	}{
		{
			name:    "add a member",
			overlay: `{"generation":1,"groups":[{"name":"team-a","members":[{"name":"bob","op":"add","by":"alice","at":"2026-12-12T14:03:00+09:00"}]}]}`,
			want:    want{group: "team-a", field: FieldMembers, list: []string{"alice", "carol", "bob"}, applied: true},
		},
		{
			name:    "revoke a member git granted",
			overlay: `{"generation":1,"groups":[{"name":"team-a","members":[{"name":"carol","op":"remove","by":"root","reason":"퇴사"}]}]}`,
			want:    want{group: "team-a", field: FieldMembers, list: []string{"alice"}, applied: true},
		},
		{
			name:    "add an owner",
			overlay: `{"generation":1,"groups":[{"name":"team-a","owners":[{"name":"carol","op":"add"}]}]}`,
			want:    want{group: "team-a", field: FieldOwners, list: []string{"alice", "carol"}, applied: true},
		},
		{
			name:    "revoke an owner",
			overlay: `{"generation":1,"groups":[{"name":"team-a","owners":[{"name":"alice","op":"remove"}]}]}`,
			want:    want{group: "team-a", field: FieldOwners, list: []string{}, applied: true},
		},
		{
			name:    "add a reader",
			overlay: `{"generation":1,"groups":[{"name":"team-b","readers":[{"name":"team-c","op":"add"}]}]}`,
			want:    want{group: "team-b", field: FieldReaders, list: []string{"team-c"}, applied: true},
		},
		{
			name:    "revoke a reader",
			overlay: `{"generation":1,"groups":[{"name":"team-a","readers":[{"name":"team-b","op":"remove"}]}]}`,
			want:    want{group: "team-a", field: FieldReaders, list: []string{}, applied: true},
		},
		{
			name:    "disable an account",
			overlay: `{"generation":1,"users":[{"name":"dave","status":"disabled","by":"root"}]}`,
			want:    want{status: map[string]Status{"dave": Disabled}, applied: true},
		},
		{
			name:    "re-enabling is git's",
			overlay: `{"generation":1,"users":[{"name":"erin","status":"active"}]}`,
			want:    want{status: map[string]Status{"erin": Disabled}, issue: IssueInvalid},
		},
		{
			name:    "reviving a tombstone is git's",
			overlay: `{"generation":1,"users":[{"name":"frank","status":"disabled"}]}`,
			want:    want{status: map[string]Status{"frank": Reserved}, issue: IssueRedundant},
		},
		{
			name:    "reserving is not the overlay's either",
			overlay: `{"generation":1,"users":[{"name":"dave","status":"reserved"}]}`,
			want:    want{status: map[string]Status{"dave": Active}, issue: IssueInvalid},
		},
		{
			name:    "already disabled in git",
			overlay: `{"generation":1,"users":[{"name":"erin","status":"disabled"}]}`,
			want:    want{status: map[string]Status{"erin": Disabled}, issue: IssueRedundant},
		},
		{
			name:    "no user is created",
			overlay: `{"generation":1,"users":[{"name":"ghost","status":"disabled"}]}`,
			want:    want{issue: IssueDangling},
		},
		{
			name:    "no group is created",
			overlay: `{"generation":1,"groups":[{"name":"team-z","members":[{"name":"bob","op":"add"}]}]}`,
			want:    want{issue: IssueDangling},
		},
		{
			name:    "a member must be a declared user",
			overlay: `{"generation":1,"groups":[{"name":"team-a","members":[{"name":"ghost","op":"add"}]}]}`,
			want:    want{group: "team-a", field: FieldMembers, list: []string{"alice", "carol"}, issue: IssueDangling},
		},
		{
			name:    "a reader must be a declared group",
			overlay: `{"generation":1,"groups":[{"name":"team-a","readers":[{"name":"team-z","op":"add"}]}]}`,
			want:    want{group: "team-a", field: FieldReaders, list: []string{"team-b"}, issue: IssueDangling},
		},
		{
			name:    "add what git has",
			overlay: `{"generation":1,"groups":[{"name":"team-a","members":[{"name":"alice","op":"add"}]}]}`,
			want:    want{group: "team-a", field: FieldMembers, list: []string{"alice", "carol"}, issue: IssueRedundant},
		},
		{
			name:    "remove what git lacks",
			overlay: `{"generation":1,"groups":[{"name":"team-a","members":[{"name":"bob","op":"remove"}]}]}`,
			want:    want{group: "team-a", field: FieldMembers, list: []string{"alice", "carol"}, issue: IssueRedundant},
		},
		{
			name:    "an all group's membership is git's",
			overlay: `{"generation":1,"groups":[{"name":"everyone","members":[{"name":"bob","op":"remove"}]}]}`,
			want:    want{group: "everyone", field: FieldMembers, list: nil, issue: IssueInvalid},
		},
		{
			name:    "read_all is git's",
			overlay: `{"generation":1,"groups":[{"name":"team-a","readers":[{"name":"audit","op":"remove"}]}]}`,
			want:    want{group: "team-a", field: FieldReaders, list: []string{"team-b"}, issue: IssueInvalid},
		},
		{
			name:    "an addition that fails validation is reverted",
			overlay: `{"generation":1,"groups":[{"name":"public","readers":[{"name":"team-b","op":"add"}]}]}`,
			want:    want{group: "public", field: FieldReaders, list: nil, issue: IssueInvalid},
		},
		{
			name:    "an unknown op",
			overlay: `{"generation":1,"groups":[{"name":"team-a","members":[{"name":"bob","op":"grant"}]}]}`,
			want:    want{group: "team-a", field: FieldMembers, list: []string{"alice", "carol"}, issue: IssueInvalid},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			git := overlayGit(t)
			m := Merge(git, loadOverlay(t, tc.overlay), strictValidate)

			if tc.want.group != "" {
				got := *listOf(new(group(m.Roster, tc.want.group)), tc.want.field)
				if !slices.Equal(got, tc.want.list) && !(len(got) == 0 && len(tc.want.list) == 0) {
					t.Errorf("%s %s = %v; want %v", tc.want.group, tc.want.field, got, tc.want.list)
				}
				l := m.Live[tc.want.group]
				if tc.want.applied != (l != nil && !l.Field(tc.want.field).Empty()) {
					t.Errorf("live for %s = %+v; applied = %v", tc.want.group, l, tc.want.applied)
				}
			}
			for name, st := range tc.want.status {
				if got := user(m.Roster, name).Status; got != st {
					t.Errorf("%s status = %v; want %v", name, got, st)
				}
				if _, ok := m.Disabled[name]; ok != (tc.want.applied && st == Disabled) {
					t.Errorf("%s in Disabled = %v", name, ok)
				}
			}
			switch {
			case tc.want.issue == "" && len(m.Issues) != 0:
				t.Errorf("unexpected issues: %v", m.Issues)
			case tc.want.issue != "" && (len(m.Issues) != 1 || m.Issues[0].Kind != tc.want.issue):
				t.Errorf("issues = %v; want one %s", m.Issues, tc.want.issue)
			}
			if m.Generation != 1 {
				t.Errorf("generation = %d", m.Generation)
			}
			// The git roster is never written through.
			if !slices.Equal(group(git, "team-a").Members, []string{"alice", "carol"}) || user(git, "dave").Status != Active {
				t.Error("Merge modified the git roster")
			}
		})
	}
}

// Removals apply before any addition, whatever order the file has them in, and
// a broken addition cannot stop a revocation.
func TestMergeRemovalsFirst(t *testing.T) {
	git := overlayGit(t)
	ov := loadOverlay(t, `{"generation":7,
		"groups":[
			{"name":"team-b","members":[{"name":"dave","op":"add"}]},
			{"name":"team-a","members":[{"name":"carol","op":"remove"}]}],
		"users":[{"name":"bob","status":"disabled"}]}`)
	calls := 0
	m := Merge(git, ov, func(ro *Roster) error {
		calls++
		if slices.Contains(group(ro, "team-a").Members, "carol") || user(ro, "bob").Status != Disabled {
			t.Error("an addition was validated before every removal had applied")
		}
		return errors.New("refused")
	})
	if calls != 1 {
		t.Errorf("validate called %d times; want once per addition", calls)
	}
	if slices.Contains(group(m.Roster, "team-a").Members, "carol") {
		t.Error("the revocation did not apply")
	}
	if user(m.Roster, "bob").Status != Disabled {
		t.Error("the suspension did not apply")
	}
	if slices.Contains(group(m.Roster, "team-b").Members, "dave") {
		t.Error("the refused addition stayed applied")
	}
	if len(m.Issues) != 1 || m.Issues[0].Kind != IssueInvalid || m.Issues[0].Name != "dave" {
		t.Errorf("issues = %v", m.Issues)
	}
}

// Each addition is validated on its own: a bad one is reverted and the good one
// next to it still applies.
func TestMergeAdditionsOneAtATime(t *testing.T) {
	git := overlayGit(t)
	ov := loadOverlay(t, `{"generation":2,"groups":[
		{"name":"public","readers":[{"name":"team-b","op":"add"}]},
		{"name":"team-c","readers":[{"name":"team-b","op":"add"}]}]}`)
	m := Merge(git, ov, strictValidate)
	if len(group(m.Roster, "public").Readers) != 0 {
		t.Error("the invalid reader stayed")
	}
	if !slices.Equal(group(m.Roster, "team-c").Readers, []string{"team-b"}) {
		t.Errorf("team-c readers = %v", group(m.Roster, "team-c").Readers)
	}
	if strictValidate(m.Roster) != nil {
		t.Error("the effective roster does not validate")
	}
	if len(m.Issues) != 1 || m.Issues[0].Group != "public" {
		t.Errorf("issues = %v", m.Issues)
	}
}

func TestMergeAddAndRemoveSameNameRemovalWins(t *testing.T) {
	git := overlayGit(t)
	ov := loadOverlay(t, `{"generation":3,"groups":[{"name":"team-a","members":[
		{"name":"carol","op":"add"},{"name":"carol","op":"remove"},{"name":"carol","op":"remove"}]}]}`)
	m := Merge(git, ov, strictValidate)
	if slices.Contains(group(m.Roster, "team-a").Members, "carol") {
		t.Error("carol is still a member")
	}
	kinds := []IssueKind{}
	for _, i := range m.Issues {
		kinds = append(kinds, i.Kind)
	}
	if !slices.Equal(kinds, []IssueKind{IssueInvalid, IssueInvalid}) {
		t.Errorf("issues = %v", m.Issues)
	}
}

func TestMergeNoOverlay(t *testing.T) {
	git := overlayGit(t)
	m := Merge(git, nil, strictValidate)
	if m.Generation != 0 || len(m.Live) != 0 || len(m.Disabled) != 0 || len(m.Issues) != 0 {
		t.Errorf("merge without an overlay changed something: %+v", m)
	}
	if !slices.Equal(group(m.Roster, "team-a").Members, group(git, "team-a").Members) {
		t.Error("membership differs")
	}
}

// The overlay is decoded strictly, so it cannot carry anything but access: an
// id, `anonymous`, `all` or `read_all` is an unknown key, which makes the whole
// file unreadable rather than silently ignored.
func TestLoadOverlayRejectsWhatIsNotAccess(t *testing.T) {
	for _, src := range []string{
		`{"generation":1,"groups":[{"name":"team-a","gid":7009}]}`,
		`{"generation":1,"groups":[{"name":"team-a","anonymous":"write"}]}`,
		`{"generation":1,"groups":[{"name":"team-a","all":true}]}`,
		`{"generation":1,"groups":[{"name":"team-a","read_all":true}]}`,
		`{"generation":1,"users":[{"name":"dave","uid":3009,"status":"disabled"}]}`,
		`{"generation":1,"users":[{"name":"dave","profile":"intern"}]}`,
		`{"generation":1,"groups":[{"name":"team-a","member":[{"name":"carol","op":"remove"}]}]}`,
		`{"generation":1,"groups":[`,
		"   \n",
	} {
		if _, err := LoadOverlay(strings.NewReader(src)); err == nil {
			t.Errorf("accepted %s", src)
		}
	}
}

func TestReadOverlayFile(t *testing.T) {
	dir := t.TempDir()
	if ov, err := ReadOverlayFile(filepath.Join(dir, "absent.json")); ov != nil || err != nil {
		t.Errorf("absent file = %v, %v; want no overlay and no error", ov, err)
	}
	p := filepath.Join(dir, "live.json")
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadOverlayFile(p); !errors.Is(err, ErrOverlayEmpty) {
		t.Errorf("empty file = %v; want ErrOverlayEmpty", err)
	}
	if err := os.WriteFile(p, []byte(`{"generation": 42}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if ov, err := ReadOverlayFile(p); err != nil || ov.Generation != 42 {
		t.Errorf("= %+v, %v", ov, err)
	}
	// Unreadable, not absent: an error, never "no overlay".
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if _, err := ReadOverlayFile(p); err == nil {
			t.Error("an unreadable overlay read as no overlay")
		}
	}
}

func TestNarrowedUsers(t *testing.T) {
	git := overlayGit(t)
	apply := func(src string) *Roster {
		return Merge(git, loadOverlay(t, src), strictValidate).Roster
	}
	for _, tc := range []struct {
		name    string
		overlay string
		want    []string
	}{
		{"nothing changed", `{"generation":1}`, nil},
		{"a grant only widens", `{"generation":1,"groups":[{"name":"team-b","members":[{"name":"dave","op":"add"}]}]}`, nil},
		{"a member removed", `{"generation":1,"groups":[{"name":"team-a","members":[{"name":"carol","op":"remove"}]}]}`, []string{"carol"}},
		{"a reader group revoked", `{"generation":1,"groups":[{"name":"team-a","readers":[{"name":"team-b","op":"remove"}]}]}`, []string{"bob"}},
		{"an owner removed is not access", `{"generation":1,"groups":[{"name":"team-a","owners":[{"name":"alice","op":"remove"}]}]}`, nil},
		{"disabled", `{"generation":1,"users":[{"name":"dave","status":"disabled"}]}`, []string{"dave"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NarrowedUsers(git, apply(tc.overlay)); !slices.Equal(got, tc.want) {
				t.Errorf("= %v; want %v", got, tc.want)
			}
		})
	}

	// Write to read is narrower, and leaving the roster is the narrowest.
	next := git.clone()
	next.Groups[1].Members = nil                                   // bob leaves team-b ...
	next.Groups[0].Members = append(next.Groups[0].Members, "bob") // ... and joins team-a
	next.Users = slices.DeleteFunc(next.Users, func(u User) bool { return u.Name == "alice" })
	if got := NarrowedUsers(git, next); !slices.Equal(got, []string{"alice", "bob"}) {
		t.Errorf("= %v; want [alice bob]", got)
	}
}
