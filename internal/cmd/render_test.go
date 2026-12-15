package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lesomnus/usersync/internal/cmd/config"
	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/xli/xlitest"
)

// A roster shaped like the one this was written for: one-line `{ … }` groups
// padded into columns with comments beside them, block groups with nested
// lists, readers, read_all, `all` cohorts, an anonymous folder, a share,
// profiles, and every user status.
const realisticRoster = `# roster.yaml — desired users/groups.

profiles:
  intern: { home: false, quota: 0 }

groups:
  # Research teams.
  - { name: rl,        gid: 10014, readers: [rl-reader], owners: [aswin.n], members: [aswin.n, donghu.kim, kiyoung.song] }   # RL
  - { name: rl-reader, gid: 10033, description: "RL 읽기 전용", members: [jiho.park, intern.a] }
  - { name: vision,    gid: 10015, readers: [rl], members: [mina.lee, sora.choi, aswin.n] }

  - name: planning
    gid: 10016
    description: Planning team
    owners: [sora.choi]
    members: [sora.choi, tae.kim, intern.a, park]   # a disabled user is still listed
    shares:
      - { path: proj, to: vision, at: collab/proj, until: 2027-03-31 }

  # Central groups: their members stay in the base.
  - name: infra
    gid: 10017
    members: [admin.kim]
  - { name: audit,         gid: 10030, read_all: true, members: [admin.kim] }
  - { name: dev-resources, gid: 10025, all: default }
  - { name: everyone,      gid: 10026, all: true }
  - { name: public,        gid: 19999, anonymous: read, members: [mina.lee] }
  - { name: newteam,       gid: 10040 }

users:
  - { name: aswin.n,      uid: 3001, full_name: Aswin N }
  - { name: donghu.kim,   uid: 3002 }
  - { name: kiyoung.song, uid: 3003 }
  - { name: jiho.park,    uid: 3004 }
  - { name: mina.lee,     uid: 3005 }
  - { name: sora.choi,    uid: 3006 }
  - { name: tae.kim,      uid: 3007, quota: 1T }
  - { name: admin.kim,    uid: 3008 }
  - { name: intern.a,     uid: 3009, profile: intern }
  - { name: park,         uid: 3010, status: disabled }
  - { name: oldhand,      uid: 3011, status: reserved }
`

// The groups the split moves into member files: team-owned ones, and an empty
// team whose file lists nobody yet.
var movedGroups = []string{"rl", "rl-reader", "vision", "planning", "public", "newteam"}

var (
	reFlowMembers  = regexp.MustCompile(`, members: \[[^\]]*\]`)
	reBlockMembers = regexp.MustCompile(`^\s+members: \[[^\]]*\].*$`)
	reBlockName    = regexp.MustCompile(`^\s+- name: (\S+)`)
)

