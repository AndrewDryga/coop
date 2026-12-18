package cli

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
)

type fakeForgetReview struct {
	approval  *networkstate.Approval
	gone      bool
	committed int
	commitErr error
}

func (f *fakeForgetReview) Approval() *networkstate.Approval { return f.approval }
func (f *fakeForgetReview) Gone() bool                       { return f.gone }
func (f *fakeForgetReview) Commit(context.Context) error     { f.committed++; return f.commitErr }

func TestForgetProjectFlagParsing(t *testing.T) {
	if project, err := parseNetForgetArgs([]string{"--project", "/tmp/gone"}); err != nil || project != "/tmp/gone" {
		t.Errorf("parseNetForgetArgs = (%q, %v)", project, err)
	}
	if project, err := parseNetForgetArgs([]string{"--project=/tmp/gone"}); err != nil || project != "/tmp/gone" {
		t.Errorf("inline --project = (%q, %v)", project, err)
	}
	if project, err := parseNetForgetArgs(nil); err != nil || project != "" {
		t.Errorf("no flags = (%q, %v)", project, err)
	}
	for _, args := range [][]string{{"--project"}, {"--project="}, {"--yes"}, {"--project", "/a", "--project", "/b"}} {
		if _, err := parseNetForgetArgs(args); err == nil {
			t.Errorf("parseNetForgetArgs(%q) was accepted", args)
		}
	}
	// A bare path is the natural typo for a flag-only verb; say which flag it is.
	_, err := parseNetForgetArgs([]string{"/tmp/gone"})
	if err == nil || !strings.Contains(err.Error(), "--project <path>") {
		t.Errorf("a bare path = %v, want the flag spelled out", err)
	}
}

// The preview says what reset means without dumping the approval's internal
// mode/rule ledger. Its exact bytes are pinned by TestApprovedNetForget.
func TestForgetPreviewUsesTheShortResetExplanation(t *testing.T) {
	review := &fakeForgetReview{approval: &networkstate.Approval{Posture: egress.Filtered,
		Envelope: []egress.Rule{approvalRule("old.example"), approvalRule("other.example")}}}
	var out bytes.Buffer
	if err := confirmNetForget(context.Background(), review, &out, func() bool { return true }); err != nil {
		t.Fatalf("confirmNetForget: %v", err)
	}
	text := out.String()
	for _, want := range []string{netForgetTitle,
		"It does not change .agent/project.yaml.", netForgetRestore} {
		if !strings.Contains(text, want) {
			t.Errorf("forget preview is missing %q:\n%s", want, text)
		}
	}
	for _, forbidden := range []string{"Approved:", "old.example", "other.example", "  - "} {
		if strings.Contains(text, forbidden) {
			t.Errorf("forget preview contains %q:\n%s", forbidden, text)
		}
	}
	// Withdrawing can be undone by approving again, so the preview must not
	// borrow the rm gate's "this can't be undone".
	if strings.Contains(text, "can't be undone") {
		t.Errorf("the forget preview claims an unrecoverable delete:\n%s", text)
	}
	if review.committed != 1 {
		t.Errorf("committed %d times, want 1", review.committed)
	}
}

func TestForgetPreviewSaysWhenTheProjectItselfIsGone(t *testing.T) {
	review := &fakeForgetReview{gone: true, approval: &networkstate.Approval{Posture: egress.None}}
	var out bytes.Buffer
	if err := confirmNetForget(context.Background(), review, &out, func() bool { return true }); err != nil {
		t.Fatalf("confirmNetForget: %v", err)
	}
	for _, want := range []string{netForgetGone, "It does not change .agent/project.yaml."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("gone-project preview is missing %q:\n%s", want, out.String())
		}
	}
}

// The preview must be shown BEFORE the question, and a "no" must remove
// nothing: a human who declines has decided, not deferred.
func TestForgetCancelledRemovesNothing(t *testing.T) {
	review := &fakeForgetReview{approval: &networkstate.Approval{Posture: egress.Filtered}}
	var out bytes.Buffer
	err := confirmNetForget(context.Background(), review, &out, func() bool {
		if out.Len() == 0 {
			t.Error("the confirmation was asked before the approval was shown")
		}
		return false
	})
	// Declining is an ANSWER: the caller prints what was kept and exits 0, so
	// the sentinel carries no message of its own.
	if !errors.Is(err, errNetDeclined) {
		t.Fatalf("cancelled forget = %v", err)
	}
	if review.committed != 0 {
		t.Error("a declined forget was committed")
	}
}

