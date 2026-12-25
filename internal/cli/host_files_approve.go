package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A box cannot write the files Claude Code runs on this computer; it proposes a change, and coop
// approve applies it (internal/box/hostfiles.go). The review is one of its own: a terminal asks
// its own question, and a program answers with the review's own digest, so a yes to network access
// never applies a file and a proposed file never holds up an access approval.
const (
	hostFilesPrompt     = "Apply these file changes to this project?"
	hostFilesDeclined   = "Files not applied."
	hostFilesDigestFlag = "--host-files-digest"
)

// approveHostFilesJSON is the host files review in coop approve --json.
type approveHostFilesJSON struct {
	SessionUpdate bool   `json:"session_update,omitempty"`
	Setup         bool   `json:"setup,omitempty"`
	PersonalKind  string `json:"personal_kind,omitempty"`
	RebaseFork    string `json:"rebase_fork,omitempty"`
	WorkerTask    string `json:"worker_task,omitempty"`
	ForkReview    bool   `json:"fork_review,omitempty"`
	// Digest names the changes a yes applies: the ones with no refused and no conflict.
	// coop approve --host-files-digest <digest> --yes applies them, and --no declines them.
	Digest  string                `json:"digest"`
	Changes []approveHostFileJSON `json:"changes"`
}

// approveHostFileJSON is one proposed change to a file that runs on this computer.
type approveHostFileJSON struct {
	// Path is the file in the project, and PathDisplay the same as a terminal prints it.
	Path        string `json:"path"`
	PathDisplay string `json:"path_display"`
	// Operation is create, modify, delete or mode.
	Operation string `json:"operation"`
	// Trigger says what runs the file, and when.
	Trigger string `json:"trigger,omitempty"`
	// Box is the id of the box that proposes it, Origin that box as a terminal names it, and
	// BoxRunning whether the box is still there.
	Box        string `json:"box"`
	Origin     string `json:"origin"`
	BoxRunning bool   `json:"box_running"`
	// The version the box started from and the proposed one; a side that does not exist has none.
	BaseSHA256      string `json:"base_sha256,omitempty"`
	CandidateSHA256 string `json:"candidate_sha256,omitempty"`
	BaseMode        string `json:"base_mode,omitempty"`
	Mode            string `json:"mode,omitempty"`
	// Diff is the whole change, row by row: kind is context, remove, add, gap or note, and text
	// the line escaped for display, with its tabs kept. A delete has no rows.
	Diff []box.HostFileDiffRow `json:"diff,omitempty"`
	// Location is the folder or file on this computer that holds a personal setting's full text.
	Location string `json:"location,omitempty"`
	// Names are the project files the proposed settings run that running boxes can still write,
	// and Unread the commands in them that co:op could not read to the end.
	Names  []string `json:"names,omitempty"`
	Unread []string `json:"unread,omitempty"`
	// Refused is why co:op does not apply this change, and Conflict why it cannot apply it to the
	// file as it is now. A yes leaves such a change out and applies the others. CandidateFolder is
	// where the proposal is on this computer.
	Refused         string `json:"refused,omitempty"`
	Conflict        string `json:"conflict,omitempty"`
	CandidateFolder string `json:"candidate_folder,omitempty"`
	// Applied is set when the file on this computer already equals the proposal.
	Applied bool `json:"applied,omitempty"`
}

func hostFileMode(sum string, mode os.FileMode) string {
	if sum == "" {
		return ""
	}
	return fmt.Sprintf("%04o", mode.Perm())
}

