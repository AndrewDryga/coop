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
	cfg, repo := secretStoreConfig(t), secretStoreRepo(t)
	if _, err := SaveSecret(cfg, repo, "GH_TOKEN", []string{"api.github.com"}, []byte("ghp_value_12345"), false); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for _, runID := range []string{strings.Repeat("a", 32), strings.Repeat("b", 32)} {
		run := &brokerUsage{file: secretUsageFile, runID: runID, dir: dir, names: map[string]string{"GH_TOKEN": "GH_TOKEN"}}
		writeBrokerUsage(t, dir, runID, 2, 0, at)
		run.merge()
		run.merge() // nothing new
		writeBrokerUsage(t, dir, runID, 5, 1, at.Add(time.Minute))
		run.merge()
		writeBrokerUsage(t, dir, strings.Repeat("c", 32), 99, 99, at) // another run's file
		run.merge()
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

func TestSecretUsageKeepsUseByTheHour(t *testing.T) {
	start := time.Date(2026, 12, 21, 10, 40, 0, 0, time.UTC)
	hours := addHour(nil, start, 2, 0)
	hours = addHour(hours, start.Add(10*time.Minute), 1, 1)
	hours = addHour(hours, start.Add(2*time.Hour), 4, 0)
	if len(hours) != 2 || hours[0].Uses != 3 || hours[0].Refused != 1 || hours[1].Uses != 4 {
		t.Fatalf("hours = %+v, want the first hour's 3 uses and 1 refusal, then 4 uses", hours)
	}
	if want := start.Truncate(time.Hour); !hours[0].At.Equal(want) {
		t.Fatalf("first hour starts at %v, want %v", hours[0].At, want)
	}
	// An hour past the record's length leaves: the near miss is a record that only grows.
	hours = addHour(hours, start.Add(secretUsageHours*time.Hour), 1, 0)
	if len(hours) != 2 || hours[0].Uses != 4 {
		t.Fatalf("hours = %+v, want the oldest hour dropped", hours)
	}
}