func TestForgetRefusesAnEmptyReview(t *testing.T) {
	if err := confirmNetForget(context.Background(), &fakeForgetReview{}, &bytes.Buffer{}, func() bool { return true }); err == nil {
		t.Fatal("a review with nothing to forget was confirmed")
	}
}

func TestForgetSurfacesACommitFailure(t *testing.T) {
	review := &fakeForgetReview{approval: &networkstate.Approval{Posture: egress.Filtered},
		commitErr: errors.New("the approval for /private/tmp/project was already gone — nothing was removed")}
	err := confirmNetForget(context.Background(), review, &bytes.Buffer{}, func() bool { return true })
	if err == nil || !strings.Contains(err.Error(), "nothing was removed") {
		t.Fatalf("commit failure = %v", err)
	}
}

// An older build's network record is not read, and the commands name it and the fix instead:
// `coop approve` refuses its project, and `coop net forget` lists the approval and withdrawal
// files it will remove, takes them, and leaves the project needing a fresh approval.
func TestNetCommandsRefuseOlderBuildsRecordsByName(t *testing.T) {
	plant := func(t *testing.T, root, repo, kind string) string {
		t.Helper()
		key, err := os.ReadFile(filepath.Join(root, "owner.key"))
		if err != nil {
			t.Fatal(err)
		}
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write([]byte("project-v1\x00" + repo))
		keyed := hex.EncodeToString(mac.Sum(nil))
		var name string
		var body any
		switch kind {
		case "keyed withdrawal":
			name, body = "withdrawn-"+keyed+".json", map[string]any{"version": 1, "project_id": keyed}
		case "keyed approval":
			name, body = "approval-"+keyed+".json", map[string]any{"version": 3, "project_id": keyed, "posture": "filtered"}
		case "run record":
			name, body = "execution-"+strings.Repeat("ab", 16)+".json", map[string]any{"version": 1, "project": repo}
		default:
			t.Fatal(kind)
		}
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	for _, kind := range []string{"keyed withdrawal", "keyed approval", "run record"} {
		t.Run(kind, func(t *testing.T) {
			a, repo := servicesProject(t, approveOtherRule, "")
			if code, err := a.approveProject(t.Context(), repo, false, func(string) bool { return true }); code != 0 || err != nil {
				t.Fatalf("first approval: %d, %v", code, err)
			}
			root, err := box.NetworkStatePath()
			if err != nil {
				t.Fatal(err)
			}
			name := plant(t, root, repo, kind)
			code, err := a.approveProject(t.Context(), repo, false, func(string) bool {
				t.Error("asked to approve a project whose records an older co:op wrote")
				return false
			})
			if code == 0 || err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("coop approve = %d, %v; want a refusal that names %s", code, err, name)
			}
			if kind == "run record" {
				if !strings.Contains(err.Error(), "co:op v12.1.0") {
					t.Fatalf("refusal names no fix: %v", err)
				}
				return
			}
			if !strings.Contains(err.Error(), "coop net forget --project "+repo) {
				t.Fatalf("refusal names no fix: %v", err)
			}
			review, err := box.ReviewProjectNetworkForget(repo)
			if err != nil {
				t.Fatal(err)
			}
			defer review.Close()
			var out bytes.Buffer
			if err := confirmNetForget(t.Context(), review, &out, func() bool { return true }); err != nil {
				t.Fatalf("confirmNetForget: %v", err)
			}
			if !strings.Contains(out.String(), name) {
				t.Fatalf("the forget did not list %s:\n%s", name, out.String())
			}
			if _, err := os.Stat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s survived the forget: %v", name, err)
			}
			if code, err := a.approveProject(t.Context(), repo, false, func(string) bool { return true }); code != 0 || err != nil {
				t.Fatalf("approving after the forget: %d, %v", code, err)
			}
		})
	}
}

