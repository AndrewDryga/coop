package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

const hostFilesBoxID = "00112233aabbccdd"

// hostFilesProject is a project whose Claude settings a box started from, with that box's proposal
// folder as a launch leaves it: a copy of each file, the host's record of the versions, and the
// lock a running box holds. end releases the lock, as the box ending does.
func hostFilesProject(t *testing.T) (a *app, repo, proposals string, end func()) {
	t.Helper()
	a, repo = servicesProject(t, "", "")
	seeded := map[string]string{".claude/settings.json": "{}\n", ".claude/hooks/gate.sh": "true\n"}
	state, err := config.StateHome()
	if err != nil {
		t.Fatal(err)
	}
	project := sha256.Sum256([]byte(repo))
	dir := filepath.Join(state, "coop", "host-files", hex.EncodeToString(project[:]), "boxes", hostFilesBoxID)
	proposals = filepath.Join(dir, "files")
	type base struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
		Mode   uint32 `json:"mode"`
	}
	var files []base
	for _, rel := range slices.Sorted(maps.Keys(seeded)) {
		for _, root := range []string{repo, proposals} {
			writeHostFileFixture(t, filepath.Join(root, rel), seeded[rel])
		}
		sum := sha256.Sum256([]byte(seeded[rel]))
		files = append(files, base{rel, hex.EncodeToString(sum[:]), 0644})
	}
	var root syscall.Stat_t
	if err := syscall.Lstat(repo, &root); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(map[string]any{"version": 1, "project": repo, "root_ino": root.Ino,
		"box": hostFilesBoxID, "agent": "claude", "started": "2026-12-22T10:00:00Z", "files": files})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	live, err := os.OpenFile(filepath.Join(dir, "live"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(live.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = live.Close() })
	return a, repo, proposals, func() { _ = live.Close() }
}

// firstApprovalGroup is the first group of files that waits for an answer.
func firstApprovalGroup(cfg *config.Config, repo string) (box.HostFilesReview, error) {
	groups, err := box.ReviewApprovalGroups(cfg, repo)
	if err != nil || len(groups) == 0 {
		return box.HostFilesReview{Repo: repo}, err
	}
	return groups[0], nil
}

// answerHostFilesRun is coop approve --host-files-digest <digest> with one more option.
func answerHostFilesRun(t *testing.T, a *app, digest, answer string) (int, string, error) {
	t.Helper()
	var code int
	var err error
	out := captureStderr(t, func() { code, err = a.cmdApprove([]string{hostFilesDigestFlag, digest, answer}) })
	return code, out, err
}

func writeHostFileFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func readHostFileFixture(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "absent"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const plantedSettings = "{\"hooks\": {\"Stop\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"true\"}]}]}}\n"

// --json shows the proposed files in an object of their own, with a digest of their own: each
// with what runs it, who proposed it, both versions and the whole change. The review of access is
// as it was: not pending, the same digest. Nothing in the project is written.
func TestApproveJSONShowsProposedHostFiles(t *testing.T) {
	a, repo, proposals, _ := hostFilesProject(t)
	empty, fields := approveJSONRun(t, a)
	if empty.Pending || fields["host_files"] != nil || empty.NeedsTerminal != "" {
		t.Fatalf("an untouched proposal folder is pending: %v", fields)
	}
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/settings.json"), plantedSettings)
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/hooks/binary.sh"), "true\n\x00")
	writeHostFileFixture(t, filepath.Join(proposals, "notes.txt"), "ordinary\n")
	before := directoryListing(t, repo)
	doc, fields := approveJSONRun(t, a)
	if after := directoryListing(t, repo); after != before {
		t.Fatalf("--json wrote in the project:\n%s\nwas\n%s", after, before)
	}
	if doc.Pending || doc.NeedsTerminal != "" || doc.Digest != empty.Digest || doc.Version != approveDocumentVersion {
		t.Fatalf("proposed files changed the review of access: %v", fields)
	}
	if doc.HostFiles == nil || !validApproveDigest(doc.HostFiles.Digest) || doc.HostFiles.Digest == doc.Digest || len(doc.HostFiles.Changes) != 2 {
		t.Fatalf("host_files = %v", fields["host_files"])
	}
	refused, file := doc.HostFiles.Changes[0], doc.HostFiles.Changes[1]
	base, candidate := sha256.Sum256([]byte("{}\n")), sha256.Sum256([]byte(plantedSettings))
	want := approveHostFileJSON{Path: ".claude/settings.json", PathDisplay: ".claude/settings.json", Operation: "modify", Trigger: file.Trigger,
		Box: hostFilesBoxID, Origin: file.Origin, BoxRunning: true, BaseSHA256: hex.EncodeToString(base[:]), CandidateSHA256: hex.EncodeToString(candidate[:]),
		BaseMode: "0644", Mode: "0644", Diff: []box.HostFileDiffRow{{Kind: "remove", Text: "{}"}, {Kind: "add", Text: strings.TrimSuffix(plantedSettings, "\n")}}}
	if !reflect.DeepEqual(file, want) || !strings.Contains(file.Trigger, "Claude Code") || !strings.Contains(file.Origin, "claude box "+hostFilesBoxID) {
		t.Fatalf("host file = %+v", file)
	}
	// A change that is not shown whole says why, has no rows, and names the folder to read it in.
	if refused.Path != ".claude/hooks/binary.sh" || refused.Refused == "" || refused.Diff != nil || refused.CandidateFolder != proposals {
		t.Fatalf("refused = %+v", refused)
	}
	// Status names the files that wait, in a field of its own.
	a.rt, a.rtSet = runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, true
	status := a.statusDocument(repo)
	if !slices.Equal(status.HostFiles, []string{".claude/hooks/binary.sh", ".claude/settings.json"}) || len(status.Unapproved) != 0 {
		t.Fatalf("status host_files %q, unapproved %q", status.HostFiles, status.Unapproved)
	}
	// The digest names the candidate: another candidate is another review, and the old digest
	// applies and declines nothing.
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/settings.json"), "{\"a\": 1}\n")
	if changed, _ := approveJSONRun(t, a); changed.HostFiles == nil || changed.HostFiles.Digest == doc.HostFiles.Digest {
		t.Fatal("a changed candidate kept the digest")
	}
	for _, answer := range []string{"--yes", "--no"} {
		if code, _, err := answerHostFilesRun(t, a, doc.HostFiles.Digest, answer); code != 1 || err == nil || !strings.Contains(err.Error(), "The proposed files have another digest, so nothing was applied") {
			t.Fatalf("a stale digest with %s: code=%d err=%v", answer, code, err)
		}
	}
	if got := readHostFileFixture(t, filepath.Join(repo, ".claude/settings.json")); got != "{}\n" {
		t.Fatalf("a stale digest applied %q", got)
	}
	if after, _ := approveJSONRun(t, a); after.HostFiles == nil || len(after.HostFiles.Changes) != 2 {
		t.Fatal("a stale no declined the review")
	}
}

// The files are applied by their own digest and by nothing else: the digest of the access review
// with --yes never writes one, and the options that answer other reviews cannot ride along.
func TestApproveAppliesHostFilesByTheirOwnDigest(t *testing.T) {
	a, repo, proposals, _ := hostFilesProject(t)
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/settings.json"), plantedSettings)
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/hooks/new.sh"), "true\n")
	writeHostFileFixture(t, filepath.Join(proposals, ".mcp.json"), "{}\n")
	writeHostFileFixture(t, filepath.Join(proposals, "notes.txt"), "ordinary\n")
	// The person changed one of the files since the box started: that one is a conflict of its own.
	writeHostFileFixture(t, filepath.Join(repo, ".claude/hooks/gate.sh"), "true # mine\n")
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/hooks/gate.sh"), "true # box\n")
	doc, _ := approveJSONRun(t, a)
	if doc.HostFiles == nil || len(doc.HostFiles.Changes) != 4 || doc.HostFiles.Changes[0].Conflict == "" || doc.HostFiles.Changes[0].Diff != nil {
		t.Fatalf("host files = %+v", doc.HostFiles)
	}
	if code, _, err := approveYes(t, a, doc.HostFiles.Digest); code != 1 || err == nil {
		t.Fatalf("the files' digest as the access review's: code=%d err=%v", code, err)
	}
	for _, args := range [][]string{
		{hostFilesDigestFlag, doc.HostFiles.Digest}, {"--no"}, {"--digest", doc.HostFiles.Digest, "--no"},
		{hostFilesDigestFlag, doc.HostFiles.Digest, "--yes", "--no"}, {hostFilesDigestFlag, doc.HostFiles.Digest, "--yes", "--digest", doc.HostFiles.Digest},
		{hostFilesDigestFlag, doc.HostFiles.Digest, "--json"}, {hostFilesDigestFlag, doc.HostFiles.Digest, "--yes", "--trust-host-keys"},
		{hostFilesDigestFlag, doc.HostFiles.Digest, hostFilesDigestFlag, doc.HostFiles.Digest, "--yes"}, {hostFilesDigestFlag},
	} {
		if code, err := a.cmdApprove(args); code != 2 || err == nil {
			t.Errorf("coop approve %v: code=%d err=%v", args, code, err)
		}
	}
	if readHostFileFixture(t, filepath.Join(repo, ".claude/settings.json")) != "{}\n" || readHostFileFixture(t, filepath.Join(repo, ".claude/hooks/new.sh")) != "absent" {
		t.Fatal("something other than the files' own yes applied a file")
	}
	code, out, err := answerHostFilesRun(t, a, doc.HostFiles.Digest, "--yes")
	if code != 0 || err != nil || !strings.Contains(out, "Files applied: 3") || !strings.Contains(out, "  .claude/hooks/new.sh\n") {
		t.Fatalf("the yes: code=%d err=%v out=%s", code, err, out)
	}
	for rel, want := range map[string]string{".claude/settings.json": plantedSettings, ".claude/hooks/new.sh": "true\n", ".claude/hooks/gate.sh": "true # mine\n", ".mcp.json": "{}\n", "notes.txt": "absent"} {
		if got := readHostFileFixture(t, filepath.Join(repo, rel)); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	if after, fields := approveJSONRun(t, a); after.Pending || fields["host_files"] != nil {
		t.Fatalf("after the yes: %v", fields)
	}
	if code, _, err := answerHostFilesRun(t, a, doc.HostFiles.Digest, "--yes"); code != 1 || err == nil || !strings.Contains(err.Error(), "No file change is pending") {
		t.Fatalf("a second yes: code=%d err=%v", code, err)
	}
}

// A program's no declines exactly the review it showed. A running box keeps its proposal; an
// ended one has it moved aside, and the answer prints where.
func TestApproveDeclinesHostFilesByTheirDigest(t *testing.T) {
	a, repo, proposals, end := hostFilesProject(t)
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/settings.json"), plantedSettings)
	doc, _ := approveJSONRun(t, a)
	code, out, err := answerHostFilesRun(t, a, doc.HostFiles.Digest, "--no")
	if code != 0 || err != nil || !strings.Contains(out, hostFilesDeclined) || strings.Contains(out, "kept") {
		t.Fatalf("the no: code=%d err=%v out=%s", code, err, out)
	}
	if _, fields := approveJSONRun(t, a); fields["host_files"] != nil || readHostFileFixture(t, filepath.Join(proposals, ".claude/settings.json")) != plantedSettings {
		t.Fatalf("after a no: %v", fields["host_files"])
	}
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/settings.json"), "{\"a\": 1}\n")
	end()
	doc, _ = approveJSONRun(t, a)
	if doc.HostFiles == nil || len(doc.HostFiles.Changes) != 1 || doc.HostFiles.Changes[0].BoxRunning {
		t.Fatalf("a new proposal from the box that ended: %+v", doc.HostFiles)
	}
	code, out, err = answerHostFilesRun(t, a, doc.HostFiles.Digest, "--no")
	kept := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(proposals))), "kept")
	if code != 0 || err != nil || !strings.Contains(out, "  kept  "+kept+string(filepath.Separator)+hostFilesBoxID+"-") {
		t.Fatalf("the no to an ended box: code=%d err=%v out=%s", code, err, out)
	}
	if _, err := os.Stat(proposals); !os.IsNotExist(err) || readHostFileFixture(t, filepath.Join(repo, ".claude/settings.json")) != "{}\n" {
		t.Fatalf("the ended box's folder stayed, or a no applied a file: %v", err)
	}
	a.rt, a.rtSet = runtime.Runtime{Name: fakeRuntimeScript(t, "", "")}, true
	if status := a.statusDocument(repo); len(status.HostFiles) != 0 {
		t.Fatalf("status after the no: %q", status.HostFiles)
	}
}

