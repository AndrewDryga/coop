package loop

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// StageRecord is one JSON-Lines row per loop stage — the raw material for measuring the harness
// itself: which target ACTUALLY ran (post-rotation, not the configured ladder), whether a review
// reopened anything, how many retries a stage cost, and what the queue and HEAD did across it.
// Written best-effort to .agent/runs/<run>.jsonl (gitignored working state); a write error never
// blocks or fails an iteration. This is phase 1 (emit) — a replay/canary set over the archive is a
// separate follow-on.
type StageRecord struct {
	Run              string   `json:"run"`
	Stage            string   `json:"stage"`    // preflight | work | between | signoff | verify | candidate-review
	Outcome          string   `json:"outcome"`  // success | authentication | rate_limit | output_limit | process_failure | malformed_stream | interrupted | completion_{rejected,blocked} | provider_{start,idle,tool,attempt}_timeout | background_{drained,timeout}
	Provider         string   `json:"provider"` // the EFFECTIVE target, after any rate-limit rotation
	Model            string   `json:"model,omitempty"`
	Effort           string   `json:"effort,omitempty"`
	Account          string   `json:"account,omitempty"`
	Coop             string   `json:"coop"`
	Start            string   `json:"start"`
	End              string   `json:"end"`
	Exit             int      `json:"exit"`
	Retries          int      `json:"retries,omitempty"`
	CostUSD          float64  `json:"cost_usd,omitempty"` // the stage's result-event cost (lead + its native subagents)
	InTok            int      `json:"in_tok,omitempty"`   // input tokens (fresh + cache write + cache read)
	OutTok           int      `json:"out_tok,omitempty"`  // output tokens
	FreshInTok       *int     `json:"fresh_in_tok,omitempty"`
	CacheWriteTok    *int     `json:"cache_write_tok,omitempty"`
	CacheReadTok     *int     `json:"cache_read_tok,omitempty"`
	ReportedOutTok   *int     `json:"reported_out_tok,omitempty"`
	ProviderMS       *int     `json:"provider_ms,omitempty"`
	ReportedCost     *float64 `json:"reported_cost_usd,omitempty"`
	BlindWaitSeconds int      `json:"blind_wait_seconds,omitempty"`
	HeadBefore       string   `json:"head_before,omitempty"`
	HeadAfter        string   `json:"head_after,omitempty"`
	Reopened         int      `json:"reopened,omitempty"`   // review stages: host-applied task reopens
	Finished         []string `json:"finished,omitempty"`   // work stage: task ids this iteration moved to done
	GateFiles        []string `json:"gate_files,omitempty"` // host-detected gate-defining paths touched by the stage
	QueueTodo        int      `json:"queue_todo"`
	QueueDoing       int      `json:"queue_doing"`
	QueueDone        int      `json:"queue_done"`
	// NetworkRunID is the filtered run this stage's box was, so its receipt in
	// `coop net runs` and this row name the same thing. Empty outside filtered mode.
	NetworkRunID string `json:"network_run_id,omitempty"`
}

// buildStageRecord assembles a record from a stage's EFFECTIVE target (the post-rotation Target, so
// the row shows what ran, not what was configured) and its outcome. Pure — unit-tested.
func buildStageRecord(run, stage, outcome, coopVer string, tgt agents.Target, start, end time.Time, exit, retries, reopened int, headBefore, headAfter string, q tasks.TaskCounts, finished, gateFiles []string) StageRecord {
	return StageRecord{
		Run:        run,
		Stage:      stage,
		Outcome:    outcome,
		Provider:   tgt.Provider,
		Model:      tgt.Model,
		Effort:     tgt.Effort,
		Account:    tgt.Account(),
		Coop:       coopVer,
		Start:      start.UTC().Format(time.RFC3339),
		End:        end.UTC().Format(time.RFC3339),
		Exit:       exit,
		Retries:    retries,
		HeadBefore: headBefore,
		HeadAfter:  headAfter,
		Reopened:   reopened,
		Finished:   finished,
		GateFiles:  gateFiles,
		QueueTodo:  q.Todo,
		QueueDoing: q.Doing,
		QueueDone:  q.Done,
	}
}

