//go:build mount

package fsops

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Real hand-overs, as root, under a scratch directory: the group changes are
// made, not recorded. They need no mount; they are here because this is the
// file set CI runs as root (-test.run TestMount, see mount_test.go).

const (
	folderOwnerGID = 48021 // "public"
	folderGID      = 48022 // "team-a"
	folderOtherGID = 48023 // somebody's own group
	folderUID      = 48120 // a person who made things in the folder
)

type entry struct {
	gid  uint32
	mode os.FileMode
}

func lstatEntry(t *testing.T, p string) entry {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return entry{fi.Sys().(*syscall.Stat_t).Gid, fi.Mode() & (os.ModePerm | os.ModeSetgid | os.ModeSetuid)}
}

// folderScratch makes <root>/teams/public as an anonymous-read team folder
// holding reports/, written by a person as public's folder is: everything in
// it public's by setgid, with one file and one directory of another group,
// a link out of the tree, and a file outside it.
func folderScratch(t *testing.T) (ViewLayout, Folder, string) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	root := t.TempDir()
	l := ViewLayout{Groups: filepath.Join(root, "teams")}
	pub := filepath.Join(l.Groups, "public")
	dir := func(p string, gid int, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(p, folderUID, gid); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
	file := func(p string, gid int, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(p, folderUID, gid); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
	sg := os.ModeSetgid
	dir(pub, folderOwnerGID, 0o775|sg)
	if err := os.Chown(pub, 0, folderOwnerGID); err != nil {
		t.Fatal(err)
	}
	dir(filepath.Join(pub, "reports"), folderOwnerGID, 0o775|sg)
	dir(filepath.Join(pub, "reports/2027"), folderOwnerGID, 0o775|sg)
	dir(filepath.Join(pub, "reports/2027/q1"), folderOwnerGID, 0o770|sg)
	dir(filepath.Join(pub, "reports/private"), folderOtherGID, 0o700)
	file(filepath.Join(pub, "reports/a.mp4"), folderOwnerGID, 0o664)
	file(filepath.Join(pub, "reports/2027/b.mp4"), folderOwnerGID, 0o640)
	file(filepath.Join(pub, "reports/2027/q1/c.mp4"), folderOwnerGID, 0o664)
	file(filepath.Join(pub, "reports/own.txt"), folderOtherGID, 0o644)
	file(filepath.Join(pub, "reports/private/in.txt"), folderOwnerGID, 0o600)
	dir(filepath.Join(pub, "outside"), folderOwnerGID, 0o775|sg)
	file(filepath.Join(pub, "outside/kept.txt"), folderOwnerGID, 0o664)
	if err := os.Symlink(filepath.Join(pub, "outside"), filepath.Join(pub, "reports/way-out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(filepath.Join(pub, "reports/way-out"), folderUID, folderOwnerGID); err != nil {
		t.Fatal(err)
	}
	return l, Folder{Owner: "public", OwnerGID: folderOwnerGID, OwnerPerm: 0o2775, Path: "reports", Group: "team-a", GID: folderGID}, pub
}

// The folder and what it holds of the old group become the new group's; modes
// and setgid stay; another group's things stay; a link's own group changes and
// its target does not; and doing it again changes nothing.
func TestMountFolderHandOver(t *testing.T) {
	l, f, pub := folderScratch(t)
	sg := os.ModeSetgid
	if err := (OS{}).EnsureFolder(l, f); err != nil {
		t.Fatal(err)
	}
	want := map[string]entry{
		"reports":                {folderGID, 0o775 | sg},
		"reports/2027":           {folderGID, 0o775 | sg},
		"reports/2027/q1":        {folderGID, 0o770 | sg},
		"reports/a.mp4":          {folderGID, 0o664},
		"reports/2027/b.mp4":     {folderGID, 0o640},
		"reports/2027/q1/c.mp4":  {folderGID, 0o664},
		"reports/private":        {folderOtherGID, 0o700},
		"reports/own.txt":        {folderOtherGID, 0o644},
		"reports/private/in.txt": {folderGID, 0o600},
		"outside":                {folderOwnerGID, 0o775 | sg},
		"outside/kept.txt":       {folderOwnerGID, 0o664},
		"":                       {folderOwnerGID, 0o775 | sg},
	}
	check := func(when string) {
		t.Helper()
		for p, w := range want {
			if got := lstatEntry(t, filepath.Join(pub, p)); got != w {
				t.Errorf("%s: %q is gid=%d mode=%v; want gid=%d mode=%v", when, p, got.gid, got.mode, w.gid, w.mode)
			}
		}
		if got := lstatEntry(t, filepath.Join(pub, "reports/way-out")).gid; got != folderGID {
			t.Errorf("%s: the link itself is gid=%d; want %d", when, got, folderGID)
		}
		fi, err := os.Lstat(filepath.Join(pub, "reports"))
		if err != nil {
			t.Fatal(err)
		}
		if uid := fi.Sys().(*syscall.Stat_t).Uid; uid != folderUID {
			t.Errorf("%s: the folder's owner user became %d; it is kept", when, uid)
		}
	}
	check("after the hand-over")

	if p := (OS{}).ReadFolders(l, []Folder{f})[f.Key()]; !p.Exists || p.GID != folderGID || p.Perm != 0o2775 {
		t.Errorf("probe after: %+v", p)
	}
	if err := (OS{}).EnsureFolder(l, f); err != nil {
		t.Fatal(err)
	}
	check("after a second run")
}

// Naming the declaring group takes the folder back by the same rule: what is
// the folder's present group's returns, the rest stays.
func TestMountFolderTakenBack(t *testing.T) {
	l, f, pub := folderScratch(t)
	if err := (OS{}).EnsureFolder(l, f); err != nil {
		t.Fatal(err)
	}
	back := f
	back.Group, back.GID = "public", folderOwnerGID
	if err := (OS{}).EnsureFolder(l, back); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"reports", "reports/2027", "reports/2027/q1/c.mp4", "reports/private/in.txt"} {
		if got := lstatEntry(t, filepath.Join(pub, p)).gid; got != folderOwnerGID {
			t.Errorf("%q is gid=%d; want it back with %d", p, got, folderOwnerGID)
		}
	}
	for _, p := range []string{"reports/private", "reports/own.txt"} {
		if got := lstatEntry(t, filepath.Join(pub, p)).gid; got != folderOtherGID {
			t.Errorf("%q is gid=%d; another group's is left", p, got)
		}
	}
}

// A folder that is missing is made root:<group> with the declaring group's
// mode, and the directories on the way as the declaring group's.
func TestMountFolderMade(t *testing.T) {
	l, f, pub := folderScratch(t)
	f.Path = "new/deep/reports"
	if err := (OS{}).EnsureFolder(l, f); err != nil {
		t.Fatal(err)
	}
	sg := os.ModeSetgid
	for p, w := range map[string]entry{
		"new":              {folderOwnerGID, 0o775 | sg},
		"new/deep":         {folderOwnerGID, 0o775 | sg},
		"new/deep/reports": {folderGID, 0o775 | sg},
	} {
		if got := lstatEntry(t, filepath.Join(pub, p)); got != w {
			t.Errorf("%q is gid=%d mode=%v; want gid=%d mode=%v", p, got.gid, got.mode, w.gid, w.mode)
		}
	}
}

// A mode that drifted is put back without a walk, and a run that died before
// the folder's own group changed is finished by the next.
func TestMountFolderModeAndResume(t *testing.T) {
	l, f, pub := folderScratch(t)
	reports := filepath.Join(pub, "reports")

	// As a run that died half way leaves it: some of the inside handed over,
	// the folder not.
	if err := os.Chown(filepath.Join(reports, "a.mp4"), -1, folderGID); err != nil {
		t.Fatal(err)
	}
	if err := (OS{}).EnsureFolder(l, f); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"reports", "reports/a.mp4", "reports/2027/b.mp4"} {
		if got := lstatEntry(t, filepath.Join(pub, p)).gid; got != folderGID {
			t.Errorf("%q is gid=%d; want %d", p, got, folderGID)
		}
	}

	if err := os.Chmod(reports, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (OS{}).EnsureFolder(l, f); err != nil {
		t.Fatal(err)
	}
	if got := lstatEntry(t, reports); got != (entry{folderGID, 0o775 | os.ModeSetgid}) {
		t.Errorf("after a mode drift: gid=%d mode=%v", got.gid, got.mode)
	}
}
