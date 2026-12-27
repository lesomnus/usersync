package fsops

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// Folder is one subdirectory of a group's folder that another group owns and
// writes, where it is (usersync#54), resolved to what the filesystem needs: the
// path, the gid it must have, and the mode — which is the declaring group's
// folder mode, so the subfolder is as open to the world as its parent.
//
// Unlike a Share nothing is mounted: the grant is the directory's own group.
// That is also why this one may have to walk. A folder that already holds
// things is of no use to its new group with only its own gid changed — the
// directories inside still belong to the old one — so when the folder's group
// is not the declared one, what is inside is handed over once (handOver).
type Folder struct {
	Owner     string // the group whose folder holds it
	OwnerGID  uint32
	OwnerPerm uint32 // the owner's team folder mode, setgid folded in as 0o2000
	Path      string // relative to <groups>/<Owner>
	Group     string // the group that owns and writes it
	GID       uint32
}

// Dir is the folder: <groups>/<owner>/<path>.
func (f Folder) Dir(groups string) string { return filepath.Join(groups, f.Owner, f.Path) }

// Key names the folder relative to the group root, "<owner>/<path>".
func (f Folder) Key() string { return path.Join(f.Owner, f.Path) }

// FolderProbe is what a look at one declared folder says.
type FolderProbe struct {
	// Exists: the folder is there, a directory reached without a link.
	Exists bool
	// GID and Perm are its group and mode (setgid folded in as 0o2000), when
	// it exists.
	GID  uint32
	Perm uint32
	// Blocked is why it cannot be made or handed over now ("" if it can): a
	// link, or something that is not a directory, on the way or in its place.
	Blocked string
}

// ReadFolders looks at each declared folder. Keys are Folder.Key.
//
// A declaring group whose own folder is missing is not a block: that folder is
// made earlier in the same run, and this one after it.
func (o OS) ReadFolders(l ViewLayout, want []Folder) map[string]FolderProbe {
	out := make(map[string]FolderProbe, len(want))
	for _, f := range want {
		out[f.Key()] = probeFolder(l.Groups, f)
	}
	return out
}

func probeFolder(groups string, f Folder) FolderProbe {
	dir := filepath.Join(groups, f.Owner)
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return FolderProbe{}
	}
	if why := realFolderDir(dir, "the group's folder"); why != "" {
		return FolderProbe{Blocked: why}
	}
	for _, c := range strings.Split(f.Path, "/") {
		dir = filepath.Join(dir, c)
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			return FolderProbe{}
		}
		if why := realFolderDir(dir, "the folder path"); why != "" {
			return FolderProbe{Blocked: why}
		}
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return FolderProbe{Blocked: fmt.Sprintf("%s: %v", dir, err)}
	}
	perm := uint32(fi.Mode().Perm())
	if fi.Mode()&os.ModeSetgid != 0 {
		perm |= 0o2000
	}
	return FolderProbe{Exists: true, GID: fi.Sys().(*syscall.Stat_t).Gid, Perm: perm}
}

// realFolderDir is realDir worded for a folder rather than a share.
func realFolderDir(p, what string) string {
	fi, err := os.Lstat(p)
	switch {
	case err != nil:
		return fmt.Sprintf("%s %s: %v", what, p, err)
	case fi.Mode()&os.ModeSymlink != 0:
		return fmt.Sprintf("%s %s is a symbolic link; a folder is never made or handed over through one", what, p)
	case !fi.IsDir():
		return fmt.Sprintf("%s %s is not a directory", what, p)
	}
	return ""
}

// chgrpFolder sets the group of a folder that already exists, keeping its owner
// user. A variable so the rest can be tested without root.
var chgrpFolder = func(f *os.File, gid uint32) error { return f.Chown(-1, int(gid)) }

// chgrpEntry sets the group of the file an O_PATH descriptor refers to — that
// inode exactly, whatever its name points at by now, and a link itself rather
// than what it leads to. A variable for the same reason.
var chgrpEntry = func(fd int, gid uint32) error {
	return syscall.Fchownat(fd, "", -1, int(gid), atEmptyPath|atSymlinkNoFollow)
}

// Not in package syscall. The values are the same on every architecture
// usersync is built for (amd64, arm64).
const (
	oPath             = 0x200000
	atEmptyPath       = 0x1000
	atSymlinkNoFollow = 0x100
)

