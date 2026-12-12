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

// Share is one folder a group lends to another (usersync#35), resolved to what
// a mount needs: where the folder is, where it appears, and the two gids the
// mapping exchanges.
//
// It is a reader view with two differences, and only two: it is read-WRITE, and
// its source is a subdirectory of the giver's folder rather than the whole of
// it. The mapping is the very same idmapSpec — the giver's gid appears as the
// receiver's, every other id as itself — so a member of the receiving group
// reads and writes by the ordinary group bits, and what they create is written
// to disk through the same mapping backwards, as the giver's gid. Nothing in the
// lent tree is ever chowned, chmodded or walked: lending and taking back cost one
// mount and one unmount whatever the folder holds.
type Share struct {
	Owner    string // the group that lends
	OwnerGID uint32
	Path     string // the folder lent, relative to <groups>/<Owner>
	To       string // the group it is lent to
	ToGID    uint32
	At       string // where it appears, relative to <groups>/<To>

	// Create says the folder lent may be made when it is missing (usersync#39),
	// each missing directory as SourcePerm root:<OwnerGID>: the mode of the
	// giver's team folder (Anonymous.FolderPerm, setgid folded in as 0o2000).
	Create     bool
	SourcePerm uint32
}

// Source is the folder lent: <groups>/<owner>/<path>.
func (s Share) Source(groups string) string { return filepath.Join(groups, s.Owner, s.Path) }

// Point is where the share is mounted: <groups>/<to>/<at>. darak builds the same
// path itself from the roster (teams/<to>/<at>), so this is not usersync's to
// move.
func (s Share) Point(groups string) string { return filepath.Join(groups, s.To, s.At) }

// SourceKey names the folder lent relative to the group root, "<owner>/<path>".
func (s Share) SourceKey() string { return path.Join(s.Owner, s.Path) }

// Key names the share by its mountpoint relative to the group root, "<to>/<at>".
// A mountpoint holds one share at most (the roster refuses nesting ats), so it
// identifies a share in force, and it is the one thing the mount table records.
func (s Share) Key() string { return path.Join(s.To, s.At) }

// ShareProbe is what one look at the mount table and the two paths says about a
// share.
type ShareProbe struct {
	// Mounted: a share mount — read-write and id-mapped — is on the mountpoint.
	Mounted bool
	// Correct: and it shows the declared folder through the declared mapping.
	// A Correct share is left alone, which is what makes a cycle with nothing
	// to do do nothing.
	Correct bool
	// Blocked says why the share cannot be mounted now, or is "" when it can.
	// It is never an error: one share whose folder was deleted must not stop
	// every other share, view and account from converging. It is reported, and
	// tried again next cycle.
	Blocked string
	// SourceMissing: the folder to lend (or a directory on the way to it inside
	// the giver's folder) does not exist, the share says `create`, and nothing
	// else stands in the way. Making it (EnsureShareSource) is the first step
	// of mounting it. Never set together with Blocked.
	SourceMissing bool
}

// shareMountOpts is the option string of a share mount: the idmapping and
// nothing else. In particular not `ro` — that is the whole difference from a
// view — and so mountinfo shows it as rw,idmapped.
func shareMountOpts(spec string) string { return "X-mount.idmap=" + spec }

// isShareMount reports whether a mountinfo options field describes a share: an
// id-mapped mount that is NOT read-only. Read-only id-mapped is a view.
func isShareMount(opts string) bool {
	var ro, idmapped bool
	for _, o := range strings.Split(opts, ",") {
		switch o {
		case "ro":
			ro = true
		case "idmapped":
			idmapped = true
		}
	}
	return idmapped && !ro
}

// shareKeyOf says whether a mount at point is where a share would be, and its
// key: at least two components below the group root (<to>/<at...>), in a group
// folder rather than a dot-directory, and not inside the view namespace (which
// may sit under the group root, and holds copies of mounts that are not ours to
// take down).
func shareKeyOf(l ViewLayout, point string) (string, bool) {
	point = filepath.Clean(point)
	if l.Views != "" {
		if rel, err := filepath.Rel(filepath.Clean(l.Views), point); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return "", false
		}
	}
	rel, err := filepath.Rel(filepath.Clean(l.Groups), point)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 2 || parts[0] == "." || strings.HasPrefix(parts[0], ".") {
		return "", false
	}
	return path.Join(parts...), true
}

