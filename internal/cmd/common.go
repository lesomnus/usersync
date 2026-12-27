package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lesomnus/usersync/internal/cmd/config"
	"github.com/lesomnus/usersync/internal/executor"
	"github.com/lesomnus/usersync/internal/fsops"
	"github.com/lesomnus/usersync/internal/idrange"
	"github.com/lesomnus/usersync/internal/provider"
	"github.com/lesomnus/usersync/internal/quota"
	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/usersync/internal/run"
	"github.com/lesomnus/usersync/internal/samba"
	"github.com/lesomnus/usersync/internal/secret"
	"github.com/lesomnus/usersync/internal/state"
	"github.com/lesomnus/xli"
	"github.com/lesomnus/xli/flg"
	"github.com/lesomnus/z"
)

// rosterFlags select and scope the declaration. Every roster-reading command
// takes all of them. Fresh instances per command so their parsed state is not
// aliased.
func rosterFlags() flg.Flags {
	return flg.Flags{
		&flg.String{Name: "roster", Brief: "path to roster.yaml", Value: z.Ptr("roster.yaml")},
		&flg.Switch{Name: "skip-out-of-scope", Brief: "skip out-of-scope roster entries with a warning instead of failing"},
		&flg.String{Name: "home-base", Brief: "home directory root (overrides config paths.home)"},
		&flg.String{Name: "groups-base", Brief: "group folder root (overrides config paths.groups)"},
	}
}

// commonFlags is rosterFlags plus the two that only some commands read.
//
// They are split because a flag that parses and is then ignored is worse than
// one that does not exist: `export --json` used to accept the flag, print YAML,
// and exit 0 — nothing told the caller their pipeline was reading the wrong
// thing. Only commands that actually consume --json / --seed-file declare them,
// so the rest reject them at parse time.
func commonFlags() flg.Flags {
	return append(rosterFlags(),
		&flg.Switch{Name: "json", Brief: "machine-readable JSON report"},
		&flg.String{Name: "seed-file", Brief: "seed file for initial passwords (or env USERSYNC_SEED)"},
	)
}

// applyCommonFlags overlays flag values onto the loaded config (flags win when
// set) and re-validates, so a flag (e.g. a relative --home-base) cannot slip a
// bad value past the load-time Config.Validate.
func applyCommonFlags(cmd *xli.Command, c *config.Config) error {
	flg.VisitP(cmd, "home-base", &c.Paths.Home)
	flg.VisitP(cmd, "groups-base", &c.Paths.Groups)
	flg.VisitP(cmd, "seed-file", &c.SeedFile)
	flg.Visit[bool](cmd, "skip-out-of-scope", func(v bool) {
		if v {
			c.OnOutOfScope = "skip"
		}
	})
	return c.Validate()
}

func jsonRequested(cmd *xli.Command) bool {
	v, _ := flg.Get[bool](cmd, "json")
	return v
}

// effective is the roster every command acts on, and where it came from.
type effective struct {
	// Roster is the effective roster narrowed to the entries this installation
	// manages: what reconcile, shares and the roster print work from.
	Roster  *roster.Roster
	Skipped []roster.Skipped
	// RosterSHA256 is the hex sha256 of roster.yaml as read, so a consumer can
	// tell which git revision it is looking at without trusting an mtime.
	RosterSHA256 string
	// Overlay is true when usersync.yaml configures an overlay (whether or not
	// the file exists yet).
	Overlay bool
	// Merged is the overlay's provenance: generation, what it applied, issues.
	// Always set; generation 0 and empty without an overlay.
	Merged *roster.Merged
}

// loadRoster opens, strictly decodes, and validates the roster against the
// classifier and out-of-scope policy, applies the live overlay, and narrows to
// the managed entries. Overlay issues are printed as warnings: they are entries
// that were not applied, which an operator reading the log should see.
func loadRoster(cmd *xli.Command, c *config.Config, cls *idrange.Classifier) (*roster.Roster, []roster.Skipped, error) {
	e, err := loadEffective(cmd, c, cls)
	if err != nil {
		return nil, nil, err
	}
	warnOverlay(cmd, e)
	return e.Roster, e.Skipped, nil
}

