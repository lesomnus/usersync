package fsops

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
)

// folderFixture is a scratch <root>/teams with public's folder in it, and the
// folder public/reports declared as team-a's. The gids are not ones the test
// process can chown to, so the three ownership calls are recorded instead of
// made (chgrpLog); real ones are in mount_folder_test.go.
func folderFixture(t *testing.T) (ViewLayout, Folder) {
	t.Helper()
	root := t.TempDir()
	l := ViewLayout{Groups: filepath.Join(root, "teams")}
	mkdirs(t, root, "teams/public")
	return l, Folder{Owner: "public", OwnerGID: 19999, OwnerPerm: 0o2775, Path: "reports", Group: "team-a", GID: 10001}
}

// chgrpLog records, in order, every group change EnsureFolder asks for:
// "made <path>:<gid>" for a directory it made, "entry <path>:<gid>" for
// something handed over, "folder <path>:<gid>" for the folder itself.
func chgrpLog(t *testing.T) *[]string {
	t.Helper()
	var log []string
	oldMade, oldFolder, oldEntry := chownMade, chgrpFolder, chgrpEntry
	chownMade = func(f *os.File, gid uint32) error {
		log = append(log, fmt.Sprintf("made %s:%d", f.Name(), gid))
		return nil
	}
	chgrpFolder = func(f *os.File, gid uint32) error {
		log = append(log, fmt.Sprintf("folder %s:%d", f.Name(), gid))
		return nil
	}
	chgrpEntry = func(fd int, gid uint32) error {
		p, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
		if err != nil {
			return err
		}
		log = append(log, fmt.Sprintf("entry %s:%d", p, gid))
		return nil
	}
	t.Cleanup(func() { chownMade, chgrpFolder, chgrpEntry = oldMade, oldFolder, oldEntry })
	return &log
}

func ownGID(t *testing.T, p string) uint32 {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Gid
}

func TestReadFolders(t *testing.T) {
	l, f := folderFixture(t)
	dir := f.Dir(l.Groups)

	probe := func() FolderProbe { return OS{}.ReadFolders(l, []Folder{f})[f.Key()] }
	if p := probe(); p.Exists || p.Blocked != "" {
		t.Errorf("missing folder: %+v; want neither there nor blocked", p)
	}

	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o775|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if p, want := probe(), (FolderProbe{Exists: true, GID: ownGID(t, dir), Perm: 0o2775}); p != want {
		t.Errorf("existing folder: %+v; want %+v", p, want)
	}

	// A link in its place, or on the way, blocks it; so does a file.
	for what, make := range map[string]func(){
		"a link in its place": func() { os.Symlink(l.Groups, dir) },
		"a file in its place": func() { os.WriteFile(dir, nil, 0o644) },
	} {
		os.RemoveAll(dir)
		make()
		if p := probe(); p.Exists || p.Blocked == "" {
			t.Errorf("%s: %+v; want blocked", what, p)
		}
	}
	os.RemoveAll(dir)
	deep := Folder{Owner: "public", Path: "a/b", Group: "team-a", GID: 10001}
	mkdirs(t, l.Groups, "elsewhere/b")
	if err := os.Symlink(filepath.Join(l.Groups, "elsewhere"), filepath.Join(l.Groups, "public/a")); err != nil {
		t.Fatal(err)
	}
	if p := (OS{}).ReadFolders(l, []Folder{deep})[deep.Key()]; p.Exists || !strings.Contains(p.Blocked, "symbolic link") {
		t.Errorf("a link on the way: %+v; want blocked on the link", p)
	}

	// The declaring group's own folder not being there yet is not a block: it
	// is made earlier in the same run.
	gone := Folder{Owner: "nobody", Path: "x", Group: "team-a"}
	if p := (OS{}).ReadFolders(l, []Folder{gone})[gone.Key()]; p.Exists || p.Blocked != "" {
		t.Errorf("no group folder yet: %+v; want neither there nor blocked", p)
	}
}

// A missing folder is made: the directories on the way as the declaring
// group's own, the folder itself as the declared group's, all with the
// declaring group's folder mode. Nothing is handed over — it is empty.
func TestEnsureFolderMakes(t *testing.T) {
	l, f := folderFixture(t)
	f.Path = "media/reports"
	log := chgrpLog(t)

	if err := (OS{}).EnsureFolder(l, f); err != nil {
		t.Fatal(err)
	}
	media, reports := filepath.Join(l.Groups, "public/media"), filepath.Join(l.Groups, "public/media/reports")
	// The folder was made with the test's own gid and the chown was recorded,
	// not done, so EnsureFolder then sees a group that is not the declared one
	// and finishes the way it does for a folder it found: nothing inside to
	// hand over, then the folder.
	want := []string{"made " + media + ":19999", "made " + reports + ":10001", "folder " + reports + ":10001"}
	if !reflect.DeepEqual(*log, want) {
		t.Errorf("group changes %q; want %q", *log, want)
	}
	for _, d := range []string{media, reports} {
		if m := modeOf(t, d); m != 0o775|os.ModeSetgid {
			t.Errorf("%s mode = %v; want %v", d, m, 0o775|os.ModeSetgid)
		}
	}
}

