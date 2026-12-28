package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// TurnTokens are a turn's token counts as a client recorded them. Input includes the cached input,
// as Codex counts it.
type TurnTokens struct {
	Input      int `json:"input_tokens"`
	Cached     int `json:"cached_input_tokens"`
	CacheWrite int `json:"cache_write_input_tokens"`
	Output     int `json:"output_tokens"`
	Reasoning  int `json:"reasoning_output_tokens"`
}

// TurnRecord is an adapter whose ACP client answers a prompt with the usage of the turn's last
// model call, while the client's own session record holds every call of the turn.
type TurnRecord interface {
	// LastTurnTokens reads the selected complete native home, never an account's
	// profile folder: the usage of its last task and that task's last call.
	LastTurnTokens(home, nativeID string) (whole, last TurnTokens, ok bool)
}

// codex-acp (1.10.0 and 2.0.0 alike) answers a prompt with the usage of the turn's last model call
// only. A turn that uses tools makes many calls, so a 23-call turn was recorded as 93k input and 737
// output tokens where it used 1.79M and 4,889 (2026-09-28, the live worker's rollouts). Codex writes
// each call's `token_count` to the session's rollout with a running total for the process, which
// restarts with each process and carries across the tasks one process serves. The turn is the
// rollout's last task: its last running total, less what the total already held before the task's
// first call.
func (codexAgent) LastTurnTokens(home, nativeID string) (TurnTokens, TurnTokens, bool) {
	if !filepath.IsAbs(home) || !codexPathComponent(nativeID) {
		return TurnTokens{}, TurnTokens{}, false
	}
	root, err := safefile.OpenRoot(home)
	if err != nil {
		return TurnTokens{}, TurnTokens{}, false
	}
	defer root.Close()
	path := codexRollout(root, nativeID)
	if path == "" {
		return TurnTokens{}, TurnTokens{}, false
	}
	file, err := safefile.OpenRegular(root, path)
	if err != nil {
		return TurnTokens{}, TurnTokens{}, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return TurnTokens{}, TurnTokens{}, false
	}
	return codexRolloutLastTurn(file, info.Size())
}

// codexRolloutLastTurn finds the last task from the end of the rollout, which holds every earlier turn
// of the session too. It reads four times as much each time the task began before what it read.
func codexRolloutLastTurn(rollout io.ReaderAt, size int64) (whole, last TurnTokens, ok bool) {
	for tail := int64(1 << 20); tail <= 1<<30; tail *= 4 {
		start := max(0, size-tail)
		reader := bufio.NewReaderSize(io.NewSectionReader(rollout, start, size-start), 64<<10)
		if start > 0 {
			codexSkipLine(reader) // most likely cut
		}
		whole, last, started, ok := codexRolloutTurn(reader)
		if started || start == 0 {
			return whole, last, ok
		}
	}
	return TurnTokens{}, TurnTokens{}, false
}

func codexSkipLine(lines *bufio.Reader) error {
	for {
		if _, err := lines.ReadSlice('\n'); !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
	}
}

func (u TurnTokens) minus(other TurnTokens) TurnTokens {
	return TurnTokens{
		Input: u.Input - other.Input, Cached: u.Cached - other.Cached, CacheWrite: u.CacheWrite - other.CacheWrite,
		Output: u.Output - other.Output, Reasoning: u.Reasoning - other.Reasoning,
	}
}

func (u TurnTokens) plus(other TurnTokens) TurnTokens {
	return TurnTokens{
		Input: u.Input + other.Input, Cached: u.Cached + other.Cached, CacheWrite: u.CacheWrite + other.CacheWrite,
		Output: u.Output + other.Output, Reasoning: u.Reasoning + other.Reasoning,
	}
}

func (u TurnTokens) valid() bool {
	return u.Input >= 0 && u.Cached >= 0 && u.CacheWrite >= 0 && u.Output >= 0 && u.Reasoning >= 0 &&
		u.Cached <= u.Input
}

// codexRolloutTurn reads a rollout and returns the usage of its last task and of that task's last
// model call, and whether it read where a task started.
func codexRolloutTurn(lines *bufio.Reader) (whole, last TurnTokens, started, ok bool) {
	var first, final *struct {
		Total TurnTokens `json:"total_token_usage"`
		Last  TurnTokens `json:"last_token_usage"`
	}
	for {
		line, err := lines.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// A long tool output or message: skip the rest of the line.
			line, err = nil, codexSkipLine(lines)
		}
		switch {
		case bytes.Contains(line, []byte(`"task_started"`)):
			if codexRolloutEvent(line) == "task_started" {
				first, final, started = nil, nil, true
			}
		case bytes.Contains(line, []byte(`"token_count"`)):
			var event struct {
				Type    string `json:"type"`
				Payload struct {
					Type string `json:"type"`
					Info *struct {
						Total TurnTokens `json:"total_token_usage"`
						Last  TurnTokens `json:"last_token_usage"`
					} `json:"info"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &event) == nil && event.Type == "event_msg" &&
				event.Payload.Type == "token_count" && event.Payload.Info != nil {
				if first == nil {
					first = event.Payload.Info
				}
				final = event.Payload.Info
			}
		}
		if err != nil {
			break
		}
	}
	if first == nil || final == nil {
		return TurnTokens{}, TurnTokens{}, started, false
	}
	whole = final.Total.minus(first.Total).plus(first.Last)
	if !whole.valid() || !final.Last.valid() {
		return TurnTokens{}, TurnTokens{}, started, false
	}
	return whole, final.Last, started, true
}

func codexRolloutEvent(line []byte) string {
	var event struct {
		Type    string `json:"type"`
		Payload struct {
			Type string `json:"type"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &event) != nil || event.Type != "event_msg" {
		return ""
	}
	return event.Payload.Type
}

// The provider can replace any part of a rollout path between listing and
// opening it. Keep both operations relative to the same pinned home.
func codexRollout(root *os.File, nativeID string) string {
	suffix := "-" + nativeID + ".jsonl"
	var newest string
	var scan func(string, int)
	scan = func(dir string, levels int) {
		f, err := safefile.OpenDir(root, dir)
		if err != nil {
			return
		}
		defer f.Close()
		scanSessionDir(f, func(entry os.DirEntry) bool {
			name := entry.Name()
			if levels > 0 {
				if entry.IsDir() {
					scan(filepath.Join(dir, name), levels-1)
				}
			} else if entry.Type().IsRegular() && strings.HasPrefix(name, "rollout-") &&
				len(name) >= len("rollout-")+len(suffix) && strings.HasSuffix(name, suffix) {
				newest = max(newest, filepath.Join(dir, name))
			}
			return false
		})
	}
	scan("sessions", 3) // year/month/day
	scan("archived_sessions", 0)
	return newest
}

func codexPathComponent(value string) bool {
	return value != "" && len(value) <= 256 && value != "." && value != ".." &&
		!strings.ContainsAny(value, "/\\*?[\x00")
}
