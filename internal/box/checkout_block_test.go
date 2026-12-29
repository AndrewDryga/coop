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
