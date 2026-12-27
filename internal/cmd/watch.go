package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/lesomnus/usersync/internal/cmd/config"
	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/usersync/internal/run"
	"github.com/lesomnus/usersync/internal/samba"
	"github.com/lesomnus/usersync/internal/smbconf"
	"github.com/lesomnus/xli"
	"github.com/lesomnus/xli/flg"
	"github.com/lesomnus/z"
)

// `usersync watch` is the boot-and-hot-reload loop as a command.
//
// It applies the roster now, then reconciles again each time it, the live
// overlay or usersync.yaml changes — the same cycle the container entrypoint used to drive from bash +
// inotifywait, owned by usersync instead so the reconcile loop is ONE implementation with one
// set of guarantees (validate-before-apply, the run lock, degrade-not-die on a
// missing quota backend). With --reload-smb it also rewrites smb.conf and reloads
// smbd each cycle — what an SMB-server container runs.
//
// With --reload-smb it also ends the SMB sessions of users whose access shrank,
// since smbd keeps a session's groups for as long as it lives; with
// --status-dir it reports after every cycle what it has applied (usersync#36).
// It also cycles when a share's `until` runs out (usersync#35), since that is a
// moment and not a change to any file, and every shareRetryInterval while a
// share is left blocked (usersync#39): the folder somebody makes, or the files
// somebody moves out of the way, are not a change to any file it watches either.
//
// Change detection is a poll of the files' stat, not a filesystem-notify
// dependency, keeping the single-static-binary property: a ConfigMap update
// repoints the file to a new inode, so its mtime changes and the poll catches
// it. A roster that fails to load is logged and skipped, leaving the last good
// state serving — the same non-fatal stance the bash watcher had.
func NewCmdWatch() *xli.Command {
	return &xli.Command{
		Name:  "watch",
		Brief: "apply the roster, then reconcile on every change (long-running)",
		Synop: "For a container: applies the roster now and re-applies each time it, the live overlay or usersync.yaml changes, keeping the last good state when a change does not load, and again at the moment a share's `until` runs out, and every minute while a share cannot be mounted (missing folder, files at its point). A config that leaves manage mode stops it. --reload-smb also rewrites smb.conf and reloads smbd each cycle, and ends the SMB sessions of users whose access narrowed. --status-dir/--status-name write <dir>/<name>.json after every cycle.",

		Flags: append(applyFlags(),
			&flg.Switch{Name: "reload-smb", Brief: "also rewrite smb.conf and reload smbd each cycle"},
			&flg.String{Name: "smb-conf", Brief: "smb.conf path to edit (with --reload-smb)", Value: z.Ptr("/etc/samba/smb.conf")},
			&flg.String{Name: "interval", Brief: "how often to poll the roster for changes", Value: z.Ptr("2s")},
			&flg.String{Name: "status-dir", Brief: "after every cycle, write <dir>/<status-name>.json saying what is applied (with --status-name)"},
			&flg.String{Name: "status-name", Brief: "this watcher's name in --status-dir, e.g. usersync-smb"},
		),

		Handler: xli.OnRun(func(ctx context.Context, cmd *xli.Command, next xli.Next) error {
			c := use_config.Must(ctx)
			if err := applyCommonFlags(cmd, c); err != nil {
				return err
			}
			if err := requireManageMode(c, "watch"); err != nil {
				return err
			}
			if err := requireRoot(); err != nil {
				return err
			}

			reloadSmb, _ := flg.Get[bool](cmd, "reload-smb")
			// The two roles are exclusive: --reload-smb is the SMB server (owns
			// smb.conf, tdbsam, folders), --nss-only is the web pod (POSIX accounts
			// only). Asking for both is a misconfigured entrypoint, not a mode.
			if nssOnly, _ := flg.Get[bool](cmd, "nss-only"); nssOnly && reloadSmb {
				return fmt.Errorf("watch: --nss-only and --reload-smb are mutually exclusive (web pod vs SMB server)")
			}
			interval := 2 * time.Second
			if s, ok := flg.Get[string](cmd, "interval"); ok && s != "" {
				d, err := time.ParseDuration(s)
				if err != nil {
					return fmt.Errorf("watch: invalid --interval %q: %w", s, err)
				}
				interval = d
			}
			rosterPath := rosterFilePath(cmd)
			smbConfPath := "/etc/samba/smb.conf"
			if p, ok := flg.Get[string](cmd, "smb-conf"); ok && p != "" {
				smbConfPath = p
			}

			statusDir, _ := flg.Get[string](cmd, "status-dir")
			statusName, _ := flg.Get[string](cmd, "status-name")
			if (statusDir == "") != (statusName == "") {
				return fmt.Errorf("watch: --status-dir and --status-name go together")
			}
			if statusName != "" {
				if err := validStatusName(statusName); err != nil {
					return err
				}
			}

			// What is in force: the effective roster the last cycle applied, and
			// where it came from. prev is what the next cycle compares against to
			// find narrowed users; nil until something has been applied, so the
			// first cycle (with nothing to compare to) closes no sessions.
			var (
				prev       *roster.Roster
				appliedGen uint64
				appliedSHA string
				// pending are users whose sessions a cycle failed to close.
				pending  []string
				sessions = samba.NewSessions(run.Exec{})
				// wake is when the next share in force runs out (usersync#35),
				// zero when none will. A share's end is a moment, not a change
				// to any file, so nothing else would notice it: the loop cycles
				// at it, and a loan ends at its instant (to within --interval)
				// rather than at whatever edit comes next.
				wake time.Time
				// blocked is how many shares the last applied cycle left
				// unmounted, and retry when the loop cycles again for them
				// (usersync#39); zero when none is blocked.
				blocked int
				retry   time.Time
			)

			// One reconcile cycle: load the effective roster ONCE, apply it, then
			// (optionally) the shares and the sessions — all from that one load, so
			// an overlay rewritten mid-cycle cannot make the three disagree. Each
			// cycle takes the run lock so a concurrent `usersync member` edit or a
			// manual apply cannot interleave. A cycle that fails is logged, not
			// fatal — the watcher keeps the last good state and tries the next
			// change. Either way the status file says how it went.
			//
			// reapply is why the cycle is not for a file change, or "": a share's
			// end, or blocked shares to retry. If the roster does not load then,
			// the last good roster is applied again instead: it is the state in
			// force, and that state includes the date its share ends — keeping
			// the last good state must not mean keeping a loan past its end —
			// and the shares it could not mount yet.
			cycle := func(reapply string) {
				var (
					errs   []string
					closed []string
				)
				fail := func(format string, args ...any) {
					msg := fmt.Sprintf(format, args...)
					fmt.Fprintln(errW(cmd), "watch: "+msg)
					errs = append(errs, msg)
				}
				// Whatever this cycle did, the next retry is an interval after
				// it: a retry never comes sooner than that after any cycle.
				defer func() { retry = shareRetryAt(blocked, time.Now()) }()
				defer func() {
					if statusDir == "" {
						return
					}
					st := watchStatus{
						Name:           statusName,
						Generation:     appliedGen,
						RosterSHA256:   appliedSHA,
						OK:             len(errs) == 0,
						Error:          strings.Join(errs, "; "),
						ClosedSessions: closed,
					}
					if err := writeStatus(statusDir, st); err != nil {
						fmt.Fprintf(errW(cmd), "watch: could not write the status file: %v\n", err)
					}
				}()

				unlock, err := lockRun()
				if err != nil {
					fail("could not take the run lock: %v", err)
					return
				}
				defer unlock()

				// An overlay that does not read fails here, before anything is
				// applied: the last good state — revocations included — keeps
				// serving, rather than git alone.
				e, err := loadEffective(cmd, c, c.Classifier())
				if err != nil {
					if reapply != "" && prev != nil {
						fail("not applied, kept last good state, and applied it again %s: %v", reapply, err)
						n, err := applyRoster(ctx, cmd, c, prev, nil)
						blocked = keepBlocked(blocked, n)
						if err != nil && !errors.Is(err, errRefusals) {
							fail("re-applying the last good state: %v", err)
							return
						}
						wake = prev.NextShareExpiry(time.Now())
						return
					}
					fail("not applied, kept last good state: %v", err)
					return
				}
				warnOverlay(cmd, e)
				n, err := applyRoster(ctx, cmd, c, e.Roster, e.Skipped)
				blocked = keepBlocked(blocked, n)
				if err != nil {
					if !errors.Is(err, errRefusals) {
						fail("not applied, kept last good state: %v", err)
						return
					}
					// Everything but the refused entries was applied, so this IS
					// the state in force now; carry on to shares and sessions.
					fail("%v", err)
				}
				last := prev
				prev, appliedGen, appliedSHA = e.Roster, e.Merged.Generation, e.RosterSHA256
				wake = prev.NextShareExpiry(time.Now())

				if reloadSmb {
					if _, err := smbconf.Apply(ctx, smbConfPath, c.Paths.Home, c.Paths.Groups, c.Paths.Views, e.Roster.Groups, run.Exec{}, true); err != nil {
						fail("smb.conf/reload failed: %v", err)
					}
					// After apply, so a client that reconnects at once already
					// gets the new groups. Done even if the reload failed: the
					// memberships changed regardless.
					var failed []string
					closed, failed, err = closeNarrowed(ctx, sessions, last, e.Roster, pending)
					pending = failed
					if len(closed) > 0 {
						cmd.Printf("watch: closed the SMB sessions of %s, whose access narrowed\n", strings.Join(closed, ", "))
					}
					if err != nil {
						fail("closing SMB sessions (retried next cycle): %v", err)
					}
				}
			}

			cmd.Println("watch: initial apply")
			cycle("")

			// usersync.yaml is watched too, and reloaded in place. A ConfigMap
			// updates both files at once, and a config change read only at start
			// would wait for the next restart while looking applied — as
			// `legacy_views: false` did (usersync#13). With the default config
			// (no file) there is nothing to watch.
			cfgPath := c.Path()
			last, lastCfg := fileSig(rosterPath), fileSig(cfgPath)
			// The overlay too: it is the fast path, and a poll that missed it would
			// make an urgent revocation wait for the next roster change. Its path
			// is re-read from c each tick, since a config reload may move it.
			ovPath := c.Overlay
			lastOv := fileSig(ovPath)
			// The otel section as written, to tell a real change from the
			// defaults Build filled into c.Otel at start.
			var otelAsRead config.OtelConfig
			if cfgPath != "" {
				if raw, err := config.ReadFromFile(cfgPath); err == nil {
					otelAsRead = raw.Otel
				}
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-ticker.C:
					changed := false
					if cfgPath != "" {
						if sig := fileSig(cfgPath); sig != lastCfg {
							lastCfg = sig
							if otelChanged, err := reloadConfig(cmd, c, &otelAsRead); err != nil {
								if errors.Is(err, errModeChanged) {
									return err
								}
								fmt.Fprintf(errW(cmd), "watch: config not reloaded, kept last good config: %v\n", err)
							} else {
								cmd.Println("watch: config changed")
								if otelChanged {
									fmt.Fprintln(errW(cmd), "watch: the otel section changed; it takes effect on restart")
								}
								changed = true
							}
						}
					}
					if sig := fileSig(rosterPath); sig != last {
						last = sig
						cmd.Println("watch: roster changed")
						changed = true
					}
					if c.Overlay != ovPath {
						ovPath, lastOv = c.Overlay, fileSig(c.Overlay)
						changed = true
					} else if sig := fileSig(ovPath); sig != lastOv {
						lastOv = sig
						cmd.Println("watch: overlay changed")
						changed = true
					}
					reapply := ""
					now := time.Now()
					if due(wake, now) {
						cmd.Println("watch: a share's loan ended")
						reapply, changed = "for a share that ended", true
					} else if due(retry, now) {
						cmd.Printf("watch: retrying %d blocked share(s) or folder(s)\n", blocked)
						reapply, changed = "to retry blocked shares and folders", true
					}
					if changed {
						cycle(reapply)
					}
				}
			}
		}),
	}
}

