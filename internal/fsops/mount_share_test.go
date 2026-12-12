//go:build mount

package fsops

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Real shares: read-write id-mapped binds of a subfolder, under a scratch
// directory, as root. Run as mount_test.go says; CI's `mount` job runs these
// with the views (-test.run TestMount).

const (
	shareOwnerGID = 48011
	shareToGID    = 48012
	shareOtherGID = 48013
	shareUser     = 48100 // a member of the receiving group only
)

// shareScratch makes <root>/teams/{a,b} as team folders (2770 root:<gid>) and
// a/proj holding one file of a's, and returns the layout and the share of
// a/proj to b at collab/proj. Every share mount under the root is taken down at
// the end.
func shareScratch(t *testing.T) (ViewLayout, Share) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	root := t.TempDir()
	// t.TempDir is 0700, and so is the directory it is made in; the member
	// below has to get as far as the team folders, as on a real server.
	for _, d := range []string{filepath.Dir(root), root} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	l := ViewLayout{Groups: filepath.Join(root, "teams"), Views: filepath.Join(root, "views")}
	if err := os.Mkdir(l.Groups, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range []struct {
		path string
		gid  int
	}{
		{filepath.Join(l.Groups, "a"), shareOwnerGID},
		{filepath.Join(l.Groups, "b"), shareToGID},
		{filepath.Join(l.Groups, "a", "proj"), shareOwnerGID},
	} {
		if err := os.MkdirAll(d.path, 0o2770); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(d.path, 0, d.gid); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d.path, 0o2770|os.ModeSetgid); err != nil {
			t.Fatal(err)
		}
	}
	f := filepath.Join(l.Groups, "a", "proj", "data.txt")
	if err := os.WriteFile(f, []byte("x"), 0o660); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(f, 0, shareOwnerGID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = OS{}.EnsureReaderViews(l, "b", shareToGID, nil)
		got, _ := OS{}.ReadShares(l, nil)
		for key, p := range got {
			if p.Mounted {
				_ = OS{}.UnmountShare(l, key)
			}
		}
	})
	return l, Share{Owner: "a", OwnerGID: shareOwnerGID, Path: "proj", To: "b", ToGID: shareToGID, At: "collab/proj"}
}

func probe(t *testing.T, l ViewLayout, s Share) ShareProbe {
	t.Helper()
	got, err := OS{}.ReadShares(l, []Share{s})
	if err != nil {
		t.Fatal(err)
	}
	return got[s.Key()]
}

// mountsAt counts the mounts on exactly point.
func mountsAt(t *testing.T, point string) int {
	t.Helper()
	ms, err := readMounts()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range ms {
		if filepath.Clean(m.point) == filepath.Clean(point) {
			n++
		}
	}
	return n
}

