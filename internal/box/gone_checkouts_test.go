package box

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
)

// goneCheckoutWorld is a state folder of the test's own and a canonical folder to put checkouts in.
func goneCheckoutWorld(t *testing.T) (base, records string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	records, err := goneCheckoutsDir()
	if err != nil {
		t.Fatal(err)
	}
	return canonicalWorkspace(t.TempDir()), records
}

// stampGoneCheckout records that the daily pass first saw checkout missing `ago`.
func stampGoneCheckout(t *testing.T, records, checkout string, ago time.Duration) {
	t.Helper()
	body, err := json.Marshal(goneCheckout{Version: goneCheckoutVersion, Path: checkout, MissingSince: time.Now().Add(-ago).UTC()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(records, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteFileAtomicMode(KnownProjectFile(records, checkout), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func volumeLabelsCall(key string) string {
	return `volume ls --filter label=` + key + ` --format [{{json .Name}},{{json (.Label "` + key + `")}}]`
}

func imageLine(id, checkout string, tags ...string) string {
	body, _ := json.Marshal([]any{id, tags, checkout})
	return string(body)
}

const imagesLabeledList = "image ls -q --no-trunc --filter label=" + LabelImageCheckout

func imagesLabeledInspect(ids ...string) string {
	return `image inspect --format [{{json .Id}},{{json .RepoTags}},{{json (index .Config.Labels "` + LabelImageCheckout + `")}}] ` + strings.Join(ids, " ")
}

// A checkout's cache and box.private volumes and its project images go once the daily pass has seen
// the checkout missing for 30 days. A checkout that is there keeps everything, one missing for less
// keeps everything, and so does an unlabelled volume. Of a gone checkout's images, one a container
// was created from stays, and so does one somebody else also tagged.
func TestReapGoneCheckoutsRemovesOnlyWhatALongGoneCheckoutLabelled(t *testing.T) {
	base, records := goneCheckoutWorld(t)
	live, recent, old := filepath.Join(base, "live"), filepath.Join(base, "recent"), filepath.Join(base, "old")
	if err := os.Mkdir(live, 0o755); err != nil {
		t.Fatal(err)
	}
	stampGoneCheckout(t, records, recent, goneCheckoutKept-24*time.Hour)
	stampGoneCheckout(t, records, old, goneCheckoutKept+24*time.Hour)
	stampGoneCheckout(t, records, live, goneCheckoutKept+24*time.Hour) // the checkout came back

	filtered := func(checkout, tag string) string {
		return ComposeProject(checkout) + derivedImageTagSuffix + ":" + strings.Repeat(tag, 16)
	}
	open := boxAgentIdentity().projectImage(ServicesProject(old)) + ":latest"
	unused, used, shared, liveImage, openImage := "sha256:aaaa", "sha256:bbbb", "sha256:cccc", "sha256:dddd", "sha256:eeee"
	rt, calls := imageAnswersRuntime(t, map[string]string{
		volumeLabelsCall(LabelCacheCheckout): strings.Join([]string{
			`["coop-cache-live","` + live + `"]`, `["coop-cache-recent","` + recent + `"]`, `["coop-cache-old","` + old + `"]`,
		}, "\n"),
		volumeLabelsCall(LabelPrivateCheckout):                            `["coop-private-old","` + old + `"]`,
		"volume ls -q --filter label=" + LabelCacheCheckout + "=" + old:   "coop-cache-old",
		"volume ls -q --filter label=" + LabelPrivateCheckout + "=" + old: "coop-private-old",
		imagesLabeledList: strings.Join([]string{unused, used, shared, liveImage, openImage}, "\n"),
		imagesLabeledInspect(unused, used, shared, liveImage, openImage): strings.Join([]string{
			imageLine(unused, old, filtered(old, "1")),
			imageLine(used, old, filtered(old, "2")),
			imageLine(shared, old, filtered(old, "3"), "someone/else:1"),
			imageLine(liveImage, live, filtered(live, "4")),
			imageLine(openImage, old, open),
		}, "\n"),
		"ps -q -a --filter ancestor=" + used: "stopped-box",
	})

	removed, err := ReapGoneCheckouts(t.Context(), rt)
	if err != nil || removed != 4 {
		t.Fatalf("ReapGoneCheckouts = %d, %v; want the old checkout's two volumes and two images\n%s", removed, err, mustReadFile(t, calls))
	}
	recorded := string(mustReadFile(t, calls))
	var gone []string
	for _, line := range strings.Split(recorded, "\n") {
		if strings.HasPrefix(line, "volume rm ") || strings.HasPrefix(line, "image rm ") {
			gone = append(gone, line)
		}
	}
	slices.Sort(gone)
	want := []string{"image rm " + open, "image rm " + filtered(old, "1"), "volume rm coop-cache-old", "volume rm coop-private-old"}
	slices.Sort(want)
	if !slices.Equal(gone, want) {
		t.Fatalf("removed %q, want %q\n%s", gone, want, recorded)
	}
	for _, checkout := range []string{live, recent} {
		if strings.Contains(recorded, "="+checkout+"\n") {
			t.Errorf("the pass asked to remove %s's volumes:\n%s", checkout, recorded)
		}
	}
	if strings.Contains(recorded, "ancestor="+shared) {
		t.Errorf("an image somebody else tagged was weighed:\n%s", recorded)
	}
	if _, err := os.Stat(KnownProjectFile(records, live)); !os.IsNotExist(err) {
		t.Errorf("the record of a checkout that is back stayed: %v", err)
	}
	if _, ok := readGoneCheckout(KnownProjectFile(records, recent)); !ok {
		t.Errorf("the record of a checkout missing for less than %v is gone", goneCheckoutKept)
	}
}

// The first pass that sees a checkout missing only records it; nothing of it goes on that pass.
func TestReapGoneCheckoutsFirstRecordsAMissingCheckout(t *testing.T) {
	base, records := goneCheckoutWorld(t)
	missing := filepath.Join(base, "missing")
	rt, calls := imageAnswersRuntime(t, map[string]string{
		volumeLabelsCall(LabelCacheCheckout):                                `["coop-cache-missing","` + missing + `"]`,
		"volume ls -q --filter label=" + LabelCacheCheckout + "=" + missing: "coop-cache-missing",
	})
	if removed, err := ReapGoneCheckouts(t.Context(), rt); err != nil || removed != 0 {
		t.Fatalf("ReapGoneCheckouts = %d, %v; want nothing removed", removed, err)
	}
	record, ok := readGoneCheckout(KnownProjectFile(records, missing))
	if !ok || record.Path != missing || time.Since(record.MissingSince) > time.Minute {
		t.Fatalf("record = %+v, %v; want one made now", record, ok)
	}
	if recorded := string(mustReadFile(t, calls)); strings.Contains(recorded, " rm ") {
		t.Fatalf("a checkout first seen missing lost something:\n%s", recorded)
	}
}

// An open-mode image is named after the checkout's folder, so a checkout that is there in another
// folder of the same name builds under the same name: that image stays.
func TestReapGoneCheckoutsKeepsAnOpenImageAPresentCheckoutBuildsUnderItsName(t *testing.T) {
	base, records := goneCheckoutWorld(t)
	old, twin := filepath.Join(base, "old"), filepath.Join(base, "twin", "old")
	if err := os.MkdirAll(twin, 0o755); err != nil {
		t.Fatal(err)
	}
	stampGoneCheckout(t, records, old, goneCheckoutKept+24*time.Hour)
	open := boxAgentIdentity().projectImage(ServicesProject(old)) + ":latest"
	rt, calls := imageAnswersRuntime(t, map[string]string{
		imagesLabeledList: "sha256:eeee\nsha256:ffff",
		imagesLabeledInspect("sha256:eeee", "sha256:ffff"): imageLine("sha256:eeee", old, open) + "\n" + imageLine("sha256:ffff", twin),
	})
	if removed, err := ReapGoneCheckouts(t.Context(), rt); err != nil || removed != 0 {
		t.Fatalf("ReapGoneCheckouts = %d, %v; want the shared name kept\n%s", removed, err, mustReadFile(t, calls))
	}
}

// A runtime that cannot list a gone checkout's images removes nothing at all.
func TestReapGoneCheckoutsFailsClosed(t *testing.T) {
	base, records := goneCheckoutWorld(t)
	old := filepath.Join(base, "old")
	stampGoneCheckout(t, records, old, goneCheckoutKept+24*time.Hour)
	rt, calls := imageAnswersRuntime(t, map[string]string{
		volumeLabelsCall(LabelCacheCheckout):                            `["coop-cache-old","` + old + `"]`,
		"volume ls -q --filter label=" + LabelCacheCheckout + "=" + old: "coop-cache-old",
		imagesLabeledList: "!fail",
	})
	if removed, err := ReapGoneCheckouts(t.Context(), rt); err == nil || removed != 0 {
		t.Fatalf("ReapGoneCheckouts = %d, %v; want an error and nothing removed", removed, err)
	}
	if recorded := string(mustReadFile(t, calls)); strings.Contains(recorded, " rm ") {
		t.Fatalf("removed with a failed listing:\n%s", recorded)
	}
}

// A launch makes the project's cache volume with its checkout's label, and leaves one that is there.
func TestEnsureCacheVolumeLabelsANewVolumeWithItsCheckout(t *testing.T) {
	checkout := canonicalWorkspace(t.TempDir())
	rt, calls := imageAnswersRuntime(t, map[string]string{"volume inspect coop-cache-new": "!fail", "volume inspect coop-cache-private": "!fail"})
	ensureCacheVolume(t.Context(), rt, "coop-cache-new", checkout, false)
	ensureCacheVolume(t.Context(), rt, "coop-cache-there", checkout, false)
	ensureCacheVolume(t.Context(), rt, "coop-cache-private", checkout, true)
	want := "volume inspect coop-cache-new\nvolume create --label coop=cache --label " + LabelCacheCheckout + "=" + checkout +
		" coop-cache-new\nvolume inspect coop-cache-there\n"
	want += "volume inspect coop-cache-private\nvolume create --label coop=cache --label " + LabelCacheCheckout + "=" + checkout +
		" --label " + LabelPrivateCheckout + "=" + checkout + " coop-cache-private\n"
	if got := string(mustReadFile(t, calls)); got != want {
		t.Fatalf("calls =\n%s\nwant\n%s", got, want)
	}
}

// Doctor lists the Compose data volumes of a checkout missing for 30 days, and asks the runtime
// nothing while no checkout has been missing that long.
func TestGoneCheckoutDataVolumesListsOnlyLongGoneCheckouts(t *testing.T) {
	base, records := goneCheckoutWorld(t)
	old, recent := filepath.Join(base, "old"), filepath.Join(base, "recent")
	stampGoneCheckout(t, records, recent, goneCheckoutKept-24*time.Hour)
	listing := `volume ls --filter label=` + composeProjectLabel + ` --format [{{json .Name}},{{json (.Label "` + composeProjectLabel + `")}}]`
	answers := map[string]string{listing: strings.Join([]string{
		`["` + ComposeProject(old) + `_pgdata","` + ComposeProject(old) + `"]`,
		`["` + ComposeProject(recent) + `_pgdata","` + ComposeProject(recent) + `"]`,
		`["` + ComposeProject(old) + `-run-12345678_pgdata","` + ComposeProject(old) + `-run-12345678"]`,
	}, "\n")}
	rt, calls := imageAnswersRuntime(t, answers)
	if found, err := GoneCheckoutDataVolumes(t.Context(), rt); err != nil || len(found) != 0 {
		t.Fatalf("found %v, %v; want nothing", found, err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("the runtime was asked with no long-gone checkout: %v", err)
	}
	stampGoneCheckout(t, records, old, goneCheckoutKept+24*time.Hour)
	found, err := GoneCheckoutDataVolumes(t.Context(), rt)
	if err != nil || len(found) != 1 || found[0].Checkout != old || !slices.Equal(found[0].Volumes, []string{ComposeProject(old) + "_pgdata"}) {
		t.Fatalf("found %+v, %v; want the old checkout's development volume", found, err)
	}
}

// A per-run project whose supervisor is gone goes in the daily pass from any workspace, a removed
// fork's included. A live supervisor's run, a run with a container still running, the development
// project and a service with no supervisor label all stay.
func TestReapDeadRunServicesRemovesDeadRunsOfEveryWorkspace(t *testing.T) {
	rt, boxes := fakeRuntime(t)
	fork, other := t.TempDir(), t.TempDir()
	deadRun := ComposeProjectFor(fork, "loop")
	busyRun := ComposeProjectFor(fork, "busy")
	liveRun := ComposeProjectFor(other, "loop")
	devProject := ComposeProject(fork)
	dead, live := goneSupervisorLabel(t, fork), liveSupervisorLabel(t, other)
	stopped := func(id, project, host string, running bool) {
		labels := map[string]string{LabelKey: LabelService, composeProjectLabel: project}
		if host != "" {
			labels[LabelHost] = host
		}
		if !running {
			labels["state"] = "exited"
		}
		body, err := json.Marshal(labels)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(boxes, id), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stopped("dead-db", deadRun, dead, false)
	stopped("busy-db", busyRun, dead, false)
	stopped("busy-app", busyRun, dead, true)
	stopped("live-db", liveRun, live, false)
	stopped("dev-db", devProject, dead, false)
	stopped("unlabelled-db", ComposeProjectFor(fork, "old"), "", false)
	addFakeVolume(t, deadRun+"_pgdata", deadRun)
	addFakeVolume(t, busyRun+"_pgdata", busyRun)
	addFakeVolume(t, liveRun+"_pgdata", liveRun)
	addFakeVolume(t, devProject+"_pgdata", devProject)
	if err := os.Remove(fork); err != nil {
		t.Fatal(err)
	}

	removed, err := ReapDeadRunServices(t.Context(), rt)
	if err != nil || removed != 1 {
		t.Fatalf("ReapDeadRunServices = %d, %v; want the dead run's one container", removed, err)
	}
	if got, want := remainingFakeEntries(t, boxes), []string{"busy-app", "busy-db", "dev-db", "live-db", "unlabelled-db"}; !slices.Equal(got, want) {
		t.Fatalf("containers left = %v, want %v", got, want)
	}
	want := []string{busyRun + "_pgdata", devProject + "_pgdata", liveRun + "_pgdata"}
	slices.Sort(want)
	if got := remainingFakeEntries(t, os.Getenv("COOP_TEST_VOLUMES")); !slices.Equal(got, want) {
		t.Fatalf("volumes left = %v, want %v", got, want)
	}
}
