package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/AndrewDryga/coop/internal/safefile"
	_ "modernc.org/sqlite" // agy's conversation index is SQLite
)

// antigravitySummaryLimit bounds the copy of agy's conversation index Coop reads, and
// antigravityIndexDeadline the time Coop spends reading it.
const (
	antigravitySummaryLimit  = 64 << 20
	antigravityIndexDeadline = 3 * time.Second
)

// antigravityWorkspaceConversations lists the conversations agy's own index places in cwd. The index
// is a live SQLite database another box may be writing, so Coop reads a private copy of it and its
// write-ahead log, never the original: a torn copy reads as no conversations, and nothing Coop does
// can lock or change agy's file.
func antigravityWorkspaceConversations(home, cwd string) []string {
	root, err := openAntigravityRoot(home)
	if err != nil {
		return nil
	}
	defer root.Close()
	dir, err := os.MkdirTemp("", "coop-agy-index-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"conversation_summaries.db", "conversation_summaries.db-wal"} {
		if !copySessionFile(root, name, filepath.Join(dir, name)) && name == "conversation_summaries.db" {
			return nil
		}
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "conversation_summaries.db")+"?mode=ro")
	if err != nil {
		return nil
	}
	defer db.Close()
	// The box wrote this file, so it may hold a view or values built to stall or flood the reader:
	// read only a real table, stop after a short deadline, and bound the rows and values read.
	ctx, cancel := context.WithTimeout(context.Background(), antigravityIndexDeadline)
	defer cancel()
	var kind string
	if db.QueryRowContext(ctx, "SELECT type FROM sqlite_master WHERE name = 'conversation_summaries'").Scan(&kind) != nil || kind != "table" {
		return nil
	}
	rows, err := db.QueryContext(ctx, "SELECT conversation_id, workspace_uris FROM conversation_summaries "+
		"WHERE length(conversation_id) <= 64 AND length(workspace_uris) <= 65536 LIMIT 100000")
	if err != nil {
		return nil
	}
	defer rows.Close()
	want := (&url.URL{Scheme: "file", Path: cwd}).String()
	var ids []string
	for rows.Next() {
		var id, raw string
		if rows.Scan(&id, &raw) != nil || !antigravityConversation(id) {
			continue
		}
		var workspaces []string
		if json.Unmarshal([]byte(raw), &workspaces) == nil && slices.Contains(workspaces, want) && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// openAntigravityRoot opens agy's state folder in home, or a folder below it, refusing a link at every
// level: a box writes this home, and a planted link must not point Coop's reads elsewhere.
func openAntigravityRoot(home string, below ...string) (*os.Root, error) {
	root, err := openSessionRoot(home)
	if err != nil {
		return nil, err
	}
	for _, name := range append([]string{antigravityState}, below...) {
		info, err := root.Lstat(name)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			_ = root.Close()
			return nil, &os.PathError{Op: "open session root", Path: name, Err: os.ErrInvalid}
		}
		next, err := root.OpenRoot(name)
		_ = root.Close()
		if err != nil {
			return nil, err
		}
		if opened, err := next.Stat("."); err != nil || !os.SameFile(info, opened) {
			_ = next.Close()
			return nil, &os.PathError{Op: "open session root", Path: name, Err: os.ErrInvalid}
		}
		root = next
	}
	return root, nil
}

// copySessionFile copies one regular file from a session root, refusing links, up to the index limit.
func copySessionFile(root *os.Root, name, dst string) bool {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > antigravitySummaryLimit {
		return false
	}
	src, err := openSessionMetadata(root, name)
	if err != nil {
		return false
	}
	defer src.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false
	}
	_, err = io.Copy(out, io.LimitReader(src, antigravitySummaryLimit))
	return out.Close() == nil && err == nil
}

// Rebuild only rows belonging to this one workspace with a matching
// conversation store. No schema or triggers from the parent are imported.
func (antigravityAgent) importForkHistory(m *forkHistory) error {
	dir, err := os.MkdirTemp("", "coop-fork-agy-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	const summary = "conversation_summaries.db"
	recall := map[string]string{}
	for _, cwd := range m.workspaces {
		if last := antigravityLastConversation(m.root.Name(), cwd); last != "" {
			recall[cwd] = last
		}
	}
	for _, name := range []string{summary, summary + "-wal"} {
		data, err := safefile.ReadRegular(m.root, filepath.Join(antigravityState, name), antigravitySummaryLimit)
		if errors.Is(err, os.ErrNotExist) {
			if name == summary {
				return saveForkSummaries(m, nil, recall)
			}
			continue
		}
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			return err
		}
	}
	selected, err := forkSummaries(m, filepath.Join(dir, summary), recall)
	if err != nil {
		return err
	}
	return saveForkSummaries(m, selected, recall)
}