// shareRetryInterval is how often `watch` cycles again while a share is left
// blocked (usersync#39). What unblocks one — a folder made, files moved out of
// the mountpoint — is not a change to any file watch polls, so without this it
// would wait for the next roster change or a restart. A retry is the normal
// cycle run again, which looks at the two ends of each declared share and at
// nothing that grows with the files in them; with nothing changed, the rest of
// it finds nothing to do.
const shareRetryInterval = time.Minute

// shareRetryAt is when to cycle again for blocked shares after a cycle that
// ended at end and left blocked of them blocked: one shareRetryInterval later,
// or never (the zero time) when none is.
func shareRetryAt(blocked int, end time.Time) time.Time {
	if blocked == 0 {
		return time.Time{}
	}
	return end.Add(shareRetryInterval)
}

// keepBlocked is the blocked count after a cycle whose apply reported n: n, or
// the count from before when the apply stopped before running anything (-1) —
// a cycle that learnt nothing about the shares does not end their retries.
func keepBlocked(before, n int) int {
	if n < 0 {
		return before
	}
	return n
}

// due reports whether the moment at has come by now; the zero time never does.
func due(at, now time.Time) bool {
	return !at.IsZero() && !now.Before(at)
}

// errModeChanged stops watch: a config that leaves manage mode is not one watch
// can keep running under, so it exits and the supervisor starts what the new
// mode calls for.
var errModeChanged = errors.New("watch: mode is no longer manage; exiting so it restarts under the new config")

