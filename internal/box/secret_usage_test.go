package box

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/networkgateway"
)

func writeBrokerUsage(t *testing.T, dir, runID string, uses, refused int64, at time.Time) {
	t.Helper()
	data, _ := json.Marshal(networkgateway.NativeSecretUsage{Version: 1, RunID: runID,
		Secrets: map[string]networkgateway.SecretUsage{"GH_TOKEN": {Uses: uses, Refused: refused, LastUse: at, LastRefused: at}}})
	if err := os.WriteFile(filepath.Join(dir, networkgateway.NativeUsageFile), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A run folds only its broker's new counts into the machine's usage, however often it merges, and a
// removed secret starts again from nothing.
func TestRunUsageFoldsIntoTheMachinesCounts(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := secretStoreConfig(t)
	if _, err := SaveSecret(cfg, "GH_TOKEN", []string{"api.github.com"}, []byte("ghp_value_12345")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for _, runID := range []string{strings.Repeat("a", 32), strings.Repeat("b", 32)} {
		run := &nativeRun{runID: runID, usageDir: dir, secrets: []nativeRunSecret{{name: "GH_TOKEN"}}}
		writeBrokerUsage(t, dir, runID, 2, 0, at)
		run.mergeUsage()
		run.mergeUsage() // nothing new
		writeBrokerUsage(t, dir, runID, 5, 1, at.Add(time.Minute))
		run.mergeUsage()
		writeBrokerUsage(t, dir, strings.Repeat("c", 32), 99, 99, at) // another run's file
		run.mergeUsage()
	}
	got := SecretUsage()["GH_TOKEN"]
	if got.Uses != 10 || got.Refused != 2 || !got.LastUse.Equal(at.Add(time.Minute)) {
		t.Fatalf("usage = %+v, want two runs of 5 uses and 1 refusal", got)
	}
	listed, err := ListSecrets(cfg)
	if err != nil || len(listed) != 1 || listed[0].Usage.Uses != 10 {
		t.Fatalf("listed = %+v, %v", listed, err)
	}
	if _, err := RemoveSecret(cfg, "GH_TOKEN"); err != nil {
		t.Fatal(err)
	}
	if got := SecretUsage()["GH_TOKEN"]; got.Uses != 0 {
		t.Fatalf("a removed secret kept its usage: %+v", got)
	}
}
