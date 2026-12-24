package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// The durable copies live beside the home, under the same owner lock as
// personal settings. The old files remain available for recovery on upgrade.
type historyFiles struct {
	adapter agents.HistorySidecars
	prompts []byte
	prefs   map[string]json.RawMessage
}

const promptHistoryLimit = 64 << 20

func historyFile(root *os.File, name string, limit int64) ([]byte, error) {
	data, err := safefile.ReadRegular(root, name, limit)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// Start with recent complete records when old history is large. Leave
// the original untouched. The extra byte distinguishes a split record.
func promptTail(root *os.File, name string, limit int64) ([]byte, error) {
	f, err := safefile.OpenRegular(root, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	start := max(0, size-limit-1)
	data, err := io.ReadAll(io.NewSectionReader(f, start, size-start))
	if err != nil {
		return nil, err
	}
	return recentPrompts(data, int(limit)), nil
}

func recentPrompts(data []byte, limit int) []byte {
	if len(data) <= limit {
		return data
	}
	_, tail, _ := bytes.Cut(data[len(data)-limit-1:], []byte{'\n'})
	return tail
}

func (v *historyFiles) read(root *os.File) error {
	prompts, prefs := v.adapter.HistoryFiles()
	get := func(name, old string, limit int64) ([]byte, error) {
		data, err := safefile.ReadRegular(root, name, limit)
		if errors.Is(err, os.ErrNotExist) {
			return historyFile(root, filepath.Join("home", old), limit)
		}
		return data, err
	}
	data, err := get("preferences.json", prefs, 1<<20)
	if err != nil {
		return err
	}
	if v.prefs, err = v.adapter.Preferences(data); err != nil {
		return err
	}
	v.prompts, err = promptTail(root, "prompts.jsonl", promptHistoryLimit)
	if errors.Is(err, os.ErrNotExist) {
		v.prompts, err = promptTail(root, filepath.Join("home", prompts), promptHistoryLimit)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	return err
}

func (v *historyFiles) seed(parent, dir string) error {
	root, err := safefile.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := v.read(root); err != nil {
		return err
	}
	prompts, prefs := v.adapter.HistoryFiles()
	if v.prompts != nil {
		if err := os.WriteFile(filepath.Join(dir, prompts), v.prompts, 0600); err != nil {
			return err
		}
	}
	if len(v.prefs) == 0 {
		return nil
	}
	// This fresh, private directory contains at most the public broker
	// document. Do this before the adapter fills current-workspace trust.
	target := filepath.Join(dir, prefs)
	body, err := os.ReadFile(target)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	doc := map[string]json.RawMessage{}
	if err == nil {
		if err := json.Unmarshal(body, &doc); err != nil {
			return err
		}
	}
	maps.Copy(doc, v.prefs)
	body, err = json.Marshal(doc)
	if err != nil {
		return err
	}
	return os.WriteFile(target, body, 0600)
}

func (v *historyFiles) save(h personalFolder, dir string) error {
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	prompts, prefs := v.adapter.HistoryFiles()
	body, err := historyFile(root, prefs, 1<<20)
	if err != nil {
		return err
	}
	next, err := v.adapter.Preferences(body)
	if err != nil {
		return err
	}
	lines, err := historyFile(root, prompts, 2*promptHistoryLimit)
	if err != nil {
		return err
	}
	if body == nil {
		next = v.prefs
	}
	changed := len(lines) > 0 && !bytes.Equal(lines, v.prompts)
	if !changed && maps.EqualFunc(v.prefs, next, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }) {
		return nil
	}
	return h.update(context.Background(), func(root *accountAuthorityRoot, _ personalSnapshot) error {
		latest := historyFiles{adapter: v.adapter}
		if err := latest.read(root.fd); err != nil {
			return err
		}
		if changed {
			// Independent sessions can both append. Keep a simultaneous rewrite
			// recoverable instead of guessing which history to truncate.
			if !bytes.Equal(latest.prompts, v.prompts) {
				if !bytes.HasPrefix(lines, v.prompts) || !bytes.HasPrefix(latest.prompts, v.prompts) {
					return errors.New("prompt history changed during this session")
				}
				lines = append(latest.prompts, lines[len(v.prompts):]...)
			}
			// Keep the previous version on a rewrite and the full set of lines
			// when rolling over. The filename makes an interrupted save retryable.
			preserve := func(data []byte) error {
				return writeAccountPrivate(root, "prior-prompts-"+personalHash(data, true)+".jsonl", data)
			}
			if !bytes.HasPrefix(lines, latest.prompts) {
				if err := preserve(latest.prompts); err != nil {
					return err
				}
			}
			if len(lines) > promptHistoryLimit {
				if err := preserve(lines); err != nil {
					return err
				}
				lines = recentPrompts(lines, promptHistoryLimit)
			}
			if err := writeAccountPrivate(root, "prompts.jsonl", lines); err != nil {
				return err
			}
		}
		for k, old := range v.prefs {
			if _, ok := next[k]; !ok && bytes.Equal(latest.prefs[k], old) {
				delete(latest.prefs, k)
			}
		}
		for k, newValue := range next {
			if bytes.Equal(latest.prefs[k], v.prefs[k]) {
				latest.prefs[k] = newValue
			}
		}
		body, err := json.Marshal(latest.prefs)
		if err != nil {
			return err
		}
		return writeAccountPrivate(root, "preferences.json", body)
	})
}
