package fsops

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// A share is a read-write id-mapped mount; read-only id-mapped is a view, and a
// mount that is not id-mapped is somebody else's.
func TestIsShareMount(t *testing.T) {
	for opts, want := range map[string]bool{
		"rw,relatime,idmapped": true,
		"idmapped":             true,
		"ro,noatime,idmapped":  false,
		"rw,noatime":           false,
		"rw,idmap":             false,
	} {
		if got := isShareMount(opts); got != want {
			t.Errorf("isShareMount(%q) = %v; want %v", opts, got, want)
		}
	}
}

// Where a share can be: two or more components below the group root, in a group
// folder, outside the view namespace even when that sits under the root.
func TestShareKeyOf(t *testing.T) {
	l := ViewLayout{Groups: "/srv/teams", Views: "/srv/teams/.views"}
	for _, tc := range []struct {
		point string
		key   string
		ok    bool
	}{
		{"/srv/teams/b/collab/proj", "b/collab/proj", true},
		{"/srv/teams/b/p", "b/p", true},
		{"/srv/teams/b", "", false},
		{"/srv/teams", "", false},
		{"/srv/teams/.views/r/b", "", false},
		{"/srv/teams/.snapshots/x", "", false},
		{"/srv/homes/alice/x", "", false},
		{"/srv/teamsx/b/p", "", false},
	} {
		key, ok := shareKeyOf(l, tc.point)
		if key != tc.key || ok != tc.ok {
			t.Errorf("shareKeyOf(%q) = (%q,%v); want (%q,%v)", tc.point, key, ok, tc.key, tc.ok)
		}
	}
}

// What the owner→to mapping must show for a folder of each gid.
func TestPresentsAs(t *testing.T) {
	const owner, to = 10001, 10002
	for _, tc := range []struct {
		onDisk, seen uint32
		want         bool
	}{
		{owner, to, true},
		{owner, owner, false}, // unmapped: a bind without the idmap
		{to, 65534, true},     // the receiver's own gid is not a source
		{to, to, false},
		{500, 500, true},
		{500, to, false},
	} {
		if got := presentsAs(tc.onDisk, tc.seen, owner, to); got != tc.want {
			t.Errorf("presentsAs(%d,%d) = %v; want %v", tc.onDisk, tc.seen, got, tc.want)
		}
	}
}

