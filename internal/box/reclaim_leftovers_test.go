package box

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/fsimage"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// The filesystem helper's image is tagged by its sources like the other families, and one stayed
// per Coop version. The daily reclaim takes one nothing has used for the reclaim period, and keeps
// the current one, a recently used one and one a container was created from.
func TestFilesystemImagesFollowTheFamilyReclaim(t *testing.T) {
	cfg := &config.Config{BoxHome: t.TempDir()}
	current := fsimage.Tag()
	if !reclaimable(current) {
		t.Fatalf("%s is not reclaimable", current)
	}
	abandoned := filesystemImageRepository + ":" + strings.Repeat("b", 32)
	held := filesystemImageRepository + ":" + strings.Repeat("c", 32)
	recent := filesystemImageRepository + ":" + strings.Repeat("d", 32)
	stale := time.Now().Add(-30 * 24 * time.Hour)
	for _, image := range []string{abandoned, held} {
		writeRepoFile(t, imageUsePath(cfg, image), image+"\n")
		if err := os.Chtimes(imageUsePath(cfg, image), stale, stale); err != nil {
			t.Fatal(err)
		}
	}
	markImageUsed(cfg, recent)
	rt, _ := reclaimRuntime(t, []string{current, abandoned, held, recent}, map[string]bool{held: true})
	removed, err := ReclaimFilesystemImages(t.Context(), rt, cfg)
	if err != nil || len(removed) != 1 || removed[0] != abandoned {
		t.Fatalf("reclaimed %v, %v; want only %s", removed, err, abandoned)
	}
}

// An open-mode rebuild retags `coop-<folder>` and leaves the image it replaced untagged. That image
// goes after the build only when Coop's mark says Coop built it under that name and no container,
// stopped or running, was created from it. An image someone else built into the name is never weighed.
func TestOpenProjectRebuildRemovesOnlyCoopsUnusedReplacedImage(t *testing.T) {
	old := "sha256:" + strings.Repeat("7", 64)
	for name, tc := range map[string]struct{ coops, used, remove bool }{
		"coop's own":                        {coops: true, remove: true},
		"coop's own, a stopped box uses it": {coops: true, used: true},
		"someone else's":                    {},
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			writeRepoFile(t, filepath.Join(repo, ".agent", "Dockerfile"), "FROM scratch\n")
			plan := BuildPlan{Project: true, Dockerfile: ".agent/Dockerfile", Image: "coop-app"}
			answers := map[string]string{
				"image inspect --format {{.Id}} coop-app": old,
				tagCount(old): "0",
			}
			if tc.coops {
				answers["image ls --filter label=coop.derived=coop-app --format {{.Repository}}:{{.Tag}} coop-app"] = "coop-app:latest"
			}
			if tc.used {
				answers["ps -q -a --filter ancestor="+old] = "stopped-box"
			}
			rt, calls := imageAnswersRuntime(t, answers)
			cfg := &config.Config{BaseImage: "coop-box:x", BoxHome: t.TempDir()}
			if err := BuildPlanned(t.Context(), rt, cfg, repo, plan, false, "", strings.NewReader(""), io.Discard); err != nil {
				t.Fatal(err)
			}
			recorded := string(mustReadFile(t, calls))
			if !strings.Contains(recorded, "--label coop.derived=coop-app --label "+LabelImageCheckout+"="+canonicalWorkspace(repo)+" -t coop-app ") {
				t.Errorf("the build does not mark its image as co:op's:\n%s", recorded)
			}
			if got := strings.Contains(recorded, "image rm "+old+"\n"); got != tc.remove {
				t.Errorf("removed the replaced image: %v, want %v\n%s", got, tc.remove, recorded)
			}
			if !tc.coops && strings.Contains(recorded, old) {
				t.Errorf("an image someone else built into the tag was weighed:\n%s", recorded)
			}
		})
	}
}