// loadEffective is loadRoster with the provenance kept.
//
// The git roster is loaded and validated exactly as it always was, and a
// failure there is fatal as it always was. The overlay is then merged over it
// (roster.Merge), each addition held to the same validation a git edit is.
//
// An overlay that is configured but cannot be read is an ERROR, not "no
// overlay". Falling back to the git roster alone would lift every revocation the
// overlay carries — the urgent ones it exists for — so a command refuses and
// `watch` keeps serving the last state it applied. A file that does not exist is
// different: that is the state before the first write, and means no overlay.
func loadEffective(cmd *xli.Command, c *config.Config, cls *idrange.Classifier) (*effective, error) {
	path := rosterFilePath(cmd)
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, z.Err(err, "open roster %q", path)
	}
	sum := sha256.Sum256(src)

	ro, err := roster.Load(bytes.NewReader(src))
	if err != nil {
		return nil, z.Err(err, "load roster %q", path)
	}
	policy, err := c.Policy()
	if err != nil {
		return nil, err
	}
	skipped, err := ro.Validate(cls, policy)
	if err != nil {
		return nil, z.Err(err, "validate roster %q", path)
	}
	if err := checkViews(ro, c); err != nil {
		return nil, z.Err(err, "validate roster %q", path)
	}

	var ov *roster.Overlay
	if c.Overlay != "" {
		ov, err = roster.ReadOverlayFile(c.Overlay)
		if err != nil {
			return nil, z.Err(err, "read overlay %q (not falling back to the roster alone, which would lift its revocations)", c.Overlay)
		}
	}
	merged := roster.Merge(ro, ov, func(eff *roster.Roster) error {
		if _, err := eff.Validate(cls, policy); err != nil {
			return err
		}
		return checkViews(eff, c)
	})

	// Narrowed explicitly. Validate no longer does it as a side effect, so a
	// caller that wants the whole declaration (to write it back) can have it.
	return &effective{
		Roster:       merged.Roster.Managed(cls),
		Skipped:      skipped,
		RosterSHA256: hex.EncodeToString(sum[:]),
		Overlay:      c.Overlay != "",
		Merged:       merged,
	}, nil
}

// warnOverlay prints the overlay entries that were not applied.
func warnOverlay(cmd *xli.Command, e *effective) {
	w := errW(cmd)
	for _, i := range e.Merged.Issues {
		fmt.Fprintf(w, "warning: overlay entry not applied: %s\n", i)
	}
}

// backends builds the provider and samba backends over the given runner.
func backends(c *config.Config, r run.Runner) (provider.Provider, samba.Samba, error) {
	p, err := provider.Detect(c.Provider, r)
	if err != nil {
		return nil, nil, err
	}
	return p, samba.New(r), nil
}

// quotaController builds the per-uid quota backend from the config over the given
// runner. "none" (the default) yields a Nop that enforces nothing; "zfs" yields a
// backend that sets `userquota@<uid>` on the configured dataset. Validate has
// already rejected an unknown backend or a zfs backend with no dataset, so the
// default arm is unreachable in practice — it stays a real error, not a silent
// Nop, so a future backend added to Validate but not here fails loudly.
func quotaController(c *config.Config, r run.Runner) (quota.Controller, error) {
	switch c.Quota.Backend {
	case "", "none":
		return quota.Nop{}, nil
	case "zfs":
		return quota.ZFS{Runner: r, Dataset: c.Quota.Dataset}, nil
	default:
		return nil, fmt.Errorf("unknown quota backend %q", c.Quota.Backend)
	}
}

// deriver loads the seed and builds a password deriver.
func deriver(c *config.Config) (*secret.Deriver, error) {
	seed, err := secret.LoadSeed(c.SeedFile)
	if err != nil {
		return nil, err
	}
	return secret.New(seed), nil
}

// requireRoot returns an error unless running as root.
func requireRoot() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("must run as root (euid 0)")
	}
	return nil
}

