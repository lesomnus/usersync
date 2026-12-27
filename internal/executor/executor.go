// Package executor turns the reconciler's actions into real system changes by
// dispatching each Action to the provider (OS accounts), samba (SMB), and fsops
// (directories). It also collects the actual State from those backends. All
// dependencies are interfaces, so the dispatch logic is unit-testable with fakes.
package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/lesomnus/usersync/internal/fsops"
	"github.com/lesomnus/usersync/internal/idrange"
	"github.com/lesomnus/usersync/internal/provider"
	"github.com/lesomnus/usersync/internal/quota"
	"github.com/lesomnus/usersync/internal/reconcile"
	"github.com/lesomnus/usersync/internal/samba"
	"github.com/lesomnus/usersync/internal/secret"
	"github.com/lesomnus/usersync/internal/state"
)

// DefaultShell blocks interactive login for managed users.
const DefaultShell = "/usr/sbin/nologin"

// CollectOpts tunes state collection.
type CollectOpts struct {
	HomeBase   string
	GroupsBase string
	// Views is where reader views are kept. Its Groups defaults to GroupsBase;
	// with no Views base, no views are made.
	Views fsops.ViewLayout
	// FS, if set, is used to record whether each managed home/group directory
	// exists so the reconciler can heal a missing one.
	FS fsops.FS
	// SmbOptional downgrades an SMB scan failure (e.g. pdbedit needs root) to a
	// warning to Warn instead of a fatal error. Read-only commands set this.
	SmbOptional bool
	Warn        io.Writer
	// Quota, if set, reads each managed user's enforced byte limit into state so
	// the reconciler can heal quota drift. A backend that reports ErrUnsupported
	// (the Nop default) leaves State.QuotaEnforced false and quotas untouched; a
	// configured backend that fails to probe is downgraded to a warning here so a
	// read-only command never breaks on it — apply pre-flights the probe itself
	// and refuses, which is where an unenforceable quota must be loud.
	Quota quota.Controller
	// Shares are the declared shares (reconcile.Shares) whose mount state is
	// probed; every share mount under the group root is found regardless.
	Shares []fsops.Share
	// Folders are the declared folders (reconcile.Folders) to look at.
	Folders []fsops.Folder
}

