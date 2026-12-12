package forkctl

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// coop fork ls shows a person's request for changes until the fork publishes a reviewed round after
// it, and coop fork ls --json (and so coop status --json) carries it.
func TestForkLsShowsARequestForChanges(t *testing.T) {
	repo, _, identity, control := forkLoopFixture(t)
	read := func() (string, *forkJSONRequest) {
		t.Helper()
		text, _, raw := listForkStatus(t, control, "perf")
		var status struct {
			Request *forkJSONRequest `json:"requested_changes"`
		}
		if err := json.Unmarshal([]byte(raw), &status); err != nil {
			t.Fatalf("decode fork status %q: %v", raw, err)
		}
		return text, status.Request
	}
	if text, request := read(); request != nil || strings.Contains(text, "Requested changes") {
		t.Fatalf("a fork with no request shows one: %+v\n%s", request, text)
	}
	asked := time.Now().Add(-time.Minute)
	if err := forkspace.WriteChangeRequest(repo, identity, forkspace.RequestResumed, []string{"fix-it"}, 0, asked); err != nil {
		t.Fatal(err)
	}
	text, request := read()
	if request == nil || request.State != "not_answered" || request.AnsweredAt != nil || len(request.Tasks) != 1 || request.Tasks[0] != "fix-it" ||
		!strings.Contains(text, "    Requested changes: not answered\n") {
		t.Fatalf("an open request on a stopped fork: %+v\n%s", request, text)
	}
	if err := forkspace.AnswerChangeRequest(repo, identity, time.Now()); err != nil {
		t.Fatal(err)
	}
	text, request = read()
	if request == nil || request.State != "answered" || request.AnsweredAt == nil || !strings.Contains(text, "    Requested changes: answered ") {
		t.Fatalf("an answered request: %+v\n%s", request, text)
	}
	other := identity
	other.Generation = "00000000000000000000000000000000"
	if err := forkspace.WriteChangeRequest(repo, other, forkspace.RequestAdded, []string{"x"}, 0, asked); err != nil {
		t.Fatal(err)
	}
	if text, request := read(); request != nil || strings.Contains(text, "Requested changes") {
		t.Fatalf("another generation's request is shown: %+v\n%s", request, text)
	}
}

func TestRequestStateFollowsTheFork(t *testing.T) {
	open := &forkspace.ChangeRequest{}
	answered := time.Now()
	for _, c := range []struct {
		status forkStatus
		state  string
		line   string
	}{
		{forkStatus{}, "", ""},
		{forkStatus{Request: open, Running: true}, "working", ""},
		{forkStatus{Request: open, Blocked: 1}, "waiting", "waiting for your decision"},
		{forkStatus{Request: open}, "not_answered", "not answered"},
		{forkStatus{Request: &forkspace.ChangeRequest{AnsweredAt: &answered}, Running: true}, "answered", "answered just now"},
	} {
		if state, line := c.status.requestState(), c.status.requestLine(); state != c.state || line != c.line {
			t.Errorf("%+v: state %q, line %q; want %q, %q", c.status, state, line, c.state, c.line)
		}
	}
}
