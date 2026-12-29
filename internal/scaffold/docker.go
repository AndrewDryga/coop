package scaffold

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// toolSystemDeps maps a tool a repo can pin in .tool-versions to the Debian packages its asdf
// plugin needs beyond the universal base — either because asdf BUILDS it from source (erlang,
// python, ruby) or because the plugin shells out to another toolchain (a pip-installed tool
// needs python3 + python3-pip). A tool that isn't here contributes nothing: a binary-download
// plugin (golang, nodejs, kubectl, …) needs no system packages, and for anything exotic the
// generated Dockerfile is the user's to edit — its comment says so.
//
// This list is why the Dockerfile is GENERATED and not one static file: shipping erlang's build
// deps into a Terraform repo is dead weight, and shipping none of python's into a checkov repo
// is a failed `coop build`. Same "detect, then generate" rule as the commit gates.
var toolSystemDeps = map[string][]string{
	// Compiled from source by the plugin.
	"erlang": {"build-essential", "autoconf", "m4", "libncurses-dev", "libssl-dev"},
	"python": {"build-essential", "libssl-dev", "zlib1g-dev", "libbz2-dev", "libreadline-dev", "libsqlite3-dev", "libffi-dev", "liblzma-dev"},
	"ruby":   {"build-essential", "libssl-dev", "zlib1g-dev", "libyaml-dev", "libffi-dev"}, // no libffi, no fiddle, and the build says nothing
	// The plugin refuses to build without tidy and bzip2, and drops the sodium extension without libsodium.
	"php": {"autoconf", "bison", "build-essential", "gettext", "libbz2-dev", "libcurl4-openssl-dev", "libedit-dev", "libgd-dev", "libicu-dev",
		"libjpeg-dev", "libonig-dev", "libpng-dev", "libpq-dev", "libreadline-dev", "libsodium-dev", "libsqlite3-dev", "libssl-dev",
		"libtidy-dev", "libxml2-dev", "libxslt1-dev", "libzip-dev", "pkg-config", "re2c", "zlib1g-dev"},
	"rust": {"build-essential"}, // cargo shells out to a linker
	// Release archives that need a verifier or an extractor beyond the base.
	"terraform": {"gnupg"}, // the plugin checks HashiCorp's signature
	"yarn":      {"gnupg"}, // and this one Yarn's
	// Downloaded binaries that load a library the base lacks: .NET aborts at start without ICU. The
	// library's own package name carries its version, which moves with Debian; the -dev name does not.
	"dotnet":      {"libicu-dev"},
	"dotnet-core": {"libicu-dev"},
	// Plugins that are a thin `pip3 install` wrapper.
	"awscli":      {"python3", "python3-pip"},
	"aws-sam-cli": {"python3", "python3-pip"},
	"checkov":     {"python3", "python3-pip"},
	"pre-commit":  {"python3", "python3-pip"},
	"yamllint":    {"python3", "python3-pip"},
}

// toolchainEnv and toolchainSeed are the non-package setup a pinned tool needs: build tuning it
// reads from the environment, and a post-install step. Kept beside toolSystemDeps so adding a
// stack is one edit. Erlang's kerl options cut the GUI/doc build a headless box can't use;
// Elixir seeds hex + rebar so `mix deps.get` doesn't stop to prompt for them unattended.
//
// A box keeps only ~/.cache between runs, and these tools put the packages a project downloads
// elsewhere: in the image's own tool folder, ~/.nuget, ~/.yarn, ~/.gradle or ~/.m2. Each run would
// download them again, which a filtered or offline one may not be allowed to. Cargo's are in
// toolchainSeed.
var toolchainEnv = map[string][]string{
	"golang": {`GOMODCACHE=/home/node/.cache/go-mod`},
	"ruby":   {`BUNDLE_PATH=/home/node/.cache/bundle`},
	"yarn":   {`YARN_GLOBAL_FOLDER=/home/node/.cache/yarn`},
	// Gradle also writes a .gradle folder in the project. Projects ignore it in Git, and a box refuses
	// to create an ignored dot folder, so no build could start.
	"java": {
		`GRADLE_USER_HOME=/home/node/.cache/gradle`,
		`GRADLE_OPTS=-Dorg.gradle.projectcachedir=/tmp/gradle-project`,
		// Boxes of a project share the repository, and Maven 3's own locks hold inside one process only.
		// These are Maven 4's defaults: a lock file per artifact, in the repository's .locks folder.
		`MAVEN_ARGS="-Dmaven.repo.local=/home/node/.cache/maven -Daether.syncContext.named.factory=file-lock -Daether.syncContext.named.nameMapper=file-gav -Daether.syncContext.named.time=900"`,
	},
	"dotnet":      nugetEnv,
	"dotnet-core": nugetEnv,
	"erlang": {
		`KERL_BUILD_DOCS=no`,
		`KERL_CONFIGURE_OPTIONS="--without-wx --without-observer --without-debugger --without-et --without-megaco --without-javac"`,
	},
}

