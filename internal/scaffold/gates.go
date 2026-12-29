package scaffold

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/project"
)

// GateLangs is the ordered set of stacks coop can scaffold a commit format gate for. It's
// the menu the interactive prompt offers and what DetectStacks chooses from.
var GateLangs = []string{"go", "terraform", "elixir", "rust"}

// knownStacks pairs each gate language with the signals that detect it: marker files in the
// repo and tool names in .tool-versions. Terraform is matched by any *.tf file too (handled
// in DetectStacks), since it has no single marker file. Coop's default box carries none of these
// toolchains, so each also names the asdf tools that install it.
var knownStacks = []struct {
	lang    string
	name    string                             // the language as coop init names it
	markers []string                           // files at the repo root that imply this stack
	tools   []string                           // .tool-versions tool names (lowercased)
	pins    []string                           // the asdf tools that install it, in install order
	version func(repo string) (string, string) // the version the repository names for its one pin and where, or ""
	probe   []string                           // the fixed command that prints the toolchain's version (toolprobe.go)
}{
	{"go", "Go", []string{"go.mod"}, []string{"go", "golang"}, []string{"golang"}, goVersion, []string{"go", "version"}},
	{"terraform", "Terraform", nil, []string{"terraform", "opentofu", "tofu"}, []string{"terraform"}, nil, []string{"terraform", "version"}},
	{"elixir", "Elixir", []string{"mix.exs"}, []string{"elixir"}, []string{"erlang", "elixir"}, nil, []string{"mix", "--version"}},
	{"rust", "Rust", []string{"Cargo.toml"}, []string{"rust"}, []string{"rust"}, rustVersion, []string{"cargo", "--version"}},
}

// otherLanguages are the languages setup recognizes and writes no commit format check for. A
// project in one of them still needs its toolchain in the box, which asdf installs from
// .tool-versions like the others. JavaScript is here for its name alone: Coop's box has Node.
// A project in a language that is not listed is set up all the same, and its toolchain goes in
// through a .tool-versions or box Dockerfile its owner writes.
var otherLanguages = []struct {
	lang    string
	name    string
	markers []string                   // files at the repo root that imply the language
	globs   []string                   // patterns at the repo root that imply it
	tools   []string                   // .tool-versions tool names that already pin it
	pins    func(repo string) []string // the asdf tools that install it; nil when the box has it
	version func(repo string) string   // the version the repository names for its first pin, or ""
	probe   []string                   // the fixed command that prints the toolchain's version (toolprobe.go)
	inBox   bool                       // Coop's box has a copy, which a "system" version runs
}{
	{"javascript", "JavaScript", []string{"package.json"}, nil, []string{"nodejs", "node"}, nil, nil, []string{"node", "--version"}, true},
	{"python", "Python", []string{"pyproject.toml", "requirements.txt", "setup.py", "Pipfile"}, nil, []string{"python"}, pin("python"), versionFile(".python-version", ""), []string{"python3", "--version"}, true},
	{"ruby", "Ruby", []string{"Gemfile"}, nil, []string{"ruby"}, pin("ruby"), versionFile(".ruby-version", "ruby-"), []string{"ruby", "--version"}, false},
	{"java", "Java", []string{"pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts"}, nil, []string{"java"}, javaPins, nil, []string{"java", "-version"}, false},
	{"php", "PHP", []string{"composer.json"}, nil, []string{"php"}, pin("php"), nil, []string{"php", "--version"}, false},
	{"dotnet", ".NET", []string{"global.json"}, []string{"*.sln", "*.slnx", "*.csproj", "*.fsproj", "*.vbproj"}, []string{"dotnet", "dotnet-core"}, pin("dotnet"), dotnetVersion, []string{"dotnet", "--version"}, false},
}

func pin(tools ...string) func(string) []string {
	return func(string) []string { return tools }
}

// A project wrapper downloads its own build tool. Without one, the
// version of the JDK alone cannot run the build.
func javaPins(repo string) []string {
	pins := []string{"java"}
	if regularFile(repo, "pom.xml") && !regularFile(repo, "mvnw") {
		pins = append(pins, "maven")
	}
	for _, name := range []string{"build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts"} {
		if regularFile(repo, name) {
			if !regularFile(repo, "gradlew") {
				pins = append(pins, "gradle")
			}
			break
		}
	}
	return pins
}

