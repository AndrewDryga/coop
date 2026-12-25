//go:build providere2e

package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

func TestProviderScriptedForkSessionProcess(t *testing.T) {
	suite := newDirectProcessSuite(t)

	t.Run("isolated fork resumes in its private home", func(t *testing.T) {
		resetForkProcessRepo(t, suite)
		const name, provider, account = "private-home", "claude", "personal"
		const model, effort = "fork-model-claude", "high"
		ws := forkspace.Workspace(suite.layout.Repo, name)
		target := forkProcessTarget(provider, model, effort, account)
		result, trace := runForkProcess(t, suite, []string{name, target, "--isolated"}, provider)
		assertForkProcessSuccess(t, result, provider)
		id := forkctl.ReadForkSession(ws, provider, account)
		if id == "" {
			t.Fatal("no session saved for isolated fork")
		}
		assertForkProcessContract(t, suite, trace, ws, provider, account, forkStartArgv(provider, model, effort, id), model, effort)
		if processNativeHome(t, suite.layout, provider, account, ws) == processNativeHome(t, suite.layout, provider, account, suite.layout.Repo) {
			t.Fatal("isolated session uses the parent home")
		}
		writeForkProviderSession(t, suite, provider, account, ws, id, "cli", time.Now())
		result, trace = runForkProcess(t, suite, []string{name}, provider)
		assertForkProcessSuccess(t, result, provider)
		assertForkProcessContract(t, suite, trace, ws, provider, account, forkResumeArgv(provider, model, effort, id), model, effort)
	})

	t.Run("fresh resume new and remembered provider", func(t *testing.T) {
		resetForkProcessRepo(t, suite)
		name, provider, account := "session-life", "claude", "personal"
		ws := forkspace.Workspace(suite.layout.Repo, name)
		model, effort := "fork-model-claude", "high"
		target := forkProcessTarget(provider, model, effort, account)

		result, trace := runForkProcess(t, suite, []string{name, target}, provider)
		id := forkctl.ReadForkSession(ws, provider, account)
		assertForkProcessSuccess(t, result, provider)
		assertForkProcessContract(t, suite, trace, ws, provider, account, forkStartArgv(provider, model, effort, id), model, effort)
		if id == "" {
			t.Fatal("fresh fork did not persist its explicit session id")
		}
		writeForkProviderSession(t, suite, provider, account, ws, id, "cli", time.Now())
		persistent := filepath.Join(ws, "uncommitted-note.txt")
		if err := os.WriteFile(persistent, []byte("keep across re-entry\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// With no target, the fork reopens on the whole target it was made with: Claude, its model and
		// effort, and the personal account.
		result, trace = runForkProcess(t, suite, []string{name}, provider)
		assertForkProcessSuccess(t, result, provider)
		assertForkProcessContract(t, suite, trace, ws, provider, account, forkResumeArgv(provider, model, effort, id), model, effort)
		if data, err := os.ReadFile(persistent); err != nil || string(data) != "keep across re-entry\n" {
			t.Fatalf("fork work did not persist across re-entry: %q, %v", data, err)
		}

		result, trace = runForkProcess(t, suite, []string{name, "--new"}, provider)
		newID := forkctl.ReadForkSession(ws, provider, account)
		assertForkProcessSuccess(t, result, provider)
		assertForkProcessContract(t, suite, trace, ws, provider, account, forkStartArgv(provider, model, effort, newID), model, effort)
		if newID == "" || newID == id {
			t.Fatalf("--new id = %q, want a new value distinct from %q", newID, id)
		}

		// --fresh still remembers the target before destroying the old workspace.
		result, trace = runForkProcess(t, suite, []string{name, "--fresh", "--force", "--yes"}, provider)
		freshID := forkctl.ReadForkSession(ws, provider, account)
		assertForkProcessSuccess(t, result, provider)
		assertForkProcessContract(t, suite, trace, ws, provider, account, forkStartArgv(provider, model, effort, freshID), model, effort)
		if freshID == "" || freshID == newID {
			t.Fatalf("--fresh id = %q, prior %q", freshID, newID)
		}

		result, trace = suite.run(t, []string{"fork", "providerless"}, processScenario("claude", nil, 0, ""))
		if result.ExitCode != 2 || result.Err != nil || len(trace) != 0 || pathExists(forkspace.Workspace(suite.layout.Repo, "providerless")) {
			t.Fatalf("providerless fork = exit %d err %v trace %d exists %v\n%s", result.ExitCode, result.Err, len(trace), pathExists(forkspace.Workspace(suite.layout.Repo, "providerless")), result.Stderr)
		}
	})

	t.Run("provider account cwd and id isolation", func(t *testing.T) {
		resetForkProcessRepo(t, suite)
		name, account := "switchboard", "work"
		ws := forkspace.Workspace(suite.layout.Repo, name)
		ids := map[string]string{}
		for _, provider := range suite.providers {
			model := "fork-model-" + provider
			effort := directLabelEffort(provider)
			target := forkProcessTarget(provider, model, effort, account)
			result, trace := runForkProcess(t, suite, []string{name, target}, provider)
			assertForkProcessSuccess(t, result, provider)
			id := forkctl.ReadForkSession(ws, provider, account)
			if !providerPresetsSession(provider) {
				id = "11111111-2222-4333-8444-000000000001"
				if err := forkctl.SaveForkSession(ws, provider, account, id); err != nil {
					t.Fatal(err)
				}
			} else if id == "" {
				t.Fatalf("%s fresh run did not persist an exact session id", provider)
			}
			ids[provider] = id
			assertForkProcessContract(t, suite, trace, ws, provider, account, forkStartArgv(provider, model, effort, id), model, effort)

			// Wrong-cwd/same-id history alone must not resume. Providers with explicit IDs also
			// reject a correct-cwd/different-id history before the exact match is installed.
			wrongCwd := filepath.Join(filepath.Dir(ws), "wrong-cwd")
			writeForkProviderSessionAt(t, suite, provider, account, ws, wrongCwd, id, "cli", time.Now())
			if provider != "codex" {
				writeForkProviderSession(t, suite, provider, account, ws, "99999999-2222-4333-8444-000000000009", "cli", time.Now())
			}
			result, trace = runForkProcess(t, suite, []string{name, target}, provider)
			assertForkProcessSuccess(t, result, provider)
			assertForkProcessContract(t, suite, trace, ws, provider, account, forkStartArgv(provider, model, effort, id), model, effort)

			writeForkProviderSession(t, suite, provider, account, ws, id, "cli", time.Now().Add(-3*time.Minute))
			if provider == "codex" {
				writeForkProviderSession(t, suite, provider, account, ws, "11111111-2222-4333-8444-000000000002", "exec", time.Now().Add(time.Minute))
				writeForkProviderSession(t, suite, provider, "personal", ws, "11111111-2222-4333-8444-000000000003", "cli", time.Now().Add(2*time.Minute))
			}

			result, trace = runForkProcess(t, suite, []string{name, target}, provider)
			assertForkProcessSuccess(t, result, provider)
			assertForkProcessContract(t, suite, trace, ws, provider, account, forkResumeArgv(provider, model, effort, id), model, effort)

			// Every adapter gets a process-level --new proof. Codex and Antigravity write their
			// provider-minted ID during the child run; the preset-ID providers receive a new
			// Coop-owned UUID in argv.
			newScenario := processScenario(provider, nil, 0, "")
			if !providerPresetsSession(provider) {
				newScenario["native_session"] = map[string]string{
					"account": account, "cwd": ws, "id": "11111111-2222-4333-8444-000000000004",
				}
			}
			result, trace = runForkProcessScenario(t, suite, []string{name, target, "--new"}, newScenario)
			newID := forkctl.ReadForkSession(ws, provider, account)
			assertForkProcessSuccess(t, result, provider)
			assertForkProcessContract(t, suite, trace, ws, provider, account, forkStartArgv(provider, model, effort, newID), model, effort)
			if newID == "" || newID == id {
				t.Fatalf("%s --new id = %q, want a new value distinct from %q", provider, newID, id)
			}
			if providerPresetsSession(provider) {
				writeForkProviderSession(t, suite, provider, account, ws, newID, "cli", time.Now())
			}
			ids[provider] = newID
		}

		var explicitIDs []string
		for _, provider := range []string{"claude", "grok"} {
			if ids[provider] == "" || slices.Contains(explicitIDs, ids[provider]) {
				t.Fatalf("provider %s reused or omitted explicit id %q across providers: %v", provider, ids[provider], explicitIDs)
			}
			explicitIDs = append(explicitIDs, ids[provider])
		}

		// The same provider in another account gets another explicit id even if that account's
		// history contains the work account's id; switching back resumes each scoped conversation.
		provider := "claude"
		model, effort := "fork-model-claude", "high"
		writeForkProviderSession(t, suite, provider, "personal", ws, ids[provider], "cli", time.Now())
		personalTarget := forkProcessTarget(provider, model, effort, "personal")
		result, trace := runForkProcess(t, suite, []string{name, personalTarget}, provider)
		personalID := forkctl.ReadForkSession(ws, provider, "personal")
		assertForkProcessSuccess(t, result, provider)
		assertForkProcessContract(t, suite, trace, ws, provider, "personal", forkStartArgv(provider, model, effort, personalID), model, effort)
		if personalID == "" || personalID == ids[provider] {
			t.Fatalf("personal id %q reused work id %q", personalID, ids[provider])
		}
		writeForkProviderSession(t, suite, provider, "personal", ws, personalID, "cli", time.Now())

		for _, row := range []struct {
			account, id string
		}{{"work", ids[provider]}, {"personal", personalID}} {
			target := forkProcessTarget(provider, model, effort, row.account)
			result, trace = runForkProcess(t, suite, []string{name, target}, provider)
			assertForkProcessSuccess(t, result, provider)
			assertForkProcessContract(t, suite, trace, ws, provider, row.account, forkResumeArgv(provider, model, effort, row.id), model, effort)
		}
	})

	t.Run("cwd history is not adopted as a session hint", func(t *testing.T) {
		resetForkProcessRepo(t, suite)
		account := "work"

		codexWS, err := forkspace.Setup(suite.layout.Repo, "cwd-history")
		if err != nil {
			t.Fatal(err)
		}
		oldCodexID := "11111111-2222-4333-8444-000000000011"
		writeForkProviderSession(t, suite, "codex", account, codexWS, oldCodexID, "cli", time.Now())
		codexTarget := forkProcessTarget("codex", "fork-model-codex", "high", account)
		result, trace := runForkProcess(t, suite, []string{"cwd-history", codexTarget}, "codex")
		assertForkProcessSuccess(t, result, "codex")
		assertForkProcessContract(t, suite, trace, codexWS, "codex", account,
			forkStartArgv("codex", "fork-model-codex", "high", ""), "fork-model-codex", "high")
		if got := forkctl.ReadForkSession(codexWS, "codex", account); got != "" {
			t.Fatalf("cwd history was adopted as exact hint %q", got)
		}
	})

	t.Run("shared container workdir keeps codex forks distinct", func(t *testing.T) {
		resetForkProcessRepo(t, suite)
		override := *suite
		override.env = replaceProcessEnv(suite.env, "COOP_WORKDIR", "/workspace/fork")
		provider, account := "codex", "work"
		model, effort := "fork-model-codex", "high"
		target := forkProcessTarget(provider, model, effort, account)
		oldID := "11111111-2222-4333-8444-000000000000"
		writeForkProviderSessionAt(t, &override, provider, account, suite.layout.Repo, "/workspace/fork", oldID, "cli", time.Now().Add(-time.Hour))
		noSessionName := "workdir-no-session"
		result, trace := runForkProcess(t, &override, []string{noSessionName, target}, provider)
		assertForkProcessSuccess(t, result, provider)
		noSessionWS := forkspace.Workspace(suite.layout.Repo, noSessionName)
		assertForkProcessContractWorkdir(t, &override, trace, noSessionWS, "/workspace/fork", provider, account, forkStartArgv(provider, model, effort, ""), model, effort)
		if got := forkctl.ReadForkSession(noSessionWS, provider, account); got != "" {
			t.Fatalf("fresh run with no new native session captured old id %q", got)
		}
		staleID := "11111111-2222-4333-8444-000000000099"
		replacementID := "11111111-2222-4333-8444-000000000003"
		if err := forkctl.SaveForkSession(noSessionWS, provider, account, staleID); err != nil {
			t.Fatal(err)
		}
		replacementScenario := processScenario(provider, nil, 0, "")
		replacementScenario["native_session"] = map[string]string{"account": account, "cwd": "/workspace/fork", "id": replacementID}
		result, trace = runForkProcessScenario(t, &override, []string{noSessionName, target}, replacementScenario)
		assertForkProcessSuccess(t, result, provider)
		assertForkProcessContractWorkdir(t, &override, trace, noSessionWS, "/workspace/fork", provider, account, forkStartArgv(provider, model, effort, ""), model, effort)
		if got := forkctl.ReadForkSession(noSessionWS, provider, account); got != replacementID {
			t.Fatalf("stale Codex hint was replaced with %q, want %q", got, replacementID)
		}
		rows := []struct {
			name, id string
		}{
			{"workdir-a", "11111111-2222-4333-8444-000000000001"},
			{"workdir-b", "11111111-2222-4333-8444-000000000002"},
		}
		for _, row := range rows {
			ws := forkspace.Workspace(suite.layout.Repo, row.name)
			scenario := processScenario(provider, nil, 0, "")
			scenario["native_session"] = map[string]string{"account": account, "cwd": "/workspace/fork", "id": row.id}
			result, trace := runForkProcessScenario(t, &override, []string{row.name, target}, scenario)
			assertForkProcessSuccess(t, result, provider)
			assertForkProcessContractWorkdir(t, &override, trace, ws, "/workspace/fork", provider, account, forkStartArgv(provider, model, effort, row.id), model, effort)
			if got := forkctl.ReadForkSession(ws, provider, account); got != row.id {
				t.Fatalf("fork %s discovered id %q, want %q", row.name, got, row.id)
			}
		}
		for _, row := range rows {
			ws := forkspace.Workspace(suite.layout.Repo, row.name)
			result, trace := runForkProcess(t, &override, []string{row.name, target}, provider)
			assertForkProcessSuccess(t, result, provider)
			assertForkProcessContractWorkdir(t, &override, trace, ws, "/workspace/fork", provider, account, forkResumeArgv(provider, model, effort, row.id), model, effort)
			if got := forkctl.ReadForkSession(ws, provider, account); got != row.id {
				t.Fatalf("fork %s resume changed exact hint to %q, want %q", row.name, got, row.id)
			}
		}
		// A Codex --new run that exits before creating history must still abandon the old hint;
		// the next entry starts fresh instead of silently returning to the discarded conversation.
		emptyNew := rows[0]
		emptyWS := forkspace.Workspace(suite.layout.Repo, emptyNew.name)
		result, trace = runForkProcess(t, &override, []string{emptyNew.name, target, "--new"}, provider)
		assertForkProcessSuccess(t, result, provider)
		assertForkProcessContractWorkdir(t, &override, trace, emptyWS, "/workspace/fork", provider, account, forkStartArgv(provider, model, effort, ""), model, effort)
		if got := forkctl.ReadForkSession(emptyWS, provider, account); got != "" {
			t.Fatalf("sessionless Codex --new retained old hint %q", got)
		}
	})

	t.Run("codex discovery serializes one home not unrelated repositories", func(t *testing.T) {
		resetForkProcessRepo(t, suite)
		override := *suite
		override.env = replaceProcessEnv(suite.env, "COOP_WORKDIR", "/workspace/fork")
		provider, account := "codex", "work"
		target := forkProcessTarget(provider, "fork-model-codex", "high", account)

		// The first run deliberately creates no native session and waits inside the provider.
		override.reset(t, processScenario(provider, nil, 0, "wait"))
		first, err := procharness.Start(procharness.Command{
			Path: override.coopBin, Args: []string{"fork", "overlap-a", target},
			Dir: override.layout.Repo, Env: override.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond, Terminal: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer first.Cleanup()
		firstReady := awaitProcessEvent(t, override.layout.Trace, "provider", "ready")
		sameCtx, sameCancel := context.WithTimeout(context.Background(), wait.Deadline)
		same := procharness.Run(sameCtx, procharness.Command{
			Path: override.coopBin, Args: []string{"fork", "overlap-same", target},
			Dir: override.layout.Repo, Env: override.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond, Terminal: true,
		})
		sameCancel()
		if same.Err != nil || same.ExitCode != 1 || !strings.Contains(same.Stderr, "another interactive codex session is active") {
			t.Fatalf("same-home contender = exit %d err %v\nstderr:\n%s", same.ExitCode, same.Err, same.Stderr)
		}
		// One prompt with -p is headless, so the session lock does not refuse it; this suite runs
		// offline, where the prompt is refused for having no network instead (the lock's headless
		// reading is covered in internal/agent).
		promptCtx, promptCancel := context.WithTimeout(context.Background(), wait.Deadline)
		promptResult := procharness.Run(promptCtx, procharness.Command{
			Path: override.coopBin, Args: []string{target, "-p", "fixture prompt"},
			Dir: override.layout.Repo, Env: override.env, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
		promptCancel()
		if promptResult.Err != nil || promptResult.ExitCode != 1 ||
			!strings.Contains(promptResult.Stderr, "cannot answer a prompt offline") ||
			strings.Contains(promptResult.Stderr, "another interactive") {
			t.Fatalf("Codex -p beside a session = exit %d err %v\nstderr:\n%s", promptResult.ExitCode, promptResult.Err, promptResult.Stderr)
		}

		// Put the contender in another parent repository while keeping ConfigDir/account/cwd shared.
		// Complete native homes keep these repositories independent despite identical container cwd.
		secondRepo := filepath.Join(override.layout.Root, "repo-overlap-b")
		if err := os.MkdirAll(secondRepo, 0o700); err != nil {
			t.Fatal(err)
		}
		gitBin, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		initProcessRepo(t, gitBin, secondRepo, override.env)

		// Give the contender its own immutable scenario. Its native session must never be
		// discovered in A's separate home even while both run concurrently.
		secondID := "11111111-2222-4333-8444-000000000010"
		secondScenario := processScenario(provider, nil, 0, "")
		secondScenario["native_session"] = map[string]string{"account": account, "cwd": "/workspace/fork", "id": secondID}
		data, err := json.Marshal(secondScenario)
		if err != nil {
			t.Fatal(err)
		}
		secondScenarioPath := filepath.Join(override.layout.Plans, "fork-overlap-b.json")
		if err := os.WriteFile(secondScenarioPath, append(data, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		secondEnv := replaceProcessEnv(override.env, "COOP_PROVIDER_FIXTURE_SCENARIO", secondScenarioPath)
		contenderCtx, contenderCancel := context.WithTimeout(context.Background(), wait.Deadline)
		contended := procharness.Run(contenderCtx, procharness.Command{
			Path: override.coopBin, Args: []string{"fork", "overlap-b", target},
			Dir: secondRepo, Env: secondEnv, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond, Terminal: true,
		})
		contenderCancel()
		if contended.Err != nil || contended.ExitCode != 0 {
			t.Fatalf("cross-repo contender = exit %d err %v\nstderr:\n%s", contended.ExitCode, contended.Err, contended.Stderr)
		}
		// Ordinary and consult launches in B retain the same independent home selection.
		directCtx, directCancel := context.WithTimeout(context.Background(), wait.Deadline)
		direct := procharness.Run(directCtx, procharness.Command{
			Path: override.coopBin, Args: []string{target}, Dir: secondRepo, Env: secondEnv,
			MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond, Terminal: true,
		})
		directCancel()
		if direct.Err != nil || direct.ExitCode != 0 {
			t.Fatalf("direct contender = exit %d err %v\nstderr:\n%s", direct.ExitCode, direct.Err, direct.Stderr)
		}
		consultEnv := replaceProcessEnv(secondEnv, "COOP_HOMES", "1")
		peerTarget := providerPairTarget("claude")
		question := "independent repository question"
		consultScenario := consultProcessScenario(provider, suite.providers,
			[]consultCallSpec{{Target: "claude", Mode: "fresh", Prompt: question, ExitCode: 0}},
			[]consultStepSpec{consultPairStep(peerTarget, "fresh", "usable", question, "independent reply")})
		consultData, err := json.Marshal(consultScenario)
		if err != nil {
			t.Fatal(err)
		}
		consultPath := filepath.Join(override.layout.Plans, "fork-overlap-consult.json")
		if err := os.WriteFile(consultPath, consultData, 0600); err != nil {
			t.Fatal(err)
		}
		consultEnv = replaceProcessEnv(consultEnv, "COOP_PROVIDER_FIXTURE_SCENARIO", consultPath)
		consultCtx, consultCancel := context.WithTimeout(context.Background(), wait.Deadline)
		consult := procharness.Run(consultCtx, procharness.Command{
			Path: override.coopBin, Args: []string{target, "--peer", peerTarget.String()},
			Dir: secondRepo, Env: consultEnv, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond, Terminal: true,
		})
		consultCancel()
		if consult.Err != nil || consult.ExitCode != 0 {
			t.Fatalf("consult contender = exit %d err %v\nstderr:\n%s", consult.ExitCode, consult.Err, consult.Stderr)
		}

		// Codex exec rollouts are source:"exec" and excluded from discovery, so a headless run
		// skips the interactive producer lock; offline, it is refused for having no network.
		execCtx, execCancel := context.WithTimeout(context.Background(), wait.Deadline)
		execResult := procharness.Run(execCtx, procharness.Command{
			Path: override.coopBin, Args: []string{target, "--", "exec", "fixture prompt"},
			Dir: secondRepo, Env: secondEnv, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond,
		})
		execCancel()
		if execResult.Err != nil || execResult.ExitCode != 1 ||
			!strings.Contains(execResult.Stderr, "cannot answer a prompt offline") ||
			strings.Contains(execResult.Stderr, "another interactive") {
			t.Fatalf("concurrent Codex exec = exit %d err %v\nstderr:\n%s", execResult.ExitCode, execResult.Err, execResult.Stderr)
		}
		starts, peers := 0, 0
		for _, event := range readProcessTrace(t, override.layout.Trace) {
			if event.Source == "provider" && event.Event == "start" {
				starts++
			}
			if event.Source == "peer" && event.Event == "start" {
				peers++
			}
		}
		if starts != 3 || peers != 1 {
			t.Fatalf("independent repository runs did not reach providers: %d starts/%d peers, want 3/1", starts, peers)
		}

		// Signal the waiting provider directly so teardown proceeds child-to-parent. Group-wide
		// cancellation is covered elsewhere and can make the harness observe the leader first.
		if err := syscall.Kill(firstReady.PID, syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		firstCtx, firstCancel := context.WithTimeout(context.Background(), wait.Deadline)
		firstResult := first.Wait(firstCtx)
		firstCancel()
		if firstResult.Err != nil || firstResult.ExitCode == 0 {
			t.Fatalf("canceled first fork = exit %d err %v", firstResult.ExitCode, firstResult.Err)
		}
		secondCtx, secondCancel := context.WithTimeout(context.Background(), wait.Deadline)
		secondResult := procharness.Run(secondCtx, procharness.Command{
			Path: override.coopBin, Args: []string{"fork", "overlap-b", target},
			Dir: secondRepo, Env: secondEnv, MaxOutput: 1 << 20, KillGrace: 500 * time.Millisecond, Terminal: true,
		})
		secondCancel()
		if secondResult.Err != nil || secondResult.ExitCode != 0 {
			t.Fatalf("serialized second fork = exit %d err %v\nstdout:\n%s\nstderr:\n%s", secondResult.ExitCode, secondResult.Err, secondResult.Stdout, secondResult.Stderr)
		}
		firstWS := forkspace.Workspace(override.layout.Repo, "overlap-a")
		secondWS := forkspace.Workspace(secondRepo, "overlap-b")
		if got := forkctl.ReadForkSession(firstWS, provider, account); got != "" {
			t.Fatalf("sessionless first run claimed contender session %q", got)
		}
		if got := forkctl.ReadForkSession(secondWS, provider, account); got != secondID {
			t.Fatalf("contender captured %q, want %q", got, secondID)
		}
		trace := readProcessTrace(t, override.layout.Trace)
		var firstExit, secondStart int
		for _, event := range trace {
			if event.Source != "provider" {
				continue
			}
			if event.PID == firstReady.PID && event.Event == "exit" {
				firstExit = event.Sequence
			} else if event.PID != firstReady.PID && event.Event == "start" && secondStart == 0 {
				secondStart = event.Sequence
			}
		}
		if firstExit == 0 || secondStart == 0 || secondStart >= firstExit {
			t.Fatalf("provider ordering did not prove repository independence: first exit %d, second start %d", firstExit, secondStart)
		}
	})
}

func TestProviderScriptedForkLoopMergeProcess(t *testing.T) {
	suite := newDirectProcessSuite(t)
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, processLeaseAuthorityRoot(suite.layout))
	resetForkProcessRepo(t, suite)
	name, provider, taskID := "merge-flow", "codex", "fork-merge-task"
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	model, effort, account := "fork-loop-model", "high", "work"
	target := forkProcessTarget(provider, model, effort, account)
	writeLoopReviewConfig(t, suite, nil, []string{target}, nil, 3)
	loopProcessGit(t, suite, "add", ".agent/loop.yaml")
	loopProcessGit(t, suite, "commit", "-qm", "fixture loop review config")
	attempts := []loopProcessAttempt{
		{Target: target, Stage: "work", Result: "complete"},
		{Target: target, Stage: "signoff", Result: "pass"},
		{Target: target, Stage: "signoff", Result: "pass"}, // exact candidate-wide review
	}
	scenario := loopProcessScenario{
		Version: 6, Provider: provider, ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: attempts},
	}
	result, trace := suite.run(t, []string{"fork", name, target, "--loop", "--tasks", filepath.Join(suite.layout.Repo, tasksRoot)}, scenario)
	ws := forkspace.Workspace(suite.layout.Repo, name)
	if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, "fixture-loop-complete-"+provider) ||
		!strings.Contains(result.Stderr, "Review round 1 covers the complete fork candidate.") ||
		!strings.Contains(result.Stderr, "Reviewer · "+target+" · 1 task") {
		t.Fatalf("fork loop = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr, readProcessFile(t, suite.layout.Trace))
	}
	var reviewRuns []*processTrace
	for _, event := range trace {
		if event.Source == "runtime" && event.Event == "run" && event.Run != nil {
			reviewRuns = append(reviewRuns, event)
		}
	}
	if len(reviewRuns) != len(attempts) {
		t.Fatalf("fork work/signoff/candidate-review run count = %d, want %d", len(reviewRuns), len(attempts))
	}
	lastRun := reviewRuns[len(reviewRuns)-1].Run
	candidateRepoReadOnly := false
	for _, mount := range lastRun.Mounts {
		if mount.Target == lastRun.Workdir && mount.ReadOnly {
			candidateRepoReadOnly = true
		}
	}
	if !candidateRepoReadOnly || lastRun.Provider != provider {
		t.Fatalf("candidate review did not use the selected provider over a read-only fork: %+v", lastRun)
	}
	identity := readProcessForkIdentity(t, suite.layout.Repo, name)
	assignments, err := tasks.ForkAssignments(suite.layout.Repo, identity)
	if err != nil || len(assignments) != 1 || assignments[0].Record.Fork == nil {
		t.Fatalf("ready fork assignments = %#v, %v; want one exact owner", assignments, err)
	}
	assignment := assignments[0]
	owner := *assignment.Record.Fork
	if owner.Phase != tasks.ForkAssignmentReady || owner.Projection != assignment.Index.Projection ||
		!pathExists(filepath.Join(owner.Projection, stateDone, taskID)) || !pathExists(filepath.Join(ws, "loop-codex.txt")) {
		t.Fatalf("foreground fork loop did not retain one ready projection: owner %+v index %+v", owner, assignment.Index)
	}
	canonicalTask := filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)
	if !pathExists(canonicalTask) || pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateTodo, taskID)) ||
		pathExists(filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)) {
		t.Fatal("fork loop did not retain canonical ownership in progress until merge")
	}
	candidate, candidateExists, err := tasks.ReadForkCandidate(suite.layout.Repo, identity)
	if err != nil || !candidateExists || len(candidate.Assignments) != 1 ||
		candidate.Assignments[0].Index.AssignmentID != owner.AssignmentID || candidate.Fork != identity {
		t.Fatalf("published fork candidate = %+v, %v, %v", candidate, candidateExists, err)
	}
	projectionRel, err := tasks.ProjectionQueueRel(ws, owner.Projection)
	if err != nil {
		t.Fatal(err)
	}
	forkLoopArgv, forkLoopStreaming := loop.IterationCommand(provider,
		loopProcessArgv(provider, model, effort, loop.LoopWorkPrompt(ws, projectionRel, taskID, provider, nil, nil, false)), nil)
	if !forkLoopStreaming {
		t.Fatalf("provider %s has no streaming loop command", provider)
	}
	work := firstForkRunTrace(trace)
	assertForkMounts(t, suite, work, ws, ws, false, provider, account, taskToolsArgv(provider, forkLoopArgv), model, effort)
	run := oneProcessEvent(t, work, "runtime", "run").Run
	for _, folder := range []string{owner.Projection, tasks.ForkProposalOutbox(owner)} {
		target := processTracePath(suite.layout.Root, folder)
		found := 0
		for _, m := range run.Mounts {
			if m.Target == target && m.ReadOnly && recordedWorkerMount(m, run.Workdir) {
				found++
			}
		}
		if found != 1 {
			t.Fatalf("expected one read-only view of %s, got %d", target, found)
		}
	}

	result, trace = suite.run(t, []string{"fork", "merge", name}, processScenario(provider, nil, 0, ""))
	if result.Err != nil || result.ExitCode != 2 || len(trace) != 0 || !pathExists(ws) || !pathExists(canonicalTask) {
		t.Fatalf("unconfirmed merge = exit %d err %v trace %d fork %v\n%s", result.ExitCode, result.Err, len(trace), pathExists(ws), result.Stderr)
	}

	result, trace = suite.run(t, []string{"fork", "merge", name, "--yes"}, processScenario(provider, nil, 0, ""))
	if result.Err != nil || result.ExitCode != 0 || launchedABox(trace) || pathExists(ws) {
		t.Fatalf("confirmed merge = exit %d err %v trace %d fork %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, len(trace), pathExists(ws), result.Stdout, result.Stderr)
	}
	landed, err := os.ReadFile(filepath.Join(suite.layout.Repo, "loop-codex.txt"))
	if err != nil || string(landed) != "completed by codex\n" {
		t.Fatalf("landed fork work = %q, %v", landed, err)
	}
	done := filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)
	state, stateErr := os.ReadFile(filepath.Join(done, "state.md"))
	log, logErr := os.ReadFile(filepath.Join(done, "log.md"))
	if stateErr != nil || logErr != nil || !strings.Contains(string(state), "**Status:** complete") || !strings.Contains(string(state), "**Next action:** none") || !strings.Contains(string(log), "codex completed the closed loop lifecycle") || pathExists(filepath.Join(done, "tmp")) {
		t.Fatalf("parent task was not reconciled: state %q (%v), log %q (%v)", state, stateErr, log, logErr)
	}
	if _, exists, err := forkspace.ReadGeneration(suite.layout.Repo, name); err != nil || exists {
		t.Fatalf("landed fork generation survived merge: exists %v, err %v", exists, err)
	}
	if _, exists, err := tasks.ReadForkCandidate(suite.layout.Repo, identity); err != nil || exists {
		t.Fatalf("landed fork candidate survived merge: exists %v, err %v", exists, err)
	}
	indexes, problems := tasks.IndexedForkAssignments(suite.layout.Repo, identity)
	if len(indexes) != 0 || len(problems) != 0 {
		t.Fatalf("landed fork assignment registry survived merge: %#v, %v", indexes, problems)
	}
	if _, owned, err := tasks.ReadTaskOwnerRecord(filepath.Join(suite.layout.Repo, tasksRoot), taskID); err != nil || owned {
		t.Fatalf("landed canonical task retained sandbox owner: owned %v, err %v", owned, err)
	}
}

func TestProviderScriptedForkLoopReworksFailedCandidateHandoffBeforeMerge(t *testing.T) {
	suite := newDirectProcessSuite(t)
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, processLeaseAuthorityRoot(suite.layout))
	resetForkProcessRepo(t, suite)
	name, provider, taskID := "candidate-rework", "codex", "candidate-rework-task"
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	model, effort, account := "candidate-rework-model", "high", "work"
	target := forkProcessTarget(provider, model, effort, account)
	writeLoopReviewConfig(t, suite, nil, []string{target}, nil, 3)
	loopProcessGit(t, suite, "add", ".agent/loop.yaml")
	loopProcessGit(t, suite, "commit", "-qm", "fixture loop review config")
	attempts := []loopProcessAttempt{
		{Target: target, Stage: "work", Result: "complete-template-log"},
		{Target: target, Stage: "signoff", Result: "pass"},
		{Target: target, Stage: "signoff", Result: "reopen-handoff-records"},
		{Target: target, Stage: "work", Result: "repair-handoff-records"},
		{Target: target, Stage: "signoff", Result: "pass"},
		{Target: target, Stage: "signoff", Result: "pass"}, // exact candidate-wide review after records-only rework
	}
	scenario := loopProcessScenario{
		Version: 6, Provider: provider, ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: attempts},
	}
	suite.reset(t, scenario)
	command := loopReviewCommand(suite, target)
	command.Args = []string{"fork", name, target, "--loop", "--tasks", filepath.Join(suite.layout.Repo, tasksRoot)}
	ctx, cancel := context.WithTimeout(context.Background(), loopReviewBudget(len(attempts)))
	defer cancel()
	result := procharness.Run(ctx, command)
	trace := readProcessTrace(t, suite.layout.Trace)
	ws := forkspace.Workspace(suite.layout.Repo, name)
	if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stderr, taskID) ||
		!strings.Contains(result.Stderr, "waiting on rework") ||
		!strings.Contains(result.Stderr, "Candidate review round ") || !strings.Contains(result.Stderr, " passed") ||
		!strings.Contains(result.Stdout, "Completion records unfinished: log.md contains only the template") ||
		strings.Count(result.Stdout, "fixture-loop-complete-"+provider) != 2 {
		t.Fatalf("fork loop candidate rework = exit %d err %v\nstdout:\n%s\nstderr:\n%s\ntrace:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr, readProcessFile(t, suite.layout.Trace))
	}
	var reviewRuns []*processTrace
	for _, event := range trace {
		if event.Source == "runtime" && event.Event == "run" && event.Run != nil {
			reviewRuns = append(reviewRuns, event)
		}
	}
	if len(reviewRuns) != len(attempts) {
		t.Fatalf("fork work/signoff/candidate-rework run count = %d, want %d", len(reviewRuns), len(attempts))
	}
	identity := readProcessForkIdentity(t, suite.layout.Repo, name)
	if _, exists, err := tasks.ReadForkCandidate(suite.layout.Repo, identity); err != nil || !exists {
		t.Fatalf("reworked candidate was not ready to merge: exists=%v err=%v", exists, err)
	}
	canonicalTask := filepath.Join(suite.layout.Repo, tasksRoot, stateInProgress, taskID)
	if !pathExists(canonicalTask) || !pathExists(ws) {
		t.Fatalf("fork loop changed canonical task ownership before merge: task=%v fork=%v", pathExists(canonicalTask), pathExists(ws))
	}

	result, trace = suite.run(t, []string{"fork", "merge", name, "--yes"}, processScenario(provider, nil, 0, ""))
	if result.Err != nil || result.ExitCode != 0 || launchedABox(trace) || pathExists(ws) {
		t.Fatalf("reworked candidate merge = exit %d err %v trace %d fork %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, len(trace), pathExists(ws), result.Stdout, result.Stderr)
	}
	landed, err := os.ReadFile(filepath.Join(suite.layout.Repo, "loop-codex.txt"))
	if err != nil || string(landed) != "completed by codex\n" {
		t.Fatalf("landed fork work = %q, %v", landed, err)
	}
	done := filepath.Join(suite.layout.Repo, tasksRoot, stateDone, taskID)
	state, stateErr := os.ReadFile(filepath.Join(done, "state.md"))
	log, logErr := os.ReadFile(filepath.Join(done, "log.md"))
	if stateErr != nil || logErr != nil || !strings.Contains(string(state), "**Status:** complete") ||
		!strings.Contains(string(state), "**Next action:** none") || strings.Contains(string(state), "<gotchas") ||
		!strings.Contains(string(log), "Repaired the completion handoff records without changing code") ||
		!strings.Contains(string(log), "BEGIN UNTRUSTED REVIEW EVIDENCE") ||
		pathExists(filepath.Join(done, "tmp")) {
		t.Fatalf("canonical task was not reconciled after rework: state %q (%v), log %q (%v)", state, stateErr, log, logErr)
	}
	if commits := tasks.CommitsForTask(suite.layout.Repo, "", taskID); len(commits) != 1 {
		t.Fatalf("records-only rework left %d task commits, want the original work commit only: %#v", len(commits), commits)
	}
}

func TestProviderScriptedForkCandidateReviewResumesExactFrozenRound(t *testing.T) {
	suite := newDirectProcessSuite(t)
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, processLeaseAuthorityRoot(suite.layout))
	resetForkProcessRepo(t, suite)
	name, provider, taskID := "review-resume", "codex", "review-resume-task"
	seedLoopProcessTask(t, suite.layout.Repo, taskID)
	model, effort, account := "candidate-review-model", "high", "work"
	target := forkProcessTarget(provider, model, effort, account)
	writeLoopReviewConfig(t, suite, nil, []string{target}, nil, 3)
	loopProcessGit(t, suite, "add", ".agent/loop.yaml")
	loopProcessGit(t, suite, "commit", "-qm", "fixture loop review config")
	firstAttempts := []loopProcessAttempt{
		{Target: target, Stage: "work", Result: "complete"},
		{Target: target, Stage: "signoff", Result: "pass"},
		{Target: target, Stage: "signoff", Result: "authentication"},
	}
	firstScenario := loopProcessScenario{
		Version: 6, Provider: provider, ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: firstAttempts},
	}
	result, _ := suite.run(t, []string{"fork", name, target, "--loop", "--tasks", filepath.Join(suite.layout.Repo, tasksRoot)}, firstScenario)
	continueCommand := "coop fork " + name + " " + target + " --loop"
	if result.Err != nil || result.ExitCode != 1 || !strings.Contains(result.Stderr, "Candidate review did not pass") ||
		!strings.Contains(result.Stderr, "authentication failed") || !strings.Contains(result.Stderr, continueCommand) {
		t.Fatalf("interrupted candidate review = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	identity := readProcessForkIdentity(t, suite.layout.Repo, name)
	status, exists, err := tasks.ReadForkCandidateRoundStatus(suite.layout.Repo, identity)
	if err != nil || !exists || status.Phase != "reviewing" || status.PendingRound != 1 || status.PendingID == "" {
		t.Fatalf("frozen review after authentication failure = %+v, exists=%v err=%v", status, exists, err)
	}
	frozenID := status.PendingID
	if _, active, err := tasks.ReadForkCandidate(suite.layout.Repo, identity); err != nil || active {
		t.Fatalf("failed review became landable: active=%v err=%v", active, err)
	}
	assignments, err := tasks.ForkAssignments(suite.layout.Repo, identity)
	if err != nil || len(assignments) != 1 || assignments[0].Record.Fork == nil ||
		assignments[0].Record.Fork.Phase != tasks.ForkAssignmentReviewing || assignments[0].Record.Fork.CandidateID != "" {
		t.Fatalf("failed review authorized owner state: %#v, %v", assignments, err)
	}

	secondScenario := loopProcessScenario{
		Version: 6, Provider: provider, ProviderHomes: agents.Names(),
		Loop: loopProcessPlan{TaskID: taskID, Attempts: []loopProcessAttempt{{Target: target, Stage: "signoff", Result: "pass"}}},
	}
	result, trace := suite.run(t, []string{"fork", name, target, "--loop", "--tasks", filepath.Join(suite.layout.Repo, tasksRoot)}, secondScenario)
	if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stderr, "Candidate review round 1 passed") {
		t.Fatalf("resumed candidate review = exit %d err %v\nstdout:\n%s\nstderr:\n%s", result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
	status, exists, err = tasks.ReadForkCandidateRoundStatus(suite.layout.Repo, identity)
	if err != nil || !exists || status.Phase != "active" || status.CurrentRound != 1 || status.CurrentID != frozenID {
		t.Fatalf("resumed candidate round = %+v, exists=%v err=%v; want id %s", status, exists, err, frozenID)
	}
	candidate, active, err := tasks.ReadForkCandidate(suite.layout.Repo, identity)
	if err != nil || !active || candidate.ID != frozenID {
		t.Fatalf("resumed candidate authority = %+v, active=%v err=%v", candidate, active, err)
	}
	assignments, err = tasks.ForkAssignments(suite.layout.Repo, identity)
	if err != nil || len(assignments) != 1 || assignments[0].Record.Fork == nil ||
		assignments[0].Record.Fork.Phase != tasks.ForkAssignmentReady || assignments[0].Record.Fork.CandidateID != frozenID {
		t.Fatalf("resumed review owner state = %#v, %v", assignments, err)
	}
	var runs int
	for _, event := range trace {
		if event.Source == "runtime" && event.Event == "run" {
			runs++
		}
	}
	if runs != 1 {
		t.Fatalf("resumed candidate review launched %d boxes, want one review-only box", runs)
	}
}

func firstForkRunTrace(trace []*processTrace) []*processTrace {
	var first []*processTrace
	seenRun := false
	for _, event := range trace {
		first = append(first, event)
		if event.Source == "runtime" && event.Event == "run" {
			seenRun = true
		}
		if seenRun && event.Source == "runtime" && event.Event == "exit" {
			break
		}
	}
	return first
}

func resetForkProcessRepo(t *testing.T, suite *directProcessSuite) {
	t.Helper()
	resetLoopProcessRepo(t, suite)
	if err := os.RemoveAll(forkspace.Home(suite.layout.Repo)); err != nil {
		t.Fatal(err)
	}
}

func runForkProcess(t *testing.T, suite *directProcessSuite, args []string, provider string) (procharness.Result, []*processTrace) {
	t.Helper()
	return runForkProcessScenario(t, suite, args, processScenario(provider, nil, 0, ""))
}

func runForkProcessScenario(t *testing.T, suite *directProcessSuite, args []string, scenario any) (procharness.Result, []*processTrace) {
	t.Helper()
	return suite.session(t, append([]string{"fork"}, args...), scenario)
}

func assertForkProcessSuccess(t *testing.T, result procharness.Result, provider string) {
	t.Helper()
	if result.Err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, "fixture-ok-"+provider) {
		t.Fatalf("fork %s = exit %d err %v\nstdout:\n%s\nstderr:\n%s", provider, result.ExitCode, result.Err, result.Stdout, result.Stderr)
	}
}

func assertForkProcessContract(t *testing.T, suite *directProcessSuite, trace []*processTrace, ws, provider, account string, argv []string, model, effort string) {
	t.Helper()
	assertForkProcessContractWorkdir(t, suite, trace, ws, ws, provider, account, argv, model, effort)
}

func assertForkProcessContractWorkdir(t *testing.T, suite *directProcessSuite, trace []*processTrace, ws, workdir, provider, account string, argv []string, model, effort string) {
	t.Helper()
	assertForkMounts(t, suite, trace, ws, workdir, true, provider, account, argv, model, effort)
}
func assertForkMounts(t *testing.T, suite *directProcessSuite, trace []*processTrace, ws, workdir string, private bool, provider, account string, argv []string, model, effort string) {
	t.Helper()
	wantArgv := processTraceArgv(argv)
	run := oneProcessEvent(t, trace, "runtime", "run")
	start := oneProcessEvent(t, trace, "provider", "start")
	wantRepo := processTracePath(suite.layout.Root, ws)
	if run.Run != nil {
		prefix := fmt.Sprintf("<root>/home/.local/state/coop/forks/%x/local-sessions/", sha256.Sum256([]byte(ws)))
		if !private {
			parent, id, err := forkspace.ResolveProjectBinding(ws)
			if err != nil || id == nil {
				t.Fatalf("worker binding: %v", err)
			}
			prefix = fmt.Sprintf("<root>/home/.local/state/coop/forks/%x/%s/", sha256.Sum256([]byte(parent)), forkspace.WorkerDraftKey(*id))
		}
		rel, ok := strings.CutPrefix(run.Run.HostWorkdir, prefix)
		key, suffix, cut := strings.Cut(rel, "/checkout-")
		if !ok || !cut || len(key) != 32 || len(suffix) != 8 || strings.Trim(key+suffix, "0123456789abcdef") != "" {
			t.Fatalf("expected a private fork session: %s", run.Run.HostWorkdir)
		}
		for _, m := range run.Run.Mounts {
			if m.Source == wantRepo {
				t.Fatalf("live fork mount: %#v", m)
			}
		}
		wantRepo = run.Run.HostWorkdir
	}
	wantWorkdir := "<container>" + filepath.ToSlash(filepath.Clean(workdir))
	if rel, err := filepath.Rel(suite.layout.Root, workdir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		wantWorkdir = processTracePath(suite.layout.Root, workdir)
	}
	if run.Run == nil || run.Run.Provider != provider || run.Run.Workdir != wantWorkdir || run.Run.HostWorkdir != wantRepo || !reflect.DeepEqual(run.Run.ProviderArgv, wantArgv) {
		t.Fatalf("fork runtime contract = %#v, want provider %s workdir %s host %s argv %q", run.Run, provider, wantWorkdir, wantRepo, wantArgv)
	}
	if start.Cwd != wantRepo || !reflect.DeepEqual(start.Argv, wantArgv) {
		t.Fatalf("fork provider contract = cwd %q argv %q, want %q %q", start.Cwd, start.Argv, wantRepo, wantArgv)
	}
	assertProcessMountSources(t, suite.layout, ws, wantRepo, wantWorkdir, provider, account, run.Run.Mounts)
	assertDirectEnvironment(t, run.Run.Environment, suite.allCredKeys, provider, directProviderContracts[provider], model, effort)
	assertDirectEnvironment(t, start.Environment, suite.allCredKeys, provider, directProviderContracts[provider], model, effort)
	for _, event := range trace {
		awaitProcessGone(t, event.PID)
	}
}

func replaceProcessEnv(env []string, key, value string) []string {
	out := append([]string(nil), env...)
	prefix := key + "="
	for i := range out {
		if strings.HasPrefix(out[i], prefix) {
			out[i] = prefix + value
			return out
		}
	}
	return append(out, prefix+value)
}

func forkProcessTarget(provider, model, effort, account string) string {
	return (agents.Target{Provider: provider, Model: model, Effort: effort, Accounts: []string{account}}).String()
}

// providerPresetsSession reports whether the provider starts a session under the ID Coop chose; the
// others name their own, which Coop discovers after the run.
func providerPresetsSession(provider string) bool {
	ag, _ := agents.Get(provider)
	return ag.PresetSessionID()
}

func forkStartArgv(provider, model, effort, id string) []string {
	base := directExpectedArgv(directProviderContracts[provider], model, effort, nil)
	if !providerPresetsSession(provider) {
		return base
	}
	return append(base, "--session-id", id)
}

func forkResumeArgv(provider, model, effort, id string) []string {
	base := directExpectedArgv(directProviderContracts[provider], model, effort, nil)
	switch provider {
	case "codex":
		return append([]string{base[0], "resume", id}, base[1:]...)
	case "antigravity":
		return append(base, "--conversation", id)
	}
	return append(base, "--resume", id)
}

func writeForkProviderSession(t *testing.T, suite *directProcessSuite, provider, account, ws, id, source string, modTime time.Time) {
	t.Helper()
	writeForkProviderSessionAt(t, suite, provider, account, ws, ws, id, source, modTime)
}

func writeForkProviderSessionAt(t *testing.T, suite *directProcessSuite, provider, account, repo, ws, id, source string, modTime time.Time) {
	t.Helper()
	profile, err := box.PrepareNativeHome(t.Context(), &config.Config{ConfigDir: suite.layout.Config}, provider, account, repo, false)
	if err != nil {
		t.Fatal(err)
	}
	var path, body string
	switch provider {
	case "claude":
		path = filepath.Join(profile, "projects", agents.ClaudeProjectKey(ws), id+".jsonl")
		body = "{}\n"
	case "codex":
		bucket := fmt.Sprintf("%x", sha256.Sum256([]byte(ws)))[:16]
		path = filepath.Join(profile, "sessions", "2026", "07", "16", bucket+"-"+id+".jsonl")
		body = fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"cwd\":%q,\"source\":%q}}\n", id, ws, source)
	case "antigravity":
		writeAntigravityConversation(t, filepath.Join(profile, "antigravity-cli", "conversation_summaries.db"), ws, id)
		return
	case "grok":
		path = filepath.Join(profile, "sessions", url.PathEscape(ws), id, "summary.json")
		body = "{}\n"
	default:
		t.Fatalf("unsupported fork session provider %q", provider)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

// launchedABox reports whether a run started a box. A merge with no gate starts none, but it does
// ask the runtime to stop the fork's services before deleting the fork.
func launchedABox(trace []*processTrace) bool {
	return slices.ContainsFunc(trace, func(entry *processTrace) bool { return entry.Run != nil })
}
