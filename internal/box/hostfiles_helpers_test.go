package box

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/fsfilter"
)

const reviewedServer = `{"mcpServers":{"docs":{"command":"node","args":["tools/review.js"]}}}` + "\n"

func TestHostFilesApprovalBindsHelper(t *testing.T) {
	for _, op := range []string{"edited", "created", "removed", "mode", "link", "staged", "renamed", "declined"} {
		t.Run(op, func(t *testing.T) {
			repo, start := hostFilesFixture(t)
			const tool = "tools/review.js"
			file := filepath.Join(repo, tool)
			write := func(body string) { putHostFile(t, repo, tool, body, 0644) }
			putHostFile(t, repo, ".gitignore", "tools/review.js\n", 0644)
			switch op {
			case "created":
			case "link":
				for _, name := range []string{"one", "two"} {
					putHostFile(t, repo, "tools/"+name, "// same\n", 0644)
				}
				if err := os.Symlink("one", file); err != nil {
					t.Fatal(err)
				}
			default:
				write("// before\n")
			}
			box := start()
			putHostFile(t, box.Source(), ".mcp.json", reviewedServer, 0644)
			box.close()
			review := hostFileReview(t, repo)
			if len(review.Applicable()) != 1 {
				t.Fatalf("not reviewable: %+v", review)
			}
			switch op {
			case "mode":
				if err := os.Chmod(file, 0755); err != nil {
					t.Fatal(err)
				}
			case "link", "removed":
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				if op == "link" {
					if err := os.Symlink("two", file); err != nil {
						t.Fatal(err)
					}
				}
			case "staged", "renamed":
				hostFilePublishStep = func(step string, _ *os.File, name string) error {
					if step == "renamed" && op == step && name == ".mcp.json" {
						if err := os.Rename(filepath.Join(repo, "tools"), filepath.Join(repo, "old-tools")); err != nil {
							t.Fatal(err)
						}
						write("// before\n")
					}
					if step == "staged" && op == step && strings.Contains(name, "mcp.json") {
						write("// during\n")
					}
					return nil
				}
				t.Cleanup(func() { hostFilePublishStep = nil })
			case "declined":
				if _, err := review.Dismiss(t.Context()); err != nil {
					t.Fatal(err)
				}
				write("// later\n")
				if hostFileReview(t, repo).Pending() {
					t.Fatal("unchanged declined setting prompted again")
				}
				return
			default:
				write("// later\n")
			}
			if result, err := review.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) || len(result.Published) != 0 {
				t.Fatalf("stale review: %+v, %v", result, err)
			}
			if got := hostFileBody(t, filepath.Join(repo, ".mcp.json")); got != "absent" {
				t.Fatalf("activated %q", got)
			}
			hostFilePublishStep = nil // a fresh approval has no concurrent edit
			current := hostFileReview(t, repo)
			if current.Digest() == review.Digest() {
				t.Fatal("helper change not bound to approval")
			}
			if _, err := current.Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHostFilesReviewKeepsProgramAndSettingsTogether(t *testing.T) {
	const server = `{"mcpServers":{"docs":{"command":"bash","args":["tools/check.sh"]}}}` + "\n"
	repo, start := hostFilesFixture(t)
	b := start()
	putHostFile(t, b.Source(), ".mcp.json", server, 0644)
	putHostFile(t, b.Source(), "tools/check.sh", "true # reviewed\n", 0755)
	putHostFile(t, b.Source(), ".claude/hooks/other.sh", "true\n", 0755)
	putHostFile(t, repo, "tools/check.sh", "true # host\n", 0755)
	first := hostFileReview(t, repo)
	if applicable := first.Applicable(); len(applicable) != 1 || applicable[0].Path != ".claude/hooks/other.sh" {
		t.Fatalf("unrelated change: %+v", first)
	}
	if result, err := first.Publish(t.Context()); err != nil || !slices.Equal(result.Published, []string{".claude/hooks/other.sh"}) {
		t.Fatalf("publish: %+v %v", result, err)
	}
	if got := hostFileBody(t, filepath.Join(repo, ".mcp.json")); got != "absent" {
		t.Fatalf("activated %q", got)
	}
	if after := hostFileReview(t, repo); len(after.Applicable()) != 0 || len(after.Changes) != 2 {
		t.Fatalf("conflict vanished after unrelated publication: %+v", after)
	}
	putHostFile(t, repo, "tools/check.sh", "true\n", 0755)
	fixed := hostFileReview(t, repo)
	if len(fixed.Applicable()) != 2 {
		t.Fatalf("missing repaired group: %+v", fixed)
	}
	hostFilePublishStep = func(step string, _ *os.File, name string) error {
		if step == "staged" && strings.Contains(name, "mcp.json") && hostFileBody(t, filepath.Join(repo, "tools/check.sh")) != "true # reviewed\n" {
			t.Error("setting would be applied before its program")
		}
		return nil
	}
	t.Cleanup(func() { hostFilePublishStep = nil })
	if result, err := fixed.Publish(t.Context()); err != nil || len(result.Published) != 2 {
		t.Fatalf("group %+v %v", result, err)
	}
}

func TestHostFilesOlderWriterAndStaleAdmission(t *testing.T) {
	repo, start := hostFilesFixture(t)
	older := start()
	b := start()
	putHostFile(t, b.Source(), ".mcp.json", reviewedServer, 0644)
	b.close()
	waiting := hostFileReview(t, repo)
	if !waiting.Waiting() || len(waiting.Applicable()) != 0 {
		t.Fatal("another box still owns a writable path")
	}
	stale, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	older.close()
	current := hostFileReview(t, repo)
	if len(current.Applicable()) != 1 {
		t.Fatalf("remained blocked: %+v", current)
	}
	// A new writer may appear while a person reviews the file.
	another := start()
	if _, err := current.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatalf("unexpected result with new writer: %v", err)
	}
	another.close()
	if _, err := current.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if old, err := prepareHostFiles(t.Context(), repo, stale, "claude", ""); err == nil {
		old.close()
		t.Fatal("stale snapshot accepted after approval")
	}
	next := start()
	putHostFile(t, next.Source(), ".mcp.json", strings.Replace(reviewedServer, "docs", "docs2", 1), 0644)
	if after := hostFileReview(t, repo); len(after.Applicable()) != 1 {
		t.Fatalf("reserved name blocked: %+v", after)
	}
}

func TestHostFilesRetainedServiceUsesCapturedRules(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo, start := hostFilesFixture(t)
	b := start()
	putHostFile(t, b.Source(), ".mcp.json", reviewedServer, 0644)
	b.close()
	state, err := serviceStateRoot("filesystem")
	if err != nil {
		t.Fatal(err)
	}
	parent := "coop-fs-" + strings.Repeat("a", 32)
	dir := filepath.Join(state, parent+"-fixture")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	admission := filesystemAdmission{dir: dir, record: filesystemRecord{Version: 1, Parent: parent, Endpoint: "test", DaemonID: "daemon", Workspace: repo, Services: true, Helper: filesystemRef(parent, "owner"), Supervisor: supervisorLabelValue(workspaceScope(repo), os.Getpid())}}
	if err := admission.registerWriter(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := readFilesystemRecord(dir); err != nil {
		t.Fatal(err)
	}
	if !hostFileReview(t, repo).Waiting() {
		t.Fatal("writer still capturing its policy")
	}
	readonly := map[string]any{"type": "bind", "target": "/workspace", "read_only": true}
	if serviceBindsReadOnly([]any{readonly, map[string]any{"type": "bind", "target": "/data"}}) {
		t.Fatal("another writable bind was ignored")
	}
	admission.record.ReadOnlyService = serviceBindsReadOnly([]any{readonly})
	if err := admission.persist(); err != nil {
		t.Fatal(err)
	}
	if hostFileReview(t, repo).Waiting() {
		t.Fatal("read-only service blocked an approval")
	}
	admission.record.ReadOnlyService = false
	if err := admission.persist(); err != nil {
		t.Fatal(err)
	}
	policy := fsfilter.Admission{Roots: []fsfilter.Policy{{}}}
	for _, protected := range []bool{false, true} {
		if protected {
			policy.Roots[0].Reserved = []fsfilter.Entry{{Path: "tools/review.js", Flags: fsfilter.ReadOnly}}
		}
		if err := filesystemJSON(filepath.Join(dir, "policy.json"), policy); err != nil {
			t.Fatal(err)
		}
		if review := hostFileReview(t, repo); review.Waiting() == protected {
			t.Fatalf("protected=%v, %+v", protected, review)
		}
	}
}

func TestHostFilesKeepRelatedProgramsWhenSettingWaits(t *testing.T) {
	for _, op := range []string{"deleted", "writer"} {
		t.Run(op, func(t *testing.T) {
			repo, start := hostFilesFixture(t)
			b := start()
			settings := `{"hooks":[{"command":"bash tools/check.sh"}]}`
			if op == "deleted" {
				if err := os.Remove(filepath.Join(b.Source(), "tools/check.sh")); err != nil {
					t.Fatal(err)
				}
			} else {
				settings = `{"hooks":[{"command":"bash tools/check.sh && bash tools/another.sh"}]}`
				putHostFile(t, b.Source(), "tools/check.sh", "true # changed\n", 0755)
			}
			putHostFile(t, b.Source(), ".claude/settings.json", settings+"\n", 0644)
			review := hostFileReview(t, repo)
			if !review.Waiting() || len(review.Applicable()) != 0 {
				t.Fatalf("incomplete hold: %+v", review)
			}
			if result, err := review.Publish(t.Context()); err != nil || len(result.Published) != 0 {
				t.Fatalf("result %+v, %v", result, err)
			}
			if got := hostFileBody(t, filepath.Join(repo, "tools/check.sh")); got != "true\n" {
				t.Fatal("program was changed")
			}
			if after := hostFileReview(t, repo); len(after.Changes) != 2 {
				t.Fatalf("lost proposal %+v", after)
			}
		})
	}
}

func TestHostHelperPolicyUsesDiskSpellingAndFrozenParents(t *testing.T) {
	for _, fold := range []bool{true, false} {
		rules := protectedHelpers(fsfilter.Policy{Profile: fsfilter.Profile{Fold: fold, Normalize: fold}, Entries: []fsfilter.Entry{{Path: "Tools/Café", Flags: fsfilter.ReadOnly}, {Path: ".claude/hooks", Flags: fsfilter.Frozen}}})
		if rules.coversName("tools/cafe\u0301") != fold || !rules.coversName(".claude/hooks/new/sub/run") || rules.coversName(".claude/hooks2/other") {
			t.Fatalf("wrong lookup profile %v", rules)
		}
	}
}

func TestHostFilesMountWriterKeepsPersonalReviewsAvailable(t *testing.T) {
	repo, start := hostFilesFixture(t)
	b := start()
	putHostFile(t, b.Source(), ".mcp.json", reviewedServer, 0644)
	b.close()
	var writers []*os.File
	for range 2 {
		w, err := registerMountWriter(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = w.Close() })
		writers = append(writers, w)
	}
	writers[0].Close()
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	if _, err := PrepareNativeHome(t.Context(), cfg, "codex", "work", repo, false); err != nil {
		t.Fatal(err)
	}
	d, err := resolveHistory(repo)
	if err != nil {
		t.Fatal(err)
	}
	h := personalRoleFolder(cfg, d, "codex", "work", false)
	base, err := h.read()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := seedPersonalFiles(dir, map[string]personalFile{"helper.toml": {Data: []byte("one")}}); err != nil {
		t.Fatal(err)
	}
	if err := h.save(t.Context(), base, dir); err != nil {
		t.Fatal(err)
	}
	r, err := ReviewApprovalFiles(cfg, repo)
	if err != nil || r.PersonalKind() != "roles" {
		t.Fatalf("missing personal review: %+v %v", r, err)
	}
	if _, err := r.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, err = ReviewApprovalFiles(cfg, repo)
	if err != nil || !r.Waiting() {
		t.Fatalf("missing waiting review: %+v %v", r, err)
	}
	writers[1].Close()
	r, err = ReviewApprovalFiles(cfg, repo)
	if err != nil || len(r.Applicable()) != 1 {
		t.Fatalf("still waiting: %+v %v", r, err)
	}
}

func TestHostFilesHeldSettingMayStillBeDeclined(t *testing.T) {
	repo, start := hostFilesFixture(t)
	b := start()
	putHostFile(t, b.Source(), ".mcp.json", reviewedServer, 0644)
	r := hostFileReview(t, repo)
	if !r.Waiting() {
		t.Fatal("expected waiting proposal")
	}
	if _, err := r.Dismiss(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.close()
	if hostFileReview(t, repo).Pending() {
		t.Fatal("declined proposal returned on close")
	}
}

func TestHostFilesHoldEveryProgramOfPendingSettings(t *testing.T) {
	const helper = "tools/check.sh"
	const unrelated = ".claude/hooks/other.sh"
	for _, why := range []string{"host changed settings", "first program unavailable"} {
		t.Run(why, func(t *testing.T) {
			repo, start := hostFilesFixture(t)
			b := start()
			commands := `{"docs":{"command":"bash","args":["tools/check.sh"]}}`
			if why == "host changed settings" {
				putHostFile(t, repo, ".mcp.json", "{}\n", 0644)
			} else {
				// The first program in sorted order cannot be read as a regular file.
				if err := os.Mkdir(filepath.Join(repo, "tools/aaa"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("check.sh", filepath.Join(repo, "tools/run.sh")); err != nil {
					t.Fatal(err)
				}
				commands = `{"extra":{"command":"bash","args":["tools/aaa"]},"docs":{"command":"bash","args":["tools/run.sh"]}}`
			}
			putHostFile(t, b.Source(), ".mcp.json", `{"mcpServers":`+commands+"}\n", 0644)
			putHostFile(t, b.Source(), helper, "true # proposed\n", 0755)
			putHostFile(t, b.Source(), unrelated, "true\n", 0755)
			b.close()
			review := hostFileReview(t, repo)
			if got := review.Applicable(); len(got) != 1 || got[0].Path != unrelated {
				t.Fatalf("only unrelated hook should be ready: %v", hostFileOperations(review))
			}
			if _, err := review.Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := hostFileBody(t, filepath.Join(repo, helper)); got != "true\n" {
				t.Fatal("published a program without its settings")
			}
			if got := hostFileReview(t, repo); len(got.Changes) != 2 || len(got.Applicable()) != 0 {
				t.Fatalf("lost the pending group: %v", hostFileOperations(got))
			}
			if why == "host changed settings" {
				if err := os.Remove(filepath.Join(repo, ".mcp.json")); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(filepath.Join(repo, "tools/aaa")); err != nil {
					t.Fatal(err)
				}
				putHostFile(t, repo, "tools/aaa", "true\n", 0755)
			}
			fixed := hostFileReview(t, repo)
			if len(fixed.Applicable()) != 2 {
				t.Fatalf("repaired group: %v", hostFileOperations(fixed))
			}
			if got, err := fixed.Publish(t.Context()); err != nil || len(got.Published) != 2 {
				t.Fatalf("repaired publication: %v %v", got, err)
			}
		})
	}
}