// Records about images outlived the images: 228 of 234 use marks named images that were gone. The
// daily pass drops a record whose image the runtime no longer lists, keeps one it lists (a project
// image's record names it with no tag), and drops nothing when the runtime cannot list.
func TestImageRecordsGoWithTheirImages(t *testing.T) {
	cfg := &config.Config{BoxHome: t.TempDir()}
	kept := ManagedBaseRepository + ":" + strings.Repeat("a", 32)
	gone := ManagedBaseRepository + ":" + strings.Repeat("b", 32)
	project := "coop-app"
	kinds := []string{imageUseDirName, "image-meta", "image-inputs"}
	for _, kind := range kinds {
		for _, image := range []string{kept, gone, project} {
			writeRepoFile(t, imageRecordPath(cfg, kind, image), "record\n")
		}
	}
	broken := runtime.Runtime{Name: filepath.Join(t.TempDir(), "absent-runtime")}
	if dropped, err := DropImageRecordsWithoutImages(t.Context(), broken, cfg); err == nil || dropped != 0 {
		t.Fatalf("a runtime that cannot list dropped %d records (%v)", dropped, err)
	}
	rt, _ := imageAnswersRuntime(t, map[string]string{"image ls --format {{.Repository}}:{{.Tag}}": kept + "\n" + project + ":latest\nunrelated:<none>"})
	dropped, err := DropImageRecordsWithoutImages(t.Context(), rt, cfg)
	if err != nil || dropped != 3 {
		t.Fatalf("dropped %d records (%v), want the gone image's three", dropped, err)
	}
	for _, kind := range kinds {
		for image, want := range map[string]bool{kept: true, gone: false, project: true} {
			if _, err := os.Stat(imageRecordPath(cfg, kind, image)); (err == nil) != want {
				t.Errorf("%s record of %s kept: %v, want %v", kind, image, err == nil, want)
			}
		}
	}
}

