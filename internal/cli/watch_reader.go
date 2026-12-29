package cli

import (
	"context"
	"os"
	"time"

	"github.com/AndrewDryga/coop/internal/ui"
)

// readerGoneEvery is how often a watch checks that someone still reads it.
const readerGoneEvery = 2 * time.Second

// untilReaderGone ends ctx when no one is left to read a watch: its parent exited, or the read end
// of its stdout closed. A watch writes only when something changes, so a failed write alone could
// leave it running for hours after the program that started it went away.
func untilReaderGone(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	parent := os.Getppid()
	go func() {
		tick := time.NewTicker(readerGoneEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if os.Getppid() != parent || ui.ReaderClosed(os.Stdout) {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}
