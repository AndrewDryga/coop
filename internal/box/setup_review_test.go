package box

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/scaffold"
)

func TestSetupHookPublication(t *testing.T) {
	for _, scenario := range []string{"writer", "failure", "edit", "decline", "helper", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			pinHome(t)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			repo := hostFilesProject(t.TempDir())
			if out, err := exec.Command("git", "-C", repo, "init", "-q", "--template=").CombinedOutput(); err != nil {
				t.Fatalf("%s: %v", out, err)
			}
			ctx := t.Context()
			const gate = ".claude/hooks/commit-gate.sh"
			settings := filepath.Join(repo, ".claude/settings.json")
			var writer *os.File
			if scenario == "writer" {
				var err error
				writer, err = registerMountWriter(ctx, repo)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = writer.Close() })
			} else {
				putHostFile(t, repo, gate, "existing script\n", 0755)
				putHostFile(t, repo, ".githooks/pre-push", "existing hook\n", 0755)
			}
			setup := func() []scaffold.Notice {
				t.Helper()
				notices, err := FinishSetup(ctx, repo, nil, []scaffold.Notice{{PendingGate: "claude"}}, true)
				if err != nil {
					t.Fatal(err)
				}
				return notices
			}
			if scenario == "writer" {
				putHostFile(t, repo, gate, scaffold.GeneratedGate("claude", nil), 0755)
			}
			setup()
			groups, err := setupGroups(repo)
			if err != nil || len(groups) != 1 || len(groups[0].Changes) != 2 {
				t.Fatalf("groups %v: %v", groups, err)
			}
			group := groups[0]
			checkOff := func() {
				t.Helper()
				if _, err := os.Stat(settings); !os.IsNotExist(err) || checkedHookPath(t, repo) != "" {
					t.Fatalf("enabled hooks: %v", err)
				}
			}
			checkOff()
			switch scenario {
			case "writer":
				if !group.Waiting() {
					t.Fatal("missing writer hold")
				}
				if _, err := group.Publish(ctx); !errors.Is(err, ErrHostFilesChanged) {
					t.Fatal(err)
				}
				if err := EnableSetupHooks(repo, group.setup.Hooks); err == nil {
					t.Fatal("reviewed setup ignored writer")
				}
				checkOff()
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
			case "decline":
				if _, err := group.Dismiss(ctx); err != nil {
					t.Fatal(err)
				}
				if notices := setup(); len(notices) != 0 {
					t.Fatalf("asked again: %v", notices)
				}
				if groups, err := setupGroups(repo); err != nil || len(groups) != 0 {
					t.Fatalf("decline lost: %v", err)
				}
				checkOff()
				return
			case "missing":
				if err := os.Remove(filepath.Join(repo, gate)); err != nil {
					t.Fatal(err)
				}
				if groups, err := setupGroups(repo); err != nil || len(groups) != 1 || len(groups[0].Changes) != 1 {
					t.Fatalf("independent setup lost: %v", err)
				}
				if _, err := group.Publish(ctx); err == nil {
					t.Fatal("published missing helper")
				}
				checkOff()
				return
			case "helper":
				hostFilePublishStep = func(step string, _ *os.File, _ string) error {
					if step == "renamed" {
						putHostFile(t, repo, gate, "different script\n", 0755)
					}
					return nil
				}
				defer func() { hostFilePublishStep = nil }()
				if _, err := group.Publish(ctx); err == nil {
					t.Fatal("published changed helper")
				}
				checkOff()
				return
			case "edit", "failure":
				putHostFile(t, repo, ".git/config.lock", "busy", 0600)
				if scenario == "edit" {
					hostFilePublishStep = func(step string, _ *os.File, _ string) error {
						if step == "renamed" {
							putHostFile(t, repo, ".claude/settings.json", "editor\n", 0644)
						}
						return nil
					}
					defer func() { hostFilePublishStep = nil }()
				}
				if _, err := group.Publish(ctx); err == nil {
					t.Fatal("ignored Git write failure")
				}
				if scenario == "edit" {
					if data, err := os.ReadFile(settings); err != nil || string(data) != "editor\n" {
						t.Fatalf("lost concurrent edit: %q %v", data, err)
					}
					return
				}
				checkOff()
				if err := os.Remove(filepath.Join(repo, ".git/config.lock")); err != nil {
					t.Fatal(err)
				}
			}
			groups, err = setupGroups(repo)
			if err != nil || len(groups) != 1 {
				t.Fatalf("retry: %v", err)
			}
			if _, err := groups[0].Publish(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(settings); err != nil || checkedHookPath(t, repo) != ".githooks" {
				t.Fatalf("retry: %v", err)
			}
		})
	}
}

func checkedHookPath(t *testing.T, repo string) string {
	t.Helper()
	value, set, err := scaffold.ReadHooksPath(repo)
	if err != nil || set != (value != "") {
		t.Fatalf("read core.hooksPath: %q, set %t, %v", value, set, err)
	}
	return value
}