// nugetEnv puts the packages in the shared cache, and with them the lock files that keep two restores
// apart, which NuGet otherwise keeps in the box's own /tmp.
var nugetEnv = []string{`NUGET_PACKAGES=/home/node/.cache/nuget`, `NUGET_SCRATCH=/home/node/.cache/nuget-scratch`}

// toolchainPreinstall is a step that runs after the plugins are added and before asdf installs.
var toolchainPreinstall = map[string]string{
	// The plugin puts the version in a download URL, where "/../" names another npm package, and the
	// build runs the pnpm it got.
	"pnpm": eachRelease("pnpm", "pnpm", ""),
	// The plugin downloads Yarn 1 and older alone. Later releases are an npm package of Yarn's own, which
	// has no install scripts. Installed where asdf looks for the version, asdf finds it there.
	"yarn": eachRelease("yarn", "Yarn", `case $v in 0.*|1.*) ;; \
      *) npm install --global --ignore-scripts --prefix ".asdf/installs/yarn/$v" "@yarnpkg/cli-dist@$v" || exit 1 ;; \
      esac; `),
}

// eachRelease renders a loop that runs step for each version $v that .tool-versions pins for tool. A
// box can write that file, and npm and the plugins read a URL, a repository or a path as something
// else to download, so anything but a plain release number stops the build.
func eachRelease(tool, name, step string) string {
	return `for v in $(awk '$1 == "` + tool + `" {$1 = ""; print}' .tool-versions); do \
      printf '%s\n' "$v" | grep -Eqx '[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?' || { printf 'no ` + name + ` release %s\n' "$v" >&2; exit 1; }; \
      ` + step + `done`
}

var toolchainSeed = map[string]string{
	// The plugin sets CARGO_HOME to its own install folder whenever cargo runs, so the crates, their
	// index and the locks and record that guard them are links into the cache. The cache can be a volume
	// older than this image, so the plugin also makes the folders the links lead to.
	"rust": `find .asdf/installs/rust -mindepth 1 -maxdepth 1 -type d | while read -r home; do \
      for name in registry git .package-cache .package-cache-mutate .global-cache; do \
      rm -rf "$home/$name" && ln -s "/home/node/.cache/cargo/$name" "$home/$name" || exit 1; done; done \
 && printf '\nmkdir -p /home/node/.cache/cargo/registry /home/node/.cache/cargo/git\n' >> .asdf/plugins/rust/bin/exec-env`,
	"elixir": `{ command -v mix >/dev/null 2>&1 && mix local.hex --force && mix local.rebar --force || true; }`,
	// pnpm keeps its store on the project's own disk, and a checkout mounted into a box is another disk
	// than the home folder: without a setting it writes .pnpm-store into the checkout. pnpm 10 and older
	// read rc, newer ones config.yaml. pnpm 12 downloads its binary on first use, which a filtered box
	// refuses, so it runs once here.
	"pnpm": `mkdir -p .config/pnpm && echo "store-dir=/home/node/.cache/pnpm" > .config/pnpm/rc && echo "storeDir: /home/node/.cache/pnpm" > .config/pnpm/config.yaml \
 && pnpm --version`,
}

