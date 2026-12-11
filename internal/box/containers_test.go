package box

import (
	"slices"
	"testing"

	"github.com/AndrewDryga/coop/internal/runtime"
)

// Each running box gets the containers coop started for it, found by labels alone, and the
// containers of a gone box are strays; a live supervisor's services between two boxes are not, and
// another project's containers are neither.
func TestSortContainersByLabels(t *testing.T) {
	repo, other := t.TempDir(), t.TempDir()
	live := liveSupervisorLabel(t, repo)
	dead := deadSupervisorLabel(repo)
	listed := []runtime.ListedContainer{
		{ID: "box1", Name: "anything", Labels: map[string]string{LabelKey: LabelBox, LabelExecution: "run-a", LabelHost: live, LabelNetworkRun: "net-a", filesystemLabel: "fs-a"}},
		{ID: "guard", Name: "coop-net-a-guard", Labels: map[string]string{LabelNetworkRun: "net-a", labelNetworkRole: "guard"}},
		{ID: "tools", Labels: map[string]string{LabelKey: LabelTaskChannel, LabelServes: "run-a"}},
		{ID: "files", Labels: map[string]string{LabelKey: "filesystem", filesystemLabel: "fs-a"}},
		{ID: "db", Name: "box-named-db", Ports: []string{"0.0.0.0:5432->5432/tcp"}, Labels: map[string]string{LabelKey: LabelService, LabelHost: live}},
		{ID: "broker", Labels: map[string]string{LabelKey: LabelBroker, LabelExecution: "run-a", LabelHost: live}},
		// A box whose execution ended, and its helper.
		{ID: "old-box", Labels: map[string]string{LabelKey: LabelBox, LabelExecution: "run-gone", LabelHost: live}},
		{ID: "old-tools", Labels: map[string]string{LabelKey: LabelTaskChannel, LabelServes: "run-gone"}},
		// A service whose coop exited.
		{ID: "old-db", Labels: map[string]string{LabelKey: LabelService, LabelHost: dead}},
		// Another project's box.
		{ID: "elsewhere", Labels: map[string]string{LabelKey: LabelBox, LabelExecution: "run-x", LabelHost: deadSupervisorLabel(other)}},
	}
	byRun, strays := SortContainers([]string{repo}, []string{"run-a"}, listed)
	got := map[string]string{}
	for _, c := range byRun["run-a"] {
		got[c.ID] = c.Role
	}
	want := map[string]string{"box1": ContainerBox, "guard": ContainerGateway, "tools": ContainerTaskTools, "files": ContainerFiles, "db": ContainerService, "broker": ContainerGateway}
	if len(got) != len(want) {
		t.Errorf("run-a's containers = %v, want %v", got, want)
	}
	for id, role := range want {
		if got[id] != role {
			t.Errorf("%s: role %q, want %q", id, got[id], role)
		}
	}
	var strayIDs []string
	for _, c := range strays {
		strayIDs = append(strayIDs, c.ID)
	}
	slices.Sort(strayIDs)
	if want := []string{"old-box", "old-db"}; !slices.Equal(strayIDs, want) {
		t.Errorf("strays = %v, want %v (a helper with no supervisor label cannot be placed)", strayIDs, want)
	}
	// Between two boxes the live supervisor's services stay, and are no strays.
	if _, strays := SortContainers([]string{repo}, nil, listed[4:5]); len(strays) != 0 {
		t.Errorf("a live run's services between boxes are strays: %v", strays)
	}
}
