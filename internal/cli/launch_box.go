package cli

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/ui"
)

// checkCoopBox is an interactive launch's first section, and it appears only when there is
// something to do: a Coop-managed base image whose recorded box definition differs from this
// binary's is deterministic stale machinery, so it is rebuilt through the ordinary build path
// before the box starts instead of nagging "run 'coop build'" on every launch. A current image
// prints nothing. An age nudge is a suggestion, never a mismatch, so it forces no unpinned
// update; an image without Coop's own stamp — an operator's, or a project's — is never replaced.
//
// A failure ends the section with the nested red result and comes back marked reported, so the
// dispatcher prints nothing more. The remedy repeats the original command: the launch retries
// this repair itself, so a manual 'coop build' would be a redundant detour.
func (a *app) checkCoopBox(repo, img string) error {
	// Coop's own base comes first, sign-in included: an upgrade names a new tag, and building Coop's
	// base is not a project build.
	if err := a.requireLaunchImage(repo, img); err != nil {
		return err
	}
	if a.loginProvider != "" {
		return nil // sign-in uses the existing image; it must not execute a project build
	}
	builtBy, skewed := box.BaseImageSkew(a.cfg, img)
	if !skewed {
		return nil
	}
	return a.updateCoopBox(updatingNarration(builtBy), func(ctx context.Context) error {
		return box.Build(ctx, a.rt, a.cfg, repo, false, resolveVersion())
	})
}

// ensureManagedBase builds this Coop's own base when a launch needs it and it is missing on a host
// where a Coop built one before. The tag names the box definition, so an upgrade is a new tag: it
// is repaired here, as a mismatched base always was, and never by replacing another version's
// base. A host that never built one keeps the plain "run 'coop build'" — a first build is the
// operator's to start.
func (a *app) ensureManagedBase() error {
	builtBy, removed, ok := box.ManagedBaseRepair(a.rt, a.cfg)
	if !ok {
		return nil // current, a first build, an operator's base, or a stopped daemon the caller reports
	}
	narration := updatingNarration(builtBy)
	if removed {
		narration = [2]string{"The box image is missing.", "Building it now…"}
	}
	// Build output goes to stderr and the build reads nothing: an ACP child reaches this too, and
	// its stdio is the editor's protocol.
	return a.updateCoopBox(narration, func(ctx context.Context) error {
		return box.BuildManagedBase(ctx, a.rt, a.cfg, resolveVersion(), os.Stderr)
	})
}

// updatingNarration says which Coop built the image being replaced and which one it is updated for.
func updatingNarration(builtBy string) [2]string {
	current := "The box image needs an update."
	if builtBy != "" {
		current = "Current image was built by co:op " + builtBy
	}
	return [2]string{current, "Updating it for co:op " + resolveVersion() + "…"}
}

// updateCoopBox is the one `Checking the Coop box` section a launch opens to bring Coop's own
// image up to date before the box starts. The build can take many minutes, so Ctrl-C or a kill
// while it runs ends the build with Coop, instead of leaving it running without its owner.
func (a *app) updateCoopBox(narration [2]string, build func(context.Context) error) error {
	ui.Section("Checking the co:op box")
	ui.Note("  %s", narration[0])
	ui.Note("  %s", narration[1])
	again := "run '" + a.launchCommand() + "' again"
	if err := a.rt.EnsureDaemon(); err != nil {
		ui.Fail("Could not update the box", runtimeUnavailableReason(a.rt.Name, err), runtimeUnavailableAction(a.rt.Name, err, again))
		return ui.Reported(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := build(ctx); err != nil {
		if ctx.Err() != nil {
			ui.Fail("Stopped updating the box", "The build was stopped before it finished.", "Run '"+a.launchCommand()+"' again to build it.")
			return ui.Reported(errors.Join(err, context.Canceled))
		}
		ui.Fail("Could not update the box", err.Error(), "Fix what the build reported above, then "+again+". co:op retries the update automatically.")
		return ui.Reported(err)
	}
	ui.Pass("Box updated")
	return nil
}

// launchCommand is the command the person typed, by its head word — `coop codex`, `coop run` —
// for a remedy that tells them what to repeat.
func (a *app) launchCommand() string {
	if len(a.argv) == 0 {
		return "coop"
	}
	return "coop " + a.argv[0]
}
