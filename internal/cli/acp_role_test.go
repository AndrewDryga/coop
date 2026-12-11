package cli

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// An editor that reconnects takes a warm box before the box has written its record. The role it
// asked for must reach the record once it exists, the newest role asked must win, and nothing may
// keep trying after the box is gone.
func TestLateRoleReachesARecordWrittenAfterItWasAsked(t *testing.T) {
	var mu sync.Mutex
	recorded, role, tries := false, "warm", 0
	change := func(to string) func() error {
		return func() error {
			mu.Lock()
			defer mu.Unlock()
			tries++
			if !recorded {
				return errors.New("live execution process record is not yet available")
			}
			role = to
			return nil
		}
	}
	read := func() (string, int) {
		mu.Lock()
		defer mu.Unlock()
		return role, tries
	}
	wait := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if got, _ := read(); got == want {
				return
			}
		}
		got, n := read()
		t.Fatalf("role = %q after %d tries, want %q", got, n, want)
	}

	late := lateRole{every: 5 * time.Millisecond}
	done := make(chan struct{})
	late.set(done, change("active"))
	if got, _ := read(); got != "warm" {
		t.Fatalf("role changed with no record: %q", got)
	}
	mu.Lock()
	recorded = true
	mu.Unlock()
	wait("active")

	// Asked active and then warm before the record exists: warm is what it ends as.
	mu.Lock()
	recorded, role = false, "warm"
	mu.Unlock()
	late.set(done, change("active"))
	late.set(done, change("parked"))
	mu.Lock()
	recorded = true
	mu.Unlock()
	wait("parked")
	time.Sleep(40 * time.Millisecond)
	if got, _ := read(); got != "parked" {
		t.Fatalf("an older role replaced the newest: %q", got)
	}

	// A box that exits ends the wait.
	mu.Lock()
	recorded = false
	mu.Unlock()
	gone := make(chan struct{})
	late.set(gone, change("active"))
	close(gone)
	time.Sleep(40 * time.Millisecond)
	_, before := read()
	time.Sleep(60 * time.Millisecond)
	if _, after := read(); after != before {
		t.Fatalf("still trying after the box exited: %d then %d tries", before, after)
	}
}