// The network store's memos of images and build records of projects had no rule: they stayed after
// both were gone. The daily pass removes them by the names Coop really gives them, and keeps every
// memo when the runtime cannot list its images.
func TestNetworkBuildRecordsGoWithTheirImageOrProject(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if removed, err := SweepGoneNetworkRecords(t.Context(), runtime.Runtime{Name: "absent-runtime"}, time.Now()); err != nil || removed != 0 {
		t.Fatalf("with no network store = %d, %v", removed, err)
	}
	root, err := NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := networkstate.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	home, inputs := canonicalWorkspace(t.TempDir()), strings.Repeat("a", 64)
	kept, gone := "sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64)
	live, deleted := filepath.Join(home, "live"), filepath.Join(home, "deleted")
	for _, image := range []string{kept, gone} {
		if err := store.RememberImageTree(image, "/opt/client", networkstate.ImageTree{Size: 1, SHA256: inputs}); err != nil {
			t.Fatal(err)
		}
	}
	tags := map[string]string{}
	for _, project := range []string{live, deleted} {
		if err := os.Mkdir(project, 0o755); err != nil {
			t.Fatal(err)
		}
		tags[project] = filteredProjectTag(project, kept)
		if err := store.ApproveProjectBuild(tags[project], inputs, kept); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordProjectBuildReview(project, inputs, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(deleted); err != nil {
		t.Fatal(err)
	}
	// The live project's build on an earlier client image, which this daemon no longer has.
	superseded := filteredProjectTag(live, gone)
	if err := store.ApproveBuildOf(networkstate.BuildOwner{Project: live, Daemon: "daemon-a"}, superseded, inputs, gone); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordProjectBuildRefusal(live, superseded, inputs, "refused"); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(networkstate.ExecutionRetention + time.Hour)
	broken, _ := imageAnswersRuntime(t, map[string]string{"image ls --all --quiet --no-trunc": "!fail"})
	if removed, err := SweepGoneNetworkRecords(t.Context(), broken, later); err == nil || removed != 2 {
		t.Fatalf("with a runtime that cannot list = %d, %v, want the deleted project's records and the live one's old refusal alone", removed, err)
	}
	if store.ProjectBuildRefusal(superseded, inputs) != "" {
		t.Error("the live project kept an old refused build")
	}
	if _, ok := store.ImageTreeDigest(gone, "/opt/client"); !ok {
		t.Fatal("a memo went without a listing of the images")
	}
	if store.ApprovedProjectBuild(superseded, inputs) == "" {
		t.Fatal("a live project's build record went without a listing of the images")
	}
	rt, _ := imageAnswersRuntime(t, map[string]string{"info --format {{.ID}}": "daemon-a", "image ls --all --quiet --no-trunc": kept + "\n" + kept})
	if removed, err := SweepGoneNetworkRecords(t.Context(), rt, later); err != nil || removed != 2 {
		t.Fatalf("SweepGoneNetworkRecords = %d, %v, want the gone image's memo and build record", removed, err)
	}
	if store.ApprovedProjectBuild(superseded, inputs) != "" {
		t.Error("the live project kept the build record of an image that is gone")
	}
	_, goneKept := store.ImageTreeDigest(gone, "/opt/client")
	if _, ok := store.ImageTreeDigest(kept, "/opt/client"); !ok || goneKept {
		t.Errorf("memo of the image still here kept = %v, of the gone one = %v", ok, goneKept)
	}
	if store.ApprovedProjectBuild(tags[live], inputs) != kept || !store.ProjectBuildReviewed(live, inputs) {
		t.Error("the live project lost its approved build")
	}
	if store.ApprovedProjectBuild(tags[deleted], inputs) != "" || store.ProjectBuildReviewed(deleted, inputs) {
		t.Error("the deleted project kept its approved build")
	}
}

// The daemon's name and its images are two questions, and `docker context use` can come between them:
// the images listed are then another daemon's, and say nothing of the first one's.
func TestNetworkRecordsStayWhenTheDaemonChangesDuringTheListing(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, err := NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := networkstate.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	image, inputs := "sha256:"+strings.Repeat("1", 64), strings.Repeat("a", 64)
	const tag = "coop-app-filtered:0123456789abcdef"
	if err := store.ApproveBuildOf(networkstate.BuildOwner{Project: t.TempDir(), Daemon: "daemon-a"}, tag, inputs, image); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	docker, switched := filepath.Join(dir, "docker"), filepath.Join(dir, "switched")
	writeRepoFile(t, docker, `#!/bin/sh
case "$1" in
info) if [ -e "`+switched+`" ]; then echo daemon-b; else echo daemon-a; fi ;;
image) : > "`+switched+`"; echo sha256:`+strings.Repeat("2", 64)+` ;;
esac
`)
	if err := os.Chmod(docker, 0o755); err != nil {
		t.Fatal(err)
	}
	removed, err := SweepGoneNetworkRecords(t.Context(), runtime.Runtime{Name: docker}, time.Now().Add(networkstate.ExecutionRetention+time.Hour))
	if err != nil || removed != 0 || store.ApprovedProjectBuild(tag, inputs) != image {
		t.Fatalf("SweepGoneNetworkRecords = %d, %v, want daemon-a's build record kept", removed, err)
	}
}

// Docker and Podman print sha256: before an id with --no-trunc. A listing spelled any other way
// matches no record, so it must not read as "every image is gone".
func TestNetworkRecordsStayWhenImageIDsAreSpelledAnotherWay(t *testing.T) {
	image, other := strings.Repeat("1", 64), strings.Repeat("2", 64)
	for _, tc := range []struct {
		why, runtime, listing string
		kept                  bool
	}{
		{"docker, image here", "docker", "sha256:" + image + "\nsha256:" + other, true},
		{"docker, image gone", "docker", "sha256:" + other, false},
		{"podman, image here", "podman", "sha256:" + image, true},
		{"podman, image gone", "podman", "sha256:" + other, false},
		{"docker, no images", "docker", "", false},
		{"bare ids", "podman", image + "\n" + other, true},
		{"short ids", "podman", image[:12], true},
		{"one id of another form", "docker", "sha256:" + other + "\n" + image, true},
		{"apple container", "container", "", true},
	} {
		t.Run(tc.why, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			root, err := NetworkStatePath()
			if err != nil {
				t.Fatal(err)
			}
			store, err := networkstate.Open(root, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := store.RememberImageTree("sha256:"+image, "/opt/client", networkstate.ImageTree{Size: 1, SHA256: other}); err != nil {
				t.Fatal(err)
			}
			tag, inputs := "coop-app-filtered:0123456789abcdef", strings.Repeat("a", 64)
			if err := store.ApproveBuildOf(networkstate.BuildOwner{Project: t.TempDir(), Daemon: "daemon-a"}, tag, inputs, "sha256:"+image); err != nil {
				t.Fatal(err)
			}
			shim, _ := imageAnswersRuntime(t, map[string]string{"info --format {{.ID}}": "daemon-a", "image ls --all --quiet --no-trunc": tc.listing})
			named := filepath.Join(filepath.Dir(shim.Name), tc.runtime)
			if named != shim.Name {
				if err := os.Rename(shim.Name, named); err != nil {
					t.Fatal(err)
				}
			}
			_, err = SweepGoneNetworkRecords(t.Context(), runtime.Runtime{Name: named}, time.Now().Add(networkstate.ExecutionRetention+time.Hour))
			if _, kept := store.ImageTreeDigest("sha256:"+image, "/opt/client"); kept != tc.kept {
				t.Errorf("memo kept = %v, want %v (%v)", kept, tc.kept, err)
			}
			// Only Docker names a daemon, so only there can a live project's record go.
			if kept := store.ApprovedProjectBuild(tag, inputs) != ""; kept != (tc.kept || tc.runtime != "docker") {
				t.Errorf("build record kept = %v (%v)", kept, err)
			}
		})
	}
}