// shareFixture lays out a group root and a mount table, and points readMounts
// at the table. Paths in mounts are relative to the root.
func shareFixture(t *testing.T, mounts map[string]string) (root string, l ViewLayout) {
	t.Helper()
	root = t.TempDir()
	l = ViewLayout{Groups: filepath.Join(root, "teams"), Views: filepath.Join(root, "views")}
	var table strings.Builder
	for point, opts := range mounts {
		table.WriteString("1 1 0:1 /x " + filepath.Join(root, point) + " " + opts + " shared:1 - tmpfs tmpfs rw\n")
	}
	p := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(p, []byte(table.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mountsFile
	mountsFile = p
	t.Cleanup(func() { mountsFile = old })
	return root, l
}

func mkdirs(t *testing.T, root string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// fakeRun records the commands run and succeeds, for the duration of a test.
func fakeRun(t *testing.T) *[]string {
	t.Helper()
	var log []string
	old := run
	run = func(name string, args ...string) (string, error) {
		log = append(log, name+" "+strings.Join(args, " "))
		return "", nil
	}
	t.Cleanup(func() { run = old })
	return &log
}

func share(path, at string) Share {
	return Share{Owner: "a", OwnerGID: 10001, Path: path, To: "b", ToGID: 10002, At: at}
}

// Every state one look can find a share in, and the share mounts that are not
// declared at all.
func TestReadShares(t *testing.T) {
	root, l := shareFixture(t, map[string]string{
		"teams/b/foreign":  "rw,noatime",           // not a share: somebody's dataset
		"teams/b/m":        "rw,relatime,idmapped", // a share, declared below
		"teams/c/old":      "rw,relatime,idmapped", // a share nobody declares
		"views/r/b":        "ro,relatime,idmapped", // a view, not a share
		"teams/b/collab/x": "ro,relatime,idmapped", // a view's shape: not a share
	})
	mkdirs(t, root, "teams/a/proj", "teams/a/src", "teams/b/full", "teams/b/m", "teams/b/foreign", "teams/b/empty", "views")
	if err := os.WriteFile(filepath.Join(root, "teams/b/full/x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "views"), filepath.Join(root, "teams/b/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "teams/c"), filepath.Join(root, "teams/a/lnk")); err != nil {
		t.Fatal(err)
	}

	want := []Share{
		share("proj", "collab/proj"), // mountable: the point and its parent do not exist yet
		share("proj", "empty"),       // mountable over an empty directory
		share("gone", "g"),           // nothing to lend
		share("src", "full"),         // would hide files
		share("src", "link/p"),       // a link on the way to the point
		share("lnk", "l"),            // the folder to lend is a link
		share("src", "foreign"),      // somebody else's mount
		share("src", "m"),            // a share is mounted, of another folder
	}
	got, err := OS{}.ReadShares(l, want)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key     string
		mounted bool
		blocked string
	}{
		{"b/collab/proj", false, ""},
		{"b/empty", false, ""},
		{"b/g", false, "does not exist"},
		{"b/full", false, "not empty"},
		{"b/link/p", false, "symbolic link"},
		{"b/l", false, "symbolic link"},
		{"b/foreign", false, "not a share"},
		{"b/m", true, ""},
		{"c/old", true, ""},
	} {
		p, ok := got[tc.key]
		switch {
		case !ok:
			t.Errorf("%s: not reported", tc.key)
		case p.Mounted != tc.mounted || p.Correct:
			t.Errorf("%s: %+v; want mounted=%v and not correct", tc.key, p, tc.mounted)
		case tc.blocked == "" && p.Blocked != "":
			t.Errorf("%s: blocked: %s", tc.key, p.Blocked)
		case !strings.Contains(p.Blocked, tc.blocked):
			t.Errorf("%s: blocked %q; want it to mention %q", tc.key, p.Blocked, tc.blocked)
		}
	}
	if len(got) != 9 {
		t.Errorf("reported %d; want 9 (views and dot-folders are not shares): %v", len(got), got)
	}
}

// The mount is exactly the reader view's, without `ro`: --rbind of the lent
// folder onto the point, with the same idmap. The directories on the way are
// made 2770, and a mount that does not come up as the share is taken down again
// — here, because the fake mount did nothing.
func TestMountShareCommands(t *testing.T) {
	root, l := shareFixture(t, nil)
	mkdirs(t, root, "teams/a/proj", "teams/b")
	log := fakeRun(t)
	old := chownSharePoint
	chownSharePoint = func(*os.File, uint32) error { return nil }
	defer func() { chownSharePoint = old }()

	s := share("proj", "collab/proj")
	err := OS{}.MountShare(l, s)
	if err == nil || !strings.Contains(err.Error(), "did not come up") {
		t.Fatalf("MountShare = %v; want the verification to fail", err)
	}
	spec, _ := idmapSpec(10001, 10002)
	point := filepath.Join(l.Groups, "b/collab/proj")
	want := []string{
		"mount --rbind -o X-mount.idmap=" + spec + " " + filepath.Join(l.Groups, "a/proj") + " " + point,
		"umount -l " + point,
	}
	if !reflect.DeepEqual(*log, want) {
		t.Errorf("commands:\n got %q\nwant %q", *log, want)
	}
	if strings.Contains(want[0], " ro,") || strings.Contains(want[0], "-o ro") {
		t.Error("a share was mounted read-only")
	}
	for _, d := range []string{"b/collab", "b/collab/proj"} {
		fi, err := os.Stat(filepath.Join(l.Groups, d))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&(os.ModePerm|os.ModeSetgid) != sharePointMode {
			t.Errorf("%s mode = %v; want %v", d, fi.Mode(), sharePointMode)
		}
	}

	// Run again: the directories are there (and empty), and are taken as they
	// are.
	*log = nil
	if err := (OS{}).MountShare(l, s); err == nil || len(*log) != 2 {
		t.Errorf("second run = %v, %q", err, *log)
	}
}

// Nothing is run for a share that cannot be mounted.
func TestMountShareBlockedRunsNothing(t *testing.T) {
	root, l := shareFixture(t, nil)
	mkdirs(t, root, "teams/a/proj", "teams/b/full")
	if err := os.WriteFile(filepath.Join(root, "teams/b/full/x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	log := fakeRun(t)
	for _, s := range []Share{share("proj", "full"), share("gone", "p")} {
		if err := (OS{}).MountShare(l, s); err == nil {
			t.Errorf("MountShare(%s) mounted a blocked share", s.Key())
		}
	}
	if len(*log) != 0 {
		t.Errorf("ran %q", *log)
	}
	if _, err := os.Stat(filepath.Join(root, "teams/b/p")); !os.IsNotExist(err) {
		t.Errorf("a mountpoint was made for a share with nothing to lend (%v)", err)
	}
}

// Only a share comes down, lazily, and its mountpoint stays.
func TestUnmountShare(t *testing.T) {
	root, l := shareFixture(t, map[string]string{
		"teams/b/p":       "rw,idmapped",
		"teams/b/dataset": "rw,noatime",
	})
	mkdirs(t, root, "teams/b/p", "teams/b/dataset")
	log := fakeRun(t)
	if err := (OS{}).UnmountShare(l, "b/p"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"umount -l " + filepath.Join(l.Groups, "b/p")}; !reflect.DeepEqual(*log, want) {
		t.Errorf("commands = %q; want %q", *log, want)
	}
	if _, err := os.Stat(filepath.Join(l.Groups, "b/p")); err != nil {
		t.Errorf("the mountpoint was removed: %v", err)
	}

	*log = nil
	if err := (OS{}).UnmountShare(l, "b/nothing"); err != nil {
		t.Errorf("nothing mounted: %v", err)
	}
	if err := (OS{}).UnmountShare(l, "b/dataset"); err == nil {
		t.Error("a mount that is not a share was taken down")
	}
	for _, key := range []string{"../x/y", "b", ".views/r/b"} {
		if err := (OS{}).UnmountShare(l, key); err == nil {
			t.Errorf("UnmountShare(%q) accepted a key that is not a share's place", key)
		}
	}
	if len(*log) != 0 {
		t.Errorf("ran %q", *log)
	}
}
