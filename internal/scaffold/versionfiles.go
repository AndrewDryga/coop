package scaffold

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/pelletier/go-toml/v2"
)

// The box installs tools from the root .tool-versions alone. A project that pins its tools for mise,
// nvm, nodenv, corepack or Bun instead ran whatever the box had, so setup reads those files too, to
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

// miseTools is the tools table of the project's mise configuration.
type miseTools struct {
	tools map[string]NamedVersion // by asdf name; a Version is "" where the entry is more than one version
	bad   string                  // the first file whose tools could not be read, or ""
}

// miseFiles are the places mise reads a project's configuration from, its own order of precedence. One
// that ends in a slash is a folder of fragments.
var miseFiles = []string{".mise.toml", "mise.toml", "mise/config.toml", "mise/conf.d/", ".mise/config.toml", ".mise/conf.d/",
	".config/mise.toml", ".config/mise/mise.toml", ".config/mise/config.toml", ".config/mise/conf.d/"}

// maxMiseFragments bounds one such folder, which a box can fill.
const maxMiseFragments = 100

// miseFragments are the files mise reads from the folder dir, in its order of precedence: the mise.toml
// of each folder inside it, then its own *.toml files, the last name first. A name that starts with a
// dot is no fragment. The open never waits on a FIFO.
func miseFragments(root *os.Root, dir string) ([]string, error) {
	folder, err := root.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	defer folder.Close()
	entries, err := folder.ReadDir(maxMiseFragments + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > maxMiseFragments {
		return nil, fmt.Errorf("%s holds more than %d files", dir, maxMiseFragments)
	}
	var files, folders []string
	for _, e := range entries {
		switch name := e.Name(); {
		case strings.HasPrefix(name, "."):
		case strings.HasSuffix(name, ".toml") && !e.IsDir():
			files = append(files, path.Join(dir, name))
		case !e.Type().IsRegular():
			folders = append(folders, path.Join(dir, name, "mise.toml"))
		}
	}
	slices.Sort(files)
	slices.Sort(folders)
	out := append(files, folders...)
	slices.Reverse(out)
	return out, nil
}

// readMise reads the tools tables and nothing else of mise's configuration: its settings, templates
// and tasks are mise's own. As in mise, each tool is the first file's that names it. A file that cannot
// be read could change what the ones after it say, so those are left out.
func readMise(repo string) miseTools {
	out := miseTools{tools: map[string]NamedVersion{}}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return out
	}
	defer root.Close()
	for _, place := range miseFiles {
		names := []string{place}
		if dir, ok := strings.CutSuffix(place, "/"); ok {
			if names, err = miseFragments(root, dir); err != nil {
				out.bad = dir
				return out
			}
		}
		for _, name := range names {
			if !out.read(root, name) {
				return out
			}
		}
	}
	return out
}

// read adds the tools of the file name that no file before it named, and reports whether it could.
func (m *miseTools) read(root *os.Root, name string) bool {
	data, err := readRegular(root, name, name)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) { // a file named mise is no folder of it
		return true
	}
	var config struct {
		Tools map[string]any `toml:"tools"`
	}
	if err != nil || toml.Unmarshal(data, &config) != nil {
		m.bad = name
		return false
	}
	for tool, value := range config.Tools {
		version, _ := value.(string)
		if !namedVersion.MatchString(version) {
			version = ""
		}
		tool = asdfPlugin(strings.TrimPrefix(strings.ToLower(tool), "core:"))
		if _, named := m.tools[tool]; !named {
			m.tools[tool] = NamedVersion{name, tool, version}
		}
	}
	return true
}

// release is the version of tool when the file names an exact one, which asdf installs as written.
func (m miseTools) release(tool string) string {
	if v := m.tools[tool].Version; asdfRelease.MatchString(v) {
		return v
	}
	return ""
}

