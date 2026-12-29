package scaffold

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Every language setup detects has a version command, and each word of it is plain: the check
// writes these words into the script a box runs.
func TestEveryDetectedLanguageHasAPlainVersionCommand(t *testing.T) {
	plain := regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$|^--?[a-z]+$`)
	probes := map[string][]string{}
	for _, st := range knownStacks {
		probes[st.lang] = st.probe
	}
	for _, l := range otherLanguages {
		probes[l.lang] = l.probe
	}
	for lang, argv := range probes {
		if len(argv) < 2 {
			t.Errorf("%s has no version command: %q", lang, argv)
		}
		for _, word := range argv {
			if !plain.MatchString(word) {
				t.Errorf("%s: version command word %q is not plain", lang, word)
			}
		}
	}
}

func write(t *testing.T, repo, rel, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, rel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, rel), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func probeLines(repo string) []string {
	var out []string
	for _, p := range ToolProbes(repo) {
		out = append(out, p.Lang+"="+p.Name+"="+strings.Join(p.Argv, " "))
	}
	return out
}

func TestToolProbesFollowDetection(t *testing.T) {
	repo := t.TempDir()
	if got := ToolProbes(repo); len(got) != 0 {
		t.Fatalf("an empty project has no tools to check, got %v", got)
	}
	write(t, repo, "go.mod", "module example.com/x\n\ngo 1.24\n")
	write(t, repo, "package.json", "{}\n")
	write(t, repo, "Gemfile", "")
	want := []string{"go=Go=go version", "javascript=JavaScript=node --version", "ruby=Ruby=ruby --version"}
	if got := probeLines(repo); !slices.Equal(got, want) {
		t.Fatalf("ToolProbes = %v, want %v", got, want)
	}
	// Every detected language is in the list: the two detectors and the probes cannot drift.
	detected := append(DetectStacks(repo), DetectLanguages(repo)...)
	if len(detected) != len(want) {
		t.Fatalf("detected %v, probes %v", detected, want)
	}
}

func TestToolProbesUseTofuWhereOnlyOpenTofuIsPinned(t *testing.T) {
	repo := t.TempDir()
	write(t, repo, "main.tf", "")
	if got := probeLines(repo); !slices.Equal(got, []string{"terraform=Terraform=terraform version"}) {
		t.Fatalf("ToolProbes = %v", got)
	}
	write(t, repo, ".tool-versions", "opentofu 1.9.0\n")
	if got := probeLines(repo); !slices.Equal(got, []string{"terraform=Terraform=tofu version"}) {
		t.Fatalf("ToolProbes with opentofu pinned = %v", got)
	}
}

func TestToolRequirementsChangeWithEachInput(t *testing.T) {
	repo := t.TempDir()
	write(t, repo, "go.mod", "module example.com/x\n\ngo 1.24\n")
	sum := func() string { return ToolRequirements(repo, ".agent/Dockerfile", ToolProbes(repo)) }
	seen := map[string]string{"start": sum()}
	if sum() != seen["start"] {
		t.Fatal("the same project gave two different sums")
	}
	step := func(name string, change func()) {
		t.Helper()
		change()
		got := sum()
		for earlier, value := range seen {
			if value == got {
				t.Fatalf("after %q the sum equals the one after %q", name, earlier)
			}
		}
		seen[name] = got
	}
	step("mise pin", func() { write(t, repo, "mise.toml", "[tools]\ngo = \"1.25.0\"\n") })
	step("updated mise pin", func() { write(t, repo, "mise.toml", "[tools]\ngo = \"1.25.1\"\n") })
	step("a .tool-versions", func() { write(t, repo, ".tool-versions", "golang 1.24.0\n") })
	step("another version", func() { write(t, repo, ".tool-versions", "golang 1.24.1\n") })
	step("a box Dockerfile", func() { write(t, repo, ".agent/Dockerfile", "FROM coop-box\n") })
	step("another Dockerfile", func() { write(t, repo, ".agent/Dockerfile", "FROM coop-box\nRUN true\n") })
	step("another language", func() { write(t, repo, "package.json", "{}\n") })
	step("an unreadable .tool-versions", func() {
		if err := os.Remove(filepath.Join(repo, ".tool-versions")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(repo, ".tool-versions"), 0o755); err != nil {
			t.Fatal(err)
		}
	})
}

func TestProbesAndSuggestionsRespectPinnedTools(t *testing.T) {
	node := t.TempDir()
	write(t, node, ".tool-versions", "node 22.11.0\n")
	if got := probeLines(node); !slices.Equal(got, []string{"javascript=JavaScript=node --version"}) {
		t.Errorf("probes for pinned Node = %v", got)
	}
	java := t.TempDir()
	write(t, java, ".tool-versions", "java temurin-21.0.5+11.0.LTS\n")
	write(t, java, "pom.xml", "<project><properties><java.version>21</java.version></properties></project>")
	got := Toolchains(java, DetectStacks(java))
	if len(got) != 1 || !slices.Equal(got[0].Pins, []string{"maven <version>"}) || got[0].Major != "" || len(got[0].MajorFiles) != 0 {
		t.Errorf("suggestions with Java already pinned = %+v", got)
	}
}

func TestWrapperlessBuildTools(t *testing.T) {
	repo := t.TempDir()
	write(t, repo, "pom.xml", "<project/>")
	write(t, repo, "settings.gradle.kts", "")
	if got := probeLines(repo); !slices.Equal(got, []string{"java=Java=java -version", "maven=Maven=mvn --version", "gradle=Gradle=gradle --version"}) {
		t.Error(got)
	}
	write(t, repo, "mvnw", "")
	write(t, repo, "gradlew", "")
	if got := probeLines(repo); !slices.Equal(got, []string{"java=Java=java -version"}) {
		t.Error(got)
	}
}
