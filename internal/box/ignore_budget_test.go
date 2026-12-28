package box

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// The root combines global, info/exclude and root patterns in Git order.
// Keep nested Phoenix, Terraform and editor rules in the same policy.
func TestIgnoredHiddenMixedProject(t *testing.T) {
	pinHome(t)
	repo, _ := gitrepo.New(t)
	data, err := os.ReadFile("testdata/ignore-mixed.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range strings.Split(string(data), "-- ")[1:] {
		name, body, ok := strings.Cut(file, " --\n")
		if !ok {
			t.Fatal("bad ignore fixture")
		}
		writeRepoFile(t, filepath.Join(repo, name), body)
	}
	m, err := ignoredHidden(repo, nil, fsfilter.Profile{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (fsfilter.Policy{Ignored: m.steps}).Compile(1); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d transitions", len(m.steps))
	var names []string
	for _, prefix := range []string{"", "portal/apps/emisar_web/priv/static/", "portal/apps/emisar_web/priv/static/dir/", "portal/apps/emisar_web/priv/static/.dir/"} {
		for _, suffix := range []string{".state.tfstate.json", ".state.tfstate", ".state.tfvars.example", ".crash.test.log", ".local_override.tf", ".settings", ".image.gz", ".x-/" + strings.Repeat("b", 31) + ".png"} {
			names = append(names, prefix+suffix)
		}
		for n := 0; n <= 65; n++ {
			names = append(names, prefix+".x-"+strings.Repeat("a", n)+".png", prefix+".x-"+strings.Repeat("-", n)+".z", prefix+".x-"+strings.Repeat("é", n)+".min.js")
		}
	}
	cmd := exec.Command("git", "check-ignore", "--no-index", "-z", "--stdin")
	cmd.Dir = repo
	cmd.Env = append(gitrepo.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	cmd.Stdin = strings.NewReader(strings.Join(names, "\x00") + "\x00")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	matches := map[string]bool{}
	for name := range strings.SplitSeq(string(out), "\x00") {
		matches[name] = true
	}
	for _, name := range names {
		if m.private(name, false, fsfilter.Profile{}) != matches[name] {
			t.Errorf("%q: Git ignored = %v", name, matches[name])
		}
	}
}

func TestIgnoreBudgetLocation(t *testing.T) {
	pinHome(t)
	repo, _ := gitrepo.New(t)
	const file = "src/.gitignore"
	writeRepoFile(t, filepath.Join(repo, file), "# header\n\n"+strings.Repeat("x", 8193)+"\n")
	_, err := ignoredHidden(repo, nil, fsfilter.Profile{}, nil)
	if err == nil || !strings.Contains(err.Error(), file+":3") {
		t.Fatalf("missing pattern location: %v", err)
	}
}

func TestIgnoredHiddenOverlappingGaps(t *testing.T) {
	const long = "????????????????????????????????"
	rules, err := ignoreLines(".gitignore", ".", "*-??.*\n*_???.*\n*-"+long+".*\n!*_"+long+".*\n!*.keep\n", fsfilter.Profile{})
	if err != nil {
		t.Fatal(err)
	}
	m, err := compileIgnore(rules)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{
		".x-12.js": true, ".x-1.js": false, ".x_123.js": true, ".x_12.js": false,
		".x-" + strings.Repeat("a", 32) + ".js": true, ".x-" + strings.Repeat("a", 32) + ".keep": false,
		".x-12._" + strings.Repeat("a", 32) + ".js": false,
		".x-/" + strings.Repeat("a", 31) + ".js":    false,
	} {
		if got := m.private(name, false, fsfilter.Profile{}); got != want {
			t.Errorf("private(%q) = %v", name, got)
		}
	}
}

// The saved draft includes the transition table in its policy digest.
func TestIgnoredHiddenDraftIdentity(t *testing.T) {
	rules, err := ignoreLines(".gitignore", ".", "*.a.*\n*.b.*\n", fsfilter.Profile{})
	if err != nil {
		t.Fatal(err)
	}
	m, err := compileIgnore(rules)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	if err := binary.Write(h, binary.LittleEndian, m.steps); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", h.Sum(nil)); got != "f3ed51f13fce7c6a5cca398b110b6f864166526af6760abcb22495cf0ffc4d8a" {
		t.Fatalf("existing draft ignore table changed: %s", got)
	}
}

// Each word can occur independently in a name. A single table would
// remember every subset of words until it saw the extension.
func overlappingIgnorePatterns() string {
	var b strings.Builder
	for i := range 24 {
		fmt.Fprintf(&b, "*word%02d*.txt\n", i)
	}
	return b.String() + "!.word03-public.txt\n"
}

func TestIgnoreGroupOrder(t *testing.T) {
	pinHome(t)
	root, _ := gitrepo.New(t)
	writeRepoFile(t, filepath.Join(root, "src/.gitignore"), overlappingIgnorePatterns()+".word03-public.txt/\n")
	m, err := ignoredHidden(root, nil, fsfilter.Profile{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.steps[0].To&fsfilter.IgnoreGroups == 0 {
		t.Fatal("fixture no longer exercises ordered groups")
	}
	if _, err := (fsfilter.Policy{Ignored: m.steps}).Compile(1); err != nil {
		t.Fatal(err)
	}
	var names []string
	for i := range 26 {
		for _, s := range []string{"src/.word%02dx.txt", "src/.word%02d-public.txt", "src/nested/.word%02d.txt", "src/.word%02d.md", ".word%02dx.txt"} {
			names = append(names, fmt.Sprintf(s, i))
		}
	}
	cmd := exec.Command("git", "check-ignore", "--no-index", "-z", "--stdin")
	cmd.Dir = root
	cmd.Env = append(gitrepo.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	cmd.Stdin = strings.NewReader(strings.Join(names, "\x00") + "\x00")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if m.private(name, false, fsfilter.Profile{}) != strings.Contains("\x00"+string(out), "\x00"+name+"\x00") {
			t.Errorf("Git disagrees for %s", name)
		}
	}
	if !m.private("src/.word03-public.txt", true, fsfilter.Profile{}) || !m.private("src/.word03-public.txt/a", false, fsfilter.Profile{}) || m.private("src/.git/.word03x.txt", false, fsfilter.Profile{}) {
		t.Fatal("lost directory or subtree exception")
	}
}
