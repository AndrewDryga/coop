package config

import (
	"os"
	"testing"
	"time"
)

func TestSweepHostLocks(t *testing.T) {
	cfg := Config{ConfigDir: t.TempDir()}
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	for _, name := range []string{"ref", "session", "loop", "desktop-build"} {
		release, _, err := cfg.TryLock(name, "held")
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		held, _ := cfg.lockPath(name, "held")
		if err := os.Chtimes(held, old, old); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"old", "young"} {
			unlock, _, err := cfg.TryLock(name, key)
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			path, _ := cfg.lockPath(name, key)
			if key == "old" {
				if err := os.Chtimes(path, old, old); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if got := cfg.SweepHostLocks(now); got != 3 {
		t.Fatalf("removed %d", got)
	}
	for _, name := range []string{"ref", "session", "loop", "desktop-build"} {
		for _, key := range []string{"old", "held", "young"} {
			path, _ := cfg.lockPath(name, key)
			_, err := os.Stat(path)
			if os.IsNotExist(err) != (key == "old" && name != "desktop-build") {
				t.Fatalf("%s %s: %v", name, key, err)
			}
		}
	}
}
