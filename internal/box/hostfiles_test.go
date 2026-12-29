package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"golang.org/x/sys/unix"
)

const proposalSettings = `{"hooks": {"PreToolUse": [{"hooks": [
	{"type": "command", "command": ".claude/hooks/commit-gate.sh"},
	{"type": "command", "command": "bash tools/check.sh"},
	{"type": "command", "command": "./tools/sign.pem"}
]}]}}
`

// hostFilesFixture is a project with Claude settings, a hook and a script the settings name, and
// a state folder of its own. It returns the project and a function that starts a box's proposals.
func hostFilesFixture(t *testing.T) (string, func() *hostFilesBox) {
	t.Helper()
	pinHome(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, err := filepath.EvalSymlinks(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, ".claude/settings.json", proposalSettings, 0644)
	putHostFile(t, repo, ".claude/hooks/commit-gate.sh", "true\n", 0755)
	putHostFile(t, repo, ".claude/skills/review/SKILL.md", "x\n", 0644)
	putHostFile(t, repo, "tools/check.sh", "true\n", 0755)
	putHostFile(t, repo, "tools/sign.pem", "host secret\n", 0600) // hidden from boxes by its name
	return repo, func() *hostFilesBox {
		t.Helper()
		snapshot, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		box, err := prepareHostFiles(t.Context(), repo, snapshot, "claude", "fix-the-gate")
		if err != nil || box == nil {
			t.Fatalf("prepareHostFiles = %v, %v", box, err)
		}
		t.Cleanup(box.close)
		return box
	}
}

func hostFileReview(t *testing.T, repo string) HostFilesReview {
	t.Helper()
	review, err := ReviewHostFiles(repo)
	if err != nil {
		t.Fatal(err)
	}
	return review
}

func hostFileOperations(review HostFilesReview) []string {
	var rows []string
	for _, c := range review.Changes {
		row := c.Operation + " " + c.Path
		if c.Refused != "" {
			row += " refused"
		}
		if c.Conflict != "" {
			row += " conflict"
		}
		if c.Applied {
			row += " applied"
		}
		if !c.Running {
			row += " ended"
		}
		rows = append(rows, row)
	}
	return rows
}

func hostFileBody(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "absent"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A box starts with a copy of each protected file, in a folder under co:op's state that is not in
// the project, and the host records the version each copy came from where the box cannot write. A
// file the box may not read is not copied.
func TestHostFilesAreSeededWithAHostOnlyRecord(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	state, _ := config.StateHome()
	if !strings.HasPrefix(box.Source(), filepath.Join(state, "coop", "host-files")+string(filepath.Separator)) || strings.HasPrefix(box.Source(), repo) {
		t.Fatalf("proposal folder = %s", box.Source())
	}
	for rel, mode := range map[string]fs.FileMode{".claude/settings.json": 0644, ".claude/hooks/commit-gate.sh": 0755, "tools/check.sh": 0755} {
		info, err := os.Stat(filepath.Join(box.Source(), rel))
		if err != nil || info.Mode().Perm() != mode || hostFileBody(t, filepath.Join(box.Source(), rel)) != hostFileBody(t, filepath.Join(repo, rel)) {
			t.Errorf("seeded %s = %v, %v", rel, info, err)
		}
	}
	for _, rel := range []string{".claude/skills", "tools/sign.pem"} {
		if _, err := os.Lstat(filepath.Join(box.Source(), rel)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was seeded: %v", rel, err)
		}
	}
	manifest, err := readHostFilesManifest(repo, box.home, box.id)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, file := range manifest.Files {
		paths = append(paths, file.Path)
		if len(file.SHA256) != 64 || file.Mode == 0 || file.ModTime == 0 {
			t.Errorf("base = %+v", file)
		}
	}
	if want := []string{".claude/hooks/commit-gate.sh", ".claude/settings.json", "tools/check.sh"}; !slices.Equal(paths, want) {
		t.Fatalf("manifest files = %v", paths)
	}
	if !slices.Equal(manifest.Protected, []string{"tools/check.sh"}) || !slices.Equal(manifest.Hidden, []string{"tools/sign.pem"}) ||
		manifest.Agent != "claude" || manifest.Task != "fix-the-gate" || manifest.RootIno == 0 {
		t.Fatalf("manifest = %+v", manifest)
	}
	// The record is beside the mounted folder, never inside it.
	if rel, err := filepath.Rel(box.Source(), filepath.Join(box.home, "boxes", box.id, "manifest.json")); err != nil || !strings.HasPrefix(rel, "..") {
		t.Fatalf("the manifest is inside the box's folder: %s", rel)
	}
	if review := hostFileReview(t, repo); review.Pending() {
		t.Fatalf("a fresh folder proposes %v", hostFileOperations(review))
	}
	// A box that proposed nothing leaves nothing behind.
	box.close()
	if _, err := os.Stat(filepath.Dir(box.Source())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an idle box's folder stayed: %v", err)
	}
	// A launch that protected none of these files, as in a fork, gets no folder.
	if none, err := prepareHostFiles(t.Context(), repo, &filesystemSnapshot{}, "claude", ""); none != nil || err != nil {
		t.Fatalf("a launch without the protection got %v, %v", none, err)
	}
}

// The mounted folder is admitted by its exact path and nothing around it.
func TestHostFilesFolderIsTheOnlyStateSourceAdmitted(t *testing.T) {
	_, start := hostFilesFixture(t)
	box := start()
	spec := RunSpec{Repo: t.TempDir(), hostFilesDir: box.Source()}
	allow, err := protectRunPrivateState(&config.Config{}, spec, authorityMountAllowlist{})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{box.Source(): true, filepath.Dir(box.Source()): false, box.home: false, filepath.Join(box.home, "boxes", box.id, "manifest.json"): false} {
		err := validateAuthorityMounts(context.Background(), spec, []string{"-v", path + ":/host"}, "", nil, allow)
		if (err == nil) != want {
			t.Errorf("mount %q = %v, want allowed=%v", path, err, want)
		}
	}
	options := assembleOptions(&config.Config{HomeInBox: "/home/node"}, false, spec, nil, "", "", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	if joined := strings.Join(options, " "); !strings.Contains(joined, box.Source()) || !strings.Contains(joined, HostFilesPath) {
		t.Fatalf("the box does not get its proposal folder: %s", joined)
	}
	spec.hostFilesDir = ""
	options = assembleOptions(&config.Config{HomeInBox: "/home/node"}, false, spec, nil, "", "", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	if strings.Contains(strings.Join(options, " "), HostFilesPath) {
		t.Fatal("a box without proposals got the folder")
	}
	if !strings.Contains(hostFilesNoteFor(nil), HostFilesPath+"/.claude/settings.json") || !strings.Contains(hostFilesNoteFor(nil), "the owner reviews the change in co:op") || strings.Contains(hostFilesNoteFor(nil), "terminal") {
		t.Fatal("the agent is not told how to change a host file")
	}
}

// Only a protected path that differs from the version the box started from is a pending change.
// A change co:op cannot show whole and exactly is refused, never applied unseen: a link, a file
// that is too large or no text, a line too long, a hidden file. Anything else is ignored.
func TestHostFileProposalsAreJudgedAgainstTheSeededVersion(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	files := box.Source()
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("outside secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	planted := `{"hooks": [{"command": "./tools/other.sh && bash tools/check.sh"}, {"command": "python3 -m tool"}]}` + "\n"
	putHostFile(t, files, ".claude/settings.json", planted, 0644)
	putHostFile(t, files, ".claude/hooks/new.sh", "true\n", 0755)
	putHostFile(t, files, ".claude/hooks/big.sh", strings.Repeat("#", maxHostFileBytes+1), 0755)
	putHostFile(t, files, ".claude/hooks/binary.sh", "true\n\x00\xff", 0755)
	putHostFile(t, files, ".claude/hooks/long-line.sh", "true # "+strings.Repeat("x", maxHostFileLineBytes)+"\n", 0755)
	putHostFile(t, files, ".claude/hooks/many-lines.sh", strings.Repeat("true\n", maxHostFileDiffLines+1), 0755)
	putHostFile(t, files, ".claude/skills/review/SKILL.md", "ordinary\n", 0644)
	putHostFile(t, files, ".mcp.json", "{\"mcpServers\": {}}", 0644)
	putHostFile(t, files, "notes.txt", "ordinary\n", 0644)
	putHostFile(t, files, "tools/other.sh", "true\n", 0755)
	putHostFile(t, files, "tools/sign.pem", "mine\n", 0600)
	if err := os.Remove(filepath.Join(files, ".claude/hooks/commit-gate.sh")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(files, "tools/check.sh"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(files, ".claude/settings.local.json")); err != nil {
		t.Fatal(err)
	}
	review := hostFileReview(t, repo)
	want := []string{
		"modify .claude/hooks/big.sh refused", "modify .claude/hooks/binary.sh refused", "delete .claude/hooks/commit-gate.sh",
		"create .claude/hooks/long-line.sh refused", "create .claude/hooks/many-lines.sh refused", "create .claude/hooks/new.sh",
		"modify .claude/settings.json conflict", "create .claude/settings.local.json refused", "create .mcp.json", "mode tools/check.sh conflict", "create tools/sign.pem refused",
	}
	// Unseeded files are creations whatever is wrong with them.
	want[0], want[1] = "create .claude/hooks/big.sh refused", "create .claude/hooks/binary.sh refused"
	if got := hostFileOperations(review); !slices.Equal(got, want) {
		t.Fatalf("changes:\n got %q\nwant %q", got, want)
	}
	body, _ := json.Marshal(review)
	if strings.Contains(string(body), "outside secret") || strings.Contains(string(body), "host secret") {
		t.Fatal("a link in the proposal folder, or a hidden file, was read into the review")
	}
	row := func(kind, text string) HostFileDiffRow { return HostFileDiffRow{Kind: kind, Text: text} }
	for _, change := range review.Changes {
		if change.Trigger == "" || change.Box != box.id || !change.Running || !strings.Contains(change.Origin, "claude box "+box.id+", task fix-the-gate") {
			t.Errorf("%s: trigger %q, origin %q", change.Path, change.Trigger, change.Origin)
		}
		if (change.Refused != "") != (len(change.Diff) == 0 && change.Operation != "delete") {
			t.Errorf("%s: refused %q with %d rows", change.Path, change.Refused, len(change.Diff))
		}
		switch change.Path {
		case ".claude/settings.json":
			// Every line of the old and the new version, exactly; what the new settings run that
			// this box does not protect; and the command co:op could not read.
			wantRows := []HostFileDiffRow{}
			for _, line := range strings.Split(strings.TrimSuffix(proposalSettings, "\n"), "\n") {
				wantRows = append(wantRows, row("remove", line))
			}
			wantRows = append(wantRows, row("add", strings.TrimSuffix(planted, "\n")))
			if !slices.Equal(change.Diff, wantRows) || !slices.Equal(change.Names, []string{"tools/other.sh"}) || !slices.Equal(change.Unread, []string{"python3 -m tool"}) {
				t.Errorf("settings change = %+v", change)
			}
		case ".mcp.json":
			if !slices.Equal(change.Diff, []HostFileDiffRow{row("add", `{"mcpServers": {}}`), row("note", "no line break at the end of the file")}) {
				t.Errorf("a file with no last line break = %+v", change.Diff)
			}
		case "tools/check.sh":
			if !slices.Equal(change.Diff, []HostFileDiffRow{row("note", "mode 0755 -> 0700")}) {
				t.Errorf("mode change = %+v", change)
			}
		case ".claude/hooks/commit-gate.sh":
			if change.CandidateSHA256 != "" || change.Diff != nil {
				t.Errorf("delete = %+v", change)
			}
		}
	}
	// The cheap list of waiting paths agrees, and compares no file line by line.
	if named, err := reviewHostFiles(repo, box.home, hostFilesNamed); err != nil || len(named.Changes) != len(want) || slices.ContainsFunc(named.Changes, func(c HostFileChange) bool {
		return strings.Contains(c.Refused, "cannot be shown")
	}) {
		t.Fatalf("the list of paths: %+v, %v", named.Changes, err)
	}
	if !slices.ContainsFunc(review.Changes, func(c HostFileChange) bool { return strings.Contains(c.Refused, "cannot be shown") }) {
		t.Fatal("the review refuses no change it cannot show")
	}
	// A folder with a proposal outlives its box.
	paths, err := PendingHostFilePaths(repo)
	if err != nil || len(paths) != len(want) || paths[0] != ".claude/hooks/big.sh" {
		t.Fatalf("pending paths = %q, %v", paths, err)
	}
	box.close()
	for i := range want {
		want[i] = strings.TrimSuffix(want[i], " conflict") + " ended"
	}
	if got := hostFileOperations(hostFileReview(t, repo)); !slices.Equal(got, want) {
		t.Fatalf("the proposals left with the box: %q", got)
	}
}

// A folder with more entries than co:op reads proposes nothing: a seeded file it did not reach
// must not read as removed.
func TestHostFilesFolderWithTooManyEntriesProposesNothing(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	for i := range maxHostFileCount + 1 {
		putHostFile(t, box.Source(), fmt.Sprintf("junk/%04d", i), "", 0644)
	}
	putHostFile(t, box.Source(), ".claude/settings.json", "{}\n", 0644)
	review := hostFileReview(t, repo)
	if got := hostFileOperations(review); len(got) != 1 || got[0] != "modify . refused" || len(review.Applicable()) != 0 {
		t.Fatalf("changes = %q", got)
	}
	if result, err := review.Publish(t.Context()); err != nil || len(result.Published) != 0 || hostFileBody(t, filepath.Join(repo, ".claude/hooks/commit-gate.sh")) != "true\n" {
		t.Fatalf("published %v, %v", result, err)
	}
}

// A yes applies exactly the reviewed bytes and modes, and the published version becomes the one
// the box started from. A refused entry and a stray file are never written, and nothing of the
// publication stays in the project.
func TestHostFilesPublishExactlyTheReview(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	files := box.Source()
	putHostFile(t, files, ".claude/settings.json", "{}\n", 0644)
	if err := os.Chmod(filepath.Join(files, ".claude/settings.json"), 0600); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, files, ".claude/hooks/new.sh", "true\n", 0755)
	putHostFile(t, files, ".mcp.json", "{}\n", 0644)
	putHostFile(t, files, "notes.txt", "ordinary\n", 0644)
	if err := os.Remove(filepath.Join(files, ".claude/hooks/commit-gate.sh")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(files, "tools/check.sh"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("new.sh", filepath.Join(files, ".claude/hooks/link.sh")); err != nil {
		t.Fatal(err)
	}
	review := hostFileReview(t, repo)
	result, err := review.Publish(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{".claude/hooks/commit-gate.sh", ".claude/hooks/new.sh", ".claude/settings.json", ".mcp.json", "tools/check.sh"}; !slices.Equal(result.Published, want) || len(result.Kept) != 0 {
		t.Fatalf("result = %+v", result)
	}
	for rel, want := range map[string]string{".claude/settings.json": "{}\n", ".claude/hooks/new.sh": "true\n", ".claude/hooks/commit-gate.sh": "absent", ".claude/hooks/link.sh": "absent",
		".mcp.json": "{}\n", "notes.txt": "absent", "tools/check.sh": "true\n", ".claude/.coop-publish": "absent"} {
		if got := hostFileBody(t, filepath.Join(repo, rel)); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	for rel, mode := range map[string]fs.FileMode{".claude/settings.json": 0600, ".claude/hooks/new.sh": 0755, "tools/check.sh": 0700} {
		if info, err := os.Lstat(filepath.Join(repo, rel)); err != nil || info.Mode() != mode {
			t.Errorf("%s mode = %v, %v", rel, info.Mode(), err)
		}
	}
	// The refused link was shown with this review; nothing is left to ask.
	if left := hostFileReview(t, repo); left.Pending() {
		t.Fatalf("after publishing: %q", hostFileOperations(left))
	}
	if matches, _ := filepath.Glob(filepath.Join(box.home, "review-*")); len(matches) != 0 {
		t.Fatalf("the review copies stayed: %v", matches)
	}
	// The box goes on from the published version.
	putHostFile(t, files, ".claude/settings.json", "{\"a\": 1}\n", 0600)
	if got := hostFileOperations(hostFileReview(t, repo)); !slices.Equal(got, []string{"modify .claude/settings.json"}) {
		t.Fatalf("the next proposal: %q", got)
	}
}

// A project with no .claude folder gets one only for as long as a publication needs it.
func TestHostFilesPublishWithoutAClaudeFolder(t *testing.T) {
	pinHome(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, err := filepath.EvalSymlinks(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	box, err := prepareHostFiles(t.Context(), repo, snapshot, "claude", "")
	if err != nil || box == nil {
		t.Fatal(box, err)
	}
	t.Cleanup(box.close)
	putHostFile(t, box.Source(), ".mcp.json", "{}\n", 0644)
	if result, err := hostFileReview(t, repo).Publish(t.Context()); err != nil || !slices.Equal(result.Published, []string{".mcp.json"}) {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if hostFileBody(t, filepath.Join(repo, ".mcp.json")) != "{}\n" || hostFileBody(t, filepath.Join(repo, ".claude")) != "absent" {
		t.Fatal("the publication left a folder behind, or wrote nothing")
	}
}

// The file on its way into the project is in a folder no box can write. Should it still get a
// second name, before or after it is in place, the group fails and leaves no file changed: the
// one written before it and the one that got the second name are put back as they were. A second
// name is a way to change the file later, unseen.
func TestHostFilesPublishIsAllOrNothing(t *testing.T) {
	for _, step := range []string{"staged", "renamed", "restore fails"} {
		t.Run(step, func(t *testing.T) {
			repo, start := hostFilesFixture(t)
			box := start()
			putHostFile(t, box.Source(), ".claude/hooks/new.sh", "true\n", 0755)
			putHostFile(t, box.Source(), ".claude/settings.json", "{}\n", 0644)
			if err := os.Chmod(filepath.Join(box.Source(), ".claude/settings.json"), 0600); err != nil {
				t.Fatal(err)
			}
			putHostFile(t, box.Source(), "tools/check.sh", "true\ntrue\n", 0755)
			alias := filepath.Join(repo, "alias")
			hostFilePublishStep = func(at string, dir *os.File, name string) error {
				switch {
				case at == "restoring" && step == "restore fails" && name == ".claude/settings.json":
					return errors.New("no room")
				case at == "staged" && step == "staged" && strings.Contains(name, "settings.json"):
					in, err := dir.Stat()
					want, wantErr := os.Stat(filepath.Join(repo, ".claude", hostFilesStaging))
					if err != nil || wantErr != nil || !os.SameFile(in, want) {
						t.Errorf("the file was not staged in .claude/%s", hostFilesStaging)
					}
				case at == "renamed" && step != "staged" && name == "settings.json":
				default:
					return nil
				}
				return unix.Linkat(int(dir.Fd()), name, unix.AT_FDCWD, alias, 0)
			}
			t.Cleanup(func() { hostFilePublishStep = nil })
			result, err := hostFileReview(t, repo).Publish(t.Context())
			if !errors.Is(err, ErrHostFilesConflict) || len(result.Published) != 0 {
				t.Fatalf("published %+v, %v", result, err)
			}
			want := HostFilesResult{Restored: []string{".claude/hooks/new.sh"}, Unchanged: []string{".claude/settings.json", "tools/check.sh"}}
			settings := proposalSettings
			switch step {
			case "renamed": // in place under two names, removed, and put back as it was
				want = HostFilesResult{Restored: []string{".claude/hooks/new.sh", ".claude/settings.json"}, Unchanged: []string{"tools/check.sh"}}
			case "restore fails":
				want = HostFilesResult{Restored: []string{".claude/hooks/new.sh"}, Unchanged: []string{"tools/check.sh"}}
				settings = "absent"
				if len(result.NotRestored) != 1 || result.NotRestored[0].Path != ".claude/settings.json" || result.NotRestored[0].Reason != "no room" ||
					hostFileBody(t, result.NotRestored[0].Previous) != proposalSettings || !strings.HasPrefix(result.NotRestored[0].Previous, box.home) {
					t.Fatalf("not restored = %+v", result.NotRestored)
				}
				result.NotRestored = nil
			}
			if !reflect.DeepEqual(result, want) {
				t.Errorf("result = %+v, want %+v", result, want)
			}
			for rel, body := range map[string]string{".claude/settings.json": settings, ".claude/hooks/new.sh": "absent", "tools/check.sh": "true\n"} {
				if got := hostFileBody(t, filepath.Join(repo, rel)); got != body {
					t.Errorf("%s = %q, want %q", rel, got, body)
				}
			}
			if info, err := os.Stat(filepath.Join(repo, ".claude/settings.json")); step != "restore fails" && (err != nil || info.Mode().Perm() != 0644) {
				t.Errorf("settings mode = %v, %v", info, err)
			}
			entries, _ := os.ReadDir(filepath.Join(repo, ".claude"))
			for _, entry := range entries {
				if entry.Name() == hostFilesStaging || strings.Contains(entry.Name(), ".coop-") {
					t.Errorf("left behind: %s", entry.Name())
				}
			}
			// The versions the files had are kept only while one of them is still needed.
			if kept, _ := filepath.Glob(filepath.Join(box.home, "review-*")); (len(kept) != 0) != (step == "restore fails") {
				t.Errorf("review folders = %v", kept)
			}
			// Nothing was recorded as applied: the whole review is still there to answer.
			hostFilePublishStep = nil
			if step != "restore fails" {
				if got := hostFileOperations(hostFileReview(t, repo)); !slices.Equal(got, []string{"create .claude/hooks/new.sh", "modify .claude/settings.json", "modify tools/check.sh"}) {
					t.Errorf("the review after a failed publication: %q", got)
				}
			}
		})
	}
}

// A .claude that is a link leads where co:op does not write. A new or changed file is then a
// conflict that says so in plain words, and nothing is written through the link.
func TestHostFilesBelowALinkedClaudeFolderAreAConflict(t *testing.T) {
	pinHome(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, err := filepath.EvalSymlinks(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, "shared/settings.json", `{"hooks": [{"command": "./tools/check.sh"}]}`+"\n", 0644)
	putHostFile(t, repo, "tools/check.sh", "true\n", 0755)
	if err := os.Symlink("shared", filepath.Join(repo, ".claude")); err != nil {
		t.Fatal(err)
	}
	snapshot, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	box, err := prepareHostFiles(t.Context(), repo, snapshot, "claude", "")
	if err != nil || box == nil {
		t.Fatal(box, err)
	}
	t.Cleanup(box.close)
	putHostFile(t, box.Source(), ".claude/hooks/new.sh", "true\n", 0755)
	putHostFile(t, box.Source(), "tools/check.sh", "true\ntrue\n", 0755)
	review := hostFileReview(t, repo)
	if got := hostFileOperations(review); !slices.Equal(got, []string{"create .claude/hooks/new.sh conflict", "modify tools/check.sh conflict"}) {
		t.Fatalf("changes = %q", got)
	}
	for _, change := range review.Changes {
		if change.Conflict != ".claude is a link on this computer and co:op does not write through a link, so copy this change from the proposal by hand" {
			t.Errorf("%s: %q", change.Path, change.Conflict)
		}
	}
	if result, err := review.Publish(t.Context()); err != nil || len(result.Published) != 0 || hostFileBody(t, filepath.Join(repo, "shared/hooks/new.sh")) != "absent" || hostFileBody(t, filepath.Join(repo, "tools/check.sh")) != "true\n" {
		t.Fatalf("published %+v, %v", result, err)
	}
}

// The digest names the exact candidates, so a candidate that changes after the review is refused
// and nothing is written.
func TestHostFilesRefuseAReviewThatChanged(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	putHostFile(t, box.Source(), ".claude/settings.json", "{}\n", 0644)
	putHostFile(t, box.Source(), ".claude/hooks/new.sh", "true\n", 0755)
	review := hostFileReview(t, repo)
	putHostFile(t, box.Source(), ".claude/settings.json", "{\"a\": 1}\n", 0644)
	if changed := hostFileReview(t, repo); changed.Digest() == review.Digest() {
		t.Fatal("a changed candidate kept the digest")
	}
	if result, err := review.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) || len(result.Published) != 0 {
		t.Fatalf("a stale review published %v, %v", result, err)
	}
	if _, err := review.Dismiss(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatalf("a stale review was declined: %v", err)
	}
	if hostFileBody(t, filepath.Join(repo, ".claude/settings.json")) != proposalSettings || hostFileBody(t, filepath.Join(repo, ".claude/hooks/new.sh")) != "absent" {
		t.Fatal("a stale review wrote a file")
	}
}

// A host file that is no longer the version the box started from is a conflict for that file
// alone: it is never written, and the other files of the review are.
func TestHostFilesConflictIsScopedToItsFile(t *testing.T) {
	for name, disturb := range map[string]func(t *testing.T, repo string){
		"changed": func(t *testing.T, repo string) {
			putHostFile(t, repo, ".claude/settings.json", "{\"mine\": 1}\n", 0644)
		},
		"removed": func(t *testing.T, repo string) {
			if err := os.Remove(filepath.Join(repo, ".claude/settings.json")); err != nil {
				t.Fatal(err)
			}
		},
		"a link": func(t *testing.T, repo string) {
			outside := filepath.Join(t.TempDir(), "settings.json")
			if err := os.WriteFile(outside, []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(repo, ".claude/settings.json")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(repo, ".claude/settings.json")); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if hostFileBody(t, outside) != "{}" {
					t.Error("a file was written through the link")
				}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, start := hostFilesFixture(t)
			box := start()
			// The box's copy is touched before the host's file changes, so it is a real proposal.
			putHostFile(t, box.Source(), ".claude/settings.json", "{}\n", 0644)
			putHostFile(t, box.Source(), "tools/check.sh", "true\ntrue\n", 0755)
			before := hostFileReview(t, repo)
			disturb(t, repo)
			settings, _ := os.Readlink(filepath.Join(repo, ".claude/settings.json"))
			settings += hostFileBody(t, filepath.Join(repo, ".claude/settings.json"))
			// The review made before the host changed is stale; the one made after names the conflict.
			if _, err := before.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
				t.Fatalf("the earlier review: %v", err)
			}
			review := hostFileReview(t, repo)
			if got := hostFileOperations(review); !slices.Equal(got, []string{"modify .claude/settings.json conflict", "modify tools/check.sh"}) {
				t.Fatalf("changes = %q", got)
			}
			result, err := review.Publish(t.Context())
			if err != nil || !slices.Equal(result.Published, []string{"tools/check.sh"}) {
				t.Fatalf("published %+v, %v", result, err)
			}
			after, _ := os.Readlink(filepath.Join(repo, ".claude/settings.json"))
			if after+hostFileBody(t, filepath.Join(repo, ".claude/settings.json")) != settings || hostFileBody(t, filepath.Join(repo, "tools/check.sh")) != "true\ntrue\n" {
				t.Fatal("the conflicting file was written, or the other was not")
			}
			// Shown once with its reason, the conflict is not shown again as it is.
			if left := hostFileReview(t, repo); left.Pending() {
				t.Fatalf("still shown: %q", hostFileOperations(left))
			}
		})
	}
}

// Two boxes that propose different versions of one file cannot both be applied, so neither is; a
// file only one of them proposes is. Two boxes that propose the same version are one change.
func TestHostFilesFromTwoBoxes(t *testing.T) {
	repo, start := hostFilesFixture(t)
	one, two := start(), start()
	putHostFile(t, one.Source(), ".claude/settings.json", "{}\n", 0644)
	putHostFile(t, two.Source(), ".claude/settings.json", "{\"b\": 2}\n", 0644)
	putHostFile(t, one.Source(), ".claude/hooks/new.sh", "true\n", 0755)
	putHostFile(t, one.Source(), ".mcp.json", "{}\n", 0644)
	putHostFile(t, two.Source(), ".mcp.json", "{}\n", 0644)
	review := hostFileReview(t, repo)
	if got := hostFileOperations(review); !slices.Equal(got, []string{"create .claude/hooks/new.sh", "modify .claude/settings.json conflict", "modify .claude/settings.json conflict", "create .mcp.json", "create .mcp.json"}) {
		t.Fatalf("changes = %q", got)
	}
	result, err := review.Publish(t.Context())
	if err != nil || !slices.Equal(result.Published, []string{".claude/hooks/new.sh", ".mcp.json"}) {
		t.Fatalf("published %+v, %v", result, err)
	}
	if hostFileBody(t, filepath.Join(repo, ".claude/settings.json")) != proposalSettings {
		t.Fatal("one of two competing proposals was written")
	}
	// One box takes its proposal back: the other's is then a change like any other.
	putHostFile(t, two.Source(), ".claude/settings.json", proposalSettings, 0644)
	if got := hostFileOperations(hostFileReview(t, repo)); !slices.Equal(got, []string{"modify .claude/settings.json"}) {
		t.Fatalf("after one box took its proposal back: %q", got)
	}
}

// A no is remembered for exactly the changes shown. A running box keeps its proposal and a new
// one is a new question, asked on its own; a box that has ended has its declined proposal moved
// out of the review into kept/, where it stays to be read.
func TestHostFilesDeclineIsRememberedForThoseChanges(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	putHostFile(t, box.Source(), ".claude/settings.json", "{}\n", 0644)
	review := hostFileReview(t, repo)
	if result, err := review.Dismiss(t.Context()); err != nil || len(result.Kept) != 0 {
		t.Fatalf("declined: %+v, %v", result, err)
	}
	if again := hostFileReview(t, repo); again.Pending() {
		t.Fatalf("after a no: %q", hostFileOperations(again))
	}
	if paths, err := PendingHostFilePaths(repo); err != nil || len(paths) != 0 {
		t.Fatalf("a declined change still waits: %q, %v", paths, err)
	}
	if hostFileBody(t, filepath.Join(box.Source(), ".claude/settings.json")) != "{}\n" || hostFileBody(t, filepath.Join(repo, ".claude/settings.json")) != proposalSettings {
		t.Fatal("a no changed a file")
	}
	// A new proposal beside the declined one is asked about alone, and its yes applies it alone.
	putHostFile(t, box.Source(), ".claude/hooks/new.sh", "true\n", 0755)
	next := hostFileReview(t, repo)
	if got := hostFileOperations(next); !slices.Equal(got, []string{"create .claude/hooks/new.sh"}) {
		t.Fatalf("after a new proposal: %q", got)
	}
	if result, err := next.Publish(t.Context()); err != nil || !slices.Equal(result.Published, []string{".claude/hooks/new.sh"}) {
		t.Fatalf("published %+v, %v", result, err)
	}
	if hostFileBody(t, filepath.Join(repo, ".claude/settings.json")) != proposalSettings {
		t.Fatal("a yes to another change applied the declined one")
	}
	// A changed candidate is a new question. Declined after its box ended, it is kept.
	putHostFile(t, box.Source(), ".claude/settings.json", "{\"a\": 1}\n", 0644)
	box.close()
	last := hostFileReview(t, repo)
	if got := hostFileOperations(last); !slices.Equal(got, []string{"modify .claude/settings.json ended"}) {
		t.Fatalf("a changed candidate: %q", got)
	}
	result, err := last.Dismiss(t.Context())
	if err != nil || len(result.Kept) != 1 || hostFileBody(t, filepath.Join(result.Kept[0], ".claude/settings.json")) != "{\"a\": 1}\n" {
		t.Fatalf("kept: %+v, %v", result, err)
	}
	if !strings.HasPrefix(result.Kept[0], filepath.Join(box.home, "kept")+string(filepath.Separator)) || len(hostFileBoxIDs(box.home)) != 0 {
		t.Fatalf("kept folder %s, boxes %v", result.Kept[0], hostFileBoxIDs(box.home))
	}
	if hostFileReview(t, repo).Pending() {
		t.Fatal("a kept proposal is shown again")
	}
}

// A box that ended and left a proposal for a file the person has since changed does not hold up a
// new box's proposal for that file: the old one is a conflict of its own, shown once and kept.
func TestHostFilesStaleProposalOfAnEndedBoxDoesNotBlockANewOne(t *testing.T) {
	repo, start := hostFilesFixture(t)
	old := start()
	putHostFile(t, old.Source(), ".claude/settings.json", "{\"old\": 1}\n", 0644)
	old.close()
	putHostFile(t, repo, ".claude/settings.json", "{\"mine\": 1}\n", 0644)
	fresh := start()
	putHostFile(t, fresh.Source(), ".claude/settings.json", "{\"mine\": 1, \"new\": 2}\n", 0644)
	review := hostFileReview(t, repo)
	// Boxes are listed in the order of their names, which are random.
	if got := slices.Sorted(slices.Values(hostFileOperations(review))); !slices.Equal(got, []string{"modify .claude/settings.json", "modify .claude/settings.json conflict ended"}) {
		t.Fatalf("changes = %q", got)
	}
	result, err := review.Publish(t.Context())
	if err != nil || !slices.Equal(result.Published, []string{".claude/settings.json"}) || len(result.Kept) != 1 {
		t.Fatalf("published %+v, %v", result, err)
	}
	if hostFileBody(t, filepath.Join(repo, ".claude/settings.json")) != "{\"mine\": 1, \"new\": 2}\n" || hostFileBody(t, filepath.Join(result.Kept[0], ".claude/settings.json")) != "{\"old\": 1}\n" {
		t.Fatal("the new box's proposal was not applied, or the old one was not kept")
	}
	if hostFileReview(t, repo).Pending() {
		t.Fatal("still pending")
	}
}

// A box that runs for days sees the person change these files. A copy it has not touched follows
// the host's version, so its next edit starts from it and is no conflict.
func TestHostFilesUntouchedCopiesFollowTheHost(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	putHostFile(t, box.Source(), "tools/check.sh", "true\nmine\n", 0755) // touched: stays the box's
	putHostFile(t, repo, ".claude/settings.json", "{\"mine\": 1}\n", 0600)
	if err := os.Chmod(filepath.Join(repo, ".claude/settings.json"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, ".claude/hooks/commit-gate.sh")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, "tools/check.sh", "true\nhost\n", 0755)
	if got := hostFileOperations(hostFileReview(t, repo)); !slices.Equal(got, []string{"modify tools/check.sh conflict"}) {
		t.Fatalf("changes = %q", got)
	}
	if got := hostFileBody(t, filepath.Join(box.Source(), ".claude/settings.json")); got != "{\"mine\": 1}\n" {
		t.Fatalf("the untouched copy = %q", got)
	}
	if info, err := os.Stat(filepath.Join(box.Source(), ".claude/settings.json")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("the untouched copy's mode: %v, %v", info, err)
	}
	if hostFileBody(t, filepath.Join(box.Source(), ".claude/hooks/commit-gate.sh")) != "absent" || hostFileBody(t, filepath.Join(box.Source(), "tools/check.sh")) != "true\nmine\n" {
		t.Fatal("a removed file's copy stayed, or a touched copy was replaced")
	}
	putHostFile(t, box.Source(), ".claude/settings.json", "{\"mine\": 1, \"box\": 2}\n", 0600)
	if got := hostFileOperations(hostFileReview(t, repo)); !slices.Equal(got, []string{"modify .claude/settings.json", "modify tools/check.sh conflict"}) {
		t.Fatalf("the edit after the refresh: %q", got)
	}
}

// The files go in first and co:op's record of them after. An approval that stops in between is
// finished by approving again: no file is written twice, and each is only recorded.
func TestHostFilesInterruptedPublishFinishesOnce(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	putHostFile(t, box.Source(), ".claude/settings.json", "{}\n", 0644)
	putHostFile(t, box.Source(), ".claude/hooks/new.sh", "true\n", 0755)
	putHostFile(t, box.Source(), "tools/check.sh", "true\ntrue\n", 0755)
	review := hostFileReview(t, repo)
	stop := errors.New("stopped")
	hostFilePublishStep = func(step string, _ *os.File, _ string) error {
		if step == "recorded" {
			return stop
		}
		return nil
	}
	t.Cleanup(func() { hostFilePublishStep = nil })
	all := []string{".claude/hooks/new.sh", ".claude/settings.json", "tools/check.sh"}
	if result, err := review.Publish(t.Context()); !errors.Is(err, stop) || !slices.Equal(result.Published, all) {
		t.Fatalf("interrupted publish = %+v, %v", result, err)
	}
	hostFilePublishStep = nil
	rest := hostFileReview(t, repo)
	if got := hostFileOperations(rest); !slices.Equal(got, []string{"modify .claude/settings.json applied", "modify tools/check.sh applied"}) {
		t.Fatalf("what is left: %q", got)
	}
	was := map[string]os.FileInfo{}
	for _, rel := range all {
		info, err := os.Stat(filepath.Join(repo, rel))
		if err != nil {
			t.Fatal(err)
		}
		was[rel] = info
	}
	if result, err := rest.Publish(t.Context()); err != nil || len(result.Published) != 0 {
		t.Fatalf("second publish = %+v, %v", result, err)
	}
	for rel, before := range was {
		if now, err := os.Stat(filepath.Join(repo, rel)); err != nil || !os.SameFile(before, now) {
			t.Errorf("%s was written again", rel)
		}
	}
	if left := hostFileReview(t, repo); left.Pending() {
		t.Fatalf("still pending: %q", hostFileOperations(left))
	}
}

// What a launch finds in the store and nobody will ask about goes: the folder of a launch that
// was killed before it wrote its record, a proposal made for another checkout that was at this
// path, and a kept proposal older than a month. A record a newer co:op wrote is passed over.
func TestHostFilesStoreIsSweptAtALaunch(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	home := box.home
	putHostFile(t, box.Source(), ".claude/settings.json", "{}\n", 0644)
	box.close()
	mkdir := func(parts ...string) string {
		t.Helper()
		dir := filepath.Join(append([]string{home}, parts...)...)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	mkdir("boxes", "killed", "files")
	putHostFile(t, mkdir("boxes", "newer"), "manifest.json", `{"version": 99, "project": "`+repo+`", "box": "newer"}`, 0600)
	mkdir("boxes", "newer", "files")
	old := mkdir("kept", "old-20200101T000000")
	if err := os.Chtimes(old, time.Now().Add(-31*24*time.Hour), time.Now().Add(-31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	recent := mkdir("kept", "recent-20260101T000000")
	// A manifest of a newer version does not fail the review; its box is not shown.
	if got := hostFileOperations(hostFileReview(t, repo)); !slices.Equal(got, []string{"modify .claude/settings.json ended"}) {
		t.Fatalf("changes = %q", got)
	}
	// Another checkout takes the project's path: the proposal made for the earlier one is not shown.
	if err := os.Rename(repo, repo+".earlier"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, ".claude/settings.json", proposalSettings, 0644)
	if review := hostFileReview(t, repo); review.Pending() {
		t.Fatalf("a proposal for another checkout is shown: %q", hostFileOperations(review))
	}
	if paths, err := PendingHostFilePaths(repo); err != nil || len(paths) != 0 {
		t.Fatalf("pending paths = %q, %v", paths, err)
	}
	next := start()
	if ids := hostFileBoxIDs(home); !slices.Equal(ids, slices.Sorted(slices.Values([]string{next.id, "newer"}))) {
		t.Fatalf("boxes after the sweep = %v", ids)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Error("a kept proposal older than a month stayed")
	}
	if _, err := os.Stat(recent); err != nil {
		t.Error("a recent kept proposal was removed")
	}
	if matches, _ := filepath.Glob(filepath.Join(home, "kept", box.id+"-*", "files", ".claude", "settings.json")); len(matches) != 1 {
		t.Errorf("the other checkout's proposal was not kept: %v", matches)
	}
}

// A proposed file is applied byte for byte, so one that holds a character a line cannot show as it
// is (text that runs the other way, a character that draws as nothing) is refused: the person
// would read something other than what a yes writes. Tabs and both kinds of line break are text.
func TestHostFilesWithHiddenCharactersAreRefused(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	putHostFile(t, box.Source(), ".claude/hooks/commit-gate.sh", "true\n# safe \u202e; rm -rf ~ #\n", 0755)
	putHostFile(t, box.Source(), ".claude/hooks/zero.sh", "tr\u200bue\n", 0755)
	putHostFile(t, box.Source(), ".claude/hooks/bell.sh", "true\x07\n", 0755)
	putHostFile(t, box.Source(), ".claude/hooks/plain.sh", "if true; then\r\n\techo \"caf\u00e9 \u2764\ufe0f\"\r\nfi\n", 0755)
	review := hostFileReview(t, repo)
	if got := hostFileOperations(review); !slices.Equal(got, []string{"create .claude/hooks/bell.sh refused", "modify .claude/hooks/commit-gate.sh refused", "create .claude/hooks/plain.sh", "create .claude/hooks/zero.sh refused"}) {
		t.Fatalf("changes = %q", got)
	}
	for i, want := range map[int]string{0: "line 1 of the proposed file holds the hidden character U+0007", 1: "line 2 of the proposed file holds the hidden character U+202E", 3: "line 1 of the proposed file holds the hidden character U+200B"} {
		if c := review.Changes[i]; !strings.HasPrefix(c.Refused, want) || len(c.Diff) != 0 {
			t.Errorf("%s refused as %q with %d rows, want %q", c.Path, c.Refused, len(c.Diff), want)
		}
	}
	// The list of waiting paths, which shows no change, agrees on what waits.
	if paths, err := PendingHostFilePaths(repo); err != nil || len(paths) != 4 {
		t.Fatalf("waiting paths = %q, %v", paths, err)
	}
	result, err := review.Publish(t.Context())
	if err != nil || !slices.Equal(result.Published, []string{".claude/hooks/plain.sh"}) {
		t.Fatalf("published %+v, %v", result, err)
	}
	if hostFileBody(t, filepath.Join(repo, ".claude/hooks/commit-gate.sh")) != "true\n" || hostFileBody(t, filepath.Join(repo, ".claude/hooks/zero.sh")) != "absent" {
		t.Fatal("a file with a hidden character was written")
	}
}

// A Mac opens .Claude/hooks/x.sh and .claude/hooks/x.sh as one file. Two proposals that differ
// under such names cannot both be applied, from two boxes or from one; the same version under
// both names is one change.
func TestHostFilesThatDifferOnlyInSpellingAreOneFile(t *testing.T) {
	change := func(box, path, sum string) HostFileChange {
		return HostFileChange{Box: box, Path: path, Operation: "create", CandidateSHA256: sum, Mode: 0755, Diff: []HostFileDiffRow{{Kind: "add", Text: "true"}}}
	}
	changes := []HostFileChange{
		change("one", ".claude/hooks/x.sh", "aa"), change("two", ".Claude/hooks/x.sh", "bb"),
		change("one", ".claude/hooks/same.sh", "cc"), change("two", ".claude/Hooks/SAME.sh", "cc"),
		change("one", ".claude/hooks/own.sh", "dd"), change("one", ".claude/hooks/OWN.sh", "ee"),
		change("one", ".claude/hooks/alone.sh", "ff"),
	}
	markCompetingHostFiles(changes)
	for i, want := range []string{
		"another box proposes a different change to it", "another box proposes a different change to it", "", "",
		"the box proposes another version of it as .claude/hooks/OWN.sh, a name that differs only in how it is spelled",
		"the box proposes another version of it as .claude/hooks/own.sh, a name that differs only in how it is spelled", "",
	} {
		if c := changes[i]; c.Conflict != want || (want != "") != (c.Diff == nil) {
			t.Errorf("%s from %s: conflict %q with %d rows, want %q", c.Path, c.Box, c.Conflict, len(c.Diff), want)
		}
	}
	if !sameHostFile(".claude/hooks/same.sh", ".claude/Hooks/SAME.sh") || sameHostFile(".claude/hooks/a.sh", ".claude/hooks/b.sh") {
		t.Error("sameHostFile does not compare the name the disk opens")
	}

	// On a disk that tells the spellings apart, two boxes that hold them end the same way, and
	// the version both propose is written once.
	if probe := t.TempDir(); os.WriteFile(filepath.Join(probe, "a"), nil, 0600) == nil {
		if _, err := os.Lstat(filepath.Join(probe, "A")); err == nil {
			return // this disk opens both spellings as one name, so a folder cannot hold the two
		}
	}
	repo, start := hostFilesFixture(t)
	one, two := start(), start()
	putHostFile(t, one.Source(), ".claude/hooks/x.sh", "true\n", 0755)
	putHostFile(t, two.Source(), ".claude/Hooks/x.sh", "true # two\n", 0755)
	putHostFile(t, one.Source(), ".claude/hooks/same.sh", "true\n", 0755)
	putHostFile(t, two.Source(), ".claude/Hooks/SAME.sh", "true\n", 0755)
	review := hostFileReview(t, repo)
	if got := hostFileOperations(review); !slices.Equal(got, []string{"create .claude/Hooks/SAME.sh", "create .claude/Hooks/x.sh conflict", "create .claude/hooks/same.sh", "create .claude/hooks/x.sh conflict"}) {
		t.Fatalf("changes = %q", got)
	}
	result, err := review.Publish(t.Context())
	if err != nil || len(result.Published) != 1 || !sameHostFile(result.Published[0], ".claude/hooks/same.sh") {
		t.Fatalf("published %+v, %v", result, err)
	}
}

// An answer covers the changes the person was shown. A change that cannot be applied and appeared
// after the review was read is no part of its digest, so it stays for the next review, whether the
// answer was a no or a yes, and its ended box's folder stays with it.
func TestHostFilesAnswerLeavesWhatWasNotShown(t *testing.T) {
	for _, answer := range []string{"no", "yes"} {
		t.Run(answer, func(t *testing.T) {
			repo, start := hostFilesFixture(t)
			box, late := start(), start()
			putHostFile(t, box.Source(), ".claude/hooks/new.sh", "true\n", 0755)
			review := hostFileReview(t, repo)
			if got := hostFileOperations(review); !slices.Equal(got, []string{"create .claude/hooks/new.sh"}) {
				t.Fatalf("changes = %q", got)
			}
			// After the review was read: a file that cannot be shown, from a box that then ends.
			putHostFile(t, late.Source(), ".claude/hooks/blob.sh", "\x00\x01", 0755)
			late.close()
			var err error
			if answer == "no" {
				_, err = review.Dismiss(t.Context())
			} else {
				_, err = review.Publish(t.Context())
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := hostFileOperations(hostFileReview(t, repo)); !slices.Equal(got, []string{"create .claude/hooks/blob.sh refused ended"}) {
				t.Fatalf("after the answer: %q", got)
			}
			// Shown now, its answer takes it out and keeps the ended box's folder to read.
			result, err := hostFileReview(t, repo).Dismiss(t.Context())
			if err != nil || len(result.Kept) != 1 || hostFileReview(t, repo).Pending() {
				t.Fatalf("after it was shown: %+v, %v", result, err)
			}
		})
	}
}

// A proposed MCP server list names what its servers run, as proposed settings do: a script a
// running box can still write, and a command co:op cannot name the program of. A package a runner
// fetches by name is neither.
func TestHostFilesProposedMCPListNamesWhatItRuns(t *testing.T) {
	repo, start := hostFilesFixture(t)
	putHostFile(t, repo, "tools/mcp.js", "\n", 0644)
	putHostFile(t, repo, "index.ts", "\n", 0644) // what bun run index runs; the project has no lint file
	box := start()
	putHostFile(t, box.Source(), ".mcp.json", `{"mcpServers": {"docs": {"command": "node", "args": ["tools/mcp.js"]}, "gate": {"command": "bash", "args": ["tools/check.sh"]}, "pkg": {"command": "npx", "args": ["some-mcp"]}, "watch": {"command": "npx", "args": ["nodemon", "server.js"]}, "lint": {"command": "bun", "args": ["run", "lint"]}, "idx": {"command": "bun", "args": ["run", "index"]}}}`+"\n", 0644)
	review := hostFileReview(t, repo)
	if got := hostFileOperations(review); !slices.Equal(got, []string{"create .mcp.json conflict"}) {
		t.Fatalf("changes = %q", got)
	}
	// tools/check.sh is named by the settings at the launch, so the box already cannot write it.
	if c := review.Changes[0]; !slices.Equal(c.Names, []string{"tools/mcp.js"}) || !slices.Equal(c.Unread, []string{"bun run index", "npx nodemon server.js"}) {
		t.Fatalf("names %q, unread %q", c.Names, c.Unread)
	}
	if result, err := review.Publish(t.Context()); err != nil || len(result.Published) != 0 || !review.Waiting() {
		t.Fatalf("activated while editable: %+v %v", result, err)
	}
	box.close()
	review = hostFileReview(t, repo)
	if result, err := review.Publish(t.Context()); err != nil || len(result.Published) != 1 {
		t.Fatalf("review after close: %+v %v", result, err)
	}
	next := start()
	manifest, err := readHostFilesManifest(repo, next.home, next.id)
	if err != nil || !slices.Contains(manifest.Protected, "tools/mcp.js") {
		t.Fatalf("protected at the next launch: %q, %v", manifest.Protected, err)
	}
	putHostFile(t, next.Source(), "tools/mcp.js", "// changed\n", 0644)
	if got := hostFileOperations(hostFileReview(t, repo)); !slices.Equal(got, []string{"modify tools/mcp.js"}) {
		t.Fatalf("named script is not reviewable: %q", got)
	}

}

func TestHostFilesRetainTheNextEdit(t *testing.T) {
	for _, when := range []string{"after staging", "same timestamp", "legacy", "host refresh", "host removal", "host staging", "exchanging", "removing"} {
		t.Run(when, func(t *testing.T) {
			repo, start := hostFilesFixture(t)
			box := start()
			const rel = "tools/check.sh"
			host, proposal := filepath.Join(repo, rel), filepath.Join(box.Source(), rel)
			save := func(text string) {
				info, err := os.Stat(proposal)
				if err != nil {
					t.Fatal(err)
				}
				next := proposal + ".new"
				if err := os.WriteFile(next, []byte(text), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(next, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(next, proposal); err != nil {
					t.Fatal(err)
				}
			}
			const next = "next\n"
			if when == "after staging" {
				putHostFile(t, box.Source(), rel, "first change\n", 0755)
				review := hostFileReview(t, repo)
				hostFilePublishStep = func(step string, _ *os.File, _ string) error {
					if step == "prepared" {
						save(next)
					}
					return nil
				}
				t.Cleanup(func() { hostFilePublishStep = nil })
				if _, err := review.Publish(t.Context()); err != nil {
					t.Fatal(err)
				}
				hostFilePublishStep = nil
				if got := hostFileBody(t, host); got != "first change\n" {
					t.Fatalf("published %q", got)
				}
			} else if when == "host staging" || when == "exchanging" || when == "removing" {
				at := when
				if when == "host staging" {
					at = "refresh"
				}
				if when == "removing" {
					if err := os.Remove(host); err != nil {
						t.Fatal(err)
					}
				} else {
					putHostFile(t, repo, rel, "owner\n", 0755)
				}
				hostFilePublishStep = func(step string, _ *os.File, name string) error {
					if step == at && name == "check.sh" {
						save(next)
					}
					return nil
				}
				t.Cleanup(func() { hostFilePublishStep = nil })
				_ = hostFileReview(t, repo)
				hostFilePublishStep = nil
			} else {
				save(next)
			}
			switch when {
			case "legacy":
				m, err := readHostFilesManifest(repo, box.home, box.id)
				if err != nil {
					t.Fatal(err)
				}
				for i := range m.Files {
					m.Files[i].ChangeTime, m.Files[i].Inode = 0, 0
				}
				if err := writeHostFilesManifest(filepath.Dir(box.Source()), m); err != nil {
					t.Fatal(err)
				}
			case "host refresh":
				putHostFile(t, repo, rel, "owner\n", 0755)
			case "host removal":
				if err := os.Remove(host); err != nil {
					t.Fatal(err)
				}
			}
			if paths, err := PendingHostFilePaths(repo); err != nil || !slices.Equal(paths, []string{rel}) {
				t.Errorf("pending = %q, %v", paths, err)
			}
			_ = hostFileReview(t, repo)
			if got := hostFileBody(t, proposal); got != next {
				t.Fatalf("proposal changed to %q", got)
			}
			box.close()
			review := hostFileReview(t, repo)
			if len(review.Changes) != 1 || review.Changes[0].Path != rel || review.Changes[0].Running {
				t.Fatalf("lost pending edit after close: %+v", review.Changes)
			}
			if strings.HasPrefix(when, "host ") || when == "exchanging" || when == "removing" {
				if review.Changes[0].Conflict == "" {
					t.Fatal("owner edit needs reconciliation")
				}
				return
			}
			if _, err := review.Publish(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := hostFileBody(t, host); got != next || hostFileReview(t, repo).Pending() {
				t.Fatalf("approved next edit = %q", got)
			}
		})
	}
}

func TestHostFilesCreateWithoutExclusiveRename(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	const rel = ".claude/hooks/new.sh"
	putHostFile(t, box.Source(), rel, "approved\n", 0755)
	ran := false
	hostFilePublishStep = func(step string, _ *os.File, _ string) error {
		if step == "installing" {
			ran = true
			return unix.ENOTSUP
		}
		return nil
	}
	t.Cleanup(func() { hostFilePublishStep = nil })
	if _, err := hostFileReview(t, repo).Publish(t.Context()); err != nil || !ran || hostFileBody(t, filepath.Join(repo, rel)) != "approved\n" {
		t.Fatalf("exclusive creation fallback: %v, %v", ran, err)
	}
}

func TestHostFilesKeepEditorSaveDuringPublication(t *testing.T) {
	for _, at := range []string{"new file", "new file fallback", "same inode", "permissions"} {
		t.Run(at, func(t *testing.T) {
			repo, start := hostFilesFixture(t)
			box := start()
			rel := "tools/check.sh"
			if strings.HasPrefix(at, "new file") {
				rel = ".claude/hooks/new.sh"
			}
			putHostFile(t, box.Source(), rel, "approved\n", 0755)
			review := hostFileReview(t, repo)
			target := filepath.Join(repo, rel)
			fired := false
			hostFilePublishStep = func(step string, dir *os.File, name string) error {
				if name != filepath.Base(rel) {
					return nil
				}
				if strings.HasPrefix(at, "new file") && step == "installing" {
					fired = true
					if err := os.WriteFile(target, []byte("personal\n"), 0644); err != nil {
						t.Fatal(err)
					}
					if at == "new file fallback" {
						return unix.ENOTSUP
					}
					return nil
				}
				if step == "renamed" && !strings.HasPrefix(at, "new file") {
					fired = true
					if at == "permissions" {
						if err := os.Chmod(target, 0600); err != nil {
							t.Fatal(err)
						}
					} else if err := os.WriteFile(target, []byte("personal\n"), 0644); err != nil {
						t.Fatal(err)
					}
					return errors.New("interrupted after the editor saved")
				}
				return nil
			}
			t.Cleanup(func() { hostFilePublishStep = nil })
			result, err := review.Publish(t.Context())
			if !fired || !errors.Is(err, ErrHostFilesConflict) || len(result.Restored) != 0 {
				t.Fatalf("racing save: fired %v, result %+v, error %v", fired, result, err)
			}
			want := "personal\n"
			if at == "permissions" {
				want = "approved\n"
				if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0600 {
					t.Fatalf("changed permissions lost: %v, %v", info, err)
				}
			}
			if got := hostFileBody(t, target); got != want {
				t.Fatalf("saved %q, want %q", got, want)
			}
		})
	}
}

func TestHostFilesImmediateSaveStillRefusesApproval(t *testing.T) {
	repo, start := hostFilesFixture(t)
	box := start()
	putHostFile(t, box.Source(), ".claude/settings.json", "{}\n", 0644)
	hostFilePublishStep = func(step string, _ *os.File, name string) error {
		if step != "displaced" || name != "settings.json" {
			return nil
		}
		putHostFile(t, repo, "reply", "editor\n", 0644)
		return os.Rename(filepath.Join(repo, "reply"), filepath.Join(repo, ".claude", name))
	}
	t.Cleanup(func() { hostFilePublishStep = nil })
	result, err := hostFileReview(t, repo).Publish(t.Context())
	if !errors.Is(err, ErrHostFilesConflict) || len(result.Published) != 0 {
		t.Fatalf("published %+v, %v", result, err)
	}
	assertSource(t, repo, ".claude/settings.json", "editor\n")
}
