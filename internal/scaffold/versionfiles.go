package scaffold

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// The box installs tools from the root .tool-versions alone. A project that pins its tools for mise,
// nvm, nodenv or corepack instead ran whatever the box had, so setup reads those files too, to
// offer the same pins as .tool-versions lines. They are read and never run.

// BoxNodeMajor is the Node.js release line in Coop's box. internal/box pins the image, and a test
// there holds the two equal.
const BoxNodeMajor = "26"

// NamedVersion is what a version file other than .tool-versions says about a tool, named as in asdf.
type NamedVersion struct {
	File    string // ".nvmrc"
	Tool    string // "nodejs"
	Version string // "20.11.1", or what the file says when that is no exact release: "20"
}

// namedVersion is a version safe to show and to compare. A box can write the files.
var namedVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+/-]{0,63}$`)

// asdfRelease is an exact version of release's shape, or an Elixir build for one Erlang release.
var asdfRelease = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-otp-[0-9]+)?$`)

// miseFile is the tools table of the project's mise configuration.
type miseFile struct {
	name  string            // "mise.toml", or "" when the project has none
	tools map[string]string // by asdf name, the version; "" where the entry is more than one version
	bad   bool              // the file is there and its tools could not be read
}

// readMise reads the tools table and nothing else of mise's configuration: its settings, templates
// and tasks are mise's own.
func readMise(repo string) miseFile {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return miseFile{}
	}
	defer root.Close()
	for _, name := range []string{"mise.toml", ".mise.toml"} {
		data, err := readRegular(root, name, name)
		if os.IsNotExist(err) {
			continue
		}
		var config struct {
			Tools map[string]any `toml:"tools"`
		}
		if err != nil || toml.Unmarshal(data, &config) != nil {
			return miseFile{name: name, bad: true}
		}
		out := miseFile{name: name, tools: map[string]string{}}
		for tool, value := range config.Tools {
			version, _ := value.(string)
			if !namedVersion.MatchString(version) {
				version = ""
			}
			out.tools[asdfPlugin(strings.TrimPrefix(strings.ToLower(tool), "core:"))] = version
		}
		return out
	}
	return miseFile{}
}

// release is the version of tool when the file names an exact one, which asdf installs as written.
func (m miseFile) release(tool string) string {
	if v := m.tools[tool]; asdfRelease.MatchString(v) {
		return v
	}
	return ""
}

// MiseLeftovers are the tools in the project's mise file that .tool-versions lacks and no Toolchain
// offers, sorted, with the file's name. unreadable is a file whose tools co:op could not read. A name
// is mise's own and may be no asdf plugin, so setup lists it and offers no pin.
func MiseLeftovers(repo string, offered []Toolchain) (file string, tools []string, unreadable bool) {
	mise := readMise(repo)
	data, _ := readToolVersions(repo)
	installed, idle := installedTools(data), idleTools(data)
	for tool, version := range mise.tools {
		pinned := func(tc Toolchain) bool {
			return slices.ContainsFunc(tc.Pins, func(pin string) bool { return strings.HasPrefix(pin, tool+" ") })
		}
		// A Node.js version is offered, or is of the box's own line.
		if tool == "nodejs" && version != "" || installed[tool] || idle[tool] != "" || slices.ContainsFunc(offered, pinned) {
			continue
		}
		tools = append(tools, tool)
	}
	slices.Sort(tools)
	return mise.name, tools, mise.bad
}

// NestedTools is a .tool-versions below the root with versions the box image lacks.
type NestedTools struct {
	File     string
	Versions []string // "golang 1.25.1"
}

// NestedToolVersions lists, for files as SurveyFolders finds them, the versions that neither the root
// .tool-versions nor a pin in offered installs. In such a folder asdf looks for that very version, so
// the root's own does not stand in for it. A file that cannot be read is left out.
func NestedToolVersions(repo string, files []string, offered []Toolchain) []NestedTools {
	if len(files) == 0 {
		return nil
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil
	}
	defer root.Close()
	data, _ := readToolVersions(repo)
	installed := map[string]bool{}
	for _, v := range installedVersions(data) {
		installed[v] = true
	}
	for _, tc := range offered {
		for _, pin := range tc.Pins {
			installed[pin] = true
		}
	}
	var out []NestedTools
	for _, file := range files {
		data, err := readRegular(root, file, file)
		if err != nil {
			continue
		}
		nested := NestedTools{File: file}
		for _, v := range installedVersions(data) {
			if !installed[v] && !slices.Contains(nested.Versions, v) {
				nested.Versions = append(nested.Versions, v)
			}
		}
		if len(nested.Versions) > 0 {
			out = append(out, nested)
		}
	}
	return out
}