// hostFilesDocument is the review as coop approve --json shows it, nil when nothing waits.
func hostFilesDocument(review box.HostFilesReview) *approveHostFilesJSON {
	if !review.Pending() {
		return nil
	}
	doc := &approveHostFilesJSON{SessionUpdate: review.SessionUpdate(), Setup: review.Setup(), PersonalKind: review.PersonalKind(), RebaseFork: review.RebaseFork(), WorkerTask: review.WorkerTask(), ForkReview: review.ForkReview(), Digest: review.Digest(), Changes: make([]approveHostFileJSON, 0, len(review.Changes))}
	for _, c := range review.Changes {
		entry := approveHostFileJSON{Path: c.Path, PathDisplay: ui.SafeInline(c.Path), Operation: c.Operation, Trigger: c.Trigger,
			Box: c.Box, Origin: ui.SafeInline(c.Origin), BoxRunning: c.Running, BaseSHA256: c.BaseSHA256, CandidateSHA256: c.CandidateSHA256,
			BaseMode: hostFileMode(c.BaseSHA256, c.BaseMode), Mode: hostFileMode(c.CandidateSHA256, c.Mode),
			Refused: ui.SafeInline(c.Refused), Conflict: ui.SafeInline(c.Conflict), Applied: c.Applied}
		if c.Operation == "enable" {
			entry.Mode = ""
		}
		if utf8.ValidString(c.Location) {
			entry.Location = c.Location
		}
		// Every string a program draws is escaped here, so no client shows a line that reads
		// differently from the bytes a yes writes.
		for _, row := range c.Diff {
			entry.Diff = append(entry.Diff, box.HostFileDiffRow{Kind: row.Kind, Text: hostFileLineShown(row.Text)})
		}
		for _, name := range c.Names {
			entry.Names = append(entry.Names, ui.SafeInline(name))
		}
		for _, command := range c.Unread {
			entry.Unread = append(entry.Unread, ui.SafeInline(command))
		}
		if !c.Applicable() && !review.Setup() {
			if folder := review.CandidateFolder(c.Box); utf8.ValidString(folder) {
				entry.CandidateFolder = folder
			}
		}
		doc.Changes = append(doc.Changes, entry)
	}
	return doc
}

// hostFileLineShown is a line of a file escaped for display with its tabs kept: a tab is
// indentation a program draws, and every other character a line cannot show as it is becomes its code.
func hostFileLineShown(line string) string {
	parts := strings.Split(line, "\t")
	for i, part := range parts {
		parts[i] = ui.SafeInline(part)
	}
	return strings.Join(parts, "\t")
}

// hardWrap cuts text into pieces of at most width terminal columns, at any character: the pieces
// together are the text, with nothing dropped and nothing moved.
func hardWrap(text string, width int) []string {
	var pieces []string
	start, used := 0, 0
	for i, r := range text {
		cells := ui.RuneWidth(r)
		if used+cells > width && i > start {
			pieces = append(pieces, text[start:i])
			start, used = i, 0
		}
		used += cells
	}
	return append(pieces, text[start:])
}

// hostFilesMinimumText is the fewest columns of a line's text a row shows, in a terminal narrower
// than a row's own prefix leaves room for.
const hostFilesMinimumText = 20