// javaMajor is the Java major version the project's build files declare, and the files that
// declare one. It is a requirement and not a pin: asdf installs a distribution and a patch
// release, which no build file names. The files are read and never run, so a version a property
// reference or a variable computes is not known, and neither is one two declarations disagree on:
// then major is "" and files still names where the declarations are.
func javaMajor(repo string) (major string, files []string) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return "", nil
	}
	defer root.Close()
	known := true
	for _, name := range []string{"pom.xml", "build.gradle", "build.gradle.kts"} {
		data, err := readRegular(root, name, name)
		if err != nil {
			continue
		}
		declared := gradleJava(string(data))
		if name == "pom.xml" {
			declared = mavenJava(data)
		}
		if len(declared) == 0 {
			continue
		}
		files = append(files, name)
		for _, value := range declared {
			switch m := javaRelease.FindStringSubmatch(value); {
			case m == nil:
				known = false
			case major == "":
				major = m[1]
			case m[1] != major:
				known = false
			}
		}
	}
	if !known {
		major = ""
	}
	return major, files
}

// javaRelease is a Java major version as build files write it: 17, or 1.8 for Java 8.
var javaRelease = regexp.MustCompile(`^(?:1\.)?([1-9][0-9]?)$`)

// mavenJava lists the values of the properties that set a Maven build's Java version, in the
// project and in its profiles. A pom.xml that is not XML declares nothing.
func mavenJava(data []byte) []string {
	type properties struct {
		Java    []string `xml:"java.version"`
		Release []string `xml:"maven.compiler.release"`
		Source  []string `xml:"maven.compiler.source"`
		Target  []string `xml:"maven.compiler.target"`
	}
	var pom struct {
		Properties properties   `xml:"properties"`
		Profiles   []properties `xml:"profiles>profile>properties"`
	}
	if xml.Unmarshal(data, &pom) != nil {
		return nil
	}
	var out []string
	for _, p := range append([]properties{pom.Properties}, pom.Profiles...) {
		for _, value := range slices.Concat(p.Java, p.Release, p.Source, p.Target) {
			out = append(out, strings.TrimSpace(value))
		}
	}
	return out
}

var (
	gradleComment   = regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*`)
	gradleToolchain = regexp.MustCompile(`JavaLanguageVersion\.of\(([^)\n]*)\)`)
	gradleSource    = regexp.MustCompile(`\bsourceCompatibility\b[ \t]*=?[ \t]*([^\n;}]*)`)
)

// gradleJava lists what a Gradle build script writes as its Java version: the toolchain's
// JavaLanguageVersion.of(17) and sourceCompatibility, as a number, a quoted number or
// JavaVersion.VERSION_17. Anything else comes back as written, which is not a release.
func gradleJava(script string) []string {
	script = gradleComment.ReplaceAllString(script, "")
	var out []string
	for _, m := range gradleToolchain.FindAllStringSubmatch(script, -1) {
		out = append(out, unquote(m[1]))
	}
	for _, m := range gradleSource.FindAllStringSubmatch(script, -1) {
		value := unquote(m[1])
		if enum, ok := strings.CutPrefix(value, "JavaVersion.VERSION_"); ok {
			value = strings.ReplaceAll(enum, "_", ".")
		}
		out = append(out, value)
	}
	return out
}

// unquote drops the spaces around a value and one pair of quotes.
func unquote(value string) string {
	value = strings.TrimSpace(value)
	for _, q := range []string{`"`, `'`} {
		if len(value) >= 2 && strings.HasPrefix(value, q) && strings.HasSuffix(value, q) {
			return value[1 : len(value)-1]
		}
	}
	return value
}

func regularFile(repo, name string) bool {
	info, err := os.Lstat(filepath.Join(repo, name))
	return err == nil && info.Mode().IsRegular()
}

// release is a version asdf can install as written: 3.12.4. A box can write these files, so
// anything but plain digits and dots names nothing.
var release = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// versionFile reads the release a version file such as .python-version names, without prefix.
func versionFile(name, prefix string) func(string) string {
	return func(repo string) string {
		if v := strings.TrimPrefix(versionLine(repo, name), prefix); release.MatchString(v) {
			return v
		}
		return ""
	}
}

// versionLine is a version file's first line that is not blank or a comment.
func versionLine(repo, name string) string {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return ""
	}
	defer root.Close()
	data, err := readRegular(root, name, name)
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

// dotnetVersion is the SDK version global.json names.
func dotnetVersion(repo string) string {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return ""
	}
	defer root.Close()
	data, err := readRegular(root, "global.json", "global.json")
	if err != nil {
		return ""
	}
	var global struct {
		SDK struct {
			Version string `json:"version"`
		} `json:"sdk"`
	}
	if json.Unmarshal(data, &global) != nil || !release.MatchString(global.SDK.Version) {
		return ""
	}
	return global.SDK.Version
}

// DetectLanguages reports the languages the repo uses beyond the ones DetectStacks names, by
// marker file at its root, in a fixed order. They are for telling the person what Coop found
// and for Toolchains; no commit check is written for them.
func DetectLanguages(repo string) []string {
	tools := namedTools(repo)
	var out []string
	for _, l := range otherLanguages {
		present := slices.ContainsFunc(l.markers, func(m string) bool { return regularFile(repo, m) }) ||
			slices.ContainsFunc(l.tools, func(t string) bool { return tools[t] })
		for _, pat := range l.globs {
			if m, _ := fs.Glob(os.DirFS(repo), pat); len(m) > 0 {
				present = true
			}
		}
		if present {
			out = append(out, l.lang)
		}
	}
	return out
}