// requireManageMode blocks a mutating command when the config has handed account
// ownership to a directory service.
//
// After a handover the accounts are not usersync's to create: an `apply` would
// try to recreate what the directory owns, and would do it with locally derived
// numbers, which is how a uid comes apart from the files that carry it. The
// roster is still the ledger — `usersync audit` is what reads it in that mode.
//
// The gate covers account creation and destruction (`apply`, `purge`) only.
// `detach` is exempt because it releases local ownership, which is the direction
// audit mode already assumes; gating it would mean editing the config before
// being allowed to finish a handover. `shares` is exempt because smb.conf stays
// usersync's business either way — the directory owns accounts, not shares.
func requireManageMode(c *config.Config, what string) error {
	if c.Mode != "audit" {
		return nil
	}
	where := c.Path()
	if where == "" {
		where = "the config"
	}
	return fmt.Errorf("refusing to %s: mode is \"audit\", so a directory service owns these accounts and usersync only verifies them (see `usersync audit`); set mode: manage in %s to take ownership back", what, where)
}

// lockRun takes an exclusive, non-blocking advisory lock so two mutating runs
// (apply/purge/shares --write) cannot race. It returns a release func to defer.
func lockRun() (func(), error) {
	path := "/run/usersync.lock"
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		path = filepath.Join(os.TempDir(), "usersync.lock")
		f, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open lock file: %w", err)
		}
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another usersync run is in progress (lock %s)", path)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// errW returns the command's stderr, defaulting to os.Stderr.
func errW(cmd *xli.Command) io.Writer {
	if cmd.ErrWriter != nil {
		return cmd.ErrWriter
	}
	return os.Stderr
}

// warnSkipped prints out-of-scope skip warnings to stderr.
func warnSkipped(cmd *xli.Command, skipped []roster.Skipped) {
	w := errW(cmd)
	for _, s := range skipped {
		fmt.Fprintf(w, "warning: skipping %s %q: %s\n", s.Kind, s.Name, s.Reason)
	}
}

// --- dry-run runner + filesystem: print backend commands instead of executing ---

type printRunner struct{ w io.Writer }

func (p printRunner) Run(_ context.Context, stdin, name string, args ...string) (string, error) {
	switch name {
	case "getent", "pdbedit": // read-only probes: stay silent, report absent
		return "", nil
	}
	line := name
	if len(args) > 0 {
		line += " " + strings.Join(args, " ")
	}
	if stdin != "" {
		line += "   # (password on stdin)"
	}
	fmt.Fprintln(p.w, "    "+line)
	return "", nil
}

type printFS struct{ w io.Writer }

func (p printFS) EnsureGroupDir(path string, gid, perm uint32) error {
	if perm == 0 {
		perm = 0o2770
	}
	fmt.Fprintf(p.w, "    mkdir -p %s && chgrp %d %s && chmod %o %s\n", path, gid, path, perm, path)
	return nil
}

func (p printFS) EnsureHomeDir(path string, uid, gid uint32) error {
	fmt.Fprintf(p.w, "    mkdir -p %s && chown %d:%d %s && chmod 0700 %s\n", path, uid, gid, path, path)
	return nil
}

// Stat and the two read methods are unused during command preview (Collect uses
// the real FS); present only to satisfy fsops.FS.
func (printFS) Stat(string) (bool, uint32, uint32, uint32) { return false, 0, 0, 0 }

func (printFS) ReadReaderViews(fsops.ViewLayout) (map[string][]string, error) { return nil, nil }

func (p printFS) EnsureReaderViews(l fsops.ViewLayout, team string, teamGID uint32, readers []fsops.ReaderGroup) error {
	src := filepath.Join(l.Groups, team)
	if len(readers) == 0 {
		fmt.Fprintf(p.w, "    umount every read-only view of %s\n", src)
		return nil
	}
	for _, r := range readers {
		fmt.Fprintf(p.w, "    mount --rbind -o ro,X-mount.idmap='<%d→%d>' %s %s\n", teamGID, r.GID, src, l.Path(team, r.Name))
	}
	return nil
}

func (printFS) ReadShares(fsops.ViewLayout, []fsops.Share) (map[string]fsops.ShareProbe, error) {
	return nil, nil
}

