package box

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/gatewayimage"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/scaffold"
)

func TestStageBaseImageFilesKeepsSystemPathsReadableUnderPrivateUmask(t *testing.T) {
	// The build runs from an operator's shell: embedded-file staging, like project staging, must
	// not inherit umask 077, which would make COPY system/ / replace /etc with mode 0700.
	previous := syscall.Umask(0o077)
	defer syscall.Umask(previous)
	dir := t.TempDir()
	files := map[string][]byte{
		"Dockerfile":                  []byte("FROM scratch\n"),
		"launchers/codex":             []byte("#!/bin/sh\n"),
		"system/etc/coop/client.conf": []byte("test\n"),
	}
	if err := stageBaseImageFiles(dir, files); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]os.FileMode{
		".":                           0o700,
		"Dockerfile":                  0o644,
		"launchers":                   0o755,
		"launchers/codex":             0o644,
		"system":                      0o755,
		"system/etc":                  0o755,
		"system/etc/coop":             0o755,
		"system/etc/coop/client.conf": 0o644,
	} {
		info, err := os.Stat(filepath.Join(dir, rel))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %04o, want %04o", rel, got, want)
		}
	}
}

// stageBuildContext must OMIT shadowed secrets (and .git) from the Docker build context — so a
// .agent/Dockerfile COPY can't bake them into an image layer — while keeping every non-secret file.
func TestStageBuildContext(t *testing.T) {
	pinHome(t)
	repo := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".agent/Dockerfile", "FROM x\n")
	write("main.go", "package main\n")
	write("config/app.yaml", "ok\n")
	write(".env", "SECRET=1\n")          // shadowed
	write("id_rsa", "KEY\n")             // shadowed (hard key pattern)
	write(".aws/credentials", "creds\n") // shadowed dir
	write(".git/config", "[core]\n")     // .git is never part of a build context

	ctx, cleanup, err := stageBuildContext(repo)
	if err != nil {
		t.Fatalf("stageBuildContext: %v", err)
	}
	defer cleanup()

	exists := func(rel string) bool { _, e := os.Lstat(filepath.Join(ctx, rel)); return e == nil }
	for _, keep := range []string{".agent/Dockerfile", "main.go", "config/app.yaml", "config"} {
		if !exists(keep) {
			t.Errorf("staged context should keep non-secret %q", keep)
		}
	}
	for _, omit := range []string{".env", "id_rsa", ".aws", ".aws/credentials", ".git", ".git/config"} {
		if exists(omit) {
			t.Errorf("staged context must OMIT %q (secret or .git)", omit)
		}
	}
}

