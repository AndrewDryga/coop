package box

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/networkstate"
)

func TestDesktopBuildReviewUsesTheVerifiedCopy(t *testing.T) {
	x := newApprovedRebuildFixture(t)
	ctx := t.Context()
	prepare := func() *PreparedProjectBuild {
		b, err := PrepareFilteredProjectBuild(ctx, x.cfg, RunSpec{Repo: x.repo})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		return b
	}
	x.write("ignored.bin", "\x00\x01")
	x.write("build/ignored.txt", "ignored")
	first := prepare()
	review, err := first.Review(ctx, x.cfg, false)
	if err != nil || !review.External || len(review.Changes) == 0 || review.Changes[0].Path != ".agent/Dockerfile" || len(review.Changes[0].Diff) == 0 || !first.StillCurrent(ctx) {
		t.Fatalf("first review: %+v, %v", review, err)
	}
	for _, c := range review.Changes {
		if c.Path == "build/ignored.txt" || c.Path == "ignored.bin" && len(c.Diff) != 0 {
			t.Fatalf("bad preview %+v", c)
		}
	}
	if _, err := buildPreparedFilteredProject(ctx, x.rt, x.cfg, x.d, x.f.store, first, x.candidate, io.Discard); err != nil {
		t.Fatal(err)
	}
	old := x.f.store.BuildText(first.repo, "")
	if old.Files["main.go"].Text != "package main\n" || old.Files["ignored.bin"].Full {
		t.Fatal("missing baseline or retained binary")
	}
	x.write("main.go", "package changed\n")
	if first.StillCurrent(ctx) {
		t.Fatal("edit after review approved")
	}
	second := prepare()
	next, err := second.reviewFiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	diff := second.compareFiles(old.Files, next)
	if diff.External || len(diff.Changes) != 1 || diff.Changes[0].Path != "main.go" || len(diff.Changes[0].Diff) != 2 || diff.Changes[0].Diff[0].Kind != "remove" || diff.Changes[0].Diff[1].Kind != "add" {
		t.Fatalf("diff %+v", diff)
	}
	if err := os.WriteFile(filepath.Join(second.dir, "main.go"), []byte("altered"), 0644); err != nil {
		t.Fatal(err)
	}
	if second.StillCurrent(ctx) {
		t.Fatal("saved file edit approved")
	}
	if _, err := second.Review(ctx, x.cfg, false); err == nil {
		t.Fatal("rendered edited snapshot")
	}
	if x.f.store.BuildText(first.repo, "").Files["main.go"].Text != "package main\n" {
		t.Fatal("a preview replaced the approved copy")
	}
}

func TestDesktopBuildReviewCoversNonTextAndMissingHistory(t *testing.T) {
	b := &PreparedProjectBuild{dockerfile: "Dockerfile"}
	old := map[string]networkstate.BuildFile{
		"gone":       {Digest: "a", Text: "removed\n", Full: true},
		"Dockerfile": {Digest: "a"},
		"script":     {Digest: "a", Text: "same\n", Full: true, Mode: 0644},
	}
	now := map[string]networkstate.BuildFile{
		"Dockerfile": {Digest: "b", Text: "new\n", Full: true},
		"script":     {Digest: "b", Text: "same\n", Full: true, Mode: 0755},
		"link":       {Digest: "c", Mode: uint32(os.ModeSymlink), Text: "target", Full: true},
		"blob":       {Digest: "d"},
	}
	changes := b.compareFiles(old, now)
	if !changes.External || len(changes.Changes) != 5 {
		t.Fatalf("%+v", changes)
	}
	byPath := map[string]BuildChange{}
	for _, c := range changes.Changes {
		byPath[c.Path] = c
	}
	if !strings.Contains(byPath["Dockerfile"].Trigger, "Full file") || byPath["Dockerfile"].Diff[0].Text != "new" || byPath["script"].Diff[0].Text != "mode 0644 -> 0755" || byPath["link"].Diff[0].Text != "target" || byPath["gone"].Operation != "delete" || byPath["blob"].Trigger == "" {
		t.Fatalf("%+v", changes)
	}
}
