package cli

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

func TestForkReworkArgs(t *testing.T) {
	req, err := parseForkReworkArgs([]string{"api", "Check", "the header.", "--task", "a", "--json"})
	if err != nil || req.name != "api" || req.feedback != "Check the header." || !slices.Equal(req.only, []string{"a"}) || !req.json {
		t.Fatalf("parse = %+v, %v", req, err)
	}
	for _, args := range [][]string{
		nil, {"api"}, {"api", "  "}, {"--bogus", "api", "x"}, {"api", "x", "--task"}, {"api", "x", "--json", "--json"},
		{"api", "bad\x01text"}, {"api", strings.Repeat("x", tasks.FeedbackLimit+1)},
	} {
		if _, err := parseForkReworkArgs(args); err == nil {
			t.Errorf("parse %q was accepted", args)
		}
	}
}

func TestForkReworkStartsTheSavedLoopForTheRequest(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	sent := []tasks.ForkFeedback{{TaskID: "fix-it", Round: 1}}
	if got := forkReworkStart(repo, "api", "resumed", sent); !slices.Equal(got, []string{"api", "--loop", "-d", "--task", "fix-it"}) {
		t.Fatalf("start without a continue note = %q", got)
	}
	note := "coop fork api frontier --loop -d --tasks /q --peer codex --stop-after-review --task old --egress open"
	if err := forkspace.WriteWorkerContinue(repo, "api", note); err != nil {
		t.Fatal(err)
	}
	want := []string{"api", "frontier", "--loop", "-d", "--tasks", "/q", "--peer", "codex", "--egress", "open"}
	if got := forkReworkStart(repo, "api", "reopened", sent); !slices.Equal(got, want) {
		t.Fatalf("start of a ready fork's rework = %q, want %q", got, want)
	}
	if got := forkReworkStart(repo, "api", "resumed", sent); !slices.Equal(got, append(want, "--task", "fix-it")) {
		t.Fatalf("start of a task in progress = %q", got)
	}
}