// reloadConfig reads usersync.yaml again, the way the process did at start
// (defaults, validation, the command line's overrides), and swaps it into c,
// which every later cycle reads. A config that does not load leaves c as it was.
// The otel section is the exception: its pipeline was built at start, so c keeps
// the running one, and otelChanged reports a change to it against otelAsRead —
// the section as last written, not c.Otel, which Build filled with defaults —
// so the caller can say a restart is needed, once per change.
func reloadConfig(cmd *xli.Command, c *config.Config, otelAsRead *config.OtelConfig) (otelChanged bool, err error) {
	nc, err := config.ReadFromFile(c.Path())
	if err != nil {
		return false, err
	}
	if err := nc.Evaluate(); err != nil {
		return false, err
	}
	if err := applyCommonFlags(cmd, nc); err != nil {
		return false, err
	}
	if err := requireManageMode(nc, "watch"); err != nil {
		return false, fmt.Errorf("%w: %v", errModeChanged, err)
	}
	if !reflect.DeepEqual(nc.Otel, *otelAsRead) {
		otelChanged = true
		*otelAsRead = nc.Otel
	}
	nc.Otel = c.Otel
	*c = *nc
	return otelChanged, nil
}

// fileSig is a cheap change signature: mtime + size of a file, following
// symlinks (a ConfigMap swap repoints the file to a new inode with a new mtime,
// so this changes). An unreadable file returns a distinct value, so its later
// reappearance reads as a change.
func fileSig(path string) string {
	if path == "" {
		return ""
	}
	fi, err := os.Stat(path)
	if err != nil {
		return "missing"
	}
	return fmt.Sprintf("%d:%d", fi.ModTime().UnixNano(), fi.Size())
}

// rosterFilePath resolves the roster path from --roster, matching loadRoster.
func rosterFilePath(cmd *xli.Command) string {
	if p, ok := flg.Get[string](cmd, "roster"); ok && p != "" {
		return p
	}
	return "roster.yaml"
}
