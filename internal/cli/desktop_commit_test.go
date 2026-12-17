package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
)

func TestDesktopCommitMessageIsolation(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".coopignore"), []byte("private.md\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A file hidden at launch stays private even if the box renames it.
	private := filepath.Join(dir, "private.md")
	if err := os.WriteFile(private, []byte("notes"), 0600); err != nil {
		t.Fatal(err)
	}
	mounts, err := box.ComputeMounts(dir, "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if err := box.RememberHiddenFiles(dir, "/workspace", mounts); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(private, filepath.Join(dir, "notes.md")); err != nil {
		t.Fatal(err)
	}
	read := func(name, patch string) error {
		data, _ := json.Marshal(commitDraft{Paths: []string{name}, Patch: patch})
		_, err := readCommitDraft(dir, bytes.NewReader(data))
		return err
	}
	for _, name := range []string{"private.md", "notes.md", ".env", "../outside", "/abs"} {
		if err := read(name, "+change"); err == nil {
			t.Fatalf("accepted %s", name)
		}
	}
	if err := read("readme", strings.Repeat("a", 65537)); err == nil {
		t.Fatal("oversized patch accepted")
	}
	if err := read("readme", "+change"); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Homes: true}
	for _, provider := range []string{"codex", "claude"} {
		spec := draftSpec(cfg, dir, provider, commitDraft{Patch: "+chosen"}, io.Discard)
		if slices.Contains(spec.Cmd, "--skip-git-repo-check") != (provider == "codex") {
			t.Errorf("unexpected empty workspace arguments for %s", provider)
		}
		if !spec.FormatCorrection || !spec.AgentCommand || !spec.RepoReadOnly || !spec.Batch || spec.Network || spec.Serve || spec.Cache || spec.TaskTools != nil || len(spec.Peers) != 0 || spec.Agent != provider || !strings.HasSuffix(spec.Cmd[len(spec.Cmd)-1], "+chosen") {
			t.Errorf("unexpected %s draft mode", provider)
		}
	}
}

func TestDesktopCommitMessageReply(t *testing.T) {
	var out bytes.Buffer
	const want = "Raise the request limit\n\nAllow ten requests per minute."
	code, err := writeCommitDraft(&out, "\n"+want+" \n")
	var got string
	if err != nil || code != 0 || json.Unmarshal(out.Bytes(), &got) != nil || got != want {
		t.Fatalf("code %d, err %v, reply %q", code, err, out.String())
	}
	for _, invalid := range []string{"  ", "message\x00", strings.Repeat("x", 4097)} {
		out.Reset()
		if code, err := writeCommitDraft(&out, invalid); err == nil || code == 0 || out.Len() != 0 {
			t.Fatal("invalid reply reached the composer")
		}
	}
}

func TestDesktopPullRequestSummary(t *testing.T) {
	dir := t.TempDir()
	input := `{"target":"codex","pr":{"tasks":[{"title":"Save search","completed":["Keep filters"]}],"commits":["Remember filters"],"log":"private"}}`
	d, err := readCommitDraft(dir, strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	spec := draftSpec(&config.Config{Homes: true}, dir, "codex", d, io.Discard)
	prompt := spec.Cmd[len(spec.Cmd)-1]
	if !spec.RepoReadOnly || !spec.FormatCorrection || spec.Network || !strings.Contains(prompt, "pull request") || !strings.Contains(prompt, "Keep filters") || !strings.Contains(prompt, "Remember filters") || strings.Contains(prompt, "private") {
		t.Fatal("unexpected PR draft input or sandbox")
	}
	for _, invalid := range []string{
		`{"pr":{}}`,
		`{"pr":{"commits":["test"]},"paths":["readme"]}`,
		`{"pr":{"commits":["test"]},"patch":"extra"}`,
		`{"pr":{"commits":["test"]},"patch":"extra","paths":[".env"]}`,
		strings.Replace(input, "Save search", strings.Repeat("a", 65537), 1),
		strings.Replace(input, "Save search", "-----BEGIN OPENSSH PRIVATE KEY-----", 1),
	} {
		if _, err := readCommitDraft(dir, strings.NewReader(invalid)); err == nil {
			t.Error("accepted invalid PR draft")
		}
	}
}
