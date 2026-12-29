package box

import (
	"errors"
	"syscall"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// CheckoutBlock is a known reason an editor session's private checkout could not be saved or
// reopened. Each is one fact a person can check, so an editor may say it in words of its own: the
// error itself can name files and hosts, which stay on this computer.
type CheckoutBlock int

const (
	CheckoutBlockUnknown CheckoutBlock = iota
	CheckoutBlockBranch
	CheckoutBlockSharing
	CheckoutBlockForkBusy
	CheckoutBlockGitOperation
	CheckoutBlockFiles
	CheckoutBlockRuntime
	CheckoutBlockDisk
)

var (
	errForkBusy      = errors.New("fork is busy, retry this update when it is free")
	errProjectBranch = errors.New("the project is on another branch than this session")
)

// These are about co:op's own records and the private checkout. No project
// file changed, so none of them is ErrHostFilesChanged.
var (
	errNoEditorSession = errors.New("this is not an editor session with a private checkout")
	errOtherSession    = errors.New("the saved private checkout belongs to another session")
	errCheckoutStopped = errors.New("the private checkout is already stopped")
	errNoSavedSession  = errors.New("the private checkout has no saved session")
	errSavedUpdate     = errors.New("the saved session update does not match its private checkout")
	errPrivateMoved    = errors.New("the private checkout changed after its saved update")
	errPrivateConfig   = errors.New("the session Git config could not be read")
	errNoReview        = errors.New("the saved session update has no review")
	errSigningCommit   = errors.New("the signed commit does not replace the session's commit")
)

// causeOr is err, or the mismatch when nothing failed.
func causeOr(err, mismatch error) error {
	if err != nil {
		return err
	}
	return mismatch
}

// CheckoutBlockOf names the reason err holds. ErrHostFilesChanged comes last, since it is also
// joined to the errors that say more.
func CheckoutBlockOf(err error) CheckoutBlock {
	var (
		follow    *SessionFollowHeld
		moved     forkspace.CheckoutMoved
		operation *forkspace.GitOperationError
		protected admissionChange
	)
	switch {
	case errors.Is(err, syscall.ENOSPC):
		return CheckoutBlockDisk
	case errors.Is(err, runtime.ErrDaemonUnavailable):
		return CheckoutBlockRuntime
	case errors.Is(err, errForkBusy):
		return CheckoutBlockForkBusy
	case errors.As(err, &operation), errors.Is(err, ErrPrivateOperation), errors.Is(err, forkspace.ErrGitIndexLocked):
		return CheckoutBlockGitOperation
	case errors.Is(err, errProjectBranch), errors.As(err, &follow), errors.As(err, &moved):
		return CheckoutBlockBranch
	case errors.Is(err, errSharingChanged), errors.As(err, &protected):
		return CheckoutBlockSharing
	case errors.Is(err, ErrHostFilesChanged), errors.Is(err, ErrHostFilesConflict):
		return CheckoutBlockFiles
	}
	return CheckoutBlockUnknown
}