// topMounts maps each mountpoint to the options of the mount on TOP of it. When
// two are stacked on one path mountinfo lists the later one later, and that is
// the one a lookup reaches.
func topMounts(mounts []mountEntry) map[string]string {
	out := make(map[string]string, len(mounts))
	for _, m := range mounts {
		out[filepath.Clean(m.point)] = m.opts
	}
	return out
}

// ReadShares reports on the declared shares, and on every share mount found
// under the group root, keyed by Share.Key.
//
// It reads the mount table once and stats two paths per declared share, so the
// cost is the number of shares and never the number of files. A share mount that
// no declared share explains comes back Mounted and not Correct: that is how a
// share removed from the roster — or removed while nothing was running — is
// found and taken down on the next cycle. Recognising it needs no record of our
// own: a read-write id-mapped mount inside a team folder is something only
// usersync makes.
func (o OS) ReadShares(l ViewLayout, want []Share) (map[string]ShareProbe, error) {
	mounts, err := readMounts()
	if err != nil {
		return nil, err
	}
	out := map[string]ShareProbe{}
	for _, m := range mounts {
		if !isShareMount(m.opts) {
			continue
		}
		if key, ok := shareKeyOf(l, m.point); ok {
			out[key] = ShareProbe{Mounted: true}
		}
	}
	top := topMounts(mounts)
	for _, s := range want {
		out[s.Key()] = probeShare(l.Groups, s, top)
	}
	return out, nil
}

// probeShare is ReadShares for one declared share, against a mount table read
// once by the caller.
func probeShare(groups string, s Share, top map[string]string) ShareProbe {
	point := s.Point(groups)
	var p ShareProbe
	if opts, ok := top[filepath.Clean(point)]; ok {
		if !isShareMount(opts) {
			// Somebody else's mount. Neither taken down nor mounted over.
			p.Blocked = fmt.Sprintf("something that is not a share is mounted at %s", point)
			return p
		}
		p.Mounted = true
	}
	why, missing := checkShareSource(groups, s)
	if why != "" {
		// A share whose folder is gone is not remounted, and if one is still up
		// (holding a deleted directory, or a path someone has since replaced)
		// it is not Correct either, so it comes down.
		p.Blocked = why
		return p
	}
	if missing {
		// Nothing to lend yet, and the share says to make it. A mount still up
		// holds a deleted directory and is not Correct; it comes down first, and
		// MountShare checks the point then.
		if !p.Mounted {
			p.Blocked = checkSharePoint(groups, s)
		}
		p.SourceMissing = p.Blocked == ""
		return p
	}
	if p.Mounted {
		p.Correct = shareShows(s.Source(groups), point, s)
		return p
	}
	p.Blocked = checkSharePoint(groups, s)
	return p
}

// checkShareSource says why the folder to lend cannot be, or "".
//
// Each component is looked at WITHOUT following links. The folder lives in a
// tree the giving group's members write in, and mount(8) follows symbolic links:
// a member who replaced proj with a link to another team's folder would
// otherwise have usersync lend that folder, as root, under their own team's
// mapping.
//
// For a share that says `create`, a component that does not exist is not a
// reason: missing reports it, and every component after it is missing too. The
// giver's own folder is not made here — it is the group folder, and whoever
// owns the folders makes it.
func checkShareSource(groups string, s Share) (why string, missing bool) {
	dir := filepath.Join(groups, s.Owner)
	if why := realDir(dir, "the lending group's folder"); why != "" {
		return why, false
	}
	for _, c := range strings.Split(s.Path, "/") {
		dir = filepath.Join(dir, c)
		if s.Create {
			if _, err := os.Lstat(dir); os.IsNotExist(err) {
				return "", true
			}
		}
		if why := realDir(dir, "the folder to share"); why != "" {
			return why, false
		}
	}
	return "", false
}