// ToolchainDockerignore is the build context of the Dockerfile ToolchainDockerfile renders: the
// one file that Dockerfile copies. Docker and Coop read it as .agent/Dockerfile.dockerignore, and
// both keep the Dockerfile and this file in the context whatever it lists.
const ToolchainDockerignore = "# The box image installs tools. The project's files are mounted into the running box.\n" +
	"# List each file .agent/Dockerfile copies. A change to a listed file asks for another build.\n" +
	"**\n" +
	"!.tool-versions\n"

// ToolchainDockerfile renders the box Dockerfile for the tools toolVersions pins, the one
// `coop init --stack asdf` writes. Coop builds it itself for a project that has a .tool-versions
// and no box Dockerfile, so the tools live in an image no box can change.
func ToolchainDockerfile(toolVersions []byte) (string, error) {
	return asdfDockerfile(installedTools(toolVersions))
}

// maxToolVersions bounds the versions of one tool the box build installs. A box can write
// .tool-versions, and 1 MiB of versions kept the build busy for minutes before asdf saw one.
const maxToolVersions = 100

// maxTools bounds the tools it installs, for the same reason.
const maxTools = 100

// asdfDockerfile renders the asdf box image for the tools this repo pins. Unknown tools are fine
// — they just add nothing, and the user edits the generated file.
func asdfDockerfile(tools map[string]bool) (string, error) {
	data, err := templates.ReadFile("templates/dockerfile/asdf")
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(tools))
	for t := range tools {
		names = append(names, t)
	}
	slices.Sort(names) // deterministic output; a re-render can't reorder packages

	var pkgs, env, pre, seed []string
	for _, t := range names {
		for _, p := range toolSystemDeps[t] {
			if !slices.Contains(pkgs, p) { // erlang + python both want build-essential
				pkgs = append(pkgs, p)
			}
		}
		for _, e := range toolchainEnv[t] {
			if !slices.Contains(env, e) { // dotnet and dotnet-core set the same one
				env = append(env, e)
			}
		}
		if s, ok := toolchainPreinstall[t]; ok {
			pre = append(pre, s)
		}
		if s, ok := toolchainSeed[t]; ok {
			seed = append(seed, s)
		}
	}
	slices.Sort(pkgs)

	out := strings.ReplaceAll(string(data), "@MAX_VERSIONS@", strconv.Itoa(maxToolVersions))
	out = strings.ReplaceAll(out, "@MAX_TOOLS@", strconv.Itoa(maxTools))
	out = strings.ReplaceAll(out, "@SYSTEM_PACKAGES@", systemPackagesLayer(pkgs))
	out = strings.ReplaceAll(out, "@TOOLCHAIN_ENV@", indentedContinuation(strings.Join(env, " \\\n    "), "    "))
	out = strings.ReplaceAll(out, "@TOOLCHAIN_PREINSTALL@", seedContinuation(pre))
	out = strings.ReplaceAll(out, "@TOOLCHAIN_SEED@", seedContinuation(seed))
	return out, nil
}

// asdfDockerfileTools is every tool a Dockerfile asdfDockerfile rendered is ready to install: the ones
// whose packages, environment and steps it holds. Rendering that set gives the same file
// again, so a file for which it does not is not one setup wrote. A tool that needs nothing of the
// Dockerfile is not listed.
func asdfDockerfileTools(dockerfile string) map[string]bool {
	_, layer, _ := strings.Cut(dockerfile, installPackages)
	line, _, _ := strings.Cut(layer, " \\\n")
	have := strings.Fields(line)
	out := map[string]bool{}
	for _, t := range toolsNeedingSetup() {
		out[t] = !slices.ContainsFunc(toolSystemDeps[t], func(p string) bool { return !slices.Contains(have, p) }) &&
			!slices.ContainsFunc(toolchainEnv[t], func(e string) bool { return !strings.Contains(dockerfile, e) }) &&
			strings.Contains(dockerfile, toolchainPreinstall[t]) && strings.Contains(dockerfile, toolchainSeed[t])
	}
	maps.DeleteFunc(out, func(_ string, ready bool) bool { return !ready })
	return out
}