// Toolchain is a language the project's box cannot run yet, with the .tool-versions lines that
// would pin it for the asdf box `coop init --stack asdf` writes.
type Toolchain struct {
	Unterminated bool     // the last line in .tool-versions has no newline
	Name         string   // "Go"
	Pins         []string // "golang 1.26.5", or "<version>" where the repository names none
	// Source is where a Go version comes from: GoDirective or ToolchainDirective. It is "" for
	// every other language and for a go.mod that names no version.
	Source string
	// Major is the Java major version the project's build files declare, such as "17", when every
	// declaration is a plain number and they agree. MajorFiles are the build files that declare
	// one. With MajorFiles and no Major, the declarations differ or are computed.
	Major      string
	MajorFiles []string
	// Lines are the .tool-versions lines that name its tools and install nothing in the box, such as
	// "golang system". asdf reads a tool's first line, so Pins replace these and never follow them.
	Lines []string
	// Tool is set for a tool or version the box lacks beside a language it has: pnpm, Node.js 20.
	Tool bool
	// Named are the versions that version files other than .tool-versions give its tools. A Version
	// is "" where a mise file writes more than one plain version.
	Named []NamedVersion
}

// CommitCheck reports whether setup writes a commit format check for the language.
func (tc Toolchain) CommitCheck() bool {
	for _, st := range knownStacks {
		if st.name == tc.Name {
			return true
		}
	}
	return false
}

// The go.mod lines a Go version comes from. The go directive is the oldest release the module
// supports, so files and tests with a newer build constraint are left out on it. The toolchain
// directive is the release the project chose to build with.
const (
	GoDirective        = "go_directive"
	ToolchainDirective = "toolchain_directive"
)

// Toolchains are the toolchains langs and the repo's other languages need that Coop's default box
// lacks and .tool-versions does not install, in GateLangs order and then otherLanguages order. On
// that box agents cannot build those languages, and the commit format check skips them.
func Toolchains(repo string, langs []string) []Toolchain {
	// An unreadable .tool-versions pins nothing; init refuses it before getting here.
	data, _ := readToolVersions(repo)
	return toolchainsLacking(repo, langs, data)
}

// toolchainsLacking is Toolchains for a .tool-versions that holds toolVersions.
func toolchainsLacking(repo string, langs []string, toolVersions []byte) []Toolchain {
	installed, idle := installedTools(toolVersions), idleTools(toolVersions)
	mise := readMise(repo)
	// lacking is what the box needs for a language that any one of tools provides and pins install:
	// nothing when it is there, else the pins to add and the lines they replace. mise pins the release
	// a project builds with, so its version goes before the one a language's own file names.
	lacking := func(tc *Toolchain, tools, pins []string, version func() string) bool {
		// Alternative providers satisfy a single pin. A runtime and its
		// build tool (Java and Maven, for example) are both required.
		tc.Unterminated = len(toolVersions) > 0 && toolVersions[len(toolVersions)-1] != '\n'
		provided := len(pins) == 1 && slices.ContainsFunc(tools, func(t string) bool { return installed[t] })
		for i, tool := range pins {
			line := idle[tool]
			if len(pins) == 1 {
				// OpenTofu for Terraform, say: the line keeps the tool the project chose.
				for _, t := range tools {
					if idle[t] != "" {
						tool, line = t, idle[t]
					}
				}
			}
			if installed[tool] || provided && line == "" {
				continue
			}
			v := ""
			if !tc.Tool { // nodeTools has read the mise files with the others
				v = mise.release(tool)
				if named, ok := mise.tools[tool]; ok {
					tc.Named = append(tc.Named, named)
				}
			}
			if v == "" && i == 0 && version != nil {
				v = version()
			}
			if v == "" {
				v = "<version>"
			}
			tc.Pins = append(tc.Pins, tool+" "+v)
			if line != "" {
				tc.Lines = append(tc.Lines, line)
			}
		}
		return len(tc.Pins) > 0
	}
	var out []Toolchain
	for _, st := range knownStacks {
		if !slices.Contains(langs, st.lang) {
			continue
		}
		tc := Toolchain{Name: st.name}
		var version func() string
		if st.version != nil {
			version = func() (v string) { v, tc.Source = st.version(repo); return v }
		}
		if lacking(&tc, st.tools, st.pins, version) {
			out = append(out, tc)
		}
	}
	languages := DetectLanguages(repo)
	for _, l := range otherLanguages {
		if l.pins == nil || !slices.Contains(languages, l.lang) {
			continue
		}
		tc := Toolchain{Name: l.name}
		var version func() string
		if l.version != nil {
			version = func() string { return l.version(repo) }
		}
		if !lacking(&tc, l.tools, l.pins(repo), version) || l.inBox && len(tc.Lines) > 0 {
			continue
		}
		if l.lang == "java" && slices.Contains(tc.Pins, "java <version>") {
			tc.Major, tc.MajorFiles = javaMajor(repo)
		}
		out = append(out, tc)
	}
	for _, t := range nodeTools(repo, mise) {
		tc := Toolchain{Name: t.name, Tool: true}
		if t.Version != "" {
			tc.Named = []NamedVersion{t.NamedVersion}
		}
		version := func() string { return release.FindString(t.Version) }
		if lacking(&tc, []string{t.Tool}, []string{t.Tool}, version) && (t.Tool != "nodejs" || len(tc.Lines) == 0) {
			out = append(out, tc)
		}
	}
	return out
}

