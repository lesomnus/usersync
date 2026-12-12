package samba

import (
	"errors"
	"slices"
	"testing"

	"github.com/lesomnus/usersync/internal/run"
)

// Trimmed from a real `smbstatus --json` (Samba 4.22, Debian trixie) with two
// clients connected: carol and bob, each on its own smbd child.
const smbstatusJSON = `{"timestamp": "2026-12-12T11:59:10.693413+0000", "version": "4.22.11-Debian-4.22.11+dfsg-0+deb13u2", "smb_conf": "/etc/samba/smb.conf",
 "sessions": {
  "4057392031": {"session_id": "4057392031", "server_id": {"pid": "40", "task_id": "0", "vnn": "4294967295", "unique_id": "8939628218595593177"}, "uid": 1001, "gid": 1001, "username": "bob", "groupname": "bob", "remote_machine": "127.0.0.1"},
  "3079377616": {"session_id": "3079377616", "server_id": {"pid": "39", "task_id": "0", "vnn": "4294967295", "unique_id": "7173075329062573666"}, "uid": 1000, "gid": 1000, "username": "carol", "groupname": "carol", "remote_machine": "127.0.0.1"},
  "11": {"session_id": "11", "server_id": {"pid": 41}, "username": "WORKGROUP\\carol"}},
 "tcons": {}, "open_files": {}}`

func TestParseSessions(t *testing.T) {
	got, err := parseSessions(smbstatusJSON)
	if err != nil {
		t.Fatal(err)
	}
	want := []Session{{"bob", 40}, {"carol", 39}, {"carol", 41}}
	if !slices.Equal(got, want) {
		t.Errorf("= %v; want %v", got, want)
	}
	if got, err := parseSessions(`{"sessions": {}}`); err != nil || len(got) != 0 {
		t.Errorf("no sessions = %v, %v", got, err)
	}
	if _, err := parseSessions(`not json`); err == nil {
		t.Error("garbage parsed")
	}
}

func TestCloseUsers(t *testing.T) {
	fake := &run.Fake{Handler: func(_, name string, args ...string) (string, error) {
		if name == "smbstatus" {
			return smbstatusJSON, nil
		}
		return "", nil
	}}
	closed, failed, err := CloseUsers(t.Context(), NewSessions(fake), []string{"carol", "dave"})
	if err != nil {
		t.Fatal(err)
	}
	// dave had no session: nothing closed, so not reported as closed.
	if !slices.Equal(closed, []string{"carol"}) || len(failed) != 0 {
		t.Errorf("closed = %v, failed = %v", closed, failed)
	}
	want := []string{"smbstatus --json", "smbcontrol 39 shutdown", "smbcontrol 41 shutdown"}
	if got := fake.Commands(); !slices.Equal(got, want) {
		t.Errorf("commands = %v; want %v", got, want)
	}
}

func TestCloseUsersNothingToDo(t *testing.T) {
	fake := &run.Fake{}
	if closed, failed, err := CloseUsers(t.Context(), NewSessions(fake), nil); closed != nil || failed != nil || err != nil {
		t.Errorf("= %v %v %v", closed, failed, err)
	}
	if len(fake.Calls) != 0 {
		t.Errorf("ran %v with no one to close", fake.Commands())
	}
}

func TestCloseUsersReportsFailures(t *testing.T) {
	fake := &run.Fake{Handler: func(_, name string, args ...string) (string, error) {
		if name == "smbstatus" {
			return smbstatusJSON, nil
		}
		if args[0] == "41" {
			return "", errors.New("Can't find pid 41")
		}
		return "", nil
	}}
	closed, failed, err := CloseUsers(t.Context(), NewSessions(fake), []string{"carol", "bob"})
	if err == nil {
		t.Error("a failed close was not an error")
	}
	// carol still has a session open: she is failed, not closed.
	if !slices.Equal(closed, []string{"bob"}) || !slices.Equal(failed, []string{"carol"}) {
		t.Errorf("closed = %v, failed = %v", closed, failed)
	}

	fake = &run.Fake{Handler: func(string, string, ...string) (string, error) { return "", errors.New("no smbd") }}
	if _, failed, err := CloseUsers(t.Context(), NewSessions(fake), []string{"bob"}); err == nil || !slices.Equal(failed, []string{"bob"}) {
		t.Errorf("smbstatus failing = %v, %v", failed, err)
	}
}

func TestCloseRefusesLowPID(t *testing.T) {
	fake := &run.Fake{}
	for _, pid := range []int{0, 1, -5} {
		if err := NewSessions(fake).Close(t.Context(), Session{User: "x", PID: pid}); err == nil {
			t.Errorf("pid %d accepted", pid)
		}
	}
	if len(fake.Calls) != 0 {
		t.Errorf("ran %v", fake.Commands())
	}
}
