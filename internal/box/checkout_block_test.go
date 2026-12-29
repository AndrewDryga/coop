package box

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// Each known reason is read through the wrapping and joining the checkout code does, and the most
// telling one wins over the general "files changed" joined beside it.
func TestCheckoutBlockNamesTheKnownReason(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want CheckoutBlock
	}{
		{"another branch", errors.Join(errProjectBranch, ErrHostFilesChanged), CheckoutBlockBranch},
		{"a session commit that waits", &SessionFollowHeld{Reason: "is edited"}, CheckoutBlockBranch},
		{"a commit during the copy", forkspace.CheckoutMoved{Head: "x"}, CheckoutBlockBranch},
		{"sharing", errSharingChanged, CheckoutBlockSharing},
		{"a protected path", admissionChange("a"), CheckoutBlockSharing},
		{"a busy fork", fmt.Errorf("kept private editor checkout x: %w", errForkBusy), CheckoutBlockForkBusy},
		{"a private rebase", ErrPrivateOperation, CheckoutBlockGitOperation},
		{"files", errors.Join(ErrHostFilesChanged), CheckoutBlockFiles},
		{"Docker denied", runtime.ErrDaemonDenied, CheckoutBlockRuntime},
		{"a full disk", &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}, CheckoutBlockDisk},
		{"anything else", errors.New("fork is busy"), CheckoutBlockUnknown},
		{"nothing", nil, CheckoutBlockUnknown},
	} {
		if got := CheckoutBlockOf(tc.err); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	repo, _ := gitrepo.New(t)
	for _, marker := range []string{"index.lock", "MERGE_HEAD"} {
		path := filepath.Join(repo, ".git", marker)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := CheckoutBlockOf(forkspace.CheckGitPublication(repo)); got != CheckoutBlockGitOperation {
			t.Errorf("%s: %v, want a Git operation", marker, got)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

// A mismatch in co:op's own records or in the private checkout must not tell
// the person that the project's files changed.
func TestCheckoutMismatchIsNoFileChange(t *testing.T) {
	cfg, rt, spec := editorFixture(t)
	ctx := t.Context()
	unknown := func(what string, err error) {
		t.Helper()
		if err == nil || CheckoutBlockOf(err) != CheckoutBlockUnknown {
			t.Errorf("%s: block %v for %v", what, CheckoutBlockOf(err), err)
		}
	}
	e, err := OpenEditorCheckout(cfg, rt, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	work, key := e.Workspace(), e.Key()
	putHostFile(t, work, "source", "published", 0644)
	localFixtureGit(t, work, "commit", "-qm", "work", "--only", "source")
	g, err := e.Stop(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Stop(ctx, nil)
	unknown("stopped twice", err)
	_, err = e.PolicyChanged(ctx)
	unknown("checked after the stop", err)
	if err := g.PublishSession(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = g.EditorReviewID()
	unknown("no review", err)
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	other := spec
	other.ActivityKind = forkspace.ExecutionForkACP
	_, err = OpenEditorCheckout(cfg, rt, other, key)
	unknown("another kind of session", err)
	// A commit no session command made leaves the checkout past its update.
	localFixtureGit(t, work, "commit", "-qm", "later", "--allow-empty")
	_, err = OpenEditorCheckout(cfg, rt, spec, key)
	unknown("the private branch moved", err)
}
