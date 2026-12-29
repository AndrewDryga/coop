package scaffold

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
)

// co:op 10.1.2 to 20.1.0 wrote one box recipe, apart from the wording of its comments. Setup keeps a
// Dockerfile that is there, so a project set up by one of them still has that recipe, without the later
// fixes to how tools install. templates/dockerfile/asdf-20.1 and the tables here render it again, to
// tell a file nobody edited from one that is the project's own. They never change.
const oldRecipe = "templates/dockerfile/asdf-20.1"

// oldRecipePackages are the package lists it could install: Erlang, Python, Ruby, Rust, Terraform and
// the tools pip installs.
var oldRecipePackages = [][]string{
	{"build-essential", "autoconf", "m4", "libncurses-dev", "libssl-dev"},
	{"build-essential", "libssl-dev", "zlib1g-dev", "libbz2-dev", "libreadline-dev", "libsqlite3-dev", "libffi-dev", "liblzma-dev"},
	{"build-essential", "libssl-dev", "zlib1g-dev", "libyaml-dev"},
	{"build-essential"},
	{"gnupg"},
	{"python3", "python3-pip"},
}

const (
	oldErlangEnv = " \\\n    KERL_BUILD_DOCS=no" +
		" \\\n    KERL_CONFIGURE_OPTIONS=\"--without-wx --without-observer --without-debugger --without-et --without-megaco --without-javac\""
	oldElixirSeed = " \\\n && { command -v mix >/dev/null 2>&1 && mix local.hex --force && mix local.rebar --force || true; }"
)

// oldRecipeWording turns the comments of the earlier releases into 20.1's.
var oldRecipeWording = strings.NewReplacer("Coop", "co:op", "keeps asdf off PATH, so put the shims back", "keeps asdf's shims off PATH, so put them back")

// isOldRecipe reports whether dockerfile is one of those releases' recipe for some list of tools, with
// no edit: rendering the recipe for the tools it holds gives the same file.
func isOldRecipe(dockerfile string) bool {
	dockerfile = oldRecipeWording.Replace(dockerfile)
	_, list, _ := strings.Cut(dockerfile, "--no-install-recommends \\\n      ")
	list, _, _ = strings.Cut(list, " \\\n")
	have := strings.Fields(list)
	var packages []string
	for _, row := range oldRecipePackages {
		if !slices.ContainsFunc(row, func(p string) bool { return !slices.Contains(have, p) }) {
			packages = append(packages, row...)
		}
	}
	slices.Sort(packages)
	env, seed := "", ""
	if strings.Contains(dockerfile, oldErlangEnv) {
		env = oldErlangEnv
	}
	if strings.Contains(dockerfile, oldElixirSeed) {
		seed = oldElixirSeed
	}
	template, err := templates.ReadFile(oldRecipe)
	return err == nil && dockerfile == strings.NewReplacer("@SYSTEM_PACKAGES@", systemPackagesLayer(slices.Compact(packages)),
		"@TOOLCHAIN_ENV@", env, "@TOOLCHAIN_SEED@", seed).Replace(string(template))
}

// DockerfileOutdated reports whether the project's box Dockerfile is the recipe an earlier co:op wrote,
// unedited, and this one can write it again from .tool-versions.
func DockerfileOutdated(repo string) bool {
	if project.DockerfilePath(repo) != project.DefaultDockerfile {
		return false
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return false
	}
	defer root.Close()
	data, err := readRegular(root, filepath.FromSlash(project.DefaultDockerfile), project.DefaultDockerfile)
	if err != nil || !isOldRecipe(string(data)) {
		return false
	}
	versions, err := readToolVersions(repo)
	return err == nil && len(installedTools(versions)) > 0
}

// NextDockerfile is the recipe RewriteDockerfile writes: this co:op's, for the tools .tool-versions pins.
func NextDockerfile(repo string) (string, error) {
	versions, err := readToolVersions(repo)
	if err != nil {
		return "", err
	}
	return ToolchainDockerfile(versions)
}

// DockerfileCopy is where RewriteDockerfile keeps the file it replaces, or "" when Git's last commit
// has it as it is now.
func DockerfileCopy(repo string) string {
	// Git lists a file it does not track, ignores or sees changed, and nothing for a committed one.
	status, err := forkspace.GitOutput(repo, "status", "--porcelain", "--ignored", "--", ":(literal)"+project.DefaultDockerfile)
	if err == nil && status == "" {
		return ""
	}
	name := project.DefaultDockerfile + ".old"
	for n := 2; ; n++ {
		if _, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(name))); err != nil {
			return name
		}
		name = fmt.Sprintf("%s.old%d", project.DefaultDockerfile, n)
	}
}

// RewriteDockerfile replaces the recipe DockerfileOutdated reports with this co:op's, after it kept the
// old one at keep unless that is "" (DockerfileCopy). A file that is no longer that recipe is left
// alone: it is the project's.
func RewriteDockerfile(repo, keep string) error {
	next, err := NextDockerfile(repo)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return err
	}
	defer root.Close()
	before, present, err := readProjectFile(root, project.DefaultDockerfile, project.DefaultDockerfile)
	if err != nil || !present {
		return err
	}
	defer before.dir.Close()
	if !isOldRecipe(string(before.data)) {
		return nil
	}
	if keep != "" {
		wrote, err := writeNewRepoFile(repo, filepath.Join(repo, filepath.FromSlash(keep)), before.data, 0o644, writeAndSync)
		if err != nil {
			return err
		}
		if !wrote {
			return fmt.Errorf("%s was just created by something else; run coop init again", keep)
		}
	}
	return replaceProjectFile(before, project.DefaultDockerfile, []byte(next), writeAndSync)
}

// ProjectNotices are what a project set up by an earlier co:op lacks in the files setup keeps.
func ProjectNotices(repo string) []Notice {
	return append(DockerfileNotices(repo), PrivateFolderNotices(repo)...)
}

// DockerfileNotices names the recipe an earlier co:op wrote, with the commands that write it again.
func DockerfileNotices(repo string) []Notice {
	if !DockerfileOutdated(repo) {
		return nil
	}
	return []Notice{{
		Headline: "An earlier co:op wrote " + project.DefaultDockerfile,
		Reason:   "It has no edits of yours, and it lacks later fixes to how the box installs tools.",
		Action:   "To write it again, run rm " + project.DefaultDockerfile + " && coop init --stack asdf && coop build.",
	}}
}