// writeHostFilesReview prints the review: one block a file, rows of facts, then the change. No
// row is left to the terminal to wrap: a long line is cut at width columns and every piece starts
// with its row's own prefix, so the end of a padded added line cannot pass for an unchanged one.
func writeHostFilesReview(w io.Writer, pal ui.Palette, review box.HostFilesReview, width int) {
	rows := func(prefix, text string, paint func(string) string) {
		for _, piece := range hardWrap(text, max(width-len(prefix), hostFilesMinimumText)) {
			fmt.Fprintln(w, paint(prefix+piece))
		}
	}
	plain := func(s string) string { return s }
	heading := "Files that run on this computer"
	if review.Setup() {
		heading = "Hooks from coop init"
	}
	if kind := review.PersonalKind(); kind != "" {
		heading = "Personal " + kind + " for future sessions"
	}
	if review.SessionUpdate() {
		heading = "Session update in this checkout"
	}
	if review.LocalWorker() {
		heading = "Task " + ui.SafeInline(review.WorkerTask()) + " in this checkout"
	}
	if name := review.RebaseFork(); name != "" {
		heading = "Rebase of fork " + ui.SafeInline(name)
		if worker := review.WorkerTask(); worker != "" {
			heading = "Task " + ui.SafeInline(worker) + " in fork " + ui.SafeInline(name)
		} else if review.ForkReview() {
			heading = "Review commits for fork " + ui.SafeInline(name)
		}
	}
	fmt.Fprintln(w, pal.Bold(heading))
	if review.PersonalKind() == "plugins" {
		rows("  ", "Claude can load commands, tools and hooks from plugins. Check the whole folder before applying.", plain)
	} else if review.PersonalKind() == "hooks" {
		rows("  ", "Claude can run these files automatically in future sessions. Check the whole folder before applying.", plain)
	} else if review.PersonalKind() == "rules" {
		rows("  ", "These rules can change which instructions an agent follows or which commands it can run without asking.", plain)
	}
	for _, c := range review.Changes {
		rows("  "+c.Operation+"  ", ui.SafeInline(c.Path), pal.Bold)
		// row is a fact in co:op's own words; chosen is one that holds text a box chose, such as
		// a file's name, cut like the lines of the change. A folder on this computer stays whole,
		// to be copied.
		row := func(label, value string) {
			if value != "" {
				fmt.Fprintf(w, "    %-9s %s\n", label, value)
			}
		}
		chosen := func(label, value string) {
			if value == "" {
				return
			}
			// The label is on every piece: an indented piece alone would read as an unchanged line.
			for _, piece := range hardWrap(value, max(width-14, hostFilesMinimumText)) {
				fmt.Fprintf(w, "    %-9s %s\n", label, piece)
			}
		}
		row("runs", c.Trigger)
		chosen("from", ui.SafeInline(c.Origin))
		switch {
		case c.BaseSHA256 != "" && c.CandidateSHA256 != "":
			row("sha256", c.BaseSHA256[:12]+" -> "+c.CandidateSHA256[:12])
		case c.CandidateSHA256 != "":
			row("sha256", c.CandidateSHA256[:12])
		case c.BaseSHA256 != "":
			row("sha256", c.BaseSHA256[:12]+" -> removed")
		}
		if c.Operation != "enable" {
			row("mode", hostFileMode(c.CandidateSHA256, c.Mode))
		}
		row("read it", ui.SafeInline(c.Location))
		for _, name := range c.Names {
			chosen("names", ui.SafeInline(name)+"  writable in running boxes")
		}
		for _, command := range c.Unread {
			chosen("not read", ui.SafeInline(command))
		}
		if c.Applied {
			row("applied", "the project already holds this version")
		}
		chosen("refused", ui.SafeInline(c.Refused))
		chosen("conflict", ui.SafeInline(c.Conflict))
		if !c.Applicable() && !review.Setup() {
			row("proposal", ui.SafeInline(review.CandidateFolder(c.Box)))
		}
		for _, line := range c.Diff {
			switch line.Kind {
			case "remove":
				rows("      - ", ui.SafeInline(line.Text), pal.Red)
			case "add":
				rows("      + ", ui.SafeInline(line.Text), pal.Green)
			case "context":
				rows("        ", ui.SafeInline(line.Text), plain)
			case "gap":
				fmt.Fprintln(w, "      ...")
			default:
				rows("      ", "("+ui.SafeInline(line.Text)+")", plain)
			}
		}
	}
	fmt.Fprintln(w)
}

// approveHostFiles is the terminal review of proposed host files, with its own question. Changes
// that cannot be applied are shown beside the others and never asked about; shown once, they are
// not shown again as they are.
func (a *app) approveHostFiles(ctx context.Context, w io.Writer, repo string, confirm func(string) bool) (int, error) {
	groups, err := box.ReviewApprovalGroups(a.cfg, repo)
	if err != nil {
		return 1, err
	}
	code := 0
	var failed error
	for _, group := range groups {
		answered, err := a.approveHostFilesGroup(ctx, w, group, confirm)
		code, failed = max(code, answered), errors.Join(failed, err)
		if ctx.Err() != nil {
			break
		}
	}
	return code, failed
}

func (a *app) approveHostFilesGroup(ctx context.Context, w io.Writer, review box.HostFilesReview, confirm func(string) bool) (int, error) {
	writeHostFilesReview(w, ui.For(os.Stderr), review, ui.TermWidth(os.Stderr))
	if len(review.Applicable()) == 0 {
		ui.Note("No file can be applied.")
		if review.Waiting() {
			return 0, nil
		}
		result, err := review.Dismiss(ctx)
		return hostFilesAnswered(0, result, err)
	}
	prompt := hostFilesPrompt
	if review.SessionUpdate() {
		prompt = "Apply the session’s working files, staging and commits here now?"
	}
	if review.LocalWorker() {
		prompt = "Apply the entire Git update for task " + ui.SafeInline(review.WorkerTask()) + " here when the loop resumes?"
	}
	if review.Setup() {
		prompt = "Enable these hooks on this computer?"
	}
	if kind := review.PersonalKind(); kind != "" {
		prompt = "Use these personal " + kind + " in future sessions for this project?"
	}
	if name := review.RebaseFork(); name != "" {
		prompt = "Approve this entire Git update for fork " + ui.SafeInline(name) + " when its loop resumes?"
	}
	confirmed := confirm(prompt)
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	if !confirmed {
		ui.Note("%s", hostFilesDeclined)
		result, err := review.Dismiss(ctx)
		return hostFilesAnswered(1, result, err)
	}
	return a.publishHostFiles(ctx, review)
}

