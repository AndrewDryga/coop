package scaffold

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

// ToolProbe is one language the project uses and the command that prints its toolchain's version.
// The command is fixed in the detection tables (gates.go): nothing in it comes from the project.
type ToolProbe struct {
	Lang string   // "go"
	Name string   // "Go"
	Argv []string // "go", "version"
}

// ToolProbes lists the version command of every language DetectStacks and DetectLanguages find in
// repo, in their order. coop init --check-tools runs them in the project's box.
func ToolProbes(repo string) []ToolProbe {
	stacks, languages := DetectStacks(repo), DetectLanguages(repo)
	pinned := namedTools(repo)
	var out []ToolProbe
	for _, st := range knownStacks {
		if !slices.Contains(stacks, st.lang) {
			continue
		}
		argv := st.probe
		// OpenTofu installs tofu and no terraform, as the commit check knows too.
		if st.lang == "terraform" && !pinned["terraform"] && (pinned["opentofu"] || pinned["tofu"]) {
			argv = []string{"tofu", "version"}
		}
		out = append(out, ToolProbe{Lang: st.lang, Name: st.name, Argv: argv})
	}
	for _, l := range otherLanguages {
		if slices.Contains(languages, l.lang) {
			out = append(out, ToolProbe{Lang: l.lang, Name: l.name, Argv: l.probe})
			if l.lang == "java" {
				for _, tool := range javaPins(repo)[1:] {
					switch tool {
					case "maven":
						out = append(out, ToolProbe{Lang: tool, Name: "Maven", Argv: []string{"mvn", "--version"}})
					case "gradle":
						out = append(out, ToolProbe{Lang: tool, Name: "Gradle", Argv: []string{"gradle", "--version"}})
					}
				}
			}
		}
	}
	return out
}

// ToolRequirements names what a tool check was made against inside the project: .tool-versions, the
// box Dockerfile at dockerfile (a path inside repo) and the probes. It changes when any of them
// does, so a saved result is shown only for the requirements it was checked against. A file that is
// missing, and one Coop cannot read, each count as a state of their own.
func ToolRequirements(repo, dockerfile string, probes []ToolProbe) string {
	h := sha256.New()
	part := func(label, value string) { fmt.Fprintf(h, "%s\x00%d\x00%s\x00", label, len(value), value) }
	root, err := os.OpenRoot(repo)
	if err != nil {
		part("root", "unreadable")
	} else {
		defer root.Close()
		for _, rel := range []string{".tool-versions", dockerfile} {
			data, err := readRegular(root, rel, rel)
			switch {
			case err == nil:
				part("file", string(data))
			case errors.Is(err, os.ErrNotExist):
				part("missing", "")
			default:
				part("unreadable", "")
			}
		}
	}
	for _, p := range probes {
		part("probe", p.Lang+"\x00"+strings.Join(p.Argv, "\x00"))
	}
	// A saved reply also tells the user which versions to install. A
	// new mise pin, for example, can change that advice without changing
	// the command used to probe the image.
	for _, tc := range Toolchains(repo, DetectStacks(repo)) {
		part("tool", tc.Name)
		for _, pin := range tc.Pins {
			part("pin", pin)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
