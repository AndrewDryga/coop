package runfiles

import (
	"context"
	"errors"
	"os"
	"runtime"
	"time"
)

// RemoveAfterUnmount handles Docker Desktop's temporary deny-delete ACL
// on nested mountpoints. Only retry deletion in a private launch directory
// after its writer has stopped. Never replay a save or move a live draft.
func RemoveAfterUnmount(ctx context.Context, remove func() error) error {
	return removeAfterUnmount(ctx, 20*time.Second, remove)
}

// RemoveAfterPolicyUnmount is for a stopped worker with case aliases.
// Docker Desktop releases over a thousand mounts for a single ignore
// file on a default Mac volume. The checkout can remain delete-protected
// past the usual deadline. Share one bound across all aliases and pins.
func RemoveAfterPolicyUnmount(ctx context.Context, remove func() error) error {
	return removeAfterUnmount(ctx, 2*time.Minute, remove)
}

func removeAfterUnmount(ctx context.Context, limit time.Duration, remove func() error) error {
	err := remove()
	if runtime.GOOS != "darwin" || !errors.Is(err, os.ErrPermission) {
		return err
	}
	return retryRemoval(ctx, limit, err, remove)
}

func retryRemoval(ctx context.Context, limit time.Duration, err error, remove func() error) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for delay := 50 * time.Millisecond; errors.Is(err, os.ErrPermission); delay = min(2*delay, 500*time.Millisecond) {
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(delay):
			err = remove()
		}
	}
	return err
}