func (p printFS) EnsureShareSource(l fsops.ViewLayout, s fsops.Share) error {
	fmt.Fprintf(p.w, "    mkdir %s  # and each missing directory on the way; each one made: chown 0:%d, chmod %o; existing ones left as they are\n", s.Source(l.Groups), s.OwnerGID, s.SourcePerm)
	return nil
}

func (printFS) ReadFolders(fsops.ViewLayout, []fsops.Folder) map[string]fsops.FolderProbe {
	return nil
}

func (p printFS) EnsureFolder(l fsops.ViewLayout, f fsops.Folder) error {
	dir := f.Dir(l.Groups)
	fmt.Fprintf(p.w, "    mkdir -p %s  # each missing directory on the way: chown 0:%d, chmod %o\n", dir, f.OwnerGID, f.OwnerPerm)
	fmt.Fprintf(p.w, "    # if its group is not %d: inside it, give what has the folder's present group to %d (links not followed, other filesystems not entered), then:\n", f.GID, f.GID)
	fmt.Fprintf(p.w, "    chgrp %d %s && chmod %o %s\n", f.GID, dir, f.OwnerPerm, dir)
	return nil
}

func (p printFS) MountShare(l fsops.ViewLayout, s fsops.Share) error {
	fmt.Fprintf(p.w, "    mkdir -p %s && mount --rbind -o X-mount.idmap='<%d→%d>' %s %s\n", s.Point(l.Groups), s.OwnerGID, s.ToGID, s.Source(l.Groups), s.Point(l.Groups))
	return nil
}

func (p printFS) UnmountShare(l fsops.ViewLayout, key string) error {
	fmt.Fprintf(p.w, "    umount -l %s\n", filepath.Join(l.Groups, key))
	return nil
}

// dryDeps builds an executor whose backends print commands instead of executing
// them (used by `plan --commands`). The deriver seed is irrelevant because the
// print runner never reveals passwords.
func dryDeps(c *config.Config, w io.Writer) (executor.Deps, error) {
	r := printRunner{w: w}
	p, s, err := backends(c, r)
	if err != nil {
		return executor.Deps{}, err
	}
	qc, err := quotaController(c, r)
	if err != nil {
		return executor.Deps{}, err
	}
	return executor.Deps{
		Provider:   p,
		Samba:      s,
		Deriver:    secret.New([]byte("preview")),
		FS:         printFS{w: w},
		Quota:      qc,
		HomeBase:   c.Paths.Home,
		GroupsBase: c.Paths.Groups,
		Views:      c.ViewLayout(),
	}, nil
}

// collectActual gathers filtered actual state (with home/group-folder existence)
// using the given runner-backed backends. smbOptional degrades an SMB scan
// failure (e.g. pdbedit needs root) to a warning for the read-only commands.
// shares and folders are the declared shares and folders to look at
// (reconcile.Shares, reconcile.Folders); nil for a command that does not
// compare against a roster.
func collectActual(ctx context.Context, c *config.Config, r run.Runner, cls *idrange.Classifier, smbOptional bool, warn io.Writer, shares []fsops.Share, folders []fsops.Folder) (*state.State, error) {
	p, s, err := backends(c, r)
	if err != nil {
		return nil, err
	}
	qc, err := quotaController(c, r)
	if err != nil {
		return nil, err
	}
	return executor.Collect(ctx, p, s, cls, executor.CollectOpts{
		HomeBase:    c.Paths.Home,
		GroupsBase:  c.Paths.Groups,
		Views:       c.ViewLayout(),
		FS:          fsops.OS{},
		SmbOptional: smbOptional,
		Warn:        warn,
		Quota:       qc,
		Shares:      shares,
		Folders:     folders,
	})
}

// checkViews refuses a roster that grants readers when there is no view
// namespace to mount their views in: it would load and validate, then fail at
// apply.
func checkViews(ro *roster.Roster, c *config.Config) error {
	if c.Paths.Views != "" {
		return nil
	}
	for _, g := range ro.Groups {
		if len(ro.GroupReaders(g)) > 0 || g.ReadAll {
			return fmt.Errorf("group %q has readers, which need paths.views in %s", g.Name, configName(c))
		}
	}
	return nil
}

func configName(c *config.Config) string {
	if p := c.Path(); p != "" {
		return p
	}
	return "usersync.yaml"
}
