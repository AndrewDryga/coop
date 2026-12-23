package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
)

func TestApprovePrivateFoldersNeedsTheExactSharingReview(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	const base = "box:\n  egress: filtered\n  private: "
	a, repo := servicesProject(t, base+"[build, packages]\n", "")
	r, err := box.ReviewPrivateFolders(repo, []string{"build", "packages"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Approve(t.Context()); err != nil {
		t.Fatal(err)
	}
	if doc, _ := approveJSONRun(t, a); doc.Pending {
		t.Fatal(doc)
	}
	writeProjectFile(t, repo, base+"[build/cache, packages]\n")
	doc, _ := approveJSONRun(t, a)
	folders := doc.PrivateFolders
	if !doc.Pending || folders == nil || !slices.Equal(folders.Share, []string{"build"}) || !slices.Equal(folders.Display, []string{"Share  build", "Keep private  build/cache", "Keep private  packages"}) {
		t.Fatalf("folder review: %+v", folders)
	}
	if pending := dependenciesPending(t, a, repo); !slices.Equal(pending, []string{"private_folders"}) {
		t.Fatal(pending)
	}
	if code, _, err := approveYes(t, a, doc.Digest); code == 0 || err == nil || !strings.Contains(err.Error(), shareFoldersFlag) {
		t.Fatalf("old client: %d %v", code, err)
	}
	writeProjectFile(t, repo, base+"[build/out, packages]\n")
	if code, _, err := approveYes(t, a, doc.Digest, shareFoldersFlag); code == 0 || err == nil {
		t.Fatal("stale review was accepted")
	}
	changed, _ := approveJSONRun(t, a)
	if !changed.Pending || changed.Digest == doc.Digest {
		t.Fatalf("changed child: %+v", changed)
	}
	if code, out, err := approveYes(t, a, changed.Digest, shareFoldersFlag); code != 0 || err != nil || !strings.Contains(out, shareFoldersApproved) {
		t.Fatalf("save: %d %v %s", code, err, out)
	}
	if again, _ := approveJSONRun(t, a); again.Pending || again.PrivateFolders != nil {
		t.Fatal(again)
	}
	writeProjectFile(t, repo, "box:\n  egress: filtered\n")
	for _, yes := range []bool{false, true} {
		var text strings.Builder
		code, err := approvePrivateFolders(t.Context(), &text, repo, func(prompt string) bool {
			if prompt != shareFoldersPrompt {
				t.Fatal(prompt)
			}
			return yes
		})
		if err != nil || (code == 0) != yes || !strings.Contains(text.String(), "Share  build/out") || !strings.Contains(text.String(), "Share  packages") {
			t.Fatalf("terminal: %d %v %s", code, err, text.String())
		}
		again, _ := approveJSONRun(t, a)
		if again.Pending == yes {
			t.Fatalf("after answer %v: %+v", yes, again)
		}
	}
}