// answerHostFiles is coop approve --host-files-digest <digest> with --yes or --no: it applies or
// declines the review a program showed, only while that review still has the digest.
func (a *app) answerHostFiles(ctx context.Context, repo, digest string, yes bool) (int, error) {
	groups, err := box.ReviewApprovalGroups(a.cfg, repo)
	if err != nil {
		return 1, err
	}
	review, found := box.FindApprovalGroup(groups, digest)
	switch {
	case len(groups) == 0:
		return 1, ui.CommandFailed("No file change is pending for this project, so nothing was applied", "",
			[2]string{"See the review:", "coop approve --json"})
	case !found:
		return 1, ui.CommandFailed("The proposed files have another digest, so nothing was applied", "",
			[2]string{"See the review:", "coop approve --json"})
	case !yes:
		ui.Note("%s", hostFilesDeclined)
		result, err := review.Dismiss(ctx)
		return hostFilesAnswered(0, result, err)
	}
	return a.publishHostFiles(ctx, review)
}

func (a *app) publishHostFiles(ctx context.Context, review box.HostFilesReview) (int, error) {
	result, err := review.Publish(box.WithSessionCompletions(ctx, a.finishSessionTask))
	if err == nil && review.SessionUpdate() {
		a.signSession(review.Repo, result.Session)
	}
	if review.Setup() && err == nil {
		ui.OK("Setup hooks enabled")
		result.Published = nil
	}
	if review.LocalWorker() && err == nil {
		ui.OK("Approved task %s. Resume the loop to apply the Git update here.", ui.SafeInline(review.WorkerTask()))
	}
	if name := review.RebaseFork(); name != "" && err == nil {
		ui.OK("Approved the Git update. Resume the loop for fork %s to apply it.", ui.SafeInline(name))
	}
	if review.PersonalKind() == "plugins" && len(result.Published) > 0 {
		ui.OK("Plugin folder applied")
		result.Published = nil
	}
	return hostFilesAnswered(0, result, err)
}

// hostFilesAnswered prints what an answer did, and turns a review that moved since it was read
// into the refusal a person can act on.
func hostFilesAnswered(code int, result box.HostFilesResult, err error) (int, error) {
	if len(result.Published) != 0 {
		ui.OK("Files applied: %d", len(result.Published))
		for _, path := range result.Published {
			ui.Note("  %s", ui.SafeInline(path))
		}
	}
	for _, folder := range result.Kept {
		ui.Note("  kept  %s", ui.SafeInline(folder))
	}
	// A publication that failed leaves no file of the group changed, as far as co:op could put
	// them back: one row a file says which state it is in.
	for _, path := range result.Restored {
		ui.Note("  restored      %s", ui.SafeInline(path))
	}
	for _, path := range result.Unchanged {
		ui.Note("  unchanged     %s", ui.SafeInline(path))
	}
	for _, left := range result.NotRestored {
		previous := "it did not exist before"
		if left.Previous != "" {
			previous = "previous version: " + ui.SafeInline(left.Previous)
		}
		ui.Warn("  not restored  %s  %s  (%s)", ui.SafeInline(left.Path), previous, ui.SafeInline(left.Reason))
	}
	switch {
	case errors.Is(err, box.ErrHostFilesChanged):
		return 1, ui.CommandFailed("The proposed files changed after the review, so no more files were applied", ui.SafeInline(err.Error()),
			[2]string{"Review them:", "coop approve"})
	case errors.Is(err, box.ErrHostFilesConflict):
		return 1, ui.CommandFailed("A file could not be written as reviewed", ui.SafeInline(err.Error()),
			[2]string{"Review them:", "coop approve"})
	case err != nil:
		return 1, err
	}
	return code, nil
}