// appendStageRecord appends one record to .agent/runs/<run>.jsonl under repo. Best-effort: the
// error is returned only so the caller can warn once — it must never fail a loop iteration.
func appendStageRecord(repo, run string, rec StageRecord) error {
	if !safeRunID(run) {
		return fmt.Errorf("invalid run id")
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	runsRoot, err := openRunsRoot(repo, true)
	if err != nil {
		return err
	}
	defer runsRoot.Close()
	f, err := runsRoot.OpenFile(run+".jsonl", os.O_APPEND|os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("stage telemetry target is not a regular file")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		return fmt.Errorf("stage telemetry target must have exactly one hardlink")
	}
	_, err = f.Write(append(line, '\n'))
	return err
}

func safeRunID(run string) bool {
	return run != "" && !strings.ContainsAny(run, "/\\\x00")
}

// openRunsRoot opens the host-owned telemetry directory without following repository-provided
// links. Every host writer uses this boundary before publishing run state.
func openRunsRoot(repo string, create bool) (*os.Root, error) {
	repoRoot, err := os.OpenRoot(repo)
	if err != nil {
		return nil, err
	}
	defer repoRoot.Close()
	agentInfo, err := repoRoot.Lstat(".agent")
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return nil, err
		}
		if err := repoRoot.MkdirAll(".agent", 0o755); err != nil {
			return nil, err
		}
		agentInfo, err = repoRoot.Lstat(".agent")
	}
	if err != nil || !agentInfo.IsDir() || agentInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf(".agent is not a regular directory")
	}
	agentRoot, err := repoRoot.OpenRoot(".agent")
	if err != nil {
		return nil, err
	}
	defer agentRoot.Close()
	openedAgent, err := agentRoot.Stat(".")
	if err != nil || !os.SameFile(agentInfo, openedAgent) {
		return nil, fmt.Errorf(".agent changed while opening")
	}
	runsInfo, err := agentRoot.Lstat("runs")
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return nil, err
		}
		if err := agentRoot.MkdirAll("runs", 0o755); err != nil {
			return nil, err
		}
		runsInfo, err = agentRoot.Lstat("runs")
	}
	if err != nil || !runsInfo.IsDir() || runsInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf(".agent/runs is not a regular directory")
	}
	runsRoot, err := agentRoot.OpenRoot("runs")
	if err != nil {
		return nil, err
	}
	openedRuns, err := runsRoot.Stat(".")
	if err != nil || !os.SameFile(runsInfo, openedRuns) {
		runsRoot.Close()
		return nil, fmt.Errorf(".agent/runs changed while opening")
	}
	return runsRoot, nil
}

// recordStage builds and appends a stage record, stamping end-time, HEAD-after, and the queue
// counts at emit time. Best-effort — a write failure is warned and swallowed, so telemetry can
// never break the run it observes.
func (c *Control) recordStage(repo, run, stage, outcome string, tgt agents.Target, start time.Time, exit, retries, reopened int, headBefore string, hosts, finished, gateFiles []string, res *iterResult) {
	cnt, _, _ := tasks.QueueProgress(hosts)
	rec := buildStageRecord(run, stage, outcome, c.version, tgt, start, time.Now(), exit, retries, reopened, headBefore, forkspace.GitOut(repo, "rev-parse", "HEAD"), cnt, finished, gateFiles)
	rec.NetworkRunID = c.net.runID()
	c.addUsage(res)
	if res != nil { // the box run's result-event tally (nil for stages that had no stream-json result)
		rec.CostUSD, rec.InTok, rec.OutTok = res.CostUSD, res.InTok, res.OutTok
		rec.FreshInTok, rec.CacheWriteTok, rec.CacheReadTok = res.FreshInTok, res.CacheWriteTok, res.CacheReadTok
		rec.ReportedOutTok, rec.ProviderMS, rec.ReportedCost = res.ReportedOutTok, res.ReportedDurationMS, res.ReportedCostUSD
		rec.BlindWaitSeconds = res.BlindWaitSeconds
	}
	if err := appendStageRecord(repo, run, rec); err != nil {
		ui.Warn("Could not save the %s stage result: %v", stage, err)
	}
}