// checkSharePoint says why the share cannot be mounted at its point, or "".
// Components that do not exist yet are fine — ensureSharePoint makes them — but
// none of those that do may be a link, for the same reason as the source's, and
// the point itself, if it is there, must be an empty directory: mounting over
// files would hide them for as long as the share lasts.
func checkSharePoint(groups string, s Share) string {
	dir := filepath.Join(groups, s.To)
	if why := realDir(dir, "the receiving group's folder"); why != "" {
		return why
	}
	for _, c := range strings.Split(s.At, "/") {
		dir = filepath.Join(dir, c)
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			return ""
		}
		if why := realDir(dir, "the mountpoint path"); why != "" {
			return why
		}
	}
	if !emptyDir(dir) {
		return fmt.Sprintf("%s is not empty; a share is not mounted over files (move them, or pick another `at`)", dir)
	}
	return ""
}

// realDir says why p is not a directory reached without a link, or "".
func realDir(p, what string) string {
	fi, err := os.Lstat(p)
	switch {
	case os.IsNotExist(err):
		return fmt.Sprintf("%s %s does not exist", what, p)
	case err != nil:
		return fmt.Sprintf("%s %s: %v", what, p, err)
	case fi.Mode()&os.ModeSymlink != 0:
		return fmt.Sprintf("%s %s is a symbolic link; a share is never mounted through one", what, p)
	case !fi.IsDir():
		return fmt.Sprintf("%s %s is not a directory", what, p)
	}
	return ""
}

// emptyDir reports whether p is a directory with nothing in it.
func emptyDir(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	names, err := f.Readdirnames(1)
	return len(names) == 0 && errors.Is(err, io.EOF)
}

// shareShows reports whether the mount at point is the declared share: the same
// directory as the source (device and inode — a bind shows the source's own
// inode), presenting it through the declared mapping.
//
// The mapping is checked on the one inode both sides can see, the folder itself,
// by what it must turn the folder's gid into. A reader view can insist on the
// reader's gid because usersync owns the team folder's group; a lent subfolder's
// group is its users' business, so what is checked is the mapping, not a value.
func shareShows(src, point string, s Share) bool {
	si, err := os.Stat(src)
	if err != nil {
		return false
	}
	pi, err := os.Stat(point)
	if err != nil {
		return false
	}
	ss, ps := si.Sys().(*syscall.Stat_t), pi.Sys().(*syscall.Stat_t)
	if ss.Dev != ps.Dev || ss.Ino != ps.Ino {
		return false
	}
	return presentsAs(ss.Gid, ps.Gid, s.OwnerGID, s.ToGID)
}

// presentsAs reports whether a file of gid onDisk is shown as seen by the
// owner→to mapping. The giver's gid becomes the receiver's; the receiver's own
// gid is not a source of the mapping, so it becomes the overflow id (whatever
// this kernel calls it — anything but the two); every other gid is itself.
func presentsAs(onDisk, seen, owner, to uint32) bool {
	switch onDisk {
	case owner:
		return seen == to
	case to:
		return seen != to && seen != owner
	default:
		return seen == onDisk
	}
}

