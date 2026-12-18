package box

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
)

func writeRepoFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestImageStampsWithoutStateDoNotUseTheWorkingDirectory(t *testing.T) {
	workdir := t.TempDir()
	t.Chdir(workdir)
	repo := t.TempDir()
	writeRepoFile(t, filepath.Join(repo, ".tool-versions"), "golang 1.27.3\n")
	cfg := &config.Config{}
	const image = "test-image"
	StampImageInputs(cfg, repo, image)
	StampImageMeta(cfg, image, "test-version")
	if entries, err := os.ReadDir(workdir); err != nil || len(entries) != 0 {
		t.Errorf("stamps without a state root wrote into the working directory: %v (%v)", entries, err)
	}
	// Foreign files in cwd must not become this host's image history either.
	writeRepoFile(t, filepath.Join(workdir, "image-inputs", image), "foreign-inputs")
	writeRepoFile(t, filepath.Join(workdir, "image-meta", image), "coop foreign\ndef stale\n")
	writeRepoFile(t, filepath.Join(workdir, "image-meta", ManagedBaseRepository), "coop foreign\ndef stale\n")
	writeRepoFile(t, filepath.Join(workdir, ManagedBaseRepository), "coop foreign\ndef stale\n")
	if StaleImageInputs(cfg, repo, image) {
		t.Error("read input stamps from the working directory")
	}
	if _, skewed := BaseImageSkew(cfg, image); skewed {
		t.Error("read image metadata from the working directory")
	}
	if _, ok := ImageBuildAge(cfg, image); ok {
		t.Error("read image age from the working directory")
	}
	if _, ok := EarlierManagedBase(cfg); ok {
		t.Error("read managed-base history from the working directory")
	}
}

func TestInputsHash(t *testing.T) {
	repo := t.TempDir()
	if _, ok := inputsHash(repo); ok {
		t.Fatal("no .agent/Dockerfile: want ok=false (shared base)")
	}

	writeRepoFile(t, filepath.Join(repo, ".agent/Dockerfile"), "FROM x\n")
	h1, ok := inputsHash(repo)
	if !ok || h1 == "" {
		t.Fatalf("with .agent/Dockerfile: want ok=true and a hash, got ok=%v hash=%q", ok, h1)
	}
	if h2, _ := inputsHash(repo); h2 != h1 {
		t.Fatalf("hash not stable: %s != %s", h2, h1)
	}

	writeRepoFile(t, filepath.Join(repo, ".agent/Dockerfile"), "FROM y\n")
	h3, _ := inputsHash(repo)
	if h3 == h1 {
		t.Fatal("a .agent/Dockerfile change must change the hash")
	}

	writeRepoFile(t, filepath.Join(repo, ".tool-versions"), "golang 1.26.4\n")
	h4, _ := inputsHash(repo)
	if h4 == h3 {
		t.Fatal("adding .tool-versions must change the hash")
	}
	writeRepoFile(t, filepath.Join(repo, ".tool-versions"), "golang 1.27.0\n")
	if h5, _ := inputsHash(repo); h5 == h4 {
		t.Fatal("a .tool-versions change must change the hash")
	}
}

func TestStaleImageInputs(t *testing.T) {
	repo := t.TempDir()
	cfg := &config.Config{BoxHome: t.TempDir()}
	const img = "coop-test"

	if StaleImageInputs(cfg, repo, img) {
		t.Fatal("shared base (no .agent/Dockerfile) must never be reported stale")
	}

	writeRepoFile(t, filepath.Join(repo, ".agent/Dockerfile"), "FROM x\n")
	if StaleImageInputs(cfg, repo, img) {
		t.Fatal("an unstamped image must not be reported stale (no guessing)")
	}

	StampImageInputs(cfg, repo, img)
	if StaleImageInputs(cfg, repo, img) {
		t.Fatal("a freshly stamped image must not be stale")
	}

	writeRepoFile(t, filepath.Join(repo, ".tool-versions"), "golang 1.26.4\n")
	if !StaleImageInputs(cfg, repo, img) {
		t.Fatal("changed inputs must be reported stale")
	}

	StampImageInputs(cfg, repo, img)
	if StaleImageInputs(cfg, repo, img) {
		t.Fatal("re-stamping must clear staleness")
	}
}

