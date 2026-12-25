package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loop"
)

func TestForkPrivateRebaseInstall(t *testing.T) {
	for _, kind := range []string{"resolved", "outside save", "outside stage", "outside commit", "parent moved", "late commit", "startup yes", "startup no", "startup stale", "startup outside"} {
		t.Run(kind, func(t *testing.T) {
			f := setUpConflictingForks(t)
			base := f.reviewed.Head
			var resolved string
			startup := strings.HasPrefix(kind, "startup")
			setting := filepath.Join(".claude", "settings.json")
			live := filepath.Join(f.ws, setting)
			attempts := 0
			f.a.forkLoopRun = func(spec loop.RunSpec) (int, error) {
				pass := spec.Rebase
				if pass == nil || pass.CheckOnly {
					return f.passes.run(spec)
				}
				attempts++
				if pass.Publish == nil || pass.StartHead != base {
					t.Fatal("missing private rebase publication")
				}
				g, attempt, err := box.NewRebaseAttemptCheckout(f.a.cfg, box.RunSpec{
					Ctx: t.Context(), Repo: f.ws, ActivityRepo: f.repo, ActivityKind: forkspace.ExecutionForkLoop,
					ForkName: f.beta.Name, ForkGeneration: string(f.beta.Generation), ForkOwner: "test", Batch: true,
				}, base, pass.Onto)
				if err != nil {
					return 1, err
				}
				defer func() {
					if err := g.Close(); err != nil {
						t.Error(err)
					}
				}()
				git(t, attempt.Repo, "config", "user.name", "Test")
				git(t, attempt.Repo, "config", "user.email", "test@example.org")
				git(t, attempt.Repo, "config", "box.private", "yes")
				if !rebaseKeepingEveryLine(t, attempt.Repo, pass.Onto) {
					t.Fatal("resolve private conflict")
				}
				if startup {
					path := filepath.Join(attempt.Repo, setting)
					if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte("{}\n"), 0644); err != nil {
						t.Fatal(err)
					}
					git(t, attempt.Repo, "add", "-f", setting)
					git(t, attempt.Repo, "commit", "--amend", "--no-edit", "-q")
				}
				resolved = forkspace.GitOut(attempt.Repo, "rev-parse", "HEAD")
				if got := forkspace.GitOut(f.ws, "rev-parse", "HEAD"); got != base {
					t.Fatalf("private resolution moved original to %s", got)
				}
				switch kind {
				case "outside commit":
					base = commitOnMain(t, f.ws, "outside", "outside\n")
				case "outside stage", "outside save":
					if err := os.WriteFile(filepath.Join(f.ws, "shared.txt"), []byte("outside\n"), 0644); err != nil {
						t.Fatal(err)
					}
					if kind == "outside stage" {
						git(t, f.ws, "add", "shared.txt")
					}
				case "parent moved":
					commitOnMain(t, f.repo, "outside", "outside\n")
				}
				if err := pass.Publish(t.Context(), attempt.Repo, resolved); err != nil {
					return 1, err
				}
				if kind == "late commit" {
					base = commitOnMain(t, f.ws, "late", "outside\n")
				}
				pass.Report(rebaseCheckReport)
				return 0, nil
			}
			code, out, err := f.loop(t)
			if resolved == "" {
				t.Fatalf("no private attempt: %v\n%s", err, out)
			}
			if startup {
				if code == 0 || err == nil || !strings.Contains(err.Error(), "coop approve") {
					t.Fatalf("no pending approval %d %v %s", code, err, out)
				}
				if got := forkspace.GitOut(f.ws, "for-each-ref", "--format=%(objectname)", "refs/coop/rebase/"); got != resolved {
					t.Fatalf("missing retention ref %q", got)
				}
				if kind == "startup yes" {
					git(t, f.ws, "gc", "--prune=now")
				}
				groups, err2 := box.ReviewApprovalGroups(f.a.cfg, f.repo)
				if err2 != nil || len(groups) != 1 || groups[0].RebaseFork() != f.beta.Name || len(groups[0].Changes) < 2 {
					t.Fatalf("wrong group %d %v", len(groups), err2)
				}
				digest := groups[0].Digest()
				if kind == "startup stale" {
					git(t, f.ws, "checkout", "-q", "--detach", base)
				}
				answer, answerErr := f.a.answerHostFiles(t.Context(), f.repo, digest, kind != "startup no")
				if (answer != 0 || answerErr != nil) != (kind == "startup stale") {
					t.Fatalf("decision %d %v", answer, answerErr)
				}
				if _, err := os.Lstat(live); !os.IsNotExist(err) || forkspace.GitOut(f.ws, "rev-parse", "HEAD") != base {
					t.Fatal("decision itself published files")
				}
				if kind == "startup outside" {
					if err := os.WriteFile(filepath.Join(f.ws, "shared.txt"), []byte("outside\n"), 0644); err != nil {
						t.Fatal(err)
					}
				}
				code, out, err = f.loop(t)
				if attempts != 1 {
					t.Fatalf("ran %d attempts on resume", attempts)
				}
				if _, err2 := os.Lstat(forkspace.RebaseInstallPath(f.repo, f.beta)); !os.IsNotExist(err2) {
					t.Errorf("journal not retired: %v", err2)
				}
				wantRef := resolved
				if kind == "startup yes" {
					wantRef = ""
				}
				if got := forkspace.GitOut(f.ws, "for-each-ref", "--format=%(objectname)", "refs/coop/rebase/"); got != wantRef {
					t.Fatalf("retention ref %q, want %q", got, wantRef)
				}
				data, readErr := os.ReadFile(live)
				if kind == "startup yes" {
					if string(data) != "{}\n" || readErr != nil {
						t.Fatalf("approved setting missing %v, %v %s", readErr, err, out)
					}
				} else if !os.IsNotExist(readErr) {
					t.Fatal("unapproved setting reached the fork")
				}
			}
			want := base
			if kind == "resolved" || kind == "startup yes" {
				want = resolved
				if code != 0 || err != nil || len(f.passes.reviews) != 3 {
					t.Fatalf("install: %d %v\n%s", code, err, out)
				}
			} else if code == 0 || err == nil {
				t.Fatalf("accepted concurrent edit: %v\n%s", err, out)
			}
			if got := forkspace.GitOut(f.ws, "rev-parse", "HEAD"); got != want || forkspace.GitOut(f.ws, "config", "--local", "box.private") != "" {
				t.Fatalf("fork tip %s, want %s, or settings leaked", got, want)
			}
			if kind == "outside save" || kind == "outside stage" {
				if got, err := os.ReadFile(filepath.Join(f.ws, "shared.txt")); err != nil || string(got) != "outside\n" {
					t.Fatalf("outside work lost: %q %v", got, err)
				}
			}
		})
	}
}