func TestStageBuildContextOmitsIgnoredOutputButKeepsAuthoredInputs(t *testing.T) {
	pinHome(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	// Process-wide (not just on the fixture commands) because ignoredBuildPaths — the code under
	// test — shells out to `git ls-files --exclude-standard` with the ambient environment: a
	// developer's core.excludesFile would change which files the staged context is asserted to keep.
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo := t.TempDir()
	gitc := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(rel, body string) {
		t.Helper()
		path := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	gitc("init", "-q")
	write(".gitignore", ".build/\n*.generated\ntracked-but-ignored.txt\n")
	write(".agent/Dockerfile", "FROM x\n")
	write("tracked-but-ignored.txt", "required input\n")
	gitc("add", ".gitignore", ".agent/Dockerfile")
	gitc("add", "-f", "tracked-but-ignored.txt")
	gitc("commit", "-qm", "fixture")
	write(".build/firmware/large.bin", "generated\n")
	write("cache.generated", "generated\n")
	write("work-in-progress.txt", "authored input\n")

	ctx, cleanup, err := stageBuildContext(repo)
	if err != nil {
		t.Fatalf("stageBuildContext: %v", err)
	}
	defer cleanup()
	exists := func(rel string) bool {
		_, err := os.Lstat(filepath.Join(ctx, filepath.FromSlash(rel)))
		return err == nil
	}
	for _, keep := range []string{".agent/Dockerfile", "tracked-but-ignored.txt", "work-in-progress.txt"} {
		if !exists(keep) {
			t.Errorf("staged context should keep tracked or intentionally authored input %q", keep)
		}
	}
	for _, omit := range []string{".build", ".build/firmware/large.bin", "cache.generated"} {
		if exists(omit) {
			t.Errorf("staged context must omit ignored output %q", omit)
		}
	}
}

// baseDockerfile is the base image's Dockerfile as this binary renders it for linux/arm64.
func baseDockerfile(t testing.TB) string {
	t.Helper()
	df, err := BaseDockerfile("arm64")
	if err != nil {
		t.Fatal(err)
	}
	return df
}

// entrypointScript is the base image's coop-entry, cut from the heredoc that installs it.
func entrypointScript(t testing.TB) string {
	t.Helper()
	const start = "COPY <<'ENTRY' /usr/local/bin/coop-entry\n"
	const end = "\nENTRY\nRUN chmod +x /usr/local/bin/coop-entry"
	_, entrypoint, ok := strings.Cut(baseDockerfile(t), start)
	if !ok {
		t.Fatal("base Dockerfile has no coop-entry heredoc")
	}
	entrypoint, _, ok = strings.Cut(entrypoint, end)
	if !ok {
		t.Fatal("base Dockerfile coop-entry heredoc is unterminated")
	}
	return entrypoint
}

// coop-entry records the PATH the box started with, overriding whatever an env file carried, so the
// consult and delegate wrappers can hand their arms the box's PATH instead of a lead client's.
func TestEntrypointRecordsTheBoxPath(t *testing.T) {
	entry := filepath.Join(t.TempDir(), "coop-entry")
	if err := os.WriteFile(entry, []byte(entrypointScript(t)), 0o755); err != nil {
		t.Fatal(err)
	}
	// An empty PATH directory keeps the entry's asdf provisioning off this host.
	boxPath := t.TempDir() + ":/opt/coop/bin"
	cmd := exec.Command("/bin/sh", entry, "/bin/sh", "-c", `printf %s "$COOP_BOX_PATH"`)
	cmd.Env = []string{"PATH=" + boxPath, "COOP_BOX_PATH=/from/an/env/file"}
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != boxPath {
		t.Fatalf("the provider saw COOP_BOX_PATH %q (%v), want the box's own %q", out, err, boxPath)
	}
}

// coop-entry starts the command only once each service forwarder accepts connections, so an app
// that reaches COOP_SERVICE_<NAME>_URL in its first moment is never refused; a forwarder that dies
// or never listens is named on stderr and the command still starts. The socat stand-in binds after
// a delay (or never) and answers the readiness probe only once it has.
func TestEntrypointWaitsForTheServiceForwarders(t *testing.T) {
	entry := filepath.Join(t.TempDir(), "coop-entry")
	if err := os.WriteFile(entry, []byte(entrypointScript(t)), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		listener string // what the stand-in does in place of TCP-LISTEN
		ready    bool
	}{
		"slow to bind": {listener: `sleep 0.5; : > "$MARK.$port"; while [ -e "$MARK.$port" ]; do sleep 0.1; done`, ready: true},
		"dies":         {listener: `exit 1`},
		"never binds":  {listener: `sleep 10`},
	} {
		t.Run(name, func(t *testing.T) {
			bin := t.TempDir()
			mark := filepath.Join(t.TempDir(), "listening")
			socat := "#!/bin/sh\ncase \"$1\" in\n" +
				"TCP-LISTEN:*) port=${1#TCP-LISTEN:}; port=${port%%,*}; " + tc.listener + " ;;\n" +
				"*) port=${3#TCP:127.0.0.1:}; port=${port%%,*}; [ -e \"$MARK.$port\" ] ;;\nesac\n"
			for file, script := range map[string]string{"socat": socat, "setsid": "#!/bin/sh\nexec \"$@\"\n"} {
				if err := os.WriteFile(filepath.Join(bin, file), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { _ = os.Remove(mark + ".5432"); _ = os.Remove(mark + ".8080") })
			cmd := exec.Command("/bin/sh", entry, "/bin/sh", "-c", `echo started; [ -e "$MARK.5432" ] && [ -e "$MARK.8080" ] && echo both-listening`)
			cmd.Env = []string{"PATH=" + bin + ":/bin:/usr/bin", "MARK=" + mark, "COOP_FORWARD=5432:db:5432,8080:web-admin:80"}
			started := time.Now()
			out, err := cmd.CombinedOutput()
			got := string(out)
			if tc.ready {
				if err != nil || got != "started\nboth-listening\n" {
					t.Fatalf("the command started before its forwarders listened: %q (%v)", got, err)
				}
				return
			}
			for _, want := range []string{"started\n", "forwarder for service db is not listening on localhost:5432", "forwarder for service web-admin is not listening on localhost:8080"} {
				if !strings.Contains(got, want) {
					t.Errorf("output %q does not name the dead forwarder: want %q", got, want)
				}
			}
			if elapsed := time.Since(started); elapsed > 10*time.Second {
				t.Errorf("the wait was not bounded: %s", elapsed)
			}
		})
	}
}

// The base installs the qualified clients from the embedded lock — never a floating package, a
// piped installer or a package fetched at build time — with the template fully resolved.
func TestBaseDockerfileInstallsTheQualifiedClients(t *testing.T) {
	df := baseDockerfile(t)
	for _, floating := range []string{"@latest", "npm install -g", "npx ", "install.sh", "AGENT_PACKAGES"} {
		if strings.Contains(df, floating) {
			t.Errorf("BaseDockerfile installs a client outside the lock (%q)", floating)
		}
	}
	if strings.Contains(df, "%!") {
		t.Errorf("BaseDockerfile template not resolved:\n%s", df)
	}
	// The FROM image is driven by a build arg so an update can float it.
	for _, want := range []string{
		"ARG NODE_IMAGE=node:26-trixie-slim", "FROM ${NODE_IMAGE}",
		"COPY package.json package-lock.json global.npmrc /opt/coop/clients/",
		"/usr/local/bin/npm ci --prefix /opt/coop/clients --ignore-scripts",
		"| sha256sum -c -", "COPY launchers/ /opt/coop/bin/", "RUN chmod -R a-w /opt/coop/clients",
		// Every client's updater is off in the image itself, homes mounted or not.
		"COPY system/ /", "ENV DISABLE_UPDATES=1 GROK_DISABLE_AUTOUPDATER=1",
		// The launchers lead PATH, so an asdf shim cannot shadow a qualified client.
		`PATH="/opt/coop/bin:/home/node/.asdf/shims:${PATH}"`,
		// ~/.cache pre-created node-owned so each project's cache volume isn't root-owned.
		"chown node:node /home/node/.asdf /home/node/.cache",
		// agent search/inspect tools, with fd symlinked from Debian's fdfind; shellcheck is a
		// gate tool (coop's own `make check` lints install.sh) a non-root agent can't apt-get.
		"ripgrep fd-find jq tree shellcheck", `ln -s "$(command -v fdfind)" /usr/local/bin/fd`,
		// Models can commit LFS pointers without host publication credentials.
		"git git-lfs", "git lfs install --system --skip-repo",
		// Both inherited shadow packages missed the security update in the pinned Node layer.
		"login.defs passwd",
		// coop-consult uses a kernel-held lock that must be present in the built image.
		"inotify-tools util-linux", "command -v flock >/dev/null",
		// bare python + pip so an agent reaching for them doesn't self-debug a missing tool. Debian's
		// pip refuses to install outside a virtual environment, which python3 -m venv needs its own
		// package to make.
		"python3 python-is-python3 python3-pip python3-venv", `ln -s "$(command -v pip3)" /usr/local/bin/pip`,
		// Playwright's Chromium system libs baked in as root (by the locked Playwright) so a
		// browser launches in the box.
		"/usr/local/bin/node /opt/coop/clients/node_modules/playwright/cli.js install-deps chromium",
		// Login shells source /etc/profile (which resets PATH); a profile.d drop-in re-adds the
		// launchers and asdf shims so go/ruby/… pinned in .tool-versions resolve there too.
		`printf 'export PATH="/opt/coop/bin:/home/node/.asdf/shims:$PATH"\n' > /etc/profile.d/asdf.sh`,
	} {
		if !strings.Contains(df, want) {
			t.Errorf("BaseDockerfile missing %q", want)
		}
	}
}

// Gate analyzers belong in the project's development image. The shared pinned Go
// stage builds the supervisor and asdf; the runtime receives no Go toolchain.
func TestBoxImagesCarryNoGateAnalyzers(t *testing.T) {
	platform := agents.ClientPlatform{OS: "linux", Architecture: "arm64", Libc: "glibc"}
	base, err := baseImageDefinition(platform)
	if err != nil {
		t.Fatal(err)
	}
	spec, _, locked, err := lockedImageDefinition(platform)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := spec.Args["GO_IMAGE"]; ok {
		t.Error("the filtered client image still takes a Go image")
	}
	for name, files := range map[string]map[string][]byte{"base": base, "filtered client": locked.Files} {
		df := string(files["Dockerfile"])
		var stages []string
		for line := range strings.Lines(df) {
			if strings.HasPrefix(line, "FROM ") {
				stages = append(stages, strings.TrimSpace(line))
			}
		}
		if len(stages) != 4 || !strings.HasSuffix(stages[0], " AS helpers") ||
			stages[1] != "FROM ${NODE_IMAGE} AS distro" || stages[2] != "FROM distro AS module-helper" || stages[3] != "FROM distro" {
			t.Errorf("unexpected %s image stages: %q", name, stages)
		}
		for _, tool := range []string{"go install", "staticcheck", "govulncheck", "/bin/jv"} {
			if strings.Contains(strings.ToLower(df), tool) {
				t.Errorf("the %s image still mentions %q", name, tool)
			}
		}
		for file := range files {
			if strings.HasPrefix(file, "staticcheck/") {
				t.Errorf("the %s image still stages %s", name, file)
			}
		}
	}
}

// An agent can author the box Dockerfile (it defines the next box); coop flags an untracked one
// before building. Tracked → quiet; non-git → no signal.
func TestBoxDockerfileUntracked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	// Process-wide, like the fixture above: fileUntracked — the code under test — runs
	// `git ls-files` with the ambient environment, and the fixture commits below must not meet a
	// developer's commit.gpgsign or core.hooksPath.
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	gitc := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", dir}, args...)...)
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	const df = ".agent/Dockerfile"
	write := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, ".agent"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(df)), []byte("FROM x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repo := t.TempDir()
	gitc(repo, "init", "-q")
	write(repo)
	// Present but untracked → flagged.
	if !fileUntracked(repo, df) {
		t.Error("an untracked box Dockerfile should be flagged")
	}
	// Tracked → not flagged.
	gitc(repo, "add", df)
	gitc(repo, "commit", "-qm", "add")
	if fileUntracked(repo, df) {
		t.Error("a committed box Dockerfile should not be flagged")
	}
	// Non-git dir → no signal (false), even with the file present.
	nogit := t.TempDir()
	write(nogit)
	if fileUntracked(nogit, df) {
		t.Error("a non-git repo should not be flagged (untracked isn't meaningful there)")
	}
}

// projectBuildArgs: a base-inheriting Dockerfile gets the COOP_BASE_IMAGE build-arg and, on --fresh,
// --no-cache WITHOUT --pull (the base is a local tag); a standalone one gets --pull on fresh.
func TestProjectBuildArgs(t *testing.T) {
	// Inherits the base: build-arg present, no --pull even on fresh.
	got := projectBuildArgs("/ctx", ".agent/Dockerfile", "coop-app", "coop-box", true, true)
	joined := strings.Join(got, " ")
	if !strings.Contains(joined, "--build-arg COOP_BASE_IMAGE=coop-box") {
		t.Errorf("inheriting build must pass the base build-arg: %v", got)
	}
	id := boxAgentIdentity()
	for _, want := range []string{"--build-arg COOP_BOX_UID=" + fmt.Sprint(id.uid), "--build-arg COOP_BOX_GID=" + fmt.Sprint(id.gid)} {
		if !strings.Contains(joined, want) {
			t.Errorf("inheriting build missing %s: %v", want, got)
		}
	}
	if strings.Contains(joined, "--pull") {
		t.Errorf("a local base can't be pulled — no --pull on an inheriting build: %v", got)
	}
	if !strings.Contains(joined, "--no-cache") {
		t.Errorf("--fresh must still add --no-cache: %v", got)
	}
	// Standalone (external FROM): no base-image arg, but still gets the host identity.
	got = projectBuildArgs("/ctx", ".agent/Dockerfile", "coop-app", "coop-box", false, true)
	joined = strings.Join(got, " ")
	if strings.Contains(joined, "COOP_BASE_IMAGE") {
		t.Errorf("a standalone build must not pass the base arg: %v", got)
	}
	for _, want := range []string{"--build-arg COOP_BOX_UID=" + fmt.Sprint(id.uid), "--build-arg COOP_BOX_GID=" + fmt.Sprint(id.gid)} {
		if !strings.Contains(joined, want) {
			t.Errorf("standalone build missing %s: %v", want, got)
		}
	}
	if !strings.Contains(joined, "--pull") || !strings.Contains(joined, "--no-cache") {
		t.Errorf("a standalone --fresh build should --pull --no-cache: %v", got)
	}
	// Non-fresh standalone: neither --pull nor --no-cache; ends with -t/-f/ctx.
	got = projectBuildArgs("/ctx", ".agent/Dockerfile", "coop-app", "coop-box", false, false)
	joined = strings.Join(got, " ")
	if strings.Contains(joined, "--pull") || strings.Contains(joined, "--no-cache") {
		t.Errorf("a plain build takes no cache flags: %v", got)
	}
	if !strings.HasSuffix(joined, "-t coop-app -f /ctx/.agent/Dockerfile /ctx") {
		t.Errorf("build must target img + resolved -f path + ctx: %v", got)
	}
}

// One manifest in every box: the base and the filtered client image render the very same client
// installation from the same closure — lock, verified native artifacts, launchers, update controls
// — for each platform, and the base's context carries every file that installation copies in.
func TestBothImagesInstallTheSameClients(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		platform := agents.ClientPlatform{OS: "linux", Architecture: arch, Libc: "glibc"}
		closure, err := agents.LockedClientClosure(platform)
		if err != nil {
			t.Fatal(err)
		}
		clients := lockedClientParts(closure)
		base, err := baseImageDefinition(platform)
		if err != nil {
			t.Fatal(err)
		}
		_, _, locked, err := lockedImageDefinition(platform)
		if err != nil {
			t.Fatal(err)
		}
		for name, files := range map[string]map[string][]byte{"base": base, "filtered": locked.Files} {
			df := string(files["Dockerfile"])
			for _, part := range []string{clients.files, clients.install, clients.browserDeps, clients.scripts} {
				if !strings.Contains(df, part) {
					t.Errorf("%s %s image does not install the shared clients:\n%s", arch, name, part)
				}
			}
			for file := range closure.Files {
				if files[file] == nil {
					t.Errorf("%s %s image context lacks %s", arch, name, file)
				}
			}
		}
	}
}

// Both platforms compile the same verified upstream source with the shared pinned compiler.
func TestImagesBuildAsdfFromVerifiedSource(t *testing.T) {
	if raw, err := hex.DecodeString(asdfSourceSHA256); err != nil || len(raw) != sha256.Size {
		t.Fatal("invalid asdf source SHA256")
	}
	step := asdfBuild()
	verify := strings.Index(step, "sha256sum -c -")
	unpack := strings.Index(step, "tar -C /src/asdf")
	build := strings.Index(step, "CGO_ENABLED=0 GOTOOLCHAIN=local go build -mod=readonly -trimpath -buildvcs=false")
	if verify < 0 || unpack < verify || build < unpack || !strings.Contains(step, "https://codeload.github.com/asdf-vm/asdf/tar.gz/"+asdfSourceCommit) || !strings.Contains(step, asdfSourceSHA256) || !strings.Contains(step, "-X main.version=v"+asdfVersion) || !strings.HasSuffix(step, "-o /asdf ./cmd/asdf") {
		t.Fatal("asdf source must be verified before extraction and pinned-compiler build")
	}
	for _, arch := range []string{"amd64", "arm64"} {
		platform := agents.ClientPlatform{OS: "linux", Architecture: arch, Libc: "glibc"}
		base, err := baseImageDefinition(platform)
		if err != nil {
			t.Fatal(err)
		}
		_, _, locked, err := lockedImageDefinition(platform)
		if err != nil {
			t.Fatal(err)
		}
		for name, files := range map[string]map[string][]byte{"base": base, "filtered": locked.Files} {
			df := string(files["Dockerfile"])
			if !strings.Contains(df, "FROM "+gatewayimage.GoBase()+" AS helpers") || !strings.Contains(df, "RUN "+step) || !strings.Contains(df, "COPY --from=helpers /asdf /usr/local/bin/asdf") {
				t.Fatalf("%s/%s lacks the verified asdf build", name, arch)
			}
			if strings.Contains(df, "asdf/releases/download/") {
				t.Fatal("obsolete prebuilt asdf path remains")
			}
		}
	}
}

func TestImagesVerifyModuleHelperAgainstInstalledGit(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		platform := agents.ClientPlatform{OS: "linux", Architecture: arch, Libc: "glibc"}
		base, err := baseImageDefinition(platform)
		if err != nil {
			t.Fatal(err)
		}
		_, _, locked, err := lockedImageDefinition(platform)
		if err != nil {
			t.Fatal(err)
		}
		for name, files := range map[string]map[string][]byte{"base": base, "filtered": locked.Files} {
			if len(moduleGitBuild) == 0 || !bytes.Equal(files["build-module-git.sh"], moduleGitBuild) {
				t.Fatalf("%s/%s missing module build input", name, arch)
			}
			df := string(files["Dockerfile"])
			for _, want := range []string{
				"FROM distro AS module-helper", "COPY build-module-git.sh /src-build.sh", "RUN sh /src-build.sh",
				"FROM distro\n", "COPY --from=module-helper /out/ /usr/local/libexec/coop-module-git/",
				"/usr/local/libexec/coop-module-git/git version", "sha256sum -c /usr/local/libexec/coop-module-git/package.sha256",
			} {
				_, after, ok := strings.Cut(df, want)
				if !ok {
					t.Fatalf("%s/%s missing ordered build step %q", name, arch, want)
				}
				df = after
			}
		}
	}
}