// Only a run on the ordinary image hears these nudges, and plain `coop build` builds the filtered
// image in a project whose mode is filtered, so the warning would never go away (QA B-34, 2026-11-06).
func TestStaleNudgesNameTheOrdinaryImageBuild(t *testing.T) {
	repo := t.TempDir()
	cfg := &config.Config{BoxHome: t.TempDir()}
	const img = "coop-test"
	writeRepoFile(t, filepath.Join(repo, ".agent/Dockerfile"), "FROM x\n")
	StampImageInputs(cfg, repo, img)
	writeRepoFile(t, filepath.Join(repo, ".agent/Dockerfile"), "FROM y\n")
	writeRepoFile(t, imageMetaPath(cfg, img), "coop v2.0.0\ndef stale\n")
	nudges := StalenessNudges(cfg, repo, img)
	if len(nudges) != 2 {
		t.Fatalf("want the stale and skew nudges, got %q", nudges)
	}
	for _, nudge := range nudges {
		if !strings.Contains(nudge, "run 'coop build --egress open'") {
			t.Errorf("nudge does not name the ordinary image's build: %q", nudge)
		}
	}
}

func TestBaseImageSkew(t *testing.T) {
	cfg := &config.Config{BoxHome: t.TempDir()}
	const img = "coop-box"

	// No stamp (image built by an older co:op, or elsewhere) → never a skew guess.
	if by, skewed := BaseImageSkew(cfg, img); skewed {
		t.Fatalf("unstamped image must not report skew (builtBy=%q)", by)
	}

	// Stamped by THIS binary → same definition, no skew, builder version readable.
	StampImageMeta(cfg, img, "v2.9.0")
	by, skewed := BaseImageSkew(cfg, img)
	if skewed {
		t.Fatal("an image stamped by this binary must not be skewed")
	}
	if by != "v2.9.0" {
		t.Fatalf("builtBy = %q, want v2.9.0", by)
	}

	// A stamp from a binary with a different box definition → skew, naming the builder.
	writeRepoFile(t, imageMetaPath(cfg, img), "coop v2.0.0\ndef 0123abc\n")
	if by, skewed := BaseImageSkew(cfg, img); !skewed || by != "v2.0.0" {
		t.Fatalf("changed definition: want skew by v2.0.0, got skewed=%v by=%q", skewed, by)
	}

	// A corrupt stamp (no def line) is a guess → quiet.
	writeRepoFile(t, imageMetaPath(cfg, img), "garbage\n")
	if _, skewed := BaseImageSkew(cfg, img); skewed {
		t.Fatal("a corrupt stamp must not report skew")
	}
}