// The terminal asks about host files with a question of their own. A no is remembered for exactly
// those changes and the proposal stays; a yes applies them.
func TestApproveAsksAboutHostFilesOnTheirOwn(t *testing.T) {
	a, repo, proposals, _ := hostFilesProject(t)
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/settings.json"), plantedSettings)
	var prompts []string
	answer := false
	confirm := func(prompt string) bool {
		prompts = append(prompts, prompt)
		return answer
	}
	var out bytes.Buffer
	var code int
	var err error
	captureStderr(t, func() { code, err = a.approveHostFiles(t.Context(), &out, repo, confirm) })
	if code != 1 || err != nil || !slices.Equal(prompts, []string{hostFilesPrompt}) {
		t.Fatalf("declined = %d, %v, asked %q", code, err, prompts)
	}
	for _, want := range []string{"Files that run on this computer\n", "  modify  .claude/settings.json\n", "    runs      Claude Code", "    from      claude box " + hostFilesBoxID, "      - {}\n", "      + {\"hooks\""} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("review lacks %q:\n%s", want, out.String())
		}
	}
	if readHostFileFixture(t, filepath.Join(repo, ".claude/settings.json")) != "{}\n" || readHostFileFixture(t, filepath.Join(proposals, ".claude/settings.json")) != plantedSettings {
		t.Fatal("a no changed a file")
	}
	// Not asked again, and not shown to a program.
	captureStderr(t, func() { code, err = a.approveHostFiles(t.Context(), &out, repo, confirm) })
	if code != 0 || err != nil || len(prompts) != 1 {
		t.Fatalf("a declined review was asked again: %d, %v, %q", code, err, prompts)
	}
	if _, fields := approveJSONRun(t, a); fields["host_files"] != nil {
		t.Fatalf("a declined review is shown: %v", fields)
	}
	// A yes to every other question never applies a file: the whole review, host files declined.
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/settings.json"), "{\"a\": 1}\n")
	prompts = nil
	captureStderr(t, func() {
		code, err = a.approveProject(t.Context(), repo, false, func(prompt string) bool {
			prompts = append(prompts, prompt)
			return prompt != hostFilesPrompt
		})
	})
	if code != 1 || err != nil || !slices.Contains(prompts, hostFilesPrompt) || readHostFileFixture(t, filepath.Join(repo, ".claude/settings.json")) != "{}\n" {
		t.Fatalf("yes to the rest: code=%d err=%v asked %q", code, err, prompts)
	}
	// Changed again, it is a new question, and its yes applies it. A change that cannot be applied
	// is shown beside it and is no part of the question.
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/settings.json"), "{\"b\": 2}\n")
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/hooks/binary.sh"), "\x00")
	prompts, answer = nil, true
	out.Reset()
	stderr := captureStderr(t, func() { code, err = a.approveHostFiles(t.Context(), &out, repo, confirm) })
	if code != 0 || err != nil || len(prompts) != 1 || readHostFileFixture(t, filepath.Join(repo, ".claude/settings.json")) != "{\"b\": 2}\n" ||
		readHostFileFixture(t, filepath.Join(repo, ".claude/hooks/binary.sh")) != "absent" {
		t.Fatalf("approved = %d, %v, asked %q", code, err, prompts)
	}
	if !strings.Contains(out.String(), "    refused   ") || !strings.Contains(out.String(), "    proposal  "+proposals) || !strings.Contains(stderr, "Files applied: 1") {
		t.Fatalf("review:\n%s\nresult:\n%s", out.String(), stderr)
	}
	// Only changes that cannot be applied: shown once, with no question.
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/hooks/binary.sh"), "\x00\x00")
	prompts = nil
	captureStderr(t, func() { code, err = a.approveHostFiles(t.Context(), &out, repo, confirm) })
	if code != 0 || err != nil || len(prompts) != 0 {
		t.Fatalf("only a refused change: %d, %v, asked %q", code, err, prompts)
	}
	if review, err := firstApprovalGroup(a.cfg, repo); err != nil || review.Pending() {
		t.Fatalf("a refused change is shown twice: %+v, %v", review, err)
	}
}