// PinTools adds pins, lines such as "golang 1.26.5", to the project's .tool-versions, creating
// the file when there is none. The write stays inside repo. A linked .tool-versions is refused:
// the write would change the link's target, a file the project did not name, and Git holds the
// link, so no commit of .tool-versions would carry the pins.
func PinTools(repo string, pins []string) error {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return err
	}
	defer root.Close()
	if linked(root, ".tool-versions") {
		return linkedFile{".tool-versions"}
	}
	old, err := readRegular(root, ".tool-versions", ".tool-versions")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	text := strings.Join(pins, "\n") + "\n"
	if len(old) > 0 && !strings.HasSuffix(string(old), "\n") {
		text = "\n" + text
	}
	file, err := root.OpenFile(".tool-versions", os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	// os.Root follows a link that stays inside it, so a link put there since the check above is
	// found by comparing the opened file with the named entry, before anything is written.
	info, err := file.Stat()
	if named, statErr := root.Lstat(".tool-versions"); err != nil || statErr != nil || !os.SameFile(info, named) {
		file.Close()
		return linkedFile{".tool-versions"}
	}
	if _, err := file.WriteString(text); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// ToolVersionsLinked reports whether the project's .tool-versions is a link, which PinTools
// refuses to write through.
func ToolVersionsLinked(repo string) bool {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return false
	}
	defer root.Close()
	return linked(root, ".tool-versions")
}

func linked(root *os.Root, name string) bool {
	info, err := root.Lstat(name)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}

// linkedFile refuses a link where coop would add to a project's file. It answers
// errors.Is(err, ErrNotRegular), so coop init gives the remedy it gives any entry in the way.
type linkedFile struct{ file string }

func (e linkedFile) Error() string        { return e.file + " is a link, and co:op edits only a regular file" }
func (e linkedFile) Is(target error) bool { return target == ErrNotRegular }

// BoxCopiesToolVersions reports whether the project's box Dockerfile has a COPY or ADD line that
// names .tool-versions as a source, as the Dockerfile setup writes does. A build of that image
// fails in a checkout that lacks the file.
func BoxCopiesToolVersions(repo string) bool {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return false
	}
	defer root.Close()
	rel := project.DockerfilePath(repo)
	data, err := readRegular(root, filepath.FromSlash(rel), rel)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || (!strings.EqualFold(f[0], "COPY") && !strings.EqualFold(f[0], "ADD")) {
			continue
		}
		// The last field is where the file goes in the image.
		if sources := f[1 : len(f)-1]; slices.Contains(sources, ".tool-versions") || slices.Contains(sources, "./.tool-versions") {
			return true
		}
	}
	return false
}

// maxSetupPins bounds how many last lines of .tool-versions SetupPinnedTools reads as pins. Setup
// adds at most two lines for a language.
const maxSetupPins = 32

// SetupPinnedTools reports whether the project's .tool-versions ends with exactly the lines
// PinTools adds for the lines before them. It is how a later command knows that setup wrote to a
// file the project owns, read from the file and never from a record of a run. committed is the
// file in the last commit, and tracked whether that commit has it: when it does, the lines before
// the pins must be that file, so an edit a person made is not read as setup's.
func SetupPinnedTools(repo string, langs []string, committed []byte, tracked bool) bool {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return false
	}
	defer root.Close()
	// PinTools refuses a link, and Git holds the link, never the file it names.
	if info, err := root.Lstat(".tool-versions"); err != nil || !info.Mode().IsRegular() {
		return false
	}
	now, err := readRegular(root, ".tool-versions", ".tool-versions")
	if err != nil || !bytes.HasSuffix(now, []byte("\n")) {
		return false
	}
	lines := strings.SplitAfter(string(now), "\n")
	lines = lines[:len(lines)-1] // SplitAfter ends with "" after the last line end
	for added := 1; added <= min(len(lines), maxSetupPins); added++ {
		before := strings.Join(lines[:len(lines)-added], "")
		// PinTools ends a last line that has no line end before it adds its own.
		if tracked && before != string(committed) && before != string(committed)+"\n" {
			continue
		}
		var pins []string
		for _, tc := range toolchainsLacking(repo, langs, []byte(before)) {
			if len(tc.Lines) == 0 { // a line that has to change is the person's to edit
				pins = append(pins, tc.Pins...)
			}
		}
		if len(pins) == added && strings.Join(pins, "\n")+"\n" == strings.Join(lines[len(lines)-added:], "") &&
			!strings.Contains(strings.Join(pins, ""), "<version>") {
			return true
		}
	}
	return false
}