// A folder that exists with another group is handed over: everything inside
// that has the folder's present group, links themselves and not what they
// point at, depth first, and the folder itself last. A directory on the way is
// not touched.
func TestEnsureFolderHandsOver(t *testing.T) {
	l, f := folderFixture(t)
	f.Path = "media/reports"
	root := filepath.Join(l.Groups, "public")
	mkdirs(t, root, "media/reports/2027/q1", "outside")
	reports := filepath.Join(root, "media/reports")
	for _, p := range []string{"a.mp4", "2027/b.mp4", "2027/q1/c.mp4"} {
		if err := os.WriteFile(filepath.Join(reports, p), []byte("x"), 0o664); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "outside/secret"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A link out of the folder: its target must not be reached.
	if err := os.Symlink(filepath.Join(root, "outside"), filepath.Join(reports, "way-out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "media"), 0o750); err != nil {
		t.Fatal(err)
	}
	log := chgrpLog(t)

	if err := (OS{}).EnsureFolder(l, f); err != nil {
		t.Fatal(err)
	}
	got := *log
	if n := len(got); n == 0 || got[n-1] != "folder "+reports+":10001" {
		t.Fatalf("the folder itself must change hands last; got %q", got)
	}
	inside := append([]string(nil), got[:len(got)-1]...)
	sort.Strings(inside)
	var want []string
	for _, p := range []string{"2027", "2027/b.mp4", "2027/q1", "2027/q1/c.mp4", "a.mp4", "way-out"} {
		want = append(want, "entry "+filepath.Join(reports, p)+":10001")
	}
	sort.Strings(want)
	if !reflect.DeepEqual(inside, want) {
		t.Errorf("handed over\n  %q\nwant\n  %q", inside, want)
	}
	// Depth first: what a directory holds before the directory.
	at := func(s string) int {
		for i, g := range got {
			if g == "entry "+filepath.Join(reports, s)+":10001" {
				return i
			}
		}
		return -1
	}
	if !(at("2027/q1/c.mp4") < at("2027/q1") && at("2027/q1") < at("2027") && at("2027/b.mp4") < at("2027")) {
		t.Errorf("not depth first: %q", got)
	}
	if m := modeOf(t, filepath.Join(root, "media")); m != 0o750 {
		t.Errorf("a directory on the way became %v; it is not ours to chmod", m)
	}
	if m := modeOf(t, reports); m != 0o775|os.ModeSetgid {
		t.Errorf("the folder's mode = %v; want %v", m, 0o775|os.ModeSetgid)
	}
}

// Only what has the folder's present group changes hands.
func TestHandOverLeavesOtherGroups(t *testing.T) {
	l, f := folderFixture(t)
	dir := f.Dir(l.Groups)
	mkdirs(t, l.Groups, "public/reports/sub")
	if err := os.WriteFile(filepath.Join(dir, "sub/x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	log := chgrpLog(t)
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(int(d.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	// From a gid nothing here has: nothing is handed over.
	if err := handOver(d, dir, st.Gid+1, f.GID, uint64(st.Dev)); err != nil {
		t.Fatal(err)
	}
	if len(*log) != 0 {
		t.Errorf("handed over %q from a group nothing there has", *log)
	}
	// From a device the folder is not on: nothing is entered or changed.
	if err := handOver(d, dir, st.Gid, f.GID, uint64(st.Dev)+1); err != nil {
		t.Fatal(err)
	}
	if len(*log) != 0 {
		t.Errorf("handed over %q across a filesystem boundary", *log)
	}
}

// A link, or a file, on the way or in the folder's place is refused, and
// nothing is made or changed where the link points.
func TestEnsureFolderRefuses(t *testing.T) {
	for _, tc := range []struct {
		what  string
		path  string
		setup func(pub, elsewhere string)
		want  string
	}{
		{"a link in its place", "reports", func(pub, e string) { os.Symlink(e, filepath.Join(pub, "reports")) }, "symbolic link"},
		{"a link on the way", "a/reports", func(pub, e string) { os.Symlink(e, filepath.Join(pub, "a")) }, "symbolic link"},
		{"a file on the way", "a/reports", func(pub, e string) { os.WriteFile(filepath.Join(pub, "a"), nil, 0o644) }, "not a directory"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			l, f := folderFixture(t)
			f.Path = tc.path
			mkdirs(t, l.Groups, "elsewhere/reports")
			elsewhere := filepath.Join(l.Groups, "elsewhere")
			tc.setup(filepath.Join(l.Groups, "public"), elsewhere)
			log := chgrpLog(t)
			err := (OS{}).EnsureFolder(l, f)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("EnsureFolder = %v; want a refusal mentioning %q", err, tc.want)
			}
			if len(*log) != 0 {
				t.Errorf("changed %q", *log)
			}
			if names, _ := os.ReadDir(filepath.Join(elsewhere, "reports")); len(names) != 0 {
				t.Errorf("something was made where the link points: %v", names)
			}
		})
	}

	// The declaring group has no folder: its own to make, not this action's.
	l, f := folderFixture(t)
	f.Owner = "nobody"
	if err := (OS{}).EnsureFolder(l, f); err == nil {
		t.Error("made a folder for a group that has none")
	}
}
