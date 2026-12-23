package box

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

func TestDesktopBriefFilteredMount(t *testing.T) {
	f, _ := filteredFixture(t)
	t.Setenv("HOME", t.TempDir())
	repo := f.record.Project
	putHostFile(t, repo, desktopBrief+"/status.md", "checkout text", 0644)
	root := Mount{Kind: Bind, Source: repo, Target: "/workspace"}
	brief, run, err := desktopBriefMount(repo, root.Target, []Mount{root})
	if err != nil || run == "" || !brief.RO {
		t.Fatalf("brief: %+v %q %v", brief, run, err)
	}
	if _, err := os.Stat(filepath.Join(brief.Source, "status.md")); !os.IsNotExist(err) {
		t.Fatal("checkout content imported")
	}
	f.authorityConfig = &config.Config{ConfigDir: t.TempDir()}
	f.authoritySpec = RunSpec{Repo: repo, DesktopBrief: true, briefSource: brief.Source}
	opts := func() []string { return RenderMounts([]Mount{root, brief}, "", "") }
	if err := f.validateMounts(opts(), nil, nil); err != nil {
		t.Fatal(err)
	}
	brief.RO = false
	if err := f.validateMounts(opts(), nil, nil); err == nil {
		t.Fatal("accepted writable context")
	}
}

func TestDesktopBriefKeepsExistingCovers(t *testing.T) {
	repo := t.TempDir()
	putHostFile(t, repo, desktopBrief+"/status.md", "checkout text", 0644)
	for _, name := range []string{".agent", desktopBrief, desktopBrief + "/conversations"} {
		cover := Mount{Kind: DirDecoy, Target: filepath.Join("/workspace", name), RO: true}
		if _, run, err := desktopBriefMount(repo, "/workspace", []Mount{cover}); err != nil || run != "" {
			t.Fatalf("%s: %s %v", name, run, err)
		}
	}
	putHostFile(t, repo, ".coopignore", desktopBrief+"/loop.log\n", 0644)
	if _, run, err := desktopBriefMount(repo, "/workspace", nil); err != nil || run != "" {
		t.Fatalf("hidden future log: %s %v", run, err)
	}
}
