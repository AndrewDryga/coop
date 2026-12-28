package agent

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// The fixture is the live worker's rollout of 2026-09-28 06:31 (native session
// 01a0e6b5-bd79-73d0-a1a5-2ccb9618e573), reduced to its task and token_count
// events: a task of 23 calls in a fresh process, then one of 10 calls in the
// same process, whose running total carried the first task's.
const codexRolloutFixture = "testdata/codex-rollout-warm-tasks.jsonl"

func codexFixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(codexRolloutFixture)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// codex-acp answered each of these tasks with its last call alone: 93k input
// and 737 output tokens for a turn that used 1.79M and 4,889.
func TestCodexRolloutCountsEveryCallOfTheLastTask(t *testing.T) {
	data := codexFixture(t)

	whole, last, ok := codexRolloutLastTurn(bytes.NewReader(data), int64(len(data)))
	if !ok {
		t.Fatal("no turn in the rollout")
	}
	if want := (TurnTokens{Input: 1_020_300, Cached: 1_005_440, Output: 1_900, Reasoning: 99}); whole != want {
		t.Fatalf("the warm task counted %+v, want %+v", whole, want)
	}
	if last.Input != 106_085 || last.Output != 358 {
		t.Fatalf("last call %+v", last)
	}

	// The same process's first task alone: a fresh total, counted whole.
	lines := strings.SplitAfter(string(data), "\n")
	second := 0
	for index, line := range lines {
		if strings.Contains(line, `"task_started"`) && index > 1 {
			second = index
		}
	}
	firstTask := strings.Join(lines[:second], "")
	whole, last, ok = codexRolloutLastTurn(strings.NewReader(firstTask), int64(len(firstTask)))
	if !ok {
		t.Fatal("no first task")
	}
	if want := (TurnTokens{Input: 1_790_611, Cached: 1_705_600, Output: 4_889, Reasoning: 69}); whole != want {
		t.Fatalf("the fresh task counted %+v, want %+v", whole, want)
	}
	if last.Input != 92_975 || last.Output != 737 {
		t.Fatalf("last call %+v", last)
	}
}

// A tool's output can be far longer than a line buffer; it must not end the
// count or hide the calls after it.
func TestCodexRolloutSkipsALongLine(t *testing.T) {
	data := codexFixture(t)
	long := `{"type":"response_item","payload":{"type":"function_call_output","output":"` +
		strings.Repeat("x", 300_000) + `"}}` + "\n"
	cut := bytes.LastIndex(data, []byte(`"token_count"`))
	cut = bytes.LastIndexByte(data[:cut], '\n') + 1
	withLong := append(append(append([]byte{}, data[:cut]...), long...), data[cut:]...)

	whole, _, ok := codexRolloutLastTurn(bytes.NewReader(withLong), int64(len(withLong)))
	if !ok || whole.Input != 1_020_300 || whole.Output != 1_900 {
		t.Fatalf("a long line changed the count: %+v %v", whole, ok)
	}
}

type countingReaderAt struct {
	io.ReaderAt
	read int64
}

func (r *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, off)
	r.read += int64(n)
	return n, err
}

// Each turn is counted from the end of the rollout: what the session did before must not be read again.
func TestCodexRolloutReadsOnlyTheLastTask(t *testing.T) {
	data := codexFixture(t)
	work := []byte(strings.Repeat(`{"type":"response_item","payload":{"type":"message","text":"`+strings.Repeat("x", 1000)+`"}}`+"\n", 8<<10))
	lastTask := bytes.LastIndex(data, []byte(`"task_started"`))
	lastTask = bytes.IndexByte(data[lastTask:], '\n') + lastTask + 1

	for name, tc := range map[string]struct {
		rollout []byte
		most    int64
	}{
		"a long history":   {slices.Concat(work, work, work, work, data), 1 << 20},
		"a long last task": {slices.Concat(work, data[:lastTask], work, data[lastTask:]), 24 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			reader := &countingReaderAt{ReaderAt: bytes.NewReader(tc.rollout)}
			whole, last, ok := codexRolloutLastTurn(reader, int64(len(tc.rollout)))
			if !ok || whole != (TurnTokens{Input: 1_020_300, Cached: 1_005_440, Output: 1_900, Reasoning: 99}) || last.Output != 358 {
				t.Fatalf("counted %+v, last %+v, %v", whole, last, ok)
			}
			if reader.read > tc.most {
				t.Fatalf("read %d of %d bytes, want at most %d", reader.read, len(tc.rollout), tc.most)
			}
		})
	}
}

