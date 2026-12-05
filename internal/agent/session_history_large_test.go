package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

const largeSessionHistoryEntries = 256

const (
	largeHistoryHitID       = "11111111-2222-4333-8444-555555555555"
	largeHistoryPersonalID  = "22222222-2222-4333-8444-555555555555"
	largeHistoryWrongCwdID  = "33333333-2222-4333-8444-555555555555"
	largeHistoryMalformedID = "44444444-2222-4333-8444-555555555555"
	largeHistoryExecID      = "55555555-2222-4333-8444-555555555555"
	largeHistoryMissingID   = "99999999-2222-4333-8444-555555555555"
)

func TestSessionLookupLargeHistory(t *testing.T) {
	for _, provider := range Names() {
		t.Run(provider, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir()}
			ws := "/work/large-history/repo"
			seedLargeSessionHistory(t, cfg, provider, config.DefaultProfile, ws, largeHistoryHitID, largeSessionHistoryEntries)
			seedLargeSessionHistory(t, cfg, provider, "personal", ws, largeHistoryPersonalID, 0)
			ag, _ := Get(provider)

			assertLargeHistoryResume(t, ag, cfg, ws, largeHistoryHitID, true)
			assertLargeHistoryResume(t, ag, cfg, ws, largeHistoryMissingID, false)
			assertLargeHistoryResume(t, ag, cfg, ws, largeHistoryWrongCwdID, false)
			assertLargeHistoryResume(t, ag, cfg, ws, largeHistoryMalformedID, false)
			if provider == "codex" {
				assertLargeHistoryResume(t, ag, cfg, ws, largeHistoryExecID, true)
			}
			assertLargeHistoryResume(t, ag, cfg, ws+"-wrong", largeHistoryHitID, false)
			if cmd := ag.StartSession(cfg, largeHistoryMissingID); len(cmd) == 0 || (ag.PresetSessionID() && !slices.Contains(cmd, largeHistoryMissingID)) {
				t.Fatalf("fresh session command = %v, want a runnable command scoped to the new id", cmd)
			}

			cfg.SetActiveProfile(provider, "personal")
			assertLargeHistoryResume(t, ag, cfg, ws, largeHistoryHitID, false)
			assertLargeHistoryResume(t, ag, cfg, ws, largeHistoryPersonalID, true)
			cfg.SetActiveProfile(provider, config.DefaultProfile)
			assertLargeHistoryResume(t, ag, cfg, ws, largeHistoryPersonalID, false)

			if discoverer, ok := ag.(SessionDiscoverer); ok {
				if got := discoverer.SessionIDs(cfg.AgentDir(ag.Name()), ws); !slices.Equal(got, []string{largeHistoryHitID}) {
					t.Fatalf("SessionIDs = %v, want only exact CLI/cwd/account session", got)
				}
			}

			fdBefore := openSessionFDCount()
			for i := range 32 {
				id := largeHistoryHitID
				if i%2 == 1 {
					id = largeHistoryMissingID
				}
				_, _ = ag.Resume(cfg, cfg.AgentDir(ag.Name()), ws, id)
			}
			if fdAfter := openSessionFDCount(); fdBefore >= 0 && fdAfter > fdBefore {
				t.Fatalf("repeated lookups leaked descriptors: before=%d after=%d", fdBefore, fdAfter)
			}
		})
	}
}

func BenchmarkSessionLookupLargeHistory(b *testing.B) {
	for _, provider := range Names() {
		b.Run(provider, func(b *testing.B) {
			cfg := &config.Config{ConfigDir: b.TempDir()}
			ws := "/work/large-history/repo"
			seedLargeSessionHistory(b, cfg, provider, config.DefaultProfile, ws, largeHistoryHitID, largeSessionHistoryEntries)
			ag, _ := Get(provider)
			for _, tc := range []struct {
				name string
				id   string
			}{{"hit", largeHistoryHitID}, {"full-miss", largeHistoryMissingID}} {
				b.Run(tc.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						sessionBenchmarkCommand, sessionBenchmarkResumed = ag.Resume(cfg, cfg.AgentDir(ag.Name()), ws, tc.id)
					}
				})
			}
		})
	}
}

var (
	sessionBenchmarkCommand []string
	sessionBenchmarkResumed bool
)

func assertLargeHistoryResume(t *testing.T, ag Agent, cfg *config.Config, ws, id string, want bool) {
	t.Helper()
	cmd, got := ag.Resume(cfg, cfg.AgentDir(ag.Name()), ws, id)
	if got != want {
		t.Fatalf("Resume(%q, %q) = (%v, %v), want resumed=%v", ws, id, cmd, got, want)
	}
	if got && !slices.Contains(cmd, id) {
		t.Fatalf("resumed command %v does not pin exact id %q", cmd, id)
	}
}