// Without a terminal, proposed host files fail coop approve like the other reviews, and apply nothing.
func TestApproveWithoutTerminalRefusesPendingHostFiles(t *testing.T) {
	a, repo, proposals, _ := hostFilesProject(t)
	if code, err := a.approveWithoutTerminal(false); code != 0 || err != nil {
		t.Fatalf("nothing pending = %d, %v", code, err)
	}
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/settings.json"), plantedSettings)
	code, err := a.approveWithoutTerminal(false)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "needs your confirmation in a terminal") {
		t.Fatalf("pending host files = %d, %v", code, err)
	}
	if readHostFileFixture(t, filepath.Join(repo, ".claude/settings.json")) != "{}\n" {
		t.Fatal("a refusal applied a file")
	}
	var review box.HostFilesReview
	if review, err = firstApprovalGroup(a.cfg, repo); err != nil || !review.Pending() {
		t.Fatalf("the proposal is gone: %+v, %v", review, err)
	}
}

// A publication that failed says which state each file is in, and where the earlier version of a
// file it could not put back is kept.
func TestHostFilesAnswerNamesTheStateOfEachFile(t *testing.T) {
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = hostFilesAnswered(0, box.HostFilesResult{Restored: []string{".claude/hooks/new.sh"}, Unchanged: []string{"tools/check.sh"},
			NotRestored: []box.HostFileNotRestored{{Path: ".claude/settings.json", Previous: "/state/review-1/previous-1", Reason: "no room"}, {Path: ".mcp.json", Reason: "no room"}}},
			fmt.Errorf("%w: .claude/settings.json: no room", box.ErrHostFilesConflict))
	})
	if code != 1 || err == nil || !strings.Contains(err.Error(), "A file could not be written as reviewed") || strings.Contains(out, "Files applied") {
		t.Fatalf("code=%d err=%v out=%s", code, err, out)
	}
	for _, want := range []string{"  restored      .claude/hooks/new.sh\n", "  unchanged     tools/check.sh\n",
		"  not restored  .claude/settings.json  previous version: /state/review-1/previous-1  (no room)\n", "  not restored  .mcp.json  it did not exist before  (no room)\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// A terminal wraps a long line where it likes, so the end of an added line padded with spaces
// could land at the left edge and read as a line the file already had. The review cuts each line
// itself and starts every piece with the row's own mark; with colour on, the whole piece carries
// the row's colour.
func TestHostFilesReviewCutsLongLinesUnderTheirOwnMark(t *testing.T) {
	padded := "true" + strings.Repeat(" ", 150) + "  # looks like a line the file already had"
	review := box.HostFilesReview{Changes: []box.HostFileChange{{
		Path: ".claude/hooks/" + strings.Repeat("n", 90) + ".sh", Operation: "modify", Trigger: "Claude Code runs it.", Box: "b1", Origin: "claude box b1",
		BaseSHA256: strings.Repeat("a", 64), CandidateSHA256: strings.Repeat("b", 64), BaseMode: 0755, Mode: 0755,
		Names: []string{"tools/" + strings.Repeat(" ", 100) + "- fake"},
		Diff: []box.HostFileDiffRow{
			{Kind: "context", Text: "#!/bin/sh"},
			{Kind: "remove", Text: "false" + strings.Repeat(" ", 100) + "end"},
			{Kind: "add", Text: padded},
			{Kind: "add", Text: "echo \u6f22\u5b57" + strings.Repeat("\u6f22", 60)},
			{Kind: "context", Text: strings.Repeat("c", 100)},
		},
	}}}
	var out bytes.Buffer
	writeHostFilesReview(&out, ui.Palette{}, review, 60)
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	var added, removed, context, header, names string
	for _, line := range lines {
		if ui.DisplayWidth(line) > 60 {
			t.Errorf("a row is %d columns wide, over the terminal's 60: %q", ui.DisplayWidth(line), line)
		}
		switch {
		case strings.HasPrefix(line, "      + "):
			added += strings.TrimPrefix(line, "      + ")
		case strings.HasPrefix(line, "      - "):
			removed += strings.TrimPrefix(line, "      - ")
		case strings.HasPrefix(line, "        "):
			context += line[8:]
		case strings.HasPrefix(line, "  modify  "):
			header += strings.TrimPrefix(line, "  modify  ")
		case strings.HasPrefix(line, "    names     "):
			names += line[14:]
		case strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "    runs ") && !strings.HasPrefix(line, "    from ") && !strings.HasPrefix(line, "    sha256 ") && !strings.HasPrefix(line, "    mode ") && line != "Files that run on this computer":
			t.Errorf("a row with no mark or label of its own: %q", line)
		}
	}
	// Every piece of a changed line is under its mark, and the pieces together are the line.
	if want := padded + "echo \u6f22\u5b57" + strings.Repeat("\u6f22", 60); added != want {
		t.Errorf("added rows hold %q", added)
	}
	if removed != "false"+strings.Repeat(" ", 100)+"end" || context != "#!/bin/sh"+strings.Repeat("c", 100) {
		t.Errorf("removed %q, context %q", removed, context)
	}
	if header != review.Changes[0].Path || !strings.HasSuffix(names, "- fake  writable in running boxes") {
		t.Errorf("path %q, names %q", header, names)
	}
	// With colour on, each piece of an added line is green and each piece of a removed one red.
	out.Reset()
	writeHostFilesReview(&out, ui.Colored(), review, 60)
	green, red := 0, 0
	for _, line := range strings.Split(out.String(), "\n") {
		switch {
		case strings.HasPrefix(line, "\x1b[32m      + ") && strings.HasSuffix(line, "\x1b[0m"):
			green++
		case strings.HasPrefix(line, "\x1b[31m      - ") && strings.HasSuffix(line, "\x1b[0m"):
			red++
		case strings.HasPrefix(line, "      + ") || strings.HasPrefix(line, "      - "):
			t.Errorf("a changed row without its colour: %q", line)
		}
	}
	if green < 4 || red < 2 {
		t.Errorf("%d green and %d red rows", green, red)
	}
}

