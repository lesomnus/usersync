package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lesomnus/usersync/internal/roster"
	"github.com/lesomnus/usersync/internal/samba"
)

// watchStatus is what `watch --status-dir` writes after every cycle, to
// <dir>/<name>.json (usersync#36).
//
// It exists for the overlay's writer. darak changes access by writing the
// overlay and bumping its generation; the generation in each pod's status file
// is how it learns that THIS pod has applied that write — "web ✓ · SMB ✓ ·
// sessions closed ✓" — instead of assuming so. One file per watcher, named by
// --status-name, so the web pod and the SMB pod can share a directory.
//
// It is written whether the cycle succeeded or not, and on failure Generation
// and RosterSHA256 stay those of the state still in force: a failed cycle has
// not applied the new generation, and reporting it would tell the writer a
// revocation took effect when it did not.
type watchStatus struct {
	Name string `json:"name"`
	// Generation is the overlay generation of the effective roster in force;
	// 0 when none has been applied, or there is no overlay.
	Generation   uint64 `json:"generation"`
	RosterSHA256 string `json:"roster_sha256"`
	At           string `json:"at"` // RFC 3339, when the cycle ended
	OK           bool   `json:"ok"`
	Error        string `json:"error"`
	// ClosedSessions are the users whose SMB sessions this cycle ended because
	// their access shrank (--reload-smb only).
	ClosedSessions []string `json:"closed_sessions"`
}

// validStatusName keeps --status-name a plain file name in --status-dir.
func validStatusName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || hasControl(name) {
		return fmt.Errorf("watch: --status-name %q must be a plain file name", name)
	}
	return nil
}

func hasControl(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
}

// writeStatus writes s to <dir>/<s.Name>.json atomically: a temp file in the
// same directory, then a rename over the old one, so a reader polling the file
// sees the previous status or this one, never half of either.
func writeStatus(dir string, s watchStatus) error {
	if s.ClosedSessions == nil {
		s.ClosedSessions = []string{}
	}
	if s.At == "" {
		s.At = time.Now().Format(time.RFC3339)
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+s.Name+".json.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // a no-op once renamed
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	// Readable by the other pod's reader; it holds nothing secret.
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, s.Name+".json"))
}

// closeNarrowed ends the SMB sessions of everyone whose access is narrower in
// next than in prev (roster.NarrowedUsers), plus pending: users a previous
// cycle failed to close, who are still holding access they no longer have.
//
// smbd fixes a user's groups at session setup, so without this a member removed
// from a team keeps its folder over an open session until the client happens
// to reconnect — a revocation in the roster and not on the wire. Ending the
// session makes the client reconnect, and the new session gets the new groups.
// Only narrowing counts: a grant is picked up by the next session anyway, and
// interrupting someone to give them more is not worth the interruption.
//
// It returns the users whose sessions were ended and those it failed to end,
// which the caller passes back as pending next time.
func closeNarrowed(ctx context.Context, s samba.Sessions, prev, next *roster.Roster, pending []string) (closed, failed []string, err error) {
	users := slices.Clone(pending)
	if prev != nil {
		users = append(users, roster.NarrowedUsers(prev, next)...)
	}
	slices.Sort(users)
	users = slices.Compact(users)
	return samba.CloseUsers(ctx, s, users)
}
