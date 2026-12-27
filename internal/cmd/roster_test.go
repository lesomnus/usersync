package cmd

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/lesomnus/usersync/internal/cmd/config"
	"github.com/lesomnus/usersync/internal/roster"
)

const testGit = `groups:
  - name: team-a
    gid: 10001
    description: "Perception: team"
    owners: [alice]
    members: [alice, carol]
  - name: team-b
    gid: 10002
    members: [bob]
  - name: audit
    gid: 10003
    read_all: true
  - name: everyone
    gid: 10004
    all: true
users:
  - name: alice
    uid: 3001
  - name: bob
    uid: 3002
  - name: carol
    uid: 3003
  - name: dave
    uid: 3004
    sso_subject: 01a08b1a-3bb3-8fbb-9102-f4c0ebcc253c
`

const testOverlay = `{"generation": 42,
  "groups": [{"name": "team-a",
    "members": [
      {"name": "bob",   "op": "add",    "by": "alice", "at": "2026-12-12T14:03:00+09:00"},
      {"name": "carol", "op": "remove", "by": "root",  "at": "2026-12-12T15:00:00+09:00", "reason": "퇴사\nowners: [evil]"},
      {"name": "alice", "op": "add"}],
    "readers": [{"name": "team-b", "op": "add", "by": "root"}]}],
  "users": [{"name": "dave", "status": "disabled", "by": "root", "at": "2026-12-12T15:02:00+09:00"}]}`

// testEffective is loadEffective without the command: the same steps on
// in-memory sources. overlay "" is "no overlay configured".
func testEffective(t *testing.T, git, overlay string) *effective {
	t.Helper()
	c := &config.Config{Paths: config.PathsConfig{Views: "/srv/v"}}
	if err := c.Evaluate(); err != nil {
		t.Fatal(err)
	}
	cls := c.Classifier()
	ro, err := roster.Load(strings.NewReader(git))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.Validate(cls, roster.PolicyError); err != nil {
		t.Fatal(err)
	}
	var ov *roster.Overlay
	if overlay != "" {
		if ov, err = roster.LoadOverlay(strings.NewReader(overlay)); err != nil {
			t.Fatal(err)
		}
	}
	m := roster.Merge(ro, ov, func(r *roster.Roster) error {
		_, err := r.Validate(cls, roster.PolicyError)
		return err
	})
	return &effective{Roster: m.Roster.Managed(cls), RosterSHA256: "abc123", Overlay: overlay != "", Merged: m}
}

