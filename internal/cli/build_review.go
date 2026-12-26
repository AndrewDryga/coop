package cli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
)

// The desktop owns both ends of this conversation. No review token, file
// content or affirmative answer travels through chat, argv or a terminal.
func (a *app) desktopBuildReview(repo string, waiting bool, input io.Reader, output io.Writer) (int, error) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	prepared, err := box.PrepareFilteredProjectBuild(ctx, a.cfg, box.RunSpec{Repo: repo})
	if err != nil {
		box.RememberRefusedProjectBuild(ctx, a.rt, a.cfg, box.RunSpec{Repo: repo}, err)
		return 1, err
	}
	defer prepared.Close()
	target, err := setupTarget(ctx, a.rt)
	if err != nil || target == "" {
		return 1, errors.New("could not verify the build runtime")
	}
	review, err := prepared.Review(ctx, a.cfg, a.rt.AppleReady())
	if err != nil {
		return 1, err
	}
	out := json.NewEncoder(output)
	token := rand.Text()
	expires, stop := context.WithTimeout(ctx, 10*time.Minute)
	defer stop()
	if err := out.Encode(struct {
		box.BuildReview
		Token string `json:"token"`
	}{review, token}); err != nil {
		return 1, err
	}
	if !confirmBuild(expires, input, token) {
		return 0, out.Encode("closed")
	}
	// A person reading files never holds a build slot.
	release, err := a.desktopBudget().build(expires, false)
	if err != nil {
		return 1, err
	}
	defer release()
	current, err := setupTarget(expires, a.rt)
	if err != nil || current != target || !prepared.StillCurrent(expires) || expires.Err() != nil {
		return 0, out.Encode("changed")
	}
	if err := out.Encode("building"); err != nil {
		return 1, err
	}
	change, err := prepared.BuildImage(ctx, a.rt, a.cfg, os.Stderr, os.Stderr)
	if err != nil {
		return 1, err
	}
	if !waiting {
		return a.reportRecycle(repo, "Project box ready", []box.ImageChange{change})
	}
	return 0, nil
}

// One response for this child only. Closing the panel closes stdin.
func confirmBuild(ctx context.Context, in io.Reader, token string) bool {
	answer := make(chan bool, 1)
	go func() {
		line := make([]byte, len(token)+1)
		_, err := io.ReadFull(in, line)
		answer <- err == nil && string(line) == token+"\n"
	}()
	select {
	case <-ctx.Done():
		return false
	case yes := <-answer:
		return yes && ctx.Err() == nil
	}
}
