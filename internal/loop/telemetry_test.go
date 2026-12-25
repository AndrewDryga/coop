package loop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/tasks"
)

func TestBuildStageRecord(t *testing.T) {
	tgt := agents.Target{Provider: "codex", Model: "gpt-5.6-sol", Effort: "xhigh", Accounts: []string{"work"}}
	start := time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC)
	end := start.Add(90 * time.Second)
	q := tasks.TaskCounts{Todo: 2, Doing: 1, Done: 5}
	rec := buildStageRecord("run123", "work", "success", "v4.0.0", tgt, start, end, 0, 3, 2, "abc123", "def456", q, []string{"t-1"}, []string{".claude/settings.json"})

	// The EFFECTIVE (post-rotation) target is flattened onto the record — provider included, so a
	// row shows what RAN.
	if rec.Provider != "codex" || rec.Model != "gpt-5.6-sol" || rec.Effort != "xhigh" || rec.Account != "work" {
		t.Errorf("target not mapped: %+v", rec)
	}
	if rec.Reopened != 2 || rec.Retries != 3 || rec.QueueTodo != 2 || rec.QueueDoing != 1 || rec.QueueDone != 5 {
		t.Errorf("outcome not mapped: %+v", rec)
	}
	if rec.HeadBefore != "abc123" || rec.HeadAfter != "def456" {
		t.Errorf("heads not mapped: %+v", rec)
	}
	if len(rec.Finished) != 1 || rec.Finished[0] != "t-1" || len(rec.GateFiles) != 1 || rec.GateFiles[0] != ".claude/settings.json" {
		t.Errorf("task evidence not mapped: %+v", rec)
	}
	if rec.Start != "2026-07-12T10:00:00Z" || rec.End != "2026-07-12T10:01:30Z" {
		t.Errorf("timestamps: %s / %s", rec.Start, rec.End)
	}
	// One JSON object per line, with the load-bearing keys.
	line, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"stage":"work"`, `"outcome":"success"`, `"provider":"codex"`, `"reopened":2`, `"finished":["t-1"]`, `"gate_files":[".claude/settings.json"]`, `"queue_done":5`} {
		if !strings.Contains(string(line), want) {
			t.Errorf("json missing %s:\n%s", want, line)
		}
	}
}

func TestAppendStageRecord(t *testing.T) {
	repo := t.TempDir()
	rec := StageRecord{Run: "r1", Stage: "work", QueueTodo: 1}
	for i := 0; i < 2; i++ {
		if err := appendStageRecord(repo, "r1", rec); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	data, err := os.ReadFile(filepath.Join(repo, ".agent", "runs", "r1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	// Two appends → two JSON-Lines rows, each a parseable object.
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 rows, got %d:\n%s", len(lines), data)
	}
	for _, l := range lines {
		var got StageRecord
		if err := json.Unmarshal([]byte(l), &got); err != nil {
			t.Errorf("row not valid JSON: %v\n%s", err, l)
		}
	}
}

func TestAppendStageRecordRejectsPreplantedLinks(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			repo := t.TempDir()
			runs := filepath.Join(repo, ".agent", "runs")
			if err := os.MkdirAll(runs, 0o755); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(t.TempDir(), "sentinel")
			if err := os.WriteFile(outside, []byte("untouched\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(runs, "r1.jsonl")
			var err error
			if kind == "symlink" {
				err = os.Symlink(outside, target)
			} else {
				err = os.Link(outside, target)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := appendStageRecord(repo, "r1", StageRecord{Run: "r1", Stage: "work"}); err == nil {
				t.Fatalf("preplanted %s was accepted", kind)
			}
			if got, err := os.ReadFile(outside); err != nil || string(got) != "untouched\n" {
				t.Fatalf("outside sentinel = %q, %v", got, err)
			}
		})
	}
}

func TestAppendStageRecordRejectsLinkedParentDirectories(t *testing.T) {
	for _, parent := range []string{".agent", ".agent/runs"} {
		t.Run(parent, func(t *testing.T) {
			repo := t.TempDir()
			outside := t.TempDir()
			sentinel := filepath.Join(outside, "sentinel")
			if err := os.WriteFile(sentinel, []byte("untouched\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if parent == ".agent/runs" {
				if err := os.Mkdir(filepath.Join(repo, ".agent"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(outside, filepath.Join(repo, parent)); err != nil {
				t.Fatal(err)
			}
			if err := appendStageRecord(repo, "linked-parent", StageRecord{Run: "linked-parent", Stage: "work"}); err == nil {
				t.Fatalf("linked %s parent was accepted", parent)
			}
			if got, err := os.ReadFile(sentinel); err != nil || string(got) != "untouched\n" {
				t.Fatalf("outside sentinel = %q, %v", got, err)
			}
			if pathExists(filepath.Join(outside, "linked-parent.jsonl")) {
				t.Fatal("telemetry was published through the linked parent")
			}
		})
	}
}

func TestPreparePeerRecordFileIsPrivateAndFailClosed(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	path, err := preparePeerRecordFile(repo, "run1")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !ok || stat.Nlink != 1 {
		t.Fatalf("peer record target = mode %s stat %#v", info.Mode(), stat)
	}
	if _, err := preparePeerRecordFile(repo, "run1"); err == nil {
		t.Fatal("existing peer record target was replaced")
	}
	removeEmptyPeerRecordFile(path)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("empty peer record target survived cleanup: %v", err)
	}

	outside := t.TempDir()
	if err := os.Remove(filepath.Join(repo, ".agent", "runs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, ".agent", "runs")); err != nil {
		t.Fatal(err)
	}
	if _, err := preparePeerRecordFile(repo, "run2"); err == nil {
		t.Fatal("symlinked peer record directory was accepted")
	}
}

func preparePeerRecordFile(repo, run string) (string, error) {
	f, err := openPeerLedger(repo, run)
	if err != nil {
		return "", err
	}
	return f.Name(), f.Close()
}

func TestCostFromRecords(t *testing.T) {
	recs := []StageRecord{
		{Stage: "work", Provider: "claude", Model: "fable-5", CostUSD: 12.5, InTok: 1000, OutTok: 100, Finished: []string{"a"}},
		{Stage: "signoff", Provider: "codex", Model: "gpt-5.6-terra", CostUSD: 4.0, InTok: 500, OutTok: 50},
		{Stage: "verify", CostUSD: 0}, // no cost — contributes nothing
		{Stage: "work", Provider: "claude", Model: "fable-5", CostUSD: 2.0, InTok: 200, OutTok: 20, Finished: []string{"c", "d"}}, // split evenly
	}
	rc := costFromRecords(recs, []PeerRecord{{Provider: "codex", Model: "gpt-5.6-terra", In: 1000, Out: 50}})
	if rc.total.usd != 18.5 {
		t.Errorf("total = %v, want 18.5", rc.total.usd)
	}
	// by-model: claude:fable-5 (12.5+2.0) leads codex:gpt-5.6-terra (4.0), sorted by cost desc.
	if len(rc.byModel) != 2 {
		t.Fatalf("byModel = %+v, want 2 models", rc.byModel)
	}
	if m := rc.byModel[0]; m.model != "claude:fable-5" || m.cost.usd != 14.5 || m.cost.inTok != 1200 {
		t.Errorf("byModel[0] = %+v, want claude:fable-5 usd 14.5 in 1200", m)
	}
	// codex:gpt-5.6-terra = the signoff stage $4.0 (500/50) + a token-only peer consult (1000/50).
	if m := rc.byModel[1]; m.model != "codex:gpt-5.6-terra" || m.cost.usd != 4.0 || m.cost.inTok != 1500 {
		t.Errorf("byModel[1] = %+v, want codex:gpt-5.6-terra usd 4.0 in 1500 (signoff+peer)", rc.byModel[1])
	}
}

// readStageRecords is best-effort: a missing run file yields nil, never an error, so the closing
// summary can't break the run's end.
func TestReadStageRecordsMissing(t *testing.T) {
	if recs := readStageRecords(t.TempDir(), "nope"); recs != nil {
		t.Errorf("missing run file should read nil, got %v", recs)
	}
}

func TestRunTelemetryReaderRecovery(t *testing.T) {
	// Each reader names a row by a field its record decodes; the rows below carry both.
	readers := []struct {
		name, suffix string
		read         func(string, string) []string
	}{
		{"stage", ".jsonl", func(repo, run string) []string {
			records := readStageRecords(repo, run)
			if records == nil {
				return nil
			}
			ids := make([]string, 0, len(records))
			for _, record := range records {
				ids = append(ids, record.Run)
			}
			return ids
		}},
		{"peer", ".peers.jsonl", func(repo, run string) []string {
			records := ReadPeerRecords(repo, run)
			if records == nil {
				return nil
			}
			ids := make([]string, 0, len(records))
			for _, record := range records {
				ids = append(ids, record.Role)
			}
			return ids
		}},
	}
	const rowLimit = 4096
	capped := make([]string, rowLimit)
	for i := range capped {
		capped[i] = "kept"
	}
	for _, reader := range readers {
		for _, tc := range []struct {
			name, body string
			missing    bool
			want       []string
		}{
			{name: "missing", missing: true},
			{name: "no records", body: " \nnot-json\n"},
			{name: "skips malformed and blank rows", body: "{\"run\":\"first\",\"role\":\"first\",\"future_field\":1}\n \nnot-json\n{\"run\":\"second\",\"role\":\"second\"}\n", want: []string{"first", "second"}},
			{name: "keeps prefix before oversized line", body: "{\"run\":\"first\",\"role\":\"first\"}\n" + strings.Repeat("x", 1<<20) + "\n{\"run\":\"later\",\"role\":\"later\"}\n", want: []string{"first"}},
			{name: "caps accepted records", body: strings.Repeat("bad\n{\"run\":\"kept\",\"role\":\"kept\"}\n", rowLimit) + "{\"run\":\"later\",\"role\":\"later\"}\n", want: capped},
		} {
			t.Run(reader.name+"/"+tc.name, func(t *testing.T) {
				repo := t.TempDir()
				if !tc.missing {
					runs := filepath.Join(repo, ".agent", "runs")
					if err := os.MkdirAll(runs, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(runs, "test"+reader.suffix), []byte(tc.body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if got := reader.read(repo, "test"); !slices.Equal(got, tc.want) || (tc.want == nil && got != nil) {
					t.Fatalf("records = %v, want %v", got, tc.want)
				}
			})
		}
	}
}

func TestRunTelemetryReadersRejectUnsafeFiles(t *testing.T) {
	for _, suffix := range []string{".jsonl", ".peers.jsonl"} {
		for _, kind := range []string{"symlink", "hardlink", "fifo", "oversized"} {
			t.Run(suffix+"/"+kind, func(t *testing.T) {
				repo := t.TempDir()
				runs := filepath.Join(repo, ".agent", "runs")
				if err := os.MkdirAll(runs, 0o755); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(runs, "unsafe"+suffix)
				read := func() (int, bool) {
					if suffix == ".peers.jsonl" {
						records := ReadPeerRecords(repo, "unsafe")
						return len(records), records == nil
					}
					records := readStageRecords(repo, "unsafe")
					return len(records), records == nil
				}
				outside := filepath.Join(t.TempDir(), "outside")
				if err := os.WriteFile(outside, []byte(`{"run":"unsafe","stage":"work","cost_usd":99,"cost":99}`+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				var err error
				switch kind {
				case "symlink":
					err = os.Symlink(outside, target)
				case "hardlink":
					err = os.Link(outside, target)
				case "fifo":
					err = syscall.Mkfifo(target, 0o600)
				case "oversized":
					const recordedLimit = 8 << 20
					row := []byte(`{"run":"unsafe","stage":"work","cost_usd":99,"cost":99}` + "\n")
					padding := strings.Repeat(" \n", (recordedLimit-len(row))/2)
					if len(row)+len(padding) < recordedLimit {
						padding += " "
					}
					body := append(row, padding...)
					if err := os.WriteFile(target, body, 0o600); err != nil {
						t.Fatal(err)
					}
					if count, _ := read(); count != 1 {
						t.Fatalf("valid exact-limit telemetry count = %d, want 1", count)
					}
					if got, _ := costForRepo(repo); got.total.usd != 99 {
						t.Fatalf("valid exact-limit telemetry cost=%+v", got)
					}
					err = os.WriteFile(target, append(body, '\n'), 0o600)
				}
				if err != nil {
					t.Fatal(err)
				}
				if count, empty := read(); !empty {
					t.Fatalf("unsafe %s telemetry parsed: %d records", kind, count)
				}
				if got, _ := costForRepo(repo); got.total.usd != 0 {
					t.Fatalf("unsafe %s telemetry affected cost: %+v", kind, got)
				}
			})
		}
	}
}

// costForRepo sums every run under a clone (a fork loops across runs) — stage records from all
// *.jsonl plus peer rows from all *.peers.jsonl. A repo with no runs dir yields a zero cost.
func TestCostForRepo(t *testing.T) {
	repo := t.TempDir()
	if err := appendStageRecord(repo, "run1", StageRecord{Stage: "work", Provider: "claude", Model: "fable-5", CostUSD: 3.0, InTok: 100, OutTok: 10, Finished: []string{"t1"}}); err != nil {
		t.Fatal(err)
	}
	if err := appendStageRecord(repo, "run2", StageRecord{Stage: "work", Provider: "claude", Model: "fable-5", CostUSD: 2.0, InTok: 50, OutTok: 5, Finished: []string{"t2"}}); err != nil {
		t.Fatal(err)
	}
	peerLine, _ := json.Marshal(PeerRecord{Provider: "codex", Model: "gpt-5.6-terra", In: 1000, Out: 20})
	if err := os.WriteFile(filepath.Join(repo, ".agent", "runs", "run2.peers.jsonl"), append(peerLine, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	rc, _ := costForRepo(repo)
	if rc.total.usd != 5.0 {
		t.Errorf("total cost = %v, want 5.0 (across both runs)", rc.total.usd)
	}
	if len(rc.byModel) != 2 {
		t.Fatalf("byModel = %+v, want claude + the codex peer", rc.byModel)
	}
	if rc.byModel[0].model != "claude:fable-5" || rc.byModel[0].cost.usd != 5.0 {
		t.Errorf("byModel[0] = %+v, want claude:fable-5 $5.0", rc.byModel[0])
	}
	if rc, _ := costForRepo(t.TempDir()); rc.total.usd != 0 {
		t.Errorf("a clone with no runs dir = %v, want zero cost", rc.total.usd)
	}
}

// A fork keeps every run it made, so its cost is kept per run file: a second listing parses only
// the files that changed, matches the first, and forgets a removed run.
func TestCostForRepoReadsOnlyChangedRunFiles(t *testing.T) {
	repo := t.TempDir()
	const runs = 300
	for i := range runs {
		run := "run" + strconv.Itoa(i)
		if err := appendStageRecord(repo, run, StageRecord{Stage: "work", Provider: "claude", Model: "fable-5", CostUSD: 0.5, InTok: 10, OutTok: 1}); err != nil {
			t.Fatal(err)
		}
	}
	peerLine, _ := json.Marshal(PeerRecord{Provider: "codex", Model: "gpt-5.6-terra", In: 1000, Out: 20, Cost: 1})
	if err := os.WriteFile(filepath.Join(repo, ".agent", "runs", "run0.peers.jsonl"), append(peerLine, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := costForRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	if first.total.usd != runs*0.5+1 || first.total.inTok != runs*10+1000 || len(first.byModel) != 2 {
		t.Fatalf("first read = %+v, want $151 across both models", first)
	}
	_, firstSummary, _ := WorkspaceCost(repo)
	// An unreadable run file proves the second read takes its share from the cache.
	runsDir := filepath.Join(repo, ".agent", "runs")
	for i := range runs {
		if err := os.Chmod(filepath.Join(runsDir, "run"+strconv.Itoa(i)+".jsonl"), 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for i := range runs {
			_ = os.Chmod(filepath.Join(runsDir, "run"+strconv.Itoa(i)+".jsonl"), 0o600)
		}
	})
	if _, summary, err := WorkspaceCost(repo); err != nil || summary != firstSummary {
		t.Fatalf("cached summary = %q, %v; want %q", summary, err, firstSummary)
	}
	// A run file that grew is read again; a removed one no longer counts.
	if err := os.Chmod(filepath.Join(runsDir, "run1.jsonl"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendStageRecord(repo, "run1", StageRecord{Stage: "review", Provider: "claude", Model: "fable-5", CostUSD: 2}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(runsDir, "run0.peers.jsonl")); err != nil {
		t.Fatal(err)
	}
	got, err := costForRepo(repo)
	if err != nil || got.total.usd != runs*0.5+2 || len(got.byModel) != 1 {
		t.Fatalf("after a grown and a removed file = %+v, %v; want $152 from one model", got, err)
	}
}

// Past maxRunTelemetryFiles the cost is not counted, and the reader says so instead of showing none.
func TestCostForRepoSaysWhenTheFileCapIsHit(t *testing.T) {
	repo := t.TempDir()
	if err := appendStageRecord(repo, "run", StageRecord{Stage: "work", CostUSD: 1}); err != nil {
		t.Fatal(err)
	}
	runsDir := filepath.Join(repo, ".agent", "runs")
	for i := range maxRunTelemetryFiles {
		if err := os.WriteFile(filepath.Join(runsDir, "extra"+strconv.Itoa(i)+".jsonl"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	usd, summary, err := WorkspaceCost(repo)
	if err == nil || err.Error() != "more than 4096 files in .agent/runs, not counted" || usd != 0 || summary != "" {
		t.Fatalf("WorkspaceCost past the cap = (%v, %q, %v), want the stated cap", usd, summary, err)
	}
}

func TestNetworkAgentsUsesExactStageIDs(t *testing.T) {
	repo := t.TempDir()
	for _, r := range []StageRecord{
		{NetworkRunID: "one", Provider: "codex"},
		{NetworkRunID: "two", Provider: "claude"},
		{NetworkRunID: "two", Provider: "codex"},
		{NetworkRunID: "invalid", Provider: "unregistered"},
	} {
		if err := appendStageRecord(repo, "stage", r); err != nil {
			t.Fatal(err)
		}
	}
	got := NetworkAgents(repo)
	if got["one"] != "codex" || got["two"] != "" || got["invalid"] != "" {
		t.Fatalf("agents: %+v", got)
	}
}