// Collect gathers the actual State from the account and SMB backends, filtered
// to the managed id range (so the reconciler never sees system or out-of-scope
// accounts). SMB accounts are keyed in by name.
func Collect(ctx context.Context, p provider.Provider, s samba.Samba, cls *idrange.Classifier, opts CollectOpts) (*state.State, error) {
	raw, err := p.Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("scan accounts: %w", err)
	}
	accts, err := s.Accounts(ctx)
	if err != nil {
		if !opts.SmbOptional {
			return nil, fmt.Errorf("scan smb accounts: %w", err)
		}
		if opts.Warn != nil {
			fmt.Fprintf(opts.Warn, "warning: SMB status unavailable (pdbedit): %v\n", err)
		}
		accts = nil
	}

	out := state.New()
	// Record every scanned name (managed or not) so the reconciler can refuse a
	// create that would collide with a pre-existing out-of-range account/group.
	for name, u := range raw.Users {
		out.AllUsers[name] = u.UID
	}
	for name, g := range raw.Groups {
		out.AllGroups[name] = g.GID
	}
	for name, u := range raw.Users {
		if cls.UID(u.UID) != idrange.Managed {
			continue
		}
		// Split supplementary memberships: managed groups are reconciled against
		// the roster; memberships in non-managed groups (e.g. docker, sudo, or any
		// group below system_floor or outside the manage window) are preserved so a
		// group update never strips them — honoring "protect ranges are never touched".
		var managed, extra []string
		for _, gn := range u.Groups {
			if g, ok := raw.Groups[gn]; ok && cls.GID(g.GID) == idrange.Managed {
				managed = append(managed, gn)
			} else {
				extra = append(extra, gn)
			}
		}
		u.Groups, u.ExtraGroups = managed, extra
		if opts.FS != nil {
			u.HomeExists, u.HomePerm, u.HomeUID, u.HomeGID = opts.FS.Stat(filepath.Join(opts.HomeBase, name))
		}
		out.Users[name] = u
	}
	// Which reader views are mounted is one read of the mount table for the whole
	// tree, not a probe per group — so it is done once, here. A failure leaves
	// viewsKnown false, which reads as "unknown" rather than "no readers": the
	// reconciler then heals instead of concluding the views are correctly absent.
	var views map[string][]string
	viewsKnown := false
	if opts.FS != nil {
		v, err := opts.FS.ReadReaderViews(layoutOf(opts.Views, opts.GroupsBase))
		if err == nil {
			views, viewsKnown = v, true
		} else if opts.Warn != nil {
			fmt.Fprintf(opts.Warn, "warning: reader views unavailable (mount table): %v\n", err)
		}
	}
	for name, g := range raw.Groups {
		if cls.GID(g.GID) != idrange.Managed {
			continue
		}
		if opts.FS != nil {
			path := filepath.Join(opts.GroupsBase, name)
			g.FolderExists, g.FolderPerm, _, g.FolderGID = opts.FS.Stat(path)
			g.ReaderViews, g.ReaderViewsKnown = views[name], viewsKnown
		}
		out.Groups[name] = g
	}
	// Shares: the same one read of the mount table, plus a look at the two ends
	// of each declared share. Unknown on failure, as views are.
	out.Now = time.Now()
	if opts.FS != nil {
		sh, err := opts.FS.ReadShares(layoutOf(opts.Views, opts.GroupsBase), opts.Shares)
		if err == nil {
			for k, p := range sh {
				out.Shares[k] = state.Share{Mounted: p.Mounted, Correct: p.Correct, Blocked: p.Blocked, SourceMissing: p.SourceMissing}
			}
			out.SharesKnown = true
		} else if opts.Warn != nil {
			fmt.Fprintf(opts.Warn, "warning: shares unavailable (mount table): %v\n", err)
		}
	}
	// Declared folders: a stat of each (usersync#54).
	if opts.FS != nil {
		for k, p := range opts.FS.ReadFolders(layoutOf(opts.Views, opts.GroupsBase), opts.Folders) {
			out.Folders[k] = state.Folder{Exists: p.Exists, GID: p.GID, Perm: p.Perm, Blocked: p.Blocked}
		}
		out.FoldersKnown = true
	}
	for name, a := range accts {
		out.Smb[name] = state.Smb{Name: a.Name, Enabled: a.Enabled}
	}
	if opts.Quota != nil {
		switch err := opts.Quota.Probe(ctx); {
		case err == nil:
			limits, lerr := opts.Quota.List(ctx)
			if lerr != nil {
				if opts.Warn != nil {
					fmt.Fprintf(opts.Warn, "warning: reading quotas: %v\n", lerr)
				}
				break
			}
			out.QuotaEnforced = true
			for name, u := range out.Users {
				if q, ok := limits[u.UID]; ok {
					u.Quota = q
					out.Users[name] = u
				}
			}
		case errors.Is(err, quota.ErrUnsupported):
			// No quota backend configured: leave quotas alone.
		default:
			// A configured backend that will not probe. Not fatal for a read-only
			// collect (apply refuses separately); note it and move on unenforced.
			if opts.Warn != nil {
				fmt.Fprintf(opts.Warn, "warning: quota backend unavailable, quotas not reconciled: %v\n", err)
			}
		}
	}
	return out, nil
}

// Deps is everything Apply needs to execute actions.
type Deps struct {
	Provider   provider.Provider
	Samba      samba.Samba
	Deriver    *secret.Deriver // required for actions that create SMB accounts
	FS         fsops.FS
	Quota      quota.Controller // required for SetUserQuota / ClearUserQuota actions
	HomeBase   string
	GroupsBase string
	// Views is where reader views are kept (see CollectOpts.Views).
	Views fsops.ViewLayout
	Shell string // defaults to DefaultShell if empty

	// PosixOnly runs the account half of each action and skips the half the SMB
	// server owns: a CreateGroup makes the group but not its folder, a CreateUser
	// makes the passwd entry and memberships but no home directory and no tdbsam
	// account. The caller has already filtered out the standalone folder/tdbsam/
	// quota actions; this covers the sub-steps bundled inside a create. It is how
	// the web pod keeps /etc/passwd in sync without touching the shared data tree
	// or the single-writer passdb the SMB server is authoritative for.
	//
	// Reader views are the exception, and have to be: a mount is visible only in
	// the mount namespace that made it, so "the SMB server owns it" cannot apply
	// to something the web pod's own processes need to see.
	PosixOnly bool
}

