package cmd

import (
	"testing"

	"github.com/lesomnus/usersync/internal/reconcile"
)

// NSS-only is the web pod's contract: it converges /etc/passwd and group
// memberships and reports problems, but never runs an action that mutates state
// the SMB server owns. This pins exactly which kinds survive the filter — a new
// action kind is dropped by default, which is the safe side for "do not touch
// shared state", and adding one that SHOULD run here means updating this test.
//
// SetGroupReaders is kept, and it is the one kind whose place here has to be
// argued: a reader view is a mount, and a mount exists only in the namespace
// that made it. The SMB server cannot make this pod's views, so leaving it out
// would mean readers can see the folder over SMB and not over the web. Share
// mounts (usersync#35) are kept for the same reason, and so is making a `create`
// share's folder, which the mount needs (usersync#39).
func TestNSSOnlyActionsKeepsPosixDropsShared(t *testing.T) {
	kept := []reconcile.Kind{
		reconcile.CreateGroup, reconcile.SetGroupAdmins, reconcile.SetGroupReaders,
		reconcile.CreateUser, reconcile.CreateUserDisabled, reconcile.UpdateUserGroups,
		reconcile.RefuseGroup, reconcile.OrphanGroup,
		reconcile.RefuseUser, reconcile.OrphanUser, reconcile.ReservedPresent,
		reconcile.MountShare, reconcile.UnmountShare, reconcile.ShareBlocked,
		reconcile.CreateShareSource,
	}
	dropped := []reconcile.Kind{
		reconcile.AddSmb, reconcile.EnableUser,
		reconcile.DisableUser, reconcile.EnsureHome, reconcile.SetUserQuota,
		reconcile.ClearUserQuota,
		// A declared folder is a directory on the shared tree, as a group
		// folder is: the SMB server's to make, and to report (usersync#54).
		reconcile.EnsureFolder, reconcile.FolderBlocked,
	}

	var in []reconcile.Action
	for _, k := range append(append([]reconcile.Kind{}, kept...), dropped...) {
		in = append(in, reconcile.Action{Kind: k, Name: "x"})
	}

	got := map[reconcile.Kind]bool{}
	for _, a := range nssOnlyActions(in) {
		got[a.Kind] = true
	}
	for _, k := range kept {
		if !got[k] {
			t.Errorf("%s was dropped; NSS-only must keep POSIX/notice actions", k)
		}
	}
	for _, k := range dropped {
		if got[k] {
			t.Errorf("%s survived; NSS-only must leave SMB/folder/quota to the SMB server", k)
		}
	}
}
