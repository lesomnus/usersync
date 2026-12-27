package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lesomnus/usersync/internal/cmd/config"
	"github.com/lesomnus/usersync/internal/reconcile"
	"github.com/lesomnus/usersync/internal/run"
	"github.com/lesomnus/usersync/internal/samba"
	"github.com/lesomnus/xli"
)

// watch reloads usersync.yaml in place. Before, it read it only at start, and a
// change (legacy_views: false) waited for a restart while looking applied.
func TestReloadConfig(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "usersync.yaml")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	base := "paths: { home: /srv/h, groups: /srv/g, views: /srv/v }\n"
	write(base)
	c, err := config.ReadFromFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Evaluate(); err != nil {
		t.Fatal(err)
	}
	cmd := &xli.Command{}
	otelAsRead := c.Otel
	// What Build does at start: fill the running section with defaults. A reload
	// must not read that as a change to the file.
	if _, _, err := c.Otel.Build(t.Context()); err != nil {
		t.Fatal(err)
	}

	// A change is swapped in.
	moved := "paths: { home: /srv/h, groups: /srv/g, views: /srv/v2 }\n"
	write(moved)
	if otelChanged, err := reloadConfig(cmd, c, &otelAsRead); err != nil {
		t.Fatalf("reload: %v", err)
	} else if otelChanged {
		t.Error("an unchanged otel section was reported as changed")
	}
	if l := c.ViewLayout(); l.Views != "/srv/v2" {
		t.Fatalf("the new paths.views did not take: %+v", l)
	}
	if c.Path() != p {
		t.Errorf("path = %q; want %q", c.Path(), p)
	}

	// One that does not load leaves the last good config.
	write(moved + "moode: audit\n")
	if _, err := reloadConfig(cmd, c, &otelAsRead); err == nil {
		t.Fatal("a config with an unknown key was reloaded")
	}
	write("paths: { home: /srv/h, groups: /srv/g, views: /srv/g/v }\n")
	if _, err := reloadConfig(cmd, c, &otelAsRead); err == nil {
		t.Fatal("an invalid config was reloaded")
	}
	if c.Paths.Views != "/srv/v2" {
		t.Fatalf("a rejected reload changed the config: %+v", c.Paths)
	}

	// Leaving manage mode stops watch.
	write(base + "mode: audit\n")
	if _, err := reloadConfig(cmd, c, &otelAsRead); !errors.Is(err, errModeChanged) {
		t.Fatalf("reload into audit = %v; want errModeChanged", err)
	}
	if c.Mode == "audit" {
		t.Fatal("the audit config was swapped in")
	}

	// A real change to the otel section is reported once.
	write(base + "otel: { enabled: false }\n")
	if otelChanged, err := reloadConfig(cmd, c, &otelAsRead); err != nil || !otelChanged {
		t.Fatalf("otel change: changed=%v err=%v", otelChanged, err)
	}
	write(base + "otel: { enabled: false }\n# touched\n")
	if otelChanged, err := reloadConfig(cmd, c, &otelAsRead); err != nil || otelChanged {
		t.Fatalf("same otel again: changed=%v err=%v", otelChanged, err)
	}
}