// MiseLeftovers are the tools in the project's mise files that .tool-versions lacks and no Toolchain
// offers, sorted, with the files that name them. unreadable is a file whose tools co:op could not read,
// or "". A name is mise's own and may be no asdf plugin, so setup lists it and offers no pin.
func MiseLeftovers(repo string, offered []Toolchain) (files, tools []string, unreadable string) {
	mise := readMise(repo)
	data, _ := readToolVersions(repo)
	installed, idle := installedTools(data), idleTools(data)
	for tool, named := range mise.tools {
		pinned := func(tc Toolchain) bool {
			return slices.ContainsFunc(tc.Pins, func(pin string) bool { return strings.HasPrefix(pin, tool+" ") })
		}
		// A Node.js version is offered, or is of the box's own line.
		if tool == "nodejs" && named.Version != "" || installed[tool] || idle[tool] != "" || slices.ContainsFunc(offered, pinned) {
			continue
		}
		tools = append(tools, tool)
		if !slices.Contains(files, named.File) {
			files = append(files, named.File)
		}
	}
	slices.Sort(tools)
	slices.Sort(files)
	return files, tools, mise.bad
}

// NestedTools is a .tool-versions below the root with versions the box image lacks.
type NestedTools struct {
	File     string
	Versions []string // "golang 1.25.1"
}

// maxNestedRead bounds how many version files below the root NestedToolVersions and NestedNodeVersions
// each read. A box can make any number of them.
const maxNestedRead = 200