func TestAsdfBuildRefusesTamperedSource(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not available")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0755); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"curl": "#!/bin/sh\nwhile [ $# -gt 0 ]; do [ \"$1\" = --output ] && { printf tampered > \"$2\"; exit 0; }; shift; done\nexit 2\n",
		"tar":  "#!/bin/sh\n: > \"$EXTRACTED\"\n",
		"go":   "#!/bin/sh\n: > \"$BUILT\"\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	step := strings.ReplaceAll(asdfBuild(), "/tmp/coop-asdf.tar.gz", filepath.Join(dir, "asdf.tar.gz"))
	step = strings.ReplaceAll(step, "/src/asdf", filepath.Join(dir, "source"))
	extracted, built := filepath.Join(dir, "extracted"), filepath.Join(dir, "built")
	cmd := exec.Command("sh", "-c", step)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "EXTRACTED="+extracted, "BUILT="+built)
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "FAILED") {
		t.Fatalf("tampered source accepted: %v\n%s", err, out)
	}
	for _, path := range []string{extracted, built} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unverified source reached extraction/build: %s", path)
		}
	}
}

func TestImagesReplaceNPMAfterVerifyingTheCompleteDistribution(t *testing.T) {
	step := npmInstall()
	verify := strings.Index(step, "sha256sum -c -")
	remove := strings.Index(step, "rm -rf /usr/local/lib/node_modules/npm")
	unpack := strings.Index(step, "tar -C /usr/local/lib/node_modules/npm --strip-components=1")
	if verify < 0 || remove < verify || unpack < remove || !strings.Contains(step, imageNPMSHA256) {
		t.Fatal("npm distribution must be verified, old tree removed, then unpacked")
	}
	verifyTar := strings.Index(step, imageTarSHA256+"' /tmp/coop-tar.tgz | sha256sum -c -")
	removeTar := strings.Index(step, "rm -rf /usr/local/lib/node_modules/npm/node_modules/tar")
	unpackTar := strings.Index(step, "tar -C /usr/local/lib/node_modules/npm/node_modules/tar --strip-components=1 -xzf /tmp/coop-tar.tgz")
	if verifyTar < verify || verifyTar > remove || removeTar < unpack || unpackTar < removeTar {
		t.Fatal("verify both archives before installation, then replace the whole bundled tar directory")
	}
	for _, arch := range []string{"amd64", "arm64"} {
		platform := agents.ClientPlatform{OS: "linux", Architecture: arch, Libc: "glibc"}
		base, err := baseImageDefinition(platform)
		if err != nil {
			t.Fatal(err)
		}
		_, _, locked, err := lockedImageDefinition(platform)
		if err != nil {
			t.Fatal(err)
		}
		for name, files := range map[string]map[string][]byte{"base": base, "locked": locked.Files} {
			if !strings.Contains(string(files["Dockerfile"]), "RUN "+step) {
				t.Fatalf("%s/%s omits the reviewed npm distribution", name, arch)
			}
		}
	}
}