func (d Deps) shell() string {
	if d.Shell == "" {
		return DefaultShell
	}
	return d.Shell
}

// Apply executes each action. A failing action is recorded and the rest still
// run, so one bad entry does not block the whole roster. It returns a per-action
// error slice (index-aligned with actions; nil == success/no-op) so the report
// can reflect what actually happened, plus the joined error of all failures.
func (d Deps) Apply(ctx context.Context, actions []reconcile.Action) ([]error, error) {
	results := make([]error, len(actions))
	var failed []error
	for i, a := range actions {
		if err := d.one(ctx, a); err != nil {
			results[i] = err
			failed = append(failed, fmt.Errorf("%s %s: %w", a.Kind, a.Name, err))
		}
	}
	return results, errors.Join(failed...)
}

func (d Deps) one(ctx context.Context, a reconcile.Action) error {
	switch a.Kind {
	case reconcile.CreateGroup:
		if err := d.Provider.EnsureGroup(ctx, provider.GroupSpec{Name: a.Name, GID: a.GID}); err != nil {
			return err
		}
		if d.PosixOnly {
			return nil // the SMB server owns the group folder
		}
		return d.FS.EnsureGroupDir(filepath.Join(d.GroupsBase, a.Name), a.GID, a.DirPerm)

	case reconcile.CreateUser:
		return d.createUser(ctx, a, true)
	case reconcile.CreateUserDisabled:
		return d.createUser(ctx, a, false)

	case reconcile.UpdateUserGroups:
		return d.Provider.SetSupplementaryGroups(ctx, a.Name, a.Groups)

	case reconcile.SetGroupReaders:
		// Both folders exist by now: the reconciler holds these actions back until
		// every CreateGroup has run, because the view is mounted inside the
		// READER's folder.
		//
		// This is the one action PosixOnly does NOT skip. A mount belongs to a
		// mount namespace, so the web pod cannot inherit the SMB pod's views and
		// has to make its own — and unlike the folders, there is nothing here to
		// race over: the mount is namespace-local and the only thing written to
		// the shared tree is one empty directory to mount over.
		return d.FS.EnsureReaderViews(layoutOf(d.Views, d.GroupsBase), a.Name, a.GID, a.Readers)

	case reconcile.MountShare, reconcile.UnmountShare, reconcile.CreateShareSource:
		// Not skipped under PosixOnly either, for the reason views are not: a
		// share is a mount, and the web pod's processes see only the mounts of
		// their own namespace. What reaches the shared tree is at most the empty
		// directories on the way to a mountpoint, and the missing lent folder of
		// a `create` share — the same in both pods, which ever gets there first
		// (usersync#39).
		l := layoutOf(d.Views, d.GroupsBase)
		if a.Kind == reconcile.UnmountShare {
			return d.FS.UnmountShare(l, a.Name)
		}
		if a.Share == nil {
			return fmt.Errorf("%s %s carries no share", a.Kind, a.Name)
		}
		if a.Kind == reconcile.CreateShareSource {
			return d.FS.EnsureShareSource(l, *a.Share)
		}
		return d.FS.MountShare(l, *a.Share)

	case reconcile.EnsureFolder:
		// The opposite of a share: this is a directory on the shared tree and
		// nothing namespace-local, so, like the group folders, it is the SMB
		// server's to make. `--nss-only` never gets here (nssOnlyActions).
		if a.Folder == nil {
			return fmt.Errorf("%s %s carries no folder", a.Kind, a.Name)
		}
		if d.PosixOnly {
			return nil
		}
		return d.FS.EnsureFolder(layoutOf(d.Views, d.GroupsBase), *a.Folder)

	case reconcile.SetGroupAdmins:
		// A backend with no gshadow reports ErrUnsupported. That is not a failed
		// action: nothing went wrong and retrying will not help, so it is
		// swallowed here and surfaced once by the reconciler, which stops
		// proposing it when the backend cannot answer.
		err := d.Provider.SetGroupAdmins(ctx, a.Name, a.Groups)
		if errors.Is(err, provider.ErrUnsupported) {
			return nil
		}
		return err

	case reconcile.EnsureHome:
		return d.FS.EnsureHomeDir(filepath.Join(d.HomeBase, a.Name), a.UID, a.UID)

	case reconcile.SetUserQuota:
		if d.Quota == nil {
			return fmt.Errorf("no quota backend configured")
		}
		return d.Quota.Set(ctx, a.UID, a.QuotaBytes)

	case reconcile.ClearUserQuota:
		if d.Quota == nil {
			return fmt.Errorf("no quota backend configured")
		}
		return d.Quota.Clear(ctx, a.UID)

	case reconcile.AddSmb:
		pw, err := d.initPW(a.Name)
		if err != nil {
			return err
		}
		if err := d.Samba.Create(ctx, a.Name, pw); err != nil {
			return err
		}
		return d.Samba.Enable(ctx, a.Name)

	case reconcile.EnableUser:
		return d.Samba.Enable(ctx, a.Name)

	case reconcile.DisableUser:
		return d.Samba.Disable(ctx, a.Name)

	case reconcile.ReservedPresent, reconcile.OrphanUser,
		reconcile.RefuseUser, reconcile.RefuseGroup, reconcile.OrphanGroup,
		reconcile.ShareBlocked, reconcile.FolderBlocked:
		return nil // report-only / notice; no mutation

	default:
		return fmt.Errorf("unhandled action kind %v", a.Kind)
	}
}