func TestWriteStatus(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "status")
	st := watchStatus{Name: "usersync-smb", Generation: 42, RosterSHA256: "abc", At: "2026-12-12T15:00:00+09:00", OK: true}
	if err := writeStatus(dir, st); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "usersync-smb.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "name": "usersync-smb",
  "generation": 42,
  "roster_sha256": "abc",
  "at": "2026-12-12T15:00:00+09:00",
  "ok": true,
  "error": "",
  "closed_sessions": []
}
`
	if string(b) != want {
		t.Errorf("status =\n%s\nwant\n%s", b, want)
	}

	// A failed cycle overwrites it in place, and leaves no temp file behind.
	st.OK, st.Error, st.ClosedSessions = false, "boom", []string{"carol"}
	if err := writeStatus(dir, st); err != nil {
		t.Fatal(err)
	}
	var got watchStatus
	b, _ = os.ReadFile(filepath.Join(dir, "usersync-smb.json"))
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.OK || got.Error != "boom" || !slices.Equal(got.ClosedSessions, []string{"carol"}) {
		t.Errorf("status = %+v", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("directory holds %d entries; want only the status file", len(entries))
	}
	if fi, _ := os.Stat(filepath.Join(dir, "usersync-smb.json")); fi.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v", fi.Mode())
	}
}

func TestValidStatusName(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, "a\nb"} {
		if validStatusName(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := validStatusName("usersync-smb"); err != nil {
		t.Error(err)
	}
}

// closeNarrowed asks smbd for the sessions and shuts down exactly the children
// serving users whose access shrank — not those who only gained, and nothing on
// the first cycle.
func TestCloseNarrowed(t *testing.T) {
	sessions := `{"sessions": {
	  "1": {"server_id": {"pid": "101"}, "username": "carol"},
	  "2": {"server_id": {"pid": "102"}, "username": "bob"},
	  "3": {"server_id": {"pid": "103"}, "username": "dave"},
	  "4": {"server_id": {"pid": "104"}, "username": "alice"}}}`
	newFake := func() *run.Fake {
		return &run.Fake{Handler: func(_, name string, args ...string) (string, error) {
			if name == "smbstatus" {
				return sessions, nil
			}
			return "", nil
		}}
	}
	git := testEffective(t, testGit, "").Roster
	next := testEffective(t, testGit, testOverlay).Roster

	// First cycle: no previous state, nothing is closed and smbd is not asked.
	fake := newFake()
	closed, failed, err := closeNarrowed(t.Context(), samba.NewSessions(fake), nil, next, nil)
	if err != nil || closed != nil || failed != nil || len(fake.Calls) != 0 {
		t.Fatalf("first cycle: closed %v failed %v err %v calls %v", closed, failed, err, fake.Commands())
	}

	// carol was removed from team-a and dave disabled; bob only gained.
	fake = newFake()
	closed, failed, err = closeNarrowed(t.Context(), samba.NewSessions(fake), git, next, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(closed, []string{"carol", "dave"}) || len(failed) != 0 {
		t.Errorf("closed = %v, failed = %v", closed, failed)
	}
	want := []string{"smbstatus --json", "smbcontrol 101 shutdown", "smbcontrol 103 shutdown"}
	if !slices.Equal(fake.Commands(), want) {
		t.Errorf("commands = %v; want %v", fake.Commands(), want)
	}

	// Nothing changed, but alice is pending from a failed attempt: retried.
	fake = newFake()
	closed, _, err = closeNarrowed(t.Context(), samba.NewSessions(fake), next, next, []string{"alice"})
	if err != nil || !slices.Equal(closed, []string{"alice"}) {
		t.Errorf("pending retry: closed %v, err %v", closed, err)
	}

	// A failure is returned as pending for the next cycle.
	fake = &run.Fake{Handler: func(_, name string, args ...string) (string, error) {
		if name == "smbstatus" {
			return sessions, nil
		}
		return "", errors.New("Can't send")
	}}
	_, failed, err = closeNarrowed(t.Context(), samba.NewSessions(fake), git, next, nil)
	if err == nil || !slices.Equal(failed, []string{"carol", "dave"}) {
		t.Errorf("failed = %v, err = %v", failed, err)
	}
}

// Blocked shares are retried one interval after the cycle that left them, and
// not at all once none is (usersync#39). Every cycle — a file change too —
// pushes the retry an interval past itself, so retries never come closer than
// that to any cycle.
func TestShareRetrySchedule(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	if got := shareRetryAt(0, t0); !got.IsZero() {
		t.Errorf("nothing blocked: retry at %s; want never", got)
	}
	retry := shareRetryAt(2, t0)
	if want := t0.Add(time.Minute); !retry.Equal(want) || shareRetryInterval != time.Minute {
		t.Errorf("retry at %s; want %s", retry, want)
	}
	for _, tc := range []struct {
		at   time.Time
		want bool
	}{
		{t0.Add(59 * time.Second), false},
		{t0.Add(time.Minute), true},
		{t0.Add(time.Hour), true},
	} {
		if got := due(retry, tc.at); got != tc.want {
			t.Errorf("due at %s = %v; want %v", tc.at, got, tc.want)
		}
	}
	if due(time.Time{}, t0.Add(100*365*24*time.Hour)) {
		t.Error("the zero time came due")
	}

	// A change 30s in cycles, still blocked: the retry moves to a minute after
	// it, not the minute after t0.
	retry = shareRetryAt(2, t0.Add(30*time.Second))
	if due(retry, t0.Add(time.Minute)) || !due(retry, t0.Add(90*time.Second)) {
		t.Errorf("after a change cycle the retry is at %s", retry)
	}
}

// A cycle that stopped before running any action learnt nothing about the
// shares, and keeps their retries; one that ran says how many are blocked now.
func TestKeepBlocked(t *testing.T) {
	for _, tc := range []struct{ before, n, want int }{
		{2, -1, 2},
		{0, -1, 0},
		{2, 0, 0},
		{0, 3, 3},
	} {
		if got := keepBlocked(tc.before, tc.n); got != tc.want {
			t.Errorf("keepBlocked(%d,%d) = %d; want %d", tc.before, tc.n, got, tc.want)
		}
	}
}

// Blocked is what a run left unmounted: each share-blocked notice, and each
// mount that failed. A mount that worked, an unmount, or a failure elsewhere
// is not.
func TestSharesLeftBlocked(t *testing.T) {
	boom := errors.New("boom")
	actions := []reconcile.Action{
		{Kind: reconcile.ShareBlocked, Name: "b/x"},
		{Kind: reconcile.CreateShareSource, Name: "a/p"},
		{Kind: reconcile.MountShare, Name: "b/p"},
		{Kind: reconcile.MountShare, Name: "b/q"},
		{Kind: reconcile.UnmountShare, Name: "b/old"},
		{Kind: reconcile.CreateUser, Name: "alice"},
	}
	results := []error{nil, boom, boom, nil, boom, boom}
	if got := sharesLeftBlocked(actions, results); got != 2 {
		t.Errorf("sharesLeftBlocked = %d; want 2 (one notice, one failed mount)", got)
	}
	if got := sharesLeftBlocked(actions[2:4], []error{nil, nil}); got != 0 {
		t.Errorf("all mounted: %d blocked", got)
	}

	// A declared folder left undone is retried the same way (usersync#54).
	folders := []reconcile.Action{
		{Kind: reconcile.FolderBlocked, Name: "public/x"},
		{Kind: reconcile.EnsureFolder, Name: "public/p"},
		{Kind: reconcile.EnsureFolder, Name: "public/q"},
	}
	if got := sharesLeftBlocked(folders, []error{nil, boom, nil}); got != 2 {
		t.Errorf("folders left undone = %d; want 2 (one notice, one that failed)", got)
	}
}