// stageCost is a cost/token tally — for one task or a whole run.
type stageCost struct {
	usd                                           float64
	inTok                                         int
	outTok                                        int
	costReported                                  bool
	fresh, cacheWrite, cacheRead, output, elapsed reportedInt
}

type reportedInt struct {
	value             int
	reported, missing bool
}

func (r *reportedInt) add(value *int) {
	if value == nil {
		r.missing = true
		return
	}
	r.reported = true
	r.value += *value
}

func addReportedUsage(cost *stageCost, record StageRecord) {
	cost.fresh.add(record.FreshInTok)
	cost.cacheWrite.add(record.CacheWriteTok)
	cost.cacheRead.add(record.CacheReadTok)
	cost.output.add(record.ReportedOutTok)
	cost.elapsed.add(record.ProviderMS)
}

// runCost is a run's cost broken out per model (every costed stage's model, plus peer models once
// captured) and the run total (EVERY stage's cost, so review overhead shows in the total).
type runCost struct {
	byModel []modelSpend
	total   stageCost
}

// modelSpend is one model's cost roll-up for the by-model line in the closing digest.
type modelSpend struct {
	model string // provider[:model]
	cost  stageCost
}

// readStageRecords reads a run's telemetry rows back from .agent/runs/<run>.jsonl. Best-effort: a
// missing/unreadable file or a malformed line yields what parsed, never an error — the closing
// summary that reads this must never break the run's end.
func readStageRecords(repo, run string) []StageRecord {
	return readRunRecords[StageRecord](repo, run+".jsonl")
}

func readRunRecords[T any](repo, name string) []T {
	data, err := readRunFile(repo, name)
	if err != nil {
		return nil
	}
	var recs []T
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(nil, maxRunTelemetryLineBytes)
	for len(recs) < maxRunTelemetryRows && scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r T
		if json.Unmarshal(line, &r) == nil {
			recs = append(recs, r)
		}
	}
	return recs
}

// PeerRecord is one in-turn consult/delegate call's usage, appended by the wrapper (best-effort) to
// .agent/runs/<run>.peers.jsonl. Cost is optional and always provider-reported, never estimated
// from tokens. Older token-only rows remain readable. Go only reads these rows: the wrapper's shell
// also reads their run and permanent keys from the file, so never write a decoded row back.
type PeerRecord struct {
	Kind           string   `json:"kind,omitempty"`
	Role           string   `json:"role"`
	Provider       string   `json:"provider"`
	Model          string   `json:"model"`
	Target         string   `json:"target,omitempty"`
	Outcome        string   `json:"outcome,omitempty"`
	Attempts       int      `json:"attempts,omitempty"`
	Cause          string   `json:"cause,omitempty"`
	In             int      `json:"in"`
	Out            int      `json:"out"`
	FreshInTok     *int     `json:"fresh_in,omitempty"`
	CacheWriteTok  *int     `json:"cache_write,omitempty"`
	CacheReadTok   *int     `json:"cache_read,omitempty"`
	ReportedOutTok *int     `json:"reported_out,omitempty"`
	ProviderMS     *int     `json:"provider_ms,omitempty"`
	Cost           float64  `json:"cost,omitempty"`
	ReportedCost   *float64 `json:"reported_cost,omitempty"`
}

// preparePeerRecordFile creates the one append target a consult wrapper may use for this run.
// The host owns publication: the wrapper never creates or follows a repository-provided path.
func preparePeerRecordFile(repo, run string) (path string, err error) {
	if !safeRunID(run) {
		return "", fmt.Errorf("invalid run id")
	}
	runsRoot, err := openRunsRoot(repo, true)
	if err != nil {
		return "", err
	}
	defer runsRoot.Close()
	name := run + ".peers.jsonl"
	f, err := runsRoot.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	remove := true
	defer func() {
		if closeErr := f.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
		if remove {
			_ = runsRoot.Remove(name)
		}
	}()
	if err = f.Chmod(0o600); err != nil {
		return "", err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return "", fmt.Errorf("peer usage target is not a private regular file")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		return "", fmt.Errorf("peer usage target must have exactly one hardlink")
	}
	remove = false
	return filepath.Join(repo, ".agent", "runs", name), nil
}

