// Test Terabox filesystem interface
package terabox_test

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
)

// TestIntegration runs integration tests against the remote.
//
// It needs a real (throwaway) account configured as the remote
// TestTerabox: and is run with
//
//	go test ./backend/terabox -remote TestTerabox: -v -timeout 90m
//
// Without -remote, fstests would fail looking for a configured remote
// (and for the rclone source tree), so skip instead.
func TestIntegration(t *testing.T) {
	if *fstest.RemoteName == "" {
		t.Skip("Skipping integration tests: no -remote given (see docs/terabox.md)")
	}
	remote, _, _ := strings.Cut(*fstest.RemoteName, ":")
	// fstests logs and passes when the remote isn't configured, which
	// looks like success; fail instead.
	if env := os.Getenv("RCLONE_CONFIG"); env != "" {
		_ = config.SetConfigPath(env)
	}
	configfile.Install()
	if !slices.Contains(config.FileSections(), remote) {
		t.Fatalf("remote %q is not in the rclone config file %q: create it with rclone config (see docs/terabox.md)", remote, config.GetConfigPath())
	}
	fstests.Run(t, &fstests.Opt{
		RemoteName: *fstest.RemoteName,
		NilObject:  (*terabox.Object)(nil),
	})
}