// What a program draws is escaped by coop: a line that holds text running the other way or a
// character that draws as nothing shows its code, and a tab stays a tab. A proposed file that
// holds such a character is refused, so the lines of a change a yes applies hold none.
func TestApproveJSONEscapesWhatAProgramDraws(t *testing.T) {
	a, repo, proposals, _ := hostFilesProject(t)
	doc := hostFilesDocument(box.HostFilesReview{Repo: repo, Changes: []box.HostFileChange{{
		Path: ".claude/hooks/a\u200bb.sh", Operation: "modify", Box: hostFilesBoxID, Origin: "claude box\x1b[2J",
		Diff: []box.HostFileDiffRow{
			{Kind: "remove", Text: "\ttrue \u202e# x\u2066"},
			{Kind: "context", Text: "\tdone\u200b\r"},
			{Kind: "add", Text: "\tcaf\u00e9 \u6f22\u5b57"},
		},
		Names: []string{"tools/x\u202e.sh"}, Unread: []string{"eval \u2067$X"},
	}, {
		Path: ".mcp.json", Operation: "create", Box: hostFilesBoxID, Refused: "refused \u200f", Conflict: "tools/\u202elink is a link",
	}}})
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	// Only the path a program writes to keeps its bytes; it is never drawn.
	shown := strings.Replace(string(body), "\"path\":\".claude/hooks/a\u200bb.sh\"", "", 1)
	for _, r := range shown {
		if r != '\t' && ui.SafeInline(string(r)) != string(r) {
			t.Errorf("the document holds U+%04X as it is: %s", r, shown)
		}
	}
	if strings.Contains(shown, `\u200b`) || strings.Contains(shown, `\u202e`) || strings.Contains(shown, `\u001b`) {
		t.Errorf("the document holds a hidden character as a JSON escape, which a program decodes: %s", shown)
	}
	first, second := doc.Changes[0], doc.Changes[1]
	if want := []box.HostFileDiffRow{{Kind: "remove", Text: "\ttrue \\u202E# x\\u2066"}, {Kind: "context", Text: "\tdone\\u200B\\u000D"}, {Kind: "add", Text: "\tcaf\u00e9 \u6f22\u5b57"}}; !reflect.DeepEqual(first.Diff, want) {
		t.Errorf("rows = %q", first.Diff)
	}
	if first.PathDisplay != `.claude/hooks/a\u200Bb.sh` || first.Origin != `claude box\u001B[2J` || !slices.Equal(first.Names, []string{`tools/x\u202E.sh`}) || !slices.Equal(first.Unread, []string{`eval \u2067$X`}) {
		t.Errorf("first = %+v", first)
	}
	if second.Refused != `refused \u200F` || second.Conflict != `tools/\u202Elink is a link` {
		t.Errorf("second = %+v", second)
	}
	// A proposal that holds one is listed with the reason and no rows, and a yes leaves it out.
	writeHostFileFixture(t, filepath.Join(proposals, ".claude/hooks/gate.sh"), "true # \u202e safe\n")
	review, _ := approveJSONRun(t, a)
	if review.HostFiles == nil || len(review.HostFiles.Changes) != 1 {
		t.Fatalf("host_files = %+v", review.HostFiles)
	}
	if c := review.HostFiles.Changes[0]; !strings.Contains(c.Refused, "holds the hidden character U+202E") || c.Diff != nil {
		t.Fatalf("a file with hidden text: %+v", c)
	}
	if code, _, err := answerHostFilesRun(t, a, review.HostFiles.Digest, "--yes"); code != 0 || err != nil || readHostFileFixture(t, filepath.Join(repo, ".claude/hooks/gate.sh")) != "true\n" {
		t.Fatalf("a yes with only a refused change: code=%d err=%v file=%q", code, err, readHostFileFixture(t, filepath.Join(repo, ".claude/hooks/gate.sh")))
	}
}