// writeAs creates path as uid shareUser with the given supplementary groups, in
// a child process so this one keeps root.
func writeAs(path string, groups ...uint32) error {
	cmd := exec.Command("/bin/sh", "-c", `echo y > "$1"`, "sh", path)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: shareUser, Gid: shareUser, Groups: groups}}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func TestMountShareLifecycle(t *testing.T) {
	l, s := shareScratch(t)
	fs := OS{}
	point, src := s.Point(l.Groups), s.Source(l.Groups)

	if p := probe(t, l, s); p.Mounted || p.Blocked != "" {
		t.Fatalf("before: %+v; want mountable", p)
	}

	// 1. Lend.
	if err := fs.MountShare(l, s); err != nil {
		t.Fatalf("mount: %v", err)
	}
	if p := probe(t, l, s); !p.Mounted || !p.Correct {
		t.Fatalf("after mounting: %+v", p)
	}
	if isReadOnlyPath(point) {
		t.Error("the share is read-only")
	}
	if g := gidOf(t, point); g != shareToGID {
		t.Errorf("%s presents gid %d; want the receiver's %d", point, g, shareToGID)
	}
	if g := gidOf(t, filepath.Join(point, "data.txt")); g != shareToGID {
		t.Errorf("a file in the share presents gid %d; want %d", g, shareToGID)
	}
	// The directory on the way was made as a team folder of b's.
	if fi, err := os.Stat(filepath.Join(l.Groups, "b", "collab")); err != nil {
		t.Fatal(err)
	} else if st := fi.Sys().(*syscall.Stat_t); st.Uid != 0 || st.Gid != shareToGID || fi.Mode()&(os.ModePerm|os.ModeSetgid) != sharePointMode {
		t.Errorf("b/collab is %d:%d %v; want 0:%d %v", st.Uid, st.Gid, fi.Mode(), shareToGID, sharePointMode)
	}

	// 2. A member of b writes, by the group bits alone, and what they write is
	// a's on disk: the mapping runs backwards on the way in.
	if err := writeAs(filepath.Join(point, "from-b.txt"), shareToGID); err != nil {
		t.Fatalf("a member of the receiving group could not write: %v", err)
	}
	if g := gidOf(t, filepath.Join(src, "from-b.txt")); g != shareOwnerGID {
		t.Errorf("a file b wrote is gid %d on disk; want the owner's %d", g, shareOwnerGID)
	}
	if g := gidOf(t, filepath.Join(point, "from-b.txt")); g != shareToGID {
		t.Errorf("and through the share it shows gid %d; want %d", g, shareToGID)
	}
	// Root writes through it too, and it lands as a's (setgid inheritance).
	if err := os.WriteFile(filepath.Join(point, "from-root.txt"), nil, 0o660); err != nil {
		t.Fatal(err)
	}
	if g := gidOf(t, filepath.Join(src, "from-root.txt")); g != shareOwnerGID {
		t.Errorf("a file written through the share is gid %d on disk; want %d", g, shareOwnerGID)
	}
	// Somebody in neither group cannot.
	if err := writeAs(filepath.Join(point, "from-other.txt"), shareOtherGID); err == nil {
		t.Error("a user in neither group wrote into the share")
	}

	// 3. Converging again changes nothing: no second mount on top.
	if err := fs.MountShare(l, s); err != nil {
		t.Fatalf("again: %v", err)
	}
	if n := mountsAt(t, point); n != 1 {
		t.Errorf("%d mounts on %s after converging twice; want 1", n, point)
	}

	// 4. Found without the declaration — a share removed from the roster, or
	// while nothing ran — and taken down, lazily; the mountpoint stays, empty.
	got, err := fs.ReadShares(l, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p := got[s.Key()]; !p.Mounted || p.Correct {
		t.Fatalf("undeclared: %+v; want mounted and not correct", p)
	}
	if err := fs.UnmountShare(l, s.Key()); err != nil {
		t.Fatalf("unmount: %v", err)
	}
	if n := mountsAt(t, point); n != 0 {
		t.Errorf("%d mounts left on %s", n, point)
	}
	if !emptyDir(point) {
		t.Errorf("the mountpoint %s is gone or not empty", point)
	}
	if p := probe(t, l, s); p.Mounted || p.Blocked != "" {
		t.Errorf("after unmounting: %+v; want mountable again", p)
	}
	// The lent folder is as it was, with what was written into it.
	if _, err := os.Stat(filepath.Join(src, "from-b.txt")); err != nil {
		t.Error(err)
	}
}

// A mountpoint with files in it is not mounted over, and nothing is mounted.
func TestMountShareRefusesANonEmptyPoint(t *testing.T) {
	l, s := shareScratch(t)
	point := s.Point(l.Groups)
	if err := os.MkdirAll(point, 0o2770); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(point, "mine.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if p := probe(t, l, s); !strings.Contains(p.Blocked, "not empty") {
		t.Errorf("probe = %+v; want blocked as not empty", p)
	}
	if err := (OS{}).MountShare(l, s); err == nil {
		t.Fatal("mounted over files")
	}
	if n := mountsAt(t, point); n != 0 {
		t.Errorf("%d mounts on %s", n, point)
	}
}

// Nothing to lend, nothing mounted, and no mountpoint made for it.
func TestMountShareMissingSource(t *testing.T) {
	l, s := shareScratch(t)
	s.Path = "gone"
	if p := probe(t, l, s); !strings.Contains(p.Blocked, "does not exist") {
		t.Errorf("probe = %+v; want blocked as missing", p)
	}
	if err := (OS{}).MountShare(l, s); err == nil {
		t.Fatal("mounted a folder that does not exist")
	}
	if _, err := os.Stat(s.Point(l.Groups)); !os.IsNotExist(err) {
		t.Errorf("a mountpoint was made (%v)", err)
	}
}

// Why the reconciler takes a team's received shares down before mounting a view
// of it: the kernel will not id-map a tree that holds an id-mapped mount. With
// the share down the view comes up, and the share goes back up beside it —
// outside the view, which shows the empty mountpoint.
func TestMountViewOfAReceiverNeedsItsSharesDown(t *testing.T) {
	l, s := shareScratch(t)
	fs := OS{}
	reader := filepath.Join(l.Groups, "b-ro")
	if err := os.MkdirAll(reader, 0o2770); err != nil {
		t.Fatal(err)
	}
	readers := []ReaderGroup{{Name: "b-ro", GID: shareOtherGID}}

	if err := fs.MountShare(l, s); err != nil {
		t.Fatal(err)
	}
	if err := fs.EnsureReaderViews(l, "b", shareToGID, readers); err == nil {
		t.Log("this kernel id-mapped a tree holding an id-mapped mount; the step-aside is not needed here, but is harmless")
		if err := fs.EnsureReaderViews(l, "b", shareToGID, nil); err != nil {
			t.Fatal(err)
		}
	}

	if err := fs.UnmountShare(l, s.Key()); err != nil {
		t.Fatal(err)
	}
	if err := fs.EnsureReaderViews(l, "b", shareToGID, readers); err != nil {
		t.Fatalf("the view of b with its share down: %v", err)
	}
	if err := fs.MountShare(l, s); err != nil {
		t.Fatalf("the share back up beside the view: %v", err)
	}
	if p := probe(t, l, s); !p.Correct {
		t.Errorf("share after the view: %+v", p)
	}
	inView := filepath.Join(l.Path("b", "b-ro"), "collab", "proj")
	if !emptyDir(inView) {
		t.Errorf("the view shows the share at %s; a team's readers are not lent its shares", inView)
	}
}

// A `create` share whose folder is missing (usersync#39): the folder and the
// directory on the way to it are made as a's team folder is — root:a, 2770,
// setgid — and then it mounts like any other, b writing into it as a. The
// probe goes from SourceMissing to Correct, and a second run makes nothing.
func TestMountShareCreatesItsSource(t *testing.T) {
	l, s := shareScratch(t)
	fs := OS{}
	s.Path, s.Create, s.SourcePerm = "new/proj", true, 0o2770
	src, point := s.Source(l.Groups), s.Point(l.Groups)

	if p := probe(t, l, s); !p.SourceMissing || p.Blocked != "" || p.Mounted {
		t.Fatalf("before: %+v; want SourceMissing", p)
	}
	if err := fs.MountShare(l, s); err == nil {
		t.Fatal("MountShare mounted a folder that does not exist yet")
	}
	if err := fs.EnsureShareSource(l, s); err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, d := range []string{filepath.Dir(src), src} {
		fi, err := os.Lstat(d)
		if err != nil {
			t.Fatal(err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if st.Uid != 0 || st.Gid != shareOwnerGID || fi.Mode()&(os.ModePerm|os.ModeSetgid) != 0o770|os.ModeSetgid || !fi.IsDir() {
			t.Errorf("%s is %d:%d %v; want a directory 0:%d %v", d, st.Uid, st.Gid, fi.Mode(), shareOwnerGID, 0o770|os.ModeSetgid)
		}
	}
	if p := probe(t, l, s); p.SourceMissing || p.Blocked != "" {
		t.Fatalf("after making it: %+v; want mountable", p)
	}

	if err := fs.MountShare(l, s); err != nil {
		t.Fatalf("mount: %v", err)
	}
	if p := probe(t, l, s); !p.Mounted || !p.Correct {
		t.Fatalf("after mounting: %+v", p)
	}
	if g := gidOf(t, point); g != shareToGID {
		t.Errorf("%s presents gid %d; want %d", point, g, shareToGID)
	}
	if err := writeAs(filepath.Join(point, "from-b.txt"), shareToGID); err != nil {
		t.Fatalf("a member of the receiving group could not write into the made folder: %v", err)
	}
	if g := gidOf(t, filepath.Join(src, "from-b.txt")); g != shareOwnerGID {
		t.Errorf("a file b wrote is gid %d on disk; want the owner's %d (setgid)", g, shareOwnerGID)
	}

	// Made already: nothing is chowned or chmodded again.
	if err := os.Chmod(src, 0o2750|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if err := fs.EnsureShareSource(l, s); err != nil {
		t.Fatalf("again: %v", err)
	}
	if fi, err := os.Lstat(src); err != nil {
		t.Fatal(err)
	} else if m := fi.Mode() & (os.ModePerm | os.ModeSetgid); m != 0o750|os.ModeSetgid {
		t.Errorf("an existing folder was chmodded to %v", m)
	}
}

// A link where the folder would be made is refused, and nothing is made where
// it points: a member of a cannot have usersync make, as root, a folder of a's
// inside another team's tree.
func TestMountShareCreateRefusesALink(t *testing.T) {
	l, s := shareScratch(t)
	other := filepath.Join(l.Groups, "c")
	if err := os.Mkdir(other, 0o2770); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(l.Groups, "a", "lnk")); err != nil {
		t.Fatal(err)
	}
	s.Path, s.Create, s.SourcePerm = "lnk/proj", true, 0o2770
	if p := probe(t, l, s); !strings.Contains(p.Blocked, "symbolic link") || p.SourceMissing {
		t.Errorf("probe = %+v; want blocked by the link", p)
	}
	if err := (OS{}).EnsureShareSource(l, s); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("EnsureShareSource = %v; want the link refused", err)
	}
	if _, err := os.Lstat(filepath.Join(other, "proj")); !os.IsNotExist(err) {
		t.Errorf("a folder was made through the link (%v)", err)
	}
}