func rosterJSON(t *testing.T, e *effective) map[string]any {
	t.Helper()
	b, err := json.Marshal(newRosterView(e, "/srv/h", (&config.Config{Paths: config.PathsConfig{Groups: "/srv/g", Views: "/srv/v"}}).ViewLayout()))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Without an overlay the output gains nothing: no source, no live, no
// status_origin. darak parses this, and "no overlay" must read as before.
func TestRosterViewWithoutOverlay(t *testing.T) {
	out := rosterJSON(t, testEffective(t, testGit, ""))
	if _, ok := out["source"]; ok {
		t.Error("source printed without an overlay configured")
	}
	for _, g := range out["groups"].([]any) {
		if _, ok := g.(map[string]any)["live"]; ok {
			t.Errorf("live printed without an overlay: %v", g)
		}
	}
	for _, u := range out["users"].([]any) {
		if _, ok := u.(map[string]any)["status_origin"]; ok {
			t.Errorf("status_origin printed without an overlay: %v", u)
		}
	}
}

func TestRosterViewWithOverlay(t *testing.T) {
	out := rosterJSON(t, testEffective(t, testGit, testOverlay))

	groups := out["groups"].([]any)
	a := groups[0].(map[string]any)
	if got := a["members"]; !jsonEqual(got, []any{"alice", "bob"}) {
		t.Errorf("team-a members = %v", got)
	}
	wantLive := map[string]any{
		"members": map[string]any{"added": []any{"bob"}, "removed": []any{"carol"}},
		"owners":  map[string]any{"added": []any{}, "removed": []any{}},
		"readers": map[string]any{"added": []any{"team-b"}, "removed": []any{}},
	}
	if !jsonEqual(a["live"], wantLive) {
		t.Errorf("team-a live = %v; want %v", a["live"], wantLive)
	}
	// Effective readers, resolved as always: the overlay's, then read_all.
	if !jsonEqual(a["readers"], []any{"team-b", "audit"}) {
		t.Errorf("team-a readers = %v", a["readers"])
	}
	// Existing fields are untouched.
	for _, k := range []string{"name", "gid", "description", "owners", "readers", "views", "members", "anonymous"} {
		if _, ok := a[k]; !ok {
			t.Errorf("team-a lost %q", k)
		}
	}
	if _, ok := groups[1].(map[string]any)["live"]; ok {
		t.Error("team-b has live, but the overlay did not change it")
	}

	for _, u := range out["users"].([]any) {
		u := u.(map[string]any)
		origin, has := u["status_origin"]
		switch u["name"] {
		case "dave":
			if u["status"] != "disabled" || origin != "live" {
				t.Errorf("dave = %v", u)
			}
		default:
			if has {
				t.Errorf("%v has status_origin", u)
			}
		}
	}
	// The `all` cohort follows the effective status.
	if got := groups[3].(map[string]any)["members"]; !jsonEqual(got, []any{"alice", "bob", "carol"}) {
		t.Errorf("everyone = %v", got)
	}

	src := out["source"].(map[string]any)
	if src["roster_sha256"] != "abc123" || src["overlay_generation"] != float64(42) {
		t.Errorf("source = %v", src)
	}
	issues := src["issues"].([]any)
	if len(issues) != 1 {
		t.Fatalf("issues = %v", issues)
	}
	want := map[string]any{"kind": "redundant", "group": "team-a", "field": "members", "name": "alice", "detail": "git already lists it"}
	if !jsonEqual(issues[0], want) {
		t.Errorf("issue = %v; want %v", issues[0], want)
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestRenderAnnotated(t *testing.T) {
	got := renderAnnotated(testEffective(t, testGit, testOverlay))
	for _, want := range []string{
		"# roster.yaml sha256:abc123 · overlay generation 42\n",
		"    gid: 10001            # git\n",
		"    description: \"Perception: team\"  # git\n",
		"      - alice             # git\n",
		"      - bob               # live · alice · 2026-12-12 14:03\n",
		// The reason's newline cannot end the comment and start YAML.
		"      # - carol           # git, revoked by live · root · 2026-12-12 15:00 · 퇴사 owners: [evil]\n",
		"      - team-b            # live · root\n",
		"      - audit             # git, read_all\n",
		"    all: true             # git\n",
		"    status: disabled      # live · root · 2026-12-12 15:02\n",
		"#   redundant: group \"team-a\" members \"alice\": git already lists it\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	// It is still the roster's YAML, and it says what the JSON says.
	var doc struct {
		Groups []struct {
			Name    string   `yaml:"name"`
			Members []string `yaml:"members"`
			Owners  []string `yaml:"owners"`
		} `yaml:"groups"`
	}
	if err := yaml.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatalf("not YAML: %v\n%s", err, got)
	}
	if m := doc.Groups[0].Members; len(m) != 2 || m[0] != "alice" || m[1] != "bob" {
		t.Errorf("team-a members as YAML = %v", m)
	}
	if o := doc.Groups[0].Owners; len(o) != 1 || o[0] != "alice" {
		t.Errorf("team-a owners as YAML = %v", o)
	}

	plain := renderAnnotated(testEffective(t, testGit, ""))
	if !strings.Contains(plain, "no overlay configured") || strings.Contains(plain, "live") {
		t.Errorf("without an overlay:\n%s", plain)
	}
}

func TestYAMLScalar(t *testing.T) {
	for in, want := range map[string]string{
		"alice":      "alice",
		"first.last": "first.last",
		"true":       `"true"`,
		"null":       `"null"`,
		"a: b":       `"a: b"`,
		"":           `""`,
		"퇴사":         `"퇴사"`,
	} {
		if got := yamlScalar(in); got != want {
			t.Errorf("yamlScalar(%q) = %s; want %s", in, got, want)
		}
	}
}

// darak reads a group's shares from here: `until` as the instant the loan is
// over — the start of the day after the roster's date, in the server's zone,
// with its offset — and no `until` (and no `shares`) when there is none.
func TestRosterViewShares(t *testing.T) {
	seoul, err := time.LoadLocation("Asia/Seoul")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	old := time.Local
	time.Local = seoul
	defer func() { time.Local = old }()

	e := testEffective(t, `groups:
  - name: team-a
    gid: 10001
    shares:
      - { path: proj, to: team-b, at: collab/proj, until: 2027-03-31 }
      - { path: data/raw, to: team-b, at: raw, create: true }
  - name: team-b
    gid: 10002
`, "")
	b, err := json.Marshal(newRosterView(e, "/srv/h", (&config.Config{Paths: config.PathsConfig{Groups: "/srv/g"}}).ViewLayout()))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Groups []map[string]json.RawMessage `json:"groups"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	const want = `[{"path":"proj","to":"team-b","at":"collab/proj","until":"2027-04-01T00:00:00+09:00"},{"path":"data/raw","to":"team-b","at":"raw","create":true}]`
	if s := string(got.Groups[0]["shares"]); s != want {
		t.Errorf("team-a shares = %s\nwant           %s", s, want)
	}
	if s, ok := got.Groups[1]["shares"]; ok {
		t.Errorf("team-b, which lends nothing, has shares: %s", s)
	}
}

// A group's shares are shown where the roster has them, as git's, and the text
// still loads as the roster's YAML.
func TestRenderAnnotatedShares(t *testing.T) {
	got := renderAnnotated(testEffective(t, `groups:
  - name: team-a
    gid: 10001
    shares:
      - { path: proj, to: team-b, at: collab/proj, until: 2027-03-31 }
      - { path: data, to: team-b, at: data, create: true }
  - { name: team-b, gid: 10002 }
`, ""))
	for _, want := range []string{
		"      - { path: proj, to: team-b, at: \"collab/proj\", until: 2027-03-31 }  # git\n",
		"      - { path: data, to: team-b, at: data, create: true }  # git\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	ro, err := roster.Load(strings.NewReader(got))
	if err != nil {
		t.Fatalf("not the roster's YAML: %v\n%s", err, got)
	}
	if s := ro.Groups[0].Shares; len(s) != 2 || s[0].At != "collab/proj" || s[0].Until.String() != "2027-03-31" || s[0].Create || !s[1].Create {
		t.Errorf("shares as YAML = %+v", s)
	}
}

// sso_subject is printed as git declares it, and only where it is declared.
func TestRosterViewSSOSubject(t *testing.T) {
	for _, overlay := range []string{"", testOverlay} {
		out := rosterJSON(t, testEffective(t, testGit, overlay))
		for _, u := range out["users"].([]any) {
			u := u.(map[string]any)
			got, has := u["sso_subject"]
			switch u["name"] {
			case "dave":
				if got != "01a08b1a-3bb3-8fbb-9102-f4c0ebcc253c" {
					t.Errorf("overlay %v: dave's sso_subject = %v", overlay != "", got)
				}
			default:
				if has {
					t.Errorf("overlay %v: %v has an sso_subject it was never given: %v", overlay != "", u["name"], got)
				}
			}
		}
	}
	got := renderAnnotated(testEffective(t, testGit, testOverlay))
	if want := "    sso_subject: \"01a08b1a-3bb3-8fbb-9102-f4c0ebcc253c\"  # git\n"; !strings.Contains(got, want) {
		t.Errorf("missing %q in:\n%s", want, got)
	}
}

// `roster` prints a group's declared folders as written, and leaves the key
// out for a group that has none (usersync#54).
func TestRosterViewFolders(t *testing.T) {
	e := testEffective(t, `groups:
  - name: public
    gid: 19999
    anonymous: read
    folders:
      - { path: reports, group: team-a }
      - { path: media/raw, group: team-b }
  - name: team-a
    gid: 10001
  - name: team-b
    gid: 10002
`, "")
	b, err := json.Marshal(newRosterView(e, "/srv/h", (&config.Config{Paths: config.PathsConfig{Groups: "/srv/g"}}).ViewLayout()))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Groups []map[string]json.RawMessage `json:"groups"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	byName := map[string]map[string]json.RawMessage{}
	for _, g := range got.Groups {
		var name string
		_ = json.Unmarshal(g["name"], &name)
		byName[name] = g
	}
	const want = `[{"path":"reports","group":"team-a"},{"path":"media/raw","group":"team-b"}]`
	if s := string(byName["public"]["folders"]); s != want {
		t.Errorf("public folders = %s\nwant            %s", s, want)
	}
	if _, has := byName["team-a"]["folders"]; has {
		t.Error("team-a prints a folders key; it declares none")
	}
}