// NestedToolVersions lists, for files as SurveyFolders finds them, the versions that neither the root
// .tool-versions nor a pin in offered installs. In such a folder asdf looks for that very version, so
// the root's own does not stand in for it. A file that cannot be read is left out. It stops at limit
// files with such versions, or at maxNestedRead files, and unread is how many it did not look at.
func NestedToolVersions(repo string, files []string, offered []Toolchain, limit int) (out []NestedTools, unread int) {
	if len(files) == 0 {
		return nil, 0
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, 0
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
	for i, file := range files {
		if len(out) == limit || i == maxNestedRead {
			return out, len(files) - i
		}
		data, err := readRegular(root, file, file)
		if err != nil {
			continue
		}
		nested, seen := NestedTools{File: file}, map[string]bool{}
		for _, v := range installedVersions(data) {
			if !installed[v] && !seen[v] {
				seen[v] = true
				nested.Versions = append(nested.Versions, v)
			}
		}
		if len(nested.Versions) > 0 {
			out = append(out, nested)
		}
	}
	return out, 0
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
	for _, f := range toolLines(data) {
		for _, v := range f[1:] {
			if short := wholeRelease[asdfPlugin(lowerASCII(f[0]))]; short != nil && short.MatchString(v) {
				out = append(out, NamedVersion{".tool-versions", f[0], v})
			}
		}
	}
	return out
}

// LaterVersions lists the versions .tool-versions names only on a later line of a tool. The box
// installs them, while asdf itself reads a tool's first line alone, so one can be long out of use.
func LaterVersions(repo string) []NamedVersion {
	data, _ := readToolVersions(repo)
	first, seen := map[string]int{}, map[string]bool{}
	var out []NamedVersion
	for i, f := range toolLines(data) {
		tool := asdfPlugin(lowerASCII(f[0]))
		if _, named := first[tool]; !named {
			first[tool] = i
		}
		for _, v := range f[1:] {
			if v == "system" || strings.HasPrefix(v, "path:") || seen[tool+" "+v] {
				continue
			}
			seen[tool+" "+v] = true
			if first[tool] != i {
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

// nodeTools lists them. The box's npm comes with its Node.js; it has no pnpm, Yarn, Bun or corepack.
func nodeTools(repo string, mise miseTools) []nodeTool {
	var out []nodeTool
	if node := nodeVersion(repo, mise); node.Version != "" {
		out = append(out, nodeTool{"Node.js " + node.Version, node})
	}
	for _, manager := range []struct {
		name, tool string
		locks      []string
	}{
		{"pnpm", "pnpm", []string{"pnpm-lock.yaml"}},
		{"Yarn", "yarn", []string{"yarn.lock"}},
		{"Bun", "bun", []string{"bun.lock", "bun.lockb"}},
	} {
		named := packageManager(repo, manager.tool)
		if version, ok := mise.tools[manager.tool]; ok && named.Tool == "" {
			named = version
		}
		if named.Tool == "" && slices.ContainsFunc(manager.locks, func(lock string) bool { return regularFile(repo, lock) }) {
			named = NamedVersion{Tool: manager.tool}
		}
		if named.Tool != "" {
			out = append(out, nodeTool{manager.name, named})
		}
	}
	return out
}

// nodeRelease is a Node.js version as nvm and nodenv write it, in whole or in part, nodeCodename the
// name of one long-term release line, and nodeCurrent the names that ask for a current release, which
// the box has.
var (
	nodeRelease  = regexp.MustCompile(`^v?([0-9]+)((?:\.[0-9]+){0,2})$`)
	nodeCodename = regexp.MustCompile(`^lts/[a-z]+$`)
	nodeCurrent  = []string{"lts/*", "lts", "node", "stable", "latest", "current", "system"}
)

// nodeVersion is the Node.js version the project names when it is of another release line than the
// box's. A project on the box's own line runs on the box's Node.js.
func nodeVersion(repo string, mise miseTools) NamedVersion {
	named := []NamedVersion{
		{".nvmrc", "nodejs", versionLine(repo, ".nvmrc")},
		{".node-version", "nodejs", versionLine(repo, ".node-version")},
		mise.tools["nodejs"],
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

// UnknownNodeVersion is what .nvmrc or .node-version says when that is no version either tool names,
// such as a range, and .tool-versions does not decide the Node.js version instead.
func UnknownNodeVersion(repo string) NamedVersion {
	data, _ := readToolVersions(repo)
	if installedTools(data)["nodejs"] || idleTools(data)["nodejs"] != "" {
		return NamedVersion{}
	}
	for _, name := range []string{".nvmrc", ".node-version"} {
		v := versionLine(repo, name)
		if v == "" {
			continue
		}
		if nodeRelease.MatchString(v) || nodeCodename.MatchString(v) || slices.Contains(nodeCurrent, v) {
			return NamedVersion{}
		}
		if r := []rune(v); len(r) > 64 {
			v = string(r[:64]) + "…"
		}
		return NamedVersion{name, "nodejs", v}
	}
	return NamedVersion{}
}

// NestedNodeVersions lists, for files as SurveyFolders finds them, the .nvmrc and .node-version files
// below the root that name another Node.js than box, which is the one the box runs once offered is
// pinned. asdf does not read them. A folder whose own .tool-versions names Node.js has decided. It stops
// at limit files or at maxNestedRead, and counts the rest in unread, as NestedToolVersions does.
func NestedNodeVersions(repo string, files []string, offered []Toolchain, limit int) (nested []NamedVersion, box string, unread int) {
	box = BoxNodeMajor
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, box, 0
	}
	defer root.Close()
	data, _ := readToolVersions(repo)
	pins := installedVersions(data)
	for _, tc := range offered {
		pins = append(pins, tc.Pins...)
	}
	for _, pin := range pins {
		if v, ok := strings.CutPrefix(pin, "nodejs "); ok && v != "<version>" {
			box = strings.TrimPrefix(v, "latest:")
			break // asdf runs a tool's first version
		}
	}
	for i, file := range files {
		if len(nested) == limit || i == maxNestedRead {
			return nested, box, len(files) - i
		}
		v := versionLine(repo, file)
		if m := nodeRelease.FindStringSubmatch(v); m != nil {
			v = m[1] + m[2]
		} else if !nodeCodename.MatchString(v) || box != BoxNodeMajor {
			continue // a codename may be the pinned version's own line
		}
		// The box's own version is a release line, so an exact version of that line is served by it.
		if strings.HasPrefix(box+".", v+".") || box == BoxNodeMajor && strings.HasPrefix(v, box+".") {
			continue
		}
		own := path.Join(path.Dir(file), ".tool-versions")
		if tools, err := readRegular(root, own, own); err == nil && (installedTools(tools)["nodejs"] || idleTools(tools)["nodejs"] != "") {
			continue
		}
		nested = append(nested, NamedVersion{file, "nodejs", v})
	}
	return nested, box, 0
}

var packageManagerSpec = regexp.MustCompile(`^(pnpm|yarn|bun)@([0-9]+\.[0-9]+\.[0-9]+)(?:\+[A-Za-z0-9.]+)?$`)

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