// EnsureFolder makes f the declared folder: there, of the declared group, with
// the declaring group's folder mode.
//
//   - Missing directories on the way are made as the declaring group's own
//     (root:<OwnerGID>, OwnerPerm); the folder itself as root:<GID>.
//   - A folder that exists with another group is handed over (handOver), and
//     its own group is changed LAST: until then it still reads as not done, so
//     a run that dies in the middle is done again from the top, and doing it
//     again changes nothing that was already changed.
//   - Its mode is then set; its owner user is kept.
//
// The walk to the folder goes by descriptor, no step following a link, for the
// reason EnsureShareSource's does: the tree is written by people, and root
// must not be led out of it.
func (o OS) EnsureFolder(l ViewLayout, f Folder) error {
	dir := filepath.Join(l.Groups, f.Owner)
	d, err := openFolderDir(dir, "the group's folder")
	if err != nil {
		return err
	}
	defer func() { d.Close() }()
	comps := strings.Split(f.Path, "/")
	for i, c := range comps {
		dir = filepath.Join(dir, c)
		made := true
		if err := syscall.Mkdirat(int(d.Fd()), c, 0o700); err != nil {
			if !errors.Is(err, syscall.EEXIST) {
				return &os.PathError{Op: "mkdir", Path: dir, Err: err}
			}
			made = false
		}
		next, err := openFolderDirAt(d, c, dir)
		if err != nil {
			return err
		}
		d.Close()
		d = next
		if !made {
			continue
		}
		gid := f.OwnerGID
		if i == len(comps)-1 {
			gid = f.GID
		}
		if err := chownMade(d, gid); err != nil {
			return err
		}
		if err := d.Chmod(fileMode(f.OwnerPerm)); err != nil {
			return err
		}
	}

	var st syscall.Stat_t
	if err := syscall.Fstat(int(d.Fd()), &st); err != nil {
		return &os.PathError{Op: "stat", Path: dir, Err: err}
	}
	if st.Gid != f.GID {
		if err := handOver(d, dir, st.Gid, f.GID, uint64(st.Dev)); err != nil {
			return fmt.Errorf("handing %s over to %s: %w", f.Key(), f.Group, err)
		}
		if err := chgrpFolder(d, f.GID); err != nil {
			return err
		}
	}
	// After the chown, always: it is what puts setgid back should a chown have
	// taken it, and what corrects a mode that drifted.
	return d.Chmod(fileMode(f.OwnerPerm))
}

// handOver gives everything inside dir whose group is from to the group to.
//
// Only what is from's changes hands. A file of some other group was put there
// on purpose, or was made where setgid had been lost and is its maker's own;
// neither is this folder's to take. Modes and owner users are not touched, and
// a directory keeps its setgid bit (restored if a chown took it), so what is
// made in it from now on is to's as well.
//
// Every step is by descriptor. An entry is opened O_PATH without following a
// link and it is THAT inode whose group is read and changed, so a name swapped
// for a link in between changes nothing outside the tree; a link's own group
// is changed, never its target's. A directory on another filesystem — a mount
// inside the folder — is not entered.
func handOver(dir *os.File, name string, from, to uint32, dev uint64) error {
	// A second descriptor to read from: the caller's stays where it is.
	rfd, err := syscall.Openat(int(dir.Fd()), ".", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: name, Err: err}
	}
	r := os.NewFile(uintptr(rfd), name)
	defer r.Close()
	for {
		names, err := r.Readdirnames(256)
		for _, n := range names {
			if err := handOverEntry(r, filepath.Join(name, n), n, from, to, dev); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return &os.PathError{Op: "readdir", Path: name, Err: err}
		}
	}
}

func handOverEntry(parent *os.File, p, name string, from, to uint32, dev uint64) error {
	fd, err := syscall.Openat(int(parent.Fd()), name, oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		return nil // removed while we walked: nothing to hand over
	}
	if err != nil {
		return &os.PathError{Op: "open", Path: p, Err: err}
	}
	e := os.NewFile(uintptr(fd), p)
	defer e.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return &os.PathError{Op: "stat", Path: p, Err: err}
	}
	if uint64(st.Dev) != dev {
		return nil // another filesystem mounted here: not this folder's
	}
	isDir := st.Mode&syscall.S_IFMT == syscall.S_IFDIR
	if isDir {
		// Inside first, so that a directory, like the folder itself, changes
		// hands only once what it holds has.
		if err := handOver(e, p, from, to, dev); err != nil {
			return err
		}
	}
	if st.Gid != from {
		return nil
	}
	if err := chgrpEntry(fd, to); err != nil {
		return &os.PathError{Op: "chgrp", Path: p, Err: err}
	}
	if isDir && st.Mode&syscall.S_ISGID != 0 {
		var after syscall.Stat_t
		if err := syscall.Fstat(fd, &after); err == nil && after.Mode&syscall.S_ISGID == 0 {
			// An O_PATH descriptor cannot be chmodded; one opened through it can.
			rfd, err := syscall.Openat(fd, ".", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
			if err != nil {
				return &os.PathError{Op: "open", Path: p, Err: err}
			}
			err = syscall.Fchmod(rfd, st.Mode&0o7777)
			syscall.Close(rfd)
			if err != nil {
				return &os.PathError{Op: "chmod", Path: p, Err: err}
			}
		}
	}
	return nil
}

// openFolderDir opens p, a directory, refusing it if it is a link.
func openFolderDir(p, what string) (*os.File, error) {
	fd, err := syscall.Open(p, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, notAFolderDir(p, what, err)
	}
	return os.NewFile(uintptr(fd), p), nil
}

// openFolderDirAt opens the directory name inside dir, refusing a link.
func openFolderDirAt(dir *os.File, name, p string) (*os.File, error) {
	fd, err := syscall.Openat(int(dir.Fd()), name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, notAFolderDir(p, "the folder path", err)
	}
	return os.NewFile(uintptr(fd), p), nil
}

// notAFolderDir words a failed no-follow open of a directory. The open has
// already refused; the lstat only says why (a link meets O_DIRECTORY before
// O_NOFOLLOW, so the error alone reads ENOTDIR for both).
func notAFolderDir(p, what string, err error) error {
	if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
		if why := realFolderDir(p, what); why != "" {
			return errors.New(why)
		}
	}
	return &os.PathError{Op: "open", Path: p, Err: err}
}
