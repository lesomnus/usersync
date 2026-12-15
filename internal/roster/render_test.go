package roster

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeMemberDir makes a member directory holding files (name → content). A
// name ending in "/" is made a subdirectory instead.
func writeMemberDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "rosters")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if strings.HasSuffix(name, "/") {
			if err := os.Mkdir(p, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func writeBase(t *testing.T, src string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "roster.base.yaml")
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseMemberFile(t *testing.T) {
	mf := ParseMemberFile("rosters/rl", []byte(
		"# team rl\n"+
			"aswin.nahrendra\n"+
			"\n"+
			"   donghu.kim  \t\n"+
			"  # 2026-12 협업으로 추가\n"+
			"kiyoung.song\r\n"+ // a CRLF line
			"alice"), // no final newline
	)
	if mf.Err != nil {
		t.Fatal(mf.Err)
	}
	if mf.Group != "rl" || mf.Path != "rosters/rl" {
		t.Errorf("group %q path %q", mf.Group, mf.Path)
	}
	// In the order written, not sorted.
	if want := []string{"aswin.nahrendra", "donghu.kim", "kiyoung.song", "alice"}; !slices.Equal(mf.Members, want) {
		t.Errorf("members = %v; want %v", mf.Members, want)
	}
	if want := []int{2, 4, 6, 7}; !slices.Equal(mf.Lines, want) {
		t.Errorf("lines = %v; want %v", mf.Lines, want)
	}

	empty := ParseMemberFile("rosters/x", []byte("# nobody yet\n\n"))
	if empty.Err != nil || len(empty.Members) != 0 {
		t.Errorf("a file of comments: %v, %v", empty.Members, empty.Err)
	}
}

func TestParseMemberFileErrors(t *testing.T) {
	mf := ParseMemberFile("rosters/rl", []byte("alice\nBob\nalice # lead\ncarol\nalice\n"))
	err := mf.Err
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{
		`rosters/rl:2: "Bob" is not a valid name`,
		`rosters/rl:3: "alice # lead" is not a valid name`, // no trailing comments
		`rosters/rl:5: "alice" is listed twice (first on line 1)`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
	// What did parse is still returned, so the rest can be checked in one run.
	if !slices.Equal(mf.Members, []string{"alice", "carol"}) {
		t.Errorf("members = %v", mf.Members)
	}
}

const renderBase = `groups:
  - { name: rl, gid: 10014, readers: [rl-reader] }
  - { name: rl-reader, gid: 10033 }
  - { name: everyone, gid: 10020, all: true }
  - { name: dev, gid: 10025, all: default }
  - name: team-a
    gid: 10001
    members: [alice]
  - name: team-b
    gid: 10002
    members: []
users:
  - { name: alice, uid: 3001 }
  - { name: bob, uid: 3002 }
  - { name: carol, uid: 3003, status: reserved }
`

// Every rule, each refused with the file (and line) it is about.
func TestRenderRefuses(t *testing.T) {
	for _, tt := range []struct {
		name  string
		base  string
		files map[string]string
		want  []string
	}{
		{
			name:  "a file named after no group",
			files: map[string]string{"rl": "alice\n", "team-z": "alice\n"},
			want:  []string{`rosters/team-z: no group "team-z" is declared in roster.base.yaml; only member files belong in`},
		},
		{
			name:  "a file with an extension",
			files: map[string]string{"rl.txt": "alice\n"},
			want:  []string{`rosters/rl.txt: no group "rl.txt" is declared`},
		},
		{
			name:  "a README",
			files: map[string]string{"README.md": "# members\n"},
			want:  []string{`rosters/README.md: no group "README.md" is declared`},
		},
		{
			name:  "a subdirectory",
			files: map[string]string{"rl": "alice\n", "rl-reader/": ""},
			want:  []string{`rosters/rl-reader: is a directory; only member files belong in`},
		},
		{
			name:  "an all: true group",
			files: map[string]string{"everyone": "alice\n"},
			want:  []string{`rosters/everyone: group "everyone" is an ` + "`all`" + ` group (all: true)`},
		},
		{
			name:  "an all: <profile> group, even empty",
			files: map[string]string{"dev": "# nobody\n"},
			want:  []string{`rosters/dev: group "dev" is an ` + "`all`" + ` group (all: default)`},
		},
		{
			name:  "members in the base too",
			files: map[string]string{"team-a": "bob\n"},
			want:  []string{`rosters/team-a: group "team-a" also has ` + "`members`" + ` in roster.base.yaml`},
		},
		{
			name:  "an empty members list in the base still counts",
			files: map[string]string{"team-b": "bob\n"},
			want:  []string{`rosters/team-b: group "team-b" also has ` + "`members`"},
		},
		{
			name:  "a name that is not a declared user",
			files: map[string]string{"rl": "alice\n\nmallory\n"},
			want:  []string{`rosters/rl:3: "mallory" is not a user declared in roster.base.yaml`},
		},
		{
			name:  "a name listed twice",
			files: map[string]string{"rl": "alice\nbob\nalice\n"},
			want:  []string{`rosters/rl:3: "alice" is listed twice (first on line 1)`},
		},
		{
			name:  "an invalid name",
			files: map[string]string{"rl": "alice\n-rf\n"},
			want:  []string{`rosters/rl:2: "-rf" is not a valid name`},
		},
		{
			name:  "every problem at once, in file order",
			files: map[string]string{"rl": "mallory\n", "nope": "alice\n", "everyone": "alice\n", "rl-reader": "x y\n"},
			want: []string{
				`rosters/everyone: group "everyone" is an`,
				`rosters/nope: no group "nope"`,
				`rosters/rl:1: "mallory" is not a user`,
				`rosters/rl-reader:1: "x y" is not a valid name`,
			},
		},
		{
			name: "a base that is itself rendered",
			base: renderedMark + " from roster.base.yaml and rosters/.\n" + renderBase,
			want: []string{"roster.base.yaml is a rendered roster"},
		},
		{
			name: "a base that does not load",
			base: "groups:\n  - { name: rl, gid: 10014, memebers: [alice] }\n",
			want: []string{"roster.base.yaml: decode roster:"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := tt.base
			if base == "" {
				base = renderBase
			}
			// Messages name the paths as given, so give them relative.
			t.Chdir(filepath.Dir(writeMemberDir(t, tt.files)))
			if err := os.WriteFile("roster.base.yaml", []byte(base), 0o644); err != nil {
				t.Fatal(err)
			}

			out, err := RenderDir("roster.base.yaml", "rosters")
			if err == nil {
				t.Fatalf("rendered:\n%s", out)
			}
			if out != nil {
				t.Error("output returned along with an error")
			}
			msg := err.Error()
			last := -1
			for _, want := range tt.want {
				i := strings.Index(msg, want)
				if i < 0 {
					t.Errorf("missing %q in:\n%s", want, msg)
					continue
				}
				if i < last {
					t.Errorf("%q is out of order in:\n%s", want, msg)
				}
				last = i
			}
		})
	}
}

func TestRenderMissingDirectory(t *testing.T) {
	base := writeBase(t, renderBase)
	_, err := RenderDir(base, filepath.Join(t.TempDir(), "rosterz"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("err = %v; want a missing directory, not a roster with every moved team emptied", err)
	}
}

func TestRenderRefusesSymlink(t *testing.T) {
	dir := writeMemberDir(t, map[string]string{"elsewhere": "alice\n"})
	if err := os.Symlink(filepath.Join(dir, "elsewhere"), filepath.Join(dir, "rl")); err != nil {
		t.Skip(err)
	}
	_, err := RenderDir(writeBase(t, renderBase), dir)
	if err == nil || !strings.Contains(err.Error(), "rl: not a regular file") {
		t.Errorf("err = %v", err)
	}
}

// What a base looks like in practice: comments above, beside and between
// groups, one-line `{ … }` groups padded into columns, block groups with nested
// lists, a group spread over lines, and members still in the base for groups
// not moved yet. Rendering inserts `members` and changes nothing else.
const preserveBase = `# roster.base.yaml — accounts, groups, permissions.
# Members of the moved groups are in rosters/<group>.

groups:
  - { name: rl,        gid: 10014, readers: [rl-reader] }   # members: rosters/rl
  - { name: rl-reader, gid: 10033, description: "읽기 전용" }  # members: rosters/rl-reader
  - { name: dev-resources, gid: 10025, all: default }       # all — no file
  - {name: tight, gid: 10040,}

  # Block style, with comments inside and after.
  - name: team-a
    gid: 10001
    description: Perception team   # trailing
    # a comment inside the entry
    owners: [alice]

  - name: team-b   # still in the base
    gid: 10002
    members: [bob]

  - { name: spread,
      gid: 10041 }
  - name: team-d
    gid: 10004
    shares:
      - { path: proj, to: team-b, at: collab/proj }
    # the last group's own comment

# Users. uid unique, never reused.
users:
  - { name: alice, uid: 3001 }
  - { name: bob,   uid: 3002 }
  - { name: carol, uid: 3003 }
`

var preserveFiles = map[string]string{
	"rl":        "carol\nalice\n",
	"rl-reader": "# read-only\nbob\n",
	"tight":     "alice\n",
	"team-a":    "carol\n\nbob\nalice\n",
	"spread":    "bob\n",
	"team-d":    "# nobody yet\n",
}

const preserveWant = renderedMark + ` from roster.base.yaml and rosters/. Do not edit it:
# change roster.base.yaml (accounts, groups, permissions) or rosters/<group> (that
# group's members, one per line), then render again.

# roster.base.yaml — accounts, groups, permissions.
# Members of the moved groups are in rosters/<group>.

groups:
  - { name: rl,        gid: 10014, readers: [rl-reader], members: [carol, alice] }   # members: rosters/rl
  - { name: rl-reader, gid: 10033, description: "읽기 전용", members: [bob] }  # members: rosters/rl-reader
  - { name: dev-resources, gid: 10025, all: default }       # all — no file
  - {name: tight, gid: 10040, members: [alice]}

  # Block style, with comments inside and after.
  - name: team-a
    gid: 10001
    description: Perception team   # trailing
    # a comment inside the entry
    owners: [alice]
    members:
      - carol
      - bob
      - alice

  - name: team-b   # still in the base
    gid: 10002
    members: [bob]

  - { name: spread,
      gid: 10041, members: [bob] }
  - name: team-d
    gid: 10004
    shares:
      - { path: proj, to: team-b, at: collab/proj }
    members: []
    # the last group's own comment

# Users. uid unique, never reused.
users:
  - { name: alice, uid: 3001 }
  - { name: bob,   uid: 3002 }
  - { name: carol, uid: 3003 }
`

func TestRenderPreservesTheBase(t *testing.T) {
	dir := writeMemberDir(t, preserveFiles)
	base := writeBase(t, preserveBase)
	t.Chdir(filepath.Dir(dir))

	out, err := RenderDir(base, "rosters")
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != preserveWant {
		added, removed := lineDelta(preserveWant, string(out))
		t.Errorf("render differs from the expected:\n+%s\n-%s\n\ngot:\n%s",
			strings.Join(added, "\n+"), strings.Join(removed, "\n-"), out)
	}

	// And it declares what the files say, in their order.
	ro, err := Load(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	members := map[string][]string{}
	for _, g := range ro.Groups {
		members[g.Name] = g.Members
	}
	for g, want := range map[string][]string{
		"rl": {"carol", "alice"}, "rl-reader": {"bob"}, "tight": {"alice"},
		"team-a": {"carol", "bob", "alice"}, "team-b": {"bob"}, "spread": {"bob"}, "team-d": {},
		"dev-resources": {},
	} {
		if !slices.Equal(members[g], want) && !(len(want) == 0 && len(members[g]) == 0) {
			t.Errorf("%s members = %v; want %v", g, members[g], want)
		}
	}
	if !IsRendered(out) || IsRendered([]byte(preserveBase)) {
		t.Error("IsRendered does not tell the two apart")
	}
}

// No member files: the base with a header, and nothing else.
func TestRenderWithoutMemberFiles(t *testing.T) {
	out, err := Render([]byte(preserveBase), "roster.base.yaml", nil, "rosters")
	if err != nil {
		t.Fatal(err)
	}
	header := renderedHeader("roster.base.yaml", "rosters", "\n")
	if string(out) != header+preserveBase {
		t.Errorf("got:\n%s", out)
	}
}

// Same input, same bytes: however the paths are spelt, whatever order the
// files come in, and on every run.
func TestRenderIsDeterministic(t *testing.T) {
	dir := writeMemberDir(t, preserveFiles)
	base := writeBase(t, preserveBase)
	t.Chdir(filepath.Dir(dir))

	first, err := RenderDir(base, "rosters")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"rosters/", "./rosters", dir, dir + "/"} {
		for range 5 {
			out, err := RenderDir(base, d)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out, first) {
				t.Fatalf("rendering with --members %q differs:\n%s", d, out)
			}
		}
	}

	files, err := ReadMemberDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(files)
	out, err := Render([]byte(preserveBase), base, files, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, first) {
		t.Errorf("the order the files are given in changed the output:\n%s", out)
	}
}

// CRLF in, CRLF out — including the inserted lines and the header.
func TestRenderKeepsCRLF(t *testing.T) {
	base := strings.ReplaceAll("groups:\n  - name: team-a\n    gid: 10001\nusers:\n  - { name: alice, uid: 3001 }\n", "\n", "\r\n")
	out, err := Render([]byte(base), "roster.base.yaml", []*MemberFile{{Group: "team-a", Path: "rosters/team-a", Members: []string{"alice"}, Lines: []int{1}}}, "rosters")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(out, []byte("\n")) != bytes.Count(out, []byte("\r\n")) {
		t.Errorf("mixed line endings:\n%q", out)
	}
	if !bytes.Contains(out, []byte("    gid: 10001\r\n    members:\r\n      - alice\r\nusers:")) {
		t.Errorf("got:\n%q", out)
	}
}

// A valid name YAML would read as something else is quoted.
func TestRenderQuotesNamesYAMLWouldMisread(t *testing.T) {
	base := "groups:\n  - { name: team-a, gid: 10001 }\n  - name: team-b\n    gid: 10002\nusers:\n" +
		"  - { name: \"null\", uid: 3001 }\n  - { name: \"yes\", uid: 3002 }\n  - { name: \"on\", uid: 3003 }\n"
	names := []string{"null", "yes", "on"}
	out, err := Render([]byte(base), "roster.base.yaml", []*MemberFile{
		{Group: "team-a", Path: "rosters/team-a", Members: names, Lines: []int{1, 2, 3}},
		{Group: "team-b", Path: "rosters/team-b", Members: names, Lines: []int{1, 2, 3}},
	}, "rosters")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte(`members: ["null", "yes", "on"]`)) || !bytes.Contains(out, []byte(`      - "null"`)) {
		t.Errorf("got:\n%s", out)
	}
	ro, err := Load(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range ro.Groups {
		if !slices.Equal(g.Members, names) {
			t.Errorf("%s members = %q", g.Name, g.Members)
		}
	}
}

// A base without a final newline still renders, and gains one.
func TestRenderBaseWithoutFinalNewline(t *testing.T) {
	base := "users:\n  - { name: alice, uid: 3001 }\ngroups:\n  - name: team-a\n    gid: 10001"
	out, err := Render([]byte(base), "b.yaml", []*MemberFile{{Group: "team-a", Path: "r/team-a", Members: []string{"alice"}, Lines: []int{1}}}, "r")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(out), "    gid: 10001\n    members:\n      - alice\n") {
		t.Errorf("got:\n%s", out)
	}
}

// The insertion is an edit to bytes, so Render reloads what it made and refuses
// it unless it is the base plus the member lists. These two layouts defeat the
// placement: a comment inside a `{ … }` spread over lines, and a folded scalar
// whose last line looks like a comment. Neither is written out wrong.
func TestRenderRefusesWhatItCannotPlace(t *testing.T) {
	for name, base := range map[string]string{
		"a comment inside { }":            "groups:\n  - { name: a,\n      gid: 10001   # c\n    }\nusers:\n  - { name: alice, uid: 3001 }\n",
		"a folded scalar ending in # ...": "groups:\n  - name: a\n    gid: 10001\n    description: >-\n      x\n      # y\nusers:\n  - { name: alice, uid: 3001 }\n",
	} {
		out, err := Render([]byte(base), "roster.base.yaml", []*MemberFile{{Group: "a", Path: "rosters/a", Members: []string{"alice"}, Lines: []int{1}}}, "rosters")
		if !errors.Is(err, ErrNotEditable) || !strings.Contains(err.Error(), `"a"`) || out != nil {
			t.Errorf("%s: err = %v\n%s", name, err, out)
		}
	}
}