func TestNPMInstallRefusesTamperedBytesBeforeRemovingTheOldTree(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not available")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0755); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"curl": "#!/bin/sh\nwhile [ $# -gt 0 ]; do [ \"$1\" = --output ] && { printf tampered > \"$2\"; exit 0; }; shift; done\nexit 2\n",
		"rm":   "#!/bin/sh\n: > \"$MUTATED\"\n",
		"tar":  "#!/bin/sh\n: > \"$MUTATED\"\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	step := strings.NewReplacer("/tmp/coop-", "", "/usr/local/lib/node_modules/npm", "installed-npm").Replace(npmInstall())
	for _, name := range []string{"npm", "tar"} {
		t.Run(name, func(t *testing.T) {
			marker := filepath.Join(dir, name+"-mutated")
			script := step
			if name == "tar" {
				// Accept the npm fixture so the second archive reaches its real checksum check.
				script = strings.Replace(script, imageNPMSHA256, fmt.Sprintf("%x", sha256.Sum256([]byte("tampered"))), 1)
			}
			cmd := exec.Command("sh", "-c", script)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "MUTATED="+marker)
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), name+".tgz: FAILED") {
				t.Fatalf("tampered %s was not rejected: %v\n%s", name, err, out)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("tampered archive reached a destructive/extraction step")
			}
		})
	}
}

