package box

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
)

func TestAntigravityPrivateConversationHome(t *testing.T) {
	for _, editor := range []bool{false, true} {
		name := "native"
		if editor {
			name = "editor"
		}
		t.Run(name, func(t *testing.T) {
			const provider = "antigravity"
			const first = "73332c25-d397-4eb4-838c-38eeef3b47d1"
			const next = "d699d48c-74be-47ee-aa58-0ea256502ac8"
			repo := realTempDir(t)
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
			home, err := PrepareNativeHome(t.Context(), cfg, provider, "default", repo, editor)
			if err != nil {
				t.Fatal(err)
			}
			cfg = cfg.WithNativeHomes(map[string]string{provider: home})
			spec := RunSpec{Repo: repo, Agent: provider, Homes: true, ShareACPSessions: editor}
			a, _ := agents.Get(provider)
			adapter := a.(agents.ConversationSettings)
			h, err := selectedPersonalFolder(cfg, spec, provider)
			if err != nil {
				t.Fatal(err)
			}
			h = h.preferences(adapter)
			state, _, _ := adapter.ConversationStorage()
			settings := filepath.Join(state, "settings.json")
			last := filepath.Join(state, "cache", lastConversations)
			seed := func(root string, values map[string]string) {
				t.Helper()
				body, _ := json.Marshal(values)
				writeCopyFixture(t, filepath.Join(root, last), string(body))
			}
			current := func(root string) map[string]string {
				t.Helper()
				var result map[string]string
				body, err := os.ReadFile(filepath.Join(root, last))
				if err != nil || json.Unmarshal(body, &result) != nil {
					t.Fatalf("last entries %s %v", body, err)
				}
				return result
			}
			start := func() (*conversationLaunch, string) {
				t.Helper()
				dir := t.TempDir()
				run, err := h.prepareConversations(&spec, adapter, dir)
				if err != nil {
					t.Fatal(err)
				}
				return run, dir
			}
			seed(home, map[string]string{repo: first, "/other": first})
			writeCopyFixture(t, filepath.Join(home, settings), `{"theme":"unreviewed","token":"private-value"}`)
			older, oldDir := start()
			newer, newDir := start()
			if got := current(oldDir); len(got) != 1 || got[repo] != first {
				t.Fatal(got)
			}
			if data := hostFileBody(t, filepath.Join(newDir, settings)); strings.Contains(data, "unreviewed") || !strings.Contains(data, repo) {
				t.Fatal("wrong initial settings")
			}
			seed(newDir, map[string]string{repo: next, "/other": next})
			if err := newer.save(h, newDir); err != nil {
				t.Fatal(err)
			}
			if err := older.save(h, oldDir); err != nil {
				t.Fatal(err)
			}
			if got := current(home); got["/other"] != first || got[repo] != next {
				t.Fatal(got)
			}
			review, err := ReviewApprovalFiles(cfg, repo)
			if err != nil || review.PersonalKind() != "settings" || len(review.Applicable()) != 1 {
				t.Fatalf("missing preferences: %+v %v", review, err)
			}
			body, _ := json.Marshal(review.Changes)
			if strings.Contains(string(body), "private-value") {
				t.Fatal("preference value displayed")
			}
			files, err := ReadApprovalFileText(cfg, repo, review.Digest())
			if err != nil || len(files) != 1 || files[0].Path != review.Changes[0].Path {
				t.Fatalf("changed lines: %+v %v", files, err)
			}
			body, _ = json.Marshal(files)
			if text := string(body); strings.Contains(text, "private-value") || !strings.Contains(text, "unreviewed") || !strings.Contains(text, HiddenValue) {
				t.Fatalf("changed lines: %s", text)
			}
			if _, err := ReadApprovalFileText(cfg, repo, "another"); !errors.Is(err, ErrHostFilesChanged) {
				t.Fatalf("lines of another review: %v", err)
			}
			if _, err := review.Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
			again, dir := start()
			if !strings.Contains(hostFileBody(t, filepath.Join(dir, settings)), "unreviewed") || current(dir)[repo] != next {
				t.Fatal("missing acknowledged preference or resume")
			}
			writeCopyFixture(t, filepath.Join(dir, settings), `{"theme":"unreviewed","token":"private-value","modelProvider":"gemini"}`)
			if err := again.save(h, dir); err != nil {
				t.Fatal(err)
			}
			if review, err = ReviewApprovalFiles(cfg, repo); err != nil || review.Pending() {
				t.Fatalf("generated change %+v %v", review, err)
			}
			stale, staleDir := start()
			seed(home, map[string]string{repo: first})
			seed(staleDir, map[string]string{repo: "642d04d9-f42c-45e0-8def-8719daaae3a0"})
			if err := stale.save(h, staleDir); err != nil || current(home)[repo] != first {
				t.Fatal("stale editor replaced newer resume hint", err)
			}
			seed(home, map[string]string{repo: next})
			seed(dir, map[string]string{repo: "invalid"})
			if err := again.save(h, dir); err == nil || current(home)[repo] != next {
				t.Fatal("malformed resume accepted")
			}
			seed(dir, map[string]string{repo: next})
			if err := os.Remove(filepath.Join(dir, settings)); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(home, settings), filepath.Join(dir, settings)); err != nil {
				t.Fatal(err)
			}
			if err := again.save(h, dir); err == nil {
				t.Fatal("linked preferences accepted")
			}
			writeCopyFixture(t, filepath.Join(home, last), "interrupted")
			recovered, recovery := start()
			seed(recovery, map[string]string{repo: first})
			if err := recovered.save(h, recovery); err != nil || hostFileBody(t, filepath.Join(home, last)) != "interrupted" {
				t.Fatal("corrupt recall data lost", err)
			}
		})
	}
}