func openSessionFDCount() int {
	for _, root := range []string{"/dev/fd", "/proc/self/fd"} {
		if entries, err := os.ReadDir(root); err == nil {
			return len(entries)
		}
	}
	return -1
}

func largeHistoryID(i int) string {
	return fmt.Sprintf("00000000-0000-4000-8000-%012x", i)
}

func mustWriteSessionHistory(tb testing.TB, path, body string) {
	tb.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		tb.Fatal(err)
	}
}

func seedLargeSessionHistory(tb testing.TB, cfg *config.Config, provider, account, ws, hitID string, entries int) {
	tb.Helper()
	root := cfg.AgentProfileDir(provider, account)
	switch provider {
	case "claude":
		for i := range entries {
			mustWriteSessionHistory(tb, filepath.Join(root, "projects", fmt.Sprintf("foreign-%04d", i), largeHistoryID(i)+".jsonl"), "{}\n")
		}
		project := filepath.Join(root, "projects", ClaudeProjectKey(ws))
		mustWriteSessionHistory(tb, filepath.Join(project, hitID+".jsonl"), "{}\n")
		if err := os.MkdirAll(filepath.Join(project, largeHistoryMalformedID+".jsonl"), 0o700); err != nil {
			tb.Fatal(err)
		}
		mustWriteSessionHistory(tb, filepath.Join(root, "projects", ClaudeProjectKey(ws+"-wrong"), largeHistoryWrongCwdID+".jsonl"), "{}\n")
	case "codex":
		sessions := filepath.Join(root, "sessions", "2026", "07", "16")
		for i := range entries {
			line := codexHistoryLine(largeHistoryID(i), fmt.Sprintf("/work/foreign/%04d", i), "session_meta", "cli")
			mustWriteSessionHistory(tb, filepath.Join(sessions, fmt.Sprintf("rollout-%04d.jsonl", i)), line)
		}
		mustWriteSessionHistory(tb, filepath.Join(sessions, "rollout-hit.jsonl"), codexHistoryLine(hitID, ws, "session_meta", "cli"))
		mustWriteSessionHistory(tb, filepath.Join(sessions, "rollout-wrong-cwd.jsonl"), codexHistoryLine(largeHistoryWrongCwdID, ws+"-wrong", "session_meta", "cli"))
		mustWriteSessionHistory(tb, filepath.Join(sessions, "rollout-malformed.jsonl"), codexHistoryLine(largeHistoryMalformedID, ws, "response_item", "cli"))
		mustWriteSessionHistory(tb, filepath.Join(sessions, "rollout-exec.jsonl"), codexHistoryLine(largeHistoryExecID, ws, "session_meta", "exec"))
	case "antigravity":
		rows := map[string]string{
			hitID:                   antigravityWorkspaceURIs(ws),
			largeHistoryWrongCwdID:  antigravityWorkspaceURIs(ws + "-wrong"),
			largeHistoryMalformedID: `"file://` + ws + `"`, // not agy's array: no authority
		}
		for i := range entries {
			rows[largeHistoryID(i)] = antigravityWorkspaceURIs(fmt.Sprintf("/work/foreign/%04d", i))
		}
		writeAntigravityRows(tb, root, rows, nil)
	case "grok":
		for i := range entries {
			bucket := filepath.Join(root, "sessions", fmt.Sprintf("foreign-%04d", i))
			mustWriteSessionHistory(tb, filepath.Join(bucket, ".cwd"), fmt.Sprintf("/work/foreign/%04d\n", i))
			mustWriteSessionHistory(tb, filepath.Join(bucket, largeHistoryID(i), "summary.json"), "{}\n")
		}
		target := filepath.Join(root, "sessions", "target")
		mustWriteSessionHistory(tb, filepath.Join(target, ".cwd"), ws+"\n")
		mustWriteSessionHistory(tb, filepath.Join(target, hitID, "summary.json"), "{}\n")
		if err := os.MkdirAll(filepath.Join(target, largeHistoryMalformedID), 0o700); err != nil {
			tb.Fatal(err)
		}
		wrong := filepath.Join(root, "sessions", "wrong")
		mustWriteSessionHistory(tb, filepath.Join(wrong, ".cwd"), ws+"-wrong\n")
		mustWriteSessionHistory(tb, filepath.Join(wrong, largeHistoryWrongCwdID, "summary.json"), "{}\n")
	default:
		tb.Fatalf("unhandled provider %q", provider)
	}
}

func codexHistoryLine(id, cwd, recordType, source string) string {
	return fmt.Sprintf(`{"type":%q,"payload":{"id":%q,"cwd":%q,"source":%q}}`+"\n", recordType, id, cwd, source)
}
