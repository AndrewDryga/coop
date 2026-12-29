package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/dockersock"
	"github.com/AndrewDryga/coop/internal/testutil/threadtext"
)

// Exercise a real descriptor handoff and reload, including the case
// where the child exits before the next provider starts.
func TestEditorLeaseProcess(t *testing.T) {
	if repo := os.Getenv("COOP_TEST_EDITOR_PROJECT"); repo != "" {
		lease, err := inheritedEditorLease()
		if err != nil || lease == nil || os.Getenv(editorLeaseEnv) != "" {
			t.Fatalf("inherit: %v", err)
		}
		defer lease.file.Close()
		cfg := &config.Config{ConfigDir: os.Getenv("HOME"), LocalDir: os.Getenv("XDG_STATE_HOME")}
		rt := runtime.Runtime{Name: filepath.Join(cfg.ConfigDir, "docker")}
		spec := box.RunSpec{Ctx: t.Context(), Repo: repo, Workdir: repo, ActivityRepo: repo, ActivitySession: acpSessionID(), ActivityKind: forkspace.ExecutionACP, SupervisorID: os.Getenv("COOP_ACP_SUPERVISOR")}
		g, run, err := box.AttachEditorCheckout(cfg, rt, spec, lease.key, lease.file)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := g.Close(); err != nil {
				t.Error(err)
			}
		}()
		if run.Repo == repo || run.Workdir != repo {
			t.Fatal("editor paths changed")
		}
		if spec.SupervisorID == "unused" {
			return
		}
		file := filepath.Join(run.Repo, "source")
		if spec.SupervisorID == "first" {
			if err := os.WriteFile(file, []byte("staged"), 0644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("git", "-C", run.Repo, "add", "source")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v", out, err)
			}
		} else {
			if text := forkspace.GitOut(run.Repo, "show", ":source"); text != "staged" {
				t.Fatalf("lost index: %q", text)
			}
			if err := os.WriteFile(file, []byte("working"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", dockersock.Serve(t, func() (dockersock.Info, error) {
		return dockersock.Info{ID: "editor", ServerVersion: "29.4.0", KernelVersion: "fixture", OSType: "linux", Architecture: "aarch64"}, nil
	}))
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	t.Setenv("HOME", cfg.ConfigDir)
	t.Setenv("XDG_STATE_HOME", cfg.LocalDir)
	rt := runtime.Runtime{Name: filepath.Join(cfg.ConfigDir, "docker")}
	const docker = `#!/bin/sh
case " $* " in
  *' ps '*|*' network ls '*|*' volume ls '*) exit 0;;
  *' container ls --all --no-trunc --format {{.ID}} --filter label=coop.sup=second '*|*'label=coop.sup=sharing '*|*'label=coop.sup=unused ') exit 0;;
  *) exit 2;;
esac
`
	if err := os.WriteFile(rt.Name, []byte(docker), 0700); err != nil {
		t.Fatal(err)
	}
	dir, git := gitRepo(t)
	git("commit", "--allow-empty", "-m", "base")
	repo, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RepoOverride = repo
	var key string
	for _, id := range []string{"unused", "first", "second", "sharing"} {
		a := &app{cfg: cfg, rt: rt}
		if key != "" {
			a.acpResume = &acpctl.ResumeState{Checkout: key}
		}
		if err := a.prepareEditorSession(repo, id); err != nil || a.editor == nil {
			t.Fatalf("prepare: %v", err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestEditorLeaseProcess$")
		cmd.Env = append(cleanACPChildEnv(os.Environ()), "COOP_TEST_EDITOR_PROJECT="+repo, "COOP_ACP_INNER=1", "COOP_ACP_SUPERVISOR="+id)
		file, err := a.lendEditor(t.Context(), cmd, &cmd.Env, "codex", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.CombinedOutput()
		file.Close()
		if err != nil {
			t.Fatalf("child: %v: %s", err, out)
		}
		if got := forkspace.GitOut(repo, "ls-files", "source"); id != "sharing" && got != "" {
			t.Fatal("published staging early")
		}
		if id == "second" {
			if due, pack := a.editor.idleWork(t.Context(), false); due || !pack {
				t.Fatal("initial idle must allow maintenance without publishing staging")
			}
			if due, pack := a.editor.idleWork(t.Context(), true); !due || pack {
				t.Fatal("missed staging")
			}
			if err := a.checkpointEditor(nil, &acpctl.Control{}, false); err != nil {
				t.Fatal(err)
			}
			if forkspace.GitOut(repo, "show", ":source") != "staged" {
				t.Fatal("still waiting on editor disconnect")
			}
			cmd := exec.Command(os.Args[0])
			ref, err := a.lendEditor(t.Context(), cmd, &cmd.Env, "codex", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			ref.Close()
			if due, pack := a.editor.idleWork(t.Context(), true); due || !pack {
				t.Fatal("repeated checkpoint")
			}
		}
		if id == "sharing" {
			// The person adds a hidden file while a commit waits.
			work, old := a.editor.workspace(repo), a.editor.key
			if err := os.WriteFile(filepath.Join(work, "waiting"), []byte("committed"), 0644); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"add", "waiting"}, {"commit", "-qm", "waiting", "--only", "waiting"}} {
				if out, err := exec.Command("git", append([]string{"-C", work}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("%s: %v", out, err)
				}
			}
			if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("secret"), 0600); err != nil {
				t.Fatal(err)
			}
			changed, err := a.editor.policyChanged(t.Context())
			if err != nil || !changed {
				t.Fatalf("sharing: %t %v", changed, err)
			}
			if err := a.checkpointEditor(nil, &acpctl.Control{}, true); err != nil {
				t.Fatal(err)
			}
			if got := forkspace.GitOut(repo, "show", "HEAD:waiting"); got != "committed" {
				t.Fatalf("the commit stayed in the old checkout: %q", got)
			}
			cmd := exec.Command(os.Args[0])
			ref, err := a.lendEditor(t.Context(), cmd, &cmd.Env, "codex", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			ref.Close()
			if a.editor.key == old {
				t.Fatal("lent the old checkout again")
			}
			key = "" // only this round ends with another checkout
		}
		next, err := a.finishEditor(nil, id == "first")
		if err != nil || next == "" || key != "" && next != key {
			t.Fatalf("finish: %q: %v", next, err)
		}
		if id == "unused" {
			rows, err := box.SavedCheckouts(repo)
			if err != nil || len(rows) != 0 {
				t.Fatalf("retained unused editor %v %v", rows, err)
			}
			continue
		}
		key = next
	}
	data, err := os.ReadFile(filepath.Join(repo, "source"))
	if err != nil || string(data) != "working" || forkspace.GitOut(repo, "show", ":source") != "staged" {
		t.Fatalf("final work: %s: %v", data, err)
	}
}

// The commands in the notice bring the waiting commits into the project,
// where a conflict can be settled.
func TestRotatedEditorOffersConflictingCommits(t *testing.T) {
	a, _ := servicesProject(t, "", "")
	dir, git := gitRepo(t)
	repo, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	a.cfg.RepoOverride, a.cfg.LocalDir = repo, t.TempDir()
	commit := func(dir, body string) {
		t.Helper()
		writeHostFileFixture(t, filepath.Join(dir, "source"), body)
		git("-C", dir, "add", "source")
		git("-C", dir, "-c", "user.name=a", "-c", "user.email=a@example.org", "commit", "-qm", body)
	}
	commit(repo, "start")
	spec := box.RunSpec{Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context(), AgentCommand: true}
	g, run, _, err := box.OpenSessionCheckout(a.cfg, a.rt, spec, box.SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	commit(run.Repo, "mine")
	commit(repo, "theirs")
	writeHostFileFixture(t, filepath.Join(repo, ".coopignore"), "plan\n")
	a.editor = &editorSession{project: repo}
	if err := a.rotateEditor(t.Context(), &acpctl.Control{}, g, "key"); err != nil {
		t.Fatal(err)
	}
	result := g.SharingResult()
	if result.Offer == nil {
		t.Fatal("the commits stayed in a checkout that cannot open")
	}
	blocks := strings.Split(sharingChangedNotice("key", g.Dir(), result, nil, os.ErrInvalid), "```")
	if len(blocks) != 5 {
		t.Fatalf("commands: %q", blocks)
	}
	for i, command := range []string{blocks[1], blocks[3]} {
		cmd := exec.Command("sh", "-ec", command)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if i == 0 && (err != nil || !strings.Contains(string(out), "+mine")) || i == 1 && (err == nil || !strings.Contains(string(out), "CONFLICT")) {
			t.Fatalf("%s: %v\n%s", command, err, out)
		}
	}
	if data, err := os.ReadFile(filepath.Join(repo, "source")); err != nil || !strings.Contains(string(data), "mine") || !strings.Contains(string(data), "theirs") {
		t.Fatalf("both versions are not there to settle: %s %v", data, err)
	}

	// The same commands stay in the list, and discarding the checkout says
	// that it takes the commits too.
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		if code, err := a.dispatch([]string{"shell", "--list-checkouts"}); code != 0 || err != nil {
			t.Errorf("list: %d %v", code, err)
		}
	})
	for _, command := range []string{blocks[1], blocks[3]} {
		if command = strings.TrimSpace(command); command == "" || !strings.Contains(out, "  "+command+"\n") {
			t.Errorf("the list misses %q:\n%s", command, out)
		}
	}
	rows, err := box.SavedCheckouts(repo)
	if err != nil || len(rows) != 1 {
		t.Fatalf("saved: %+v %v", rows, err)
	}
	// The branch has the commits now, so the list is done with them. Their ref
	// still goes with the checkout, and the prompt says so.
	tip, ref := result.Offer.Tip, "refs/coop/shareable/"+result.Offer.Tip
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("-C", repo, "update-ref", "HEAD", tip)
	out = captureStderr(t, func() {
		if code, err := a.dispatch([]string{"shell", "--discard-checkout", rows[0].Key}); code == 0 || err == nil {
			t.Errorf("discarded without a confirmation: %d %v", code, err)
		}
	})
	if !strings.Contains(out, "It also deletes the commits") || forkspace.GitOut(repo, "rev-parse", ref) != tip {
		t.Errorf("the prompt does not name the commits: %s", out)
	}
	// A ref the person moved is theirs. The checkout goes, and they get the
	// command for the ref.
	git("-C", repo, "update-ref", ref, base)
	out = captureStderr(t, func() {
		if code, err := a.dispatch([]string{"shell", "--discard-checkout", rows[0].Key, "--yes"}); code != 0 || err != nil {
			t.Errorf("discard: %d %v", code, err)
		}
	})
	if rows, err := box.SavedCheckouts(repo); err != nil || len(rows) != 0 {
		t.Errorf("still saved: %+v %v", rows, err)
	}
	command := "git update-ref -d " + ref
	if !strings.Contains(out, command) || strings.Contains(out, "It also deletes the commits") || forkspace.GitOut(repo, "rev-parse", ref) != base {
		t.Errorf("a moved ref: %s", out)
	}
	cmd := exec.Command("sh", "-ec", command)
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("%s: %v %s", command, err, out)
	}
	if refs := forkspace.GitOut(repo, "for-each-ref", "refs/coop"); refs != "" {
		t.Errorf("the project still keeps %s", refs)
	}
}

func TestSharingChangedNotice(t *testing.T) {
	var many []string
	for i := range 9 {
		many = append(many, fmt.Sprintf("src/*%d", i))
	}
	const inProject, hidden, added = "is in your project", "does not share these files", "shares these files now"
	for name, tc := range map[string]struct {
		err          error
		result       box.SharingResult
		notes        []string
		want, absent []string
	}{
		"published": {result: box.SharingResult{Published: true}, want: []string{"earlier work " + inProject}, absent: []string{hidden, added, "git fetch"}},
		"nothing":   {want: []string{"nothing left to publish"}, absent: []string{inProject}},
		"hidden": {
			result: box.SharingResult{Published: true, Hidden: many, Originals: "refs/coop/withheld/abc", Unsigned: 2},
			notes:  []string{"two is done, without “plan”."},
			want: []string{"other work " + inProject, hidden, `src/\*0`, "and 4 more", "- two is done", "rewritten commits: 2",
				"git fetch '/saved dir/work' refs/coop/withheld/abc\ngit log -p FETCH_HEAD"},
			absent: []string{added},
		},
		"all hidden":  {result: box.SharingResult{Hidden: many}, want: []string{"None of this session's waiting commits", hidden, "/saved dir/work"}, absent: []string{inProject, added, "git fetch"}},
		"shared late": {result: box.SharingResult{Published: true, Added: many}, want: []string{"other work " + inProject, added}, absent: []string{hidden}},
		"review":      {err: box.ErrSessionApproval, want: []string{"waits for your review", "saved-key"}, absent: []string{inProject}},
		"failed":      {err: errors.New("disk full"), want: []string{"could not be published", "disk full", "saved-key"}, absent: []string{inProject}},
		"offered": {
			err: errors.New("the project branch changed"),
			result: box.SharingResult{Hidden: []string{"plan"}, Originals: "refs/coop/withheld/abc",
				Offer: &box.SharedCommits{Base: "0123", Tip: "456789abcdef", Review: []string{"run_me"}}},
			want: []string{"could not be published", "git log -p 0123..456789abcdef",
				"git cherry-pick 0123..456789abcdef", `“run\_me”`, "leave out the files", "refs/coop/withheld/abc"},
			absent: []string{"earlier work " + inProject, "git merge"},
		},
		"not offered": {
			err:    errors.New("the project branch changed"),
			result: box.SharingResult{Refused: `kept the type change to "no_tes" in the session`},
			want:   []string{"does not offer the session's commits", `no\_tes`},
			absent: []string{"cherry-pick", "git merge", "git log"},
		},
		"offered merge": {
			err:    errors.New("the project branch changed"),
			result: box.SharingResult{Offer: &box.SharedCommits{Base: "0123", Tip: "456789abcdef", Merges: true}},
			want:   []string{"git merge 456789abcdef"},
			absent: []string{"cherry-pick", "leave out", "Read the changes"},
		},
		"task failed": {err: errors.New("disk full"), result: box.SharingResult{Published: true}, want: []string{inProject, "disk full"}, absent: []string{"could not be published"}},
	} {
		t.Run(name, func(t *testing.T) {
			text := sharingChangedNotice("saved-key", "/saved dir/work", tc.result, tc.notes, tc.err)
			threadtext.Check(t, text)
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("%q misses %q", text, want)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(text, absent) {
					t.Errorf("%q must not say %q", text, absent)
				}
			}
		})
	}
}