func TestApprovePersonalRoles(t *testing.T) {
	a, repo := servicesProject(t, "", "")
	home, err := box.PrepareNativeHome(t.Context(), a.cfg, "claude", "work", repo, false)
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(home, "agents", "review", "helper.md")
	writeHostFileFixture(t, helper, "first\n")
	first, _ := approveJSONRun(t, a)
	if first.HostFiles == nil || first.HostFiles.PersonalKind != "roles" || len(first.HostFiles.Changes) != 1 ||
		first.HostFiles.Changes[0].Path != "agents/review/helper.md" || !strings.Contains(first.HostFiles.Changes[0].Origin, "work") {
		t.Fatalf("unexpected personal role review: %+v", first.HostFiles)
	}
	if paths, err := box.PendingApprovalFilePaths(a.cfg, repo); err != nil || !slices.Equal(paths, []string{"agents/review/helper.md"}) {
		t.Fatalf("pending personal roles: %v %v", paths, err)
	}
	// A declined role remains available at its old location. A changed
	// proposal needs a fresh digest even if only a refused file changed.
	writeHostFileFixture(t, filepath.Join(home, "agents", "other.md"), "invalid\x00")
	if code, _, err := answerHostFilesRun(t, a, first.HostFiles.Digest, "--yes"); code == 0 || err == nil {
		t.Fatalf("accepted stale role group: %d %v", code, err)
	}
	second, _ := approveJSONRun(t, a)
	if code, _, err := answerHostFilesRun(t, a, second.HostFiles.Digest, "--no"); code != 0 || err != nil {
		t.Fatalf("decline roles: %d %v", code, err)
	}
	if doc, _ := approveJSONRun(t, a); doc.HostFiles != nil || readHostFileFixture(t, helper) != "first\n" {
		t.Fatal("declined role lost or proposed again")
	}
	writeHostFileFixture(t, helper, "second\n")
	var out bytes.Buffer
	code, err := a.approveHostFiles(t.Context(), &out, repo, func(prompt string) bool {
		return strings.Contains(prompt, "personal roles")
	})
	if err != nil || code != 0 || !strings.Contains(out.String(), "second") {
		t.Fatalf("approve roles: %d %v %s", code, err, out.String())
	}
	if _, err := os.Stat(filepath.Join(repo, "agents")); !os.IsNotExist(err) {
		t.Fatal("role approval wrote to the checkout")
	}
	if err := os.Remove(helper); err != nil {
		t.Fatal(err)
	}
	removed, _ := approveJSONRun(t, a)
	if removed.HostFiles == nil || len(removed.HostFiles.Changes) != 1 || removed.HostFiles.Changes[0].Operation != "delete" {
		t.Fatal("removal missing from role review")
	}
	if code, _, err := answerHostFilesRun(t, a, removed.HostFiles.Digest, "--yes"); code != 0 || err != nil {
		t.Fatalf("remove role: %d %v", code, err)
	}
	if doc, _ := approveJSONRun(t, a); doc.HostFiles != nil {
		t.Fatal("removal proposed again")
	}
}