// Declining keeps the approval and exits 1, as a declined coop approve does: the reset asked for did
// not happen. It is an answer, so it carries no error marker.
func TestForgetDeclinedKeepsTheApprovalAndExitsOne(t *testing.T) {
	a, repo := servicesProject(t, approveOtherRule, "")
	if code, _, out, err := runApprove(t, a, repo, func(string) bool { return true }); code != 0 || err != nil {
		t.Fatalf("approval: code=%d err=%v out=%s", code, err, out)
	}
	var code int
	var err error
	var asked string
	out := captureStderr(t, func() {
		code, err = forgetProject(t.Context(), repo, func(prompt string) bool {
			asked = prompt
			return false
		})
	})
	if code != 1 || err != nil || !strings.HasSuffix(out, netForgetCancelled+"\n") || strings.Contains(out, "✗") {
		t.Fatalf("code=%d err=%v out=%s", code, err, out)
	}
	if asked != netForgetPromptForPath(repo) {
		t.Errorf("forget prompt = %q, want %q", asked, netForgetPromptForPath(repo))
	}
	if access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo); err != nil || access.Approval == nil {
		t.Fatalf("a declined forget removed the approval: %+v, %v", access.Approval, err)
	}
}

func TestForgetUsesCanonicalPathForPromptAndSuccess(t *testing.T) {
	a, repo := servicesProject(t, approveOtherRule, "")
	if code, _, out, err := runApprove(t, a, repo, func(string) bool { return true }); code != 0 || err != nil {
		t.Fatalf("approval: code=%d err=%v out=%s", code, err, out)
	}
	alias := filepath.Join(t.TempDir(), "project-link")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}
	var asked string
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = forgetProject(t.Context(), alias, func(prompt string) bool {
			asked = prompt
			return true
		})
	})
	wantPrompt := netForgetPromptForPath(repo)
	wantSuccess := netForgetSuccessForPath(repo)
	if code != 0 || err != nil || asked != wantPrompt || !strings.Contains(out, "✓ "+wantSuccess+"\n") {
		t.Fatalf("code=%d err=%v asked=%q output=%s; want prompt %q and success %q", code, err, asked, out, wantPrompt, wantSuccess)
	}
	if strings.Contains(asked, alias) || strings.Contains(out, alias) {
		t.Fatalf("forget output used symlink path %q: prompt=%q output=%s", alias, asked, out)
	}
}

// A --project path with nothing saved says so for that path. It never claims the path was a symlink:
// nothing tells one that was from one that never held a project.
func TestForgetAPathWithNothingSavedSaysSo(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "never-existed")
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = forgetProject(t.Context(), path, func(string) bool {
			t.Error("it asked about nothing")
			return false
		})
	})
	want := "No network approval is saved for " + path + ".\n" +
		"  If it was a symlink, its approval belongs to the folder it pointed to: forget that folder instead.\n"
	if code != 0 || err != nil || out != want {
		t.Fatalf("code=%d err=%v printed\n%s\nwant\n%s", code, err, out, want)
	}
}

// Without a terminal (confirm is nil), nothing saved is still reported as nothing saved: the
// terminal is needed only to confirm a removal. A saved approval is refused and kept.
func TestForgetWithoutATerminalAsksOnlyWhenSomethingIsSaved(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "never-existed")
	var code int
	var err error
	out := captureStderr(t, func() { code, err = forgetProject(t.Context(), path, nil) })
	if code != 0 || err != nil || !strings.HasPrefix(out, "No network approval is saved for "+path+".\n") {
		t.Fatalf("nothing saved, no terminal: code=%d err=%v out=%s", code, err, out)
	}

	a, repo := servicesProject(t, approveOtherRule, "")
	if code, _, out, err := runApprove(t, a, repo, func(string) bool { return true }); code != 0 || err != nil {
		t.Fatalf("approval: code=%d err=%v out=%s", code, err, out)
	}
	captureStderr(t, func() { code, err = forgetProject(t.Context(), repo, nil) })
	if got := usageBlock(t, err); code != 1 || !strings.Contains(got, `"coop net forget" needs your confirmation in a terminal`) {
		t.Fatalf("saved approval, no terminal: code=%d:\n%s", code, got)
	}
	if access, err := box.ProjectNetworkAccess(t.Context(), a.cfg, repo); err != nil || access.Approval == nil {
		t.Fatalf("a forget with no terminal removed the approval: %+v, %v", access.Approval, err)
	}
}