func BenchmarkCodexTurnUsageAfterALongHistory(b *testing.B) {
	data, err := os.ReadFile(codexRolloutFixture)
	if err != nil {
		b.Fatal(err)
	}
	home, native := b.TempDir(), "01a0e6b5-bd79-73d0-a1a5-2ccb9618e573"
	dir := filepath.Join(home, "sessions", "2026", "09", "28")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		b.Fatal(err)
	}
	history := bytes.Repeat(data, 100<<20/len(data))
	if err := os.WriteFile(filepath.Join(dir, "rollout-2026-09-28T06-31-05-"+native+".jsonl"), history, 0o600); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, _, ok := (codexAgent{}).LastTurnTokens(home, native); !ok {
			b.Fatal("no usage")
		}
	}
}

// Only the selected complete home is searched, independent of the active account.
func TestCodexFindsASessionsRolloutInItsNativeHome(t *testing.T) {
	// A pattern character in the state path must not hide the rollout.
	root := filepath.Join(t.TempDir(), "state[1]", "codex", "acp-homes", "repository-key", "home")
	native := "01a0e6b5-bd79-73d0-a1a5-2ccb9618e573"
	dir := filepath.Join(root, "sessions", "2026", "09", "28")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rollout-2026-09-28T06-31-05-"+native+".jsonl"), codexFixture(t), 0o600); err != nil {
		t.Fatal(err)
	}
	// A newer non-regular entry must neither block turn completion nor
	// displace the newest real record.
	if err := syscall.Mkfifo(filepath.Join(dir, "rollout-2026-09-28T06-31-06-"+native+".jsonl"), 0o600); err != nil {
		t.Fatal(err)
	}
	record, ok := Agent(codexAgent{}).(TurnRecord)
	if !ok {
		t.Fatal("codex keeps no turn record")
	}
	whole, last, ok := record.LastTurnTokens(root, native)
	if !ok || whole.Input != 1_020_300 || last.Input != 106_085 {
		t.Fatalf("read %+v %+v %v", whole, last, ok)
	}
	for _, missing := range [][2]string{
		{filepath.Join(root, "other"), native},
		{root, "01a0e6b5-0000-0000-0000-000000000000"},
		{"", native},
		{"..", native},
		{root, "*"},
	} {
		if _, _, ok := record.LastTurnTokens(missing[0], missing[1]); ok {
			t.Errorf("read a record for %q", missing)
		}
	}
}

// Only a regular rollout reached through real directories may supply usage.
func TestCodexTurnUsageStaysInItsHome(t *testing.T) {
	const id = "01a0e6b5-bd79-73d0-a1a5-2ccb9618e573"
	const name = "rollout-2026-09-28T06-31-05-" + id + ".jsonl"
	const day = "sessions/2026/09/28"
	const archive = "archived_sessions"
	for _, tc := range []struct{ dir, link string }{
		{day, ""}, {archive, ""},
		{day, "sessions"}, {day, day}, {day, day + "/" + name},
		{archive, archive}, {archive, archive + "/" + name},
	} {
		t.Run(tc.dir+"/"+tc.link, func(t *testing.T) {
			home := t.TempDir()
			base := home
			if tc.link != "" {
				base = t.TempDir()
			}
			if err := os.MkdirAll(filepath.Join(base, tc.dir), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(base, tc.dir, name), codexFixture(t), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.link != "" {
				dst := filepath.Join(home, tc.link)
				if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(base, tc.link), dst); err != nil {
					t.Fatal(err)
				}
			}
			whole, _, ok := (codexAgent{}).LastTurnTokens(home, id)
			if tc.link != "" && ok {
				t.Fatal("accepted usage from a symlink")
			}
			if tc.link == "" && (!ok || whole.Input != 1_020_300) {
				t.Fatalf("lost normal usage: %+v, %v", whole, ok)
			}
		})
	}
}
