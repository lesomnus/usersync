package roster

import (
	"strings"
	"testing"
)

func TestFolderValidation(t *testing.T) {
	base := func(pub Group) *Roster {
		pub.Name, pub.GID = "public", 7004
		return &Roster{Groups: []Group{
			pub,
			{Name: "team-a", GID: 7001},
			{Name: "team-b", GID: 7002},
		}}
	}
	open := func(folders ...Folder) *Roster { return base(Group{Anonymous: AnonRead, Folders: folders}) }
	for _, tc := range []struct {
		what   string
		ro     *Roster
		reject string // substring of the error; "" means accepted
	}{
		{"ok", open(Folder{Path: "reports", Group: "team-a"}), ""},
		{"deeper", open(Folder{Path: "a/b/c", Group: "team-a"}), ""},
		{"siblings, two groups", open(Folder{Path: "x/a", Group: "team-a"}, Folder{Path: "x/b", Group: "team-b"}), ""},
		{"a prefix that is not a parent does not nest", open(Folder{Path: "rep", Group: "team-a"}, Folder{Path: "reports", Group: "team-b"}), ""},
		{"taking it back names the group itself", open(Folder{Path: "reports", Group: "public"}), ""},
		{"empty path", open(Folder{Path: "", Group: "team-a"}), "path is empty"},
		{"absolute", open(Folder{Path: "/etc", Group: "team-a"}), "absolute"},
		{"dotdot", open(Folder{Path: "../team-a", Group: "team-a"}), "clean"},
		{"trailing slash", open(Folder{Path: "reports/", Group: "team-a"}), "clean"},
		{"trash", open(Folder{Path: ".trash", Group: "team-a"}), ".trash"},
		{"no group", open(Folder{Path: "reports"}), "no `group`"},
		{"undeclared group", open(Folder{Path: "reports", Group: "nobody"}), "not a group in this roster"},
		{"the same folder twice", open(Folder{Path: "reports", Group: "team-a"}, Folder{Path: "reports", Group: "team-b"}), "nest"},
		{"one inside the other", open(Folder{Path: "reports", Group: "team-a"}, Folder{Path: "reports/2027", Group: "team-b"}), "nest"},
		{"a private group", base(Group{Folders: []Folder{{Path: "reports", Group: "team-a"}}}), "not anonymous"},
		{"a world-writable group", base(Group{Anonymous: AnonWrite, Folders: []Folder{{Path: "reports", Group: "team-a"}}}), "anonymous: write"},
		{"inside a folder it lends", base(Group{Anonymous: AnonRead,
			Folders: []Folder{{Path: "lent/reports", Group: "team-a"}},
			Shares:  []Share{{Path: "lent", To: "team-b", At: "from-public"}}}), "lends"},
		{"holding a folder it lends", base(Group{Anonymous: AnonRead,
			Folders: []Folder{{Path: "reports", Group: "team-a"}},
			Shares:  []Share{{Path: "reports/raw", To: "team-b", At: "from-public"}}}), "lends"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			_, err := tc.ro.Validate(testClassifier(), PolicyError)
			switch {
			case tc.reject == "" && err != nil:
				t.Errorf("refused: %v", err)
			case tc.reject != "" && err == nil:
				t.Errorf("accepted; want a refusal mentioning %q", tc.reject)
			case tc.reject != "" && !strings.Contains(err.Error(), tc.reject):
				t.Errorf("refused with %q; want it to mention %q", err, tc.reject)
			}
		})
	}
}

// A folder is read from the roster as written, and reaches Folders() with the
// group that declares it.
func TestFoldersLoad(t *testing.T) {
	ro, err := Load(strings.NewReader(`groups:
  - name: public
    gid: 19999
    anonymous: read
    folders:
      - { path: reports, group: team-a }
      - path: media/raw
        group: team-b
  - { name: team-a, gid: 10001 }
  - { name: team-b, gid: 10002 }
`))
	if err != nil {
		t.Fatal(err)
	}
	got := ro.Folders()
	want := []OwnedFolder{
		{Owner: "public", Folder: Folder{Path: "reports", Group: "team-a"}},
		{Owner: "public", Folder: Folder{Path: "media/raw", Group: "team-b"}},
	}
	if len(got) != len(want) {
		t.Fatalf("Folders() = %+v; want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Folders()[%d] = %+v; want %+v", i, got[i], want[i])
		}
	}
}

// Folders are git-only: the overlay has no `folders` key, and its strict
// decoder refuses the file rather than ignoring it.
func TestOverlayRefusesFolders(t *testing.T) {
	for _, src := range []string{
		`{"generation":1,"groups":[{"name":"public","folders":[{"path":"p","group":"team-a"}]}]}`,
		`{"generation":1,"folders":[{"path":"p","group":"team-a"}]}`,
	} {
		if _, err := LoadOverlay(strings.NewReader(src)); err == nil {
			t.Errorf("an overlay with folders was read: %s", src)
		}
	}
}