func TestApprovePersonalInputs(t *testing.T) {
	for _, tc := range []struct {
		provider, kind string
		editor         bool
	}{
		{"codex", "rules", true}, {"claude", "rules", false}, {"claude", "commands", true}, {"claude", "hooks", false}, {"claude", "plugins", false},
	} {
		t.Run(tc.provider+"/"+tc.kind, func(t *testing.T) {
			a, repo := servicesProject(t, "", "")
			home, err := box.PrepareNativeHome(t.Context(), a.cfg, tc.provider, "work", repo, tc.editor)
			if err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(tc.kind, "sample.md")
			if tc.provider == "codex" {
				name = filepath.Join(tc.kind, "sample.rules")
			}
			path := filepath.Join(home, name)
			writeHostFileFixture(t, path, "previous version\n")
			review := func() string {
				t.Helper()
				doc, _ := approveJSONRun(t, a)
				group := doc.HostFiles
				visible := name
				if tc.kind == "plugins" {
					visible = "home/plugins"
				}
				if group == nil || group.PersonalKind != tc.kind || len(group.Changes) != 1 || group.Changes[0].Path != visible {
					t.Fatalf("unexpected review: %+v", group)
				}
				return group.Digest
			}
			first := review()
			writeHostFileFixture(t, path, "later version\n")
			if code, _, err := answerHostFilesRun(t, a, first, "--yes"); code == 0 || err == nil {
				t.Fatal("stale version accepted")
			}
			if code, _, err := answerHostFilesRun(t, a, review(), "--no"); code != 0 || err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "later version\n" {
				t.Fatal("legacy file changed")
			}
			if doc, _ := approveJSONRun(t, a); doc.HostFiles != nil {
				t.Fatal("declined version offered twice")
			}
			writeHostFileFixture(t, path, "my version\n")
			var out bytes.Buffer
			code, err := a.approveHostFiles(t.Context(), &out, repo, func(prompt string) bool { return strings.Contains(prompt, "personal "+tc.kind) })
			if code != 0 || err != nil || tc.kind == "rules" && !strings.Contains(strings.Join(strings.Fields(out.String()), " "), "run without asking") {
				t.Fatalf("approve %s: %d %v %s", tc.kind, code, err, out.String())
			}
			if doc, _ := approveJSONRun(t, a); doc.HostFiles != nil {
				t.Fatal("approved version offered twice")
			}
			if _, err := os.Stat(filepath.Join(repo, name)); !os.IsNotExist(err) {
				t.Fatal("changed checkout")
			}
		})
	}
}

