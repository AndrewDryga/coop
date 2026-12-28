package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/ui"
)

var (
	captureRememberedFilesystemSnapshot = snapshotScope{}.remembered
	captureFilesystemSnapshot           = snapshotScope{}.capture
)

func TestFilesystemSnapshotPreservesDeciderAndClosesExistingAliases(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(".coopignore", ".env.example\n")
	if err := os.Link(filepath.Join(repo, "secrets/api-token"), filepath.Join(repo, "public-alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(repo, ".coopignore"), filepath.Join(repo, "policy-alias")); err != nil {
		t.Fatal(err)
	}
	s, err := captureFilesystemSnapshot(repo, fsfilter.Profile{Fold: true, Normalize: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	flags := map[string]uint32{}
	for _, e := range s.policy.Entries {
		flags[e.Path] = e.Flags
	}
	for _, name := range []string{".env", ".env.example", "secrets", "secrets/api-token", "public-alias", "deploy.pem"} {
		if flags[name]&fsfilter.Secret == 0 {
			t.Errorf("lost secret %s", name)
		}
	}
	for _, name := range []string{".coopignore", "policy-alias"} {
		if flags[name] != fsfilter.ReadOnly {
			t.Errorf("policy alias %s = %d", name, flags[name])
		}
	}
	if flags["src/app.js"] != 0 {
		t.Error("public path src/app.js protected")
	}
	if flags[".git/config"] != fsfilter.ReadOnly {
		t.Errorf(".git/config = %d, want read-only and readable", flags[".git/config"])
	}
	if _, err := captureFilesystemSnapshot(repo, s.policy.Profile, []string{"policy-alias"}, nil); err == nil {
		t.Fatal("policy alias granted")
	}
	if _, err := captureFilesystemSnapshot(repo, s.policy.Profile, []string{"secrets"}, nil); err == nil {
		t.Fatal("directory granted")
	}
	if _, err := captureFilesystemSnapshot(repo, s.policy.Profile, []string{"secrets/api-token"}, nil); err != nil {
		t.Fatal(err)
	}
	write("src/app.js", "ordinary public edit")
	write(".env", "ordinary host in-place secret edit")
	if err := s.revalidate(); err != nil {
		t.Fatal(err)
	}
	write("new.pem", "new secret")
	if err := s.revalidate(); err == nil {
		t.Fatal("new secret did not require admission")
	}
}

// Host Git runs what the project's Git folder names, so the box reads that metadata and never changes
// it: the paths that exist are read-only or frozen, and the ones that do not exist yet are reserved,
// so the box cannot create them. A repository nested elsewhere in the project is the box's own work.
func TestFilesystemSnapshotProtectsGitMetadata(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	for _, dir := range []string{
		".git/hooks/nested", ".git/objects/info", ".git/refs/heads",
		// A submodule's Git folder, one grouped under a folder, and a linked worktree's.
		".git/modules/lib/hooks", ".git/modules/lib/objects", ".git/modules/lib/refs/remotes/origin", ".git/modules/lib/logs/refs",
		".git/modules/group/inner/objects", ".git/modules/group/inner/refs",
		".git/worktrees/side",
		"nested/.git/hooks",
	} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{
		".git/HEAD", ".git/hooks/pre-commit", ".git/hooks/nested/tool",
		".git/modules/lib/HEAD", ".git/modules/lib/config", ".git/modules/lib/logs/HEAD",
		// A remote branch named like Git metadata is an ordinary ref.
		".git/modules/lib/refs/remotes/origin/HEAD", ".git/modules/lib/refs/remotes/origin/config",
		".git/worktrees/side/commondir", ".git/worktrees/side/HEAD",
		"nested/.git/config",
	} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte("x\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A hook that already has a second name in the project is labelled through that name too.
	if err := os.Link(filepath.Join(repo, ".git/hooks/pre-commit"), filepath.Join(repo, "src/hook-alias")); err != nil {
		t.Fatal(err)
	}
	s, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]uint32{}
	for _, e := range s.policy.Entries {
		got[e.Path] = e.Flags
	}
	reserved := map[string]uint32{}
	for _, e := range s.policy.Reserved {
		if _, exists := s.objects[e.Path]; exists {
			t.Errorf("reserved path %s exists", e.Path)
		}
		reserved[e.Path] = e.Flags
	}
	for name, want := range map[string]uint32{
		".git/config": fsfilter.ReadOnly, ".git/hooks": fsfilter.Frozen,
		".git/hooks/pre-commit": fsfilter.Frozen, ".git/hooks/nested": fsfilter.Frozen, ".git/hooks/nested/tool": fsfilter.Frozen,
		"src/hook-alias":          fsfilter.Frozen,
		".git/modules/lib/config": fsfilter.ReadOnly, ".git/modules/lib/hooks": fsfilter.Frozen,
		".git/modules/lib/objects": fsfilter.ReadOnly, ".git/modules/lib/refs": fsfilter.ReadOnly,
		".git/modules/group/inner/objects": fsfilter.ReadOnly,
		".git/worktrees/side/commondir":    fsfilter.ReadOnly,
		// Ordinary Git state, and a repository the box may have made itself.
		".git/HEAD": 0, ".git/objects": fsfilter.Folder, ".git/refs": 0, ".git/objects/info": fsfilter.Folder, ".git/modules/group": fsfilter.Folder,
		".git/modules/lib/HEAD": 0, ".git/modules/lib/logs": 0, ".git/modules/lib/refs/remotes/origin": 0,
		".git/modules/lib/refs/remotes/origin/config": 0, "nested/.git/config": 0, "nested/.git/hooks": 0,
	} {
		if got[name] != want {
			t.Errorf("%s = %d, want %d", name, got[name], want)
		}
	}
	for name, want := range map[string]uint32{
		".git/commondir": fsfilter.ReadOnly, ".git/config.worktree": fsfilter.ReadOnly,
		".git/info": fsfilter.Frozen, ".git/remotes": fsfilter.Frozen, ".git/branches": fsfilter.Frozen,
		".git/modules/lib/commondir": fsfilter.ReadOnly, ".git/modules/lib/info": fsfilter.Frozen,
		".git/modules/group/inner/config": fsfilter.ReadOnly, ".git/modules/group/inner/hooks": fsfilter.Frozen,
		".git/worktrees/side/config.worktree": fsfilter.ReadOnly,
		// A worktree shares the main folder's hooks; a folder that only looks like a Git folder has none.
		".git/worktrees/side/hooks": 0, ".git/modules/group/config": 0, ".git/modules/lib/logs/config": 0,
		".git/modules/lib/refs/remotes/origin/commondir": 0, "nested/.git/commondir": 0,
	} {
		if reserved[name] != want {
			t.Errorf("reserved %s = %d, want %d", name, reserved[name], want)
		}
	}
	if err := s.revalidate(); err != nil {
		t.Fatal(err)
	}
	// Host Git replaces config when it saves a setting and adds a folder per worktree. Neither is a
	// reason to restart a kept service, so neither changes the digest. A new submodule is rare and
	// its Git folder holds settings and hooks of its own, so it does, like a new secret.
	digest := func() string {
		t.Helper()
		next, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		sum, err := next.digest()
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	before := digest()
	if err := os.WriteFile(filepath.Join(repo, ".git/config.next"), []byte("[core]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(repo, ".git/config.next"), filepath.Join(repo, ".git/config")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".git/worktrees/other"), 0700); err != nil {
		t.Fatal(err)
	}
	if digest() != before {
		t.Error("host Git use changed the service protection digest")
	}
	// The running admission is another matter: a Git folder or a reserved path that appears before
	// the box starts needs a new admission, like a new secret.
	if err := s.revalidate(); err == nil {
		t.Fatal("a new worktree folder did not require admission")
	}
	if err := os.WriteFile(filepath.Join(repo, "late.pem"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	secret := digest()
	if secret == before {
		t.Error("a new secret kept the service protection digest")
	}
	for _, dir := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(repo, ".git/modules/extra", dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"HEAD", "config"} {
		if err := os.WriteFile(filepath.Join(repo, ".git/modules/extra", name), []byte("x\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if digest() == secret {
		t.Error("a new submodule's Git folder, with settings of its own, kept the service protection digest")
	}
}

// A project that is a linked worktree or a submodule names its Git folder in a .git file. The box
// could point that file at a folder of its own, so it is read-only.
func TestFilesystemSnapshotProtectsGitFile(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: /elsewhere\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Nothing is reserved behind the file: the Git folder is elsewhere. (Claude Code's paths are
	// reserved in any project, see TestFilesystemSnapshotReservesAbsentClaudePaths.)
	for _, e := range s.policy.Reserved {
		if strings.HasPrefix(e.Path, ".git") {
			t.Errorf("reserved %v", e)
		}
	}
	for _, e := range s.policy.Entries {
		if e.Path == ".git" && e.Flags == fsfilter.ReadOnly {
			return
		}
	}
	t.Fatal(".git file is not read-only")
}

func TestFilesystemSnapshotInventoriesPrunedDirectoriesWithoutReadingTheirPolicies(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	for _, dir := range []string{"secrets", ".git"} {
		// A directory at the policy filename is unreadable as policy content.
		// The mount walk prunes these subtrees before policy discovery.
		if err := os.Mkdir(filepath.Join(repo, dir, ".coopignore"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, dir, "private.pem"), []byte("inert"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(repo, "secrets/private.pem"), filepath.Join(repo, "public-name")); err != nil {
		t.Fatal(err)
	}
	snapshot, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	flags := map[string]uint32{}
	for _, e := range snapshot.policy.Entries {
		flags[e.Path] = e.Flags
	}
	if flags["public-name"]&fsfilter.Secret == 0 || flags["secrets/private.pem"]&fsfilter.Secret == 0 || flags[".git/private.pem"] != 0 {
		t.Fatal(flags)
	}
	if _, ok := snapshot.objects[".git/private.pem"]; !ok {
		t.Fatal("git identity inventory skipped")
	}
	if err := os.Mkdir(filepath.Join(repo, "src/.coopignore"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil); err == nil {
		t.Fatal("unreadable public policy accepted")
	}
}

// The host follows a link when it saves a file under the link's name. A hidden link made before the
// launch must lead to what the launch hides, or to a name the filter lets a box link to; any other
// such link stops the launch, so the host's later save cannot land in a file the box reads. eBPF and
// mount protection judge the links alike.
func TestFilesystemSnapshotRefusesAHiddenLinkToAReadableFile(t *testing.T) {
	bpf := func(profile fsfilter.Profile) func(string) error {
		return func(repo string) error {
			_, err := captureFilesystemSnapshot(repo, profile, nil, nil)
			return err
		}
	}
	t.Run("bpf", func(t *testing.T) {
		testHiddenLinksAtLaunch(t, bpf(fsfilter.Profile{}), bpf(fsfilter.Profile{Fold: true, Normalize: true}))
	})
	t.Run("mounts", func(t *testing.T) {
		// Mount protection cannot cover a non-ASCII name at all, so it has no folded links to judge.
		// On a Mac disk the fixture's longer names are refused next, after the links passed.
		testHiddenLinksAtLaunch(t, func(repo string) error {
			_, _, err := launchMounts(&config.Config{}, repo, "/workspace")
			if uncovered := (*UncoveredSpellings)(nil); errors.As(err, &uncovered) {
				return nil
			}
			return err
		}, nil)
	})
}

func testHiddenLinksAtLaunch(t *testing.T, launch, folded func(repo string) error) {
	link := func(t *testing.T, repo, name, target string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(repo, name)); err != nil {
			t.Fatal(err)
		}
	}
	setup := func(t *testing.T) string {
		pinHome(t)
		repo := fixture(t) // .env, config/prod.tfvars, secrets/api-token and .ssh/id_rsa are hidden
		for _, name := range []string{"notes.txt", "docs/notes.txt", "packages/secrets/index.js"} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, name), []byte("public"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(repo, ".coopignore"), []byte("private.txt\ncustom-link\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "private.txt"), []byte("private"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(repo, ".env"), filepath.Join(repo, "notes-hardlink")); err != nil {
			t.Fatal(err)
		}
		link(t, repo, "configlink", "config")
		link(t, repo, ".aws", "../.aws") // a hidden folder name linked above the project, as the filter allows
		return repo
	}
	allowed := map[string]string{
		".env.local":           ".env.production", // a missing name on the list, in the link's folder
		".env.test":            "./.env.staging",
		"certs/server.key":     "../SERVER.PEM",
		"apps/web/.env":        "../../.env",          // an existing hidden file
		".env.parent":          "../.env",             // above the project, where no box reads
		"deploy.key":           "config/prod.tfvars",  // a hidden file through real folders
		".ssh/config.pem":      "id_rsa",              // in a hidden folder
		"secrets/current":      "next-token",          // a missing name in a hidden folder
		"secrets/alias":        "../.ssh/id_rsa",      // a hidden file from a hidden folder
		"node_modules/secrets": "../packages/secrets", // a workspace package hidden by its name
		"notes-link":           "notes.txt",           // a public link is not checked
		"stripe.key":           "private.txt",         // a file .coopignore hides
		"hard.key":             "notes-hardlink",      // a public name of a hidden file
		".git/.env":            "../notes.txt",        // Git's folder holds no hidden names
	}
	repo := setup(t)
	for name, target := range allowed {
		link(t, repo, name, target)
	}
	if err := launch(repo); err != nil {
		t.Fatalf("links that lead to hidden names were refused: %v", err)
	}
	for name, target := range map[string]string{
		".env.dev":       "notes.txt",
		"late.pem":       ".env.example",           // a template the box reads
		"id_rsa_work":    "docs/notes.txt",         // a public file through a folder
		"late.key":       "docs/missing.pem",       // a missing name in a public folder, which the box can swap for a link
		"late.p12":       "/elsewhere/x.pem",       // an absolute target
		"late.jks":       "../outside/x.pem",       // through a folder above the project
		"late.keystore":  "../config/prod.tfvars",  // the same names above the project are not these
		"late.pfx":       "\u0130d_rsa",            // a non-ASCII name the filter cannot fold
		"late.ppk":       "configlink/prod.tfvars", // through a link, which the host follows elsewhere
		"late.kdbx":      ".aws/missing.pem",       // through a hidden link, which leads above the project
		"secrets/escape": "../notes.txt",           // from a hidden folder to a public file
		"token.pem":      "keys.pem/",
		"late.ovpn":      "..",
		"custom-link":    "notes.txt",    // a link .coopignore hides
		"late.pkcs12":    "docs/../.env", // through a public folder the box can swap for a link
	} {
		t.Run(name, func(t *testing.T) {
			repo := setup(t)
			link(t, repo, name, target)
			err := launch(repo)
			var refusal *ui.UsageError
			if !errors.As(err, &refusal) || !strings.Contains(refusal.Cause, name+" is a link to ") {
				t.Fatalf("a hidden link %s -> %s was accepted: %v", name, target, err)
			}
		})
	}
	// APFS opens x.tfvarſ for x.tfvars and .htpaßwd for .htpasswd, so the host's save of the listed
	// name follows these links. A lowercase match misses them; the volume's folding does not.
	if folded == nil {
		return
	}
	for name, target := range map[string]string{"x.tfvarſ": "notes.txt", ".htpaßwd": "notes.txt", "ſervice_account.json": "README.md"} {
		t.Run(name, func(t *testing.T) {
			repo := setup(t)
			link(t, repo, name, target)
			err := folded(repo)
			var refusal *ui.UsageError
			if !errors.As(err, &refusal) || !strings.Contains(refusal.Cause, name+" is a link to ") {
				t.Fatalf("a link %s -> %s, hidden once folded, was accepted: %v", name, target, err)
			}
		})
	}
	repo = setup(t)
	link(t, repo, "x.tfvarſ", ".env.production")
	if err := folded(repo); err != nil {
		t.Fatalf("a folded name linked to a listed name was refused: %v", err)
	}
}

// The final check before the box starts walks the names again: a link made meanwhile under a name
// the volume folds onto the list stops the launch, as it would at capture.
func TestFilesystemFinalInventoryRefusesAFoldedSecretLink(t *testing.T) {
	pinHome(t)
	repo := t.TempDir()
	for name, body := range map[string]string{".env": "inert", "notes.txt": "public"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := captureRememberedFilesystemSnapshot(t.Context(), repo, fsfilter.Profile{Fold: true, Normalize: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.revalidate(); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("notes.txt", filepath.Join(repo, "x.tfvarſ")); err != nil {
		t.Fatal(err)
	}
	if err := s.revalidate(); err == nil {
		t.Fatal("a folded secret link made before the box started was accepted")
	}
}

// The refusal names every link up to its bound, then counts the rest, and shows a control character
// in a name as its code.
func TestFilesystemSnapshotListsTheRefusedLinks(t *testing.T) {
	pinHome(t)
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("public"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := range maxExposedLinks + 2 {
		if err := os.Symlink("notes.txt", filepath.Join(repo, fmt.Sprintf(".env.%02d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("notes.txt", filepath.Join(repo, ".env.\x1b[2J")); err != nil {
		t.Fatal(err)
	}
	_, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
	var refusal *ui.UsageError
	if !errors.As(err, &refusal) {
		t.Fatalf("hidden links to a public file were accepted: %v", err)
	}
	lines := strings.Split(refusal.Cause, "\n")
	if len(lines) != maxExposedLinks+2 || !slices.Contains(lines, ".env.00 is a link to notes.txt.") || lines[maxExposedLinks] != "And 3 more." ||
		lines[maxExposedLinks+1] != `A file the host saves as .env.\u001B[2J would be written to notes.txt.` {
		t.Fatalf("refusal = %q", refusal.Cause)
	}
	if strings.Contains(refusal.Cause, "\x1b") || !strings.Contains(refusal.Cause, `.env.\u001B[2J is a link to notes.txt.`) {
		t.Fatalf("a control character reached the refusal: %q", refusal.Cause)
	}
}

// secretLinkTarget mirrors secret_target in filter.c, which TestFilesystemLateSecretLinksRuntime checks live.
// The live test reads the same table, so a case added for one is checked by the other.
func TestSecretLinkTargetMatchesTheFilter(t *testing.T) {
	cases := linkRuleCases(t)
	for _, known := range []string{".env", "late.key", "late.p12", "late.ovpn", ".env.local", "certs/server.key"} {
		if !slices.ContainsFunc(cases, func(c linkRuleCase) bool { return c.Link == known }) {
			t.Errorf("testdata/link_rule_cases.json lost its %s case", known)
		}
	}
	for _, c := range cases {
		if got := secretLinkTarget(c.Target); got != c.Allowed {
			t.Errorf("secretLinkTarget(%q) for %s = %t, want %t (%s)", c.Target, c.Link, got, c.Allowed, c.Why)
		}
	}
	// A host write through these would land outside the live test's folder, or a box cannot make one
	// at all (an empty target), so only this copy checks them.
	for target, want := range map[string]bool{
		"../../.env": true, "./../id_rsa": true, "": false,
		strings.Repeat("../", 83) + "a.pem": true, strings.Repeat("../", 83) + "ab.pem": false,
	} {
		if got := secretLinkTarget(target); got != want {
			t.Errorf("secretLinkTarget(%q) = %t, want %t", target, got, want)
		}
	}
}

type linkRuleCase struct {
	Link    string `json:"link"`
	Target  string `json:"target"`
	Allowed bool   `json:"allowed"`
	Why     string `json:"why"`
}

func linkRuleCases(t *testing.T) []linkRuleCase {
	t.Helper()
	data, err := os.ReadFile("testdata/link_rule_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []linkRuleCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

func TestFilesystemMovedAliasDoesNotSuppressGoverningPolicyError(t *testing.T) {
	pinHome(t)
	repo := t.TempDir()
	secret := filepath.Join(repo, "key.pem")
	if err := os.WriteFile(secret, []byte("inert"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := captureRememberedFilesystemSnapshot(t.Context(), repo, fsfilter.Profile{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "public"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(secret, filepath.Join(repo, "public", "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "public", ".coopignore"), []byte(strings.Repeat("# oversized policy\n", 70000)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := computeMounts(repo, "/workspace", false); err == nil {
		t.Fatal("fixture did not produce a mount-policy error")
	}
	if _, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil); err == nil {
		t.Fatal("remembered alias suppressed policy error")
	}
}

func TestFilesystemSnapshotRejectsAtomicReplacementAndRetainsOldAliases(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	alias := filepath.Join(repo, "a-alias")
	if err := os.Mkdir(filepath.Join(repo, "z"), 0700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(repo, "z", "credential.pem")
	if err := os.WriteFile(secret, []byte("inert secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, alias); err != nil {
		t.Fatal(err)
	}
	s, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	temporary := filepath.Join(repo, "temporary")
	if err := os.WriteFile(temporary, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(temporary, secret); err != nil {
		t.Fatal(err)
	}
	if err := s.revalidate(); err == nil {
		t.Fatal("changed protected identity accepted during admission")
	}
	if err := s.remember(); err != nil {
		t.Fatal(err)
	}
	next, err := captureFilesystemSnapshot(repo, s.policy.Profile, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range next.policy.Entries {
		if e.Path == "a-alias" && e.Flags&fsfilter.Secret != 0 {
			return
		}
	}
	t.Fatal("retry forgot the old protected alias")
}

func TestFilesystemConcurrentAdmissionsKeepCapturedAliasIdentity(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	secret := filepath.Join(repo, "deploy.pem")
	if err := os.Link(secret, filepath.Join(repo, "a-alias")); err != nil {
		t.Fatal(err)
	}
	captured := make(chan struct{})
	release := make(chan struct{})
	first := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go func() {
		first <- withHiddenFilesLock(ctx, repo, func() error {
			snapshot, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
			close(captured)
			if err != nil {
				return err
			}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			return snapshot.remember()
		})
	}()
	select {
	case <-captured:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	next := filepath.Join(repo, "replacement")
	if err := os.WriteFile(next, []byte("inert new secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, secret); err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() {
		_, err := captureRememberedFilesystemSnapshot(ctx, repo, fsfilter.Profile{}, nil)
		second <- err
	}()
	close(release)
	for _, done := range []chan error{first, second} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	hidden, err := NewShadowDecider(repo)("a-alias")
	if err != nil || !hidden {
		t.Fatalf("concurrent launch forgot existing secret alias: %t %v", hidden, err)
	}
}

func TestFilesystemAliasesSurviveMountBackendPersistence(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	secret := filepath.Join(repo, "secrets", "api-token")
	alias := filepath.Join(repo, ".git", "alias")
	if err := os.Link(secret, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := captureRememberedFilesystemSnapshot(t.Context(), repo, fsfilter.Profile{}, nil); err != nil {
		t.Fatal(err)
	}
	mounts, err := computeMounts(repo, "/workspace", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := RememberHiddenFiles(repo, "/workspace", mounts); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(repo, "replacement")
	if err := os.WriteFile(next, []byte("new inert secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, secret); err != nil {
		t.Fatal(err)
	}
	snapshot, err := captureRememberedFilesystemSnapshot(t.Context(), repo, fsfilter.Profile{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range snapshot.policy.Entries {
		if entry.Path == ".git/alias" && entry.Flags&fsfilter.Secret != 0 {
			return
		}
	}
	t.Fatal("mount backend discarded the hidden descendant's existing alias")
}

func TestFilesystemRuleRemovalRespectsSurvivingAliases(t *testing.T) {
	for _, alias := range []bool{false, true} {
		name := "without alias"
		if alias {
			name = "with remembered alias"
		}
		t.Run(name, func(t *testing.T) {
			pinHome(t)
			repo := t.TempDir()
			policy := filepath.Join(repo, ".coopignore")
			if err := os.WriteFile(policy, []byte("private-data\n"), 0600); err != nil {
				t.Fatal(err)
			}
			original := filepath.Join(repo, "private-data")
			if err := os.WriteFile(original, []byte("inert fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			if alias {
				if err := os.Link(original, filepath.Join(repo, "other-name")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := captureRememberedFilesystemSnapshot(t.Context(), repo, fsfilter.Profile{}, nil); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(policy, nil, 0600); err != nil {
				t.Fatal(err)
			}
			snapshot, err := captureRememberedFilesystemSnapshot(t.Context(), repo, fsfilter.Profile{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			hidden := map[string]bool{}
			for _, entry := range snapshot.policy.Entries {
				hidden[entry.Path] = entry.Flags&fsfilter.Secret != 0
			}
			if hidden["private-data"] != alias || hidden["other-name"] != alias {
				t.Fatalf("unexpected declassification: %v", hidden)
			}
			if got := len(loadHiddenFiles(repo)); got != 0 && !alias || got != 1 && alias {
				t.Fatalf("remembered %d identities after rule removal", got)
			}
		})
	}
}

func TestFilesystemFinalInventoryPreservesReclassificationChecks(t *testing.T) {
	for _, mutation := range []string{"public replacement", "new secret", "secret replacement", "grant replacement", "ancestor replacement", "new hidden descendant", "new policy", "unreadable policy", "new remembered identity", "unhidden policy error", "new secret alias", "new policy alias"} {
		t.Run(mutation, func(t *testing.T) {
			pinHome(t)
			repo := t.TempDir()
			write := func(name, value string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(repo, name), []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, dir := range []string{"nested", "secrets", "hidden"} {
				if err := os.Mkdir(filepath.Join(repo, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			write("nested/.env", "inert")
			write(".env.granted", "grant")
			write("public", "public")
			write(".coopignore", "hidden\n")
			if err := os.Mkdir(filepath.Join(repo, "hidden/.coopignore"), 0700); err != nil {
				t.Fatal(err)
			}
			s, err := captureRememberedFilesystemSnapshot(t.Context(), repo, fsfilter.Profile{}, []string{".env.granted"})
			if err != nil {
				t.Fatal(err)
			}
			replace := func(name string) {
				t.Helper()
				write("replacement", "replacement")
				if err := os.Rename(filepath.Join(repo, "replacement"), filepath.Join(repo, name)); err != nil {
					t.Fatal(err)
				}
			}
			wantOK := false
			switch mutation {
			case "public replacement":
				replace("public")
				wantOK = true
			case "new secret":
				write("new.pem", "inert")
			case "secret replacement":
				replace("nested/.env")
			case "grant replacement":
				replace(".env.granted")
			case "ancestor replacement":
				if err := os.Rename(filepath.Join(repo, "nested"), filepath.Join(repo, "old")); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(filepath.Join(repo, "nested"), 0700); err != nil {
					t.Fatal(err)
				}
				write("nested/.env", "inert")
			case "new hidden descendant":
				write("secrets/new", "inert")
			case "new policy":
				write("nested/.coopignore", "public\n")
			case "unreadable policy":
				if err := os.Mkdir(filepath.Join(repo, "nested/.coopignore"), 0700); err != nil {
					t.Fatal(err)
				}
			case "unhidden policy error":
				write(".coopignore", "")
			case "new remembered identity":
				write(".coopignore", "hidden\npublic\n")
				if _, err := captureRememberedFilesystemSnapshot(t.Context(), repo, fsfilter.Profile{}, nil); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(repo, "public"), filepath.Join(repo, "ordinary")); err != nil {
					t.Fatal(err)
				}
				write(".coopignore", "hidden\n")
			case "new secret alias", "new policy alias":
				source := "nested/.env"
				if mutation == "new policy alias" {
					source = ".coopignore"
				}
				if err := os.Link(filepath.Join(repo, source), filepath.Join(repo, "alias")); err != nil {
					t.Fatal(err)
				}
				wantOK = filesystemProfileCandidate(repo)
			}
			if err := s.revalidate(); (err == nil) != wantOK {
				t.Fatalf("validation = %v, want allowed %t", err, wantOK)
			}
		})
	}
}

// Covers go on hidden regular files, at the bind that holds them. A hidden directory stays denied with
// all it holds, a symlink and a public file get nothing, and the cap leaves the rest to eBPF.
func TestWithHiddenFileCovers(t *testing.T) {
	regular := filesystemObject{mode: 0}
	snapshot := &filesystemSnapshot{root: "/host/repo", objects: map[string]filesystemObject{
		".env": regular, "public.txt": regular, "secrets": {mode: fs.ModeDir}, "secrets/a": regular,
		"link.pem": {mode: fs.ModeSymlink}, "sub/k.pem": regular,
	}, policy: fsfilter.Policy{Entries: []fsfilter.Entry{
		{Path: ".env", Flags: fsfilter.Secret}, {Path: "link.pem", Flags: fsfilter.Secret},
		{Path: "public.txt"}, {Path: "secrets", Flags: fsfilter.Secret}, {Path: "secrets/a", Flags: fsfilter.Secret},
		{Path: "sub/k.pem", Flags: fsfilter.Secret}, {Path: "unknown", Flags: fsfilter.Secret},
	}}}
	repo := Mount{Kind: Bind, Source: "/host/repo", Target: "/work"}
	got := (&filesystemAdmission{snapshots: []*filesystemSnapshot{snapshot}}).withHiddenFileCovers([]Mount{repo})
	var targets []string
	for _, m := range got[1:] {
		if m.Kind != Decoy || !m.RO {
			t.Errorf("cover %+v is not a read-only decoy", m)
		}
		targets = append(targets, m.Target)
	}
	if want := []string{"/work/.env", "/work/sub/k.pem"}; !slices.Equal(targets, want) {
		t.Errorf("covers = %q, want %q", targets, want)
	}
	colon := &filesystemSnapshot{root: "/host/repo", objects: map[string]filesystemObject{"localhost:8443.pem": regular},
		policy: fsfilter.Policy{Entries: []fsfilter.Entry{{Path: "localhost:8443.pem", Flags: fsfilter.Secret}}}}
	if got := (&filesystemAdmission{snapshots: []*filesystemSnapshot{colon}}).withHiddenFileCovers([]Mount{repo}); len(got) != 1 {
		t.Errorf("a name -v cannot carry got a cover: %+v", got)
	}
	if got := (&filesystemAdmission{snapshots: []*filesystemSnapshot{snapshot}}).withHiddenFileCovers(nil); len(got) != 0 {
		t.Errorf("a root with no bind got covers: %+v", got)
	}

	many := &filesystemSnapshot{root: "/host/repo", objects: map[string]filesystemObject{}}
	for i := range maxHiddenFileCovers + 5 {
		name := fmt.Sprintf("s%d.pem", i)
		many.objects[name] = regular
		many.policy.Entries = append(many.policy.Entries, fsfilter.Entry{Path: name, Flags: fsfilter.Secret})
	}
	capped := (&filesystemAdmission{snapshots: []*filesystemSnapshot{many}}).withHiddenFileCovers([]Mount{repo})
	if len(capped) != maxHiddenFileCovers+1 {
		t.Errorf("%d mounts past the cap", len(capped))
	}
}

// In a repository only an ignored file gets a cover: git add -A would commit a tracked or new one as
// empty. eBPF keeps denying those.
func TestHiddenFileCoversOnlyWhatGitIgnores(t *testing.T) {
	repo, git := gitrepo.New(t)
	for name, body := range map[string]string{".gitignore": "ignored.env\n", ".env": "x\n", "new.pem": "x\n", "ignored.env": "x\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".env", ".gitignore")
	git("commit", "-qm", "tracked secret")
	objects := map[string]filesystemObject{".env": {}, "new.pem": {}, "ignored.env": {}}
	entries := []fsfilter.Entry{{Path: ".env", Flags: fsfilter.Secret}, {Path: "ignored.env", Flags: fsfilter.Secret}, {Path: "new.pem", Flags: fsfilter.Secret}}
	snapshot := &filesystemSnapshot{root: repo, objects: objects, policy: fsfilter.Policy{Entries: entries}}
	got := (&filesystemAdmission{snapshots: []*filesystemSnapshot{snapshot}}).withHiddenFileCovers([]Mount{{Kind: Bind, Source: repo, Target: "/work"}})
	if len(got) != 2 || got[1].Target != "/work/ignored.env" {
		t.Errorf("mounts = %+v, want a cover only on the ignored file", got)
	}
}

func TestFilesystemGitObjectLists(t *testing.T) {
	pinHome(t)
	repo := fixture(t)
	mk := func(folder string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(repo, folder), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, parent := range []string{".git", ".git/modules/group/inner", ".git/worktrees/side/modules/sub"} {
		mk(parent + "/objects")
		mk(parent + "/refs")
	}
	const info = ".git/objects/info/"
	mk(info)
	putHostFile(t, repo, "local/pool-list", "", 0644)
	if err := os.Symlink("../../../local/pool-list", filepath.Join(repo, info+"alternates")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(repo, "local/pool-list"), filepath.Join(repo, "local/other-name")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, info+"packs", "", 0644)
	putHostFile(t, repo, "tmp/repo/"+info+"alternates", "", 0644)
	s, flags, missing := snapshotFlags(t, repo, fsfilter.Profile{})
	for _, name := range []string{info + "alternates", "local/pool-list", "local/other-name"} {
		if flags[name] != fsfilter.ReadOnly || slices.Contains(s.claudePaths, name) {
			t.Errorf("private %s = %d", name, flags[name])
		}
	}
	for _, name := range []string{info + "packs", "tmp/repo/" + info + "alternates"} {
		if flags[name] != 0 || missing[name] != 0 {
			t.Errorf("ordinary %s is protected", name)
		}
	}
	for _, name := range []string{info + "http-alternates", ".git/modules/group/inner/objects/info/alternates", ".git/worktrees/side/modules/sub/objects/info/alternates"} {
		if missing[name] != fsfilter.ReadOnly {
			t.Errorf("reservation %s = %d", name, missing[name])
		}
	}
	if missing[".git/modules/group/inner/objects/info"] != fsfilter.Folder {
		t.Error("Git must be able to create a missing info folder")
	}
	before, err := s.digest()
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, ".git/modules/group/inner/objects/info/alternates", "", 0644)
	if s.revalidate() == nil {
		t.Fatal("accepted a changed inventory during launch")
	}
	next, _, _ := snapshotFlags(t, repo, fsfilter.Profile{})
	if after, err := next.digest(); err != nil || before != after {
		t.Errorf("host created a reserved file: %s vs %s, %v", before, after, err)
	}
	mk(".git/worktrees/side/modules/next/objects")
	mk(".git/worktrees/side/modules/next/refs")
	added, _, _ := snapshotFlags(t, repo, fsfilter.Profile{})
	if after, err := added.digest(); err != nil || before == after {
		t.Errorf("new worktree module needs its own service rules: %v", err)
	}
	// Subsequent readmission sees the host's replacement, even when
	// its in-project destination doesn't exist yet.
	mapping := filepath.Join(repo, info+"alternates")
	if err := os.Remove(mapping); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../data/new/pools", mapping); err != nil {
		t.Fatal(err)
	}
	linked, _, missing := snapshotFlags(t, repo, fsfilter.Profile{})
	if missing["data/new/pools"] != fsfilter.ReadOnly || missing["data/new"] != fsfilter.Folder {
		t.Fatal("missing linked target")
	}
	if digest, err := linked.digest(); err != nil || digest == before {
		t.Errorf("changed mapping destination: %v", err)
	}
}

func TestFilesystemSnapshotKeepsOutsideWorktreesPrivate(t *testing.T) {
	pinHome(t)
	repo, git := gitSettingsProject(t)
	capture := func() (string, map[string]uint32) {
		t.Helper()
		s, entries, _ := snapshotFlags(t, repo, fsfilter.Profile{})
		sum, err := s.digest()
		if err != nil {
			t.Fatal(err)
		}
		return sum, entries
	}
	git("worktree", "add", "-q", "--detach", filepath.Join(repo, "inside"))
	before, entries := capture()
	if entries[".git/worktrees/inside/HEAD"] != 0 {
		t.Fatal("cannot commit in a local worktree")
	}
	side := filepath.Join(t.TempDir(), "side")
	git("worktree", "add", "-q", "--detach", side)
	const admin = ".git/worktrees/side"
	after, entries := capture()
	if before == after {
		t.Error("a kept service would miss the outside worktree")
	}
	for _, name := range []string{admin + "/gitdir", admin + "/HEAD", admin + "/index"} {
		if entries[name]&fsfilter.Frozen == 0 {
			t.Errorf("outside worktree metadata %s = %d", name, entries[name])
		}
	}
	putHostFile(t, repo, admin+"/sequencer/todo", "first\n", 0600)
	if sum, got := capture(); sum != after || got[admin+"/sequencer/todo"]&fsfilter.Frozen == 0 {
		t.Error("host operation must remain private without restarting the service")
	}
	if err := os.Link(filepath.Join(repo, admin, "sequencer/todo"), filepath.Join(repo, "alias")); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(filepath.Join(repo, admin), filepath.Join(side, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, admin+"/gitdir", relative+"\n", 0600)
	if _, got := capture(); got["alias"]&fsfilter.Frozen == 0 {
		t.Error("relative backlink or existing hard link lost protection")
	}
	putHostFile(t, repo, admin+"/gitdir", "../../../inside/.git\n", 0600)
	putHostFile(t, repo, ".git/worktrees/inside/gitdir", "../../../inside/.git\n", 0600)
	putHostFile(t, repo, "inside/.git", "gitdir: ../.git/worktrees/inside\n", 0600)
	_, got := capture()
	if got[admin+"/HEAD"]&fsfilter.Frozen == 0 || got[".git/worktrees/inside/HEAD"] != 0 {
		t.Error("relative pointers must agree on the same worktree")
	}
}
