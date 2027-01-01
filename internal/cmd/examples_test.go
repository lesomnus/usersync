package cmd

import (
	"path/filepath"
	"testing"

	"github.com/lesomnus/xli/xlitest"
)

// The usersync.yaml and roster.yaml at the root of the repository are the
// files a new operator copies first, and nothing read them: the roster kept
// `users[].groups` after membership moved to `groups[].members`, and declared
// readers while the config had no paths.views. `validate` touches nothing on
// the system, so it is run here over the two files exactly as shipped.
func TestShippedExamplesValidate(t *testing.T) {
	root := filepath.Join("..", "..")
	r := xlitest.Run(t, NewCmdRoot(),
		"--config", filepath.Join(root, "usersync.yaml"),
		"validate", "--roster", filepath.Join(root, "roster.yaml"))
	if r.Err != nil {
		t.Fatalf("the shipped usersync.yaml and roster.yaml do not validate: %v", r.Err)
	}
}