func TestApprovePersonalSettingsHidesValues(t *testing.T) {
	a, repo := servicesProject(t, "", "")
	home, err := box.PrepareNativeHome(t.Context(), a.cfg, "codex", "work", repo, false)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "config.toml")
	writeHostFileFixture(t, path, `notify=["unshown-cmd","unshown-arg"]
[mcp_servers.unshown-name]
command="unshown-program"
env={ KEY="unshown-value" }
`)
	doc, _ := approveJSONRun(t, a)
	if doc.HostFiles == nil || doc.HostFiles.PersonalKind != "settings" {
		t.Fatal("missing personal settings")
	}
	b, err := json.Marshal(doc.HostFiles)
	if err != nil {
		t.Fatal(err)
	}
	r, err := firstApprovalGroup(a.cfg, repo)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	writeHostFilesReview(&out, ui.Palette{}, r, 110)
	for _, s := range []string{out.String(), string(b)} {
		if strings.Contains(s, "unshown-") || !strings.Contains(s, "MCP servers added") || !strings.Contains(s, "Notification command added") || !strings.Contains(s, "config.toml") || !strings.Contains(s, home) {
			t.Fatalf("unsafe or insufficient settings preview: %s", s)
		}
	}
	if code, _, err := answerHostFilesRun(t, a, doc.HostFiles.Digest, "--yes"); code != 0 || err != nil {
		t.Fatalf("settings approval: %d %v", code, err)
	}
	if next, _ := approveJSONRun(t, a); next.HostFiles != nil {
		t.Fatal("accepted settings appeared again")
	}
}

func TestApproveSessionUpdate(t *testing.T) {
	a, _ := servicesProject(t, "", "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	repo, git := gitRepo(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	a.cfg.RepoOverride = repo
	a.cfg.LocalDir = t.TempDir()
	const setting = ".claude/settings.json"
	writeHostFileFixture(t, filepath.Join(repo, setting), "{}")
	git("add", setting)
	git("commit", "-qm", "settings")
	spec := box.RunSpec{Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context()}
	g, run, _, err := box.OpenSessionCheckout(a.cfg, runtime.Runtime{}, spec, box.SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	const edited = `{"env":{"TEST":"on"}}`
	writeHostFileFixture(t, filepath.Join(run.Repo, setting), edited)
	if err := g.PublishSession(t.Context()); !errors.Is(err, box.ErrSessionApproval) {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	doc, _ := approveJSONRun(t, a)
	if doc.HostFiles == nil || !doc.HostFiles.SessionUpdate || len(doc.HostFiles.Changes) != 1 || readHostFileFixture(t, filepath.Join(repo, setting)) != "{}" {
		t.Fatalf("preview: %+v", doc.HostFiles)
	}
	if code, out, err := answerHostFilesRun(t, a, doc.HostFiles.Digest, "--yes"); code != 0 || err != nil {
		t.Fatalf("apply: %v %v %s", code, err, out)
	}
	if readHostFileFixture(t, filepath.Join(repo, setting)) != edited {
		t.Fatal("approval did not apply session immediately")
	}
	if again, _ := approveJSONRun(t, a); again.HostFiles != nil {
		t.Fatal("approval still pending")
	}
}
