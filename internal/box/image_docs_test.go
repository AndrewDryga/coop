package box

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
)

// docs/box.md tells a Dockerfile author what the base image contains. Each fact it states is read here
// from the image's definition, so a change to the image fails until the section says the same.
func TestDocsNameWhatTheBaseImageContains(t *testing.T) {
	data, err := os.ReadFile("../../docs/box.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(data), "\n#### What the base contains\n")
	if !ok {
		t.Fatal("docs/box.md has no section on what the base contains")
	}
	section, _, _ = strings.Cut(section, "\n### ")

	recipe, err := BaseDockerfile("amd64")
	if err != nil {
		t.Fatal(err)
	}
	node := regexp.MustCompile(`^node:([0-9.]+)-trixie-slim@`).FindStringSubmatch(pinnedNodeImage)
	if node == nil {
		t.Fatalf("the base starts from %s: say which Debian release that is in docs/box.md and here", pinnedNodeImage)
	}
	shims := agents.LauncherDir + ":/home/node/.asdf/shims"
	const loginShells = "/etc/profile.d/zz-asdf.sh"
	for what, tc := range map[string]struct{ image, docs string }{
		"the working directory": {"\nWORKDIR /workspace\n", "| Working directory | `/workspace` |"},
		"the user":              {"\nUSER node\n", "| User | `node`, with home `/home/node`"},
		"the user's ID":         {"\nARG COOP_BOX_UID=1000\n", "otherwise 1000 |"},
		"asdf's data folder":    {"ASDF_DATA_DIR=/home/node/.asdf ", "data in `/home/node/.asdf` |"},
		"PATH":                  {"PATH=\"" + shims + ":${PATH}\"", "| `PATH`, open and offline | `" + shims + "`, then"},
		"python":                {" python-is-python3 ", "Debian's Python 3, as `python` and `python3` |"},
	} {
		if !strings.Contains(recipe, tc.image) || !strings.Contains(section, tc.docs) {
			t.Errorf("%s: the image has %q: %v, docs/box.md has %q: %v", what, tc.image, strings.Contains(recipe, tc.image), tc.docs, strings.Contains(section, tc.docs))
		}
	}
	for _, want := range []string{
		"from `node:" + node[1] + "-trixie-slim`", "Node.js " + node[1] + " and", "| asdf " + asdfVersion + " with",
		"| Build argument | `COOP_BASE_IMAGE` |", "ENV PATH=\"" + shims + ":${PATH}\"", "> " + loginShells,
	} {
		if !strings.Contains(section, want) {
			t.Errorf("docs/box.md lacks %q", want)
		}
	}
	if !strings.HasPrefix(lockedPath, agents.LauncherDir+":/usr/local/sbin:") || !strings.Contains(section, "| `PATH`, filtered | `"+agents.LauncherDir+"`, then") {
		t.Errorf("the filtered image's PATH is %s; docs/box.md says otherwise", lockedPath)
	}
	template, err := os.ReadFile("../scaffold/templates/dockerfile/asdf")
	if err != nil || !strings.Contains(string(template), "ENV PATH=\""+shims+":${PATH}\"") || !strings.Contains(string(template), loginShells) {
		t.Errorf("the Dockerfile coop init writes orders PATH another way (%v)", err)
	}

	installed := regexp.MustCompile(`(?s) AS distro\nRUN apt-get update \\\n && apt-get install -y --no-install-recommends (.*?)\n && `).FindStringSubmatch(recipe)
	listed := regexp.MustCompile("(?s)```text\n(.*?)```").FindStringSubmatch(section)
	if installed == nil || listed == nil {
		t.Fatal("the package list is missing from the image definition or from docs/box.md")
	}
	want := strings.Fields(strings.ReplaceAll(installed[1], "\\", " "))
	slices.Sort(want)
	if got := strings.Fields(listed[1]); !slices.Equal(got, want) {
		t.Errorf("docs/box.md lists the packages\n%q\nthe image installs\n%q", got, want)
	}
}
