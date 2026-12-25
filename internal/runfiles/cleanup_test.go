package runfiles

import (
	"context"
	"errors"
	"os"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

func TestRemoveAfterUnmount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denied := &os.PathError{Op: "unlinkat", Path: "fixture", Err: os.ErrPermission}
		start := time.Now()
		once := func() error { return os.ErrInvalid }
		if err := RemoveAfterUnmount(t.Context(), once); !errors.Is(err, os.ErrInvalid) || !time.Now().Equal(start) {
			t.Fatalf("unrelated removal failure: %v", err)
		}
		if err := retryRemoval(t.Context(), 20*time.Second, denied, func() error {
			if time.Since(start) < 5*time.Second {
				return denied
			}
			return nil
		}); err != nil {
			t.Fatalf("temporary restriction: %v", err)
		}
		err := retryRemoval(t.Context(), 20*time.Second, denied, func() error { return denied })
		if !errors.Is(err, os.ErrPermission) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("persistent restriction: %v", err)
		}
		if runtime.GOOS == "darwin" {
			start = time.Now()
			if err := RemoveAfterPolicyUnmount(t.Context(), func() error {
				if time.Since(start) < 35*time.Second {
					return denied
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			start = time.Now()
			if err := RemoveAfterPolicyUnmount(t.Context(), func() error { return denied }); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 2*time.Minute {
				t.Fatalf("alias cleanup: %v after %s", err, time.Since(start))
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := retryRemoval(ctx, 20*time.Second, denied, once); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled cleanup: %v", err)
		}
	})
}