func removeEmptyPeerRecordFile(path string) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() != 0 {
		return
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if ok && stat.Nlink == 1 {
		_ = os.Remove(path)
	}
}

// ReadPeerRecords reads a run's peer-usage rows from .agent/runs/<run>.peers.jsonl. Best-effort, same
// contract as readStageRecords: a missing/unreadable file or a bad line yields what parsed.
func ReadPeerRecords(repo, run string) []PeerRecord {
	return readRunRecords[PeerRecord](repo, run+".peers.jsonl")
}

// WorkspaceCost reports a workspace's total loop spend and its compact human summary, from the
// loop's own usage telemetry. Both come from ONE read because every caller is a display site that
// already has the workspace — it feeds forkctl.Host.ForkCost, whose signature this mirrors, so the
// fork listing and review/merge can price a fork without knowing how a stage record is stored. An
// error means the cost was not counted: the workspace has more run files than a listing reads.
func WorkspaceCost(ws string) (usd float64, summary string, err error) {
	rc, err := costForRepo(ws)
	if err != nil {
		return 0, "", err
	}
	return rc.total.usd, costSummary(rc), nil
}

var errTooManyRunFiles = fmt.Errorf("more than %d files in .agent/runs, not counted", maxRunTelemetryFiles)

// telemetryEntries lists .agent/runs. A missing or unreadable folder lists nothing; a folder past
// maxRunTelemetryFiles is errTooManyRunFiles, so a reader can say why it shows no total.
func telemetryEntries(repo string) ([]os.DirEntry, error) {
	runsRoot, err := openRunsRoot(repo, false)
	if err != nil {
		return nil, nil
	}
	defer runsRoot.Close()
	dir, err := runsRoot.Open(".")
	if err != nil {
		return nil, nil
	}
	entries, err := dir.ReadDir(maxRunTelemetryFiles + 1)
	_ = dir.Close()
	if err != nil {
		return nil, nil
	}
	if len(entries) > maxRunTelemetryFiles {
		return nil, errTooManyRunFiles
	}
	return entries, nil
}

// NetworkAgents matches a box to the effective provider of its loop stage.
// The exact run ID survives rate-limit rotation. A peer or a coincident
// timestamp is not evidence that an agent owned a particular box.
func NetworkAgents(repo string) map[string]string {
	out := make(map[string]string)
	entries, _ := telemetryEntries(repo)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".peers.jsonl") {
			continue
		}
		for _, r := range readStageRecords(repo, strings.TrimSuffix(name, ".jsonl")) {
			if r.NetworkRunID == "" {
				continue
			}
			id, provider := r.NetworkRunID, r.Provider
			if _, registered := agents.Get(provider); !registered {
				provider = ""
			}
			if old, found := out[id]; found && old != provider {
				provider = ""
			}
			out[id] = provider
		}
	}
	return out
}

// costForRepo aggregates EVERY run's telemetry under repo (.agent/runs/*.jsonl + the matching
// *.peers.jsonl) into one runCost — a fork/clone's total spend across all its loop runs, for the
// fork listing and review/merge. It fills what costSummary prints: each model's spend and tokens.
// Each file's share is kept in costCacheName under its size and modification time, so a listing
// parses only the files that changed since the last one: a fork keeps every run it ever made.
// Best-effort: no runs dir → a zero runCost.
func costForRepo(repo string) (runCost, error) {
	entries, err := telemetryEntries(repo)
	if err != nil || len(entries) == 0 {
		return runCost{}, err
	}
	runsRoot, err := openRunsRoot(repo, false)
	if err != nil {
		return runCost{}, nil
	}
	defer runsRoot.Close()
	cached := readCostCache(runsRoot)
	next := make(costCache, len(entries))
	changed := false
	models := map[string]stageCost{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		// readRunFile refuses anything but a regular file with one link; such a file counts nothing
		// and is not kept, so the refusal is checked again on every listing.
		info, err := runsRoot.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
			continue
		}
		file, ok := cached[name]
		if !ok || file.Size != info.Size() || file.ModTime != info.ModTime().UnixNano() {
			file = cachedFileCost{Size: info.Size(), ModTime: info.ModTime().UnixNano(), Models: fileSpend(repo, name)}
			changed = true
		}
		next[name] = file
		for model, spend := range file.Models {
			mc := models[model]
			mc.usd += spend.USD
			mc.costReported = mc.costReported || spend.Reported
			mc.inTok += spend.In
			mc.outTok += spend.Out
			models[model] = mc
		}
	}
	if changed || len(next) != len(cached) {
		writeCostCache(runsRoot, next)
	}
	var rc runCost
	for _, mc := range models {
		rc.total.usd += mc.usd
		rc.total.costReported = rc.total.costReported || mc.costReported
		rc.total.inTok += mc.inTok
		rc.total.outTok += mc.outTok
	}
	rc.byModel = sortedSpend(models)
	return rc, nil
}

