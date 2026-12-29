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