// toolsNeedingSetup are the tools that need something of the Dockerfile beyond their .tool-versions
// line, sorted.
func toolsNeedingSetup() []string {
	names := slices.Concat(slices.Collect(maps.Keys(toolSystemDeps)), slices.Collect(maps.Keys(toolchainEnv)),
		slices.Collect(maps.Keys(toolchainPreinstall)), slices.Collect(maps.Keys(toolchainSeed)))
	slices.Sort(names)
	return slices.Compact(names)
}

// installPackages comes before the package names in the layer systemPackagesLayer renders.
const installPackages = " && apt-get install -y --no-install-recommends \\\n      "

// systemPackagesLayer is the apt layer for the packages this repo's tools need beyond Coop's box, or
// a pointer to where one goes when they need none — so a repo whose toolchain downloads binaries
// pays no apt-get at build time.
func systemPackagesLayer(pkgs []string) string {
	if len(pkgs) == 0 {
		return "\n# Add an apt-get layer here, as root, if a tool you add to .tool-versions needs system packages.\n"
	}
	return "\n# Packages this project's tools need beyond co:op's box.\n# Add build dependencies here when you add tools to .tool-versions.\n" +
		"USER root\nRUN apt-get update \\\n" + installPackages + strings.Join(pkgs, " ") +
		" \\\n && apt-get clean && rm -rf /var/lib/apt/lists/*\nUSER node\n"
}

// indentedContinuation renders body as a backslash-continued next line, or "" when there's
// nothing to add — so an empty slot leaves no dangling continuation behind.
func indentedContinuation(body, indent string) string {
	if body == "" {
		return ""
	}
	return " \\\n" + indent + body
}

func seedContinuation(seed []string) string {
	if len(seed) == 0 {
		return ""
	}
	return " \\\n && " + strings.Join(seed, " \\\n && ")
}

// dockerFinds is what detectDocker turned up: the repo's own Dockerfiles and compose files
// (coop's own .agent/Dockerfile / .agent/compose.yml live in the hidden .agent/, never scanned).
type dockerFinds struct {
	dockerfiles []string // repo-relative paths
	composes    []string // repo-relative paths
}

func (f dockerFinds) any() bool { return len(f.dockerfiles) > 0 || len(f.composes) > 0 }

// dockerSkipDirs are directories detectDocker never descends into.
var dockerSkipDirs = map[string]bool{
	"node_modules": true, "vendor": true, "deps": true, "_build": true, "target": true,
	".terraform": true,
}

// detectDocker scans the repo (root + its immediate subdirs) for Dockerfiles and compose
// files, skipping coop's own and heavy/irrelevant dirs. It takes entries in name order, whatever
// order the volume lists them in, and a folder's own files before its subfolders', because coop
// init points at the first file it finds and a root Dockerfile is the likelier one.
//
// A box can swap a folder it can write for a FIFO or a link after the scan lists the root. Each
// folder is opened from the root without following a link or waiting on a FIFO, so the scan
// stays in the project's real folders. A folder that is no longer one, or that coop cannot open
// or list, is skipped: it holds nothing coop init could point at. The project folder is opened
// the same way, since a box can write the folder above a checkout kept inside its project.
func detectDocker(repo string) dockerFinds {
	var f dockerFinds
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return f
	}
	defer root.Close()
	var scan func(dir *os.File, rel string)
	scan = func(dir *os.File, rel string) {
		entries, err := dir.ReadDir(-1)
		if err != nil {
			return
		}
		afterListed(rel)
		slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		var subdirs []string
		for _, e := range entries {
			name := e.Name()
			switch {
			case e.IsDir():
				if rel != "" || strings.HasPrefix(name, ".") || dockerSkipDirs[name] {
					continue // one level down only, and never into hidden or heavy folders
				}
				subdirs = append(subdirs, name)
			case isDockerfile(name):
				f.dockerfiles = append(f.dockerfiles, filepath.Join(rel, name))
			case isComposeFile(name):
				f.composes = append(f.composes, filepath.Join(rel, name))
			}
		}
		for _, name := range subdirs {
			if child, err := safefile.OpenDir(dir, name); err == nil {
				scan(child, name)
				_ = child.Close()
			}
		}
	}
	scan(root, "")
	return f
}