// costCacheName is the file in .agent/runs that keeps each run file's spend for costForRepo. It
// is not a .jsonl file, so no telemetry reader takes it for a run.
const costCacheName = "cost-cache.json"

// costCache is each telemetry file's spend by model, under the size and modification time it had.
type costCache map[string]cachedFileCost

type cachedFileCost struct {
	Size    int64                  `json:"size"`
	ModTime int64                  `json:"mtime"`
	Models  map[string]cachedSpend `json:"models,omitempty"`
}

type cachedSpend struct {
	USD      float64 `json:"usd,omitempty"`
	Reported bool    `json:"reported,omitempty"`
	In       int     `json:"in,omitempty"`
	Out      int     `json:"out,omitempty"`
}

// fileSpend is one telemetry file's spend by model. Every stage or peer row that adds to the run's
// total adds to its model too, so the models sum to the total.
func fileSpend(repo, name string) map[string]cachedSpend {
	var rc runCost
	if run, ok := strings.CutSuffix(name, ".peers.jsonl"); ok {
		rc = costFromRecords(nil, ReadPeerRecords(repo, run))
	} else {
		rc = costFromRecords(readStageRecords(repo, strings.TrimSuffix(name, ".jsonl")), nil)
	}
	if len(rc.byModel) == 0 {
		return nil
	}
	out := make(map[string]cachedSpend, len(rc.byModel))
	for _, m := range rc.byModel {
		out[m.model] = cachedSpend{USD: m.cost.usd, Reported: m.cost.costReported, In: m.cost.inTok, Out: m.cost.outTok}
	}
	return out
}

// readCostCache reads costCacheName through the same no-follow, bounded boundary as a run file.
// Anything unreadable is an empty cache: every file is then read again.
func readCostCache(runsRoot *os.Root) costCache {
	f, err := runsRoot.OpenFile(costCacheName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxRunTelemetryBytes {
		return nil
	}
	var cache costCache
	if json.NewDecoder(io.LimitReader(f, maxRunTelemetryBytes)).Decode(&cache) != nil {
		return nil
	}
	return cache
}

// writeCostCache replaces costCacheName whole, through a new file renamed over it, so a listing
// running at the same time reads the old cache or the new one. Best-effort: a failed write only
// means the next listing reads the files again.
func writeCostCache(runsRoot *os.Root, cache costCache) {
	data, err := json.Marshal(cache)
	if err != nil {
		return
	}
	tmp := fmt.Sprintf("%s.%d.tmp", costCacheName, os.Getpid())
	f, err := runsRoot.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = runsRoot.Rename(tmp, costCacheName)
	}
	if err != nil {
		_ = runsRoot.Remove(tmp)
	}
}

const (
	maxRunTelemetryBytes     = 8 << 20
	maxRunTelemetryLineBytes = 1 << 20
	maxRunTelemetryRows      = 4096
	maxRunTelemetryFiles     = 4096
)

func readRunFile(repo, name string) ([]byte, error) {
	if !strings.HasSuffix(name, ".jsonl") || strings.ContainsAny(name, "/\\\x00") {
		return nil, fmt.Errorf("invalid run telemetry name")
	}
	runsRoot, err := openRunsRoot(repo, false)
	if err != nil {
		return nil, err
	}
	defer runsRoot.Close()
	f, err := runsRoot.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxRunTelemetryBytes {
		return nil, fmt.Errorf("run telemetry target is not a bounded regular file")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		return nil, fmt.Errorf("run telemetry target must have exactly one hardlink")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRunTelemetryBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read bounded run telemetry: %w", err)
	}
	if len(data) > maxRunTelemetryBytes {
		return nil, fmt.Errorf("run telemetry exceeded the size limit")
	}
	return data, nil
}