type forkSummary struct {
	id, uris        string
	title           sql.NullString
	modified, steps sql.NullInt64
}

func forkSummaries(m *forkHistory, path string, recall map[string]string) ([]forkSummary, error) {
	src, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}).String())
	if err != nil {
		return nil, err
	}
	defer src.Close()
	ctx, cancel := context.WithTimeout(m.ctx, antigravityIndexDeadline)
	defer cancel()
	var kind string
	if err := src.QueryRowContext(ctx, "SELECT type FROM sqlite_master WHERE name = 'conversation_summaries'").Scan(&kind); err != nil {
		return nil, err
	}
	if kind != "table" {
		return nil, errors.New("invalid conversation index")
	}
	// Older indexes have only the two identity columns.
	var count int
	if err := src.QueryRowContext(ctx, "SELECT count(*) FROM pragma_table_info('conversation_summaries') WHERE name IN ('title','last_modified_time','step_count')").Scan(&count); err != nil {
		return nil, err
	}
	fields := "NULL,NULL,NULL"
	if count == 3 {
		fields = "substr(title,1,65536),last_modified_time,step_count"
	}
	rows, err := src.QueryContext(ctx, "SELECT conversation_id, substr(workspace_uris,1,65537), "+fields+
		" FROM conversation_summaries WHERE length(conversation_id) = 36 LIMIT 100001")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	want := map[string]bool{}
	for _, cwd := range m.workspaces {
		want[(&url.URL{Scheme: "file", Path: cwd}).String()] = true
	}
	var selected []forkSummary
	for n := 0; rows.Next(); n++ {
		if n >= 100000 {
			return nil, errors.New("conversation index too large")
		}
		var row forkSummary
		if err := rows.Scan(&row.id, &row.uris, &row.title, &row.modified, &row.steps); err != nil {
			return nil, err
		}
		var workspaces []string
		if antigravityConversation(row.id) && json.Unmarshal([]byte(row.uris), &workspaces) == nil && len(workspaces) == 1 && want[workspaces[0]] {
			selected = append(selected, row)
		} else {
			// A stale cache cannot overrule a different indexed workspace.
			for cwd, id := range recall {
				if id == row.id {
					delete(recall, cwd)
				}
			}
		}
	}
	return selected, rows.Err()
}

func saveForkSummaries(m *forkHistory, selected []forkSummary, recall map[string]string) error {
	for cwd, id := range recall {
		if !slices.ContainsFunc(selected, func(row forkSummary) bool { return row.id == id }) {
			uris, err := json.Marshal([]string{(&url.URL{Scheme: "file", Path: cwd}).String()})
			if err != nil {
				return err
			}
			selected = append(selected, forkSummary{id: id, uris: string(uris)})
		}
	}
	if len(selected) == 0 {
		return nil
	}
	state := filepath.Join(m.dest, antigravityState)
	if err := os.MkdirAll(filepath.Join(state, "cache"), 0700); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.Join(state, "conversation_summaries.db")}).String())
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(m.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY,
		workspace_uris TEXT, title TEXT, last_modified_time INTEGER, step_count INTEGER)`); err != nil {
		return err
	}
	for _, row := range selected {
		id := row.id
		base := filepath.Join(antigravityState, "conversations", id+".db")
		if err := m.file(base, func(*os.File) string { return id }); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if !m.ids[id] {
			continue
		}
		for _, rel := range []string{base + "-wal", filepath.Join(antigravityState, "annotations", id+".pbtxt")} {
			if err := m.file(rel, nil); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := m.sidecars(filepath.Join(antigravityState, "brain", id)); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO conversation_summaries VALUES (?,?,?,?,?)", id, row.uris, row.title, row.modified, row.steps); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for cwd, last := range recall {
		if !m.ids[last] {
			delete(recall, cwd)
		}
	}
	if len(recall) > 0 {
		data, err := json.Marshal(recall)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(state, "cache", "last_conversations.json"), data, 0600)
	}
	return nil
}