// DockerfileLacks lists the tools .tool-versions would install, once it also had pins, that need
// packages or a step the Dockerfile setup wrote does not have, sorted. Setup renders that file for the
// tools listed when it runs. A build can fail without them, or each run download the tool's packages
// again. It lists none where the box is not built from that file.
func DockerfileLacks(repo string, pins []string) []string {
	if !SetupDockerfile(repo) {
		return nil
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil
	}
	defer root.Close()
	dockerfile, err := readRegular(root, filepath.FromSlash(project.DefaultDockerfile), project.DefaultDockerfile)
	if err != nil {
		return nil
	}
	data, _ := readToolVersions(repo)
	installed, ready := installedTools([]byte(string(data)+"\n"+strings.Join(pins, "\n"))), asdfDockerfileTools(string(dockerfile))
	return slices.DeleteFunc(toolsNeedingSetup(), func(tool string) bool { return !installed[tool] || ready[tool] })
}

// goVersion is the Go release go.mod names, the way asdf installs it, and the line it is from:
// its toolchain line, else its go line. Go 1.21 and later number every release x.y.z, so a bare
// "go 1.26" there means 1.26.0. A box can write go.mod, so anything but plain digits and dots
// names nothing.
func goVersion(repo string) (version, source string) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return "", ""
	}
	defer root.Close()
	data, err := readRegular(root, "go.mod", "go.mod")
	if err != nil {
		return "", ""
	}
	var goLine, toolchain string
	for _, line := range strings.Split(string(data), "\n") {
		line, _, _ = strings.Cut(line, "//")
		switch f := strings.Fields(line); {
		case len(f) == 2 && f[0] == "go":
			goLine = f[1]
		case len(f) == 2 && f[0] == "toolchain":
			toolchain = strings.TrimPrefix(f[1], "go")
		}
	}
	if goRelease.MatchString(toolchain) {
		return toolchain, ToolchainDirective
	}
	if !goRelease.MatchString(goLine) {
		return "", ""
	}
	if parts := strings.Split(goLine, "."); len(parts) == 2 {
		if minor, err := strconv.Atoi(parts[1]); err == nil && parts[0] == "1" && minor >= 21 {
			return goLine + ".0", GoDirective
		}
	}
	return goLine, GoDirective
}

// rustChannel is the channel line of a rust-toolchain file in its TOML form.
var rustChannel = regexp.MustCompile(`(?m)^[ \t]*channel[ \t]*=[ \t]*["']([^"'\n]*)["']`)

// rustVersion is the release the project's rust-toolchain file names, read the way rustup does: the
// file without an extension first, which may hold the bare version. A channel such as stable names
// no release.
func rustVersion(repo string) (version, source string) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return "", ""
	}
	defer root.Close()
	for _, name := range []string{"rust-toolchain", "rust-toolchain.toml"} {
		data, err := readRegular(root, name, name)
		if err != nil {
			continue
		}
		version = strings.TrimSpace(string(data))
		if m := rustChannel.FindStringSubmatch(version); m != nil {
			version = m[1]
		}
		if release.MatchString(version) {
			return version, ""
		}
		return "", ""
	}
	return "", ""
}