// costFromRecords aggregates telemetry into a runCost: every stage's cost/tokens sum into the total
// and into its model. In-turn consult/delegate peers add reported tokens and cost to the matching
// model and total. Pure — unit-tested.
func costFromRecords(recs []StageRecord, peers []PeerRecord) runCost {
	var rc runCost
	models := map[string]stageCost{}
	for _, r := range recs {
		rc.total.usd += r.CostUSD
		rc.total.costReported = rc.total.costReported || validReportedCost(r.ReportedCost) || r.CostUSD > 0
		rc.total.inTok += r.InTok
		rc.total.outTok += r.OutTok
		if r.CostUSD == 0 && r.InTok == 0 && r.OutTok == 0 && r.FreshInTok == nil && r.CacheWriteTok == nil && r.CacheReadTok == nil && r.ReportedOutTok == nil && r.ProviderMS == nil && r.ReportedCost == nil {
			continue
		}
		addReportedUsage(&rc.total, r)
		k := modelKey(r.Provider, r.Model)
		mc := models[k]
		mc.usd += r.CostUSD
		mc.costReported = mc.costReported || validReportedCost(r.ReportedCost) || r.CostUSD > 0
		mc.inTok += r.InTok
		mc.outTok += r.OutTok
		addReportedUsage(&mc, r)
		models[k] = mc
	}
	// Peers carry no task assignment, so their spend belongs only to the model and run totals.
	for _, p := range peers {
		if p.Kind == "role_health" {
			continue
		}
		k := modelKey(p.Provider, p.Model)
		mc := models[k]
		peerCost, reported := p.Cost, p.Cost > 0 && !math.IsInf(p.Cost, 0) && !math.IsNaN(p.Cost)
		if validReportedCost(p.ReportedCost) {
			peerCost, reported = *p.ReportedCost, true
		}
		if reported {
			mc.usd += peerCost
			mc.costReported = true
			rc.total.usd += peerCost
			rc.total.costReported = true
		}
		mc.inTok += p.In
		mc.outTok += p.Out
		mc.fresh.add(p.FreshInTok)
		mc.cacheWrite.add(p.CacheWriteTok)
		mc.cacheRead.add(p.CacheReadTok)
		mc.output.add(peerReportedOutput(p))
		mc.elapsed.add(p.ProviderMS)
		models[k] = mc
		rc.total.inTok += p.In
		rc.total.outTok += p.Out
		rc.total.fresh.add(p.FreshInTok)
		rc.total.cacheWrite.add(p.CacheWriteTok)
		rc.total.cacheRead.add(p.CacheReadTok)
		rc.total.output.add(peerReportedOutput(p))
		rc.total.elapsed.add(p.ProviderMS)
	}
	rc.byModel = sortedSpend(models)
	return rc
}

func validReportedCost(cost *float64) bool {
	return cost != nil && *cost >= 0 && !math.IsInf(*cost, 0) && !math.IsNaN(*cost)
}

func peerReportedOutput(record PeerRecord) *int {
	if record.ReportedOutTok != nil {
		return record.ReportedOutTok
	}
	return intPtr(record.Out) // old peer rows stored provider-reported output directly as out
}

// modelKey is the by-model bucket key: "provider:model", or just "provider" when the model is blank.
func modelKey(provider, model string) string {
	if model == "" {
		return provider
	}
	return provider + ":" + model
}

// sortedSpend flattens a model→cost map into a slice sorted by cost desc (ties broken by name), so
// the by-model line is stable and leads with the priciest model.
func sortedSpend(m map[string]stageCost) []modelSpend {
	out := make([]modelSpend, 0, len(m))
	for k, c := range m {
		out = append(out, modelSpend{k, c})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].cost.usd != out[j].cost.usd {
			return out[i].cost.usd > out[j].cost.usd
		}
		return out[i].model < out[j].model
	})
	return out
}