// isDockerfile matches Dockerfile and Dockerfile.<x>. coop's own box Dockerfile lives at
// .agent/Dockerfile — inside the hidden .agent/ that detectDocker never scans — so it needs no
// exclusion here.
func isDockerfile(name string) bool {
	return name == "Dockerfile" || strings.HasPrefix(name, "Dockerfile.")
}

// isComposeFile matches docker-compose / compose .yml/.yaml (incl. .<x>.yml overlays). coop's own
// sibling-services file lives at .agent/compose.yml — inside the hidden .agent/ that detectDocker
// never scans — so it needs no exclusion here.
func isComposeFile(name string) bool {
	for _, pre := range []string{"docker-compose", "compose"} {
		if name == pre+".yml" || name == pre+".yaml" {
			return true
		}
		if strings.HasPrefix(name, pre+".") && (strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
			return true
		}
	}
	return false
}

// composeServices reads the keys of a compose file's top-level services mapping, in file order,
// whatever its indentation, comments or flow style. A file that is not YAML lists none.
func composeServices(data []byte) []string {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	top := doc.Content[0].Content
	for i := 0; i+1 < len(top); i += 2 {
		if top[i].Value != "services" || top[i+1].Kind != yaml.MappingNode {
			continue
		}
		var names []string
		services := top[i+1].Content
		for j := 0; j+1 < len(services); j += 2 {
			if name := services[j].Value; name != "<<" {
				names = append(names, name)
			}
		}
		return names
	}
	return nil
}

// ComposeServiceNames is the exported reader for composeServices — the service names actually
// defined in the compose file at rel inside repo, e.g. for `coop help` to list what `coop up` would
// start. Distinct from the ComposeServices var (the offerable menu): picking "postgres" writes a
// service named "db", so the real name comes from the file. A box can write the file, so it is
// read without waiting on a FIFO and must be a regular file of at most 1 MiB.
func ComposeServiceNames(repo, rel string) ([]string, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, fmt.Errorf("open scaffold root %s: %w", repo, err)
	}
	defer root.Close()
	data, err := readRegular(root, filepath.FromSlash(rel), rel)
	if err != nil {
		return nil, err
	}
	return composeServices(data), nil
}

// DockerSetup is the project's own Docker configuration, when it has one and coop's box is not
// set up yet: the files a person can point box.dockerfile / box.compose at instead of writing
// new ones. It is a POINTER, never an action — coop does not adopt a Dockerfile or start a
// Compose file somebody wrote for their application without being told to.
type DockerSetup struct {
	Dockerfile string // repo-relative path, or ""
	Compose    string // repo-relative path, or ""
}

// DetectDockerSetup reports the project's existing Docker configuration for `coop init` to point
// at. It returns nil when coop's own box Dockerfile already exists (there is nothing to suggest)
// or when the project has no Docker of its own.
func DetectDockerSetup(repo string) *DockerSetup {
	if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(project.DockerfilePath(repo)))); err == nil {
		return nil
	}
	f := detectDocker(repo)
	if !f.any() {
		return nil
	}
	setup := &DockerSetup{}
	if len(f.dockerfiles) > 0 {
		setup.Dockerfile = f.dockerfiles[0]
	}
	if len(f.composes) > 0 {
		setup.Compose = f.composes[0]
	}
	return setup
}