// goRelease is a Go release number as go.mod and asdf write it: 1.26 or 1.26.5.
var goRelease = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?$`)

// DetectStacks reports which gate languages the repo uses, by marker file, *.tf presence, or
// .tool-versions — in GateLangs order, so the generated gate is deterministic.
func DetectStacks(repo string) []string {
	tools := namedTools(repo)
	var out []string
	for _, st := range knownStacks {
		present := false
		for _, m := range st.markers {
			if _, err := os.Stat(filepath.Join(repo, m)); err == nil {
				present = true
			}
		}
		for _, t := range st.tools {
			if tools[t] {
				present = true
			}
		}
		if st.lang == "terraform" && hasTerraformFiles(repo) {
			present = true
		}
		if present {
			out = append(out, st.lang)
		}
	}
	return out
}

// namedTools are the tools the project's .tool-versions and mise files name, lowercased. A
// .tool-versions coop cannot read adds none here: CheckStack and Init read it too, and refuse it with
// a message naming it.
func namedTools(repo string) map[string]bool {
	data, _ := readToolVersions(repo)
	out := parseToolVersions(data)
	for tool := range readMise(repo).tools {
		out[tool] = true
	}
	return out
}

// ToolVersionsUnreadable is a .tool-versions coop found but cannot read: not a regular file, larger
// than 1 MiB, or refused by the system. That is the file's own problem whichever --stack was asked
// for, so coop init names the file, not the stack.
type ToolVersionsUnreadable struct{ Err error }

func (e ToolVersionsUnreadable) Error() string { return e.Err.Error() }
func (e ToolVersionsUnreadable) Unwrap() error { return e.Err }

// readToolVersions is the bytes of the repo's .tool-versions, none when it has no such file. A box can
// leave a FIFO, a device or a link there, so it reads only a regular file of at most 1 MiB, without
// waiting, and refuses anything else with a message naming .tool-versions.
func readToolVersions(repo string) ([]byte, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, fmt.Errorf("open scaffold root %s: %w", repo, err)
	}
	defer root.Close()
	data, err := readRegular(root, ".tool-versions", ".tool-versions")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, ToolVersionsUnreadable{err}
	}
	return data, nil
}

// parseToolVersions names the tools a .tool-versions file pins, lowercased.
func parseToolVersions(data []byte) map[string]bool {
	out := map[string]bool{}
	for _, f := range toolLines(data) {
		out[lowerASCII(f[0])] = true
	}
	return out
}

// toolLines are the lines of a .tool-versions that name a tool, each as its words. They are read as the
// awk step of the asdf Dockerfile reads them, so co:op never counts a tool the build does not install: a
// space or a tab separates words, and no other blank, such as a no-break space. That step stops the
// build at a name that starts with a dash.
func toolLines(data []byte) [][]string {
	var out [][]string
	for line := range strings.Lines(notInToolVersions.Replace(string(data))) {
		line, _, _ = strings.Cut(line, "#")
		if f := strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' }); len(f) > 0 && !strings.HasPrefix(f[0], "-") {
			out = append(out, f)
		}
	}
	return out
}

// notInToolVersions drops the characters the awk step drops, the carriage return of a CRLF file first.
var notInToolVersions = strings.NewReplacer("\r", "", "\v", "", "\f", "")

// lowerASCII lowercases as the awk step does. strings.ToLower also turns the Kelvin sign into a k.
func lowerASCII(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// installedTools names the tools in a .tool-versions that the box image installs, lowercased: those
// with a version other than "system" or a "path:", which name a tool on the host. The asdf Dockerfile
// drops the same entries before it installs.
func installedTools(data []byte) map[string]bool {
	out := map[string]bool{}
	for _, v := range installedVersions(data) {
		tool, _, _ := strings.Cut(v, " ")
		out[tool] = true
	}
	return out
}

// installedVersions is each version installedTools counts, with its tool: "golang 1.26.5".
func installedVersions(data []byte) []string {
	var out []string
	for _, f := range toolLines(data) {
		for _, v := range f[1:] {
			if v != "system" && !strings.HasPrefix(v, "path:") {
				out = append(out, asdfPlugin(lowerASCII(f[0]))+" "+v)
			}
		}
	}
	return out
}

// idleTools is the other tools a .tool-versions names, lowercased, each with its first line: it
// says "system", a "path:" on the host or no version, so the box image installs nothing for it.
func idleTools(data []byte) map[string]string {
	installed, out := installedTools(data), map[string]string{}
	for _, f := range toolLines(data) {
		tool := asdfPlugin(lowerASCII(f[0]))
		if _, seen := out[tool]; !seen && !installed[tool] {
			out[tool] = strings.Join(f, " ")
		}
	}
	return out
}

// asdfPlugin is the asdf plugin for a tool named the way mise names it. The asdf Dockerfile maps the
// same two names; every other name mise and asdf share.
func asdfPlugin(tool string) string {
	switch tool {
	case "go":
		return "golang"
	case "node":
		return "nodejs"
	}
	return tool
}

// hasTerraformFiles reports whether the repo has a *.tf at its root or one level down (a
// cheap check; a deeper layout is covered by the .tool-versions terraform signal). The patterns
// are matched inside the repo, so brackets or stars in its own path are not read as a pattern.
func hasTerraformFiles(repo string) bool {
	root := os.DirFS(repo)
	for _, pat := range []string{"*.tf", "*/*.tf"} {
		if m, _ := fs.Glob(root, pat); len(m) > 0 {
			return true
		}
	}
	return false
}

// gateSnippets is the per-language format check, command-v guarded so it runs where the
// toolchain is installed and, where it is not, skips with a warning rather than in silence: a box
// without the toolchain would otherwise pass every commit unchecked. @EXIT@ is the exit code
// to block with (1 for the git hook, 2 for the Claude hook). Every snippet names exactly the
// files that need formatting. gofmt and terraform fmt read no project settings, so when either
// fails (a file it cannot parse, a shim with no version set) nothing was checked and the commit
// stops on the tool's first complaint. mix format and rustfmt also load the project's own setup
// (its formatter config and dependencies, rustfmt.toml, the edition read from Cargo.toml), so a
// failure there is often that setup rather than the staged file: they fail open, with one
// warning naming the tool, the files it could not check and its first complaint, and only a
// real diff blocks.
var gateSnippets = map[string]string{
	"go": `# Go: block the commit if any staged .go file isn't gofmt-clean, or if gofmt can't check them.