func TestImageBuildAgeAndNudges(t *testing.T) {
	repo := t.TempDir()
	cfg := &config.Config{BoxHome: t.TempDir()}
	const img = "coop-box"

	// No stamp at all → age unknown, and a bare repo yields no nudges.
	if _, ok := ImageBuildAge(cfg, img); ok {
		t.Fatal("no stamp: age must be unknown")
	}
	if n := StalenessNudges(cfg, repo, img); len(n) != 0 {
		t.Fatalf("nothing stamped, nothing stale: want no nudges, got %v", n)
	}

	// A fresh base stamp → age known, still no nudges (new image, same definition).
	StampImageMeta(cfg, img, "v3.0.0")
	if _, ok := ImageBuildAge(cfg, img); !ok {
		t.Fatal("stamped: age must be known")
	}
	if n := StalenessNudges(cfg, repo, img); len(n) != 0 {
		t.Fatalf("fresh stamp: want no nudges, got %v", n)
	}

	// Backdate the stamp past the threshold → exactly the age nudge.
	old := time.Now().Add(-40 * 24 * time.Hour)
	if err := os.Chtimes(imageMetaPath(cfg, img), old, old); err != nil {
		t.Fatal(err)
	}
	n := StalenessNudges(cfg, repo, img)
	if len(n) != 1 || !strings.Contains(n[0], "days old") {
		t.Fatalf("40-day-old image: want the age nudge, got %v", n)
	}

	// A definition change on top → the skew nudge joins it, naming the builder.
	writeRepoFile(t, imageMetaPath(cfg, img), "coop v2.0.0\ndef stale\n")
	if err := os.Chtimes(imageMetaPath(cfg, img), old, old); err != nil {
		t.Fatal(err)
	}
	n = StalenessNudges(cfg, repo, img)
	if len(n) != 2 || !strings.Contains(n[0], "built by co:op v2.0.0") {
		t.Fatalf("skewed + old: want skew then age, got %v", n)
	}

	// Per-project images date from their inputs stamp (no meta), so age works there too.
	cfg2 := &config.Config{BoxHome: t.TempDir()}
	writeRepoFile(t, filepath.Join(repo, ".agent/Dockerfile"), "FROM x\n")
	StampImageInputs(cfg2, repo, "proj-img")
	if _, ok := ImageBuildAge(cfg2, "proj-img"); !ok {
		t.Fatal("per-project inputs stamp must date the image")
	}
}

// The default base names this binary's box definition, so two Coop versions on one host resolve
// two different images and each keeps its own; an operator's base stands as written.
func TestResolveBaseImageNamesTheDefinition(t *testing.T) {
	cfg := &config.Config{LocalDir: t.TempDir(), BaseImage: ManagedBaseRepository}
	ResolveBaseImage(cfg)
	if want := ManagedBaseRepository + ":" + baseDefHash()[:32]; cfg.BaseImage != want || !IsManagedBase(cfg.BaseImage) {
		t.Fatalf("default base = %q, want %q", cfg.BaseImage, want)
	}
	for _, operator := range []string{"coop-box:latest", "registry.example/base:1", "mybase"} {
		cfg := &config.Config{BaseImage: operator}
		if ResolveBaseImage(cfg); cfg.BaseImage != operator || IsManagedBase(operator) {
			t.Errorf("operator base %q became %q", operator, cfg.BaseImage)
		}
	}
	older, newer := managedBaseImage(strings.Repeat("a", 64)), managedBaseImage(strings.Repeat("b", 64))
	if older == newer || imageMetaPath(cfg, older) == imageMetaPath(cfg, newer) {
		t.Fatalf("two definitions share an image or its record: %q, %q", older, newer)
	}
}

// A host where a Coop built a managed base before — tagged or from before the tag — has an upgrade
// to repair; the newest record names who built it. Another image's record is not one.
func TestEarlierManagedBaseFindsTheLatestCoopBuiltBase(t *testing.T) {
	cfg := &config.Config{BoxHome: t.TempDir()}
	if _, ok := EarlierManagedBase(cfg); ok {
		t.Fatal("a host with no records reported an earlier base")
	}
	stamp := func(image, version string, age time.Duration) {
		t.Helper()
		path := imageMetaPath(cfg, image)
		writeRepoFile(t, path, "coop "+version+"\ndef "+strings.Repeat("c", 64)+"\n")
		at := time.Now().Add(-age)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	stamp("mybase:1", "v9.9.9", 0)
	if _, ok := EarlierManagedBase(cfg); ok {
		t.Fatal("an operator's base counted as co:op's")
	}
	stamp(ManagedBaseRepository, "v9.0.0-100-gaaaaaaa", 2*time.Hour)
	stamp(managedBaseImage(strings.Repeat("d", 64)), "v9.0.0-226-g87e5d13", time.Hour)
	if builtBy, ok := EarlierManagedBase(cfg); !ok || builtBy != "v9.0.0-226-g87e5d13" {
		t.Fatalf("earlier base = %q, %v; want the latest record, v9.0.0-226-g87e5d13", builtBy, ok)
	}
}