// MountShare makes s mounted as declared. A share that is already Correct is
// left exactly as it is; one of ours that is wrong (a different folder, a
// different mapping) is replaced; anything that blocks it is an error here,
// because the reconciler only asks for a mount it found possible, and the world
// changed in between.
func (o OS) MountShare(l ViewLayout, s Share) error {
	mounts, err := readMounts()
	if err != nil {
		return err
	}
	p := probeShare(l.Groups, s, topMounts(mounts))
	switch {
	case p.Correct:
		return nil
	case p.Blocked != "":
		return fmt.Errorf("share %s: %s", s.Key(), p.Blocked)
	case p.SourceMissing:
		// Asked for by the reconciler only after create-share-source; the folder
		// was removed in between, or that step failed.
		return fmt.Errorf("share %s: %s does not exist", s.Key(), s.Source(l.Groups))
	}

	spec, err := idmapSpec(s.OwnerGID, s.ToGID)
	if err != nil {
		return fmt.Errorf("share %s: %w", s.Key(), err)
	}
	point, src := s.Point(l.Groups), s.Source(l.Groups)
	if p.Mounted {
		if err := unmountShare(point); err != nil {
			return err
		}
	}
	if err := ensureSharePoint(l.Groups, s); err != nil {
		return fmt.Errorf("share %s: %w", s.Key(), err)
	}

	// --rbind, as a view is: a dataset mounted inside the lent folder is part of
	// what was lent. A submount that cannot be id-mapped fails the mount, which
	// is the direction to fail in.
	if out, err := run("mount", "--rbind", "-o", shareMountOpts(spec), src, point); err != nil {
		return fmt.Errorf("mount share %s: %w: %s", point, err, strings.TrimSpace(out))
	}

	// Verified, not assumed: the mount table must show a share on exactly this
	// path, of the declared folder through the declared mapping. The paths were
	// checked for links before the mount, and this is what catches one swapped
	// in between — mount(8) would have followed it.
	after, err := readMounts()
	if err != nil {
		_ = unmountShare(point)
		return err
	}
	if q := probeShare(l.Groups, s, topMounts(after)); !q.Correct {
		_ = unmountShare(point)
		return fmt.Errorf("share %s did not come up as %s with gid %d shown as %d", point, src, s.OwnerGID, s.ToGID)
	}
	return nil
}

// sharePointMode is a mountpoint directory usersync makes for a share, and any
// directory it makes on the way to one: 2770 root:<receiver>, the shape of a
// team folder. While the share is mounted nobody sees it (the lent folder's own
// mode shows instead); once the share is gone it is an empty folder of the
// receiving team, which is what it should be.
const sharePointMode = 0o770 | os.ModeSetgid

// chownMade gives a directory usersync just made for a share — on the way to a
// mountpoint, or a lent folder it was told to create — to root and a group. A
// variable so the rest can be tested without root.
var chownMade = func(f *os.File, gid uint32) error { return f.Chown(0, int(gid)) }

// ensureSharePoint makes the missing directories on the way to s's mountpoint,
// each sharePointMode, and checks once more that the point is an empty
// directory. Directories that already exist are not touched: they are the
// receiving team's, and so is their mode.
func ensureSharePoint(groups string, s Share) error {
	if why := checkSharePoint(groups, s); why != "" {
		return errors.New(why)
	}
	dir := filepath.Join(groups, s.To)
	for _, c := range strings.Split(s.At, "/") {
		dir = filepath.Join(dir, c)
		if err := os.Mkdir(dir, 0o700); err != nil {
			if os.IsExist(err) {
				// Ours from before, or made a moment ago by the other pod: both
				// converge the same share, each in its own namespace, on one tree.
				if why := realDir(dir, "the mountpoint path"); why != "" {
					return errors.New(why)
				}
				continue
			}
			return err
		}
		if err := ownSharePoint(dir, s.ToGID); err != nil {
			return err
		}
	}
	if !emptyDir(dir) {
		return fmt.Errorf("%s is not empty; a share is not mounted over files", dir)
	}
	return nil
}

// ownSharePoint sets a directory just made to sharePointMode, root:<gid>. It is
// opened without following a link, so a path swapped for one after the mkdir is
// refused rather than chowned.
func ownSharePoint(dir string, gid uint32) error {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := chownMade(f, gid); err != nil {
		return err
	}
	return f.Chmod(sharePointMode)
}