go_files=$(echo "$staged" | grep '\.go$' || true)
if [ -n "$go_files" ] && ! command -v gofmt >/dev/null 2>&1; then
  echo "pre-commit: gofmt is not installed here, so the Go format check was skipped" >&2
elif [ -n "$go_files" ]; then
  # shellcheck disable=SC2086  # intentional: split the file list into separate gofmt args
  bad=$(gofmt -l $go_files 2>/dev/null); status=$?
  if [ "$status" -ne 0 ]; then
    # A file gofmt can't parse, or a gofmt that can't run: run it again for its first complaint.
    # shellcheck disable=SC2086  # intentional: split the file list into separate gofmt args
    why=$(gofmt -l $go_files 2>&1 >/dev/null | grep -m1 .)
    echo "pre-commit blocked — gofmt failed: ${why:-exit status $status}" >&2; exit @EXIT@
  fi
  if [ -n "$bad" ]; then
    echo "pre-commit blocked — these need gofmt:" >&2; echo "  ${bad//$'\n'/$'\n'  }" >&2
    echo "fix: gofmt -w <files>   (skip once: git commit --no-verify)" >&2; exit @EXIT@
  fi
fi`,
	"terraform": `# Terraform: block the commit if any staged .tf file isn't terraform-fmt clean, or if terraform
# can't check it. OpenTofu's tofu takes the same fmt flags, so it stands in when terraform is absent.
tf_files=$(echo "$staged" | grep '\.tf$' || true)
tf=terraform
command -v terraform >/dev/null 2>&1 || tf=tofu
if [ -n "$tf_files" ] && ! command -v "$tf" >/dev/null 2>&1; then
  echo "pre-commit: terraform (or tofu) is not installed here, so the Terraform format check was skipped" >&2
elif [ -n "$tf_files" ]; then
  bad=""
  for f in $tf_files; do
    # -check exits non-zero for a file it lists; a non-zero exit that lists nothing is a failure.
    out=$("$tf" fmt -check -list=true "$f" 2>/dev/null); status=$?
    if [ "$status" -ne 0 ] && [ -z "$out" ]; then
      why=$("$tf" fmt -no-color -check -list=true "$f" 2>&1 >/dev/null | grep -m1 .)
      echo "pre-commit blocked — $tf fmt failed on $f: ${why:-exit status $status}" >&2; exit @EXIT@
    fi
    [ -n "$out" ] && bad="$bad $f"
  done
  if [ -n "$bad" ]; then
    echo "pre-commit blocked — these need $tf fmt:$bad" >&2
    echo "fix: $tf fmt <files>   (skip once: git commit --no-verify)" >&2; exit @EXIT@
  fi
fi`,
	"elixir": `# Elixir: block the commit if any staged .ex/.exs file isn't mix-format clean. mix has no
# flag to list many files at once, so check one at a time and match its stable
# "--check-formatted" failure text — any other failure (crash, syntax error, missing deps) fails
# open, with one warning naming it.
ex_files=$(echo "$staged" | grep -E '\.exs?$' || true)
if [ -n "$ex_files" ] && ! command -v mix >/dev/null 2>&1; then
  echo "pre-commit: mix is not installed here, so the Elixir format check was skipped" >&2
elif [ -n "$ex_files" ]; then
  bad=""; failed=""
  for f in $ex_files; do
    out=$(mix format --check-formatted "$f" 2>&1 >/dev/null); status=$?
    if echo "$out" | grep -q "failed due to --check-formatted"; then
      bad="$bad $f"
    elif [ "$status" -ne 0 ]; then
      if [ -z "$failed" ]; then
        # The cause, not the "mix format failed for file:" line that only repeats the file.
        why=$(echo "$out" | grep -v '^mix format failed for file' | grep -m1 .); why=${why:-exit status $status}
      fi
      failed="$failed $f"
    fi
  done
  if [ -n "$failed" ]; then
    echo "pre-commit: mix format failed on$failed, so formatting was not checked: $why" >&2
  fi
  if [ -n "$bad" ]; then
    echo "pre-commit blocked — these need mix format:$bad" >&2
    echo "fix: mix format <files>   (skip once: git commit --no-verify)" >&2; exit @EXIT@
  fi
