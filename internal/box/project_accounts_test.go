package box

import (
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

func TestProjectAccountGrantLifetime(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	parent, fork := forkApprovalWorkspace(t), forkApprovalWorkspace(t)
	cfg := &config.Config{ConfigDir: t.TempDir()}
	work := ProjectAccount{"loop work", "codex", "work"}
	review := ProjectAccount{"loop verify", "codex", "work"}
	request := func(dir string, pending int, pins ...ProjectAccount) ProjectAccountReview {
		t.Helper()
		r, err := ReviewProjectAccounts(cfg, dir, pins)
		if err != nil || len(r.Pending) != pending {
			t.Fatalf("pending = %v, want %d: %v", r.Pending, pending, err)
		}
		return r
	}
	a := request(parent, 1, work, work)
	b := request(parent, 1, review)
	if err := a.Approve(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := b.Approve(t.Context()); err == nil {
		t.Fatal("saved a stale answer")
	}
	request(parent, 0)
	request(parent, 0, work)
	if err := SnapshotForkApprovals(t.Context(), cfg, parent, fork); err != nil {
		t.Fatal(err)
	}
	request(fork, 0, work)
	if err := request(parent, 1, review).Approve(t.Context()); err != nil {
		t.Fatal(err)
	}
	request(parent, 1, work)
	request(fork, 1, review)
	if err := RetireForkApprovals(t.Context(), parent, fork); err != nil {
		t.Fatal(err)
	}
	request(fork, 1, work)
	request(parent, 0, review)
	cfg.ConfigDir = t.TempDir()
	request(parent, 1, review)
	work.Source = strings.Repeat("x", 1<<20)
	if _, err := ReviewProjectAccounts(cfg, parent, []ProjectAccount{work}); err == nil {
		t.Fatal("offered a review that would not fit on disk")
	}
}