// createUser performs the full user convergence: UPG+user, home dir,
// supplementary groups, unix password lock, then SMB registration (enabled or
// disabled). uid == gid (UPG). The home directory is created immediately after
// the account so a later failure cannot leave an account with no home. If an
// SMB account already exists (a.HasSmb), its password is left untouched — only
// its enabled state is reconciled (never reset an existing password).
func (d Deps) createUser(ctx context.Context, a reconcile.Action, enable bool) error {
	home := filepath.Join(d.HomeBase, a.Name)
	spec := provider.UserSpec{
		Name:     a.Name,
		UID:      a.UID,
		GID:      a.UID, // UPG
		Home:     home,
		Shell:    d.shell(),
		FullName: a.FullName,
	}
	if err := d.Provider.EnsureUser(ctx, spec); err != nil {
		return err
	}
	// A `home: false` user has a passwd home path (set by useradd -d above) but no
	// directory: the account exists and gets team access, only its personal share
	// has nothing to serve. In PosixOnly the home directory belongs to the SMB
	// server too, so it is never created here.
	if a.Home && !d.PosixOnly {
		if err := d.FS.EnsureHomeDir(home, a.UID, a.UID); err != nil {
			return err
		}
	}
	if err := d.Provider.SetSupplementaryGroups(ctx, a.Name, a.Groups); err != nil {
		return err
	}
	if err := d.Provider.LockPassword(ctx, a.Name); err != nil {
		return err
	}
	// The passwd account, its memberships, and the unix password lock are the whole
	// of a PosixOnly create — the tdbsam account and its enabled state are the SMB
	// server's to own (and its passdb is a single-writer file).
	if d.PosixOnly {
		return nil
	}
	if !a.HasSmb {
		pw, err := d.initPW(a.Name)
		if err != nil {
			return err
		}
		if err := d.Samba.Create(ctx, a.Name, pw); err != nil {
			return err
		}
	}
	if enable {
		return d.Samba.Enable(ctx, a.Name)
	}
	return d.Samba.Disable(ctx, a.Name)
}

func (d Deps) initPW(user string) (string, error) {
	if d.Deriver == nil {
		return "", fmt.Errorf("no seed configured: cannot derive initial password (set seed_file or USERSYNC_SEED)")
	}
	return d.Deriver.InitPW(user), nil
}

// layoutOf fills in a layout's groups base when it was left zero.
func layoutOf(l fsops.ViewLayout, groupsBase string) fsops.ViewLayout {
	if l.Groups == "" {
		l.Groups = groupsBase
	}
	return l
}
