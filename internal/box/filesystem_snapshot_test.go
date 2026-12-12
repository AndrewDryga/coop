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
	for _, name := range []string{"src/app.js", ".git/config"} {
		if flags[name] != 0 {
			t.Errorf("public path %s hidden", name)
		}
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