// The base image bakes socat and the coop-entry sidecar forwarder (raw-TCP loopback) so a box can
// reach an expose'd sidecar at the same localhost:<hostport> URL the host uses (OIDC issuer match).
func TestBaseDockerfileHasSidecarForwarder(t *testing.T) {
	df := baseDockerfile(t)
	for _, want := range []string{
		"util-linux socat",
		`if [ -n "$COOP_FORWARD" ]`,
		"TCP-LISTEN:$hp,bind=127.0.0.1,fork,reuseaddr",
	} {
		if !strings.Contains(df, want) {
			t.Errorf("base Dockerfile missing sidecar-forwarder bit %q", want)
		}
	}
}

func TestBaseDockerfileUsesEmbeddedSupervisor(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		files, err := baseImageDefinition(agents.ClientPlatform{OS: "linux", Architecture: arch, Libc: "glibc"})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(files["supervisor/main.go"], supervisorSource) || len(supervisorSource) == 0 {
			t.Fatal("missing embedded supervisor")
		}
		df := string(files["Dockerfile"])
		for _, want := range []string{"FROM " + gatewayimage.GoBase() + " AS helpers", "CGO_ENABLED=0 go build", "COPY --from=helpers /coop-supervise /usr/local/libexec/coop-supervise", `exec /usr/local/libexec/coop-supervise "$forward_sessions" "$@"`} {
			if !strings.Contains(df, want) {
				t.Errorf("missing helper packaging %q", want)
			}
		}
		if strings.Contains(df, "live_jobs()") {
			t.Fatal("obsolete shell supervisor remains")
		}
	}
}