// wholeRelease is, for each tool whose asdf plugin downloads or builds exactly the release it is
// given, the versions that name one of its release lines and no release. mise picks a release for
// them; asdf does not, so the box build fails. Go numbers every release x.y.z since 1.21.
var wholeRelease = map[string]*regexp.Regexp{
	"golang":    regexp.MustCompile(`^(1|1\.(2[1-9]|[3-9][0-9]))$`),
	"nodejs":    partOfThree,
	"opentofu":  partOfThree,
	"pnpm":      partOfThree,
	"python":    partOfThree,
	"terraform": partOfThree,
}

var partOfThree = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// ShortVersions lists the versions in .tool-versions that name a release line where the box build
// needs a release, each with its tool as the file names it.
func ShortVersions(repo string) []NamedVersion {
	data, _ := readToolVersions(repo)
	var out []NamedVersion
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		for _, v := range f[1:] {
			if short := wholeRelease[asdfPlugin(strings.ToLower(f[0]))]; short != nil && short.MatchString(v) {
				out = append(out, NamedVersion{".tool-versions", f[0], v})
			}
		}
	}
	return out
}

// nodeTool is a Node.js version or package manager the project names and the box lacks.
type nodeTool struct {
	name string // as coop init names it: "Node.js 20", "pnpm"
	NamedVersion
}

// nodeTools lists them. The box's npm comes with its Node.js; it has no pnpm, Yarn or corepack.
func nodeTools(repo string, mise miseFile) []nodeTool {
	var out []nodeTool
	if node := nodeVersion(repo, mise); node.Version != "" {
		out = append(out, nodeTool{"Node.js " + node.Version, node})
	}
	for _, manager := range []struct{ name, tool, lock string }{{"pnpm", "pnpm", "pnpm-lock.yaml"}, {"Yarn", "yarn", "yarn.lock"}} {
		named := packageManager(repo, manager.tool)
		if version, ok := mise.tools[manager.tool]; ok && named.Tool == "" {
			named = NamedVersion{mise.name, manager.tool, version}
		}
		if named.Tool == "" && regularFile(repo, manager.lock) {
			named = NamedVersion{Tool: manager.tool}
		}
		if named.Tool != "" {
			out = append(out, nodeTool{manager.name, named})
		}
	}
	return out
}

// nodeRelease is a Node.js version as nvm and nodenv write it, in whole or in part, and nodeCodename
// the name of one long-term release line. Every other alias, such as lts/* or node, asks for a
// current release, which the box has.
var (
	nodeRelease  = regexp.MustCompile(`^v?([0-9]+)((?:\.[0-9]+){0,2})$`)
	nodeCodename = regexp.MustCompile(`^lts/[a-z]+$`)
)

// nodeVersion is the Node.js version the project names when it is of another release line than the
// box's. A project on the box's own line runs on the box's Node.js.
func nodeVersion(repo string, mise miseFile) NamedVersion {
	named := []NamedVersion{
		{".nvmrc", "nodejs", versionLine(repo, ".nvmrc")},
		{".node-version", "nodejs", versionLine(repo, ".node-version")},
		{mise.name, "nodejs", mise.tools["nodejs"]},
	}
	for _, v := range named {
		if m := nodeRelease.FindStringSubmatch(v.Version); m != nil {
			if m[1] == BoxNodeMajor {
				return NamedVersion{}
			}
			v.Version = m[1] + m[2]
			return v
		}
		if nodeCodename.MatchString(v.Version) {
			return v
		}
		if v.Version != "" {
			return NamedVersion{}
		}
	}
	return NamedVersion{}
}

var packageManagerSpec = regexp.MustCompile(`^(pnpm|yarn)@([0-9]+\.[0-9]+\.[0-9]+)(?:\+[A-Za-z0-9.]+)?$`)

// packageManager is the exact version package.json's packageManager names, when it names tool.
func packageManager(repo, tool string) NamedVersion {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return NamedVersion{}
	}
	defer root.Close()
	data, err := readRegular(root, "package.json", "package.json")
	if err != nil {
		return NamedVersion{}
	}
	var manifest struct {
		PackageManager string `json:"packageManager"`
	}
	if json.Unmarshal(data, &manifest) != nil {
		return NamedVersion{}
	}
	if m := packageManagerSpec.FindStringSubmatch(manifest.PackageManager); m != nil && m[1] == tool {
		return NamedVersion{"package.json", tool, m[2]}
	}
	return NamedVersion{}
}
