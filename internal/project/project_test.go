package project

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func writeProject(t *testing.T, body string) string {
	t.Helper()
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, File), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

// TestLoadMissing: no .agent/project.yaml is the common single-repo case — empty, no error.
func TestLoadMissing(t *testing.T) {
	p, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("missing file must not error: %v", err)
	}
	if len(p.Subprojects) != 0 || len(p.Serve.Ports) != 0 {
		t.Errorf("missing file must yield empty project, got %+v", p)
	}
}

func TestLoadBoundsRepositoryInput(t *testing.T) {
	repo := writeProject(t, "#"+strings.Repeat("x", maxProjectBytes))
	if _, err := Load(repo); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversized config: %v", err)
	}
}

func TestProjectCaptureRejectsReplacedSources(t *testing.T) {
	for _, replacement := range []string{"parent", "file", "symlink", "fifo"} {
		t.Run(replacement, func(t *testing.T) {
			repo := writeProject(t, "box:\n  egress: offline\n")
			path := filepath.Join(repo, File)
			parent, err := os.Lstat(filepath.Dir(path))
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if replacement == "parent" {
				if err := os.Rename(filepath.Dir(path), filepath.Join(repo, "original")); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Rename(path, path+".original"); err != nil {
				t.Fatal(err)
			}
			switch replacement {
			case "parent", "file":
				err = os.WriteFile(path, []byte("box:\n  egress: open\n"), 0o600)
			case "symlink":
				err = os.Symlink(path+".original", path)
			case "fifo":
				err = syscall.Mkfifo(path, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := readProjectFile(path, parent, before); err == nil {
				t.Fatal("captured a replaced source")
			}
		})
	}
}

func TestLoadRejectsPresentUnsafeEntries(t *testing.T) {
	assertPolicyError := func(t *testing.T, repo string) {
		t.Helper()
		if _, err := Load(repo); err == nil || !strings.Contains(err.Error(), File) {
			t.Fatalf("Load = %v, want an error naming %s", err, File)
		}
	}

	t.Run("symlink", func(t *testing.T) {
		repo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "project.yaml")
		if err := os.WriteFile(target, []byte("serve: {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(repo, File)); err != nil {
			t.Fatal(err)
		}
		assertPolicyError(t, repo)
		assertSymlinkRemedy(t, repo, "co:op requires a regular project file.")
	})

	t.Run("dangling symlink", func(t *testing.T) {
		repo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(repo, "missing"), filepath.Join(repo, File)); err != nil {
			t.Fatal(err)
		}
		assertPolicyError(t, repo)
	})

	t.Run("symlinked agent directory", func(t *testing.T) {
		repo := t.TempDir()
		target := t.TempDir()
		if err := os.WriteFile(filepath.Join(target, "project.yaml"), []byte("serve: {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(repo, ".agent")); err != nil {
			t.Fatal(err)
		}
		assertPolicyError(t, repo)
		assertSymlinkRemedy(t, repo, "co:op reads project config without following links.")
	})

	t.Run("directory", func(t *testing.T) {
		repo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo, File), 0o755); err != nil {
			t.Fatal(err)
		}
		assertPolicyError(t, repo)
	})

	t.Run("unreadable", func(t *testing.T) {
		repo := writeProject(t, "serve: {}\n")
		path := filepath.Join(repo, File)
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		if _, err := Load(repo); err == nil {
			if os.Geteuid() == 0 {
				t.Skip("root can read mode-000 files")
			}
			t.Fatalf("Load unreadable %s = nil error", File)
		} else if !strings.Contains(err.Error(), File) {
			t.Fatalf("Load error = %v, want it to name %s", err, File)
		}
	})
}

// TestLoadParse: subprojects + serve ports both parse.
func TestLoadParse(t *testing.T) {
	repo := writeProject(t, "subprojects:\n  - runner\n  - packs\nserve:\n  ports:\n    - 5173\n    - 3000\ngate_sources:\n  - run\n  - tools/internal/devtool/gates.go\n")
	p, err := Load(repo)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(p.Subprojects) != 2 || p.Subprojects[0] != "runner" || p.Subprojects[1] != "packs" {
		t.Errorf("subprojects = %v", p.Subprojects)
	}
	if len(p.Serve.Ports) != 2 || p.Serve.Ports[0] != 5173 {
		t.Errorf("ports = %v", p.Serve.Ports)
	}
	if !slices.Equal(p.GateSources, []string{"run", "tools/internal/devtool/gates.go"}) {
		t.Errorf("gate sources = %v", p.GateSources)
	}
}

// TestLoadInvalid: a typo surfaces as an error, not a silent no-op.
func TestLoadInvalid(t *testing.T) {
	cases := map[string]string{
		"bad port":             "serve:\n  ports:\n    - 70000\n",
		"zero port":            "serve:\n  ports:\n    - 0\n",
		"bad yaml":             "serve: [\n",
		"second document":      "---\n---\nbox:\n  egress: offline\n",
		"absolute sub":         "subprojects:\n  - /etc\n",
		"escaping sub":         "subprojects:\n  - ../evil\n",
		"empty gate source":    "gate_sources:\n  - \"\"\n",
		"absolute gate source": "gate_sources:\n  - /tmp/check.sh\n",
		"escaping gate source": "gate_sources:\n  - ../check.sh\n",
		// KnownFields: an unknown key (a typo'd `subproject:`) errors instead of silently doing nothing.
		"unknown key":                    "subproject:\n  - runner\n",
		"unknown box key":                "box:\n  egres: none\n",
		"bad egress":                     "box:\n  egress: full\n",
		"retired egress spelling":        "box:\n  egress: none\n", // the file says offline; none is internal only
		"bad pids":                       "box:\n  pids: lots\n",
		"negative pids":                  "box:\n  pids: \"-5\"\n",
		"no_new_privileges is not a key": "box:\n  no_new_privileges: false\n",
		"empty env key":                  "box:\n  env:\n    \"\": value\n",
		"bad env key":                    "box:\n  env:\n    1HOST: db\n",
		"reserved env key":               "box:\n  env:\n    COOP_BOX: fake\n",
		"multiline env value":            "box:\n  env:\n    VALUE: |\n      one\n      two\n",
		"escaping review compose":        "review:\n  compose: ../compose.yml\n",
		"reserved review env":            "review:\n  env:\n    COOP_BOX: fake\n",
		"multiline review env":           "review:\n  env:\n    VALUE: |\n      one\n      two\n",
	}
	for name, body := range cases {
		if _, err := Load(writeProject(t, body)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

// serve.command is the dev server coop up --serve runs, and serve.watch the globs that restart it.
func TestLoadServeCommandAndWatch(t *testing.T) {
	p, err := Load(writeProject(t, "serve:\n  ports: [5173]\n  command: ./run serve --port 5173\n  watch: [./config//*.json, .env.local, 'src/**/*.graphql']\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Serve.Command != "./run serve --port 5173" || !slices.Equal(p.Serve.Watch, []string{"config/*.json", ".env.local", "src/**/*.graphql"}) {
		t.Fatalf("serve = %+v", p.Serve)
	}
	for name, tc := range map[string]struct{ body, want string }{
		"blank command":        {"serve:\n  command: '  '\n", "serve.command is empty"},
		"multiline command":    {"serve:\n  command: |\n    one\n    two\n", "serve.command must be one line"},
		"nul in command":       {"serve:\n  command: \"run\\0x\"\n", "serve.command must be one line"},
		"long command":         {"serve:\n  command: " + strings.Repeat("x", maxServeCommandBytes+1) + "\n", "longer than 4096 bytes"},
		"watch alone":          {"serve:\n  watch: [.env]\n", "serve.watch needs serve.command"},
		"absolute watch":       {"serve:\n  command: x\n  watch: [/etc/passwd]\n", `serve.watch "/etc/passwd" must be a relative glob`},
		"escaping watch":       {"serve:\n  command: x\n  watch: [config/../../secrets]\n", "must be a relative glob"},
		"parent watch":         {"serve:\n  command: x\n  watch: ['../*']\n", "must be a relative glob"},
		"whole repo watch":     {"serve:\n  command: x\n  watch: [.]\n", "must be a relative glob"},
		"empty watch":          {"serve:\n  command: x\n  watch: ['']\n", "must be a relative glob"},
		"bad pattern":          {"serve:\n  command: x\n  watch: ['config/[a']\n", "must be a relative glob"},
		"backslash watch":      {"serve:\n  command: x\n  watch: ['config\\*.json']\n", "must be a relative glob"},
		"too many watch":       {"serve:\n  command: x\n  watch: [" + strings.Repeat("a,", maxServeWatch) + "a]\n", "more than 32 globs"},
		"padded watch glob":    {"serve:\n  command: x\n  watch: [' .env']\n", "must be a relative glob"},
		"multiline watch glob": {"serve:\n  command: x\n  watch: [\"a\\nb\"]\n", "must be a relative glob"},
	} {
		if _, err := Load(writeProject(t, tc.body)); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), File+": ") {
			t.Errorf("%s: %v, want an error naming %s and %q", name, err, File, tc.want)
		}
	}
}

// box.memory and box.cpus take the forms COOP_MEMORY and COOP_CPUS take, the values below being
// internal/config's own test values, since Docker refuses any other form only once the box is being
// created. A refusal names the setting, the value and what to use instead.
func TestLoadBoxCapsTakeDockersForms(t *testing.T) {
	for key, values := range map[string][]string{
		"memory": {"512m", " 512m ", "1.5G", "4GiB", "1073741824", "0"},
		"cpus":   {"2", " 0.5 ", ".5", "1.500", "0"},
	} {
		for _, value := range values {
			p, err := Load(writeProject(t, "box:\n  "+key+": "+strconv.Quote(value)+"\n"))
			if err != nil {
				t.Errorf("box.%s %q: %v, want it accepted", key, value, err)
				continue
			}
			if got := map[string]string{"memory": p.Box.Memory, "cpus": p.Box.CPUs}[key]; got != strings.TrimSpace(value) {
				t.Errorf("box.%s %q reads as %q, want %q", key, value, got, strings.TrimSpace(value))
			}
		}
	}
	for key, tc := range map[string]struct {
		values []string
		use    string
	}{
		"memory": {[]string{"lots", "-1g", "4gg", "4ki", "1.2.3g", ".1b", "9999p"}, "use a size such as 512m or 4g"},
		"cpus":   {[]string{"many", "-1", "1/2", "0.0000000001", "9223372036.854775808"}, "use a number of CPUs such as 0.5 or 2"},
	} {
		for _, value := range tc.values {
			_, err := Load(writeProject(t, "box:\n  "+key+": "+strconv.Quote(value)+"\n"))
			if want := File + ": box." + key + " " + strconv.Quote(value) + " — " + tc.use; err == nil || err.Error() != want {
				t.Errorf("box.%s %q = %v, want %q", key, value, err, want)
			}
		}
	}
}

// TestLoadBoxGate: the committed box policy + merge gate parse; pointer booleans keep absent ≠ false;
// an all-comments file (the scaffolded template) is valid and empty.
func TestLoadBoxGate(t *testing.T) {
	p, err := Load(writeProject(t, "box:\n  env:\n    PGHOST: db\n    PGPORT: \"5432\"\n  egress: offline\n  auto_up: false\n  memory: 4g\n  cpus: \"2\"\n  pids: 2048\nreview:\n  compose: dev/review-compose.yml\n  env:\n    CI: \"1\"\n    DATABASE_URL: postgres://postgres@db/test\ngate: make check\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if p.Box.Egress != "none" || p.Box.Memory != "4g" || p.Box.CPUs != "2" || p.Box.Pids != "2048" {
		t.Errorf("box = %+v", p.Box)
	}
	if p.Box.AutoUp == nil || *p.Box.AutoUp {
		t.Errorf("auto_up should be explicitly false, got %v", p.Box.AutoUp)
	}
	if p.Box.Env["PGHOST"] != "db" || p.Box.Env["PGPORT"] != "5432" {
		t.Errorf("box env = %v", p.Box.Env)
	}
	if p.Box.Network != nil {
		t.Errorf("network was absent — must stay nil (absent ≠ false), got %v", *p.Box.Network)
	}
	if p.Gate.Command != "make check" || len(p.Gate.Checks) != 0 || len(p.GateSources) != 0 {
		t.Errorf("gate = %+v", p.Gate)
	}
	if p.Review.Compose != "dev/review-compose.yml" || p.Review.Env["CI"] != "1" {
		t.Errorf("review = %+v", p.Review)
	}
	// An all-comments file (what coop init scaffolds) parses as empty, not an EOF error.
	if p, err := Load(writeProject(t, "# only comments\n#box:\n#  egress: none\n")); err != nil || p.Box.Egress != "" {
		t.Errorf("all-comments file must load empty, got %+v, %v", p, err)
	}
	// unlimited / 0 pids are accepted spellings for "no cap".
	if _, err := Load(writeProject(t, "box:\n  pids: unlimited\n")); err != nil {
		t.Errorf("pids: unlimited must be accepted: %v", err)
	}
}

// gate: as a mapping is named checks in the file's order, which is the order they run in. A name
// that would not read as one word, a repeated name, a check with no command and a mapping with no
// checks are refused with the line they are on.
func TestLoadNamedGateChecks(t *testing.T) {
	p, err := Load(writeProject(t, "gate:\n  test: go test ./...\n  lint: make lint\n  docs.check: \"make docs-check\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Check{{"test", "go test ./..."}, {"lint", "make lint"}, {"docs.check", "make docs-check"}}
	if p.Gate.Command != "" || !slices.Equal(p.Gate.Checks, want) {
		t.Errorf("gate = %+v, want the checks in file order %+v", p.Gate, want)
	}
	if p, err := Load(writeProject(t, "gate:\n")); err != nil || p.Gate.Command != "" || len(p.Gate.Checks) != 0 {
		t.Errorf("an empty gate: = %+v, %v; want no checks", p, err)
	}
	many := "gate:\n"
	for i := range maxChecks + 1 {
		many += fmt.Sprintf("  c%d: make c%d\n", i, i)
	}
	for body, want := range map[string]string{
		"gate:\n  Lint: make lint\n":                   `line 2: gate check name "Lint" must be`,
		"gate:\n  -lint: make lint\n":                  `line 2: gate check name "-lint" must be`,
		"gate:\n  lint: make lint\n  lint: make vet\n": `line 3: gate.lint is listed twice`,
		"gate:\n  lint:\n":                             `line 2: gate.lint should be the check's command`,
		"gate:\n  lint: \"  \"\n":                      `line 2: gate.lint should be the check's command`,
		"gate:\n  lint: [make, lint]\n":                `line 2: gate.lint should be the check's command`,
		"gate: {}\n":                                   `line 1: gate lists no checks`,
		many:                                           fmt.Sprintf("gate lists more than %d checks", maxChecks),
	} {
		if _, err := Load(writeProject(t, body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Load(%q) = %v, want %q", body, err, want)
		}
	}
}

// TestBoxDockerfileComposePaths: box.dockerfile / box.compose resolve to their configured value,
// else the .agent/ defaults; an escaping or absolute path is rejected at Load.
func TestBoxDockerfileComposePaths(t *testing.T) {
	// Absent project.yaml (and unset keys) → the defaults.
	empty := t.TempDir()
	if got := DockerfilePath(empty); got != DefaultDockerfile {
		t.Errorf("default dockerfile = %q, want %q", got, DefaultDockerfile)
	}
	if got := ComposePath(empty); got != DefaultCompose {
		t.Errorf("default compose = %q, want %q", got, DefaultCompose)
	}
	// Configured overrides win (and are cleaned).
	repo := writeProject(t, "box:\n  dockerfile: build/box.Dockerfile\n  compose: ./docker-compose.yml\n")
	if got := DockerfilePath(repo); got != "build/box.Dockerfile" {
		t.Errorf("override dockerfile = %q, want build/box.Dockerfile", got)
	}
	if got := ComposePath(repo); got != "docker-compose.yml" {
		t.Errorf("override compose = %q, want docker-compose.yml", got)
	}
	// A path that escapes or leaves the repo is rejected at Load (tighten-only, like subprojects).
	for _, bad := range []string{"box:\n  dockerfile: ../evil\n", "box:\n  compose: /etc/passwd\n"} {
		if _, err := Load(writeProject(t, bad)); err == nil {
			t.Errorf("expected an error for out-of-repo box path:\n%s", bad)
		}
	}
}

// TestTaskDirs: single repo → just .agent/tasks; monorepo → each subproject's queue (+ root's if it
// has one). Falls back to .agent/tasks when there's no project.yaml.
func TestTaskDirs(t *testing.T) {
	// No project.yaml → the plain default.
	got, err := TaskDirs(t.TempDir())
	if err != nil || len(got) != 1 || got[0] != filepath.Join(".agent", "tasks") {
		t.Fatalf("no project.yaml → %v, %v; want [.agent/tasks]", got, err)
	}

	// Monorepo without a root queue → only the members'.
	repo := writeProject(t, "subprojects:\n  - runner\n  - packs\n")
	got, err = TaskDirs(repo)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join("runner", ".agent", "tasks"), filepath.Join("packs", ".agent", "tasks")}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("monorepo dirs = %v, want %v", got, want)
	}

	// Root that ALSO has its own queue → it's included first.
	if err := os.MkdirAll(filepath.Join(repo, ".agent", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, _ = TaskDirs(repo)
	if len(got) != 3 || got[0] != filepath.Join(".agent", "tasks") {
		t.Errorf("with a root queue, dirs = %v, want root first + 2 members", got)
	}
}

// TestHostPort: deterministic per (repo, port), distinct across repos and ports, within the window.
func TestHostPort(t *testing.T) {
	if a1, a2 := HostPort("/a", 5173), HostPort("/a", 5173); a1 != a2 {
		t.Errorf("HostPort must be deterministic for the same repo+port: %d vs %d", a1, a2)
	}
	if HostPort("/a", 5173) == HostPort("/b", 5173) {
		t.Error("different repos should map to different host ports")
	}
	if HostPort("/a", 5173) == HostPort("/a", 3000) {
		t.Error("different container ports should map to different host ports")
	}
	if p := HostPort("/a", 5173); p < hostPortBase || p >= hostPortBase+hostPortSpan {
		t.Errorf("host port %d outside [%d,%d)", p, hostPortBase, hostPortBase+hostPortSpan)
	}
}

// assertSymlinkRemedy checks that a refused symlink is named as one, with what to do about it —
// a dotfile-managed .agent or project.yaml is a common setup, and "must be a directory" (which it
// is) or "must be a regular file" sent people looking in the wrong place.
func assertSymlinkRemedy(t *testing.T, repo, requirement string) {
	t.Helper()
	_, err := Load(repo)
	if err == nil || !strings.Contains(err.Error(), "is a symbolic link") || !strings.Contains(err.Error(), requirement) {
		t.Fatalf("Load error = %v; want the link named and the requirement %q", err, requirement)
	}
}

// A controller review takes only the review stack from a candidate's project file: emisar's
// review database never started because that path read nothing from it (2026-10-01). The rest of
// the file is not the review's to read, so a box setting it never uses cannot fail a review, while
// the review block is checked as Load checks it.
func TestLoadReviewReadsOnlyTheReviewStack(t *testing.T) {
	review, err := LoadReview(writeProject(t, "box: [settings no review uses]\nreview:\n  compose: dev/review-compose.yml\n  env:\n    DATABASE_URL: postgres://postgres@db/test\n"))
	if err != nil || review.Compose != "dev/review-compose.yml" || review.Env["DATABASE_URL"] != "postgres://postgres@db/test" {
		t.Fatalf("review = %+v, %v", review, err)
	}
	if review, err := LoadReview(t.TempDir()); err != nil || review.Compose != "" || review.Env != nil {
		t.Fatalf("a repository without a project file declares no stack: %+v, %v", review, err)
	}
	for name, body := range map[string]string{
		"escaping compose":   "review:\n  compose: ../compose.yml\n",
		"unknown review key": "review:\n  composer: dev/review-compose.yml\n",
		"reserved env name":  "review:\n  env:\n    COOP_REVIEW: \"0\"\n",
		"multi-line env":     "review:\n  env:\n    URL: \"a\\nb\"\n",
		"not a review block": "review: [dev/review-compose.yml]\n",
	} {
		if _, err := LoadReview(writeProject(t, body)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	// A problem in the block names the file's own line, in the words Parse uses.
	for body, want := range map[string]string{
		"box: {}\n\nreview:\n  compose: x.yml\n  composer: x.yml\n": `line 5: unknown setting "composer"`,
		"gate: make\nreview:\n  env: [CI]\n":                        `line 3: a list should be a group of settings`,
	} {
		_, err := LoadReview(writeProject(t, body))
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "project.Review") {
			t.Errorf("LoadReview(%q) = %v, want %q", body, err, want)
		}
	}
}

// Members can nest, so a path under terraform/environments/va1/blitz-apps sits inside two declared
// members. It belongs to the nearest one: scoping it to both would route the same work to two
// queues.
func TestNearestSubprojectWinsWhenMembersNest(t *testing.T) {
	members := []string{"terraform/environments/va1", "terraform/environments/va1/blitz-apps", "portal"}
	for _, tc := range []struct{ rel, want string }{
		{filepath.FromSlash("terraform/environments/va1/blitz-apps/main.tf"), "terraform/environments/va1/blitz-apps"},
		{filepath.FromSlash("terraform/environments/va1/blitz-apps"), "terraform/environments/va1/blitz-apps"},
		{filepath.FromSlash("terraform/environments/va1/modules/x.tf"), "terraform/environments/va1"},
		{filepath.FromSlash("portal/src/a.go"), "portal"},
	} {
		if got, ok := NearestSubproject(members, tc.rel); !ok || got != tc.want {
			t.Errorf("NearestSubproject(%q) = %q, %v; want %q", tc.rel, got, ok, tc.want)
		}
	}
	if got, ok := NearestSubproject(members, filepath.FromSlash("docs/readme.md")); ok {
		t.Errorf("a path outside every member resolved to %q", got)
	}
}

// box.private names folders of the checkout, each mounted from a volume of its own.
func TestLoadBoxPrivate(t *testing.T) {
	p, err := Load(writeProject(t, "box:\n  private: [node_modules, ./.next/, apps//web/node_modules]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"node_modules", ".next", "apps/web/node_modules"}; !slices.Equal(p.Box.Private, want) {
		t.Fatalf("private = %q, want %q", p.Box.Private, want)
	}
	tooMany := "box:\n  private:\n"
	for i := 0; i <= MaxPrivateFolders; i++ {
		tooMany += fmt.Sprintf("    - f%d\n", i)
	}
	for body, want := range map[string]string{
		"box:\n  private: [/node_modules]\n":              `box.private "/node_modules" must be a folder inside the checkout`,
		"box:\n  private: [../node_modules]\n":            `box.private "../node_modules" must be a folder inside the checkout`,
		"box:\n  private: [a/../../b]\n":                  `box.private "a/../../b" must be a folder inside the checkout`,
		"box:\n  private: [.]\n":                          `box.private "." must be a folder inside the checkout`,
		"box:\n  private: ['']\n":                         `box.private "" must be a folder inside the checkout`,
		"box:\n  private: [' node_modules']\n":            `box.private " node_modules" must be a folder inside the checkout`,
		"box:\n  private: ['a:b']\n":                      `box.private "a:b" must be a folder inside the checkout`,
		"box:\n  private: ['a\\b']\n":                     `must be a folder inside the checkout`,
		"box:\n  private: [.git]\n":                       `box.private ".git" is Git's folder or inside it`,
		"box:\n  private: [.GIT/hooks]\n":                 `box.private ".GIT/hooks" is Git's folder or inside it`,
		"box:\n  private: [vendor/lib/.git]\n":            `box.private "vendor/lib/.git" is Git's folder or inside it`,
		"box:\n  private: [.agent/tasks]\n":               `box.private ".agent/tasks" is in .agent`,
		"box:\n  private: [node_modules, Node_Modules]\n": `box.private lists "Node_Modules" twice`,
		"box:\n  private: [web, web/.next]\n":             `box.private lists "web/.next" inside "web"; list only "web"`,
		"box:\n  private: [web/.next, web]\n":             `box.private lists "web/.next" inside "web"; list only "web"`,
		"box:\n  private: node_modules\n":                 `should be a list`,
		tooMany:                                           `box.private lists more than 16 folders`,
	} {
		_, err := Load(writeProject(t, body))
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), File) {
			t.Errorf("%q: %v, want an error naming %s containing %q", body, err, File, want)
		}
	}
}

// TestParseNamesEachSubprojectOnce: a member written twice, or under two spellings, is one queue.
// Members that nest are different ones.
func TestParseNamesEachSubprojectOnce(t *testing.T) {
	p, err := Parse([]byte("subprojects: [web, api, ./api, api/, api/v2, web]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"web", "api", "api/v2"}; !slices.Equal(p.Subprojects, want) {
		t.Errorf("subprojects = %v, want %v", p.Subprojects, want)
	}
}