// BuildWith must send the runtime's build output to the writer it was GIVEN, never os.Stdout.
// `coop acp` speaks JSON-RPC over os.Stdout and reads the editor's requests from os.Stdin, so a
// build that grabbed either would corrupt the wire and swallow the editor's initialize — the
// reason the ACP path passes an empty reader and os.Stderr.
func TestBuildWithHonorsCallerStreams(t *testing.T) {
	repo := t.TempDir() // no .agent/Dockerfile → the shared-base path, which is what `coop acp` hits
	shim := filepath.Join(t.TempDir(), "rt")
	// Name the daemon's platform, echo a marker on stdout, then print the Dockerfile the build was
	// handed and whatever arrived on stdin, so the test can prove where each landed.
	script := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"  info) echo linux/aarch64; exit 0 ;;\n" +
		"  build) echo BUILD-STDOUT; while [ $# -gt 1 ]; do [ \"$1\" = -f ] && cat \"$2\"; shift; done; cat; exit 0 ;;\n" +
		"esac\n" +
		"exit 0\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := runtime.Runtime{Name: shim}
	cfg := &config.Config{BaseImage: "coop-box", ConfigDir: t.TempDir(), BoxHome: t.TempDir()}

	var out strings.Builder
	if err := BuildWith(rt, cfg, repo, false, "vTest", strings.NewReader("CALLER-STDIN"), &out); err != nil {
		t.Fatalf("BuildWith = %v, want nil", err)
	}
	if got := out.String(); !strings.Contains(got, "BUILD-STDOUT") {
		t.Errorf("build stdout did not reach the caller's writer (an ACP build would have gone to the JSON-RPC wire):\n%s", got)
	}
	// The base builds from its staged context for the daemon's platform; it reads nothing from
	// stdin — in `coop acp` that is the editor's JSON-RPC wire.
	if got := out.String(); !strings.Contains(got, "FROM ${NODE_IMAGE}") || !strings.Contains(got, "COPY launchers/ /opt/coop/bin/") {
		t.Errorf("the staged base Dockerfile did not reach the runtime:\n%s", got)
	}
	if got := out.String(); strings.Contains(got, "CALLER-STDIN") {
		t.Errorf("the base build consumed the caller's stdin:\n%s", got)
	}
}

