package samba

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/lesomnus/usersync/internal/run"
)

// Session is one authenticated SMB session and the smbd process serving it.
type Session struct {
	User string
	PID  int
}

// Sessions is the live side of smbd: who is connected now, and ending a
// connection so the client comes back with a fresh token.
//
// It exists because smbd resolves a user's groups ONCE, at session setup, and
// keeps them for as long as the connection lives. A member taken out of a team
// keeps reaching its folder over a session opened before the change — for days,
// with a client that never disconnects. Revoking access on the server is only a
// revocation once that session is gone (usersync#36).
type Sessions interface {
	// List returns the current sessions.
	List(ctx context.Context) ([]Session, error)
	// Close ends the smbd process serving s. The client reconnects on its own and
	// authenticates again, which is when the new groups take effect.
	Close(ctx context.Context, s Session) error
}

// NewSessions returns the smbstatus/smbcontrol-backed implementation.
//
// The mechanism, and why it is this one (checked against the Samba the
// smb-server image ships, Debian trixie's 4.22):
//
//   - `smbstatus --json` lists the sessions with their username and the pid of
//     the per-connection smbd child that serves them. JSON rather than the
//     columns of `smbstatus -b`, which pad and truncate.
//   - `smbcontrol <pid> shutdown` asks exactly that child to exit, through
//     smbd's own messaging, so it leaves the way it would on a disconnect:
//     locks, leases and the session record are cleaned up by smbd itself. The
//     other children, and the parent, are not touched.
//   - The alternatives are worse. `smbcontrol smbd kill-client-ip` drops
//     everyone behind the same address (a NAT, a terminal server).
//     `close-share` drops a share for every user. `close-denied-share` only
//     re-checks `valid users`, which a membership change does not alter for a
//     session already holding the old token. SIGTERM to the child would work,
//     but a signal by pid from outside smbd's bookkeeping is the less careful way
//     to do what `shutdown` does.
//
// One TCP connection can in principle carry sessions of several users (it is
// rare; Windows does it for a second credential to the same server). Ending the
// connection ends all of them; the others reconnect transparently, which costs
// them a reconnect and nothing else.
func NewSessions(r run.Runner) Sessions { return &smbstatus{r: r} }

type smbstatus struct{ r run.Runner }

func (s *smbstatus) List(ctx context.Context) ([]Session, error) {
	out, err := s.r.Run(ctx, "", "smbstatus", "--json")
	if err != nil {
		return nil, err
	}
	return parseSessions(out)
}

func (s *smbstatus) Close(ctx context.Context, ses Session) error {
	// Never anything that could be smbd's parent or init: smbstatus only lists
	// the per-connection children, but a pid is a pid, and a bad parse must not
	// turn into "shut down the whole server".
	if ses.PID <= 1 {
		return fmt.Errorf("refusing to signal pid %d", ses.PID)
	}
	_, err := s.r.Run(ctx, "", "smbcontrol", strconv.Itoa(ses.PID), "shutdown")
	return err
}

// parseSessions reads `smbstatus --json`. Only the fields used are decoded, and
// unknown ones are ignored: the document is Samba's, not ours. The pid is a
// string in the 4.x output; a number is accepted too.
func parseSessions(out string) ([]Session, error) {
	var doc struct {
		Sessions map[string]struct {
			Username string `json:"username"`
			ServerID struct {
				PID json.RawMessage `json:"pid"`
			} `json:"server_id"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, fmt.Errorf("parse smbstatus --json: %w", err)
	}
	var ses []Session
	for id, s := range doc.Sessions {
		pid, err := strconv.Atoi(strings.Trim(string(s.ServerID.PID), `"`))
		if err != nil {
			return nil, fmt.Errorf("parse smbstatus --json: session %s: pid %s: %w", id, s.ServerID.PID, err)
		}
		ses = append(ses, Session{User: accountName(s.Username), PID: pid})
	}
	sort.Slice(ses, func(i, j int) bool {
		if ses[i].User != ses[j].User {
			return ses[i].User < ses[j].User
		}
		return ses[i].PID < ses[j].PID
	})
	return ses, nil
}

// accountName strips a `DOMAIN\` prefix, which smbstatus prints once a domain
// is involved, so the name compares with the roster's.
func accountName(s string) string {
	if i := strings.LastIndexByte(s, '\\'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// CloseUsers ends every session of the given users. It returns the users at
// least one of whose sessions it ended, sorted — a user with no session is not
// listed, because nothing was closed for them — and the users it failed to
// close, so the caller can try those again. A process serving two of the users
// is shut down once.
func CloseUsers(ctx context.Context, s Sessions, users []string) (closed, failed []string, err error) {
	if len(users) == 0 {
		return nil, nil, nil
	}
	all, err := s.List(ctx)
	if err != nil {
		return nil, slices.Clone(users), fmt.Errorf("list SMB sessions: %w", err)
	}
	want := map[string]bool{}
	for _, u := range users {
		want[u] = true
	}
	done := map[int]error{}
	ok, bad := map[string]bool{}, map[string]bool{}
	var errs []error
	for _, ses := range all {
		if !want[ses.User] {
			continue
		}
		cerr, seen := done[ses.PID]
		if !seen {
			cerr = s.Close(ctx, ses)
			done[ses.PID] = cerr
			if cerr != nil {
				errs = append(errs, fmt.Errorf("close %s's session (pid %d): %w", ses.User, ses.PID, cerr))
			}
		}
		if cerr != nil {
			bad[ses.User] = true
		} else {
			ok[ses.User] = true
		}
	}
	for u := range ok {
		if !bad[u] {
			closed = append(closed, u)
		}
	}
	for u := range bad {
		failed = append(failed, u)
	}
	sort.Strings(closed)
	sort.Strings(failed)
	return closed, failed, errors.Join(errs...)
}