fi`,
	"rust": `# Rust: block the commit if staged .rs files aren't rustfmt-clean. rustfmt defaults to the
# 2015 edition unless told otherwise, which hard-fails to parse async/gen code, so read the
# crate's real edition off Cargo.toml first: the first quoted one, since a crate that inherits its
# edition (edition.workspace = true) names it only in [workspace.package]. -l lists exactly the files that need formatting;
# any other failure (crash, syntax error, a broken rustfmt.toml) fails open, with one warning
# naming it.
rs_files=$(echo "$staged" | grep '\.rs$' || true)
if [ -n "$rs_files" ] && ! command -v rustfmt >/dev/null 2>&1; then
  echo "pre-commit: rustfmt is not installed here, so the Rust format check was skipped" >&2
elif [ -n "$rs_files" ]; then
  edition_line=$(grep -m1 -E '^edition[[:space:]]*=[[:space:]]*"[0-9]+"' Cargo.toml 2>/dev/null)
  edition=${edition_line#*\"}; edition=${edition%%\"*}
  edflag=""; [ -n "$edition" ] && edflag="--edition=$edition"
  bad=""; failed=""
  for f in $rs_files; do
    # shellcheck disable=SC2086  # intentional: $edflag is empty or exactly one --edition=X token
    out=$(rustfmt --check -l $edflag "$f" 2>/dev/null); status=$?
    if [ -n "$out" ]; then
      bad="$bad $f"
    elif [ "$status" -ne 0 ]; then
      if [ -z "$failed" ]; then
        # shellcheck disable=SC2086  # intentional: $edflag is empty or exactly one --edition=X token
        why=$(rustfmt --check -l $edflag "$f" 2>&1 >/dev/null | grep -m1 .); why=${why:-exit status $status}
      fi
      failed="$failed $f"
    fi
  done
  if [ -n "$failed" ]; then
    echo "pre-commit: rustfmt failed on$failed, so formatting was not checked: $why" >&2
  fi
  if [ -n "$bad" ]; then
    echo "pre-commit blocked — these need rustfmt:$bad" >&2
    echo "fix: rustfmt <files>   (skip once: git commit --no-verify)" >&2; exit @EXIT@
  fi
fi`,
}

// neutralNote is the body of a gate when no stack is detected: intentionally inert, with
// commented examples, so coop never imposes checks a repo doesn't use.
const neutralNote = `# No language was auto-detected, so this gate is intentionally empty — co:op won't impose
# checks your repo doesn't use. Add fast checks below, or, after adding a go.mod / *.tf /
# mix.exs / Cargo.toml or a .tool-versions, delete this file and re-run 'coop init' to get
# them generated (it never replaces a gate that exists):
#   go_files=$(echo "$staged" | grep '\.go$');  [ -n "$go_files" ] && gofmt -l $go_files
#   tf_files=$(echo "$staged" | grep '\.tf$');  [ -n "$tf_files" ] && terraform fmt -check $tf_files
: "${staged:-}"  # no checks yet — reference $staged so the empty gate stays shellcheck-clean`

func gateSnippet(lang, exitCode string) string {
	return strings.ReplaceAll(gateSnippets[lang], "@EXIT@", exitCode)
}

// gateBody renders the detected languages' checks (or the neutral note) joined for a hook,
// with each block exiting via exitCode on failure.
func gateBody(langs []string, exitCode string) string {
	if len(langs) == 0 {
		return neutralNote
	}
	var blocks []string
	for _, l := range langs {
		if s := gateSnippet(l, exitCode); s != "" {
			blocks = append(blocks, s)
		}
	}
	if len(blocks) == 0 {
		return neutralNote
	}
	return strings.Join(blocks, "\n\n")
}

// preCommitHook is the .githooks/pre-commit gate (every committer; a git hook blocks on a
// nonzero exit, so failures exit 1).
func preCommitHook(langs []string) string {
	return `#!/bin/bash
# coop pre-commit gate — runs for every committer (agent or human) via
# core.hooksPath=.githooks, so Codex and a plain git commit can't bypass the format check the
# way they bypass Claude-only hooks. Fast by design. Skip once: git commit --no-verify.
set -f          # the file lists below are word-split on purpose; don't also glob-expand a name
IFS=$'\n'       # …and split only on newlines, so a staged filename with a space stays one path
staged=$(git diff --cached --name-only --diff-filter=ACMR 2>/dev/null) || exit 0

` + gateBody(langs, "1") + "\n\nexit 0\n"
}

// prepareCommitMsgChainHook lets a repo-local hooksPath retain the box's co-author hook. On the
// host that hook is absent, so normal commits remain unchanged.
const prepareCommitMsgChainHook = `#!/bin/sh
hook="$HOME/.coop-git-hooks/prepare-commit-msg"
[ -x "$hook" ] || exit 0
exec "$hook" "$@"
`