// EnsureShareSource makes the folder a `create` share lends, and every missing
// directory on the way to it inside the giver's folder (usersync#39). Each one
// it makes is root:<OwnerGID> with SourcePerm — what the giver's team folder
// is — so it is a folder of the giving team like any other. One that exists is
// taken as it is: never chowned, never chmodded, never looked inside. The cost
// is at most one mkdir per component of `path`.
//
// The walk goes by descriptor, each step opened without following a link: the
// tree is written by the giving team's members, and a directory swapped for a
// link between a check and a mkdir would otherwise have root make a folder of
// that team's somewhere else. A link, or something not a directory, anywhere on
// the way is refused, as checkShareSource refuses it.
//
// Both pods may do this at once on one volume: a mkdir that finds the directory
// already there (EEXIST) takes it as made, and does not chown it.
func (o OS) EnsureShareSource(l ViewLayout, s Share) error {
	if !s.Create {
		return fmt.Errorf("share %s: %s is not one to create", s.Key(), s.SourceKey())
	}
	dir := filepath.Join(l.Groups, s.Owner)
	f, err := openDirNoFollow(dir, "the lending group's folder")
	if err != nil {
		return err
	}
	defer func() { f.Close() }()
	for _, c := range strings.Split(s.Path, "/") {
		dir = filepath.Join(dir, c)
		made := true
		if err := syscall.Mkdirat(int(f.Fd()), c, 0o700); err != nil {
			if !errors.Is(err, syscall.EEXIST) {
				return &os.PathError{Op: "mkdir", Path: dir, Err: err}
			}
			made = false
		}
		next, err := openDirAt(f, c, dir)
		if err != nil {
			return err
		}
		f.Close()
		f = next
		if made {
			if err := chownMade(f, s.OwnerGID); err != nil {
				return err
			}
			if err := f.Chmod(fileMode(s.SourcePerm)); err != nil {
				return err
			}
		}
	}
	return nil
}

// openDirNoFollow opens p, a directory, refusing it if it is a link.
func openDirNoFollow(p, what string) (*os.File, error) {
	fd, err := syscall.Open(p, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, notADir(p, what, err)
	}
	return os.NewFile(uintptr(fd), p), nil
}

// openDirAt opens the directory name inside dir, refusing a link.
func openDirAt(dir *os.File, name, p string) (*os.File, error) {
	fd, err := syscall.Openat(int(dir.Fd()), name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, notADir(p, "the folder to share", err)
	}
	return os.NewFile(uintptr(fd), p), nil
}

// notADir words a failed no-follow open of a directory the way realDir does.
// The open has already refused; the lstat here only says why (a link meets
// O_DIRECTORY before O_NOFOLLOW, so the error alone reads ENOTDIR for both).
func notADir(p, what string, err error) error {
	if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOENT) {
		if why := realDir(p, what); why != "" {
			return errors.New(why)
		}
	}
	return &os.PathError{Op: "open", Path: p, Err: err}
}

// UnmountShare takes down the share mounted at <groups>/<key>. Nothing mounted
// there is nothing to do; something mounted there that is not a share is left
// alone and reported, since only a share is ours to take down.
//
// The mountpoint directory stays. It is empty and belongs to the receiving team;
// deleting it could delete something somebody put there since, and an empty
// folder costs nothing.
func (o OS) UnmountShare(l ViewLayout, key string) error {
	point := filepath.Join(l.Groups, filepath.FromSlash(key))
	if k, ok := shareKeyOf(l, point); !ok || k != key {
		return fmt.Errorf("%q is not where a share is mounted", key)
	}
	mounts, err := readMounts()
	if err != nil {
		return err
	}
	opts, ok := topMounts(mounts)[filepath.Clean(point)]
	switch {
	case !ok:
		return nil
	case !isShareMount(opts):
		return fmt.Errorf("refusing to unmount %s: what is mounted there is not a share", point)
	}
	return unmountShare(point)
}

// unmountShare detaches a share LAZILY, always. The point of taking a share
// down is that the receiving team stops reaching the folder, and a lazy detach
// does that at once for every new lookup, SMB's included; only a descriptor
// already open keeps working until it is closed. Waiting for the folder to be
// idle instead could wait forever on a busy share.
func unmountShare(point string) error {
	if out, err := run("umount", "-l", point); err != nil {
		return fmt.Errorf("unmount share %s: %w: %s", point, err, strings.TrimSpace(out))
	}
	return nil
}
