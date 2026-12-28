package cli

import (
	"path/filepath"
	"regexp"
	"testing"
)

// The controller refuses connections while it compacts its database, so serve first says that it does
// and how large the file is. A missing certificate ends the command right after.
func TestFleetServeSaysItCompactsTheDatabase(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.pem")
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = runFleet([]string{"serve", filepath.Join(dir, "state"), "127.0.0.1:0", missing, missing})
	})
	if code != 1 || err == nil {
		t.Fatalf("serve without a certificate = %d, %v", code, err)
	}
	if !regexp.MustCompile(`^Compacting the fleet database \([0-9.]+ [KM]B\)…\n$`).MatchString(out) {
		t.Errorf("stderr = %q, want the line about compacting with the size", out)
	}
}