// splitRoster does to src what the migration does by hand: each moved group's
// members go to a file of their own, written as people write them (a heading
// comment, a blank line, stray whitespace), and leave the base.
func splitRoster(t *testing.T, src string, move []string) (base string, files map[string]string) {
	t.Helper()
	ro, err := roster.Load(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	files = map[string]string{}
	for _, g := range ro.Groups {
		if !slices.Contains(move, g.Name) {
			continue
		}
		var b strings.Builder
		b.WriteString("# " + g.Name + " — kept by the team\n\n")
		for i, m := range g.Members {
			if i == 1 {
				b.WriteString("\n  " + m + "  \n")
				continue
			}
			b.WriteString(m + "\n")
		}
		files[g.Name] = b.String()
	}

	var out []string
	block := ""
	for _, line := range strings.Split(src, "\n") {
		if m := reBlockName.FindStringSubmatch(line); m != nil {
			block = m[1]
		}
		moved := false
		for _, g := range move {
			if strings.Contains(line, "{ name: "+g+",") {
				moved = true
			}
		}
		if moved {
			line = reFlowMembers.ReplaceAllString(line, "")
		}
		if slices.Contains(move, block) && reBlockMembers.MatchString(line) {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n"), files
}

func renderConfig(t *testing.T) *config.Config {
	t.Helper()
	c := &config.Config{Paths: config.PathsConfig{Views: "/srv/v"}}
	if err := c.Evaluate(); err != nil {
		t.Fatal(err)
	}
	return c
}

func writeSplit(t *testing.T, base string, files map[string]string) (basePath, dir string) {
	t.Helper()
	root := t.TempDir()
	basePath, dir = filepath.Join(root, "roster.base.yaml"), filepath.Join(root, "rosters")
	if err := os.WriteFile(basePath, []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return basePath, dir
}

// The regression the split must pass: move teams' members into files, render,
// and what `usersync roster` prints is what it printed for the original — the
// same groups in the same order, the same members in the same order, the same
// users. Only how `members` is written may differ.
func TestRenderRoundTripsARealisticRoster(t *testing.T) {
	base, files := splitRoster(t, realisticRoster, movedGroups)

	// The split is real: the base declares none of the moved members, and is
	// a roster in its own right.
	bro, err := roster.Load(strings.NewReader(base))
	if err != nil {
		t.Fatalf("the base does not load: %v\n%s", err, base)
	}
	for _, g := range bro.Groups {
		if slices.Contains(movedGroups, g.Name) && len(g.Members) > 0 {
			t.Fatalf("the split left %s's members in the base:\n%s", g.Name, base)
		}
	}
	if len(files) != len(movedGroups) {
		t.Fatalf("files for %d groups, want %d", len(files), len(movedGroups))
	}

	basePath, dir := writeSplit(t, base, files)
	out, _, err := renderRoster(renderConfig(t), basePath, dir)
	if err != nil {
		t.Fatal(err)
	}

	view := func(src string) []byte {
		b, err := json.Marshal(rosterJSON(t, testEffective(t, src, "")))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if want, got := view(realisticRoster), view(string(out)); !bytes.Equal(want, got) {
		t.Errorf("`usersync roster` differs after the split\nwant %s\ngot  %s", want, got)
	}
	// And the decoded rosters are equal too, past what the JSON shows.
	want, _ := roster.Load(strings.NewReader(realisticRoster))
	got, _ := roster.Load(bytes.NewReader(out))
	for i := range want.Groups {
		if len(want.Groups[i].Members) == 0 {
			want.Groups[i].Members, got.Groups[i].Members = nil, nil
		}
	}
	if !jsonEqual(want, got) {
		t.Errorf("the rendered roster declares something else:\nwant %+v\ngot  %+v", want, got)
	}

	// Only the notation of `members` differs from the original: what was
	// removed is a members line (or a line that came back with `members: []`,
	// the empty team), and what was added is the header, a members line, or a
	// member in a block list. The one-line groups come back exactly as they
	// were written.
	reListed := regexp.MustCompile(`^\s+- [a-z0-9_.-]+$`)
	es := editScript(splitLines([]byte(realisticRoster)), splitLines(out))
	cameBack := map[string]bool{}
	for _, e := range es {
		if e.op == '+' {
			cameBack[reFlowMembers.ReplaceAllString(e.text, "")] = true
		}
	}
	for _, e := range es {
		switch {
		case e.op == '-' && !strings.Contains(e.text, "members: [") && !cameBack[e.text]:
			t.Errorf("removed a line that is not a members line: %q", e.text)
		case e.op == '+' && !(strings.HasPrefix(e.text, "# ") || e.text == "" || strings.Contains(e.text, "members:") || reListed.MatchString(e.text)):
			t.Errorf("added a line that is not members: %q", e.text)
		}
	}
	for _, line := range strings.Split(realisticRoster, "\n") {
		if strings.Contains(line, "{ name: rl,") && !strings.Contains(string(out), line+"\n") {
			t.Errorf("the one-line group did not come back as written: %q\n%s", line, out)
		}
	}
}

// renderCLI runs `usersync render` the way a CI job does.
func renderCLI(t *testing.T, cfg string, args ...string) xlitest.Result {
	t.Helper()
	return xlitest.Run(t, NewCmdRoot(), append([]string{"--config", cfg, "render"}, args...)...)
}

func TestRenderCommand(t *testing.T) {
	base, files := splitRoster(t, realisticRoster, movedGroups)
	basePath, dir := writeSplit(t, base, files)
	root := filepath.Dir(basePath)
	cfg := filepath.Join(root, "usersync.yaml")
	if err := os.WriteFile(cfg, []byte("paths: { home: /srv/h, groups: /srv/g, views: /srv/v }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	flags := []string{"--base", basePath, "--members", dir}

	r := renderCLI(t, cfg, flags...)
	if r.Err != nil {
		t.Fatalf("render: %v\n%s", r.Err, r.Stderr)
	}
	if !roster.IsRendered([]byte(r.Stdout)) {
		t.Fatalf("no header:\n%s", r.Stdout)
	}
	rendered := filepath.Join(root, "roster.yaml")
	if err := os.WriteFile(rendered, []byte(r.Stdout), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("check, equal", func(t *testing.T) {
		r := renderCLI(t, cfg, append(flags, "--check", rendered)...)
		if r.Err != nil || r.Stdout != "" {
			t.Errorf("err = %v, stdout = %q", r.Err, r.Stdout)
		}
	})

	t.Run("check, different", func(t *testing.T) {
		stale := filepath.Join(root, "stale.yaml")
		// A hand edit to the generated file: a member nobody's file lists.
		edited := strings.Replace(r.Stdout, "members: [aswin.n, donghu.kim, kiyoung.song]", "members: [aswin.n, donghu.kim, kiyoung.song, tae.kim]", 1)
		if edited == r.Stdout {
			t.Fatal("the fixture did not change")
		}
		if err := os.WriteFile(stale, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
		c := renderCLI(t, cfg, append(flags, "--check", stale)...)
		if c.Err == nil || !strings.Contains(c.Err.Error(), "is not the render of") {
			t.Fatalf("err = %v", c.Err)
		}
		for _, want := range []string{
			"--- " + stale + "\n",
			"\n-  - { name: rl,        gid: 10014, readers: [rl-reader], owners: [aswin.n], members: [aswin.n, donghu.kim, kiyoung.song, tae.kim] }   # RL\n",
			"\n+  - { name: rl,        gid: 10014, readers: [rl-reader], owners: [aswin.n], members: [aswin.n, donghu.kim, kiyoung.song] }   # RL\n",
		} {
			if !strings.Contains(c.Stdout, want) {
				t.Errorf("diff is missing %q:\n%s", want, c.Stdout)
			}
		}
	})

	t.Run("check, a rule fails", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(dir, "vision"), []byte("mina.lee\nmallory\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.WriteFile(filepath.Join(dir, "vision"), []byte(files["vision"]), 0o644)
		c := renderCLI(t, cfg, append(flags, "--check", rendered)...)
		if c.Err == nil || !strings.Contains(c.Err.Error(), `rosters/vision:2: "mallory" is not a user declared in`) || c.Stdout != "" {
			t.Errorf("err = %v, stdout = %q", c.Err, c.Stdout)
		}
		// And without --check, nothing is printed at all.
		p := renderCLI(t, cfg, flags...)
		if p.Err == nil || p.Stdout != "" {
			t.Errorf("err = %v, stdout = %q", p.Err, p.Stdout)
		}
	})

	t.Run("the result fails validation under the config", func(t *testing.T) {
		// Readers need paths.views; this config has none. The base and the
		// member files are fine; the roster they make is not, here.
		noViews := filepath.Join(root, "no-views.yaml")
		if err := os.WriteFile(noViews, []byte("paths: { home: /srv/h, groups: /srv/g }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		c := renderCLI(t, noViews, flags...)
		if c.Err == nil || !strings.Contains(c.Err.Error(), "the rendered roster is invalid") || c.Stdout != "" {
			t.Errorf("err = %v, stdout = %q", c.Err, c.Stdout)
		}
	})
}

func TestUnifiedDiff(t *testing.T) {
	a := []byte("a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n")
	b := []byte("a\nB\nc\nd\ne\nf\ng\nh\nI\nj\nk\n")
	got := unifiedDiff("x", "y", a, b, 1, 100)
	want := "--- x\n+++ y\n" +
		"@@ -1,3 +1,3 @@\n a\n-b\n+B\n c\n" +
		"@@ -8,3 +8,4 @@\n h\n-i\n+I\n j\n+k\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	// Changes close together share a hunk.
	if got := unifiedDiff("x", "y", a, b, 4, 100); strings.Count(got, "@@ -") != 1 {
		t.Errorf("with more context the hunks should merge:\n%s", got)
	}
	// Long diffs are cut short, and say so.
	if got := unifiedDiff("x", "y", a, b, 1, 3); !strings.Contains(got, "... 3 more changed lines not shown") {
		t.Errorf("not cut short:\n%s", got)
	}
	if got := unifiedDiff("x", "y", []byte("a\n"), []byte("a"), 3, 100); !strings.Contains(got, "final newline") {
		t.Errorf("a newline-only difference:\n%s", got)
	}
}