func TestBuildWithRejectsInvalidProjectBeforeRuntime(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, project.File), []byte("box: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	err := BuildWith(recorderRuntime(t, recorder), &config.Config{BaseImage: "coop-box"}, repo, false, "vTest", strings.NewReader(""), io.Discard)
	if err == nil || !strings.Contains(err.Error(), project.File) {
		t.Fatalf("BuildWith = %v, want policy error", err)
	}
	if _, statErr := os.Stat(recorder); !os.IsNotExist(statErr) {
		t.Fatalf("runtime was invoked before policy validation: %v", statErr)
	}
}

// Boxes no longer install tools when they start: a project's tools live in its toolchain image,
// which no box can change. The base keeps asdf and its shims on PATH for the images built on it.
func TestBaseInstallsNoToolsAtStart(t *testing.T) {
	df, err := BaseDockerfile("amd64")
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"asdf install", "asdf plugin add", "COOP_NO_ASDF", "COOP_QUIET", "asdf set --home"} {
		if strings.Contains(df, gone) {
			t.Errorf("BaseDockerfile still has %q", gone)
		}
	}
}

// An ignored folder ignores itself and everything below it, at any depth; a name that only starts
// like it does not.
func TestIgnoredBuildPathsCoversEverythingBelowAnIgnoredFolder(t *testing.T) {
	pinHome(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo := t.TempDir()
	writeTree(t, repo, map[string]string{".gitignore": "build/\nsrc/cache/\nnotes.txt\n", "build/a/b.txt": "x", "src/cache/c": "x", "src/cachex/d": "x", "src/main.go": "x", "notes.txt": "x"})
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	ignored := ignoredBuildPaths(repo)
	for path, want := range map[string]bool{"build": true, "build/a/b.txt": true, "./build/a": true, "src/cache": true, "src/cache/c": true,
		"notes.txt": true, "src": false, "src/cachex/d": false, "src/main.go": false, "buildx": false} {
		if got := ignored(path); got != want {
			t.Errorf("ignored(%q) = %v, want %v", path, got, want)
		}
	}
}

// Git lists no ignored files inside a submodule, so its dependencies and build output were copied and
// hashed on every build, and any change there asked for a new approval.
func TestBuildContextLeavesOutASubmodulesIgnoredOutput(t *testing.T) {
	pinHome(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "protocol.file.allow=always", "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	commit := func(dir string) {
		t.Helper()
		git(dir, "add", "-A")
		git(dir, "commit", "-qm", "x")
	}
	inner, sub, repo := t.TempDir(), t.TempDir(), t.TempDir()
	for dir, files := range map[string]map[string]string{
		inner: {".gitignore": "out/\n", "lib.c": "x"},
		sub:   {".gitignore": "node_modules/\n*.log\n", "index.js": "x"},
		repo:  {".gitignore": "dist/\n", ".agent/Dockerfile": "FROM x\nCOPY . .\n"},
	} {
		git(dir, "init", "-q")
		writeTree(t, dir, files)
		commit(dir)
	}
	git(sub, "submodule", "add", "-q", inner, "inner")
	commit(sub)
	git(repo, "submodule", "add", "-q", sub, "libs/my sub")
	git(repo, "submodule", "update", "-q", "--init", "--recursive")
	commit(repo)
	digest := func() (string, []string) {
		t.Helper()
		entries, err := buildContextSelection(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		sum, err := contextDigest(t.Context(), repo, entries, nil)
		if err != nil {
			t.Fatal(err)
		}
		var files []string
		for _, entry := range entries {
			if !entry.mode.IsDir() {
				files = append(files, filepath.ToSlash(entry.rel))
			}
		}
		return sum, files
	}
	before, _ := digest()
	writeTree(t, repo, map[string]string{"libs/my sub/node_modules/a/index.js": "x", "libs/my sub/debug.log": "x", "libs/my sub/inner/out/lib.o": "x"})
	after, files := digest()
	want := []string{".agent/Dockerfile", ".gitignore", ".gitmodules", "libs/my sub/.gitignore", "libs/my sub/.gitmodules", "libs/my sub/index.js", "libs/my sub/inner/.gitignore", "libs/my sub/inner/lib.c"}
	if after != before || !slices.Equal(files, want) {
		t.Errorf("build files = %q, want %q (digest changed: %v)", files, want, after != before)
	}
	// A file the submodule does not ignore still counts, and so does everything in one whose Git folder
	// is not its own.
	writeTree(t, repo, map[string]string{"libs/my sub/new.js": "x"})
	if changed, _ := digest(); changed == before {
		t.Error("a new source file in the submodule did not change the digest")
	}
	if err := os.WriteFile(filepath.Join(repo, "libs", "my sub", ".git"), []byte("gitdir: "+filepath.Join(inner, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, files := digest(); !slices.Contains(files, "libs/my sub/debug.log") {
		t.Errorf("a submodule that points at another repository still left files out: %q", files)
	}
}

// COOP_IMAGE means "use exactly this image": every build plan, and so `coop build`, `coop update`
// and an editor session's automatic build, refuses before it touches the runtime, so the
// operator's image is never retagged.
func TestEveryBuildRefusesUnderCOOPIMAGE(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	shim := filepath.Join(dir, "runtime")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\necho \"$*\" >> '"+calls+"'\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	own := t.TempDir()
	if err := os.MkdirAll(filepath.Join(own, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(own, ".agent", "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tools := t.TempDir()
	writeToolVersions(t, tools, "golang 1.26.5\n")
	cfg := &config.Config{LocalDir: t.TempDir(), BaseImage: "coop-box:test", ImageOverride: "operator/image:1", Egress: "open"}
	rt := runtime.Runtime{Name: shim}
	for name, repo := range map[string]string{"shared base": "", "toolchain": tools, "project Dockerfile": own} {
		if _, err := PlanBuild(rt, cfg, repo, false); err == nil || err.Error() != "COOP_IMAGE is set; unset it to build this project" {
			t.Errorf("%s plan under COOP_IMAGE = %v", name, err)
		}
		if err := BuildWith(rt, cfg, repo, false, "", strings.NewReader(""), io.Discard); err == nil {
			t.Errorf("%s build under COOP_IMAGE ran", name)
		}
	}
	if data, _ := os.ReadFile(calls); len(data) > 0 {
		t.Fatalf("a build under COOP_IMAGE called the runtime:\n%s", data)
	}
	if _, skewed := BaseImageSkew(cfg, cfg.ImageOverride); skewed {
		t.Fatal("the COOP_IMAGE image read as a stale base to rebuild")
	}
}

// A worker job builds its own coop-job or toolchain tag on top of COOP_IMAGE, and a missing
// COOP_IMAGE is never built as Coop's base under the operator's name.
func TestAControllerBuildNeverTagsTheImageOverride(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	shim := filepath.Join(dir, "runtime")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\necho \"$*\" >> '"+calls+"'\ncase \"$1 $2\" in \"image inspect\") exit 1 ;; \"info --format\") echo linux/aarch64 ;; esac\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	writeToolVersions(t, repo, "golang 1.26.5\n")
	cfg := &config.Config{LocalDir: t.TempDir(), BaseImage: "coop-box:test", ImageOverride: "operator/image:1", Egress: "open"}
	_, _ = controllerToolchainImage(cfg, runtime.Runtime{Name: shim}, repo, io.Discard)
	data, _ := os.ReadFile(calls)
	if strings.Contains(string(data), "-t operator/image:1") || strings.Contains(string(data), "--tag operator/image:1") {
		t.Fatalf("a controller build tagged COOP_IMAGE:\n%s", data)
	}
}

func TestAppleBaseRecipeSize(t *testing.T) {
	// Apple container 1.7.1 closed the builder stream even below its 16 KiB
	// check. A 14,000-byte Dockerfile built on arm64, a 15,000-byte one did not.
	df, err := BaseDockerfile("arm64")
	if err != nil {
		t.Fatal(err)
	}
	if len(df) > 14000 {
		t.Fatalf("base Dockerfile is %d bytes, keep it within the tested Apple builder budget of 14000", len(df))
	}
}

// A Dockerfile on its own base that only mentions COOP_BASE_IMAGE in a comment does not build Coop's
// base first, and `coop update` still pulls the base it does use.
func TestPlanBuildReadsTheBaseFromInstructions(t *testing.T) {
	pinHome(t)
	docker := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\n[ \"$1 $2\" = \"image inspect\" ] && exit 1\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for dockerfile, want := range map[string]bool{
		"ARG COOP_BASE_IMAGE=coop-box\nFROM ${COOP_BASE_IMAGE}\n":        true,
		"FROM \\\n  # the shared box\n  $COOP_BASE_IMAGE\n":              true,
		"# not FROM ${COOP_BASE_IMAGE}: we bring our own\nFROM debian\n": false,
	} {
		repo, _ := gitProject(t, dockerfile)
		plan, err := PlanBuild(runtime.Runtime{Name: docker}, &config.Config{BaseImage: "coop-box"}, repo, false)
		if err != nil {
			t.Fatal(err)
		}
		if plan.BaseFirst != want || plan.CarriesQualifiedClients() != want {
			t.Errorf("%q: base first %v, qualified clients %v, want %v", dockerfile, plan.BaseFirst, plan.CarriesQualifiedClients(), want)
		}
	}
}

// coop init offers a Node.js pin to a project on another release line than the box's.
func TestScaffoldKnowsTheBoxesNodeRelease(t *testing.T) {
	for _, image := range []string{pinnedNodeImage, floatingNodeImage} {
		tag := strings.TrimPrefix(image, "node:")
		if major, _, _ := strings.Cut(strings.SplitN(tag, "-", 2)[0], "."); major != scaffold.BoxNodeMajor {
			t.Errorf("the box is built from %s, and coop init says it has Node.js %s", image, scaffold.BoxNodeMajor)
		}
	}
}
