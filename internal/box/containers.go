package box

import (
	"github.com/AndrewDryga/coop/internal/runtime"
)

// The roles of the containers coop starts for a box, as coop status names them.
const (
	ContainerBox       = "box"
	ContainerService   = "service"
	ContainerFiles     = "files"
	ContainerTaskTools = "task-tools"
	ContainerGateway   = "gateway"
	ContainerSSH       = "ssh"
)

const labelNetworkRole = "coop.network.role"

// ContainerLabelKeys are the labels at least one of which every container coop starts carries, and
// ContainerLabelNames the labels SortContainers reads: list with
// runtime.RunningContainersLabeled(ctx, ContainerLabelKeys, ContainerLabelNames...).
var (
	ContainerLabelKeys  = []string{LabelKey, LabelNetworkRun}
	ContainerLabelNames = []string{LabelKey, LabelExecution, LabelServes, LabelNetworkRun, labelNetworkRole,
		filesystemLabel, LabelHost, LabelRun, LabelFork}
)

// RunContainer is one container coop started, with the role its labels give it.
type RunContainer struct {
	runtime.ListedContainer
	Role string
}

// containerRole is the role a container's labels give it: a filtered run's agent is its box and its
// other resources its gateway; otherwise the coop label's value says, and a kind coop status has no
// name for keeps that value. Never read from the container's name.
func containerRole(labels map[string]string) string {
	switch {
	case labels[LabelKey] == LabelBox || labels[labelNetworkRole] == "agent":
		return ContainerBox
	case labels[LabelNetworkRun] != "":
		return ContainerGateway
	}
	switch kind := labels[LabelKey]; kind {
	case LabelBox:
		return ContainerBox
	case LabelService:
		return ContainerService
	case "filesystem":
		return ContainerFiles
	case LabelTaskChannel:
		return ContainerTaskTools
	case LabelBroker:
		return ContainerGateway
	case LabelSSHChannel:
		return ContainerSSH
	case LabelInferenceChannel:
		return ContainerGateway
	default:
		return kind
	}
}

// SortContainers gives each running box of runs (by execution ID) the containers coop started for
// it, and returns the containers of repo's workspaces (repo and its forks, by their supervisor
// label) that belong to no running box and whose box is gone: an execution that is not running, or
// a supervising process that provably exited. A box is found by its coop.execution label; its
// helpers by what they share with it: their own coop.execution or coop.serves, its network run, its
// files parent, its supervisor (services) or its loop run (the SSH channel).
func SortContainers(workspaces, runs []string, listed []runtime.ListedContainer) (byRun map[string][]RunContainer, strays []RunContainer) {
	running := map[string]bool{}
	for _, id := range runs {
		running[id] = true
	}
	byRun = map[string][]RunContainer{}
	type key struct{ label, value string }
	owner := map[key]string{} // a box's shared label value -> its execution ID
	for _, c := range listed {
		id := c.Labels[LabelExecution]
		if containerRole(c.Labels) != ContainerBox || !running[id] {
			continue
		}
		for _, label := range []string{LabelNetworkRun, filesystemLabel, LabelHost, LabelRun} {
			if value := c.Labels[label]; value != "" {
				owner[key{label, value}] = id
			}
		}
	}
	scopes := map[string]bool{}
	for _, workspace := range workspaces {
		scopes[workspaceScope(workspace)] = true
	}
	host, _ := thisHost()
	for _, c := range listed {
		container := RunContainer{ListedContainer: c, Role: containerRole(c.Labels)}
		run := ""
		switch {
		case running[c.Labels[LabelExecution]]:
			run = c.Labels[LabelExecution]
		case running[c.Labels[LabelServes]]:
			run = c.Labels[LabelServes]
		case container.Role == ContainerGateway && c.Labels[LabelNetworkRun] != "":
			run = owner[key{LabelNetworkRun, c.Labels[LabelNetworkRun]}]
		case container.Role == ContainerFiles:
			run = owner[key{filesystemLabel, c.Labels[filesystemLabel]}]
		case container.Role == ContainerService:
			run = owner[key{LabelHost, c.Labels[LabelHost]}]
		case (container.Role == ContainerSSH || c.Labels[LabelKey] == LabelInferenceChannel) && c.Labels[LabelRun] != "":
			run = owner[key{LabelRun, c.Labels[LabelRun]}]
		}
		if run != "" {
			byRun[run] = append(byRun[run], container)
			continue
		}
		ref, ok := parseSupervisorLabel(c.Labels[LabelHost])
		if !ok || !scopes[ref.scope] {
			continue // another project's, or one coop cannot place
		}
		boxGone := c.Labels[LabelExecution] != "" || c.Labels[LabelServes] != "" // its execution is not running
		if boxGone || supervisorProvablyDead(ref, host) {
			strays = append(strays, container)
		}
	}
	return byRun, strays
}
